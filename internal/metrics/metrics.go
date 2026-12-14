package metrics

import (
	"net/http"
	"sort"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type CacheStatsRow struct {
	Alias   string  `json:"alias"`
	Source  string  `json:"source"`
	Hits    uint64  `json:"hits"`
	Misses  uint64  `json:"misses"`
	Total   uint64  `json:"total"`
	HitRate float64 `json:"hit_rate"`
}

type cacheCounts struct {
	hits   uint64
	misses uint64
}

type Registry struct {
	reg *prometheus.Registry

	RequestsTotal    *prometheus.CounterVec
	RequestLatency   *prometheus.HistogramVec
	CostUSD          *prometheus.CounterVec
	TokensTotal      *prometheus.CounterVec
	RateLimitedTotal      prometheus.Counter
	AdminRateLimitedTotal prometheus.Counter
	TemporalUp       prometheus.Gauge

	// Circuit breaker metrics.
	TemporalCircuitState  prometheus.Gauge   // 0=closed, 1=open, 2=half-open
	TemporalFallbackTotal prometheus.Counter // count of requests that fell back to direct engine

	// Provider health state per provider (2=healthy, 1=degraded, 0=down).
	ProviderHealthState *prometheus.GaugeVec

	// Request errors broken down by HTTP status code.
	RequestErrorsByStatus *prometheus.CounterVec

	// Providers skipped during routing, by skip reason.
	ProviderSkipsTotal *prometheus.CounterVec

	// Store writes dropped due to errors (audit log, request log, reward log).
	StoreDroppedTotal *prometheus.CounterVec

	// Heartbeat counter incremented every heartbeat interval.
	HeartbeatTotal prometheus.Counter

	// Cache hit/miss counters per alias and source for observability on
	// upstream prompt cache efficiency (Anthropic prompt caching, OpenAI
	// context caching, response/proxy header signals). Alias labels are bounded
	// before recording.
	CacheHitTotal  *prometheus.CounterVec
	CacheMissTotal *prometheus.CounterVec

	cacheMu sync.RWMutex
	cache   map[string]cacheCounts
}

func New() *Registry {
	reg := prometheus.NewRegistry()
	m := &Registry{
		reg:   reg,
		cache: make(map[string]cacheCounts),
		RequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokenhub_requests_total",
			Help: "Total requests routed through tokenhub",
		}, []string{"mode", "model", "provider", "status"}),
		RequestLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "tokenhub_request_latency_ms",
			Help: "Request latency in milliseconds",
			Buckets: prometheus.ExponentialBuckets(10, 2, 10),
		}, []string{"mode", "model", "provider"}),
		CostUSD: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokenhub_cost_usd_total",
			Help: "Estimated USD cost",
		}, []string{"model", "provider"}),
		TokensTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokenhub_tokens_total",
			Help: "Total tokens consumed (input + output)",
		}, []string{"model", "provider", "direction"}),
		RateLimitedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokenhub_rate_limited_total",
			Help: "Total requests rejected by rate limiter",
		}),
		AdminRateLimitedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokenhub_admin_rate_limited_total",
			Help: "Total admin requests rejected by the admin rate limiter",
		}),
		TemporalUp: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokenhub_temporal_up",
			Help: "Whether Temporal workflow engine is connected (1=up, 0=down/disabled)",
		}),
		TemporalCircuitState: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tokenhub_temporal_circuit_state",
			Help: "Temporal circuit breaker state (0=closed, 1=open, 2=half-open)",
		}),
		TemporalFallbackTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokenhub_temporal_fallback_total",
			Help: "Total requests that fell back to direct engine due to circuit breaker",
		}),
		ProviderHealthState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "tokenhub_provider_health_state",
			Help: "Current health state per provider (2=healthy, 1=degraded, 0=down)",
		}, []string{"provider"}),
		RequestErrorsByStatus: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokenhub_request_errors_total",
			Help: "Request errors broken down by HTTP status code",
		}, []string{"mode", "model", "provider", "http_status"}),
		ProviderSkipsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokenhub_provider_skips_total",
			Help: "Providers skipped during routing, by reason",
		}, []string{"provider", "reason"}),
		StoreDroppedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokenhub_store_dropped_total",
			Help: "Store writes dropped due to errors (audit/request/reward logs), by operation",
		}, []string{"op"}),
		HeartbeatTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tokenhub_heartbeat_total",
			Help: "Heartbeat counter incremented every heartbeat interval",
		}),
		CacheHitTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokenhub_cache_hit_total",
			Help: "Total upstream cache hits, by alias and source",
		}, []string{"alias", "source"}),
		CacheMissTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tokenhub_cache_miss_total",
			Help: "Total upstream cache misses, by alias and source",
		}, []string{"alias", "source"}),
	}
	reg.MustRegister(
		m.RequestsTotal, m.RequestLatency, m.CostUSD, m.TokensTotal,
		m.RateLimitedTotal, m.AdminRateLimitedTotal, m.TemporalUp, m.TemporalCircuitState, m.TemporalFallbackTotal,
		m.ProviderHealthState, m.RequestErrorsByStatus, m.ProviderSkipsTotal,
		m.StoreDroppedTotal, m.HeartbeatTotal, m.CacheHitTotal, m.CacheMissTotal,
	)
	return m
}

// RecordProviderSkip implements router.SkipRecorder.
func (m *Registry) RecordProviderSkip(providerID string, reason string) {
	m.ProviderSkipsTotal.WithLabelValues(providerID, reason).Inc()
}

// RecordCache records one upstream prompt/context-cache hit or miss.
func (m *Registry) RecordCache(alias string, hit bool, source string) {
	if alias == "" {
		alias = "_none"
	}
	if source == "" {
		source = "unknown"
	}
	if hit {
		m.CacheHitTotal.WithLabelValues(alias, source).Inc()
	} else {
		m.CacheMissTotal.WithLabelValues(alias, source).Inc()
	}

	key := alias + "\x00" + source
	m.cacheMu.Lock()
	c := m.cache[key]
	if hit {
		c.hits++
	} else {
		c.misses++
	}
	m.cache[key] = c
	m.cacheMu.Unlock()
}

// CacheStats returns a stable snapshot of cache hit/miss counters by alias and
// source for JSON APIs and dashboards.
func (m *Registry) CacheStats() []CacheStatsRow {
	m.cacheMu.RLock()
	rows := make([]CacheStatsRow, 0, len(m.cache))
	for key, c := range m.cache {
		alias, source := splitCacheKey(key)
		total := c.hits + c.misses
		rate := 0.0
		if total > 0 {
			rate = float64(c.hits) / float64(total)
		}
		rows = append(rows, CacheStatsRow{Alias: alias, Source: source, Hits: c.hits, Misses: c.misses, Total: total, HitRate: rate})
	}
	m.cacheMu.RUnlock()
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Alias == rows[j].Alias {
			return rows[i].Source < rows[j].Source
		}
		return rows[i].Alias < rows[j].Alias
	})
	return rows
}

func splitCacheKey(key string) (string, string) {
	for i := 0; i < len(key); i++ {
		if key[i] == 0 {
			return key[:i], key[i+1:]
		}
	}
	return key, ""
}

func (m *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}
