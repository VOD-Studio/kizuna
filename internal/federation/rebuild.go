package federation

import (
	"context"
	"errors"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/store"
)

const rebuildPage = 200

// RebuildReport 汇总一次映射重建。
type RebuildReport struct {
	Rooms    int `json:"rooms"`
	Users    int `json:"users"`
	Messages int `json:"messages"`
	// RecoveredMirrorRooms 是房间状态丢失、已从站点数据恢复并将向持有方补发的镜像房间数。
	RecoveredMirrorRooms int `json:"recovered_mirror_rooms"`
	// OrphanOwnerRooms 是站点记录为本站持有、但边车没有事件日志的房间：只能从快照恢复。
	OrphanOwnerRooms []string `json:"orphan_owner_rooms,omitempty"`
}

type rebuildRoom struct {
	room    adapterv1.Room
	members []adapterv1.RoomMember
	maxSeq  int64
	msgs    []adapterv1.MessageRecord
}

// RebuildMappings 依据站点持久化的 federation_id 全量重建房间、用户与消息映射（ADR-0005）。
// 先从站点读取全部数据，再在单个事务内替换映射表；房间状态与事件日志不受影响。
func (e *Engine) RebuildMappings(ctx context.Context) (RebuildReport, error) {
	var (
		rooms  []rebuildRoom
		shadow []adapterv1.ShadowUser
		report RebuildReport
	)
	for after := ""; ; {
		page, err := e.site.ListFederatedRooms(ctx, after, rebuildPage)
		if err != nil {
			return report, err
		}
		for _, r := range page.Items {
			if r.FederationRoomID == "" {
				continue
			}
			rr := rebuildRoom{room: r}
			for msgAfter := ""; ; {
				msgs, err := e.site.ListRoomMessages(ctx, r.LocalRoomID, msgAfter, rebuildPage)
				if err != nil {
					return report, err
				}
				for _, m := range msgs.Items {
					rr.msgs = append(rr.msgs, m)
					rr.maxSeq = max(rr.maxSeq, m.Seq)
				}
				if !msgs.HasMore || msgs.NextCursor == "" || msgs.NextCursor == msgAfter {
					break
				}
				msgAfter = msgs.NextCursor
			}
			rooms = append(rooms, rr)
		}
		if !page.HasMore || page.NextCursor == "" || page.NextCursor == after {
			break
		}
		after = page.NextCursor
	}
	for after := ""; ; {
		page, err := e.site.ListShadowUsers(ctx, after, rebuildPage)
		if err != nil {
			return report, err
		}
		shadow = append(shadow, page.Items...)
		if !page.HasMore || page.NextCursor == "" || page.NextCursor == after {
			break
		}
		after = page.NextCursor
	}

	// 需要恢复状态的镜像房间：用站点成员列表重建成员表，序号从站点已有的最高消息序号继续。
	var known map[string]bool
	if err := e.store.View(ctx, func(tx store.Tx) error {
		all, err := tx.ListRooms(ctx)
		known = make(map[string]bool, len(all))
		for _, r := range all {
			known[r.ID] = true
		}
		return err
	}); err != nil {
		return report, err
	}
	for i := range rooms {
		if !known[rooms[i].room.FederationRoomID] && rooms[i].room.Role == adapterv1.FederationRoleMirror {
			members, err := e.site.ListRoomMembers(ctx, rooms[i].room.LocalRoomID)
			if err != nil {
				return report, err
			}
			rooms[i].members = members.Items
		}
	}

	now := e.now()
	err := e.store.Update(ctx, func(tx store.Tx) error {
		if err := tx.ClearMappings(ctx); err != nil {
			return err
		}
		for _, rr := range rooms {
			r := rr.room
			if err := tx.SetRoomMapping(ctx, r.FederationRoomID, r.LocalRoomID); err != nil {
				return err
			}
			report.Rooms++
			for _, m := range rr.msgs {
				if m.FederationID == "" {
					continue
				}
				if err := tx.UpsertMessageMapping(ctx, store.MessageMapping{FederationID: m.FederationID, RoomID: r.FederationRoomID, LocalMessageID: m.LocalMessageID, Seq: m.Seq}); err != nil {
					return err
				}
				report.Messages++
			}
			if _, err := tx.GetRoom(ctx, r.FederationRoomID); err == nil {
				continue
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if r.Role == adapterv1.FederationRoleOwner {
				report.OrphanOwnerRooms = append(report.OrphanOwnerRooms, r.FederationRoomID)
				continue
			}
			if err := e.recoverMirrorRoom(ctx, tx, rr, now); err != nil {
				return err
			}
			report.RecoveredMirrorRooms++
		}
		for _, u := range shadow {
			nextRefresh := now
			if u.Anonymized {
				nextRefresh = time.Time{}
			}
			if err := tx.UpsertUserMapping(ctx, store.UserMapping{
				FederationID: u.FederationID, LocalUserID: u.LocalUserID, DisplayName: u.DisplayName,
				AvatarURL: u.AvatarURL, AvatarMediaID: u.AvatarMediaID, IsBot: u.IsBot, Badges: normalizeProfileBadges(u.Badges), Anonymized: u.Anonymized,
				ProfileStale: !u.Anonymized, NextRefreshAt: nextRefresh, UpdatedAt: now,
			}); err != nil {
				return err
			}
			report.Users++
		}
		return nil
	})
	if err != nil {
		return RebuildReport{}, err
	}
	for _, id := range report.OrphanOwnerRooms {
		e.log.Error("owned room has no event log; restore the sidecar database from a snapshot", "room", id)
	}
	e.log.Info("mappings rebuilt", "rooms", report.Rooms, "users", report.Users, "messages", report.Messages, "recovered_mirror_rooms", report.RecoveredMirrorRooms)
	notify(e.refreshWake)
	for _, p := range e.peers {
		e.wakeBackfill(p)
	}
	return report, nil
}

// recoverMirrorRoom 在边车丢失镜像房间状态时，从站点数据恢复：已应用水位取站点最高消息序号，随后向持有方补发。
// 应用到站点严格按序，因此最高消息序号之前的事件都已应用；之后的事件重放时由站点按 federation_id 幂等。
func (e *Engine) recoverMirrorRoom(ctx context.Context, tx store.Tx, rr rebuildRoom, now time.Time) error {
	r := rr.room
	state := store.RoomActive
	if r.ReadOnly {
		state = store.RoomArchived
	}
	joinRule := string(adapterv1.JoinRuleInvite)
	listed, botAdmission := false, false
	if r.Access != nil {
		if validJoinRule(r.Access.JoinRule) {
			joinRule = string(r.Access.JoinRule)
		}
		listed = r.Access.Listed
		botAdmission = r.Access.BotAdmission
	}
	var pins []string
	if r.Pins != nil {
		pins = r.Pins.MessageIDs
	}
	if err := tx.InsertRoom(ctx, store.Room{
		ID: r.FederationRoomID, Role: store.RoleMirror, OwnerDomain: r.OwnerDomain, Kind: string(r.Kind),
		Name: r.Name, Topic: r.Topic, AvatarMediaID: r.AvatarMediaID, ProfileSeq: rr.maxSeq,
		JoinRule: joinRule, Listed: listed, BotAdmission: botAdmission, AccessSeq: rr.maxSeq,
		Pins: pins, PinsSeq: rr.maxSeq, State: state,
		LastSeq: rr.maxSeq, BaseSeq: rr.maxSeq, AppliedSeq: rr.maxSeq, BackfillNeeded: state == store.RoomActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		return err
	}
	for _, m := range rr.members {
		user := m.FederationID
		if !m.IsShadow {
			if !fedid.ValidName(m.LocalUserID) {
				continue
			}
			user = fedid.User(m.LocalUserID, e.domain)
		}
		if user == "" {
			continue
		}
		if err := tx.UpsertMember(ctx, store.Member{RoomID: r.FederationRoomID, UserID: user, Domain: fedid.Domain(user), Role: string(m.Role), IsBot: m.IsBot, Active: m.Active, SinceSeq: rr.maxSeq, UpdatedSeq: rr.maxSeq}); err != nil {
			return err
		}
	}
	return nil
}
