package refsite

import (
	"errors"
	"net/http"
	"slices"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
)

// SetBotCommands 设置本站机器人接受的命令。
func (s *Site) SetBotCommands(localUserID string, commands []adapterv1.BotCommand) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.users[localUserID]; !ok || !u.user.IsBot {
		return errors.New("user is not a local bot")
	}
	s.botCommands[localUserID] = slices.Clone(commands)
	return nil
}

func (s *Site) handleListBotCommands(w http.ResponseWriter, r *http.Request) {
	roomID := r.URL.Query().Get("local_room_id")
	if roomID == "" {
		writeError(w, http.StatusBadRequest, adapterv1.ErrorCodeInvalidRequest, "local_room_id is required", false)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[r.PathValue("local_user_id")]
	if !ok || u.user.IsShadow {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "user not found", false)
		return
	}
	if _, ok := s.rooms[roomID]; !ok {
		writeError(w, http.StatusNotFound, adapterv1.ErrorCodeNotFound, "room not found", false)
		return
	}
	items := []adapterv1.BotCommand{}
	if u.user.IsBot {
		items = append(items, s.botCommands[u.user.LocalUserID]...)
	}
	writeJSON(w, http.StatusOK, adapterv1.BotCommandListResponse{Items: items})
}
