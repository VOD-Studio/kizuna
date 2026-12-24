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

// joinTxnPrefix 是经本地接口发起的公开加入使用的 txn_id 前缀，应用时据此把成员写回站点。
const joinTxnPrefix = "kizuna-join-"

// JoinResult 是公开加入的结果。
type JoinResult struct {
	// FederationRoomID 是联邦房间 ID。
	FederationRoomID string `json:"federation_room_id"`
	// OwnerDomain 是当前持有方域名。
	OwnerDomain string `json:"owner_domain"`
	// LocalRoomID 是本地镜像房间 ID；站点暂时不可用时省略，镜像房间稍后自动建立。
	LocalRoomID string `json:"local_room_id,omitempty"`
	// JoinSeq 是该用户本次加入的事件序号；本站首个成员只能看到此序号起的历史。
	JoinSeq int64 `json:"join_seq"`
}

// JoinRoom 让本站用户直接加入对端持有的公开房间（ADR-0015）。
// owner 为空时取本机已知的持有方，未知房间取房间 ID 的域名。已是成员时直接返回，重复调用幂等。
func (e *Engine) JoinRoom(ctx context.Context, actorLocalUserID, roomID, owner string) (JoinResult, *protocol.Error) {
	_, owner, perr := e.resolveApplicant(ctx, actorLocalUserID, roomID, owner)
	if perr != nil {
		return JoinResult{}, perr
	}
	actor := fedid.User(actorLocalUserID, e.domain)
	out := JoinResult{FederationRoomID: roomID, OwnerDomain: owner}
	var known store.Room
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		if known, err = tx.GetRoom(ctx, roomID); err != nil {
			return err
		}
		m, err := tx.GetMember(ctx, roomID, actor)
		if err == nil && m.Active && known.State == store.RoomActive {
			out.JoinSeq = m.SinceSeq
		}
		return err
	}); err != nil && !errors.Is(err, store.ErrNotFound) {
		return JoinResult{}, e.protocolError(err, "join")
	}
	if known.State == store.RoomArchived {
		return JoinResult{}, protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is archived on this site", roomID)
	}

	if out.JoinSeq == 0 {
		now := e.now()
		ev := protocol.Event{
			ID: fedid.NewEventID(e.domain, now), Type: adapterv1.EventMemberJoin, Room: roomID, Sender: actor, OriginTS: now.UnixMilli(),
			TxnID: joinTxnPrefix + fedid.NewULID(now), Content: mustJSON(protocol.MemberContent{Target: actor}), FallbackText: actor + " 加入了群聊",
		}
		var joined protocol.Event
		owner, perr = e.followOwner(ctx, roomID, owner, func(owner string) error {
			var err error
			joined, err = e.remote.Submit(ctx, owner, roomID, ev)
			e.metrics.ObserveSubmit(err == nil)
			return err
		})
		if perr != nil {
			return JoinResult{}, perr
		}
		out.OwnerDomain = owner
		if joined.ID != ev.ID || joined.Room != roomID || protocol.ValidateEnvelope(joined, true) != nil {
			return JoinResult{}, protocol.Errorf(http.StatusBadGateway, protocol.CodeNetwork, true, "owner %s returned an unusable join event", owner)
		}
		var rejection *protocol.Error
		if err := e.store.Update(ctx, func(tx store.Tx) error {
			var err error
			rejection, err = e.storeRemoteEvent(ctx, tx, owner, joined, e.now())
			return err
		}); err != nil {
			// 持有方已定序：事件仍会经投递到达，重试本接口也会得到成功结果。
			return JoinResult{}, e.protocolError(err, "join")
		}
		if rejection != nil {
			return JoinResult{}, rejection
		}
		out.JoinSeq = joined.Seq
		e.wakeApply()
		e.wakeBackfill(owner)
	}

	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		known, err = tx.GetRoom(ctx, roomID)
		return err
	}); err != nil {
		return JoinResult{}, e.protocolError(err, "join")
	}
	if local, err := e.ensureLocalRoom(ctx, known); err == nil {
		out.LocalRoomID = local
	} else {
		e.log.Warn("joined room but the mirror room is not created yet", "room", roomID, "error", err)
	}
	return out, nil
}

// followOwner 向持有方发送请求；房间已移交时改向 ROOM_MOVED 给出的持有方重试，返回最终的持有方。
// 正在镜像的房间不跟随：本站须先收到移交事件，此时触发补发并返回可重试错误。
func (e *Engine) followOwner(ctx context.Context, roomID, owner string, call func(owner string) error) (string, *protocol.Error) {
	for redirects := 0; ; redirects++ {
		err := call(owner)
		if err == nil {
			return owner, nil
		}
		pe := s2s.AsError(err)
		if pe.Code != protocol.CodeRoomMoved {
			return owner, pe
		}
		mirroring := false
		_ = e.store.View(ctx, func(tx store.Tx) error {
			r, err := tx.GetRoom(ctx, roomID)
			mirroring = err == nil && r.State == store.RoomActive
			return nil
		})
		if mirroring {
			e.updateRoom(ctx, roomID, func(r *store.Room) { r.BackfillNeeded, r.BackfillNextAt = true, time.Time{} })
			e.wakeBackfill(owner)
			return owner, pe
		}
		if redirects >= maxOwnerRedirects || pe.Owner == owner || pe.Owner == e.domain || !fedid.ValidDomain(pe.Owner) {
			return owner, pe
		}
		if !e.isPeerAllowed(pe.Owner) || e.isBlocked(ctx, store.BlockKindServer, pe.Owner) {
			return owner, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "room %s moved to %s, which is not an allowed peer", roomID, pe.Owner)
		}
		owner = pe.Owner
	}
}

// resolveApplicant 校验向对端房间提交加入或入群申请的本站用户，并确定持有方域名。
func (e *Engine) resolveApplicant(ctx context.Context, actorLocalUserID, roomID, owner string) (adapterv1.LocalUser, string, *protocol.Error) {
	invalid := func(format string, args ...any) *protocol.Error {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, format, args...)
	}
	if !fedid.ValidName(actorLocalUserID) {
		return adapterv1.LocalUser{}, "", invalid("actor %q cannot be used as a federation name", actorLocalUserID)
	}
	_, domain, err := fedid.ParseULIDRef(roomID)
	if err != nil {
		return adapterv1.LocalUser{}, "", invalid("invalid federation room id %q", roomID)
	}
	_ = e.store.View(ctx, func(tx store.Tx) error {
		// 正在镜像的房间只认已记录的持有方；其余情况下调用方可以指定。
		if r, err := tx.GetRoom(ctx, roomID); err == nil && (owner == "" || r.State == store.RoomActive) {
			owner = r.OwnerDomain
		}
		return nil
	})
	if owner == "" {
		owner = domain
	}
	if owner == e.domain {
		return adapterv1.LocalUser{}, "", invalid("room %s is owned by this server, add the member on the site directly", roomID)
	}
	if !e.isPeerAllowed(owner) || e.isBlocked(ctx, store.BlockKindServer, owner) {
		return adapterv1.LocalUser{}, "", protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %s is not an allowed peer", owner)
	}
	u, err := e.site.GetLocalUser(ctx, actorLocalUserID)
	switch {
	case site.IsStatus(err, http.StatusNotFound):
		return adapterv1.LocalUser{}, "", protocol.Errorf(http.StatusNotFound, protocol.CodeUserNotFound, false, "local user %s not found", actorLocalUserID)
	case err != nil:
		return adapterv1.LocalUser{}, "", protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "site unavailable")
	case u.IsShadow:
		return adapterv1.LocalUser{}, "", protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "shadow users cannot act locally")
	}
	return u, owner, nil
}

// applyJoinSnapshot 在镜像方的加入点把房间状态与成员快照写入站点；其他事件不做任何事。
func (e *Engine) applyJoinSnapshot(ctx context.Context, room store.Room, local string, ev protocol.Event) error {
	if room.Role != store.RoleMirror || ev.Seq != room.BaseSeq+1 {
		return nil
	}
	jp, ok := decodeJoinPoint(ev)
	if !ok {
		return nil
	}
	// 再次加入时镜像房间已经存在，其资料停留在上一个窗口结束时，以当前快照刷新。
	if _, err := e.upsertMirrorRoom(ctx, room); err != nil {
		return siteError(err)
	}
	present := make(map[string]bool, len(jp.members))
	for _, m := range jp.members {
		present[m.User] = true
	}
	derived := func(user string) string {
		// 快照成员没有各自的事件，用确定性派生 ID 作为幂等键。
		return fedid.DeterministicULID(ev.ID+"|"+user) + "@" + room.OwnerDomain
	}
	existing, err := e.site.ListRoomMembers(ctx, local)
	if err != nil {
		return siteError(err)
	}
	for _, m := range existing.Items {
		if m.IsShadow && m.Active && m.FederationID != "" && !present[m.FederationID] {
			if err := e.applyMember(ctx, local, m.FederationID, adapterv1.MemberActionLeave, "", m.IsBot, derived(m.FederationID), m.FederationID, ev.Seq); err != nil {
				return err
			}
		}
	}
	for _, m := range jp.members {
		if m.User == jp.target {
			continue
		}
		if err := e.applyMember(ctx, local, m.User, adapterv1.MemberActionJoin, adapterv1.MemberRole(m.Role), m.IsBot, derived(m.User), ev.Sender, ev.Seq); err != nil {
			return err
		}
	}
	if !e.capable(adapterv1.CapabilityExtPin) || room.PinsSeq != ev.Seq {
		return nil // 站点不支持置顶，或加入点之后已有更新的置顶快照等待应用。
	}
	pins := adapterv1.RoomPins{MessageIDs: append([]string{}, room.Pins...)}
	_, err = e.site.UpdateRoomState(ctx, local, adapterv1.UpdateRoomStateRequest{
		EventFederationID: ev.ID, Seq: ev.Seq, ActorFederationID: ev.Sender, Pins: &pins,
	})
	if site.IsStatus(err, http.StatusConflict) {
		return nil
	}
	return e.classifyWriteError(ctx, err, ev.Sender, false)
}
