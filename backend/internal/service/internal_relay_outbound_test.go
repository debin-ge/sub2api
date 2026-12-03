package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/internalrelay"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const internalRelayTestSecret = "test-jwt-secret-32-bytes-long-value"

func internalRelayTestConfig() *config.Config {
	cfg := &config.Config{}
	cfg.JWT.Secret = internalRelayTestSecret
	return cfg
}

func internalRelayTestAccount(id int64, platform string, credentials map[string]any) Account {
	return Account{
		ID:          id,
		Platform:    platform,
		Type:        AccountTypeAPIKey,
		Credentials: credentials,
		Extra:       map[string]any{InternalRelayExtraKey: true},
	}
}

type internalRelayStaticLoader struct {
	accounts []Account
	err      error
	calls    int
}

func (l *internalRelayStaticLoader) load(context.Context) ([]Account, error) {
	l.calls++
	if l.err != nil {
		return nil, l.err
	}
	return l.accounts, nil
}

func newInternalRelayTestOutbound(loader *internalRelayStaticLoader) *InternalRelayOutbound {
	return newInternalRelayOutbound(internalRelayTestConfig(), loader.load)
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	return parsed
}

func verifyInternalRelayMarker(t *testing.T, headers http.Header) internalrelay.Metadata {
	t.Helper()
	marker := headers.Get(internalrelay.HeaderName)
	require.NotEmpty(t, marker, "expected an internal relay marker")
	metadata, err := internalrelay.NewSigner(internalRelayTestSecret).Verify(marker, time.Now())
	require.NoError(t, err)
	return metadata
}

func TestInternalRelayOutboundStampsDeclaredOrigins(t *testing.T) {
	loader := &internalRelayStaticLoader{accounts: []Account{
		internalRelayTestAccount(42, PlatformOpenAI, map[string]any{"base_url": "http://127.0.0.1:8080/v1"}),
		// Two-endpoint platforms declare both of their base URLs.
		internalRelayTestAccount(43, PlatformDeepSeek, map[string]any{
			"base_url_anthropic": "http://localhost:9001",
			"base_url_openai":    "http://localhost:9002/v1",
		}),
		// The flag alone is not enough: a public base URL never qualifies.
		internalRelayTestAccount(44, PlatformOpenAI, map[string]any{"base_url": "https://api.openai.com"}),
	}}
	outbound := newInternalRelayTestOutbound(loader)
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "outer-request")

	t.Run("HTTP request from the sending account", func(t *testing.T) {
		headers := http.Header{}
		headers.Set(internalrelay.HeaderName, "forged-value")

		outbound.Stamp(ctx, mustParseURL(t, "http://127.0.0.1:8080/v1/responses"), 42, headers)

		metadata := verifyInternalRelayMarker(t, headers)
		require.Equal(t, int64(42), metadata.AccountID)
		require.Equal(t, "client:outer-request", metadata.ParentRequestID)
	})

	t.Run("WebSocket handshake falls back to the declaring account", func(t *testing.T) {
		headers := http.Header{}

		outbound.Stamp(ctx, mustParseURL(t, "ws://127.0.0.1:8080/v1/responses"), 0, headers)

		require.Equal(t, int64(42), verifyInternalRelayMarker(t, headers).AccountID)
	})

	t.Run("every endpoint of a two-endpoint platform", func(t *testing.T) {
		for _, target := range []string{"http://localhost:9001/v1/messages", "http://localhost:9002/v1/chat/completions"} {
			headers := http.Header{}
			outbound.Stamp(ctx, mustParseURL(t, target), 0, headers)
			require.Equalf(t, int64(43), verifyInternalRelayMarker(t, headers).AccountID, "target %s", target)
		}
	})

	t.Run("background traffic is marked without a parent", func(t *testing.T) {
		headers := http.Header{}

		outbound.Stamp(context.Background(), mustParseURL(t, "http://127.0.0.1:8080/v1/responses"), 42, headers)

		require.Empty(t, verifyInternalRelayMarker(t, headers).ParentRequestID)
	})

	require.Equal(t, 1, loader.calls, "hits inside the TTL must reuse the snapshot")
}

func TestInternalRelayOutboundStripsMarkerForOtherTargets(t *testing.T) {
	loader := &internalRelayStaticLoader{accounts: []Account{
		internalRelayTestAccount(42, PlatformOpenAI, map[string]any{"base_url": "http://127.0.0.1:8080"}),
	}}
	outbound := newInternalRelayTestOutbound(loader)
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "outer-request")

	for _, target := range []string{
		"https://api.openai.com/v1/responses",
		// A loopback service that no relay account declared, e.g. a local CLI proxy.
		"http://127.0.0.1:8317/v1/responses",
		// Same host, different port is a different process.
		"http://127.0.0.1:8081/v1/responses",
	} {
		headers := http.Header{}
		headers.Set(internalrelay.HeaderName, "forged-value")

		outbound.Stamp(ctx, mustParseURL(t, target), 42, headers)

		require.Emptyf(t, headers.Get(internalrelay.HeaderName), "target %s", target)
	}

	headers := http.Header{}
	headers.Set(internalrelay.HeaderName, "forged-value")
	outbound.Stamp(ctx, nil, 42, headers)
	require.Empty(t, headers.Get(internalrelay.HeaderName))

	var nilOutbound *InternalRelayOutbound
	headers.Set(internalrelay.HeaderName, "forged-value")
	nilOutbound.Stamp(ctx, mustParseURL(t, "http://127.0.0.1:8080"), 42, headers)
	require.Empty(t, headers.Get(internalrelay.HeaderName))
}

func TestInternalRelayOutboundNonLoopbackTargetsSkipAccountLoad(t *testing.T) {
	loader := &internalRelayStaticLoader{}
	outbound := newInternalRelayTestOutbound(loader)

	outbound.Stamp(context.Background(), mustParseURL(t, "https://api.openai.com/v1/responses"), 1, http.Header{})

	require.Zero(t, loader.calls)
}

func TestInternalRelayOutboundPrefersContextSigner(t *testing.T) {
	loader := &internalRelayStaticLoader{accounts: []Account{
		internalRelayTestAccount(42, PlatformOpenAI, map[string]any{"base_url": "http://127.0.0.1:8080"}),
	}}
	outbound := newInternalRelayOutbound(&config.Config{}, loader.load)
	ctx := context.WithValue(context.Background(), ctxkey.InternalRelaySigner, internalrelay.NewSigner(internalRelayTestSecret))
	headers := http.Header{}

	outbound.Stamp(ctx, mustParseURL(t, "http://127.0.0.1:8080/v1/messages"), 42, headers)

	verifyInternalRelayMarker(t, headers)
}

func TestInternalRelayOutboundReloadPolicy(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	relay := internalRelayTestAccount(42, PlatformOpenAI, map[string]any{"base_url": "http://127.0.0.1:8080"})
	loader := &internalRelayStaticLoader{}
	outbound := newInternalRelayTestOutbound(loader)
	outbound.now = func() time.Time { return now }
	target := mustParseURL(t, "http://127.0.0.1:8080/v1/responses")
	stamped := func() bool {
		headers := http.Header{}
		outbound.Stamp(context.Background(), target, 42, headers)
		return headers.Get(internalrelay.HeaderName) != ""
	}

	require.False(t, stamped())
	require.Equal(t, 1, loader.calls)

	// An account enabled right after a load is picked up once the miss
	// reload interval passes, without waiting for the full TTL.
	loader.accounts = []Account{relay}
	require.False(t, stamped(), "misses are rate limited")
	require.Equal(t, 1, loader.calls)
	now = now.Add(internalRelayOriginReloadInterval)
	require.True(t, stamped())
	require.Equal(t, 2, loader.calls)

	// A failed reload keeps the previous snapshot.
	now = now.Add(internalRelayOriginTTL)
	loader.err = errors.New("database unavailable")
	require.True(t, stamped())
	require.Equal(t, 3, loader.calls)
	require.True(t, stamped(), "failed reloads are rate limited too")
	require.Equal(t, 3, loader.calls)

	// A disabled account stops being stamped once its snapshot expires.
	loader.err = nil
	loader.accounts = nil
	now = now.Add(internalRelayOriginReloadInterval)
	require.False(t, stamped())
	require.Equal(t, 4, loader.calls)
}

type internalRelayRecordingUpstream struct {
	requests  []*http.Request
	accountID int64
	tlsCalls  int
}

func (u *internalRelayRecordingUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.requests = append(u.requests, req)
	u.accountID = accountID
	return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func (u *internalRelayRecordingUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.tlsCalls++
	return u.Do(req, proxyURL, accountID, concurrency)
}

func TestInternalRelayHTTPUpstreamStampsBeforeDelegating(t *testing.T) {
	loader := &internalRelayStaticLoader{accounts: []Account{
		internalRelayTestAccount(42, PlatformAnthropic, map[string]any{"base_url": "http://localhost:8080"}),
	}}
	inner := &internalRelayRecordingUpstream{}
	upstream := NewInternalRelayHTTPUpstream(inner, newInternalRelayTestOutbound(loader))
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "outer-request")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost:8080/v1/messages", nil)
	require.NoError(t, err)
	resp, err := upstream.Do(req, "", 42, 1)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int64(42), inner.accountID)
	require.Equal(t, "client:outer-request", verifyInternalRelayMarker(t, inner.requests[0].Header).ParentRequestID)

	req, err = http.NewRequestWithContext(ctx, http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	require.NoError(t, err)
	req.Header.Set(internalrelay.HeaderName, "forged-value")
	resp, err = upstream.DoWithTLS(req, "", 7, 1, &tlsfingerprint.Profile{Name: "test"})
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, 1, inner.tlsCalls)
	require.Empty(t, inner.requests[1].Header.Get(internalrelay.HeaderName))
}

func TestNewInternalRelayHTTPUpstreamWrapsOnce(t *testing.T) {
	inner := &internalRelayRecordingUpstream{}
	outbound := newInternalRelayTestOutbound(&internalRelayStaticLoader{})

	wrapped := NewInternalRelayHTTPUpstream(inner, outbound)
	require.Same(t, outbound, internalRelayOutboundOf(wrapped))
	require.Same(t, wrapped, NewInternalRelayHTTPUpstream(wrapped, outbound))
	require.Same(t, inner, NewInternalRelayHTTPUpstream(inner, nil))
	require.Nil(t, internalRelayOutboundOf(inner))
}

type internalRelayRecordingDialer struct {
	headers http.Header
	wsURL   string
}

func (d *internalRelayRecordingDialer) Dial(_ context.Context, wsURL string, headers http.Header, _ string) (openAIWSClientConn, int, http.Header, error) {
	d.headers = headers
	d.wsURL = wsURL
	return nil, http.StatusSwitchingProtocols, nil, nil
}

func (d *internalRelayRecordingDialer) SnapshotTransportMetrics() OpenAIWSTransportMetricsSnapshot {
	return OpenAIWSTransportMetricsSnapshot{ProxyClientCacheHits: 7}
}

func TestInternalRelayWSDialerStampsACopy(t *testing.T) {
	loader := &internalRelayStaticLoader{accounts: []Account{
		internalRelayTestAccount(42, PlatformOpenAI, map[string]any{"base_url": "http://127.0.0.1:8080/v1"}),
	}}
	inner := &internalRelayRecordingDialer{}
	dialer := wrapInternalRelayWSDialer(inner, newInternalRelayTestOutbound(loader))
	callerHeaders := http.Header{"Authorization": []string{"Bearer sk-relay"}}
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "outer-request")

	_, _, _, err := dialer.Dial(ctx, "ws://127.0.0.1:8080/v1/responses", callerHeaders, "")
	require.NoError(t, err)

	require.Equal(t, "ws://127.0.0.1:8080/v1/responses", inner.wsURL)
	require.Equal(t, "Bearer sk-relay", inner.headers.Get("Authorization"))
	require.Equal(t, "client:outer-request", verifyInternalRelayMarker(t, inner.headers).ParentRequestID)
	require.Empty(t, callerHeaders.Get(internalrelay.HeaderName), "pool and passthrough callers reuse their header maps")

	metrics, ok := dialer.(openAIWSTransportMetricsDialer)
	require.True(t, ok)
	require.Equal(t, int64(7), metrics.SnapshotTransportMetrics().ProxyClientCacheHits)
	require.Same(t, dialer, wrapInternalRelayWSDialer(dialer, newInternalRelayTestOutbound(loader)))
}

// TestOpenAIGatewayServiceWSDialersCarryInternalRelayBoundary guards the two
// places every OpenAI-family WebSocket handshake is dialed from.
func TestOpenAIGatewayServiceWSDialersCarryInternalRelayBoundary(t *testing.T) {
	outbound := newInternalRelayTestOutbound(&internalRelayStaticLoader{})
	svc := &OpenAIGatewayService{
		cfg:          internalRelayTestConfig(),
		httpUpstream: NewInternalRelayHTTPUpstream(&internalRelayRecordingUpstream{}, outbound),
	}

	passthrough, ok := svc.getOpenAIWSPassthroughDialer().(*internalRelayWSDialer)
	require.True(t, ok, "passthrough dialer must be wrapped")
	require.Same(t, outbound, passthrough.outbound)

	pool := svc.getOpenAIWSConnPool()
	t.Cleanup(pool.Close)
	pooled, ok := pool.clientDialer.(*internalRelayWSDialer)
	require.True(t, ok, "pool dialer must be wrapped")
	require.Same(t, outbound, pooled.outbound)
	_, ok = pooled.inner.(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	plain := &OpenAIGatewayService{cfg: internalRelayTestConfig(), httpUpstream: &internalRelayRecordingUpstream{}}
	_, wrapped := plain.getOpenAIWSPassthroughDialer().(*internalRelayWSDialer)
	require.False(t, wrapped, "without a boundary the dialer stays unwrapped")
}

// TestOpenAIResponsesForwardMarksInternalRelay reproduces the regression: an
// OpenAI API-key relay account forwarding /v1/responses must reach the
// loopback upstream with a marker, whatever the builder does.
func TestOpenAIResponsesForwardMarksInternalRelay(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{name: "forward", extra: map[string]any{}},
		{name: "passthrough", extra: map[string]any{"openai_passthrough": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := internalRelayTestAccount(456, PlatformOpenAI, map[string]any{
				"api_key":  "sk-relay",
				"base_url": "http://127.0.0.1:18080",
			})
			relay.Name = "relay"
			relay.Concurrency = 1
			relay.Status = StatusActive
			relay.Schedulable = true
			for key, value := range tc.extra {
				relay.Extra[key] = value
			}

			recorder := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"stop after capture"}}`)),
			}}
			outbound := newInternalRelayTestOutbound(&internalRelayStaticLoader{accounts: []Account{relay}})
			svc := &OpenAIGatewayService{
				cfg:          internalRelayTestConfig(),
				httpUpstream: NewInternalRelayHTTPUpstream(recorder, outbound),
			}

			body := []byte(`{"model":"gpt-5.5","stream":false,"input":[{"type":"message","role":"user","content":"hi"}]}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "outer-request")
			c.Request = c.Request.WithContext(ctx)

			_, _ = svc.Forward(ctx, c, &relay, body)

			require.NotNil(t, recorder.lastReq)
			require.Equal(t, "127.0.0.1:18080", recorder.lastReq.URL.Host)
			metadata := verifyInternalRelayMarker(t, recorder.lastReq.Header)
			require.Equal(t, "client:outer-request", metadata.ParentRequestID)
		})
	}
}
