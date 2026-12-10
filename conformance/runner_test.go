package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
)

func TestRunnerFiltersByGroupAndCapabilities(t *testing.T) {
	cases := []conformance.Case{
		{
			ID:          "auth.basic",
			Group:       "auth",
			Description: "基础鉴权校验",
			Run: func(_ context.Context, _ *conformance.Env) error {
				return nil
			},
		},
		{
			ID:           "edit.apply",
			Group:        "compliance",
			Description:  "编辑命令校验",
			Capabilities: []string{"core.edit"},
			Run: func(_ context.Context, _ *conformance.Env) error {
				return nil
			},
		},
		{
			ID:          "outbox.fail",
			Group:       "outbox",
			Description: "失败用例示例",
			Run: func(_ context.Context, _ *conformance.Env) error {
				return errors.New("cursor went backwards")
			},
		},
	}

	report, err := conformance.RunCases(context.Background(), conformance.Config{
		TargetURL:    "http://127.0.0.1:0",
		Secret:       "test-secret",
		Groups:       []string{"auth", "compliance"},
		Capabilities: []string{"core.text"},
	}, cases)
	if err != nil {
		t.Fatalf("RunCases returned error: %v", err)
	}

	if report.Summary.Total != 2 {
		t.Fatalf("Summary.Total = %d, want 2 (auth + compliance)", report.Summary.Total)
	}
	if report.Summary.Passed != 1 || report.Summary.Skipped != 1 || report.Summary.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", report.Summary)
	}
	if !report.Passed() {
		t.Fatalf("report.Passed() = false, want true when only passed/skipped")
	}

	// 验证机器可读 JSON 输出可反序列化回相同摘要。
	var jsonBuf bytes.Buffer
	if err := conformance.WriteJSON(&jsonBuf, report); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var decoded conformance.Report
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal JSON report: %v", err)
	}
	if decoded.Summary != report.Summary {
		t.Fatalf("decoded summary = %+v, want %+v", decoded.Summary, report.Summary)
	}

	// 验证人类可读文本输出包含状态、用例 ID、跳过原因和摘要计数。
	var textBuf bytes.Buffer
	if err := conformance.WriteText(&textBuf, report); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	text := textBuf.String()
	for _, want := range []string{"PASS", "SKIP", "auth.basic", "edit.apply", "core.edit"} {
		if !strings.Contains(text, want) {
			t.Errorf("text report missing %q:\n%s", want, text)
		}
	}
}

func TestSuiteDetectsNonCompliantSiteViolations(t *testing.T) {
	var msgSeq atomic.Int64

	// 构造一个故意违反多项 P0 契约的站点：
	// 1. 不校验鉴权（GET /capabilities 返回 200）
	// 2. 影子用户返回 can_login=true
	// 3. 代写消息每次生成不同 local_message_id（不幂等）
	// 4. 发件箱游标倒退（"10" 后出现 "5"）
	mux := http.NewServeMux()
	mux.HandleFunc("GET /capabilities", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(adapterv1.CapabilitiesResponse{
			AdapterVersion: adapterv1.AdapterVersion,
			Capabilities:   []string{adapterv1.CapabilityCoreText},
		})
	})
	mux.HandleFunc("PUT /shadow-users", func(w http.ResponseWriter, r *http.Request) {
		var req adapterv1.UpsertShadowUserRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(adapterv1.ShadowUser{
			LocalUserID:  "shadow-1",
			FederationID: req.FederationID,
			DisplayName:  req.DisplayName,
			CanLogin:     true, // 故意违规
			UpdatedAt:    time.Now().UTC(),
		})
	})
	mux.HandleFunc("PUT /mirror-rooms", func(w http.ResponseWriter, r *http.Request) {
		var req adapterv1.UpsertMirrorRoomRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(adapterv1.MirrorRoom{
			LocalRoomID:      "mirror-1",
			FederationRoomID: req.FederationRoomID,
			OwnerDomain:      req.OwnerDomain,
			Name:             req.Name,
			Kind:             req.Kind,
			UpdatedAt:        time.Now().UTC(),
		})
	})
	mux.HandleFunc("POST /rooms/{room_id}/messages", func(w http.ResponseWriter, r *http.Request) {
		var req adapterv1.WriteMessageRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n := msgSeq.Add(1)
		_ = json.NewEncoder(w).Encode(adapterv1.MessageRecord{
			LocalMessageID:    "non-idempotent-" + string(rune('0'+n)),
			LocalRoomID:       r.PathValue("room_id"),
			FederationID:      req.FederationID,
			Seq:               req.Seq,
			SenderLocalUserID: "shadow-1",
			EventType:         req.EventType,
			Content:           req.Content,
			FallbackText:      req.FallbackText,
			CreatedAt:         time.Now().UTC(),
		})
	})
	mux.HandleFunc("PUT /rooms/{room_id}/federation", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(adapterv1.Room{
			LocalRoomID: r.PathValue("room_id"),
			Name:        "Broken",
			Kind:        adapterv1.RoomKindGroup,
			Federated:   true,
			Role:        adapterv1.FederationRoleOwner,
		})
	})
	mux.HandleFunc("POST /rooms/{room_id}/invitations", func(w http.ResponseWriter, r *http.Request) {
		var req adapterv1.InviteRemoteUserRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(adapterv1.InvitationRecord{
			InvitationID:       "inv-1",
			LocalRoomID:        r.PathValue("room_id"),
			FederationRoomID:   "01J9Z8ROOM@site-a.example",
			TargetFederationID: req.TargetFederationID,
			TxnID:              req.TxnID,
			CreatedAt:          time.Now().UTC(),
		})
	})
	var pollCount atomic.Int32
	mux.HandleFunc("GET /outbox", func(w http.ResponseWriter, _ *http.Request) {
		if pollCount.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(adapterv1.OutboxResponse{Events: []adapterv1.OutboxEvent{}, NextCursor: ""})
			return
		}
		// 故意返回倒退游标 10 -> 5。
		_ = json.NewEncoder(w).Encode(adapterv1.OutboxResponse{
			Events: []adapterv1.OutboxEvent{
				{Cursor: "10", EventID: "e1", EventType: adapterv1.EventRoomInvite, LocalRoomID: "r1", ActorLocalUserID: "u1", OccurredAt: time.Now().UTC(), Payload: json.RawMessage(`{}`), FallbackText: "a"},
				{Cursor: "5", EventID: "e2", EventType: adapterv1.EventRoomInvite, LocalRoomID: "r1", ActorLocalUserID: "u1", OccurredAt: time.Now().UTC(), Payload: json.RawMessage(`{}`), FallbackText: "b"},
			},
			NextCursor: "5",
		})
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	report, err := conformance.Run(context.Background(), conformance.Config{
		TargetURL:   srv.URL,
		Secret:      "any-secret",
		RoomID:      "r1",
		LocalUserID: "u1",
		Groups:      []string{"auth", "shadow-users", "write-idempotency", "outbox"},
	})
	if err != nil {
		t.Fatalf("conformance.Run: %v", err)
	}
	if report.Passed() {
		t.Fatal("broken site unexpectedly passed conformance suite")
	}

	gotStatus := make(map[string]conformance.Status, len(report.Results))
	for _, r := range report.Results {
		gotStatus[r.ID] = r.Status
	}
	for _, mustFail := range []string{
		"auth.reject_missing_secret",
		"shadow_users.cannot_login",
		"messages.idempotent_write_and_federation_id_persistence",
		"outbox.monotonic_cursor",
	} {
		if gotStatus[mustFail] != conformance.StatusFail {
			t.Errorf("case %q status = %q, want fail", mustFail, gotStatus[mustFail])
		}
	}
}

func TestRunnerRejectsUnknownGroupAndCapabilityProbeFailure(t *testing.T) {
	cases := []conformance.Case{
		{
			ID:           "messages.text",
			Group:        "write-idempotency",
			Description:  "需要 core.text 能力的用例",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          func(_ context.Context, _ *conformance.Env) error { return nil },
		},
	}

	// 未知分组名必须报错，不得返回 0 用例 PASS。
	if _, err := conformance.RunCases(context.Background(), conformance.Config{
		TargetURL: "http://127.0.0.1:0",
		Secret:    "s",
		Groups:    []string{"typo-group"},
	}, cases); err == nil {
		t.Fatal("expected error for unknown group, got nil")
	}

	// 能力探测失败时（如目标返回 401），依赖能力的用例必须判 FAIL 而非 SKIP。
	unauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer unauthSrv.Close()

	report, err := conformance.RunCases(context.Background(), conformance.Config{
		TargetURL: unauthSrv.URL,
		Secret:    "wrong-secret",
		Groups:    []string{"write-idempotency"},
	}, cases)
	if err != nil {
		t.Fatalf("RunCases error: %v", err)
	}
	if report.Passed() || report.Summary.Failed != 1 || report.Summary.Skipped != 0 {
		t.Fatalf("expected capability probe failure to fail dependent case, got summary: %+v", report.Summary)
	}
}

func TestSuiteRejectsSiteIgnoringRedaction(t *testing.T) {
	base := refsite.New(refsite.Options{Secret: "redact-secret"})
	baseHandler := base.Handler()
	// 构造一个收到撤回请求却忽略不清除正文的违规站点。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/redact") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(adapterv1.MessageRecord{
				LocalMessageID: "msg-1",
				LocalRoomID:    "room-1",
				FederationID:   "ignored@site-b.example",
				Seq:            1,
				EventType:      adapterv1.EventMessageText,
				Content:        json.RawMessage(`{"body":"still visible"}`),
				FallbackText:   "still visible",
				Redacted:       false,
				CreatedAt:      time.Now().UTC(),
			})
			return
		}
		baseHandler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	report, err := conformance.Run(context.Background(), conformance.Config{
		TargetURL:   srv.URL,
		Secret:      "redact-secret",
		RoomID:      refsite.DefaultRoomID,
		LocalUserID: refsite.DefaultLocalUserID,
		Groups:      []string{"compliance"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.Passed() {
		t.Fatalf("site ignoring redaction unexpectedly passed compliance group: %+v", report.Summary)
	}
	foundFail := false
	for _, r := range report.Results {
		if r.ID == "redact.mandatory_execution" && r.Status == conformance.StatusFail {
			foundFail = true
		}
	}
	if !foundFail {
		t.Fatalf("expected redact.mandatory_execution to FAIL, got results: %+v", report.Results)
	}
}
