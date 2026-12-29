package federation

import (
	"context"
	"errors"
	"net/http"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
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
		adapterv1.EventRoomPins,
		adapterv1.EventMemberJoin,
		adapterv1.EventMemberLeave,
		adapterv1.EventMessageEdit,
		adapterv1.EventMessageRedact,
		adapterv1.EventExtReactionSet,
		adapterv1.EventExtPollVote,
		adapterv1.EventExtCardAnswer,
		adapterv1.EventReadAdvance,
		adapterv1.EventRoomUnfederated:
		return true
	case adapterv1.EventExtPollCreate, adapterv1.EventExtPollClose:
		// 投票仅由房间持有方创建与截止，镜像方只能提交投票请求。
		return false
	case adapterv1.EventExtCardCreate, adapterv1.EventExtCardClose:
		// 卡片只由持有方边车生成，站点与镜像方都不能提交。
		return false
	}
	return info.Class == protocol.ClassMessage
}

// Backfill 实现持有方的 backfill 端点，返回区间裁剪到请求方的可见窗口内。
func (e *Engine) Backfill(ctx context.Context, origin, roomID string, after int64, limit int) (protocol.BackfillResponse, *protocol.Error) {
	var resp protocol.BackfillResponse
	err := e.store.View(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, roomID)
		if errors.Is(err, store.ErrNotFound) {
			return e.notOwned(ctx, tx, roomID)
		}
		if err != nil {
			return err
		}
		rs, err := tx.GetRoomServer(ctx, roomID, origin)
		if room.Role != store.RoleOwner && (err != nil || rs.UntilSeq == 0) {
			// 旧持有方保留已关闭的窗口，继续为参与服务器补发移交前的事件。
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			return e.notOwned(ctx, tx, roomID)
		}
		if errors.Is(err, store.ErrNotFound) {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "%s does not participate in %s", origin, roomID)
		}
		if err != nil {
			return err
		}
		lower := max(after, rs.SinceSeq-1)
		if tr, err := tx.GetTransfer(ctx, roomID, store.TransferOut); err == nil && tr.State == store.TransferPreparing && tr.Peer == origin && rs.UntilSeq == 0 {
			lower = max(after, 0) // 接任方需要完整日志（ADR-0016）。
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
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
		return protocol.BackfillResponse{}, e.roomError(ctx, err, roomID, "backfill")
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
			Bio: u.Bio, IsBot: true, Badges: normalizeProfileBadges(u.Badges), UpdatedAt: e.now().Truncate(time.Second),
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
	return protocol.Profile{FederationID: user, DisplayName: u.DisplayName, AvatarMediaID: avatarMediaID, Bio: u.Bio, IsBot: u.IsBot, Badges: normalizeProfileBadges(u.Badges), UpdatedAt: e.now().Truncate(time.Second)}, nil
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
