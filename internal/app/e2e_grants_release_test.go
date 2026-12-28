package app_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

func releasePath(bot string) string {
	return strings.Replace(app.PathPeerGrantRelease, "{local_user_id}", url.PathEscape(bot), 1)
}

func setReleaseTestGrants(n *node, bot, room string, names ...string) {
	n.t.Helper()
	if code := n.local(http.MethodPut, app.PathBotGrants, app.BotGrantRequest{Bot: bot, Room: room, Functions: names}, nil); code != http.StatusOK {
		n.t.Fatalf("set grants for %s in %q: %d", bot, room, code)
	}
}

func releaseTestGrant(t *testing.T, state protocol.GrantState, name, scope string, roomGranted bool) {
	t.Helper()
	for _, grant := range state.Granted {
		if grant.Name == name && grant.Scope == scope && grant.RoomGranted == roomGranted {
			return
		}
	}
	t.Fatalf("want %s in %s (room grant=%t), got %+v", name, scope, roomGranted, state.Granted)
}

func TestE2EBotGrantReleaseRoom(t *testing.T) {
	r := newBotRig(t)
	const otherRoom = "other-room"
	if err := r.a.ref.CreateLocalRoom(otherRoom, otherRoom, r.owner); err != nil {
		t.Fatal(err)
	}
	var room adapterv1.Room
	path := strings.Replace(app.PathFederate, "{local_room_id}", otherRoom, 1)
	if code := r.a.local(http.MethodPost, path, app.FederateRequest{ActorLocalUserID: r.owner}, &room); code != http.StatusOK {
		t.Fatalf("federate second room: %d", code)
	}
	eventually(t, "A sidecar owns the second room", func() error {
		_, err := r.a.roomDetail(room.FederationRoomID)
		return err
	})
	r.a.setAccess(otherRoom, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, BotAdmission: true})
	code, errCode, joined := r.b.joinRoom(helperBot, room.FederationRoomID)
	if code != http.StatusOK || joined.LocalRoomID == "" {
		t.Fatalf("join second room: %d %s", code, errCode)
	}
	r.a.activeMember(otherRoom, r.bot)
	setReleaseTestGrants(r.a, r.bot, room.FederationRoomID, "room.pins")

	card := r.ask("member.kick", "room.pins")
	r.answer(r.a, r.owner, card, adapterv1.CardApprove, nil)
	r.card(r.b, card, adapterv1.CardApproved)
	st := r.granted("member.kick", "room.pins")
	if !st.CanRelease {
		t.Fatalf("new holder did not advertise release: %+v", st)
	}
	releaseTestGrant(t, st, "member.kick", protocol.GrantScopeRoom, true)
	kick := map[string]any{"target": r.member}
	message := r.told("@莫芙 把他请出去")
	call := r.proposed("member.kick", kick, message)
	// 执行提出后取得全站授权，不能让交还的单群授权继续支撑这次执行。
	setReleaseTestGrants(r.a, r.bot, "", "member.kick")

	release := func(req federation.PeerGrantRelease) protocol.GrantState {
		t.Helper()
		var got protocol.GrantState
		if code := r.b.local(http.MethodPost, releasePath(helperBot), req, &got); code != http.StatusOK || !got.CanRelease {
			t.Fatalf("release %+v: %d %+v", req, code, got)
		}
		return got
	}
	st = release(federation.PeerGrantRelease{LocalRoomID: r.mirror, Functions: []string{"member.kick"}})
	releaseTestGrant(t, st, "member.kick", protocol.GrantScopeSite, false)
	releaseTestGrant(t, st, "room.pins", protocol.GrantScopeRoom, true)
	r.card(r.b, card, adapterv1.CardApproved) // 原卡还有一项有效授权。
	r.answer(r.a, r.owner, call.CardID, adapterv1.CardApprove, nil)
	r.card(r.b, call.CardID, adapterv1.CardWithdrawn)
	if m, err := r.a.member(r.home, r.member); err != nil || !m.Active {
		t.Fatalf("released grant still executed: %+v %v", m, err)
	}
	r.proposed("member.kick", kick, r.told("@莫芙 根据全站授权再试"))

	// 交还全站记录不触碰该群其他功能。失去授权后新执行应当立即失败。
	st = release(federation.PeerGrantRelease{Peer: r.a.addr, Functions: []string{"member.kick", "room.pins"}})
	if len(st.Granted) != 0 {
		t.Fatalf("site grants remained: %+v", st.Granted)
	}
	r.granted("room.pins")
	r.denied("released site grant", "member.kick", kick, message)

	pending := r.ask("room.update")
	req := federation.PeerGrantRelease{LocalRoomID: r.mirror, Functions: []string{"room.pins", "room.pins"}}
	for range 2 {
		st = release(req) // 同一目标可以安全重试，同时不撤回另一份未决申请。
		if len(st.Granted) != 0 || st.Request == nil || st.Request.CardID != pending || st.Request.Status != protocol.GrantPending {
			t.Fatalf("release affected pending request: %+v", st)
		}
	}
	r.card(r.b, card, adapterv1.CardRevoked)
	code, st = r.grants(http.MethodGet, "?local_room_id="+url.QueryEscape(joined.LocalRoomID), nil)
	if code != http.StatusOK {
		t.Fatalf("query other room: %d %+v", code, st)
	}
	releaseTestGrant(t, st, "room.pins", protocol.GrantScopeRoom, true)
}

func TestE2EBotGrantReleaseIsolation(t *testing.T) {
	a, b, c := newNode(t, "A", true), newNode(t, "B", true), newNode(t, "C", true)
	startNodes(t, a, b, c)
	if err := b.ref.AddLocalBot(helperBot, "助手"); err != nil {
		t.Fatal(err)
	}
	bot, secondBot, foreignBot := b.user(helperBot), b.user("second-bot"), c.user(helperBot)
	setReleaseTestGrants(a, bot, "", "room.pins")
	setReleaseTestGrants(a, secondBot, "", "room.pins")
	setReleaseTestGrants(a, foreignBot, "", "room.pins")
	setReleaseTestGrants(c, bot, "", "room.pins")

	for _, req := range []federation.PeerGrantRelease{
		{Peer: a.addr},
		{Functions: []string{"room.pins"}},
		{Peer: a.addr, LocalRoomID: "mirror", Functions: []string{"room.pins"}},
		{Peer: a.addr, Functions: []string{"room.pins", " "}},
	} {
		if code := b.local(http.MethodPost, releasePath(helperBot), req, nil); code != http.StatusBadRequest {
			t.Fatalf("invalid release %+v: %d", req, code)
		}
	}
	if code := b.local(http.MethodPost, releasePath("missing-bot"), federation.PeerGrantRelease{Peer: a.addr, Functions: []string{"room.pins"}}, nil); code != http.StatusNotFound {
		t.Fatalf("missing bot release: %d", code)
	}
	if err := b.ref.AddLocalUser("ordinary-user", "成员"); err != nil {
		t.Fatal(err)
	}
	if code := b.local(http.MethodPost, releasePath("ordinary-user"), federation.PeerGrantRelease{Peer: a.addr, Functions: []string{"room.pins"}}, nil); code != http.StatusForbidden {
		t.Fatalf("ordinary user release: %d", code)
	}

	fromB := b.signedAs(b.addr, a)
	req := protocol.GrantReleaseRequest{Scope: protocol.GrantScopeSite, Functions: []string{"room.pins"}}
	var pe *protocol.Error
	if _, err := fromB.ReleaseBotGrants(t.Context(), a.addr, foreignBot, req); !errors.As(err, &pe) || pe.Status != http.StatusForbidden {
		t.Fatalf("cross-domain release: %v", err)
	}
	for _, bad := range []protocol.GrantReleaseRequest{
		{Functions: req.Functions},
		{Scope: protocol.GrantScopeRoom, Functions: req.Functions},
		{Scope: protocol.GrantScopeSite, Room: "some-room", Functions: req.Functions},
	} {
		if _, err := fromB.ReleaseBotGrants(t.Context(), a.addr, bot, bad); !errors.As(err, &pe) || pe.Status != http.StatusBadRequest {
			t.Fatalf("ambiguous release %+v: %v", bad, err)
		}
	}
	if state, err := fromB.BotGrants(t.Context(), a.addr, bot, ""); err != nil || len(state.Granted) != 1 {
		t.Fatalf("invalid releases modified grants: %+v %v", state, err)
	}
	var st protocol.GrantState
	if code := b.local(http.MethodPost, releasePath(helperBot), federation.PeerGrantRelease{Peer: a.addr, Functions: req.Functions}, &st); code != http.StatusOK || len(st.Granted) != 0 {
		t.Fatalf("legitimate release: %d %+v", code, st)
	}
	if state, err := fromB.BotGrants(t.Context(), a.addr, secondBot, ""); err != nil || len(state.Granted) != 1 {
		t.Fatalf("another bot of the same origin lost permissions: %+v %v", state, err)
	}
	if state, err := c.signedAs(c.addr, a).BotGrants(t.Context(), a.addr, foreignBot, ""); err != nil || len(state.Granted) != 1 {
		t.Fatalf("another bot of a different origin lost permissions: %+v %v", state, err)
	}
	if state, err := b.signedAs(b.addr, c).BotGrants(t.Context(), c.addr, bot, ""); err != nil || len(state.Granted) != 1 {
		t.Fatalf("another peer lost permissions: %+v %v", state, err)
	}
}

func TestE2EBotGrantReleaseOldPeer(t *testing.T) {
	for _, advertised := range []bool{false, true} {
		name := "old holder"
		if advertised {
			name = "stale capability"
		}
		t.Run(name, func(t *testing.T) {
			a, b := newNode(t, "A", true), newNode(t, "B", true)
			a.configure(b)
			b.configure(a)
			proxy := a.interpose(t)
			if !advertised {
				proxy.mu.Lock()
				proxy.modify = func(resp *http.Response) error {
					if resp.Request.URL.Path != protocol.WellKnownPath {
						return nil
					}
					defer resp.Body.Close()
					var wk protocol.WellKnown
					if err := json.NewDecoder(resp.Body).Decode(&wk); err != nil {
						return err
					}
					wk.Capabilities = slices.DeleteFunc(wk.Capabilities, func(capability string) bool {
						return capability == protocol.CapabilityBotGrantRelease
					})
					raw, err := json.Marshal(wk)
					if err != nil {
						return err
					}
					resp.Body = io.NopCloser(bytes.NewReader(raw))
					resp.ContentLength = int64(len(raw))
					resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
					return nil
				}
				proxy.mu.Unlock()
				proxy.set(func(_ http.ResponseWriter, r *http.Request, _ []byte) bool {
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/grants/release") {
						t.Error("release sent without negotiated support")
					}
					return false
				})
			} else {
				proxy.set(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
					if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/grants/release") {
						return false
					}
					protocol.WriteJSON(w, http.StatusOK, map[string]any{"functions": []any{}, "granted": []any{}})
					return true
				})
			}
			for _, n := range []*node{a, b} {
				n.start()
				t.Cleanup(n.stop)
			}
			if err := b.ref.AddLocalBot(helperBot, "助手"); err != nil {
				t.Fatal(err)
			}
			setReleaseTestGrants(a, b.user(helperBot), "", "room.pins")
			lookup := strings.Replace(app.PathPeerGrants, "{local_user_id}", helperBot, 1) + "?peer=" + url.QueryEscape(a.addr)
			var state protocol.GrantState
			if code := b.local(http.MethodGet, lookup, nil, &state); code != http.StatusOK || state.CanRelease != advertised || len(state.Granted) != 1 {
				t.Fatalf("query: %d %+v", code, state)
			}
			var out adapterv1.ErrorResponse
			if code := b.local(http.MethodPost, releasePath(helperBot), federation.PeerGrantRelease{Peer: a.addr, Functions: []string{"room.pins"}}, &out); code != http.StatusConflict || out.Error.Code != adapterv1.ErrorCodeCapabilityUnsupported {
				t.Fatalf("unsupported release appeared successful: %d %+v", code, out)
			}
			if code := b.local(http.MethodGet, lookup, nil, &state); code != http.StatusOK || len(state.Granted) != 1 {
				t.Fatalf("unsupported release affected grants: %d %+v", code, state)
			}
		})
	}
}
