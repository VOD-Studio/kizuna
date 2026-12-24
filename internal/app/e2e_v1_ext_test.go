package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
)

func TestE2ERoomProfileSnapshotSyncAndFallback(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	// C 仅声明 core.text，未协商 core.room.profile，用于验证群资料回退文本降级。
	c := newNodeWithCaps(t, "C", true, []string{adapterv1.CapabilityCoreText})
	d := newNode(t, "D", true)
	a.configure(b, c, d)
	b.configure(a, c, d)
	c.configure(a, b, d)
	d.configure(a, b, c)
	a.start()
	b.start()
	c.start()
	d.start()
	t.Cleanup(func() { a.stop(); b.stop(); c.stop(); d.stop() })

	ctx := context.Background()
	user := refsite.DefaultLocalUserID

	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "prof-inv-b")
	conformanceInvite(t, a, refsite.DefaultRoomID, user, c.user(user), "prof-inv-c")

	var mirrorB, mirrorC string
	eventually(t, "B and C mirror rooms ready", func() error {
		var err error
		if mirrorB, err = b.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if mirrorC, err = c.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if m, err := a.member(refsite.DefaultRoomID, b.user(user)); err != nil || !m.Active {
			return fmt.Errorf("B member not active on A: %w", err)
		}
		return nil
	})

	// 1. 普通成员尝试修改群资料，应被持有方拒绝（进入 B 的提交死信），群名保持不变。
	if err := b.ref.LocalUpdateRoomProfile(mirrorB, user, "Unauthorized Rename", "bad", ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "non-admin room.update rejected into B dead letters", func() error {
		var st app.Status
		if code := b.local(http.MethodGet, app.PathStatus, nil, &st); code != http.StatusOK {
			return fmt.Errorf("status %d", code)
		}
		for _, dl := range st.DeadLetters {
			if dl.Kind == "submit" && dl.Code == "PERMISSION_DENIED" {
				return nil
			}
		}
		return fmt.Errorf("expected PERMISSION_DENIED dead letter, got %+v", st.DeadLetters)
	})
	if rA, err := a.site.GetRoom(ctx, refsite.DefaultRoomID); err != nil || rA.Name == "Unauthorized Rename" {
		t.Fatalf("unauthorized rename leaked to A: %+v %v", rA, err)
	}

	// 2. 持有方提升 B 的用户为管理员，随后由镜像方管理员修改群名、群简介与群头像。
	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, user, adapterv1.EventMemberRole, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(user),
		Role:               adapterv1.MemberRoleAdmin,
	}, "设为管理员"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "B user promoted to admin on B", func() error {
		m, err := b.member(mirrorB, user)
		if err != nil || m.Role != adapterv1.MemberRoleAdmin {
			return fmt.Errorf("bob role on B = %+v, %w", m, err)
		}
		return nil
	})

	b.ref.PutLocalMedia("grp-avatar-1", "image/png", samplePNG)
	if err := b.ref.LocalUpdateRoomProfile(mirrorB, user, "Federated Crew", "Welcome topic v1", "grp-avatar-1"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "A and B converge on updated room profile", func() error {
		rA, err := a.site.GetRoom(ctx, refsite.DefaultRoomID)
		if err != nil {
			return err
		}
		rB, err := b.site.GetRoom(ctx, mirrorB)
		if err != nil {
			return err
		}
		wantAvatarID := "grp-avatar-1@" + b.addr
		if rA.Name != "Federated Crew" || rA.Topic != "Welcome topic v1" || rA.AvatarMediaID != wantAvatarID || !strings.Contains(rA.AvatarURL, "/local/v1/media/") {
			return fmt.Errorf("A room not converged: %+v", rA)
		}
		if rB.Name != "Federated Crew" || rB.Topic != "Welcome topic v1" || rB.AvatarMediaID != wantAvatarID || !strings.Contains(rB.AvatarURL, "/local/v1/media/") {
			return fmt.Errorf("B room not converged: %+v", rB)
		}
		return nil
	})

	// 确认 A 侧群头像经 A 的媒体代理拉取成功，且未暴露源站地址。
	rA, err := a.site.GetRoom(ctx, refsite.DefaultRoomID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rA.AvatarURL, b.siteSrv.URL) {
		t.Fatalf("avatar URL leaked origin site address: %q", rA.AvatarURL)
	}
	resp, err := http.Get(rA.AvatarURL)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(raw) != string(samplePNG) {
		t.Fatalf("proxy fetch room avatar status=%d len=%d", resp.StatusCode, len(raw))
	}

	// 3. 再次更新到 v2，再重放更旧 seq 的 UpdateRoomState，不得回滚到旧状态。
	if err := a.ref.LocalUpdateRoomProfile(refsite.DefaultRoomID, user, "Federated Crew v2", "Latest topic v2", "grp-avatar-1@"+b.addr); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both sites reach v2 profile", func() error {
		rB, err := b.site.GetRoom(ctx, mirrorB)
		if err != nil {
			return err
		}
		if rB.Name != "Federated Crew v2" || rB.Topic != "Latest topic v2" {
			return fmt.Errorf("B not at v2: %+v", rB)
		}
		return nil
	})
	if _, err := b.site.UpdateRoomState(ctx, mirrorB, adapterv1.UpdateRoomStateRequest{
		EventFederationID: "01J9Z8STALE000000000000000@" + a.addr,
		Seq:               1,
		ActorFederationID: a.user(user),
		Profile: &adapterv1.RoomProfileState{
			Name:  "Stale Rollback Name",
			Topic: "Stale Rollback Topic",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if rB, err := b.site.GetRoom(ctx, mirrorB); err != nil || rB.Name != "Federated Crew v2" || rB.Topic != "Latest topic v2" {
		t.Fatalf("stale room.update rolled back state on B: %+v %v", rB, err)
	}

	// 4. 未协商 core.room.profile 的 C 站看到回退文本。
	eventually(t, "C without core.room.profile sees fallback text", func() error {
		recs, err := c.allRecords(mirrorC)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if strings.Contains(r.FallbackText, "Federated Crew") {
				return nil
			}
		}
		return fmt.Errorf("C missing fallback text message, records=%d", len(recs))
	})

	// 5. 新加入站点 D 建镜像房间即带当前群资料（v2）。
	conformanceInvite(t, a, refsite.DefaultRoomID, user, d.user(user), "prof-inv-d")
	eventually(t, "newly invited D immediately has current room profile", func() error {
		mirrorD, err := d.mirrorRoom(fedRoom)
		if err != nil {
			return err
		}
		rD, err := d.site.GetRoom(ctx, mirrorD)
		if err != nil {
			return err
		}
		if rD.Name != "Federated Crew v2" || rD.Topic != "Latest topic v2" || rD.AvatarMediaID != "grp-avatar-1@"+b.addr {
			return fmt.Errorf("D mirror room missing current profile: %+v", rD)
		}
		return nil
	})
}

func TestE2EBotAdmissionIdentityAndDirectMessage(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	a.configure(b)
	b.configure(a)
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	ctx := context.Background()
	alice := refsite.DefaultLocalUserID
	bob := refsite.DefaultLocalUserID

	// 在 B 站创建一个本地机器人成员。
	if err := b.ref.AddLocalBot("helper-bot", "Helper Bot"); err != nil {
		t.Fatal(err)
	}

	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: alice}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user(bob), "bot-inv-bob")
	var mirrorB string
	eventually(t, "bob joined room", func() error {
		var err error
		if mirrorB, err = b.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if m, err := a.member(refsite.DefaultRoomID, b.user(bob)); err != nil || !m.Active {
			return fmt.Errorf("bob not active on A: %w", err)
		}
		return nil
	})

	// 1. 默认 bot_admission=false 时，持有方拒绝邀请机器人成员。
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user("helper-bot"), "bot-inv-blocked")
	eventually(t, "inviting bot rejected while bot_admission=false", func() error {
		var st app.Status
		if code := a.local(http.MethodGet, app.PathStatus, nil, &st); code != http.StatusOK {
			return fmt.Errorf("status %d", code)
		}
		for _, dl := range st.DeadLetters {
			if dl.Kind == "outbox" && dl.Code == "PERMISSION_DENIED" {
				return nil
			}
		}
		return fmt.Errorf("expected outbox PERMISSION_DENIED dead letter on A, got %+v", st.DeadLetters)
	})
	if m, err := a.member(refsite.DefaultRoomID, b.user("helper-bot")); err == nil && m.Active {
		t.Fatalf("bot unexpectedly joined while bot_admission=false: %+v", m)
	}

	// 2. 提升 B 的 bob 为管理员，由镜像方管理员开启 bot_admission=true。
	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, alice, adapterv1.EventMemberRole, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(bob),
		Role:               adapterv1.MemberRoleAdmin,
	}, "设为管理员"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob promoted on B", func() error {
		m, err := b.member(mirrorB, bob)
		if err != nil || m.Role != adapterv1.MemberRoleAdmin {
			return fmt.Errorf("bob role = %+v, %w", m, err)
		}
		return nil
	})
	if err := b.ref.LocalUpdateRoomAccess(mirrorB, bob, adapterv1.RoomAccessPolicy{
		JoinRule:     adapterv1.JoinRuleInvite,
		Listed:       false,
		BotAdmission: true,
	}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bot_admission=true synced to A and B", func() error {
		rA, err := a.site.GetRoom(ctx, refsite.DefaultRoomID)
		if err != nil {
			return err
		}
		rB, err := b.site.GetRoom(ctx, mirrorB)
		if err != nil {
			return err
		}
		if rA.Access == nil || !rA.Access.BotAdmission || rB.Access == nil || !rB.Access.BotAdmission {
			return fmt.Errorf("access not converged: A=%+v B=%+v", rA.Access, rB.Access)
		}
		return nil
	})

	// 3. 开启后邀请机器人成员成功，且机器人标识在 A 的影子用户与成员列表中可见。
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user("helper-bot"), "bot-inv-allowed")
	eventually(t, "bot joined and shadow user carries is_bot=true on A", func() error {
		m, err := a.member(refsite.DefaultRoomID, b.user("helper-bot"))
		if err != nil || !m.Active || !m.IsBot {
			return fmt.Errorf("bot member on A = %+v, %w", m, err)
		}
		page, err := a.site.ListShadowUsers(ctx, "", 100)
		if err != nil {
			return err
		}
		for _, u := range page.Items {
			if u.FederationID == b.user("helper-bot") {
				if !u.IsBot || u.DisplayName != "Helper Bot" {
					return fmt.Errorf("bot shadow on A = %+v", u)
				}
				return nil
			}
		}
		return fmt.Errorf("bot shadow user not found on A")
	})

	// 4. 用户与机器人私聊仅受接收方私聊开关约束，不受房间 bot_admission 开关限制。
	// 先关闭机器人私聊开关 → 拒绝 403 DM_FORBIDDEN。
	if err := b.ref.SetUserPrivacy("helper-bot", adapterv1.UserPrivacySettings{AllowFederatedDM: false}); err != nil {
		t.Fatal(err)
	}
	var errResp adapterv1.ErrorResponse
	if code := a.local(http.MethodPost, app.PathDMOpen, app.OpenDMRequest{
		InitiatorLocalUserID: alice,
		TargetFederationID:   b.user("helper-bot"),
		TxnID:                "dm-bot-blocked",
	}, &errResp); code != http.StatusForbidden || errResp.Error.Code != adapterv1.ErrorCodeDMForbidden {
		t.Fatalf("expected 403 DM_FORBIDDEN when bot disables DM, got status=%d resp=%+v", code, errResp)
	}
	// 开启机器人私聊开关 → 私聊建立并可互发消息。
	if err := b.ref.SetUserPrivacy("helper-bot", adapterv1.UserPrivacySettings{AllowFederatedDM: true}); err != nil {
		t.Fatal(err)
	}
	var dmRoom adapterv1.Room
	if code := a.local(http.MethodPost, app.PathDMOpen, app.OpenDMRequest{
		InitiatorLocalUserID: alice,
		TargetFederationID:   b.user("helper-bot"),
		TxnID:                "dm-bot-ok",
	}, &dmRoom); code != http.StatusCreated {
		t.Fatalf("open DM with bot status=%d", code)
	}
	eventually(t, "bot receives DM mirror room on B", func() error {
		dmMirror, err := b.mirrorRoom(dmRoom.FederationRoomID)
		if err != nil {
			return err
		}
		m, err := b.member(dmMirror, "helper-bot")
		if err != nil || !m.Active {
			return fmt.Errorf("helper-bot not active in DM: %+v %w", m, err)
		}
		return nil
	})
}

func TestE2EMentionsAndRoomAllAuthorization(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	// C 未协商 core.mention，仅启用 core.text 与 core.edit。
	c := newNodeWithCaps(t, "C", true, []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreEdit})
	a.configure(b, c)
	b.configure(a, c)
	c.configure(a, b)
	a.start()
	b.start()
	c.start()
	t.Cleanup(func() { a.stop(); b.stop(); c.stop() })

	user := refsite.DefaultLocalUserID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "mnt-inv-b")
	conformanceInvite(t, a, refsite.DefaultRoomID, user, c.user(user), "mnt-inv-c")

	var mirrorB, mirrorC string
	eventually(t, "B and C joined mention room", func() error {
		var err error
		if mirrorB, err = b.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if mirrorC, err = c.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if m, err := a.member(refsite.DefaultRoomID, b.user(user)); err != nil || !m.Active {
			return fmt.Errorf("bob not active on A: %w", err)
		}
		if m, err := a.member(refsite.DefaultRoomID, c.user(user)); err != nil || !m.Active {
			return fmt.Errorf("charlie not active on A: %w", err)
		}
		return nil
	})

	// 1. A 发消息同时 @B 本地用户与 @C 远端用户：B 解析为 1 个本地用户 + 1 个影子用户；C 未协商能力则丢弃字段且正文可读。
	p1, _ := json.Marshal(adapterv1.TextMessageContent{
		Body:     "hello @bob and @charlie",
		Mentions: &adapterv1.Mentions{Users: []string{b.user(user), c.user(user)}},
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, user, "mnt-txn-1", adapterv1.EventMessageText, p1, "hello @bob and @charlie", ""); err != nil {
		t.Fatal(err)
	}
	var msg1FedID string
	eventually(t, "B resolves local and shadow mentions, C strips mentions", func() error {
		recsB, err := b.allRecords(mirrorB)
		if err != nil {
			return err
		}
		var foundB bool
		for _, r := range recsB {
			if r.FallbackText == "hello @bob and @charlie" {
				msg1FedID = r.FederationID
				rm, ok := b.ref.MessageMentions(mirrorB, r.FederationID)
				if !ok || len(rm.Users) != 2 {
					return fmt.Errorf("B resolved mentions = %+v (ok=%v)", rm, ok)
				}
				var sawLocal, sawShadow bool
				for _, u := range rm.Users {
					if u.FederationID == b.user(user) && !u.IsShadow && u.LocalUserID == user {
						sawLocal = true
					}
					if u.FederationID == c.user(user) && u.IsShadow && u.LocalUserID != "" {
						sawShadow = true
					}
				}
				if !sawLocal || !sawShadow {
					return fmt.Errorf("B mention resolution mismatch: %+v", rm.Users)
				}
				foundB = true
			}
		}
		if !foundB {
			return fmt.Errorf("msg1 not yet on B")
		}
		recsC, err := c.allRecords(mirrorC)
		if err != nil {
			return err
		}
		for _, r := range recsC {
			if r.FallbackText == "hello @bob and @charlie" {
				if strings.Contains(string(r.Content), `"mentions"`) {
					return fmt.Errorf("C should not receive mentions field: %s", string(r.Content))
				}
				var tc adapterv1.TextMessageContent
				_ = json.Unmarshal(r.Content, &tc)
				if tc.Body != "hello @bob and @charlie" {
					return fmt.Errorf("C body = %q", tc.Body)
				}
				return nil
			}
		}
		return fmt.Errorf("msg1 not yet on C")
	})

	// 2. 普通成员 @全体被持有方拒绝；提升为管理员后 @全体成功。
	pAllDenied, _ := json.Marshal(adapterv1.TextMessageContent{
		Body:     "unauthorized @all",
		Mentions: &adapterv1.Mentions{Room: true},
	})
	if _, err := b.ref.LocalSendRichMessage(mirrorB, user, "mnt-all-deny", adapterv1.EventMessageText, pAllDenied, "unauthorized @all", ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "non-admin @all rejected into B dead letters", func() error {
		var st app.Status
		if code := b.local(http.MethodGet, app.PathStatus, nil, &st); code != http.StatusOK {
			return fmt.Errorf("status %d", code)
		}
		for _, dl := range st.DeadLetters {
			if dl.Kind == "submit" && dl.Code == "PERMISSION_DENIED" {
				return nil
			}
		}
		return fmt.Errorf("waiting for @all rejection, dls=%+v", st.DeadLetters)
	})

	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, user, adapterv1.EventMemberRole, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(user),
		Role:               adapterv1.MemberRoleAdmin,
	}, "设为管理员"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob promoted on B", func() error {
		m, err := b.member(mirrorB, user)
		if err != nil || m.Role != adapterv1.MemberRoleAdmin {
			return fmt.Errorf("bob role = %+v %w", m, err)
		}
		return nil
	})
	pAllOK, _ := json.Marshal(adapterv1.TextMessageContent{
		Body:     "admin @all notice",
		Mentions: &adapterv1.Mentions{Room: true},
	})
	if _, err := b.ref.LocalSendRichMessage(mirrorB, user, "mnt-all-ok", adapterv1.EventMessageText, pAllOK, "admin @all notice", ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "admin @all delivered to A", func() error {
		recsA, err := a.allRecords(refsite.DefaultRoomID)
		if err != nil {
			return err
		}
		for _, r := range recsA {
			if r.FallbackText == "admin @all notice" {
				rm, ok := a.ref.MessageMentions(refsite.DefaultRoomID, r.FederationID)
				if !ok || !rm.Room || !rm.AddedRoom {
					return fmt.Errorf("A @all mentions = %+v (ok=%v)", rm, ok)
				}
				return nil
			}
		}
		return fmt.Errorf("admin @all not yet on A")
	})

	// 3. 编辑消息：先只提 @bob，再编辑追加 @charlie → B 侧编辑提及仅将 @charlie 标为新增。
	pOrig, _ := json.Marshal(adapterv1.TextMessageContent{
		Body:     "ping bob",
		Mentions: &adapterv1.Mentions{Users: []string{b.user(user)}},
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, user, "mnt-edit-src", adapterv1.EventMessageText, pOrig, "ping bob", ""); err != nil {
		t.Fatal(err)
	}
	var editTargetID string
	eventually(t, "edit target arrives on B", func() error {
		recsB, err := b.allRecords(mirrorB)
		if err != nil {
			return err
		}
		for _, r := range recsB {
			if r.FallbackText == "ping bob" && r.FederationID != "" {
				editTargetID = r.FederationID
				return nil
			}
		}
		return fmt.Errorf("ping bob not yet on B (msg1=%s)", msg1FedID)
	})
	pEdited, _ := json.Marshal(adapterv1.TextMessageContent{
		Body:     "ping bob and charlie",
		Mentions: &adapterv1.Mentions{Users: []string{b.user(user), c.user(user)}},
	})
	if err := a.ref.LocalEditMessage(refsite.DefaultRoomID, user, editTargetID, pEdited, "ping bob and charlie"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "edit mentions on B only marks newly added charlie", func() error {
		edits := b.ref.AllEditMentions(mirrorB)
		for _, rm := range edits {
			if len(rm.Users) == 2 && len(rm.AddedUsers) == 1 && rm.AddedUsers[0].FederationID == c.user(user) {
				return nil
			}
		}
		return fmt.Errorf("edit mentions on B = %+v", edits)
	})
}

func TestE2EStreamingDraftsThrottleCapAndReplace(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	c := newNode(t, "C", true)
	// D 未协商 core.draft，只收到最终消息。
	d := newNodeWithCaps(t, "D", true, []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreEphemeral})
	a.configure(b, c, d)
	b.configure(a, c, d)
	c.configure(a, b, d)
	d.configure(a, b, c)
	// 调小 B 的草稿上限与帧率便于快速确定性测试节流合并与超限停发。
	b.cfg.Tuning.DraftMaxFPS = 5
	b.cfg.Tuning.DraftMaxBytes = 64
	a.start()
	b.start()
	c.start()
	d.start()
	t.Cleanup(func() { a.stop(); b.stop(); c.stop(); d.stop() })

	user := refsite.DefaultLocalUserID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "drf-inv-b")
	conformanceInvite(t, a, refsite.DefaultRoomID, user, c.user(user), "drf-inv-c")
	conformanceInvite(t, a, refsite.DefaultRoomID, user, d.user(user), "drf-inv-d")

	var mirrorB, mirrorC, mirrorD string
	eventually(t, "B, C, D joined draft room", func() error {
		var err error
		if mirrorB, err = b.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if mirrorC, err = c.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if mirrorD, err = d.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if m, err := a.member(refsite.DefaultRoomID, b.user(user)); err != nil || !m.Active {
			return fmt.Errorf("B not ready on A: %w", err)
		}
		return nil
	})

	// 1. 持有方 A 发起流式草稿 → C 收到，最终消息按 txn_id 取代；D（无 core.draft）未收到草稿但收到最终消息。
	if code := a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		LocalRoomID: refsite.DefaultRoomID, ActorLocalUserID: user, Kind: adapterv1.EphemeralKindDraft,
		Active: true, TTLMS: 10000, TxnID: "draft-a-1", Rev: 1, Body: "Owner typing...",
	}, nil); code != http.StatusNoContent {
		t.Fatalf("draft A status %d", code)
	}
	eventually(t, "C receives owner draft", func() error {
		for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
			if dr.TxnID == "draft-a-1" && dr.Body == "Owner typing..." {
				return nil
			}
		}
		return fmt.Errorf("owner draft not yet on C")
	})
	if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, user, "draft-a-1", "Owner final answer"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "final message replaces owner draft on C and reaches D without drafts", func() error {
		recsC, _ := c.allRecords(mirrorC)
		recsD, _ := d.allRecords(mirrorD)
		var okC, okD bool
		for _, r := range recsC {
			if r.FallbackText == "Owner final answer" {
				okC = true
			}
		}
		for _, r := range recsD {
			if r.FallbackText == "Owner final answer" {
				okD = true
			}
		}
		if !okC || !okD {
			return fmt.Errorf("final not delivered yet okC=%v okD=%v", okC, okD)
		}
		for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
			if dr.TxnID == "draft-a-1" {
				return fmt.Errorf("draft-a-1 was not cleared on final arrival")
			}
		}
		return nil
	})
	if len(d.ref.ActiveDrafts(mirrorD, time.Now())) != 0 || len(d.ref.Ephemerals(mirrorD)) != 0 {
		t.Fatalf("D without core.draft unexpectedly received draft ephemerals: %+v", d.ref.Ephemerals(mirrorD))
	}

	// 2. 镜像方 B 快速超频推送 8 帧（合并到配置帧率内），经持有方 A 路由到 C，乱序旧 rev 不回退，最终消息取代草稿。
	for rev := int64(1); rev <= 8; rev++ {
		if code := b.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
			LocalRoomID: mirrorB, ActorLocalUserID: user, Kind: adapterv1.EphemeralKindDraft,
			Active: true, TTLMS: 10000, TxnID: "draft-b-burst", Rev: rev, Body: fmt.Sprintf("burst-%d", rev),
		}, nil); code != http.StatusNoContent {
			t.Fatalf("burst draft status %d", code)
		}
	}
	eventually(t, "C converges to latest coalesced burst rev=8", func() error {
		for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
			if dr.TxnID == "draft-b-burst" && dr.Rev == 8 && dr.Body == "burst-8" {
				return nil
			}
		}
		return fmt.Errorf("burst draft on C = %+v", c.ref.ActiveDrafts(mirrorC, time.Now()))
	})
	// 验证合并：8 帧超频推送被合并后到达 C 的草稿帧数应严格小于 8。
	burstCount := 0
	for _, ep := range c.ref.Ephemerals(mirrorC) {
		if ep.Event.Kind == adapterv1.EphemeralKindDraft && ep.Event.TxnID == "draft-b-burst" {
			burstCount++
		}
	}
	if burstCount >= 8 {
		t.Fatalf("expected burst coalescing (<8 frames), got %d frames on C", burstCount)
	}
	// 乱序发送旧 rev=3 不回退 rev=8。
	_ = b.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		LocalRoomID: mirrorB, ActorLocalUserID: user, Kind: adapterv1.EphemeralKindDraft,
		Active: true, TTLMS: 10000, TxnID: "draft-b-burst", Rev: 3, Body: "stale-3",
	}, nil)
	time.Sleep(300 * time.Millisecond)
	for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
		if dr.TxnID == "draft-b-burst" && dr.Rev != 8 {
			t.Fatalf("out-of-order rev rolled back draft on C: %+v", dr)
		}
	}
	if _, err := b.ref.LocalSendMessage(mirrorB, user, "draft-b-burst", "Mirror final answer"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "mirror final message replaces draft on C", func() error {
		recsC, _ := c.allRecords(mirrorC)
		for _, r := range recsC {
			if r.FallbackText == "Mirror final answer" {
				for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
					if dr.TxnID == "draft-b-burst" {
						return fmt.Errorf("draft-b-burst still active after final message")
					}
				}
				return nil
			}
		}
		return fmt.Errorf("mirror final not yet on C")
	})

	// 3. 显式取消与 TTL 到期均清除草稿。
	_ = a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		LocalRoomID: refsite.DefaultRoomID, ActorLocalUserID: user, Kind: adapterv1.EphemeralKindDraft,
		Active: true, TTLMS: 10000, TxnID: "draft-cancel", Rev: 1, Body: "will cancel",
	}, nil)
	eventually(t, "draft-cancel visible on C", func() error {
		for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
			if dr.TxnID == "draft-cancel" {
				return nil
			}
		}
		return fmt.Errorf("draft-cancel not yet on C")
	})
	_ = a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		LocalRoomID: refsite.DefaultRoomID, ActorLocalUserID: user, Kind: adapterv1.EphemeralKindDraft,
		Active: false, TxnID: "draft-cancel", Rev: 2, Cancelled: true,
	}, nil)
	eventually(t, "draft-cancel cleared on C", func() error {
		for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
			if dr.TxnID == "draft-cancel" {
				return fmt.Errorf("draft-cancel still active")
			}
		}
		return nil
	})

	_ = a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		LocalRoomID: refsite.DefaultRoomID, ActorLocalUserID: user, Kind: adapterv1.EphemeralKindDraft,
		Active: true, TTLMS: 120, TxnID: "draft-ttl", Rev: 1, Body: "short ttl",
	}, nil)
	eventually(t, "draft-ttl arrives then expires on C", func() error {
		saw := false
		for _, ep := range c.ref.Ephemerals(mirrorC) {
			if ep.Event.TxnID == "draft-ttl" {
				saw = true
			}
		}
		if !saw {
			return fmt.Errorf("draft-ttl not received")
		}
		for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
			if dr.TxnID == "draft-ttl" {
				return fmt.Errorf("draft-ttl not yet expired")
			}
		}
		return nil
	})

	// 4. 超出全文上限（64 字节）停发草稿，但最终消息仍正常到达。
	_ = b.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		LocalRoomID: mirrorB, ActorLocalUserID: user, Kind: adapterv1.EphemeralKindDraft,
		Active: true, TTLMS: 10000, TxnID: "draft-overcap", Rev: 1, Body: strings.Repeat("x", 100),
	}, nil)
	time.Sleep(250 * time.Millisecond)
	for _, dr := range c.ref.ActiveDrafts(mirrorC, time.Now()) {
		if dr.TxnID == "draft-overcap" {
			t.Fatalf("over-cap draft should not have been sent: %+v", dr)
		}
	}
}

func TestE2EForwardedMessageCrossRoomAndWireCheck(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	// C 未协商 ext.forward，验证回退文本。
	c := newNodeWithCaps(t, "C", true, []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreMedia})
	a.configure(b, c)
	b.configure(a, c)
	c.configure(a, b)
	a.start()
	b.start()
	c.start()
	t.Cleanup(func() { a.stop(); b.stop(); c.stop() })

	user := refsite.DefaultLocalUserID
	// 建立房间 1（A+B）与房间 2（A+B+C）。
	var r1 adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &r1); code != http.StatusOK {
		t.Fatalf("federate r1 status %d", code)
	}
	if err := a.ref.CreateLocalRoom("room-2", "Target Room", user); err != nil {
		t.Fatal(err)
	}
	var r2 adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/room-2/federate", app.FederateRequest{ActorLocalUserID: user}, &r2); code != http.StatusOK {
		t.Fatalf("federate r2 status %d", code)
	}
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "fwd-inv-r1-b")
	conformanceInvite(t, a, "room-2", user, b.user(user), "fwd-inv-r2-b")
	conformanceInvite(t, a, "room-2", user, c.user(user), "fwd-inv-r2-c")

	var mirrorR1B, mirrorR2B, mirrorR2C string
	eventually(t, "rooms 1 and 2 ready", func() error {
		var err error
		if mirrorR1B, err = b.mirrorRoom(r1.FederationRoomID); err != nil {
			return err
		}
		if mirrorR2B, err = b.mirrorRoom(r2.FederationRoomID); err != nil {
			return err
		}
		if mirrorR2C, err = c.mirrorRoom(r2.FederationRoomID); err != nil {
			return err
		}
		if m, err := a.member("room-2", b.user(user)); err != nil || !m.Active {
			return fmt.Errorf("B not in room-2: %w", err)
		}
		return nil
	})

	// A 在房间 1 发带图消息 → B 拉取后在本站重新托管并转发到房间 2。
	a.ref.PutLocalMedia("orig-pic", "image/png", samplePNG)
	origPayload, _ := json.Marshal(adapterv1.MediaMessageContent{
		Items:   []adapterv1.MediaItem{{MediaID: "orig-pic", MimeType: "image/png", Size: int64(len(samplePNG))}},
		Caption: "from room 1",
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, user, "fwd-orig", adapterv1.EventMessageMedia, origPayload, "[图片] from room 1", ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "B receives original media in room 1", func() error {
		recs, _ := b.allRecords(mirrorR1B)
		for _, rec := range recs {
			if rec.EventType == adapterv1.EventMessageMedia {
				return nil
			}
		}
		return fmt.Errorf("orig media not on B yet")
	})

	// B 重新托管媒体并携带 forwarded 标记转发到房间 2。
	b.ref.PutLocalMedia("rehosted-pic", "image/png", samplePNG)
	fwdPayload, _ := json.Marshal(adapterv1.MediaMessageContent{
		Items:   []adapterv1.MediaItem{{MediaID: "rehosted-pic", MimeType: "image/png", Size: int64(len(samplePNG))}},
		Caption: "forwarded copy",
		Forwarded: &adapterv1.ForwardedInfo{
			OriginalSenderName: "Alice Display",
			OriginalSentAt:     time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC),
		},
	})
	if _, err := b.ref.LocalSendRichMessage(mirrorR2B, user, "fwd-copy", adapterv1.EventMessageMedia, fwdPayload, "[转发自 Alice Display] forwarded copy", ""); err != nil {
		t.Fatal(err)
	}

	var fwdRecA adapterv1.MessageRecord
	eventually(t, "A receives forwarded media and C sees fallback text", func() error {
		recsA, _ := a.allRecords("room-2")
		var okA, okC bool
		for _, r := range recsA {
			if r.EventType == adapterv1.EventMessageMedia && r.FallbackText == "[转发自 Alice Display] forwarded copy" {
				fwdRecA = r
				okA = true
			}
		}
		recsC, _ := c.allRecords(mirrorR2C)
		for _, r := range recsC {
			if r.EventType == adapterv1.EventMessageText && r.FallbackText == "[转发自 Alice Display] forwarded copy" {
				okC = true
			}
		}
		if !okA || !okC {
			return fmt.Errorf("okA=%v okC=%v", okA, okC)
		}
		return nil
	})
	var mc adapterv1.MediaMessageContent
	if err := json.Unmarshal(fwdRecA.Content, &mc); err != nil || mc.Forwarded == nil || len(mc.Items) != 1 {
		t.Fatalf("unexpected forwarded media on A: %s", string(fwdRecA.Content))
	}
	rawFwd, _ := json.Marshal(mc.Forwarded)
	if strings.Contains(string(rawFwd), "@") {
		t.Fatalf("forwarded wire payload must not contain any federation address: %s", string(rawFwd))
	}
	resp, err := http.Get(mc.Items[0].URL)
	if err != nil {
		t.Fatal(err)
	}
	rawBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(rawBytes) != string(samplePNG) {
		t.Fatalf("rehosted media fetch failed: status=%d len=%d", resp.StatusCode, len(rawBytes))
	}
}

func TestE2EThreadsValidationAndReplyDowngrade(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	// C 支持 core.reply 但未协商 ext.thread，验证降级为引用回复。
	c := newNodeWithCaps(t, "C", true, []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreReply})
	a.configure(b, c)
	b.configure(a, c)
	c.configure(a, b)
	a.start()
	b.start()
	c.start()
	t.Cleanup(func() { a.stop(); b.stop(); c.stop() })

	user := refsite.DefaultLocalUserID
	var r1 adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &r1); code != http.StatusOK {
		t.Fatalf("federate r1 status %d", code)
	}
	if err := a.ref.CreateLocalRoom("other-room", "Other Room", user); err != nil {
		t.Fatal(err)
	}
	var r2 adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/other-room/federate", app.FederateRequest{ActorLocalUserID: user}, &r2); code != http.StatusOK {
		t.Fatalf("federate r2 status %d", code)
	}
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "thd-inv-b")
	conformanceInvite(t, a, refsite.DefaultRoomID, user, c.user(user), "thd-inv-c")

	var mirrorB, mirrorC string
	eventually(t, "B and C joined thread room", func() error {
		var err error
		if mirrorB, err = b.mirrorRoom(r1.FederationRoomID); err != nil {
			return err
		}
		if mirrorC, err = c.mirrorRoom(r1.FederationRoomID); err != nil {
			return err
		}
		if m, err := a.member(refsite.DefaultRoomID, b.user(user)); err != nil || !m.Active {
			return fmt.Errorf("B not active on A: %w", err)
		}
		return nil
	})

	// 在房间 1 和另一个房间分别发一条消息。
	if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, user, "thd-root", "root topic"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ref.LocalSendMessage("other-room", user, "thd-other", "message in other room"); err != nil {
		t.Fatal(err)
	}
	var rootID, otherMsgID string
	eventually(t, "root and other messages sequenced", func() error {
		recsB, _ := b.allRecords(mirrorB)
		for _, r := range recsB {
			if r.FallbackText == "root topic" && r.FederationID != "" {
				rootID = r.FederationID
			}
		}
		recsOther, _ := a.allRecords("other-room")
		for _, r := range recsOther {
			if r.FallbackText == "message in other room" && r.FederationID != "" {
				otherMsgID = r.FederationID
			}
		}
		if rootID == "" || otherMsgID == "" {
			return fmt.Errorf("rootID=%q otherMsgID=%q", rootID, otherMsgID)
		}
		return nil
	})

	// 1. 合法话题线程回复：A 与 B 的 thread_root 与 seq 一致；C 降级为 reply_to。
	replyPayload, _ := json.Marshal(adapterv1.TextMessageContent{Body: "thread reply 1", ThreadRoot: rootID})
	if _, err := b.ref.LocalSendRichMessage(mirrorB, user, "thd-reply-1", adapterv1.EventMessageText, replyPayload, "thread reply 1", ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "thread reply synced to A and downgraded to reply_to on C", func() error {
		recsA, _ := a.allRecords(refsite.DefaultRoomID)
		recsB, _ := b.allRecords(mirrorB)
		recsC, _ := c.allRecords(mirrorC)
		var seqA, seqB int64
		for _, r := range recsA {
			if r.FallbackText == "thread reply 1" && r.ThreadRootFederationID == rootID {
				seqA = r.Seq
			}
		}
		for _, r := range recsB {
			if r.FallbackText == "thread reply 1" && r.FederationID != "" {
				seqB = r.Seq
			}
		}
		var okC bool
		for _, r := range recsC {
			if r.FallbackText == "thread reply 1" && r.ThreadRootFederationID == "" && r.ReplyToFederationID == rootID {
				okC = true
			}
		}
		if seqA == 0 || seqA != seqB || !okC {
			return fmt.Errorf("seqA=%d seqB=%d okC=%v", seqA, seqB, okC)
		}
		return nil
	})

	// 2. 指向其他房间消息或不存在消息的 thread_root 被持有方拒绝。
	badCrossRoom, _ := json.Marshal(adapterv1.TextMessageContent{Body: "bad cross room", ThreadRoot: otherMsgID})
	if _, err := b.ref.LocalSendRichMessage(mirrorB, user, "thd-bad-cross", adapterv1.EventMessageText, badCrossRoom, "bad cross room", ""); err != nil {
		t.Fatal(err)
	}
	badMissing, _ := json.Marshal(adapterv1.TextMessageContent{Body: "bad missing", ThreadRoot: "01J9Z8MISSING0000000000000@" + a.addr})
	if _, err := b.ref.LocalSendRichMessage(mirrorB, user, "thd-bad-miss", adapterv1.EventMessageText, badMissing, "bad missing", ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "invalid thread roots rejected into B dead letters", func() error {
		var st app.Status
		if code := b.local(http.MethodGet, app.PathStatus, nil, &st); code != http.StatusOK {
			return fmt.Errorf("status %d", code)
		}
		invalidCount := 0
		for _, dl := range st.DeadLetters {
			if dl.Kind == "submit" && dl.Code == "INVALID_REQUEST" {
				invalidCount++
			}
		}
		if invalidCount < 2 {
			return fmt.Errorf("expected 2 INVALID_REQUEST dead letters, got %d (%+v)", invalidCount, st.DeadLetters)
		}
		return nil
	})
}
