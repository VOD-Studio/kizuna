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
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// botCommands 经本地接口查询房间里远端机器人的命令。
func (n *node) botCommands(localRoom, user string) (int, adapterv1.ErrorCode, []adapterv1.BotCommand) {
	n.t.Helper()
	var out struct {
		adapterv1.BotCommandListResponse
		Error adapterv1.ErrorDetail `json:"error"`
	}
	code := n.local(http.MethodGet, "/local/v1/rooms/"+url.PathEscape(localRoom)+"/members/"+url.PathEscape(user)+"/commands", nil, &out)
	return code, out.Error.Code, out.Items
}

// TestE2EBotCommands 验证房间里的参与站点能查到远端机器人的命令，包括两个镜像方之间；
// 没有成员在房间的已对接服务器查不到。
func TestE2EBotCommands(t *testing.T) {
	a, b, c := newNode(t, "A", true), newNode(t, "B", true), newNode(t, "C", true)
	startNodes(t, a, b, c)
	home, owner := refsite.DefaultRoomID, refsite.DefaultLocalUserID
	fedRoom := a.federate()
	a.setAccess(home, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, BotAdmission: true})
	if err := b.ref.AddLocalBot("helper-bot", "Helper Bot"); err != nil {
		t.Fatal(err)
	}
	if err := b.ref.SetBotCommands("helper-bot", []adapterv1.BotCommand{
		{Name: "roll", Aliases: []string{"dice"}, Description: "掷骰子", Source: "小工具", RequiresMention: true}, {Name: "bad name"},
	}); err != nil {
		t.Fatal(err)
	}
	if code, errCode, _ := b.joinRoom("helper-bot", fedRoom); code != http.StatusOK {
		t.Fatalf("bot join = %d %s", code, errCode)
	}
	bot := b.user("helper-bot")

	check := func(n *node, room string) {
		t.Helper()
		eventually(t, n.name+" lists bot commands", func() error {
			code, errCode, items := n.botCommands(room, bot)
			if code != http.StatusOK || len(items) != 1 || items[0].Name != "roll" || items[0].Source != "小工具" || !items[0].RequiresMention || len(items[0].Aliases) != 1 {
				return fmt.Errorf("commands = %d %s %+v", code, errCode, items)
			}
			return nil
		})
	}
	check(a, home)

	// C 与 B 已对接但不在房间里。
	client, _ := c.peerClient(t)
	var pe *protocol.Error
	if _, err := client.BotCommands(context.Background(), b.addr, fedRoom, bot); !errors.As(err, &pe) || pe.Code != protocol.CodePermissionDenied {
		t.Fatalf("outsider query = %v", err)
	}
	code, errCode, joined := c.joinRoom(owner, fedRoom)
	if code != http.StatusOK || joined.LocalRoomID == "" {
		t.Fatalf("C join = %d %s %+v", code, errCode, joined)
	}
	check(c, joined.LocalRoomID)

	if code, errCode, _ := a.botCommands(home, b.user("nobody")); code != http.StatusNotFound || errCode != protocol.CodeUserNotFound {
		t.Fatalf("commands of a non-member = %d %s", code, errCode)
	}
	if code, _, _ := a.botCommands(home, a.user(owner)); code != http.StatusBadRequest {
		t.Fatalf("commands of a local user = %d", code)
	}
}

// TestE2EBotCommandsUnsupportedPeer 验证对端未声明 ext.bot.commands 时本地接口明确报告不支持。
func TestE2EBotCommandsUnsupportedPeer(t *testing.T) {
	a := newNode(t, "A", true)
	b := newNodeWithCaps(t, "B", true, []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreBot, adapterv1.CapabilityCoreRoomAccess})
	startNodes(t, a, b)
	fedRoom := a.federate()
	a.setAccess(refsite.DefaultRoomID, adapterv1.RoomAccessPolicy{JoinRule: adapterv1.JoinRulePublic, BotAdmission: true})
	if err := b.ref.AddLocalBot("helper-bot", "Helper Bot"); err != nil {
		t.Fatal(err)
	}
	if code, errCode, _ := b.joinRoom("helper-bot", fedRoom); code != http.StatusOK {
		t.Fatalf("bot join = %d %s", code, errCode)
	}
	if code, errCode, _ := a.botCommands(refsite.DefaultRoomID, b.user("helper-bot")); code != http.StatusConflict || errCode != adapterv1.ErrorCodeCapabilityUnsupported {
		t.Fatalf("unsupported peer = %d %s", code, errCode)
	}
}
