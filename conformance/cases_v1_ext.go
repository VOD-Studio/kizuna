package conformance

import (
	"context"
	"fmt"
	"strings"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// v1ExtCases 返回 v1 扩展路线新增的一致的性测试用例（按功能分组）。
func v1ExtCases() []Case {
	return []Case{
		{
			ID:           "room_state.mirror_room_profile_and_access",
			Group:        "room-state",
			Description:  "镜像房间持久化并往返群简介、群头像与准入策略快照，不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomProfile, adapterv1.CapabilityCoreRoomAccess},
			Run:          caseRoomStateMirrorProfileAndAccess,
		},
		{
			ID:           "room_state.snapshot_monotonic_and_idempotent",
			Group:        "room-state",
			Description:  "PUT /rooms/{room_id}/state 按 seq 单调应用群资料与准入策略，重放旧序号不回滚且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomProfile, adapterv1.CapabilityCoreRoomAccess},
			Run:          caseRoomStateSnapshotMonotonic,
		},
		{
			ID:           "bots.shadow_user_is_bot_roundtrip",
			Group:        "bots",
			Description:  "影子用户与房间成员持久化并展示 is_bot 机器人标识，不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreBot},
			Run:          caseBotShadowUserRoundtrip,
		},
	}
}

func caseRoomStateMirrorProfileAndAccess(ctx context.Context, env *Env) error {
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	fedRoomID := fmt.Sprintf("01J9Z8RS%s000@site-b.example", strings.ToUpper(env.RunID))
	access := &adapterv1.RoomAccessPolicy{
		JoinRule:     adapterv1.JoinRuleInvite,
		Listed:       false,
		BotAdmission: true,
	}
	created, _, err := env.Client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: fedRoomID,
		OwnerDomain:      "site-b.example",
		Name:             "Snapshot Room",
		Kind:             adapterv1.RoomKindGroup,
		Topic:            "Initial Topic",
		AvatarURL:        "http://127.0.0.1:8449/local/v1/media/grp-av@site-b.example?exp=9999999999&sig=x",
		AvatarMediaID:    "grp-av@site-b.example",
		Access:           access,
	})
	if err != nil {
		return err
	}
	if created.Topic != "Initial Topic" || created.AvatarMediaID != "grp-av@site-b.example" || created.Access == nil || !created.Access.BotAdmission {
		return fmt.Errorf("mirror room did not preserve profile/access fields: %+v", created)
	}
	got, _, err := env.Client.GetMirrorRoom(ctx, fedRoomID)
	if err != nil {
		return err
	}
	if got.Topic != "Initial Topic" || got.AvatarMediaID != "grp-av@site-b.example" || got.Access == nil || !got.Access.BotAdmission {
		return fmt.Errorf("GetMirrorRoom did not return persisted profile/access: %+v", got)
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "mirror room profile/access upsert")
}

func caseRoomStateSnapshotMonotonic(ctx context.Context, env *Env) error {
	_, room, err := setupShadowAndMirrorRoom(ctx, env, "rsmono")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	actor := "admin-" + env.RunID + "@site-b.example"

	// 应用 seq=5 的最新群资料与准入策略快照。
	updated, _, err := env.Client.UpdateRoomState(ctx, room.LocalRoomID, adapterv1.UpdateRoomStateRequest{
		EventFederationID: fmt.Sprintf("01J9Z8ST5%s00@site-b.example", strings.ToUpper(env.RunID)),
		Seq:               5,
		ActorFederationID: actor,
		Profile: &adapterv1.RoomProfileState{
			Name:          "New Group Name",
			Topic:         "New Topic",
			AvatarURL:     "http://127.0.0.1:8449/local/v1/media/av5@site-b.example?exp=9999999999&sig=x",
			AvatarMediaID: "av5@site-b.example",
		},
		Access: &adapterv1.RoomAccessPolicy{
			JoinRule:     adapterv1.JoinRuleInvite,
			Listed:       false,
			BotAdmission: true,
		},
	})
	if err != nil {
		return err
	}
	if updated.Name != "New Group Name" || updated.Topic != "New Topic" || updated.AvatarMediaID != "av5@site-b.example" || updated.Access == nil || !updated.Access.BotAdmission {
		return fmt.Errorf("state update seq=5 not applied: %+v", updated)
	}

	// 重放更旧的 seq=2 快照绝不能回滚新状态。
	afterOld, _, err := env.Client.UpdateRoomState(ctx, room.LocalRoomID, adapterv1.UpdateRoomStateRequest{
		EventFederationID: fmt.Sprintf("01J9Z8ST2%s00@site-b.example", strings.ToUpper(env.RunID)),
		Seq:               2,
		ActorFederationID: actor,
		Profile: &adapterv1.RoomProfileState{
			Name:  "Stale Old Name",
			Topic: "Stale Old Topic",
		},
		Access: &adapterv1.RoomAccessPolicy{
			JoinRule:     adapterv1.JoinRuleInvite,
			Listed:       false,
			BotAdmission: false,
		},
	})
	if err != nil {
		return err
	}
	if afterOld.Name != "New Group Name" || afterOld.Topic != "New Topic" || afterOld.Access == nil || !afterOld.Access.BotAdmission {
		return fmt.Errorf("older snapshot seq=2 rolled back newer state: %+v", afterOld)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "room state snapshot update")
}

func caseBotShadowUserRoundtrip(ctx context.Context, env *Env) error {
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	botFedID := fmt.Sprintf("bot-%s@site-b.example", env.RunID)
	shadow, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID: botFedID,
		DisplayName:  "Helper Bot",
		IsBot:        true,
	})
	if err != nil {
		return err
	}
	if !shadow.IsBot || shadow.CanLogin {
		return fmt.Errorf("bot shadow user mismatch: %+v", shadow)
	}
	got, _, err := env.Client.GetShadowUser(ctx, botFedID)
	if err != nil {
		return err
	}
	if !got.IsBot {
		return fmt.Errorf("GetShadowUser lost is_bot flag: %+v", got)
	}

	_, room, err := setupShadowAndMirrorRoom(ctx, env, "botmem")
	if err != nil {
		return err
	}
	member, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, botFedID, adapterv1.MemberChangeRequest{
		EventFederationID: fmt.Sprintf("01J9Z8BOT%s00@site-b.example", strings.ToUpper(env.RunID)),
		Action:            adapterv1.MemberActionJoin,
		ActorFederationID: "admin-" + env.RunID + "@site-b.example",
		Role:              adapterv1.MemberRoleMember,
		IsBot:             true,
		Seq:               1,
	})
	if err != nil {
		return err
	}
	if !member.IsBot || !member.Active {
		return fmt.Errorf("room member did not record is_bot: %+v", member)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "bot shadow user roundtrip")
}
