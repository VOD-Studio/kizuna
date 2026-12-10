package conformance

import (
	"context"
	"fmt"
	"strings"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// p1Cases 返回边车核心（P1）依赖的适配接口行为用例：成员变更代写与映射重建所需的分页查询。
func p1Cases() []Case {
	return []Case{
		{
			ID:           "members.apply_changes_idempotent",
			Group:        "membership",
			Description:  "成员加入与离开按 event_federation_id 幂等执行，重放旧事件不回滚状态且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseMembersApplyChangesIdempotent,
		},
		{
			ID:           "members.local_user_address_resolution",
			Group:        "membership",
			Description:  "成员变更目标为 <local_user_id>@<站点域名> 时解析到本地用户而非创建影子用户",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseMembersLocalUserAddressResolution,
		},
		{
			ID:           "rebuild.paginated_mapping_listing",
			Group:        "rebuild",
			Description:  "影子用户、镜像房间与消息映射可逐页完整列出，供边车丢失映射表后重建",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseRebuildPaginatedMappingListing,
		},
	}
}

func caseMembersApplyChangesIdempotent(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "mbr")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	actor := "owner-" + env.RunID + "@site-b.example"
	joinEvent := fmt.Sprintf("01J9Z8JOIN%s0@site-b.example", strings.ToUpper(env.RunID))
	leaveEvent := fmt.Sprintf("01J9Z8LEAV%s0@site-b.example", strings.ToUpper(env.RunID))
	join := adapterv1.MemberChangeRequest{
		EventFederationID: joinEvent,
		Action:            adapterv1.MemberActionJoin,
		ActorFederationID: actor,
		Role:              adapterv1.MemberRoleMember,
		Seq:               1,
	}

	joined, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, join)
	if err != nil {
		return err
	}
	if !joined.Active || !joined.IsShadow || joined.FederationID != shadow.FederationID || joined.LocalUserID != shadow.LocalUserID {
		return fmt.Errorf("join result mismatch: %+v (shadow=%+v)", joined, shadow)
	}
	again, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, join)
	if err != nil {
		return err
	}
	if again != joined {
		return fmt.Errorf("replayed join changed member state: first=%+v second=%+v", joined, again)
	}

	left, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, adapterv1.MemberChangeRequest{
		EventFederationID: leaveEvent,
		Action:            adapterv1.MemberActionLeave,
		ActorFederationID: shadow.FederationID,
		Seq:               2,
	})
	if err != nil {
		return err
	}
	if left.Active {
		return fmt.Errorf("leave did not deactivate member: %+v", left)
	}
	// 持有方补发可能重放已执行过的加入事件；站点必须按事件 ID 忽略，不得把已离开的成员重新激活。
	replayed, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, shadow.FederationID, join)
	if err != nil {
		return err
	}
	if replayed.Active {
		return fmt.Errorf("replayed old join re-activated a member who left: %+v", replayed)
	}

	members, _, err := env.Client.ListRoomMembers(ctx, room.LocalRoomID)
	if err != nil {
		return err
	}
	found := false
	for _, m := range members.Items {
		if m.LocalUserID == shadow.LocalUserID {
			found = true
			if m.Active || !m.IsShadow {
				return fmt.Errorf("listed member state mismatch: %+v", m)
			}
		}
	}
	if !found {
		return fmt.Errorf("shadow member %s missing from member list", shadow.LocalUserID)
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "member change")
}

func caseMembersLocalUserAddressResolution(ctx context.Context, env *Env) error {
	if env.Config.SiteDomain == "" {
		return Skip("未配置站点域名（--site-domain），无法构造本地用户联邦地址")
	}
	if env.Config.LocalUserID == "" {
		return Skip("未配置本地用户（--local-user-id）")
	}
	_, room, err := setupShadowAndMirrorRoom(ctx, env, "lua")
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

	address := env.Config.LocalUserID + "@" + env.Config.SiteDomain
	member, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, address, adapterv1.MemberChangeRequest{
		EventFederationID: fmt.Sprintf("01J9Z8LJN%s00@site-b.example", strings.ToUpper(env.RunID)),
		Action:            adapterv1.MemberActionJoin,
		ActorFederationID: "owner-" + env.RunID + "@site-b.example",
		Role:              adapterv1.MemberRoleMember,
		Seq:               1,
	})
	if err != nil {
		return err
	}
	if member.LocalUserID != env.Config.LocalUserID || member.IsShadow || !member.Active {
		return fmt.Errorf("local user address %q resolved to %+v, want active local user %q", address, member, env.Config.LocalUserID)
	}
	shadowsAfter, err := countShadowUsers(ctx, env)
	if err != nil {
		return err
	}
	if shadowsAfter != shadowsBefore {
		return fmt.Errorf("resolving a local user address created %d shadow user(s)", shadowsAfter-shadowsBefore)
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "local member change")
}

func caseRebuildPaginatedMappingListing(ctx context.Context, env *Env) error {
	writer, room, err := setupShadowAndMirrorRoom(ctx, env, "rbd")
	if err != nil {
		return err
	}

	extraShadows := make([]string, 0, 2)
	for i := range 2 {
		u, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
			FederationID: fmt.Sprintf("rebuild%d-%s@site-b.example", i, env.RunID),
			DisplayName:  fmt.Sprintf("Rebuild %d", i),
		})
		if err != nil {
			return err
		}
		extraShadows = append(extraShadows, u.FederationID)
	}

	wantSeq := make(map[string]int64, 3)
	for i := range 3 {
		fedID := fmt.Sprintf("01J9Z8RBM%s%d@site-b.example", strings.ToUpper(env.RunID), i)
		body := fmt.Sprintf("rebuild message %d", i)
		if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
			FederationID:       fedID,
			Seq:                int64(10 + i),
			SenderFederationID: writer.FederationID,
			EventType:          adapterv1.EventMessageText,
			Content:            []byte(fmt.Sprintf(`{"body":%q}`, body)),
			FallbackText:       body,
			OriginTS:           1796911430000,
		}); err != nil {
			return err
		}
		wantSeq[fedID] = int64(10 + i)
	}

	// 逐页（每页 1 条）列出消息映射：每条恰好出现一次且 seq 原样保留。
	seen := make(map[string]int)
	cursor := ""
	for range 20 {
		page, _, err := env.Client.ListRoomMessagesPage(ctx, room.LocalRoomID, cursor, 1)
		if err != nil {
			return err
		}
		for _, m := range page.Items {
			seen[m.FederationID]++
			if want, ok := wantSeq[m.FederationID]; ok && m.Seq != want {
				return fmt.Errorf("message %s seq = %d, want %d", m.FederationID, m.Seq, want)
			}
		}
		if !page.HasMore {
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			return fmt.Errorf("message listing has_more=true but next_cursor %q does not advance", page.NextCursor)
		}
		cursor = page.NextCursor
	}
	for fedID := range wantSeq {
		if seen[fedID] != 1 {
			return fmt.Errorf("message %s listed %d time(s), want exactly 1", fedID, seen[fedID])
		}
	}

	shadowSeen := make(map[string]int)
	cursor = ""
	for range 200 {
		page, _, err := env.Client.ListShadowUsers(ctx, cursor, 1)
		if err != nil {
			return err
		}
		for _, u := range page.Items {
			shadowSeen[u.FederationID]++
		}
		if !page.HasMore {
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			return fmt.Errorf("shadow user listing has_more=true but next_cursor %q does not advance", page.NextCursor)
		}
		cursor = page.NextCursor
	}
	for _, fedID := range append(extraShadows, writer.FederationID) {
		if shadowSeen[fedID] != 1 {
			return fmt.Errorf("shadow user %s listed %d time(s), want exactly 1", fedID, shadowSeen[fedID])
		}
	}

	found, err := findInPages(ctx, func(ctx context.Context, c string) ([]adapterv1.Room, string, bool, error) {
		page, _, err := env.Client.ListFederatedRooms(ctx, adapterv1.FederationRoleMirror, c, 1)
		return page.Items, page.NextCursor, page.HasMore, err
	}, func(r adapterv1.Room) bool {
		return r.FederationRoomID == room.FederationRoomID && r.LocalRoomID == room.LocalRoomID && r.Role == adapterv1.FederationRoleMirror
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("mirror room %s missing from GET /rooms?role=mirror", room.FederationRoomID)
	}
	return nil
}

func countShadowUsers(ctx context.Context, env *Env) (int, error) {
	total := 0
	cursor := ""
	for range 1000 {
		page, _, err := env.Client.ListShadowUsers(ctx, cursor, 200)
		if err != nil {
			return 0, err
		}
		total += len(page.Items)
		if !page.HasMore || page.NextCursor == "" || page.NextCursor == cursor {
			return total, nil
		}
		cursor = page.NextCursor
	}
	return total, nil
}

func assertNoOutboxEvents(ctx context.Context, env *Env, after, what string) error {
	resp, _, err := env.Client.PollOutbox(ctx, after, 50, 0)
	if err != nil {
		return err
	}
	if len(resp.Events) > 0 {
		return fmt.Errorf("%s write-on-behalf leaked %d event(s) into outbox", what, len(resp.Events))
	}
	return nil
}
