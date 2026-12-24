package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// OpenDirectMessage 由本地接口调用发起跨站私聊：
// 1. 校验双方同在至少一个活跃联邦房间且对端允许；
// 2. 向接收方边车调用 POST /_kizuna/v1/dm/open 校验共同房间与接收方 allow_federated_dm 开关；
// 3. 通过后在本地站点创建由发起方持有的 DM 房间，定序 kizuna.room.invite 并投递给对端。
func (e *Engine) OpenDirectMessage(ctx context.Context, initiatorLocalUserID, targetFedID, txnID string) (adapterv1.Room, *protocol.Error) {
	if !fedid.ValidName(initiatorLocalUserID) {
		return adapterv1.Room{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid initiator_local_user_id")
	}
	_, targetDomain, err := fedid.ParseUser(targetFedID)
	if err != nil || targetDomain == e.domain {
		return adapterv1.Room{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "target_federation_id must be a remote user")
	}
	if !e.isPeerAllowed(targetDomain) || e.isBlocked(ctx, store.BlockKindServer, targetDomain) || e.isBlocked(ctx, store.BlockKindUser, targetFedID) {
		return adapterv1.Room{}, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "target peer or user is not allowed")
	}
	initiatorFedID := fedid.User(initiatorLocalUserID, e.domain)
	if txnID == "" {
		txnID = "dm-" + fedid.NewEventID(e.domain, e.now())
	}

	var shares bool
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		shares, err = tx.UsersShareRoom(ctx, initiatorFedID, targetFedID)
		return err
	}); err != nil {
		return adapterv1.Room{}, protocol.Internal()
	}
	if !shares {
		return adapterv1.Room{}, protocol.Errorf(http.StatusForbidden, protocol.CodeDMForbidden, false, "users %s and %s share no active federated room", initiatorFedID, targetFedID)
	}

	now := e.now()
	fedRoomID := fedid.NewRoomID(e.domain, now)
	resp, err := e.remote.DMOpen(ctx, targetDomain, protocol.DMOpenRequest{
		Room:      fedRoomID,
		Initiator: initiatorFedID,
		Target:    targetFedID,
		TxnID:     txnID,
	})
	if err != nil {
		return adapterv1.Room{}, s2s.AsError(err)
	}
	if !resp.Allowed {
		return adapterv1.Room{}, protocol.Errorf(http.StatusForbidden, protocol.CodeDMForbidden, false, "direct message rejected by recipient server")
	}

	localRoom, err := e.site.OpenDirectMessage(ctx, adapterv1.OpenDirectMessageRequest{
		InitiatorLocalUserID: initiatorLocalUserID,
		TargetFederationID:   targetFedID,
		FederationRoomID:     fedRoomID,
		TxnID:                txnID,
	})
	if err != nil {
		var se *site.Error
		if errors.As(err, &se) {
			return adapterv1.Room{}, protocol.Errorf(se.Status, string(se.Code), se.Retryable, "%s", se.Message)
		}
		return adapterv1.Room{}, protocol.Errorf(http.StatusBadGateway, protocol.CodeServiceUnavailable, true, "%v", err)
	}

	if err := e.setupOwnerDMRoom(ctx, localRoom.LocalRoomID, localRoom.FederationRoomID, localRoom.Name, initiatorFedID, targetFedID, txnID, now); err != nil {
		return adapterv1.Room{}, e.protocolError(err, "dm_open_setup")
	}
	return localRoom, nil
}

// setupOwnerDMRoom 在发起方边车建立私聊房间状态并定序邀请事件，通知对端建立镜像私聊房间。
func (e *Engine) setupOwnerDMRoom(ctx context.Context, localRoomID, fedRoomID, name, initiatorFedID, targetFedID, txnID string, now time.Time) error {
	if strings.TrimSpace(name) == "" {
		name = "DM with " + targetFedID
	}
	targetIsBot := e.resolveIsBot(ctx, targetFedID)
	var servers []store.RoomServer
	var created bool
	err := e.store.Update(ctx, func(tx store.Tx) error {
		if err := tx.SetRoomMapping(ctx, fedRoomID, localRoomID); err != nil {
			return err
		}
		room, err := tx.GetRoom(ctx, fedRoomID)
		if errors.Is(err, store.ErrNotFound) {
			room = store.Room{
				ID:          fedRoomID,
				Role:        store.RoleOwner,
				OwnerDomain: e.domain,
				Kind:        string(adapterv1.RoomKindDirect),
				Name:        name,
				State:       store.RoomActive,
				CreatedAt:   now,
				UpdatedAt:   now,
			}
			if err := tx.InsertRoom(ctx, room); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := tx.UpsertMember(ctx, store.Member{
			RoomID: fedRoomID, UserID: initiatorFedID, Domain: e.domain, Role: string(adapterv1.MemberRoleOwner), Active: true,
		}); err != nil {
			return err
		}
		inviteEv := protocol.Event{
			ID:           fedid.NewEventID(e.domain, now),
			Type:         adapterv1.EventRoomInvite,
			Room:         fedRoomID,
			Sender:       initiatorFedID,
			OriginTS:     now.UnixMilli(),
			TxnID:        txnID,
			Content:      mustJSON(protocol.InviteContent{Target: targetFedID, TargetIsBot: targetIsBot, Role: string(adapterv1.MemberRoleMember)}),
			FallbackText: initiatorFedID + " 发起了跨站私聊",
		}
		if _, created, err = e.sequence(ctx, tx, room, inviteEv, now); err != nil {
			return err
		}
		servers, err = tx.ListRoomServers(ctx, fedRoomID)
		return err
	})
	if err != nil {
		return err
	}
	if created {
		e.wakeApply()
		for _, rs := range servers {
			e.wakeDeliver(rs.Server)
		}
	}
	return nil
}

// DMOpen 实现接收方的 POST /_kizuna/v1/dm/open 端点：校验共同联邦房间与接收方 allow_federated_dm 开关。
func (e *Engine) DMOpen(ctx context.Context, origin string, req protocol.DMOpenRequest) (protocol.DMOpenResponse, *protocol.Error) {
	if _, roomDom, err := fedid.ParseULIDRef(req.Room); err != nil || roomDom != origin {
		return protocol.DMOpenResponse{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "room must be owned by origin %s", origin)
	}
	if _, initDom, err := fedid.ParseUser(req.Initiator); err != nil || initDom != origin {
		return protocol.DMOpenResponse{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "initiator must belong to %s", origin)
	}
	targetLocal, targetDom, err := fedid.ParseUser(req.Target)
	if err != nil || targetDom != e.domain {
		return protocol.DMOpenResponse{}, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "target %s is not hosted here", req.Target)
	}
	if e.isBlocked(ctx, store.BlockKindUser, req.Initiator) || e.isBlocked(ctx, store.BlockKindServer, origin) {
		return protocol.DMOpenResponse{}, protocol.Errorf(http.StatusForbidden, protocol.CodeDMForbidden, false, "initiator is blocked")
	}
	if perr := e.checkIncomingDMAllowed(ctx, req.Initiator, req.Target, targetLocal); perr != nil {
		return protocol.DMOpenResponse{}, perr
	}
	return protocol.DMOpenResponse{Allowed: true}, nil
}

// checkIncomingDMAllowed 校验入站私聊的两个前置条件：共同活跃联邦房间 + 接收方开启 allow_federated_dm。
func (e *Engine) checkIncomingDMAllowed(ctx context.Context, initiator, targetFedID, targetLocal string) *protocol.Error {
	var shares bool
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		shares, err = tx.UsersShareRoom(ctx, initiator, targetFedID)
		return err
	}); err != nil {
		return protocol.Internal()
	}
	if !shares {
		return protocol.Errorf(http.StatusForbidden, protocol.CodeDMForbidden, false, "no shared active federated room between %s and %s", initiator, targetFedID)
	}
	u, err := e.site.GetLocalUser(ctx, targetLocal)
	switch {
	case site.IsStatus(err, http.StatusNotFound):
		return protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "user %s not found", targetFedID)
	case err != nil:
		return protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "site unavailable")
	case u.IsShadow:
		return protocol.Errorf(http.StatusForbidden, protocol.CodeDMForbidden, false, "shadow user cannot receive federated DM")
	case !u.Privacy.AllowFederatedDM:
		return protocol.Errorf(http.StatusForbidden, protocol.CodeDMForbidden, false, "recipient disabled federated direct messages")
	}
	return nil
}

// localDMOpen 处理站点发件箱中的 kizuna.dm.open 事件（站点侧主动发起私聊路径）。
func (e *Engine) localDMOpen(ctx context.Context, ev adapterv1.OutboxEvent) error {
	var p adapterv1.DMOpenPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil || p.TargetFederationID == "" || p.FederationRoomID == "" {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid dm.open payload")
	}
	// 如果已由 OpenDirectMessage 本地接口建立过同一私聊房间，幂等标记已处理即可。
	var exists bool
	if err := e.store.View(ctx, func(tx store.Tx) error {
		_, err := tx.GetRoom(ctx, p.FederationRoomID)
		if err == nil {
			exists = true
			return nil
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	if exists {
		return e.markSeen(ctx, ev.EventID)
	}

	initiatorFedID, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	_, targetDomain, perr := fedid.ParseUser(p.TargetFederationID)
	if perr != nil || targetDomain == e.domain {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid dm target %q", p.TargetFederationID)
	}
	if !e.isPeerAllowed(targetDomain) {
		return permanent(string(adapterv1.ErrorCodeForbidden), "peer %s is not allowed", targetDomain)
	}
	var shares bool
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		shares, err = tx.UsersShareRoom(ctx, initiatorFedID, p.TargetFederationID)
		return err
	}); err != nil {
		return err
	}
	if !shares {
		return permanent(string(adapterv1.ErrorCodeDMForbidden), "users share no active federated room")
	}
	resp, err := e.remote.DMOpen(ctx, targetDomain, protocol.DMOpenRequest{
		Room:      p.FederationRoomID,
		Initiator: initiatorFedID,
		Target:    p.TargetFederationID,
		TxnID:     ev.TxnID,
	})
	if err != nil {
		pe := s2s.AsError(err)
		if pe.Retryable {
			return err
		}
		return permanent(pe.Code, "%s", pe.Message)
	}
	if !resp.Allowed {
		return permanent(string(adapterv1.ErrorCodeDMForbidden), "recipient rejected direct message")
	}
	if err := e.setupOwnerDMRoom(ctx, ev.LocalRoomID, p.FederationRoomID, "DM with "+p.TargetFederationID, initiatorFedID, p.TargetFederationID, ev.TxnID, e.now()); err != nil {
		return err
	}
	return e.markSeen(ctx, ev.EventID)
}

// localReadAdvance 处理本地已读水位更新：若用户关闭 share_read_receipts 隐私开关，静默丢弃绝不出站。
func (e *Engine) localReadAdvance(ctx context.Context, ev adapterv1.OutboxEvent) error {
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	u, err := e.site.GetLocalUser(ctx, ev.ActorLocalUserID)
	if err != nil {
		return siteError(err)
	}
	if !u.Privacy.ShareReadReceipts {
		// 隐私开关关闭：标记已消费但不落联邦日志、不提交、不出站。
		return e.markSeen(ctx, ev.EventID)
	}
	var p adapterv1.ReadAdvancePayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil || p.LastReadSeq < 1 {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "read.advance requires last_read_seq >= 1")
	}
	fb := ev.FallbackText
	if strings.TrimSpace(fb) == "" {
		fb = "已读水位更新"
	}
	return e.emitLocal(ctx, ev, protocol.Event{
		Type:         adapterv1.EventReadAdvance,
		Sender:       actor,
		TxnID:        ev.TxnID,
		Content:      mustJSON(p),
		FallbackText: fb,
	})
}

// localEphemeral 处理发件箱中的瞬态事件（typing/presence/draft），标记已读后走瞬态通道发送，不重试不补发。
func (e *Engine) localEphemeral(ctx context.Context, ev adapterv1.OutboxEvent) error {
	var p adapterv1.EphemeralOutboxPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid ephemeral payload")
	}
	if ev.EventType == adapterv1.EventEphemeralDraft {
		txnID := p.TxnID
		if txnID == "" {
			txnID = ev.TxnID
		}
		if err := e.SendLocalDraft(ctx, ev.LocalRoomID, ev.FederationRoomID, ev.ActorLocalUserID, txnID, p.Rev, p.Body, p.TTLMS, p.Cancelled); err != nil {
			e.log.Debug("local draft dropped", "error", err)
		}
		return e.markSeen(ctx, ev.EventID)
	}
	kind := adapterv1.EphemeralKindPresence
	if ev.EventType == adapterv1.EventEphemeralTyping {
		kind = adapterv1.EphemeralKindTyping
	}
	// 先检查隐私门禁再单次发送，无论网络结果如何都立即标记 seen（瞬态通道不重试也不补发）。
	if err := e.SendLocalEphemeral(ctx, ev.LocalRoomID, ev.FederationRoomID, ev.ActorLocalUserID, kind, p.Active, p.TTLMS); err != nil {
		e.log.Debug("local ephemeral dropped", "type", ev.EventType, "error", err)
	}
	return e.markSeen(ctx, ev.EventID)
}

// SendLocalEphemeral 向对端单次发送瞬态事件（typing 或 presence）：不持久化、不重试、不补发。
// 在线状态严格校验 share_presence 隐私开关，且负载中绝不包含离线时间字段。
func (e *Engine) SendLocalEphemeral(ctx context.Context, localRoomID, fedRoomID, actorLocalUserID string, kind adapterv1.EphemeralKind, active bool, ttlMS int64) error {
	if !e.capable(adapterv1.CapabilityCoreEphemeral) {
		return nil
	}
	sender, err := e.localUser(actorLocalUserID)
	if err != nil {
		return err
	}
	now := e.now()

	if kind == adapterv1.EphemeralKindPresence {
		u, err := e.site.GetLocalUser(ctx, actorLocalUserID)
		if err != nil {
			return err
		}
		if !u.Privacy.SharePresence {
			// 用户隐藏在线状态：绝不出站！
			return nil
		}
		var peers []string
		if err := e.store.View(ctx, func(tx store.Tx) error {
			var err error
			peers, err = tx.ListUserPeers(ctx, sender, e.domain, true)
			return err
		}); err != nil {
			return err
		}
		// 强类型 PresenceContent 仅含 online 与 ttl_ms，绝不携带离线时间。
		ev := protocol.EphemeralEvent{
			Type:     adapterv1.EventEphemeralPresence,
			Room:     "",
			Sender:   sender,
			OriginTS: now.UnixMilli(),
			Content:  mustJSON(protocol.PresenceContent{Online: active, TTLMS: ttlMS}),
		}
		for _, peer := range peers {
			if !e.isPeerAllowed(peer) || e.isBlocked(ctx, store.BlockKindServer, peer) {
				continue
			}
			_ = e.remote.SendEphemeral(ctx, peer, ev)
		}
		return nil
	}

	// typing：按房间角色路由到持有方或所有参与服务器，单次发送不重试。
	var (
		room    store.Room
		targets []string
	)
	if err := e.store.View(ctx, func(tx store.Tx) error {
		rid := fedRoomID
		if rid == "" && localRoomID != "" {
			var err error
			rid, err = tx.GetRoomIDByLocal(ctx, localRoomID)
			if err != nil {
				return err
			}
		}
		var err error
		room, err = tx.GetRoom(ctx, rid)
		if err != nil {
			return err
		}
		if room.State != store.RoomActive {
			return store.ErrNotFound
		}
		if room.Role == store.RoleMirror {
			targets = []string{room.OwnerDomain}
			return nil
		}
		servers, err := tx.ListRoomServers(ctx, room.ID)
		if err != nil {
			return err
		}
		for _, rs := range servers {
			if rs.UntilSeq == 0 {
				targets = append(targets, rs.Server)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	ev := protocol.EphemeralEvent{
		Type:     adapterv1.EventEphemeralTyping,
		Room:     room.ID,
		Sender:   sender,
		OriginTS: now.UnixMilli(),
		Content:  mustJSON(protocol.TypingContent{Typing: active, TTLMS: ttlMS}),
	}
	for _, peer := range targets {
		if !e.isPeerAllowed(peer) || e.isBlocked(ctx, store.BlockKindServer, peer) {
			continue
		}
		_ = e.remote.SendEphemeral(ctx, peer, ev)
	}
	return nil
}

// Ephemeral 实现 S2S 瞬态通道端点 POST /_kizuna/v1/ephemeral：接收正在输入、在线状态与流式草稿，不落盘不重试。
func (e *Engine) Ephemeral(ctx context.Context, origin string, ev protocol.EphemeralEvent) *protocol.Error {
	_, senderDom, err := fedid.ParseUser(ev.Sender)
	if err != nil {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid ephemeral sender %q", ev.Sender)
	}
	// 房间瞬态事件（typing/draft）可由发送方服务器发往持有方，或由房间持有方转发给其他参与服务器。
	fromRoomOwner := ev.Room != "" && fedid.Domain(ev.Room) == origin
	if senderDom != origin && !fromRoomOwner {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "ephemeral sender must belong to origin %s", origin)
	}
	if kind, blocked := e.blockedKind(ctx, ev.Sender, senderDom); blocked {
		e.metrics.ObserveBlocked(kind)
		e.log.Info("dropped ephemeral from blocked sender", "kind", kind, "sender", ev.Sender, "origin", origin)
		return nil
	}
	if !e.capable(adapterv1.CapabilityCoreEphemeral) {
		return nil
	}

	switch ev.Type {
	case adapterv1.EventEphemeralTyping:
		var c protocol.TypingContent
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid typing content")
		}
		var (
			room    store.Room
			localID string
			forward []string
		)
		err := e.store.View(ctx, func(tx store.Tx) error {
			var err error
			room, err = tx.GetRoom(ctx, ev.Room)
			if err != nil {
				return err
			}
			if room.State != store.RoomActive {
				return store.ErrNotFound
			}
			m, err := tx.GetMember(ctx, ev.Room, ev.Sender)
			if err != nil || !m.Active {
				return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "sender is not a room member")
			}
			localID, err = tx.GetLocalRoomID(ctx, ev.Room)
			if err != nil {
				return err
			}
			if room.Role == store.RoleOwner {
				servers, err := tx.ListRoomServers(ctx, room.ID)
				if err != nil {
					return err
				}
				for _, rs := range servers {
					if rs.UntilSeq == 0 && rs.Server != origin {
						forward = append(forward, rs.Server)
					}
				}
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return e.protocolError(err, "ephemeral_typing")
		}
		_ = e.site.PushEphemeral(ctx, localID, adapterv1.EphemeralEventRequest{
			Kind:               adapterv1.EphemeralKindTyping,
			SenderFederationID: ev.Sender,
			Active:             c.Typing,
			TTLMS:              c.TTLMS,
		})
		for _, peer := range forward {
			if e.isPeerAllowed(peer) && !e.isBlocked(ctx, store.BlockKindServer, peer) {
				_ = e.remote.SendEphemeral(ctx, peer, ev)
			}
		}
		return nil

	case adapterv1.EventEphemeralPresence:
		var c protocol.PresenceContent
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid presence content")
		}
		var localRooms []string
		if err := e.store.View(ctx, func(tx store.Tx) error {
			rooms, err := tx.ListUserRooms(ctx, ev.Sender)
			if err != nil {
				return err
			}
			for _, rid := range rooms {
				if localID, err := tx.GetLocalRoomID(ctx, rid); err == nil {
					localRooms = append(localRooms, localID)
				}
			}
			return nil
		}); err != nil {
			return protocol.Internal()
		}
		for _, localID := range localRooms {
			_ = e.site.PushEphemeral(ctx, localID, adapterv1.EphemeralEventRequest{
				Kind:               adapterv1.EphemeralKindPresence,
				SenderFederationID: ev.Sender,
				Active:             c.Online,
				TTLMS:              c.TTLMS,
			})
		}
		return nil

	case adapterv1.EventEphemeralDraft:
		var c protocol.DraftContent
		if err := json.Unmarshal(ev.Content, &c); err != nil || strings.TrimSpace(c.TxnID) == "" || c.Rev < 1 {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid draft content")
		}
		if !c.Cancelled && len(c.Body) > e.drafts.maxBytes {
			return nil
		}
		var (
			room    store.Room
			localID string
			forward []string
		)
		err := e.store.View(ctx, func(tx store.Tx) error {
			var gerr error
			room, gerr = tx.GetRoom(ctx, ev.Room)
			if gerr != nil {
				return gerr
			}
			if room.State != store.RoomActive {
				return store.ErrNotFound
			}
			m, gerr := tx.GetMember(ctx, ev.Room, ev.Sender)
			if gerr != nil || !m.Active {
				return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "sender is not a room member")
			}
			localID, gerr = tx.GetLocalRoomID(ctx, ev.Room)
			if gerr != nil {
				return gerr
			}
			if room.Role == store.RoleOwner {
				servers, gerr := tx.ListRoomServers(ctx, room.ID)
				if gerr != nil {
					return gerr
				}
				for _, rs := range servers {
					if rs.UntilSeq == 0 && rs.Server != origin {
						forward = append(forward, rs.Server)
					}
				}
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return e.protocolError(err, "ephemeral_draft")
		}
		// 持有方即使本站站点未启用草稿能力，仍按瞬态通道路由转发给其他参与服务器。
		if e.drafts.acceptInbound(draftStreamKey{room: ev.Room, sender: ev.Sender, txnID: c.TxnID}, c.Rev, c.TTLMS, c.Cancelled, e.now()) {
			if e.capable(adapterv1.CapabilityCoreDraft) {
				_ = e.site.PushEphemeral(ctx, localID, adapterv1.EphemeralEventRequest{
					Kind:               adapterv1.EphemeralKindDraft,
					SenderFederationID: ev.Sender,
					Active:             !c.Cancelled,
					TTLMS:              c.TTLMS,
					TxnID:              c.TxnID,
					Rev:                c.Rev,
					Body:               c.Body,
					Cancelled:          c.Cancelled,
				})
			}
			e.fanoutEphemeral(ctx, forward, ev)
		}
		return nil

	default:
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "unsupported ephemeral type %q", ev.Type)
	}
}
