package app_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
)

func fetchWellKnown(t *testing.T, addr string) protocol.WellKnown {
	t.Helper()
	resp, err := http.Get("http://" + addr + protocol.WellKnownPath)
	if err != nil {
		t.Fatalf("GET well-known from %s: %v", addr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("well-known status = %d, want 200", resp.StatusCode)
	}
	var wk protocol.WellKnown
	if err := json.NewDecoder(resp.Body).Decode(&wk); err != nil {
		t.Fatalf("decode well-known: %v", err)
	}
	return wk
}

func fetchMetricsText(t *testing.T, localAddr string) string {
	t.Helper()
	resp, err := http.Get("http://" + localAddr + app.PathMetrics)
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw)
}

func e2eSHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestE2EWellKnownLimitsAndOwnerContentLimits 验证 #25：
// 1. 持有方配置内容上限后在 /.well-known/kizuna 正确声明；
// 2. 镜像方超限正文与超限群资料被持有方以 CONTENT_TOO_LARGE 拒绝，正文拒绝经适配接口回传发送方站点；
// 3. 未配置上限的持有方行为与现状一致。
func TestE2EWellKnownLimitsAndOwnerContentLimits(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	a.configure(b)
	b.configure(a)
	a.cfg.Limits = config.Limits{
		MaxRoomNameBytes:    16,
		MaxRoomTopicBytes:   24,
		MaxMessageBodyBytes: 20,
	}
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	// 1. 验证 well-known.limits 正确声明（A 有内容上限，B 保持默认 0 不设限）。
	wkA := fetchWellKnown(t, a.addr)
	if wkA.Limits == nil || wkA.Limits.MaxRoomNameBytes != 16 || wkA.Limits.MaxRoomTopicBytes != 24 || wkA.Limits.MaxMessageBodyBytes != 20 {
		t.Fatalf("A well-known limits mismatch: %+v", wkA.Limits)
	}
	wkB := fetchWellKnown(t, b.addr)
	if wkB.Limits == nil || wkB.Limits.MaxMessageBodyBytes != 0 || wkB.Limits.MaxRoomNameBytes != 0 {
		t.Fatalf("B default well-known content limits should be 0, got %+v", wkB.Limits)
	}

	ctx := context.Background()
	user := refsite.DefaultLocalUserID
	var roomA adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &roomA); code != http.StatusOK {
		t.Fatalf("federate A status %d", code)
	}
	fedRoomA := roomA.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "lim-inv-b")

	var mirrorB string
	eventually(t, "B mirror room ready", func() error {
		var err error
		if mirrorB, err = b.mirrorRoom(fedRoomA); err != nil {
			return err
		}
		// 镜像房间先于成员落盘；成员生效前本地发言会被站点拒绝。
		if m, err := b.member(mirrorB, user); err != nil || !m.Active {
			return fmt.Errorf("B member not ready: %w", err)
		}
		return nil
	})

	// 2. 正常长度消息送达成功；超限正文被 A 以 CONTENT_TOO_LARGE 拒绝并回传给 B 站点。
	if _, err := b.ref.LocalSendMessage(mirrorB, user, "lim-ok-1", "short ok msg"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ref.LocalSendMessage(mirrorB, user, "lim-too-big", strings.Repeat("x", 35)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "short msg delivered and oversized msg rejected back to B site", func() error {
		msgsA, err := a.messages(refsite.DefaultRoomID)
		if err != nil {
			return err
		}
		if len(msgsA) != 1 || msgsA[0].Body != "short ok msg" {
			return fmt.Errorf("A messages = %+v", msgsA)
		}
		rej, ok := b.ref.RejectedMessage(mirrorB, "lim-too-big")
		if !ok {
			return fmt.Errorf("B site has not received RejectMessage callback yet")
		}
		if rej.Code != protocol.CodeContentTooLarge || rej.TxnID != "lim-too-big" {
			return fmt.Errorf("unexpected rejection on B site: %+v", rej)
		}
		return nil
	})

	// 3. 提升 B 用户为管理员，验证超限群名与超限群简介被持有方拒绝，合法群名成功。
	if err := a.ref.LocalGovernanceAction(refsite.DefaultRoomID, user, adapterv1.EventMemberRole, adapterv1.GovernanceMemberPayload{
		TargetFederationID: b.user(user),
		Role:               adapterv1.MemberRoleAdmin,
	}, "设为管理员"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "B promoted to admin", func() error {
		m, err := b.member(mirrorB, user)
		if err != nil || m.Role != adapterv1.MemberRoleAdmin {
			return fmt.Errorf("role = %+v, err=%w", m, err)
		}
		return nil
	})
	if err := b.ref.LocalUpdateRoomProfile(mirrorB, user, "Name Way Longer Than Sixteen Bytes", "ok", ""); err != nil {
		t.Fatal(err)
	}
	if err := b.ref.LocalUpdateRoomProfile(mirrorB, user, "ShortName", strings.Repeat("t", 40), ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "oversized room profile updates rejected into B dead letters", func() error {
		var st app.Status
		if code := b.local(http.MethodGet, app.PathStatus, nil, &st); code != http.StatusOK {
			return fmt.Errorf("status %d", code)
		}
		cnt := 0
		for _, dl := range st.DeadLetters {
			if dl.Kind == "submit" && dl.Code == protocol.CodeContentTooLarge {
				cnt++
			}
		}
		if cnt < 3 {
			return fmt.Errorf("expected >=3 CONTENT_TOO_LARGE dead letters (body+name+topic), got %d", cnt)
		}
		return nil
	})
	if rA, err := a.site.GetRoom(ctx, refsite.DefaultRoomID); err != nil || rA.Name == "ShortName" || strings.Contains(rA.Name, "Sixteen") {
		t.Fatalf("oversized profile update leaked onto A: %+v %v", rA, err)
	}

	// 4. B 未配置上限：B 持有的房间接受长正文，A（镜像方）原样接受不截断。
	if err := b.ref.CreateLocalRoom("unlim-room", "Unlimited Room", user); err != nil {
		t.Fatal(err)
	}
	var roomB adapterv1.Room
	if code := b.local(http.MethodPost, "/local/v1/rooms/unlim-room/federate", app.FederateRequest{ActorLocalUserID: user}, &roomB); code != http.StatusOK {
		t.Fatalf("federate B room status %d", code)
	}
	conformanceInvite(t, b, "unlim-room", user, a.user(user), "unlim-inv-a")
	var mirrorA string
	eventually(t, "A mirror of B room ready", func() error {
		var err error
		mirrorA, err = a.mirrorRoom(roomB.FederationRoomID)
		return err
	})
	longBody := strings.Repeat("Z", 120)
	if _, err := b.ref.LocalSendMessage("unlim-room", user, "unlim-msg-1", longBody); err != nil {
		t.Fatal(err)
	}
	eventually(t, "A accepts sequenced long message from unlimited owner B verbatim", func() error {
		msgsA, err := a.messages(mirrorA)
		if err != nil {
			return err
		}
		if len(msgsA) != 1 || msgsA[0].Body != longBody {
			return fmt.Errorf("A mirror msgs = %+v", msgsA)
		}
		return nil
	})
}

// TestE2EInboundGroupRateLimitRetryAfterAndUserSubmit 验证 #26：
// 1. 分组限流互不影响（profile 超限返回 429 + Retry-After，不影响 submit）；
// 2. 瞬态通道超限静默丢弃返回 204；
// 3. 单用户提交刷屏触发持有方限流并返回 429 + Retry-After，发送方推迟重试最终零丢失；
// 4. Prometheus /metrics 可观测 kizuna_rate_limited_total。
func TestE2EInboundGroupRateLimitRetryAfterAndUserSubmit(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	a.configure(b)
	b.configure(a)
	// A 针对 profile、ephemeral 与单用户提交配置窄阈值以在测试中快速触发；其他分组保持宽裕。
	a.cfg.RateLimit.Profile = config.RateLimitGroup{Rate: 0.25, Burst: 1}
	a.cfg.RateLimit.Ephemeral = config.RateLimitGroup{Rate: 0.25, Burst: 1}
	a.cfg.RateLimit.UserSubmit = config.RateLimitGroup{Rate: 1.5, Burst: 1}
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	user := refsite.DefaultLocalUserID
	var roomA adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &roomA); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := roomA.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "rl-inv-b")

	var mirrorB string
	eventually(t, "B mirror ready", func() error {
		var err error
		mirrorB, err = b.mirrorRoom(fedRoom)
		return err
	})

	// 用 B 的签名密钥构造一个直接的 S2S 客户端向 A 发测试请求，验证分组隔离与 429/204 语义。
	kmB, err := keys.NewManager(b.cfg.Keys.File)
	if err != nil {
		t.Fatal(err)
	}
	peersB, err := s2s.NewPeers(b.cfg.Peers)
	if err != nil {
		t.Fatal(err)
	}
	clientB := s2s.NewClient(peersB, s2s.NewSigner(b.addr, kmB, time.Now), s2s.NewHTTPClient(5*time.Second))
	ctx := context.Background()

	// 1. 连续拉取 profile 触发 profile 分组 429 与 Retry-After，且不阻断其他分组。
	var gotProfile429 bool
	for range 3 {
		_, err := clientB.Profile(ctx, a.user(user))
		if err != nil {
			pe := s2s.AsError(err)
			if pe.Status == http.StatusTooManyRequests && pe.Code == protocol.CodeRateLimited && pe.RetryAfter >= time.Second {
				gotProfile429 = true
				break
			}
		}
	}
	if !gotProfile429 {
		t.Fatal("expected profile group to return 429 RATE_LIMITED with Retry-After >= 1s")
	}

	// 2. 连续发送 ephemeral 触发限流，应静默丢弃并全部返回 204（clientB.SendEphemeral 无错误）。
	for range 3 {
		err := clientB.SendEphemeral(ctx, a.addr, protocol.EphemeralEvent{
			Type:     adapterv1.EventEphemeralTyping,
			Room:     fedRoom,
			Sender:   b.user(user),
			OriginTS: time.Now().UnixMilli(),
			Content:  json.RawMessage(`{"typing":true,"ttl_ms":3000}`),
		})
		if err != nil {
			t.Fatalf("rate-limited ephemeral should be silently dropped with 204, got error: %v", err)
		}
	}

	// 3. 在 profile 分组仍处于超限状态时，B 连续提交 3 条消息：
	// submit 分组未受 profile 影响，同时第 2/3 条触发单用户 user_submit 429 + Retry-After，B 按 Retry-After 推迟重试后全部送达零丢失！
	for i := range 3 {
		if _, err := b.ref.LocalSendMessage(mirrorB, user, fmt.Sprintf("rl-msg-%d", i), fmt.Sprintf("rate-limit msg %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "all 3 messages delivered to A after Retry-After backoff with zero loss", func() error {
		msgsA, err := a.messages(refsite.DefaultRoomID)
		if err != nil {
			return err
		}
		msgsB, err := b.messages(mirrorB)
		if err != nil {
			return err
		}
		return sameHistory(msgsA, msgsB, 3)
	})

	// 4. 检查 Prometheus /metrics 暴露各分组限流计数。
	metricsText := fetchMetricsText(t, a.localAddr)
	for _, group := range []string{"profile", "ephemeral", "user_submit"} {
		prefix := fmt.Sprintf("kizuna_rate_limited_total{group=%q} ", group)
		idx := strings.Index(metricsText, prefix)
		if idx < 0 {
			t.Fatalf("missing prometheus metric %q in:\n%s", prefix, metricsText)
		}
		rest := metricsText[idx+len(prefix):]
		line, _, _ := strings.Cut(rest, "\n")
		if strings.TrimSpace(line) == "0" {
			t.Fatalf("expected non-zero %s metric, got 0", prefix)
		}
	}
}

// TestE2EMediaFileVoicePolicyPlaceholderAndFallback 验证 #27：
// 1. 跨站发送文件与语音，接收站点得到文件名、时长、波形并可经媒体代理下载；
// 2. 超出接收方大小/MIME 策略的条目降级为占位，同消息内其他条目正常；
// 3. 旧消息（无 kind）按 MIME 推断行为不变；
// 4. 未协商 core.media.file / core.media.voice 的对端看到回退文本。
func TestE2EMediaFileVoicePolicyPlaceholderAndFallback(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	// C 仅支持 core.text 与基础 core.media，未协商 core.media.file / core.media.voice。
	c := newNodeWithCaps(t, "C", true, []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreMedia})
	a.configure(b, c)
	b.configure(a, c)
	c.configure(a, b)

	// A 与 B 放行文件与语音 MIME，B 设较小单文件上限（128 字节）以测试拒收占位。
	a.cfg.Media.AllowedMIME = []string{"image/png", "audio/ogg", "application/pdf"}
	b.cfg.Media.AllowedMIME = []string{"image/png", "audio/ogg", "application/pdf"}
	b.cfg.Media.MaxFileBytes = 128
	b.cfg.Media.MaxCacheBytes = 4096
	a.start()
	b.start()
	c.start()
	t.Cleanup(func() { a.stop(); b.stop(); c.stop() })

	// 1. 验证 B 的 well-known.limits 公开其媒体接收策略。
	wkB := fetchWellKnown(t, b.addr)
	if wkB.Limits == nil || wkB.Limits.MaxMediaFileBytes != 128 || len(wkB.Limits.AllowedMediaMIME) != 3 {
		t.Fatalf("B well-known media policy mismatch: %+v", wkB.Limits)
	}

	user := refsite.DefaultLocalUserID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "med-inv-b")
	conformanceInvite(t, a, refsite.DefaultRoomID, user, c.user(user), "med-inv-c")

	var mirrorB, mirrorC string
	eventually(t, "B and C mirror rooms ready", func() error {
		var err error
		if mirrorB, err = b.mirrorRoom(fedRoom); err != nil {
			return err
		}
		mirrorC, err = c.mirrorRoom(fedRoom)
		return err
	})

	pdfData := []byte("%PDF-1.7 small quarterly report")
	voiceData := []byte("OggS\x00\x02voice-payload-bytes-1234567890")
	a.ref.PutLocalMedia("file-pdf-1", "application/pdf", pdfData)
	a.ref.PutLocalMedia("voice-ogg-1", "audio/ogg", voiceData)
	a.ref.PutLocalMedia("legacy-img-1", "image/png", samplePNG)

	wave := []int64{12, 64, 96, 48, 18}
	mixedPayload, _ := json.Marshal(adapterv1.MediaMessageContent{
		Caption: "mixed attachments",
		Items: []adapterv1.MediaItem{
			{
				MediaID:  "file-pdf-1",
				Kind:     adapterv1.MediaKindFile,
				Name:     "report.pdf",
				MimeType: "application/pdf",
				Size:     int64(len(pdfData)),
			},
			{
				MediaID:    "voice-ogg-1",
				Kind:       adapterv1.MediaKindVoice,
				Name:       "memo.ogg",
				MimeType:   "audio/ogg",
				Size:       int64(len(voiceData)),
				DurationMS: 4200,
				Waveform:   &wave,
			},
			{
				MediaID:  "too-large-pdf",
				Kind:     adapterv1.MediaKindFile,
				Name:     "big-report.pdf",
				MimeType: "application/pdf",
				Size:     512, // 超出 B 的 128 字节上限
			},
			{
				MediaID:  "disallowed-zip",
				Kind:     adapterv1.MediaKindFile,
				Name:     "bundle.zip",
				MimeType: "application/zip", // 不在 B 的允许白名单中
				Size:     32,
			},
		},
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, user, "med-mixed-1", adapterv1.EventMessageMedia, mixedPayload, "[文件与语音] report.pdf", ""); err != nil {
		t.Fatal(err)
	}

	// 旧版消息（不带 kind 字段，仅 image/png）。
	legacyPayload, _ := json.Marshal(adapterv1.MediaMessageContent{
		Caption: "legacy photo",
		Items: []adapterv1.MediaItem{
			{
				MediaID:  "legacy-img-1",
				MimeType: "image/png",
				Size:     int64(len(samplePNG)),
			},
		},
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, user, "med-legacy-1", adapterv1.EventMessageMedia, legacyPayload, "[图片] legacy photo", ""); err != nil {
		t.Fatal(err)
	}

	var gotB adapterv1.MediaMessageContent
	eventually(t, "B receives mixed media with placeholders and C falls back for file/voice", func() error {
		recsB, err := b.allRecords(mirrorB)
		if err != nil {
			return err
		}
		recsC, err := c.allRecords(mirrorC)
		if err != nil {
			return err
		}
		if len(recsB) < 2 || len(recsC) < 2 {
			return fmt.Errorf("counts B=%d C=%d", len(recsB), len(recsC))
		}
		if recsB[0].EventType != adapterv1.EventMessageMedia {
			return fmt.Errorf("B mixed type = %s", recsB[0].EventType)
		}
		if err := json.Unmarshal(recsB[0].Content, &gotB); err != nil || len(gotB.Items) != 4 {
			return fmt.Errorf("B mixed items decode failed: %s", string(recsB[0].Content))
		}
		// C 未协商 file/voice 能力，第 1 条降级为纯文本回退，第 2 条（无 kind 的旧版图片）正常保留为 media。
		if recsC[0].EventType != adapterv1.EventMessageText || recsC[0].FallbackText != "[文件与语音] report.pdf" {
			return fmt.Errorf("C did not fallback file/voice msg: %+v", recsC[0])
		}
		if recsC[1].EventType != adapterv1.EventMessageMedia {
			return fmt.Errorf("C legacy image should remain media, got %s", recsC[1].EventType)
		}
		return nil
	})

	// 校验 B 上 4 个条目的详情与代理下载。
	if gotB.Items[0].Unavailable || gotB.Items[0].Name != "report.pdf" || gotB.Items[0].URL == "" {
		t.Fatalf("item 0 (pdf) mismatch: %+v", gotB.Items[0])
	}
	if gotB.Items[1].Unavailable || gotB.Items[1].Kind != adapterv1.MediaKindVoice || gotB.Items[1].DurationMS != 4200 || gotB.Items[1].Waveform == nil || len(*gotB.Items[1].Waveform) != 5 || gotB.Items[1].URL == "" {
		t.Fatalf("item 1 (voice) mismatch: %+v", gotB.Items[1])
	}
	if !gotB.Items[2].Unavailable || gotB.Items[2].UnavailableReason != "size_exceeded" || gotB.Items[2].URL != "" || gotB.Items[2].Name != "big-report.pdf" || gotB.Items[2].Size != 512 {
		t.Fatalf("item 2 (size placeholder) mismatch: %+v", gotB.Items[2])
	}
	if !gotB.Items[3].Unavailable || gotB.Items[3].UnavailableReason != "mime_not_allowed" || gotB.Items[3].URL != "" || gotB.Items[3].Name != "bundle.zip" {
		t.Fatalf("item 3 (mime placeholder) mismatch: %+v", gotB.Items[3])
	}

	for i, want := range [][]byte{pdfData, voiceData} {
		resp, err := http.Get(gotB.Items[i].URL)
		if err != nil {
			t.Fatalf("GET media item %d: %v", i, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(raw) != string(want) {
			t.Fatalf("item %d proxy fetch status=%d got=%q want=%q", i, resp.StatusCode, string(raw), string(want))
		}
	}
}

// TestE2EMediaSHA256TamperThumbnailSafeHeadersAndDedicatedDomain 验证 #28：
// 1. 源站在消息发出后替换文件，接收方因 SHA-256 不符拒收；
// 2. 缩略图经媒体代理独立可取；
// 3. 抓取响应头确认附件下载、nosniff 与沙箱 CSP，HTML / SVG 文件绝不内联；
// 4. 独立对外媒体域名（media.public_url + media.listen）签发与隔离服务。
func TestE2EMediaSHA256TamperThumbnailSafeHeadersAndDedicatedDomain(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	a.configure(b)
	b.configure(a)

	mediaListenB := freeAddr(t)
	allMIME := []string{"image/png", "image/jpeg", "application/pdf", "text/html", "image/svg+xml"}
	a.cfg.Media.AllowedMIME = allMIME
	b.cfg.Media.AllowedMIME = allMIME
	b.cfg.Media.Listen = mediaListenB
	b.cfg.Media.PublicURL = "http://" + mediaListenB
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	user := refsite.DefaultLocalUserID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
		t.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(t, a, refsite.DefaultRoomID, user, b.user(user), "sec-inv-b")

	var mirrorB string
	eventually(t, "B mirror ready", func() error {
		var err error
		mirrorB, err = b.mirrorRoom(fedRoom)
		return err
	})

	origDoc := []byte("%PDF-1.7 original trusted document")
	thumbBytes := append(append([]byte(nil), samplePNG...), []byte("thumb-data")...)
	htmlBytes := []byte("<!doctype html><html><script>alert(1)</script></html>")
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"></svg>`)

	a.ref.PutLocalMedia("doc-sec-1", "application/pdf", origDoc)
	a.ref.PutLocalMedia("thumb-sec-1", "image/png", thumbBytes)
	a.ref.PutLocalMedia("page-html-1", "text/html", htmlBytes)
	a.ref.PutLocalMedia("icon-svg-1", "image/svg+xml", svgBytes)

	payload, _ := json.Marshal(adapterv1.MediaMessageContent{
		Caption: "secure media bundle",
		Items: []adapterv1.MediaItem{
			{
				MediaID:  "doc-sec-1",
				Kind:     adapterv1.MediaKindFile,
				Name:     "contract.pdf",
				MimeType: "application/pdf",
				Size:     int64(len(origDoc)),
				SHA256:   e2eSHA256Hex(origDoc),
				Thumbnail: &adapterv1.MediaThumbnail{
					MediaID:  "thumb-sec-1",
					MimeType: "image/png",
					Size:     int64(len(thumbBytes)),
					Width:    160,
					Height:   90,
					SHA256:   e2eSHA256Hex(thumbBytes),
				},
			},
			{
				MediaID:  "page-html-1",
				Kind:     adapterv1.MediaKindFile,
				Name:     "index.html",
				MimeType: "text/html",
				Size:     int64(len(htmlBytes)),
				SHA256:   e2eSHA256Hex(htmlBytes),
			},
			{
				MediaID:  "icon-svg-1",
				Kind:     adapterv1.MediaKindFile,
				Name:     "diagram.svg",
				MimeType: "image/svg+xml",
				Size:     int64(len(svgBytes)),
				SHA256:   e2eSHA256Hex(svgBytes),
			},
		},
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, user, "sec-med-1", adapterv1.EventMessageMedia, payload, "[文件] contract.pdf", ""); err != nil {
		t.Fatal(err)
	}

	var got adapterv1.MediaMessageContent
	eventually(t, "B receives secure media bundle with dedicated media domain URLs", func() error {
		recs, err := b.allRecords(mirrorB)
		if err != nil || len(recs) != 1 {
			return fmt.Errorf("recs=%d err=%w", len(recs), err)
		}
		if err := json.Unmarshal(recs[0].Content, &got); err != nil || len(got.Items) != 3 {
			return fmt.Errorf("decode failed: %s", string(recs[0].Content))
		}
		return nil
	})

	// 1. 验证所有签名 URL 指向独立对外媒体域名 media.public_url。
	wantPrefix := "http://" + mediaListenB + "/media/"
	for i, it := range got.Items {
		if !strings.HasPrefix(it.URL, wantPrefix) {
			t.Fatalf("item %d url = %q, want prefix %q", i, it.URL, wantPrefix)
		}
	}
	if got.Items[0].Thumbnail == nil || !strings.HasPrefix(got.Items[0].Thumbnail.URL, wantPrefix) {
		t.Fatalf("thumbnail url = %+v, want prefix %q", got.Items[0].Thumbnail, wantPrefix)
	}

	// 2. 源站替换原文件内容后，接收方因 SHA-256 不符拒收（422）。
	a.ref.PutLocalMedia("doc-sec-1", "application/pdf", []byte("%PDF-1.7 EVIL TAMPERED CONTENT"))
	respTamper, err := http.Get(got.Items[0].URL)
	if err != nil {
		t.Fatalf("GET tampered media: %v", err)
	}
	_ = respTamper.Body.Close()
	if respTamper.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("tampered media status = %d, want 422", respTamper.StatusCode)
	}

	// 3. 缩略图经独立媒体代理独立可取，且附带 nosniff 与沙箱 CSP。
	respThumb, err := http.Get(got.Items[0].Thumbnail.URL)
	if err != nil {
		t.Fatalf("GET thumbnail: %v", err)
	}
	rawThumb, _ := io.ReadAll(respThumb.Body)
	_ = respThumb.Body.Close()
	if respThumb.StatusCode != http.StatusOK || string(rawThumb) != string(thumbBytes) {
		t.Fatalf("thumbnail status=%d len=%d want=%d", respThumb.StatusCode, len(rawThumb), len(thumbBytes))
	}
	if respThumb.Header.Get("X-Content-Type-Options") != "nosniff" || respThumb.Header.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatalf("thumbnail missing security headers: %v", respThumb.Header)
	}

	// 4. HTML 与 SVG 必须附带 Content-Disposition: attachment、nosniff 与沙箱 CSP，绝不内联。
	for idx, wantBody := range map[int][]byte{1: htmlBytes, 2: svgBytes} {
		resp, err := http.Get(got.Items[idx].URL)
		if err != nil {
			t.Fatalf("GET item %d: %v", idx, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(raw) != string(wantBody) {
			t.Fatalf("item %d status=%d body mismatch", idx, resp.StatusCode)
		}
		if disp := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(disp, "attachment") {
			t.Errorf("item %d (%s) must be attachment, got Content-Disposition=%q", idx, got.Items[idx].MimeType, disp)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("item %d missing nosniff", idx)
		}
		if resp.Header.Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
			t.Errorf("item %d missing sandbox CSP, got %q", idx, resp.Header.Get("Content-Security-Policy"))
		}
	}

	// 5. 独立对外媒体监听绝不暴露本地管理端点。
	respAdmin, err := http.Get("http://" + mediaListenB + app.PathStatus)
	if err != nil {
		t.Fatalf("GET status on media listener: %v", err)
	}
	_ = respAdmin.Body.Close()
	if respAdmin.StatusCode != http.StatusNotFound {
		t.Fatalf("media listener exposed /local/v1/status with status %d, want 404", respAdmin.StatusCode)
	}
}

// TestE2EBotFileRoundTrip 验证跨站联邦房间中机器人成员双向收发文件：
// 1. 持有方站点 A 上的机器人发送 file 媒体（application/pdf），镜像方站点 B 收到完整元数据并可通过代理下载；
// 2. 镜像方站点 B 上的机器人发送 file 媒体（application/octet-stream），经持有方 A 定序后双方收到并可通过代理下载。
func TestE2EBotFileRoundTrip(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNode(t, "B", true)
	a.configure(b)
	b.configure(a)
	allowed := []string{"application/pdf", "application/octet-stream", "text/markdown"}
	a.cfg.Media.AllowedMIME = allowed
	b.cfg.Media.AllowedMIME = allowed
	a.start()
	b.start()
	t.Cleanup(func() { a.stop(); b.stop() })

	alice := refsite.DefaultLocalUserID
	if err := a.ref.AddLocalBot("bot-a", "Site A Bot"); err != nil {
		t.Fatal(err)
	}
	if err := b.ref.AddLocalBot("bot-b", "Site B Bot"); err != nil {
		t.Fatal(err)
	}
	fedRoom := a.federate()
	a.setAccess(refsite.DefaultRoomID, adapterv1.RoomAccessPolicy{
		JoinRule:     adapterv1.JoinRulePublic,
		BotAdmission: true,
	})
	if err := a.ref.LocalJoinRoom(refsite.DefaultRoomID, alice, "bot-a", adapterv1.MemberRoleMember); err != nil {
		t.Fatal(err)
	}
	code, errCode, joined := b.joinRoom("bot-b", fedRoom)
	if code != http.StatusOK || joined.LocalRoomID == "" {
		t.Fatalf("bot-b join = %d %s %+v", code, errCode, joined)
	}
	mirrorB := joined.LocalRoomID

	eventually(t, "both bots active in room across A and B", func() error {
		if m, err := a.member(refsite.DefaultRoomID, "bot-a"); err != nil || !m.Active || !m.IsBot {
			return fmt.Errorf("bot-a on A: %+v %w", m, err)
		}
		if m, err := b.member(mirrorB, "bot-b"); err != nil || !m.Active || !m.IsBot {
			return fmt.Errorf("bot-b on B: %+v %w", m, err)
		}
		if m, err := a.member(refsite.DefaultRoomID, b.user("bot-b")); err != nil || !m.Active || !m.IsBot {
			return fmt.Errorf("bot-b shadow on A: %+v %w", m, err)
		}
		if m, err := b.member(mirrorB, a.user("bot-a")); err != nil || !m.Active || !m.IsBot {
			return fmt.Errorf("bot-a shadow on B: %+v %w", m, err)
		}
		return nil
	})

	pdfBytes := []byte("%PDF-1.7 bot-a report bytes")
	mdBytes := []byte("# Bot B Reply\nstatus: ok\n")
	a.ref.PutLocalMedia("bot-a-pdf", "application/pdf", pdfBytes)
	b.ref.PutLocalMedia("bot-b-md", "application/octet-stream", mdBytes)

	payloadA, _ := json.Marshal(adapterv1.MediaMessageContent{
		Caption: "report from bot-a",
		Items: []adapterv1.MediaItem{{
			MediaID:  "bot-a-pdf",
			Kind:     adapterv1.MediaKindFile,
			Name:     "report.pdf",
			MimeType: "application/pdf",
			Size:     int64(len(pdfBytes)),
			SHA256:   e2eSHA256Hex(pdfBytes),
		}},
	})
	if _, err := a.ref.LocalSendRichMessage(refsite.DefaultRoomID, "bot-a", "bot-file-a-1", adapterv1.EventMessageMedia, payloadA, "[文件] report.pdf", ""); err != nil {
		t.Fatal(err)
	}

	payloadB, _ := json.Marshal(adapterv1.MediaMessageContent{
		Caption: "reply from bot-b",
		Items: []adapterv1.MediaItem{{
			MediaID:  "bot-b-md",
			Kind:     adapterv1.MediaKindFile,
			Name:     "reply.md",
			MimeType: "application/octet-stream",
			Size:     int64(len(mdBytes)),
			SHA256:   e2eSHA256Hex(mdBytes),
		}},
	})
	if _, err := b.ref.LocalSendRichMessage(mirrorB, "bot-b", "bot-file-b-1", adapterv1.EventMessageMedia, payloadB, "[文件] reply.md", ""); err != nil {
		t.Fatal(err)
	}

	var gotOnB, gotOnA adapterv1.MediaMessageContent
	eventually(t, "both sites receive both bot file messages", func() error {
		recsB, err := b.allRecords(mirrorB)
		if err != nil {
			return err
		}
		recsA, err := a.allRecords(refsite.DefaultRoomID)
		if err != nil {
			return err
		}
		var foundAOnB, foundBOnA bool
		for _, r := range recsB {
			if r.EventType == adapterv1.EventMessageMedia && r.SenderFederationID == a.user("bot-a") {
				if err := json.Unmarshal(r.Content, &gotOnB); err == nil && len(gotOnB.Items) == 1 {
					foundAOnB = true
				}
			}
		}
		for _, r := range recsA {
			if r.EventType == adapterv1.EventMessageMedia && r.SenderFederationID == b.user("bot-b") {
				if err := json.Unmarshal(r.Content, &gotOnA); err == nil && len(gotOnA.Items) == 1 {
					foundBOnA = true
				}
			}
		}
		if !foundAOnB || !foundBOnA {
			return fmt.Errorf("waiting for bot files: foundAOnB=%v foundBOnA=%v (A=%d B=%d)", foundAOnB, foundBOnA, len(recsA), len(recsB))
		}
		return nil
	})

	checkDownload := func(label string, item adapterv1.MediaItem, wantName string, want []byte) {
		t.Helper()
		if item.Unavailable || item.Kind != adapterv1.MediaKindFile || item.Name != wantName || item.URL == "" {
			t.Fatalf("%s metadata mismatch: %+v", label, item)
		}
		resp, err := http.Get(item.URL)
		if err != nil {
			t.Fatalf("%s GET proxy: %v", label, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(raw) != string(want) {
			t.Fatalf("%s download mismatch: status=%d got=%q want=%q", label, resp.StatusCode, string(raw), string(want))
		}
		if disp := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(disp, "attachment") {
			t.Errorf("%s expected attachment Content-Disposition, got %q", label, disp)
		}
	}
	checkDownload("bot-a -> B", gotOnB.Items[0], "report.pdf", pdfBytes)
	checkDownload("bot-b -> A", gotOnA.Items[0], "reply.md", mdBytes)
}
