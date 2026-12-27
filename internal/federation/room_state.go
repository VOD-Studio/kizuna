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
	"github.com/VOD-Studio/kizuna/internal/media"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// roomAccessPolicy 从存储房间构造规范化的准入策略快照。
func roomAccessPolicy(r store.Room) adapterv1.RoomAccessPolicy {
	jr := adapterv1.JoinRule(r.JoinRule)
	if jr == "" {
		jr = adapterv1.JoinRuleInvite
	}
	return adapterv1.RoomAccessPolicy{
		JoinRule:     jr,
		Listed:       r.Listed,
		BotAdmission: r.BotAdmission,
	}
}

func validJoinRule(jr adapterv1.JoinRule) bool {
	return jr == adapterv1.JoinRuleInvite || jr == adapterv1.JoinRuleKnock || jr == adapterv1.JoinRulePublic
}

// resolveIsBot 在进入数据库写事务之前解析指定联邦用户是否为机器人成员。
// 本地用户直接查询站点适配器；远端用户先看本地映射缓存，未命中则经 S2S 资料端点查询。
func (e *Engine) resolveIsBot(ctx context.Context, user string) bool {
	name, domain, err := fedid.ParseUser(user)
	if err != nil {
		return false
	}
	if domain == e.domain {
		u, err := e.site.GetLocalUser(ctx, name)
		return err == nil && !u.IsShadow && u.IsBot
	}
	var (
		cached store.UserMapping
		found  bool
	)
	_ = e.store.View(ctx, func(tx store.Tx) error {
		u, err := tx.GetUserMapping(ctx, user)
		if err == nil {
			cached, found = u, true
		}
		return nil
	})
	if found && cached.IsBot {
		return true
	}
	if !e.isPeerAllowed(domain) || e.isBlocked(ctx, store.BlockKindServer, domain) {
		return found && cached.IsBot
	}
	pctx, cancel := context.WithTimeout(ctx, profileTimeout)
	p, err := e.remote.Profile(pctx, user)
	cancel()
	if err == nil {
		return p.IsBot
	}
	return found && cached.IsBot
}

// enrichInboundMemberBotFlag 在持有方校验 invite / join 前解析目标是否为机器人（不阻塞写事务）。
func (e *Engine) enrichInboundMemberBotFlag(ctx context.Context, ev *protocol.Event) {
	switch ev.Type {
	case adapterv1.EventRoomInvite:
		var c protocol.InviteContent
		if json.Unmarshal(ev.Content, &c) != nil || c.Target == "" {
			return
		}
		if !c.TargetIsBot && e.resolveIsBot(ctx, c.Target) {
			c.TargetIsBot = true
			ev.Content = mustJSON(c)
		}
	case adapterv1.EventMemberJoin:
		var c protocol.MemberContent
		if json.Unmarshal(ev.Content, &c) != nil || c.Target == "" {
			return
		}
		if !c.IsBot && e.resolveIsBot(ctx, c.Target) {
			c.IsBot = true
			ev.Content = mustJSON(c)
		}
	}
}

// localRoomSnapshot 处理本地发件箱中的房间状态全量快照事件（kizuna.room.update / kizuna.room.access）。
func (e *Engine) localRoomSnapshot(ctx context.Context, ev adapterv1.OutboxEvent) error {
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	content, fallback, err := e.prepareOutboundRoomSnapshot(ev.EventType, ev.Payload, actor, ev.FallbackText)
	if err != nil {
		return err
	}
	return e.emitLocal(ctx, ev, protocol.Event{
		Type:         ev.EventType,
		Sender:       actor,
		TxnID:        ev.TxnID,
		Content:      content,
		FallbackText: fallback,
	})
}

func (e *Engine) prepareOutboundRoomSnapshot(eventType string, raw json.RawMessage, actor, fallback string) (json.RawMessage, string, error) {
	switch eventType {
	case adapterv1.EventRoomUpdate:
		var p adapterv1.RoomUpdatePayload
		if err := json.Unmarshal(raw, &p); err != nil || strings.TrimSpace(p.Name) == "" {
			return nil, "", permanent(string(adapterv1.ErrorCodeInvalidRequest), "room.update requires a non-empty name")
		}
		if p.AvatarMediaID != "" {
			id, err := e.qualifyMediaID(p.AvatarMediaID)
			if err != nil {
				return nil, "", permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid room avatar_media_id: %v", err)
			}
			p.AvatarMediaID = id
		}
		if strings.TrimSpace(fallback) == "" {
			fallback = actor + " 将群名改为 " + p.Name
		}
		return mustJSON(p), fallback, nil

	case adapterv1.EventRoomAccess:
		var p adapterv1.RoomAccessPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, "", permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid room.access payload")
		}
		if p.JoinRule == "" {
			p.JoinRule = adapterv1.JoinRuleInvite
		}
		if !validJoinRule(p.JoinRule) {
			return nil, "", permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid join_rule %q", p.JoinRule)
		}
		if strings.TrimSpace(fallback) == "" {
			fallback = actor + " 更新了房间准入策略"
		}
		return mustJSON(p), fallback, nil

	case adapterv1.EventRoomPins:
		var p adapterv1.RoomPins
		if err := json.Unmarshal(raw, &p); err != nil || p.MessageIDs == nil {
			return nil, "", permanent(string(adapterv1.ErrorCodeInvalidRequest), "room.pins requires message_ids")
		}
		if strings.TrimSpace(fallback) == "" {
			fallback = actor + " 更新了置顶消息"
		}
		return mustJSON(p), fallback, nil

	default:
		return nil, "", permanent(string(adapterv1.ErrorCodeInvalidRequest), "unsupported room snapshot type %q", eventType)
	}
}

// validateRoomSnapshotOwner 是通用「持有方校验后定序房间状态全量快照」入口：
// 拒绝私聊房间；允许任一站点具备 owner 或 admin 角色的活跃成员发起。asker 非 nil 时由获得授权的机器人代其发起。
func (e *Engine) validateRoomSnapshotOwner(ctx context.Context, tx store.Tx, room store.Room, ev *protocol.Event, asker *store.Member) error {
	if room.Kind == string(adapterv1.RoomKindDirect) {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "room state snapshots are not allowed in direct message rooms")
	}
	actor, err := tx.GetMember(ctx, room.ID, ev.Sender)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !actor.Active) {
		return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "%s is not a member of %s", ev.Sender, room.ID)
	}
	if err != nil {
		return err
	}
	if asker == nil && !isRoomAdmin(actor.Role) {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s lacks room admin permissions", ev.Sender)
	}

	switch ev.Type {
	case adapterv1.EventRoomUpdate:
		var p adapterv1.RoomUpdatePayload
		if err := json.Unmarshal(ev.Content, &p); err != nil || strings.TrimSpace(p.Name) == "" {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "room.update requires a non-empty name")
		}
		if e.limits.MaxRoomNameBytes > 0 && len(p.Name) > e.limits.MaxRoomNameBytes {
			return protocol.Errorf(http.StatusUnprocessableEntity, protocol.CodeContentTooLarge, false, "room name exceeds max %d bytes", e.limits.MaxRoomNameBytes)
		}
		if e.limits.MaxRoomTopicBytes > 0 && len(p.Topic) > e.limits.MaxRoomTopicBytes {
			return protocol.Errorf(http.StatusUnprocessableEntity, protocol.CodeContentTooLarge, false, "room topic exceeds max %d bytes", e.limits.MaxRoomTopicBytes)
		}
		if p.AvatarMediaID != "" {
			if _, _, err := media.ParseMediaID(p.AvatarMediaID); err != nil {
				return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid room avatar_media_id: %v", err)
			}
		}
		ev.Content = mustJSON(p)

	case adapterv1.EventRoomAccess:
		var p adapterv1.RoomAccessPayload
		if err := json.Unmarshal(ev.Content, &p); err != nil {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid room.access content")
		}
		if p.JoinRule == "" {
			p.JoinRule = adapterv1.JoinRuleInvite
		}
		if !validJoinRule(p.JoinRule) {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid join_rule %q", p.JoinRule)
		}
		ev.Content = mustJSON(p)

	case adapterv1.EventRoomPins:
		return validatePins(ctx, tx, room, ev)
	}
	return nil
}

// validatePins 由持有方校验置顶快照：数量、去重，以及新增置顶的消息属于本房间且未被撤回。
func validatePins(ctx context.Context, tx store.Tx, room store.Room, ev *protocol.Event) error {
	invalid := func(format string, args ...any) error {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, format, args...)
	}
	var p adapterv1.RoomPins
	if err := json.Unmarshal(ev.Content, &p); err != nil || p.MessageIDs == nil {
		return invalid("room.pins requires message_ids")
	}
	if len(p.MessageIDs) > adapterv1.MaxPinnedMessages {
		return invalid("room.pins holds %d messages, at most %d allowed", len(p.MessageIDs), adapterv1.MaxPinnedMessages)
	}
	seen := make(map[string]bool, len(p.MessageIDs))
	added := map[string]bool{}
	for _, id := range p.MessageIDs {
		if seen[id] {
			return invalid("room.pins lists %s twice", id)
		}
		seen[id] = true
		if slices.Contains(room.Pins, id) {
			continue // 已在置顶列表中的消息必然通过过校验，撤回时会被自动移出。
		}
		target, err := tx.GetEventByID(ctx, id)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (target.RoomID != room.ID || !pinnable(target.Type))) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "pinned message %s not found in room", id)
		}
		if err != nil {
			return err
		}
		added[id] = true
	}
	redacted, err := anyRedacted(ctx, tx, room.ID, 0, room.LastSeq, added)
	if err != nil {
		return err
	}
	if redacted != "" {
		return protocol.Errorf(http.StatusConflict, protocol.CodeInvalidRequest, false, "pinned message %s is redacted", redacted)
	}
	ev.Content = mustJSON(p)
	return nil
}

// pinnable 判断某类型的事件是否为可置顶的消息；未知扩展类型以回退文本展示为消息，同样可置顶。
func pinnable(eventType string) bool {
	info, known := protocol.Lookup(eventType)
	return !known || info.Class == protocol.ClassMessage
}

// unpinRedacted 在 ev 撤回了置顶消息时生成移除该消息的置顶快照，由持有方紧随撤回事件定序。
func (e *Engine) unpinRedacted(room store.Room, ev protocol.Event, now time.Time) (protocol.Event, bool) {
	if ev.Type != adapterv1.EventMessageRedact || len(room.Pins) == 0 {
		return protocol.Event{}, false
	}
	c, ok := decodeContent[adapterv1.MessageRedactPayload](ev)
	i := slices.Index(room.Pins, c.TargetFederationID)
	if !ok || i < 0 {
		return protocol.Event{}, false
	}
	return protocol.Event{
		ID:           fedid.NewEventID(e.domain, now),
		Type:         adapterv1.EventRoomPins,
		Room:         room.ID,
		Sender:       ev.Sender,
		OriginTS:     now.UnixMilli(),
		Content:      mustJSON(adapterv1.RoomPins{MessageIDs: slices.Delete(slices.Clone(room.Pins), i, i+1)}),
		FallbackText: "置顶消息已撤回，已从置顶列表移除",
	}, true
}

// applyRoomSnapshotStateEffect 将房间状态全量快照单调写入存储（持有方与镜像方共用）；
// 严格要求 ev.Seq > 已生效快照序号，确保重放旧事件绝不回滚新状态。
func applyRoomSnapshotStateEffect(room *store.Room, ev protocol.Event) {
	switch ev.Type {
	case adapterv1.EventRoomUpdate:
		p, ok := decodeContent[adapterv1.RoomUpdatePayload](ev)
		if !ok || strings.TrimSpace(p.Name) == "" {
			return
		}
		if ev.Seq > room.ProfileSeq {
			room.Name = p.Name
			room.Topic = p.Topic
			room.AvatarMediaID = p.AvatarMediaID
			room.ProfileSeq = ev.Seq
		}
	case adapterv1.EventRoomAccess:
		p, ok := decodeContent[adapterv1.RoomAccessPayload](ev)
		if !ok {
			return
		}
		if p.JoinRule == "" {
			p.JoinRule = adapterv1.JoinRuleInvite
		}
		if !validJoinRule(p.JoinRule) {
			return
		}
		if ev.Seq > room.AccessSeq {
			room.JoinRule = string(p.JoinRule)
			room.Listed = p.Listed
			room.BotAdmission = p.BotAdmission
			room.AccessSeq = ev.Seq
		}
	case adapterv1.EventRoomPins:
		p, ok := decodeContent[adapterv1.RoomPins](ev)
		if ok && ev.Seq > room.PinsSeq {
			room.Pins, room.PinsSeq = p.MessageIDs, ev.Seq
		}
	}
}

// applyRoomSnapshotToSite 将定序后的房间状态快照同步到本地站点；
// 当站点未协商对应能力时，kizuna.room.update 与 kizuna.room.pins 降级为纯文本回退消息展示。
func (e *Engine) applyRoomSnapshotToSite(ctx context.Context, room store.Room, local string, ev protocol.Event) error {
	switch ev.Type {
	case adapterv1.EventRoomUpdate:
		if !e.capable(adapterv1.CapabilityCoreRoomProfile) {
			return e.applyFallback(ctx, local, ev)
		}
		var p adapterv1.RoomUpdatePayload
		if err := json.Unmarshal(ev.Content, &p); err != nil || strings.TrimSpace(p.Name) == "" {
			return permanent("INVALID_EVENT", "invalid room.update content")
		}
		if ev.Seq < room.ProfileSeq {
			return nil
		}
		_, err := e.site.UpdateRoomState(ctx, local, adapterv1.UpdateRoomStateRequest{
			EventFederationID: ev.ID,
			Seq:               ev.Seq,
			ActorFederationID: ev.Sender,
			Profile: &adapterv1.RoomProfileState{
				Name:          p.Name,
				Topic:         p.Topic,
				AvatarURL:     e.signMediaURL(p.AvatarMediaID),
				AvatarMediaID: p.AvatarMediaID,
			},
		})
		if site.IsStatus(err, http.StatusConflict) {
			return nil
		}
		return e.classifyWriteError(ctx, err, ev.Sender, ev.Origin() != e.domain)

	case adapterv1.EventRoomAccess:
		if !e.capable(adapterv1.CapabilityCoreRoomAccess) {
			return nil
		}
		var p adapterv1.RoomAccessPayload
		if err := json.Unmarshal(ev.Content, &p); err != nil {
			return permanent("INVALID_EVENT", "invalid room.access content")
		}
		if p.JoinRule == "" {
			p.JoinRule = adapterv1.JoinRuleInvite
		}
		if ev.Seq < room.AccessSeq {
			return nil
		}
		_, err := e.site.UpdateRoomState(ctx, local, adapterv1.UpdateRoomStateRequest{
			EventFederationID: ev.ID,
			Seq:               ev.Seq,
			ActorFederationID: ev.Sender,
			Access: &adapterv1.RoomAccessPolicy{
				JoinRule:     p.JoinRule,
				Listed:       p.Listed,
				BotAdmission: p.BotAdmission,
			},
		})
		if site.IsStatus(err, http.StatusConflict) {
			return nil
		}
		return e.classifyWriteError(ctx, err, ev.Sender, ev.Origin() != e.domain)

	case adapterv1.EventRoomPins:
		if !e.capable(adapterv1.CapabilityExtPin) {
			return e.applyFallback(ctx, local, ev)
		}
		p, ok := decodeContent[adapterv1.RoomPins](ev)
		if !ok || p.MessageIDs == nil {
			return permanent("INVALID_EVENT", "invalid room.pins content")
		}
		if ev.Seq < room.PinsSeq {
			return nil
		}
		_, err := e.site.UpdateRoomState(ctx, local, adapterv1.UpdateRoomStateRequest{
			EventFederationID: ev.ID, Seq: ev.Seq, ActorFederationID: ev.Sender, Pins: &p,
		})
		if site.IsStatus(err, http.StatusConflict) {
			return nil
		}
		return e.classifyWriteError(ctx, err, ev.Sender, fedid.Domain(ev.Sender) != e.domain)
	}
	return nil
}

// applyFallback 把站点不支持的事件以 fallback_text 写成一条纯文本消息；本站用户自己发起的事件无需提示。
func (e *Engine) applyFallback(ctx context.Context, local string, ev protocol.Event) error {
	if fedid.Domain(ev.Sender) == e.domain {
		return nil
	}
	if err := e.ensureShadow(ctx, ev.Sender); err != nil {
		return err
	}
	rec, err := e.site.WriteMessage(ctx, local, adapterv1.WriteMessageRequest{
		FederationID:       ev.ID,
		Seq:                ev.Seq,
		SenderFederationID: ev.Sender,
		EventType:          adapterv1.EventMessageText,
		Content:            mustJSON(adapterv1.TextMessageContent{Body: ev.FallbackText}),
		FallbackText:       ev.FallbackText,
		OriginTS:           ev.OriginTS,
	})
	if err := e.classifyWriteError(ctx, err, ev.Sender, true); err != nil {
		return err
	}
	return e.recordMessage(ctx, ev, rec)
}
