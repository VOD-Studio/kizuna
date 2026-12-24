package app_test

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/conformance/refsite"
	"github.com/VOD-Studio/kizuna/internal/app"
	"github.com/VOD-Studio/kizuna/internal/config"
	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/s2s"
)

func reportPerfMetrics(b *testing.B, count int, elapsed time.Duration, latencies []time.Duration, rateUnit string) {
	b.Helper()
	if count == 0 || elapsed <= 0 {
		return
	}
	b.ReportMetric(float64(count)/elapsed.Seconds(), rateUnit)
	if len(latencies) == 0 {
		return
	}
	sorted := slices.Clone(latencies)
	slices.Sort(sorted)
	p50 := percentileDuration(sorted, 0.50)
	p99 := percentileDuration(sorted, 0.99)
	b.ReportMetric(float64(p50)/float64(time.Millisecond), "p50-ms")
	b.ReportMetric(float64(p99)/float64(time.Millisecond), "p99-ms")
}

func percentileDuration(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// BenchmarkHotRoomEndToEnd 压测单热点房间端到端吞吐与延迟：
// 三节点拓扑（持有方 A + 镜像方 B、C），每轮由镜像方 B 并发发出一个批次的消息，
// 度量经提交 → 持有方定序 → 投递并应用到全部镜像方（B 回声确认 + C 落盘）的吞吐与 p50/p99 延迟。
func BenchmarkHotRoomEndToEnd(b *testing.B) {
	const burst = 16

	a := newNode(b, "A", true)
	nodeB := newNode(b, "B", true)
	nodeC := newNode(b, "C", true)
	a.configure(nodeB, nodeC)
	nodeB.configure(a, nodeC)
	nodeC.configure(a, nodeB)
	a.start()
	nodeB.start()
	nodeC.start()
	b.Cleanup(func() { a.stop(); nodeB.stop(); nodeC.stop() })

	user := refsite.DefaultLocalUserID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
		b.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(b, a, refsite.DefaultRoomID, user, nodeB.user(user), "bench-inv-b")
	conformanceInvite(b, a, refsite.DefaultRoomID, user, nodeC.user(user), "bench-inv-c")

	var mirrorB, mirrorC string
	eventually(b, "mirrors B and C ready", func() error {
		var err error
		if mirrorB, err = nodeB.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if mirrorC, err = nodeC.mirrorRoom(fedRoom); err != nil {
			return err
		}
		if m, err := nodeB.member(mirrorB, user); err != nil || !m.Active {
			return fmt.Errorf("B member not ready: %w", err)
		}
		if m, err := nodeC.member(mirrorC, user); err != nil || !m.Active {
			return fmt.Errorf("C member not ready: %w", err)
		}
		if m, err := a.member(refsite.DefaultRoomID, nodeB.user(user)); err != nil || !m.Active {
			return fmt.Errorf("B shadow on A not ready: %w", err)
		}
		if m, err := a.member(refsite.DefaultRoomID, nodeC.user(user)); err != nil || !m.Active {
			return fmt.Errorf("C shadow on A not ready: %w", err)
		}
		return nil
	})

	ctx := context.Background()
	var (
		latencies []time.Duration
		offsetB   int
		offsetC   int
		totalMsgs int
	)

	b.ResetTimer()
	wallStart := time.Now()
	for iter := 0; iter < b.N; iter++ {
		sentAt := make(map[string]time.Time, burst)
		bodyToTxn := make(map[string]string, burst)
		ackSeen := make(map[string]bool, burst)
		cSeen := make(map[string]bool, burst)
		doneSeen := make(map[string]bool, burst)

		for i := range burst {
			txn := fmt.Sprintf("hot-%d-%d", iter, i)
			body := fmt.Sprintf("hot-msg-%d-%d", iter, i)
			sentAt[txn] = time.Now()
			bodyToTxn[body] = txn
			if _, err := nodeB.ref.LocalSendMessage(mirrorB, user, txn, body); err != nil {
				b.Fatalf("send message: %v", err)
			}
		}

		deadline := time.Now().Add(30 * time.Second)
		for len(doneSeen) < burst {
			if time.Now().After(deadline) {
				b.Fatalf("timed out waiting for hot room burst %d: ack=%d c=%d done=%d", iter, len(ackSeen), len(cSeen), len(doneSeen))
			}
			now := time.Now()
			if len(ackSeen) < burst {
				if page, err := nodeB.site.ListRoomMessages(ctx, mirrorB, strconv.Itoa(offsetB), 500); err == nil {
					for _, rec := range page.Items {
						if _, ok := sentAt[rec.TxnID]; ok && !ackSeen[rec.TxnID] {
							ackSeen[rec.TxnID] = true
							if cSeen[rec.TxnID] && !doneSeen[rec.TxnID] {
								doneSeen[rec.TxnID] = true
								latencies = append(latencies, now.Sub(sentAt[rec.TxnID]))
							}
						}
					}
				}
			}
			if len(cSeen) < burst {
				if page, err := nodeC.site.ListRoomMessages(ctx, mirrorC, strconv.Itoa(offsetC), 500); err == nil {
					for _, rec := range page.Items {
						if txn, ok := bodyToTxn[rec.FallbackText]; ok && !cSeen[txn] {
							cSeen[txn] = true
							if ackSeen[txn] && !doneSeen[txn] {
								doneSeen[txn] = true
								latencies = append(latencies, now.Sub(sentAt[txn]))
							}
						}
					}
				}
			}
			if len(doneSeen) < burst {
				time.Sleep(time.Millisecond)
			}
		}
		offsetB += burst
		offsetC += burst
		totalMsgs += burst
	}
	elapsed := time.Since(wallStart)
	b.StopTimer()

	reportPerfMetrics(b, totalMsgs, elapsed, latencies, "msgs/s")
}

// BenchmarkMultiRoomFanout 压测大量房间对多对端的扇出投递：
// 四节点拓扑（持有方 A + 镜像方 B、C、D），12 个联邦房间。
// 每轮持有方 A 在全部 12 个房间各发一条消息，度量 12×3=36 路跨站投递的吞吐与 p50/p99 延迟。
func BenchmarkMultiRoomFanout(b *testing.B) {
	const numRooms = 12

	a := newNode(b, "A", true)
	mirrors := []*node{
		newNode(b, "B", true),
		newNode(b, "C", true),
		newNode(b, "D", true),
	}
	a.configure(mirrors...)
	for i, m := range mirrors {
		peers := []*node{a}
		for j, other := range mirrors {
			if i != j {
				peers = append(peers, other)
			}
		}
		m.configure(peers...)
	}
	a.start()
	for _, m := range mirrors {
		m.start()
	}
	b.Cleanup(func() {
		a.stop()
		for _, m := range mirrors {
			m.stop()
		}
	})

	user := refsite.DefaultLocalUserID
	localRooms := make([]string, numRooms)
	fedRooms := make([]string, numRooms)
	mirrorRooms := make([][]string, len(mirrors))
	for i := range mirrors {
		mirrorRooms[i] = make([]string, numRooms)
	}

	for r := range numRooms {
		localID := fmt.Sprintf("bench-room-%d", r)
		localRooms[r] = localID
		if err := a.ref.CreateLocalRoom(localID, fmt.Sprintf("Bench Room %d", r), user); err != nil {
			b.Fatalf("create room %s: %v", localID, err)
		}
		var room adapterv1.Room
		if code := a.local(http.MethodPost, "/local/v1/rooms/"+localID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
			b.Fatalf("federate %s status %d", localID, code)
		}
		fedRooms[r] = room.FederationRoomID
		for pi, peer := range mirrors {
			conformanceInvite(b, a, localID, user, peer.user(user), fmt.Sprintf("fanout-inv-%d-%d", r, pi))
		}
	}

	eventually(b, "all fanout mirror rooms ready", func() error {
		for pi, peer := range mirrors {
			for r := range numRooms {
				if mirrorRooms[pi][r] == "" {
					id, err := peer.mirrorRoom(fedRooms[r])
					if err != nil {
						return err
					}
					mirrorRooms[pi][r] = id
				}
				if m, err := peer.member(mirrorRooms[pi][r], user); err != nil || !m.Active {
					return fmt.Errorf("peer %s room %d not active: %w", peer.name, r, err)
				}
			}
		}
		return nil
	})

	ctx := context.Background()
	offsets := make([][]int, len(mirrors))
	for i := range mirrors {
		offsets[i] = make([]int, numRooms)
	}
	var (
		latencies       []time.Duration
		totalDeliveries int
	)

	b.ResetTimer()
	wallStart := time.Now()
	for iter := 0; iter < b.N; iter++ {
		sentAt := make([]time.Time, numRooms)
		wantBody := make([]string, numRooms)
		for r := range numRooms {
			txn := fmt.Sprintf("fan-%d-%d", iter, r)
			body := fmt.Sprintf("fan-msg-%d-%d", iter, r)
			wantBody[r] = body
			sentAt[r] = time.Now()
			if _, err := a.ref.LocalSendMessage(localRooms[r], user, txn, body); err != nil {
				b.Fatalf("send room %d: %v", r, err)
			}
		}

		pending := numRooms * len(mirrors)
		arrived := make([][]bool, len(mirrors))
		for i := range mirrors {
			arrived[i] = make([]bool, numRooms)
		}
		deadline := time.Now().Add(30 * time.Second)
		for pending > 0 {
			if time.Now().After(deadline) {
				b.Fatalf("timed out waiting for fanout iter %d, remaining=%d", iter, pending)
			}
			now := time.Now()
			for pi, peer := range mirrors {
				for r := range numRooms {
					if arrived[pi][r] {
						continue
					}
					page, err := peer.site.ListRoomMessages(ctx, mirrorRooms[pi][r], strconv.Itoa(offsets[pi][r]), 50)
					if err != nil {
						continue
					}
					for _, rec := range page.Items {
						if rec.FallbackText == wantBody[r] {
							arrived[pi][r] = true
							offsets[pi][r]++
							pending--
							latencies = append(latencies, now.Sub(sentAt[r]))
							break
						}
					}
				}
			}
			if pending > 0 {
				time.Sleep(time.Millisecond)
			}
		}
		totalDeliveries += numRooms * len(mirrors)
	}
	elapsed := time.Since(wallStart)
	b.StopTimer()

	reportPerfMetrics(b, totalDeliveries, elapsed, latencies, "deliveries/s")
	b.ReportMetric(float64(b.N*numRooms)/elapsed.Seconds(), "msgs/s")
}

// BenchmarkInboundSignedRequests 压测入站签名请求速率：
// 并发从对端 B 向持有方 A 发送真实签名的 S2S Backfill 请求，覆盖 RFC 9421 验签、摘要、公钥缓存与防重放路径。
func BenchmarkInboundSignedRequests(b *testing.B) {
	a := newNode(b, "A", true)
	nodeB := newNode(b, "B", true)
	a.configure(nodeB)
	nodeB.configure(a)
	// 默认限流（ADR-0011）低于快速机器的验签吞吐，不放宽会以 429 失败；本基准度量验签路径，不度量限流。
	a.cfg.RateLimit.Backfill = config.RateLimitGroup{Rate: 1e6, Burst: 1e6}
	a.start()
	nodeB.start()
	b.Cleanup(func() { a.stop(); nodeB.stop() })

	user := refsite.DefaultLocalUserID
	var room adapterv1.Room
	if code := a.local(http.MethodPost, "/local/v1/rooms/"+refsite.DefaultRoomID+"/federate", app.FederateRequest{ActorLocalUserID: user}, &room); code != http.StatusOK {
		b.Fatalf("federate status %d", code)
	}
	fedRoom := room.FederationRoomID
	conformanceInvite(b, a, refsite.DefaultRoomID, user, nodeB.user(user), "bench-signed-inv")
	eventually(b, "B joined room for inbound signed benchmark", func() error {
		mirror, err := nodeB.mirrorRoom(fedRoom)
		if err != nil {
			return err
		}
		m, err := nodeB.member(mirror, user)
		if err != nil || !m.Active {
			return fmt.Errorf("B member not ready: %w", err)
		}
		return nil
	})

	peers, err := s2s.NewPeers(nodeB.cfg.Peers)
	if err != nil {
		b.Fatalf("new peers: %v", err)
	}
	km, err := keys.NewManager(nodeB.cfg.Keys.File)
	if err != nil {
		b.Fatalf("load B keys: %v", err)
	}
	httpClient := s2s.NewHTTPClient(10 * time.Second)
	client := s2s.NewClient(peers, s2s.NewSigner(nodeB.addr, km, time.Now), httpClient)

	ctx := context.Background()
	// 预热一次，让 A 缓存 B 的 well-known 公钥，避免冷启动拉取干扰稳态吞吐度量。
	if _, err := client.Backfill(ctx, a.addr, fedRoom, 0, 1); err != nil {
		b.Fatalf("warmup backfill: %v", err)
	}

	var (
		mu        sync.Mutex
		latencies []time.Duration
	)
	b.ResetTimer()
	wallStart := time.Now()
	b.RunParallel(func(pb *testing.PB) {
		local := make([]time.Duration, 0, 64)
		for pb.Next() {
			t0 := time.Now()
			if _, err := client.Backfill(ctx, a.addr, fedRoom, 0, 1); err != nil {
				b.Errorf("signed backfill failed: %v", err)
				return
			}
			local = append(local, time.Since(t0))
		}
		mu.Lock()
		latencies = append(latencies, local...)
		mu.Unlock()
	})
	elapsed := time.Since(wallStart)
	b.StopTimer()

	reportPerfMetrics(b, len(latencies), elapsed, latencies, "req/s")
}
