package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// submitStep 由镜像方把本地事件按入队顺序提交给持有方 owner；队首失败时整队退避，保证顺序。
func (e *Engine) submitStep(ctx context.Context, owner string) bool {
	if e.isBlocked(ctx, store.BlockKindServer, owner) {
		return false
	}
	var item store.SubmitItem
	err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		item, err = tx.NextSubmit(ctx, owner, e.now())
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return false
	}
	if err != nil {
		e.log.Error("read submit queue", "owner", owner, "error", err)
		return false
	}
	var ev protocol.Event
	if err := json.Unmarshal(item.Body, &ev); err != nil {
		e.log.Error("corrupt submit item", "event", item.EventID, "error", err)
		return false
	}

	sequenced, err := e.remote.Submit(ctx, owner, item.RoomID, ev)
	e.metrics.ObserveSubmit(err == nil)
	now := e.now()
	if err != nil {
		pe := s2s.AsError(err)
		if pe.Retryable {
			item.Attempts++
			item.NextAttemptAt, item.LastError = now.Add(e.retryDelay(item.Attempts, pe.RetryAfter)), pe.Error()
			if uerr := e.store.Update(ctx, func(tx store.Tx) error { return tx.UpdateSubmit(ctx, item) }); uerr != nil {
				e.log.Error("persist submit retry", "error", uerr)
			}
			e.log.Warn("submit failed, will retry", "owner", owner, "event", item.EventID, "code", pe.Code, "error", pe.Message)
			return false
		}
		e.log.Warn("submit rejected by owner, moved to dead letters", "owner", owner, "event", item.EventID, "code", pe.Code, "reason", pe.Message)
		e.notifySiteRejection(ctx, item.RoomID, "", ev.TxnID, item.EventID, pe.Code, pe.Message)
		if uerr := e.store.Update(ctx, func(tx store.Tx) error {
			if err := deadLetter(ctx, tx, now, store.DeadLetter{Kind: "submit", RoomID: item.RoomID, EventID: item.EventID, Peer: owner, Code: pe.Code, Message: pe.Message, Body: item.Body}); err != nil {
				return err
			}
			return tx.DeleteSubmit(ctx, item.ID)
		}); uerr != nil {
			e.log.Error("persist submit rejection", "error", uerr)
			return false
		}
		return true
	}

	// 持有方的响应就是定序后的事件：立即按投递路径落库，回声确认无需等待持有方广播。
	// 定序结果与提交不符或畸形时只出队、不落库：该事件仍会经持有方投递或补发到达，并在那里统一处理。
	usable := sequenced.ID == ev.ID && sequenced.Room == item.RoomID && protocol.ValidateEnvelope(sequenced, true) == nil
	if !usable {
		e.log.Error("owner returned an unusable sequenced event", "owner", owner, "sent", ev.ID, "got", sequenced.ID)
	}
	var backfill bool
	err = e.store.Update(ctx, func(tx store.Tx) error {
		if err := tx.DeleteSubmit(ctx, item.ID); err != nil || !usable {
			return err
		}
		rejection, err := e.storeRemoteEvent(ctx, tx, owner, sequenced, now)
		if err != nil {
			return err
		}
		if rejection != nil {
			e.log.Warn("sequenced submit not stored", "event", sequenced.ID, "code", rejection.Code, "reason", rejection.Message)
		}
		room, err := tx.GetRoom(ctx, item.RoomID)
		backfill = err == nil && room.BackfillNeeded
		return nil
	})
	if err != nil {
		e.log.Error("persist submit result", "event", item.EventID, "error", err)
		return false
	}
	e.wakeApply()
	if backfill {
		e.wakeBackfill(owner)
	}
	return true
}

// backfillStep 由镜像方向持有方 owner 拉取缺口与停机期间漏收的事件。
func (e *Engine) backfillStep(ctx context.Context, owner string) bool {
	if e.isBlocked(ctx, store.BlockKindServer, owner) {
		return false
	}
	var rooms []store.Room
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		rooms, err = tx.ListRoomsToBackfill(ctx, owner, e.now())
		return err
	}); err != nil {
		e.log.Error("list rooms to backfill", "owner", owner, "error", err)
		return false
	}
	progressed := false
	for _, room := range rooms {
		if e.backfillRoom(ctx, owner, room) {
			progressed = true
		}
	}
	return progressed
}

func (e *Engine) backfillRoom(ctx context.Context, owner string, room store.Room) bool {
	resp, err := e.remote.Backfill(ctx, owner, room.ID, room.LastSeq, protocol.DefaultBackfillLimit)
	now := e.now()
	if err != nil {
		pe := s2s.AsError(err)
		e.updateRoom(ctx, room.ID, func(r *store.Room) {
			r.BackfillAttempts++
			r.BackfillNextAt = now.Add(e.retryDelay(r.BackfillAttempts, pe.RetryAfter))
		})
		e.log.Warn("backfill failed, will retry", "owner", owner, "room", room.ID, "code", pe.Code, "error", pe.Message)
		return false
	}
	before := room.LastSeq
	var after store.Room
	err = e.store.Update(ctx, func(tx store.Tx) error {
		for _, ev := range resp.Events {
			if perr := protocol.ValidateEnvelope(ev, true); perr != nil || ev.Room != room.ID {
				if ev.Room == room.ID && ev.Seq >= 1 {
					if err := e.storeTombstone(ctx, tx, room.ID, ev.Seq, now); err != nil {
						return err
					}
				}
				continue
			}
			if _, err := e.storeRemoteEvent(ctx, tx, owner, ev, now); err != nil {
				return err
			}
		}
		r, err := tx.GetRoom(ctx, room.ID)
		if err != nil {
			return err
		}
		maxSeq, err := tx.MaxStoredSeq(ctx, room.ID)
		if err != nil {
			return err
		}
		switch {
		case resp.HasMore:
			// 继续下一页。
		case maxSeq > r.LastSeq:
			// 持有方无法提供缺口内的事件（例如超出可见窗口）：退避后再试，并记录以便排查。
			r.BackfillAttempts++
			r.BackfillNextAt = now.Add(e.backoff(r.BackfillAttempts))
			e.log.Warn("backfill could not close the gap", "room", room.ID, "contiguous", r.LastSeq, "max_stored", maxSeq)
		default:
			r.BackfillNeeded, r.BackfillAttempts, r.BackfillNextAt = false, 0, time.Time{}
		}
		r.UpdatedAt = now
		after = r
		return tx.UpdateRoom(ctx, r)
	})
	if err != nil {
		e.log.Error("persist backfill", "room", room.ID, "error", err)
		return false
	}
	if after.LastSeq > before {
		e.wakeApply()
	}
	return after.LastSeq > before || (resp.HasMore && len(resp.Events) > 0)
}

func (e *Engine) updateRoom(ctx context.Context, roomID string, mutate func(*store.Room)) {
	err := e.store.Update(ctx, func(tx store.Tx) error {
		r, err := tx.GetRoom(ctx, roomID)
		if err != nil {
			return err
		}
		mutate(&r)
		r.UpdatedAt = e.now()
		return tx.UpdateRoom(ctx, r)
	})
	if err != nil {
		e.log.Error("update room", "room", roomID, "error", err)
	}
}

// notifySiteRejection 将持有方永久性拒绝提交的错误码与原因通过适配接口回传给发送方站点（ADR-0011）。
// 若站点尚未实现该可选端点（404/405），仅记录调试日志，不阻塞死信清理与后续队列。
func (e *Engine) notifySiteRejection(ctx context.Context, fedRoomID, localRoomID, txnID, eventID, code, message string) {
	if txnID == "" || e.site == nil {
		return
	}
	if localRoomID == "" && fedRoomID != "" {
		_ = e.store.View(ctx, func(tx store.Tx) error {
			localRoomID, _ = tx.GetLocalRoomID(ctx, fedRoomID)
			return nil
		})
	}
	if localRoomID == "" {
		return
	}
	if err := e.site.RejectMessage(ctx, localRoomID, adapterv1.RejectMessageRequest{
		TxnID:             txnID,
		EventFederationID: eventID,
		Code:              code,
		Message:           message,
	}); err != nil {
		if site.IsStatus(err, http.StatusNotFound) || site.IsStatus(err, http.StatusMethodNotAllowed) {
			e.log.Debug("site does not implement reject message callback", "room", localRoomID, "txn_id", txnID)
			return
		}
		e.log.Warn("notify site of rejected message failed", "room", localRoomID, "txn_id", txnID, "code", code, "error", err)
	}
}
