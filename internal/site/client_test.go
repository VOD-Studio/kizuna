package site

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
)

func TestClientAgainstReferenceSite(t *testing.T) {
	ref := refsite.New(refsite.Options{Secret: "secret"})
	srv := httptest.NewServer(ref.Handler())
	defer srv.Close()
	ctx := context.Background()

	c := NewClient(srv.URL, "secret", 5*time.Second)
	caps, err := c.Capabilities(ctx)
	if err != nil || caps.AdapterVersion != adapterv1.AdapterVersion {
		t.Fatalf("Capabilities = %+v, %v", caps, err)
	}
	if _, err := c.UpsertShadowUser(ctx, adapterv1.UpsertShadowUserRequest{FederationID: "bob@site-b.example", DisplayName: "Bob"}); err != nil {
		t.Fatal(err)
	}
	room, err := c.UpsertMirrorRoom(ctx, adapterv1.UpsertMirrorRoomRequest{
		FederationRoomID: "01J9Z8K7M6N5P4Q3R2S1T0VWXY@site-b.example", OwnerDomain: "site-b.example", Name: "R", Kind: adapterv1.RoomKindGroup,
	})
	if err != nil {
		t.Fatal(err)
	}
	msg := adapterv1.WriteMessageRequest{
		FederationID: "01J9Z8M1A2B3C4D5E6F7G8H9JK@site-b.example", Seq: 1, SenderFederationID: "bob@site-b.example",
		EventType: adapterv1.EventMessageText, Content: []byte(`{"body":"hi"}`), FallbackText: "hi", OriginTS: 1,
	}
	first, err := c.WriteMessage(ctx, room.LocalRoomID, msg)
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.WriteMessage(ctx, room.LocalRoomID, msg)
	if err != nil || again.LocalMessageID != first.LocalMessageID {
		t.Fatalf("idempotent write = %+v, %v", again, err)
	}

	_, err = c.GetRoom(ctx, "missing")
	if !IsStatus(err, http.StatusNotFound) || !HasCode(err, adapterv1.ErrorCodeNotFound) || IsRetryable(err) {
		t.Fatalf("missing room err = %v", err)
	}
	wrong := NewClient(srv.URL, "wrong", 5*time.Second)
	if _, err := wrong.Capabilities(ctx); !IsStatus(err, http.StatusUnauthorized) || IsRetryable(err) {
		t.Fatalf("wrong secret err = %v", err)
	}
	down := NewClient("http://127.0.0.1:1", "secret", time.Second)
	if _, err := down.Capabilities(ctx); err == nil || !IsRetryable(err) {
		t.Fatalf("unreachable site err = %v", err)
	}

	ref.PutLocalMedia("clip", "video/mp4", []byte("0123456789"))
	st, hdr, body, err := c.OpenMedia(ctx, "clip", http.MethodGet, "bytes=3-6")
	if err != nil {
		t.Fatalf("OpenMedia range: %v", err)
	}
	part, _ := io.ReadAll(body)
	_ = body.Close()
	if st != http.StatusPartialContent || string(part) != "3456" || hdr.Get("Content-Range") != "bytes 3-6/10" {
		t.Fatalf("OpenMedia range = status=%d part=%q range=%q", st, string(part), hdr.Get("Content-Range"))
	}
}
