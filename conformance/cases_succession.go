package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// successionCases 覆盖归属移交与续建房间对站点的要求（ADR-0016）。
func successionCases() []Case {
	return []Case{
		{
			ID:           "succession.mirror_follows_new_owner",
			Group:        "succession",
			Description:  "同一 federation_room_id 的镜像房间可更新 owner_domain：本地房间 ID 与历史消息不变，且不要求它等于房间 ID 的域名",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseSuccessionMirrorFollows,
		},
		{
			ID:           "succession.role_switch",
			Group:        "succession",
			Description:  "PUT /rooms/{room_id}/federation 可在 mirror 与 owner 之间切换：历史消息与成员保留，切换写入 kizuna.room.federated，切回镜像后继续受理代写",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomTransfer},
			Run:          caseSuccessionRoleSwitch,
		},
		{
			ID:           "succession.continuation_room",
			Group:        "succession",
			Description:  "POST /rooms/{room_id}/continuation 幂等建立本站持有的续建房间：复制群资料与本地成员、不含影子用户、关联原房间并只写入一次 kizuna.room.federated",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomContinuation},
			Run:          caseSuccessionContinuation,
		},
		{
			ID:           "succession.successor_archives_room",
			Group:        "succession",
			Description:  "PUT /rooms/{room_id}/successor 幂等归档房间并记录续建房间，不回流发件箱，之后的代写返回 409",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreRoomContinuation},
			Run:          caseSuccessionSuccessor,
		},
	}
}

// successionRoom 建立一个含一条远端消息、一位影子成员与一位本地成员的镜像房间。
func successionRoom(ctx context.Context, env *Env, suffix string) (adapterv1.ShadowUser, adapterv1.MirrorRoom, string, error) {
	if env.Config.LocalUserID == "" || env.Config.SiteDomain == "" {
		return adapterv1.ShadowUser{}, adapterv1.MirrorRoom{}, "", Skip("未配置本地用户或站点域名（--local-user-id、--site-domain）")
	}
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, suffix)
	if err != nil {
		return shadow, room, "", err
	}
	id := func(n int) string {
		return fmt.Sprintf("01J9Z8SU%s%s%d@site-b.example", strings.ToUpper(suffix), strings.ToUpper(env.RunID), n)
	}
	for i, user := range []string{shadow.FederationID, env.Config.LocalUserID + "@" + env.Config.SiteDomain} {
		if _, _, err := env.Client.ApplyMemberChange(ctx, room.LocalRoomID, user, adapterv1.MemberChangeRequest{
			EventFederationID: id(i + 1), Action: adapterv1.MemberActionJoin, ActorFederationID: shadow.FederationID,
			Role: adapterv1.MemberRoleMember, Seq: int64(i + 1),
		}); err != nil {
			return shadow, room, "", err
		}
	}
	msgID := id(3)
	return shadow, room, msgID, successionWrite(ctx, env, room.LocalRoomID, shadow.FederationID, msgID, 3)
}

func successionWrite(ctx context.Context, env *Env, localRoomID, sender, federationID string, seq int64) error {
	_, _, err := env.Client.WriteRoomMessage(ctx, localRoomID, successionMessage(sender, federationID, seq))
	return err
}

func successionMessage(sender, federationID string, seq int64) adapterv1.WriteMessageRequest {
	return adapterv1.WriteMessageRequest{
		FederationID: federationID, Seq: seq, SenderFederationID: sender, EventType: adapterv1.EventMessageText,
		Content: json.RawMessage(`{"body":"succession"}`), FallbackText: "succession", OriginTS: 1796911430123,
	}
}

// expectRoom 查询房间并核对联邦归属与历史消息是否保留。
func expectRoom(ctx context.Context, env *Env, localRoomID, fedRoomID string, role adapterv1.FederationRole, owner, msgID string) error {
	got, _, err := env.Client.GetRoom(ctx, localRoomID)
	if err != nil {
		return err
	}
	if !got.Federated || got.ReadOnly || got.FederationRoomID != fedRoomID || got.Role != role || got.OwnerDomain != owner {
		return fmt.Errorf("GET /rooms/%s = federated %t, read_only %t, id %q, role %q, owner %q; want active %q as %q owned by %q",
			localRoomID, got.Federated, got.ReadOnly, got.FederationRoomID, got.Role, got.OwnerDomain, fedRoomID, role, owner)
	}
	msgs, _, err := env.Client.ListRoomMessages(ctx, localRoomID, msgID)
	if err != nil {
		return err
	}
	if len(msgs.Items) != 1 {
		return fmt.Errorf("message %s is gone after the owner changed", msgID)
	}
	return nil
}

func caseSuccessionMirrorFollows(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "sfo")
	if err != nil {
		return err
	}
	msgID := fmt.Sprintf("01J9Z8SFO%s01@site-b.example", strings.ToUpper(env.RunID))
	if err := successionWrite(ctx, env, room.LocalRoomID, shadow.FederationID, msgID, 1); err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	moved, _, err := env.Client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: room.FederationRoomID, OwnerDomain: "site-c.example", Name: room.Name, Kind: room.Kind,
	})
	if err != nil {
		return err
	}
	if moved.LocalRoomID != room.LocalRoomID || moved.OwnerDomain != "site-c.example" {
		return fmt.Errorf("owner change returned local_room_id %q owner %q, want %q site-c.example", moved.LocalRoomID, moved.OwnerDomain, room.LocalRoomID)
	}
	if err := expectRoom(ctx, env, room.LocalRoomID, room.FederationRoomID, adapterv1.FederationRoleMirror, "site-c.example", msgID); err != nil {
		return err
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "mirror room owner change")
}

func caseSuccessionRoleSwitch(ctx context.Context, env *Env) error {
	shadow, room, msgID, err := successionRoom(ctx, env, "srs")
	if err != nil {
		return err
	}
	for i, step := range []struct {
		role  adapterv1.FederationRole
		owner string
	}{{adapterv1.FederationRoleOwner, env.Config.SiteDomain}, {adapterv1.FederationRoleMirror, "site-c.example"}} {
		outboxBefore, err := drainOutboxTail(ctx, env.Client)
		if err != nil {
			return err
		}
		if _, _, err := env.Client.EnableRoomFederation(ctx, room.LocalRoomID, adapterv1.EnableFederationRequest{
			ActorLocalUserID: env.Config.LocalUserID, FederationRoomID: room.FederationRoomID, Role: step.role, OwnerDomain: step.owner,
		}); err != nil {
			return err
		}
		if err := expectRoom(ctx, env, room.LocalRoomID, room.FederationRoomID, step.role, step.owner, msgID); err != nil {
			return err
		}
		if err := expectFederatedOnce(ctx, env, outboxBefore, room.FederationRoomID, step.role); err != nil {
			return err
		}
		if err := successionWrite(ctx, env, room.LocalRoomID, shadow.FederationID, fmt.Sprintf("01J9Z8SRW%s%d0@site-b.example", strings.ToUpper(env.RunID), i), int64(10+i)); err != nil {
			return fmt.Errorf("write-on-behalf as %s: %w", step.role, err)
		}
	}
	members, _, err := env.Client.ListRoomMembers(ctx, room.LocalRoomID)
	if err != nil {
		return err
	}
	if len(members.Items) != 2 {
		return fmt.Errorf("room has %d members after switching roles, want 2", len(members.Items))
	}
	again, _, err := env.Client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: room.FederationRoomID, OwnerDomain: "site-c.example", Name: room.Name, Kind: room.Kind,
	})
	if err != nil {
		return err
	}
	if again.LocalRoomID != room.LocalRoomID {
		return fmt.Errorf("PUT /mirror-rooms created %q for a room already bound to %q", again.LocalRoomID, room.LocalRoomID)
	}
	return nil
}

// expectFederatedOnce 核对 after 之后恰好有一条该房间的 kizuna.room.federated 事件。
func expectFederatedOnce(ctx context.Context, env *Env, after, fedRoomID string, role adapterv1.FederationRole) error {
	resp, _, err := env.Client.PollOutbox(ctx, after, 50, 0)
	if err != nil {
		return err
	}
	n := 0
	for _, ev := range resp.Events {
		var p adapterv1.RoomFederatedPayload
		if ev.EventType == adapterv1.EventRoomFederated && json.Unmarshal(ev.Payload, &p) == nil && p.FederationRoomID == fedRoomID && p.Role == role {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("outbox has %d %s event(s) with role %s for %s, want 1", n, adapterv1.EventRoomFederated, role, fedRoomID)
	}
	return nil
}

func caseSuccessionContinuation(ctx context.Context, env *Env) error {
	_, room, _, err := successionRoom(ctx, env, "sct")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	req := adapterv1.ContinueRoomRequest{
		ActorLocalUserID: env.Config.LocalUserID,
		FederationRoomID: fmt.Sprintf("01J9Z8SCN%s00@%s", strings.ToUpper(env.RunID), env.Config.SiteDomain),
		OwnerDomain:      env.Config.SiteDomain,
	}
	first, _, err := env.Client.ContinueRoom(ctx, room.LocalRoomID, req)
	if err != nil {
		return err
	}
	second, _, err := env.Client.ContinueRoom(ctx, room.LocalRoomID, req)
	if err != nil {
		return err
	}
	if first.LocalRoomID == room.LocalRoomID || first.LocalRoomID != second.LocalRoomID {
		return fmt.Errorf("continuation returned %q then %q, want one new room", first.LocalRoomID, second.LocalRoomID)
	}
	got, _, err := env.Client.GetRoom(ctx, first.LocalRoomID)
	if err != nil {
		return err
	}
	if !got.Federated || got.Role != adapterv1.FederationRoleOwner || got.FederationRoomID != req.FederationRoomID ||
		got.PredecessorFederationRoomID != room.FederationRoomID || got.Name != room.Name {
		return fmt.Errorf("continuation room = %+v, want an owned copy of %q linked to %s", got, room.Name, room.FederationRoomID)
	}
	members, _, err := env.Client.ListRoomMembers(ctx, first.LocalRoomID)
	if err != nil {
		return err
	}
	if len(members.Items) != 1 || members.Items[0].LocalUserID != env.Config.LocalUserID || members.Items[0].Role != adapterv1.MemberRoleOwner {
		return fmt.Errorf("continuation room members = %+v, want only %s as owner", members.Items, env.Config.LocalUserID)
	}
	return expectFederatedOnce(ctx, env, outboxBefore, req.FederationRoomID, adapterv1.FederationRoleOwner)
}

func caseSuccessionSuccessor(ctx context.Context, env *Env) error {
	shadow, room, _, err := successionRoom(ctx, env, "ssr")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}
	successor := fmt.Sprintf("01J9Z8SSN%s00@site-c.example", strings.ToUpper(env.RunID))
	for range 2 {
		if _, _, err := env.Client.SetRoomSuccessor(ctx, room.LocalRoomID, adapterv1.SetRoomSuccessorRequest{
			SuccessorFederationRoomID: successor, SuccessorOwnerDomain: "site-c.example", Reason: "conformance",
		}); err != nil {
			return err
		}
	}
	got, _, err := env.Client.GetRoom(ctx, room.LocalRoomID)
	if err != nil {
		return err
	}
	if got.Federated || !got.ReadOnly || got.SuccessorFederationRoomID != successor {
		return fmt.Errorf("archived room = federated %t, read_only %t, successor %q; want archived with %q", got.Federated, got.ReadOnly, got.SuccessorFederationRoomID, successor)
	}
	_, resp, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, successionMessage(shadow.FederationID, fmt.Sprintf("01J9Z8SSW%s00@site-b.example", strings.ToUpper(env.RunID)), 9))
	if resp.StatusCode != http.StatusConflict {
		return errors.Join(fmt.Errorf("write to an archived room returned %d, want 409", resp.StatusCode), err)
	}
	return assertNoOutboxEvents(ctx, env, outboxBefore, "room successor")
}
