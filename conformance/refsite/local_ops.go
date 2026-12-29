package refsite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// PutLocalMedia 注册一份本地托管媒体，供边车经 GET /media/{media_id} 拉取。
func (s *Site) PutLocalMedia(mediaID, contentType string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.media[mediaID] = mediaBlob{
		ContentType: contentType,
		Data:        slices.Clone(data),
	}
}

func (s *Site) handleGetLocalMedia(w http.ResponseWriter, r *http.Request) {
	mediaID := r.PathValue("media_id")
	s.mu.Lock()
	blob, ok := s.media[mediaID]
	s.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "media not found", false)
		return
	}
	ct := blob.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(blob.Data))
}

// checkCanSpeakLocked 校验本地用户是否允许在房间发言（非影子、非只读、活跃成员且未处于有效禁言）。
func (s *Site) checkCanSpeakLocked(rs *roomState, actorLocalUserID string, now time.Time) error {
	u, ok := s.users[actorLocalUserID]
	if !ok {
		return errors.New("actor user not found")
	}
	if u.user.IsShadow {
		return errors.New("shadow user cannot send local message")
	}
	if rs.room.ReadOnly {
		return errors.New("room is read-only archive")
	}
	m, exists := rs.members[actorLocalUserID]
	if !exists || !m.Active {
		return errors.New("user is not an active room member")
	}
	if m.Muted && (m.MutedUntil == nil || now.Before(*m.MutedUntil)) {
		return errors.New("user is muted in this room")
	}
	return nil
}

// LocalSendRichMessage 模拟本地用户在指定房间发送任意类型消息并在同事务写入发件箱。
func (s *Site) LocalSendRichMessage(roomID, actorLocalUserID, txnID, eventType string, content json.RawMessage, fallbackText, replyTo string) (adapterv1.MessageRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return adapterv1.MessageRecord{}, errors.New("room not found")
	}
	now := time.Now().UTC()
	if err := s.checkCanSpeakLocked(rs, actorLocalUserID, now); err != nil {
		return adapterv1.MessageRecord{}, err
	}
	if txnID != "" {
		if existingID, dup := rs.msgByTxn[txnID]; dup {
			return *rs.messages[existingID], nil
		}
	}
	if len(content) == 0 {
		content = json.RawMessage(`{}`)
	}

	msgID := s.allocID("local-msg")
	rec := &adapterv1.MessageRecord{
		LocalMessageID:      msgID,
		LocalRoomID:         roomID,
		SenderLocalUserID:   actorLocalUserID,
		EventType:           eventType,
		Content:             slices.Clone(content),
		FallbackText:        fallbackText,
		ReplyToFederationID: replyTo,
		TxnID:               txnID,
		CreatedAt:           now,
	}
	rs.messages[msgID] = rec
	if txnID != "" {
		rs.msgByTxn[txnID] = msgID
	}
	rs.msgOrder = append(rs.msgOrder, msgID)

	if rs.room.Federated {
		s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
			EventType:        eventType,
			LocalRoomID:      roomID,
			FederationRoomID: rs.room.FederationRoomID,
			ActorLocalUserID: actorLocalUserID,
			TxnID:            txnID,
			OccurredAt:       now,
			Payload:          slices.Clone(content),
			FallbackText:     fallbackText,
		})
	}
	return *rec, nil
}

// LocalEditMessage 模拟本地用户请求编辑一条已落定的联邦消息（由持有方确认后通过代写接口正式生效）。
func (s *Site) LocalEditMessage(roomID, actorLocalUserID, targetFedID string, content json.RawMessage, fallbackText string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	now := time.Now().UTC()
	if err := s.checkCanSpeakLocked(rs, actorLocalUserID, now); err != nil {
		return err
	}
	if !rs.room.Federated {
		return errors.New("room is not federated")
	}
	payload, _ := json.Marshal(adapterv1.MessageEditPayload{
		TargetFederationID: targetFedID,
		Content:            content,
		FallbackText:       fallbackText,
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventMessageEdit,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     fallbackText,
	})
	return nil
}

// LocalRedactMessage 模拟本地用户请求撤回一条联邦消息（由持有方确认后生效）。
func (s *Site) LocalRedactMessage(roomID, actorLocalUserID, targetFedID, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	now := time.Now().UTC()
	if err := s.checkCanSpeakLocked(rs, actorLocalUserID, now); err != nil {
		return err
	}
	if !rs.room.Federated {
		return errors.New("room is not federated")
	}
	payload, _ := json.Marshal(adapterv1.MessageRedactPayload{
		TargetFederationID: targetFedID,
		Reason:             reason,
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventMessageRedact,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     "撤回了一条消息",
	})
	return nil
}

// LocalSetReaction 模拟本地用户对联邦消息添加或移除纯文本表情反应。
func (s *Site) LocalSetReaction(roomID, actorLocalUserID, targetFedID, emoji string, action adapterv1.ReactionAction) error {
	return s.LocalSetReactionWithMedia(roomID, actorLocalUserID, targetFedID, emoji, action, nil)
}

// LocalSetReactionWithMedia 模拟本地用户对联邦消息添加或移除表情反应（可选附带自定义图片媒体）。
func (s *Site) LocalSetReactionWithMedia(roomID, actorLocalUserID, targetFedID, emoji string, action adapterv1.ReactionAction, media *adapterv1.ReactionMedia) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	now := time.Now().UTC()
	if err := s.checkCanSpeakLocked(rs, actorLocalUserID, now); err != nil {
		return err
	}
	if !rs.room.Federated {
		return errors.New("room is not federated")
	}
	var mediaCopy *adapterv1.ReactionMedia
	if media != nil {
		cp := *media
		mediaCopy = &cp
	}
	payload, _ := json.Marshal(adapterv1.ReactionSetPayload{
		TargetFederationID: targetFedID,
		Emoji:              emoji,
		Action:             action,
		Media:              mediaCopy,
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventExtReactionSet,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     string(action) + " reaction " + emoji,
	})
	return nil
}

// LocalVotePoll 模拟本地用户对联邦投票提交选票。
func (s *Site) LocalVotePoll(roomID, actorLocalUserID, pollFedID string, optionIDs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	now := time.Now().UTC()
	if err := s.checkCanSpeakLocked(rs, actorLocalUserID, now); err != nil {
		return err
	}
	if !rs.room.Federated {
		return errors.New("room is not federated")
	}
	payload, _ := json.Marshal(adapterv1.PollVoteContent{
		PollFederationID: pollFedID,
		OptionIDs:        slices.Clone(optionIDs),
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventExtPollVote,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     "参与了投票",
	})
	return nil
}

// LocalClosePoll 模拟本地用户截止联邦投票。
func (s *Site) LocalClosePoll(roomID, actorLocalUserID, pollFedID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	now := time.Now().UTC()
	if err := s.checkCanSpeakLocked(rs, actorLocalUserID, now); err != nil {
		return err
	}
	if !rs.room.Federated {
		return errors.New("room is not federated")
	}
	payload, _ := json.Marshal(adapterv1.PollCloseContent{
		PollFederationID: pollFedID,
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventExtPollClose,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     "结束了投票",
	})
	return nil
}

// SetLocalProfileSilent 直接修改本地用户资料但不写入发件箱，用于模拟对端漏推 kizuna.user.profile 时验证定时/手动刷新。
func (s *Site) SetLocalProfileSilent(localUserID, displayName, avatarMediaID, bio string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.users[localUserID]
	if !ok || st.user.IsShadow {
		return errors.New("local user not found")
	}
	st.user.DisplayName = displayName
	st.user.AvatarMediaID = avatarMediaID
	st.user.Bio = bio
	st.updatedAt = time.Now().UTC()
	return nil
}

// SetLocalUserBadges 更新本地用户的展示身份徽标；emit 为 true 时同时写入 kizuna.user.profile 发件箱事件。
func (s *Site) SetLocalUserBadges(localUserID string, badges []adapterv1.ProfileBadge, emit bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.users[localUserID]
	if !ok || st.user.IsShadow {
		return errors.New("local user not found")
	}
	now := time.Now().UTC()
	st.user.Badges = slices.Clone(badges)
	st.updatedAt = now
	if !emit {
		return nil
	}
	rawBadges := slices.Clone(badges)
	if rawBadges == nil {
		rawBadges = []adapterv1.ProfileBadge{}
	}
	payload, _ := json.Marshal(struct {
		DisplayName   string                   `json:"display_name"`
		AvatarMediaID string                   `json:"avatar_media_id,omitempty"`
		Bio           string                   `json:"bio,omitempty"`
		IsBot         bool                     `json:"is_bot,omitempty"`
		Badges        []adapterv1.ProfileBadge `json:"badges"`
	}{
		DisplayName:   st.user.DisplayName,
		AvatarMediaID: st.user.AvatarMediaID,
		Bio:           st.user.Bio,
		IsBot:         st.user.IsBot,
		Badges:        rawBadges,
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventUserProfile,
		LocalRoomID:      "",
		ActorLocalUserID: localUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     st.user.DisplayName + " 更新了个人资料",
	})
	return nil
}

// LocalUpdateProfile 更新本地用户资料并写入 kizuna.user.profile 发件箱事件。
func (s *Site) LocalUpdateProfile(localUserID, displayName, avatarMediaID, bio string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.users[localUserID]
	if !ok || st.user.IsShadow {
		return errors.New("local user not found")
	}
	now := time.Now().UTC()
	st.user.DisplayName = displayName
	st.user.AvatarMediaID = avatarMediaID
	st.user.Bio = bio
	st.updatedAt = now

	payload, _ := json.Marshal(adapterv1.UserProfilePayload{
		DisplayName:   displayName,
		AvatarMediaID: avatarMediaID,
		Bio:           bio,
		Badges:        slices.Clone(st.user.Badges),
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventUserProfile,
		LocalRoomID:      "",
		ActorLocalUserID: localUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     displayName + " 更新了个人资料",
	})
	return nil
}

// LocalDeleteUser 模拟本地用户注销账号并写入 kizuna.user.deleted 发件箱事件。
func (s *Site) LocalDeleteUser(localUserID, placeholder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.users[localUserID]
	if !ok || st.user.IsShadow {
		return errors.New("local user not found")
	}
	now := time.Now().UTC()
	if strings.TrimSpace(placeholder) == "" {
		placeholder = "已注销用户"
	}
	st.user.DisplayName = placeholder
	st.user.AvatarURL = ""
	st.user.AvatarMediaID = ""
	st.user.Bio = ""
	st.user.Badges = nil
	st.user.CanLogin = false
	st.anonymized = true
	st.updatedAt = now

	payload, _ := json.Marshal(adapterv1.UserDeletedPayload{PlaceholderName: placeholder})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventUserDeleted,
		LocalRoomID:      "",
		ActorLocalUserID: localUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     "用户已注销",
	})
	return nil
}

// SetUserPrivacy 修改本地用户的联邦隐私开关。
func (s *Site) SetUserPrivacy(localUserID string, privacy adapterv1.UserPrivacySettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok := s.users[localUserID]
	if !ok || st.user.IsShadow {
		return errors.New("local user not found")
	}
	st.user.Privacy = privacy
	st.updatedAt = time.Now().UTC()
	return nil
}

// LocalAdvanceRead 模拟本地用户推进房间已读水位并写入 kizuna.read.advance 发件箱事件。
func (s *Site) LocalAdvanceRead(roomID, localUserID string, lastReadSeq int64, lastReadFedID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	if !rs.room.Federated {
		return errors.New("room is not federated")
	}
	payload, _ := json.Marshal(adapterv1.ReadAdvancePayload{
		LastReadSeq:          lastReadSeq,
		LastReadFederationID: lastReadFedID,
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventReadAdvance,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: localUserID,
		OccurredAt:       time.Now().UTC(),
		Payload:          payload,
		FallbackText:     "已读水位更新",
	})
	return nil
}

// LocalSendEphemeral 模拟本地用户触发正在输入或在线状态事件。
func (s *Site) LocalSendEphemeral(roomID, localUserID string, kind adapterv1.EphemeralKind, active bool, ttlMS int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var fedRoomID string
	eventType := adapterv1.EventEphemeralPresence
	fallback := "在线状态更新"
	if kind == adapterv1.EphemeralKindTyping {
		rs, ok := s.rooms[roomID]
		if !ok {
			return errors.New("room not found")
		}
		if !rs.room.Federated {
			return errors.New("room is not federated")
		}
		fedRoomID = rs.room.FederationRoomID
		eventType = adapterv1.EventEphemeralTyping
		fallback = "正在输入"
	}
	payload, _ := json.Marshal(adapterv1.EphemeralOutboxPayload{Active: active, TTLMS: ttlMS})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        eventType,
		LocalRoomID:      roomID,
		FederationRoomID: fedRoomID,
		ActorLocalUserID: localUserID,
		OccurredAt:       time.Now().UTC(),
		Payload:          payload,
		FallbackText:     fallback,
	})
	return nil
}

// LocalGovernanceAction 模拟持有方本地管理员执行踢人、禁言、解禁、角色变更或撤销邀请。
func (s *Site) LocalGovernanceAction(roomID, actorLocalUserID, eventType string, payload any, fallbackText string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	if !rs.room.Federated || rs.room.ReadOnly {
		return errors.New("room is not active for federation")
	}
	if u, ok := s.users[actorLocalUserID]; !ok || u.user.IsShadow {
		return errors.New("actor must be a local user")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        eventType,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       time.Now().UTC(),
		Payload:          raw,
		FallbackText:     fallbackText,
	})
	return nil
}

// Ephemerals 返回某房间收到的瞬态事件副本。
func (s *Site) Ephemerals(localRoomID string) []RecordedEphemeral {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return nil
	}
	return slices.Clone(rs.ephemerals)
}

// ReadReceipts 返回某房间当前的已读水位表副本。
func (s *Site) ReadReceipts(localRoomID string) map[string]adapterv1.ReadReceipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return nil
	}
	out := make(map[string]adapterv1.ReadReceipt, len(rs.readReceipts))
	for k, v := range rs.readReceipts {
		out[k] = v
	}
	return out
}

// Reactions 返回某房间当前激活的表情反应键（msgFedID|senderFedID|emoji）。
func (s *Site) Reactions(localRoomID string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return nil
	}
	out := make(map[string]bool, len(rs.reactions))
	for k, v := range rs.reactions {
		if v {
			out[k.msgFedID+"|"+k.senderFedID+"|"+k.emoji] = true
		}
	}
	return out
}

// LocalUpdateRoomProfile 模拟本地用户修改群资料并写入 kizuna.room.update 发件箱事件。
func (s *Site) LocalUpdateRoomProfile(roomID, actorLocalUserID, name, topic, avatarMediaID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	if rs.room.ReadOnly {
		return errors.New("room is read-only archive")
	}
	if u, ok := s.users[actorLocalUserID]; !ok || u.user.IsShadow {
		return errors.New("actor must be a local user")
	}
	if !rs.room.Federated {
		rs.room.Name = name
		rs.room.Topic = topic
		rs.room.AvatarMediaID = avatarMediaID
		rs.updatedAt = time.Now().UTC()
		return nil
	}
	now := time.Now().UTC()
	payload, _ := json.Marshal(adapterv1.RoomUpdatePayload{
		Name:          name,
		Topic:         topic,
		AvatarMediaID: avatarMediaID,
	})
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventRoomUpdate,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     actorLocalUserID + " 将群名改为 " + name,
	})
	return nil
}

// LocalUpdateRoomAccess 模拟本地用户修改房间准入策略并写入 kizuna.room.access 发件箱事件。
func (s *Site) LocalUpdateRoomAccess(roomID, actorLocalUserID string, policy adapterv1.RoomAccessPolicy) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok {
		return errors.New("room not found")
	}
	if rs.room.ReadOnly {
		return errors.New("room is read-only archive")
	}
	if u, ok := s.users[actorLocalUserID]; !ok || u.user.IsShadow {
		return errors.New("actor must be a local user")
	}
	if policy.JoinRule == "" {
		policy.JoinRule = adapterv1.JoinRuleInvite
	}
	if !rs.room.Federated {
		rs.room.Access = cloneAccessPolicy(&policy)
		rs.updatedAt = time.Now().UTC()
		return nil
	}
	now := time.Now().UTC()
	payload, _ := json.Marshal(adapterv1.RoomAccessPayload(policy))
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventRoomAccess,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       now,
		Payload:          payload,
		FallbackText:     actorLocalUserID + " 更新了房间准入策略",
	})
	return nil
}

// ActiveDrafts 返回房间中在 at 时刻尚未过期的活跃流式草稿列表。
func (s *Site) ActiveDrafts(localRoomID string, at time.Time) []ActiveDraft {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return nil
	}
	out := make([]ActiveDraft, 0, len(rs.drafts))
	for k, d := range rs.drafts {
		if !d.ExpiresAt.IsZero() && !at.Before(d.ExpiresAt) {
			delete(rs.drafts, k)
			continue
		}
		out = append(out, d)
	}
	return out
}

// MessageMentions 返回房间中指定消息落盘时解析到的结构化提及。
func (s *Site) MessageMentions(localRoomID, msgFedID string) (adapterv1.ResolvedMentions, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return adapterv1.ResolvedMentions{}, false
	}
	m, ok := rs.messageMentions[msgFedID]
	if !ok {
		return adapterv1.ResolvedMentions{}, false
	}
	return cloneResolvedMentions(m), true
}

// EditMentions 返回房间中指定编辑事件解析到的提及（含新增被提及者）。
func (s *Site) EditMentions(localRoomID, editFedID string) (adapterv1.ResolvedMentions, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return adapterv1.ResolvedMentions{}, false
	}
	m, ok := rs.editMentions[editFedID]
	if !ok {
		return adapterv1.ResolvedMentions{}, false
	}
	return cloneResolvedMentions(m), true
}

// AllEditMentions 返回房间内所有已记录编辑事件的提及映射副本。
func (s *Site) AllEditMentions(localRoomID string) map[string]adapterv1.ResolvedMentions {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return nil
	}
	out := make(map[string]adapterv1.ResolvedMentions, len(rs.editMentions))
	for k, v := range rs.editMentions {
		out[k] = cloneResolvedMentions(v)
	}
	return out
}

// ReactionMedia 返回某房间当前激活的自定义图片表情反应媒体元数据（msgFedID|senderFedID|emoji -> *ReactionMedia）。
func (s *Site) ReactionMedia(localRoomID string) map[string]*adapterv1.ReactionMedia {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return nil
	}
	out := make(map[string]*adapterv1.ReactionMedia, len(rs.reactionMedia))
	for k, m := range rs.reactionMedia {
		if rs.reactions[k] && m != nil {
			cp := *m
			out[k.msgFedID+"|"+k.senderFedID+"|"+k.emoji] = &cp
		}
	}
	return out
}

// RejectedMessage 返回参考站点记录的指定 txn_id 提交拒绝通知（供端到端测试断言）。
func (s *Site) RejectedMessage(localRoomID, txnID string) (adapterv1.RejectMessageRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rs, ok := s.rooms[localRoomID]
	if !ok {
		return adapterv1.RejectMessageRequest{}, false
	}
	req, ok := rs.rejectedTxns[txnID]
	return req, ok
}
