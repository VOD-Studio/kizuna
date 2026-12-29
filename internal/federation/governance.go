package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// localGovernance 处理持有方管理员发出的踢人、禁言、角色变更与撤销邀请事件。
func (e *Engine) localGovernance(ctx context.Context, ev adapterv1.OutboxEvent) error {
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	fb := ev.FallbackText
	if strings.TrimSpace(fb) == "" {
		fb = ev.EventType
	}
	switch ev.EventType {
	case adapterv1.EventMemberKick, adapterv1.EventMemberMute, adapterv1.EventMemberRole:
		var p adapterv1.GovernanceMemberPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil || p.TargetFederationID == "" {
			return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid governance member payload")
		}
		if _, _, err := fedid.ParseUser(p.TargetFederationID); err != nil {
			return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid governance target %q", p.TargetFederationID)
		}
		return e.emitLocal(ctx, ev, protocol.Event{
			Type: ev.EventType, Sender: actor, TxnID: ev.TxnID, Content: mustJSON(p), FallbackText: fb,
		})
	case adapterv1.EventRoomInviteRevoke:
		var p adapterv1.RoomInviteRevokePayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil || p.TargetFederationID == "" {
			return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid invite revoke payload")
		}
		if _, _, err := fedid.ParseUser(p.TargetFederationID); err != nil {
			return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid revoke target %q", p.TargetFederationID)
		}
		return e.emitLocal(ctx, ev, protocol.Event{
			Type: ev.EventType, Sender: actor, TxnID: ev.TxnID, Content: mustJSON(p), FallbackText: fb,
		})
	default:
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "unsupported governance event %q", ev.EventType)
	}
}

// validateGovernanceOwner 由持有方校验治理事件权限与语义约束。
// asker 非 nil 时已按具体操作复核授权。审批与委托不改变成员身份，也不能用来调整角色。
func (e *Engine) validateGovernanceOwner(ctx context.Context, tx store.Tx, room store.Room, ev *protocol.Event, asker *store.Member) error {
	var (
		actor store.Member
		err   error
	)
	if asker != nil {
		actor = *asker
	} else {
		// 除此之外仅持有方管理员可以执行治理动作；镜像方提交的治理命令一律拒绝。
		if fedid.Domain(ev.Sender) != e.domain {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only owning server admins may execute governance actions")
		}
		actor, err = tx.GetMember(ctx, room.ID, ev.Sender)
	}
	botModeration := asker != nil && (ev.Type == adapterv1.EventMemberKick || ev.Type == adapterv1.EventMemberMute)
	if err != nil || !actor.Active || (!isRoomAdmin(actor.Role) && !botModeration) {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s lacks room admin permissions", ev.Sender)
	}

	switch ev.Type {
	case adapterv1.EventMemberKick, adapterv1.EventMemberMute, adapterv1.EventMemberRole:
		var p adapterv1.GovernanceMemberPayload
		if err := json.Unmarshal(ev.Content, &p); err != nil || p.TargetFederationID == "" {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid governance payload")
		}
		target, err := tx.GetMember(ctx, room.ID, p.TargetFederationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && !target.Active) {
			return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "target %s is not an active member", p.TargetFederationID)
		}
		if err != nil {
			return err
		}
		if !isRoomAdmin(actor.Role) && isRoomAdmin(target.Role) {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "an approved member cannot moderate room administrators")
		}
		if target.Role == string(adapterv1.MemberRoleOwner) && actor.Role != string(adapterv1.MemberRoleOwner) {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "admin cannot moderate room owner")
		}
		if ev.Type == adapterv1.EventMemberRole {
			if p.Role != adapterv1.MemberRoleAdmin && p.Role != adapterv1.MemberRoleMember && p.Role != adapterv1.MemberRoleOwner {
				return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid member role %q", p.Role)
			}
			if actor.Role != string(adapterv1.MemberRoleOwner) {
				return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only room owner may change member roles")
			}
		}
	case adapterv1.EventRoomTombstone:
		c, ok := decodeContent[protocol.TombstoneContent](*ev)
		if !ok || !validTombstone(room.ID, c) {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid tombstone: a successor room other than this one and its owner domain are required")
		}
	case adapterv1.EventRoomInviteRevoke:
		var p adapterv1.RoomInviteRevokePayload
		if err := json.Unmarshal(ev.Content, &p); err != nil || p.TargetFederationID == "" {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid invite revoke payload")
		}
	}
	return nil
}

// applyGovernanceStateEffect 更新成员表与可见窗口（持有方与镜像方共用）。
func (e *Engine) applyGovernanceStateEffect(ctx context.Context, tx store.Tx, room *store.Room, ev protocol.Event) error {
	switch ev.Type {
	case adapterv1.EventMemberKick, adapterv1.EventRoomInviteRevoke:
		var target string
		if ev.Type == adapterv1.EventMemberKick {
			p, ok := decodeContent[adapterv1.GovernanceMemberPayload](ev)
			if !ok {
				return nil
			}
			target = p.TargetFederationID
		} else {
			p, ok := decodeContent[adapterv1.RoomInviteRevokePayload](ev)
			if !ok {
				return nil
			}
			target = p.TargetFederationID
		}
		if target == "" {
			return nil
		}
		m, err := tx.GetMember(ctx, room.ID, target)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		m.Active, m.UpdatedSeq = false, ev.Seq
		if err := tx.UpsertMember(ctx, m); err != nil {
			return err
		}
		domain := fedid.Domain(target)
		remaining, err := activeMembersOf(ctx, tx, room.ID, domain)
		if err != nil || remaining > 0 {
			return err
		}
		switch {
		case room.Role == store.RoleOwner && domain != e.domain:
			return e.closeWindow(ctx, tx, room.ID, domain, ev.Seq)
		case room.Role == store.RoleMirror && domain == e.domain:
			room.State = store.RoomLeft
		}

	case adapterv1.EventMemberMute:
		p, ok := decodeContent[adapterv1.GovernanceMemberPayload](ev)
		if !ok || p.TargetFederationID == "" {
			return nil
		}
		m, err := tx.GetMember(ctx, room.ID, p.TargetFederationID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		m.Muted = p.Muted
		if p.Muted {
			m.MutedUntil = p.MutedUntil
		} else {
			m.MutedUntil = nil
		}
		m.UpdatedSeq = ev.Seq
		return tx.UpsertMember(ctx, m)

	case adapterv1.EventMemberRole:
		p, ok := decodeContent[adapterv1.GovernanceMemberPayload](ev)
		if !ok || p.TargetFederationID == "" || p.Role == "" {
			return nil
		}
		m, err := tx.GetMember(ctx, room.ID, p.TargetFederationID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		m.Role, m.UpdatedSeq = string(p.Role), ev.Seq
		return tx.UpsertMember(ctx, m)

	case adapterv1.EventRoomUnfederated:
		originDomain := ev.Origin()
		if room.Role == store.RoleOwner {
			if originDomain == e.domain {
				// 持有方退出联邦：归档房间，关闭全部参与服务器的可见窗口（投递到此退出事件为止）。
				return archiveRoom(ctx, tx, room, ev.Seq)
			}
			if c, ok := decodeContent[protocol.UnfederateContent](ev); ok && c.Successor != "" {
				// 参与服务器已自行续建：记下供管理员发出墓碑事件时参考，不改变本房间。
				if _, _, err := fedid.ParseULIDRef(c.Successor); err == nil {
					room.Successor = c.Successor
					e.log.Warn("a participant continued this room elsewhere", "room", room.ID, "server", originDomain, "successor", c.Successor)
				}
			}
			// 镜像方退出联邦：只关闭该镜像服务器的可见窗口并停用其成员。
			members, err := tx.ListMembers(ctx, room.ID, true)
			if err != nil {
				return err
			}
			for _, m := range members {
				if m.Domain == originDomain {
					m.Active, m.UpdatedSeq = false, ev.Seq
					if err := tx.UpsertMember(ctx, m); err != nil {
						return err
					}
				}
			}
			// 镜像方已通过 Submit 响应确认退出并归档本地房间，直接推进 DeliveredSeq 至 ev.Seq，避免向已归档镜像回投产生多余死信。
			rs, err := tx.GetRoomServer(ctx, room.ID, originDomain)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			rs.UntilSeq = ev.Seq
			if rs.DeliveredSeq < ev.Seq {
				rs.DeliveredSeq = ev.Seq
			}
			return tx.UpsertRoomServer(ctx, rs)
		}
		// 镜像方收到退出联邦事件（由持有方发起，或本镜像方发起的回声）：归档并清理提交队列。
		if originDomain == room.OwnerDomain || originDomain == e.domain {
			return archiveRoom(ctx, tx, room, ev.Seq)
		}

	case adapterv1.EventRoomTombstone:
		c, ok := decodeContent[protocol.TombstoneContent](ev)
		if !ok || !validTombstone(room.ID, c) || ev.Origin() != room.OwnerDomain {
			e.log.Error("ignored malformed room tombstone", "room", room.ID, "seq", ev.Seq)
			return nil
		}
		room.Successor = c.Successor
		return archiveRoom(ctx, tx, room, ev.Seq)
	}
	return nil
}

// applyGovernanceToSite 将治理事件与退出联邦事件应用到本地站点。
func (e *Engine) applyGovernanceToSite(ctx context.Context, room store.Room, local string, ev protocol.Event) error {
	switch ev.Type {
	case adapterv1.EventMemberKick:
		var p adapterv1.GovernanceMemberPayload
		if err := json.Unmarshal(ev.Content, &p); err != nil {
			return permanent("INVALID_EVENT", "invalid kick content")
		}
		return e.applyMemberFull(ctx, local, p.TargetFederationID, adapterv1.MemberChangeRequest{
			EventFederationID: ev.ID,
			Action:            adapterv1.MemberActionKick,
			ActorFederationID: ev.Sender,
			Reason:            p.Reason,
			Seq:               ev.Seq,
		})
	case adapterv1.EventRoomInviteRevoke:
		var p adapterv1.RoomInviteRevokePayload
		if err := json.Unmarshal(ev.Content, &p); err != nil {
			return permanent("INVALID_EVENT", "invalid invite revoke content")
		}
		return e.applyMemberFull(ctx, local, p.TargetFederationID, adapterv1.MemberChangeRequest{
			EventFederationID: ev.ID,
			Action:            adapterv1.MemberActionKick,
			ActorFederationID: ev.Sender,
			Reason:            p.Reason,
			Seq:               ev.Seq,
		})
	case adapterv1.EventMemberMute:
		var p adapterv1.GovernanceMemberPayload
		if err := json.Unmarshal(ev.Content, &p); err != nil {
			return permanent("INVALID_EVENT", "invalid mute content")
		}
		action := adapterv1.MemberActionUnmute
		if p.Muted {
			action = adapterv1.MemberActionMute
		}
		return e.applyMemberFull(ctx, local, p.TargetFederationID, adapterv1.MemberChangeRequest{
			EventFederationID: ev.ID,
			Action:            action,
			ActorFederationID: ev.Sender,
			MutedUntil:        p.MutedUntil,
			Reason:            p.Reason,
			Seq:               ev.Seq,
		})
	case adapterv1.EventMemberRole:
		var p adapterv1.GovernanceMemberPayload
		if err := json.Unmarshal(ev.Content, &p); err != nil {
			return permanent("INVALID_EVENT", "invalid role content")
		}
		return e.applyMemberFull(ctx, local, p.TargetFederationID, adapterv1.MemberChangeRequest{
			EventFederationID: ev.ID,
			Action:            adapterv1.MemberActionRole,
			ActorFederationID: ev.Sender,
			Role:              p.Role,
			Seq:               ev.Seq,
		})
	case adapterv1.EventRoomUnfederated:
		// 镜像方收到持有方退出联邦事件时，通知本地站点转为只读归档（不带 actor 不回流发件箱）。
		if room.Role == store.RoleMirror {
			_, err := e.site.DisableFederation(ctx, local, "")
			if err != nil && !site.IsStatus(err, http.StatusNotFound) {
				if site.IsRetryable(err) {
					return err
				}
				return permanent("SITE_REJECTED", "%v", err)
			}
		}
		return nil
	}
	return nil
}

func (e *Engine) applyMemberFull(ctx context.Context, local, target string, req adapterv1.MemberChangeRequest) error {
	remote := fedid.Domain(target) != e.domain
	if remote {
		if err := e.ensureShadow(ctx, target); err != nil {
			return err
		}
	}
	_, err := e.site.ApplyMemberChange(ctx, local, target, req)
	if site.IsStatus(err, http.StatusConflict) {
		// 房间已归档等不可变更状态不再重试。
		return nil
	}
	return e.classifyWriteError(ctx, err, target, remote)
}

// localUnfederate 处理站点发件箱中的 kizuna.room.unfederate 事件。
func (e *Engine) localUnfederate(ctx context.Context, ev adapterv1.OutboxEvent) error {
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	now := e.now()
	var (
		room    store.Room
		servers []store.RoomServer
		out     protocol.Event
		notify  bool
	)
	err = e.store.Update(ctx, func(tx store.Tx) error {
		if first, err := tx.MarkOutboxSeen(ctx, ev.EventID, now); err != nil || !first {
			return err
		}
		rid := ev.FederationRoomID
		if rid == "" {
			var err error
			rid, err = tx.GetRoomIDByLocal(ctx, ev.LocalRoomID)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		var err error
		room, err = tx.GetRoom(ctx, rid)
		if errors.Is(err, store.ErrNotFound) || (err == nil && room.State == store.RoomArchived) {
			return nil
		}
		if err != nil {
			return err
		}
		fb := ev.FallbackText
		if strings.TrimSpace(fb) == "" {
			fb = "房间已退出联邦"
		}
		out = protocol.Event{
			ID:           fedid.NewEventID(e.domain, now),
			Type:         adapterv1.EventRoomUnfederated,
			Room:         room.ID,
			Sender:       actor,
			OriginTS:     now.UnixMilli(),
			TxnID:        ev.TxnID,
			Content:      mustJSON(adapterv1.RoomUnfederatedPayload{FederationRoomID: room.ID}),
			FallbackText: fb,
		}
		if room.Role == store.RoleOwner {
			if _, notify, err = e.sequence(ctx, tx, room, out, now); err != nil {
				return err
			}
			servers, err = tx.ListRoomServers(ctx, room.ID)
			return err
		}
		// 镜像方退出联邦：立即归档本地房间，清空未提交的普通事件，只入队这一条退出通知发往持有方。
		room.State, room.UpdatedAt = store.RoomArchived, now
		if err := tx.UpdateRoom(ctx, room); err != nil {
			return err
		}
		if err := tx.DeleteRoomSubmits(ctx, room.ID); err != nil {
			return err
		}
		notify = true
		return tx.EnqueueSubmit(ctx, store.SubmitItem{
			RoomID:    room.ID,
			Owner:     room.OwnerDomain,
			EventID:   out.ID,
			Body:      out.Marshal(),
			CreatedAt: now,
		})
	})
	if err != nil || !notify {
		return err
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

// UnfederateRoom 触发本地房间退出联邦（由本地管理接口与 CLI 调用）。
func (e *Engine) UnfederateRoom(ctx context.Context, localRoomID, actorLocalUserID string) (adapterv1.Room, error) {
	if !fedid.ValidName(actorLocalUserID) {
		return adapterv1.Room{}, fmt.Errorf("actor %q cannot be used as a federation name", actorLocalUserID)
	}
	room, err := e.site.DisableFederation(ctx, localRoomID, actorLocalUserID)
	if err != nil {
		return adapterv1.Room{}, err
	}
	e.WakeOutbox()
	return room, nil
}

// normalizeProfileBadges 过滤非法或超限的站点身份徽标，保证跨站传输与展示安全可控。
func normalizeProfileBadges(in []adapterv1.ProfileBadge) []adapterv1.ProfileBadge {
	if len(in) == 0 {
		return nil
	}
	out := make([]adapterv1.ProfileBadge, 0, min(len(in), adapterv1.MaxProfileBadges))
	seen := make(map[string]struct{}, min(len(in), adapterv1.MaxProfileBadges))
	for _, item := range in {
		label := strings.TrimSpace(item.Label)
		if label == "" || len(label) > adapterv1.MaxProfileBadgeLabelBytes {
			continue
		}
		bad := false
		for _, r := range label {
			if r < 0x20 || r == 0x7f {
				bad = true
				break
			}
		}
		if bad {
			continue
		}
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		tone := item.Tone
		switch tone {
		case "", adapterv1.ProfileBadgeToneNeutral, adapterv1.ProfileBadgeToneAccent,
			adapterv1.ProfileBadgeToneWarning, adapterv1.ProfileBadgeToneDanger:
		default:
			tone = ""
		}
		out = append(out, adapterv1.ProfileBadge{Label: label, Tone: tone})
		if len(out) >= adapterv1.MaxProfileBadges {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// localUserLifecycle 处理本地用户资料变更（kizuna.user.profile）与账号注销（kizuna.user.deleted），
// 写入用户级投递队列并向所有共享房间的白名单对端推送。
func (e *Engine) localUserLifecycle(ctx context.Context, ev adapterv1.OutboxEvent) error {
	sender, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	now := e.now()
	var content json.RawMessage
	fb := ev.FallbackText
	switch ev.EventType {
	case adapterv1.EventUserProfile:
		var p adapterv1.UserProfilePayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil || strings.TrimSpace(p.DisplayName) == "" {
			return permanent(string(adapterv1.ErrorCodeInvalidRequest), "user.profile requires display_name")
		}
		if p.AvatarMediaID != "" {
			id, err := e.qualifyMediaID(p.AvatarMediaID)
			if err != nil {
				return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid avatar_media_id: %v", err)
			}
			p.AvatarMediaID = id
		}
		var rawFields map[string]json.RawMessage
		_ = json.Unmarshal(ev.Payload, &rawFields)
		_, hasBadgesField := rawFields["badges"]
		if !p.IsBot || !hasBadgesField {
			if u, uerr := e.site.GetLocalUser(ctx, ev.ActorLocalUserID); uerr == nil && !u.IsShadow {
				if !p.IsBot {
					p.IsBot = u.IsBot
				}
				if !hasBadgesField {
					p.Badges = u.Badges
				}
			}
		}
		p.Badges = normalizeProfileBadges(p.Badges)
		content = mustJSON(p)
		if strings.TrimSpace(fb) == "" {
			fb = p.DisplayName + " 更新了个人资料"
		}
	case adapterv1.EventUserDeleted:
		var p adapterv1.UserDeletedPayload
		_ = json.Unmarshal(ev.Payload, &p)
		if strings.TrimSpace(p.PlaceholderName) == "" {
			p.PlaceholderName = "已注销用户"
		}
		content = mustJSON(p)
		if strings.TrimSpace(fb) == "" {
			fb = "用户已注销"
		}
	}

	out := protocol.Event{
		ID:           fedid.NewEventID(e.domain, now),
		Type:         ev.EventType,
		Room:         "",
		Sender:       sender,
		OriginTS:     now.UnixMilli(),
		Seq:          0,
		Content:      content,
		FallbackText: fb,
	}
	raw := out.Marshal()
	var peers []string
	err = e.store.Update(ctx, func(tx store.Tx) error {
		if first, err := tx.MarkOutboxSeen(ctx, ev.EventID, now); err != nil || !first {
			return err
		}
		var err error
		// 资料更新只需推送活跃共享对端；账号注销须通知所有曾共享房间的对端。
		peers, err = tx.ListUserPeers(ctx, sender, e.domain, ev.EventType == adapterv1.EventUserProfile)
		if err != nil {
			return err
		}
		for _, peer := range peers {
			if !e.isPeerAllowed(peer) {
				continue
			}
			if err := tx.EnqueueUserDelivery(ctx, store.UserDelivery{
				Peer:      peer,
				EventID:   out.ID,
				Body:      raw,
				CreatedAt: now,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, peer := range peers {
		if e.isPeerAllowed(peer) {
			e.wakeDeliver(peer)
		}
	}
	return nil
}

// handleRemoteUserEvent 处理收到的用户级事件（kizuna.user.profile 与 kizuna.user.deleted）。
func (e *Engine) handleRemoteUserEvent(ctx context.Context, origin string, ev protocol.Event) (*protocol.Error, error) {
	if ev.Seq != 0 {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "user-level events must carry seq 0"), nil
	}
	if ev.Origin() != origin || fedid.Domain(ev.Sender) != origin {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "user-level event sender must match origin %s", origin), nil
	}
	if kind, blocked := e.blockedKind(ctx, ev.Sender, origin); blocked {
		e.metrics.ObserveBlocked(kind)
		e.log.Info("dropped user-level event from blocked sender", "kind", kind, "sender", ev.Sender, "type", ev.Type)
		return nil, nil
	}

	now := e.now()
	switch ev.Type {
	case adapterv1.EventUserProfile:
		var p adapterv1.UserProfilePayload
		if err := json.Unmarshal(ev.Content, &p); err != nil || strings.TrimSpace(p.DisplayName) == "" {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid user.profile content"), nil
		}
		badges := normalizeProfileBadges(p.Badges)
		avatarURL := e.signMediaURL(p.AvatarMediaID)
		shadow, err := e.site.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
			FederationID:  ev.Sender,
			DisplayName:   p.DisplayName,
			AvatarURL:     avatarURL,
			AvatarMediaID: p.AvatarMediaID,
			Bio:           p.Bio,
			IsBot:         p.IsBot,
			Badges:        badges,
		})
		if err != nil {
			if site.IsRetryable(err) {
				return nil, err
			}
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "%v", err), nil
		}
		if err := e.store.Update(ctx, func(tx store.Tx) error {
			return tx.UpsertUserMapping(ctx, store.UserMapping{
				FederationID:  ev.Sender,
				LocalUserID:   shadow.LocalUserID,
				DisplayName:   p.DisplayName,
				AvatarURL:     avatarURL,
				AvatarMediaID: p.AvatarMediaID,
				IsBot:         p.IsBot,
				Badges:        badges,
				Anonymized:    false,
				ProfileStale:  false,
				NextRefreshAt: e.nextProfileRefresh(now),
				UpdatedAt:     now,
			})
		}); err != nil {
			return nil, err
		}
		return nil, nil

	case adapterv1.EventUserDeleted:
		var p adapterv1.UserDeletedPayload
		_ = json.Unmarshal(ev.Content, &p)
		placeholder := strings.TrimSpace(p.PlaceholderName)
		if placeholder == "" {
			placeholder = "已注销用户"
		}
		shadow, err := e.site.AnonymizeShadowUser(ctx, ev.Sender, adapterv1.AnonymizeShadowUserRequest{
			EventFederationID: ev.ID,
			PlaceholderName:   placeholder,
		})
		if site.IsStatus(err, http.StatusNotFound) {
			// 本站尚未为该远端用户建过影子用户：直接确认。
			return nil, nil
		}
		if err != nil {
			if site.IsRetryable(err) {
				return nil, err
			}
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "%v", err), nil
		}
		if err := e.store.Update(ctx, func(tx store.Tx) error {
			return tx.UpsertUserMapping(ctx, store.UserMapping{
				FederationID:  ev.Sender,
				LocalUserID:   shadow.LocalUserID,
				DisplayName:   shadow.DisplayName,
				AvatarURL:     "",
				AvatarMediaID: "",
				Anonymized:    true,
				ProfileStale:  false,
				NextRefreshAt: time.Time{},
				UpdatedAt:     now,
			})
		}); err != nil {
			return nil, err
		}
		return nil, nil

	default:
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "unsupported user-level event %q", ev.Type), nil
	}
}

// userDeliverStep 向指定 peer 投递到期的用户级事件（user.profile / user.deleted）。
func (e *Engine) userDeliverStep(ctx context.Context, peer string) bool {
	if e.isBlocked(ctx, store.BlockKindServer, peer) {
		return false
	}
	var due []store.UserDelivery
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		due, err = tx.ListDueUserDeliveries(ctx, peer, e.now(), 50)
		return err
	}); err != nil || len(due) == 0 {
		return false
	}
	events := make([]protocol.Event, 0, len(due))
	for _, item := range due {
		var ev protocol.Event
		if err := json.Unmarshal(item.Body, &ev); err != nil {
			continue
		}
		events = append(events, ev)
	}
	if len(events) == 0 {
		return false
	}
	started := time.Now()
	resp, err := e.remote.Deliver(ctx, peer, events)
	e.metrics.ObserveDelivery(time.Since(started), err == nil)
	now := e.now()
	if err != nil {
		pe := s2s.AsError(err)
		_ = e.store.Update(ctx, func(tx store.Tx) error {
			for _, item := range due {
				item.Attempts++
				item.NextAttemptAt = now.Add(e.retryDelay(item.Attempts, pe.RetryAfter))
				item.LastError = pe.Error()
				if err := tx.UpdateUserDelivery(ctx, item); err != nil {
					return err
				}
			}
			return nil
		})
		return false
	}
	accepted := make(map[string]bool, len(resp.Accepted))
	for _, id := range resp.Accepted {
		accepted[id] = true
	}
	rejected := make(map[string]protocol.Rejection, len(resp.Rejected))
	for _, r := range resp.Rejected {
		rejected[r.ID] = r
	}
	progressed := false
	_ = e.store.Update(ctx, func(tx store.Tx) error {
		for _, item := range due {
			if accepted[item.EventID] {
				if err := tx.DeleteUserDelivery(ctx, item.ID); err != nil {
					return err
				}
				progressed = true
			} else if r, ok := rejected[item.EventID]; ok {
				if err := deadLetter(ctx, tx, now, store.DeadLetter{
					Kind: "deliver", EventID: item.EventID, Peer: peer, Code: r.Code, Message: r.Message, Body: item.Body,
				}); err != nil {
					return err
				}
				if err := tx.DeleteUserDelivery(ctx, item.ID); err != nil {
					return err
				}
				progressed = true
			}
		}
		return nil
	})
	return progressed
}

// --- 屏蔽列表管理 ---

func (e *Engine) isBlocked(ctx context.Context, kind store.BlockKind, target string) bool {
	if kind == store.BlockKindServer && e.peerSet != nil && e.peerSet.IsBlocked(target) {
		return true
	}
	var blocked bool
	_ = e.store.View(ctx, func(tx store.Tx) error {
		var err error
		blocked, err = tx.IsBlocked(ctx, kind, target)
		return err
	})
	return blocked
}

// blockedKind 判断事件是否命中服务器屏蔽或用户屏蔽，返回精确的屏蔽维度用于指标统计。
func (e *Engine) blockedKind(ctx context.Context, sender, server string) (string, bool) {
	if server != "" && e.isBlocked(ctx, store.BlockKindServer, server) {
		return string(store.BlockKindServer), true
	}
	if sender != "" && e.isBlocked(ctx, store.BlockKindUser, sender) {
		return string(store.BlockKindUser), true
	}
	return "", false
}

// AddBlock 屏蔽远端用户或整台服务器。
func (e *Engine) AddBlock(ctx context.Context, kind store.BlockKind, target, reason string) error {
	if kind != store.BlockKindUser && kind != store.BlockKindServer {
		return fmt.Errorf("invalid block kind %q", kind)
	}
	target = strings.TrimSpace(target)
	if kind == store.BlockKindUser {
		if _, _, err := fedid.ParseUser(target); err != nil {
			return fmt.Errorf("invalid user target %q", target)
		}
	} else if !fedid.ValidDomain(target) {
		return fmt.Errorf("invalid server target %q", target)
	}
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		return tx.UpsertBlock(ctx, store.Block{Kind: kind, Target: target, Reason: reason, CreatedAt: e.now()})
	}); err != nil {
		return err
	}
	if kind == store.BlockKindServer && e.peerSet != nil {
		e.peerSet.SetBlocked(target, true)
	}
	e.log.Info("block added", "kind", kind, "target", target, "reason", reason)
	return nil
}

// RemoveBlock 解除屏蔽；若是服务器屏蔽，立即触发该服务器持有镜像房间的补发并恢复投递。
func (e *Engine) RemoveBlock(ctx context.Context, kind store.BlockKind, target string) error {
	if kind != store.BlockKindUser && kind != store.BlockKindServer {
		return fmt.Errorf("invalid block kind %q", kind)
	}
	now := e.now()
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		if err := tx.DeleteBlock(ctx, kind, target); err != nil {
			return err
		}
		if kind != store.BlockKindServer {
			return nil
		}
		rooms, err := tx.ListRooms(ctx)
		if err != nil {
			return err
		}
		for _, r := range rooms {
			if r.Role == store.RoleMirror && r.OwnerDomain == target && r.State == store.RoomActive {
				r.BackfillNeeded, r.BackfillAttempts, r.BackfillNextAt, r.UpdatedAt = true, 0, time.Time{}, now
				if err := tx.UpdateRoom(ctx, r); err != nil {
					return err
				}
			}
			if rs, err := tx.GetRoomServer(ctx, r.ID, target); err == nil {
				rs.Attempts, rs.NextAttemptAt = 0, time.Time{}
				if err := tx.UpsertRoomServer(ctx, rs); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if kind == store.BlockKindServer {
		if e.peerSet != nil {
			e.peerSet.SetBlocked(target, false)
		}
		e.wakeBackfill(target)
		e.wakeDeliver(target)
		e.wakeSubmit(target)
	}
	e.log.Info("block removed", "kind", kind, "target", target)
	return nil
}

// ListBlocks 返回当前所有屏蔽条目。
func (e *Engine) ListBlocks(ctx context.Context) ([]store.Block, error) {
	var out []store.Block
	err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		out, err = tx.ListBlocks(ctx)
		return err
	})
	return out, err
}

// --- 死信重放与删除 ---

// ReplayDeadLetter 按死信来源重新入队或重放处理，成功后移除该死信记录。
func (e *Engine) ReplayDeadLetter(ctx context.Context, id int64) error {
	var dl store.DeadLetter
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		dl, err = tx.GetDeadLetter(ctx, id)
		return err
	}); err != nil {
		return err
	}
	now := e.now()
	switch dl.Kind {
	case "submit":
		if dl.RoomID == "" || dl.Peer == "" || len(dl.Body) == 0 {
			return errors.New("dead letter missing submit payload")
		}
		if err := e.store.Update(ctx, func(tx store.Tx) error {
			// 房间可能在进入死信后移交：投给当前持有方。
			if room, err := tx.GetRoom(ctx, dl.RoomID); err == nil {
				dl.Peer = room.OwnerDomain
			}
			if err := tx.EnqueueSubmit(ctx, store.SubmitItem{
				RoomID: dl.RoomID, Owner: dl.Peer, EventID: dl.EventID, Body: dl.Body, CreatedAt: now,
			}); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
			return tx.DeleteDeadLetter(ctx, id)
		}); err != nil {
			return err
		}
		e.wakeSubmit(dl.Peer)
		notify(e.transferWake)
		return nil

	case "outbox":
		var ev adapterv1.OutboxEvent
		if err := json.Unmarshal(dl.Body, &ev); err != nil {
			return fmt.Errorf("decode outbox dead letter: %w", err)
		}
		if err := e.store.Update(ctx, func(tx store.Tx) error {
			return tx.DeleteOutboxSeen(ctx, ev.EventID)
		}); err != nil {
			return err
		}
		if err := e.handleLocal(ctx, ev); err != nil {
			return err
		}
		return e.store.Update(ctx, func(tx store.Tx) error {
			return tx.DeleteDeadLetter(ctx, id)
		})

	case "deliver":
		if dl.RoomID == "" && dl.Peer != "" && len(dl.Body) > 0 {
			if err := e.store.Update(ctx, func(tx store.Tx) error {
				if err := tx.EnqueueUserDelivery(ctx, store.UserDelivery{
					Peer: dl.Peer, EventID: dl.EventID, Body: dl.Body, CreatedAt: now,
				}); err != nil {
					return err
				}
				return tx.DeleteDeadLetter(ctx, id)
			}); err != nil {
				return err
			}
			e.wakeDeliver(dl.Peer)
			return nil
		}
		if dl.RoomID == "" || dl.Peer == "" {
			return errors.New("dead letter missing room or peer")
		}
		if err := e.store.Update(ctx, func(tx store.Tx) error {
			stored, err := tx.GetEventByID(ctx, dl.EventID)
			if err != nil {
				return err
			}
			rs, err := tx.GetRoomServer(ctx, dl.RoomID, dl.Peer)
			if err != nil {
				return err
			}
			if stored.Seq-1 < rs.DeliveredSeq {
				rs.DeliveredSeq = stored.Seq - 1
			}
			rs.Attempts, rs.NextAttemptAt, rs.LastError = 0, time.Time{}, ""
			if err := tx.UpsertRoomServer(ctx, rs); err != nil {
				return err
			}
			return tx.DeleteDeadLetter(ctx, id)
		}); err != nil {
			return err
		}
		e.wakeDeliver(dl.Peer)
		return nil

	case "apply":
		if dl.RoomID == "" || len(dl.Body) == 0 {
			return errors.New("dead letter missing apply payload")
		}
		var (
			room   store.Room
			stored store.Event
		)
		if err := e.store.View(ctx, func(tx store.Tx) error {
			var err error
			if room, err = tx.GetRoom(ctx, dl.RoomID); err != nil {
				return err
			}
			stored, err = tx.GetEventByID(ctx, dl.EventID)
			return err
		}); err != nil {
			return err
		}
		local, err := e.ensureLocalRoom(ctx, room)
		if err != nil {
			return err
		}
		if err := e.applyEvent(ctx, room, local, stored); err != nil {
			return err
		}
		return e.store.Update(ctx, func(tx store.Tx) error {
			return tx.DeleteDeadLetter(ctx, id)
		})

	default:
		return fmt.Errorf("unsupported dead letter kind %q", dl.Kind)
	}
}

// DeleteDeadLetter 删除指定死信。
func (e *Engine) DeleteDeadLetter(ctx context.Context, id int64) error {
	return e.store.Update(ctx, func(tx store.Tx) error {
		return tx.DeleteDeadLetter(ctx, id)
	})
}

// --- 房间详情与运行时对端白名单管理 ---

// RoomDetail 描述单个联邦房间的详细运行状态（供管理接口与 CLI 使用）。
type RoomDetail struct {
	FederationRoomID string            `json:"federation_room_id"`
	LocalRoomID      string            `json:"local_room_id,omitempty"`
	Role             store.Role        `json:"role"`
	OwnerDomain      string            `json:"owner_domain"`
	Kind             string            `json:"kind"`
	Name             string            `json:"name"`
	State            store.RoomState   `json:"state"`
	LastSeq          int64             `json:"last_seq"`
	AppliedSeq       int64             `json:"applied_seq"`
	ActiveMembers    int               `json:"active_members"`
	Servers          []RoomServerState `json:"servers,omitempty"`
	// Predecessor 是本房间所续建的原房间 ID；仅续建房间返回。
	Predecessor string `json:"predecessor_federation_room_id,omitempty"`
	// Successor 是取代本房间的续建房间 ID；state 仍为 active 时是参与服务器报告的续建，待管理员确认。
	Successor string `json:"successor_federation_room_id,omitempty"`
}

// RoomServerState 描述持有方房间内单个参与服务器的投递与窗口进度。
type RoomServerState struct {
	Server       string `json:"server"`
	SinceSeq     int64  `json:"since_seq"`
	UntilSeq     int64  `json:"until_seq"`
	DeliveredSeq int64  `json:"delivered_seq"`
	LastError    string `json:"last_error,omitempty"`
}

// ListRoomDetails 返回所有联邦房间的状态摘要。
func (e *Engine) ListRoomDetails(ctx context.Context) ([]RoomDetail, error) {
	var out []RoomDetail
	err := e.store.View(ctx, func(tx store.Tx) error {
		rooms, err := tx.ListRooms(ctx)
		if err != nil {
			return err
		}
		out = make([]RoomDetail, 0, len(rooms))
		for _, r := range rooms {
			localID, _ := tx.GetLocalRoomID(ctx, r.ID)
			members, err := tx.ListMembers(ctx, r.ID, true)
			if err != nil {
				return err
			}
			detail := RoomDetail{
				FederationRoomID: r.ID,
				LocalRoomID:      localID,
				Role:             r.Role,
				OwnerDomain:      r.OwnerDomain,
				Kind:             r.Kind,
				Name:             r.Name,
				State:            r.State,
				LastSeq:          r.LastSeq,
				AppliedSeq:       r.AppliedSeq,
				ActiveMembers:    len(members),
				Predecessor:      r.Predecessor,
				Successor:        r.Successor,
			}
			if r.Role == store.RoleOwner {
				servers, err := tx.ListRoomServers(ctx, r.ID)
				if err != nil {
					return err
				}
				for _, rs := range servers {
					detail.Servers = append(detail.Servers, RoomServerState{
						Server:       rs.Server,
						SinceSeq:     rs.SinceSeq,
						UntilSeq:     rs.UntilSeq,
						DeliveredSeq: rs.DeliveredSeq,
						LastError:    rs.LastError,
					})
				}
			}
			out = append(out, detail)
		}
		return nil
	})
	return out, err
}

// PeerInfo 描述白名单对端的当前状态。
type PeerInfo struct {
	Domain            string `json:"domain"`
	Endpoint          string `json:"endpoint"`
	AllowInsecureHTTP bool   `json:"allow_insecure_http"`
	Blocked           bool   `json:"blocked"`
}

// ListPeers 返回当前所有白名单对端及其屏蔽状态。
func (e *Engine) ListPeers(ctx context.Context) []PeerInfo {
	if e.peerSet == nil {
		e.peersMu.RLock()
		defer e.peersMu.RUnlock()
		out := make([]PeerInfo, 0, len(e.peers))
		for _, d := range e.peers {
			out = append(out, PeerInfo{Domain: d, Blocked: e.isBlocked(ctx, store.BlockKindServer, d)})
		}
		return out
	}
	list := e.peerSet.List()
	out := make([]PeerInfo, 0, len(list))
	for _, p := range list {
		out = append(out, PeerInfo{
			Domain:            p.Domain,
			Endpoint:          p.Endpoint.String(),
			AllowInsecureHTTP: p.Insecure,
			Blocked:           e.peerSet.IsBlocked(p.Domain),
		})
	}
	return out
}

// AddPeer 在运行时动态添加白名单对端并持久化，立即启动对应投递/提交/补发工作者。
func (e *Engine) AddPeer(ctx context.Context, cfg config.Peer) error {
	if !fedid.ValidDomain(cfg.Domain) || cfg.Domain == e.domain {
		return fmt.Errorf("invalid peer domain %q", cfg.Domain)
	}
	if e.peerSet != nil {
		if err := e.peerSet.Add(cfg); err != nil {
			return err
		}
	}
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		return tx.UpsertDynamicPeer(ctx, store.DynamicPeer{
			Domain:            cfg.Domain,
			Endpoint:          strings.TrimRight(cfg.Endpoint, "/"),
			AllowInsecureHTTP: cfg.AllowInsecureHTTP,
			CreatedAt:         e.now(),
		})
	}); err != nil {
		return err
	}
	e.ensurePeerWorkers(ctx, cfg.Domain)
	return nil
}

// RemovePeer 在运行时移除白名单对端并停止其工作者。
func (e *Engine) RemovePeer(ctx context.Context, domain string) error {
	if e.peerSet != nil {
		if !e.peerSet.Remove(domain) {
			return store.ErrNotFound
		}
	}
	_ = e.store.Update(ctx, func(tx store.Tx) error {
		err := tx.DeleteDynamicPeer(ctx, domain)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	})
	e.stopPeerWorkers(domain)
	return nil
}
