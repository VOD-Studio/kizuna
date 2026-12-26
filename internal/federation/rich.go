package federation

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/media"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/site"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// qualifyMediaID 将本地媒体 ID 转为 `<id>@<domain>`；已是合法联邦媒体 ID 则原样保留。
func (e *Engine) qualifyMediaID(raw string) (string, error) {
	if e.media != nil {
		return e.media.QualifyID(raw)
	}
	if _, _, err := media.ParseMediaID(raw); err == nil {
		return raw, nil
	}
	if !fedid.ValidName(raw) {
		return "", permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid media_id %q", raw)
	}
	return raw + "@" + e.domain, nil
}

// signMediaURL 为远端或本地联邦媒体生成本机边车签名访问链接；未配置媒体代理时返回空串。
func (e *Engine) signMediaURL(mediaID string) string {
	if e.media == nil || mediaID == "" {
		return ""
	}
	return e.media.SignURL(mediaID)
}

// prepareOutboundContent 对出站富消息内容做校验、补全联邦媒体 ID 并清除站点内网 URL。
func (e *Engine) prepareOutboundContent(eventType string, raw json.RawMessage) (json.RawMessage, error) {
	switch eventType {
	case adapterv1.EventMessageText:
		var c adapterv1.TextMessageContent
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.Body) == "" {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "text message requires a non-empty body")
		}
		if c.Mentions != nil {
			sanitized, err := sanitizeMentions(c.Mentions)
			if err != nil {
				return nil, err
			}
			c.Mentions = sanitized
		}
		if err := validateForwardedOutbound(c.Forwarded); err != nil {
			return nil, err
		}
		if c.Proposal != nil {
			if err := e.prepareProposal(c.Proposal, c.Body); err != nil {
				return nil, err
			}
		}
		return mustJSON(c), nil
	case adapterv1.EventMessageMedia:
		var c adapterv1.MediaMessageContent
		if err := json.Unmarshal(raw, &c); err != nil || len(c.Items) == 0 {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "media message requires at least one item")
		}
		for i := range c.Items {
			item := &c.Items[i]
			if item.Kind != "" && !validMediaKind(item.Kind) {
				return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid media kind %q", item.Kind)
			}
			id, err := e.qualifyMediaID(item.MediaID)
			if err != nil {
				return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid media_id: %v", err)
			}
			item.MediaID = id
			// 不向对端暴露本站内网或明文媒体链接，由接收方边车经媒体代理签名访问；接收占位字段仅由接收方生成。
			item.URL = ""
			item.Unavailable = false
			item.UnavailableReason = ""
			if item.SHA256 != "" {
				norm, ok := normalizeSHA256Hex(item.SHA256)
				if !ok {
					return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid media sha256 %q", item.SHA256)
				}
				item.SHA256 = norm
			}
			if item.Thumbnail != nil {
				if strings.TrimSpace(item.Thumbnail.MediaID) == "" || strings.TrimSpace(item.Thumbnail.MimeType) == "" {
					return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "media thumbnail requires media_id and mime_type")
				}
				tid, err := e.qualifyMediaID(item.Thumbnail.MediaID)
				if err != nil {
					return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid thumbnail media_id: %v", err)
				}
				item.Thumbnail.MediaID = tid
				item.Thumbnail.URL = ""
				if item.Thumbnail.SHA256 != "" {
					norm, ok := normalizeSHA256Hex(item.Thumbnail.SHA256)
					if !ok {
						return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid thumbnail sha256 %q", item.Thumbnail.SHA256)
					}
					item.Thumbnail.SHA256 = norm
				}
			}
		}
		if c.Mentions != nil {
			sanitized, err := sanitizeMentions(c.Mentions)
			if err != nil {
				return nil, err
			}
			c.Mentions = sanitized
		}
		if err := validateForwardedOutbound(c.Forwarded); err != nil {
			return nil, err
		}
		return mustJSON(c), nil
	case adapterv1.EventExtSticker:
		var c adapterv1.StickerContent
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.StickerID) == "" || strings.TrimSpace(c.MediaID) == "" {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "sticker requires sticker_id and media_id")
		}
		id, err := e.qualifyMediaID(c.MediaID)
		if err != nil {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid sticker media_id: %v", err)
		}
		c.MediaID = id
		c.URL = ""
		if err := validateForwardedOutbound(c.Forwarded); err != nil {
			return nil, err
		}
		return mustJSON(c), nil
	case adapterv1.EventMessageEdit:
		var c adapterv1.MessageEditPayload
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.TargetFederationID) == "" || len(c.Content) == 0 {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "edit requires target and content")
		}
		if m := extractMentions(c.Content); m != nil {
			if _, err := sanitizeMentions(m); err != nil {
				return nil, err
			}
		}
		return mustJSON(c), nil
	case adapterv1.EventMessageRedact:
		var c adapterv1.MessageRedactPayload
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.TargetFederationID) == "" {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "redact requires target")
		}
		return mustJSON(c), nil
	case adapterv1.EventExtReactionSet:
		var c adapterv1.ReactionSetPayload
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.TargetFederationID) == "" || strings.TrimSpace(c.Emoji) == "" {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "reaction requires target and emoji")
		}
		if c.Action != adapterv1.ReactionActionAdd && c.Action != adapterv1.ReactionActionRemove {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "reaction action must be add or remove")
		}
		if c.Media != nil {
			if strings.TrimSpace(c.Media.MediaID) == "" || strings.TrimSpace(c.Media.MimeType) == "" {
				return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "reaction media requires media_id and mime_type")
			}
			id, err := e.qualifyMediaID(c.Media.MediaID)
			if err != nil {
				return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "invalid reaction media_id: %v", err)
			}
			c.Media.MediaID = id
			// 不向对端暴露本站内网或明文链接，由接收方边车经媒体代理签名访问。
			c.Media.URL = ""
		}
		return mustJSON(c), nil
	case adapterv1.EventExtPat:
		var c adapterv1.PatContent
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.TargetFederationID) == "" {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "pat requires target")
		}
		return mustJSON(c), nil
	case adapterv1.EventExtPollCreate:
		var c adapterv1.PollCreateContent
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.Question) == "" || len(c.Options) < 2 {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "poll create requires question and at least 2 options")
		}
		return mustJSON(c), nil
	case adapterv1.EventExtPollVote:
		var c adapterv1.PollVoteContent
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.PollFederationID) == "" || len(c.OptionIDs) == 0 {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "poll vote requires poll_id and option_ids")
		}
		// 清除镜像方可能填的计票字段，计票只能由持有方生成。
		c.Tally = nil
		c.TotalVoters = 0
		return mustJSON(c), nil
	case adapterv1.EventExtPollClose:
		var c adapterv1.PollCloseContent
		if err := json.Unmarshal(raw, &c); err != nil || strings.TrimSpace(c.PollFederationID) == "" {
			return nil, permanent(string(adapterv1.ErrorCodeInvalidRequest), "poll close requires poll_id")
		}
		c.Tally = nil
		c.TotalVoters = 0
		c.ClosedAt = nil
		return mustJSON(c), nil
	default:
		return raw, nil
	}
}

// InferMediaKind 按 ADR-0012 规则推断媒体条目类型：显式填写合法 kind 时沿用，缺省时按 MIME 前缀推断。
func InferMediaKind(kind adapterv1.MediaKind, mimeType string) adapterv1.MediaKind {
	if validMediaKind(kind) {
		return kind
	}
	mt, _, err := mime.ParseMediaType(mimeType)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(mimeType))
	} else {
		mt = strings.ToLower(mt)
	}
	switch {
	case strings.HasPrefix(mt, "image/"):
		return adapterv1.MediaKindImage
	case strings.HasPrefix(mt, "video/"):
		return adapterv1.MediaKindVideo
	case strings.HasPrefix(mt, "audio/"):
		return adapterv1.MediaKindAudio
	default:
		return adapterv1.MediaKindFile
	}
}

func validMediaKind(k adapterv1.MediaKind) bool {
	switch k {
	case adapterv1.MediaKindImage, adapterv1.MediaKindVideo, adapterv1.MediaKindAudio, adapterv1.MediaKindVoice, adapterv1.MediaKindFile:
		return true
	default:
		return false
	}
}

func normalizeSHA256Hex(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", false
	}
	return s, true
}

// capableForMediaItems 检查接收站点是否具备处理媒体消息内所有条目（如文件或语音）所需的能力（ADR-0012）。
func (e *Engine) capableForMediaItems(eventType string, raw json.RawMessage) bool {
	if eventType != adapterv1.EventMessageMedia {
		return true
	}
	var c adapterv1.MediaMessageContent
	if json.Unmarshal(raw, &c) != nil {
		return true
	}
	for _, item := range c.Items {
		switch InferMediaKind(item.Kind, item.MimeType) {
		case adapterv1.MediaKindFile:
			if !e.capable(adapterv1.CapabilityCoreMediaFile) {
				return false
			}
		case adapterv1.MediaKindVoice:
			if !e.capable(adapterv1.CapabilityCoreMediaVoice) {
				return false
			}
		}
	}
	return true
}

// rewriteInboundMediaContent 为入站媒体、缩略图与贴纸按接收策略注入本机签名代理 URL，或将超限条目降级为占位（ADR-0012）。
func (e *Engine) rewriteInboundMediaContent(eventType string, raw json.RawMessage) json.RawMessage {
	switch eventType {
	case adapterv1.EventMessageMedia:
		var c adapterv1.MediaMessageContent
		if json.Unmarshal(raw, &c) != nil {
			return raw
		}
		for i := range c.Items {
			item := &c.Items[i]
			effectiveKind := InferMediaKind(item.Kind, item.MimeType)
			if e.media != nil {
				if ok, reason := e.media.AcceptsPolicy(item.MimeType, item.Size); !ok {
					item.Unavailable = true
					item.UnavailableReason = reason
					item.URL = ""
				} else {
					item.Unavailable = false
					item.UnavailableReason = ""
					if item.MediaID != "" {
						opts := media.SignOptions{
							Kind:   effectiveKind,
							Name:   item.Name,
							SHA256: item.SHA256,
						}
						e.media.RegisterMetadata(item.MediaID, opts)
						item.URL = e.media.SignURLWithOptions(item.MediaID, opts)
					}
				}
				if item.Thumbnail != nil && item.Thumbnail.MediaID != "" {
					if ok, _ := e.media.AcceptsPolicy(item.Thumbnail.MimeType, item.Thumbnail.Size); ok {
						topts := media.SignOptions{
							Kind:   adapterv1.MediaKindImage,
							SHA256: item.Thumbnail.SHA256,
						}
						e.media.RegisterMetadata(item.Thumbnail.MediaID, topts)
						item.Thumbnail.URL = e.media.SignURLWithOptions(item.Thumbnail.MediaID, topts)
					} else {
						item.Thumbnail.URL = ""
					}
				}
			}
		}
		return mustJSON(c)
	case adapterv1.EventExtSticker:
		var c adapterv1.StickerContent
		if json.Unmarshal(raw, &c) != nil {
			return raw
		}
		if c.MediaID != "" {
			c.URL = e.signMediaURL(c.MediaID)
		}
		return mustJSON(c)
	default:
		return raw
	}
}

func validateMessageBodyLimit(raw json.RawMessage, maxBytes int) error {
	if maxBytes <= 0 {
		return nil
	}
	var obj struct {
		Body    string `json:"body"`
		Caption string `json:"caption"`
	}
	_ = json.Unmarshal(raw, &obj)
	if len(obj.Body) > maxBytes {
		return protocol.Errorf(http.StatusUnprocessableEntity, protocol.CodeContentTooLarge, false, "message body exceeds max %d bytes", maxBytes)
	}
	if len(obj.Caption) > maxBytes {
		return protocol.Errorf(http.StatusUnprocessableEntity, protocol.CodeContentTooLarge, false, "media caption exceeds max %d bytes", maxBytes)
	}
	return nil
}

// extractReplyTo 从消息负载 JSON 对象中提取可选的 reply_to 联邦消息 ID。
func extractReplyTo(raw json.RawMessage) string {
	var envelope struct {
		ReplyTo string `json:"reply_to"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return ""
	}
	return strings.TrimSpace(envelope.ReplyTo)
}

// validateAndCompleteRichOwner 由持有方在定序前校验编辑、撤回、反应、拍一拍与投票事件并补全权威计票。
func (e *Engine) validateAndCompleteRichOwner(ctx context.Context, tx store.Tx, room store.Room, ev *protocol.Event, now time.Time) error {
	switch ev.Type {
	case adapterv1.EventMessageText, adapterv1.EventMessageMedia, adapterv1.EventExtSticker:
		if err := validateMessageBodyLimit(ev.Content, e.limits.MaxMessageBodyBytes); err != nil {
			return err
		}
		if err := validateMentionsOwner(ctx, tx, room, ev.Sender, ev.Content); err != nil {
			return err
		}
		if err := validateForwardedOwner(ev.Content); err != nil {
			return err
		}
		return validateThreadRootOwner(ctx, tx, room, ev.Content)

	case adapterv1.EventMessageEdit:
		var c adapterv1.MessageEditPayload
		if err := json.Unmarshal(ev.Content, &c); err != nil || strings.TrimSpace(c.TargetFederationID) == "" || len(c.Content) == 0 {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid edit content")
		}
		if err := validateMessageBodyLimit(c.Content, e.limits.MaxMessageBodyBytes); err != nil {
			return err
		}
		if err := validateMentionsOwner(ctx, tx, room, ev.Sender, c.Content); err != nil {
			return err
		}
		target, err := tx.GetEventByID(ctx, c.TargetFederationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && target.RoomID != room.ID) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "edit target %s not found in room", c.TargetFederationID)
		}
		if err != nil {
			return err
		}
		if target.Sender != ev.Sender {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only the original sender may edit a message")
		}
		if original, err := decodeEvent(target); err != nil {
			return err
		} else if t, ok := decodeContent[adapterv1.TextMessageContent](original); ok && t.Proposal != nil {
			// 征求确认的话发出后不能改：否则用户看到的和他确认的可能不是一回事。
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "a proposal cannot be edited")
		}
		redacted, err := isMessageRedacted(ctx, tx, room.ID, c.TargetFederationID)
		if err != nil {
			return err
		}
		if redacted {
			return protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "cannot edit a redacted message")
		}
		if strings.TrimSpace(c.FallbackText) == "" {
			c.FallbackText = ev.FallbackText
		}
		ev.Content = mustJSON(c)

	case adapterv1.EventMessageRedact:
		var c adapterv1.MessageRedactPayload
		if err := json.Unmarshal(ev.Content, &c); err != nil || strings.TrimSpace(c.TargetFederationID) == "" {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid redact content")
		}
		target, err := tx.GetEventByID(ctx, c.TargetFederationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && target.RoomID != room.ID) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "redact target %s not found in room", c.TargetFederationID)
		}
		if err != nil {
			return err
		}
		if target.Sender != ev.Sender && ev.Authority == nil {
			m, err := tx.GetMember(ctx, room.ID, ev.Sender)
			if err != nil || !m.Active || !isRoomAdmin(m.Role) {
				return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only sender or room admin may redact a message")
			}
		}

	case adapterv1.EventExtReactionSet:
		var c adapterv1.ReactionSetPayload
		if err := json.Unmarshal(ev.Content, &c); err != nil || strings.TrimSpace(c.TargetFederationID) == "" || strings.TrimSpace(c.Emoji) == "" {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid reaction content")
		}
		if c.Action != adapterv1.ReactionActionAdd && c.Action != adapterv1.ReactionActionRemove {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid reaction action")
		}
		if c.Media != nil {
			if strings.TrimSpace(c.Media.MediaID) == "" || strings.TrimSpace(c.Media.MimeType) == "" {
				return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "reaction media requires media_id and mime_type")
			}
			if _, _, err := media.ParseMediaID(c.Media.MediaID); err != nil {
				return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid reaction media_id: %v", err)
			}
			c.Media.URL = ""
			ev.Content = mustJSON(c)
		}
		target, err := tx.GetEventByID(ctx, c.TargetFederationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && target.RoomID != room.ID) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "reaction target %s not found in room", c.TargetFederationID)
		}
		if err != nil {
			return err
		}

	case adapterv1.EventExtPat:
		var c adapterv1.PatContent
		if err := json.Unmarshal(ev.Content, &c); err != nil || strings.TrimSpace(c.TargetFederationID) == "" {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid pat content")
		}
		if m, err := tx.GetMember(ctx, room.ID, c.TargetFederationID); errors.Is(err, store.ErrNotFound) || (err == nil && !m.Active) {
			return protocol.Errorf(http.StatusForbidden, protocol.CodeSenderNotMember, false, "pat target %s is not a member", c.TargetFederationID)
		} else if err != nil {
			return err
		}

	case adapterv1.EventExtPollCreate:
		if fedid.Domain(ev.Sender) != e.domain {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only owning server may create polls")
		}
		var c adapterv1.PollCreateContent
		if err := json.Unmarshal(ev.Content, &c); err != nil || strings.TrimSpace(c.Question) == "" || len(c.Options) < 2 {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "poll requires question and at least 2 options")
		}
		seen := make(map[string]bool, len(c.Options))
		for _, opt := range c.Options {
			if strings.TrimSpace(opt.ID) == "" || strings.TrimSpace(opt.Text) == "" || seen[opt.ID] {
				return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "poll option ids must be non-empty and unique")
			}
			seen[opt.ID] = true
		}

	case adapterv1.EventExtPollVote:
		var c adapterv1.PollVoteContent
		if err := json.Unmarshal(ev.Content, &c); err != nil || strings.TrimSpace(c.PollFederationID) == "" || len(c.OptionIDs) == 0 {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid poll vote content")
		}
		poll, err := tx.GetPoll(ctx, c.PollFederationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && poll.RoomID != room.ID) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "poll %s not found in room", c.PollFederationID)
		}
		if err != nil {
			return err
		}
		if poll.Closed || (!poll.ClosesAt.IsZero() && !now.Before(poll.ClosesAt)) {
			return protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "poll %s is already closed", c.PollFederationID)
		}
		if !poll.MultiSelect && len(c.OptionIDs) > 1 {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "single-choice poll accepts only one option")
		}
		var opts []adapterv1.PollOption
		if err := json.Unmarshal([]byte(poll.OptionsJSON), &opts); err != nil {
			return err
		}
		validOpt := make(map[string]bool, len(opts))
		for _, o := range opts {
			validOpt[o.ID] = true
		}
		dedup := make([]string, 0, len(c.OptionIDs))
		seen := map[string]bool{}
		for _, id := range c.OptionIDs {
			if !validOpt[id] {
				return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "unknown poll option %q", id)
			}
			if !seen[id] {
				seen[id] = true
				dedup = append(dedup, id)
			}
		}
		c.OptionIDs = dedup
		// 记录选票并计算持有方权威计票结果写入事件内容后再广播。
		if err := tx.UpsertPollVote(ctx, store.PollVote{
			PollID:      poll.PollID,
			Voter:       ev.Sender,
			OptionsJSON: string(mustJSON(c.OptionIDs)),
			UpdatedAt:   now,
		}); err != nil {
			return err
		}
		tally, voters, err := computePollTally(ctx, tx, poll, opts)
		if err != nil {
			return err
		}
		c.Tally = tally
		c.TotalVoters = voters
		ev.Content = mustJSON(c)

	case adapterv1.EventExtPollClose:
		if fedid.Domain(ev.Sender) != e.domain {
			return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only owning server may close polls")
		}
		var c adapterv1.PollCloseContent
		if err := json.Unmarshal(ev.Content, &c); err != nil || strings.TrimSpace(c.PollFederationID) == "" {
			return protocol.Errorf(http.StatusBadRequest, protocol.CodeInvalidRequest, false, "invalid poll close content")
		}
		poll, err := tx.GetPoll(ctx, c.PollFederationID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && poll.RoomID != room.ID) {
			return protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "poll %s not found in room", c.PollFederationID)
		}
		if err != nil {
			return err
		}
		if poll.Closed {
			return protocol.Errorf(http.StatusConflict, protocol.CodePermissionDenied, false, "poll %s is already closed", c.PollFederationID)
		}
		if poll.Creator != ev.Sender {
			m, err := tx.GetMember(ctx, room.ID, ev.Sender)
			if err != nil || !m.Active || !isRoomAdmin(m.Role) {
				return protocol.Errorf(http.StatusForbidden, protocol.CodePermissionDenied, false, "only poll creator or admin may close a poll")
			}
		}
		var opts []adapterv1.PollOption
		if err := json.Unmarshal([]byte(poll.OptionsJSON), &opts); err != nil {
			return err
		}
		tally, voters, err := computePollTally(ctx, tx, poll, opts)
		if err != nil {
			return err
		}
		closedAt := now.Truncate(time.Second)
		c.Tally = tally
		c.TotalVoters = voters
		c.ClosedAt = &closedAt
		ev.Content = mustJSON(c)
	}
	return nil
}

func isMessageRedacted(ctx context.Context, tx store.Tx, roomID, targetID string) (bool, error) {
	room, err := tx.GetRoom(ctx, roomID)
	if err != nil {
		return false, err
	}
	hit, err := anyRedacted(ctx, tx, roomID, 0, room.LastSeq, map[string]bool{targetID: true})
	return hit != "", err
}

// anyRedacted 在房间序号 after+1..last 中查找撤回过 targets 中任一消息的事件，返回首个命中的消息 ID；没有时返回空串。
func anyRedacted(ctx context.Context, tx store.Tx, roomID string, after, last int64, targets map[string]bool) (string, error) {
	if len(targets) == 0 {
		return "", nil
	}
	for after < last {
		batch, err := tx.ListEvents(ctx, roomID, after, last, 500)
		if err != nil || len(batch) == 0 {
			return "", err
		}
		for _, s := range batch {
			after = s.Seq
			if s.Type != adapterv1.EventMessageRedact {
				continue
			}
			ev, err := decodeEvent(s)
			if err != nil {
				continue
			}
			if c, ok := decodeContent[adapterv1.MessageRedactPayload](ev); ok && targets[c.TargetFederationID] {
				return c.TargetFederationID, nil
			}
		}
	}
	return "", nil
}

func computePollTally(ctx context.Context, tx store.Tx, poll store.Poll, opts []adapterv1.PollOption) ([]adapterv1.PollOptionTally, int64, error) {
	votes, err := tx.ListPollVotes(ctx, poll.PollID)
	if err != nil {
		return nil, 0, err
	}
	counts := make(map[string]int64, len(opts))
	for _, v := range votes {
		var chosen []string
		if json.Unmarshal([]byte(v.OptionsJSON), &chosen) != nil {
			continue
		}
		for _, id := range chosen {
			counts[id]++
		}
	}
	tally := make([]adapterv1.PollOptionTally, 0, len(opts))
	for _, o := range opts {
		tally = append(tally, adapterv1.PollOptionTally{OptionID: o.ID, Votes: counts[o.ID]})
	}
	return tally, int64(len(votes)), nil
}

// applyPollStateEffect 将投票创建、投票与截止的状态同步到 polls / poll_votes 表（持有方与镜像方共用）。
func applyPollStateEffect(ctx context.Context, tx store.Tx, room *store.Room, ev protocol.Event, now time.Time) error {
	switch ev.Type {
	case adapterv1.EventExtPollCreate:
		c, ok := decodeContent[adapterv1.PollCreateContent](ev)
		if !ok {
			return nil
		}
		var closesAt time.Time
		if c.ClosesAt != nil {
			closesAt = c.ClosesAt.UTC()
		}
		return tx.InsertPoll(ctx, store.Poll{
			PollID:      ev.ID,
			RoomID:      room.ID,
			Creator:     ev.Sender,
			Question:    c.Question,
			OptionsJSON: string(mustJSON(c.Options)),
			MultiSelect: c.MultiSelect,
			ClosesAt:    closesAt,
			CreatedAt:   now,
		})
	case adapterv1.EventExtPollVote:
		c, ok := decodeContent[adapterv1.PollVoteContent](ev)
		if !ok || c.PollFederationID == "" {
			return nil
		}
		return tx.UpsertPollVote(ctx, store.PollVote{
			PollID:      c.PollFederationID,
			Voter:       ev.Sender,
			OptionsJSON: string(mustJSON(c.OptionIDs)),
			UpdatedAt:   now,
		})
	case adapterv1.EventExtPollClose:
		c, ok := decodeContent[adapterv1.PollCloseContent](ev)
		if !ok || c.PollFederationID == "" {
			return nil
		}
		closedAt := now
		if c.ClosedAt != nil {
			closedAt = c.ClosedAt.UTC()
		}
		return tx.ClosePoll(ctx, c.PollFederationID, closedAt)
	}
	return nil
}

// applyRichControlEvent 将编辑、撤回、反应、投票计票更新与已读水位应用到本地站点。
func (e *Engine) applyRichControlEvent(ctx context.Context, room store.Room, local string, ev protocol.Event) error {
	switch ev.Type {
	case adapterv1.EventMessageEdit:
		if !e.capable(adapterv1.CapabilityCoreEdit) {
			return nil
		}
		var c adapterv1.MessageEditPayload
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return permanent("INVALID_EVENT", "invalid edit payload")
		}
		fb := c.FallbackText
		if strings.TrimSpace(fb) == "" {
			fb = ev.FallbackText
		}
		editContent := c.Content
		var resolvedMentions *adapterv1.ResolvedMentions
		if e.capable(adapterv1.CapabilityCoreMention) {
			if m := extractMentions(editContent); m != nil {
				prev := e.previousMentionsForMessage(ctx, room.ID, c.TargetFederationID, ev.Seq)
				var rerr error
				resolvedMentions, rerr = e.resolveMentions(ctx, m, prev)
				if rerr != nil {
					return rerr
				}
			}
		} else {
			editContent = stripJSONFields(editContent, "mentions")
		}
		_, err := e.site.EditMessage(ctx, local, c.TargetFederationID, adapterv1.EditMessageRequest{
			EditFederationID:   ev.ID,
			SenderFederationID: ev.Sender,
			Seq:                ev.Seq,
			Content:            editContent,
			FallbackText:       fb,
			ResolvedMentions:   resolvedMentions,
		})
		if site.IsStatus(err, http.StatusNotFound) {
			// 目标消息可能在镜像方加入点之前，安全跳过不阻塞后续序号。
			return nil
		}
		return e.classifyWriteError(ctx, err, ev.Sender, ev.Origin() != e.domain)

	case adapterv1.EventMessageRedact:
		// 撤回为合规站点强制执行命令，不因能力列表省略而跳过。
		var c adapterv1.MessageRedactPayload
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return permanent("INVALID_EVENT", "invalid redact payload")
		}
		_, err := e.site.RedactMessage(ctx, local, c.TargetFederationID, adapterv1.RedactMessageRequest{
			RedactFederationID: ev.ID,
			SenderFederationID: ev.Sender,
			Seq:                ev.Seq,
			Reason:             c.Reason,
		})
		if site.IsStatus(err, http.StatusNotFound) {
			return nil
		}
		return e.classifyWriteError(ctx, err, ev.Sender, ev.Origin() != e.domain)

	case adapterv1.EventExtReactionSet:
		if !e.capable(adapterv1.CapabilityExtReaction) {
			return nil
		}
		var c adapterv1.ReactionSetPayload
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return permanent("INVALID_EVENT", "invalid reaction payload")
		}
		if ev.Origin() != e.domain {
			if err := e.ensureShadow(ctx, ev.Sender); err != nil {
				return err
			}
		}
		var reactionMedia *adapterv1.ReactionMedia
		if c.Media != nil {
			m := *c.Media
			if m.MediaID != "" {
				m.URL = e.signMediaURL(m.MediaID)
			}
			reactionMedia = &m
		}
		_, err := e.site.SetReaction(ctx, local, c.TargetFederationID, adapterv1.SetReactionRequest{
			EventFederationID:  ev.ID,
			SenderFederationID: ev.Sender,
			Emoji:              c.Emoji,
			Action:             c.Action,
			Seq:                ev.Seq,
			Media:              reactionMedia,
		})
		if site.IsStatus(err, http.StatusNotFound) {
			return nil
		}
		return e.classifyWriteError(ctx, err, ev.Sender, ev.Origin() != e.domain)

	case adapterv1.EventExtPollVote, adapterv1.EventExtPollClose:
		if !e.capable(adapterv1.CapabilityExtPoll) {
			return nil
		}
		return e.applyPollResultToSite(ctx, room, local, ev)

	case adapterv1.EventReadAdvance:
		if !e.capable(adapterv1.CapabilityCoreRead) || ev.Origin() == e.domain {
			return nil
		}
		var c adapterv1.ReadAdvancePayload
		if err := json.Unmarshal(ev.Content, &c); err != nil || c.LastReadSeq < 1 {
			return permanent("INVALID_EVENT", "invalid read advance payload")
		}
		_, err := e.site.UpdateReadReceipt(ctx, local, adapterv1.UpdateReadReceiptRequest{
			FederationUserID:     ev.Sender,
			LastReadSeq:          c.LastReadSeq,
			LastReadFederationID: c.LastReadFederationID,
		})
		return e.classifyWriteError(ctx, err, ev.Sender, true)
	}
	return nil
}

// applyPollResultToSite 将持有方广播的投票计票或截止结果同步回原投票消息，保证两站展示一致。
func (e *Engine) applyPollResultToSite(ctx context.Context, _ store.Room, local string, ev protocol.Event) error {
	var (
		pollID      string
		tally       []adapterv1.PollOptionTally
		totalVoters int64
		closed      bool
		closedAt    *time.Time
	)
	if ev.Type == adapterv1.EventExtPollVote {
		var c adapterv1.PollVoteContent
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return permanent("INVALID_EVENT", "invalid poll vote")
		}
		pollID, tally, totalVoters = c.PollFederationID, c.Tally, c.TotalVoters
	} else {
		var c adapterv1.PollCloseContent
		if err := json.Unmarshal(ev.Content, &c); err != nil {
			return permanent("INVALID_EVENT", "invalid poll close")
		}
		pollID, tally, totalVoters, closed, closedAt = c.PollFederationID, c.Tally, c.TotalVoters, true, c.ClosedAt
	}
	var poll store.Poll
	err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		poll, err = tx.GetPoll(ctx, pollID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var opts []adapterv1.PollOption
	_ = json.Unmarshal([]byte(poll.OptionsJSON), &opts)
	updated := struct {
		Question    string                      `json:"question"`
		Options     []adapterv1.PollOption      `json:"options"`
		MultiSelect bool                        `json:"multi_select"`
		Tally       []adapterv1.PollOptionTally `json:"tally"`
		TotalVoters int64                       `json:"total_voters"`
		Closed      bool                        `json:"closed"`
		ClosedAt    *time.Time                  `json:"closed_at,omitempty"`
	}{
		Question:    poll.Question,
		Options:     opts,
		MultiSelect: poll.MultiSelect,
		Tally:       tally,
		TotalVoters: totalVoters,
		Closed:      closed || poll.Closed,
		ClosedAt:    closedAt,
	}
	fb := "[投票] " + poll.Question
	if updated.Closed {
		fb = "[投票已截止] " + poll.Question
	}
	_, err = e.site.EditMessage(ctx, local, pollID, adapterv1.EditMessageRequest{
		EditFederationID:   ev.ID,
		SenderFederationID: ev.Sender,
		Seq:                ev.Seq,
		Content:            mustJSON(updated),
		FallbackText:       fb,
	})
	if site.IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return e.classifyWriteError(ctx, err, ev.Sender, ev.Origin() != e.domain)
}

// PollState 查询指定投票的当前权威计票状态（供测试与运维接口使用）。
func (e *Engine) PollState(ctx context.Context, pollID string) (store.Poll, []adapterv1.PollOptionTally, int64, error) {
	var (
		poll   store.Poll
		tally  []adapterv1.PollOptionTally
		voters int64
	)
	err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		poll, err = tx.GetPoll(ctx, pollID)
		if err != nil {
			return err
		}
		var opts []adapterv1.PollOption
		if err := json.Unmarshal([]byte(poll.OptionsJSON), &opts); err != nil {
			return err
		}
		tally, voters, err = computePollTally(ctx, tx, poll, opts)
		return err
	})
	return poll, tally, voters, err
}

// ServeMedia 实现 S2S 流式媒体拉取端点（委托给本机媒体代理，支持 HEAD 与 Range，严禁开放代理）。
func (e *Engine) ServeMedia(w http.ResponseWriter, r *http.Request, origin, mediaID string) {
	if e.media == nil {
		protocol.WriteError(w, protocol.Errorf(http.StatusNotFound, protocol.CodeMediaNotFound, false, "media proxy is not configured"))
		return
	}
	e.media.ServeS2SHTTP(w, r, origin, mediaID)
}

// isRoomAdmin 判断成员角色是否拥有房间治理权限。
func isRoomAdmin(role string) bool {
	return role == string(adapterv1.MemberRoleOwner) || role == string(adapterv1.MemberRoleAdmin)
}

// isPeerAllowed 检查对端是否在当前白名单中。
func (e *Engine) isPeerAllowed(domain string) bool {
	if e.peerSet != nil {
		return e.peerSet.Allowed(domain)
	}
	e.peersMu.RLock()
	defer e.peersMu.RUnlock()
	return slices.Contains(e.peers, domain)
}

// closeExpiredPollsStep 由持有方后台定期执行：自动截止已到达 closes_at 的活跃投票并广播权威最终计票。
func (e *Engine) closeExpiredPollsStep(ctx context.Context) int {
	now := e.now()
	var expired []store.Poll
	if err := e.store.View(ctx, func(tx store.Tx) error {
		var err error
		expired, err = tx.ListExpiredOpenPolls(ctx, now)
		return err
	}); err != nil || len(expired) == 0 {
		return 0
	}
	closedCount := 0
	for _, p := range expired {
		var servers []store.RoomServer
		var created bool
		err := e.store.Update(ctx, func(tx store.Tx) error {
			room, err := tx.GetRoom(ctx, p.RoomID)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil || room.Role != store.RoleOwner || room.State != store.RoomActive {
				return err
			}
			sender := p.Creator
			if fedid.Domain(sender) != e.domain {
				// 投票创建于归属移交之前：以本站的群主或管理员代为截止。
				members, err := tx.ListMembers(ctx, p.RoomID, true)
				if err != nil {
					return err
				}
				i := slices.IndexFunc(members, func(m store.Member) bool { return m.Domain == e.domain && isRoomAdmin(m.Role) })
				if i < 0 {
					return nil
				}
				sender = members[i].UserID
			}
			ev := protocol.Event{
				ID:           fedid.NewEventID(e.domain, now),
				Type:         adapterv1.EventExtPollClose,
				Room:         p.RoomID,
				Sender:       sender,
				OriginTS:     now.UnixMilli(),
				Content:      mustJSON(adapterv1.PollCloseContent{PollFederationID: p.PollID}),
				FallbackText: "[投票已截止] " + p.Question,
			}
			if _, created, err = e.sequence(ctx, tx, room, ev, now); err != nil {
				return err
			}
			servers, err = tx.ListRoomServers(ctx, p.RoomID)
			return err
		})
		if err != nil {
			e.log.Warn("auto close expired poll failed", "poll", p.PollID, "error", err)
			continue
		}
		if created {
			closedCount++
			e.wakeApply()
			for _, rs := range servers {
				e.wakeDeliver(rs.Server)
			}
		}
	}
	return closedCount
}
