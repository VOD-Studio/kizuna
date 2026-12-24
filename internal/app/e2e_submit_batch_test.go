package app_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

const submitBatchPath = protocol.PathPrefix + "/submit/batch"

// startSubmitPair 启动持有方 A（限制正文 20 字节）与镜像方 B，返回 A 前置代理与两个已就绪的镜像房间。
func startSubmitPair(t *testing.T) (a, b *node, proxy *interposer, local, mirrors []string) {
	t.Helper()
	a, b = newNode(t, "A", true), newNode(t, "B", true)
	a.configure(b)
	b.configure(a)
	a.cfg.Limits.MaxMessageBodyBytes = 20
	proxy = a.interpose(t)
	t.Cleanup(func() { a.stop(); b.stop() })
	a.start()
	b.start()
	local, fed := a.federateExtraRooms(t, b, 2)
	mirrors = make([]string, len(fed))
	eventually(t, "mirrors ready", func() error {
		for i := range fed {
			var err error
			if mirrors[i], err = b.mirrorRoom(fed[i]); err != nil {
				return err
			}
			if m, err := b.member(mirrors[i], refsite.DefaultLocalUserID); err != nil || !m.Active {
				return fmt.Errorf("member not ready: %w", err)
			}
		}
		return nil
	})
	return a, b, proxy, local, mirrors
}

// queueWhileOffline 在 B 的边车停机期间由站点产生消息，使它们在恢复后一起进入提交队列。
// 每个房间发送 count 条，其中 rejected 号消息超出持有方正文上限。
func queueWhileOffline(t *testing.T, b *node, mirrors []string, count, rejected int) (want []string) {
	t.Helper()
	b.stop()
	for m := range count {
		body := fmt.Sprintf("m%d", m)
		if m == rejected {
			body = strings.Repeat("超", 20)
		} else {
			want = append(want, body)
		}
		for i, room := range mirrors {
			if _, err := b.ref.LocalSendMessage(room, refsite.DefaultLocalUserID, fmt.Sprintf("batch-%d-%d", i, m), body); err != nil {
				t.Fatal(err)
			}
		}
	}
	return want
}

func ownerHistory(a *node, local []string, want []string) error {
	for _, room := range local {
		msgs, err := a.messages(room)
		if err != nil {
			return err
		}
		if !slices.Equal(bodies(msgs), want) {
			return fmt.Errorf("%s = %v, want %v", room, bodies(msgs), want)
		}
	}
	return nil
}

func TestE2EBatchSubmitPartialRejection(t *testing.T) {
	const count, rejected = 5, 2
	a, b, proxy, local, mirrors := startSubmitPair(t)

	var (
		mu      sync.Mutex
		batches []protocol.SubmitBatchRequest
		gate    = make(chan struct{})
	)
	proxy.set(func(_ http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.URL.Path == submitBatchPath {
			var req protocol.SubmitBatchRequest
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			batches = append(batches, req)
			mu.Unlock()
		}
		if r.URL.Path == submitBatchPath || strings.HasSuffix(r.URL.Path, "/submit") {
			<-gate // 扣住首个提交（单条或批次，取决于当时已入队的数量），让其余事件在队列中积压。
		}
		return false
	})
	want := queueWhileOffline(t, b, mirrors, count, rejected)
	b.start()
	eventually(t, "every outbox event queued", func() error {
		var st app.Status
		b.local(http.MethodGet, app.PathStatus, nil, &st)
		if st.Stats.PendingSubmits < count*len(mirrors) {
			return fmt.Errorf("pending submits = %d", st.Stats.PendingSubmits)
		}
		return nil
	})
	close(gate)

	eventually(t, "remaining events sequenced in order", func() error { return ownerHistory(a, local, want) })
	mu.Lock()
	multiRoom, mixed := false, false
	for _, req := range batches {
		rooms := map[string]bool{}
		for _, ev := range req.Events {
			rooms[ev.Room] = true
			mixed = mixed || strings.Contains(string(ev.Content), "超")
		}
		multiRoom = multiRoom || len(rooms) > 1
	}
	mu.Unlock()
	if !multiRoom || !mixed {
		t.Fatalf("batches = %d, multi-room = %v, contained rejected event = %v", len(batches), multiRoom, mixed)
	}

	eventually(t, "rejected events reach dead letters and the site", func() error {
		var st app.Status
		b.local(http.MethodGet, app.PathStatus, nil, &st)
		n := 0
		for _, dl := range st.DeadLetters {
			if dl.Kind == "submit" && dl.Code == protocol.CodeContentTooLarge {
				n++
			}
		}
		if n != len(mirrors) {
			return fmt.Errorf("dead letters = %+v", st.DeadLetters)
		}
		for i, room := range mirrors {
			if rej, ok := b.ref.RejectedMessage(room, fmt.Sprintf("batch-%d-%d", i, rejected)); !ok || rej.Code != protocol.CodeContentTooLarge {
				return fmt.Errorf("room %d rejection = %+v", i, rej)
			}
		}
		return nil
	})
}

// TestE2EBatchSubmitFallsBackForOldPeers 验证对端未声明 core.batch_submit 时只使用单条提交。
func TestE2EBatchSubmitFallsBackForOldPeers(t *testing.T) {
	const count = 5
	a, b, proxy, local, mirrors := startSubmitPair(t)
	proxy.mu.Lock()
	proxy.modify = func(resp *http.Response) error {
		if resp.Request.URL.Path != protocol.WellKnownPath {
			return nil
		}
		var wk protocol.WellKnown
		if err := json.NewDecoder(resp.Body).Decode(&wk); err != nil {
			return err
		}
		wk.Capabilities = slices.DeleteFunc(wk.Capabilities, func(c string) bool { return c == protocol.CapabilityBatchSubmit })
		raw, _ := json.Marshal(wk)
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		resp.ContentLength = int64(len(raw))
		resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
		return nil
	}
	proxy.mu.Unlock()
	proxy.set(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.URL.Path != submitBatchPath {
			return false
		}
		t.Errorf("batch submit sent to a peer that never negotiated it")
		protocol.WriteError(w, protocol.Errorf(http.StatusNotFound, protocol.CodeInvalidRequest, false, "endpoint not supported"))
		return true
	})
	want := queueWhileOffline(t, b, mirrors, count, -1) // B 重启后重新抓取 well-known。
	b.start()
	eventually(t, "single submits keep order", func() error { return ownerHistory(a, local, want) })
}
