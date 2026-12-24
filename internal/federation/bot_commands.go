package federation

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// BotCommands 返回本站机器人在房间里接受的命令；只对当前有活跃成员在该房间的服务器开放（ADR-0018）。
func (e *Engine) BotCommands(ctx context.Context, origin, roomID, user string) (protocol.BotCommandsResponse, *protocol.Error) {
	resp := protocol.BotCommandsResponse{Commands: []adapterv1.BotCommand{}}
	if !e.capable(adapterv1.CapabilityExtBotCommands) {
		return resp, nil
	}
	name, domain, err := fedid.ParseUser(user)
	if err != nil || domain != e.domain {
		return resp, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "user %s is not hosted here", user)
	}
	var localRoomID string
	err = e.store.View(ctx, func(tx store.Tx) error {
		var err error
		localRoomID, err = tx.GetLocalRoomID(ctx, roomID)
		if errors.Is(err, store.ErrNotFound) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "room %s not found", roomID)
		}
		if err != nil {
			return err
		}
		members, err := tx.ListMembers(ctx, roomID, true)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(members, func(m store.Member) bool { return m.Domain == origin }) {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s does not participate in %s", origin, roomID)
		}
		if !slices.ContainsFunc(members, func(m store.Member) bool { return m.UserID == user }) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "user %s is not in %s", user, roomID)
		}
		return nil
	})
	if err != nil {
		return resp, e.protocolError(err, "bot_commands")
	}
	list, err := e.site.ListBotCommands(ctx, name, localRoomID)
	switch {
	case site.IsStatus(err, http.StatusNotFound):
		return resp, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "user %s not found", user)
	case err != nil:
		return resp, protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "site unavailable")
	}
	resp.Commands = cleanBotCommands(list.Items)
	return resp, nil
}

// RoomBotCommands 供本地站点查询房间里某个远端机器人接受的命令。
func (e *Engine) RoomBotCommands(ctx context.Context, localRoomID, user string) (adapterv1.BotCommandListResponse, *protocol.Error) {
	out := adapterv1.BotCommandListResponse{Items: []adapterv1.BotCommand{}}
	_, domain, err := fedid.ParseUser(user)
	if err != nil || domain == e.domain {
		return out, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "%q is not a remote user", user)
	}
	var roomID string
	err = e.store.View(ctx, func(tx store.Tx) error {
		var err error
		if roomID, err = tx.GetRoomIDByLocal(ctx, localRoomID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "room %s is not federated", localRoomID)
			}
			return err
		}
		m, err := tx.GetMember(ctx, roomID, user)
		if errors.Is(err, store.ErrNotFound) || err == nil && !m.Active {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "user %s is not in the room", user)
		}
		return err
	})
	if err != nil {
		return out, e.protocolError(err, "room_bot_commands")
	}
	if !e.isPeerAllowed(domain) || e.isBlocked(ctx, store.BlockKindServer, domain) || e.isBlocked(ctx, store.BlockKindUser, user) {
		return out, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %q is not an allowed peer", domain)
	}
	if !e.peerCapable(ctx, domain, adapterv1.CapabilityExtBotCommands) {
		return out, protocol.Errorf(http.StatusConflict, string(adapterv1.ErrorCodeCapabilityUnsupported), false, "server %s does not list bot commands", domain)
	}
	resp, err := e.remote.BotCommands(ctx, domain, roomID, user)
	if err != nil {
		return out, s2s.AsError(err)
	}
	// 对端可能是不合规的实现，进入站点界面前按同样的规则再收拾一遍。
	out.Items = cleanBotCommands(resp.Commands)
	return out, nil
}

// cleanBotCommands 丢弃名称不合规或重复的命令，并把超长的说明与来源截短；返回值不为 nil。
func cleanBotCommands(in []adapterv1.BotCommand) []adapterv1.BotCommand {
	out := make([]adapterv1.BotCommand, 0, min(len(in), adapterv1.MaxBotCommands))
	seen := map[string]bool{}
	accept := func(name string) bool {
		if seen[name] || !validBotCommandName(name) {
			return false
		}
		seen[name] = true
		return true
	}
	for _, c := range in {
		if len(out) == adapterv1.MaxBotCommands {
			break
		}
		if !accept(c.Name) {
			continue
		}
		var aliases []string
		for _, a := range c.Aliases {
			if len(aliases) < adapterv1.MaxBotCommandAliases && accept(a) {
				aliases = append(aliases, a)
			}
		}
		out = append(out, adapterv1.BotCommand{
			Name: c.Name, Aliases: aliases, RequiresMention: c.RequiresMention,
			Description: singleLine(c.Description, adapterv1.MaxBotCommandDescriptionBytes),
			Source:      singleLine(c.Source, adapterv1.MaxBotCommandSourceBytes),
		})
	}
	return out
}

func validBotCommandName(name string) bool {
	return name != "" && len(name) <= adapterv1.MaxBotCommandNameBytes && utf8.ValidString(name) &&
		!strings.ContainsFunc(name, func(r rune) bool { return r == '/' || r == ' ' || !unicode.IsPrint(r) })
}

// singleLine 把空白与控制字符合并成空格，并在不切断字符的前提下截到 limit 字节。
func singleLine(s string, limit int) string {
	s = strings.Join(strings.FieldsFunc(strings.ToValidUTF8(s, ""), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}
