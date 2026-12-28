package federation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const (
	// maxTransferServers 限制一次移交涉及的参与服务器数量。
	maxTransferServers = 1000
	// transferRetention 是接任方在移出方不再查询后保留准备状态的时长。
	transferRetention = 24 * time.Hour
	// maxOwnerRedirects 是未参与房间的服务器按 ROOM_MOVED 改投的最大次数。
	maxOwnerRedirects = 3
)

// TransferInfo 描述一次归属移交的进度（供管理接口与 CLI 使用）。
type TransferInfo struct {
	// FederationRoomID 是移交的联邦房间 ID。
	FederationRoomID string `json:"federation_room_id"`
	// LocalRoomID 是本地房间 ID；未建立映射时省略。
	LocalRoomID string `json:"local_room_id,omitempty"`
	// Direction 为 out（本站移出）或 in（本站接任）。
	Direction store.TransferDirection `json:"direction"`
	// Peer 是另一端服务器域名：移出时为新持有方，接任时为原持有方。
	Peer string `json:"peer"`
	// TargetFederationID 是接任群主的用户。
	TargetFederationID string `json:"target_federation_id"`
	// State 取值：移出方为 preparing、committed、failed；接任方为 importing、ready、failed。
	State store.TransferState `json:"state"`
	// Code 与 Detail 是失败原因或进度说明；可省略。
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
	// PendingServers 是尚未确认收到移交事件的参与服务器；仅 committed 返回，为空前本站须保持在线。
	PendingServers []string  `json:"pending_servers,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func transferInfo(tr store.Transfer) TransferInfo {
	return TransferInfo{
		FederationRoomID: tr.RoomID, Direction: tr.Direction, Peer: tr.Peer, TargetFederationID: tr.Target,
		State: tr.State, Code: tr.Code, Detail: tr.Detail, CreatedAt: tr.CreatedAt, UpdatedAt: tr.UpdatedAt,
	}
}

// ListTransfers 返回本站参与的全部归属移交。
func (e *Engine) ListTransfers(ctx context.Context) ([]TransferInfo, error) {
	out := []TransferInfo{}
	err := e.store.View(ctx, func(tx store.Tx) error {
		list, err := tx.ListTransfers(ctx)
		if err != nil {
			return err
		}
		for _, tr := range list {
			info := transferInfo(tr)
			info.LocalRoomID, _ = tx.GetLocalRoomID(ctx, tr.RoomID)
			if tr.State == store.TransferCommitted {
				servers, err := tx.ListRoomServers(ctx, tr.RoomID)
				if err != nil {
					return err
				}
				for _, rs := range servers {
					if rs.UntilSeq > 0 && rs.DeliveredSeq < rs.UntilSeq {
						info.PendingServers = append(info.PendingServers, rs.Server)
					}
				}
			}
			out = append(out, info)
		}
		return nil
	})
	return out, err
}

// StartTransfer 由持有方的群主或管理员发起归属移交（ADR-0016）；对同一接任者重复发起返回当前进度。
func (e *Engine) StartTransfer(ctx context.Context, localRoomID, actorLocalUserID, target string) (TransferInfo, *protocol.Error) {
	var roomID string
	err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		roomID, err = tx.GetRoomIDByLocal(ctx, localRoomID)
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return TransferInfo{}, protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "local room %s is not federated", localRoomID)
	case err != nil:
		return TransferInfo{}, e.protocolError(err, "start transfer")
	case !fedid.ValidName(actorLocalUserID):
		return TransferInfo{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "actor %q cannot be used as a federation name", actorLocalUserID)
	}
	var tr store.Transfer
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		var err error
		tr, err = e.beginTransfer(ctx, tx, roomID, fedid.User(actorLocalUserID, e.domain), target)
		return err
	}); err != nil {
		return TransferInfo{}, e.protocolError(err, "start transfer")
	}
	notify(e.transferWake)
	return transferInfo(tr), nil
}

// CancelTransfer 取消尚未切换的移交。
func (e *Engine) CancelTransfer(ctx context.Context, localRoomID string) *protocol.Error {
	err := e.store.Update(ctx, func(tx store.Tx) error {
		roomID, err := tx.GetRoomIDByLocal(ctx, localRoomID)
		if err == nil {
			var tr store.Transfer
			if tr, err = tx.GetTransfer(ctx, roomID, store.TransferOut); err == nil {
				if tr.State == store.TransferCommitted {
					return protocol.Errorf(http.StatusConflict, protocol.CodeRoomMoved, false, "room %s has already been transferred to %s", roomID, tr.Peer)
				}
				return tx.DeleteTransfer(ctx, roomID, store.TransferOut)
			}
		}
		if errors.Is(err, store.ErrNotFound) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "local room %s has no pending transfer", localRoomID)
		}
		return err
	})
	if err != nil {
		return e.protocolError(err, "cancel transfer")
	}
	return nil
}

// localTransfer 处理站点发件箱中的归属移交请求。
func (e *Engine) localTransfer(ctx context.Context, ev adapterv1.OutboxEvent) error {
	var p adapterv1.RoomTransferPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil || p.TargetFederationID == "" {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid room transfer payload")
	}
	actor, err := e.localUser(ev.ActorLocalUserID)
	if err != nil {
		return err
	}
	err = e.store.Update(ctx, func(tx store.Tx) error {
		if first, err := tx.MarkOutboxSeen(ctx, ev.EventID, e.now()); err != nil || !first {
			return err
		}
		room, err := e.localRoom(ctx, tx, ev)
		if err != nil {
			return err
		}
		_, err = e.beginTransfer(ctx, tx, room.ID, actor, p.TargetFederationID)
		return permanentIfProtocol(err)
	})
	if err == nil {
		notify(e.transferWake)
	}
	return err
}

// permanentIfProtocol 把不可重试的协议错误转换为发件箱的永久错误。
func permanentIfProtocol(err error) error {
	var pe *protocol.Error
	if errors.As(err, &pe) && !pe.Retryable {
		return permanent(pe.Code, "%s", pe.Message)
	}
	return err
}

// beginTransfer 校验发起权限并登记移交；能力与互通检查由后台 transferStep 完成。
func (e *Engine) beginTransfer(ctx context.Context, tx store.Tx, roomID, actor, target string) (store.Transfer, error) {
	room, err := tx.GetRoom(ctx, roomID)
	if err != nil {
		return store.Transfer{}, err
	}
	if perr, err := e.checkTransfer(ctx, tx, room, actor, target); perr != nil || err != nil {
		return store.Transfer{}, errors.Join(err, asError(perr))
	}
	prev, err := tx.GetTransfer(ctx, roomID, store.TransferOut)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.Transfer{}, err
	}
	if err == nil && prev.State == store.TransferPreparing {
		if prev.Target == target {
			return prev, nil
		}
		return store.Transfer{}, protocol.Errorf(http.StatusConflict, protocol.CodeInvalidRequest, false, "room %s is already being transferred to %s", roomID, prev.Target)
	}
	now := e.now()
	tr := store.Transfer{
		RoomID: roomID, Direction: store.TransferOut, Peer: fedid.Domain(target), Target: target, Actor: actor,
		State: store.TransferPreparing, CreatedAt: now, UpdatedAt: now,
	}
	return tr, tx.UpsertTransfer(ctx, tr)
}

// asError 避免把 nil *protocol.Error 装箱成非 nil 的 error。
func asError(perr *protocol.Error) error {
	if perr == nil {
		return nil
	}
	return perr
}

// checkTransfer 校验房间可移交、发起者有权限且接任者仍是合格的远端成员。
func (e *Engine) checkTransfer(ctx context.Context, tx store.Tx, room store.Room, actor, target string) (*protocol.Error, error) {
	deny := func(format string, args ...any) *protocol.Error {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, format, args...)
	}
	_, peer, err := fedid.ParseUser(target)
	switch {
	case err != nil:
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid transfer target %q", target), nil
	case room.Role != store.RoleOwner:
		return deny("room %s is owned by %s", room.ID, room.OwnerDomain), nil
	case room.State != store.RoomActive:
		return protocol.Errorf(http.StatusConflict, protocol.CodeRoomArchived, false, "room %s is archived", room.ID), nil
	case room.Kind == string(adapterv1.RoomKindDirect):
		return deny("direct message rooms cannot be transferred"), nil
	case !e.capable(adapterv1.CapabilityCoreRoomTransfer):
		return deny("this site does not support room transfer"), nil
	case peer == e.domain:
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "transfer target must be hosted on another server"), nil
	case !e.isPeerAllowed(peer):
		return protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %s is not an allowed peer", peer), nil
	}
	if blocked, err := tx.IsBlocked(ctx, store.BlockKindServer, peer); err != nil || blocked {
		return deny("server %s is blocked", peer), err
	}
	if m, err := tx.GetMember(ctx, room.ID, actor); err != nil || !m.Active || !isRoomAdmin(m.Role) {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		return deny("%s lacks room admin permissions", actor), nil
	}
	if m, err := tx.GetMember(ctx, room.ID, target); err != nil || !m.Active {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "%s is not an active member", target), nil
	}
	return nil, nil
}

// transferStep 推进到期的移交准备，并定序本站接任后仍在队列中的本地提交。
func (e *Engine) transferStep(ctx context.Context) bool {
	progressed := e.drainOwnedSubmits(ctx)
	var due []store.Transfer
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		due, err = tx.ListDueTransfers(ctx, e.now())
		return err
	}); err != nil {
		e.log.Error("list transfers", "error", err)
		return false
	}
	for _, tr := range due {
		if ctx.Err() != nil {
			return false
		}
		if tr.Direction == store.TransferOut {
			progressed = e.prepareOutbound(ctx, tr) || progressed
		} else {
			progressed = e.prepareInbound(ctx, tr) || progressed
		}
	}
	return progressed
}

// saveTransfer 更新仍处于 from 状态的移交；期间被取消或替换时不写入。
func (e *Engine) saveTransfer(ctx context.Context, tr store.Transfer, from store.TransferState) bool {
	saved := false
	err := e.store.Update(ctx, func(tx store.Tx) error {
		saved = false
		cur, err := tx.GetTransfer(ctx, tr.RoomID, tr.Direction)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (cur.State != from || cur.Target != tr.Target || cur.Peer != tr.Peer || !cur.CreatedAt.Equal(tr.CreatedAt))) {
			return nil
		}
		if err != nil {
			return err
		}
		if tr.Direction == store.TransferIn {
			tr.UpdatedAt = cur.UpdatedAt // 接任方的更新时间表示移出方最近一次查询。
			if !slices.Equal(tr.Servers, cur.Servers) {
				tr.Servers, tr.State = cur.Servers, store.TransferImporting // 参与服务器在检查期间变化，重新确认。
			}
		}
		saved = true
		return tx.UpsertTransfer(ctx, tr)
	})
	if err != nil {
		e.log.Error("persist transfer", "room", tr.RoomID, "error", err)
	}
	return saved && err == nil
}

// failTransfer 终止移交并记录原因。
func (e *Engine) failTransfer(ctx context.Context, tr store.Transfer, code, format string, args ...any) {
	from := tr.State
	tr.State, tr.Code, tr.Detail, tr.UpdatedAt = store.TransferFailed, code, fmt.Sprintf(format, args...), e.now()
	e.log.Warn("room transfer failed", "room", tr.RoomID, "direction", tr.Direction, "peer", tr.Peer, "code", code, "reason", tr.Detail)
	e.saveTransfer(ctx, tr, from)
}

// waitTransfer 记录进度并在退避后重试；failed 为 true 时按失败递增退避。
func (e *Engine) waitTransfer(ctx context.Context, tr store.Transfer, failed bool, code, detail string) {
	now := e.now()
	if failed {
		tr.Attempts++
	} else {
		tr.Attempts = 0
	}
	tr.Code, tr.Detail, tr.UpdatedAt, tr.NextAttemptAt = code, detail, now, now.Add(e.backoff(max(tr.Attempts, 1)))
	e.saveTransfer(ctx, tr, tr.State)
}

// openWindows 返回可见窗口仍开放的参与服务器。
func openWindows(ctx context.Context, tx store.Tx, roomID string) ([]store.RoomServer, error) {
	servers, err := tx.ListRoomServers(ctx, roomID)
	return slices.DeleteFunc(servers, func(rs store.RoomServer) bool { return rs.UntilSeq > 0 }), err
}

func serverNames(servers []store.RoomServer) []string {
	out := make([]string, 0, len(servers))
	for _, rs := range servers {
		out = append(out, rs.Server)
	}
	return out
}

// prepareOutbound 由持有方检查能力、查询接任方进度，就绪后定序移交事件；返回是否完成切换。
func (e *Engine) prepareOutbound(ctx context.Context, tr store.Transfer) bool {
	var (
		perr    *protocol.Error
		servers []string
	)
	if err := e.store.View(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, tr.RoomID)
		if err != nil {
			return err
		}
		if perr, err = e.checkTransfer(ctx, tx, room, tr.Actor, tr.Target); err != nil || perr != nil {
			return err
		}
		open, err := openWindows(ctx, tx, tr.RoomID)
		servers = serverNames(open)
		return err
	}); err != nil {
		e.log.Error("read transfer state", "room", tr.RoomID, "error", err)
		return false
	}
	if perr != nil {
		e.failTransfer(ctx, tr, perr.Code, "%s", perr.Message)
		return false
	}
	for _, server := range servers {
		if e.peerCaps == nil {
			return false
		}
		caps, err := e.peerCaps(ctx, server)
		if err != nil {
			e.waitTransfer(ctx, tr, true, protocol.CodeNetwork, fmt.Sprintf("capabilities of %s are unknown: %v", server, err))
			return false
		}
		missing := ""
		switch {
		case !slices.Contains(caps, protocol.CapabilityTransferFollow):
			missing = protocol.CapabilityTransferFollow
		case server == tr.Peer && !slices.Contains(caps, adapterv1.CapabilityCoreRoomTransfer):
			missing = adapterv1.CapabilityCoreRoomTransfer
		}
		if missing != "" {
			e.failTransfer(ctx, tr, protocol.CodePermissionDenied, "server %s does not declare %s", server, missing)
			return false
		}
	}
	resp, err := e.remote.Transfer(ctx, tr.Peer, tr.RoomID, protocol.TransferRequest{Target: tr.Target, Servers: servers})
	if err != nil {
		if pe := s2s.AsError(err); pe.Retryable {
			e.waitTransfer(ctx, tr, true, pe.Code, pe.Message)
		} else {
			e.failTransfer(ctx, tr, pe.Code, "%s refused: %s", tr.Peer, pe.Message)
		}
		return false
	}
	if resp.Status != protocol.TransferReady {
		e.waitTransfer(ctx, tr, false, "", truncateUTF8(resp.Detail, 1024))
		return false
	}
	return e.commitTransfer(ctx, tr, servers)
}

// commitTransfer 在一个事务内复核条件并定序移交事件，本站随即成为镜像方。
func (e *Engine) commitTransfer(ctx context.Context, tr store.Transfer, prepared []string) bool {
	now := e.now()
	var (
		committed bool
		perr      *protocol.Error
		wake      []store.RoomServer
	)
	err := e.store.Update(ctx, func(tx store.Tx) error {
		committed, perr = false, nil
		cur, err := tx.GetTransfer(ctx, tr.RoomID, store.TransferOut)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (cur.State != store.TransferPreparing || cur.Target != tr.Target)) {
			return nil // 已被取消。
		}
		if err != nil {
			return err
		}
		room, err := tx.GetRoom(ctx, tr.RoomID)
		if err != nil {
			return err
		}
		if perr, err = e.checkTransfer(ctx, tx, room, tr.Actor, tr.Target); err != nil || perr != nil {
			return err
		}
		open, err := openWindows(ctx, tx, tr.RoomID)
		if err != nil || !slices.Equal(serverNames(open), prepared) {
			return err // 参与服务器在准备后变化：下一轮以新的列表重新确认。
		}
		// 新持有方不接手卡片，移交前了结。
		if err := e.withdrawCards(ctx, tx, &room, store.OpenCardFilter{}, now); err != nil {
			return err
		}
		members, err := tx.ListMembers(ctx, room.ID, true)
		if err != nil {
			return err
		}
		c := protocol.TransferContent{
			NewOwner: tr.Peer, Target: tr.Target, FinalSeq: room.LastSeq + 1, Room: roomInfo(room),
			Members: make([]protocol.TransferMember, 0, len(members)),
			Servers: []protocol.TransferServer{{Server: e.domain, SinceSeq: 1}},
		}
		for _, m := range members {
			role := m.Role
			if m.UserID == tr.Target {
				role = string(adapterv1.MemberRoleOwner)
			}
			entry := protocol.TransferMember{MemberEntry: protocol.MemberEntry{User: m.UserID, Role: role, IsBot: m.IsBot}}
			if mutedNow(m, now) {
				entry.Muted, entry.MutedUntil = true, m.MutedUntil
			}
			c.Members = append(c.Members, entry)
		}
		for _, rs := range open {
			if rs.Server != tr.Peer {
				c.Servers = append(c.Servers, protocol.TransferServer{Server: rs.Server, SinceSeq: rs.SinceSeq})
			}
		}
		ev := protocol.Event{
			ID: fedid.NewEventID(e.domain, now), Type: adapterv1.EventRoomTransfer, Room: room.ID, Sender: tr.Actor,
			OriginTS: now.UnixMilli(), Content: mustJSON(c), FallbackText: "群聊已移交至 " + tr.Peer,
		}
		if err := e.appendEvent(ctx, tx, &room, &ev, now); err != nil {
			return err
		}
		cur.State, cur.Servers, cur.Code, cur.Detail, cur.Attempts, cur.UpdatedAt = store.TransferCommitted, prepared, "", "", 0, now
		if err := tx.UpsertTransfer(ctx, cur); err != nil {
			return err
		}
		committed, wake = true, open
		return nil
	})
	switch {
	case err != nil:
		e.log.Error("commit transfer", "room", tr.RoomID, "error", err)
	case perr != nil:
		e.failTransfer(ctx, tr, perr.Code, "%s", perr.Message)
	case committed:
		e.log.Info("room transferred", "room", tr.RoomID, "new_owner", tr.Peer, "target", tr.Target)
		e.wakeApply()
		notify(e.knockWake)
		for _, rs := range wake {
			e.wakeDeliver(rs.Server)
		}
	}
	return committed
}

// Transfer 实现接任方的移交准备端点：登记请求并返回进度，历史导入与互通检查由后台完成。
func (e *Engine) Transfer(ctx context.Context, origin, roomID string, req protocol.TransferRequest) (protocol.TransferResponse, *protocol.Error) {
	deny := func(format string, args ...any) *protocol.Error {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, format, args...)
	}
	_, domain, err := fedid.ParseUser(req.Target)
	if err != nil || domain != e.domain || len(req.Servers) > maxTransferServers || !slices.Contains(req.Servers, e.domain) {
		return protocol.TransferResponse{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid transfer request")
	}
	for _, s := range req.Servers {
		switch {
		case !fedid.ValidDomain(s) || s == origin:
			return protocol.TransferResponse{}, protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid participant server %q", s)
		case s != e.domain && (!e.isPeerAllowed(s) || e.isBlocked(ctx, store.BlockKindServer, s)):
			return protocol.TransferResponse{}, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %s is not an allowed peer of the new owner", s)
		}
	}
	if !e.capable(adapterv1.CapabilityCoreRoomTransfer) {
		return protocol.TransferResponse{}, deny("the site of %s does not support room transfer", e.domain)
	}
	servers := slices.Sorted(slices.Values(req.Servers))
	now := e.now()
	var (
		resp   protocol.TransferResponse
		failed *protocol.Error
	)
	err = e.store.Update(ctx, func(tx store.Tx) error {
		resp, failed = protocol.TransferResponse{}, nil
		room, err := tx.GetRoom(ctx, roomID)
		switch {
		case errors.Is(err, store.ErrNotFound) || (err == nil && (room.Role != store.RoleMirror || room.State != store.RoomActive)):
			return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "%s does not mirror room %s", e.domain, roomID)
		case err != nil:
			return err
		case room.OwnerDomain != origin:
			return deny("%s does not own room %s", origin, roomID)
		}
		if m, err := tx.GetMember(ctx, roomID, req.Target); errors.Is(err, store.ErrNotFound) || (err == nil && !m.Active) {
			return deny("%s is not an active member", req.Target)
		} else if err != nil {
			return err
		}
		tr, err := tx.GetTransfer(ctx, roomID, store.TransferIn)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		switch {
		case err != nil || tr.Peer != origin || tr.Target != req.Target:
			tr = store.Transfer{
				RoomID: roomID, Direction: store.TransferIn, Peer: origin, Target: req.Target, Servers: servers,
				State: store.TransferImporting, CreatedAt: now,
			}
		case tr.State == store.TransferFailed:
			// 失败原因只回报一次；移出方重新发起时从头准备。
			failed = protocol.Errorf(http.StatusForbidden, tr.Code, false, "%s", tr.Detail)
			return tx.DeleteTransfer(ctx, roomID, store.TransferIn)
		case !slices.Equal(tr.Servers, servers) || (tr.State == store.TransferReady && tr.Cursor < room.BaseSeq):
			// 参与服务器变化，或本站在准备期间离开后以新的加入点重新加入。
			tr.Servers, tr.State, tr.NextAttemptAt = servers, store.TransferImporting, time.Time{}
		}
		tr.UpdatedAt = now
		resp.Status, resp.Detail = protocol.TransferPreparing, tr.Detail
		if tr.State == store.TransferReady {
			resp = protocol.TransferResponse{Status: protocol.TransferReady}
		}
		return tx.UpsertTransfer(ctx, tr)
	})
	if err != nil {
		return protocol.TransferResponse{}, e.protocolError(err, "transfer")
	}
	if failed != nil {
		return protocol.TransferResponse{}, failed
	}
	notify(e.transferWake)
	return resp, nil
}

// prepareInbound 由接任方补齐加入点之前的历史、确认与其余参与服务器互通并校验日志；返回是否应立即继续。
func (e *Engine) prepareInbound(ctx context.Context, tr store.Transfer) bool {
	var room store.Room
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		room, err = tx.GetRoom(ctx, tr.RoomID)
		return err
	}); err != nil {
		e.log.Error("read transfer state", "room", tr.RoomID, "error", err)
		return false
	}
	if room.Role != store.RoleMirror || room.OwnerDomain != tr.Peer {
		_ = e.store.Update(ctx, func(tx store.Tx) error { return tx.DeleteTransfer(ctx, tr.RoomID, store.TransferIn) })
		return false
	}
	if tr.Cursor < room.BaseSeq {
		return e.importHistory(ctx, tr, room)
	}
	for _, server := range tr.Servers {
		if server == e.domain {
			continue
		}
		// 以一次签名请求确认对端可达且信任本站；对端不是持有方，正常应答就是 ROOM_NOT_FOUND。
		_, err := e.remote.Backfill(ctx, server, tr.RoomID, math.MaxInt32, 1)
		if err == nil {
			continue
		}
		switch pe := s2s.AsError(err); {
		case pe.Code == protocol.CodePeerNotAllowed:
			e.failTransfer(ctx, tr, pe.Code, "server %s does not allow %s as a peer", server, e.domain)
			return false
		case pe.Retryable || pe.Status == http.StatusUnauthorized:
			e.waitTransfer(ctx, tr, true, pe.Code, fmt.Sprintf("server %s is not reachable: %s", server, pe.Message))
			return false
		}
	}
	var (
		ready   bool
		invalid int64
	)
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		ready = false
		room, err := tx.GetRoom(ctx, tr.RoomID)
		if err != nil {
			return err
		}
		var valid int64
		if valid, invalid, err = tx.CountEvents(ctx, tr.RoomID, room.LastSeq); err != nil || invalid > 0 {
			return err
		}
		// 加入点须先写入站点：切换后本站不再按镜像方导入快照。
		if valid != room.LastSeq || room.AppliedSeq <= room.BaseSeq {
			return nil
		}
		ready = true
		return replayPolls(ctx, tx, room, e.now())
	}); err != nil {
		e.log.Error("verify imported history", "room", tr.RoomID, "error", err)
		return false
	}
	switch {
	case invalid > 0:
		e.failTransfer(ctx, tr, protocol.CodePermissionDenied, "%d events of the room log were rejected by %s", invalid, e.domain)
	case !ready:
		e.waitTransfer(ctx, tr, false, "", "waiting for the room log to catch up")
	default:
		tr.State, tr.Code, tr.Detail, tr.Attempts = store.TransferReady, "", "", 0
		if e.saveTransfer(ctx, tr, store.TransferImporting) {
			e.log.Info("ready to take over room", "room", tr.RoomID, "from", tr.Peer)
		}
	}
	return false
}

// importHistory 拉取一页加入点之前的事件；只进入事件日志，不写入站点。
func (e *Engine) importHistory(ctx context.Context, tr store.Transfer, room store.Room) bool {
	resp, err := e.remote.Backfill(ctx, tr.Peer, tr.RoomID, tr.Cursor, protocol.DefaultBackfillLimit)
	if err != nil {
		pe := s2s.AsError(err)
		e.waitTransfer(ctx, tr, true, pe.Code, "history import: "+pe.Message)
		return false
	}
	now := e.now()
	cursor := tr.Cursor
	err = e.store.Update(ctx, func(tx store.Tx) error {
		cursor = tr.Cursor
		for _, ev := range resp.Events {
			if ev.Seq > room.BaseSeq {
				break
			}
			if perr := protocol.ValidateEnvelope(ev, true); perr != nil || ev.Room != room.ID || ev.Seq != cursor+1 {
				return protocol.Errorf(http.StatusForbidden, protocol.CodeInvalidRequest, false, "history is not usable after seq %d", cursor)
			}
			if _, err := tx.InsertEvent(ctx, storedEvent(ev), now); errors.Is(err, store.ErrConflict) {
				return protocol.Errorf(http.StatusForbidden, protocol.CodeInvalidRequest, false, "history conflicts with the local log at seq %d", ev.Seq)
			} else if err != nil {
				return err
			}
			cursor = ev.Seq
		}
		return nil
	})
	var pe *protocol.Error
	switch {
	case errors.As(err, &pe):
		e.failTransfer(ctx, tr, pe.Code, "%s", pe.Message)
		return false
	case err != nil:
		e.log.Error("persist imported history", "room", tr.RoomID, "error", err)
		return false
	case cursor == tr.Cursor:
		e.waitTransfer(ctx, tr, true, "", fmt.Sprintf("importing history: %d/%d", cursor, room.BaseSeq))
		return false
	}
	tr.Cursor, tr.Attempts, tr.Code, tr.Detail = cursor, 0, "", fmt.Sprintf("importing history: %d/%d", cursor, room.BaseSeq)
	return e.saveTransfer(ctx, tr, store.TransferImporting)
}

// replayPolls 按序重放投票事件，使接任方拥有加入点之前的投票与选票状态；重放幂等。
func replayPolls(ctx context.Context, tx store.Tx, room store.Room, now time.Time) error {
	for after := int64(0); after < room.LastSeq; {
		batch, err := tx.ListEvents(ctx, room.ID, after, room.LastSeq, 500)
		if err != nil || len(batch) == 0 {
			return err
		}
		for _, s := range batch {
			after = s.Seq
			if s.Type != adapterv1.EventExtPollCreate && s.Type != adapterv1.EventExtPollVote && s.Type != adapterv1.EventExtPollClose {
				continue
			}
			ev, err := decodeEvent(s)
			if err != nil {
				return err
			}
			if err := applyPollStateEffect(ctx, tx, &room, ev, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyTransferStateEffect 按移交事件切换归属：旧持有方转为镜像方，接任方开始定序，其余镜像方改向新持有方提交。
func (e *Engine) applyTransferStateEffect(ctx context.Context, tx store.Tx, room *store.Room, ev protocol.Event, now time.Time) error {
	c, ok := decodeContent[protocol.TransferContent](ev)
	if !ok || c.NewOwner == "" || fedid.Domain(c.Target) != c.NewOwner || c.FinalSeq != ev.Seq || ev.Origin() != room.OwnerDomain {
		e.log.Error("ignored malformed room transfer", "room", room.ID, "seq", ev.Seq, "owner", room.OwnerDomain)
		return nil
	}
	if err := upsertRole(ctx, tx, room.ID, c.Target, string(adapterv1.MemberRoleOwner), ev.Seq); err != nil {
		return err
	}
	wasOwner := room.Role == store.RoleOwner
	room.OwnerDomain = c.NewOwner
	switch {
	case wasOwner:
		room.Role = store.RoleMirror
		room.BaseSeq = -1 // 完整日志都在本站，不存在加入点。
		servers, err := openWindows(ctx, tx, room.ID)
		if err != nil {
			return err
		}
		for _, rs := range servers {
			rs.UntilSeq = ev.Seq
			if err := tx.UpsertRoomServer(ctx, rs); err != nil {
				return err
			}
		}
		// 待审申请不随房间移交：按过期了结，申请人向新持有方重新提交。
		knocks, err := tx.ListRoomPendingKnocks(ctx, store.KnockIn, room.ID)
		if err != nil {
			return err
		}
		for _, k := range knocks {
			if err := settleKnock(ctx, tx, k, protocol.KnockExpired, "", true, now); err != nil {
				return err
			}
		}
		return nil
	case c.NewOwner == e.domain:
		return e.takeOver(ctx, tx, room, ev, c)
	default:
		room.BackfillNeeded, room.BackfillAttempts, room.BackfillNextAt = true, 0, time.Time{}
		_, err := tx.ReassignSubmits(ctx, room.ID, c.NewOwner)
		return err
	}
}

func upsertRole(ctx context.Context, tx store.Tx, roomID, user, role string, seq int64) error {
	m, err := tx.GetMember(ctx, roomID, user)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	m.Role, m.UpdatedSeq = role, seq
	return tx.UpsertMember(ctx, m)
}

// takeOver 由接任方以移交快照接管房间。日志不完整（未经准备就被指定）时归档：无法定序也无法为他人补发。
func (e *Engine) takeOver(ctx context.Context, tx store.Tx, room *store.Room, ev protocol.Event, c protocol.TransferContent) error {
	valid, _, err := tx.CountEvents(ctx, room.ID, ev.Seq)
	if err != nil {
		return err
	}
	for _, dir := range []store.TransferDirection{store.TransferIn, store.TransferOut} {
		if err := tx.DeleteTransfer(ctx, room.ID, dir); err != nil {
			return err
		}
	}
	if valid != ev.Seq {
		e.log.Error("room was transferred to this server without preparation, archived", "room", room.ID, "seq", ev.Seq, "stored", valid)
		room.State = store.RoomArchived
		return tx.DeleteRoomSubmits(ctx, room.ID)
	}
	room.Role, room.BaseSeq = store.RoleOwner, 0
	room.BackfillNeeded, room.BackfillAttempts, room.BackfillNextAt = false, 0, time.Time{}
	if c.Room.Name != "" {
		room.Name = c.Room.Name
	}
	room.Topic, room.AvatarMediaID, room.Pins, room.Predecessor = c.Room.Topic, c.Room.AvatarMediaID, nil, c.Room.Predecessor
	if c.Room.Pins != nil {
		room.Pins = c.Room.Pins.MessageIDs
	}
	if a := c.Room.Access; a != nil && validJoinRule(a.JoinRule) {
		room.JoinRule, room.Listed, room.BotAdmission = string(a.JoinRule), a.Listed, a.BotAdmission
	}
	room.ProfileSeq, room.PinsSeq, room.AccessSeq = ev.Seq, ev.Seq, ev.Seq

	present := map[string]bool{}
	for _, m := range c.Members {
		present[m.User] = true
		if err := upsertActiveMember(ctx, tx, room.ID, m.User, m.Role, m.IsBot, ev.Seq); err != nil {
			return err
		}
		cur, err := tx.GetMember(ctx, room.ID, m.User)
		if err != nil {
			return err
		}
		if cur.Muted, cur.MutedUntil = m.Muted, m.MutedUntil; !m.Muted {
			cur.MutedUntil = nil
		}
		if err := tx.UpsertMember(ctx, cur); err != nil {
			return err
		}
	}
	members, err := tx.ListMembers(ctx, room.ID, true)
	if err != nil {
		return err
	}
	for _, m := range members {
		if !present[m.UserID] {
			m.Active, m.UpdatedSeq = false, ev.Seq
			if err := tx.UpsertMember(ctx, m); err != nil {
				return err
			}
		}
	}
	for _, s := range c.Servers {
		if s.Server == e.domain || !fedid.ValidDomain(s.Server) {
			continue
		}
		rs := store.RoomServer{RoomID: room.ID, Server: s.Server, SinceSeq: max(s.SinceSeq, 1), DeliveredSeq: ev.Seq}
		// 本站曾是持有方且尚未向该服务器投递完：从原位置继续，不留缺口。
		if prev, err := tx.GetRoomServer(ctx, room.ID, s.Server); err == nil && prev.DeliveredSeq < prev.UntilSeq {
			rs.DeliveredSeq = max(prev.DeliveredSeq, rs.SinceSeq-1)
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := tx.UpsertRoomServer(ctx, rs); err != nil {
			return err
		}
	}
	moved, err := tx.ReassignSubmits(ctx, room.ID, e.domain)
	if err == nil {
		e.log.Info("took over room", "room", room.ID, "from", ev.Origin(), "final_seq", ev.Seq, "queued_submits", moved)
	}
	return err
}

// drainOwnedSubmits 定序本站接任前排队、尚未得到旧持有方结果的提交：完整日志保证同一事件不会定序两次。
func (e *Engine) drainOwnedSubmits(ctx context.Context) bool {
	var items []store.SubmitItem
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		items, err = tx.ListDueSubmits(ctx, e.domain, e.now(), protocol.MaxSubmitBatch)
		return err
	}); err != nil {
		e.log.Error("read submit queue", "owner", e.domain, "error", err)
		return false
	}
	if len(items) == 0 {
		return false
	}
	evs := make([]protocol.Event, len(items))
	outcomes := make([]submitOutcome, len(items))
	rooms := map[string][]int{}
	for i, item := range items {
		if err := json.Unmarshal(item.Body, &evs[i]); err != nil {
			evs[i] = protocol.Event{ID: item.EventID, Room: item.RoomID}
			outcomes[i].err = protocol.Errorf(0, protocol.CodeInvalidRequest, false, "corrupt submit item: %v", err)
			continue
		}
		rooms[item.RoomID] = append(rooms[item.RoomID], i)
	}
	for roomID, index := range rooms {
		batch := make([]protocol.Event, 0, len(index))
		for _, i := range index {
			batch = append(batch, evs[i])
		}
		for n, res := range e.submitRoom(ctx, e.domain, roomID, batch) {
			outcomes[index[n]] = res
		}
	}
	return e.settleSubmits(ctx, e.domain, items, evs, outcomes)
}

// notOwned 回答针对本站不再（或尚未）持有的房间的请求。tx 可见的移交状态决定错误类型。
func (e *Engine) notOwned(ctx context.Context, tx store.Tx, roomID string) error {
	room, err := tx.GetRoom(ctx, roomID)
	if errors.Is(err, store.ErrNotFound) {
		return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "room %s is not owned by this server", roomID)
	}
	if err != nil {
		return err
	}
	if _, err := tx.GetTransfer(ctx, roomID, store.TransferIn); err == nil {
		return protocol.Errorf(http.StatusServiceUnavailable, protocol.CodeServiceUnavailable, true, "room %s is being transferred to this server", roomID)
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if out, err := tx.GetTransfer(ctx, roomID, store.TransferOut); err == nil && out.State == store.TransferCommitted {
		pe := protocol.Errorf(http.StatusMisdirectedRequest, protocol.CodeRoomMoved, true, "room %s is now owned by %s", roomID, room.OwnerDomain)
		pe.Owner = room.OwnerDomain
		return pe
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return protocol.Errorf(http.StatusNotFound, protocol.CodeRoomNotFound, false, "room %s is not owned by this server", roomID)
}

// roomError 转换房间请求的错误。其他服务器已应用移交事件而本站尚未（SERVICE_UNAVAILABLE）时，
// 同时向旧持有方补发，请求方稍后重试即可成功。
func (e *Engine) roomError(ctx context.Context, err error, roomID, op string) *protocol.Error {
	pe := e.protocolError(err, op)
	if pe.Code == protocol.CodeServiceUnavailable {
		var owner string
		e.updateRoom(ctx, roomID, func(r *store.Room) {
			if r.Role == store.RoleMirror && !r.BackfillNeeded {
				r.BackfillNeeded, r.BackfillAttempts, r.BackfillNextAt = true, 0, time.Time{}
			}
			owner = r.OwnerDomain
		})
		if owner != "" {
			e.wakeBackfill(owner)
		}
	}
	return pe
}

// checkMovedRoomGuest 在房间 ID 的域名不是本站时，拒绝让不识别归属移交的服务器新加入：它会因来源域名不符而拒收全部事件。
// 能力未知（对端不可达）时放行，由后续投递结果判定。
func (e *Engine) checkMovedRoomGuest(ctx context.Context, roomID, user string) *protocol.Error {
	server := fedid.Domain(user)
	if roomID == "" || fedid.Domain(roomID) == e.domain || server == e.domain || server == "" || e.peerCaps == nil || !e.isPeerAllowed(server) {
		return nil
	}
	participates := false
	_ = e.store.View(ctx, func(tx store.Tx) error {
		room, err := tx.GetRoom(ctx, roomID)
		if err != nil || room.Role != store.RoleOwner {
			participates = true // 不由本站定序，交给持有方判断。
			return err
		}
		rs, err := tx.GetRoomServer(ctx, roomID, server)
		participates = err == nil && rs.UntilSeq == 0
		return nil
	})
	if participates {
		return nil
	}
	if caps, err := e.peerCaps(ctx, server); err == nil && !slices.Contains(caps, protocol.CapabilityTransferFollow) {
		return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "server %s does not support transferred rooms", server)
	}
	return nil
}

// checkEventGuest 对提交的邀请与公开加入执行 checkMovedRoomGuest。
func (e *Engine) checkEventGuest(ctx context.Context, ev protocol.Event) *protocol.Error {
	switch ev.Type {
	case adapterv1.EventRoomInvite:
		if c, ok := decodeContent[protocol.InviteContent](ev); ok {
			return e.checkMovedRoomGuest(ctx, ev.Room, c.Target)
		}
	case adapterv1.EventMemberJoin:
		return e.checkMovedRoomGuest(ctx, ev.Room, ev.Sender)
	}
	return nil
}

// ownerChanged 在本站应用归属移交后唤醒新持有方对应的工作者。
func (e *Engine) ownerChanged(room store.Room) {
	if room.Role == store.RoleOwner {
		notify(e.transferWake)
		return
	}
	e.wakeBackfill(room.OwnerDomain)
	e.wakeSubmit(room.OwnerDomain)
}

// applyTransferToSite 把归属切换写入站点：移交两端切换联邦角色，其余站点更新镜像房间的持有方。
func (e *Engine) applyTransferToSite(ctx context.Context, room store.Room, local string, ev protocol.Event) error {
	var c protocol.TransferContent
	if err := json.Unmarshal(ev.Content, &c); err != nil || c.NewOwner == "" {
		return permanent("INVALID_EVENT", "invalid transfer content")
	}
	var actor string
	role := adapterv1.FederationRoleMirror
	switch e.domain {
	case c.NewOwner:
		actor, role = c.Target, adapterv1.FederationRoleOwner
	case ev.Origin():
		actor = ev.Sender
	}
	if actor == "" {
		room.OwnerDomain = c.NewOwner
		if _, err := e.upsertMirrorRoom(ctx, room); err != nil {
			return siteError(err)
		}
	} else {
		if role == adapterv1.FederationRoleOwner && room.State == store.RoomArchived {
			return nil // 未经准备的移交已被归档，见 takeOver。
		}
		name, _, _ := strings.Cut(actor, "@")
		if _, err := e.site.EnableFederation(ctx, local, adapterv1.EnableFederationRequest{
			ActorLocalUserID: name, FederationRoomID: room.ID, Role: role, OwnerDomain: c.NewOwner,
		}); err != nil {
			return siteError(err)
		}
	}
	if err := e.applyMemberFull(ctx, local, c.Target, adapterv1.MemberChangeRequest{
		EventFederationID: ev.ID, Action: adapterv1.MemberActionRole, ActorFederationID: ev.Sender, Role: adapterv1.MemberRoleOwner, Seq: ev.Seq,
	}); err != nil {
		return err
	}
	if role != adapterv1.FederationRoleOwner {
		return nil
	}
	// 加入点之前发生的禁言此前未告知本站，接管后由本站的群主管理。
	for _, m := range c.Members {
		if !m.Muted {
			continue
		}
		if err := e.applyMemberFull(ctx, local, m.User, adapterv1.MemberChangeRequest{
			EventFederationID: fedid.DeterministicULID(ev.ID+"|mute|"+m.User) + "@" + ev.Origin(),
			Action:            adapterv1.MemberActionMute, ActorFederationID: ev.Sender, MutedUntil: m.MutedUntil, Seq: ev.Seq,
		}); err != nil {
			return err
		}
	}
	return nil
}

// purgeTransfers 清理移出方已不再查询的接任准备；已补齐的历史保留在事件日志中。
func (e *Engine) purgeTransfers(ctx context.Context) {
	if err := e.store.Update(ctx, func(tx store.Tx) error {
		return tx.DeleteStaleInboundTransfers(ctx, e.now().Add(-transferRetention))
	}); err != nil {
		e.log.Error("purge stale transfers", "error", err)
	}
}
