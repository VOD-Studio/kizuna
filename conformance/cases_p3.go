package conformance

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// p3Cases 返回跨站私聊、已读水位与瞬态通道（P3）一致性用例。
func p3Cases() []Case {
	return []Case{
		{
			ID:           "dm.open_idempotent_and_reject_shadow",
			Group:        "dm",
			Description:  "发起跨站私聊按 txn_id 幂等且由发起方持有，影子用户发起返回 403 SHADOW_USER_FORBIDDEN",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreDM},
			Run:          caseDMOpenIdempotentAndRejectShadow,
		},
		{
			ID:           "read.receipt_monotonic_and_no_outbox",
			Group:        "read-receipts",
			Description:  "远端成员已读水位单调递增（不倒退）且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRead},
			Run:          caseReadReceiptMonotonic,
		},
		{
			ID:           "ephemeral.typing_and_presence_no_outbox",
			Group:        "ephemeral",
			Description:  "瞬态通道接收正在输入与在线状态返回 204 且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreEphemeral},
			Run:          caseEphemeralNoOutbox,
		},
	}
}

func caseDMOpenIdempotentAndRejectShadow(ctx context.Context, env *Env) error {
	if env.Config.LocalUserID == "" {
		return Skip("未配置本地用户（--local-user-id）")
	}
	shadow, _, err := setupShadowAndMirrorRoom(ctx, env, "p3dm")
	if err != nil {
		return err
	}

	// 1. 影子用户不得发起跨站私聊。
	fedRoomShadow := fmt.Sprintf("01J9Z8DMS%s00@site-a.example", strings.ToUpper(env.RunID))
	resp, err := env.Client.Do(ctx, http.MethodPost, "/direct-messages", adapterv1.OpenDirectMessageRequest{
		InitiatorLocalUserID: shadow.LocalUserID,
		TargetFederationID:   "peer-" + env.RunID + "@site-b.example",
		FederationRoomID:     fedRoomShadow,
		TxnID:                "txn-dm-shadow-" + env.RunID,
	})
	if err != nil {
		return err
	}
	if err := assertErrorResponse(resp, http.StatusForbidden, adapterv1.ErrorCodeShadowUserForbidden); err != nil {
		return fmt.Errorf("shadow user open DM: %w", err)
	}

	// 2. 普通本地用户发起私聊按 txn_id 幂等，且角色为 owner、类别为 direct。
	fedRoomID := fmt.Sprintf("01J9Z8DMO%s00@site-a.example", strings.ToUpper(env.RunID))
	req := adapterv1.OpenDirectMessageRequest{
		InitiatorLocalUserID: env.Config.LocalUserID,
		TargetFederationID:   shadow.FederationID,
		FederationRoomID:     fedRoomID,
		TxnID:                "txn-dm-" + env.RunID,
	}
	first, _, err := env.Client.OpenDirectMessage(ctx, req)
	if err != nil {
		return err
	}
	if first.Kind != adapterv1.RoomKindDirect || first.Role != adapterv1.FederationRoleOwner || !first.Federated || first.FederationRoomID != fedRoomID {
		return fmt.Errorf("DM room metadata mismatch: %+v", first)
	}
	second, _, err := env.Client.OpenDirectMessage(ctx, req)
	if err != nil {
		return err
	}
	if second.LocalRoomID != first.LocalRoomID || second.FederationRoomID != first.FederationRoomID {
		return fmt.Errorf("DM open not idempotent: first=%+v second=%+v", first, second)
	}
	return nil
}

func caseReadReceiptMonotonic(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "p3rd")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	r1, _, err := env.Client.UpdateReadReceipt(ctx, room.LocalRoomID, adapterv1.UpdateReadReceiptRequest{
		FederationUserID: shadow.FederationID,
		LastReadSeq:      10,
	})
	if err != nil {
		return err
	}
	if r1.LastReadSeq != 10 || r1.FederationUserID != shadow.FederationID {
		return fmt.Errorf("first read receipt mismatch: %+v", r1)
	}

	// 乱序/更小序号不得令已读水位倒退。
	r2, _, err := env.Client.UpdateReadReceipt(ctx, room.LocalRoomID, adapterv1.UpdateReadReceiptRequest{
		FederationUserID: shadow.FederationID,
		LastReadSeq:      6,
	})
	if err != nil {
		return err
	}
	if r2.LastReadSeq != 10 {
		return fmt.Errorf("read receipt regressed from 10 to %d", r2.LastReadSeq)
	}

	r3, _, err := env.Client.UpdateReadReceipt(ctx, room.LocalRoomID, adapterv1.UpdateReadReceiptRequest{
		FederationUserID: shadow.FederationID,
		LastReadSeq:      15,
	})
	if err != nil {
		return err
	}
	if r3.LastReadSeq != 15 {
		return fmt.Errorf("read receipt did not advance to 15: %+v", r3)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "read receipt update")
}

func caseEphemeralNoOutbox(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "p3ep")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	if _, err := env.Client.PushEphemeral(ctx, room.LocalRoomID, adapterv1.EphemeralEventRequest{
		Kind:               adapterv1.EphemeralKindTyping,
		SenderFederationID: shadow.FederationID,
		Active:             true,
		TTLMS:              5000,
	}); err != nil {
		return err
	}
	if _, err := env.Client.PushEphemeral(ctx, room.LocalRoomID, adapterv1.EphemeralEventRequest{
		Kind:               adapterv1.EphemeralKindPresence,
		SenderFederationID: shadow.FederationID,
		Active:             true,
		TTLMS:              30000,
	}); err != nil {
		return err
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "ephemeral push")
}
