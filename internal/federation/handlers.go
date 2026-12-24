package federation

import (
	"context"
	"errors"
	"net/http"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// submittable 判断某类型的事件能否在 v1 由镜像方提交：消息类、富消息控制类、投票、已读、自我加入/离开、邀请、退出联邦与未知扩展。
// 持有方治理命令（kick/mute/role/invite.revoke）禁止镜像方提交。
func submittable(eventType string) bool {
	info, known := protocol.Lookup(eventType)
	if !known {
		return true
	}
	switch eventType {
	case adapterv1.EventRoomInvite,
		adapterv1.EventRoomUpdate,
		adapterv1.EventRoomAccess,
		adapterv1.EventMemberJoin,
		adapterv1.EventMemberLeave,
		adapterv1.EventMessageEdit,
		adapterv1.EventMessageRedact,
		adapterv1.EventExtReactionSet,
		adapterv1.EventExtPollVote,
		adapterv1.EventReadAdvance,
		adapterv1.EventRoomUnfederated:
		return true
	case adapterv1.EventExtPollCreate, adapterv1.EventExtPollClose:
		// 投票仅由房间持有方创建与截止，镜像方只能提交投票请求。
		return false
	}
	return info.Class == protocol.ClassMessage
}

// Submit 实现持有方的 submit 端点。
func (e *Engine) Submit(ctx context.Context, origin, roomID string, ev protocol.Event) (protocol.Event, *protocol.Error) {
	if ev.Room != roomID {
		return protocol.Event{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "event room does not match the request path")
	}
	if perr := protocol.ValidateEnvelope(ev, true); perr != nil {
		return protocol.Event{}, perr
	}
	if ev.Origin() != origin || fedid.Domain(ev.Sender) != origin {
		return protocol.Event{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "servers may only submit events of their own users")
	}
	if ev.Seq != 0 {
		return protocol.Event{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "submitted events must not carry seq")
	}
	if !submittable(ev.Type) {
		return protocol.Event{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "event type %s is not supported by this server", ev.Type)
	}
	if kind, blocked := e.blockedKind(ctx, ev.Sender, origin); blocked {
		e.metrics.ObserveBlocked(kind)
		e.log.Info("rejected submit from blocked sender", "kind", kind, "sender", ev.Sender, "origin", origin, "room", roomID)
		return protocol.Event{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "sender is blocked")
	}
	if e.userSubmitLimiter != nil {
		if ok, wait := e.userSubmitLimiter.Allow(ev.Sender); !ok {
			e.metrics.ObserveRateLimited(s2s.GroupUserSubmit)
			pe := protocol.Errorf(http.StatusTooManyRequests, protocol.CodeRateLimited, true, "user %s submit rate limit exceeded", ev.Sender)
			pe.RetryAfter = wait
			return protocol.Event{}, pe
		}
	}

	// 进入写事务前解析邀请/加入目标的机器人标识，避免事务内发起网络请求。
	e.enrichInboundMemberBotFlag(ctx, &ev)

	now := e.now()
	var (
		out     protocol.Event
		created bool
		servers []store.RoomServer
	)
	err := e.store.Update(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, roomID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && room.Role != store.RoleOwner) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "room %s is not owned by this server", roomID)
		}
		if err != nil {
			return err
		}
		if room.State == store.RoomArchived {
			return protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is archived", roomID)
		}
		if prev, found, err := existingEvent(ctx, tx, ev); err != nil || found {
			out = prev
			return err
		}
		if ev.Type != adapterv1.EventMemberJoin {
			member, err := tx.GetMember(ctx, roomID, ev.Sender)
			if errors.Is(err, store.ErrNotFound) || (err == nil && !member.Active) {
				return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "%s is not a member of %s", ev.Sender, roomID)
			}
			if err != nil {
				return err
			}
			if mutedNow(member, now) && ev.Type != adapterv1.EventMemberLeave && ev.Type != adapterv1.EventRoomUnfederated && ev.Type != adapterv1.EventReadAdvance {
				return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderMuted, false, "%s is muted", ev.Sender)
			}
		}
		if out, created, err = e.sequence(ctx, tx, room, ev, now); err != nil {
			return err
		}
		servers, err = tx.ListRoomServers(ctx, roomID)
		return err
	})
	if err != nil {
		return protocol.Event{}, e.protocolError(err, "submit")
	}
	if created {
		e.log.Info("sequenced remote event", "room", roomID, "seq", out.Seq, "type", out.Type, "origin", origin)
		e.wakeApply()
		for _, rs := range servers {
			e.wakeDeliver(rs.Server)
		}
	}
	return out, nil
}

// Deliver 实现参与方的 deliver 端点：逐个落库，非法事件写入 rejected，不阻塞同批次其他事件。
func (e *Engine) Deliver(ctx context.Context, origin string, events []protocol.Event) protocol.DeliverResponse {
	resp := protocol.DeliverResponse{Accepted: []string{}, Rejected: []protocol.Rejection{}}
	now := e.now()
	needBackfill := false
	for _, ev := range events {
		if ev.Room == "" {
			if perr := protocol.ValidateEnvelope(ev, false); perr != nil {
				resp.Rejected = append(resp.Rejected, protocol.Rejection{ID: ev.ID, Code: perr.Code, Message: perr.Message})
				continue
			}
			rejection, err := e.handleRemoteUserEvent(ctx, origin, ev)
			switch {
			case err != nil:
				e.log.Error("handle delivered user event failed", "event", ev.ID, "error", err)
				return resp
			case rejection != nil:
				resp.Rejected = append(resp.Rejected, protocol.Rejection{ID: ev.ID, Code: rejection.Code, Message: rejection.Message})
			default:
				resp.Accepted = append(resp.Accepted, ev.ID)
			}
			continue
		}
		// 入站私聊邀请防绕过校验：对端必须与本站目标用户存在共同联邦房间且接收方允许私聊。
		if invite, ok := e.localInvite(ev); ok && invite.Room.Kind == string(adapterv1.RoomKindDirect) {
			targetLocal, _, _ := fedid.ParseUser(invite.Target)
			if perr := e.checkIncomingDMAllowed(ctx, ev.Sender, invite.Target, targetLocal); perr != nil {
				resp.Rejected = append(resp.Rejected, protocol.Rejection{ID: ev.ID, Code: perr.Code, Message: perr.Message})
				continue
			}
		}
		var rejection *protocol.Error
		err := e.store.Update(ctx, func(tx store.Tx) error {
			if perr := protocol.ValidateEnvelope(ev, true); perr != nil {
				rejection = perr
				// 持有方已定序但内容非法：占位保持序号连续，否则补发会永远卡在这个缺口上。
				if _, domain, err := fedid.ParseULIDRef(ev.Room); err == nil && domain == origin && ev.Seq >= 1 {
					if room, err := tx.GetRoom(ctx, ev.Room); err == nil && room.Role == store.RoleMirror {
						return e.storeTombstone(ctx, tx, ev.Room, ev.Seq, now)
					}
				}
				return nil
			}
			var err error
			rejection, err = e.storeRemoteEvent(ctx, tx, origin, ev, now)
			if err != nil {
				return err
			}
			room, err := tx.GetRoom(ctx, ev.Room)
			if err == nil && room.BackfillNeeded {
				needBackfill = true
			}
			return nil
		})
		switch {
		case err != nil:
			e.log.Error("store delivered event failed", "event", ev.ID, "error", err)
			// 内部错误不确认，持有方会按退避重投；后续事件也不再确认，保持按序。
			return resp
		case rejection != nil:
			e.log.Warn("rejected delivered event", "event", ev.ID, "origin", origin, "code", rejection.Code, "reason", rejection.Message)
			resp.Rejected = append(resp.Rejected, protocol.Rejection{ID: ev.ID, Code: rejection.Code, Message: rejection.Message})
		default:
			resp.Accepted = append(resp.Accepted, ev.ID)
		}
	}
	e.wakeApply()
	if needBackfill {
		e.wakeBackfill(origin)
	}
	return resp
}

// Backfill 实现持有方的 backfill 端点，返回区间裁剪到请求方的可见窗口内。
func (e *Engine) Backfill(ctx context.Context, origin, roomID string, after int64, limit int) (protocol.BackfillResponse, *protocol.Error) {
	var resp protocol.BackfillResponse
	err := e.store.View(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, roomID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && room.Role != store.RoleOwner) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "room %s is not owned by this server", roomID)
		}
		if err != nil {
			return err
		}
		rs, err := tx.GetRoomServer(ctx, roomID, origin)
		if errors.Is(err, store.ErrNotFound) {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s does not participate in %s", origin, roomID)
		}
		if err != nil {
			return err
		}
		lower := max(after, rs.SinceSeq-1)
		upper := room.LastSeq
		if rs.UntilSeq > 0 {
			upper = min(upper, rs.UntilSeq)
		}
		if lower >= upper {
			resp.Events = []protocol.Event{}
			return nil
		}
		stored, err := tx.ListEvents(ctx, roomID, lower, upper, limit)
		if err != nil {
			return err
		}
		resp.Events = make([]protocol.Event, 0, len(stored))
		for _, s := range stored {
			ev, err := decodeEvent(s)
			if err != nil {
				return err
			}
			resp.Events = append(resp.Events, ev)
		}
		resp.HasMore = len(stored) > 0 && stored[len(stored)-1].Seq < upper
		return nil
	})
	if err != nil {
		return protocol.BackfillResponse{}, e.protocolError(err, "backfill")
	}
	return resp, nil
}

// Profile 实现资料端点：只向与该用户同在联邦房间的服务器提供本站用户资料。
func (e *Engine) Profile(ctx context.Context, origin, user string) (protocol.Profile, *protocol.Error) {
	name, domain, err := fedid.ParseUser(user)
	if err != nil || domain != e.domain {
		return protocol.Profile{}, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "user %s is not hosted here", user)
	}
	var shares bool
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		shares, err = tx.UserSharesRoomWith(ctx, user, origin)
		return err
	}); err != nil {
		return protocol.Profile{}, protocol.Internal()
	}
	if !shares {
		// 机器人账号允许白名单对端在邀请前核验机器人标识；非机器人人类用户严格保持 403 隐私边界。
		u, uerr := e.site.GetLocalUser(ctx, name)
		if uerr != nil || u.IsShadow || !u.IsBot {
			return protocol.Profile{}, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s shares no federated room with %s", user, origin)
		}
		var avatarMediaID string
		if u.AvatarMediaID != "" {
			if qualified, qerr := e.qualifyMediaID(u.AvatarMediaID); qerr == nil {
				avatarMediaID = qualified
			}
		}
		return protocol.Profile{
			FederationID: user, DisplayName: u.DisplayName, AvatarMediaID: avatarMediaID,
			Bio: u.Bio, IsBot: true, UpdatedAt: e.now().Truncate(time.Second),
		}, nil
	}
	u, err := e.site.GetLocalUser(ctx, name)
	switch {
	case site.IsStatus(err, http.StatusNotFound):
		return protocol.Profile{}, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "user %s not found", user)
	case err != nil:
		return protocol.Profile{}, protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "site unavailable")
	case u.IsShadow:
		return protocol.Profile{}, protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "user %s is not hosted here", user)
	}
	var avatarMediaID string
	if u.AvatarMediaID != "" {
		qualified, qerr := e.qualifyMediaID(u.AvatarMediaID)
		if qerr != nil {
			e.log.Warn("ignoring invalid local avatar_media_id", "user", user, "avatar_media_id", u.AvatarMediaID, "error", qerr)
		} else {
			avatarMediaID = qualified
		}
	}
	return protocol.Profile{FederationID: user, DisplayName: u.DisplayName, AvatarMediaID: avatarMediaID, Bio: u.Bio, IsBot: u.IsBot, UpdatedAt: e.now().Truncate(time.Second)}, nil
}

// protocolError 把事务中的错误转换为协议错误；非协议错误记录日志并返回不暴露细节的内部错误。
func (e *Engine) protocolError(err error, op string) *protocol.Error {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe
	}
	e.log.Error("server-to-server handler failed", "op", op, "error", err)
	return protocol.Internal()
}
