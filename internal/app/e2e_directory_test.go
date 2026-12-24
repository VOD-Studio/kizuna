package app_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/federation"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// directory 经本地接口查询对端目录，返回状态码、错误码与结果。
func (n *node) directory(peer *node) (int, adapterv1.ErrorCode, federation.DirectoryPage) {
	n.t.Helper()
	var out struct {
		federation.DirectoryPage
		Error adapterv1.ErrorDetail `json:"error"`
	}
	code := n.local(http.MethodGet, app.PathDirectory+"?peer="+url.QueryEscape(peer.addr), nil, &out)
	return code, out.Error.Code, out.DirectoryPage
}

// TestE2EDirectoryListedOnlyToDirectPeers 验证目录只列出持有方自己开启「列入目录」的房间，
// 只对直接对接的服务器开放，且不经中间站转发。拓扑：A—B—C，A 与 C 未对接。
func TestE2EDirectoryListedOnlyToDirectPeers(t *testing.T) {
	a, b, c := newNode(t, "A", true), newNode(t, "B", true), newNode(t, "C", true)
	a.configure(b)
	b.configure(a, c)
	c.configure(b)
	for _, n := range []*node{a, b, c} {
		n.start()
		t.Cleanup(n.stop)
	}
	home, owner := refsite.DefaultRoomID, refsite.DefaultLocalUserID
	fedRoom := a.federate()

	if code, errCode, page := b.directory(a); code != http.StatusOK || page.Items == nil || len(page.Items) != 0 {
		t.Fatalf("directory before listing = %d %s %+v", code, errCode, page)
	}
	if err := a.ref.LocalUpdateRoomProfile(home, owner, "开放讨论", "跨站交流", "avatar_1"); err != nil {
		t.Fatal(err)
	}
	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, Listed: true, BotAdmission: true})

	// B 的用户加入后 B 持有镜像房间；目录中的成员数随之更新。
	if code, errCode, _ := b.joinRoom(owner, fedRoom); code != http.StatusOK {
		t.Fatalf("join = %d %s", code, errCode)
	}
	room, err := a.roomDetail(fedRoom)
	if err != nil {
		t.Fatal(err)
	}
	code, errCode, page := b.directory(a)
	if code != http.StatusOK || len(page.Items) != 1 || page.HasMore {
		t.Fatalf("directory = %d %s %+v", code, errCode, page)
	}
	item := page.Items[0]
	if item.FederationRoomID != fedRoom || item.OwnerDomain != a.addr || item.Name != "开放讨论" || item.Topic != "跨站交流" ||
		item.JoinRule != adapterv1.JoinRulePublic || !item.BotAdmission || item.MemberCount < 2 || item.AvatarURL == "" {
		t.Fatalf("directory item = %+v (room %+v)", item, room)
	}

	// C 能查 B 的目录，但看不到 B 镜像的 A 的房间。
	if code, errCode, page := c.directory(b); code != http.StatusOK || len(page.Items) != 0 {
		t.Fatalf("C sees %+v through B (%d %s)", page.Items, code, errCode)
	}
	// C 未与 A 对接：本机直接拒绝；绕过本机直接请求 A 也被拒绝。
	if code, errCode, _ := c.directory(a); code != http.StatusForbidden || errCode != protocol.CodePeerNotAllowed {
		t.Fatalf("C queries A locally = %d %s", code, errCode)
	}
	c.cfg.Peers = append(c.cfg.Peers, b.cfg.Peers[0])
	client, _ := c.peerClient(t)
	var pe *protocol.Error
	if _, err := client.Directory(context.Background(), a.addr, "", 10); !errors.As(err, &pe) || pe.Code != protocol.CodePeerNotAllowed {
		t.Fatalf("C queries A directly = %v", err)
	}

	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic})
	eventually(t, "room leaves the directory", func() error {
		if _, _, page := b.directory(a); len(page.Items) != 0 {
			return fmt.Errorf("items = %+v", page.Items)
		}
		return nil
	})
}

// TestE2EDirectoryUnsupportedPeer 验证对端站点未声明 ext.directory 时本地接口明确报告不支持。
func TestE2EDirectoryUnsupportedPeer(t *testing.T) {
	a := newNodeWithCaps(t, "A", true, []string{adapterv1.CapabilityCoreText})
	b := newNode(t, "B", true)
	startNodes(t, a, b)
	if code, errCode, _ := b.directory(a); code != http.StatusConflict || errCode != adapterv1.ErrorCodeCapabilityUnsupported {
		t.Fatalf("directory of an unsupported peer = %d %s", code, errCode)
	}
	client, _ := b.peerClient(t)
	if resp, err := client.Directory(context.Background(), a.addr, "", 10); err != nil || resp.Rooms == nil || len(resp.Rooms) != 0 {
		t.Fatalf("direct directory query = %+v, %v", resp, err)
	}
}
