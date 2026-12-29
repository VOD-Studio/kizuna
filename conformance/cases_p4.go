package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// p4Cases 返回治理、账号注销与退出联邦（P4）一致性用例。
func p4Cases() []Case {
	return []Case{
		{
			ID:           "governance.kick_mute_unmute_and_role",
			Group:        "governance",
			Description:  "代写持有方治理（禁言含时长、解禁、角色变更、踢出）幂等生效且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreGovernance},
			Run:          caseGovernanceKickMuteRole,
		},
		{
			ID:           "governance.user_deleted_anonymizes_and_keeps_messages",
			Group:        "governance",
			Description:  "远端账号注销匿名化影子用户为「已注销用户」并清除头像，历史消息完整保留",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreGovernance},
			Run:          caseGovernanceUserDeleted,
		},
		{
			ID:           "governance.unfederate_mirror_becomes_readonly",
			Group:        "governance",
			Description:  "镜像房间退出联邦后变为只读归档，拒绝后续代写消息（409 ROOM_ARCHIVED）",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreGovernance},
			Run:          caseGovernanceUnfederateReadOnly,
		},
	}
}

func caseGovernanceKickMuteRole(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "p4g")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	actor := "owner-" + env.RunID + "@site-b.example"

	if _, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, adapterv1.MemberChangeRequest{
		EventFederationID: fmt.Sprintf("01J9Z8GJN%s00@site-b.example", strings.ToUpper(env.RunID)),
		Action:            adapterv1.MemberActionJoin,
		ActorFederationID: actor,
		Role:              adapterv1.MemberRoleMember,
		Seq:               1,
	}); err != nil {
		return err
	}

	until := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
	muted, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, adapterv1.MemberChangeRequest{
		EventFederationID: fmt.Sprintf("01J9Z8GMU%s00@site-b.example", strings.ToUpper(env.RunID)),
		Action:            adapterv1.MemberActionMute,
		ActorFederationID: actor,
		MutedUntil:        &until,
		Reason:            "spam",
		Seq:               2,
	})
	if err != nil {
		return err
	}
	if !muted.Muted || muted.MutedUntil == nil {
		return fmt.Errorf("mute did not set muted & muted_until: %+v", muted)
	}

	unmuted, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, adapterv1.MemberChangeRequest{
		EventFederationID: fmt.Sprintf("01J9Z8GUN%s00@site-b.example", strings.ToUpper(env.RunID)),
		Action:            adapterv1.MemberActionUnmute,
		ActorFederationID: actor,
		Seq:               3,
	})
	if err != nil {
		return err
	}
	if unmuted.Muted || unmuted.MutedUntil != nil {
		return fmt.Errorf("unmute did not clear mute state: %+v", unmuted)
	}

	promoted, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, adapterv1.MemberChangeRequest{
		EventFederationID: fmt.Sprintf("01J9Z8GRL%s00@site-b.example", strings.ToUpper(env.RunID)),
		Action:            adapterv1.MemberActionRole,
		ActorFederationID: actor,
		Role:              adapterv1.MemberRoleAdmin,
		Seq:               4,
	})
	if err != nil {
		return err
	}
	if promoted.Role != adapterv1.MemberRoleAdmin {
		return fmt.Errorf("role change got %q, want admin", promoted.Role)
	}

	kicked, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, adapterv1.MemberChangeRequest{
		EventFederationID: fmt.Sprintf("01J9Z8GKK%s00@site-b.example", strings.ToUpper(env.RunID)),
		Action:            adapterv1.MemberActionKick,
		ActorFederationID: actor,
		Reason:            "removed",
		Seq:               5,
	})
	if err != nil {
		return err
	}
	if kicked.Active {
		return fmt.Errorf("kick did not deactivate member: %+v", kicked)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "governance actions")
}

func caseGovernanceUserDeleted(ctx context.Context, env *Env) error {
	fedID := fmt.Sprintf("del-%s@site-b.example", env.RunID)
	shadow, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID: fedID,
		DisplayName:  "Alice Active",
		AvatarURL:    "http://127.0.0.1:8449/local/v1/media/avatar@site-b.example?exp=9999999999&sig=x",
		Bio:          "hello",
		Badges:       []adapterv1.ProfileBadge{{Label: "管理员", Tone: adapterv1.ProfileBadgeToneAccent}},
	})
	if err != nil {
		return err
	}
	_, room, err := setupShadowAndMirrorRoom(ctx, env, "p4d")
	if err != nil {
		return err
	}
	msgFedID := fmt.Sprintf("01J9Z8DLM%s00@site-b.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"history must remain"}`),
		FallbackText:       "history must remain",
		OriginTS:           1796911430000,
	}); err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	anonReq := adapterv1.AnonymizeShadowUserRequest{
		EventFederationID: fmt.Sprintf("01J9Z8DEL%s00@site-b.example", strings.ToUpper(env.RunID)),
	}
	anon, _, err := env.Client.AnonymizeShadowUser(ctx, shadow.FederationID, anonReq)
	if err != nil {
		return err
	}
	if !anon.Anonymized || anon.DisplayName != "已注销用户" || anon.AvatarURL != "" || len(anon.Badges) != 0 {
		return fmt.Errorf("anonymized shadow user mismatch: %+v", anon)
	}
	// 幂等重复调用仍保持匿名状态。
	again, _, err := env.Client.AnonymizeShadowUser(ctx, shadow.FederationID, anonReq)
	if err != nil {
		return err
	}
	if !again.Anonymized || again.DisplayName != "已注销用户" || again.AvatarURL != "" || len(again.Badges) != 0 {
		return fmt.Errorf("idempotent anonymize mismatch: %+v", again)
	}

	// 历史消息必须依然存在且内容完整。
	msgs, _, err := env.Client.ListRoomMessages(ctx, room.LocalRoomID, msgFedID)
	if err != nil {
		return err
	}
	if len(msgs.Items) != 1 || msgs.Items[0].FallbackText != "history must remain" {
		return fmt.Errorf("historical message missing after anonymize: %+v", msgs.Items)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "user anonymize")
}

func caseGovernanceUnfederateReadOnly(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "p4u")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	// 不带 actor_local_user_id 表示由边车代执行对端退出联邦，不回流发件箱。
	disabled, _, err := env.Client.DisableRoomFederation(ctx, room.LocalRoomID, "")
	if err != nil {
		return err
	}
	if disabled.Federated || !disabled.ReadOnly {
		return fmt.Errorf("disabled mirror room must be read_only and unfederated: %+v", disabled)
	}

	// 只读归档房间必须拒绝后续代写消息。
	resp, err := env.Client.Do(ctx, http.MethodPost, "/rooms/"+room.LocalRoomID+"/messages", adapterv1.WriteMessageRequest{
		FederationID:       fmt.Sprintf("01J9Z8ROF%s00@site-b.example", strings.ToUpper(env.RunID)),
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"should be rejected"}`),
		FallbackText:       "should be rejected",
		OriginTS:           1796911430000,
	})
	if err != nil {
		return err
	}
	if err := assertErrorResponse(resp, http.StatusConflict, adapterv1.ErrorCodeRoomArchived); err != nil {
		return fmt.Errorf("write to archived mirror room: %w", err)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "mirror room archive")
}
