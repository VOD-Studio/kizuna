package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const outboxCursorKey = "outbox_cursor"

// permanentError 表示本地事件无法处理且重试无益，应写入死信并推进游标。
type permanentError struct {
	code string
	msg  string
}

func (p *permanentError) Error() string { return p.code + ": " + p.msg }

func permanent(code, format string, args ...any) error {
	return &permanentError{code: code, msg: fmt.Sprintf(format, args...)}
}

// outboxWaker 让推送路径打断正在进行的长轮询，使边车立即重新拉取。
type outboxWaker struct {
	mu      sync.Mutex
	cancel  context.CancelFunc
	pending bool
}

// WakeOutbox 由推送路径调用：只唤醒拉取，不直接处理推送内容。
// 推送事件可能乱序到达（站点并发推送），而发件箱事件之间有因果顺序（先开启联邦、后发消息），
// 因此一律按游标顺序经拉取处理；推送只用来消除长轮询的等待延迟。
func (e *Engine) WakeOutbox() {
	e.waker.mu.Lock()
	defer e.waker.mu.Unlock()
	e.waker.pending = true
	if e.waker.cancel != nil {
		e.waker.cancel()
	}
}

// runOutbox 长轮询拉取站点发件箱，逐条处理后持久化游标；处理失败时退避并重试同一批次。
func (e *Engine) runOutbox(ctx context.Context) {
	attempts := 0
	for ctx.Err() == nil {
		var cursor string
		if err := e.store.View(ctx, func(tx store.Tx) error {
			var err error
			cursor, _, err = tx.GetKV(ctx, outboxCursorKey)
			return err
		}); err != nil {
			e.log.Error("read outbox cursor", "error", err)
		}

		e.waker.mu.Lock()
		wait := e.wait
		if e.waker.pending {
			wait, e.waker.pending = 0, false
		}
		pctx, cancel := context.WithCancel(ctx)
		e.waker.cancel = cancel
		e.waker.mu.Unlock()
		resp, err := e.site.PollOutbox(pctx, cursor, 100, wait)
		e.waker.mu.Lock()
		e.waker.cancel = nil
		e.waker.mu.Unlock()
		woken := err != nil && pctx.Err() != nil && ctx.Err() == nil
		cancel()
		if woken {
			continue
		}

		if err == nil {
			err = e.handleLocalEvents(ctx, resp.Events)
		}
		if err == nil && resp.NextCursor != cursor {
			err = e.store.Update(ctx, func(tx store.Tx) error { return tx.SetKV(ctx, outboxCursorKey, resp.NextCursor) })
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			attempts++
			delay := e.backoff(attempts)
			e.log.Warn("outbox processing failed, retrying", "error", err, "retry_in", delay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			continue
		}
		attempts = 0
	}
}

// handleLocalEvents 按游标顺序处理一批发件箱事件；遇到可重试错误时停止，后续事件留待重试，保持顺序。
// 每个事件按 event_id 去重，同一批次重试时已处理的事件不会重复生效。
func (e *Engine) handleLocalEvents(ctx context.Context, events []adapterv1.OutboxEvent) error {
	for _, ev := range events {
		err := e.handleLocal(ctx, ev)
		var perm *permanentError
		if errors.As(err, &perm) {
			e.log.Warn("outbox event moved to dead letters", "event", ev.EventID, "type", ev.EventType, "code", perm.code, "reason", perm.msg)
			e.notifySiteRejection(ctx, ev.FederationRoomID, ev.LocalRoomID, ev.TxnID, ev.EventID, perm.code, perm.msg)
			err = e.store.Update(ctx, func(tx store.Tx) error {
				if first, err := tx.MarkOutboxSeen(ctx, ev.EventID, e.now()); err != nil || !first {
					return err
				}
				return deadLetter(ctx, tx, e.now(), store.DeadLetter{Kind: "outbox", RoomID: ev.FederationRoomID, EventID: ev.EventID, Code: perm.code, Message: perm.msg, Body: mustJSON(ev)})
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) handleLocal(ctx context.Context, ev adapterv1.OutboxEvent) error {
	if ev.EventID == "" {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "event_id is required")
	}
	// 去重在各处理函数的写事务内由 MarkOutboxSeen 保证。
	switch ev.EventType {
	case adapterv1.EventRoomFederated:
		return e.localRoomFederated(ctx, ev)
	case adapterv1.EventRoomUnfederated:
		return e.localUnfederate(ctx, ev)
	case adapterv1.EventRoomInvite, adapterv1.EventMemberJoin, adapterv1.EventMemberLeave:
		return e.localMembership(ctx, ev)
	case adapterv1.EventRoomUpdate, adapterv1.EventRoomAccess, adapterv1.EventRoomPins:
		return e.localRoomSnapshot(ctx, ev)
	case adapterv1.EventRoomKnockDecision:
		return e.localKnockDecision(ctx, ev)
	case adapterv1.EventMemberKick, adapterv1.EventMemberMute, adapterv1.EventMemberRole, adapterv1.EventRoomInviteRevoke:
		return e.localGovernance(ctx, ev)
	case adapterv1.EventRoomTransfer:
		return e.localTransfer(ctx, ev)
	case adapterv1.EventRoomContinue:
		return e.localContinue(ctx, ev)
	case adapterv1.EventRoomTombstone:
		return e.localTombstone(ctx, ev)
	case adapterv1.EventDMOpen:
		return e.localDMOpen(ctx, ev)
	case adapterv1.EventReadAdvance:
		return e.localReadAdvance(ctx, ev)
	case adapterv1.EventEphemeralTyping, adapterv1.EventEphemeralPresence, adapterv1.EventEphemeralDraft:
		return e.localEphemeral(ctx, ev)
	case adapterv1.EventUserProfile, adapterv1.EventUserDeleted:
		return e.localUserLifecycle(ctx, ev)
	case adapterv1.EventExtCardAnswer:
		return e.localCardAnswer(ctx, ev)
	case adapterv1.EventExtPollCreate, adapterv1.EventExtPollClose:
		// 投票创建与截止由持有方本地发件箱发出；镜像方提交会被持有方拒绝。
		return e.localMessage(ctx, ev)
	}
	if info, known := protocol.Lookup(ev.EventType); known && !submittable(ev.EventType) {
		return permanent(string(adapterv1.ErrorCodeCapabilityUnsupported), "event type %s (%s) is not supported by this sidecar version", ev.EventType, info.Capability)
	}
	if !protocol.ValidType(ev.EventType) {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid event type %q", ev.EventType)
	}
	return e.localMessage(ctx, ev)
}

// localUser 把本地用户 ID 转换为联邦地址（ADR-0007）。
func (e *Engine) localUser(localUserID string) (string, error) {
	if !fedid.ValidName(localUserID) {
		return "", permanent(string(adapterv1.ErrorCodeInvalidRequest), "local user id %q cannot be used as a federation name", localUserID)
	}
	return fedid.User(localUserID, e.domain), nil
}

// localRoom 按发件箱事件定位已联邦的房间。
func (e *Engine) localRoom(ctx context.Context, tx store.Tx, ev adapterv1.OutboxEvent) (store.Room, error) {
	roomID := ev.FederationRoomID
	if roomID == "" {
		var err error
		roomID, err = tx.GetRoomIDByLocal(ctx, ev.LocalRoomID)
		if errors.Is(err, store.ErrNotFound) {
			return store.Room{}, permanent(string(adapterv1.ErrorCodeNotFound), "local room %s is not federated", ev.LocalRoomID)
		}
		if err != nil {
			return store.Room{}, err
		}
	}
	room, err := tx.GetRoom(ctx, roomID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Room{}, permanent(string(adapterv1.ErrorCodeNotFound), "federated room %s is unknown to this sidecar", roomID)
	}
	if err != nil {
		return store.Room{}, err
	}
	if room.State == store.RoomArchived {
		return store.Room{}, permanent(string(adapterv1.ErrorCodeRoomArchived), "room %s is archived", roomID)
	}
	return room, nil
}

// localRoomID 返回发件箱事件所属的联邦房间 ID；未知时为空。
func (e *Engine) localRoomID(ctx context.Context, ev adapterv1.OutboxEvent) string {
	id := ev.FederationRoomID
	if id == "" {
		_ = e.store.View(ctx, func(tx store.Tx) error {
			id, _ = tx.GetRoomIDByLocal(ctx, ev.LocalRoomID)
			return nil
		})
	}
	return id
}

func (e *Engine) localRoomFederated(ctx context.Context, ev adapterv1.OutboxEvent) error {
	var p adapterv1.RoomFederatedPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid room.federated payload: %v", err)
	}
	if p.Role != adapterv1.FederationRoleOwner {
		// 镜像房间由边车经 PUT /mirror-rooms 建立，站点侧的 mirror 绑定无需处理。
		return e.markSeen(ctx, ev.EventID)
	}
	known := false
	if err := e.store.View(ctx, func(tx store.Tx) error {
		_, err := tx.GetRoom(ctx, p.FederationRoomID)
		if known = err == nil; errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	if known {
		// 归属移交到本站后由边车切换角色产生的回声：房间状态以边车为准。
		return e.store.Update(ctx, func(tx store.Tx) error {
			if first, err := tx.MarkOutboxSeen(ctx, ev.EventID, e.now()); err != nil || !first {
				return err
			}
			return tx.SetRoomMapping(ctx, p.FederationRoomID, ev.LocalRoomID)
		})
	}
	if _, creator, err := fedid.ParseULIDRef(p.FederationRoomID); err != nil || creator != e.domain || p.OwnerDomain != e.domain {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "room %s is not owned by %s", p.FederationRoomID, e.domain)
	}
	info, err := e.site.GetRoom(ctx, ev.LocalRoomID)
	if err != nil {
		return siteError(err)
	}
	members, err := e.site.ListRoomMembers(ctx, ev.LocalRoomID)
	if err != nil {
		return siteError(err)
	}
	now := e.now()
	return e.store.Update(ctx, func(tx store.Tx) error {
		if first, err := tx.MarkOutboxSeen(ctx, ev.EventID, now); err != nil || !first {
			return err
		}
		if err := tx.SetRoomMapping(ctx, p.FederationRoomID, ev.LocalRoomID); err != nil {
			return err
		}
		if _, err := tx.GetRoom(ctx, p.FederationRoomID); err == nil {
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		kind := string(info.Kind)
		if kind == "" {
			kind = string(adapterv1.RoomKindGroup)
		}
		avatarMediaID := ""
		if info.AvatarMediaID != "" {
			if q, qerr := e.qualifyMediaID(info.AvatarMediaID); qerr == nil {
				avatarMediaID = q
			}
		}
		joinRule := string(adapterv1.JoinRuleInvite)
		listed, botAdmission := false, false
		if info.Access != nil {
			if validJoinRule(info.Access.JoinRule) {
				joinRule = string(info.Access.JoinRule)
			}
			listed = info.Access.Listed
			botAdmission = info.Access.BotAdmission
		}
		if err := tx.InsertRoom(ctx, store.Room{
			ID: p.FederationRoomID, Role: store.RoleOwner, OwnerDomain: e.domain, Kind: kind,
			Name: info.Name, Topic: info.Topic, AvatarMediaID: avatarMediaID,
			JoinRule: joinRule, Listed: listed, BotAdmission: botAdmission,
			State: store.RoomActive, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := e.importLocalMembers(ctx, tx, p.FederationRoomID, members.Items); err != nil {
			return err
		}
		e.log.Info("room federated", "room", p.FederationRoomID, "local_room", ev.LocalRoomID, "members", len(members.Items))
		return nil
	})
}

// importLocalMembers 登记站点房间中的活跃本地成员。
func (e *Engine) importLocalMembers(ctx context.Context, tx store.Tx, roomID string, members []adapterv1.RoomMember) error {
	for _, m := range members {
		if !m.Active || m.IsShadow || !fedid.ValidName(m.LocalUserID) {
			continue
		}
		role := string(m.Role)
		if role == "" {
			role = string(adapterv1.MemberRoleMember)
		}
		if err := tx.UpsertMember(ctx, store.Member{
			RoomID: roomID, UserID: fedid.User(m.LocalUserID, e.domain),
			Domain: e.domain, Role: role, IsBot: m.IsBot, Active: true,
		}); err != nil {
			return err
		}
	}
	return nil
}

// localMembership 把本地邀请、加入与离开转换为联邦事件。
func (e *Engine) localMembership(ctx context.Context, ev adapterv1.OutboxEvent) error {
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	out := protocol.Event{Type: ev.EventType, Sender: actor, TxnID: ev.TxnID, FallbackText: ev.FallbackText}
	switch ev.EventType {
	case adapterv1.EventRoomInvite:
		var p adapterv1.RoomInvitePayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid invite payload: %v", err)
		}
		if _, _, err := fedid.ParseUser(p.TargetFederationID); err != nil {
			return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid invite target %q", p.TargetFederationID)
		}
		if perr := e.checkMovedRoomGuest(ctx, e.localRoomID(ctx, ev), p.TargetFederationID); perr != nil {
			return permanent(perr.Code, "%s", perr.Message)
		}
		targetIsBot := e.resolveIsBot(ctx, p.TargetFederationID)
		out.Content = mustJSON(protocol.InviteContent{Target: p.TargetFederationID, TargetIsBot: targetIsBot, Role: string(adapterv1.MemberRoleMember), Members: []protocol.MemberEntry{}})
	case adapterv1.EventMemberJoin, adapterv1.EventMemberLeave:
		var p adapterv1.MemberChangePayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid member payload: %v", err)
		}
		target, err := e.localUser(p.TargetLocalUserID)
		if err != nil {
			return err
		}
		targetIsBot := false
		if ev.EventType == adapterv1.EventMemberJoin {
			targetIsBot = e.resolveIsBot(ctx, target)
		}
		switch {
		case ev.EventType == adapterv1.EventMemberJoin && target != actor:
			// 本地用户把另一位本地用户拉入群：按邀请处理（ADR-0007）。
			out.Type = adapterv1.EventRoomInvite
			out.Content = mustJSON(protocol.InviteContent{Target: target, TargetIsBot: targetIsBot, Role: string(adapterv1.MemberRoleMember), Members: []protocol.MemberEntry{}})
		case ev.EventType == adapterv1.EventMemberLeave && target != actor:
			return permanent(string(adapterv1.ErrorCodeCapabilityUnsupported), "removing other members requires core.governance")
		default:
			out.Content = mustJSON(protocol.MemberContent{Target: target, Role: string(p.Role), IsBot: targetIsBot})
		}
	}
	if strings.TrimSpace(out.FallbackText) == "" {
		out.FallbackText = defaultFallback(out)
	}
	return e.emitLocal(ctx, ev, out)
}

func defaultFallback(ev protocol.Event) string {
	switch ev.Type {
	case adapterv1.EventRoomInvite:
		var c protocol.InviteContent
		_ = json.Unmarshal(ev.Content, &c)
		return ev.Sender + " 邀请 " + c.Target + " 加入群聊"
	case adapterv1.EventMemberJoin:
		return ev.Sender + " 加入了群聊"
	case adapterv1.EventMemberLeave:
		return ev.Sender + " 离开了群聊"
	}
	return ev.Type
}

// localMessage 转换本地消息类事件（含未知扩展类型）。
func (e *Engine) localMessage(ctx context.Context, ev adapterv1.OutboxEvent) error {
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ev.FallbackText) == "" {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "fallback_text is required")
	}
	content, err := e.prepareOutboundContent(ev.EventType, ev.Payload)
	if err != nil {
		return err
	}
	return e.emitLocal(ctx, ev, protocol.Event{
		Type: ev.EventType, Sender: actor, TxnID: ev.TxnID, Content: content, FallbackText: ev.FallbackText,
	})
}

// emitLocal 为本地事件分配事件 ID：持有方直接定序，镜像方写入提交队列。两者与去重标记在同一事务内完成。
func (e *Engine) emitLocal(ctx context.Context, src adapterv1.OutboxEvent, out protocol.Event) error {
	now := e.now()
	out.ID = fedid.NewEventID(e.domain, now)
	out.OriginTS = src.OccurredAt.UnixMilli()
	if out.OriginTS <= 0 {
		out.OriginTS = now.UnixMilli()
	}
	var (
		room    store.Room
		servers []store.RoomServer
		created bool
	)
	err := e.store.Update(ctx, func(tx store.Tx) error {
		if first, err := tx.MarkOutboxSeen(ctx, src.EventID, now); err != nil || !first {
			return err
		}
		var err error
		if room, err = e.localRoom(ctx, tx, src); err != nil {
			return err
		}
		out.Room = room.ID
		if perr := protocol.ValidateEnvelope(out, true); perr != nil {
			return permanent(perr.Code, "%s", perr.Message)
		}
		if room.Role == store.RoleMirror {
			created = true
			return tx.EnqueueSubmit(ctx, store.SubmitItem{RoomID: room.ID, Owner: room.OwnerDomain, EventID: out.ID, Body: out.Marshal(), CreatedAt: now})
		}
		if _, created, err = e.sequence(ctx, tx, room, out, now); err != nil {
			var pe *protocol.Error
			if errors.As(err, &pe) {
				return permanent(pe.Code, "%s", pe.Message)
			}
			return err
		}
		servers, err = tx.ListRoomServers(ctx, room.ID)
		return err
	})
	var perm *permanentError
	if errors.As(err, &perm) {
		// 永久错误时事务已回滚，去重标记与死信由调用方在新事务内写入。
		return err
	}
	if err != nil || !created {
		return err
	}
	if out.TxnID != "" {
		e.drafts.clearOutbound(room.ID, out.Sender, out.TxnID)
	}
	if room.Role == store.RoleMirror {
		e.wakeSubmit(room.OwnerDomain)
		return nil
	}
	e.wakeApply()
	for _, rs := range servers {
		e.wakeDeliver(rs.Server)
	}
	return nil
}

func (e *Engine) markSeen(ctx context.Context, eventID string) error {
	return e.store.Update(ctx, func(tx store.Tx) error {
		_, err := tx.MarkOutboxSeen(ctx, eventID, e.now())
		return err
	})
}

// siteError 把站点错误分类为可重试错误或永久错误。
func siteError(err error) error {
	if site.IsRetryable(err) {
		return err
	}
	return permanent("SITE_REJECTED", "%v", err)
}
