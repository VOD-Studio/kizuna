package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// decodeEvent 解析事件日志中的信封。
func decodeEvent(e store.Event) (protocol.Event, error) {
	var ev protocol.Event
	if err := json.Unmarshal(e.Body, &ev); err != nil {
		return protocol.Event{}, fmt.Errorf("decode stored event %s: %w", e.ID, err)
	}
	return ev, nil
}

func storedEvent(ev protocol.Event) store.Event {
	return store.Event{RoomID: ev.Room, Seq: ev.Seq, ID: ev.ID, Sender: ev.Sender, TxnID: ev.TxnID, Type: ev.Type, Body: ev.Marshal()}
}

// mutedNow 判断成员此刻是否处于禁言中。
func mutedNow(m store.Member, now time.Time) bool {
	return m.Muted && (m.MutedUntil == nil || now.Before(*m.MutedUntil))
}

// existingEvent 按 (房间, 发送者, txn_id) 或事件 ID 查找已定序的同一事件，实现提交幂等。
func existingEvent(ctx context.Context, tx store.Tx, ev protocol.Event) (protocol.Event, bool, error) {
	if ev.TxnID != "" {
		stored, err := tx.GetEventByTxn(ctx, ev.Room, ev.Sender, ev.TxnID)
		if err == nil {
			out, err := decodeEvent(stored)
			return out, err == nil, err
		}
		if !errors.Is(err, store.ErrNotFound) {
			return protocol.Event{}, false, err
		}
	}
	stored, err := tx.GetEventByID(ctx, ev.ID)
	if err == nil {
		if stored.RoomID != ev.Room {
			return protocol.Event{}, false, protocol.Errorf(http.StatusConflict, protocol.CodeInvalidRequest, false, "event id %s already used in another room", ev.ID)
		}
		out, err := decodeEvent(stored)
		return out, err == nil, err
	}
	if !errors.Is(err, store.ErrNotFound) {
		return protocol.Event{}, false, err
	}
	return protocol.Event{}, false, nil
}

// sequence 由持有方为事件分配序号并落库（调用方已校验发送者权限）。
// 返回定序后的事件；若同一事件已定序，返回原事件且 created 为 false。
func (e *Engine) sequence(ctx context.Context, tx store.Tx, room store.Room, ev protocol.Event, now time.Time) (protocol.Event, bool, error) {
	return e.sequenceFor(ctx, tx, room, ev, nil, now)
}

// sequenceFor 同 sequence；asker 非 nil 时，事件由获得授权的机器人应 asker 的要求发出（ADR-0019），
// 调用方已核对授权，后续按 asker 而不是机器人的角色判断能否处置目标。
func (e *Engine) sequenceFor(ctx context.Context, tx store.Tx, room store.Room, ev protocol.Event, asker *store.Member, now time.Time) (protocol.Event, bool, error) {
	if prev, found, err := existingEvent(ctx, tx, ev); err != nil || found {
		return prev, false, err
	}
	if err := e.completeOwnerContent(ctx, tx, room, &ev, asker, now); err != nil {
		return protocol.Event{}, false, err
	}
	if ev.Type == adapterv1.EventRoomUnfederated {
		// 归档后不能再定序，先了结还没有结果的卡片。
		if err := e.withdrawCards(ctx, tx, &room, store.OpenCardFilter{}, now); err != nil {
			return protocol.Event{}, false, err
		}
	}
	if err := e.appendEvent(ctx, tx, &room, &ev, now); err != nil {
		return protocol.Event{}, false, err
	}
	if unpin, ok := e.unpinRedacted(room, ev, now); ok {
		if err := e.appendEvent(ctx, tx, &room, &unpin, now); err != nil {
			return protocol.Event{}, false, err
		}
	}
	if err := e.followCards(ctx, tx, &room, ev, now); err != nil {
		return protocol.Event{}, false, err
	}
	return ev, true, nil
}

// appendEvent 为已通过校验的事件分配下一个序号并落库，随后执行其状态影响；room 随之推进。
func (e *Engine) appendEvent(ctx context.Context, tx store.Tx, room *store.Room, ev *protocol.Event, now time.Time) error {
	ev.Seq = room.LastSeq + 1
	if _, err := tx.InsertEvent(ctx, storedEvent(*ev), now); err != nil {
		return err
	}
	room.LastSeq = ev.Seq
	room.UpdatedAt = now
	if err := e.applyStateEffects(ctx, tx, room, *ev, now); err != nil {
		return err
	}
	return tx.UpdateRoom(ctx, *room)
}

// completeOwnerContent 由持有方补全并校验成员类事件的内容（邀请快照、自我加入与离开约束）。
func (e *Engine) completeOwnerContent(ctx context.Context, tx store.Tx, room store.Room, ev *protocol.Event, asker *store.Member, now time.Time) error {
	reject := func(code, format string, args ...any) error {
		return protocol.Errorf(http.StatusForbidden, code, false, format, args...)
	}
	switch ev.Type {
	case adapterv1.EventRoomInvite:
		var c protocol.InviteContent
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid invite content")
		}
		_, targetDomain, err := fedid.ParseUser(c.Target)
		if err != nil {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid invite target %q", c.Target)
		}
		// 只能邀请本站或白名单对端的用户：持有方不会向白名单外的服务器投递，邀请了也收不到任何消息。
		if targetDomain != e.domain && !e.isPeerAllowed(targetDomain) {
			return reject(protocol.CodePermissionDenied, "server %s is not an allowed peer of the owning server", targetDomain)
		}
		// 群房间在机器人准入关闭时拒绝邀请机器人成员；私聊不受房间开关约束（ADR-0010）。
		if room.Kind != string(adapterv1.RoomKindDirect) && !room.BotAdmission && c.TargetIsBot {
			return reject(protocol.CodePermissionDenied, "room %s does not admit bot members", room.ID)
		}
		if m, err := tx.GetMember(ctx, room.ID, c.Target); err == nil && m.Active {
			return reject(protocol.CodePermissionDenied, "%s is already a member", c.Target)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		c.Role = string(adapterv1.MemberRoleMember)
		if c.Room, c.Members, err = joinSnapshot(ctx, tx, room, protocol.MemberEntry{User: c.Target, Role: c.Role, IsBot: c.TargetIsBot}); err != nil {
			return err
		}
		ev.Content = mustJSON(c)
	case adapterv1.EventMemberJoin:
		c, err := memberContent(*ev)
		if err != nil {
			return err
		}
		origin := fedid.Domain(ev.Sender)
		if origin != e.domain {
			// 远端用户只能直接加入公开的群房间（ADR-0015），角色固定为普通成员。
			if room.Kind == string(adapterv1.RoomKindDirect) || room.JoinRule != string(adapterv1.JoinRulePublic) {
				return reject(protocol.CodePermissionDenied, "room %s is not open to public join", room.ID)
			}
			c.Role = string(adapterv1.MemberRoleMember)
		}
		if room.Kind != string(adapterv1.RoomKindDirect) && !room.BotAdmission && c.IsBot {
			return reject(protocol.CodePermissionDenied, "room %s does not admit bot members", room.ID)
		}
		if m, err := tx.GetMember(ctx, room.ID, c.Target); err == nil && m.Active {
			return reject(protocol.CodePermissionDenied, "%s is already a member", c.Target)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if c.Role == "" {
			c.Role = string(adapterv1.MemberRoleMember)
		}
		c.Room, c.Members = nil, nil
		if origin != e.domain {
			rs, err := tx.GetRoomServer(ctx, room.ID, origin)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err != nil || rs.UntilSeq > 0 {
				// 来源服务器当前没有开放的可见窗口：本事件就是它的加入点，附带快照供其建立镜像房间。
				info, members, err := joinSnapshot(ctx, tx, room, protocol.MemberEntry{User: c.Target, Role: c.Role, IsBot: c.IsBot})
				if err != nil {
					return err
				}
				c.Room, c.Members = &info, members
			}
		}
		ev.Content = mustJSON(c)
	case adapterv1.EventRoomUpdate, adapterv1.EventRoomAccess, adapterv1.EventRoomPins:
		return e.validateRoomSnapshotOwner(ctx, tx, room, ev, asker)
	case adapterv1.EventMemberLeave:
		c, err := memberContent(*ev)
		if err != nil {
			return err
		}
		if m, err := tx.GetMember(ctx, room.ID, c.Target); err != nil || !m.Active {
			return reject(protocol.CodeSenderNotMember, "%s is not a member", c.Target)
		}
	case adapterv1.EventMessageText,
		adapterv1.EventMessageMedia,
		adapterv1.EventExtSticker,
		adapterv1.EventMessageEdit,
		adapterv1.EventMessageRedact,
		adapterv1.EventExtReactionSet,
		adapterv1.EventExtPat,
		adapterv1.EventExtPollCreate,
		adapterv1.EventExtPollVote,
		adapterv1.EventExtPollClose:
		return e.validateAndCompleteRichOwner(ctx, tx, room, ev, asker, now)
	case adapterv1.EventExtCardAnswer:
		return e.validateCardAnswer(ctx, tx, room, ev, now)
	case adapterv1.EventMemberKick,
		adapterv1.EventMemberMute,
		adapterv1.EventMemberRole,
		adapterv1.EventRoomInviteRevoke,
		adapterv1.EventRoomTombstone:
		return e.validateGovernanceOwner(ctx, tx, room, ev, asker)
	}
	return nil
}

// joinSnapshot 生成加入点事件携带的房间状态与成员快照；joiner 是即将加入、尚未写入成员表的用户。
func joinSnapshot(ctx context.Context, tx store.Tx, room store.Room, joiner protocol.MemberEntry) (protocol.RoomInfo, []protocol.MemberEntry, error) {
	members, err := tx.ListMembers(ctx, room.ID, true)
	if err != nil {
		return protocol.RoomInfo{}, nil, err
	}
	entries := make([]protocol.MemberEntry, 0, len(members)+1)
	for _, m := range members {
		entries = append(entries, protocol.MemberEntry{User: m.UserID, Role: m.Role, IsBot: m.IsBot})
	}
	entries = append(entries, joiner)
	slices.SortFunc(entries, func(a, b protocol.MemberEntry) int { return strings.Compare(a.User, b.User) })
	return roomInfo(room), entries, nil
}

// roomInfo 生成房间状态快照。
func roomInfo(room store.Room) protocol.RoomInfo {
	access := roomAccessPolicy(room)
	info := protocol.RoomInfo{Name: room.Name, Kind: room.Kind, Topic: room.Topic, AvatarMediaID: room.AvatarMediaID, Access: &access, Predecessor: room.Predecessor}
	if len(room.Pins) > 0 {
		info.Pins = &adapterv1.RoomPins{MessageIDs: room.Pins}
	}
	return info
}

func memberContent(ev protocol.Event) (protocol.MemberContent, error) {
	var c protocol.MemberContent
	if err := json.Unmarshal(ev.Content, &c); err != nil || c.Target == "" {
		return c, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid member content")
	}
	if c.Target != ev.Sender {
		return c, protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "v1 members can only join or leave themselves")
	}
	return c, nil
}

func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("federation: marshal %T: %v", v, err))
	}
	return raw
}

// applyStateEffects 按序把事件对成员表与可见窗口的影响写入存储；持有方与镜像方共用。
// 调用时 room.LastSeq 已推进到 ev.Seq。
func (e *Engine) applyStateEffects(ctx context.Context, tx store.Tx, room *store.Room, ev protocol.Event, now time.Time) error {
	switch ev.Type {
	case adapterv1.EventRoomInvite:
		c, ok := decodeContent[protocol.InviteContent](ev)
		if !ok {
			return nil
		}
		if err := e.importJoinSnapshot(ctx, tx, room, ev); err != nil {
			return err
		}
		role := c.Role
		if role == "" {
			role = string(adapterv1.MemberRoleMember)
		}
		if err := upsertActiveMember(ctx, tx, room.ID, c.Target, role, c.TargetIsBot, ev.Seq); err != nil {
			return err
		}
		if err := approvePendingKnocks(ctx, tx, room.ID, c.Target, now); err != nil {
			return err
		}
		if room.Role == store.RoleOwner {
			return e.openWindow(ctx, tx, room.ID, fedid.Domain(c.Target), ev.Seq)
		}
	case adapterv1.EventMemberJoin:
		c, ok := decodeContent[protocol.MemberContent](ev)
		if !ok || c.Target == "" {
			return nil
		}
		if c.Role == "" {
			c.Role = string(adapterv1.MemberRoleMember)
		}
		if err := e.importJoinSnapshot(ctx, tx, room, ev); err != nil {
			return err
		}
		if err := upsertActiveMember(ctx, tx, room.ID, c.Target, c.Role, c.IsBot, ev.Seq); err != nil {
			return err
		}
		if err := approvePendingKnocks(ctx, tx, room.ID, c.Target, now); err != nil {
			return err
		}
		if room.Role == store.RoleOwner {
			return e.openWindow(ctx, tx, room.ID, fedid.Domain(c.Target), ev.Seq)
		}
	case adapterv1.EventRoomUpdate, adapterv1.EventRoomAccess, adapterv1.EventRoomPins:
		applyRoomSnapshotStateEffect(room, ev)
		return nil
	case adapterv1.EventMemberLeave:
		c, ok := decodeContent[protocol.MemberContent](ev)
		if !ok || c.Target == "" {
			return nil
		}
		m, err := tx.GetMember(ctx, room.ID, c.Target)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		m.Active, m.UpdatedSeq = false, ev.Seq
		if err := tx.UpsertMember(ctx, m); err != nil {
			return err
		}
		domain := fedid.Domain(c.Target)
		remaining, err := activeMembersOf(ctx, tx, room.ID, domain)
		if err != nil || remaining > 0 {
			return err
		}
		switch {
		case room.Role == store.RoleOwner && domain != e.domain:
			return e.closeWindow(ctx, tx, room.ID, domain, ev.Seq)
		case room.Role == store.RoleMirror && domain == e.domain:
			// 本站最后一个成员离开：镜像房间进入 left，等待再次加入时以新的加入点重新开始。
			room.State = store.RoomLeft
		}
	case adapterv1.EventExtPollCreate, adapterv1.EventExtPollVote, adapterv1.EventExtPollClose:
		return applyPollStateEffect(ctx, tx, room, ev, now)
	case adapterv1.EventMemberKick,
		adapterv1.EventMemberMute,
		adapterv1.EventMemberRole,
		adapterv1.EventRoomInviteRevoke,
		adapterv1.EventRoomUnfederated,
		adapterv1.EventRoomTombstone:
		return e.applyGovernanceStateEffect(ctx, tx, room, ev)
	case adapterv1.EventRoomTransfer:
		return e.applyTransferStateEffect(ctx, tx, room, ev, now)
	}
	return nil
}

// decodeContent 解析事件内容；失败时返回 false。
func decodeContent[T any](ev protocol.Event) (T, bool) {
	var c T
	return c, json.Unmarshal(ev.Content, &c) == nil
}

func upsertActiveMember(ctx context.Context, tx store.Tx, roomID, user, role string, isBot bool, seq int64) error {
	m, err := tx.GetMember(ctx, roomID, user)
	switch {
	case errors.Is(err, store.ErrNotFound):
		m = store.Member{RoomID: roomID, UserID: user, Domain: fedid.Domain(user)}
	case err != nil:
		return err
	}
	if !m.Active {
		m.SinceSeq = seq
	}
	if role == "" {
		role = string(adapterv1.MemberRoleMember)
	}
	m.Active, m.Role, m.IsBot, m.UpdatedSeq = true, role, isBot || m.IsBot, seq
	return tx.UpsertMember(ctx, m)
}

func activeMembersOf(ctx context.Context, tx store.Tx, roomID, domain string) (int, error) {
	members, err := tx.ListMembers(ctx, roomID, true)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range members {
		if m.Domain == domain {
			n++
		}
	}
	return n, nil
}

// openWindow 在 server 的首个用户被邀请时开启可见窗口；窗口已开放时不变。
func (e *Engine) openWindow(ctx context.Context, tx store.Tx, roomID, server string, seq int64) error {
	if server == e.domain || server == "" {
		return nil
	}
	rs, err := tx.GetRoomServer(ctx, roomID, server)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return err
	case rs.UntilSeq == 0:
		return nil
	}
	return tx.UpsertRoomServer(ctx, store.RoomServer{RoomID: roomID, Server: server, SinceSeq: seq, DeliveredSeq: seq - 1})
}

// closeWindow 在 server 的最后一个成员离开时关闭窗口：投递到该离开事件为止。
func (e *Engine) closeWindow(ctx context.Context, tx store.Tx, roomID, server string, seq int64) error {
	rs, err := tx.GetRoomServer(ctx, roomID, server)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	rs.UntilSeq = seq
	return tx.UpsertRoomServer(ctx, rs)
}

// storeRemoteEvent 由镜像方保存服务器 owner 发来的已定序事件并推进连续水位；返回是否接受。
// 未知房间只接受本站用户的加入点事件（邀请，或携带快照的公开加入），发送方即为持有方；处于 left 的房间同理。
// 已知房间只接受所记录持有方的新事件；其他服务器的新事件返回可重试的 ROOM_MOVED（归属可能刚移交），并标记向所记录的持有方补发。
func (e *Engine) storeRemoteEvent(ctx context.Context, tx store.Tx, owner string, ev protocol.Event, now time.Time) (*protocol.Error, error) {
	if ev.Seq < 1 {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "room events must carry seq >= 1"), nil
	}
	room, err := tx.GetRoom(ctx, ev.Room)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if fedid.Domain(ev.Room) == e.domain {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "room %s was not created by this server", ev.Room), nil
		}
		join, ok := e.localJoinPoint(ev)
		if !ok {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "unknown room %s", ev.Room), nil
		}
		// 群资料、准入策略、置顶与成员在推进水位时由 importJoinSnapshot 导入。
		room = store.Room{
			ID: ev.Room, Role: store.RoleMirror, OwnerDomain: owner, Kind: join.room.Kind, Name: join.room.Name,
			JoinRule: string(adapterv1.JoinRuleInvite), State: store.RoomActive,
			LastSeq: ev.Seq - 1, BaseSeq: ev.Seq - 1, AppliedSeq: ev.Seq - 1, CreatedAt: now, UpdatedAt: now,
		}
		if room.Kind == "" {
			room.Kind = string(adapterv1.RoomKindGroup)
		}
		if err := tx.InsertRoom(ctx, room); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case ev.Seq <= room.LastSeq && e.alreadyStored(ctx, tx, ev):
		return nil, nil // 移交前后两个持有方可能重复投递同一事件。
	case room.Role == store.RoleOwner:
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "room %s is owned by this server", ev.Room), nil
	case room.State == store.RoomArchived:
		return protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is archived", ev.Room), nil
	case room.State == store.RoomLeft && ev.Seq > room.LastSeq:
		if _, ok := e.localJoinPoint(ev); !ok {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "this server has no members in room %s", ev.Room), nil
		}
		// 再次加入：窗口之间的事件不可见，以本次事件为新的加入点。
		room.State, room.LastSeq, room.BaseSeq, room.AppliedSeq = store.RoomActive, ev.Seq-1, ev.Seq-1, ev.Seq-1
		room.BackfillNeeded, room.OwnerDomain = false, owner
	case room.OwnerDomain != owner:
		if !room.BackfillNeeded && room.State == store.RoomActive {
			room.BackfillNeeded, room.BackfillAttempts, room.BackfillNextAt, room.UpdatedAt = true, 0, time.Time{}, now
			if err := tx.UpdateRoom(ctx, room); err != nil {
				return nil, err
			}
		}
		pe := protocol.Errorf(http.StatusMisdirectedRequest, protocol.CodeRoomMoved, true, "room %s is owned by %s as far as this server knows", ev.Room, room.OwnerDomain)
		pe.Owner = room.OwnerDomain
		return pe, nil
	}

	if ev.Seq <= room.BaseSeq {
		return nil, nil // 加入点之前的事件：忽略但确认，避免对端重复投递。
	}
	if _, err := tx.InsertEvent(ctx, storedEvent(ev), now); err != nil {
		if errors.Is(err, store.ErrConflict) {
			e.log.Error("conflicting event from owner", "room", ev.Room, "seq", ev.Seq, "event", ev.ID, "error", err)
			return protocol.Errorf(http.StatusConflict, protocol.CodeInvalidRequest, false, "conflicting event at seq %d", ev.Seq), nil
		}
		return nil, err
	}
	return nil, e.advanceMirror(ctx, tx, room, now)
}

// alreadyStored 判断同一序号上已存储的正是该事件。
func (e *Engine) alreadyStored(ctx context.Context, tx store.Tx, ev protocol.Event) bool {
	stored, err := tx.GetEvent(ctx, ev.Room, ev.Seq)
	return err == nil && stored.ID == ev.ID
}

// storeTombstone 为无法通过校验的持有方事件占位，保持序号连续；应用时跳过。
func (e *Engine) storeTombstone(ctx context.Context, tx store.Tx, roomID string, seq int64, now time.Time) error {
	room, err := tx.GetRoom(ctx, roomID)
	if err != nil {
		return err
	}
	if seq <= room.BaseSeq {
		return nil
	}
	id := fmt.Sprintf("invalid:%s:%d", roomID, seq)
	if _, err := tx.InsertEvent(ctx, store.Event{RoomID: roomID, Seq: seq, ID: id, Type: "invalid", Body: []byte(`{}`), Invalid: true}, now); err != nil && !errors.Is(err, store.ErrConflict) {
		return err
	}
	return e.advanceMirror(ctx, tx, room, now)
}

// advanceMirror 把镜像方的连续水位推进到最高可连续的序号，按序执行状态影响；仍有缺口时标记需要补发。
func (e *Engine) advanceMirror(ctx context.Context, tx store.Tx, room store.Room, now time.Time) error {
	for {
		next, err := tx.GetEvent(ctx, room.ID, room.LastSeq+1)
		if errors.Is(err, store.ErrNotFound) {
			break
		}
		if err != nil {
			return err
		}
		room.LastSeq = next.Seq
		if !next.Invalid {
			ev, err := decodeEvent(next)
			if err != nil {
				return err
			}
			if err := e.applyStateEffects(ctx, tx, &room, ev, now); err != nil {
				return err
			}
		}
	}
	maxSeq, err := tx.MaxStoredSeq(ctx, room.ID)
	if err != nil {
		return err
	}
	if maxSeq > room.LastSeq && !room.BackfillNeeded {
		room.BackfillNeeded, room.BackfillAttempts, room.BackfillNextAt = true, 0, time.Time{}
	}
	room.UpdatedAt = now
	return tx.UpdateRoom(ctx, room)
}

// joinPoint 是加入点事件携带的快照：接收方服务器从该事件的序号起可见房间。
type joinPoint struct {
	// target 是被邀请或加入的用户。
	target  string
	room    protocol.RoomInfo
	members []protocol.MemberEntry
}

// decodeJoinPoint 解析携带快照的邀请或公开加入事件；其他事件返回 false。
func decodeJoinPoint(ev protocol.Event) (joinPoint, bool) {
	switch ev.Type {
	case adapterv1.EventRoomInvite:
		c, ok := decodeContent[protocol.InviteContent](ev)
		return joinPoint{target: c.Target, room: c.Room, members: c.Members}, ok
	case adapterv1.EventMemberJoin:
		c, ok := decodeContent[protocol.MemberContent](ev)
		if !ok || c.Room == nil {
			return joinPoint{}, false
		}
		return joinPoint{target: c.Target, room: *c.Room, members: c.Members}, true
	}
	return joinPoint{}, false
}

// localJoinPoint 判断事件是否为本站用户的加入点。
func (e *Engine) localJoinPoint(ev protocol.Event) (joinPoint, bool) {
	jp, ok := decodeJoinPoint(ev)
	if !ok {
		return joinPoint{}, false
	}
	name, domain, err := fedid.ParseUser(jp.target)
	return jp, err == nil && domain == e.domain && name != ""
}

// importJoinSnapshot 由镜像方在加入点导入房间状态与成员快照：加入前的历史不可见，当前状态只能来自快照。
func (e *Engine) importJoinSnapshot(ctx context.Context, tx store.Tx, room *store.Room, ev protocol.Event) error {
	if room.Role != store.RoleMirror || ev.Seq != room.BaseSeq+1 {
		return nil
	}
	jp, ok := decodeJoinPoint(ev)
	if !ok {
		return nil
	}
	if ev.Seq > room.ProfileSeq {
		if jp.room.Name != "" {
			room.Name = jp.room.Name
		}
		room.Topic, room.AvatarMediaID, room.ProfileSeq = jp.room.Topic, jp.room.AvatarMediaID, ev.Seq
	}
	room.Predecessor = jp.room.Predecessor
	if a := jp.room.Access; a != nil && ev.Seq > room.AccessSeq {
		if validJoinRule(a.JoinRule) {
			room.JoinRule = string(a.JoinRule)
		}
		room.Listed, room.BotAdmission, room.AccessSeq = a.Listed, a.BotAdmission, ev.Seq
	}
	if ev.Seq > room.PinsSeq {
		room.Pins, room.PinsSeq = nil, ev.Seq
		if jp.room.Pins != nil {
			room.Pins = jp.room.Pins.MessageIDs
		}
	}
	// 再次加入时，上一个窗口遗留的成员可能已在不可见区间内离开，以快照为准。
	stale, err := tx.ListMembers(ctx, room.ID, true)
	if err != nil {
		return err
	}
	for _, m := range stale {
		if slices.ContainsFunc(jp.members, func(entry protocol.MemberEntry) bool { return entry.User == m.UserID }) {
			continue
		}
		m.Active, m.UpdatedSeq = false, ev.Seq
		if err := tx.UpsertMember(ctx, m); err != nil {
			return err
		}
	}
	for _, m := range jp.members {
		if err := upsertActiveMember(ctx, tx, room.ID, m.User, m.Role, m.IsBot, ev.Seq); err != nil {
			return err
		}
	}
	return nil
}
