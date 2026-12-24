package federation

import (
	"context"
	"net/http"
	"sync"
	"time"

	adapterv1 "github.com/VOD-Studio/kizuna/adapter/v1"
	"github.com/VOD-Studio/kizuna/internal/fedid"
	"github.com/VOD-Studio/kizuna/internal/protocol"
	"github.com/VOD-Studio/kizuna/internal/s2s"
	"github.com/VOD-Studio/kizuna/internal/store"
)

// 投递流水线参数（ADR-0017）。
const (
	// maxInflightDeliveries 是对单个对端同时在途的投递请求数。
	maxInflightDeliveries = 4
	// maxBatchBytes 是一次投递或批量提交的事件体总字节上限，为对端 8 MiB 的请求体上限留出余量。
	maxBatchBytes = 4 << 20
	// roomConcurrency 是处理一个入站批次时并行的房间数。
	roomConcurrency = 8
	// ephemeralConcurrency 是一个瞬态事件并发扇出的对端数。
	ephemeralConcurrency = 8
)

// forEachLimit 以不超过 limit 的并发对每个元素执行 fn，全部完成后返回。
func forEachLimit[T any](items []T, limit int, fn func(T)) {
	if len(items) == 1 {
		fn(items[0])
		return
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for _, item := range items {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			fn(item)
		})
	}
	wg.Wait()
}

// pipeline 记录对一个对端的在途投递：总数有上限，同一房间同时最多一个请求，从而保证房间内按序。
type pipeline struct {
	slots chan struct{}
	mu    sync.Mutex
	busy  map[string]bool
}

func newPipeline() *pipeline {
	return &pipeline{slots: make(chan struct{}, maxInflightDeliveries), busy: map[string]bool{}}
}

// release 释放房间；必须在投递进度落库之后调用，否则下一次认领会读到旧游标而重复投递。
func (p *pipeline) release(batch []roomBatch) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, rb := range batch {
		delete(p.busy, rb.RoomID)
	}
}

// roomBatch 是一次请求中属于同一房间的连续事件。
type roomBatch struct {
	store.Delivery
	events []protocol.Event
	bodies [][]byte
}

// deliverStep 由持有方向 peer 投递各房间未确认的事件：把多个房间的到期事件合并进一个请求，
// 认领后交给在途请求并立即返回，由调用循环继续认领其余房间。
func (e *Engine) deliverStep(ctx context.Context, peer string, pipe *pipeline) bool {
	if e.isBlocked(ctx, store.BlockKindServer, peer) {
		return false
	}
	progressed := e.userDeliverStep(ctx, peer)
	select {
	case pipe.slots <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	batch, err := e.claimDeliveries(ctx, peer, pipe)
	if err != nil {
		e.log.Error("claim due deliveries", "peer", peer, "error", err)
	}
	if len(batch) == 0 {
		<-pipe.slots
		return progressed
	}
	e.peerWG.Go(func() {
		more := e.deliverBatch(ctx, peer, batch)
		pipe.release(batch)
		<-pipe.slots
		if more {
			e.wakeDeliver(peer)
		}
	})
	return true
}

// claimDeliveries 认领一批到期且不在途的房间，受事件数与字节数上限约束。
func (e *Engine) claimDeliveries(ctx context.Context, peer string, pipe *pipeline) ([]roomBatch, error) {
	pipe.mu.Lock()
	defer pipe.mu.Unlock()
	var (
		batch         []roomBatch
		events, bytes int
	)
	err := e.store.View(ctx, func(tx store.Tx) error {
		due, err := tx.ListDueDeliveries(ctx, peer, e.now())
		if err != nil {
			return err
		}
		for _, d := range due {
			if events >= protocol.MaxDeliverBatch || bytes >= maxBatchBytes {
				return nil
			}
			if pipe.busy[d.RoomID] {
				continue
			}
			stored, err := tx.ListEvents(ctx, d.RoomID, d.DeliveredSeq, d.EndSeq, protocol.MaxDeliverBatch-events)
			if err != nil {
				return err
			}
			rb := roomBatch{Delivery: d}
			for _, s := range stored {
				if events+len(rb.events) > 0 && bytes+len(s.Body) > maxBatchBytes {
					bytes = maxBatchBytes
					break
				}
				ev, err := decodeEvent(s)
				if err != nil {
					e.log.Error("corrupt event in log", "room", d.RoomID, "seq", s.Seq, "error", err)
					break
				}
				bytes += len(s.Body)
				rb.events, rb.bodies = append(rb.events, ev), append(rb.bodies, s.Body)
			}
			if len(rb.events) > 0 {
				events += len(rb.events)
				batch = append(batch, rb)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, rb := range batch {
		pipe.busy[rb.RoomID] = true
	}
	return batch, nil
}

// deliverBatch 发送一批事件并按房间分别推进游标；返回是否有房间取得进展。
func (e *Engine) deliverBatch(ctx context.Context, peer string, batch []roomBatch) bool {
	var events []protocol.Event
	for _, rb := range batch {
		events = append(events, rb.events...)
	}
	started := time.Now()
	resp, err := e.remote.Deliver(ctx, peer, events)
	e.metrics.ObserveDelivery(time.Since(started), err == nil)
	if err != nil {
		pe := s2s.AsError(err)
		if len(batch) > 1 && perRoomFailure(pe) {
			// 请求内容导致的整批失败可能只由其中一个房间引起：逐个房间重发，避免它拖住其他房间。
			progressed := false
			for i := range batch {
				if e.deliverBatch(ctx, peer, batch[i:i+1]) {
					progressed = true
				}
			}
			return progressed
		}
		e.deliveriesFailed(ctx, peer, batch, pe)
		return false
	}
	return e.recordDeliveries(ctx, peer, batch, resp)
}

// perRoomFailure 判断整批失败是否可能由个别房间的内容引起，而非对端不可达、限流或签名问题。
func perRoomFailure(pe *protocol.Error) bool {
	switch pe.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusInternalServerError:
		return true
	}
	return false
}

func (e *Engine) deliveriesFailed(ctx context.Context, peer string, batch []roomBatch, pe *protocol.Error) {
	now := e.now()
	err := e.store.Update(ctx, func(tx store.Tx) error {
		for _, rb := range batch {
			rs, err := tx.GetRoomServer(ctx, rb.RoomID, peer)
			if err != nil {
				return err
			}
			rs.Attempts++
			rs.NextAttemptAt, rs.LastError = now.Add(e.retryDelay(rs.Attempts, pe.RetryAfter)), pe.Error()
			if err := tx.UpsertRoomServer(ctx, rs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		e.log.Error("persist delivery failure", "peer", peer, "error", err)
	}
	e.log.Warn("delivery failed, will retry", "peer", peer, "rooms", len(batch), "room", batch[0].RoomID, "code", pe.Code, "error", pe.Message)
}

// recordDeliveries 按对端逐事件的确认结果推进各房间游标。
func (e *Engine) recordDeliveries(ctx context.Context, peer string, batch []roomBatch, resp protocol.DeliverResponse) bool {
	handled := make(map[string]bool, len(resp.Accepted)+len(resp.Rejected))
	for _, id := range resp.Accepted {
		handled[id] = true
	}
	rejected := make(map[string]protocol.Rejection, len(resp.Rejected))
	for _, r := range resp.Rejected {
		handled[r.ID], rejected[r.ID] = true, r
	}
	now := e.now()
	progressed := false
	err := e.store.Update(ctx, func(tx store.Tx) error {
		progressed = false
		for _, rb := range batch {
			delivered := rb.DeliveredSeq
			for i, ev := range rb.events {
				if !handled[ev.ID] {
					break // 对端未确认的事件及其后续留待下次按序重投。
				}
				if r, ok := rejected[ev.ID]; ok {
					if err := deadLetter(ctx, tx, now, store.DeadLetter{Kind: "deliver", RoomID: rb.RoomID, EventID: ev.ID, Peer: peer, Code: r.Code, Message: r.Message, Body: rb.bodies[i]}); err != nil {
						return err
					}
				}
				delivered = ev.Seq
			}
			rs, err := tx.GetRoomServer(ctx, rb.RoomID, peer)
			if err != nil {
				return err
			}
			if delivered > rb.DeliveredSeq {
				progressed = true
				rs.DeliveredSeq = max(rs.DeliveredSeq, delivered)
				rs.Attempts, rs.NextAttemptAt, rs.LastError = 0, time.Time{}, ""
			} else {
				// 对端返回 2xx 却没有确认该房间的任何事件（例如对端落库失败）：按失败退避，避免空转。
				rs.Attempts++
				rs.NextAttemptAt, rs.LastError = now.Add(e.backoff(rs.Attempts)), "peer acknowledged no events"
			}
			if err := tx.UpsertRoomServer(ctx, rs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		e.log.Error("persist delivery progress", "peer", peer, "error", err)
		return false
	}
	return progressed
}

// Deliver 实现参与方的 deliver 端点：不同房间并行落库，同一房间按请求内顺序处理。
// 非法事件写入 rejected；内部错误的房间既不确认也不拒绝，由持有方按序重投，不影响同批其他房间。
func (e *Engine) Deliver(ctx context.Context, origin string, events []protocol.Event) protocol.DeliverResponse {
	var (
		order  []string
		groups = map[string][]protocol.Event{}
	)
	for _, ev := range events {
		if _, ok := groups[ev.Room]; !ok {
			order = append(order, ev.Room)
		}
		groups[ev.Room] = append(groups[ev.Room], ev)
	}
	resp := protocol.DeliverResponse{Accepted: []string{}, Rejected: []protocol.Rejection{}}
	var (
		mu           sync.Mutex
		needBackfill = map[string]bool{}
	)
	forEachLimit(order, roomConcurrency, func(room string) {
		var (
			part     protocol.DeliverResponse
			backfill string
		)
		if room == "" {
			part = e.receiveUserEvents(ctx, origin, groups[room])
		} else {
			part, backfill = e.receiveRoomEvents(ctx, origin, groups[room])
		}
		mu.Lock()
		defer mu.Unlock()
		resp.Accepted = append(resp.Accepted, part.Accepted...)
		resp.Rejected = append(resp.Rejected, part.Rejected...)
		if backfill != "" {
			needBackfill[backfill] = true
		}
	})
	e.wakeApply()
	for owner := range needBackfill {
		e.wakeBackfill(owner)
	}
	return resp
}

// receiveUserEvents 逐个处理用户级事件；内部错误时停止，剩余事件不确认。
func (e *Engine) receiveUserEvents(ctx context.Context, origin string, events []protocol.Event) (resp protocol.DeliverResponse) {
	for _, ev := range events {
		rejection := protocol.ValidateEnvelope(ev, false)
		if rejection == nil {
			var err error
			if rejection, err = e.handleRemoteUserEvent(ctx, origin, ev); err != nil {
				e.log.Error("handle delivered user event failed", "event", ev.ID, "error", err)
				return resp
			}
		}
		if rejection != nil {
			resp.Rejected = append(resp.Rejected, protocol.Rejection{ID: ev.ID, Code: rejection.Code, Message: rejection.Message})
			continue
		}
		resp.Accepted = append(resp.Accepted, ev.ID)
	}
	return resp
}

// receiveRoomEvents 在一个写事务内按序保存同一房间的事件；事务失败时整个房间不确认。
func (e *Engine) receiveRoomEvents(ctx context.Context, origin string, events []protocol.Event) (resp protocol.DeliverResponse, backfillFrom string) {
	// 入站私聊邀请防绕过校验：对端必须与本站目标用户存在共同联邦房间且接收方允许私聊。
	// 校验会查询站点，必须在写事务之前完成。
	denied := map[string]*protocol.Error{}
	for _, ev := range events {
		if jp, ok := e.localJoinPoint(ev); ok && jp.room.Kind == string(adapterv1.RoomKindDirect) {
			targetLocal, _, _ := fedid.ParseUser(jp.target)
			if perr := e.checkIncomingDMAllowed(ctx, ev.Sender, jp.target, targetLocal); perr != nil {
				denied[ev.ID] = perr
			}
		}
	}
	now := e.now()
	var room store.Room
	err := e.store.Update(ctx, func(tx store.Tx) error {
		resp, backfillFrom, room = protocol.DeliverResponse{}, "", store.Room{}
		for _, ev := range events {
			rejection := denied[ev.ID]
			if rejection == nil {
				var err error
				if rejection, err = e.receiveRoomEvent(ctx, tx, origin, ev, now); err != nil {
					return err
				}
			}
			if rejection != nil && rejection.Retryable {
				break // 归属尚未确认：既不确认也不拒绝，发送方稍后按序重投。
			}
			if rejection != nil {
				resp.Rejected = append(resp.Rejected, protocol.Rejection{ID: ev.ID, Code: rejection.Code, Message: rejection.Message})
				continue
			}
			resp.Accepted = append(resp.Accepted, ev.ID)
		}
		if r, err := tx.GetRoom(ctx, events[0].Room); err == nil {
			if room = r; r.BackfillNeeded {
				backfillFrom = r.OwnerDomain
			}
		}
		return nil
	})
	if err != nil {
		e.log.Error("store delivered events failed", "room", events[0].Room, "error", err)
		return protocol.DeliverResponse{}, ""
	}
	if room.OwnerDomain != "" && room.OwnerDomain != origin {
		e.ownerChanged(room)
	}
	for _, r := range resp.Rejected {
		e.log.Warn("rejected delivered event", "event", r.ID, "origin", origin, "code", r.Code, "reason", r.Message)
	}
	return resp, backfillFrom
}

func (e *Engine) receiveRoomEvent(ctx context.Context, tx store.Tx, origin string, ev protocol.Event, now time.Time) (*protocol.Error, error) {
	perr := protocol.ValidateEnvelope(ev, true)
	if perr == nil {
		return e.storeRemoteEvent(ctx, tx, origin, ev, now)
	}
	// 持有方已定序但内容非法：占位保持序号连续，否则补发会永远卡在这个缺口上。
	if ev.Seq >= 1 {
		if room, err := tx.GetRoom(ctx, ev.Room); err == nil && room.Role == store.RoleMirror && room.OwnerDomain == origin {
			return perr, e.storeTombstone(ctx, tx, ev.Room, ev.Seq, now)
		}
	}
	return perr, nil
}
