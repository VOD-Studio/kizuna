package protocol

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidType(t *testing.T) {
	for typ, want := range map[string]bool{
		"kizuna.message.text":         true,
		"kizuna.ext.poll.create":      true,
		"x.com.example.card":          true,
		"x.example.card":              false,
		"kizuna.message":              false,
		"Kizuna.message.text":         false,
		"other.message.text":          false,
		"kizuna..text":                false,
		"kizuna.message.text/../evil": false,
	} {
		if got := ValidType(typ); got != want {
			t.Errorf("ValidType(%q) = %v, want %v", typ, got, want)
		}
	}
}

func validEvent() Event {
	return Event{
		ID:           "01J9Z8M1A2B3C4D5E6F7G8H9JK@site-a.example",
		Type:         "kizuna.message.text",
		Room:         "01J9Z8K7M6N5P4Q3R2S1T0VWXY@site-b.example",
		Sender:       "alice@site-a.example",
		OriginTS:     1796911430123,
		TxnID:        "txn-1",
		Content:      json.RawMessage(`{"body":"hi"}`),
		FallbackText: "hi",
	}
}

func TestValidateEnvelope(t *testing.T) {
	if err := ValidateEnvelope(validEvent(), true); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
	if e := validEvent(); e.Origin() != "site-a.example" {
		t.Fatalf("Origin = %q", e.Origin())
	}
	cases := map[string]struct {
		mutate func(*Event)
		code   string
	}{
		"bad id":        {func(e *Event) { e.ID = "x@site-a.example" }, CodeInvalidRequest},
		"bad type":      {func(e *Event) { e.Type = "message" }, CodeInvalidRequest},
		"missing room":  {func(e *Event) { e.Room = "" }, CodeInvalidRequest},
		"bad sender":    {func(e *Event) { e.Sender = "alice" }, CodeInvalidRequest},
		"array content": {func(e *Event) { e.Content = json.RawMessage(`[1]`) }, CodeInvalidRequest},
		"no fallback":   {func(e *Event) { e.FallbackText = "  " }, CodeMissingFallbackText},
		"negative seq":  {func(e *Event) { e.Seq = -1 }, CodeInvalidRequest},
	}
	for name, tc := range cases {
		e := validEvent()
		tc.mutate(&e)
		err := ValidateEnvelope(e, true)
		if err == nil || err.Code != tc.code {
			t.Errorf("%s: err = %v, want code %s", name, err, tc.code)
		}
	}
	user := validEvent()
	user.Room = ""
	if err := ValidateEnvelope(user, false); err != nil {
		t.Fatalf("user-level event rejected: %v", err)
	}
}

func TestErrorRoundTrip(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, Errorf(http.StatusForbidden, CodeSenderMuted, false, "muted until %d", 5))
	got := DecodeError(rec.Code, rec.Body.Bytes())
	if got.Status != http.StatusForbidden || got.Code != CodeSenderMuted || got.Retryable || got.Message != "muted until 5" {
		t.Fatalf("round trip = %+v", got)
	}
	if e := DecodeError(http.StatusBadGateway, []byte("<html>")); e.Code != CodeNetwork || !e.Retryable {
		t.Fatalf("proxy error = %+v", e)
	}
	if e := DecodeError(http.StatusNotFound, []byte("not found")); e.Retryable {
		t.Fatalf("plain 404 marked retryable: %+v", e)
	}
	rec = httptest.NewRecorder()
	WriteError(rec, Errorf(http.StatusTooManyRequests, CodeRateLimited, true, "slow down"))
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("rate limited response missing Retry-After")
	}
}
