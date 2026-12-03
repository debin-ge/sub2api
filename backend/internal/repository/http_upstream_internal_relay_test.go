package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/internalrelay"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type internalRelayAccountRepoStub struct {
	service.AccountRepository
	accounts []service.Account
}

func (r *internalRelayAccountRepoStub) FindByExtraField(_ context.Context, key string, value any) ([]service.Account, error) {
	if key != service.InternalRelayExtraKey || value != true {
		return nil, nil
	}
	return r.accounts, nil
}

// TestProvideHTTPUpstreamMarksInternalRelayTraffic exercises the wired
// provider end to end over a real loopback socket: the server stands in for
// this sub2api process receiving the inner hop.
func TestProvideHTTPUpstreamMarksInternalRelayTraffic(t *testing.T) {
	const secret = "test-jwt-secret-32-bytes-long-value"
	received := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get(internalrelay.HeaderName)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	cfg := &config.Config{}
	cfg.JWT.Secret = secret
	repo := &internalRelayAccountRepoStub{accounts: []service.Account{{
		ID:          42,
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeAPIKey,
		Credentials: map[string]any{"base_url": server.URL + "/v1", "api_key": "sk-relay"},
		Extra:       map[string]any{service.InternalRelayExtraKey: true},
	}}}
	upstream := ProvideHTTPUpstream(cfg, repo)

	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "outer-request")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/responses", nil)
	require.NoError(t, err)
	resp, err := upstream.Do(req, "", 42, 1)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	metadata, err := internalrelay.NewSigner(secret).Verify(<-received, time.Now())
	require.NoError(t, err)
	require.Equal(t, int64(42), metadata.AccountID)
	require.Equal(t, "client:outer-request", metadata.ParentRequestID)
}
