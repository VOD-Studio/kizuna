package federation

import (
	"context"
	"net/http"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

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
		case r.OwnerDomain != owner:
			// 本批事件包含归属移交：改向新持有方追平。
			r.BackfillNeeded, r.BackfillAttempts, r.BackfillNextAt = r.Role == store.RoleMirror, 0, time.Time{}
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
	if after.OwnerDomain != owner {
		e.ownerChanged(after)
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
