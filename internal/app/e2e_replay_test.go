package app_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
)

// peerClient 返回以 n 的身份签名的服务器间客户端，用于直接驱动对端协议端点。
func (n *node) peerClient(t testing.TB) (*s2s.Client, *s2s.Signer) {
	t.Helper()
	peers, err := s2s.NewPeers(n.cfg.Peers)
	if err != nil {
		t.Fatal(err)
	}
	km, err := keys.NewManager(n.cfg.Keys.File)
	if err != nil {
		t.Fatal(err)
	}
	signer := s2s.NewSigner(n.addr, km, time.Now)
	return s2s.NewClient(peers, signer, s2s.NewHTTPClient(5*time.Second)), signer
}

// TestE2EReplayRejectedAcrossRestart 验证防重放集合在内存中生效，且重启不会让旧签名重新可用。
func TestE2EReplayRejectedAcrossRestart(t *testing.T) {
	a, b := newNode(t, "A", true), newNode(t, "B", true)
	fedRoom, mirror := setupPairAndFederatedRoom(t, a, b)

	client, signer := b.peerClient(t)
	target := "http://" + a.addr + protocol.PathPrefix + "/rooms/" + url.PathEscape(fedRoom) + "/backfill?after=0&limit=1"
	captured, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := signer.Sign(captured, nil); err != nil {
		t.Fatal(err)
	}
	send := func() *protocol.Error {
		req := captured.Clone(context.Background())
		req.Body = io.NopCloser(bytes.NewReader(nil))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode == http.StatusOK {
			return nil
		}
		return protocol.DecodeError(resp.StatusCode, raw)
	}

	if perr := send(); perr != nil {
		t.Fatalf("first use rejected: %v", perr)
	}
	if perr := send(); perr == nil || perr.Code != protocol.CodeReplayDetected || perr.Retryable {
		t.Fatalf("replay = %v, want %s", perr, protocol.CodeReplayDetected)
	}

	a.stop()
	a.start()
	if perr := send(); perr == nil || perr.Code != protocol.CodeSignatureExpired || !perr.Retryable {
		t.Fatalf("replay after restart = %v, want retryable %s", perr, protocol.CodeSignatureExpired)
	}
	if _, err := client.Backfill(context.Background(), a.addr, fedRoom, 0, 1); err != nil {
		t.Fatalf("re-signed request after restart: %v", err)
	}

	// 重启后的投递不需要站点介入。
	if _, err := a.ref.LocalSendMessage(refsite.DefaultRoomID, refsite.DefaultLocalUserID, "after-restart", "after restart"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "message delivered after restart", func() error {
		msgs, err := b.messages(mirror)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			if m.Body == "after restart" {
				return nil
			}
		}
		return io.EOF
	})
}
