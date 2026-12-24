package federation

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// spyRemote 记录所有出站 S2S 请求，供隐私门禁与瞬态通道抓包级断言使用。
type spyRemote struct {
	Remote
	mu         sync.Mutex
	submits    []protocol.Event
	delivers   []protocol.Event
	ephemerals []protocol.EphemeralEvent
	dmOpens    []protocol.DMOpenRequest
	dmAllow    bool
}

func (s *spyRemote) Submit(_ context.Context, _, _ string, ev protocol.Event) (protocol.Event, error) {
	s.mu.Lock()
	s.submits = append(s.submits, ev)
	s.mu.Unlock()
	ev.Seq = 99
	return ev, nil
}

func (s *spyRemote) SubmitBatch(_ context.Context, _ string, events []protocol.Event) (protocol.SubmitBatchResponse, error) {
	s.mu.Lock()
	s.submits = append(s.submits, events...)
	s.mu.Unlock()
	var resp protocol.SubmitBatchResponse
	for _, ev := range events {
		ev.Seq = 99
		resp.Results = append(resp.Results, protocol.SubmitResult{ID: ev.ID, Event: &ev})
	}
	return resp, nil
}

func (s *spyRemote) Deliver(_ context.Context, _ string, events []protocol.Event) (protocol.DeliverResponse, error) {
	s.mu.Lock()
	s.delivers = append(s.delivers, events...)
	s.mu.Unlock()
	resp := protocol.DeliverResponse{}
	for _, e := range events {
		resp.Accepted = append(resp.Accepted, e.ID)
	}
	return resp, nil
}

func (s *spyRemote) Backfill(context.Context, string, string, int64, int) (protocol.BackfillResponse, error) {
	return protocol.BackfillResponse{}, nil
}

func (s *spyRemote) Profile(_ context.Context, user string) (protocol.Profile, error) {
	return protocol.Profile{FederationID: user, DisplayName: "Remote"}, nil
}

func (s *spyRemote) SendEphemeral(_ context.Context, _ string, ev protocol.EphemeralEvent) error {
	s.mu.Lock()
	s.ephemerals = append(s.ephemerals, ev)
	s.mu.Unlock()
	return nil
}

func (s *spyRemote) DMOpen(_ context.Context, _ string, req protocol.DMOpenRequest) (protocol.DMOpenResponse, error) {
	s.mu.Lock()
	s.dmOpens = append(s.dmOpens, req)
	allow := s.dmAllow
	s.mu.Unlock()
	if !allow {
		return protocol.DMOpenResponse{}, protocol.Errorf(http.StatusForbidden, protocol.CodeDMForbidden, false, "disabled")
	}
	return protocol.DMOpenResponse{Allowed: true}, nil
}

func TestPrivacyGatingSuppressesOutboundReadAndPresence(t *testing.T) {
	f := newFixture(t)
	spy := &spyRemote{dmAllow: true}
	f.e.remote = spy
	ctx := context.Background()

	// 邀请 peerB 成员进入房间，使 peerB 成为活跃对端。
	if _, perr := f.e.Submit(ctx, peerB, f.room, f.event(peerB, "bob@"+peerB, adapterv1.EventMessageText, adapterv1.TextMessageContent{Body: "x"})); perr == nil {
		t.Fatal("non-member submit should fail")
	}
	f.update(func(tx store.Tx) error {
		if err := tx.UpsertMember(ctx, store.Member{RoomID: f.room, UserID: "bob@" + peerB, Domain: peerB, Role: "member", Active: true, SinceSeq: 1, UpdatedSeq: 1}); err != nil {
			return err
		}
		return tx.UpsertRoomServer(ctx, store.RoomServer{RoomID: f.room, Server: peerB, SinceSeq: 1, DeliveredSeq: 0})
	})

	// 关闭本地用户的已读回执与在线状态共享。
	if err := f.ref.SetUserPrivacy(refsite.DefaultLocalUserID, adapterv1.UserPrivacySettings{
		AllowFederatedDM:  true,
		ShareReadReceipts: false,
		SharePresence:     false,
	}); err != nil {
		t.Fatal(err)
	}

	// 触发已读水位与在线状态出站事件。
	if err := f.e.handleLocalEvents(ctx, []adapterv1.OutboxEvent{
		{
			EventID:          "ev-read-off",
			EventType:        adapterv1.EventReadAdvance,
			LocalRoomID:      refsite.DefaultRoomID,
			FederationRoomID: f.room,
			ActorLocalUserID: refsite.DefaultLocalUserID,
			OccurredAt:       f.now,
			Payload:          mustJSON(adapterv1.ReadAdvancePayload{LastReadSeq: 5}),
			FallbackText:     "read",
		},
		{
			EventID:          "ev-presence-off",
			EventType:        adapterv1.EventEphemeralPresence,
			ActorLocalUserID: refsite.DefaultLocalUserID,
			OccurredAt:       f.now,
			Payload:          mustJSON(adapterv1.EphemeralOutboxPayload{Active: true, TTLMS: 30000}),
			FallbackText:     "presence",
		},
	}); err != nil {
		t.Fatal(err)
	}
	f.e.deliverStep(ctx, peerB, newPipeline())
	f.e.peerWG.Wait()

	if len(spy.delivers) != 0 || len(spy.submits) != 0 || len(spy.ephemerals) != 0 {
		t.Fatalf("privacy-disabled events leaked outbound: delivers=%d submits=%d ephemerals=%d",
			len(spy.delivers), len(spy.submits), len(spy.ephemerals))
	}

	// 开启在线状态共享后，发出 presence 且负载绝不含 last_seen/offline_at 等离线时间字段。
	if err := f.ref.SetUserPrivacy(refsite.DefaultLocalUserID, adapterv1.UserPrivacySettings{
		AllowFederatedDM:  true,
		ShareReadReceipts: true,
		SharePresence:     true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.e.SendLocalEphemeral(ctx, "", "", refsite.DefaultLocalUserID, adapterv1.EphemeralKindPresence, false, 10000); err != nil {
		t.Fatal(err)
	}
	if len(spy.ephemerals) != 1 {
		t.Fatalf("expected 1 presence ephemeral, got %d", len(spy.ephemerals))
	}
	raw := string(spy.ephemerals[0].Content)
	if strings.Contains(raw, "last_seen") || strings.Contains(raw, "offline") {
		t.Fatalf("presence leaked offline timestamp field: %s", raw)
	}
}

func TestOwnerAuthoritativePollTallyAndClose(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.update(func(tx store.Tx) error {
		return tx.UpsertMember(ctx, store.Member{RoomID: f.room, UserID: "bob@" + peerB, Domain: peerB, Role: "member", Active: true, SinceSeq: 1, UpdatedSeq: 1})
	})

	// 持有方创建单选投票。
	pollEv := protocol.Event{
		ID: fedid.NewEventID(self, f.now), Type: adapterv1.EventExtPollCreate, Room: f.room,
		Sender: "local-user-1@" + self, OriginTS: f.now.UnixMilli(), TxnID: "txn-poll-1",
		Content: mustJSON(adapterv1.PollCreateContent{
			Question:    "晚餐吃什么",
			Options:     []adapterv1.PollOption{{ID: "a", Text: "火锅"}, {ID: "b", Text: "烧烤"}},
			MultiSelect: false,
		}),
		FallbackText: "[投票] 晚餐吃什么",
	}
	var created protocol.Event
	f.update(func(tx store.Tx) error {
		room, _ := tx.GetRoom(ctx, f.room)
		var err error
		created, _, err = f.e.sequence(ctx, tx, room, pollEv, f.now)
		return err
	})

	// 镜像方提交多选（违反单选限制）被拒绝。
	badVote := f.event(peerB, "bob@"+peerB, adapterv1.EventExtPollVote, adapterv1.PollVoteContent{
		PollFederationID: created.ID,
		OptionIDs:        []string{"a", "b"},
	})
	if _, perr := f.e.Submit(ctx, peerB, f.room, badVote); perr == nil || perr.Code != protocol.CodeInvalidRequest {
		t.Fatalf("multi-option on single-choice poll = %v, want INVALID_REQUEST", perr)
	}

	// 镜像方合法投票，持有方定序后附带权威计票 tally。
	goodVote := f.event(peerB, "bob@"+peerB, adapterv1.EventExtPollVote, adapterv1.PollVoteContent{
		PollFederationID: created.ID,
		OptionIDs:        []string{"a"},
	})
	seqVote, perr := f.e.Submit(ctx, peerB, f.room, goodVote)
	if perr != nil {
		t.Fatalf("good vote failed: %v", perr)
	}
	var vc adapterv1.PollVoteContent
	if err := json.Unmarshal(seqVote.Content, &vc); err != nil {
		t.Fatal(err)
	}
	if vc.TotalVoters != 1 || len(vc.Tally) != 2 || vc.Tally[0].Votes != 1 || vc.Tally[1].Votes != 0 {
		t.Fatalf("unexpected authoritative tally: %+v", vc)
	}
	// 镜像方不得创建或关闭投票（房间归属制：仅持有方创建与截止）。
	badCreate := f.event(peerB, "bob@"+peerB, adapterv1.EventExtPollCreate, adapterv1.PollCreateContent{
		Question: "mirror poll",
		Options:  []adapterv1.PollOption{{ID: "x", Text: "X"}, {ID: "y", Text: "Y"}},
	})
	if _, perr := f.e.Submit(ctx, peerB, f.room, badCreate); perr == nil || perr.Code != protocol.CodeInvalidRequest {
		t.Fatalf("mirror poll create = %v, want INVALID_REQUEST", perr)
	}
	badClose := f.event(peerB, "bob@"+peerB, adapterv1.EventExtPollClose, adapterv1.PollCloseContent{PollFederationID: created.ID})
	if _, perr := f.e.Submit(ctx, peerB, f.room, badClose); perr == nil || perr.Code != protocol.CodeInvalidRequest {
		t.Fatalf("mirror poll close = %v, want INVALID_REQUEST", perr)
	}

	// 房主关闭投票，后续投票被拒绝。
	f.update(func(tx store.Tx) error {
		room, _ := tx.GetRoom(ctx, f.room)
		_, _, err := f.e.sequence(ctx, tx, room, protocol.Event{
			ID: fedid.NewEventID(self, f.now), Type: adapterv1.EventExtPollClose, Room: f.room,
			Sender: "local-user-1@" + self, OriginTS: f.now.UnixMilli(),
			Content:      mustJSON(adapterv1.PollCloseContent{PollFederationID: created.ID}),
			FallbackText: "关闭投票",
		}, f.now)
		return err
	})
	lateVote := f.event(peerB, "bob@"+peerB, adapterv1.EventExtPollVote, adapterv1.PollVoteContent{
		PollFederationID: created.ID,
		OptionIDs:        []string{"b"},
	})
	if _, perr := f.e.Submit(ctx, peerB, f.room, lateVote); perr == nil || perr.Status != http.StatusConflict {
		t.Fatalf("vote after close = %v, want 409", perr)
	}

	// 带 closes_at 的投票到达截止时间后，由持有方后台维护任务自动截止并定序结果。
	closesAt := f.now.Add(5 * time.Minute)
	timedPollEv := protocol.Event{
		ID: fedid.NewEventID(self, f.now), Type: adapterv1.EventExtPollCreate, Room: f.room,
		Sender: "local-user-1@" + self, OriginTS: f.now.UnixMilli(), TxnID: "txn-poll-timed",
		Content: mustJSON(adapterv1.PollCreateContent{
			Question:    "定时投票",
			Options:     []adapterv1.PollOption{{ID: "yes", Text: "是"}, {ID: "no", Text: "否"}},
			MultiSelect: false,
			ClosesAt:    &closesAt,
		}),
		FallbackText: "[投票] 定时投票",
	}
	var timed protocol.Event
	f.update(func(tx store.Tx) error {
		room, _ := tx.GetRoom(ctx, f.room)
		var err error
		timed, _, err = f.e.sequence(ctx, tx, room, timedPollEv, f.now)
		return err
	})
	if n := f.e.closeExpiredPollsStep(ctx); n != 0 {
		t.Fatalf("poll closed prematurely: %d", n)
	}
	f.now = closesAt.Add(time.Second)
	if n := f.e.closeExpiredPollsStep(ctx); n != 1 {
		t.Fatalf("expected 1 expired poll auto-closed, got %d", n)
	}
	pState, _, _, err := f.e.PollState(ctx, timed.ID)
	if err != nil || !pState.Closed {
		t.Fatalf("auto-closed poll state = %+v %v", pState, err)
	}
}

func TestDeadLetterReplayAndServerBlockBackfill(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	room, _ := f.joinRemoteRoom(t)

	// 屏蔽服务器后，解除屏蔽必须将镜像房间标记为 BackfillNeeded。
	if err := f.e.AddBlock(ctx, store.BlockKindServer, peerB, "maintenance"); err != nil {
		t.Fatal(err)
	}
	if err := f.e.RemoveBlock(ctx, store.BlockKindServer, peerB); err != nil {
		t.Fatal(err)
	}
	f.update(func(tx store.Tx) error {
		r, err := tx.GetRoom(ctx, room)
		if err != nil {
			return err
		}
		if !r.BackfillNeeded {
			t.Fatal("unblocking peer server did not trigger mirror room backfill")
		}
		return nil
	})

	// 死信重放：submit 类死信重放后重新进入 submit_queue 且死信条目被清理。
	ev := protocol.Event{
		ID: fedid.NewEventID(self, f.now), Type: adapterv1.EventMessageText, Room: room,
		Sender: "local-user-1@" + self, OriginTS: f.now.UnixMilli(),
		Content: mustJSON(adapterv1.TextMessageContent{Body: "retry me"}), FallbackText: "retry me",
	}
	f.update(func(tx store.Tx) error {
		return tx.AddDeadLetter(ctx, store.DeadLetter{
			Kind: "submit", RoomID: room, EventID: ev.ID, Peer: peerB, Code: "TEMP", Message: "failed", Body: ev.Marshal(), CreatedAt: f.now,
		})
	})
	dls, err := f.e.DeadLetters(ctx, 10)
	if err != nil || len(dls) != 1 {
		t.Fatalf("dead letters = %+v %v", dls, err)
	}
	if err := f.e.ReplayDeadLetter(ctx, dls[0].ID); err != nil {
		t.Fatalf("ReplayDeadLetter: %v", err)
	}
	dlsAfter, _ := f.e.DeadLetters(ctx, 10)
	if len(dlsAfter) != 0 {
		t.Fatalf("dead letter not removed after replay: %+v", dlsAfter)
	}
	f.update(func(tx store.Tx) error {
		n, err := tx.CountSubmits(ctx)
		if err != nil || n != 1 {
			t.Fatalf("submit queue count after replay = %d %v, want 1", n, err)
		}
		return nil
	})
}

func TestPrometheusMetricsOutput(t *testing.T) {
	m := NewMetrics()
	m.ObserveDelivery(20*time.Millisecond, true)
	m.ObserveDelivery(150*time.Millisecond, false)
	m.ObserveSubmit(true)
	m.ObserveBlocked("server")
	m.ObserveMedia("hit")

	var b strings.Builder
	m.WritePrometheus(&b, Stats{OwnedRooms: 2, MirrorRooms: 1, PendingSubmits: 3, UnappliedEvents: 4, UndeliveredEvents: 5, DeadLetters: 1})
	out := b.String()
	for _, want := range []string{
		"kizuna_submit_queue_depth 3",
		"kizuna_undelivered_events 5",
		"kizuna_unapplied_events 4",
		"kizuna_dead_letters_total 1",
		`kizuna_deliveries_total{result="success"} 1`,
		`kizuna_deliveries_total{result="error"} 1`,
		`kizuna_blocked_events_total{kind="server"} 1`,
		`kizuna_media_proxy_requests_total{result="hit"} 1`,
		`kizuna_delivery_duration_seconds_count 2`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q:\n%s", want, out)
		}
	}
}
