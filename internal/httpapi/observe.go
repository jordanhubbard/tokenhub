package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jordanhubbard/tokenhub/internal/events"
	"github.com/jordanhubbard/tokenhub/internal/metrics"
	"github.com/jordanhubbard/tokenhub/internal/router"
	"github.com/jordanhubbard/tokenhub/internal/stats"
	"github.com/jordanhubbard/tokenhub/internal/store"
	"github.com/jordanhubbard/tokenhub/internal/tsdb"
)

// tokenUsage holds actual token counts and cache signals extracted from a
// provider response body and/or response headers.
type tokenUsage struct {
	InputTokens  int
	OutputTokens int
	CacheHit     bool
	CacheMiss    bool
	CacheSource  string
}

// extractUsage parses token usage from a raw provider response. It supports
// both OpenAI format (usage.prompt_tokens/completion_tokens with optional
// prompt_tokens_details.cached_tokens) and Anthropic format
// (usage.input_tokens/output_tokens with cache_read_input_tokens /
// cache_creation_input_tokens).
func extractUsage(raw json.RawMessage) tokenUsage {
	if len(raw) == 0 {
		return tokenUsage{}
	}
	var envelope struct {
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Usage) == 0 {
		return tokenUsage{}
	}
	// Try OpenAI format first.
	var oai struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details,omitempty"`
	}
	if json.Unmarshal(envelope.Usage, &oai) == nil && (oai.PromptTokens > 0 || oai.CompletionTokens > 0) {
		u := tokenUsage{
			InputTokens:  oai.PromptTokens,
			OutputTokens: oai.CompletionTokens,
		}
		// OpenAI emits prompt_tokens_details for cache-eligible models.
		// Presence of the block is the cache signal: cached_tokens > 0
		// means hit, cached_tokens == 0 means cache-eligible miss.
		if oai.PromptTokensDetails != nil {
			u.CacheSource = "openai"
			if oai.PromptTokensDetails.CachedTokens > 0 {
				u.CacheHit = true
			} else {
				u.CacheMiss = true
			}
		}
		return u
	}
	// Try Anthropic format.
	var ant struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	}
	if json.Unmarshal(envelope.Usage, &ant) == nil && (ant.InputTokens > 0 || ant.OutputTokens > 0) {
		u := tokenUsage{
			InputTokens:  ant.InputTokens,
			OutputTokens: ant.OutputTokens,
		}
		switch {
		case ant.CacheReadInputTokens > 0:
			u.CacheHit = true
			u.CacheSource = "anthropic"
		case ant.CacheCreationInputTokens > 0:
			u.CacheMiss = true
			u.CacheSource = "anthropic"
		}
		return u
	}
	return tokenUsage{}
}

// extractCacheFromHeaders inspects provider response headers for cache hints
// not available in the JSON body. Known signals:
//   - anthropic-cache-control: "hit"/"miss"/"partial" (Anthropic proxy/CDN)
//   - x-cache: "Hit from cloudfront"/"Miss from cloudfront" (CloudFront/CDN)
//   - cf-cache-status: "HIT"/"MISS" (Cloudflare)
//   - x-nvidia-cached: "1"/"0" (NVIDIA NIM internal cache)
//
// Returns empty tokenUsage when no header signal is found, so callers can
// fall back to body-derived signals.
func extractCacheFromHeaders(hdr http.Header) tokenUsage {
	if len(hdr) == 0 {
		return tokenUsage{}
	}
	// Anthropic cache-control: explicit hit/miss/partial signal from proxy.
	if v := hdr.Get("anthropic-cache-control"); v != "" {
		switch strings.ToLower(v) {
		case "hit", "partial":
			return tokenUsage{CacheHit: true, CacheSource: "upstream_header"}
		case "miss":
			return tokenUsage{CacheMiss: true, CacheSource: "upstream_header"}
		}
	}
	// NVIDIA NIM internal cache signal.
	if v := hdr.Get("x-nvidia-cached"); v != "" {
		if v == "1" {
			return tokenUsage{CacheHit: true, CacheSource: "upstream_header"}
		}
		return tokenUsage{CacheMiss: true, CacheSource: "upstream_header"}
	}
	// CloudFront via x-cache.
	if v := hdr.Get("x-cache"); v != "" {
		lower := strings.ToLower(v)
		if strings.HasPrefix(lower, "hit") {
			return tokenUsage{CacheHit: true, CacheSource: "upstream_header"}
		}
		if strings.HasPrefix(lower, "miss") {
			return tokenUsage{CacheMiss: true, CacheSource: "upstream_header"}
		}
	}
	// Cloudflare cf-cache-status.
	if v := hdr.Get("cf-cache-status"); v != "" {
		switch strings.ToUpper(v) {
		case "HIT", "EXPIRED", "STALE", "REVALIDATED", "UPDATING":
			return tokenUsage{CacheHit: true, CacheSource: "upstream_header"}
		case "MISS", "DYNAMIC":
			return tokenUsage{CacheMiss: true, CacheSource: "upstream_header"}
		}
	}
	// openai-processing-ms below 1000 ms is not a cache signal; >= 10000
	// without cached_tokens suggests a cold start but is not actionable.
	// We leave OpenAI body-based detection as the primary signal.
	return tokenUsage{}
}

// mergeUsage merges body-based and header-based cache signals. Body takes
// precedence over headers (it's the authoritative provider source). Headers
// fill in when the body had no cache signal.
func mergeUsage(body tokenUsage, hdr tokenUsage) tokenUsage {
	if body.CacheHit || body.CacheMiss {
		return body
	}
	if hdr.CacheHit || hdr.CacheMiss {
		return hdr
	}
	return body
}

// computeActualCost calculates cost from actual token counts and per-1k rates.
// Falls back to the pre-flight estimated cost when actual tokens are zero
// (e.g. streaming responses that don't include a usage block).
func computeActualCost(usage tokenUsage, estimatedCost float64, eng *router.Engine, modelID string) float64 {
	if usage.InputTokens == 0 && usage.OutputTokens == 0 {
		return estimatedCost
	}
	if m, ok := eng.GetModel(modelID); ok {
		return (float64(usage.InputTokens)/1000)*m.InputPer1K +
			(float64(usage.OutputTokens)/1000)*m.OutputPer1K
	}
	return estimatedCost
}

// jsonError writes a JSON-encoded error response with the given status code.
// Response body format: {"error": "<msg>"}
func jsonError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// observeParams captures all the fields required to log a request result
// across the Store, Metrics, EventBus, Stats, and TSDB subsystems.
type observeParams struct {
	// Context for store operations.
	Ctx context.Context

	// Routing decision fields.
	ModelID    string
	ProviderID string
	Mode       string
	CostUSD    float64
	LatencyMs  int64
	Success    bool
	ErrorClass string
	ErrorMsg   string
	Reason     string

	// Request identification.
	RequestID  string
	APIKeyID   string
	APIKeyName string

	// Reward logging enrichment.
	EstimatedTokens int
	LatencyBudgetMs int

	// Actual token usage extracted from the provider response.
	InputTokens  int
	OutputTokens int

	// HTTPStatus is the HTTP response status code sent to the client.
	// Used to populate tokenhub_request_errors_total. 0 means not set.
	HTTPStatus int

	// AliasFrom is the original alias name when a blind A/B rewrite happened.
	// Empty when no alias was applied. Recorded on the request log row so
	// analysts can group variants under the same experiment.
	AliasFrom string

	// CacheHit / CacheMiss flag whether the upstream provider response
	// indicated a prompt-cache hit or miss. CacheSource names the format that
	// surfaced the signal ("anthropic", "openai", "upstream_header"). At most
	// one of CacheHit / CacheMiss is set per request. Counters are emitted in
	// recordObservability.
	CacheHit    bool
	CacheMiss   bool
	CacheSource string
}

// recordObservability writes a completed request result to all configured
// observability sinks (Store, Metrics, EventBus, Stats, TSDB). It
// consolidates the duplicated recording blocks from the chat and plan
// handlers into a single call site.
//
// The caller is responsible for determining success/failure and populating
// the observeParams accordingly. All nil-safe: each subsystem is skipped
// when the corresponding dependency is nil.
func recordObservability(d Dependencies, p observeParams) {
	// --- Prometheus metrics ---
	if d.Metrics != nil {
		status := "ok"
		if !p.Success {
			status = "error"
		}
		d.Metrics.RequestsTotal.WithLabelValues(p.Mode, p.ModelID, p.ProviderID, status).Inc()
		if !p.Success && p.HTTPStatus > 0 {
			d.Metrics.RequestErrorsByStatus.WithLabelValues(
				p.Mode, p.ModelID, p.ProviderID, fmt.Sprintf("%d", p.HTTPStatus),
			).Inc()
		}
		if p.Success {
			d.Metrics.RequestLatency.WithLabelValues(p.Mode, p.ModelID, p.ProviderID).Observe(float64(p.LatencyMs))
			d.Metrics.CostUSD.WithLabelValues(p.ModelID, p.ProviderID).Add(p.CostUSD)
			if p.InputTokens > 0 {
				d.Metrics.TokensTotal.WithLabelValues(p.ModelID, p.ProviderID, "input").Add(float64(p.InputTokens))
			}
			if p.OutputTokens > 0 {
				d.Metrics.TokensTotal.WithLabelValues(p.ModelID, p.ProviderID, "output").Add(float64(p.OutputTokens))
			}
		}
		// Per-alias cache hit/miss counters. The alias label is normalized
		// through the engine to keep cardinality bounded.
		if (p.CacheHit || p.CacheMiss) && p.CacheSource != "" {
			aliasLabel := "_none"
			if d.Engine != nil {
				aliasLabel = d.Engine.NormalizeAliasLabel(p.AliasFrom)
			} else if p.AliasFrom != "" {
				aliasLabel = "_other"
			}
			d.Metrics.RecordCache(aliasLabel, p.CacheHit, p.CacheSource)
		}
	}

	// --- Store: request log + reward log ---
	// Writes are dispatched to a dedicated worker goroutine (via StoreWriteQueue)
	// so that SQLite contention does not add to client-visible latency.
	// When StoreWriteQueue is nil (e.g. tests) the writes are synchronous.
	if d.Store != nil {
		statusCode := http.StatusOK
		if !p.Success {
			statusCode = http.StatusBadGateway
		}
		rl := store.RequestLog{
			Timestamp:        time.Now().UTC(),
			ModelID:          p.ModelID,
			ProviderID:       p.ProviderID,
			Mode:             p.Mode,
			EstimatedCostUSD: p.CostUSD,
			LatencyMs:        p.LatencyMs,
			StatusCode:       statusCode,
			ErrorClass:       p.ErrorClass,
			RequestID:        p.RequestID,
			APIKeyID:         p.APIKeyID,
			InputTokens:      p.InputTokens,
			OutputTokens:     p.OutputTokens,
			TotalTokens:      p.InputTokens + p.OutputTokens,
			AliasFrom:        p.AliasFrom,
		}
		re := store.RewardEntry{
			Timestamp:       time.Now().UTC(),
			RequestID:       p.RequestID,
			ModelID:         p.ModelID,
			ProviderID:      p.ProviderID,
			Mode:            p.Mode,
			EstimatedTokens: p.EstimatedTokens,
			TokenBucket:     router.TokenBucketLabel(p.EstimatedTokens),
			LatencyBudgetMs: p.LatencyBudgetMs,
			LatencyMs:       float64(p.LatencyMs),
			CostUSD:         p.CostUSD,
			Success:         p.Success,
			ErrorClass:      p.ErrorClass,
			Reward:          router.ComputeReward(float64(p.LatencyMs), p.CostUSD, p.Success, p.LatencyBudgetMs),
		}
		if d.StoreWriteQueue != nil {
			select {
			case d.StoreWriteQueue <- func() {
				d.warnOnErr("log_request", d.Store.LogRequest(context.Background(), rl))
				d.warnOnErr("log_reward", d.Store.LogReward(context.Background(), re))
			}:
			default:
				// Queue full: drop the write and record the miss.
				d.warnOnErr("log_request", errors.New("store write queue full"))
			}
		} else {
			d.warnOnErr("log_request", d.Store.LogRequest(p.Ctx, rl))
			d.warnOnErr("log_reward", d.Store.LogReward(p.Ctx, re))
		}
	}

	// --- EventBus ---
	if d.EventBus != nil {
		if p.Success {
			d.EventBus.Publish(events.Event{
				Type:         events.EventRouteSuccess,
				ModelID:      p.ModelID,
				ProviderID:   p.ProviderID,
				AliasFrom:    p.AliasFrom,
				LatencyMs:    float64(p.LatencyMs),
				CostUSD:      p.CostUSD,
				InputTokens:  p.InputTokens,
				OutputTokens: p.OutputTokens,
				TotalTokens:  p.InputTokens + p.OutputTokens,
				Reason:       p.Reason,
				Mode:         p.Mode,
				APIKeyName:   p.APIKeyName,
				RequestID:    p.RequestID,
			})
		} else {
			d.EventBus.Publish(events.Event{
				Type:       events.EventRouteError,
				ModelID:    p.ModelID,
				ProviderID: p.ProviderID,
				AliasFrom:  p.AliasFrom,
				LatencyMs:  float64(p.LatencyMs),
				ErrorClass: p.ErrorClass,
				ErrorMsg:   p.ErrorMsg,
				Mode:       p.Mode,
				APIKeyName: p.APIKeyName,
				RequestID:  p.RequestID,
			})
		}
	}

	// --- Stats ---
	if d.Stats != nil {
		d.Stats.Record(stats.Snapshot{
			ModelID:      p.ModelID,
			ProviderID:   p.ProviderID,
			APIKeyID:     p.APIKeyID,
			APIKeyName:   p.APIKeyName,
			Mode:         p.Mode,
			LatencyMs:    float64(p.LatencyMs),
			CostUSD:      p.CostUSD,
			Success:      p.Success,
			InputTokens:  p.InputTokens,
			OutputTokens: p.OutputTokens,
		})
	}

	// --- TSDB ---
	if d.TSDB != nil {
		now := time.Now().UTC()
		d.TSDB.Write(tsdb.Point{Timestamp: now, Metric: "latency", ModelID: p.ModelID, ProviderID: p.ProviderID, Value: float64(p.LatencyMs)})
		if p.Success {
			d.TSDB.Write(tsdb.Point{Timestamp: now, Metric: "cost", ModelID: p.ModelID, ProviderID: p.ProviderID, Value: p.CostUSD})
			if total := p.InputTokens + p.OutputTokens; total > 0 {
				d.TSDB.Write(tsdb.Point{Timestamp: now, Metric: "tokens", ModelID: p.ModelID, ProviderID: p.ProviderID, Value: float64(total)})
			}
		} else {
			d.TSDB.Write(tsdb.Point{Timestamp: now, Metric: "errors", ModelID: p.ModelID, ProviderID: p.ProviderID, Value: 1})
		}
	}

	// --- Budget cache invalidation ---
	// After logging costs, invalidate the budget cache for this API key so
	// the next budget check reflects the updated spend immediately instead
	// of relying on the 30-second TTL.
	if d.BudgetChecker != nil && p.APIKeyID != "" {
		d.BudgetChecker.InvalidateCache(p.APIKeyID)
	}
}

// CacheStatsJSONHandler returns per-alias cache hit/miss/rate as JSON.
// Response format:
//
//	{"aliases": [{"alias":"...","source":"...","hits":N,"misses":N,"total":N,"hit_rate":F}, ...]}
func CacheStatsJSONHandler(d Dependencies) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Metrics == nil {
			jsonError(w, "metrics not available", http.StatusServiceUnavailable)
			return
		}
		rows := d.Metrics.CacheStats()
		if rows == nil {
			rows = []metrics.CacheStatsRow{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"aliases": rows,
			"total":   len(rows),
		})
	}
}

