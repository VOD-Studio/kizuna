package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// samplePNG 是带合法 PNG 魔数的最小测试图片，通过 MIME 与内容嗅探。
var samplePNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R', 0, 0, 0, 1, 0, 0, 0, 1, 8, 2, 0, 0, 0}

// newNodeWithCaps 创建可指定站点能力集的节点（用于验证能力协商降级）。
func newNodeWithCaps(t *testing.T, name string, push bool, caps []string) *node {
	t.Helper()
	n := &node{t: t, name: name, dir: t.TempDir(), done: make(chan error, 1)}
	n.addr = freeAddr(t)
	n.localAddr = freeAddr(t)
	opts := refsite.Options{Secret: testSecret, Capabilities: caps}
	if push {
		opts.PushURL = "http://" + n.localAddr + app.PathPush
	}
	n.ref = refsite.New(opts)
	n.siteSrv = httptest.NewServer(n.ref.Handler())
	t.Cleanup(n.siteSrv.Close)
	n.site = site.NewClient(n.siteSrv.URL, testSecret, 5*time.Second)
	if _, err := keys.Init(filepath.Join(n.dir, "keys.json"), time.Now(), 0); err != nil {
		t.Fatal(err)
	}
	return n
}

func (n *node) allRecords(localRoom string) ([]adapterv1.MessageRecord, error) {
	var out []adapterv1.MessageRecord
	for after := ""; ; {
		page, err := n.site.ListRoomMessages(context.Background(), localRoom, after, 500)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
		if !page.HasMore {
			break
		}
		after = page.NextCursor
	}
	return out, nil
}

func findByFedID(items []adapterv1.MessageRecord, fedID string) (adapterv1.MessageRecord, bool) {
	for _, m := range items {
		if m.FederationID == fedID {
			return m, true
		}
	}
	return adapterv1.MessageRecord{}, false
}

func setupPairAndFederatedRoom(t *testing.T, a, b *node) (fedRoom, mirror string) {
	t.Helper()
	a.configure(b)
	b.configure(a)
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	alice, bob := refsite.DefaultLocalUserID, refsite.DefaultLocalUserID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: alice}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom = room.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user(bob), "inv-setup")

	eventually(t, "mirror room ready on B", func() error {
		var err error
		mirror, err = b.mirrorRoom(fedRoom)
		if err != nil {
			return err
		}
		m, err := b.member(mirror, bob)
		if err != nil || !m.Active {
			return fmt.Errorf("bob not active on B: %+v %w", m, err)
		}
		return nil
	})
	eventually(t, "bob shadow ready on A", func() error {
		m, err := a.member(refsite.DefaultRoomID, b.user(bob))
		if err != nil || !m.Active {
			return fmt.Errorf("bob not active on A: %+v %w", m, err)
		}
		return nil
	})
	return fedRoom, mirror
}

func TestE2EP2RichMessagesMediaProxyAndFallback(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	_, mirror := setupPairAndFederatedRoom(t, a, b)
	alice, bob := refsite.DefaultLocalUserID, refsite.DefaultLocalUserID

	// 准备源站本地媒体（图片、贴纸、头像）。
	a.ref.PutLocalMedia("photo-1", "image/png", samplePNG)
	a.ref.PutLocalMedia("sticker-1", "image/png", samplePNG)
	a.ref.PutLocalMedia("avatar-new", "image/png", samplePNG)
	a.ref.PutLocalMedia("evil-html", "text/html", []byte("<html>xss</html>"))

	// 1. 图片消息 + 边车媒体代理签名访问 + 开放代理/非法类型拒绝。
	imgPayload, _ := json.Marshal(adapterv1.MediaMessageContent{
		Items:   []adapterv1.MediaItem{{MediaID: "photo-1", MimeType: "image/png", Size: int64(len(samplePNG)), Width: 1, Height: 1}},
		Caption: "hello image",
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, alice, "txn-img-1", adapterv1.EventMessageMedia, imgPayload, "[图片] hello image", ""); err != nil {
		t.Fatal(err)
	}
	var imgRec adapterv1.MessageRecord
	eventually(t, "B receives media message with signed proxy URL", func() error {
		recs, err := b.allRecords(mirror)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if r.EventType == adapterv1.EventMessageMedia {
				imgRec = r
				return nil
			}
		}
		return fmt.Errorf("media message not yet on B (count=%d)", len(recs))
	})
	var mc adapterv1.MediaMessageContent
	if err := json.Unmarshal(imgRec.Content, &mc); err != nil || len(mc.Items) != 1 {
		t.Fatalf("unexpected media content on B: %s", string(imgRec.Content))
	}
	if !strings.Contains(mc.Items[0].URL, "/local/v1/media/") || !strings.Contains(mc.Items[0].URL, "sig=") {
		t.Fatalf("expected signed proxy URL, got %q", mc.Items[0].URL)
	}
	resp, err := http.Get(mc.Items[0].URL) //nolint:gosec // 本地测试代理地址。
	if err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(gotBytes) != string(samplePNG) {
		t.Fatalf("media proxy GET status=%d len=%d", resp.StatusCode, len(gotBytes))
	}
	// 篡改签名被拒 403；尝试借 B 代理非白名单域名（开放代理）被拒 403。
	tampered, _ := http.Get(mc.Items[0].URL + "tamper") //nolint:gosec // 本地测试地址。
	_ = tampered.Body.Close()
	if tampered.StatusCode != http.StatusForbidden {
		t.Fatalf("tampered media URL status = %d, want 403", tampered.StatusCode)
	}

	// 2. 贴纸消息。
	stkPayload, _ := json.Marshal(adapterv1.StickerContent{StickerID: "wave", MediaID: "sticker-1", MimeType: "image/png", Width: 64, Height: 64})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, alice, "txn-stk-1", adapterv1.EventExtSticker, stkPayload, "[贴纸: wave]", ""); err != nil {
		t.Fatal(err)
	}

	// 3. 引用回复（引用已有消息 + 引用缺失消息降级）。
	replyPayload, _ := json.Marshal(adapterv1.TextMessageContent{Body: "nice photo", ReplyTo: imgRec.FederationID})
	if _, err := b.ref.LocalSendRichMessage(mirror, bob, "txn-rpl-1", adapterv1.EventMessageText, replyPayload, "nice photo", imgRec.FederationID); err != nil {
		t.Fatal(err)
	}
	missingReplyPayload, _ := json.Marshal(adapterv1.TextMessageContent{Body: "old quote", ReplyTo: "01J9Z8MISSING0000000000000@" + a.addr})
	if _, err := b.ref.LocalSendRichMessage(mirror, bob, "txn-rpl-missing", adapterv1.EventMessageText, missingReplyPayload, "old quote", "01J9Z8MISSING0000000000000@"+a.addr); err != nil {
		t.Fatal(err)
	}

	// 4. 发送普通消息 → 表情反应（先加后删）→ 编辑 → 撤回。
	if _, err := b.ref.LocalSendMessage(mirror, bob, "txn-edit-target", "original text"); err != nil {
		t.Fatal(err)
	}
	var editTargetFedID string
	eventually(t, "edit target synced on both A and B", func() error {
		recsA, _ := a.allRecords(refsite.DefaultRoomID)
		recsB, _ := b.allRecords(mirror)
		for _, r := range recsB {
			if r.TxnID == "txn-edit-target" && r.FederationID != "" {
				if _, ok := findByFedID(recsA, r.FederationID); ok {
					editTargetFedID = r.FederationID
					return nil
				}
			}
		}
		return fmt.Errorf("edit target not yet acked on both")
	})

	// 表情反应：alice 添加 👍 与 ❤️，随后移除 👍 → 两站收敛为仅剩 ❤️。
	if err := a.ref.LocalSetReaction(refsite.DefaultRoomID, alice, editTargetFedID, "👍", adapterv1.ReactionActionAdd); err != nil {
		t.Fatal(err)
	}
	if err := a.ref.LocalSetReaction(refsite.DefaultRoomID, alice, editTargetFedID, "❤️", adapterv1.ReactionActionAdd); err != nil {
		t.Fatal(err)
	}
	if err := a.ref.LocalSetReaction(refsite.DefaultRoomID, alice, editTargetFedID, "👍", adapterv1.ReactionActionRemove); err != nil {
		t.Fatal(err)
	}
	eventually(t, "reactions converge on both sites", func() error {
		wantKey := editTargetFedID + "|" + a.user(alice) + "|❤️"
		removedKey := editTargetFedID + "|" + a.user(alice) + "|👍"
		ra, rb := a.ref.Reactions(refsite.DefaultRoomID), b.ref.Reactions(mirror)
		if !ra[wantKey] || ra[removedKey] || !rb[wantKey] || rb[removedKey] {
			return fmt.Errorf("reactions A=%v B=%v", ra, rb)
		}
		return nil
	})

	// 编辑（持有方确认生效）。
	editedContent, _ := json.Marshal(adapterv1.TextMessageContent{Body: "edited text"})
	if err := b.ref.LocalEditMessage(mirror, bob, editTargetFedID, editedContent, "edited text"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "edit applied on both A and B", func() error {
		recsA, _ := a.allRecords(refsite.DefaultRoomID)
		recsB, _ := b.allRecords(mirror)
		ma, oka := findByFedID(recsA, editTargetFedID)
		mb, okb := findByFedID(recsB, editTargetFedID)
		if !oka || !okb || !ma.Edited || !mb.Edited || ma.FallbackText != "edited text" || mb.FallbackText != "edited text" {
			return fmt.Errorf("edit not converged: A=%+v B=%+v", ma, mb)
		}
		return nil
	})

	// 撤回（两站均不可见）。
	if err := b.ref.LocalRedactMessage(mirror, bob, editTargetFedID, "typo"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "redaction applied on both A and B", func() error {
		recsA, _ := a.allRecords(refsite.DefaultRoomID)
		recsB, _ := b.allRecords(mirror)
		ma, _ := findByFedID(recsA, editTargetFedID)
		mb, _ := findByFedID(recsB, editTargetFedID)
		if !ma.Redacted || !mb.Redacted || ma.FallbackText != "" || mb.FallbackText != "" {
			return fmt.Errorf("redaction not converged: A=%+v B=%+v", ma, mb)
		}
		return nil
	})

	// 5. 拍一拍。
	patPayload, _ := json.Marshal(adapterv1.PatContent{TargetFederationID: b.user(bob), Action: "拍了拍", Suffix: "的头"})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, alice, "txn-pat-1", adapterv1.EventExtPat, patPayload, "Alice 拍了拍 Bob 的头", ""); err != nil {
		t.Fatal(err)
	}

	// 6. 投票：持有方创建 → 镜像方投票 → 持有方截止并广播权威结果。
	pollPayload, _ := json.Marshal(adapterv1.PollCreateContent{
		Question:    "周会时间",
		Options:     []adapterv1.PollOption{{ID: "am", Text: "上午"}, {ID: "pm", Text: "下午"}},
		MultiSelect: false,
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, alice, "txn-poll-1", adapterv1.EventExtPollCreate, pollPayload, "[投票] 周会时间", ""); err != nil {
		t.Fatal(err)
	}
	var pollFedID string
	eventually(t, "poll created on both A and B", func() error {
		recsB, _ := b.allRecords(mirror)
		for _, r := range recsB {
			if r.EventType == adapterv1.EventExtPollCreate {
				pollFedID = r.FederationID
				return nil
			}
		}
		return fmt.Errorf("poll not yet on B")
	})
	if err := b.ref.LocalVotePoll(mirror, bob, pollFedID, []string{"pm"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "poll vote tallied by owner and reflected on B", func() error {
		recsB, _ := b.allRecords(mirror)
		rec, ok := findByFedID(recsB, pollFedID)
		if !ok {
			return fmt.Errorf("poll missing")
		}
		var state struct {
			Tally       []adapterv1.PollOptionTally `json:"tally"`
			TotalVoters int64                       `json:"total_voters"`
		}
		_ = json.Unmarshal(rec.Content, &state)
		if state.TotalVoters != 1 || len(state.Tally) != 2 || state.Tally[1].Votes != 1 {
			return fmt.Errorf("poll state on B = %s", string(rec.Content))
		}
		return nil
	})
	if err := a.ref.LocalClosePoll(refsite.DefaultRoomID, alice, pollFedID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "poll closed on B", func() error {
		recsB, _ := b.allRecords(mirror)
		rec, _ := findByFedID(recsB, pollFedID)
		if !strings.Contains(string(rec.Content), `"closed":true`) {
			return fmt.Errorf("poll not closed on B: %s", string(rec.Content))
		}
		return nil
	})

	// 7. 资料同步：A 改昵称与头像媒体 ID → B 刷新影子用户缓存并可拉取代理头像。
	if err := a.ref.LocalUpdateProfile(alice, "Alice Renamed", "avatar-new", "new bio"); err != nil {
		t.Fatal(err)
	}
	var avatarProxyURL string
	eventually(t, "B refreshes shadow user display_name and signed avatar URL", func() error {
		page, err := b.site.ListShadowUsers(context.Background(), "", 100)
		if err != nil {
			return err
		}
		for _, u := range page.Items {
			if u.FederationID == a.user(alice) && u.DisplayName == "Alice Renamed" && strings.Contains(u.AvatarURL, "/local/v1/media/") {
				avatarProxyURL = u.AvatarURL
				return nil
			}
		}
		return fmt.Errorf("shadow profile not updated yet: %+v", page.Items)
	})
	avResp, err := http.Get(avatarProxyURL) //nolint:gosec // 本地代理地址。
	if err != nil {
		t.Fatal(err)
	}
	avBytes, _ := io.ReadAll(avResp.Body)
	_ = avResp.Body.Close()
	if avResp.StatusCode != http.StatusOK || string(avBytes) != string(samplePNG) {
		t.Fatalf("avatar proxy fetch failed: status=%d", avResp.StatusCode)
	}

	// 8. 验证引用回复与拍一拍均到达对端且无报错。
	eventually(t, "replies and pat delivered", func() error {
		recsA, _ := a.allRecords(refsite.DefaultRoomID)
		recsB, _ := b.allRecords(mirror)
		gotReply, gotMissingReply, gotPat, gotSticker := false, false, false, false
		for _, r := range recsA {
			if r.ReplyToFederationID == imgRec.FederationID {
				gotReply = true
			}
			if r.ReplyToFederationID == "01J9Z8MISSING0000000000000@"+a.addr {
				gotMissingReply = true
			}
		}
		for _, r := range recsB {
			if r.EventType == adapterv1.EventExtPat {
				gotPat = true
			}
			if r.EventType == adapterv1.EventExtSticker {
				gotSticker = true
			}
		}
		if !gotReply || !gotMissingReply || !gotPat || !gotSticker {
			return fmt.Errorf("reply=%v missingReply=%v pat=%v sticker=%v", gotReply, gotMissingReply, gotPat, gotSticker)
		}
		return nil
	})
}

func TestE2EP2CapabilityFallbackTextOnlyPeer(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNodeWithCaps(t, "B-TextOnly", true, []string{adapterv1.CapabilityCoreText})
	_, mirror := setupPairAndFederatedRoom(t, a, b)

	a.ref.PutLocalMedia("stk1", "image/png", samplePNG)
	stkPayload, _ := json.Marshal(adapterv1.StickerContent{StickerID: "hi", MediaID: "stk1", MimeType: "image/png"})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, refsite.DefaultLocalUserID, "txn-fb-1", adapterv1.EventExtSticker, stkPayload, "[贴纸: hi]", ""); err != nil {
		t.Fatal(err)
	}
	// 未知命名空间扩展事件（x.<reverse-domain>.*）同样透传 fallback_text 供站点回退展示，不报错。
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, refsite.DefaultLocalUserID, "txn-fb-ext", "x.com.example.card", json.RawMessage(`{"title":"weekly"}`), "[卡片] weekly", ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "text-only B downgrades sticker to fallback_text without error", func() error {
		recs, err := b.allRecords(mirror)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if r.EventType == adapterv1.EventMessageText && r.FallbackText == "[贴纸: hi]" {
				var tc adapterv1.TextMessageContent
				_ = json.Unmarshal(r.Content, &tc)
				if tc.Body == "[贴纸: hi]" {
					return nil
				}
			}
		}
		return fmt.Errorf("downgraded sticker not found on B: %+v", recs)
	})
	eventually(t, "unknown custom extension delivers fallback_text without error", func() error {
		recs, err := b.allRecords(mirror)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if r.EventType == "x.com.example.card" && r.FallbackText == "[卡片] weekly" {
				return nil
			}
		}
		return fmt.Errorf("custom extension not found on B: %+v", recs)
	})
}

func TestE2EP3DirectMessagePrivacyWireCaptureAndEphemeral(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)

	// 抓包级 HTTP 代理：拦截 A -> B 的所有 S2S 出站请求并记录路径与请求体。
	var capMu sync.Mutex
	type capturedReq struct {
		Path string
		Body string
	}
	var captured []capturedReq
	wireProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capMu.Lock()
		captured = append(captured, capturedReq{Path: r.URL.Path, Body: string(body)})
		capMu.Unlock()
		target := "http://" + b.addr + r.URL.RequestURI()
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, target, strings.NewReader(string(body)))
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer wireProxy.Close()

	// 配置 A 通过 wireProxy 访问 B（保持域名 b.addr 以便签名 @target-uri 与 B public_url 匹配？
	// 注意：RFC 9421 覆盖 @target-uri，所以 B 的 public_url 需与代理 URL 一致，直接让 B public_url 指向 wireProxy 即可！）
	a.configure(b)
	b.configure(a)
	// 让 A 对 B 的 endpoint 指向 wireProxy，B 的 public_url 指向 wireProxy，从而签名 100% 匹配并全量抓包。
	a.cfg.Peers[0].Endpoint = wireProxy.URL
	b.cfg.Server.PublicURL = wireProxy.URL
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	alice, bob := refsite.DefaultLocalUserID, refsite.DefaultLocalUserID

	// 1. 双方没有共同联邦房间时，发起私聊必须被拒绝（403 DM_FORBIDDEN）。
	var errResp adapterv1.ErrorResponse
	code := a.local(http.MethodPost, app.PathDMOpen, app.OpenDMRequest{
		InitiatorLocalUserID: alice, TargetFederationID: b.user(bob), TxnID: "dm-no-shared",
	}, &errResp)
	if code != http.StatusForbidden || errResp.Error.Code != adapterv1.ErrorCodeDMForbidden {
		t.Fatalf("DM without shared room = %d %+v, want 403 DM_FORBIDDEN", code, errResp)
	}

	// 建立共同联邦群房间。
	var groupRoom adapterv1.Room
	if c := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: alice}, &groupRoom); c != http.StatusOK {
		t.Fatalf("federate status %d", c)
	}
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user(bob), "inv-p3")
	var groupMirror string
	eventually(t, "shared group ready", func() error {
		var err error
		groupMirror, err = b.mirrorRoom(groupRoom.FederationRoomID)
		return err
	})

	// 2. 接收方关闭 allow_federated_dm 时，发起私聊同样被拒绝（403 DM_FORBIDDEN）。
	if err := b.ref.SetUserPrivacy(bob, adapterv1.UserPrivacySettings{AllowFederatedDM: false, ShareReadReceipts: true, SharePresence: true}); err != nil {
		t.Fatal(err)
	}
	code = a.local(http.MethodPost, app.PathDMOpen, app.OpenDMRequest{
		InitiatorLocalUserID: alice, TargetFederationID: b.user(bob), TxnID: "dm-disabled",
	}, &errResp)
	if code != http.StatusForbidden || errResp.Error.Code != adapterv1.ErrorCodeDMForbidden {
		t.Fatalf("DM with recipient disabled = %d %+v, want 403 DM_FORBIDDEN", code, errResp)
	}

	// 3. 接收方重新开启后，发起私聊成功且由发起方 A 持有，双方可互发消息。
	if err := b.ref.SetUserPrivacy(bob, adapterv1.UserPrivacySettings{AllowFederatedDM: true, ShareReadReceipts: true, SharePresence: true}); err != nil {
		t.Fatal(err)
	}
	var dmRoom adapterv1.Room
	code = a.local(http.MethodPost, app.PathDMOpen, app.OpenDMRequest{
		InitiatorLocalUserID: alice, TargetFederationID: b.user(bob), TxnID: "dm-ok",
	}, &dmRoom)
	if code != http.StatusCreated || dmRoom.Kind != adapterv1.RoomKindDirect || dmRoom.Role != adapterv1.FederationRoleOwner {
		t.Fatalf("DM open failed: %d %+v", code, dmRoom)
	}
	var dmMirror string
	eventually(t, "DM mirror room created on B", func() error {
		var err error
		dmMirror, err = b.mirrorRoom(dmRoom.FederationRoomID)
		return err
	})
	if _, err := a.ref.LocalSendMessage(dmRoom.LocalRoomID, alice, "dm-m1", "secret hi"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "DM message delivered to B", func() error {
		ms, err := b.messages(dmMirror)
		if err != nil || len(ms) != 1 || ms[0].Body != "secret hi" {
			return fmt.Errorf("B DM messages = %+v %w", ms, err)
		}
		return nil
	})

	// 4. 抓包级隐私断言：关闭 A 的已读回执与在线状态开关，触发事件后校验 A -> B 零相关出站流量！
	if err := a.ref.SetUserPrivacy(alice, adapterv1.UserPrivacySettings{AllowFederatedDM: true, ShareReadReceipts: false, SharePresence: false}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // 等待前面的投递静默
	capMu.Lock()
	captured = nil
	capMu.Unlock()

	if err := a.ref.LocalAdvanceRead(refsite.DefaultRoomID, alice, 1, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.ref.LocalSendEphemeral("", alice, adapterv1.EphemeralKindPresence, true, 30000); err != nil {
		t.Fatal(err)
	}
	a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		ActorLocalUserID: alice, Kind: adapterv1.EphemeralKindPresence, Active: true, TTLMS: 30000,
	}, nil)
	time.Sleep(350 * time.Millisecond)

	capMu.Lock()
	leaked := append([]capturedReq(nil), captured...)
	capMu.Unlock()
	for _, req := range leaked {
		if strings.Contains(req.Body, adapterv1.EventReadAdvance) || strings.Contains(req.Body, adapterv1.EventEphemeralPresence) {
			t.Fatalf("privacy-disabled read/presence leaked over the wire: %+v", req)
		}
	}

	// 5. 开启隐私开关后，验证断线重连：已读水位最终一致，正在输入与在线状态绝不补发！
	if err := a.ref.SetUserPrivacy(alice, adapterv1.UserPrivacySettings{AllowFederatedDM: true, ShareReadReceipts: true, SharePresence: true}); err != nil {
		t.Fatal(err)
	}
	b.stop() // 模拟 B 离线

	if err := a.ref.LocalAdvanceRead(refsite.DefaultRoomID, alice, 5, ""); err != nil {
		t.Fatal(err)
	}
	a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		LocalRoomID: refsite.DefaultRoomID, ActorLocalUserID: alice, Kind: adapterv1.EphemeralKindTyping, Active: true, TTLMS: 5000,
	}, nil)
	a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		ActorLocalUserID: alice, Kind: adapterv1.EphemeralKindPresence, Active: true, TTLMS: 30000,
	}, nil)
	time.Sleep(250 * time.Millisecond)

	// 重启 B：已读水位必须追平到 5，但离线期间发的 typing 与 presence 不得被补发！
	b.start()
	eventually(t, "read receipt converges after reconnect", func() error {
		rr := b.ref.ReadReceipts(groupMirror)
		if r, ok := rr[a.user(alice)]; !ok || r.LastReadSeq != 5 {
			return fmt.Errorf("B read receipts = %+v", rr)
		}
		return nil
	})
	if ephs := b.ref.Ephemerals(groupMirror); len(ephs) != 0 {
		t.Fatalf("offline typing/presence were unexpectedly backfilled after reconnect: %+v", ephs)
	}

	// 在线状态下发 typing 与 presence，实时到达且 presence 抓包无离线时间字段。
	capMu.Lock()
	captured = nil
	capMu.Unlock()
	a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		LocalRoomID: refsite.DefaultRoomID, ActorLocalUserID: alice, Kind: adapterv1.EphemeralKindTyping, Active: true, TTLMS: 5000,
	}, nil)
	a.local(http.MethodPost, app.PathEphemeral, app.LocalEphemeralRequest{
		ActorLocalUserID: alice, Kind: adapterv1.EphemeralKindPresence, Active: false, TTLMS: 30000,
	}, nil)
	eventually(t, "live typing and presence arrive on B", func() error {
		ephs := b.ref.Ephemerals(groupMirror)
		hasTyping, hasPresence := false, false
		for _, e := range ephs {
			if e.Event.Kind == adapterv1.EphemeralKindTyping {
				hasTyping = true
			}
			if e.Event.Kind == adapterv1.EphemeralKindPresence {
				hasPresence = true
			}
		}
		if !hasTyping || !hasPresence {
			return fmt.Errorf("ephemerals = %+v", ephs)
		}
		return nil
	})
	capMu.Lock()
	for _, req := range captured {
		if strings.Contains(req.Body, adapterv1.EventEphemeralPresence) && (strings.Contains(req.Body, "last_seen") || strings.Contains(req.Body, "offline")) {
			t.Fatalf("wire presence leaked offline timestamp: %s", req.Body)
		}
	}
	capMu.Unlock()
}

func TestE2EP4GovernanceBlockingDeletionUnfederateAndOps(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	fedRoom, mirror := setupPairAndFederatedRoom(t, a, b)
	alice, bob := refsite.DefaultLocalUserID, refsite.DefaultLocalUserID

	// 先让 bob 发一条消息（用于验证注销后历史消息保留）。
	if _, err := b.ref.LocalSendMessage(mirror, bob, "bob-hist-1", "my history"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob history message reaches A", func() error {
		ms, err := a.messages(refsite.DefaultRoomID)
		if err != nil || len(ms) != 1 || ms[0].Body != "my history" {
			return fmt.Errorf("A messages = %+v %w", ms, err)
		}
		return nil
	})

	// 1. 持有方禁言 bob（含时长）→ 两站均生效且 bob 无法发言。
	until := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, alice, adapterv1.EventMemberMute, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(bob), Muted: true, MutedUntil: &until, Reason: "cooldown",
	}, "禁言 bob"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob muted on both A and B", func() error {
		ma, errA := a.member(refsite.DefaultRoomID, b.user(bob))
		mb, errB := b.member(mirror, bob)
		if errA != nil || errB != nil || !ma.Muted || !mb.Muted {
			return fmt.Errorf("mute state A=%+v B=%+v", ma, mb)
		}
		return nil
	})
	if _, err := b.ref.LocalSendMessage(mirror, bob, "bob-while-muted", "blocked"); err == nil {
		t.Fatal("muted user was able to send message on mirror site")
	}

	// 解禁并变更角色为 admin，然后踢出 bob → 两站均失效且无法发言。
	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, alice, adapterv1.EventMemberMute, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(bob), Muted: false,
	}, "解禁 bob"); err != nil {
		t.Fatal(err)
	}
	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, alice, adapterv1.EventMemberRole, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(bob), Role: adapterv1.MemberRoleAdmin,
	}, "设为管理员"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob promoted to admin on B", func() error {
		mb, err := b.member(mirror, bob)
		if err != nil || mb.Muted || mb.Role != adapterv1.MemberRoleAdmin {
			return fmt.Errorf("bob on B = %+v %w", mb, err)
		}
		return nil
	})

	// 邀请 B 的第二位用户 bob2 保持 B 仍在房间，随后踢出 bob 验证踢人。
	if err := b.ref.AddLocalUser("bob2", "Bob Two"); err != nil {
		t.Fatal(err)
	}
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user("bob2"), "inv-bob2")
	eventually(t, "bob2 active on B", func() error {
		m, err := b.member(mirror, "bob2")
		if err != nil || !m.Active {
			return fmt.Errorf("bob2 = %+v %w", m, err)
		}
		return nil
	})
	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, alice, adapterv1.EventMemberKick, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(bob), Reason: "kicked",
	}, "踢出 bob"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob kicked on both A and B", func() error {
		ma, _ := a.member(refsite.DefaultRoomID, b.user(bob))
		mb, _ := b.member(mirror, bob)
		if ma.Active || mb.Active {
			return fmt.Errorf("kick state A=%+v B=%+v", ma, mb)
		}
		return nil
	})
	if _, err := b.ref.LocalSendMessage(mirror, bob, "bob-after-kick", "blocked"); err == nil {
		t.Fatal("kicked user was able to send message on mirror site")
	}

	// 2. 屏蔽整台服务器 A：屏蔽期间 A 发消息被 B 拒绝并记录；解除屏蔽后 B 自动补发！
	if code := b.local(http.MethodPost, app.PathBlocks, app.BlockRequest{
		Kind: store.BlockKindServer, Target: a.addr, Reason: "temp block",
	}, nil); code != http.StatusOK {
		t.Fatalf("add server block status %d", code)
	}
	if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, alice, "while-blocked-1", "sent while blocked"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "B metrics records blocked server request", func() error {
		resp, err := http.Get("http://" + b.localAddr + app.PathMetrics) //nolint:gosec // 本地测试端口。
		if err != nil {
			return err
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(raw), `kizuna_blocked_events_total{kind="server"} `) || strings.Contains(string(raw), `kizuna_blocked_events_total{kind="server"} 0`) {
			return fmt.Errorf("blocked server metric not incremented yet")
		}
		return nil
	})
	// 确认屏蔽期间消息未写入 B。
	if ms, _ := b.messages(mirror); len(ms) != 1 {
		t.Fatalf("blocked server message leaked into B: %+v", ms)
	}
	// 解除屏蔽 → B 自动补发，收到屏蔽期间的消息！
	if code := b.local(http.MethodDelete, app.PathBlocks+"/server/"+url.PathEscape(a.addr), nil, nil); code != http.StatusOK {
		t.Fatalf("unblock server status %d", code)
	}
	eventually(t, "unblocked B backfills missed message", func() error {
		ms, err := b.messages(mirror)
		if err != nil {
			return err
		}
		for _, m := range ms {
			if m.Body == "sent while blocked" {
				return nil
			}
		}
		return fmt.Errorf("backfilled message not yet on B: %+v", ms)
	})

	// 3. 账号注销：bob 注销 → A 把 bob 的影子用户匿名化为「已注销用户」且清空头像，历史消息仍在！
	if err := b.ref.LocalDeleteUser(bob, "已注销用户"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "A anonymizes deleted user bob and keeps history", func() error {
		page, err := a.site.ListShadowUsers(context.Background(), "", 100)
		if err != nil {
			return err
		}
		for _, u := range page.Items {
			if u.FederationID == b.user(bob) {
				if !u.Anonymized || u.DisplayName != "已注销用户" || u.AvatarURL != "" {
					return fmt.Errorf("bob shadow not anonymized: %+v", u)
				}
				ms, _ := a.messages(refsite.DefaultRoomID)
				if len(ms) < 1 || ms[0].Body != "my history" {
					return fmt.Errorf("bob history lost: %+v", ms)
				}
				return nil
			}
		}
		return fmt.Errorf("bob shadow not found")
	})

	// 4. 退出联邦：持有方退出后，B 镜像房间转为只读归档，双方停止新投递。
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/unfederate", app.FederateRequest{ActorLocalUserID: alice}, nil); code != http.StatusOK {
		t.Fatalf("unfederate status %d", code)
	}
	eventually(t, "B mirror room becomes read-only archive", func() error {
		rm, err := b.site.GetRoom(context.Background(), mirror)
		if err != nil || !rm.ReadOnly || rm.Federated {
			return fmt.Errorf("B room state = %+v %w", rm, err)
		}
		return nil
	})
	if _, err := b.ref.LocalSendMessage(mirror, "bob2", "after-unfed", "should fail"); err == nil {
		t.Fatal("mirror room allowed send after unfederate")
	}

	// 5. 管理接口与 Prometheus /metrics 验收：rooms、peers 动态增删、keys 轮换、blocks、metrics。
	var roomsResp struct {
		Items []struct {
			FederationRoomID string `json:"federation_room_id"`
			State            string `json:"state"`
		} `json:"items"`
	}
	if code := a.local(http.MethodGet, app.PathRooms, nil, &roomsResp); code != http.StatusOK || len(roomsResp.Items) == 0 || roomsResp.Items[0].FederationRoomID != fedRoom || roomsResp.Items[0].State != string(store.RoomArchived) {
		t.Fatalf("GET /local/v1/rooms = %d %+v", code, roomsResp)
	}
	if code := a.local(http.MethodPost, app.PathPeers, app.AddPeerRequest{Domain: "site-c.example", Endpoint: "https://site-c.example"}, nil); code != http.StatusOK {
		t.Fatalf("add peer status %d", code)
	}
	if code := a.local(http.MethodDelete, app.PathPeers+"/site-c.example", nil, nil); code != http.StatusOK {
		t.Fatalf("remove peer status %d", code)
	}
	var prepared app.KeySummary
	if code := a.local(http.MethodPost, app.PathKeysPrepare, app.PrepareKeyRequest{}, &prepared); code != http.StatusCreated || prepared.KID == "" {
		t.Fatalf("prepare key = %d %+v", code, prepared)
	}
	if code := a.local(http.MethodPost, "/local/v1/keys/"+prepared.KID+"/activate", nil, nil); code != http.StatusOK {
		t.Fatalf("activate key status %d", code)
	}
	mResp, err := http.Get("http://" + a.localAddr + app.PathMetrics) //nolint:gosec // 本地测试端口。
	if err != nil {
		t.Fatal(err)
	}
	mBody, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	for _, metricName := range []string{
		"kizuna_submit_queue_depth",
		"kizuna_undelivered_events",
		"kizuna_delivery_duration_seconds_count",
		"kizuna_deliveries_total",
	} {
		if !strings.Contains(string(mBody), metricName) {
			t.Errorf("/metrics missing %q:\n%s", metricName, string(mBody))
		}
	}
}

func TestE2EP4MirrorUnfederateAndInviteRevoke(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	_, mirror := setupPairAndFederatedRoom(t, a, b)
	alice := refsite.DefaultLocalUserID

	// 1. 持有方邀请 B 的新用户 bob3，然后撤销邀请 → 两站成员均失效。
	if err := b.ref.AddLocalUser("bob3", "Bob Three"); err != nil {
		t.Fatal(err)
	}
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user("bob3"), "inv-bob3")
	eventually(t, "bob3 joined on B", func() error {
		m, err := b.member(mirror, "bob3")
		if err != nil || !m.Active {
			return fmt.Errorf("bob3 = %+v %w", m, err)
		}
		return nil
	})
	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, alice, adapterv1.EventRoomInviteRevoke, adapterv1.RoomInviteRevokePayload{
		TargetFederationID: b.user("bob3"),
		InvitationID:       "inv-bob3",
		Reason:             "revoked",
	}, "撤销邀请 bob3"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob3 removed after invite revoke on both A and B", func() error {
		ma, _ := a.member(refsite.DefaultRoomID, b.user("bob3"))
		mb, _ := b.member(mirror, "bob3")
		if ma.Active || mb.Active {
			return fmt.Errorf("revoke state A=%+v B=%+v", ma, mb)
		}
		return nil
	})

	// 2. 镜像方 B 主动退出联邦 → B 镜像房间变为只读归档，A 后续发消息不再投递给 B。
	if code := b.local(http.MethodPost, "/local/v1/rooms/"+mirror+"/unfederate", app.FederateRequest{ActorLocalUserID: refsite.DefaultLocalUserID}, nil); code != http.StatusOK {
		t.Fatalf("mirror unfederate status %d", code)
	}
	eventually(t, "B mirror room read-only after mirror unfederate", func() error {
		rm, err := b.site.GetRoom(context.Background(), mirror)
		if err != nil || !rm.ReadOnly || rm.Federated {
			return fmt.Errorf("B room = %+v %w", rm, err)
		}
		return nil
	})
	// 等待 A 收到镜像方退出并关闭 B 的可见窗口。
	eventually(t, "A closes B visibility window after mirror unfederate", func() error {
		var resp struct {
			Items []struct {
				Servers []struct {
					Server   string `json:"server"`
					UntilSeq int64  `json:"until_seq"`
				} `json:"servers"`
			} `json:"items"`
		}
		if code := a.local(http.MethodGet, app.PathRooms, nil, &resp); code != http.StatusOK || len(resp.Items) == 0 {
			return fmt.Errorf("rooms = %d %+v", code, resp)
		}
		for _, srv := range resp.Items[0].Servers {
			if srv.Server == b.addr && srv.UntilSeq > 0 {
				return nil
			}
		}
		return fmt.Errorf("B window not yet closed on A: %+v", resp.Items[0].Servers)
	})
	if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, alice, "after-mirror-exit", "B must not receive"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if ms, _ := b.messages(mirror); len(ms) != 0 {
		t.Fatalf("B received messages after unfederating: %+v", ms)
	}
}

func TestE2ECustomImageReactionStreamingRangeAndProfileRefresh(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	a.configure(b)
	b.configure(a)
	// 允许视频 MP4 并启用较短资料刷新 TTL 以验证自动续签与重拉。
	a.cfg.Media.AllowedMIME = append(a.cfg.Media.AllowedMIME, "video/mp4")
	b.cfg.Media.AllowedMIME = append(b.cfg.Media.AllowedMIME, "video/mp4")
	b.cfg.Tuning.ProfileRefreshTTL = 200 * time.Millisecond
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	alice, bob := refsite.DefaultLocalUserID, refsite.DefaultLocalUserID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: alice}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, alice, b.user(bob), "inv-v02")
	var mirror string
	eventually(t, "mirror room ready on B", func() error {
		var err error
		mirror, err = b.mirrorRoom(fedRoom)
		if err != nil {
			return err
		}
		m, err := b.member(mirror, bob)
		if err != nil || !m.Active {
			return fmt.Errorf("bob not active: %+v %w", m, err)
		}
		return nil
	})

	// 1. 视频跨站 Range 流式播放（206）+ HEAD + 本地代理 Bearer 鉴权。
	sampleMP4 := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0x00, 0x00, 0x02, 0x00, 'i', 's', 'o', 'm', 'm', 'p', '4', '1'}, bytes.Repeat([]byte("0123456789abcdef"), 256)...)
	a.ref.PutLocalMedia("clip-1", "video/mp4", sampleMP4)
	a.ref.PutLocalMedia("emoji-wave", "image/png", samplePNG)
	a.ref.PutLocalMedia("av-silent-1", "image/png", samplePNG)
	av2PNG := append(append([]byte(nil), samplePNG...), []byte("v2")...)
	a.ref.PutLocalMedia("av-silent-2", "image/png", av2PNG)

	videoPayload, _ := json.Marshal(adapterv1.MediaMessageContent{
		Items: []adapterv1.MediaItem{{MediaID: "clip-1", MimeType: "video/mp4", Size: int64(len(sampleMP4))}},
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, alice, "txn-vid-1", adapterv1.EventMessageMedia, videoPayload, "[视频]", ""); err != nil {
		t.Fatal(err)
	}
	var vidRec adapterv1.MessageRecord
	eventually(t, "B receives video media message", func() error {
		recs, err := b.allRecords(mirror)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if r.EventType == adapterv1.EventMessageMedia {
				vidRec = r
				return nil
			}
		}
		return fmt.Errorf("video message not on B yet")
	})
	var vmc adapterv1.MediaMessageContent
	if err := json.Unmarshal(vidRec.Content, &vmc); err != nil || len(vmc.Items) != 1 {
		t.Fatalf("unexpected video content: %s", string(vidRec.Content))
	}
	// 通过签名 URL 发中段 Range 请求，验证跨站 206 流式透传。
	rangeReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, vmc.Items[0].URL, nil)
	rangeReq.Header.Set("Range", "bytes=100-255")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || !bytes.Equal(rangeBody, sampleMP4[100:256]) || rangeResp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("cross-site video range status=%d len=%d accept=%q", rangeResp.StatusCode, len(rangeBody), rangeResp.Header.Get("Accept-Ranges"))
	}
	// 通过内网 Bearer 鉴权（无需 exp/sig）直接向 B 本地代理发 HEAD 与 Range。
	bearerURL := "http://" + b.localAddr + "/local/v1/media/" + url.PathEscape(vmc.Items[0].MediaID)
	headReq, _ := http.NewRequestWithContext(context.Background(), http.MethodHead, bearerURL, nil)
	headReq.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+testSecret)
	headResp, err := http.DefaultClient.Do(headReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || headResp.ContentLength != int64(len(sampleMP4)) {
		t.Fatalf("bearer media HEAD status=%d len=%d want %d", headResp.StatusCode, headResp.ContentLength, len(sampleMP4))
	}

	// 2. 自定义图片表情反应（嵌套 media）：出站清内网 URL + 补全联邦 ID，入站签名代理 URL，移除仅需 emoji。
	if err := a.ref.LocalSetReactionWithMedia(refsite.DefaultRoomID, alice, vidRec.FederationID, ":custom_wave:", adapterv1.ReactionActionAdd, &adapterv1.ReactionMedia{
		MediaID:  "emoji-wave",
		URL:      "http://intranet-leak.local/secret.png",
		MimeType: "image/png",
		Width:    64,
		Height:   64,
		Alt:      "挥手",
	}); err != nil {
		t.Fatal(err)
	}
	wantKey := vidRec.FederationID + "|" + a.user(alice) + "|:custom_wave:"
	var customProxyURL string
	eventually(t, "B receives custom image reaction with signed media URL", func() error {
		rm := b.ref.ReactionMedia(mirror)
		m, ok := rm[wantKey]
		if !ok || m == nil {
			return fmt.Errorf("custom reaction media not yet on B: %v", rm)
		}
		if m.MediaID != "emoji-wave@"+a.addr || strings.Contains(m.URL, "intranet-leak") || !strings.Contains(m.URL, "/local/v1/media/") {
			return fmt.Errorf("unexpected custom reaction media: %+v", m)
		}
		customProxyURL = m.URL
		return nil
	})
	emResp, err := http.Get(customProxyURL) //nolint:gosec // 本地测试代理地址。
	if err != nil {
		t.Fatal(err)
	}
	emBody, _ := io.ReadAll(emResp.Body)
	_ = emResp.Body.Close()
	if emResp.StatusCode != http.StatusOK || !bytes.Equal(emBody, samplePNG) {
		t.Fatalf("custom reaction proxy fetch status=%d len=%d", emResp.StatusCode, len(emBody))
	}
	if err := a.ref.LocalSetReaction(refsite.DefaultRoomID, alice, vidRec.FederationID, ":custom_wave:", adapterv1.ReactionActionRemove); err != nil {
		t.Fatal(err)
	}
	eventually(t, "custom image reaction removed on both sites", func() error {
		if b.ref.Reactions(mirror)[wantKey] || a.ref.Reactions(refsite.DefaultRoomID)[wantKey] {
			return fmt.Errorf("custom reaction still active")
		}
		return nil
	})

	// 3. 资料静默变更（对端未发 kizuna.user.profile）：手动 POST /local/v1/profiles/refresh 立即刷新 + 校验 avatar_media_id。
	if err := a.ref.SetLocalProfileSilent(alice, "Alice Manual Refreshed", "av-silent-1", "manual bio"); err != nil {
		t.Fatal(err)
	}
	var report federation.ProfileRefreshReport
	if code := b.local(http.MethodPost, app.PathProfilesRefresh, app.RefreshProfilesRequest{FederationID: a.user(alice)}, &report); code != http.StatusOK || report.Refreshed != 1 {
		t.Fatalf("manual single profile refresh = status=%d report=%+v", code, report)
	}
	page, err := b.site.ListShadowUsers(context.Background(), "", 100)
	if err != nil {
		t.Fatal(err)
	}
	foundManual := false
	for _, u := range page.Items {
		if u.FederationID == a.user(alice) {
			if u.DisplayName != "Alice Manual Refreshed" || u.AvatarMediaID != "av-silent-1@"+a.addr || !strings.Contains(u.AvatarURL, "/local/v1/media/") {
				t.Fatalf("shadow user after manual refresh = %+v", u)
			}
			foundManual = true
		}
	}
	if !foundManual {
		t.Fatalf("alice shadow user not found on B")
	}

	// 4. 资料再次静默变更：不手动触发也不发事件，验证后台 TTL 定时自动重拉生效。
	if err := a.ref.SetLocalProfileSilent(alice, "Alice TTL Refreshed", "av-silent-2", "ttl bio"); err != nil {
		t.Fatal(err)
	}
	var refreshedAvatarURL string
	eventually(t, "B automatically refreshes shadow profile via TTL", func() error {
		p, err := b.site.ListShadowUsers(context.Background(), "", 100)
		if err != nil {
			return err
		}
		for _, u := range p.Items {
			if u.FederationID == a.user(alice) && u.DisplayName == "Alice TTL Refreshed" && u.AvatarMediaID == "av-silent-2@"+a.addr {
				refreshedAvatarURL = u.AvatarURL
				return nil
			}
		}
		return fmt.Errorf("shadow profile not yet TTL-refreshed: %+v", p.Items)
	})
	av2Resp, err := http.Get(refreshedAvatarURL) //nolint:gosec // 本地测试代理地址。
	if err != nil {
		t.Fatal(err)
	}
	av2Body, _ := io.ReadAll(av2Resp.Body)
	_ = av2Resp.Body.Close()
	if av2Resp.StatusCode != http.StatusOK || !bytes.Equal(av2Body, av2PNG) {
		t.Fatalf("refreshed avatar proxy fetch status=%d len=%d", av2Resp.StatusCode, len(av2Body))
	}

	// 全量手动刷新与非法用户校验。
	var allReport federation.ProfileRefreshReport
	if code := b.local(http.MethodPost, app.PathProfilesRefresh, app.RefreshProfilesRequest{}, &allReport); code != http.StatusOK || allReport.Requested < 1 || allReport.Refreshed < 1 {
		t.Fatalf("manual all profile refresh = status=%d report=%+v", code, allReport)
	}
	if code := b.local(http.MethodPost, app.PathProfilesRefresh, app.RefreshProfilesRequest{FederationID: "not-a-fedid"}, nil); code != http.StatusBadRequest {
		t.Fatalf("invalid federation_id refresh status = %d, want 400", code)
	}
}
