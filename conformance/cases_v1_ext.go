package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// v1ExtCases 返回 v1 扩展路线新增的一致性测试用例（按功能分组）。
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
			ID:           "room_state.pins_snapshot_replace",
			Group:        "room-state",
			Description:  "PUT /rooms/{room_id}/state 以置顶列表全量快照整体替换旧列表，按 seq 单调且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityExtPin},
			Run:          caseRoomStatePinsReplace,
		},
		{
			ID:           "room_state.local_user_public_join",
			Group:        "room-state",
			Description:  "代写本站用户直接加入对端公开房间（操作者即目标用户），解析为本地成员且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomAccess},
			Run:          caseRoomStateLocalUserPublicJoin,
		},
		{
			ID:           "knocks.push_idempotent_without_side_effects",
			Group:        "knocks",
			Description:  "POST /rooms/{room_id}/knocks 幂等受理待审入群申请，不创建影子用户或成员且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomAccess},
			Run:          caseKnocksPush,
		},
		{
			ID:           "knocks.result_notification",
			Group:        "knocks",
			Description:  "POST /knock-results 幂等受理入群申请被拒绝或过期的通知且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomAccess},
			Run:          caseKnocksResult,
		},
		{
			ID:           "directory.listed_policy_and_profile_readable",
			Group:        "directory",
			Description:  "准入策略的 listed 开关与群资料可经 GET /rooms/{room_id} 如实读回，本地群头像可经 GET /media/{media_id} 获取",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomAccess, adapterv1.CapabilityExtDirectory},
			Run:          caseDirectoryListed,
		},
		{
			ID:           "bots.shadow_user_is_bot_roundtrip",
			Group:        "bots",
			Description:  "影子用户与房间成员持久化并展示 is_bot 机器人标识，不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreBot},
			Run:          caseBotShadowUserRoundtrip,
		},
		{
			ID:           "bots.commands_listed_for_room",
			Group:        "bots",
			Description:  "GET /users/{local_user_id}/commands 按房间返回合规的命令清单，非机器人返回空数组，不存在的用户返回 404",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityExtBotCommands},
			Run:          caseBotCommands,
		},
		{
			ID:           "bots.functions_listed",
			Group:        "bots",
			Description:  "GET /bot-functions 返回合规的功能清单，预览与执行不存在的功能返回 404 且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityExtCard, adapterv1.CapabilityExtBotFunctions},
			Run:          caseBotFunctions,
		},
		{
			ID:           "cards.create_and_result",
			Group:        "cards",
			Description:  "代写卡片并用 PATCH 更新为处理中与最终结果，保留完整内容，幂等且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityExtCard},
			Run:          caseCardCreateAndResult,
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
		{
			ID:           "limits.reject_message_roundtrip",
			Group:        "limits",
			Description:  "POST /rooms/{room_id}/messages/reject 幂等受理持有方拒绝通知且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseLimitsRejectMessage,
		},
		{
			ID:           "media_ext.file_voice_thumbnail_and_placeholder",
			Group:        "media-ext",
			Description:  "文件/语音条目保留文件名、时长、波形、内容哈希、独立缩略图与拒收占位，不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreMedia, adapterv1.CapabilityCoreMediaFile, adapterv1.CapabilityCoreMediaVoice},
			Run:          caseMediaExtFileVoiceAndPlaceholder,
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

// caseRoomStateLocalUserPublicJoin 验证经边车发起的公开加入：站点没有前置的本地变更，成员由边车代写，
// 且 actor_federation_id 与目标都是本站用户，站点不得因此当作本地操作写入发件箱。
func caseRoomStateLocalUserPublicJoin(ctx context.Context, env *Env) error {
	if env.Config.SiteDomain == "" || env.Config.LocalUserID == "" {
		return Skip("未配置站点域名或本地用户（--site-domain、--local-user-id）")
	}
	_, room, err := setupShadowAndMirrorRoom(ctx, env, "rsjoin")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	shadowsBefore, err := countShadowUsers(ctx, env)
	if err != nil {
		return err
	}
	self := env.Config.LocalUserID + "@" + env.Config.SiteDomain
	member, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, self, adapterv1.MemberChangeRequest{
		// 加入事件由本站边车生成，事件 ID 的域名是本站域名。
		EventFederationID: fmt.Sprintf("01J9Z8PJN%s00@%s", strings.ToUpper(env.RunID), env.Config.SiteDomain),
		Action:            adapterv1.MemberActionJoin,
		ActorFederationID: self,
		Role:              adapterv1.MemberRoleMember,
		Seq:               7,
	})
	if err != nil {
		return err
	}
	if member.LocalUserID != env.Config.LocalUserID || member.IsShadow || !member.Active || member.Role != adapterv1.MemberRoleMember {
		return fmt.Errorf("public join resolved to %+v, want active local member %q", member, env.Config.LocalUserID)
	}
	shadowsAfter, err := countShadowUsers(ctx, env)
	if err != nil {
		return err
	}
	if shadowsAfter != shadowsBefore {
		return fmt.Errorf("public join of a local user created %d shadow user(s)", shadowsAfter-shadowsBefore)
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "public join written by the sidecar")
}

func caseRoomStatePinsReplace(ctx context.Context, env *Env) error {
	_, room, err := setupShadowAndMirrorRoom(ctx, env, "rspins")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	run := strings.ToUpper(env.RunID)
	// 引用的消息都不在本站：早于加入点的置顶必须原样保存，不得报错或过滤。
	first := fmt.Sprintf("01J9Z8PN1%s00@site-b.example", run)
	second := fmt.Sprintf("01J9Z8PN2%s00@site-c.example", run)
	steps := []struct {
		seq  int64
		send []string
		want []string
	}{
		{seq: 5, send: []string{first, second}, want: []string{first, second}},
		{seq: 3, send: []string{first}, want: []string{first, second}},
		{seq: 7, send: []string{second}, want: []string{second}},
		{seq: 9, send: []string{}, want: []string{}},
	}
	for _, s := range steps {
		req := adapterv1.UpdateRoomStateRequest{
			EventFederationID: fmt.Sprintf("01J9Z8PS%d%s00@site-b.example", s.seq, run),
			Seq:               s.seq,
			ActorFederationID: "admin-" + env.RunID + "@site-b.example",
			Pins:              &adapterv1.RoomPins{MessageIDs: s.send},
		}
		for range 2 {
			if _, _, err := env.Client.UpdateRoomState(ctx, room.LocalRoomID, req); err != nil {
				return err
			}
		}
		got, _, err := env.Client.GetRoom(ctx, room.LocalRoomID)
		if err != nil {
			return err
		}
		if got.Pins == nil || !slices.Equal(got.Pins.MessageIDs, s.want) {
			return fmt.Errorf("pins after snapshot seq=%d = %+v, want %v", s.seq, got.Pins, s.want)
		}
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "pins snapshot update")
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

func caseBotCommands(ctx context.Context, env *Env) error {
	list, raw, err := env.Client.ListBotCommands(ctx, env.Config.LocalUserID, env.Config.RoomID)
	if err != nil {
		return err
	}
	if list.Items == nil {
		return fmt.Errorf("items must be an array, got %s", raw.Body)
	}
	user, _, err := env.Client.GetLocalUser(ctx, env.Config.LocalUserID)
	if err != nil {
		return err
	}
	if !user.IsBot && len(list.Items) != 0 {
		return fmt.Errorf("non-bot user %s lists commands: %+v", user.LocalUserID, list.Items)
	}
	if len(list.Items) > adapterv1.MaxBotCommands {
		return fmt.Errorf("commands exceed %d items", adapterv1.MaxBotCommands)
	}
	for _, c := range list.Items {
		for _, name := range append([]string{c.Name}, c.Aliases...) {
			if name == "" || len(name) > adapterv1.MaxBotCommandNameBytes || strings.ContainsAny(name, "/ \t\r\n") {
				return fmt.Errorf("invalid command name %q", name)
			}
		}
	}
	resp, err := env.Client.Do(ctx, http.MethodGet, "/users/missing-"+env.RunID+"/commands?local_room_id="+url.QueryEscape(env.Config.RoomID), nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("commands of an unknown user returned %d, want 404", resp.StatusCode)
	}
	return nil
}

func caseBotFunctions(ctx context.Context, env *Env) error {
	list, raw, err := env.Client.ListBotFunctions(ctx)
	if err != nil {
		return err
	}
	if list.Items == nil {
		return fmt.Errorf("items must be an array, got %s", raw.Body)
	}
	if len(list.Items) > adapterv1.MaxBotFunctions {
		return fmt.Errorf("functions exceed %d items", adapterv1.MaxBotFunctions)
	}
	if err := checkBotFunctionPolicy(list, raw.Body); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, f := range list.Items {
		reserved := strings.HasPrefix(f.Name, "member.") || strings.HasPrefix(f.Name, "message.") || strings.HasPrefix(f.Name, "room.")
		if f.Name == "" || reserved || seen[f.Name] {
			return fmt.Errorf("function name %q is empty, reserved or duplicated", f.Name)
		}
		seen[f.Name] = true
		if f.Title == "" || len(f.Title) > adapterv1.MaxBotFunctionTitleBytes || len(f.Description) > adapterv1.MaxBotFunctionDescriptionBytes {
			return fmt.Errorf("function %s has an empty title, or its title or description is too long", f.Name)
		}
		if len(f.Category) > adapterv1.MaxBotFunctionCategoryBytes || f.Approval || f.Delegation {
			return fmt.Errorf("function %s has an overlong category or declares a built-in policy", f.Name)
		}
		if f.Risk != adapterv1.FunctionRiskConfirm && f.Risk != adapterv1.FunctionRiskDanger {
			return fmt.Errorf("function %s has risk %q, want confirm or danger", f.Name, f.Risk)
		}
		if (f.Scope != adapterv1.FunctionScopeRoom && f.Scope != adapterv1.FunctionScopeSite) ||
			(f.Ask != adapterv1.FunctionAskLocalAdmin && f.Ask != adapterv1.FunctionAskLocalUser) {
			return fmt.Errorf("function %s has scope %q and ask %q", f.Name, f.Scope, f.Ask)
		}
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	for _, step := range []string{"preview", "execute"} {
		resp, err := env.Client.Do(ctx, http.MethodPost, "/bot-functions/missing."+env.RunID+"/"+step, adapterv1.BotFunctionCall{
			CallID: fmt.Sprintf("01J9Z8FN%s00@site-b.example", strings.ToUpper(env.RunID)), BotFederationID: "bot-" + env.RunID + "@site-b.example",
			ActorLocalUserID: env.Config.LocalUserID, LocalRoomID: env.Config.RoomID, Arguments: json.RawMessage(`{}`),
		})
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusNotFound {
			return fmt.Errorf("%s of an unknown function returned %d, want 404", step, resp.StatusCode)
		}
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "unknown bot function")
}

func checkBotFunctionPolicy(list adapterv1.BotFunctionListResponse, body []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	builtins := []string{
		adapterv1.BotFunctionMemberKick, adapterv1.BotFunctionMemberMute, adapterv1.BotFunctionMemberInvite,
		adapterv1.BotFunctionMessageRedact, adapterv1.BotFunctionRoomUpdate, adapterv1.BotFunctionRoomPins,
	}
	for _, entry := range []struct {
		name   string
		values []string
		allow  []string
	}{
		{"builtins", list.Builtins, builtins},
		{"approval", list.Approval, list.Builtins},
		{"delegation", list.Delegation, list.Builtins},
		{"automation", list.Automation, list.Builtins},
	} {
		if string(fields[entry.name]) == "null" {
			return fmt.Errorf("%s must be an array when present", entry.name)
		}
		for i, name := range entry.values {
			if !slices.Contains(entry.allow, name) || slices.Contains(entry.values[:i], name) {
				return fmt.Errorf("%s contains unavailable or duplicate built-in function %q", entry.name, name)
			}
		}
	}
	return nil
}

func caseCardCreateAndResult(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "card")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	const answerer = "owner@site-b.example"
	grant := adapterv1.CardContent{
		Version: adapterv1.CardVersion, Kind: adapterv1.CardKindGrant, Title: "Helper 想要 1 项权限",
		Blocks: []adapterv1.CardBlock{
			{Type: adapterv1.CardBlockText, Text: "帮忙整理置顶", From: shadow.FederationID},
			{Type: adapterv1.CardBlockChecks, ID: adapterv1.CardValueFunctions, Label: "想做的事", Value: json.RawMessage(`["room.pins"]`),
				Options: []adapterv1.CardOption{{ID: "room.pins", Text: "置顶消息", Hint: "把消息放在聊天室顶上"}}},
		},
		Actions:   []adapterv1.CardAction{{ID: adapterv1.CardApprove, Text: "同意"}, {ID: adapterv1.CardReject, Text: "不同意"}},
		Answerers: adapterv1.CardAnswerers{SiteAdmin: "site-b.example"}, ExpiresAt: expires,
	}
	if err := checkCardRoundTrip(ctx, env, room.LocalRoomID, shadow.FederationID, "01J9Z8CD", 1, grant,
		adapterv1.CardResult{Status: adapterv1.CardApproved, AnsweredBy: answerer, ExpiresAt: &expires,
			Values: map[string]json.RawMessage{adapterv1.CardValueFunctions: json.RawMessage(`["room.pins"]`)}},
	); err != nil {
		return err
	}
	confirm := adapterv1.CardContent{
		Version: adapterv1.CardVersion, Kind: adapterv1.CardKindConfirm, Title: "确认置顶消息",
		Blocks:             []adapterv1.CardBlock{{Type: adapterv1.CardBlockText, Text: "更换置顶消息"}},
		Actions:            grant.Actions,
		Answerers:          adapterv1.CardAnswerers{Users: []string{answerer}},
		RequireOriginAdmin: true,
		ExpiresAt:          expires,
		Function:           "置顶消息",
	}
	if err := checkCardRoundTrip(ctx, env, room.LocalRoomID, shadow.FederationID, "01J9Z8CE", 4, confirm,
		adapterv1.CardResult{Status: adapterv1.CardDone, AnsweredBy: answerer},
	); err != nil {
		return err
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "cards and their results")
}

func checkCardRoundTrip(ctx context.Context, env *Env, room, sender, idPrefix string, seq int64, card adapterv1.CardContent, result adapterv1.CardResult) error {
	idPrefix += strings.ToUpper(env.RunID)
	cardID := idPrefix + "00@site-b.example"
	content, err := json.Marshal(card)
	if err != nil {
		return err
	}
	req := adapterv1.WriteMessageRequest{
		FederationID: cardID, Seq: seq, SenderFederationID: sender, EventType: adapterv1.EventExtCardCreate,
		Content: content, FallbackText: "[卡片] " + card.Title, OriginTS: time.Now().UnixMilli(),
	}
	first, _, err := env.Client.WriteRoomMessage(ctx, room, req)
	if err != nil {
		return err
	}
	again, _, err := env.Client.WriteRoomMessage(ctx, room, req)
	if err != nil {
		return err
	}
	if again.LocalMessageID != first.LocalMessageID {
		return fmt.Errorf("writing the same card twice created another message %s", again.LocalMessageID)
	}

	for i, r := range []adapterv1.CardResult{{Status: adapterv1.CardAnswering, AnsweredBy: result.AnsweredBy}, result} {
		state, err := json.Marshal(adapterv1.CardState{CardContent: card, Result: &r})
		if err != nil {
			return err
		}
		if _, _, err := env.Client.EditRoomMessage(ctx, room, cardID, adapterv1.EditMessageRequest{
			EditFederationID: fmt.Sprintf("%s0%d@site-b.example", idPrefix, i+1), SenderFederationID: sender,
			Seq: seq + int64(i) + 1, Content: state, FallbackText: "[卡片] " + string(r.Status),
		}); err != nil {
			return err
		}
	}
	list, _, err := env.Client.ListRoomMessages(ctx, room, cardID)
	if err != nil {
		return err
	}
	if len(list.Items) != 1 || list.Items[0].EventType != adapterv1.EventExtCardCreate {
		return fmt.Errorf("card message = %+v", list.Items)
	}
	var got adapterv1.CardState
	if err := json.Unmarshal(list.Items[0].Content, &got); err != nil {
		return fmt.Errorf("card content is not readable: %w", err)
	}
	if got.Title != card.Title || len(got.Blocks) != len(card.Blocks) || len(got.Actions) != len(card.Actions) ||
		got.RequireOriginAdmin != card.RequireOriginAdmin || got.Result == nil || got.Result.Status != result.Status ||
		(result.ExpiresAt != nil && (got.Result.ExpiresAt == nil || !got.Result.ExpiresAt.Equal(*result.ExpiresAt))) {
		return fmt.Errorf("card did not keep its content and result: %s", list.Items[0].Content)
	}
	return nil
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

func caseKnocksPush(ctx context.Context, env *Env) error {
	if env.Config.RoomID == "" {
		return Skip("未配置本地房间（--room-id）")
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	shadowsBefore, err := countShadowUsers(ctx, env)
	if err != nil {
		return err
	}
	applicant := "applicant-" + env.RunID + "@site-b.example"
	now := time.Now().UTC().Truncate(time.Second)
	req := adapterv1.KnockRequest{
		KnockID:               fmt.Sprintf("01J9Z8KNK%s00@site-a.example", strings.ToUpper(env.RunID)),
		ApplicantFederationID: applicant,
		DisplayName:           "Remote Applicant",
		Reason:                "conformance",
		CreatedAt:             now,
		ExpiresAt:             now.Add(time.Hour),
	}
	for range 2 {
		resp, err := env.Client.PushRoomKnock(ctx, env.Config.RoomID, req)
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			return Skip("站点未实现 POST /rooms/{room_id}/knocks，不得允许群主把房间设为 knock")
		}
		if err != nil {
			return err
		}
	}
	shadowsAfter, err := countShadowUsers(ctx, env)
	if err != nil {
		return err
	}
	if shadowsAfter != shadowsBefore {
		return fmt.Errorf("a pending knock created %d shadow user(s)", shadowsAfter-shadowsBefore)
	}
	members, _, err := env.Client.ListRoomMembers(ctx, env.Config.RoomID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(members.Items, func(m adapterv1.RoomMember) bool { return m.FederationID == applicant }) {
		return fmt.Errorf("a pending knock added %s to the room", applicant)
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "knock push")
}

func caseKnocksResult(ctx context.Context, env *Env) error {
	if env.Config.LocalUserID == "" {
		return Skip("未配置本地用户（--local-user-id）")
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	for i, status := range []adapterv1.KnockResultStatus{adapterv1.KnockResultRejected, adapterv1.KnockResultExpired} {
		req := adapterv1.KnockResultRequest{
			KnockID:              fmt.Sprintf("01J9Z8KNR%d%s0@site-b.example", i, strings.ToUpper(env.RunID)),
			FederationRoomID:     fmt.Sprintf("01J9Z8KNM%s00@site-b.example", strings.ToUpper(env.RunID)),
			ApplicantLocalUserID: env.Config.LocalUserID,
			Status:               status,
		}
		for range 2 {
			resp, err := env.Client.PushKnockResult(ctx, req)
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
				return Skip("站点未实现 POST /knock-results，用户无法得知申请被拒绝或过期")
			}
			if err != nil {
				return err
			}
		}
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "knock result notification")
}

func caseDirectoryListed(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "dir")
	if err != nil {
		return err
	}
	for i, listed := range []bool{true, false} {
		policy := adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, Listed: listed}
		if _, _, err := env.Client.UpdateRoomState(ctx, room.LocalRoomID, adapterv1.UpdateRoomStateRequest{
			EventFederationID: fmt.Sprintf("01J9Z8DIR%s%d@site-b.example", strings.ToUpper(env.RunID), i),
			Seq:               int64(10 + i),
			ActorFederationID: shadow.FederationID,
			Access:            &policy,
		}); err != nil {
			return err
		}
		got, _, err := env.Client.GetRoom(ctx, room.LocalRoomID)
		if err != nil {
			return err
		}
		if got.Access == nil || *got.Access != policy {
			return fmt.Errorf("GET /rooms/%s access = %+v, want %+v", room.LocalRoomID, got.Access, policy)
		}
	}
	if env.Config.RoomID == "" {
		return nil
	}
	own, _, err := env.Client.GetRoom(ctx, env.Config.RoomID)
	if err != nil {
		return err
	}
	if own.Name == "" {
		return fmt.Errorf("GET /rooms/%s returned an empty name, the room cannot be listed", env.Config.RoomID)
	}
	if own.AvatarMediaID != "" && !strings.Contains(own.AvatarMediaID, "@") {
		resp, err := env.Client.GetMedia(ctx, own.AvatarMediaID)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("GET /media/%s (room avatar) status = %d", own.AvatarMediaID, resp.StatusCode)
		}
	}
	return nil
}

func caseLimitsRejectMessage(ctx context.Context, env *Env) error {
	_, room, err := setupShadowAndMirrorRoom(ctx, env, "limrej")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	req := adapterv1.RejectMessageRequest{
		TxnID:             "txn-too-large-" + env.RunID,
		EventFederationID: fmt.Sprintf("01J9Z8LIM%s00@site-a.example", strings.ToUpper(env.RunID)),
		Code:              "CONTENT_TOO_LARGE",
		Message:           "message body exceeds owner limit",
	}
	for range 2 {
		if _, err := env.Client.RejectRoomMessage(ctx, room.LocalRoomID, req); err != nil {
			return err
		}
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "reject message callback")
}

func caseMediaExtFileVoiceAndPlaceholder(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "mext")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	wave := []int64{10, 45, 90, 30}
	rawContent, _ := json.Marshal(adapterv1.MediaMessageContent{
		Caption: "file + voice + placeholder",
		Items: []adapterv1.MediaItem{
			{
				MediaID:  "doc1@site-b.example",
				URL:      "http://127.0.0.1:8449/local/v1/media/doc1@site-b.example?exp=9999999999&sig=x",
				Kind:     adapterv1.MediaKindFile,
				Name:     "report.pdf",
				MimeType: "application/pdf",
				Size:     2048,
				SHA256:   strings.Repeat("a", 64),
				Thumbnail: &adapterv1.MediaThumbnail{
					MediaID:  "thumb1@site-b.example",
					URL:      "http://127.0.0.1:8449/local/v1/media/thumb1@site-b.example?exp=9999999999&sig=x",
					MimeType: "image/jpeg",
					Width:    320,
					Height:   180,
				},
			},
			{
				MediaID:    "voice1@site-b.example",
				URL:        "http://127.0.0.1:8449/local/v1/media/voice1@site-b.example?exp=9999999999&sig=x",
				Kind:       adapterv1.MediaKindVoice,
				Name:       "note.ogg",
				MimeType:   "audio/ogg",
				Size:       4096,
				DurationMS: 3500,
				Waveform:   &wave,
			},
			{
				MediaID:           "huge1@site-b.example",
				Kind:              adapterv1.MediaKindFile,
				Name:              "archive.zip",
				MimeType:          "application/zip",
				Size:              99999999,
				Unavailable:       true,
				UnavailableReason: "size_exceeded",
			},
		},
	})
	msgID := fmt.Sprintf("01J9Z8MEX%s00@site-b.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageMedia,
		Content:            rawContent,
		FallbackText:       "[文件] report.pdf / [语音]",
		OriginTS:           1796911432000,
	}); err != nil {
		return err
	}
	list, _, err := env.Client.ListRoomMessages(ctx, room.LocalRoomID, msgID)
	if err != nil || len(list.Items) != 1 {
		return fmt.Errorf("ListRoomMessages media-ext = %+v, err=%w", list.Items, err)
	}
	var got adapterv1.MediaMessageContent
	if err := json.Unmarshal(list.Items[0].Content, &got); err != nil || len(got.Items) != 3 {
		return fmt.Errorf("media-ext content decode failed: %s", string(list.Items[0].Content))
	}
	if got.Items[0].Name != "report.pdf" || got.Items[0].Thumbnail == nil || got.Items[0].Thumbnail.MediaID != "thumb1@site-b.example" {
		return fmt.Errorf("file item metadata/thumbnail not preserved: %+v", got.Items[0])
	}
	if got.Items[1].Kind != adapterv1.MediaKindVoice || got.Items[1].DurationMS != 3500 || got.Items[1].Waveform == nil || len(*got.Items[1].Waveform) != 4 {
		return fmt.Errorf("voice item metadata not preserved: %+v", got.Items[1])
	}
	if !got.Items[2].Unavailable || got.Items[2].UnavailableReason != "size_exceeded" || got.Items[2].URL != "" || got.Items[2].Name != "archive.zip" {
		return fmt.Errorf("unavailable placeholder not preserved: %+v", got.Items[2])
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "media ext file/voice/placeholder")
}
