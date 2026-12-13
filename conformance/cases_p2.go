package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// p2Cases 返回富消息与扩展机制（P2）一致性用例。
func p2Cases() []Case {
	return []Case{
		{
			ID:           "rich.media_and_sticker_idempotent",
			Group:        "rich-messages",
			Description:  "多图媒体与贴纸消息按 federation_id 幂等代写、完整保留全部 items 元数据且不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreMedia, adapterv1.CapabilityExtSticker},
			Run:          caseRichMediaAndSticker,
		},
		{
			ID:           "rich.reply_existing_and_missing_target",
			Group:        "rich-messages",
			Description:  "引用回复保留 reply_to_federation_id；被引用消息缺失时降级落盘不报错",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityCoreReply},
			Run:          caseRichReplyDegradation,
		},
		{
			ID:           "rich.reactions_converge_and_idempotent",
			Group:        "rich-messages",
			Description:  "表情反应添加与移除按 event_federation_id 幂等且按序收敛、不回流发件箱",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityExtReaction},
			Run:          caseRichReactionsConverge,
		},
		{
			ID:           "rich.pat_and_poll_messages",
			Group:        "rich-messages",
			Description:  "拍一拍与投票创建消息可正常代写并持久化 fallback_text",
			Capabilities: []string{adapterv1.CapabilityCoreText, adapterv1.CapabilityExtPat, adapterv1.CapabilityExtPoll},
			Run:          caseRichPatAndPoll,
		},
		{
			ID:           "rich.profile_update_refreshes_shadow_avatar",
			Group:        "rich-messages",
			Description:  "资料同步更新影子用户昵称与头像 URL 且不改变 local_user_id",
			Capabilities: []string{adapterv1.CapabilityCoreText},
			Run:          caseRichProfileRefresh,
		},
		{
			ID:           "rich.media_endpoint_auth_and_not_found",
			Group:        "rich-messages",
			Description:  "GET /media/{media_id} 强制共享密钥鉴权且未知媒体返回 404 NOT_FOUND",
			Capabilities: []string{adapterv1.CapabilityCoreMedia},
			Run:          caseRichMediaEndpointAuthAndNotFound,
		},
	}
}

func caseRichMediaAndSticker(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "p2m")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	img1ID := "img-" + env.RunID + "-1@site-b.example"
	img2ID := "img-" + env.RunID + "-2@site-b.example"
	mediaContent, _ := json.Marshal(adapterv1.MediaMessageContent{
		Items: []adapterv1.MediaItem{
			{
				MediaID:  img1ID,
				URL:      "http://127.0.0.1:8449/local/v1/media/" + img1ID + "?exp=9999999999&sig=test1",
				MimeType: "image/png",
				Size:     1024,
				Width:    640,
				Height:   480,
				Alt:      "sample image 1",
			},
			{
				MediaID:  img2ID,
				URL:      "http://127.0.0.1:8449/local/v1/media/" + img2ID + "?exp=9999999999&sig=test2",
				MimeType: "image/webp",
				Size:     2048,
				Width:    800,
				Height:   600,
				Alt:      "sample image 2",
			},
		},
		Caption: "look at these two images",
	})
	mediaFedID := fmt.Sprintf("01J9Z8IMG%s00@site-b.example", strings.ToUpper(env.RunID))
	mediaReq := adapterv1.WriteMessageRequest{
		FederationID:       mediaFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageMedia,
		Content:            mediaContent,
		FallbackText:       "[图片] look at these two images",
		OriginTS:           1796911430000,
	}
	first, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, mediaReq)
	if err != nil {
		return err
	}
	second, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, mediaReq)
	if err != nil {
		return err
	}
	if first.LocalMessageID != second.LocalMessageID || first.EventType != adapterv1.EventMessageMedia {
		return fmt.Errorf("media write not idempotent: first=%+v second=%+v", first, second)
	}
	// 合并多图必须完整保留全部 items[]，防止只解析 items[0]。
	var storedMedia adapterv1.MediaMessageContent
	if err := json.Unmarshal(first.Content, &storedMedia); err != nil {
		return fmt.Errorf("decode stored media content: %w (raw=%s)", err, string(first.Content))
	}
	if len(storedMedia.Items) != 2 || storedMedia.Items[0].MediaID != img1ID || storedMedia.Items[1].MediaID != img2ID || storedMedia.Caption != "look at these two images" {
		return fmt.Errorf("multi-item media message was truncated or altered: %+v", storedMedia)
	}
	listed, _, err := env.Client.ListRoomMessages(ctx, room.LocalRoomID, mediaFedID)
	if err != nil {
		return err
	}
	if len(listed.Items) != 1 {
		return fmt.Errorf("expected 1 media message in list query, got %d", len(listed.Items))
	}
	var listedMedia adapterv1.MediaMessageContent
	if err := json.Unmarshal(listed.Items[0].Content, &listedMedia); err != nil {
		return fmt.Errorf("decode listed media content: %w (raw=%s)", err, string(listed.Items[0].Content))
	}
	if len(listedMedia.Items) != 2 {
		return fmt.Errorf("listed media message did not preserve all items: raw=%s", string(listed.Items[0].Content))
	}

	stickerContent, _ := json.Marshal(adapterv1.StickerContent{
		StickerID: "wave",
		PackID:    "default",
		MediaID:   "stk-" + env.RunID + "@site-b.example",
		URL:       "http://127.0.0.1:8449/local/v1/media/stk-" + env.RunID + "@site-b.example?exp=9999999999&sig=test",
		MimeType:  "image/webp",
		Width:     128,
		Height:    128,
		Alt:       "wave sticker",
	})
	stickerFedID := fmt.Sprintf("01J9Z8STK%s00@site-b.example", strings.ToUpper(env.RunID))
	stickerRec, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       stickerFedID,
		Seq:                2,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventExtSticker,
		Content:            stickerContent,
		FallbackText:       "[贴纸: wave]",
		OriginTS:           1796911430001,
	})
	if err != nil {
		return err
	}
	if stickerRec.FederationID != stickerFedID || stickerRec.EventType != adapterv1.EventExtSticker {
		return fmt.Errorf("sticker record mismatch: %+v", stickerRec)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "media and sticker write")
}

func caseRichReplyDegradation(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "p2r")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	parentFedID := fmt.Sprintf("01J9Z8PAR%s00@site-b.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       parentFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"parent message"}`),
		FallbackText:       "parent message",
		OriginTS:           1796911430000,
	}); err != nil {
		return err
	}

	// 1. 引用已存在的消息：必须保留 reply_to_federation_id。
	replyFedID := fmt.Sprintf("01J9Z8RPL%s00@site-b.example", strings.ToUpper(env.RunID))
	replyContent, _ := json.Marshal(adapterv1.TextMessageContent{Body: "replying to parent", ReplyTo: parentFedID})
	replyRec, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:        replyFedID,
		Seq:                 2,
		SenderFederationID:  shadow.FederationID,
		EventType:           adapterv1.EventMessageText,
		Content:             replyContent,
		FallbackText:        "replying to parent",
		ReplyToFederationID: parentFedID,
		OriginTS:            1796911430010,
	})
	if err != nil {
		return err
	}
	if replyRec.ReplyToFederationID != parentFedID {
		return fmt.Errorf("reply_to_federation_id = %q, want %q", replyRec.ReplyToFederationID, parentFedID)
	}

	// 2. 引用不存在（缺失）的消息：站点必须接受写入并降级显示，不得报错拒绝。
	missingTarget := fmt.Sprintf("01J9Z8MIS%s00@site-b.example", strings.ToUpper(env.RunID))
	degradedFedID := fmt.Sprintf("01J9Z8DEG%s00@site-b.example", strings.ToUpper(env.RunID))
	degradedContent, _ := json.Marshal(adapterv1.TextMessageContent{Body: "reply to missing", ReplyTo: missingTarget})
	degradedRec, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:        degradedFedID,
		Seq:                 3,
		SenderFederationID:  shadow.FederationID,
		EventType:           adapterv1.EventMessageText,
		Content:             degradedContent,
		FallbackText:        "reply to missing",
		ReplyToFederationID: missingTarget,
		OriginTS:            1796911430020,
	})
	if err != nil {
		return fmt.Errorf("reply to missing message should degrade without error: %w", err)
	}
	if degradedRec.FederationID != degradedFedID || degradedRec.FallbackText != "reply to missing" {
		return fmt.Errorf("degraded reply record mismatch: %+v", degradedRec)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "reply write")
}

func caseRichReactionsConverge(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "p2x")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	msgFedID := fmt.Sprintf("01J9Z8RXM%s00@site-b.example", strings.ToUpper(env.RunID))
	if _, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       msgFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventMessageText,
		Content:            json.RawMessage(`{"body":"react to me"}`),
		FallbackText:       "react to me",
		OriginTS:           1796911430000,
	}); err != nil {
		return err
	}

	addEvtID := fmt.Sprintf("01J9Z8RXA%s00@site-b.example", strings.ToUpper(env.RunID))
	addReq := adapterv1.SetReactionRequest{
		EventFederationID:  addEvtID,
		SenderFederationID: shadow.FederationID,
		Emoji:              "👍",
		Action:             adapterv1.ReactionActionAdd,
		Seq:                2,
	}
	added, _, err := env.Client.SetReaction(ctx, room.LocalRoomID, msgFedID, addReq)
	if err != nil {
		return err
	}
	if !added.Active || added.Emoji != "👍" || added.MessageFederationID != msgFedID {
		return fmt.Errorf("add reaction mismatch: %+v", added)
	}
	addedAgain, _, err := env.Client.SetReaction(ctx, room.LocalRoomID, msgFedID, addReq)
	if err != nil {
		return err
	}
	if addedAgain != added {
		return fmt.Errorf("reaction add not idempotent: first=%+v second=%+v", added, addedAgain)
	}

	remEvtID := fmt.Sprintf("01J9Z8RXR%s00@site-b.example", strings.ToUpper(env.RunID))
	removed, _, err := env.Client.SetReaction(ctx, room.LocalRoomID, msgFedID, adapterv1.SetReactionRequest{
		EventFederationID:  remEvtID,
		SenderFederationID: shadow.FederationID,
		Emoji:              "👍",
		Action:             adapterv1.ReactionActionRemove,
		Seq:                3,
	})
	if err != nil {
		return err
	}
	if removed.Active {
		return fmt.Errorf("remove reaction left active=true: %+v", removed)
	}
	// 重放早先的 add 事件必须按 event_federation_id 幂等返回旧快照，不得重新激活已移除的反应。
	if _, _, err := env.Client.SetReaction(ctx, room.LocalRoomID, msgFedID, addReq); err != nil {
		return err
	}

	// 自定义图片表情反应：附带可选 media 对象添加、幂等重放，再仅凭 emoji 键移除。
	customMediaID := "emoji-" + env.RunID + "@site-b.example"
	customAddEvtID := fmt.Sprintf("01J9Z8RXC%s00@site-b.example", strings.ToUpper(env.RunID))
	customAddReq := adapterv1.SetReactionRequest{
		EventFederationID:  customAddEvtID,
		SenderFederationID: shadow.FederationID,
		Emoji:              ":custom_wave:",
		Action:             adapterv1.ReactionActionAdd,
		Seq:                4,
		Media: &adapterv1.ReactionMedia{
			MediaID:  customMediaID,
			URL:      "http://127.0.0.1:8449/local/v1/media/" + customMediaID + "?exp=9999999999&sig=test",
			MimeType: "image/webp",
			Width:    64,
			Height:   64,
			Alt:      "custom wave",
		},
	}
	customAdded, _, err := env.Client.SetReaction(ctx, room.LocalRoomID, msgFedID, customAddReq)
	if err != nil {
		return fmt.Errorf("add custom image reaction: %w", err)
	}
	if !customAdded.Active || customAdded.Emoji != ":custom_wave:" {
		return fmt.Errorf("custom image reaction mismatch: %+v", customAdded)
	}
	if customAdded.Media != nil && customAdded.Media.MediaID != customMediaID {
		return fmt.Errorf("custom reaction media_id = %q, want %q", customAdded.Media.MediaID, customMediaID)
	}
	customRemEvtID := fmt.Sprintf("01J9Z8RXD%s00@site-b.example", strings.ToUpper(env.RunID))
	customRemoved, _, err := env.Client.SetReaction(ctx, room.LocalRoomID, msgFedID, adapterv1.SetReactionRequest{
		EventFederationID:  customRemEvtID,
		SenderFederationID: shadow.FederationID,
		Emoji:              ":custom_wave:",
		Action:             adapterv1.ReactionActionRemove,
		Seq:                5,
	})
	if err != nil {
		return fmt.Errorf("remove custom image reaction: %w", err)
	}
	if customRemoved.Active {
		return fmt.Errorf("remove custom reaction left active=true: %+v", customRemoved)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "reaction set")
}

func caseRichPatAndPoll(ctx context.Context, env *Env) error {
	shadow, room, err := setupShadowAndMirrorRoom(ctx, env, "p2p")
	if err != nil {
		return err
	}
	outboxBefore, err := drainOutboxTail(ctx, env.Client)
	if err != nil {
		return err
	}

	patContent, _ := json.Marshal(adapterv1.PatContent{
		TargetFederationID: shadow.FederationID,
		Action:             "拍了拍",
		Suffix:             "的肩膀",
	})
	patFedID := fmt.Sprintf("01J9Z8PAT%s00@site-b.example", strings.ToUpper(env.RunID))
	patRec, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       patFedID,
		Seq:                1,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventExtPat,
		Content:            patContent,
		FallbackText:       shadow.DisplayName + " 拍了拍自己的肩膀",
		OriginTS:           1796911430000,
	})
	if err != nil {
		return err
	}
	if patRec.EventType != adapterv1.EventExtPat {
		return fmt.Errorf("pat event_type = %q, want %q", patRec.EventType, adapterv1.EventExtPat)
	}

	pollContent, _ := json.Marshal(adapterv1.PollCreateContent{
		Question: "中午吃什么？",
		Options: []adapterv1.PollOption{
			{ID: "a", Text: "拉面"},
			{ID: "b", Text: "咖喱"},
		},
		MultiSelect: false,
	})
	pollFedID := fmt.Sprintf("01J9Z8POL%s00@site-b.example", strings.ToUpper(env.RunID))
	pollRec, _, err := env.Client.WriteRoomMessage(ctx, room.LocalRoomID, adapterv1.WriteMessageRequest{
		FederationID:       pollFedID,
		Seq:                2,
		SenderFederationID: shadow.FederationID,
		EventType:          adapterv1.EventExtPollCreate,
		Content:            pollContent,
		FallbackText:       "[投票] 中午吃什么？",
		OriginTS:           1796911430010,
	})
	if err != nil {
		return err
	}
	if pollRec.EventType != adapterv1.EventExtPollCreate {
		return fmt.Errorf("poll event_type = %q, want %q", pollRec.EventType, adapterv1.EventExtPollCreate)
	}

	return assertNoOutboxEvents(ctx, env, outboxBefore, "pat and poll write")
}

func caseRichProfileRefresh(ctx context.Context, env *Env) error {
	fedID := fmt.Sprintf("prof-%s@site-b.example", env.RunID)
	first, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID:  fedID,
		DisplayName:   "Old Nick",
		AvatarURL:     "http://127.0.0.1:8449/local/v1/media/av1@site-b.example?exp=9999999999&sig=a",
		AvatarMediaID: "av1@site-b.example",
		Bio:           "v1",
	})
	if err != nil {
		return err
	}
	updated, _, err := env.Client.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{
		FederationID:  fedID,
		DisplayName:   "New Nick",
		AvatarURL:     "http://127.0.0.1:8449/local/v1/media/av2@site-b.example?exp=9999999999&sig=b",
		AvatarMediaID: "av2@site-b.example",
		Bio:           "v2",
	})
	if err != nil {
		return err
	}
	if updated.LocalUserID != first.LocalUserID {
		return fmt.Errorf("profile refresh changed local_user_id: %q -> %q", first.LocalUserID, updated.LocalUserID)
	}
	if updated.DisplayName != "New Nick" || updated.AvatarURL != "http://127.0.0.1:8449/local/v1/media/av2@site-b.example?exp=9999999999&sig=b" || updated.Bio != "v2" {
		return fmt.Errorf("profile refresh did not update fields: %+v", updated)
	}
	if updated.AvatarMediaID != "" && updated.AvatarMediaID != "av2@site-b.example" {
		return fmt.Errorf("profile refresh avatar_media_id = %q, want av2@site-b.example", updated.AvatarMediaID)
	}
	return nil
}

func caseRichMediaEndpointAuthAndNotFound(ctx context.Context, env *Env) error {
	missingID := "missing-media-" + env.RunID
	unauthResp, err := env.Client.DoWithAuth(ctx, "GET", "/media/"+missingID, nil, "")
	if err != nil {
		return err
	}
	if err := assertErrorResponse(unauthResp, 401, adapterv1.ErrorCodeUnauthorized); err != nil {
		return fmt.Errorf("GET /media without auth: %w", err)
	}
	resp, err := env.Client.GetMedia(ctx, missingID)
	if err != nil {
		return err
	}
	if err := assertErrorResponse(resp, 404, adapterv1.ErrorCodeNotFound); err != nil {
		return fmt.Errorf("GET /media for unknown id: %w", err)
	}
	return nil
}
