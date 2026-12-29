package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	applyBatch     = 50
	refreshBatch   = 20
	profileTimeout = 10 * time.Second
)

// applyStep 把各房间已连续存储、尚未应用的事件按序写入本地站点。
func (e *Engine) applyStep(ctx context.Context) bool {
	var rooms []store.Room
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		rooms, err = tx.ListRoomsToApply(ctx, e.now())
		return err
	}); err != nil {
		e.log.Error("list rooms to apply", "error", err)
		return false
	}
	progressed := false
	for _, r := range rooms {
		if e.applyRoom(ctx, r) > 0 {
			progressed = true
		}
	}
	return progressed
}

// applyRoom 应用一个房间的一批事件，返回推进的事件数；遇到可重试错误时为该房间设置退避并停止。
func (e *Engine) applyRoom(ctx context.Context, room store.Room) int {
	local, err := e.ensureLocalRoom(ctx, room)
	if err != nil {
		e.applyFailed(ctx, room.ID, 0, err)
		return 0
	}
	var events []store.Event
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		events, err = tx.ListEvents(ctx, room.ID, room.AppliedSeq, room.LastSeq, applyBatch)
		return err
	}); err != nil {
		e.log.Error("list events to apply", "room", room.ID, "error", err)
		return 0
	}
	applied := 0
	for _, stored := range events {
		err := e.applyEvent(ctx, room, local, stored)
		var perm *permanentError
		switch {
		case errors.As(err, &perm):
			e.log.Warn("event could not be applied, moved to dead letters", "room", room.ID, "seq", stored.Seq, "code", perm.code, "reason", perm.msg)
			if err := e.store.Update(ctx, func(tx store.Tx) error {
				return deadLetter(ctx, tx, e.now(), store.DeadLetter{Kind: "apply", RoomID: room.ID, EventID: stored.ID, Code: perm.code, Message: perm.msg, Body: stored.Body})
			}); err != nil {
				e.log.Error("record dead letter", "error", err)
				return applied
			}
		case err != nil:
			e.applyFailed(ctx, room.ID, stored.Seq, err)
			return applied
		}
		if err := e.markApplied(ctx, room.ID, stored.Seq); err != nil {
			e.log.Error("persist applied seq", "room", room.ID, "error", err)
			return applied
		}
		applied++
	}
	return applied
}

func (e *Engine) markApplied(ctx context.Context, roomID string, seq int64) error {
	return e.store.Update(ctx, func(tx store.Tx) error {
		r, err := tx.GetRoom(ctx, roomID)
		if err != nil {
			return err
		}
		if seq <= r.AppliedSeq {
			return nil
		}
		r.AppliedSeq, r.ApplyAttempts, r.ApplyNextAt, r.ApplyError, r.UpdatedAt = seq, 0, time.Time{}, "", e.now()
		return tx.UpdateRoom(ctx, r)
	})
}

func (e *Engine) applyFailed(ctx context.Context, roomID string, seq int64, cause error) {
	err := e.store.Update(ctx, func(tx store.Tx) error {
		r, err := tx.GetRoom(ctx, roomID)
		if err != nil {
			return err
		}
		r.ApplyAttempts++
		delay := e.backoff(r.ApplyAttempts)
		r.ApplyNextAt, r.ApplyError, r.UpdatedAt = e.now().Add(delay), cause.Error(), e.now()
		e.log.Warn("applying event to site failed, will retry", "room", roomID, "seq", seq, "attempt", r.ApplyAttempts, "retry_in", delay, "error", cause)
		return tx.UpdateRoom(ctx, r)
	})
	if err != nil {
		e.log.Error("record apply failure", "room", roomID, "error", err)
	}
}

// ensureLocalRoom 返回房间对应的本地房间 ID；镜像房间缺失时通过适配接口幂等创建。
func (e *Engine) ensureLocalRoom(ctx context.Context, room store.Room) (string, error) {
	var local string
	err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		local, err = tx.GetLocalRoomID(ctx, room.ID)
		return err
	})
	if err == nil {
		return local, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if room.Role == store.RoleOwner {
		return "", errors.New("owner room has no local mapping; run mapping rebuild")
	}
	mr, err := e.upsertMirrorRoom(ctx, room)
	if err != nil {
		return "", err
	}
	if err := e.store.Update(ctx, func(tx store.Tx) error { return tx.SetRoomMapping(ctx, room.ID, mr.LocalRoomID) }); err != nil {
		return "", err
	}
	e.log.Info("mirror room created", "room", room.ID, "local_room", mr.LocalRoomID)
	return mr.LocalRoomID, nil
}

// upsertMirrorRoom 以存储中的房间状态幂等创建或更新站点上的镜像房间。
func (e *Engine) upsertMirrorRoom(ctx context.Context, room store.Room) (adapterv1.MirrorRoom, error) {
	access := roomAccessPolicy(room)
	return e.site.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: room.ID,
		OwnerDomain:      room.OwnerDomain,
		Name:             room.Name,
		Kind:             adapterv1.RoomKind(room.Kind),
		Topic:            room.Topic,
		AvatarURL:        e.signMediaURL(room.AvatarMediaID),
		AvatarMediaID:    room.AvatarMediaID,
		Access:           &access,

		PredecessorFederationRoomID: room.Predecessor,
	})
}

func (e *Engine) applyEvent(ctx context.Context, room store.Room, local string, stored store.Event) error {
	if stored.Invalid {
		return nil
	}
	ev, err := decodeEvent(stored)
	if err != nil {
		return permanent("INVALID_EVENT", "%v", err)
	}
	// 镜像站点自卫：被屏蔽用户或被屏蔽服务器产生的普通消息、控制与反应事件直接丢弃并记录，不写入本地站点。
	if ev.Origin() != e.domain && ev.Type != adapterv1.EventRoomUnfederated && ev.Type != adapterv1.EventRoomTransfer && ev.Type != adapterv1.EventRoomTombstone {
		if kind, blocked := e.blockedKind(ctx, ev.Sender, ev.Origin()); blocked {
			e.metrics.ObserveBlocked(kind)
			e.log.Info("dropped event from blocked sender", "kind", kind, "room", room.ID, "seq", ev.Seq, "sender", ev.Sender, "type", ev.Type)
			return nil
		}
	}
	switch ev.Type {
	case adapterv1.EventRoomInvite:
		return e.applyInvite(ctx, room, local, ev)
	case adapterv1.EventRoomUpdate, adapterv1.EventRoomAccess, adapterv1.EventRoomPins:
		return e.applyRoomSnapshotToSite(ctx, room, local, ev)
	case adapterv1.EventMemberJoin, adapterv1.EventMemberLeave:
		var c protocol.MemberContent
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return permanent("INVALID_EVENT", "invalid member content")
		}
		if err := e.applyJoinSnapshot(ctx, room, local, ev); err != nil {
			return err
		}
		// 经本地接口发起的加入没有站点侧的前置变更，必须写回站点。
		if e.originatedLocally(ev, c.Target) && !strings.HasPrefix(ev.TxnID, joinTxnPrefix) {
			return nil
		}
		action := adapterv1.MemberActionJoin
		if ev.Type == adapterv1.EventMemberLeave {
			action = adapterv1.MemberActionLeave
		}
		return e.applyMember(ctx, local, c.Target, action, adapterv1.MemberRole(c.Role), c.IsBot, ev.ID, ev.Sender, ev.Seq)
	case adapterv1.EventMemberKick,
		adapterv1.EventMemberMute,
		adapterv1.EventMemberRole,
		adapterv1.EventRoomInviteRevoke,
		adapterv1.EventRoomUnfederated:
		return e.applyGovernanceToSite(ctx, room, local, ev)
	case adapterv1.EventRoomTransfer:
		return e.applyTransferToSite(ctx, room, local, ev)
	case adapterv1.EventRoomTombstone:
		return e.applyTombstoneToSite(ctx, local, ev)
	case adapterv1.EventMessageEdit,
		adapterv1.EventMessageRedact,
		adapterv1.EventExtReactionSet,
		adapterv1.EventExtPollVote,
		adapterv1.EventExtPollClose,
		adapterv1.EventExtCardAnswer,
		adapterv1.EventExtCardClose,
		adapterv1.EventReadAdvance:
		return e.applyRichControlEvent(ctx, room, local, ev)
	case adapterv1.EventExtCardCreate:
		return e.applyCard(ctx, local, ev)
	}
	info, known := protocol.Lookup(ev.Type)
	if known && info.Class != protocol.ClassMessage {
		e.log.Debug("event type not applied by this version", "room", room.ID, "seq", ev.Seq, "type", ev.Type)
		return nil
	}
	return e.applyMessage(ctx, local, ev, info, known)
}

// originatedLocally 判断成员事件是否由本站用户发起且目标是本站用户：站点在产生发件箱事件时已经完成了该变更。
func (e *Engine) originatedLocally(ev protocol.Event, target string) bool {
	return ev.Origin() == e.domain && fedid.Domain(ev.Sender) == e.domain && fedid.Domain(target) == e.domain
}

func (e *Engine) applyInvite(ctx context.Context, room store.Room, local string, ev protocol.Event) error {
	var c protocol.InviteContent
	if err := json.Unmarshal(ev.Content, &c); err != nil {
		return permanent("INVALID_EVENT", "invalid invite content")
	}
	if err := e.applyJoinSnapshot(ctx, room, local, ev); err != nil {
		return err
	}
	if e.originatedLocally(ev, c.Target) {
		return nil
	}
	return e.applyMember(ctx, local, c.Target, adapterv1.MemberActionJoin, adapterv1.MemberRole(c.Role), c.TargetIsBot, ev.ID, ev.Sender, ev.Seq)
}

func (e *Engine) applyMember(ctx context.Context, local, user string, action adapterv1.MemberChangeAction, role adapterv1.MemberRole, isBot bool, eventID, actor string, seq int64) error {
	remote := fedid.Domain(user) != e.domain
	if remote {
		if err := e.ensureShadowWithBot(ctx, user, isBot); err != nil {
			return err
		}
	}
	if action == adapterv1.MemberActionJoin && role == "" {
		role = adapterv1.MemberRoleMember
	}
	_, err := e.site.ApplyMemberChange(ctx, local, user, adapterv1.MemberChangeRequest{
		EventFederationID: eventID, Action: action, ActorFederationID: actor, Role: role, IsBot: isBot, Seq: seq,
	})
	return e.classifyWriteError(ctx, err, user, remote)
}

func (e *Engine) applyMessage(ctx context.Context, local string, ev protocol.Event, info protocol.TypeInfo, known bool) error {
	if ev.Origin() == e.domain {
		if ev.TxnID == "" {
			return nil
		}
		rec, err := e.site.AckMessage(ctx, local, adapterv1.AckMessageRequest{TxnID: ev.TxnID, FederationID: ev.ID, Seq: ev.Seq})
		if err != nil {
			if !site.IsRetryable(err) {
				return permanent("ACK_REJECTED", "echo acknowledgement for txn %s rejected: %v", ev.TxnID, err)
			}
			return err
		}
		return e.recordMessage(ctx, ev, rec)
	}

	if err := e.ensureShadow(ctx, ev.Sender); err != nil {
		return err
	}
	eventType, content := ev.Type, ev.Content
	var (
		replyTo          string
		threadRoot       string
		resolvedMentions *adapterv1.ResolvedMentions
	)
	if (known && !e.capable(info.Capability)) ||
		(extractForwarded(content) != nil && !e.capable(adapterv1.CapabilityExtForward)) ||
		!e.capableForMediaItems(eventType, content) {
		// 本站未启用对应能力（含转发标记 ext.forward 或文件/语音媒体能力）：按 ADR-0004/ADR-0012/ADR-0013 以回退文本降级为纯文本消息。
		eventType, content = adapterv1.EventMessageText, mustJSON(adapterv1.TextMessageContent{Body: ev.FallbackText})
	} else {
		content = e.rewriteInboundMediaContent(eventType, content)
		if e.capable(adapterv1.CapabilityCoreReply) {
			replyTo = extractReplyTo(content)
		}
		if rawThread := extractThreadRoot(content); rawThread != "" {
			if e.capable(adapterv1.CapabilityExtThread) {
				threadRoot = rawThread
			} else {
				// 未协商话题线程能力的对端按 reply_to 降级为引用回复（ADR-0013）。
				content = downgradeThreadToReply(content, rawThread)
				if replyTo == "" && e.capable(adapterv1.CapabilityCoreReply) {
					replyTo = rawThread
				}
			}
		}
		if m := extractMentions(content); m != nil {
			if e.capable(adapterv1.CapabilityCoreMention) {
				var rerr error
				resolvedMentions, rerr = e.resolveMentions(ctx, m, nil)
				if rerr != nil {
					return rerr
				}
			} else {
				// 未协商 core.mention 时丢弃 mentions 字段，正文原样可读。
				content = stripJSONFields(content, "mentions")
			}
		}
	}
	e.drafts.clearInbound(ev.Room, ev.Sender, ev.TxnID)
	rec, err := e.site.WriteMessage(ctx, local, adapterv1.WriteMessageRequest{
		FederationID:           ev.ID,
		Seq:                    ev.Seq,
		SenderFederationID:     ev.Sender,
		EventType:              eventType,
		Content:                content,
		FallbackText:           ev.FallbackText,
		ReplyToFederationID:    replyTo,
		ThreadRootFederationID: threadRoot,
		TxnID:                  ev.TxnID,
		ResolvedMentions:       resolvedMentions,
		OriginTS:               ev.OriginTS,
	})
	if err := e.classifyWriteError(ctx, err, ev.Sender, true); err != nil {
		return err
	}
	return e.recordMessage(ctx, ev, rec)
}

func (e *Engine) recordMessage(ctx context.Context, ev protocol.Event, rec adapterv1.MessageRecord) error {
	return e.store.Update(ctx, func(tx store.Tx) error {
		return tx.UpsertMessageMapping(ctx, store.MessageMapping{FederationID: ev.ID, RoomID: ev.Room, LocalMessageID: rec.LocalMessageID, Seq: ev.Seq})
	})
}

// classifyWriteError 区分可重试与永久的站点写入错误；影子用户在站点侧丢失时清除缓存以便重建后重试。
func (e *Engine) classifyWriteError(ctx context.Context, err error, user string, remote bool) error {
	switch {
	case err == nil:
		return nil
	case site.IsRetryable(err):
		return err
	case site.IsStatus(err, http.StatusNotFound) && remote:
		// 站点侧影子用户可能被清理：忘掉缓存后按退避重试，下一次写入前会重新创建影子用户。
		e.forgetShadow(ctx, user)
		return err
	default:
		return permanent("SITE_REJECTED", "%v", err)
	}
}

// forgetShadow 删除影子用户缓存，使下一次写入重新创建影子用户。
func (e *Engine) forgetShadow(ctx context.Context, user string) {
	_ = e.store.Update(ctx, func(tx store.Tx) error {
		u, err := tx.GetUserMapping(ctx, user)
		if err != nil {
			return nil //nolint:nilerr // 映射不存在时无需清理。
		}
		u.LocalUserID = ""
		return tx.UpsertUserMapping(ctx, u)
	})
}

func (e *Engine) nextProfileRefresh(now time.Time) time.Time {
	if e.profileRefreshTTL <= 0 {
		return time.Time{}
	}
	return now.Add(e.profileRefreshTTL)
}

// ensureShadow 保证远端用户在本地站点有影子用户：首次出现时拉取真实资料并按 TTL 排程定时刷新，失败时用地址名回退并安排后台重试。
func (e *Engine) ensureShadow(ctx context.Context, user string) error {
	return e.ensureShadowWithBot(ctx, user, false)
}

func (e *Engine) ensureShadowWithBot(ctx context.Context, user string, hintIsBot bool) error {
	var cached store.UserMapping
	err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		cached, err = tx.GetUserMapping(ctx, user)
		return err
	})
	if err == nil && cached.LocalUserID != "" {
		if hintIsBot && !cached.IsBot && !cached.Anonymized {
			// 事件快照确认其为机器人时补写影子用户的机器人标识。
			if shadow, uerr := e.site.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
				FederationID:  user,
				DisplayName:   cached.DisplayName,
				AvatarURL:     cached.AvatarURL,
				AvatarMediaID: cached.AvatarMediaID,
				IsBot:         true,
				Badges:        cached.Badges,
			}); uerr == nil {
				cached.LocalUserID = shadow.LocalUserID
				cached.IsBot = true
				cached.UpdatedAt = e.now()
				_ = e.store.Update(ctx, func(tx store.Tx) error { return tx.UpsertUserMapping(ctx, cached) })
			}
		}
		return nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	name, _, perr := fedid.ParseUser(user)
	if perr != nil {
		return permanent("INVALID_EVENT", "invalid user %q", user)
	}
	display, bio, avatarMediaID, avatarURL, isBot, stale := name, "", "", "", hintIsBot, true
	var badges []adapterv1.ProfileBadge
	stopRefresh := false
	pctx, cancel := context.WithTimeout(ctx, profileTimeout)
	p, err := e.remote.Profile(pctx, user)
	cancel()
	switch {
	case err == nil && p.DisplayName != "":
		display, bio, avatarMediaID, avatarURL, isBot, stale = p.DisplayName, p.Bio, p.AvatarMediaID, e.signMediaURL(p.AvatarMediaID), p.IsBot || hintIsBot, false
		badges = normalizeProfileBadges(p.Badges)
	case err != nil && s2s.AsError(err).Code == protocol.CodePeerNotAllowed:
		stale, stopRefresh = false, true
	case err != nil:
		e.log.Info("profile unavailable, using fallback name", "user", user, "error", err)
	}
	shadow, err := e.site.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID:  user,
		DisplayName:   display,
		AvatarURL:     avatarURL,
		AvatarMediaID: avatarMediaID,
		Bio:           bio,
		IsBot:         isBot,
		Badges:        badges,
	})
	if err != nil {
		if site.IsRetryable(err) {
			return err
		}
		return permanent("SITE_REJECTED", "create shadow user %s: %v", user, err)
	}
	now := e.now()
	mapping := store.UserMapping{
		FederationID:  user,
		LocalUserID:   shadow.LocalUserID,
		DisplayName:   display,
		AvatarURL:     avatarURL,
		AvatarMediaID: avatarMediaID,
		IsBot:         isBot,
		Badges:        badges,
		ProfileStale:  stale,
		UpdatedAt:     now,
	}
	switch {
	case stale:
		mapping.NextRefreshAt = now.Add(e.base)
	case !stopRefresh:
		mapping.NextRefreshAt = e.nextProfileRefresh(now)
	}
	if err := e.store.Update(ctx, func(tx store.Tx) error { return tx.UpsertUserMapping(ctx, mapping) }); err != nil {
		return err
	}
	if stale {
		notify(e.refreshWake)
	}
	return nil
}

// ErrInvalidProfileRefresh 表示手动刷新资料的参数不合法或目标不可刷新。
var ErrInvalidProfileRefresh = errors.New("invalid profile refresh request")

// ProfileRefreshReport 汇总一次手动触发的影子用户资料刷新结果。
type ProfileRefreshReport struct {
	Requested int      `json:"requested"`
	Refreshed int      `json:"refreshed"`
	Failed    int      `json:"failed"`
	Users     []string `json:"users,omitempty"`
}

// RefreshProfiles 立即触发指定远端用户（或为空时全部未匿名影子用户）的资料重拉与头像链接续签。
func (e *Engine) RefreshProfiles(ctx context.Context, federationID string) (ProfileRefreshReport, error) {
	federationID = strings.TrimSpace(federationID)
	now := e.now()
	if federationID != "" {
		_, domain, err := fedid.ParseUser(federationID)
		if err != nil {
			return ProfileRefreshReport{}, fmt.Errorf("%w: invalid federation_id %q: %w", ErrInvalidProfileRefresh, federationID, err)
		}
		if domain == e.domain {
			return ProfileRefreshReport{}, fmt.Errorf("%w: cannot refresh local user %q as shadow profile", ErrInvalidProfileRefresh, federationID)
		}
		var existing store.UserMapping
		if err := e.store.View(ctx, func(tx store.Tx) error {
			var gerr error
			existing, gerr = tx.GetUserMapping(ctx, federationID)
			return gerr
		}); err != nil && !errors.Is(err, store.ErrNotFound) {
			return ProfileRefreshReport{}, err
		} else if err == nil && existing.Anonymized {
			return ProfileRefreshReport{}, fmt.Errorf("%w: user %s is anonymized and cannot be refreshed", ErrInvalidProfileRefresh, federationID)
		}
		pctx, cancel := context.WithTimeout(ctx, profileTimeout)
		p, err := e.remote.Profile(pctx, federationID)
		cancel()
		if err != nil {
			return ProfileRefreshReport{Requested: 1, Failed: 1}, err
		}
		if strings.TrimSpace(p.DisplayName) == "" {
			return ProfileRefreshReport{Requested: 1, Failed: 1}, fmt.Errorf("remote server returned empty display_name for %s", federationID)
		}
		badges := normalizeProfileBadges(p.Badges)
		avatarURL := e.signMediaURL(p.AvatarMediaID)
		shadow, err := e.site.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
			FederationID:  federationID,
			DisplayName:   p.DisplayName,
			AvatarURL:     avatarURL,
			AvatarMediaID: p.AvatarMediaID,
			Bio:           p.Bio,
			IsBot:         p.IsBot,
			Badges:        badges,
		})
		if err != nil {
			return ProfileRefreshReport{Requested: 1, Failed: 1}, err
		}
		updatedNow := e.now()
		if err := e.store.Update(ctx, func(tx store.Tx) error {
			return tx.UpsertUserMapping(ctx, store.UserMapping{
				FederationID:    federationID,
				LocalUserID:     shadow.LocalUserID,
				DisplayName:     p.DisplayName,
				AvatarURL:       avatarURL,
				AvatarMediaID:   p.AvatarMediaID,
				IsBot:           p.IsBot,
				Badges:          badges,
				Anonymized:      false,
				ProfileStale:    false,
				RefreshAttempts: 0,
				NextRefreshAt:   e.nextProfileRefresh(updatedNow),
				UpdatedAt:       updatedNow,
			})
		}); err != nil {
			return ProfileRefreshReport{}, err
		}
		return ProfileRefreshReport{Requested: 1, Refreshed: 1, Users: []string{federationID}}, nil
	}

	var requested int
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		var err error
		requested, err = tx.MarkUsersForRefresh(ctx, "", now)
		return err
	}); err != nil {
		return ProfileRefreshReport{}, err
	}
	var due []store.UserMapping
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		due, err = tx.ListUsersToRefresh(ctx, now, refreshBatch)
		return err
	}); err != nil {
		return ProfileRefreshReport{}, err
	}
	report := ProfileRefreshReport{Requested: requested}
	for _, u := range due {
		if ctx.Err() != nil {
			break
		}
		if e.refreshOneProfile(ctx, u) {
			report.Refreshed++
			report.Users = append(report.Users, u.FederationID)
		} else {
			report.Failed++
		}
	}
	if requested > len(due) {
		notify(e.refreshWake)
	}
	return report, nil
}

// refreshProfilesStep 重新拉取回退、手动触发或到达 TTL 的远端资料，并更新影子用户与头像签名链接。
func (e *Engine) refreshProfilesStep(ctx context.Context) bool {
	var users []store.UserMapping
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		users, err = tx.ListUsersToRefresh(ctx, e.now(), refreshBatch)
		return err
	}); err != nil {
		e.log.Error("list profiles to refresh", "error", err)
		return false
	}
	progressed := false
	for _, u := range users {
		if e.refreshOneProfile(ctx, u) {
			progressed = true
		}
	}
	return progressed
}

func (e *Engine) refreshOneProfile(ctx context.Context, u store.UserMapping) bool {
	if u.Anonymized {
		u.ProfileStale, u.RefreshAttempts, u.NextRefreshAt = false, 0, time.Time{}
		_ = e.store.Update(ctx, func(tx store.Tx) error { return tx.UpsertUserMapping(ctx, u) })
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, profileTimeout)
	p, err := e.remote.Profile(pctx, u.FederationID)
	cancel()
	progressed := false
	now := e.now()
	if err == nil && p.DisplayName != "" {
		badges := normalizeProfileBadges(p.Badges)
		avatarURL := e.signMediaURL(p.AvatarMediaID)
		var shadow adapterv1.ShadowUser
		shadow, err = e.site.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
			FederationID:  u.FederationID,
			DisplayName:   p.DisplayName,
			AvatarURL:     avatarURL,
			AvatarMediaID: p.AvatarMediaID,
			Bio:           p.Bio,
			IsBot:         p.IsBot,
			Badges:        badges,
		})
		if err == nil {
			u.LocalUserID = shadow.LocalUserID
			u.DisplayName = p.DisplayName
			u.AvatarURL = avatarURL
			u.AvatarMediaID = p.AvatarMediaID
			u.IsBot = p.IsBot
			u.Badges = badges
			u.ProfileStale = false
			u.RefreshAttempts = 0
			u.NextRefreshAt = e.nextProfileRefresh(now)
			progressed = true
		}
	} else if err == nil {
		err = errors.New("remote profile returned empty display_name")
	}
	switch {
	case err != nil && (s2s.AsError(err).Code == protocol.CodePeerNotAllowed || s2s.AsError(err).Code == protocol.CodeUserNotFound):
		// 用户来自白名单外服务器或已不存在：停止后续自动刷新，避免无效轮询。
		u.ProfileStale, u.RefreshAttempts, u.NextRefreshAt = false, 0, time.Time{}
	case err != nil:
		u.ProfileStale = true
		u.RefreshAttempts++
		u.NextRefreshAt = now.Add(e.backoff(u.RefreshAttempts))
	}
	u.UpdatedAt = now
	if uerr := e.store.Update(ctx, func(tx store.Tx) error { return tx.UpsertUserMapping(ctx, u) }); uerr != nil {
		e.log.Error("persist profile refresh", "user", u.FederationID, "error", uerr)
	}
	return progressed
}
