package refsite

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// BotFunctionHandler 是参考站点一项机器人功能的实现；两个函数都可以为空。
type BotFunctionHandler struct {
	// Preview 返回确认卡片上的说明；返回错误表示站点不允许这次操作。
	Preview func(call adapterv1.BotFunctionCall) (adapterv1.BotFunctionPreview, error)
	// Execute 以确认者的账号执行；同一 call_id 只会调用一次。
	Execute func(call adapterv1.BotFunctionCall) adapterv1.BotFunctionResult
}

type botFunction struct {
	adapterv1.BotFunction
	handler BotFunctionHandler
}

// SetSiteAdmin 设置本地用户是否为站点管理员。
func (s *Site) SetSiteAdmin(localUserID string, admin bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.users[localUserID]
	if !ok || st.user.IsShadow {
		return errors.New("local user not found")
	}
	st.user.IsSiteAdmin = admin
	return nil
}

// SetBuiltinBotFunctions 更新内置能力与可选策略；nil 或空的 builtins 都显式关闭所有内置能力。
func (s *Site) SetBuiltinBotFunctions(builtins, approval, delegation []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.botPolicy = adapterv1.BotFunctionListResponse{
		Builtins: append([]string{}, builtins...), Approval: slices.Clone(approval), Delegation: slices.Clone(delegation),
	}
}

// SetBuiltinBotAutomation 更新允许事件触发自动执行的内置能力列表。
func (s *Site) SetBuiltinBotAutomation(automation []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.botPolicy.Automation = slices.Clone(automation)
}

// AddBotFunction 登记一项开放给机器人的功能；同名的替换原来的。
func (s *Site) AddBotFunction(f adapterv1.BotFunction, h BotFunctionHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.botFunctions = slices.DeleteFunc(s.botFunctions, func(b botFunction) bool { return b.Name == f.Name })
	s.botFunctions = append(s.botFunctions, botFunction{BotFunction: f, handler: h})
}

// RemoveBotFunction 停止开放一项功能。
func (s *Site) RemoveBotFunction(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.botFunctions = slices.DeleteFunc(s.botFunctions, func(b botFunction) bool { return b.Name == name })
}

// LocalAnswerCard 模拟本地用户点击卡片按钮。
func (s *Site) LocalAnswerCard(roomID, actorLocalUserID, cardFedID, action string, values map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rs, ok := s.rooms[roomID]
	if !ok || !rs.room.Federated {
		return errors.New("room is not federated")
	}
	if localID, ok := rs.msgByFedID[cardFedID]; !ok || rs.messages[localID].EventType != adapterv1.EventExtCardCreate {
		return errors.New("card not found")
	}
	if m, ok := rs.members[actorLocalUserID]; !ok || !m.Active || m.IsShadow {
		return errors.New("user is not a local member")
	}
	answer := adapterv1.CardAnswerContent{CardID: cardFedID, Action: action}
	for id, v := range values {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if answer.Values == nil {
			answer.Values = map[string]json.RawMessage{}
		}
		answer.Values[id] = raw
	}
	payload, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	s.appendOutboxLocked(context.Background(), adapterv1.OutboxEvent{
		EventType:        adapterv1.EventExtCardAnswer,
		LocalRoomID:      roomID,
		FederationRoomID: rs.room.FederationRoomID,
		ActorLocalUserID: actorLocalUserID,
		OccurredAt:       time.Now().UTC(),
		Payload:          payload,
		FallbackText:     "答复了机器人的卡片",
	})
	return nil
}

func (s *Site) handleListBotFunctions(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.botPolicy
	list.Items = make([]adapterv1.BotFunction, 0, len(s.botFunctions))
	for _, f := range s.botFunctions {
		list.Items = append(list.Items, f.BotFunction)
	}
	writeJSON(w, http.StatusOK, list)
}

// botFunctionCall 解析请求并核对功能、确认者与房间；失败时已写出响应。
func (s *Site) botFunctionCall(w http.ResponseWriter, r *http.Request) (adapterv1.BotFunctionCall, botFunction, bool) {
	var req adapterv1.BotFunctionCall
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, err.Error(), false)
		return req, botFunction{}, false
	}
	if !validateFedID(req.CallID) || !validateFedID(req.BotFederationID) || strings.TrimSpace(req.ActorLocalUserID) == "" || strings.TrimSpace(req.LocalRoomID) == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "call_id, bot_federation_id, actor_local_user_id and local_room_id are required", false)
		return req, botFunction{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.botFunctions, func(f botFunction) bool { return f.Name == r.PathValue("name") })
	if i < 0 {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "function not found", false)
		return req, botFunction{}, false
	}
	if st, ok := s.users[req.ActorLocalUserID]; !ok || st.user.IsShadow || st.user.IsBot || !st.user.CanLogin {
		writeError(w, http.StatusForbidden, adapterv1.ErrorCodeForbidden, "actor is not a local human user", false)
		return req, botFunction{}, false
	}
	if _, ok := s.rooms[req.LocalRoomID]; !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return req, botFunction{}, false
	}
	return req, s.botFunctions[i], true
}

func (s *Site) handlePreviewBotFunction(w http.ResponseWriter, r *http.Request) {
	call, f, ok := s.botFunctionCall(w, r)
	if !ok {
		return
	}
	var out adapterv1.BotFunctionPreview
	if f.handler.Preview != nil {
		var err error
		if out, err = f.handler.Preview(call); err != nil {
			writeError(w, http.StatusForbidden, adapterv1.ErrorCodeForbidden, err.Error(), false)
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Site) handleExecuteBotFunction(w http.ResponseWriter, r *http.Request) {
	call, f, ok := s.botFunctionCall(w, r)
	if !ok {
		return
	}
	s.callMu.Lock()
	defer s.callMu.Unlock()
	res, done := s.botResults[call.CallID]
	if !done {
		res = adapterv1.BotFunctionResult{Status: adapterv1.CardDone}
		if f.handler.Execute != nil {
			res = f.handler.Execute(call)
		}
		s.botResults[call.CallID] = res
	}
	writeJSON(w, http.StatusOK, res)
}
