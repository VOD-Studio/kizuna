package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/VOD-Studio/kizuna/internal/store"
)

func openTest(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kizuna.db")
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestMigrationsAreIdempotentAndPragmasApplied(t *testing.T) {
	db, path := openTest(t)
	must(t, db.Close())
	db2, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	var mode string
	must(t, db2.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode))
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	var sync int
	must(t, db2.db.QueryRow(`PRAGMA synchronous`).Scan(&sync))
	if sync != 2 {
		t.Fatalf("synchronous = %d, want 2 (FULL)", sync)
	}
	var versions int
	must(t, db2.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&versions))
	files, err := migrationFS.ReadDir("migrations")
	must(t, err)
	if versions != len(files) {
		t.Fatalf("schema_migrations rows = %d, want %d", versions, len(files))
	}
}

func TestRoomsEventsAndMembers(t *testing.T) {
	db, _ := openTest(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	must(t, db.Update(ctx, func(tx store.Tx) error {
		if err := tx.InsertRoom(ctx, store.Room{ID: "R@a", Role: store.RoleOwner, OwnerDomain: "a", Kind: "group", Name: "n", State: store.RoomActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		if err := tx.InsertRoom(ctx, store.Room{ID: "R@a", Role: store.RoleOwner, OwnerDomain: "a", Kind: "group", Name: "n", State: store.RoomActive}); !errors.Is(err, store.ErrConflict) {
			t.Errorf("duplicate room insert err = %v", err)
		}
		r, err := tx.GetRoom(ctx, "R@a")
		if err != nil {
			return err
		}
		r.LastSeq, r.ApplyNextAt = 3, now.Add(time.Hour)
		if err := tx.UpdateRoom(ctx, r); err != nil {
			return err
		}
		if _, err := tx.GetRoom(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("missing room err = %v", err)
		}
		for seq := int64(1); seq <= 3; seq++ {
			ins, err := tx.InsertEvent(ctx, store.Event{RoomID: "R@a", Seq: seq, ID: string(rune('a'+seq)) + "@a", Sender: "u@a", TxnID: "t" + string(rune('0'+seq)), Type: "kizuna.message.text", Body: []byte(`{}`)}, now)
			if err != nil || !ins {
				t.Fatalf("insert seq %d = %v %v", seq, ins, err)
			}
		}
		if ins, err := tx.InsertEvent(ctx, store.Event{RoomID: "R@a", Seq: 1, ID: "b@a", Sender: "u@a", TxnID: "t1", Type: "kizuna.message.text", Body: []byte(`{}`)}, now); err != nil || ins {
			t.Errorf("identical re-insert = %v %v, want false nil", ins, err)
		}
		if _, err := tx.InsertEvent(ctx, store.Event{RoomID: "R@a", Seq: 1, ID: "other@a", Sender: "u@a", Type: "x", Body: []byte(`{}`)}, now); !errors.Is(err, store.ErrConflict) {
			t.Errorf("conflicting seq err = %v", err)
		}
		if _, err := tx.InsertEvent(ctx, store.Event{RoomID: "R@a", Seq: 9, ID: "b@a", Sender: "u@a", Type: "x", Body: []byte(`{}`)}, now); !errors.Is(err, store.ErrConflict) {
			t.Errorf("event id at another seq err = %v", err)
		}
		e, err := tx.GetEventByTxn(ctx, "R@a", "u@a", "t2")
		if err != nil || e.Seq != 2 {
			t.Errorf("GetEventByTxn = %+v %v", e, err)
		}
		list, err := tx.ListEvents(ctx, "R@a", 1, 3, 10)
		if err != nil || len(list) != 2 || list[0].Seq != 2 || list[1].Seq != 3 {
			t.Errorf("ListEvents = %+v %v", list, err)
		}
		if maxSeq, err := tx.MaxStoredSeq(ctx, "R@a"); err != nil || maxSeq != 3 {
			t.Errorf("MaxStoredSeq = %d %v", maxSeq, err)
		}
		return nil
	}))

	must(t, db.View(ctx, func(tx store.Tx) error {
		r, err := tx.GetRoom(ctx, "R@a")
		if err != nil {
			return err
		}
		if r.LastSeq != 3 || !r.ApplyNextAt.Equal(now.Add(time.Hour)) || !r.CreatedAt.Equal(now) {
			t.Errorf("room round trip = %+v", r)
		}
		due, err := tx.ListRoomsToApply(ctx, now)
		if err != nil || len(due) != 0 {
			t.Errorf("room in backoff listed as due: %+v %v", due, err)
		}
		due, err = tx.ListRoomsToApply(ctx, now.Add(2*time.Hour))
		if err != nil || len(due) != 1 {
			t.Errorf("due rooms after backoff = %+v %v", due, err)
		}
		return nil
	}))

	// 违反 applied_seq <= last_seq 的写入必须被数据库拒绝。
	err := db.Update(ctx, func(tx store.Tx) error {
		r, _ := tx.GetRoom(ctx, "R@a")
		r.AppliedSeq = 99
		return tx.UpdateRoom(ctx, r)
	})
	if err == nil {
		t.Fatal("applied_seq > last_seq accepted")
	}

	must(t, db.Update(ctx, func(tx store.Tx) error {
		until := now.Add(time.Minute)
		for _, m := range []store.Member{
			{RoomID: "R@a", UserID: "alice@a", Domain: "a", Role: "owner", Active: true},
			{RoomID: "R@a", UserID: "bob@b", Domain: "b", Role: "member", Active: true, Muted: true, MutedUntil: &until, SinceSeq: 2, UpdatedSeq: 2},
		} {
			if err := tx.UpsertMember(ctx, m); err != nil {
				return err
			}
		}
		bob, err := tx.GetMember(ctx, "R@a", "bob@b")
		if err != nil || !bob.Muted || bob.MutedUntil == nil || !bob.MutedUntil.Equal(until) {
			t.Errorf("bob = %+v %v", bob, err)
		}
		if ok, err := tx.UserSharesRoomWith(ctx, "alice@a", "b"); err != nil || !ok {
			t.Errorf("alice shares with b = %v %v", ok, err)
		}
		if ok, err := tx.UserSharesRoomWith(ctx, "alice@a", "c"); err != nil || ok {
			t.Errorf("alice shares with c = %v %v", ok, err)
		}
		bob.Active = false
		if err := tx.UpsertMember(ctx, bob); err != nil {
			return err
		}
		if ok, _ := tx.UserSharesRoomWith(ctx, "alice@a", "b"); ok {
			t.Error("inactive member still grants sharing")
		}
		active, err := tx.ListMembers(ctx, "R@a", true)
		if err != nil || len(active) != 1 {
			t.Errorf("active members = %+v %v", active, err)
		}
		return nil
	}))
}

func TestDeliveriesSubmitQueueAndSecurity(t *testing.T) {
	db, path := openTest(t)
	ctx := context.Background()
	now := time.Now().UTC()

	must(t, db.Update(ctx, func(tx store.Tx) error {
		if err := tx.InsertRoom(ctx, store.Room{ID: "R@a", Role: store.RoleOwner, OwnerDomain: "a", Kind: "group", Name: "n", State: store.RoomActive, LastSeq: 10}); err != nil {
			return err
		}
		for _, rs := range []store.RoomServer{
			{RoomID: "R@a", Server: "b", SinceSeq: 3, DeliveredSeq: 4},
			{RoomID: "R@a", Server: "c", SinceSeq: 1, UntilSeq: 6, DeliveredSeq: 6},
			{RoomID: "R@a", Server: "d", SinceSeq: 1, UntilSeq: 8, DeliveredSeq: 2},
		} {
			if err := tx.UpsertRoomServer(ctx, rs); err != nil {
				return err
			}
		}
		due, err := tx.ListDueDeliveries(ctx, "b", now)
		if err != nil || len(due) != 1 || due[0].EndSeq != 10 {
			t.Errorf("b due = %+v %v", due, err)
		}
		if due, _ := tx.ListDueDeliveries(ctx, "c", now); len(due) != 0 {
			t.Errorf("closed window fully delivered still due: %+v", due)
		}
		if due, _ := tx.ListDueDeliveries(ctx, "d", now); len(due) != 1 || due[0].EndSeq != 8 {
			t.Errorf("d due = %+v (want end 8)", due)
		}

		for i, id := range []string{"e1@b", "e2@b"} {
			if err := tx.EnqueueSubmit(ctx, store.SubmitItem{RoomID: "X@c", Owner: "c", EventID: id, Body: []byte(`{}`), CreatedAt: now.Add(time.Duration(i))}); err != nil {
				return err
			}
		}
		if err := tx.EnqueueSubmit(ctx, store.SubmitItem{RoomID: "X@c", Owner: "c", EventID: "e1@b", Body: []byte(`{}`)}); !errors.Is(err, store.ErrConflict) {
			t.Errorf("duplicate submit err = %v", err)
		}
		if err := tx.EnqueueSubmit(ctx, store.SubmitItem{RoomID: "Y@c", Owner: "c", EventID: "e3@b", Body: []byte(`{}`), CreatedAt: now}); err != nil {
			return err
		}
		dueIDs := func(at time.Time) []string {
			items, err := tx.ListDueSubmits(ctx, "c", at, 10)
			if err != nil {
				t.Fatal(err)
			}
			ids := []string{}
			for _, it := range items {
				ids = append(ids, it.EventID)
			}
			return ids
		}
		if got := dueIDs(now); !slices.Equal(got, []string{"e1@b", "e2@b", "e3@b"}) {
			t.Fatalf("due submits = %v", got)
		}
		heads, err := tx.ListSubmitHeads(ctx, "c")
		if err != nil || len(heads) != 2 || heads[0].EventID != "e1@b" || heads[1].EventID != "e3@b" {
			t.Fatalf("heads = %+v %v", heads, err)
		}
		heads[0].Attempts, heads[0].NextAttemptAt = 1, now.Add(time.Minute)
		if err := tx.UpdateSubmit(ctx, heads[0]); err != nil {
			return err
		}
		// 房间队首退避时，同一房间后面的条目不得越过它提交，其他房间不受影响。
		if got := dueIDs(now); !slices.Equal(got, []string{"e3@b"}) {
			t.Errorf("due while room X backs off = %v", got)
		}
		if err := tx.DeleteSubmit(ctx, heads[0].ID); err != nil {
			return err
		}
		if got := dueIDs(now); !slices.Equal(got, []string{"e2@b", "e3@b"}) {
			t.Errorf("due after delete = %v", got)
		}

		// 保存点回滚只撤销自身写入。
		if err := tx.Savepoint(ctx, func() error {
			if err := tx.SetKV(ctx, "sp", "v"); err != nil {
				return err
			}
			return errors.New("undo")
		}); err == nil {
			t.Error("savepoint must return the inner error")
		}
		if _, ok, _ := tx.GetKV(ctx, "sp"); ok {
			t.Error("savepoint write must be rolled back")
		}

		if err := tx.ReplacePeerKeys(ctx, "b", []store.PeerKey{{Domain: "b", KID: "k1", PublicKey: []byte{1}, Status: "active", FetchedAt: now}}); err != nil {
			return err
		}
		if err := tx.ReplacePeerKeys(ctx, "b", []store.PeerKey{{Domain: "b", KID: "k2", PublicKey: []byte{2}, Status: "active", FetchedAt: now}}); err != nil {
			return err
		}
		keys, err := tx.ListPeerKeys(ctx, "b")
		if err != nil || len(keys) != 1 || keys[0].KID != "k2" {
			t.Errorf("peer keys = %+v %v", keys, err)
		}

		if err := tx.AddDeadLetter(ctx, store.DeadLetter{Kind: "apply", Code: "X", Message: "m", CreatedAt: now}); err != nil {
			return err
		}
		dls, err := tx.ListDeadLetters(ctx, 10)
		if err != nil || len(dls) != 1 || dls[0].Code != "X" {
			t.Errorf("dead letters = %+v %v", dls, err)
		}

		if first, err := tx.MarkOutboxSeen(ctx, "ev1", now); err != nil || !first {
			t.Errorf("first outbox mark = %v %v", first, err)
		}
		if first, err := tx.MarkOutboxSeen(ctx, "ev1", now); err != nil || first {
			t.Errorf("second outbox mark = %v %v", first, err)
		}
		return nil
	}))

	must(t, db.Update(ctx, func(tx store.Tx) error {
		if err := tx.SetRoomMapping(ctx, "R@a", "local-1"); err != nil {
			return err
		}
		if err := tx.SetRoomMapping(ctx, "S@a", "local-1"); !errors.Is(err, store.ErrConflict) {
			t.Errorf("local room mapped twice err = %v", err)
		}
		if err := tx.UpsertUserMapping(ctx, store.UserMapping{FederationID: "bob@b", LocalUserID: "s1", AvatarMediaID: "av1@b", ProfileStale: true, UpdatedAt: now}); err != nil {
			return err
		}
		if err := tx.UpsertUserMapping(ctx, store.UserMapping{FederationID: "ttl@b", LocalUserID: "s2", ProfileStale: false, NextRefreshAt: now.Add(time.Hour), UpdatedAt: now}); err != nil {
			return err
		}
		if err := tx.UpsertUserMapping(ctx, store.UserMapping{FederationID: "anon@b", LocalUserID: "s3", Anonymized: true, ProfileStale: false, NextRefreshAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		if err := tx.UpsertMessageMapping(ctx, store.MessageMapping{FederationID: "m@b", RoomID: "R@a", LocalMessageID: "lm", Seq: 3}); err != nil {
			return err
		}
		stale, err := tx.ListUsersToRefresh(ctx, now, 10)
		if err != nil || len(stale) != 1 || stale[0].LocalUserID != "s1" || stale[0].AvatarMediaID != "av1@b" {
			t.Errorf("stale users at now = %+v %v", stale, err)
		}
		// 到达 TTL 后非匿名用户也会进入刷新列表，但匿名用户始终被跳过。
		dueTTL, err := tx.ListUsersToRefresh(ctx, now.Add(2*time.Hour), 10)
		if err != nil || len(dueTTL) != 2 {
			t.Errorf("due TTL users = %+v %v", dueTTL, err)
		}
		marked, err := tx.MarkUsersForRefresh(ctx, "", now)
		if err != nil || marked != 2 {
			t.Errorf("MarkUsersForRefresh all = %d %v, want 2", marked, err)
		}
		if local, err := tx.GetLocalRoomID(ctx, "R@a"); err != nil || local != "local-1" {
			t.Errorf("GetLocalRoomID = %q %v", local, err)
		}
		if id, err := tx.GetRoomIDByLocal(ctx, "local-1"); err != nil || id != "R@a" {
			t.Errorf("GetRoomIDByLocal = %q %v", id, err)
		}
		r, u, m, err := tx.CountMappings(ctx)
		if err != nil || r != 1 || u != 3 || m != 1 {
			t.Errorf("counts = %d %d %d %v", r, u, m, err)
		}
		if err := tx.ClearMappings(ctx); err != nil {
			return err
		}
		r, u, m, _ = tx.CountMappings(ctx)
		if r+u+m != 0 {
			t.Errorf("mappings not cleared: %d %d %d", r, u, m)
		}
		if _, err := tx.GetRoom(ctx, "R@a"); err != nil {
			t.Errorf("clearing mappings removed room state: %v", err)
		}
		return nil
	}))

	snap := filepath.Join(filepath.Dir(path), "snapshots", "snap.db")
	must(t, db.Snapshot(ctx, snap))
	if err := db.Snapshot(ctx, snap); err == nil {
		t.Fatal("snapshot overwrote an existing file")
	}
	restored, err := Open(ctx, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	must(t, restored.View(ctx, func(tx store.Tx) error {
		r, err := tx.GetRoom(ctx, "R@a")
		if err != nil || r.LastSeq != 10 {
			t.Errorf("snapshot room = %+v %v", r, err)
		}
		return nil
	}))
}

func TestPollsBlocksUserDeliveriesAndDynamicPeers(t *testing.T) {
	db, _ := openTest(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	must(t, db.Update(ctx, func(tx store.Tx) error {
		if err := tx.InsertRoom(ctx, store.Room{ID: "R@a", Role: store.RoleOwner, OwnerDomain: "a", Kind: "group", Name: "g", State: store.RoomActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		if err := tx.UpsertMember(ctx, store.Member{RoomID: "R@a", UserID: "alice@a", Domain: "a", Role: "owner", Active: true, SinceSeq: 1, UpdatedSeq: 1}); err != nil {
			return err
		}
		if err := tx.UpsertMember(ctx, store.Member{RoomID: "R@a", UserID: "bob@b", Domain: "b", Role: "member", Active: true, SinceSeq: 2, UpdatedSeq: 2}); err != nil {
			return err
		}
		shared, err := tx.UsersShareRoom(ctx, "alice@a", "bob@b")
		if err != nil || !shared {
			t.Fatalf("UsersShareRoom = %v %v, want true", shared, err)
		}
		peers, err := tx.ListUserPeers(ctx, "alice@a", "a", true)
		if err != nil || len(peers) != 1 || peers[0] != "b" {
			t.Fatalf("ListUserPeers = %v %v, want [b]", peers, err)
		}
		if err := tx.InsertPoll(ctx, store.Poll{PollID: "p1@a", RoomID: "R@a", Creator: "alice@a", Question: "Q", OptionsJSON: `[{"id":"a","text":"A"}]`, CreatedAt: now}); err != nil {
			return err
		}
		if err := tx.UpsertPollVote(ctx, store.PollVote{PollID: "p1@a", Voter: "bob@b", OptionsJSON: `["a"]`, UpdatedAt: now}); err != nil {
			return err
		}
		votes, err := tx.ListPollVotes(ctx, "p1@a")
		if err != nil || len(votes) != 1 || votes[0].Voter != "bob@b" {
			t.Fatalf("ListPollVotes = %+v %v", votes, err)
		}
		if err := tx.ClosePoll(ctx, "p1@a", now); err != nil {
			return err
		}
		p, err := tx.GetPoll(ctx, "p1@a")
		if err != nil || !p.Closed {
			t.Fatalf("GetPoll after close = %+v %v", p, err)
		}
		if err := tx.UpsertBlock(ctx, store.Block{Kind: store.BlockKindServer, Target: "b", Reason: "spam", CreatedAt: now}); err != nil {
			return err
		}
		blocked, err := tx.IsBlocked(ctx, store.BlockKindServer, "b")
		if err != nil || !blocked {
			t.Fatalf("IsBlocked = %v %v, want true", blocked, err)
		}
		if err := tx.DeleteBlock(ctx, store.BlockKindServer, "b"); err != nil {
			return err
		}
		if err := tx.EnqueueUserDelivery(ctx, store.UserDelivery{Peer: "b", EventID: "u1@a", Body: []byte(`{}`), CreatedAt: now}); err != nil {
			return err
		}
		due, err := tx.ListDueUserDeliveries(ctx, "b", now, 10)
		if err != nil || len(due) != 1 || due[0].EventID != "u1@a" {
			t.Fatalf("ListDueUserDeliveries = %+v %v", due, err)
		}
		if err := tx.DeleteUserDelivery(ctx, due[0].ID); err != nil {
			return err
		}
		if err := tx.UpsertDynamicPeer(ctx, store.DynamicPeer{Domain: "c", Endpoint: "https://c", CreatedAt: now}); err != nil {
			return err
		}
		dp, err := tx.ListDynamicPeers(ctx)
		if err != nil || len(dp) != 1 || dp[0].Domain != "c" {
			t.Fatalf("ListDynamicPeers = %+v %v", dp, err)
		}
		return tx.DeleteDynamicPeer(ctx, "c")
	}))
}

// TestDirectoryPaging 验证目录只含本站持有、活跃且已列出的群房间，并可按房间 ID 翻页。
func TestDirectoryPaging(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if err := s.Update(ctx, func(tx store.Tx) error {
		for _, r := range []store.Room{
			{ID: "1@a", Role: store.RoleOwner, Kind: "group", State: store.RoomActive, Listed: true},
			{ID: "2@a", Role: store.RoleOwner, Kind: "group", State: store.RoomActive},
			{ID: "3@a", Role: store.RoleOwner, Kind: "group", State: store.RoomArchived, Listed: true},
			{ID: "4@b", Role: store.RoleMirror, Kind: "group", State: store.RoomActive, Listed: true},
			{ID: "5@a", Role: store.RoleOwner, Kind: "direct", State: store.RoomActive, Listed: true},
			{ID: "6@a", Role: store.RoleOwner, Kind: "group", State: store.RoomActive, Listed: true},
		} {
			r.OwnerDomain, r.Name = "a", r.ID
			if err := tx.InsertRoom(ctx, r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		after string
		limit int
		want  string
	}{{"", 10, "1@a 6@a"}, {"", 1, "1@a"}, {"1@a", 1, "6@a"}, {"6@a", 10, ""}} {
		var ids []string
		if err := s.View(ctx, func(tx store.Tx) error {
			rooms, err := tx.ListDirectoryRooms(ctx, c.after, c.limit)
			for _, r := range rooms {
				ids = append(ids, r.ID)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(ids, " "); got != c.want {
			t.Fatalf("after %q limit %d = %q, want %q", c.after, c.limit, got, c.want)
		}
	}
}
