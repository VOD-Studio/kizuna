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

// deliverStep 由持有方向 peer 投递各房间未确认的事件；每个房间按序号推进，失败时该房间进入退避。
func (e *Engine) deliverStep(ctx context.Context, peer string) bool {
	if e.isBlocked(ctx, store.BlockKindServer, peer) {
		return false
	}
	progressed := e.userDeliverStep(ctx, peer)
	var due []store.Delivery
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		due, err = tx.ListDueDeliveries(ctx, peer, e.now())
		return err
	}); err != nil {
		e.log.Error("list due deliveries", "peer", peer, "error", err)
		return progressed
	}
	for _, d := range due {
		if e.deliverRoom(ctx, peer, d) {
			progressed = true
		}
	}
	return progressed
}

func (e *Engine) deliverRoom(ctx context.Context, peer string, d store.Delivery) bool {
	var stored []store.Event
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		stored, err = tx.ListEvents(ctx, d.RoomID, d.DeliveredSeq, d.EndSeq, protocol.MaxDeliverBatch)
		return err
	}); err != nil || len(stored) == 0 {
		return false
	}
	events := make([]protocol.Event, 0, len(stored))
	for _, s := range stored {
		ev, err := decodeEvent(s)
		if err != nil {
			e.log.Error("corrupt event in log", "room", d.RoomID, "seq", s.Seq, "error", err)
			return false
		}
		events = append(events, ev)
	}

	started := time.Now()
	resp, err := e.remote.Deliver(ctx, peer, events)
	e.metrics.ObserveDelivery(time.Since(started), err == nil)
	now := e.now()
	if err != nil {
		pe := s2s.AsError(err)
		e.updateRoomServer(ctx, d.RoomID, peer, func(rs *store.RoomServer) {
			rs.Attempts++
			rs.NextAttemptAt, rs.LastError = now.Add(e.retryDelay(rs.Attempts, pe.RetryAfter)), pe.Error()
		})
		e.log.Warn("delivery failed, will retry", "peer", peer, "room", d.RoomID, "code", pe.Code, "error", pe.Message)
		return false
	}

	handled := make(map[string]string, len(events))
	for _, id := range resp.Accepted {
		handled[id] = ""
	}
	rejected := make(map[string]protocol.Rejection, len(resp.Rejected))
	for _, r := range resp.Rejected {
		handled[r.ID] = r.Code
		rejected[r.ID] = r
	}
	delivered := d.DeliveredSeq
	err = e.store.Update(ctx, func(tx store.Tx) error {
		for i, ev := range events {
			if _, ok := handled[ev.ID]; !ok {
				break // 对端未确认的事件及其后续留待下次按序重投。
			}
			if r, ok := rejected[ev.ID]; ok {
				if err := deadLetter(ctx, tx, now, store.DeadLetter{Kind: "deliver", RoomID: d.RoomID, EventID: ev.ID, Peer: peer, Code: r.Code, Message: r.Message, Body: stored[i].Body}); err != nil {
					return err
				}
			}
			delivered = ev.Seq
		}
		rs, err := tx.GetRoomServer(ctx, d.RoomID, peer)
		if err != nil {
			return err
		}
		if delivered > rs.DeliveredSeq {
			rs.DeliveredSeq = delivered
		}
		rs.Attempts, rs.NextAttemptAt, rs.LastError = 0, time.Time{}, ""
		if delivered == d.DeliveredSeq {
			// 对端返回 2xx 却没有确认任何事件：按失败退避，避免空转。
			rs.Attempts, rs.NextAttemptAt, rs.LastError = 1, now.Add(e.backoff(1)), "peer acknowledged no events"
		}
		return tx.UpsertRoomServer(ctx, rs)
	})
	if err != nil {
		e.log.Error("persist delivery progress", "peer", peer, "room", d.RoomID, "error", err)
		return false
	}
	return delivered > d.DeliveredSeq
}

func (e *Engine) updateRoomServer(ctx context.Context, roomID, peer string, mutate func(*store.RoomServer)) {
	err := e.store.Update(ctx, func(tx store.Tx) error {
		rs, err := tx.GetRoomServer(ctx, roomID, peer)
		if err != nil {
			return err
		}
		mutate(&rs)
		return tx.UpsertRoomServer(ctx, rs)
	})
	if err != nil {
		e.log.Error("update room server", "room", roomID, "peer", peer, "error", err)
	}
}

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
