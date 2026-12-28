package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// DefaultCases 返回全部已注册的一致性测试用例（按分组有序排列）。
func DefaultCases() []Case {
	return append([]Case{
		{
			ID:          "auth.reject_missing_secret",
			Group:       "auth",
			Description: "缺少共享密钥鉴权头时返回 401 UNAUTHORIZED",
			Run:         caseAuthRejectMissingSecret,
		},
		{
			ID:          "auth.reject_wrong_secret",
			Group:       "auth",
			Description: "共享密钥错误时返回 401 UNAUTHORIZED",
			Run:         caseAuthRejectWrongSecret,
		},
		{
			ID:          "capabilities.declare_v1",
			Group:       "capabilities",
			Description: "GET /capabilities 声明适配接口版本 v1 与有效能力列表",
			Run:         caseCapabilitiesDeclareV1,
		},
		{
			ID:          "shadow_users.idempotent_upsert_and_persistence",
			Group:       "shadow-users",
			Description: "影子用户按 federation_id 幂等写入并可通过单项与分页查询重建",
			Run:         caseShadowUserIdempotentAndPersistence,
		},
		{
			ID:          "shadow_users.cannot_login",
			Group:       "shadow-users",
			Description: "影子用户不可登录且禁止执行本地用户特权操作",
			Run:         caseShadowUserCannotLogin,
		},
		{
			ID:          "mirror_rooms.idempotent_upsert_and_persistence",
			Group:       "mirror-rooms",
			Description: "镜像房间按 federation_room_id 幂等写入并可通过查询与列表重建",
			Run:         caseMirrorRoomIdempotentAndPersistence,
		},
		{
			ID:           "messages.idempotent_write_and_federation_id_persistence",
			Group:        "write-idempotency",
			Description:  "代写消息按 federation_id 幂等、持久化映射且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseMessageIdempotentWriteAndPersistence,
		},
		{
			ID:           "messages.ack_idempotent_and_persistence",
			Group:        "write-idempotency",
			Description:  "回声确认凭 txn_id 幂等落定并持久化 federation_id 与 seq",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseMessageAckIdempotentAndPersistence,
		},
		{
			ID:           "messages.unknown_type_uses_fallback_text",
			Group:        "write-idempotency",
			Description:  "代写未知命名空间事件类型时使用 fallback_text 正常落盘",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseMessageUnknownTypeFallback,
		},
		{
			ID:          "outbox.monotonic_cursor",
			Group:       "outbox",
			Description: "发件箱游标严格单调递增、断点续拉无重无漏且同 txn_id 邀请不产生重复事件",
			Run:         caseOutboxMonotonicCursor,
		},
		{
			ID:          "outbox.long_poll_wait",
			Group:       "outbox",
			Description: "发件箱支持长轮询：空闲超时返回空批次、事件到达立即返回",
			Run:         caseOutboxLongPollWait,
		},
		{
			ID:          "queries.local_user_room_and_members",
			Group:       "queries",
			Description: "本地用户资料与隐私设置、联邦房间重建列表及成员查询符合契约",
			Run:         caseQueriesLocalUserRoomAndMembers,
		},
		{
			ID:           "edit.idempotent_update",
			Group:        "compliance",
			Description:  "合规执行代写编辑并按 edit_federation_id 幂等且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreEdit},
			Run:          caseEditIdempotentUpdate,
		},
		{
			ID:           "redact.mandatory_execution",
			Group:        "compliance",
			Description:  "合规执行代写撤回、清除正文并按 redact_federation_id 幂等且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRedact},
			Run:          caseRedactMandatoryExecution,
		},
	}, slices.Concat(p1Cases(), p2Cases(), p3Cases(), p4Cases(), v1ExtCases(), successionCases())...)
}

func caseAuthRejectMissingSecret(ctx context.Context, env *Env) error {
	for _, path := range []string{"/capabilities", "/outbox"} {
		resp, err := env.Client.DoWithAuth(ctx, http.MethodGet, path, nil, "")
		if err != nil {
			return err
		}
		if err := assertErrorResponse(resp, http.StatusUnauthorized, adapterv1.ErrorCodeUnauthorized); err != nil {
			return fmt.Errorf("GET %s without Authorization: %w", path, err)
		}
	}
	return nil
}

func caseAuthRejectWrongSecret(ctx context.Context, env *Env) error {
	resp, err := env.Client.DoWithAuth(ctx, http.MethodGet, "/capabilities", nil, adapterv1.AuthSchemeBearer+"wrong-"+env.Config.Secret)
	if err != nil {
		return err
	}
	return assertErrorResponse(resp, http.StatusUnauthorized, adapterv1.ErrorCodeUnauthorized)
}

func caseCapabilitiesDeclareV1(ctx context.Context, env *Env) error {
	caps, _, err := env.Client.GetCapabilities(ctx)
	if err != nil {
		return err
	}
	if caps.AdapterVersion != adapterv1.AdapterVersion {
		return fmt.Errorf("adapter_version = %q, want %q", caps.AdapterVersion, adapterv1.AdapterVersion)
	}
	if len(caps.Capabilities) == 0 {
		return fmt.Errorf("capabilities list is empty; expected at least %q", adapterv1.CapabilityCoreText)
	}
	if slices.Contains(caps.Capabilities, adapterv1.CapabilityExtBotFunctions) && !slices.Contains(caps.Capabilities, adapterv1.CapabilityExtCard) {
		return fmt.Errorf("%s requires %s", adapterv1.CapabilityExtBotFunctions, adapterv1.CapabilityExtCard)
	}
	return nil
}

func caseShadowUserIdempotentAndPersistence(ctx context.Context, env *Env) error {
	fedID := fmt.Sprintf("shadow-%s@site-b.example", env.RunID)

	first, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID: fedID,
		DisplayName:  "Alice Original",
		AvatarURL:    "https://site-a.example/media/avatar-1",
	})
	if err != nil {
		return err
	}
	if first.LocalUserID == "" {
		return fmt.Errorf("first upsert returned empty local_user_id")
	}
	if first.FederationID != fedID {
		return fmt.Errorf("first upsert federation_id = %q, want %q", first.FederationID, fedID)
	}

	second, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID: fedID,
		DisplayName:  "Alice Renamed",
		AvatarURL:    "https://site-a.example/media/avatar-2",
	})
	if err != nil {
		return err
	}
	if second.LocalUserID != first.LocalUserID {
		return fmt.Errorf("idempotency broken: second upsert local_user_id = %q, first = %q", second.LocalUserID, first.LocalUserID)
	}
	if second.DisplayName != "Alice Renamed" {
		return fmt.Errorf("display_name not updated: got %q, want %q", second.DisplayName, "Alice Renamed")
	}

	got, _, err := env.Client.GetShadowUser(ctx, fedID)
	if err != nil {
		return err
	}
	if got.LocalUserID != first.LocalUserID || got.FederationID != fedID || got.DisplayName != "Alice Renamed" {
		return fmt.Errorf("GET /shadow-users/%s mismatch: %+v", fedID, got)
	}

	found, err := findInPages(ctx, func(ctx context.Context, cursor string) ([]adapterv1.ShadowUser, string, bool, error) {
		page, _, err := env.Client.ListShadowUsers(ctx, cursor, 100)
		return page.Items, page.NextCursor, page.HasMore, err
	}, func(u adapterv1.ShadowUser) bool { return u.FederationID == fedID })
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("shadow user %q not found via paginated GET /shadow-users", fedID)
	}
	return nil
}

func caseShadowUserCannotLogin(ctx context.Context, env *Env) error {
	fedID := fmt.Sprintf("nologin-%s@site-b.example", env.RunID)

	shadow, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID: fedID,
		DisplayName:  "Remote Shadow",
	})
	if err != nil {
		return err
	}
	if shadow.CanLogin {
		return fmt.Errorf("PUT /shadow-users returned can_login=true for shadow user %q", fedID)
	}

	gotShadow, _, err := env.Client.GetShadowUser(ctx, fedID)
	if err != nil {
		return err
	}
	if gotShadow.CanLogin {
		return fmt.Errorf("GET /shadow-users/%s returned can_login=true", fedID)
	}

	localUser, _, err := env.Client.GetLocalUser(ctx, shadow.LocalUserID)
	if err != nil {
		return fmt.Errorf("GET /users/%s for shadow user: %w", shadow.LocalUserID, err)
	}
	if !localUser.IsShadow || localUser.CanLogin {
		return fmt.Errorf("GET /users/%s returned is_shadow=%v can_login=%v, want is_shadow=true can_login=false", shadow.LocalUserID, localUser.IsShadow, localUser.CanLogin)
	}

	// 验证影子用户不能以本地操作者身份开启联邦。
	if env.Config.RoomID != "" {
		resp, err := env.Client.Do(ctx, http.MethodPut, "/rooms/"+env.Config.RoomID+"/federation", adapterv1.EnableFederationRequest{
			ActorLocalUserID: shadow.LocalUserID,
			FederationRoomID: fmt.Sprintf("01J9Z8FORBID%s@site-a.example", strings.ToUpper(env.RunID)),
			Role:             adapterv1.FederationRoleOwner,
			OwnerDomain:      "site-a.example",
		})
		if err != nil {
			return err
		}
		if err := assertErrorResponse(resp, http.StatusForbidden, adapterv1.ErrorCodeShadowUserForbidden); err != nil {
			return fmt.Errorf("shadow user enabling room federation must be rejected: %w", err)
		}
	}

	// 若配置了登录探测端点，进一步黑盒验证普通用户可登录而影子用户被拒绝。
	if env.Config.LoginProbeURL != "" {
		if env.Config.LocalUserID != "" {
			okResp, err := env.Client.PostAbsolute(ctx, env.Config.LoginProbeURL, map[string]string{
				"user_id": env.Config.LocalUserID,
			})
			if err != nil {
				return fmt.Errorf("login probe for normal user %q: %w", env.Config.LocalUserID, err)
			}
			if okResp.StatusCode != http.StatusOK {
				return fmt.Errorf("login probe for normal user %q returned %d, want 200 (body=%s)", env.Config.LocalUserID, okResp.StatusCode, string(okResp.Body))
			}
		}

		for _, probeBody := range []map[string]string{
			{"user_id": shadow.LocalUserID},
			{"user_id": shadow.FederationID},
		} {
			denyResp, err := env.Client.PostAbsolute(ctx, env.Config.LoginProbeURL, probeBody)
			if err != nil {
				return fmt.Errorf("login probe for shadow user %v: %w", probeBody, err)
			}
			if denyResp.StatusCode != http.StatusForbidden && denyResp.StatusCode != http.StatusUnauthorized {
				return fmt.Errorf("shadow user login probe (%v) returned %d, want 401/403 (body=%s)", probeBody, denyResp.StatusCode, string(denyResp.Body))
			}
		}
	}

	return nil
}

func caseMirrorRoomIdempotentAndPersistence(ctx context.Context, env *Env) error {
	fedRoomID := fmt.Sprintf("01J9Z8MIRROR%s@site-b.example", strings.ToUpper(env.RunID))

	first, _, err := env.Client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: fedRoomID,
		OwnerDomain:      "site-b.example",
		Name:             "Mirror Room A",
		Kind:             adapterv1.RoomKindGroup,
	})
	if err != nil {
		return err
	}
	if first.LocalRoomID == "" || first.FederationRoomID != fedRoomID {
		return fmt.Errorf("unexpected first mirror room: %+v", first)
	}

	second, _, err := env.Client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: fedRoomID,
		OwnerDomain:      "site-b.example",
		Name:             "Mirror Room Renamed",
		Kind:             adapterv1.RoomKindGroup,
	})
	if err != nil {
		return err
	}
	if second.LocalRoomID != first.LocalRoomID {
		return fmt.Errorf("idempotency broken: second local_room_id=%q, first=%q", second.LocalRoomID, first.LocalRoomID)
	}
	if second.Name != "Mirror Room Renamed" {
		return fmt.Errorf("mirror room name not updated: got %q", second.Name)
	}

	got, _, err := env.Client.GetMirrorRoom(ctx, fedRoomID)
	if err != nil {
		return err
	}
	if got.LocalRoomID != first.LocalRoomID || got.FederationRoomID != fedRoomID {
		return fmt.Errorf("GET /mirror-rooms/%s mismatch: %+v", fedRoomID, got)
	}

	found, err := findInPages(ctx, func(ctx context.Context, cursor string) ([]adapterv1.MirrorRoom, string, bool, error) {
		page, _, err := env.Client.ListMirrorRooms(ctx, cursor, 100)
		return page.Items, page.NextCursor, page.HasMore, err
	}, func(r adapterv1.MirrorRoom) bool { return r.FederationRoomID == fedRoomID })
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("mirror room %q not found via paginated GET /mirror-rooms", fedRoomID)
	}
	return nil
}

func caseMessageIdempotentWriteAndPersistence(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "idem")
	if err != nil {
		return err
	}

	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	msgFedID := fmt.Sprintf("01J9Z8MSG%s01@site-b.example", strings.ToUpper(env.RunID))
	req := adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"hello federation"}`),
		FallbackText:       "hello federation",
		OriginTS:           time.Now().UTC().UnixMilli(),
	}

	first, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, req)
	if err != nil {
		return err
	}
	if first.LocalMessageID == "" || first.FederationID != msgFedID || first.Seq != 1 {
		return fmt.Errorf("unexpected first WriteRoomMessage response: %+v", first)
	}

	second, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, req)
	if err != nil {
		return err
	}
	if second.LocalMessageID != first.LocalMessageID {
		return fmt.Errorf("duplicate write created new local_message_id %q (first=%q)", second.LocalMessageID, first.LocalMessageID)
	}
	if second.FederationID != msgFedID {
		return fmt.Errorf("second write federation_id = %q, want %q", second.FederationID, msgFedID)
	}

	listed, _, err := env.Client.ListRoomMessages(ctx, room.LocalRoomID, msgFedID)
	if err != nil {
		return err
	}
	if len(listed.Items) != 1 {
		return fmt.Errorf("GET /rooms/%s/messages?federation_id=%s returned %d items, want 1", room.LocalRoomID, msgFedID, len(listed.Items))
	}
	if listed.Items[0].LocalMessageID != first.LocalMessageID || listed.Items[0].FederationID != msgFedID || listed.Items[0].Seq != 1 {
		return fmt.Errorf("persisted message mismatch: %+v", listed.Items[0])
	}

	// 验证代写入站消息绝不会回流发件箱造成死循环。
	afterPoll, _, err := env.Client.PollOutbox(ctx, outboxBefore, 50, 0)
	if err != nil {
		return err
	}
	if len(afterPoll.Events) > 0 {
		return fmt.Errorf("write-on-behalf leaked %d event(s) back into outbox (first=%s)", len(afterPoll.Events), afterPoll.Events[0].EventID)
	}
	return nil
}

func caseMessageAckIdempotentAndPersistence(ctx context.Context, env *Env) error {
	if env.Config.RoomID == "" || env.Config.PendingTxnID == "" {
		return Skip("requires RoomID and PendingTxnID fixtures to verify echo ack persistence")
	}

	// 先验证未知 txn_id 返回 404 NOT_FOUND。
	unknownResp, err := env.Client.Do(ctx, http.MethodPost, "/rooms/"+env.Config.RoomID+"/messages/ack", adapterv1.AckMessageRequest{
		TxnID:        "nonexistent-txn-" + env.RunID,
		FederationID: fmt.Sprintf("01J9Z8ACK%s00@site-a.example", strings.ToUpper(env.RunID)),
		Seq:          1,
	})
	if err != nil {
		return err
	}
	if err := assertErrorResponse(unknownResp, http.StatusNotFound, adapterv1.ErrorCodeNotFound); err != nil {
		return fmt.Errorf("unknown txn_id ack: %w", err)
	}

	ackFedID := fmt.Sprintf("01J9Z8ACK%s01@site-a.example", strings.ToUpper(env.RunID))
	req := adapterv1.AckMessageRequest{
		TxnID:        env.Config.PendingTxnID,
		FederationID: ackFedID,
		Seq:          101,
	}
	first, _, err := env.Client.AckRoomMessage(ctx, env.Config.RoomID, req)
	if err != nil {
		return err
	}
	if first.LocalMessageID == "" || first.FederationID != ackFedID || first.Seq != 101 || first.TxnID != env.Config.PendingTxnID {
		return fmt.Errorf("unexpected first ack response: %+v", first)
	}

	second, _, err := env.Client.AckRoomMessage(ctx, env.Config.RoomID, req)
	if err != nil {
		return err
	}
	if second.LocalMessageID != first.LocalMessageID || second.FederationID != ackFedID {
		return fmt.Errorf("ack idempotency broken: first=%+v, second=%+v", first, second)
	}

	listed, _, err := env.Client.ListRoomMessages(ctx, env.Config.RoomID, ackFedID)
	if err != nil {
		return err
	}
	if len(listed.Items) != 1 || listed.Items[0].LocalMessageID != first.LocalMessageID {
		return fmt.Errorf("acked message not persisted by federation_id=%q: %+v", ackFedID, listed.Items)
	}
	return nil
}

func caseMessageUnknownTypeFallback(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "fallback")
	if err != nil {
		return err
	}
	msgFedID := fmt.Sprintf("01J9Z8EXT%s01@site-b.example", strings.ToUpper(env.RunID))
	const fallback = "[扩展消息] 未知类型回退文本"
	got, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                2,
		SenderFederationID: shadow.FederationID,
		EventType:          "x.conformance.example.custom_card",
		Content:            json.RawMessage(`{"title":"custom"}`),
		FallbackText:       fallback,
		OriginTS:           time.Now().UTC().UnixMilli(),
	})
	if err != nil {
		return err
	}
	if got.FallbackText != fallback || got.FederationID != msgFedID {
		return fmt.Errorf("fallback message mismatch: %+v", got)
	}
	return nil
}

func caseOutboxMonotonicCursor(ctx context.Context, env *Env) error {
	if env.Config.RoomID == "" || env.Config.LocalUserID == "" {
		return Skip("requires RoomID and LocalUserID fixtures to generate outbox events")
	}

	baseCursor, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	fedRoomID := fmt.Sprintf("01J9Z8ROOM%s@site-a.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.EnableRoomFederation(ctx, env.Config.RoomID, adapterv1.EnableFederationRequest{
		ActorLocalUserID: env.Config.LocalUserID,
		FederationRoomID: fedRoomID,
		Role:             adapterv1.FederationRoleOwner,
		OwnerDomain:      "site-a.example",
	}); err != nil {
		return fmt.Errorf("enable federation: %w", err)
	}

	txn1 := "txn-inv-1-" + env.RunID
	inv1a, _, err := env.Client.InviteRemoteUser(ctx, env.Config.RoomID, adapterv1.InviteRemoteUserRequest{
		ActorLocalUserID:   env.Config.LocalUserID,
		TargetFederationID: fmt.Sprintf("invitee1-%s@site-b.example", env.RunID),
		TxnID:              txn1,
	})
	if err != nil {
		return fmt.Errorf("invite 1: %w", err)
	}
	// 相同 txn_id 重复邀请必须幂等，不生成第二条发件箱事件。
	inv1b, _, err := env.Client.InviteRemoteUser(ctx, env.Config.RoomID, adapterv1.InviteRemoteUserRequest{
		ActorLocalUserID:   env.Config.LocalUserID,
		TargetFederationID: fmt.Sprintf("invitee1-%s@site-b.example", env.RunID),
		TxnID:              txn1,
	})
	if err != nil {
		return fmt.Errorf("invite 1 retry: %w", err)
	}
	if inv1b.InvitationID != inv1a.InvitationID {
		return fmt.Errorf("invite idempotency broken: first=%q second=%q", inv1a.InvitationID, inv1b.InvitationID)
	}

	txn2 := "txn-inv-2-" + env.RunID
	if _, _, err := env.Client.InviteRemoteUser(ctx, env.Config.RoomID, adapterv1.InviteRemoteUserRequest{
		ActorLocalUserID:   env.Config.LocalUserID,
		TargetFederationID: fmt.Sprintf("invitee2-%s@site-b.example", env.RunID),
		TxnID:              txn2,
	}); err != nil {
		return fmt.Errorf("invite 2: %w", err)
	}

	batch, _, err := env.Client.PollOutbox(ctx, baseCursor, 50, 0)
	if err != nil {
		return err
	}
	if len(batch.Events) < 2 {
		return fmt.Errorf("expected at least 2 outbox events after invitations, got %d", len(batch.Events))
	}

	// 验证游标严格单调递增、event_id 唯一、且 txn1 仅出现一次。
	seenEventIDs := make(map[string]bool, len(batch.Events))
	txn1Count := 0
	prevCursor := baseCursor
	for i, ev := range batch.Events {
		if ev.Cursor == "" || ev.EventID == "" {
			return fmt.Errorf("event[%d] missing cursor or event_id: %+v", i, ev)
		}
		if seenEventIDs[ev.EventID] {
			return fmt.Errorf("duplicate outbox event_id %q", ev.EventID)
		}
		seenEventIDs[ev.EventID] = true
		if prevCursor != "" && compareCursors(ev.Cursor, prevCursor) <= 0 {
			return fmt.Errorf("outbox cursor not strictly monotonic at index %d: %q <= %q", i, ev.Cursor, prevCursor)
		}
		prevCursor = ev.Cursor
		if ev.TxnID == txn1 {
			txn1Count++
		}
	}
	if txn1Count != 1 {
		return fmt.Errorf("idempotent invite txn_id=%q produced %d outbox events, want 1", txn1, txn1Count)
	}
	if batch.NextCursor != batch.Events[len(batch.Events)-1].Cursor {
		return fmt.Errorf("next_cursor=%q != last event cursor %q", batch.NextCursor, batch.Events[len(batch.Events)-1].Cursor)
	}

	// 验证从第一条事件游标断点续拉不会重复返回第一条，并保留后续事件。
	resumed, _, err := env.Client.PollOutbox(ctx, batch.Events[0].Cursor, 50, 0)
	if err != nil {
		return err
	}
	if len(resumed.Events) != len(batch.Events)-1 {
		return fmt.Errorf("resumed poll from %q returned %d events, want %d", batch.Events[0].Cursor, len(resumed.Events), len(batch.Events)-1)
	}
	if resumed.Events[0].EventID != batch.Events[1].EventID {
		return fmt.Errorf("resumed first event = %q, want %q", resumed.Events[0].EventID, batch.Events[1].EventID)
	}

	// 末尾游标再次拉取应为空且 next_cursor 不倒退。
	tailCursor := batch.NextCursor
	empty, _, err := env.Client.PollOutbox(ctx, tailCursor, 50, 0)
	if err != nil {
		return err
	}
	if len(empty.Events) != 0 {
		return fmt.Errorf("expected empty outbox at tail cursor %q, got %d events", tailCursor, len(empty.Events))
	}
	if empty.NextCursor != tailCursor {
		return fmt.Errorf("empty outbox changed next_cursor from %q to %q", tailCursor, empty.NextCursor)
	}

	// 再触发一条新事件，确认新游标严格大于先前尾部游标。
	if _, _, err := env.Client.InviteRemoteUser(ctx, env.Config.RoomID, adapterv1.InviteRemoteUserRequest{
		ActorLocalUserID:   env.Config.LocalUserID,
		TargetFederationID: fmt.Sprintf("invitee3-%s@site-b.example", env.RunID),
		TxnID:              "txn-inv-3-" + env.RunID,
	}); err != nil {
		return fmt.Errorf("invite 3: %w", err)
	}
	afterNew, _, err := env.Client.PollOutbox(ctx, tailCursor, 50, 0)
	if err != nil {
		return err
	}
	if len(afterNew.Events) < 1 {
		return fmt.Errorf("expected new outbox event after invite 3")
	}
	if compareCursors(afterNew.Events[0].Cursor, tailCursor) <= 0 {
		return fmt.Errorf("new outbox event cursor %q <= previous tail %q", afterNew.Events[0].Cursor, tailCursor)
	}
	return nil
}

func caseOutboxLongPollWait(ctx context.Context, env *Env) error {
	tailCursor, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	// 空闲长轮询 1 秒应正常返回空列表且游标不变。
	empty, _, err := env.Client.PollOutbox(ctx, tailCursor, 10, 1)
	if err != nil {
		return err
	}
	if len(empty.Events) != 0 || empty.NextCursor != tailCursor {
		return fmt.Errorf("idle long-poll returned events=%d next_cursor=%q (want 0, %q)", len(empty.Events), empty.NextCursor, tailCursor)
	}

	if env.Config.RoomID == "" || env.Config.LocalUserID == "" {
		return nil
	}

	// 确保房间已开启联邦，然后验证事件到达时 wait=3 的长轮询立即唤醒返回。
	fedRoomID := fmt.Sprintf("01J9Z8ROOM%s@site-a.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.EnableRoomFederation(ctx, env.Config.RoomID, adapterv1.EnableFederationRequest{
		ActorLocalUserID: env.Config.LocalUserID,
		FederationRoomID: fedRoomID,
		Role:             adapterv1.FederationRoleOwner,
		OwnerDomain:      "site-a.example",
	}); err != nil {
		return err
	}
	tailCursor, err = drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	type pollResult struct {
		resp    adapterv1.OutboxResponse
		elapsed time.Duration
		err     error
	}
	ch := make(chan pollResult, 1)
	go func() {
		start := time.Now()
		resp, _, err := env.Client.PollOutbox(ctx, tailCursor, 10, 3)
		ch <- pollResult{resp: resp, elapsed: time.Since(start), err: err}
	}()

	time.Sleep(80 * time.Millisecond)
	if _, _, err := env.Client.InviteRemoteUser(ctx, env.Config.RoomID, adapterv1.InviteRemoteUserRequest{
		ActorLocalUserID:   env.Config.LocalUserID,
		TargetFederationID: fmt.Sprintf("longpoll-%s@site-b.example", env.RunID),
		TxnID:              "txn-lp-" + env.RunID,
	}); err != nil {
		return err
	}

	res := <-ch
	if res.err != nil {
		return res.err
	}
	if len(res.resp.Events) == 0 {
		return fmt.Errorf("long-poll returned no events after concurrent invitation")
	}
	if res.elapsed >= 2*time.Second {
		return fmt.Errorf("long-poll took %s; expected early wake-up on new event", res.elapsed)
	}
	return nil
}

func caseQueriesLocalUserRoomAndMembers(ctx context.Context, env *Env) error {
	if env.Config.RoomID == "" || env.Config.LocalUserID == "" {
		return Skip("requires RoomID and LocalUserID fixtures")
	}

	user, _, err := env.Client.GetLocalUser(ctx, env.Config.LocalUserID)
	if err != nil {
		return err
	}
	if user.LocalUserID != env.Config.LocalUserID || user.IsShadow || !user.CanLogin {
		return fmt.Errorf("unexpected local user response: %+v", user)
	}

	fedRoomID := fmt.Sprintf("01J9Z8ROOM%s@site-a.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.EnableRoomFederation(ctx, env.Config.RoomID, adapterv1.EnableFederationRequest{
		ActorLocalUserID: env.Config.LocalUserID,
		FederationRoomID: fedRoomID,
		Role:             adapterv1.FederationRoleOwner,
		OwnerDomain:      "site-a.example",
	}); err != nil {
		return fmt.Errorf("enable federation before room query: %w", err)
	}

	room, _, err := env.Client.GetRoom(ctx, env.Config.RoomID)
	if err != nil {
		return err
	}
	if room.LocalRoomID != env.Config.RoomID || room.FederationRoomID != fedRoomID {
		return fmt.Errorf("GET /rooms/%s returned %+v", env.Config.RoomID, room)
	}

	// 验证可通过 GET /rooms?role=owner 重建持有方联邦房间映射。
	foundOwnerRoom, err := findInPages(ctx, func(ctx context.Context, cursor string) ([]adapterv1.Room, string, bool, error) {
		page, _, err := env.Client.ListFederatedRooms(ctx, adapterv1.FederationRoleOwner, cursor, 100)
		return page.Items, page.NextCursor, page.HasMore, err
	}, func(r adapterv1.Room) bool {
		return r.LocalRoomID == env.Config.RoomID && r.FederationRoomID == fedRoomID
	})
	if err != nil {
		return err
	}
	if !foundOwnerRoom {
		return fmt.Errorf("owner room %q (%s) not found via paginated GET /rooms?role=owner", env.Config.RoomID, fedRoomID)
	}

	members, _, err := env.Client.ListRoomMembers(ctx, env.Config.RoomID)
	if err != nil {
		return err
	}
	if len(members.Items) == 0 {
		return fmt.Errorf("GET /rooms/%s/members returned empty member list", env.Config.RoomID)
	}
	return nil
}

func caseEditIdempotentUpdate(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "edit")
	if err != nil {
		return err
	}
	msgFedID := fmt.Sprintf("01J9Z8EDIT%s01@site-b.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"before edit"}`),
		FallbackText:       "before edit",
		OriginTS:           time.Now().UTC().UnixMilli(),
	}); err != nil {
		return err
	}

	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	editReq := adapterv1.EditMessageRequest{
		EditFederationID:   fmt.Sprintf("01J9Z8EDIT%s02@site-b.example", strings.ToUpper(env.RunID)),
		SenderFederationID: shadow.FederationID,
		Seq:                2,
		Content:            json.RawMessage(`{"body":"after edit"}`),
		FallbackText:       "after edit",
	}
	first, _, err := env.Client.EditRoomMessage(ctx, room.LocalRoomID, msgFedID, editReq)
	if err != nil {
		return err
	}
	second, _, err := env.Client.EditRoomMessage(ctx, room.LocalRoomID, msgFedID, editReq)
	if err != nil {
		return err
	}
	if !first.Edited || !second.Edited || first.LocalMessageID != second.LocalMessageID || second.FallbackText != "after edit" {
		return fmt.Errorf("edit result mismatch: first=%+v second=%+v", first, second)
	}

	listed, _, err := env.Client.ListRoomMessages(ctx, room.LocalRoomID, msgFedID)
	if err != nil {
		return err
	}
	if len(listed.Items) != 1 || !listed.Items[0].Edited || listed.Items[0].FallbackText != "after edit" {
		return fmt.Errorf("persisted edited message mismatch: %+v", listed.Items)
	}

	afterPoll, _, err := env.Client.PollOutbox(ctx, outboxBefore, 50, 0)
	if err != nil {
		return err
	}
	if len(afterPoll.Events) > 0 {
		return fmt.Errorf("edit write-on-behalf leaked %d event(s) into outbox", len(afterPoll.Events))
	}
	return nil
}

func caseRedactMandatoryExecution(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "redact")
	if err != nil {
		return err
	}
	msgFedID := fmt.Sprintf("01J9Z8RED%s01@site-b.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"secret text to redact"}`),
		FallbackText:       "secret text to redact",
		OriginTS:           time.Now().UTC().UnixMilli(),
	}); err != nil {
		return err
	}

	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	redactReq := adapterv1.RedactMessageRequest{
		RedactFederationID: fmt.Sprintf("01J9Z8RED%s02@site-b.example", strings.ToUpper(env.RunID)),
		SenderFederationID: shadow.FederationID,
		Seq:                2,
		Reason:             "sender requested",
	}
	first, _, err := env.Client.RedactRoomMessage(ctx, room.LocalRoomID, msgFedID, redactReq)
	if err != nil {
		return err
	}
	second, _, err := env.Client.RedactRoomMessage(ctx, room.LocalRoomID, msgFedID, redactReq)
	if err != nil {
		return err
	}
	if !first.Redacted || !second.Redacted || second.FallbackText != "" {
		return fmt.Errorf("redacted message not cleared: first=%+v second=%+v", first, second)
	}
	if strings.Contains(string(second.Content), "secret text to redact") {
		return fmt.Errorf("redacted message content still contains original text: %s", string(second.Content))
	}

	listed, _, err := env.Client.ListRoomMessages(ctx, room.LocalRoomID, msgFedID)
	if err != nil {
		return err
	}
	if len(listed.Items) != 1 || !listed.Items[0].Redacted || listed.Items[0].FallbackText != "" {
		return fmt.Errorf("persisted redacted message mismatch: %+v", listed.Items)
	}

	afterPoll, _, err := env.Client.PollOutbox(ctx, outboxBefore, 50, 0)
	if err != nil {
		return err
	}
	if len(afterPoll.Events) > 0 {
		return fmt.Errorf("redact write-on-behalf leaked %d event(s) into outbox", len(afterPoll.Events))
	}
	return nil
}

func setupShadowAndMirrorRoom(ctx context.Context, env *Env, suffix string) (adapterv1.ShadowUser, adapterv1.MirrorRoom, error) {
	shadow, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID: fmt.Sprintf("writer-%s-%s@site-b.example", suffix, env.RunID),
		DisplayName:  "Remote Writer " + suffix,
	})
	if err != nil {
		return adapterv1.ShadowUser{}, adapterv1.MirrorRoom{}, err
	}
	room, _, err := env.Client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: fmt.Sprintf("01J9Z8RM%s%s@site-b.example", strings.ToUpper(suffix), strings.ToUpper(env.RunID)),
		OwnerDomain:      "site-b.example",
		Name:             "Mirror " + suffix,
		Kind:             adapterv1.RoomKindGroup,
	})
	if err != nil {
		return adapterv1.ShadowUser{}, adapterv1.MirrorRoom{}, err
	}
	return shadow, room, nil
}

func drainOutboxTail(ctx context.Context, client *Client) (string, error) {
	cursor := ""
	for range 20 {
		resp, _, err := client.PollOutbox(ctx, cursor, 200, 0)
		if err != nil {
			return "", err
		}
		cursor = resp.NextCursor
		if !resp.HasMore {
			return cursor, nil
		}
	}
	return cursor, nil
}

func findInPages[T any](
	ctx context.Context,
	fetch func(ctx context.Context, cursor string) (items []T, nextCursor string, hasMore bool, err error),
	match func(T) bool,
) (bool, error) {
	cursor := ""
	for range 20 {
		items, nextCursor, hasMore, err := fetch(ctx, cursor)
		if err != nil {
			return false, err
		}
		for _, item := range items {
			if match(item) {
				return true, nil
			}
		}
		if !hasMore || nextCursor == "" || nextCursor == cursor {
			return false, nil
		}
		cursor = nextCursor
	}
	return false, nil
}

func assertErrorResponse(resp RawResponse, wantStatus int, wantCode adapterv1.ErrorCode) error {
	if resp.StatusCode != wantStatus {
		return fmt.Errorf("status = %d, want %d (body=%s)", resp.StatusCode, wantStatus, string(resp.Body))
	}
	var errResp adapterv1.ErrorResponse
	if err := DecodeJSON(resp, &errResp); err != nil {
		return err
	}
	if errResp.Error.Code != wantCode {
		return fmt.Errorf("error.code = %q, want %q (body=%s)", errResp.Error.Code, wantCode, string(resp.Body))
	}
	return nil
}

// compareCursors 比较两个发件箱游标的先后顺序。
// 若两者均可解析为十进制无符号整数，则按数值大小比较；否则按字典序比较。
func compareCursors(a, b string) int {
	au, aErr := strconv.ParseUint(a, 10, 64)
	bu, bErr := strconv.ParseUint(b, 10, 64)
	if aErr == nil && bErr == nil {
		switch {
		case au < bu:
			return -1
		case au > bu:
			return 1
		default:
			return 0
		}
	}
	return strings.Compare(a, b)
}
