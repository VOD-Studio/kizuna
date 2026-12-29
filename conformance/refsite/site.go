// Package refsite 提供 Kizuna 适配接口 v1 的完整内存参考站点实现。
//
// 参考站点供一致性测试套件自检，以及后续边车端到端测试作为站点替身使用，
// 不包含任何具体业务站点的假设或依赖。
package refsite

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// 默认内置测试夹具常量，便于一致性测试套件一键自检。
const (
	DefaultLocalUserID  = "local-user-1"
	DefaultRoomID       = "local-room-1"
	DefaultPendingTxnID = "txn-seed-1"
	LoginProbePath      = "/_refsite/login"
)

// Options 配置内存参考站点实例。
type Options struct {
	// Secret 是适配接口 Bearer 鉴权共享密钥；为空时自动生成随机高熵密钥，可通过 Site.Secret 获取。
	Secret string
	// Capabilities 允许覆盖站点在 GET /capabilities 声明的能力集合；为空时启用全部 v1 能力。
	Capabilities []string
	// PushURL 若非空，写入发件箱时将异步调用该地址执行可选推送路径。
	PushURL string
	// PushClient 用于推送路径请求的 HTTP 客户端；为空时使用带 5 秒超时的默认客户端。
	PushClient *http.Client
}

type inviteKey struct {
	roomID string
	txnID  string
}

type reactionKey struct {
	msgFedID    string
	senderFedID string
	emoji       string
}

// RecordedEphemeral 记录站点收到的瞬态通道事件（供测试断言）。
type RecordedEphemeral struct {
	LocalRoomID string
	Event       adapterv1.EphemeralEventRequest
	ReceivedAt  time.Time
}

// ActiveDraft 记录参考站点当前正在展示的流式草稿状态。
type ActiveDraft struct {
	SenderFederationID string
	TxnID              string
	Rev                int64
	Body               string
	ExpiresAt          time.Time
}

type draftKey struct {
	senderFedID string
	txnID       string
}

type mediaBlob struct {
	ContentType string
	Data        []byte
}

// Site 是并发安全的内存参考站点，完整实现适配接口 v1 契约。
type Site struct {
	secret       string
	capabilities []string
	pushURL      string
	pushClient   *http.Client

	mu           sync.Mutex
	nextID       uint64
	outboxSeq    uint64
	outbox       []adapterv1.OutboxEvent
	outboxNotify chan struct{}

	users            map[string]*localUserState
	shadowByFedID    map[string]string // federation_id -> local_user_id
	shadowOrder      []string          // federation_id 按首次创建排序，用于稳定分页
	anonymizedEvts   map[string]bool
	rooms            map[string]*roomState
	roomOrder        []string          // local_room_id 按创建顺序排列
	mirrorByFedID    map[string]string // federation_room_id -> local_room_id
	mirrorOrder      []string          // federation_room_id 按首次创建排序
	invitationsByTxn map[inviteKey]adapterv1.InvitationRecord
	dmByTxn          map[string]string    // txn_id -> local_room_id
	media            map[string]mediaBlob // local_media_id -> blob
	knocks           map[string]Knock     // knock_id -> 待审入群申请
	knockResults     map[string]adapterv1.KnockResultRequest
	// botCommands 按本地用户 ID 保存机器人接受的命令。
	botCommands map[string][]adapterv1.BotCommand
	// botPolicy 保存内置允许清单；botFunctions 按登记顺序保存自定义功能。
	botPolicy    adapterv1.BotFunctionListResponse
	botFunctions []botFunction

	// callMu 保证同一 call_id 的功能只执行一次；执行时可能回调站点自身的方法，因此不能与 mu 共用。
	callMu     sync.Mutex
	botResults map[string]adapterv1.BotFunctionResult
}

type localUserState struct {
	user       adapterv1.LocalUser
	anonymized bool
	updatedAt  time.Time
}

type roomState struct {
	room            adapterv1.Room
	updatedAt       time.Time
	members         map[string]*adapterv1.RoomMember // key: local_user_id
	memberEvents    map[string]bool
	messages        map[string]*adapterv1.MessageRecord // key: local_message_id
	msgByFedID      map[string]string                   // federation_id -> local_message_id
	msgByTxn        map[string]string                   // txn_id -> local_message_id
	msgOrder        []string                            // local_message_id 写入顺序
	editEvents      map[string]bool
	redactEvents    map[string]bool
	reactionEvents  map[string]adapterv1.ReactionRecord
	reactions       map[reactionKey]bool
	reactionMedia   map[reactionKey]*adapterv1.ReactionMedia
	readReceipts    map[string]adapterv1.ReadReceipt
	ephemerals      []RecordedEphemeral
	drafts          map[draftKey]ActiveDraft
	messageMentions map[string]adapterv1.ResolvedMentions
	editMentions    map[string]adapterv1.ResolvedMentions
	rejectedTxns    map[string]adapterv1.RejectMessageRequest
	stateEvents     map[string]bool
	profileSeq      int64
	accessSeq       int64
	pinsSeq         int64
}

// AllCapabilities 返回参考站点默认支持的全部 v1 能力列表。
func AllCapabilities() []string {
	return []string{
		adapterv1.CapabilityCoreText,
		adapterv1.CapabilityCoreMedia,
		adapterv1.CapabilityCoreMediaFile,
		adapterv1.CapabilityCoreMediaVoice,
		adapterv1.CapabilityCoreReply,
		adapterv1.CapabilityCoreEdit,
		adapterv1.CapabilityCoreRedact,
		adapterv1.CapabilityCoreRead,
		adapterv1.CapabilityCoreEphemeral,
		adapterv1.CapabilityCoreDM,
		adapterv1.CapabilityCoreGovernance,
		adapterv1.CapabilityCoreRoomProfile,
		adapterv1.CapabilityCoreRoomAccess,
		adapterv1.CapabilityCoreBot,
		adapterv1.CapabilityCoreMention,
		adapterv1.CapabilityCoreDraft,
		adapterv1.CapabilityExtReaction,
		adapterv1.CapabilityExtSticker,
		adapterv1.CapabilityExtPat,
		adapterv1.CapabilityExtPoll,
		adapterv1.CapabilityExtForward,
		adapterv1.CapabilityExtThread,
		adapterv1.CapabilityExtPin,
		adapterv1.CapabilityExtDirectory,
		adapterv1.CapabilityExtBotCommands,
		adapterv1.CapabilityExtCard,
		adapterv1.CapabilityExtBotFunctions,
		adapterv1.CapabilityCoreRoomTransfer,
		adapterv1.CapabilityCoreRoomContinuation,
	}
}

// New 创建一个预置默认本地用户、默认房间与一条待确认消息的内存参考站点。
func New(opts Options) *Site {
	secret := opts.Secret
	if secret == "" {
		var buf [16]byte
		_, _ = rand.Read(buf[:])
		secret = hex.EncodeToString(buf[:])
	}
	caps := slices.Clone(opts.Capabilities)
	if len(caps) == 0 {
		caps = AllCapabilities()
	}
	pushClient := opts.PushClient
	if pushClient == nil {
		pushClient = &http.Client{Timeout: 5 * time.Second}
	}

	now := time.Now().UTC()
	s := &Site{
		secret:           secret,
		capabilities:     caps,
		pushURL:          opts.PushURL,
		pushClient:       pushClient,
		outboxNotify:     make(chan struct{}),
		users:            make(map[string]*localUserState),
		shadowByFedID:    make(map[string]string),
		anonymizedEvts:   make(map[string]bool),
		rooms:            make(map[string]*roomState),
		mirrorByFedID:    make(map[string]string),
		invitationsByTxn: make(map[inviteKey]adapterv1.InvitationRecord),
		dmByTxn:          make(map[string]string),
		media:            make(map[string]mediaBlob),
		knocks:           make(map[string]Knock),
		knockResults:     make(map[string]adapterv1.KnockResultRequest),
		botCommands:      make(map[string][]adapterv1.BotCommand),
		botResults:       make(map[string]adapterv1.BotFunctionResult),
		botPolicy: adapterv1.BotFunctionListResponse{Builtins: []string{
			adapterv1.BotFunctionMemberKick, adapterv1.BotFunctionMemberMute, adapterv1.BotFunctionMessageRedact,
			adapterv1.BotFunctionRoomUpdate, adapterv1.BotFunctionRoomPins,
		}},
	}

	// 预置一个可登录的普通本地用户与一个本地群房间，便于开箱即跑一致性套件。
	s.users[DefaultLocalUserID] = &localUserState{
		user: adapterv1.LocalUser{
			LocalUserID: DefaultLocalUserID,
			DisplayName: "Site Local User",
			IsShadow:    false,
			CanLogin:    true,
			Privacy: adapterv1.UserPrivacySettings{
				AllowFederatedDM:  true,
				ShareReadReceipts: true,
				SharePresence:     true,
			},
		},
		updatedAt: now,
	}

	room := newRoomState(adapterv1.Room{
		LocalRoomID: DefaultRoomID,
		Name:        "Reference Local Room",
		Kind:        adapterv1.RoomKindGroup,
		Federated:   false,
		Role:        adapterv1.FederationRoleNone,
		ReadOnly:    false,
	}, now)
	room.members[DefaultLocalUserID] = &adapterv1.RoomMember{
		LocalUserID: DefaultLocalUserID,
		IsShadow:    false,
		Role:        adapterv1.MemberRoleOwner,
		Active:      true,
	}
	// 预置一条待回声确认的本地消息，支持套件验证 POST /rooms/{room_id}/messages/ack。
	seedMsg := &adapterv1.MessageRecord{
		LocalMessageID:    "local-msg-seed-1",
		LocalRoomID:       DefaultRoomID,
		SenderLocalUserID: DefaultLocalUserID,
		EventType:         adapterv1.EventMessageText,
		Content:           json.RawMessage(`{"body":"pending local message"}`),
		FallbackText:      "pending local message",
		TxnID:             DefaultPendingTxnID,
		CreatedAt:         now,
	}
	room.messages[seedMsg.LocalMessageID] = seedMsg
	room.msgByTxn[DefaultPendingTxnID] = seedMsg.LocalMessageID
	room.msgOrder = append(room.msgOrder, seedMsg.LocalMessageID)

	s.rooms[DefaultRoomID] = room
	s.roomOrder = append(s.roomOrder, DefaultRoomID)
	return s
}

// Secret 返回当前参考站点生效的共享鉴权密钥。
func (s *Site) Secret() string {
	return s.secret
}

func newRoomState(r adapterv1.Room, now time.Time) *roomState {
	return &roomState{
		room:            r,
		updatedAt:       now,
		members:         make(map[string]*adapterv1.RoomMember),
		memberEvents:    make(map[string]bool),
		messages:        make(map[string]*adapterv1.MessageRecord),
		msgByFedID:      make(map[string]string),
		msgByTxn:        make(map[string]string),
		editEvents:      make(map[string]bool),
		redactEvents:    make(map[string]bool),
		reactionEvents:  make(map[string]adapterv1.ReactionRecord),
		reactions:       make(map[reactionKey]bool),
		reactionMedia:   make(map[reactionKey]*adapterv1.ReactionMedia),
		readReceipts:    make(map[string]adapterv1.ReadReceipt),
		drafts:          make(map[draftKey]ActiveDraft),
		messageMentions: make(map[string]adapterv1.ResolvedMentions),
		editMentions:    make(map[string]adapterv1.ResolvedMentions),
		rejectedTxns:    make(map[string]adapterv1.RejectMessageRequest),
		stateEvents:     make(map[string]bool),
	}
}

// LocalSendMessage 模拟本地用户在指定房间发送纯文本消息：创建待确认本地消息并在同事务写入发件箱。
// 供边车集成测试与外部调用方驱动出站流使用。
func (s *Site) LocalSendMessage(roomID, actorLocalUserID, txnID, body string) (adapterv1.MessageRecord, error) {
	payload, _ := json.Marshal(adapterv1.TextMessageContent{Body: body})
	return s.LocalSendRichMessage(roomID, actorLocalUserID, txnID, adapterv1.EventMessageText, payload, body, "")
}

// AddLocalUser 新增一个可登录的普通本地用户（隐私开关全部开启）；用户已存在时返回错误。
func (s *Site) AddLocalUser(localUserID, displayName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.users[localUserID]; exists {
		return errors.New("user already exists")
	}
	s.users[localUserID] = &localUserState{
		user: adapterv1.LocalUser{
			LocalUserID: localUserID,
			DisplayName: displayName,
			CanLogin:    true,
			Privacy: adapterv1.UserPrivacySettings{
				AllowFederatedDM:  true,
				ShareReadReceipts: true,
				SharePresence:     true,
			},
		},
		updatedAt: time.Now().UTC(),
	}
	return nil
}

// AddLocalBot 新增一个标记为机器人成员的本地用户（默认允许私聊）。
func (s *Site) AddLocalBot(localUserID, displayName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.users[localUserID]; exists {
		return errors.New("user already exists")
	}
	s.users[localUserID] = &localUserState{
		user: adapterv1.LocalUser{
			LocalUserID: localUserID,
			DisplayName: displayName,
			IsBot:       true,
			CanLogin:    true,
			Privacy: adapterv1.UserPrivacySettings{
				AllowFederatedDM:  true,
				ShareReadReceipts: true,
				SharePresence:     true,
			},
		},
		updatedAt: time.Now().UTC(),
	}
	return nil
}

// CreateLocalRoom 新建一个未开启联邦的本地群房间，并以 ownerLocalUserID 作为房主成员。
func (s *Site) CreateLocalRoom(roomID, name, ownerLocalUserID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	owner, ok := s.users[ownerLocalUserID]
	if !ok || owner.user.IsShadow {
		return errors.New("owner must be an existing local user")
	}
	if _, exists := s.rooms[roomID]; exists {
		return errors.New("room already exists")
	}
	rs := newRoomState(adapterv1.Room{
		LocalRoomID: roomID,
		Name:        name,
		Kind:        adapterv1.RoomKindGroup,
		Role:        adapterv1.FederationRoleNone,
	}, time.Now().UTC())
	rs.members[ownerLocalUserID] = &adapterv1.RoomMember{
		LocalUserID: ownerLocalUserID,
		Role:        adapterv1.MemberRoleOwner,
		Active:      true,
	}
	s.rooms[roomID] = rs
	s.roomOrder = append(s.roomOrder, roomID)
	return nil
}

// LocalJoinRoom 模拟本地用户加入房间：actor 等于 target 表示自行加入，不同表示把另一位本地用户拉入群。
// 房间已开启联邦时，在同一临界区内写入 kizuna.member.join 发件箱事件。
func (s *Site) LocalJoinRoom(roomID, actorLocalUserID, targetLocalUserID string, role adapterv1.MemberRole) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, id := range []string{actorLocalUserID, targetLocalUserID} {
		u, ok := s.users[id]
		if !ok || u.user.IsShadow {
			return errors.New("actor and target must be existing local users")
		}
	}
	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	if rs.room.ReadOnly {
		return errors.New("room is read-only archive")
	}
	if role == "" {
		role = adapterv1.MemberRoleMember
	}
	if m, exists := rs.members[targetLocalUserID]; exists && m.Active {
		return nil
	}
	rs.members[targetLocalUserID] = &adapterv1.RoomMember{
		LocalUserID: targetLocalUserID,
		IsBot:       s.users[targetLocalUserID].user.IsBot,
		Role:        role,
		Active:      true,
	}
	if rs.room.Federated {
		payload, _ := json.Marshal(adapterv1.MemberChangePayload{TargetLocalUserID: targetLocalUserID, Role: role})
		s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
			EventType:        adapterv1.EventMemberJoin,
			LocalRoomID:      roomID,
			FederationRoomID: rs.room.FederationRoomID,
			ActorLocalUserID: actorLocalUserID,
			OccurredAt:       time.Now().UTC(),
			Payload:          payload,
			FallbackText:     targetLocalUserID + " 加入了群聊",
		})
	}
	return nil
}

// LocalLeaveRoom 模拟本地用户自行离开房间；房间已开启联邦时写入 kizuna.member.leave 发件箱事件。
func (s *Site) LocalLeaveRoom(roomID, localUserID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	m, exists := rs.members[localUserID]
	if !exists || !m.Active || m.IsShadow {
		return errors.New("user is not an active local member")
	}
	m.Active = false
	if rs.room.Federated {
		payload, _ := json.Marshal(adapterv1.MemberChangePayload{TargetLocalUserID: localUserID})
		s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
			EventType:        adapterv1.EventMemberLeave,
			LocalRoomID:      roomID,
			FederationRoomID: rs.room.FederationRoomID,
			ActorLocalUserID: localUserID,
			OccurredAt:       time.Now().UTC(),
			Payload:          payload,
			FallbackText:     localUserID + " 离开了群聊",
		})
	}
	return nil
}

func (s *Site) allocID(prefix string) string {
	s.nextID++
	return fmt.Sprintf("%s-%d", prefix, s.nextID)
}

func (s *Site) registerMirrorIndexLocked(fedRoomID, localRoomID string) {
	if _, exists := s.mirrorByFedID[fedRoomID]; !exists {
		s.mirrorOrder = append(s.mirrorOrder, fedRoomID)
	}
	s.mirrorByFedID[fedRoomID] = localRoomID
}

// unregisterMirrorIndexLocked 在房间不再是镜像（归属移交到本站）时移出镜像索引。
func (s *Site) unregisterMirrorIndexLocked(fedRoomID string) {
	if _, ok := s.mirrorByFedID[fedRoomID]; !ok {
		return
	}
	delete(s.mirrorByFedID, fedRoomID)
	s.mirrorOrder = slices.DeleteFunc(s.mirrorOrder, func(id string) bool { return id == fedRoomID })
}

// requireLocalActorLocked 校验操作者存在且并非影子用户，否则返回对应 HTTP 状态与错误码。
func (s *Site) requireLocalActorLocked(userID, action string) (int, adapterv1.ErrorCode, string) {
	actor, ok := s.users[userID]
	if !ok {
		return http.StatusNotFound, adapterv1.ErrorCodeNotFound, "actor user not found"
	}
	if actor.user.IsShadow {
		return http.StatusForbidden, adapterv1.ErrorCodeShadowUserForbidden, "shadow users cannot " + action
	}
	return 0, "", ""
}

func (s *Site) appendOutboxLocked(ctx context.Context, ev adapterv1.OutboxEvent) {
	s.outboxSeq++
	ev.Cursor = strconv.FormatUint(s.outboxSeq, 10)
	ev.EventID = fmt.Sprintf("evt-outbox-%d", s.outboxSeq)
	if len(ev.Payload) == 0 {
		ev.Payload = json.RawMessage(`{}`)
	}
	s.outbox = append(s.outbox, ev)

	// 广播唤醒所有正在长轮询等待的调用方。
	close(s.outboxNotify)
	s.outboxNotify = make(chan struct{})

	if s.pushURL != "" {
		go s.pushOutboxEvent(context.WithoutCancel(ctx), ev)
	}
}

func (s *Site) pushOutboxEvent(parent context.Context, ev adapterv1.OutboxEvent) {
	body, err := json.Marshal(adapterv1.PushEventsRequest{
		Events: []adapterv1.OutboxEvent{ev},
	})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.pushURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adapterv1.HeaderAuthorization, adapterv1.AuthSchemeBearer+s.secret)

	resp, err := s.pushClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func (s *Site) pollOutbox(ctx context.Context, after string, limit, waitSec int) (adapterv1.OutboxResponse, error) {
	var afterSeq uint64
	if after != "" {
		parsed, err := strconv.ParseUint(after, 10, 64)
		if err != nil {
			return adapterv1.OutboxResponse{}, fmt.Errorf("invalid cursor %q", after)
		}
		afterSeq = parsed
	}

	var deadline time.Time
	if waitSec > 0 {
		deadline = time.Now().Add(time.Duration(waitSec) * time.Second)
	}

	for {
		s.mu.Lock()
		events := make([]adapterv1.OutboxEvent, 0)
		hasMore := false
		for _, ev := range s.outbox {
			seq, _ := strconv.ParseUint(ev.Cursor, 10, 64)
			if seq <= afterSeq {
				continue
			}
			if len(events) >= limit {
				hasMore = true
				break
			}
			events = append(events, ev)
		}
		notify := s.outboxNotify
		s.mu.Unlock()

		if len(events) > 0 || waitSec <= 0 {
			nextCursor := after
			if len(events) > 0 {
				nextCursor = events[len(events)-1].Cursor
			}
			return adapterv1.OutboxResponse{
				Events:     events,
				NextCursor: nextCursor,
				HasMore:    hasMore,
			}, nil
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return adapterv1.OutboxResponse{
				Events:     []adapterv1.OutboxEvent{},
				NextCursor: after,
				HasMore:    false,
			}, nil
		}

		timer := time.NewTimer(remaining)
		select {
		case <-ctx.Done():
			timer.Stop()
			return adapterv1.OutboxResponse{}, ctx.Err()
		case <-notify:
			timer.Stop()
		case <-timer.C:
			return adapterv1.OutboxResponse{
				Events:     []adapterv1.OutboxEvent{},
				NextCursor: after,
				HasMore:    false,
			}, nil
		}
	}
}

func (s *Site) shadowUserViewLocked(st *localUserState) adapterv1.ShadowUser {
	return adapterv1.ShadowUser{
		LocalUserID:   st.user.LocalUserID,
		FederationID:  st.user.FederationID,
		DisplayName:   st.user.DisplayName,
		AvatarURL:     st.user.AvatarURL,
		AvatarMediaID: st.user.AvatarMediaID,
		Bio:           st.user.Bio,
		IsBot:         st.user.IsBot,
		Badges:        slices.Clone(st.user.Badges),
		CanLogin:      false,
		Anonymized:    st.anonymized,
		UpdatedAt:     st.updatedAt,
	}
}

func cloneAccessPolicy(a *adapterv1.RoomAccessPolicy) *adapterv1.RoomAccessPolicy {
	if a == nil {
		return nil
	}
	cp := *a
	return &cp
}

func clonePins(p *adapterv1.RoomPins) *adapterv1.RoomPins {
	if p == nil {
		return nil
	}
	return &adapterv1.RoomPins{MessageIDs: append([]string{}, p.MessageIDs...)}
}

func cloneRoom(r adapterv1.Room) adapterv1.Room {
	r.Access, r.Pins = cloneAccessPolicy(r.Access), clonePins(r.Pins)
	return r
}

func (s *Site) mirrorRoomViewLocked(rs *roomState) adapterv1.MirrorRoom {
	return adapterv1.MirrorRoom{
		LocalRoomID:      rs.room.LocalRoomID,
		FederationRoomID: rs.room.FederationRoomID,
		OwnerDomain:      rs.room.OwnerDomain,
		Name:             rs.room.Name,
		Kind:             rs.room.Kind,
		Topic:            rs.room.Topic,
		AvatarURL:        rs.room.AvatarURL,
		AvatarMediaID:    rs.room.AvatarMediaID,
		Access:           cloneAccessPolicy(rs.room.Access),
		ReadOnly:         rs.room.ReadOnly,
		UpdatedAt:        rs.updatedAt,
	}
}

func validateFedID(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 3 || strings.ContainsAny(s, "/ \t\r\n") {
		return false
	}
	parts := strings.Split(s, "@")
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}
