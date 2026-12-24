package app_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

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
