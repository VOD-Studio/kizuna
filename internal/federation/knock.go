package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	knockBatch = 50
	// knockGrace 是申请方在过期时间之后继续等待持有方结果的时长；持有方长期不可达时由申请方自行判定过期。
	knockGrace = 24 * time.Hour
	// knockRetention 是已有终态的申请的保留时长，用于对重复审批与重复通知幂等响应。
	knockRetention = 30 * 24 * time.Hour
)

// KnockTicket 是本站用户提交入群申请的结果。
type KnockTicket struct {
	// KnockID 是申请的联邦 ID，由持有方生成。
	KnockID string `json:"knock_id"`
	// FederationRoomID 是申请加入的联邦房间 ID。
	FederationRoomID string `json:"federation_room_id"`
	// OwnerDomain 是当前持有方域名。
	OwnerDomain string `json:"owner_domain"`
	// Status 恒为 pending。
	Status string `json:"status"`
	// CreatedAt 是申请提交时间；重复提交返回首次提交的时间。
	CreatedAt time.Time `json:"created_at"`
	// ExpiresAt 是申请过期时间。
	ExpiresAt time.Time `json:"expires_at"`
}

// SubmitKnock 让本站用户向对端 join_rule 为 knock 的房间提交入群申请（ADR-0015）。
func (e *Engine) SubmitKnock(ctx context.Context, actorLocalUserID, roomID, owner, reason string) (KnockTicket, *protocol.Error) {
	if len(reason) > protocol.MaxKnockReasonBytes {
		return KnockTicket{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "reason exceeds %d bytes", protocol.MaxKnockReasonBytes)
	}
	user, owner, perr := e.resolveApplicant(ctx, actorLocalUserID, roomID, owner)
	if perr != nil {
		return KnockTicket{}, perr
	}
	req := protocol.KnockRequest{User: fedid.User(actorLocalUserID, e.domain), DisplayName: truncateUTF8(user.DisplayName, protocol.MaxKnockNameBytes), IsBot: user.IsBot, Reason: reason}
	var resp protocol.KnockResponse
	owner, perr = e.followOwner(ctx, roomID, owner, func(owner string) error {
		var err error
		resp, err = e.remote.Knock(ctx, owner, roomID, req)
		return err
	})
	if perr != nil {
		return KnockTicket{}, perr
	}
	if _, domain, err := fedid.ParseULIDRef(resp.KnockID); err != nil || domain != owner || resp.Status != protocol.KnockPending || resp.ExpiresAt.IsZero() {
		return KnockTicket{}, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "owner %s returned an unusable knock", owner)
	}
	now := e.now()
	k := store.Knock{
		Direction: store.KnockOut, ID: resp.KnockID, RoomID: roomID, Peer: owner, UserID: req.User, DisplayName: req.DisplayName, IsBot: req.IsBot, Reason: reason,
		Status: protocol.KnockPending, CreatedAt: resp.CreatedAt, ExpiresAt: resp.ExpiresAt, UpdatedAt: now,
	}
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		if _, err := tx.GetKnock(ctx, store.KnockOut, k.ID); err == nil || !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if prev, err := tx.GetPendingKnock(ctx, store.KnockOut, roomID, k.UserID); err == nil {
			// 持有方已不再保留上一份申请，它的结果通知尚未到达：先按过期了结。
			if err := settleKnock(ctx, tx, prev, protocol.KnockExpired, "", true, now); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.UpsertKnock(ctx, k)
	}); err != nil {
		return KnockTicket{}, e.protocolError(err, "knock")
	}
	return KnockTicket{KnockID: k.ID, FederationRoomID: roomID, OwnerDomain: owner, Status: k.Status, CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt}, nil
}

// Knock 实现持有方的入群申请端点：同一用户对同一房间只保留一份待审申请，重复提交返回原申请。
func (e *Engine) Knock(ctx context.Context, origin, roomID string, req protocol.KnockRequest) (protocol.KnockResponse, *protocol.Error) {
	deny := func(format string, args ...any) *protocol.Error {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, format, args...)
	}
	if _, domain, err := fedid.ParseUser(req.User); err != nil || len(req.DisplayName) > protocol.MaxKnockNameBytes || len(req.Reason) > protocol.MaxKnockReasonBytes {
		return protocol.KnockResponse{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid knock request")
	} else if domain != origin {
		return protocol.KnockResponse{}, deny("servers may only knock for their own users")
	}
	if kind, blocked := e.blockedKind(ctx, req.User, origin); blocked {
		e.metrics.ObserveBlocked(kind)
		return protocol.KnockResponse{}, deny("applicant is blocked")
	}
	if ok, wait := e.userSubmitLimiter.Allow(req.User); !ok {
		e.metrics.ObserveRateLimited(s2s.GroupUserSubmit)
		pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, true, "user %s submit rate limit exceeded", req.User)
		pe.RetryAfter = wait
		return protocol.KnockResponse{}, pe
	}

	now := e.now().Truncate(time.Millisecond)
	var k store.Knock
	err := e.store.Update(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, roomID)
		switch {
		case errors.Is(err, store.ErrNotFound) || (err == nil && room.Role != store.RoleOwner):
			return e.notOwned(ctx, tx, roomID)
		case err != nil:
			return err
		case room.State == store.RoomArchived:
			return protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is archived", roomID)
		case room.Kind == string(adapterv1.RoomKindDirect) || room.JoinRule != string(adapterv1.JoinRuleKnock):
			return deny("room %s does not accept knocks", roomID)
		case req.IsBot && !room.BotAdmission:
			return deny("room %s does not admit bot members", roomID)
		}
		if m, err := tx.GetMember(ctx, roomID, req.User); err == nil && m.Active {
			return deny("%s is already a member", req.User)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if k, err = tx.GetPendingKnock(ctx, store.KnockIn, roomID, req.User); err == nil {
			if now.Before(k.ExpiresAt) {
				return nil
			}
			if err := settleKnock(ctx, tx, k, protocol.KnockExpired, "", true, now); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		k = store.Knock{
			Direction: store.KnockIn, ID: fedid.NewEventID(e.domain, now), RoomID: roomID, Peer: origin, UserID: req.User,
			DisplayName: req.DisplayName, IsBot: req.IsBot, Reason: req.Reason, Status: protocol.KnockPending,
			CreatedAt: now, ExpiresAt: now.Add(e.knockTTL), UpdatedAt: now, Notify: true,
		}
		return tx.UpsertKnock(ctx, k)
	})
	if err != nil {
		return protocol.KnockResponse{}, e.roomError(ctx, err, roomID, "knock")
	}
	notify(e.knockWake)
	return protocol.KnockResponse{KnockID: k.ID, Status: k.Status, CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt}, nil
}

// KnockResult 实现申请方的结果通知端点；重复通知幂等。
func (e *Engine) KnockResult(ctx context.Context, origin string, req protocol.KnockResult) *protocol.Error {
	if (req.Status != protocol.KnockRejected && req.Status != protocol.KnockExpired) || len(req.Reason) > protocol.MaxKnockReasonBytes {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid knock result")
	}
	err := e.store.Update(ctx, func(tx store.Tx) error {
		k, err := tx.GetKnock(ctx, store.KnockOut, req.KnockID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (k.Peer != origin || k.RoomID != req.Room || k.UserID != req.User)) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeKnockNotFound, false, "knock %s is unknown", req.KnockID)
		}
		if err != nil || k.Status != protocol.KnockPending {
			return err
		}
		return settleKnock(ctx, tx, k, req.Status, req.Reason, true, e.now())
	})
	if err != nil {
		return e.protocolError(err, "knock result")
	}
	notify(e.knockWake)
	return nil
}

// settleKnock 把待审申请置为终态；notify 表示需要通知另一方。
func settleKnock(ctx context.Context, tx store.Tx, k store.Knock, status, reason string, notify bool, now time.Time) error {
	k.Status, k.ResultReason, k.UpdatedAt = status, reason, now
	k.Notify, k.Attempts, k.NextAttemptAt = notify, 0, time.Time{}
	return tx.UpsertKnock(ctx, k)
}

// approvePendingKnocks 在用户成为成员后把其待审申请视为已批准：成员变更本身就是通知。
func approvePendingKnocks(ctx context.Context, tx store.Tx, roomID, user string, now time.Time) error {
	for _, dir := range []store.KnockDirection{store.KnockIn, store.KnockOut} {
		k, err := tx.GetPendingKnock(ctx, dir, roomID, user)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := settleKnock(ctx, tx, k, protocol.KnockApproved, "", false, now); err != nil {
			return err
		}
	}
	return nil
}

// localKnockDecision 处理持有方站点的审批结果：批准即定序普通邀请，拒绝则通知申请方，不占用房间序号。
func (e *Engine) localKnockDecision(ctx context.Context, ev adapterv1.OutboxEvent) error {
	var p adapterv1.RoomKnockDecisionPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil || p.KnockID == "" ||
		(p.Decision != adapterv1.KnockDecisionApprove && p.Decision != adapterv1.KnockDecisionReject) || len(p.Reason) > protocol.MaxKnockReasonBytes {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid knock decision payload")
	}
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	var (
		k    store.Knock
		room store.Room
	)
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		if room, err = e.localRoom(ctx, tx, ev); err != nil {
			return err
		}
		if room.Role != store.RoleOwner {
			return permanent(string(adapterv1.ErrorCodeForbidden), "knocks are decided on the owning site")
		}
		if m, err := tx.GetMember(ctx, room.ID, actor); err != nil || !m.Active || !isRoomAdmin(m.Role) {
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			return permanent(string(adapterv1.ErrorCodeForbidden), "%s lacks room admin permissions", actor)
		}
		if k, err = tx.GetKnock(ctx, store.KnockIn, p.KnockID); errors.Is(err, store.ErrNotFound) || (err == nil && k.RoomID != room.ID) {
			return permanent(string(adapterv1.ErrorCodeNotFound), "knock %s not found in room %s", p.KnockID, room.ID)
		}
		return err
	}); err != nil {
		return err
	}
	if k.Status != protocol.KnockPending {
		decided := map[adapterv1.KnockDecision]string{adapterv1.KnockDecisionApprove: protocol.KnockApproved, adapterv1.KnockDecisionReject: protocol.KnockRejected}
		if k.Status == decided[p.Decision] {
			return e.markSeen(ctx, ev.EventID)
		}
		return permanent(string(adapterv1.ErrorCodeConflict), "knock %s is already %s", k.ID, k.Status)
	}

	if p.Decision == adapterv1.KnockDecisionApprove {
		out := protocol.Event{Type: adapterv1.EventRoomInvite, Sender: actor, TxnID: ev.TxnID}
		out.Content = mustJSON(protocol.InviteContent{Target: k.UserID, TargetIsBot: k.IsBot || e.resolveIsBot(ctx, k.UserID), Role: string(adapterv1.MemberRoleMember), Members: []protocol.MemberEntry{}})
		out.FallbackText = defaultFallback(out)
		// 申请由定序邀请时的 approvePendingKnocks 在同一事务内置为已批准。
		return e.emitLocal(ctx, ev, out)
	}
	now := e.now()
	err = e.store.Update(ctx, func(tx store.Tx) error {
		if first, err := tx.MarkOutboxSeen(ctx, ev.EventID, now); err != nil || !first {
			return err
		}
		cur, err := tx.GetKnock(ctx, store.KnockIn, k.ID)
		if err != nil {
			return err
		}
		if cur.Status != protocol.KnockPending {
			return permanent(string(adapterv1.ErrorCodeConflict), "knock %s is already %s", k.ID, cur.Status)
		}
		return settleKnock(ctx, tx, cur, protocol.KnockRejected, p.Reason, true, now)
	})
	if err == nil {
		notify(e.knockWake)
	}
	return err
}

// knockStep 处理到期申请并发送待发通知：待审申请推送给本地站点，拒绝与过期通知申请方服务器或申请方站点。
func (e *Engine) knockStep(ctx context.Context) bool {
	now := e.now()
	var expired, due []store.Knock
	if err := e.store.View(ctx, func(tx store.Tx) error {
		in, err := tx.ListExpiredKnocks(ctx, store.KnockIn, now, knockBatch)
		if err != nil {
			return err
		}
		out, err := tx.ListExpiredKnocks(ctx, store.KnockOut, now.Add(-knockGrace), knockBatch)
		if err != nil {
			return err
		}
		expired = slices.Concat(in, out)
		due, err = tx.ListKnocksToNotify(ctx, now, knockBatch)
		return err
	}); err != nil {
		e.log.Error("list knocks", "error", err)
		return false
	}
	progressed := false
	if len(expired) > 0 {
		if err := e.store.Update(ctx, func(tx store.Tx) error {
			for _, k := range expired {
				cur, err := tx.GetKnock(ctx, k.Direction, k.ID)
				if err != nil {
					return err
				}
				if cur.Status != protocol.KnockPending {
					continue
				}
				if err := settleKnock(ctx, tx, cur, protocol.KnockExpired, "", true, now); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			e.log.Error("expire knocks", "error", err)
			return false
		}
		progressed = true
	}
	for _, k := range due {
		if e.notifyKnock(ctx, k) {
			progressed = true
		}
	}
	return progressed
}

// notifyKnock 发送一次申请通知并落实结果；返回是否已了结（成功或永久失败）。
func (e *Engine) notifyKnock(ctx context.Context, k store.Knock) bool {
	var (
		err       error
		retryable bool
		wait      time.Duration
	)
	switch {
	case k.Direction == store.KnockIn && k.Status == protocol.KnockPending:
		err = e.pushKnockToSite(ctx, k)
		retryable = site.IsRetryable(err)
	case k.Direction == store.KnockIn:
		err = e.remote.KnockResult(ctx, k.Peer, protocol.KnockResult{KnockID: k.ID, Room: k.RoomID, User: k.UserID, Status: k.Status, Reason: k.ResultReason})
		pe := s2s.AsError(err)
		retryable, wait = pe.Retryable, pe.RetryAfter
	default:
		name, _, _ := fedid.ParseUser(k.UserID)
		err = e.site.PushKnockResult(ctx, adapterv1.KnockResultRequest{
			KnockID: k.ID, FederationRoomID: k.RoomID, ApplicantLocalUserID: name, Status: adapterv1.KnockResultStatus(k.Status), Reason: k.ResultReason,
		})
		retryable = site.IsRetryable(err)
	}
	if ctx.Err() != nil {
		return false
	}
	settled := err == nil || !retryable
	if err != nil {
		e.log.Warn("knock notification failed", "knock", k.ID, "room", k.RoomID, "status", k.Status, "will_retry", retryable, "error", err)
	}
	if uerr := e.store.Update(ctx, func(tx store.Tx) error {
		cur, err := tx.GetKnock(ctx, k.Direction, k.ID)
		if err != nil || cur.Status != k.Status {
			return err // 通知期间状态已变化：新状态有自己的通知。
		}
		if settled {
			cur.Notify = false
		} else {
			cur.Attempts++
			cur.NextAttemptAt = e.now().Add(e.retryDelay(cur.Attempts, wait))
		}
		return tx.UpsertKnock(ctx, cur)
	}); uerr != nil {
		e.log.Error("persist knock notification", "knock", k.ID, "error", uerr)
		return false
	}
	return settled
}

func (e *Engine) pushKnockToSite(ctx context.Context, k store.Knock) error {
	var local string
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		local, err = tx.GetLocalRoomID(ctx, k.RoomID)
		return err
	}); err != nil {
		return err
	}
	return e.site.PushKnock(ctx, local, adapterv1.KnockRequest{
		KnockID: k.ID, ApplicantFederationID: k.UserID, DisplayName: k.DisplayName, IsBot: k.IsBot, Reason: k.Reason, CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt,
	})
}

// purgeKnocks 清理早已了结的申请。
func (e *Engine) purgeKnocks(ctx context.Context) {
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		_, err := tx.DeleteSettledKnocks(ctx, e.now().Add(-knockRetention))
		return err
	}); err != nil {
		e.log.Error("purge settled knocks", "error", err)
	}
}

// truncateUTF8 把 s 截断到最多 limit 字节，不拆开字符。
func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return strings.ToValidUTF8(s[:limit], "")
}
