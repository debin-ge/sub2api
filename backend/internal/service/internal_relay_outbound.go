package service

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/internalrelay"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"go.uber.org/zap"
)

// The internal relay marker is applied at the transport boundary instead of
// in each request builder. Builder-level calls were silently dropped when an
// upstream merge rewrote the OpenAI builders, which put every relayed
// Responses request back into business statistics. Every upstream HTTP request
// leaves through HTTPUpstream and every OpenAI-family WebSocket handshake
// through the two OpenAIGatewayService dialers, so stamping there covers all
// platforms and endpoints without per-builder code:
//
//   - internalRelayHTTPUpstream wraps the HTTPUpstream provided by wire;
//   - internalRelayWSDialer wraps the pool and passthrough WebSocket dialers.
//
// Builders still call validateInternalRelayOrUpstreamBaseURL so a relay
// account may target loopback; losing that call fails loudly instead.

const (
	// internalRelayOriginTTL bounds how long a known relay origin is trusted
	// before the account snapshot is reloaded.
	internalRelayOriginTTL = 15 * time.Second
	// internalRelayOriginReloadInterval rate-limits reloads triggered by a miss
	// (an account enabled since the last load) or by a failed load, so loopback
	// traffic to other local services cannot become a query per request.
	internalRelayOriginReloadInterval = 3 * time.Second
	internalRelayOriginLoadTimeout    = 3 * time.Second
)

type internalRelayAccountLoader func(ctx context.Context) ([]Account, error)

// InternalRelayOutbound decides whether an outbound request targets this
// process through an enabled InternalRelay account and, if so, stamps the
// signed marker the inbound middleware verifies.
//
// A target qualifies when its loopback origin (scheme, host, port) matches a
// base URL of an API-key account that has internal_relay enabled and passes
// the same eligibility check as account create/update. Matching by origin
// lets the WebSocket dialers, which do not know the account, share one rule
// with HTTP.
type InternalRelayOutbound struct {
	cfg  *config.Config
	load internalRelayAccountLoader
	now  func() time.Time

	mu          sync.Mutex
	origins     map[string]int64
	loaded      bool
	loadedAt    time.Time
	lastAttempt time.Time
}

// NewInternalRelayOutbound builds the marker boundary backed by the account
// repository. A nil repository disables stamping but still strips markers.
func NewInternalRelayOutbound(accountRepo AccountRepository, cfg *config.Config) *InternalRelayOutbound {
	var load internalRelayAccountLoader
	if accountRepo != nil {
		load = func(ctx context.Context) ([]Account, error) {
			return accountRepo.FindByExtraField(ctx, InternalRelayExtraKey, true)
		}
	}
	return newInternalRelayOutbound(cfg, load)
}

func newInternalRelayOutbound(cfg *config.Config, load internalRelayAccountLoader) *InternalRelayOutbound {
	return &InternalRelayOutbound{cfg: cfg, load: load, now: time.Now}
}

// Stamp removes any marker already in headers and, when target is a declared
// internal relay origin, sets a freshly signed one. accountID is the sending
// account when the caller knows it (HTTP); WebSocket dials pass 0 and the
// marker carries the declaring relay account instead.
//
// The parent is the inbound client request in ctx. Traffic this process
// originates on its own, such as pre-warmed WebSocket connections that later
// carry client turns, is still marked, with no parent.
func (o *InternalRelayOutbound) Stamp(ctx context.Context, target *url.URL, accountID int64, headers http.Header) {
	if headers == nil {
		return
	}
	headers.Del(internalrelay.HeaderName)
	if o == nil || target == nil {
		return
	}
	origin, ok := internalrelay.LoopbackOriginFromURL(target)
	if !ok {
		return
	}
	relayAccountID, ok := o.relayAccountForOrigin(origin)
	if !ok {
		return
	}
	if accountID <= 0 {
		accountID = relayAccountID
	}
	signer := o.signer(ctx)
	now := o.now()
	marker, err := signer.Sign(accountID, internalRelayParentRequestID(ctx), now)
	if err != nil {
		// An unusable parent ID must not leave the inner hop unmarked.
		marker, err = signer.Sign(accountID, "", now)
	}
	if err != nil {
		logger.L().Warn("internal_relay.marker_sign_failed",
			zap.String("origin", origin),
			zap.Int64("account_id", accountID),
			zap.Error(err),
		)
		return
	}
	headers.Set(internalrelay.HeaderName, marker)
}

// signer prefers the verifier instance installed by the inbound middleware so
// both sides are guaranteed to use the same key; background contexts fall
// back to the configured JWT secret the middleware was built from.
func (o *InternalRelayOutbound) signer(ctx context.Context) *internalrelay.Signer {
	if ctx != nil {
		if signer, ok := ctx.Value(ctxkey.InternalRelaySigner).(*internalrelay.Signer); ok && signer != nil {
			return signer
		}
	}
	secret := ""
	if o.cfg != nil {
		secret = o.cfg.JWT.Secret
	}
	return internalrelay.NewSigner(secret)
}

func internalRelayParentRequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	clientRequestID, _ := ctx.Value(ctxkey.ClientRequestID).(string)
	return internalrelay.ClientRequestID(clientRequestID)
}

func (o *InternalRelayOutbound) relayAccountForOrigin(origin string) (int64, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()

	now := o.now()
	if o.loaded && now.Sub(o.loadedAt) < internalRelayOriginTTL {
		if accountID, ok := o.origins[origin]; ok {
			return accountID, true
		}
	}
	if o.lastAttempt.IsZero() || now.Sub(o.lastAttempt) >= internalRelayOriginReloadInterval {
		o.reloadLocked(now)
	}
	accountID, ok := o.origins[origin]
	return accountID, ok
}

// reloadLocked replaces the origin snapshot. A failed load keeps the previous
// snapshot so a database hiccup does not unmark relay traffic.
func (o *InternalRelayOutbound) reloadLocked(now time.Time) {
	o.lastAttempt = now
	if o.load == nil {
		o.origins, o.loaded, o.loadedAt = nil, true, now
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), internalRelayOriginLoadTimeout)
	defer cancel()
	accounts, err := o.load(ctx)
	if err != nil {
		logger.L().Warn("internal_relay.origin_reload_failed", zap.Error(err))
		return
	}
	o.origins, o.loaded, o.loadedAt = internalRelayOrigins(accounts), true, now
}

func internalRelayOrigins(accounts []Account) map[string]int64 {
	origins := make(map[string]int64)
	for i := range accounts {
		account := &accounts[i]
		if account.ID <= 0 || !account.hasValidInternalRelayConfiguration() {
			continue
		}
		for _, raw := range internalRelayBaseURLs(account.Platform, account.Credentials) {
			origin, ok := internalrelay.LoopbackOrigin(raw)
			if !ok {
				continue
			}
			// Several relay accounts may share an origin; any of them is a valid
			// marker subject, the lowest ID keeps the choice deterministic.
			if existing, exists := origins[origin]; !exists || account.ID < existing {
				origins[origin] = account.ID
			}
		}
	}
	return origins
}

// internalRelayHTTPUpstream is the HTTP half of the marker boundary.
type internalRelayHTTPUpstream struct {
	inner    HTTPUpstream
	outbound *InternalRelayOutbound
}

// NewInternalRelayHTTPUpstream wraps the pooled upstream transport so every
// upstream HTTP request passes the internal relay marker boundary.
func NewInternalRelayHTTPUpstream(inner HTTPUpstream, outbound *InternalRelayOutbound) HTTPUpstream {
	if inner == nil || outbound == nil {
		return inner
	}
	if _, ok := inner.(*internalRelayHTTPUpstream); ok {
		return inner
	}
	return &internalRelayHTTPUpstream{inner: inner, outbound: outbound}
}

func (u *internalRelayHTTPUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	u.stamp(req, accountID)
	return u.inner.Do(req, proxyURL, accountID, accountConcurrency)
}

func (u *internalRelayHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	u.stamp(req, accountID)
	return u.inner.DoWithTLS(req, proxyURL, accountID, accountConcurrency, profile)
}

func (u *internalRelayHTTPUpstream) stamp(req *http.Request, accountID int64) {
	if req == nil {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	u.outbound.Stamp(req.Context(), req.URL, accountID, req.Header)
}

func (u *internalRelayHTTPUpstream) internalRelayOutbound() *InternalRelayOutbound {
	return u.outbound
}

type internalRelayOutboundSource interface {
	internalRelayOutbound() *InternalRelayOutbound
}

// internalRelayOutboundOf returns the boundary installed on an HTTPUpstream,
// letting the WebSocket dialers share it without separate wiring.
func internalRelayOutboundOf(upstream HTTPUpstream) *InternalRelayOutbound {
	if source, ok := upstream.(internalRelayOutboundSource); ok {
		return source.internalRelayOutbound()
	}
	return nil
}

// internalRelayWSDialer is the WebSocket half of the marker boundary.
type internalRelayWSDialer struct {
	inner    openAIWSClientDialer
	outbound *InternalRelayOutbound
}

func wrapInternalRelayWSDialer(inner openAIWSClientDialer, outbound *InternalRelayOutbound) openAIWSClientDialer {
	if inner == nil || outbound == nil {
		return inner
	}
	if _, ok := inner.(*internalRelayWSDialer); ok {
		return inner
	}
	return &internalRelayWSDialer{inner: inner, outbound: outbound}
}

// withInternalRelayWSDialer wraps a WebSocket dialer with the boundary carried
// by the service's HTTPUpstream.
func (s *OpenAIGatewayService) withInternalRelayWSDialer(dialer openAIWSClientDialer) openAIWSClientDialer {
	if s == nil {
		return dialer
	}
	return wrapInternalRelayWSDialer(dialer, internalRelayOutboundOf(s.httpUpstream))
}

// Dial stamps a copy of headers: pool and passthrough callers keep their
// header maps for later dials, and each handshake needs its own fresh marker.
func (d *internalRelayWSDialer) Dial(ctx context.Context, wsURL string, headers http.Header, proxyURL string) (openAIWSClientConn, int, http.Header, error) {
	stamped := headers.Clone()
	if stamped == nil {
		stamped = make(http.Header)
	}
	target, err := url.Parse(strings.TrimSpace(wsURL))
	if err != nil {
		target = nil
	}
	d.outbound.Stamp(ctx, target, 0, stamped)
	return d.inner.Dial(ctx, wsURL, stamped, proxyURL)
}

// SnapshotTransportMetrics keeps the pool's transport metrics visible through
// the wrapper.
func (d *internalRelayWSDialer) SnapshotTransportMetrics() OpenAIWSTransportMetricsSnapshot {
	if metrics, ok := d.inner.(openAIWSTransportMetricsDialer); ok {
		return metrics.SnapshotTransportMetrics()
	}
	return OpenAIWSTransportMetricsSnapshot{}
}
