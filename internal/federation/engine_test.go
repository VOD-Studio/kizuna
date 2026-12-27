package federation

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
	"github.com/VOD-Studio/kizuna/internal/store/sqlite"
)

// flakySite 让 WriteMessage 先失败若干次（模拟站点短暂不可用）。
type flakySite struct {
	Site
	failures atomic.Int32
}

func (f *flakySite) WriteMessage(ctx context.Context, room string, req adapterv1.WriteMessageRequest) (adapterv1.MessageRecord, error) {
	if f.failures.Add(-1) >= 0 {
		return adapterv1.MessageRecord{}, &site.Error{Status: 503, Message: "maintenance", Retryable: true}
	}
	return f.Site.WriteMessage(ctx, room, req)
}

// joinRemoteRoom 让本站经邀请加入 B 持有的房间，并把邀请应用到站点，返回联邦房间 ID 与本地镜像房间 ID。
func (f *fixture) joinRemoteRoom(t *testing.T) (string, string) {
	t.Helper()
	ctx := context.Background()
	room := fedid.NewRoomID(peerB, f.now)
	invite := protocol.Event{
		ID: fedid.NewEventID(peerB, f.now), Type: adapterv1.EventRoomInvite, Room: room, Sender: "owner@" + peerB, OriginTS: 1, Seq: 1,
		Content: mustJSON(protocol.InviteContent{
			Target: "local-user-1@" + self, Role: "member", Room: protocol.RoomInfo{Name: "Remote", Kind: "group"},
			Members: []protocol.MemberEntry{{User: "owner@" + peerB, Role: "owner"}, {User: "local-user-1@" + self, Role: "member"}},
		}),
		FallbackText: "invite",
	}
	if resp := f.e.Deliver(ctx, peerB, []protocol.Event{invite}); len(resp.Accepted) != 1 {
		t.Fatalf("invite rejected: %+v", resp)
	}
	for f.e.applyStep(ctx) {
	}
	var local string
	f.update(func(tx store.Tx) error {
		var err error
		local, err = tx.GetLocalRoomID(ctx, room)
		return err
	})
	return room, local
}

func (f *fixture) remoteEvent(room string, seq int64, typ string, content any) protocol.Event {
	return protocol.Event{
		ID: fedid.NewEventID(peerB, f.now), Type: typ, Room: room, Sender: "owner@" + peerB, OriginTS: 1, Seq: seq,
		Content: mustJSON(content), FallbackText: "fallback " + typ,
	}
}

// restartingSite 在 down 与 up 之间查询能力都会失败，模拟站点重启。
type restartingSite struct {
	Site
	down, up time.Time
}

func (s restartingSite) Capabilities(context.Context) (adapterv1.CapabilitiesResponse, error) {
	if now := time.Now(); !now.Before(s.down) && now.Before(s.up) {
		return adapterv1.CapabilitiesResponse{}, &site.Error{Status: 503, Message: "restarting", Retryable: true}
	}
	return adapterv1.CapabilitiesResponse{Capabilities: []string{"core.text"}}, nil
}

func TestCapabilityRefreshRecoversSoonAfterSiteRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// 定期查询恰好落在站点重启的 50 秒里。
		down := time.Now().Add(capabilityInterval - time.Second)
		up := down.Add(50 * time.Second)
		e := &Engine{
			log: slog.New(slog.DiscardHandler), base: time.Second, max: 10 * time.Minute,
			site: restartingSite{down: down, up: up},
		}
		e.refreshCapabilities(ctx)
		go e.runCapabilityRefresh(ctx)
		time.Sleep(time.Until(down.Add(2 * time.Second)))
		if e.SiteStatus() == nil {
			t.Fatal("站点重启时应当报告不可用")
		}
		time.Sleep(time.Until(up.Add(capabilityRetryMax + time.Second)))
		if err := e.SiteStatus(); err != nil {
			t.Fatalf("站点恢复后仍未就绪：%v", err)
		}
	})
}

func TestApplyRetriesTransientSiteFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	flaky := &flakySite{Site: f.e.site}
	f.e.site = flaky
	room, local := f.joinRemoteRoom(t)

	flaky.failures.Store(2)
	f.e.Deliver(ctx, peerB, []protocol.Event{f.remoteEvent(room, 2, adapterv1.EventMessageText, protocol.TextContent{Body: "hello"})})
	f.e.applyStep(ctx)
	f.update(func(tx store.Tx) error {
		r, _ := tx.GetRoom(ctx, room)
		if r.AppliedSeq != 1 || r.ApplyAttempts != 1 || r.ApplyError == "" || !r.ApplyNextAt.After(f.now) {
			t.Errorf("room after transient failure = %+v", r)
		}
		return nil
	})
	// 退避期间不重试。
	if f.e.applyStep(ctx) {
		t.Fatal("applier retried before the backoff expired")
	}
	for range 3 {
		f.now = f.now.Add(time.Second)
		f.e.applyStep(ctx)
	}
	f.update(func(tx store.Tx) error {
		r, _ := tx.GetRoom(ctx, room)
		if r.AppliedSeq != 2 || r.ApplyAttempts != 0 || r.ApplyError != "" {
			t.Errorf("room after recovery = %+v", r)
		}
		return nil
	})
	msgs, err := f.e.site.ListRoomMessages(ctx, local, "", 10)
	if err != nil || len(msgs.Items) != 1 || msgs.Items[0].Seq != 2 {
		t.Fatalf("site messages = %+v, %v", msgs.Items, err)
	}
}

func TestApplyDowngradesAndDeadLetters(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	room, local := f.joinRemoteRoom(t)
	// 模拟本站仅声明 core.text，未启用 ext.sticker。
	f.e.capsMu.Lock()
	f.e.siteCaps = []string{adapterv1.CapabilityCoreText}
	f.e.capsMu.Unlock()

	// 2：本站未启用 ext.sticker → 以回退文本降级为文字消息。
	// 3：未知扩展类型 → 原样写入，由站点按回退文本处理。
	// 4：本站发起、但站点找不到待确认消息的回声 → 死信并跳过。
	// 5：后续消息不受影响。
	orphanEcho := f.remoteEvent(room, 4, adapterv1.EventMessageText, protocol.TextContent{Body: "echo"})
	orphanEcho.ID, orphanEcho.Sender, orphanEcho.TxnID = fedid.NewEventID(self, f.now), "local-user-1@"+self, "no-such-txn"
	resp := f.e.Deliver(ctx, peerB, []protocol.Event{
		f.remoteEvent(room, 2, adapterv1.EventExtSticker, map[string]string{"sticker_id": "s1"}),
		f.remoteEvent(room, 3, "x.com.example.card", map[string]string{"title": "card"}),
		orphanEcho,
		f.remoteEvent(room, 5, adapterv1.EventMessageText, protocol.TextContent{Body: "after"}),
	})
	if len(resp.Accepted) != 4 {
		t.Fatalf("deliver = %+v", resp)
	}
	for f.e.applyStep(ctx) {
	}

	msgs, err := f.e.site.ListRoomMessages(ctx, local, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	bySeq := map[int64]adapterv1.MessageRecord{}
	for _, m := range msgs.Items {
		bySeq[m.Seq] = m
	}
	var sticker adapterv1.TextMessageContent
	_ = json.Unmarshal(bySeq[2].Content, &sticker)
	if bySeq[2].EventType != adapterv1.EventMessageText || sticker.Body != "fallback kizuna.ext.sticker" {
		t.Errorf("sticker not downgraded: %+v", bySeq[2])
	}
	if bySeq[3].EventType != "x.com.example.card" || bySeq[3].FallbackText != "fallback x.com.example.card" {
		t.Errorf("custom extension not passed through: %+v", bySeq[3])
	}
	if _, ok := bySeq[5]; !ok || len(msgs.Items) != 3 {
		t.Errorf("messages after dead letter = %+v", msgs.Items)
	}
	dls, _ := f.e.DeadLetters(ctx, 10)
	if len(dls) != 1 || dls[0].Kind != "apply" || dls[0].Code != "ACK_REJECTED" {
		t.Fatalf("dead letters = %+v", dls)
	}
	f.update(func(tx store.Tx) error {
		r, _ := tx.GetRoom(ctx, room)
		if r.AppliedSeq != 5 {
			t.Errorf("applied seq = %d, want 5", r.AppliedSeq)
		}
		return nil
	})
}

func TestOutboxDeadLettersDoNotBlockLaterEvents(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	payload := mustJSON(adapterv1.TextMessageContent{Body: "hi"})
	events := []adapterv1.OutboxEvent{
		{EventID: "ev-edit", EventType: adapterv1.EventMessageEdit, LocalRoomID: refsite.DefaultRoomID, FederationRoomID: f.room, ActorLocalUserID: "local-user-1", OccurredAt: f.now, Payload: payload, FallbackText: "edit"},
		{EventID: "ev-unfederated", EventType: adapterv1.EventMessageText, LocalRoomID: "not-federated", ActorLocalUserID: "local-user-1", OccurredAt: f.now, Payload: payload, FallbackText: "hi"},
		{EventID: "ev-bad-user", EventType: adapterv1.EventMessageText, LocalRoomID: refsite.DefaultRoomID, FederationRoomID: f.room, ActorLocalUserID: "bad user", OccurredAt: f.now, Payload: payload, FallbackText: "hi"},
		{EventID: "ev-kick", EventType: adapterv1.EventMemberLeave, LocalRoomID: refsite.DefaultRoomID, FederationRoomID: f.room, ActorLocalUserID: "local-user-1", OccurredAt: f.now, Payload: mustJSON(adapterv1.MemberChangePayload{TargetLocalUserID: "someone-else"}), FallbackText: "kick"},
		{EventID: "ev-ok", EventType: adapterv1.EventMessageText, LocalRoomID: refsite.DefaultRoomID, FederationRoomID: f.room, ActorLocalUserID: "local-user-1", TxnID: "t-ok", OccurredAt: f.now, Payload: payload, FallbackText: "hi"},
	}
	if err := f.e.handleLocalEvents(ctx, events); err != nil {
		t.Fatal(err)
	}
	// 重放同一批次：全部按 event_id 去重，不产生新的序号或死信。
	if err := f.e.handleLocalEvents(ctx, events); err != nil {
		t.Fatal(err)
	}
	dls, _ := f.e.DeadLetters(ctx, 10)
	codes := map[string]string{}
	for _, d := range dls {
		codes[d.EventID] = d.Code
	}
	want := map[string]string{
		"ev-edit":        string(adapterv1.ErrorCodeInvalidRequest),
		"ev-unfederated": string(adapterv1.ErrorCodeNotFound),
		"ev-bad-user":    string(adapterv1.ErrorCodeInvalidRequest),
		"ev-kick":        string(adapterv1.ErrorCodeCapabilityUnsupported),
	}
	if len(dls) != len(want) {
		t.Fatalf("dead letters = %+v", dls)
	}
	for id, code := range want {
		if codes[id] != code {
			t.Errorf("dead letter for %s = %q, want %q", id, codes[id], code)
		}
	}
	f.update(func(tx store.Tx) error {
		r, _ := tx.GetRoom(ctx, f.room)
		if r.LastSeq != 1 {
			t.Errorf("valid event after dead letters: last seq = %d, want 1", r.LastSeq)
		}
		return nil
	})
}

func TestRebuildRecoversLostMirrorRoomState(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	room, local := f.joinRemoteRoom(t)
	f.e.Deliver(ctx, peerB, []protocol.Event{
		f.remoteEvent(room, 2, adapterv1.EventMessageText, protocol.TextContent{Body: "one"}),
		f.remoteEvent(room, 3, adapterv1.EventMessageText, protocol.TextContent{Body: "two"}),
	})
	for f.e.applyStep(ctx) {
	}

	// 站点侧还有一个本站持有的联邦房间：边车丢库后它的事件日志无法从站点恢复。
	if _, err := f.e.site.EnableFederation(ctx, refsite.DefaultRoomID, adapterv1.EnableFederationRequest{
		ActorLocalUserID: "local-user-1", FederationRoomID: f.room, Role: adapterv1.FederationRoleOwner, OwnerDomain: self,
	}); err != nil {
		t.Fatal(err)
	}

	// 模拟边车数据库整体丢失（站点数据保留）。
	freshStore(t, f)

	report, err := f.e.RebuildMappings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.RecoveredMirrorRooms != 1 || report.Rooms != 2 || report.Messages != 2 || report.Users != 1 ||
		len(report.OrphanOwnerRooms) != 1 || report.OrphanOwnerRooms[0] != f.room {
		t.Fatalf("rebuild report = %+v", report)
	}
	f.update(func(tx store.Tx) error {
		r, err := tx.GetRoom(ctx, room)
		if err != nil || r.Role != store.RoleMirror || r.LastSeq != 3 || r.AppliedSeq != 3 || !r.BackfillNeeded {
			t.Errorf("recovered room = %+v, %v", r, err)
		}
		if got, _ := tx.GetLocalRoomID(ctx, room); got != local {
			t.Errorf("recovered mapping = %q, want %q", got, local)
		}
		m, err := tx.GetMember(ctx, room, "local-user-1@"+self)
		if err != nil || !m.Active {
			t.Errorf("recovered local member = %+v, %v", m, err)
		}
		return nil
	})
}

// freshStore 把引擎切换到一个全新的空数据库，模拟边车丢库。
func freshStore(t *testing.T, f *fixture) {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f.e.store, f.db = db, db
}
