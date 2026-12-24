package federation

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
	"github.com/VOD-Studio/kizuna/internal/store/sqlite"
)

const (
	self   = "site-a.example"
	peerB  = "site-b.example"
	peerC  = "site-c.example"
	secret = "handler-test-secret-0123456789abcdef"
)

type stubRemote struct{ Remote }

func (stubRemote) Submit(context.Context, string, string, protocol.Event) (protocol.Event, error) {
	return protocol.Event{}, protocol.Errorf(503, protocol.CodeServiceUnavailable, true, "stub")
}

func (stubRemote) Deliver(context.Context, string, []protocol.Event) (protocol.DeliverResponse, error) {
	return protocol.DeliverResponse{}, protocol.Errorf(503, protocol.CodeServiceUnavailable, true, "stub")
}

func (stubRemote) Backfill(context.Context, string, string, int64, int) (protocol.BackfillResponse, error) {
	return protocol.BackfillResponse{}, protocol.Errorf(503, protocol.CodeServiceUnavailable, true, "stub")
}

func (stubRemote) Profile(context.Context, string) (protocol.Profile, error) {
	return protocol.Profile{}, protocol.Errorf(503, protocol.CodeServiceUnavailable, true, "stub")
}

func (stubRemote) SendEphemeral(context.Context, string, protocol.EphemeralEvent) error {
	return protocol.Errorf(503, protocol.CodeServiceUnavailable, true, "stub")
}

func (stubRemote) DMOpen(context.Context, string, protocol.DMOpenRequest) (protocol.DMOpenResponse, error) {
	return protocol.DMOpenResponse{}, protocol.Errorf(503, protocol.CodeServiceUnavailable, true, "stub")
}

type fixture struct {
	t      *testing.T
	e      *Engine
	db     store.Store
	ref    *refsite.Site
	room   string
	now    time.Time
	nextID int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "k.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ref := refsite.New(refsite.Options{Secret: secret})
	srv := httptest.NewServer(ref.Handler())
	t.Cleanup(srv.Close)
	f := &fixture{t: t, db: db, ref: ref, now: time.Now().UTC()}
	f.e = New(Options{
		Domain: self, Peers: []string{peerB, peerC}, Store: db, Site: site.NewClient(srv.URL, secret, 5*time.Second),
		Remote: stubRemote{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return f.now },
		OutboxWait: time.Second, RetryBase: 10 * time.Millisecond, RetryMax: 100 * time.Millisecond,
	})
	f.e.refreshCapabilities(context.Background())

	// 本站持有的房间：本地成员 alice（owner），B 站成员 bob。
	f.room = fedid.NewRoomID(self, f.now)
	f.update(func(tx store.Tx) error {
		if err := tx.InsertRoom(context.Background(), store.Room{ID: f.room, Role: store.RoleOwner, OwnerDomain: self, Kind: "group", Name: "Room", State: store.RoomActive}); err != nil {
			return err
		}
		if err := tx.SetRoomMapping(context.Background(), f.room, refsite.DefaultRoomID); err != nil {
			return err
		}
		if err := tx.UpsertMember(context.Background(), store.Member{RoomID: f.room, UserID: "local-user-1@" + self, Domain: self, Role: "owner", Active: true}); err != nil {
			return err
		}
		return nil
	})
	return f
}

func (f *fixture) update(fn func(tx store.Tx) error) {
	f.t.Helper()
	if err := f.db.Update(context.Background(), fn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) event(origin, sender, typ string, content any) protocol.Event {
	f.nextID++
	return protocol.Event{
		ID: fedid.NewEventID(origin, f.now), Type: typ, Room: f.room, Sender: sender, OriginTS: f.now.UnixMilli(),
		TxnID: "txn-" + string(rune('a'+f.nextID)), Content: mustJSON(content), FallbackText: "text",
	}
}

func wantCode(t *testing.T, name string, err *protocol.Error, code string) {
	t.Helper()
	if err == nil || err.Code != code {
		t.Errorf("%s: err = %v, want %s", name, err, code)
	}
}

func TestSubmitAuthorizationAndInvites(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice, bob, carol := "local-user-1@"+self, "bob@"+peerB, "carol@"+peerC
	text := protocol.TextContent{Body: "hi"}

	// 本站用户邀请 B 站的 bob：在持有方直接定序（模拟本地发件箱路径）。
	inviteBob := f.event(self, alice, adapterv1.EventRoomInvite, protocol.InviteContent{Target: bob})
	var invited protocol.Event
	f.update(func(tx store.Tx) error {
		room, _ := tx.GetRoom(ctx, f.room)
		var err error
		invited, _, err = f.e.sequence(ctx, tx, room, inviteBob, f.now)
		return err
	})
	var c protocol.InviteContent
	_ = json.Unmarshal(invited.Content, &c)
	if invited.Seq != 1 || c.Room.Name != "Room" || len(c.Members) != 2 || c.Role != "member" {
		t.Fatalf("invite not completed by owner: seq=%d content=%+v", invited.Seq, c)
	}
	f.update(func(tx store.Tx) error {
		rs, err := tx.GetRoomServer(ctx, f.room, peerB)
		if err != nil || rs.SinceSeq != 1 || rs.DeliveredSeq != 0 || rs.UntilSeq != 0 {
			t.Errorf("window for B = %+v, %v", rs, err)
		}
		return nil
	})

	// 提交约束。
	_, perr := f.e.Submit(ctx, peerB, "other@"+self, f.event(peerB, bob, adapterv1.EventMessageText, text))
	wantCode(t, "path/room mismatch", perr, protocol.CodeInvalidRequest)
	_, perr = f.e.Submit(ctx, peerC, f.room, f.event(peerB, bob, adapterv1.EventMessageText, text))
	wantCode(t, "submitting for another server's user", perr, protocol.CodePermissionDenied)
	_, perr = f.e.Submit(ctx, peerC, f.room, f.event(peerC, carol, adapterv1.EventMessageText, text))
	wantCode(t, "non-member", perr, protocol.CodeSenderNotMember)
	_, perr = f.e.Submit(ctx, peerC, f.room, f.event(peerC, carol, adapterv1.EventMemberJoin, protocol.MemberContent{Target: carol}))
	wantCode(t, "remote self-join", perr, protocol.CodePermissionDenied)
	edit := f.event(peerB, bob, adapterv1.EventMessageEdit, text)
	_, perr = f.e.Submit(ctx, peerB, f.room, edit)
	wantCode(t, "unsupported control type", perr, protocol.CodeInvalidRequest)
	noFallback := f.event(peerB, bob, adapterv1.EventMessageText, text)
	noFallback.FallbackText = ""
	_, perr = f.e.Submit(ctx, peerB, f.room, noFallback)
	wantCode(t, "missing fallback", perr, protocol.CodeMissingFallbackText)
	unknown := f.event(peerB, bob, adapterv1.EventMessageText, text)
	unknown.Room = fedid.NewRoomID(self, f.now)
	_, perr = f.e.Submit(ctx, peerB, unknown.Room, unknown)
	wantCode(t, "unknown room", perr, protocol.CodeRoomNotFound)

	// 成员 bob 的消息被定序；同一事务 ID 重复提交返回同一序号。
	msg := f.event(peerB, bob, adapterv1.EventMessageText, text)
	first, perr := f.e.Submit(ctx, peerB, f.room, msg)
	if perr != nil || first.Seq != 2 {
		t.Fatalf("member submit = %+v, %v", first, perr)
	}
	retry := msg
	retry.ID = fedid.NewEventID(peerB, f.now)
	again, perr := f.e.Submit(ctx, peerB, f.room, retry)
	if perr != nil || again.Seq != 2 || again.ID != msg.ID {
		t.Fatalf("resubmit with same txn = %+v, %v", again, perr)
	}

	// 禁言中的成员不能发言，但可以离开。
	until := f.now.Add(time.Hour)
	f.update(func(tx store.Tx) error {
		m, _ := tx.GetMember(ctx, f.room, bob)
		m.Muted, m.MutedUntil = true, &until
		return tx.UpsertMember(ctx, m)
	})
	_, perr = f.e.Submit(ctx, peerB, f.room, f.event(peerB, bob, adapterv1.EventMessageText, text))
	wantCode(t, "muted", perr, protocol.CodeSenderMuted)

	// 远端成员可以邀请第三方服务器的用户（ADR-0007），为其开启可见窗口。
	f.update(func(tx store.Tx) error {
		m, _ := tx.GetMember(ctx, f.room, bob)
		m.Muted, m.MutedUntil = false, nil
		return tx.UpsertMember(ctx, m)
	})
	inv, perr := f.e.Submit(ctx, peerB, f.room, f.event(peerB, bob, adapterv1.EventRoomInvite, protocol.InviteContent{Target: carol}))
	if perr != nil || inv.Seq != 3 {
		t.Fatalf("remote invite = %+v, %v", inv, perr)
	}
	_, perr = f.e.Submit(ctx, peerB, f.room, f.event(peerB, bob, adapterv1.EventRoomInvite, protocol.InviteContent{Target: carol}))
	wantCode(t, "invite existing member", perr, protocol.CodePermissionDenied)
	_, perr = f.e.Submit(ctx, peerB, f.room, f.event(peerB, bob, adapterv1.EventRoomInvite, protocol.InviteContent{Target: "zed@site-z.example"}))
	wantCode(t, "invite a user of a server outside the allowlist", perr, protocol.CodePermissionDenied)

	// bob 离开：B 是该服务器最后一个成员，窗口在离开事件处关闭。
	leave, perr := f.e.Submit(ctx, peerB, f.room, f.event(peerB, bob, adapterv1.EventMemberLeave, protocol.MemberContent{Target: bob}))
	if perr != nil || leave.Seq != 4 {
		t.Fatalf("leave = %+v, %v", leave, perr)
	}
	_, perr = f.e.Submit(ctx, peerB, f.room, f.event(peerB, bob, adapterv1.EventMessageText, text))
	wantCode(t, "message after leaving", perr, protocol.CodeSenderNotMember)
	_, perr = f.e.Submit(ctx, peerC, f.room, f.event(peerC, carol, adapterv1.EventMemberLeave, protocol.MemberContent{Target: "dave@" + peerC}))
	wantCode(t, "leave on behalf of another user", perr, protocol.CodePermissionDenied)

	// 补发：窗口裁剪与非参与方拒绝。
	resp, perr := f.e.Backfill(ctx, peerB, f.room, 0, 100)
	if perr != nil || len(resp.Events) != 4 || resp.Events[0].Seq != 1 || resp.Events[3].Seq != 4 || resp.HasMore {
		t.Fatalf("B backfill = %+v, %v", resp, perr)
	}
	if _, err := f.e.Submit(ctx, peerC, f.room, f.event(peerC, carol, adapterv1.EventMessageText, text)); err != nil {
		t.Fatalf("carol message: %v", err)
	}
	resp, _ = f.e.Backfill(ctx, peerB, f.room, 0, 100)
	if len(resp.Events) != 4 {
		t.Fatalf("B saw %d events after its window closed, want 4", len(resp.Events))
	}
	resp, perr = f.e.Backfill(ctx, peerC, f.room, 0, 1)
	if perr != nil || len(resp.Events) != 1 || resp.Events[0].Seq != 3 || !resp.HasMore {
		t.Fatalf("C backfill clamps to its join point: %+v, %v", resp, perr)
	}
	_, perr = f.e.Backfill(ctx, "site-d.example", f.room, 0, 10)
	wantCode(t, "non-participant backfill", perr, protocol.CodePermissionDenied)
	_, perr = f.e.Backfill(ctx, peerB, fedid.NewRoomID(self, f.now), 0, 10)
	wantCode(t, "unknown room backfill", perr, protocol.CodeRoomNotFound)
}

func TestDeliverJoinPointsGapsAndTombstones(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	remoteRoom := fedid.NewRoomID(peerB, f.now)
	ev := func(seq int64, typ string, content any) protocol.Event {
		e := f.event(peerB, "owner@"+peerB, typ, content)
		e.Room, e.Seq = remoteRoom, seq
		return e
	}
	text := protocol.TextContent{Body: "hi"}

	resp := f.e.Deliver(ctx, peerB, []protocol.Event{ev(3, adapterv1.EventMessageText, text)})
	if len(resp.Rejected) != 1 || resp.Rejected[0].Code != protocol.CodeRoomNotFound {
		t.Fatalf("unknown room without invite: %+v", resp)
	}
	// 冒用本站域名的未知房间一律拒绝，即使携带发给本站用户的邀请。
	forged := ev(3, adapterv1.EventRoomInvite, protocol.InviteContent{Target: "local-user-1@" + self, Role: "member", Members: []protocol.MemberEntry{}})
	forged.Room = fedid.NewRoomID(self, f.now)
	resp = f.e.Deliver(ctx, peerB, []protocol.Event{forged})
	if len(resp.Rejected) != 1 || resp.Rejected[0].Code != protocol.CodePermissionDenied {
		t.Fatalf("unknown room bearing this server's domain: %+v", resp)
	}

	// 发给本站用户的邀请建立镜像房间，加入点之前的事件不可见。
	invite := ev(5, adapterv1.EventRoomInvite, protocol.InviteContent{
		Target: "local-user-1@" + self, Role: "member", Room: protocol.RoomInfo{Name: "Remote", Kind: "group"},
		Members: []protocol.MemberEntry{{User: "owner@" + peerB, Role: "owner"}, {User: "local-user-1@" + self, Role: "member"}},
	})
	resp = f.e.Deliver(ctx, peerB, []protocol.Event{invite, ev(7, adapterv1.EventMessageText, text)})
	if len(resp.Accepted) != 2 {
		t.Fatalf("invite + out-of-order message: %+v", resp)
	}
	// 其他服务器自称持有该房间：新事件既不确认也不拒绝，已存储的同一事件直接确认。
	resp = f.e.Deliver(ctx, peerC, []protocol.Event{invite, ev(6, adapterv1.EventMessageText, text)})
	if len(resp.Accepted) != 1 || resp.Accepted[0] != invite.ID || len(resp.Rejected) != 0 {
		t.Fatalf("events from a server that is not the recorded owner: %+v", resp)
	}
	f.update(func(tx store.Tx) error {
		r, err := tx.GetRoom(ctx, remoteRoom)
		if err != nil || r.Role != store.RoleMirror || r.BaseSeq != 4 || r.LastSeq != 5 || !r.BackfillNeeded || r.Name != "Remote" {
			t.Errorf("mirror room = %+v, %v", r, err)
		}
		owner, err := tx.GetMember(ctx, remoteRoom, "owner@"+peerB)
		if err != nil || !owner.Active || owner.Role != "owner" {
			t.Errorf("snapshot member = %+v, %v", owner, err)
		}
		return nil
	})

	// 非法事件占位，序号连续推进；冲突事件被拒绝。
	bad := ev(6, adapterv1.EventMessageText, text)
	bad.FallbackText = ""
	resp = f.e.Deliver(ctx, peerB, []protocol.Event{bad})
	if len(resp.Rejected) != 1 || resp.Rejected[0].Code != protocol.CodeMissingFallbackText {
		t.Fatalf("invalid event: %+v", resp)
	}
	f.update(func(tx store.Tx) error {
		r, _ := tx.GetRoom(ctx, remoteRoom)
		if r.LastSeq != 7 {
			t.Errorf("contiguous seq after tombstone = %d, want 7", r.LastSeq)
		}
		return nil
	})
	resp = f.e.Deliver(ctx, peerB, []protocol.Event{ev(7, adapterv1.EventMessageText, text)})
	if len(resp.Rejected) != 1 {
		t.Fatalf("conflicting event at seq 7 accepted: %+v", resp)
	}
	resp = f.e.Deliver(ctx, peerB, []protocol.Event{ev(2, adapterv1.EventMessageText, text)})
	if len(resp.Accepted) != 1 {
		t.Fatalf("pre-join event must be acknowledged and ignored: %+v", resp)
	}
}

func TestProfileAuthorization(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	alice := "local-user-1@" + self

	_, perr := f.e.Profile(ctx, peerB, alice)
	wantCode(t, "no shared room", perr, protocol.CodePermissionDenied)
	f.update(func(tx store.Tx) error {
		return tx.UpsertRoomServer(ctx, store.RoomServer{RoomID: f.room, Server: peerB, SinceSeq: 1})
	})
	p, perr := f.e.Profile(ctx, peerB, alice)
	if perr != nil || p.DisplayName != "Site Local User" || p.FederationID != alice {
		t.Fatalf("profile = %+v, %v", p, perr)
	}
	_, perr = f.e.Profile(ctx, peerB, "someone@"+peerC)
	wantCode(t, "foreign user", perr, protocol.CodeUserNotFound)
	_, perr = f.e.Profile(ctx, peerB, "not a user")
	wantCode(t, "malformed user", perr, protocol.CodeUserNotFound)
}
