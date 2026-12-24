package federation

import (
	"context"
	"net/http"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// DirectoryItem 是站点查询对端房间目录得到的一个房间。
type DirectoryItem struct {
	// FederationRoomID 是联邦房间 ID，加入或申请时原样传回。
	FederationRoomID string `json:"federation_room_id"`
	// OwnerDomain 是持有方域名，即被查询的对端。
	OwnerDomain string `json:"owner_domain"`
	// Name 是群名。
	Name string `json:"name"`
	// Topic 是群简介。
	Topic string `json:"topic,omitempty"`
	// AvatarURL 是经本机边车代理的群头像签名访问地址；没有头像时省略。
	AvatarURL string `json:"avatar_url,omitempty"`
	// MemberCount 是所有参与站点的活跃成员总数。
	MemberCount int64 `json:"member_count"`
	// JoinRule 是入群规则（invite、knock 或 public）。
	JoinRule adapterv1.JoinRule `json:"join_rule"`
	// BotAdmission 表示是否允许机器人成员加入。
	BotAdmission bool `json:"bot_admission"`
}

// DirectoryPage 是一页对端房间目录。
type DirectoryPage struct {
	// Items 按联邦房间 ID 升序排列。
	Items []DirectoryItem `json:"items"`
	// HasMore 表示还有后续页，以最后一项的 federation_room_id 作为 after 继续查询。
	HasMore bool `json:"has_more"`
}

// Directory 实现持有方的房间目录端点：只列出本站自己持有的房间，从不转发其他站点的目录（ADR-0015）。
func (e *Engine) Directory(ctx context.Context, after string, limit int) (protocol.DirectoryResponse, *protocol.Error) {
	resp := protocol.DirectoryResponse{Rooms: []protocol.DirectoryRoom{}}
	if !e.capable(adapterv1.CapabilityExtDirectory) {
		return resp, nil
	}
	err := e.store.View(ctx, func(tx store.Tx) error {
		rooms, err := tx.ListDirectoryRooms(ctx, after, limit+1)
		if err != nil {
			return err
		}
		if resp.HasMore = len(rooms) > limit; resp.HasMore {
			rooms = rooms[:limit]
		}
		for _, r := range rooms {
			members, err := tx.CountActiveMembers(ctx, r.ID)
			if err != nil {
				return err
			}
			policy := roomAccessPolicy(r)
			resp.Rooms = append(resp.Rooms, protocol.DirectoryRoom{
				RoomID: r.ID, Name: r.Name, Topic: r.Topic, AvatarMediaID: r.AvatarMediaID,
				MemberCount: members, JoinRule: string(policy.JoinRule), BotAdmission: policy.BotAdmission,
			})
		}
		return nil
	})
	if err != nil {
		return protocol.DirectoryResponse{}, e.protocolError(err, "directory")
	}
	return resp, nil
}

// PeerDirectory 供本地站点查询指定对端的房间目录。
func (e *Engine) PeerDirectory(ctx context.Context, peer, after string, limit int) (DirectoryPage, *protocol.Error) {
	if !e.isPeerAllowed(peer) || e.isBlocked(ctx, store.BlockKindServer, peer) {
		return DirectoryPage{}, protocol.Errorf(http.StatusForbidden, protocol.CodePeerNotAllowed, false, "server %q is not an allowed peer", peer)
	}
	if !e.peerCapable(ctx, peer, adapterv1.CapabilityExtDirectory) {
		return DirectoryPage{}, protocol.Errorf(http.StatusConflict, string(adapterv1.ErrorCodeCapabilityUnsupported), false, "server %s does not offer a room directory", peer)
	}
	resp, err := e.remote.Directory(ctx, peer, after, limit)
	if err != nil {
		return DirectoryPage{}, s2s.AsError(err)
	}
	page := DirectoryPage{Items: make([]DirectoryItem, 0, len(resp.Rooms)), HasMore: resp.HasMore}
	for _, r := range resp.Rooms {
		// 只接受形式合法的房间，防止不合规对端把任意字符串送进站点界面。
		if _, _, err := fedid.ParseULIDRef(r.RoomID); err != nil || !validJoinRule(adapterv1.JoinRule(r.JoinRule)) {
			e.log.Warn("skip malformed directory entry", "peer", peer, "room", r.RoomID)
			continue
		}
		page.Items = append(page.Items, DirectoryItem{
			FederationRoomID: r.RoomID, OwnerDomain: peer, Name: r.Name, Topic: r.Topic, AvatarURL: e.signMediaURL(r.AvatarMediaID),
			MemberCount: r.MemberCount, JoinRule: adapterv1.JoinRule(r.JoinRule), BotAdmission: r.BotAdmission,
		})
	}
	return page, nil
}
