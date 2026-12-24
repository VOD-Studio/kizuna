package federation

import (
	"context"
	"encoding/json"
	"errors"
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

// maxTombstoneReason 是归档说明的字节上限。
const maxTombstoneReason = 1024

// ContinuationInfo 是续建房间的结果。
type ContinuationInfo struct {
	// LocalRoomID 是新房间的站点房间 ID。
	LocalRoomID string `json:"local_room_id"`
	// FederationRoomID 是新房间的联邦房间 ID。
	FederationRoomID string `json:"federation_room_id"`
	// PredecessorFederationRoomID 是原房间的联邦房间 ID。
	PredecessorFederationRoomID string `json:"predecessor_federation_room_id"`
	// Skipped 列出未能邀请的原成员，仅在本次调用建立房间时返回。
	Skipped []SkippedInvite `json:"skipped,omitempty"`
}

// SkippedInvite 是续建时未能邀请的原成员。
type SkippedInvite struct {
	User   string `json:"user"`
	Reason string `json:"reason"`
}

// ContinueRoom 为持有方失联的镜像房间建立由本站持有的续建房间，并归档原镜像（ADR-0016）。
// 新房间 ID 先落库再请求站点，任一步骤失败后重复调用都会接着完成，不会建立第二个房间。
func (e *Engine) ContinueRoom(ctx context.Context, localRoomID, actorLocalUserID string) (ContinuationInfo, *protocol.Error) {
	fail := func(status int, code, format string, args ...any) (ContinuationInfo, *protocol.Error) {
		return ContinuationInfo{}, protocol.Errorf(status, code, false, format, args...)
	}
	if !fedid.ValidName(actorLocalUserID) {
		return fail(http.StatusBadRequest, protocol.CodeInvalidRequest, "actor %q cannot be used as a federation name", actorLocalUserID)
	}
	if !e.capable(adapterv1.CapabilityCoreRoomContinuation) {
		return fail(http.StatusForbidden, protocol.CodePermissionDenied, "this site does not support room continuation")
	}
	actor := fedid.User(actorLocalUserID, e.domain)
	var (
		room   store.Room
		member store.Member
		other  string
	)
	err := e.store.View(ctx, func(tx store.Tx) error {
		other = ""
		roomID, err := tx.GetRoomIDByLocal(ctx, localRoomID)
		if err != nil {
			return err
		}
		if room, err = tx.GetRoom(ctx, roomID); err != nil {
			return err
		}
		if member, err = tx.GetMember(ctx, roomID, actor); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		rooms, err := tx.ListRooms(ctx)
		for _, r := range rooms {
			if r.Predecessor == roomID && r.ID != room.Successor && r.State == store.RoomActive {
				other = r.ID
			}
		}
		return err
	})
	ours := room.Successor != "" && fedid.Domain(room.Successor) == e.domain
	switch {
	case errors.Is(err, store.ErrNotFound):
		return fail(http.StatusNotFound, protocol.CodeRoomNotFound, "local room %s is not federated", localRoomID)
	case err != nil:
		return ContinuationInfo{}, e.protocolError(err, "continue room")
	case !member.Active:
		return fail(http.StatusForbidden, protocol.CodeSenderNotMember, "%s is not an active member", actor)
	case room.Role != store.RoleMirror:
		return fail(http.StatusForbidden, protocol.CodePermissionDenied, "room %s is owned by this server", room.ID)
	case room.Kind == string(adapterv1.RoomKindDirect):
		return fail(http.StatusForbidden, protocol.CodePermissionDenied, "direct message rooms cannot be continued")
	case room.State != store.RoomActive && (!ours || room.State != store.RoomArchived):
		return fail(http.StatusConflict, protocol.CodeRoomArchived, "room %s is archived", room.ID)
	case other != "":
		return fail(http.StatusConflict, protocol.CodeInvalidRequest, "room %s has already been continued as %s", room.ID, other)
	}
	if !ours {
		if perr := e.ownerGone(ctx, room); perr != nil {
			return ContinuationInfo{}, perr
		}
		if room.Successor, err = e.reserveSuccessor(ctx, room.ID); err != nil {
			return ContinuationInfo{}, e.protocolError(err, "continue room")
		}
	}

	created, err := e.site.ContinueRoom(ctx, localRoomID, adapterv1.ContinueRoomRequest{
		ActorLocalUserID: actorLocalUserID, FederationRoomID: room.Successor, OwnerDomain: e.domain,
	})
	if err != nil {
		if !site.IsRetryable(err) && room.State == store.RoomActive {
			e.updateRoom(ctx, room.ID, func(r *store.Room) { r.Successor = "" })
		}
		return ContinuationInfo{}, siteProtocolError(err)
	}
	info := ContinuationInfo{LocalRoomID: created.LocalRoomID, FederationRoomID: room.Successor, PredecessorFederationRoomID: room.ID}
	if room.State == store.RoomActive {
		if info.Skipped, err = e.openContinuation(ctx, room, created, actor); err != nil {
			return ContinuationInfo{}, e.protocolError(err, "continue room")
		}
	}
	if _, err := e.site.SetRoomSuccessor(ctx, localRoomID, adapterv1.SetRoomSuccessorRequest{
		SuccessorFederationRoomID: room.Successor, SuccessorOwnerDomain: e.domain,
	}); err != nil && !site.IsStatus(err, http.StatusNotFound) {
		return ContinuationInfo{}, siteProtocolError(err)
	}
	return info, nil
}

// siteProtocolError 把站点错误转换为协议错误，保留是否可重试。
func siteProtocolError(err error) *protocol.Error {
	return protocol.Errorf(http.StatusBadGateway, "SITE_REJECTED", site.IsRetryable(err), "%v", err)
}

// ownerGone 确认持有方已不再提供该房间；仍可达时返回拒绝续建的错误。
func (e *Engine) ownerGone(ctx context.Context, room store.Room) *protocol.Error {
	_, err := e.remote.Backfill(ctx, room.OwnerDomain, room.ID, room.LastSeq, 1)
	if err != nil {
		pe := s2s.AsError(err)
		if pe.Code == protocol.CodeRoomNotFound || pe.Code == protocol.CodeNetwork || pe.Status >= http.StatusInternalServerError {
			return nil
		}
		if pe.Code == protocol.CodeRoomMoved {
			e.updateRoom(ctx, room.ID, func(r *store.Room) { r.BackfillNeeded, r.BackfillNextAt = true, time.Time{} })
			e.wakeBackfill(room.OwnerDomain)
		}
	}
	return protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "owner %s of room %s is still reachable, ask its admins to transfer the room instead", room.OwnerDomain, room.ID)
}

// reserveSuccessor 为原房间分配续建房间 ID；并发调用得到同一个 ID。
func (e *Engine) reserveSuccessor(ctx context.Context, roomID string) (string, error) {
	var successor string
	err := e.store.Update(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, roomID)
		if err != nil {
			return err
		}
		if room.State != store.RoomActive || room.Role != store.RoleMirror {
			return protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s can no longer be continued", roomID)
		}
		if room.Successor == "" {
			room.Successor, room.UpdatedAt = fedid.NewRoomID(e.domain, e.now()), e.now()
		}
		successor = room.Successor
		return tx.UpdateRoom(ctx, room)
	})
	return successor, err
}

// openContinuation 在一个事务内建立续建房间、邀请原成员、归档原镜像并排队退出通知；返回未能邀请的成员。
func (e *Engine) openContinuation(ctx context.Context, origin store.Room, created adapterv1.Room, actor string) ([]SkippedInvite, error) {
	local, err := e.site.ListRoomMembers(ctx, created.LocalRoomID)
	if err != nil {
		return nil, siteProtocolError(err)
	}
	now := e.now()
	var (
		skipped []SkippedInvite
		servers []store.RoomServer
		invited int
	)
	err = e.store.Update(ctx, func(tx store.Tx) error {
		skipped, servers, invited = nil, nil, 0
		old, err := tx.GetRoom(ctx, origin.ID)
		if err != nil || old.State != store.RoomActive {
			return err // 并发的另一次调用已经完成。
		}
		room, err := tx.GetRoom(ctx, origin.Successor)
		switch {
		case errors.Is(err, store.ErrNotFound):
			room = store.Room{
				ID: origin.Successor, Role: store.RoleOwner, OwnerDomain: e.domain, Kind: string(adapterv1.RoomKindGroup),
				Name: old.Name, Topic: old.Topic, AvatarMediaID: old.AvatarMediaID,
				JoinRule: old.JoinRule, Listed: old.Listed, BotAdmission: old.BotAdmission,
				Predecessor: old.ID, State: store.RoomActive, CreatedAt: now, UpdatedAt: now,
			}
			if err := tx.InsertRoom(ctx, room); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			// 站点发件箱中的 kizuna.room.federated 先一步登记了房间。
			room.Predecessor, room.UpdatedAt = old.ID, now
			if err := tx.UpdateRoom(ctx, room); err != nil {
				return err
			}
		}
		if err := tx.SetRoomMapping(ctx, room.ID, created.LocalRoomID); err != nil {
			return err
		}
		if err := e.importLocalMembers(ctx, tx, room.ID, local.Items); err != nil {
			return err
		}
		members, err := tx.ListMembers(ctx, old.ID, true)
		if err != nil {
			return err
		}
		for _, m := range members {
			if m.Domain == e.domain {
				continue
			}
			err := tx.Savepoint(ctx, func() error {
				if blocked, err := tx.IsBlocked(ctx, store.BlockKindServer, m.Domain); err != nil {
					return err
				} else if blocked {
					return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "server %s is blocked", m.Domain)
				}
				cur, err := tx.GetRoom(ctx, room.ID)
				if err != nil {
					return err
				}
				invite := protocol.Event{
					ID: fedid.NewEventID(e.domain, now), Type: adapterv1.EventRoomInvite, Room: room.ID, Sender: actor, OriginTS: now.UnixMilli(),
					Content: mustJSON(protocol.InviteContent{Target: m.UserID, TargetIsBot: m.IsBot, Role: string(adapterv1.MemberRoleMember), Members: []protocol.MemberEntry{}}),
				}
				invite.FallbackText = defaultFallback(invite)
				_, _, err = e.sequence(ctx, tx, cur, invite, now)
				return err
			})
			var pe *protocol.Error
			switch {
			case errors.As(err, &pe) && !pe.Retryable:
				skipped = append(skipped, SkippedInvite{User: m.UserID, Reason: pe.Message})
			case err != nil:
				return err
			default:
				invited++
			}
		}
		if servers, err = tx.ListRoomServers(ctx, room.ID); err != nil {
			return err
		}

		old.State, old.UpdatedAt = store.RoomArchived, now
		if err := tx.UpdateRoom(ctx, old); err != nil {
			return err
		}
		if err := tx.DeleteRoomSubmits(ctx, old.ID); err != nil {
			return err
		}
		out := protocol.Event{
			ID: fedid.NewEventID(e.domain, now), Type: adapterv1.EventRoomUnfederated, Room: old.ID, Sender: actor, OriginTS: now.UnixMilli(),
			Content:      mustJSON(protocol.UnfederateContent{FederationRoomID: old.ID, Successor: room.ID}),
			FallbackText: "已在 " + e.domain + " 续建房间",
		}
		return tx.EnqueueSubmit(ctx, store.SubmitItem{RoomID: old.ID, Owner: old.OwnerDomain, EventID: out.ID, Body: out.Marshal(), CreatedAt: now})
	})
	if err != nil {
		return nil, err
	}
	e.log.Info("room continued", "room", origin.Successor, "predecessor", origin.ID, "lost_owner", origin.OwnerDomain, "invited", invited, "skipped", len(skipped))
	e.wakeApply()
	e.wakeSubmit(origin.OwnerDomain)
	for _, rs := range servers {
		e.wakeDeliver(rs.Server)
	}
	return skipped, nil
}

// localContinue 处理站点发件箱中的续建请求；ContinueRoom 自身幂等，重复事件不会再次建立房间。
func (e *Engine) localContinue(ctx context.Context, ev adapterv1.OutboxEvent) error {
	if _, perr := e.ContinueRoom(ctx, ev.LocalRoomID, ev.ActorLocalUserID); perr != nil {
		return permanentIfProtocol(perr)
	}
	return e.markSeen(ctx, ev.EventID)
}

// TombstoneRoom 由持有方管理员归档房间并指向续建房间（由本地管理接口与 CLI 调用）。
func (e *Engine) TombstoneRoom(ctx context.Context, localRoomID, actorLocalUserID string, p adapterv1.RoomTombstonePayload) *protocol.Error {
	err := e.localTombstone(ctx, adapterv1.OutboxEvent{
		EventID: "local:" + fedid.NewEventID(e.domain, e.now()), LocalRoomID: localRoomID, ActorLocalUserID: actorLocalUserID,
		OccurredAt: e.now(), Payload: mustJSON(p),
	})
	var perm *permanentError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &perm):
		status := http.StatusForbidden
		switch perm.code {
		case protocol.CodeInvalidRequest:
			status = http.StatusBadRequest
		case string(adapterv1.ErrorCodeNotFound):
			status = http.StatusNotFound
		case protocol.CodeRoomArchived:
			status = http.StatusConflict
		}
		return protocol.Errorf(status, perm.code, false, "%s", perm.msg)
	default:
		return e.protocolError(err, "tombstone room")
	}
}

// localTombstone 处理持有方管理员发出的墓碑事件。
func (e *Engine) localTombstone(ctx context.Context, ev adapterv1.OutboxEvent) error {
	var p adapterv1.RoomTombstonePayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid tombstone payload: %v", err)
	}
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	if !e.capable(adapterv1.CapabilityCoreRoomContinuation) {
		return permanent(protocol.CodePermissionDenied, "this site does not support room continuation")
	}
	if p.SuccessorOwnerDomain == "" {
		p.SuccessorOwnerDomain = fedid.Domain(p.SuccessorFederationRoomID)
	}
	// 镜像方的提交会被持有方拒绝，在入队前直接告知管理员。
	mirror, roomID := "", e.localRoomID(ctx, ev)
	if err := e.store.View(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, roomID)
		if err == nil && room.Role != store.RoleOwner {
			mirror = room.OwnerDomain
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil // 由 emitLocal 报告。
		}
		return err
	}); err != nil {
		return err
	}
	if mirror != "" {
		return permanent(protocol.CodePermissionDenied, "only admins of the owning server %s may archive the room", mirror)
	}
	fb := ev.FallbackText
	if strings.TrimSpace(fb) == "" {
		fb = "房间已归档，请前往续建房间"
	}
	return e.emitLocal(ctx, ev, protocol.Event{
		Type: adapterv1.EventRoomTombstone, Sender: actor, TxnID: ev.TxnID, FallbackText: fb,
		Content: mustJSON(protocol.TombstoneContent{Successor: p.SuccessorFederationRoomID, SuccessorOwner: p.SuccessorOwnerDomain, Reason: p.Reason}),
	})
}

// validTombstone 校验墓碑内容指向另一个格式正确的房间。
func validTombstone(roomID string, c protocol.TombstoneContent) bool {
	_, _, err := fedid.ParseULIDRef(c.Successor)
	return err == nil && c.Successor != roomID && fedid.ValidDomain(c.SuccessorOwner) && len(c.Reason) <= maxTombstoneReason
}

// archiveRoom 归档房间：持有方关闭全部可见窗口（投递到 seq 为止），镜像方清空提交队列。
func archiveRoom(ctx context.Context, tx store.Tx, room *store.Room, seq int64) error {
	room.State = store.RoomArchived
	if room.Role != store.RoleOwner {
		return tx.DeleteRoomSubmits(ctx, room.ID)
	}
	servers, err := openWindows(ctx, tx, room.ID)
	if err != nil {
		return err
	}
	for _, rs := range servers {
		rs.UntilSeq = seq
		if err := tx.UpsertRoomServer(ctx, rs); err != nil {
			return err
		}
	}
	return nil
}

// applyTombstoneToSite 把原房间转为只读归档并指向续建房间；站点不支持时只归档。
func (e *Engine) applyTombstoneToSite(ctx context.Context, local string, ev protocol.Event) error {
	c, ok := decodeContent[protocol.TombstoneContent](ev)
	if !ok || !validTombstone(ev.Room, c) {
		return permanent("INVALID_EVENT", "invalid tombstone content")
	}
	var err error
	if e.capable(adapterv1.CapabilityCoreRoomContinuation) {
		_, err = e.site.SetRoomSuccessor(ctx, local, adapterv1.SetRoomSuccessorRequest{
			SuccessorFederationRoomID: c.Successor, SuccessorOwnerDomain: c.SuccessorOwner, Reason: c.Reason,
		})
	} else {
		_, err = e.site.DisableFederation(ctx, local, "")
	}
	if err != nil && !site.IsStatus(err, http.StatusNotFound) {
		return siteError(err)
	}
	return nil
}
