package federation

import (
	"context"
	"errors"
	"fmt"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// ErrAlreadyMirror 表示本地房间已作为其他服务器房间的镜像，不能再由本站持有。
var ErrAlreadyMirror = errors.New("room is a mirror of another server's room")

// FederateRoom 为本地房间开启联邦（ADR-0007 第 6 条）：生成联邦房间 ID 并调用站点开启，
// 站点随后在同一事务内写入 kizuna.room.federated 发件箱事件，边车据此建立持有方状态。重复调用幂等。
func (e *Engine) FederateRoom(ctx context.Context, localRoomID, actorLocalUserID string) (adapterv1.Room, error) {
	if !fedid.ValidName(actorLocalUserID) {
		return adapterv1.Room{}, fmt.Errorf("actor %q cannot be used as a federation name", actorLocalUserID)
	}
	room, err := e.site.GetRoom(ctx, localRoomID)
	if err != nil {
		return adapterv1.Room{}, err
	}
	switch {
	case room.Federated && room.Role == adapterv1.FederationRoleOwner && room.FederationRoomID != "":
		return room, nil
	case room.Role == adapterv1.FederationRoleMirror:
		return adapterv1.Room{}, ErrAlreadyMirror
	}
	return e.site.EnableFederation(ctx, localRoomID, adapterv1.EnableFederationRequest{
		ActorLocalUserID: actorLocalUserID,
		FederationRoomID: fedid.NewRoomID(e.domain, e.now()),
		Role:             adapterv1.FederationRoleOwner,
		OwnerDomain:      e.domain,
	})
}

// Stats 是引擎运行状态摘要，供健康检查与运维使用。
type Stats struct {
	OwnedRooms     int `json:"owned_rooms"`
	MirrorRooms    int `json:"mirror_rooms"`
	PendingSubmits int `json:"pending_submits"`
	// UnappliedEvents 是已落库但尚未写入本地站点的事件数。
	UnappliedEvents int64 `json:"unapplied_events"`
	// UndeliveredEvents 是本站定序、尚未被各参与服务器确认的事件数之和。
	UndeliveredEvents int64 `json:"undelivered_events"`
	// DeadLetters 是当前死信表中的事件总数。
	DeadLetters int `json:"dead_letters"`
	// PendingPeerRequests 是等待运维处理的对接申请数。
	PendingPeerRequests int `json:"pending_peer_requests"`
}

// Stats 汇总运行状态。
func (e *Engine) Stats(ctx context.Context) (Stats, error) {
	var s Stats
	err := e.store.View(ctx, func(tx store.Tx) error {
		rooms, err := tx.ListRooms(ctx)
		if err != nil {
			return err
		}
		for _, r := range rooms {
			if r.Role == store.RoleOwner {
				s.OwnedRooms++
			} else {
				s.MirrorRooms++
			}
			// 已移出的房间在移交前的事件投递完之前仍计入。
			servers, err := tx.ListRoomServers(ctx, r.ID)
			if err != nil {
				return err
			}
			for _, rs := range servers {
				end := r.LastSeq
				if rs.UntilSeq > 0 {
					end = min(end, rs.UntilSeq)
				}
				s.UndeliveredEvents += max(0, end-rs.DeliveredSeq)
			}
			s.UnappliedEvents += r.LastSeq - r.AppliedSeq
		}
		if s.PendingSubmits, err = tx.CountSubmits(ctx); err != nil {
			return err
		}
		if s.PendingPeerRequests, err = tx.CountPeerRequests(ctx, store.PeerRequestPending); err != nil {
			return err
		}
		s.DeadLetters, err = tx.CountDeadLetters(ctx)
		return err
	})
	return s, err
}

// DeadLetters 返回最近的死信。
func (e *Engine) DeadLetters(ctx context.Context, limit int) ([]store.DeadLetter, error) {
	var out []store.DeadLetter
	err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		out, err = tx.ListDeadLetters(ctx, limit)
		return err
	})
	return out, err
}
