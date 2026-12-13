package refsite_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
)

func TestRefSitePassesAllConformanceCases(t *testing.T) {
	site := refsite.New(refsite.Options{
		Secret: "refsite-secret",
	})
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()

	report, err := conformance.Run(context.Background(), conformance.Config{
		TargetURL:     srv.URL,
		Secret:        "refsite-secret",
		RoomID:        refsite.DefaultRoomID,
		LocalUserID:   refsite.DefaultLocalUserID,
		PendingTxnID:  refsite.DefaultPendingTxnID,
		LoginProbeURL: srv.URL + refsite.LoginProbePath,
		SiteDomain:    "refsite.example",
	})
	if err != nil {
		t.Fatalf("conformance.Run error: %v", err)
	}

	wantTotal := len(conformance.DefaultCases())
	if report.Summary.Total != wantTotal || report.Summary.Passed != wantTotal || report.Summary.Failed != 0 || report.Summary.Skipped != 0 {
		for _, r := range report.Results {
			if r.Status != conformance.StatusPass {
				t.Errorf("[%s] %s: %s", r.Status, r.ID, r.Reason)
			}
		}
		t.Fatalf("unexpected summary: %+v (want all %d passed)", report.Summary, wantTotal)
	}
}

func TestRefSiteFullAdapterContractAndPushPath(t *testing.T) {
	var (
		mu          sync.Mutex
		pushedBatch []adapterv1.OutboxEvent
		gotAuth     string
	)
	pushReceiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req adapterv1.PushEventsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotAuth = r.Header.Get(adapterv1.HeaderAuthorization)
		pushedBatch = append(pushedBatch, req.Events...)
		mu.Unlock()

		ids := make([]string, 0, len(req.Events))
		for _, ev := range req.Events {
			ids = append(ids, ev.EventID)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(adapterv1.PushEventsResponse{AcceptedIDs: ids})
	}))
	defer pushReceiver.Close()

	site := refsite.New(refsite.Options{
		Secret:  "push-secret",
		PushURL: pushReceiver.URL,
	})
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()

	ctx := context.Background()
	client := conformance.NewClient(srv.URL, "push-secret", srv.Client())

	// 1. 能力声明包含 supports_push=true。
	caps, _, err := client.GetCapabilities(ctx)
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if !caps.SupportsPush {
		t.Fatalf("SupportsPush = false, want true when PushURL is set")
	}

	// 2. 影子用户 + 镜像房间 + 成员变更 + 反应 + 已读 + 瞬态 + 匿名化 + 退出归档。
	shadow, _, err := client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID: "bob@site-b.example",
		DisplayName:  "Bob",
		AvatarURL:    "https://site-a.example/media/bob.png",
	})
	if err != nil {
		t.Fatalf("UpsertShadowUser: %v", err)
	}
	mirror, _, err := client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: "01J9Z8FULLROOM000000000001@site-b.example",
		OwnerDomain:      "site-b.example",
		Name:             "Full Test Room",
		Kind:             adapterv1.RoomKindGroup,
	})
	if err != nil {
		t.Fatalf("UpsertMirrorRoom: %v", err)
	}

	// 成员加入、禁言、角色调整。
	until := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	resp, err := client.Do(ctx, http.MethodPut, "/rooms/"+mirror.LocalRoomID+"/members/bob@site-b.example", adapterv1.MemberChangeRequest{
		EventFederationID: "01J9Z8MEM00000000000000001@site-b.example",
		Action:            adapterv1.MemberActionMute,
		ActorFederationID: "admin@site-b.example",
		MutedUntil:        &until,
		Reason:            "cooldown",
		Seq:               1,
	})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("applyMemberChange: status=%d err=%v body=%s", resp.StatusCode, err, string(resp.Body))
	}
	var member adapterv1.RoomMember
	if err := conformance.DecodeJSON(resp, &member); err != nil {
		t.Fatalf("decode member: %v", err)
	}
	if !member.Muted || member.MutedUntil == nil || !member.MutedUntil.Equal(until) {
		t.Fatalf("unexpected muted member: %+v", member)
	}

	// 写一条消息并添加/移除表情反应。
	msg, _, err := client.WriteRoomMessage(ctx, mirror.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       "01J9Z8MSG00000000000000002@site-b.example",
		Seq:                2,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"hi"}`),
		FallbackText:       "hi",
		OriginTS:           time.Now().UTC().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("WriteRoomMessage: %v", err)
	}
	reactResp, err := client.Do(ctx, http.MethodPut, "/rooms/"+mirror.LocalRoomID+"/messages/"+msg.FederationID+"/reactions", adapterv1.SetReactionRequest{
		EventFederationID:  "01J9Z8RCT00000000000000003@site-b.example",
		SenderFederationID: shadow.FederationID,
		Emoji:              ":+1:",
		Action:             adapterv1.ReactionActionAdd,
		Seq:                3,
	})
	if err != nil || reactResp.StatusCode != http.StatusOK {
		t.Fatalf("setReaction: status=%d err=%v body=%s", reactResp.StatusCode, err, string(reactResp.Body))
	}

	// 已读水位单调推进（较大序号推进，较小序号忽略）。
	rrResp, err := client.Do(ctx, http.MethodPut, "/rooms/"+mirror.LocalRoomID+"/read-receipts", adapterv1.UpdateReadReceiptRequest{
		FederationUserID: shadow.FederationID,
		LastReadSeq:      10,
	})
	if err != nil || rrResp.StatusCode != http.StatusOK {
		t.Fatalf("read-receipt 10: status=%d err=%v", rrResp.StatusCode, err)
	}
	rrResp2, err := client.Do(ctx, http.MethodPut, "/rooms/"+mirror.LocalRoomID+"/read-receipts", adapterv1.UpdateReadReceiptRequest{
		FederationUserID: shadow.FederationID,
		LastReadSeq:      5,
	})
	if err != nil || rrResp2.StatusCode != http.StatusOK {
		t.Fatalf("read-receipt 5: status=%d err=%v", rrResp2.StatusCode, err)
	}
	var rr adapterv1.ReadReceipt
	if err := conformance.DecodeJSON(rrResp2, &rr); err != nil {
		t.Fatalf("decode read receipt: %v", err)
	}
	if rr.LastReadSeq != 10 {
		t.Fatalf("read receipt regressed to %d, want 10", rr.LastReadSeq)
	}

	// 瞬态事件返回 204。
	ephResp, err := client.Do(ctx, http.MethodPost, "/rooms/"+mirror.LocalRoomID+"/ephemeral", adapterv1.EphemeralEventRequest{
		Kind:               adapterv1.EphemeralKindTyping,
		SenderFederationID: shadow.FederationID,
		Active:             true,
		TTLMS:              5000,
	})
	if err != nil || ephResp.StatusCode != http.StatusNoContent {
		t.Fatalf("ephemeral: status=%d err=%v", ephResp.StatusCode, err)
	}

	// 匿名化影子用户：清空头像、anonymized=true、保留历史消息。
	anonResp, err := client.Do(ctx, http.MethodPost, "/shadow-users/bob@site-b.example/anonymize", adapterv1.AnonymizeShadowUserRequest{
		EventFederationID: "01J9Z8DEL00000000000000004@site-b.example",
	})
	if err != nil || anonResp.StatusCode != http.StatusOK {
		t.Fatalf("anonymize: status=%d err=%v body=%s", anonResp.StatusCode, err, string(anonResp.Body))
	}
	var anon adapterv1.ShadowUser
	if err := conformance.DecodeJSON(anonResp, &anon); err != nil {
		t.Fatalf("decode anon: %v", err)
	}
	if !anon.Anonymized || anon.AvatarURL != "" || anon.DisplayName == "Bob" {
		t.Fatalf("unexpected anonymized shadow user: %+v", anon)
	}
	msgs, _, err := client.ListRoomMessages(ctx, mirror.LocalRoomID, msg.FederationID)
	if err != nil || len(msgs.Items) != 1 {
		t.Fatalf("history message should remain after anonymize: err=%v items=%v", err, msgs.Items)
	}

	// 退出联邦：镜像房变为 read_only=true，拒绝后续写入（409 ROOM_ARCHIVED）。
	delResp, err := client.Do(ctx, http.MethodDelete, "/rooms/"+mirror.LocalRoomID+"/federation", nil)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("disable federation: status=%d err=%v body=%s", delResp.StatusCode, err, string(delResp.Body))
	}
	var archived adapterv1.Room
	if err := conformance.DecodeJSON(delResp, &archived); err != nil {
		t.Fatalf("decode archived room: %v", err)
	}
	if !archived.ReadOnly || archived.Federated {
		t.Fatalf("expected archived read_only mirror room, got %+v", archived)
	}
	writeArchived, err := client.Do(ctx, http.MethodPost, "/rooms/"+mirror.LocalRoomID+"/messages", adapterv1.WriteMessageRequest{
		FederationID:       "01J9Z8MSG00000000000000099@site-b.example",
		Seq:                99,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"blocked"}`),
		FallbackText:       "blocked",
		OriginTS:           time.Now().UTC().UnixMilli(),
	})
	if err != nil || writeArchived.StatusCode != http.StatusConflict {
		t.Fatalf("write to archived room: status=%d err=%v want 409", writeArchived.StatusCode, err)
	}

	// 跨站私聊：影子用户发起被拒 403，普通用户发起成功且触发发件箱与推送路径。
	dmDenied, err := client.Do(ctx, http.MethodPost, "/direct-messages", adapterv1.OpenDirectMessageRequest{
		InitiatorLocalUserID: shadow.LocalUserID,
		TargetFederationID:   "carol@site-b.example",
		FederationRoomID:     "01J9Z8DM000000000000000001@site-a.example",
		TxnID:                "txn-dm-shadow",
	})
	if err != nil || dmDenied.StatusCode != http.StatusForbidden {
		t.Fatalf("shadow DM initiation status=%d err=%v want 403", dmDenied.StatusCode, err)
	}

	dmResp, err := client.Do(ctx, http.MethodPost, "/direct-messages", adapterv1.OpenDirectMessageRequest{
		InitiatorLocalUserID: refsite.DefaultLocalUserID,
		TargetFederationID:   "carol@site-b.example",
		FederationRoomID:     "01J9Z8DM000000000000000002@site-a.example",
		TxnID:                "txn-dm-1",
	})
	if err != nil || (dmResp.StatusCode != http.StatusCreated && dmResp.StatusCode != http.StatusOK) {
		t.Fatalf("open DM status=%d err=%v body=%s", dmResp.StatusCode, err, string(dmResp.Body))
	}

	// 校验可选推送路径收到了相同 event_id 与 Bearer 鉴权头。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(pushedBatch)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(pushedBatch) == 0 {
		t.Fatal("expected push path to receive outbox event")
	}
	if gotAuth != adapterv1.AuthSchemeBearer+"push-secret" {
		t.Fatalf("push Authorization = %q, want Bearer push-secret", gotAuth)
	}
}

func TestRefSiteLocalSendMessageAndAckFlow(t *testing.T) {
	site := refsite.New(refsite.Options{Secret: "flow-secret"})
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()

	ctx := context.Background()
	client := conformance.NewClient(srv.URL, "flow-secret", srv.Client())

	if _, _, err := client.EnableRoomFederation(ctx, refsite.DefaultRoomID, adapterv1.EnableFederationRequest{
		ActorLocalUserID: refsite.DefaultLocalUserID,
		FederationRoomID: "01J9Z8FLOW0000000000000001@site-a.example",
		Role:             adapterv1.FederationRoleOwner,
		OwnerDomain:      "site-a.example",
	}); err != nil {
		t.Fatalf("EnableRoomFederation: %v", err)
	}

	pending, err := site.LocalSendMessage(refsite.DefaultRoomID, refsite.DefaultLocalUserID, "txn-local-1", "hello from local")
	if err != nil {
		t.Fatalf("LocalSendMessage: %v", err)
	}
	if pending.FederationID != "" || pending.TxnID != "txn-local-1" {
		t.Fatalf("unexpected pending message: %+v", pending)
	}

	outbox, _, err := client.PollOutbox(ctx, "", 50, 0)
	if err != nil {
		t.Fatalf("PollOutbox: %v", err)
	}
	found := false
	for _, ev := range outbox.Events {
		if ev.TxnID == "txn-local-1" && ev.EventType == adapterv1.EventMessageText {
			found = true
		}
	}
	if !found {
		t.Fatalf("local message txn-local-1 not found in outbox: %+v", outbox.Events)
	}

	acked, _, err := client.AckRoomMessage(ctx, refsite.DefaultRoomID, adapterv1.AckMessageRequest{
		TxnID:        "txn-local-1",
		FederationID: "01J9Z8ACKED000000000000001@site-a.example",
		Seq:          7,
	})
	if err != nil {
		t.Fatalf("AckRoomMessage: %v", err)
	}
	if acked.LocalMessageID != pending.LocalMessageID || acked.Seq != 7 {
		t.Fatalf("acked mismatch: %+v", acked)
	}
}

func TestRefSiteStateGuards(t *testing.T) {
	site := refsite.New(refsite.Options{Secret: "guard-secret"})
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()

	ctx := context.Background()
	client := conformance.NewClient(srv.URL, "guard-secret", srv.Client())

	shadow, _, err := client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID: "guard-user@site-b.example",
		DisplayName:  "Guard User",
	})
	if err != nil {
		t.Fatalf("UpsertShadowUser: %v", err)
	}
	mirror, _, err := client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: "01J9Z8GUARD000000000000001@site-b.example",
		OwnerDomain:      "site-b.example",
		Name:             "Guard Room",
		Kind:             adapterv1.RoomKindGroup,
	})
	if err != nil {
		t.Fatalf("UpsertMirrorRoom: %v", err)
	}

	// 1. 非法 role 变更返回 400 且不污染房间成员表。
	badRole, err := client.Do(ctx, http.MethodPut, "/rooms/"+mirror.LocalRoomID+"/members/"+shadow.FederationID, adapterv1.MemberChangeRequest{
		EventFederationID: "01J9Z8GRD00000000000000001@site-b.example",
		Action:            adapterv1.MemberActionRole,
		ActorFederationID: "admin@site-b.example",
		Seq:               1,
	})
	if err != nil || badRole.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid role action: status=%d err=%v want 400", badRole.StatusCode, err)
	}
	members, _, err := client.ListRoomMembers(ctx, mirror.LocalRoomID)
	if err != nil {
		t.Fatalf("ListRoomMembers: %v", err)
	}
	if len(members.Items) != 0 {
		t.Fatalf("failed member change polluted room members: %+v", members.Items)
	}

	// 2. 持有方对本地成员下发禁言命令可被正确应用。
	localMute, err := client.Do(ctx, http.MethodPut, "/rooms/"+mirror.LocalRoomID+"/members/"+refsite.DefaultLocalUserID+"@site-a.example", adapterv1.MemberChangeRequest{
		EventFederationID: "01J9Z8GRD00000000000000002@site-b.example",
		Action:            adapterv1.MemberActionMute,
		ActorFederationID: "admin@site-b.example",
		Seq:               2,
	})
	if err != nil || localMute.StatusCode != http.StatusOK {
		t.Fatalf("mute local member: status=%d err=%v body=%s", localMute.StatusCode, err, string(localMute.Body))
	}

	// 3. 已撤回消息不得再通过编辑复活正文（返回 409 CONFLICT）。
	msgFedID := "01J9Z8GRD00000000000000003@site-b.example"
	if _, _, err := client.WriteRoomMessage(ctx, mirror.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                3,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"will redact"}`),
		FallbackText:       "will redact",
		OriginTS:           time.Now().UTC().UnixMilli(),
	}); err != nil {
		t.Fatalf("WriteRoomMessage: %v", err)
	}
	if _, _, err := client.RedactRoomMessage(ctx, mirror.LocalRoomID, msgFedID, adapterv1.RedactMessageRequest{
		RedactFederationID: "01J9Z8GRD00000000000000004@site-b.example",
		SenderFederationID: shadow.FederationID,
		Seq:                4,
	}); err != nil {
		t.Fatalf("RedactRoomMessage: %v", err)
	}
	editAfterRedact, err := client.Do(ctx, http.MethodPatch, "/rooms/"+mirror.LocalRoomID+"/messages/"+msgFedID, adapterv1.EditMessageRequest{
		EditFederationID:   "01J9Z8GRD00000000000000005@site-b.example",
		SenderFederationID: shadow.FederationID,
		Seq:                5,
		Content:            json.RawMessage(`{"body":"resurrected"}`),
		FallbackText:       "resurrected",
	})
	if err != nil || editAfterRedact.StatusCode != http.StatusConflict {
		t.Fatalf("edit after redact: status=%d err=%v want 409", editAfterRedact.StatusCode, err)
	}

	// 4. 镜像房退出联邦归档后，编辑/撤回/反应/成员变更均返回 409 ROOM_ARCHIVED。
	if resp, err := client.Do(ctx, http.MethodDelete, "/rooms/"+mirror.LocalRoomID+"/federation", nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("disable federation: status=%d err=%v", resp.StatusCode, err)
	}
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{
			name:   "edit",
			method: http.MethodPatch,
			path:   "/rooms/" + mirror.LocalRoomID + "/messages/" + msgFedID,
			body: adapterv1.EditMessageRequest{
				EditFederationID:   "01J9Z8GRD00000000000000006@site-b.example",
				SenderFederationID: shadow.FederationID,
				Seq:                6,
				Content:            json.RawMessage(`{"body":"x"}`),
				FallbackText:       "x",
			},
		},
		{
			name:   "redact",
			method: http.MethodPost,
			path:   "/rooms/" + mirror.LocalRoomID + "/messages/" + msgFedID + "/redact",
			body: adapterv1.RedactMessageRequest{
				RedactFederationID: "01J9Z8GRD00000000000000007@site-b.example",
				SenderFederationID: shadow.FederationID,
				Seq:                7,
			},
		},
		{
			name:   "reaction",
			method: http.MethodPut,
			path:   "/rooms/" + mirror.LocalRoomID + "/messages/" + msgFedID + "/reactions",
			body: adapterv1.SetReactionRequest{
				EventFederationID:  "01J9Z8GRD00000000000000008@site-b.example",
				SenderFederationID: shadow.FederationID,
				Emoji:              ":+1:",
				Action:             adapterv1.ReactionActionAdd,
				Seq:                8,
			},
		},
		{
			name:   "member",
			method: http.MethodPut,
			path:   "/rooms/" + mirror.LocalRoomID + "/members/" + shadow.FederationID,
			body: adapterv1.MemberChangeRequest{
				EventFederationID: "01J9Z8GRD00000000000000009@site-b.example",
				Action:            adapterv1.MemberActionJoin,
				ActorFederationID: "admin@site-b.example",
				Seq:               9,
			},
		},
	} {
		resp, err := client.Do(ctx, tc.method, tc.path, tc.body)
		if err != nil || resp.StatusCode != http.StatusConflict {
			t.Errorf("archived room %s: status=%d err=%v want 409", tc.name, resp.StatusCode, err)
		}
	}
}

func TestRefSiteLocalMembershipEmitsOutboxEvents(t *testing.T) {
	site := refsite.New(refsite.Options{Secret: "s"})
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()
	client := conformance.NewClient(srv.URL, "s", nil)
	ctx := context.Background()

	if err := site.AddLocalUser("carol", "Carol"); err != nil {
		t.Fatal(err)
	}
	if err := site.AddLocalUser("carol", "Carol"); err == nil {
		t.Fatal("AddLocalUser accepted a duplicate user")
	}
	if err := site.CreateLocalRoom("room-x", "Room X", "carol"); err != nil {
		t.Fatal(err)
	}

	// 未开启联邦时，本地成员变更不写发件箱。
	if err := site.LocalJoinRoom("room-x", "carol", refsite.DefaultLocalUserID, ""); err != nil {
		t.Fatal(err)
	}
	if resp, _, err := client.PollOutbox(ctx, "", 50, 0); err != nil || len(resp.Events) != 0 {
		t.Fatalf("unfederated join emitted outbox events: %+v err=%v", resp.Events, err)
	}
	if err := site.LocalLeaveRoom("room-x", refsite.DefaultLocalUserID); err != nil {
		t.Fatal(err)
	}

	if _, _, err := client.EnableRoomFederation(ctx, "room-x", adapterv1.EnableFederationRequest{
		ActorLocalUserID: "carol",
		FederationRoomID: "01J9Z8K7M6N5P4Q3R2S1T0VWXY@refsite.example",
		Role:             adapterv1.FederationRoleOwner,
		OwnerDomain:      "refsite.example",
	}); err != nil {
		t.Fatal(err)
	}
	if err := site.LocalJoinRoom("room-x", "carol", refsite.DefaultLocalUserID, adapterv1.MemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	// 已是有效成员时重复加入为空操作，不产生第二条事件。
	if err := site.LocalJoinRoom("room-x", "carol", refsite.DefaultLocalUserID, adapterv1.MemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := site.LocalLeaveRoom("room-x", refsite.DefaultLocalUserID); err != nil {
		t.Fatal(err)
	}
	if err := site.LocalLeaveRoom("room-x", refsite.DefaultLocalUserID); err == nil {
		t.Fatal("LocalLeaveRoom accepted an inactive member")
	}

	resp, _, err := client.PollOutbox(ctx, "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, ev := range resp.Events {
		types = append(types, ev.EventType)
	}
	want := []string{adapterv1.EventRoomFederated, adapterv1.EventMemberJoin, adapterv1.EventMemberLeave}
	if len(types) != len(want) {
		t.Fatalf("outbox event types = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("outbox event types = %v, want %v", types, want)
		}
	}

	var join adapterv1.MemberChangePayload
	if err := json.Unmarshal(resp.Events[1].Payload, &join); err != nil {
		t.Fatal(err)
	}
	if join.TargetLocalUserID != refsite.DefaultLocalUserID || join.Role != adapterv1.MemberRoleAdmin || resp.Events[1].ActorLocalUserID != "carol" {
		t.Fatalf("join event mismatch: payload=%+v actor=%q", join, resp.Events[1].ActorLocalUserID)
	}
	var leave adapterv1.MemberChangePayload
	if err := json.Unmarshal(resp.Events[2].Payload, &leave); err != nil {
		t.Fatal(err)
	}
	if leave.TargetLocalUserID != refsite.DefaultLocalUserID || resp.Events[2].ActorLocalUserID != refsite.DefaultLocalUserID {
		t.Fatalf("leave event mismatch: payload=%+v actor=%q", leave, resp.Events[2].ActorLocalUserID)
	}
	for _, ev := range resp.Events {
		if ev.FederationRoomID != "01J9Z8K7M6N5P4Q3R2S1T0VWXY@refsite.example" || ev.FallbackText == "" {
			t.Fatalf("event missing federation room or fallback text: %+v", ev)
		}
	}
}

func TestRefSiteMediaRangeCustomReactionAndAvatarMediaID(t *testing.T) {
	site := refsite.New(refsite.Options{Secret: "s"})
	site.PutLocalMedia("clip-1", "video/mp4", []byte("0123456789abcdef"))
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()
	client := conformance.NewClient(srv.URL, "s", srv.Client())
	ctx := context.Background()

	// 1. GET /media/{media_id} 支持 HTTP Range (206) 与 HEAD。
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/media/clip-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+"s")
	req.Header.Set("Range", "bytes=4-9")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(body) != "456789" || resp.Header.Get("Content-Range") != "bytes 4-9/16" {
		t.Fatalf("range response: status=%d body=%q range=%q", resp.StatusCode, string(body), resp.Header.Get("Content-Range"))
	}

	headReq, _ := http.NewRequestWithContext(ctx, http.MethodHead, srv.URL+"/media/clip-1", nil)
	headReq.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+"s")
	headResp, err := srv.Client().Do(headReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK || headResp.Header.Get("Accept-Ranges") != "bytes" || headResp.ContentLength != 16 {
		t.Fatalf("head response: status=%d accept-ranges=%q len=%d", headResp.StatusCode, headResp.Header.Get("Accept-Ranges"), headResp.ContentLength)
	}

	// 2. 影子用户持久化 AvatarMediaID，匿名化时清空。
	shadow, _, err := client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID:  "alice@site-b.example",
		DisplayName:   "Alice",
		AvatarURL:     "http://127.0.0.1:8449/local/v1/media/av@site-b.example?exp=9999999999&sig=x",
		AvatarMediaID: "av@site-b.example",
	})
	if err != nil || shadow.AvatarMediaID != "av@site-b.example" {
		t.Fatalf("shadow avatar_media_id = %q, err=%v", shadow.AvatarMediaID, err)
	}

	// 3. 自定义图片表情反应往返保留 Media 字段，移除后清除。
	mirror, _, err := client.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: "01J9Z8RCTROOM0000000000001@site-b.example",
		OwnerDomain:      "site-b.example",
		Name:             "Reaction Room",
		Kind:             adapterv1.RoomKindGroup,
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, _, err := client.WriteRoomMessage(ctx, mirror.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       "01J9Z8RCTMSG00000000000001@site-b.example",
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"hello"}`),
		FallbackText:       "hello",
		OriginTS:           time.Now().UTC().UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := client.SetReaction(ctx, mirror.LocalRoomID, msg.FederationID, adapterv1.SetReactionRequest{
		EventFederationID:  "01J9Z8RCTEVT00000000000001@site-b.example",
		SenderFederationID: shadow.FederationID,
		Emoji:              ":custom_smile:",
		Action:             adapterv1.ReactionActionAdd,
		Seq:                2,
		Media: &adapterv1.ReactionMedia{
			MediaID:  "em-1@site-b.example",
			URL:      "http://127.0.0.1:8449/local/v1/media/em-1@site-b.example?exp=9999999999&sig=s",
			MimeType: "image/webp",
			Width:    64,
			Height:   64,
			Alt:      "smile",
		},
	})
	if err != nil || rec.Media == nil || rec.Media.MediaID != "em-1@site-b.example" || rec.Media.Alt != "smile" {
		t.Fatalf("custom reaction record = %+v, err=%v", rec, err)
	}
	if len(site.ReactionMedia(mirror.LocalRoomID)) != 1 {
		t.Fatalf("expected 1 active custom reaction media, got %v", site.ReactionMedia(mirror.LocalRoomID))
	}
	if _, _, err := client.SetReaction(ctx, mirror.LocalRoomID, msg.FederationID, adapterv1.SetReactionRequest{
		EventFederationID:  "01J9Z8RCTEVT00000000000002@site-b.example",
		SenderFederationID: shadow.FederationID,
		Emoji:              ":custom_smile:",
		Action:             adapterv1.ReactionActionRemove,
		Seq:                3,
	}); err != nil {
		t.Fatal(err)
	}
	if len(site.ReactionMedia(mirror.LocalRoomID)) != 0 {
		t.Fatalf("expected custom reaction media cleared after remove, got %v", site.ReactionMedia(mirror.LocalRoomID))
	}

	anonResp, err := client.Do(ctx, http.MethodPost, "/shadow-users/alice@site-b.example/anonymize", adapterv1.AnonymizeShadowUserRequest{
		EventFederationID: "01J9Z8DEL00000000000000099@site-b.example",
	})
	if err != nil || anonResp.StatusCode != http.StatusOK {
		t.Fatalf("anonymize: status=%d err=%v", anonResp.StatusCode, err)
	}
	var anon adapterv1.ShadowUser
	if err := conformance.DecodeJSON(anonResp, &anon); err != nil {
		t.Fatal(err)
	}
	if anon.AvatarMediaID != "" || anon.AvatarURL != "" {
		t.Fatalf("anonymize did not clear avatar fields: %+v", anon)
	}
}
