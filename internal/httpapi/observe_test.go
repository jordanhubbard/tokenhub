package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jordanhubbard/tokenhub/internal/apikey"
	"github.com/jordanhubbard/tokenhub/internal/events"
	"github.com/jordanhubbard/tokenhub/internal/idempotency"
	"github.com/jordanhubbard/tokenhub/internal/metrics"
	"github.com/jordanhubbard/tokenhub/internal/router"
	"github.com/jordanhubbard/tokenhub/internal/stats"
	"github.com/jordanhubbard/tokenhub/internal/store"
	"github.com/jordanhubbard/tokenhub/internal/tsdb"
	"github.com/jordanhubbard/tokenhub/internal/vault"
)

// Keep observe tests aligned with handlers_test.go's import surface while this
// file only needs a subset directly.
var (
	_ = bytes.NewReader
	_ = context.Background
	_ = errors.New
	_ = fmt.Sprintf
	_ = time.Now
	_ = chi.NewRouter
	_ = apikey.NewManager
	_ = events.NewBus
	_ = idempotency.New
	_ = router.NewEngine
	_ = stats.NewCollector
	_ = store.NewSQLite
	_ = tsdb.New
	_ = vault.New
)

func TestExtractUsageCacheSignals(t *testing.T) {
	tests := []struct {
		name string
		raw  json.RawMessage
		want tokenUsage
	}{
		{
			name: "OpenAI prompt_tokens_details cached tokens hit",
			raw: json.RawMessage(`{
				"usage": {
					"prompt_tokens": 100,
					"completion_tokens": 20,
					"prompt_tokens_details": {"cached_tokens": 64}
				}
			}`),
			want: tokenUsage{InputTokens: 100, OutputTokens: 20, CacheHit: true, CacheSource: "openai"},
		},
		{
			name: "OpenAI prompt_tokens_details zero cached tokens miss",
			raw: json.RawMessage(`{
				"usage": {
					"prompt_tokens": 100,
					"completion_tokens": 20,
					"prompt_tokens_details": {"cached_tokens": 0}
				}
			}`),
			want: tokenUsage{InputTokens: 100, OutputTokens: 20, CacheMiss: true, CacheSource: "openai"},
		},
		{
			name: "OpenAI no prompt_tokens_details block has no cache signal",
			raw: json.RawMessage(`{
				"usage": {
					"prompt_tokens": 100,
					"completion_tokens": 20
				}
			}`),
			want: tokenUsage{InputTokens: 100, OutputTokens: 20},
		},
		{
			name: "Anthropic cache_read_input_tokens hit",
			raw: json.RawMessage(`{
				"usage": {
					"input_tokens": 120,
					"output_tokens": 24,
					"cache_read_input_tokens": 80
				}
			}`),
			want: tokenUsage{InputTokens: 120, OutputTokens: 24, CacheHit: true, CacheSource: "anthropic"},
		},
		{
			name: "Anthropic cache_creation_input_tokens miss",
			raw: json.RawMessage(`{
				"usage": {
					"input_tokens": 120,
					"output_tokens": 24,
					"cache_creation_input_tokens": 80
				}
			}`),
			want: tokenUsage{InputTokens: 120, OutputTokens: 24, CacheMiss: true, CacheSource: "anthropic"},
		},
		{
			name: "Anthropic no cache fields has no cache signal",
			raw: json.RawMessage(`{
				"usage": {
					"input_tokens": 120,
					"output_tokens": 24
				}
			}`),
			want: tokenUsage{InputTokens: 120, OutputTokens: 24},
		},
		{
			name: "Empty response returns zero values",
			raw:  json.RawMessage{},
			want: tokenUsage{},
		},
		{
			name: "Unknown response returns zero values",
			raw:  json.RawMessage(`{"not_usage":{"tokens":1}}`),
			want: tokenUsage{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractUsage(tc.raw)
			assertTokenUsage(t, got, tc.want)
		})
	}
}

func TestExtractCacheFromHeaders(t *testing.T) {
	tests := []struct {
		name   string
		header string
		value  string
		want   tokenUsage
	}{
		{
			name:   `anthropic-cache-control "hit" returns hit`,
			header: "anthropic-cache-control",
			value:  "hit",
			want:   tokenUsage{CacheHit: true, CacheSource: "upstream_header"},
		},
		{
			name:   `anthropic-cache-control "miss" returns miss`,
			header: "anthropic-cache-control",
			value:  "miss",
			want:   tokenUsage{CacheMiss: true, CacheSource: "upstream_header"},
		},
		{
			name:   `anthropic-cache-control "partial" returns hit`,
			header: "anthropic-cache-control",
			value:  "partial",
			want:   tokenUsage{CacheHit: true, CacheSource: "upstream_header"},
		},
		{
			name:   `x-nvidia-cached "1" returns hit`,
			header: "x-nvidia-cached",
			value:  "1",
			want:   tokenUsage{CacheHit: true, CacheSource: "upstream_header"},
		},
		{
			name:   `x-nvidia-cached "0" returns miss`,
			header: "x-nvidia-cached",
			value:  "0",
			want:   tokenUsage{CacheMiss: true, CacheSource: "upstream_header"},
		},
		{
			name:   `x-cache "Hit from cloudfront" returns hit`,
			header: "x-cache",
			value:  "Hit from cloudfront",
			want:   tokenUsage{CacheHit: true, CacheSource: "upstream_header"},
		},
		{
			name:   `x-cache "Miss from cloudfront" returns miss`,
			header: "x-cache",
			value:  "Miss from cloudfront",
			want:   tokenUsage{CacheMiss: true, CacheSource: "upstream_header"},
		},
		{
			name:   `cf-cache-status "HIT" returns hit`,
			header: "cf-cache-status",
			value:  "HIT",
			want:   tokenUsage{CacheHit: true, CacheSource: "upstream_header"},
		},
		{
			name:   `cf-cache-status "MISS" returns miss`,
			header: "cf-cache-status",
			value:  "MISS",
			want:   tokenUsage{CacheMiss: true, CacheSource: "upstream_header"},
		},
		{
			name:   `cf-cache-status "EXPIRED" returns hit`,
			header: "cf-cache-status",
			value:  "EXPIRED",
			want:   tokenUsage{CacheHit: true, CacheSource: "upstream_header"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hdr := http.Header{}
			hdr.Set(tc.header, tc.value)
			got := extractCacheFromHeaders(hdr)
			assertTokenUsage(t, got, tc.want)
		})
	}

	t.Run("No cache headers returns empty tokenUsage", func(t *testing.T) {
		got := extractCacheFromHeaders(http.Header{"content-type": []string{"application/json"}})
		assertTokenUsage(t, got, tokenUsage{})
	})
}

func TestMergeUsage(t *testing.T) {
	tests := []struct {
		name string
		body tokenUsage
		hdr  tokenUsage
		want tokenUsage
	}{
		{
			name: "body cache signal takes precedence",
			body: tokenUsage{InputTokens: 100, OutputTokens: 20, CacheHit: true, CacheSource: "openai"},
			hdr:  tokenUsage{CacheMiss: true, CacheSource: "upstream_header"},
			want: tokenUsage{InputTokens: 100, OutputTokens: 20, CacheHit: true, CacheSource: "openai"},
		},
		{
			name: "headers used when body has no cache signal",
			body: tokenUsage{InputTokens: 100, OutputTokens: 20},
			hdr:  tokenUsage{CacheHit: true, CacheSource: "upstream_header"},
			want: tokenUsage{CacheHit: true, CacheSource: "upstream_header"},
		},
		{
			name: "empty returned when neither body nor headers have signal",
			body: tokenUsage{},
			hdr:  tokenUsage{},
			want: tokenUsage{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeUsage(tc.body, tc.hdr)
			assertTokenUsage(t, got, tc.want)
		})
	}
}

func TestCacheStatsJSONHandler(t *testing.T) {
	r := chi.NewRouter()
	r.Get("/admin/v1/cache-stats", CacheStatsJSONHandler(Dependencies{Metrics: metrics.New()}))

	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/admin/v1/cache-stats", bytes.NewReader(nil))
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}

	var body struct {
		Aliases []metrics.CacheStatsRow `json:"aliases"`
		Total   int                     `json:"total"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("response was not valid JSON: %v", err)
	}
	if body.Aliases == nil {
		t.Fatal("aliases array is nil; want empty array")
	}
	if len(body.Aliases) != 0 {
		t.Fatalf("len(aliases) = %d, want 0", len(body.Aliases))
	}
	if body.Total != 0 {
		t.Fatalf("total = %d, want 0", body.Total)
	}
}

func assertTokenUsage(t *testing.T, got, want tokenUsage) {
	t.Helper()
	if got != want {
		t.Fatalf("tokenUsage = %+v, want %+v", got, want)
	}
}
