package federation

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// Submit 实现持有方的 submit 端点。
func (e *Engine) Submit(ctx context.Context, origin, roomID string, ev protocol.Event) (protocol.Event, *protocol.Error) {
	if ev.Room != roomID {
		return protocol.Event{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "event room does not match the request path")
	}
	res := e.submitRoom(ctx, origin, roomID, []protocol.Event{ev})[0]
	return res.event, res.err
}

// SubmitBatch 实现持有方的 submit/batch 端点：不同房间并行，同一房间按请求内顺序定序。
// 单个事件被拒绝不影响其他事件；某事件遇到可重试错误时，同一房间排在其后的事件不再处理，避免越过它定序。
func (e *Engine) SubmitBatch(ctx context.Context, origin string, events []protocol.Event) protocol.SubmitBatchResponse {
	var (
		order  []string
		groups = map[string][]int{}
	)
	for i, ev := range events {
		if _, ok := groups[ev.Room]; !ok {
			order = append(order, ev.Room)
		}
		groups[ev.Room] = append(groups[ev.Room], i)
	}
	resp := protocol.SubmitBatchResponse{Results: make([]protocol.SubmitResult, len(events))}
	forEachLimit(order, roomConcurrency, func(room string) {
		index := groups[room]
		batch := make([]protocol.Event, 0, len(index))
		for _, i := range index {
			batch = append(batch, events[i])
		}
		for n, res := range e.submitRoom(ctx, origin, room, batch) {
			out := protocol.SubmitResult{ID: batch[n].ID}
			if res.err != nil {
				out.Error = &protocol.SubmitError{
					Code: res.err.Code, Message: res.err.Message, Retryable: res.err.Retryable,
					RetryAfter: int64(math.Ceil(res.err.RetryAfter.Seconds())),
				}
			} else {
				out.Event = &res.event
			}
			resp.Results[index[n]] = out
		}
	})
	return resp
}

// submitOutcome 是一个提交事件的定序结果；err 为 nil 时 event 有效。
type submitOutcome struct {
	event protocol.Event
	err   *protocol.Error
}

// submitRoom 在一个写事务内按序定序同一房间的提交；每个事件用保存点隔离。
func (e *Engine) submitRoom(ctx context.Context, origin, roomID string, events []protocol.Event) []submitOutcome {
	out := make([]submitOutcome, len(events))
	for i := range events {
		if out[i].err = e.checkSubmit(ctx, origin, events[i]); out[i].err == nil {
			// 进入写事务前解析邀请/加入目标的机器人标识，避免事务内发起网络请求。
			e.enrichInboundMemberBotFlag(ctx, &events[i])
			out[i].err = e.checkEventGuest(ctx, events[i])
		}
		if out[i].err != nil && out[i].err.Retryable {
			for j := i + 1; j < len(events); j++ {
				out[j].err = out[i].err
			}
			break
		}
	}

	now := e.now()
	var (
		created int
		servers []store.RoomServer
	)
	err := e.store.Update(ctx, func(tx store.Tx) error {
		created = 0
		for i, ev := range events {
			if out[i].err != nil {
				continue
			}
			var fresh bool
			err := tx.Savepoint(ctx, func() error {
				var err error
				out[i].event, fresh, err = e.sequenceSubmit(ctx, tx, roomID, ev, now)
				return err
			})
			var pe *protocol.Error
			switch {
			case errors.As(err, &pe) && !pe.Retryable:
				out[i].err = pe
			case err != nil:
				return err
			case fresh:
				created++
			}
		}
		var err error
		if created > 0 {
			servers, err = tx.ListRoomServers(ctx, roomID)
		}
		return err
	})
	if err != nil {
		pe := e.roomError(ctx, err, roomID, "submit")
		for i := range out {
			// 事务整体回滚：此前判定为永久拒绝的结果仍然成立，其余一律重试。
			if out[i].err == nil || out[i].err.Retryable {
				out[i] = submitOutcome{err: pe}
			}
		}
		return out
	}
	if created > 0 {
		e.log.Info("sequenced remote events", "room", roomID, "count", created, "origin", origin)
		e.wakeApply()
		for _, rs := range servers {
			e.wakeDeliver(rs.Server)
		}
	}
	return out
}

// checkSubmit 校验提交事件的格式、来源、屏蔽与单用户限流，不访问房间状态。
func (e *Engine) checkSubmit(ctx context.Context, origin string, ev protocol.Event) *protocol.Error {
	if perr := protocol.ValidateEnvelope(ev, true); perr != nil {
		return perr
	}
	if ev.Origin() != origin || fedid.Domain(ev.Sender) != origin {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "servers may only submit events of their own users")
	}
	if ev.Seq != 0 {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "submitted events must not carry seq")
	}
	if ev.Type == adapterv1.EventExtCardCreate || ev.Type == adapterv1.EventExtCardClose {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only the owning server may issue or close cards")
	}
	if !submittable(ev.Type) {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "event type %s is not supported by this server", ev.Type)
	}
	if kind, blocked := e.blockedKind(ctx, ev.Sender, origin); blocked {
		e.metrics.ObserveBlocked(kind)
		e.log.Info("rejected submit from blocked sender", "kind", kind, "sender", ev.Sender, "origin", origin, "room", ev.Room)
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "sender is blocked")
	}
	if e.userSubmitLimiter != nil {
		if ok, wait := e.userSubmitLimiter.Allow(ev.Sender); !ok {
			e.metrics.ObserveRateLimited(s2s.GroupUserSubmit)
			pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, true, "user %s submit rate limit exceeded", ev.Sender)
			pe.RetryAfter = wait
			return pe
		}
	}
	return nil
}

// sequenceSubmit 校验房间与成员资格后为提交事件定序；重复提交返回原事件且 fresh 为 false。
func (e *Engine) sequenceSubmit(ctx context.Context, tx store.Tx, roomID string, ev protocol.Event, now time.Time) (protocol.Event, bool, error) {
	room, err := tx.GetRoom(ctx, roomID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && room.Role != store.RoleOwner) {
		// 旧持有方对移交前已定序的事件仍返回原结果，提交方据此直接了结。
		if err == nil && fedid.Domain(ev.Sender) != e.domain {
			if prev, found, err := existingEvent(ctx, tx, ev); err != nil || found {
				return prev, false, err
			}
		}
		return protocol.Event{}, false, e.notOwned(ctx, tx, roomID)
	}
	if err != nil {
		return protocol.Event{}, false, err
	}
	if room.State == store.RoomArchived {
		return protocol.Event{}, false, protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is archived", roomID)
	}
	if prev, found, err := existingEvent(ctx, tx, ev); err != nil || found {
		return prev, false, err
	}
	if ev.Type != adapterv1.EventMemberJoin {
		member, err := tx.GetMember(ctx, roomID, ev.Sender)
		if errors.Is(err, store.ErrNotFound) || (err == nil && !member.Active) {
			return protocol.Event{}, false, protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "%s is not a member of %s", ev.Sender, roomID)
		}
		if err != nil {
			return protocol.Event{}, false, err
		}
		if mutedNow(member, now) && ev.Type != adapterv1.EventMemberLeave && ev.Type != adapterv1.EventRoomUnfederated && ev.Type != adapterv1.EventReadAdvance {
			return protocol.Event{}, false, protocol.Errorf(http.StatusForbidden, protocol.CodeSenderMuted, false, "%s is muted", ev.Sender)
		}
	}
	return e.sequence(ctx, tx, room, ev, now)
}

// submitStep 由镜像方把本地事件提交给持有方 owner：同一房间按入队顺序，某房间退避不影响其他房间。
// 对端声明 core.batch_submit 时合并成一个请求，否则逐条提交。
func (e *Engine) submitStep(ctx context.Context, owner string) bool {
	if e.isBlocked(ctx, store.BlockKindServer, owner) {
		return false
	}
	var items []store.SubmitItem
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		items, err = tx.ListDueSubmits(ctx, owner, e.now(), protocol.MaxSubmitBatch)
		return err
	}); err != nil {
		e.log.Error("read submit queue", "owner", owner, "error", err)
		return false
	}
	if len(items) == 0 {
		return false
	}
	var (
		batch = items[:0:0]
		evs   []protocol.Event
		size  int
	)
	for _, item := range items {
		if size += len(item.Body); len(batch) > 0 && size > maxBatchBytes {
			break
		}
		var ev protocol.Event
		if err := json.Unmarshal(item.Body, &ev); err != nil {
			e.log.Error("corrupt submit item", "event", item.EventID, "error", err)
			return e.settleSubmits(ctx, owner, []store.SubmitItem{item}, []protocol.Event{{ID: item.EventID, Room: item.RoomID}},
				[]submitOutcome{{err: protocol.Errorf(0, protocol.CodeInvalidRequest, false, "corrupt submit item: %v", err)}})
		}
		batch, evs = append(batch, item), append(evs, ev)
	}

	if len(batch) > 1 && e.peerCapable(ctx, owner, protocol.CapabilityBatchSubmit) {
		outcomes, perr := e.sendSubmitBatch(ctx, owner, evs)
		switch {
		case perr == nil:
			return e.settleSubmits(ctx, owner, batch, evs, outcomes)
		case perr.Retryable:
			e.submitsFailed(ctx, owner, perr)
			return false
		}
		// 批次整体被永久拒绝（对端降级到不支持该端点的版本，或批次过大）：退回逐条提交，由单条结果判定。
		e.log.Warn("batch submit refused, falling back to single submit", "owner", owner, "code", perr.Code, "reason", perr.Message)
	}

	sequenced, err := e.remote.Submit(ctx, owner, batch[0].RoomID, evs[0])
	e.metrics.ObserveSubmit(err == nil)
	if err != nil {
		pe := s2s.AsError(err)
		if pe.Retryable && ownerUnavailable(pe) {
			e.submitsFailed(ctx, owner, pe)
			return false
		}
		return e.settleSubmits(ctx, owner, batch[:1], evs[:1], []submitOutcome{{err: pe}})
	}
	return e.settleSubmits(ctx, owner, batch[:1], evs[:1], []submitOutcome{{event: sequenced}})
}

// ownerUnavailable 判断单条提交的失败是否与房间无关：未得到协议响应、签名问题或对端不可用。
func ownerUnavailable(pe *protocol.Error) bool {
	return pe.Code == protocol.CodeNetwork || pe.Status == http.StatusUnauthorized || pe.Status == http.StatusServiceUnavailable
}

// sendSubmitBatch 发送一个批次并把响应还原为与请求同序的结果；响应与请求对不上时视为可重试错误。
func (e *Engine) sendSubmitBatch(ctx context.Context, owner string, evs []protocol.Event) ([]submitOutcome, *protocol.Error) {
	resp, err := e.remote.SubmitBatch(ctx, owner, evs)
	e.metrics.ObserveSubmit(err == nil)
	if err != nil {
		return nil, s2s.AsError(err)
	}
	if len(resp.Results) != len(evs) {
		return nil, protocol.Errorf(http.StatusOK, protocol.CodeNetwork, true, "batch submit returned %d results for %d events", len(resp.Results), len(evs))
	}
	out := make([]submitOutcome, len(evs))
	for i, r := range resp.Results {
		switch {
		case r.ID != evs[i].ID || (r.Event == nil) == (r.Error == nil):
			return nil, protocol.Errorf(http.StatusOK, protocol.CodeNetwork, true, "malformed batch submit result for %s", evs[i].ID)
		case r.Error != nil:
			pe := protocol.Errorf(http.StatusOK, r.Error.Code, r.Error.Retryable, "%s", r.Error.Message)
			pe.RetryAfter = time.Duration(max(r.Error.RetryAfter, 0)) * time.Second
			out[i].err = pe
		default:
			out[i].event = *r.Event
		}
	}
	return out, nil
}

// submitsFailed 在持有方整体不可用时让其全部房间一起退避，避免逐房间反复撞上同一故障。
func (e *Engine) submitsFailed(ctx context.Context, owner string, pe *protocol.Error) {
	now := e.now()
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		heads, err := tx.ListSubmitHeads(ctx, owner)
		if err != nil {
			return err
		}
		attempts := 0
		for _, h := range heads {
			attempts = max(attempts, h.Attempts)
		}
		next := now.Add(e.retryDelay(attempts+1, pe.RetryAfter))
		for _, h := range heads {
			h.Attempts, h.NextAttemptAt, h.LastError = attempts+1, next, pe.Error()
			if err := tx.UpdateSubmit(ctx, h); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		e.log.Error("persist submit retry", "owner", owner, "error", err)
	}
	e.log.Warn("submit failed, will retry", "owner", owner, "code", pe.Code, "error", pe.Message)
}

// settleSubmits 落实一组提交结果：成功的出队并落库，永久拒绝的进入死信并回传站点，可重试的按房间退避。
func (e *Engine) settleSubmits(ctx context.Context, owner string, items []store.SubmitItem, evs []protocol.Event, outcomes []submitOutcome) bool {
	now := e.now()
	for i, o := range outcomes {
		if o.err != nil && !o.err.Retryable {
			e.log.Warn("submit rejected by owner, moved to dead letters", "owner", owner, "event", items[i].EventID, "code", o.err.Code, "reason", o.err.Message)
			e.notifySiteRejection(ctx, items[i].RoomID, "", evs[i].TxnID, items[i].EventID, o.err.Code, o.err.Message)
		}
	}
	var (
		progressed, stored bool
		backfill           map[string]bool
	)
	err := e.store.Update(ctx, func(tx store.Tx) error {
		progressed, stored, backfill = false, false, map[string]bool{}
		waiting := map[string]bool{}
		for i, item := range items {
			o := outcomes[i]
			if waiting[item.RoomID] {
				continue // 同一房间排在可重试失败之后：留在队列中，保持顺序。
			}
			if o.err != nil && o.err.Retryable {
				waiting[item.RoomID] = true
				item.Attempts++
				item.NextAttemptAt, item.LastError = now.Add(e.retryDelay(item.Attempts, o.err.RetryAfter)), o.err.Error()
				if err := tx.UpdateSubmit(ctx, item); err != nil {
					return err
				}
				e.log.Warn("submit failed, will retry", "owner", owner, "event", item.EventID, "code", o.err.Code, "error", o.err.Message)
				if o.err.Code == protocol.CodeRoomMoved {
					// 归属已移交而本站尚未收到移交事件：补发到该事件后，队列会改投新持有方。
					if room, err := tx.GetRoom(ctx, item.RoomID); err == nil && room.Role == store.RoleMirror && room.OwnerDomain == owner {
						room.BackfillNeeded, room.BackfillNextAt, room.UpdatedAt = true, time.Time{}, now
						if err := tx.UpdateRoom(ctx, room); err != nil {
							return err
						}
						backfill[room.OwnerDomain] = true
					}
				}
				continue
			}
			progressed = true
			if o.err != nil {
				if err := deadLetter(ctx, tx, now, store.DeadLetter{Kind: "submit", RoomID: item.RoomID, EventID: item.EventID, Peer: owner, Code: o.err.Code, Message: o.err.Message, Body: item.Body}); err != nil {
					return err
				}
			}
			if err := tx.DeleteSubmit(ctx, item.ID); err != nil || o.err != nil {
				if err != nil {
					return err
				}
				continue
			}
			if owner == e.domain {
				stored = true // 本站已接任并直接定序，事件就在日志中。
				continue
			}
			// 持有方的响应就是定序后的事件：立即按投递路径落库，回声确认无需等待持有方广播。
			// 定序结果与提交不符或畸形时只出队、不落库：该事件仍会经持有方投递或补发到达，并在那里统一处理。
			if o.event.ID != evs[i].ID || o.event.Room != item.RoomID || protocol.ValidateEnvelope(o.event, true) != nil {
				e.log.Error("owner returned an unusable sequenced event", "owner", owner, "sent", evs[i].ID, "got", o.event.ID)
				continue
			}
			rejection, err := e.storeRemoteEvent(ctx, tx, owner, o.event, now)
			if err != nil {
				return err
			}
			if rejection != nil {
				e.log.Warn("sequenced submit not stored", "event", o.event.ID, "code", rejection.Code, "reason", rejection.Message)
			}
			stored = true
			if room, err := tx.GetRoom(ctx, item.RoomID); err == nil && room.BackfillNeeded {
				backfill[room.OwnerDomain] = true
			}
		}
		return nil
	})
	if err != nil {
		e.log.Error("persist submit results", "owner", owner, "error", err)
		return false
	}
	if stored {
		e.wakeApply()
	}
	for server := range backfill {
		e.wakeBackfill(server)
	}
	return progressed
}
