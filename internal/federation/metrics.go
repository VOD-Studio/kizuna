package federation

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// deliveryBuckets 是投递延迟直方图的桶边界（单位：秒）。
var deliveryBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Metrics 收集联邦引擎的运行指标，并按 Prometheus 文本暴露格式输出。
type Metrics struct {
	deliverSuccess atomic.Uint64
	deliverError   atomic.Uint64
	submitSuccess  atomic.Uint64
	submitError    atomic.Uint64
	blockedUser    atomic.Uint64
	blockedServer  atomic.Uint64
	mediaHit       atomic.Uint64
	mediaMiss      atomic.Uint64
	mediaRejected  atomic.Uint64
	mediaError     atomic.Uint64
	rateLimited    map[string]*atomic.Uint64

	histMu      sync.Mutex
	bucketCount []uint64
	histSum     float64
	histCount   uint64
}

// rateLimitMetricGroups 定义 Prometheus 暴露的限流分组顺序。
var rateLimitMetricGroups = []string{"submit", "deliver", "backfill", "ephemeral", "media", "profile", "user_submit"}

// NewMetrics 创建指标收集器。
func NewMetrics() *Metrics {
	rl := make(map[string]*atomic.Uint64, len(rateLimitMetricGroups))
	for _, g := range rateLimitMetricGroups {
		rl[g] = &atomic.Uint64{}
	}
	return &Metrics{
		bucketCount: make([]uint64, len(deliveryBuckets)),
		rateLimited: rl,
	}
}

// ObserveRateLimited 记录一次按分组触发的限流拒绝（ADR-0011）。
func (m *Metrics) ObserveRateLimited(group string) {
	if m == nil {
		return
	}
	if c, ok := m.rateLimited[group]; ok {
		c.Add(1)
	}
}

// ObserveDelivery 记录一次 S2S 投递耗时与结果。
func (m *Metrics) ObserveDelivery(d time.Duration, ok bool) {
	if m == nil {
		return
	}
	if ok {
		m.deliverSuccess.Add(1)
	} else {
		m.deliverError.Add(1)
	}
	sec := d.Seconds()
	m.histMu.Lock()
	defer m.histMu.Unlock()
	for i, bound := range deliveryBuckets {
		if sec <= bound {
			m.bucketCount[i]++
		}
	}
	m.histSum += sec
	m.histCount++
}

// ObserveSubmit 记录一次 S2S 提交结果。
func (m *Metrics) ObserveSubmit(ok bool) {
	if m == nil {
		return
	}
	if ok {
		m.submitSuccess.Add(1)
	} else {
		m.submitError.Add(1)
	}
}

// ObserveBlocked 记录一次因屏蔽而丢弃的事件。
func (m *Metrics) ObserveBlocked(kind string) {
	if m == nil {
		return
	}
	if kind == "server" {
		m.blockedServer.Add(1)
	} else {
		m.blockedUser.Add(1)
	}
}

// ObserveMedia 记录一次媒体代理请求结果（hit/miss/rejected/error）。
func (m *Metrics) ObserveMedia(result string) {
	if m == nil {
		return
	}
	switch result {
	case "hit":
		m.mediaHit.Add(1)
	case "miss":
		m.mediaMiss.Add(1)
	case "rejected":
		m.mediaRejected.Add(1)
	default:
		m.mediaError.Add(1)
	}
}

// WritePrometheus 以 Prometheus 0.0.4 文本格式输出全部指标。
func (m *Metrics) WritePrometheus(w io.Writer, stats Stats) {
	fmt.Fprintln(w, "# HELP kizuna_submit_queue_depth Mirror pending submit queue depth.")
	fmt.Fprintln(w, "# TYPE kizuna_submit_queue_depth gauge")
	fmt.Fprintf(w, "kizuna_submit_queue_depth %d\n", stats.PendingSubmits)

	fmt.Fprintln(w, "# HELP kizuna_undelivered_events Total undelivered room events across peers.")
	fmt.Fprintln(w, "# TYPE kizuna_undelivered_events gauge")
	fmt.Fprintf(w, "kizuna_undelivered_events %d\n", stats.UndeliveredEvents)

	fmt.Fprintln(w, "# HELP kizuna_unapplied_events Total stored room events not yet applied to local site.")
	fmt.Fprintln(w, "# TYPE kizuna_unapplied_events gauge")
	fmt.Fprintf(w, "kizuna_unapplied_events %d\n", stats.UnappliedEvents)

	fmt.Fprintln(w, "# HELP kizuna_dead_letters_total Current number of dead letters.")
	fmt.Fprintln(w, "# TYPE kizuna_dead_letters_total gauge")
	fmt.Fprintf(w, "kizuna_dead_letters_total %d\n", stats.DeadLetters)

	fmt.Fprintln(w, "# HELP kizuna_rooms_total Number of federated rooms by role.")
	fmt.Fprintln(w, "# TYPE kizuna_rooms_total gauge")
	fmt.Fprintf(w, "kizuna_rooms_total{role=\"owner\"} %d\n", stats.OwnedRooms)
	fmt.Fprintf(w, "kizuna_rooms_total{role=\"mirror\"} %d\n", stats.MirrorRooms)

	fmt.Fprintln(w, "# HELP kizuna_deliveries_total Total S2S delivery attempts by result.")
	fmt.Fprintln(w, "# TYPE kizuna_deliveries_total counter")
	fmt.Fprintf(w, "kizuna_deliveries_total{result=\"success\"} %d\n", m.deliverSuccess.Load())
	fmt.Fprintf(w, "kizuna_deliveries_total{result=\"error\"} %d\n", m.deliverError.Load())

	fmt.Fprintln(w, "# HELP kizuna_submits_total Total S2S submit attempts by result.")
	fmt.Fprintln(w, "# TYPE kizuna_submits_total counter")
	fmt.Fprintf(w, "kizuna_submits_total{result=\"success\"} %d\n", m.submitSuccess.Load())
	fmt.Fprintf(w, "kizuna_submits_total{result=\"error\"} %d\n", m.submitError.Load())

	fmt.Fprintln(w, "# HELP kizuna_blocked_events_total Total events dropped due to user or server blocks.")
	fmt.Fprintln(w, "# TYPE kizuna_blocked_events_total counter")
	fmt.Fprintf(w, "kizuna_blocked_events_total{kind=\"user\"} %d\n", m.blockedUser.Load())
	fmt.Fprintf(w, "kizuna_blocked_events_total{kind=\"server\"} %d\n", m.blockedServer.Load())

	fmt.Fprintln(w, "# HELP kizuna_media_proxy_requests_total Total media proxy requests by result.")
	fmt.Fprintln(w, "# TYPE kizuna_media_proxy_requests_total counter")
	fmt.Fprintf(w, "kizuna_media_proxy_requests_total{result=\"hit\"} %d\n", m.mediaHit.Load())
	fmt.Fprintf(w, "kizuna_media_proxy_requests_total{result=\"miss\"} %d\n", m.mediaMiss.Load())
	fmt.Fprintf(w, "kizuna_media_proxy_requests_total{result=\"rejected\"} %d\n", m.mediaRejected.Load())
	fmt.Fprintf(w, "kizuna_media_proxy_requests_total{result=\"error\"} %d\n", m.mediaError.Load())

	fmt.Fprintln(w, "# HELP kizuna_rate_limited_total Total inbound S2S requests or user submissions rejected by rate limiting.")
	fmt.Fprintln(w, "# TYPE kizuna_rate_limited_total counter")
	for _, g := range rateLimitMetricGroups {
		var v uint64
		if c, ok := m.rateLimited[g]; ok {
			v = c.Load()
		}
		fmt.Fprintf(w, "kizuna_rate_limited_total{group=\"%s\"} %d\n", g, v)
	}

	m.histMu.Lock()
	buckets := make([]uint64, len(m.bucketCount))
	copy(buckets, m.bucketCount)
	sum := m.histSum
	count := m.histCount
	m.histMu.Unlock()

	fmt.Fprintln(w, "# HELP kizuna_delivery_duration_seconds Latency histogram of S2S delivery requests.")
	fmt.Fprintln(w, "# TYPE kizuna_delivery_duration_seconds histogram")
	for i, bound := range deliveryBuckets {
		fmt.Fprintf(w, "kizuna_delivery_duration_seconds_bucket{le=\"%g\"} %d\n", bound, buckets[i])
	}
	fmt.Fprintf(w, "kizuna_delivery_duration_seconds_bucket{le=\"+Inf\"} %d\n", count)
	fmt.Fprintf(w, "kizuna_delivery_duration_seconds_sum %g\n", sum)
	fmt.Fprintf(w, "kizuna_delivery_duration_seconds_count %d\n", count)
}
