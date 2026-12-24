package app_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
)

// knock 让本站用户提交入群申请，返回状态码、错误码与申请。
func (n *node) knock(user, fedRoom, reason string) (int, adapterv1.ErrorCode, federation.KnockTicket) {
	n.t.Helper()
	var out struct {
		federation.KnockTicket
		Error adapterv1.ErrorDetail `json:"error"`
	}
	req := app.KnockRoomRequest{JoinRoomRequest: app.JoinRoomRequest{ActorLocalUserID: user, FederationRoomID: fedRoom}, Reason: reason}
	code := n.local(http.MethodPost, app.PathRoomKnock, req, &out)
	return code, out.Error.Code, out.KnockTicket
}

// pendingKnock 等待站点收到指定申请人的待审申请。
func (n *node) pendingKnock(localRoom, applicant string) adapterv1.KnockRequest {
	n.t.Helper()
	var out adapterv1.KnockRequest
	eventually(n.t, "knock of "+applicant+" reaches "+n.name, func() error {
		pending := n.ref.PendingKnocks(localRoom)
		for _, k := range pending {
			if k.ApplicantFederationID == applicant {
				out = k
				return nil
			}
		}
		return fmt.Errorf("pending = %+v", pending)
	})
	return out
}

// TestE2EKnockApprovalAndRejection 验证入群申请推送给持有方站点审批：批准后只看到加入点之后的历史，
// 拒绝与过期通知申请方站点且不占用序号，重复申请合并。
func TestE2EKnockApprovalAndRejection(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	startNodes(t, a, b)
	user, home := refsite.DefaultLocalUserID, refsite.DefaultRoomID
	for _, id := range []string{"bob", "eve", "carl"} {
		if err := b.ref.AddLocalUser(id, "B "+id); err != nil {
			t.Fatal(err)
		}
	}
	fedRoom := a.federate()

	if code, errCode, _ := b.knock("bob", fedRoom, ""); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("knock on an invite-only room = %d %s", code, errCode)
	}
	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRuleKnock})
	if code, errCode, _ := b.joinRoom("bob", fedRoom); code != http.StatusForbidden || errCode != "PERMISSION_DENIED" {
		t.Fatalf("direct join of a knock room = %d %s", code, errCode)
	}
	a.send(home, "early", "before approval")
	before, err := a.roomDetail(fedRoom)
	if err != nil {
		t.Fatal(err)
	}

	// 重复申请合并为同一份，持有方站点只收到一条。
	code, errCode, first := b.knock("bob", fedRoom, "想参与讨论")
	if code != http.StatusOK || first.Status != "pending" || first.OwnerDomain != a.addr {
		t.Fatalf("knock = %d %s %+v", code, errCode, first)
	}
	if code, _, again := b.knock("bob", fedRoom, "再次申请"); code != http.StatusOK || again != first {
		t.Fatalf("repeated knock = %d %+v, want %+v", code, again, first)
	}
	got := a.pendingKnock(home, b.user("bob"))
	if got.KnockID != first.KnockID || got.DisplayName != "B bob" || got.Reason != "想参与讨论" || !got.ExpiresAt.Equal(first.ExpiresAt) || len(a.ref.PendingKnocks(home)) != 1 {
		t.Fatalf("pushed knock = %+v, pending = %d", got, len(a.ref.PendingKnocks(home)))
	}

	// 拒绝：通知申请方站点，序号不变，之后可以重新申请。
	_, _, eve := b.knock("eve", fedRoom, "")
	a.pendingKnock(home, b.user("eve"))
	if err := a.ref.LocalDecideKnock(eve.KnockID, user, adapterv1.KnockDecisionReject, "仅限内部成员"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "B is told about the rejection", func() error {
		res, ok := b.ref.KnockResult(eve.KnockID)
		if !ok || res.Status != adapterv1.KnockResultRejected || res.Reason != "仅限内部成员" || res.ApplicantLocalUserID != "eve" || res.FederationRoomID != fedRoom {
			return fmt.Errorf("result = %+v", res)
		}
		return nil
	})
	if after, err := a.roomDetail(fedRoom); err != nil || after.LastSeq != before.LastSeq {
		t.Fatalf("last seq = %d after rejection, want %d (%v)", after.LastSeq, before.LastSeq, err)
	}
	if _, _, retry := b.knock("eve", fedRoom, ""); retry.KnockID == "" || retry.KnockID == eve.KnockID {
		t.Fatalf("knock after rejection = %+v", retry)
	}

	// 批准：申请人成为成员，只看到加入点之后的历史，不另发结果通知。
	if err := a.ref.LocalDecideKnock(first.KnockID, user, adapterv1.KnockDecisionApprove, ""); err != nil {
		t.Fatal(err)
	}
	var mirror string
	eventually(t, "B mirror room created", func() error {
		var err error
		mirror, err = b.mirrorRoom(fedRoom)
		return err
	})
	b.activeMember(mirror, "bob")
	a.activeMember(home, b.user("bob"))
	a.send(home, "late", "after approval")
	b.wantBodies(mirror, "after approval")
	if res, ok := b.ref.KnockResult(first.KnockID); ok {
		t.Fatalf("approved knock produced a result notification: %+v", res)
	}
}

// TestE2EKnockExpiry 验证到期未审批的申请通知申请方站点，且不占用房间序号。
func TestE2EKnockExpiry(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	a.configure(b)
	b.configure(a)
	a.cfg.Tuning.KnockTTL = 300 * time.Millisecond
	for _, n := range []*node{a, b} {
		n.start()
		t.Cleanup(n.stop)
	}
	fedRoom := a.federate()
	a.setAccess(refsite.DefaultRoomID, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRuleKnock})
	before, err := a.roomDetail(fedRoom)
	if err != nil {
		t.Fatal(err)
	}
	code, errCode, k := b.knock(refsite.DefaultLocalUserID, fedRoom, "")
	if code != http.StatusOK {
		t.Fatalf("knock = %d %s", code, errCode)
	}
	eventually(t, "B is told about the expiry", func() error {
		if res, ok := b.ref.KnockResult(k.KnockID); !ok || res.Status != adapterv1.KnockResultExpired {
			return fmt.Errorf("result = %+v", res)
		}
		return nil
	})
	if after, err := a.roomDetail(fedRoom); err != nil || after.LastSeq != before.LastSeq {
		t.Fatalf("last seq = %d after expiry, want %d (%v)", after.LastSeq, before.LastSeq, err)
	}
	if err := a.ref.LocalDecideKnock(k.KnockID, refsite.DefaultLocalUserID, adapterv1.KnockDecisionApprove, ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "late approval lands in dead letters", func() error {
		var st app.Status
		a.local(http.MethodGet, app.PathStatus, nil, &st)
		if len(st.DeadLetters) != 1 || st.DeadLetters[0].Code != string(adapterv1.ErrorCodeConflict) {
			return fmt.Errorf("dead letters = %+v", st.DeadLetters)
		}
		return nil
	})
}
