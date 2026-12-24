package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// --- 结构化提及（#23）、转发标记（#30）、话题线程（#31） ---

func extractMentions(raw json.RawMessage) *adapterv1.Mentions {
	var envelope struct {
		Mentions *adapterv1.Mentions `json:"mentions"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return nil
	}
	return envelope.Mentions
}

func extractForwarded(raw json.RawMessage) *adapterv1.ForwardedInfo {
	var envelope struct {
		Forwarded *adapterv1.ForwardedInfo `json:"forwarded"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return nil
	}
	return envelope.Forwarded
}

func extractThreadRoot(raw json.RawMessage) string {
	var envelope struct {
		ThreadRoot string `json:"thread_root"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return ""
	}
	return strings.TrimSpace(envelope.ThreadRoot)
}

func stripJSONFields(raw json.RawMessage, keys ...string) json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return raw
	}
	changed := false
	for _, k := range keys {
		if _, ok := obj[k]; ok {
			delete(obj, k)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return mustJSON(obj)
}

func downgradeThreadToReply(raw json.RawMessage, threadRoot string) json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return raw
	}
	delete(obj, "thread_root")
	if cur, ok := obj["reply_to"]; !ok || strings.TrimSpace(string(cur)) == `""` || string(cur) == "null" {
		obj["reply_to"] = mustJSON(threadRoot)
	}
	return mustJSON(obj)
}

func sanitizeMentions(m *adapterv1.Mentions) (*adapterv1.Mentions, error) {
	if m == nil {
		return nil, nil
	}
	dedup := make([]string, 0, len(m.Users))
	seen := make(map[string]bool, len(m.Users))
	for _, u := range m.Users {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if _, _, err := fedid.ParseUser(u); err != nil {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid mention user %q", u)
		}
		if !seen[u] {
			seen[u] = true
			dedup = append(dedup, u)
		}
	}
	return &adapterv1.Mentions{Users: dedup, Room: m.Room}, nil
}

func validateForwardedOutbound(f *adapterv1.ForwardedInfo) error {
	if f == nil {
		return nil
	}
	name := strings.TrimSpace(f.OriginalSenderName)
	if name == "" || f.OriginalSentAt.IsZero() {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "forwarded requires original_sender_name and original_sent_at")
	}
	if _, _, err := fedid.ParseUser(name); err == nil {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "forwarded.original_sender_name must not contain a federation address")
	}
	return nil
}

func validateForwardedOwner(raw json.RawMessage) error {
	f := extractForwarded(raw)
	if f == nil {
		return nil
	}
	name := strings.TrimSpace(f.OriginalSenderName)
	if name == "" || f.OriginalSentAt.IsZero() {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "forwarded requires original_sender_name and original_sent_at")
	}
	if _, _, err := fedid.ParseUser(name); err == nil {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "forwarded.original_sender_name must not contain a federation address")
	}
	return nil
}

func validateMentionsOwner(ctx context.Context, tx store.Tx, room store.Room, sender string, raw json.RawMessage) error {
	m := extractMentions(raw)
	if m == nil {
		return nil
	}
	for _, u := range m.Users {
		if _, _, err := fedid.ParseUser(u); err != nil {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid mention user %q", u)
		}
	}
	if m.Room {
		member, err := tx.GetMember(ctx, room.ID, sender)
		if err != nil || !member.Active || !isRoomAdmin(member.Role) {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only room admins may mention @all")
		}
	}
	return nil
}

func validateThreadRootOwner(ctx context.Context, tx store.Tx, room store.Room, raw json.RawMessage) error {
	rootID := extractThreadRoot(raw)
	if rootID == "" {
		return nil
	}
	target, err := tx.GetEventByID(ctx, rootID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && target.RoomID != room.ID) {
		return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "thread_root %s not found in room", rootID)
	}
	if err != nil {
		return err
	}
	redacted, err := isMessageRedacted(ctx, tx, room.ID, rootID)
	if err != nil {
		return err
	}
	if redacted {
		return protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "thread_root %s is redacted", rootID)
	}
	return nil
}

// resolveMentions 将联邦地址解析为本站本地用户或影子用户；若传入 prev，则额外计算相对上一版新增的被提及者。
func (e *Engine) resolveMentions(ctx context.Context, m *adapterv1.Mentions, prev *adapterv1.Mentions) (*adapterv1.ResolvedMentions, error) {
	if m == nil || (len(m.Users) == 0 && !m.Room) {
		return nil, nil
	}
	prevUsers := make(map[string]bool)
	prevRoom := false
	if prev != nil {
		for _, u := range prev.Users {
			prevUsers[u] = true
		}
		prevRoom = prev.Room
	}

	resolved := make([]adapterv1.ResolvedMentionUser, 0, len(m.Users))
	added := make([]adapterv1.ResolvedMentionUser, 0, len(m.Users))
	seen := make(map[string]bool, len(m.Users))
	for _, fedID := range m.Users {
		if seen[fedID] {
			continue
		}
		seen[fedID] = true
		name, domain, err := fedid.ParseUser(fedID)
		if err != nil {
			continue
		}
		var item adapterv1.ResolvedMentionUser
		if domain == e.domain {
			item = adapterv1.ResolvedMentionUser{
				FederationID: fedID,
				LocalUserID:  name,
				IsShadow:     false,
			}
		} else {
			if err := e.ensureShadow(ctx, fedID); err != nil {
				return nil, err
			}
			var localID string
			_ = e.store.View(ctx, func(tx store.Tx) error {
				if u, gerr := tx.GetUserMapping(ctx, fedID); gerr == nil {
					localID = u.LocalUserID
				}
				return nil
			})
			if localID == "" {
				continue
			}
			item = adapterv1.ResolvedMentionUser{
				FederationID: fedID,
				LocalUserID:  localID,
				IsShadow:     true,
			}
		}
		resolved = append(resolved, item)
		if prev == nil || !prevUsers[fedID] {
			added = append(added, item)
		}
	}
	out := &adapterv1.ResolvedMentions{
		Users:      resolved,
		Room:       m.Room,
		AddedUsers: added,
		AddedRoom:  m.Room && (prev == nil || !prevRoom),
	}
	return out, nil
}

// previousMentionsForMessage 查找房间中目标消息在 beforeSeq 之前最后一次有效版本的 Mentions。
func (e *Engine) previousMentionsForMessage(ctx context.Context, roomID, targetFedID string, beforeSeq int64) *adapterv1.Mentions {
	var prev *adapterv1.Mentions
	_ = e.store.View(ctx, func(tx store.Tx) error {
		orig, err := tx.GetEventByID(ctx, targetFedID)
		if err != nil {
			return err
		}
		if orig.RoomID != roomID {
			return nil
		}
		if origEv, derr := decodeEvent(orig); derr == nil {
			prev = extractMentions(origEv.Content)
		}
		for after := orig.Seq; after < beforeSeq-1; {
			batch, lerr := tx.ListEvents(ctx, roomID, after, beforeSeq-1, 200)
			if lerr != nil {
				return lerr
			}
			if len(batch) == 0 {
				break
			}
			for _, s := range batch {
				after = s.Seq
				if s.Type != adapterv1.EventMessageEdit {
					continue
				}
				ev, derr := decodeEvent(s)
				if derr != nil {
					continue
				}
				var p adapterv1.MessageEditPayload
				if json.Unmarshal(ev.Content, &p) == nil && p.TargetFederationID == targetFedID {
					prev = extractMentions(p.Content)
				}
			}
		}
		return nil
	})
	return prev
}

// --- 流式草稿管理（#24）：出站节流/合并/上限 + 入站单调 rev 过滤 ---

type draftStreamKey struct {
	room   string
	sender string
	txnID  string
}

type outboundDraftState struct {
	lastSent   time.Time
	pending    *protocol.EphemeralEvent
	pendingRev int64
	targets    []string
	timer      *time.Timer
	capped     bool
}

type inboundDraftState struct {
	highestRev int64
	expiresAt  time.Time
}

type draftManager struct {
	minInterval time.Duration
	maxBytes    int

	mu      sync.Mutex
	stopped bool
	out     map[draftStreamKey]*outboundDraftState
	in      map[draftStreamKey]inboundDraftState
}

func newDraftManager(maxFPS float64, maxBytes int) *draftManager {
	if maxFPS <= 0 {
		maxFPS = 4
	}
	if maxBytes <= 0 {
		maxBytes = 16 << 10
	}
	return &draftManager{
		minInterval: time.Duration(float64(time.Second) / maxFPS),
		maxBytes:    maxBytes,
		out:         make(map[draftStreamKey]*outboundDraftState),
		in:          make(map[draftStreamKey]inboundDraftState),
	}
}

func (m *draftManager) stopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = true
	for k, st := range m.out {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(m.out, k)
	}
}

// acceptInbound 校验入站草稿的 rev 单调性；返回 true 表示应转发/推送给站点。
func (m *draftManager) acceptInbound(key draftStreamKey, rev int64, ttlMS int64, cancelled bool, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, exists := m.in[key]
	if exists && !prev.expiresAt.IsZero() && !now.Before(prev.expiresAt) {
		delete(m.in, key)
		exists = false
	}
	if cancelled {
		if exists && rev < prev.highestRev {
			return false
		}
		delete(m.in, key)
		return true
	}
	if exists && rev <= prev.highestRev {
		return false
	}
	var exp time.Time
	if ttlMS > 0 {
		exp = now.Add(time.Duration(ttlMS) * time.Millisecond)
	} else {
		exp = now.Add(60 * time.Second)
	}
	m.in[key] = inboundDraftState{highestRev: rev, expiresAt: exp}
	return true
}

// clearInbound 在最终持久化消息落盘时清理对应的入站草稿状态。
func (m *draftManager) clearInbound(room, sender, txnID string) {
	if txnID == "" {
		return
	}
	m.mu.Lock()
	delete(m.in, draftStreamKey{room: room, sender: sender, txnID: txnID})
	m.mu.Unlock()
}

// clearOutbound 在本地最终消息发出时清理对应的出站草稿节流状态。
func (m *draftManager) clearOutbound(room, sender, txnID string) {
	if txnID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := draftStreamKey{room: room, sender: sender, txnID: txnID}
	if st, ok := m.out[key]; ok {
		if st.timer != nil {
			st.timer.Stop()
		}
		delete(m.out, key)
	}
}

// SendLocalDraft 发送流式草稿瞬态事件：执行全文上限检查与按配置帧率合并节流，再经瞬态通道路由。
func (e *Engine) SendLocalDraft(ctx context.Context, localRoomID, fedRoomID, actorLocalUserID, txnID string, rev int64, body string, ttlMS int64, cancelled bool) error {
	if !e.capable(adapterv1.CapabilityCoreEphemeral) || !e.capable(adapterv1.CapabilityCoreDraft) {
		return nil
	}
	if strings.TrimSpace(txnID) == "" || rev < 1 {
		return permanent(string(adapterv1.ErrorCodeInvalidRequest), "draft requires txn_id and rev >= 1")
	}
	sender, err := e.localUser(actorLocalUserID)
	if err != nil {
		return err
	}

	var (
		room    store.Room
		targets []string
	)
	if err := e.store.View(ctx, func(tx store.Tx) error {
		rid := fedRoomID
		if rid == "" && localRoomID != "" {
			var gerr error
			rid, gerr = tx.GetRoomIDByLocal(ctx, localRoomID)
			if gerr != nil {
				return gerr
			}
		}
		var gerr error
		room, gerr = tx.GetRoom(ctx, rid)
		if gerr != nil {
			return gerr
		}
		if room.State != store.RoomActive {
			return store.ErrNotFound
		}
		if room.Role == store.RoleMirror {
			targets = []string{room.OwnerDomain}
			return nil
		}
		servers, gerr := tx.ListRoomServers(ctx, room.ID)
		if gerr != nil {
			return gerr
		}
		for _, rs := range servers {
			if rs.UntilSeq == 0 {
				targets = append(targets, rs.Server)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	now := e.now()
	key := draftStreamKey{room: room.ID, sender: sender, txnID: txnID}
	ev := protocol.EphemeralEvent{
		Type:     adapterv1.EventEphemeralDraft,
		Room:     room.ID,
		Sender:   sender,
		OriginTS: now.UnixMilli(),
		Content: mustJSON(protocol.DraftContent{
			TxnID:     txnID,
			Rev:       rev,
			Body:      body,
			TTLMS:     ttlMS,
			Cancelled: cancelled,
		}),
	}

	e.drafts.mu.Lock()
	if e.drafts.stopped {
		e.drafts.mu.Unlock()
		return nil
	}
	st, exists := e.drafts.out[key]
	if !exists {
		st = &outboundDraftState{}
		e.drafts.out[key] = st
	}
	if !cancelled && (st.capped || len(body) > e.drafts.maxBytes) {
		// 超出全文上限后停发草稿；取消任何尚未发出的合并帧，但仍允许后续最终消息正常发送。
		st.capped = true
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		st.pending = nil
		e.drafts.mu.Unlock()
		return nil
	}
	if cancelled {
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		delete(e.drafts.out, key)
		e.drafts.mu.Unlock()
		e.fanoutEphemeral(ctx, targets, ev)
		return nil
	}

	if !st.lastSent.IsZero() && now.Sub(st.lastSent) < e.drafts.minInterval {
		// 处于节流窗内：仅保留 rev 更大的最新帧，到期后一次性发送。
		if st.pending == nil || rev >= st.pendingRev {
			cp := ev
			st.pending = &cp
			st.pendingRev = rev
			st.targets = slices.Clone(targets)
		}
		if st.timer == nil {
			wait := e.drafts.minInterval - now.Sub(st.lastSent)
			bgCtx := context.WithoutCancel(ctx)
			st.timer = time.AfterFunc(wait, func() {
				e.flushPendingDraft(bgCtx, key)
			})
		}
		e.drafts.mu.Unlock()
		return nil
	}

	st.lastSent = now
	st.pending = nil
	e.drafts.mu.Unlock()
	e.fanoutEphemeral(ctx, targets, ev)
	return nil
}

func (e *Engine) flushPendingDraft(parent context.Context, key draftStreamKey) {
	e.drafts.mu.Lock()
	if e.drafts.stopped {
		e.drafts.mu.Unlock()
		return
	}
	st, ok := e.drafts.out[key]
	if !ok || st.pending == nil {
		if ok {
			st.timer = nil
		}
		e.drafts.mu.Unlock()
		return
	}
	ev := *st.pending
	targets := st.targets
	st.pending = nil
	st.targets = nil
	st.timer = nil
	st.lastSent = e.now()
	e.drafts.mu.Unlock()

	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	e.fanoutEphemeral(ctx, targets, ev)
}

// fanoutEphemeral 把一个瞬态事件并发发往全部目标服务器，等待全部完成后返回。
// 并发有上限；等待全部完成让同一草稿的后续修订不会越过前一修订。单个慢对端不推迟其他对端收到该事件。
func (e *Engine) fanoutEphemeral(ctx context.Context, targets []string, ev protocol.EphemeralEvent) {
	forEachLimit(targets, ephemeralConcurrency, func(peer string) {
		if !e.isPeerAllowed(peer) || e.isBlocked(ctx, store.BlockKindServer, peer) {
			return
		}
		_ = e.remote.SendEphemeral(ctx, peer, ev)
	})
}
