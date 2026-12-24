package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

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
		{
			ID:           "mentions.write_and_edit_resolved_mentions",
			Group:        "mentions",
			Description:  "代写消息与编辑受理已解析结构化提及（含新增被提及者），幂等且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreEdit, adapterv1.CapabilityCoreMention},
			Run:          caseMentionsWriteAndEdit,
		},
		{
			ID:           "drafts.streaming_and_replace_on_write",
			Group:        "drafts",
			Description:  "瞬态流式草稿支持按 rev 收敛、显式取消及最终消息按 txn_id 取代，不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreEphemeral, adapterv1.CapabilityCoreDraft},
			Run:          caseDraftsStreamingAndReplace,
		},
		{
			ID:           "forward.preserve_forwarded_without_federation_id",
			Group:        "forward",
			Description:  "代写转发消息保留 forwarded 来源摘要且不含联邦地址，不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityExtForward},
			Run:          caseForwardPreserveInfo,
		},
		{
			ID:           "threads.write_and_list_thread_root",
			Group:        "threads",
			Description:  "代写话题线程回复持久化 thread_root_federation_id 并在列表中完整返回，不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityExtThread},
			Run:          caseThreadsWriteAndList,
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

func caseMentionsWriteAndEdit(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "ment")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	msgFedID := fmt.Sprintf("01J9Z8MNT%s00@site-b.example", strings.ToUpper(env.RunID))
	rawContent, _ := json.Marshal(adapterv1.TextMessageContent{
		Body:     "hi @local",
		Mentions: &adapterv1.Mentions{Users: []string{shadow.FederationID}, Room: false},
	})
	resolved := &adapterv1.ResolvedMentions{
		Users:      []adapterv1.ResolvedMentionUser{{FederationID: shadow.FederationID, LocalUserID: shadow.LocalUserID, IsShadow: true}},
		AddedUsers: []adapterv1.ResolvedMentionUser{{FederationID: shadow.FederationID, LocalUserID: shadow.LocalUserID, IsShadow: true}},
	}
	rec, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            rawContent,
		FallbackText:       "hi @local",
		ResolvedMentions:   resolved,
		OriginTS:           1796911430000,
	})
	if err != nil {
		return err
	}
	if rec.FederationID != msgFedID {
		return fmt.Errorf("unexpected mention write record: %+v", rec)
	}

	editedContent, _ := json.Marshal(adapterv1.TextMessageContent{
		Body:     "hi @local and @all",
		Mentions: &adapterv1.Mentions{Users: []string{shadow.FederationID}, Room: true},
	})
	edited, _, err := env.Client.EditRoomMessage(ctx, room.LocalRoomID, msgFedID, adapterv1.EditMessageRequest{
		EditFederationID:   fmt.Sprintf("01J9Z8MNE%s00@site-b.example", strings.ToUpper(env.RunID)),
		SenderFederationID: shadow.FederationID,
		Seq:                2,
		Content:            editedContent,
		FallbackText:       "hi @local and @all",
		ResolvedMentions: &adapterv1.ResolvedMentions{
			Users:     resolved.Users,
			Room:      true,
			AddedRoom: true,
		},
	})
	if err != nil {
		return err
	}
	if !edited.Edited {
		return fmt.Errorf("edited flag not set after mention edit: %+v", edited)
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "mentions write and edit")
}

func caseDraftsStreamingAndReplace(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "drft")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	txnID := "draft-txn-" + env.RunID
	if _, err := env.Client.PushEphemeral(ctx, room.LocalRoomID, adapterv1.EphemeralEventRequest{
		Kind:               adapterv1.EphemeralKindDraft,
		SenderFederationID: shadow.FederationID,
		Active:             true,
		TTLMS:              15000,
		TxnID:              txnID,
		Rev:                1,
		Body:               "Hel",
	}); err != nil {
		return err
	}
	if _, err := env.Client.PushEphemeral(ctx, room.LocalRoomID, adapterv1.EphemeralEventRequest{
		Kind:               adapterv1.EphemeralKindDraft,
		SenderFederationID: shadow.FederationID,
		Active:             true,
		TTLMS:              15000,
		TxnID:              txnID,
		Rev:                2,
		Body:               "Hello world",
	}); err != nil {
		return err
	}
	// 最终消息到达并携带 txn_id 取代草稿。
	msgFedID := fmt.Sprintf("01J9Z8DRF%s00@site-b.example", strings.ToUpper(env.RunID))
	rec, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"Hello world!"}`),
		FallbackText:       "Hello world!",
		TxnID:              txnID,
		OriginTS:           1796911430000,
	})
	if err != nil {
		return err
	}
	if rec.TxnID != txnID {
		return fmt.Errorf("WriteRoomMessage did not preserve txn_id: got %q, want %q", rec.TxnID, txnID)
	}
	// 显式取消另一条草稿。
	if _, err := env.Client.PushEphemeral(ctx, room.LocalRoomID, adapterv1.EphemeralEventRequest{
		Kind:               adapterv1.EphemeralKindDraft,
		SenderFederationID: shadow.FederationID,
		Active:             false,
		TxnID:              txnID + "-cancel",
		Rev:                1,
		Cancelled:          true,
	}); err != nil {
		return err
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "streaming draft and replace")
}

func caseForwardPreserveInfo(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "fwd")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	sentAt := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	rawContent, _ := json.Marshal(adapterv1.TextMessageContent{
		Body: "forwarded note",
		Forwarded: &adapterv1.ForwardedInfo{
			OriginalSenderName: "Alice Display",
			OriginalSentAt:     sentAt,
		},
	})
	msgFedID := fmt.Sprintf("01J9Z8FWD%s00@site-b.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            rawContent,
		FallbackText:       "[转发自 Alice Display] forwarded note",
		OriginTS:           1796911430000,
	}); err != nil {
		return err
	}
	list, _, err := env.Client.ListRoomMessages(ctx, room.LocalRoomID, msgFedID)
	if err != nil || len(list.Items) != 1 {
		return fmt.Errorf("ListRoomMessages forwarded = %+v, err=%w", list.Items, err)
	}
	var got adapterv1.TextMessageContent
	if err := json.Unmarshal(list.Items[0].Content, &got); err != nil || got.Forwarded == nil || got.Forwarded.OriginalSenderName != "Alice Display" {
		return fmt.Errorf("forwarded content not preserved: %s", string(list.Items[0].Content))
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "forwarded message")
}

func caseThreadsWriteAndList(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "thd")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	rootID := fmt.Sprintf("01J9Z8THR%s00@site-b.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       rootID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"thread root"}`),
		FallbackText:       "thread root",
		OriginTS:           1796911430000,
	}); err != nil {
		return err
	}
	replyID := fmt.Sprintf("01J9Z8THP%s00@site-b.example", strings.ToUpper(env.RunID))
	replyContent, _ := json.Marshal(adapterv1.TextMessageContent{Body: "thread reply", ThreadRoot: rootID})
	rec, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:           replyID,
		Seq:                    2,
		SenderFederationID:     shadow.FederationID,
		EventType:              adapterv1.EventMessageText,
		Content:                replyContent,
		FallbackText:           "thread reply",
		ThreadRootFederationID: rootID,
		OriginTS:               1796911431000,
	})
	if err != nil {
		return err
	}
	if rec.ThreadRootFederationID != rootID {
		return fmt.Errorf("WriteRoomMessage lost thread_root_federation_id: %+v", rec)
	}
	list, _, err := env.Client.ListRoomMessages(ctx, room.LocalRoomID, replyID)
	if err != nil || len(list.Items) != 1 || list.Items[0].ThreadRootFederationID != rootID {
		return fmt.Errorf("ListRoomMessages lost thread_root_federation_id: %+v, err=%w", list.Items, err)
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "thread reply")
}
