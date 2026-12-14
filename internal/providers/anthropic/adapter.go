package anthropic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jordanhubbard/tokenhub/internal/providers"
	"github.com/jordanhubbard/tokenhub/internal/router"
)

// KeyFunc returns the current API key. It is called on every request so that
// a vault or secret-manager can rotate keys without restarting the process.
// Returning an empty string signals that the key is unavailable (e.g. vault locked).
type KeyFunc func() string

// Adapter implements router.Sender for Anthropic.
type Adapter struct {
	id         string
	keyFunc    KeyFunc
	baseURL    string
	apiVersion string
	client     *http.Client
}

// New creates a new Anthropic adapter. A zero timeout defaults to 30s.
// The static apiKey is wrapped in a closure; use WithKeyFunc for dynamic keys.
func New(id, apiKey, baseURL string, opts ...Option) *Adapter {
	a := &Adapter{
		id:         id,
		keyFunc:    func() string { return apiKey },
		baseURL:    baseURL,
		apiVersion: "2023-06-01",
		client:     &http.Client{Timeout: 30 * time.Second},
	}
	for _, o := range opts {
		o(a)
	}
	return a
}

// Option configures an Adapter.
type Option func(*Adapter)

// WithTimeout sets the HTTP client timeout.
func WithTimeout(d time.Duration) Option {
	return func(a *Adapter) {
		a.client.Timeout = d
	}
}

// WithKeyFunc sets a dynamic key resolver, overriding any static key
// passed to New. This allows the vault to provide a live key-fetching
// function that returns an empty string when locked.
func WithKeyFunc(fn KeyFunc) Option {
	return func(a *Adapter) {
		a.keyFunc = fn
	}
}

// WithAPIVersion overrides the default Anthropic API version header.
func WithAPIVersion(v string) Option {
	return func(a *Adapter) {
		a.apiVersion = v
	}
}

func (a *Adapter) ID() string { return a.id }

// HealthEndpoint returns a URL for health probing. A GET to the messages
// endpoint returns 405 (Method Not Allowed) which proves reachability.
func (a *Adapter) HealthEndpoint() string {
	return a.baseURL + "/v1/messages"
}

func (a *Adapter) Send(ctx context.Context, model string, req router.Request) (router.ProviderResponse, error) {
	system, messages := splitMessages(req.Messages)

	payload := map[string]any{
		"model":    model,
		"messages": messages,
	}
	if system != "" {
		payload["system"] = system
	}
	// Merge client parameters
	for k, v := range req.Parameters {
		if k != "model" && k != "messages" && k != "system" {
			payload[k] = v
		}
	}
	// Anthropic requires max_tokens — default if not provided.
	if _, ok := payload["max_tokens"]; !ok {
		payload["max_tokens"] = 4096
	}

	return a.makeRequest(ctx, "/v1/messages", payload)
}

func (a *Adapter) ClassifyError(err error) *router.ClassifiedError {
	var se *providers.StatusError
	if errors.As(err, &se) {
		switch {
		case se.StatusCode == 429 || se.StatusCode == 529:
			ce := &router.ClassifiedError{Err: err, Class: router.ErrRateLimited}
			if se.RetryAfterSecs > 0 {
				ce.RetryAfter = se.RetryAfterSecs
			}
			return ce
		case se.StatusCode >= 500:
			return &router.ClassifiedError{Err: err, Class: router.ErrTransient}
		case strings.Contains(se.Body, "prompt is too long") || strings.Contains(se.Body, "prompt_too_long"):
			return &router.ClassifiedError{Err: err, Class: router.ErrContextOverflow}
		}
		return &router.ClassifiedError{Err: err, Class: router.ErrFatal}
	}
	// Network-level errors (timeout, connection refused, DNS failure) are transient.
	if providers.IsNetworkError(err) {
		return &router.ClassifiedError{Err: err, Class: router.ErrTransient}
	}
	return &router.ClassifiedError{Err: err, Class: router.ErrFatal}
}

// SendStream sends a streaming request and returns the raw SSE response body.
func (a *Adapter) SendStream(ctx context.Context, model string, req router.Request) (io.ReadCloser, error) {
	system, messages := splitMessages(req.Messages)

	payload := map[string]any{
		"model":    model,
		"messages": messages,
		"stream":   true,
	}
	if system != "" {
		payload["system"] = system
	}
	for k, v := range req.Parameters {
		if k != "model" && k != "messages" && k != "system" && k != "stream" {
			payload[k] = v
		}
	}
	if _, ok := payload["max_tokens"]; !ok {
		payload["max_tokens"] = 4096
	}

	return a.makeStreamRequest(ctx, "/v1/messages", payload)
}

// splitMessages separates system messages from the conversation messages.
// Anthropic requires the system prompt as a top-level field rather than as
// a message with role "system". Multiple system messages are joined with newlines.
func splitMessages(msgs []router.Message) (system string, filtered []map[string]string) {
	for _, msg := range msgs {
		if msg.Role == "system" {
			if system != "" {
				system += "\n"
			}
			system += msg.Content
		} else {
			filtered = append(filtered, map[string]string{
				"role":    msg.Role,
				"content": msg.Content,
			})
		}
	}
	return system, filtered
}

func (a *Adapter) authHeaders() map[string]string {
	return map[string]string{
		"x-api-key":         a.keyFunc(),
		"anthropic-version": a.apiVersion,
	}
}

// ForwardRaw sends raw Anthropic-format request bytes directly to /v1/messages,
// bypassing router.Request translation. Used for the passthrough proxy endpoint.
// Returns the response body, HTTP status code, upstream response headers, and any
// error. Headers are returned so that callers can observe upstream cache signals
// (anthropic-cache-control, x-cache, cf-cache-status) at the tokenhub layer.
func (a *Adapter) ForwardRaw(ctx context.Context, body []byte) ([]byte, int, http.Header, error) {
	url := a.baseURL + "/v1/messages"
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, http.StatusInternalServerError, nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range a.authHeaders() {
		req.Header.Set(k, v)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, nil, fmt.Errorf("upstream: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, http.StatusInternalServerError, resp.Header, fmt.Errorf("read response: %w", err)
	}
	return data, resp.StatusCode, resp.Header, nil
}

// ForwardRawStream forwards raw Anthropic-format request bytes to /v1/messages
// and returns the upstream response body for SSE streaming. The caller is
// responsible for closing the returned ReadCloser.
func (a *Adapter) ForwardRawStream(ctx context.Context, body []byte) (io.ReadCloser, error) {
	url := a.baseURL + "/v1/messages"
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range a.authHeaders() {
		req.Header.Set(k, v)
	}
	// Use a client without a read timeout — the stream may take minutes.
	streamClient := &http.Client{}
	resp, err := streamClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("upstream: %w", err)
	}
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return nil, fmt.Errorf("upstream %d: %s", resp.StatusCode, data)
	}
	return resp.Body, nil
}

func (a *Adapter) makeStreamRequest(ctx context.Context, endpoint string, payload any) (io.ReadCloser, error) {
	streamClient := *a.client
	streamClient.Timeout = 0
	return providers.DoStreamRequest(ctx, &streamClient, a.baseURL+endpoint, payload, a.authHeaders())
}

func (a *Adapter) makeRequest(ctx context.Context, endpoint string, payload any) ([]byte, error) {
	return providers.DoRequest(ctx, a.client, a.baseURL+endpoint, payload, a.authHeaders())
}
