package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

func TestAnthropicModelRegistryBaseURLAndProvider(t *testing.T) {
	registry := map[string]modelsDevProvider{
		"anthropic": {Models: map[string]modelsDevModel{"claude-test": {}}},
		"gateway":   {ID: "gateway", API: "https://gateway.example/v1", Models: map[string]modelsDevModel{"custom": {}}},
	}
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken, AccountTypeAPIKey} {
		for _, test := range []struct {
			name, credential, wantURL, wantProvider string
		}{
			{"default", "", "https://api.anthropic.com", "anthropic"},
			{"blank", " \t ", "https://api.anthropic.com", "anthropic"},
			{"official", " https://api.anthropic.com/v1/ ", "https://api.anthropic.com/v1/", "anthropic"},
			{"custom", " https://gateway.example/v1 ", "https://gateway.example/v1", "gateway"},
			{"unknown", "https://unknown.example/v1", "https://unknown.example/v1", ""},
		} {
			t.Run(accountType+"/"+test.name, func(t *testing.T) {
				account := &Account{Platform: PlatformAnthropic, Type: accountType,
					Credentials: map[string]any{"base_url": test.credential}}
				baseURL := upstreamModelRegistryBaseURL(account)
				require.Equal(t, test.wantURL, baseURL)
				provider, ok := matchModelsDevProvider(registry, baseURL)
				require.Equal(t, test.wantProvider != "", ok)
				require.Equal(t, test.wantProvider, provider.ID)
			})
		}
	}
}

func TestFetchModelsDevMetadataAnthropicOAuthAndSetupToken(t *testing.T) {
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		t.Run(accountType, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{responses: []*http.Response{{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"anthropic":{"models":{"claude-test":{"id":"claude-test","limit":{"context":1000000}}}}}`)),
			}}}
			svc := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
			metadata, err := svc.fetchModelsDevMetadata(context.Background(), &Account{
				Platform: PlatformAnthropic, Type: accountType,
			}, []string{"claude-test"})
			require.NoError(t, err)
			require.Equal(t, int64(1_000_000), metadata["claude-test"].ContextWindow)
		})
	}
}

type upstreamModelMetadataRepoStub struct {
	AccountRepository
	accountID int64
	updates   map[string]any
	err       error
	account   *Account
	casCalls  int
}

func headerValuesEqualFold(header http.Header, name string) []string {
	for key, values := range header {
		if strings.EqualFold(key, name) {
			return values
		}
	}
	return nil
}

func (r *upstreamModelMetadataRepoStub) UpdateExtra(_ context.Context, id int64, updates map[string]any) error {
	r.accountID = id
	r.updates = updates
	return r.err
}

func (r *upstreamModelMetadataRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	if r == nil || r.account == nil || r.account.ID != id {
		return nil, ErrAccountNotFound
	}
	return r.account, nil
}

func (r *upstreamModelMetadataRepoStub) CompareAndSwapGrokObservedModels(ctx context.Context, id int64, expected, next json.RawMessage) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	r.casCalls++
	if r.account == nil || r.account.ID != id || r.account.Platform != PlatformGrok {
		return false, nil
	}
	var current any
	if r.account.Extra != nil {
		current = r.account.Extra[grokObservedModelsExtraKey]
	}
	currentJSON, err := json.Marshal(current)
	if err != nil {
		return false, err
	}
	if !jsonValuesEqual(currentJSON, expected) {
		return false, nil
	}
	var decoded any
	if err := json.Unmarshal(next, &decoded); err != nil {
		return false, err
	}
	if r.account.Extra == nil {
		r.account.Extra = map[string]any{}
	}
	r.account.Extra[grokObservedModelsExtraKey] = decoded
	return true, nil
}

func jsonValuesEqual(left, right []byte) bool {
	var lhs, rhs any
	if len(left) == 0 {
		left = []byte("null")
	}
	if len(right) == 0 {
		right = []byte("null")
	}
	if err := json.Unmarshal(left, &lhs); err != nil {
		return false
	}
	if err := json.Unmarshal(right, &rhs); err != nil {
		return false
	}
	return reflect.DeepEqual(lhs, rhs)
}

func upstreamModelSyncTestConfig() *config.Config {
	return &config.Config{
		Security: config.SecurityConfig{
			URLAllowlist: config.URLAllowlistConfig{Enabled: false},
		},
	}
}

func newOpenAIOAuthDiscovererTest(t *testing.T, body string) (*UpstreamModelDiscoverer, *httpUpstreamRecorder) {
	t.Helper()
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}}
	return &UpstreamModelDiscoverer{
		httpUpstream: upstream,
		cfg:          upstreamModelSyncTestConfig(),
	}, upstream
}

type modelDiscoveryRequestRecorder struct {
	req *http.Request
}

type antigravityUpstreamDiscoveryRecorder struct {
	req                *http.Request
	proxyURL           string
	accountID          int64
	accountConcurrency int
	profile            *tlsfingerprint.Profile
	doCalls            int
	doWithTLSCalls     int
	resp               *http.Response
}

func (r *antigravityUpstreamDiscoveryRecorder) Do(
	req *http.Request,
	proxyURL string,
	accountID int64,
	accountConcurrency int,
) (*http.Response, error) {
	r.doCalls++
	r.req = req
	r.proxyURL = proxyURL
	r.accountID = accountID
	r.accountConcurrency = accountConcurrency
	return r.resp, nil
}

func (r *antigravityUpstreamDiscoveryRecorder) DoWithTLS(
	req *http.Request,
	proxyURL string,
	accountID int64,
	accountConcurrency int,
	profile *tlsfingerprint.Profile,
) (*http.Response, error) {
	r.doWithTLSCalls++
	r.req = req
	r.proxyURL = proxyURL
	r.accountID = accountID
	r.accountConcurrency = accountConcurrency
	r.profile = profile
	return r.resp, nil
}

func newModelDiscoveryServer(t *testing.T, responseBody string) (*httptest.Server, *modelDiscoveryRequestRecorder) {
	t.Helper()
	recorder := &modelDiscoveryRequestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		recorder.req = req.Clone(context.Background())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, responseBody)
	}))
	t.Cleanup(server.Close)
	return server, recorder
}

func grokOAuthModelSyncTestAccount(baseURL string) *Account {
	credentials := map[string]any{
		"access_token":  "oauth-access-token",
		"refresh_token": "oauth-refresh-token",
		"expires_at":    time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"sub":           "grok-user-id",
		"email":         "grok-user@example.com",
	}
	if strings.TrimSpace(baseURL) != "" {
		credentials["base_url"] = baseURL
	}
	return &Account{
		ID:          10,
		Platform:    PlatformGrok,
		Type:        AccountTypeOAuth,
		Credentials: credentials,
	}
}

func TestBuildV1ModelsURL(t *testing.T) {
	t.Parallel()

	require.Equal(t, "https://api.anthropic.com/v1/models", buildV1ModelsURL("https://api.anthropic.com"))
	require.Equal(t, "https://api.anthropic.com/v1/models", buildV1ModelsURL("https://api.anthropic.com/v1"))
	require.Equal(t, "https://api.anthropic.com/v1/models", buildV1ModelsURL("https://api.anthropic.com/v1/models"))
	require.Equal(t, "https://gateway.example.com/antigravity/v1/models", buildV1ModelsURL("https://gateway.example.com/antigravity/"))
}

func TestBuildOpenAIModelsURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		base string
		want string
	}{
		{
			name: "zhipu v4 coding base url",
			base: "https://open.bigmodel.cn/api/coding/paas/v4",
			want: "https://open.bigmodel.cn/api/coding/paas/v4/models",
		},
		{
			name: "openai v1 base url",
			base: "https://api.openai.com/v1",
			want: "https://api.openai.com/v1/models",
		},
		{
			name: "models url unchanged",
			base: "https://api.openai.com/v1/models",
			want: "https://api.openai.com/v1/models",
		},
		{
			name: "host fallback uses v1",
			base: "https://api.openai.com",
			want: "https://api.openai.com/v1/models",
		},
		{
			name: "trailing slash on v4",
			base: "https://open.bigmodel.cn/api/coding/paas/v4/",
			want: "https://open.bigmodel.cn/api/coding/paas/v4/models",
		},
		{
			name: "v2 base url",
			base: "https://gateway.example.com/openai/v2",
			want: "https://gateway.example.com/openai/v2/models",
		},
		{
			name: "v3 base url",
			base: "https://gateway.example.com/openai/v3",
			want: "https://gateway.example.com/openai/v3/models",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, buildOpenAIModelsURL(tt.base))
		})
	}
}

func TestBuildGeminiModelsURL(t *testing.T) {
	t.Parallel()

	require.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models", buildGeminiModelsURL("https://generativelanguage.googleapis.com"))
	require.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models", buildGeminiModelsURL("https://generativelanguage.googleapis.com/v1beta"))
	require.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models", buildGeminiModelsURL("https://generativelanguage.googleapis.com/v1beta/models"))
}

func TestGeminiOAuthSupportsUpstreamModelDiscovery(t *testing.T) {
	tests := []struct {
		name    string
		account *Account
		want    bool
	}{
		{name: "nil account", account: nil, want: false},
		{name: "wrong platform", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, want: false},
		{name: "api key", account: &Account{Platform: PlatformGemini, Type: AccountTypeAPIKey}, want: false},
		{name: "oauth without project", account: &Account{Platform: PlatformGemini, Type: AccountTypeOAuth}, want: true},
		{name: "ai studio without project", account: &Account{Platform: PlatformGemini, Type: AccountTypeOAuth, Credentials: map[string]any{"oauth_type": "ai_studio"}}, want: true},
		{name: "whitespace project", account: &Account{Platform: PlatformGemini, Type: AccountTypeOAuth, Credentials: map[string]any{"project_id": "  "}}, want: true},
		{name: "google one project", account: &Account{Platform: PlatformGemini, Type: AccountTypeOAuth, Credentials: map[string]any{"oauth_type": "google_one", "project_id": "project-1"}}, want: false},
		{name: "ai studio project", account: &Account{Platform: PlatformGemini, Type: AccountTypeOAuth, Credentials: map[string]any{"oauth_type": "ai_studio", "project_id": "project-1"}}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, geminiOAuthSupportsUpstreamModelDiscovery(tt.account))
		})
	}
}

func TestExtractUpstreamModelIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "openai and anthropic data array",
			body: `{"data":[{"id":"claude-sonnet-4-5"},{"id":"gpt-5"},{"id":"gpt-5"},{"id":""}]}`,
			want: []string{"claude-sonnet-4-5", "gpt-5"},
		},
		{
			name: "gemini models array strips prefix",
			body: `{"models":[{"name":"models/gemini-2.5-pro"},{"name":"gemini-2.5-flash"}]}`,
			want: []string{"gemini-2.5-flash", "gemini-2.5-pro"},
		},
		{
			name: "top level array",
			body: `[{"id":"z-model"},{"name":"models/a-model"}]`,
			want: []string{"a-model", "z-model"},
		},
		{
			name: "codex slug id and gemini prefix",
			body: `{"models":[{"slug":"gpt-new"},{"id":"gpt-image-new"},{"name":"models/gemini-new"}]}`,
			want: []string{"gemini-new", "gpt-image-new", "gpt-new"},
		},
		{
			name: "standard id wins over provider-specific model field",
			body: `{"data":[{"id":"canonical-id","model":"display-model"}]}`,
			want: []string{"canonical-id"},
		},
		{
			name: "codex manifest uses slug",
			body: `{"models":[{"slug":"gpt-5.6-sol"},{"slug":"gpt-5.5-codex"}]}`,
			want: []string{"gpt-5.5-codex", "gpt-5.6-sol"},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := extractUpstreamModelIDs([]byte(tt.body))
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestUpstreamModelDiscoverer_OpenAIOAuthUsesCodexCatalog(t *testing.T) {
	discoverer, upstream := newOpenAIOAuthDiscovererTest(t, `{"models":[{"slug":"gpt-new"},{"id":"gpt-image-new"}]}`)
	models, err := discoverer.Discover(context.Background(), &Account{
		ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "token", "chatgpt_account_id": "acct-1"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-image-new", "gpt-new"}, models)
	require.Equal(t, "/backend-api/codex/models", upstream.lastReq.URL.Path)
	require.Equal(t, codexCLIVersion, upstream.lastReq.URL.Query().Get("client_version"))
	require.Equal(t, "Bearer token", upstream.lastReq.Header.Get("Authorization"))
	require.Equal(t, "acct-1", upstream.lastReq.Header.Get("chatgpt-account-id"))
	require.Equal(t, codexCLIUserAgent, upstream.lastReq.Header.Get("User-Agent"))
	require.Equal(t, codexCLIVersion, upstream.lastReq.Header.Get("Version"))
	require.Equal(t, openai.CodexDefaultOriginator, upstream.lastReq.Header.Get("originator"))
}

func TestUpstreamModelDiscoverer_OpenAIOAuthUsesConfiguredTokenProvider(t *testing.T) {
	discoverer, upstream := newOpenAIOAuthDiscovererTest(t, `{"models":[{"slug":"gpt-new"}]}`)
	account := &Account{
		ID: 14, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":               "stale-token",
			"chatgpt_account_id":         "acct-2",
			"chatgpt_account_is_fedramp": true,
		},
	}
	discoverer.openaiTokenProvider = NewOpenAITokenProvider(nil, &stubQuotaTokenCache{tokens: map[string]string{
		OpenAITokenCacheKey(account): "refreshed-token",
	}}, nil)

	_, err := discoverer.Discover(context.Background(), account)

	require.NoError(t, err)
	require.Equal(t, "Bearer refreshed-token", upstream.lastReq.Header.Get("Authorization"))
	require.Equal(t, "true", upstream.lastReq.Header.Get("x-openai-fedramp"))
}

func TestUpstreamModelDiscoverer_AntigravityUpstreamUsesConfiguredCompatibleEndpoint(t *testing.T) {
	proxyID := int64(41)
	upstream := &antigravityUpstreamDiscoveryRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"z-model"},{"id":"a-model"},{"id":"a-model"},{"id":" "}]}`)),
	}}
	discoverer := &UpstreamModelDiscoverer{
		httpUpstream:        upstream,
		cfg:                 &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: true, UpstreamHosts: []string{"models.example.com"}}}},
		tlsFPProfileService: &TLSFingerprintProfileService{},
	}
	account := &Account{
		ID: 42, Platform: PlatformAntigravity, Type: AccountTypeUpstream, Concurrency: 7,
		Credentials: map[string]any{
			"api_key":                    "static-upstream-key",
			"base_url":                   "https://models.example.com/claude-compatible",
			credKeyHeaderOverrideEnabled: true,
			credKeyHeaderOverrides: map[string]any{
				"authorization": "Bearer replacement-must-not-win",
				"x-api-key":     "replacement-must-not-win",
				"x-test-marker": "not-eligible-for-upstream-accounts",
			},
		},
		ProxyID: &proxyID,
		Proxy:   &Proxy{ID: proxyID, Protocol: "http", Host: "proxy.test", Port: 3128},
	}

	models, err := discoverer.Discover(context.Background(), account)

	require.NoError(t, err)
	require.Equal(t, []string{"a-model", "z-model"}, models)
	require.NotNil(t, upstream.req)
	require.Equal(t, http.MethodGet, upstream.req.Method)
	require.Equal(t, "https://models.example.com/claude-compatible/v1/models", upstream.req.URL.String())
	require.Equal(t, "Bearer static-upstream-key", upstream.req.Header.Get("Authorization"))
	require.Equal(t, "static-upstream-key", upstream.req.Header.Get("x-api-key"))
	require.Equal(t, "application/json", upstream.req.Header.Get("Accept"))
	require.Equal(t, "2023-06-01", upstream.req.Header.Get("anthropic-version"))
	require.Equal(t, claude.APIKeyBetaHeader, upstream.req.Header.Get("anthropic-beta"))
	require.Equal(t, claude.DefaultHeaders()["User-Agent"], upstream.req.Header.Get("User-Agent"))
	// Header overrides are deliberately unavailable to AccountTypeUpstream, matching ForwardUpstream.
	require.Empty(t, upstream.req.Header.Get("x-test-marker"))
	require.Equal(t, "http://proxy.test:3128", upstream.proxyURL)
	require.Equal(t, int64(42), upstream.accountID)
	require.Equal(t, 7, upstream.accountConcurrency)
	require.Zero(t, upstream.doCalls)
	require.Equal(t, 1, upstream.doWithTLSCalls)
	require.Nil(t, upstream.profile)
}

func TestUpstreamModelDiscoverer_AntigravityUpstreamRejectsDisallowedBaseURL(t *testing.T) {
	upstream := &antigravityUpstreamDiscoveryRecorder{}
	discoverer := &UpstreamModelDiscoverer{
		httpUpstream: upstream,
		cfg: &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{
			Enabled: true, UpstreamHosts: []string{"allowed.example.com"}, AllowPrivateHosts: false,
		}}},
	}

	_, err := discoverer.Discover(context.Background(), &Account{
		ID: 43, Platform: PlatformAntigravity, Type: AccountTypeUpstream,
		Credentials: map[string]any{"api_key": "static-upstream-key", "base_url": "https://127.0.0.1:1/custom"},
	})

	require.Error(t, err)
	var syncErr *UpstreamModelSyncError
	require.True(t, errors.As(err, &syncErr))
	require.Equal(t, UpstreamModelSyncErrorConfiguration, syncErr.Kind)
	require.Contains(t, syncErr.SafeMessage(), "Invalid Antigravity upstream base URL")
	require.NotContains(t, err.Error(), "static-upstream-key")
	require.Nil(t, upstream.req)
	require.Zero(t, upstream.doWithTLSCalls)
}

func TestUpstreamModelDiscoverer_AntigravityUpstreamUsesCommonBodyLimit(t *testing.T) {
	upstream := &antigravityUpstreamDiscoveryRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", int(config.DefaultModelsListReadMaxBytes)+1))),
	}}
	discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	_, err := discoverer.Discover(context.Background(), &Account{
		ID: 44, Platform: PlatformAntigravity, Type: AccountTypeUpstream,
		Credentials: map[string]any{"api_key": "static-upstream-key", "base_url": "https://models.example.com/custom"},
	})

	require.Error(t, err)
	var syncErr *UpstreamModelSyncError
	require.True(t, errors.As(err, &syncErr))
	require.Equal(t, UpstreamModelSyncErrorUpstream, syncErr.Kind)
	require.Contains(t, syncErr.SafeMessage(), "too large")
	require.Equal(t, 1, upstream.doWithTLSCalls)
}

func TestModelCatalogListForAccount_AntigravityUpstreamUsesRealDiscoverer(t *testing.T) {
	upstream := &antigravityUpstreamDiscoveryRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"catalog-z"},{"id":"catalog-a"},{"id":"catalog-a"}]}`)),
	}}
	discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
	catalog := NewModelCatalogService(nil, nil, nil, discoverer, config.ModelCatalogConfig{RequestTimeoutSeconds: 10})
	account := &Account{
		ID: 45, Platform: PlatformAntigravity, Type: AccountTypeUpstream,
		Credentials: map[string]any{"api_key": "catalog-key", "base_url": "https://catalog.example.com/provider"},
	}

	models, err := catalog.ListForAccount(context.Background(), account, true)

	require.NoError(t, err)
	require.Equal(t, []string{"catalog-a", "catalog-z"}, models)
	require.Equal(t, "https://catalog.example.com/provider/v1/models", upstream.req.URL.String())
	require.Equal(t, "Bearer catalog-key", upstream.req.Header.Get("Authorization"))
	require.Equal(t, "catalog-key", upstream.req.Header.Get("x-api-key"))
	require.Equal(t, 1, upstream.doWithTLSCalls)
}

func TestModelCatalogListForAccount_AntigravityAPIKeyUsesConfiguredMappingWithoutDiscovery(t *testing.T) {
	upstream := &antigravityUpstreamDiscoveryRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gateway-live"}]}`)),
	}}
	discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
	catalog := NewModelCatalogService(nil, nil, nil, discoverer, config.ModelCatalogConfig{RequestTimeoutSeconds: 10})
	account := &Account{
		ID: 46, Platform: PlatformAntigravity, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key": "gateway-key", "base_url": "https://gateway.example.com/antigravity",
			"model_mapping": map[string]any{
				"client-b": "gateway-b",
				"client-a": "gateway-a",
			},
		},
	}

	models, err := catalog.ListForAccount(context.Background(), account, true)

	require.NoError(t, err)
	require.Equal(t, []string{"client-a", "client-b"}, models)
	require.Nil(t, upstream.req)
	require.Zero(t, upstream.doCalls)
	require.Zero(t, upstream.doWithTLSCalls)
}

func TestModelCatalogListForAccount_AntigravityAPIKeyLegacyWhitelistIgnoresFreshLiveCache(t *testing.T) {
	discoverer := &recordingModelDiscoverer{
		models: map[int64][]string{47: {"unexpected-live"}},
		errs:   map[int64]error{},
	}
	catalog := NewModelCatalogService(nil, nil, nil, discoverer, config.ModelCatalogConfig{RequestTimeoutSeconds: 10})
	catalog.cache.storeSuccess(47, []string{"cached-live"}, catalog.currentTime())
	account := &Account{
		ID: 47, Platform: PlatformAntigravity, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key": "gateway-key", "base_url": "https://gateway.example.com/antigravity",
			"model_whitelist": []any{"legacy-b", "legacy-a"},
		},
	}

	models, err := catalog.ListForAccount(context.Background(), account, true)

	require.NoError(t, err)
	require.Equal(t, []string{"legacy-a", "legacy-b"}, models)
	require.Zero(t, discoverer.calls[account.ID])
}

func TestUpstreamModelDiscoverer_ProviderDispatch(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "anthropic_oauth",
			run: func(t *testing.T) {
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"claude-new"}]}`)),
				}}
				discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

				models, err := discoverer.Discover(context.Background(), &Account{
					ID: 8, Platform: PlatformAnthropic, Type: AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "anthropic-token"},
				})

				require.NoError(t, err)
				require.Equal(t, []string{"claude-new"}, models)
				require.Equal(t, "https://api.anthropic.com/v1/models", upstream.lastReq.URL.String())
				require.Equal(t, "Bearer anthropic-token", upstream.lastReq.Header.Get("Authorization"))
			},
		},
		{
			name: "gemini_oauth",
			run: func(t *testing.T) {
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"models":[{"name":"models/gemini-new"}]}`)),
				}}
				discoverer := &UpstreamModelDiscoverer{
					geminiTokenProvider: &GeminiTokenProvider{},
					httpUpstream:        upstream,
					cfg:                 upstreamModelSyncTestConfig(),
				}

				models, err := discoverer.Discover(context.Background(), &Account{
					ID: 9, Platform: PlatformGemini, Type: AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "gemini-token"},
				})

				require.NoError(t, err)
				require.Equal(t, []string{"gemini-new"}, models)
				require.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models", upstream.lastReq.URL.String())
				require.Equal(t, "Bearer gemini-token", upstream.lastReq.Header.Get("Authorization"))
			},
		},
		{
			name: "antigravity_oauth",
			run: func(t *testing.T) {
				server, recorder := newModelDiscoveryServer(t, `{"models":{"gemini-new":{}}}`)
				originalBaseURLs := antigravity.BaseURLs
				originalBaseURL := antigravity.BaseURL
				antigravity.BaseURLs = []string{server.URL}
				antigravity.BaseURL = server.URL
				t.Cleanup(func() {
					antigravity.BaseURLs = originalBaseURLs
					antigravity.BaseURL = originalBaseURL
				})
				discoverer := &UpstreamModelDiscoverer{
					antigravityGatewayService: &AntigravityGatewayService{tokenProvider: &AntigravityTokenProvider{}},
				}

				models, err := discoverer.Discover(context.Background(), &Account{
					ID: 10, Platform: PlatformAntigravity, Type: AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "antigravity-token", "project_id": "project-1"},
				})

				require.NoError(t, err)
				require.Equal(t, []string{"gemini-new"}, models)
				require.Equal(t, server.URL+"/v1internal:fetchAvailableModels", "http://"+recorder.req.Host+recorder.req.URL.RequestURI())
				require.Equal(t, "Bearer antigravity-token", recorder.req.Header.Get("Authorization"))
			},
		},
		{
			name: "windsurf",
			run: func(t *testing.T) {
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"windsurf-new"}]}`)),
				}}
				discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

				models, err := discoverer.Discover(context.Background(), &Account{
					ID: 11, Platform: PlatformWindsurf, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "windsurf-key", "base_url": "https://windsurf.example.com"},
				})

				require.NoError(t, err)
				require.Equal(t, []string{"windsurf-new"}, models)
				require.Equal(t, "https://windsurf.example.com/v1/models", upstream.lastReq.URL.String())
				require.Equal(t, "Bearer windsurf-key", upstream.lastReq.Header.Get("Authorization"))
			},
		},
		{
			name: "opencode_go",
			run: func(t *testing.T) {
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"opencode-go-new"}]}`)),
				}}
				discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

				models, err := discoverer.Discover(context.Background(), &Account{
					ID: 12, Platform: PlatformOpenCodeGo, Type: AccountTypeAPIKey,
					Credentials: map[string]any{"api_key": "opencode-key"},
				})

				require.NoError(t, err)
				require.Equal(t, []string{"opencode-go-new"}, models)
				require.Equal(t, "https://opencode.ai/zen/go/v1/models", upstream.lastReq.URL.String())
				require.Equal(t, "Bearer opencode-key", upstream.lastReq.Header.Get("Authorization"))
			},
		},
		{
			name: "grok_oauth_requires_token_provider",
			run: func(t *testing.T) {
				_, err := (&UpstreamModelDiscoverer{httpUpstream: &httpUpstreamRecorder{}}).Discover(
					context.Background(),
					&Account{ID: 13, Platform: PlatformGrok, Type: AccountTypeOAuth},
				)
				require.Error(t, err)

				var syncErr *UpstreamModelSyncError
				require.True(t, errors.As(err, &syncErr))
				require.Equal(t, UpstreamModelSyncErrorConfiguration, syncErr.Kind)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, tt.run)
	}
}

func TestUpstreamModelDiscoverer_DomesticCompatibleProviders(t *testing.T) {
	tests := []struct {
		platform string
		baseURL  string
		wantURL  string
	}{
		{platform: PlatformMiniMax, baseURL: "https://gateway.example/minimax/v1", wantURL: "https://gateway.example/minimax/v1/models"},
		{platform: PlatformGLM, baseURL: "https://gateway.example/glm/v4", wantURL: "https://gateway.example/glm/v4/models"},
		{platform: PlatformZhipu, baseURL: "https://gateway.example/zhipu/v4", wantURL: "https://gateway.example/zhipu/v4/models"},
		{platform: PlatformKimi, baseURL: "https://gateway.example/kimi/v1", wantURL: "https://gateway.example/kimi/v1/models"},
		{platform: PlatformDeepSeek, baseURL: "https://gateway.example/deepseek", wantURL: "https://gateway.example/deepseek/v1/models"},
	}

	for _, tt := range tests {
		t.Run(tt.platform, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"provider-next"}]}`)),
			}}
			discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
			account := &Account{
				ID: 30, Platform: tt.platform, Type: AccountTypeAPIKey,
				Credentials: map[string]any{
					"api_key":         "provider-key",
					"base_url_openai": tt.baseURL,
				},
			}

			models, err := discoverer.Discover(context.Background(), account)

			require.NoError(t, err)
			require.Equal(t, []string{"provider-next"}, models)
			require.Equal(t, tt.wantURL, upstream.lastReq.URL.String())
			require.Equal(t, "Bearer provider-key", upstream.lastReq.Header.Get("Authorization"))
		})
	}
}

func TestUpstreamModelDiscoverer_CompatibleProvidersRejectDisallowedURLs(t *testing.T) {
	tests := []struct {
		name     string
		platform string
	}{
		{name: "windsurf", platform: PlatformWindsurf},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			discoverer := &UpstreamModelDiscoverer{
				httpUpstream: upstream,
				cfg: &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{
					Enabled:           true,
					UpstreamHosts:     []string{"allowed.example.com"},
					AllowPrivateHosts: false,
				}}},
			}
			account := &Account{
				ID: 21, Platform: tt.platform, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "provider-key", "base_url": "https://127.0.0.1:1"},
			}

			_, err := discoverer.Discover(context.Background(), account)

			require.Error(t, err)
			var syncErr *UpstreamModelSyncError
			require.True(t, errors.As(err, &syncErr))
			require.Equal(t, UpstreamModelSyncErrorConfiguration, syncErr.Kind)
			require.Nil(t, upstream.lastReq)
		})
	}
}

func TestUpstreamModelDiscoverer_CompatibleProvidersUseProxyAndHTTPUpstream(t *testing.T) {
	tests := []struct {
		name     string
		platform string
		body     string
		want     []string
	}{
		{name: "windsurf", platform: PlatformWindsurf, body: `{"data":[{"id":"windsurf-new"}]}`, want: []string{"windsurf-new"}},
		{name: "opencode", platform: PlatformOpenCodeGo, body: `{"data":[{"id":"opencode-new"}]}`, want: []string{"opencode-new"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
			}}
			cfg := upstreamModelSyncTestConfig()
			cfg.Security.URLAllowlist.AllowInsecureHTTP = true
			discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: cfg}
			proxyID := int64(31)
			account := &Account{
				ID: 22, Platform: tt.platform, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "provider-key", "base_url": "http://127.0.0.1:1"},
				ProxyID:     &proxyID,
				Proxy:       &Proxy{ID: proxyID, Protocol: "http", Host: "proxy.test", Port: 3128},
			}

			models, err := discoverer.Discover(context.Background(), account)

			require.NoError(t, err)
			require.Equal(t, tt.want, models)
			require.Equal(t, "http://127.0.0.1:1/v1/models", upstream.lastReq.URL.String())
			require.Equal(t, "Bearer provider-key", upstream.lastReq.Header.Get("Authorization"))
			require.Equal(t, "http://proxy.test:3128", upstream.lastProxyURL)
		})
	}
}

func TestUpstreamModelDiscoverer_CompatibleProvidersUseCommonBodyLimit(t *testing.T) {
	tests := []struct {
		name     string
		platform string
	}{
		{name: "windsurf", platform: PlatformWindsurf},
		{name: "opencode", platform: PlatformOpenCodeGo},
	}
	largeBody := strings.Repeat("x", int(config.DefaultModelsListReadMaxBytes)+1)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(largeBody)),
			}}
			cfg := upstreamModelSyncTestConfig()
			cfg.Security.URLAllowlist.AllowInsecureHTTP = true
			discoverer := &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: cfg}

			_, err := discoverer.Discover(context.Background(), &Account{
				ID: 23, Platform: tt.platform, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "provider-key", "base_url": "http://127.0.0.1:1"},
			})

			require.Error(t, err)
			var syncErr *UpstreamModelSyncError
			require.True(t, errors.As(err, &syncErr))
			require.Equal(t, UpstreamModelSyncErrorUpstream, syncErr.Kind)
			require.Contains(t, syncErr.SafeMessage(), "too large")
		})
	}
}

func TestExtractGrokUpstreamModelIDs(t *testing.T) {
	t.Parallel()

	models, err := extractGrokUpstreamModelIDs([]byte(`{"data":[{"id":"display-id","model":"grok-4.5"},{"modelId":"grok-build-0.1"},{"model_id":"grok-composer-2.5-fast"},{"name":"Grok Meta Display Name","_meta":{"model":"grok-meta"}},{"name":"grok-name"},{"id":"grok-safe","_meta":"not-an-object"}]}`))
	require.NoError(t, err)
	require.Equal(t, []string{"grok-4.5", "grok-build-0.1", "grok-composer-2.5-fast", "grok-meta", "grok-name", "grok-safe"}, models)
}

func TestBuildUpstreamModelsRequestsForAPIKeyAccounts(t *testing.T) {
	t.Parallel()

	svc := &UpstreamModelDiscoverer{cfg: upstreamModelSyncTestConfig()}
	ctx := context.Background()

	anthropicReq, err := svc.buildAnthropicUpstreamModelsRequest(ctx, &Account{
		Platform: PlatformAnthropic,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "anthropic-key",
			"base_url": "https://anthropic.example.com/v1",
		},
	})
	require.NoError(t, err)
	require.Equal(t, "https://anthropic.example.com/v1/models", anthropicReq.URL.String())
	require.Equal(t, "anthropic-key", anthropicReq.Header.Get("x-api-key"))
	require.Equal(t, "2023-06-01", anthropicReq.Header.Get("anthropic-version"))

	anthropicBearerReq, err := svc.buildAnthropicUpstreamModelsRequest(ctx, &Account{
		Platform: PlatformAnthropic,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "ollama-key",
			"base_url": "https://ollama.com",
		},
		Extra: map[string]any{
			"anthropic_apikey_auth_scheme": AnthropicAPIKeyAuthSchemeAuthorizationBearer,
		},
	})
	require.NoError(t, err)
	require.Equal(t, "https://ollama.com/v1/models", anthropicBearerReq.URL.String())
	require.Equal(t, "Bearer ollama-key", anthropicBearerReq.Header.Get("Authorization"))
	require.Empty(t, anthropicBearerReq.Header.Get("x-api-key"))
	require.Equal(t, "2023-06-01", anthropicBearerReq.Header.Get("anthropic-version"))

	openAIReq, err := svc.buildOpenAIUpstreamModelsRequest(ctx, &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "openai-key",
			"base_url": "https://openai.example.com",
		},
	})
	require.NoError(t, err)
	require.Equal(t, "https://openai.example.com/v1/models", openAIReq.URL.String())
	require.Equal(t, "Bearer openai-key", openAIReq.Header.Get("Authorization"))

	grokReq, err := svc.buildUpstreamModelsRequest(ctx, &Account{
		Platform: PlatformGrok,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "xai-key",
			"base_url": "https://xai.example.com/v1",
		},
	})
	require.NoError(t, err)
	require.Equal(t, "https://xai.example.com/v1/models", grokReq.URL.String())
	require.Equal(t, "Bearer xai-key", grokReq.Header.Get("Authorization"))

	geminiReq, err := svc.buildGeminiUpstreamModelsRequest(ctx, &Account{
		Platform: PlatformGemini,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "gemini-key",
			"base_url": "https://generativelanguage.googleapis.com/v1beta",
		},
	})
	require.NoError(t, err)
	require.Equal(t, "https://generativelanguage.googleapis.com/v1beta/models", geminiReq.URL.String())
	require.Equal(t, "gemini-key", geminiReq.Header.Get("x-goog-api-key"))

	antigravityReq, err := svc.buildAntigravityAPIKeyModelsRequest(ctx, &Account{
		Platform: PlatformAntigravity,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "antigravity-key",
			"base_url": "https://gateway.example.com/antigravity",
		},
	})
	require.NoError(t, err)
	require.Equal(t, "https://gateway.example.com/antigravity/v1/models", antigravityReq.URL.String())
	require.Equal(t, "antigravity-key", antigravityReq.Header.Get("x-api-key"))
}

// ByteDance upstream is Ark's video API, which has no documented model list
// endpoint; the sync deliberately probes the OpenAI-shaped list anyway so a
// relay that fronts Ark can answer it, and a bare Ark answers 404 verbatim.
func TestBuildUpstreamModelsRequestForByteDanceAccounts(t *testing.T) {
	t.Parallel()

	svc := &UpstreamModelDiscoverer{cfg: upstreamModelSyncTestConfig()}
	ctx := context.Background()

	defaultReq, err := svc.buildUpstreamModelsRequest(ctx, &Account{
		Platform:    PlatformByteDance,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "ark-key"},
	})
	require.NoError(t, err)
	require.Equal(t, http.MethodGet, defaultReq.Method)
	require.Equal(t, "https://ark.cn-beijing.volces.com/api/v3/models", defaultReq.URL.String())
	require.Equal(t, "Bearer ark-key", defaultReq.Header.Get("Authorization"))

	relayReq, err := svc.buildUpstreamModelsRequest(ctx, &Account{
		Platform: PlatformByteDance,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "relay-key",
			"base_url": "https://relay.example.com",
		},
	})
	require.NoError(t, err)
	require.Equal(t, "https://relay.example.com/v1/models", relayReq.URL.String())
	require.Equal(t, "Bearer relay-key", relayReq.Header.Get("Authorization"))

	_, err = svc.buildUpstreamModelsRequest(ctx, &Account{
		Platform:    PlatformByteDance,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{},
	})
	require.Error(t, err)
	var syncErr *UpstreamModelSyncError
	require.True(t, errors.As(err, &syncErr))
	require.Equal(t, UpstreamModelSyncErrorConfiguration, syncErr.Kind)
	require.Contains(t, syncErr.SafeMessage(), "No ByteDance API key is available")
}

func TestBuildUpstreamModelsRequestSupportsGrokOAuth(t *testing.T) {
	t.Parallel()

	svc := &UpstreamModelDiscoverer{
		cfg:               upstreamModelSyncTestConfig(),
		grokTokenProvider: NewGrokTokenProvider(nil, nil),
	}
	req, err := svc.buildUpstreamModelsRequest(context.Background(), grokOAuthModelSyncTestAccount(""))
	require.NoError(t, err)
	require.Equal(t, "https://cli-chat-proxy.grok.com/v1/models", req.URL.String())
	require.Equal(t, "Bearer oauth-access-token", req.Header.Get("Authorization"))
	require.Equal(t, grokCLIVersion, req.Header.Get("X-Grok-Client-Version"))
	require.Equal(t, "interactive", req.Header.Get("X-Grok-Client-Mode"))
	require.Equal(t, defaultGrokUpstreamUserAgent(), req.Header.Get("User-Agent"))
	require.Equal(t, "grok-user-id", req.Header.Get("X-UserID"))
	require.Equal(t, "grok-user@example.com", req.Header.Get("X-Email"))
	require.NotContains(t, req.Header.Get("Authorization"), "oauth-refresh-token")
}

func TestBuildUpstreamModelsRequestGrokOAuthRequiresTokenProvider(t *testing.T) {
	t.Parallel()

	svc := &UpstreamModelDiscoverer{cfg: upstreamModelSyncTestConfig()}
	_, err := svc.buildUpstreamModelsRequest(context.Background(), grokOAuthModelSyncTestAccount(""))
	require.Error(t, err)

	var syncErr *UpstreamModelSyncError
	require.True(t, errors.As(err, &syncErr))
	require.Equal(t, UpstreamModelSyncErrorConfiguration, syncErr.Kind)
	require.Contains(t, syncErr.SafeMessage(), "token provider")
}

func TestBuildAntigravityAPIKeyModelsRequestRejectsOfficialCloudCodeBase(t *testing.T) {
	t.Parallel()

	svc := &UpstreamModelDiscoverer{cfg: upstreamModelSyncTestConfig()}
	_, err := svc.buildAntigravityAPIKeyModelsRequest(context.Background(), &Account{
		Platform: PlatformAntigravity,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "antigravity-key",
			"base_url": "https://cloudcode-pa.googleapis.com",
		},
	})
	require.Error(t, err)

	var syncErr *UpstreamModelSyncError
	require.True(t, errors.As(err, &syncErr))
	require.Equal(t, UpstreamModelSyncErrorUnsupported, syncErr.Kind)
	require.Contains(t, syncErr.SafeMessage(), "compatible gateway")
}

func TestBuildAnthropicUpstreamModelsRequestRejectsBedrock(t *testing.T) {
	t.Parallel()

	svc := &UpstreamModelDiscoverer{cfg: upstreamModelSyncTestConfig()}
	_, err := svc.buildAnthropicUpstreamModelsRequest(context.Background(), &Account{
		Platform: PlatformAnthropic,
		Type:     AccountTypeBedrock,
	})
	require.Error(t, err)

	var syncErr *UpstreamModelSyncError
	require.True(t, errors.As(err, &syncErr))
	require.Equal(t, UpstreamModelSyncErrorUnsupported, syncErr.Kind)
}

func TestFetchUpstreamSupportedModelsParsesOpenAIResponse(t *testing.T) {
	t.Parallel()

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"},{"id":"gpt-5"},{"name":"o3"}]}`)),
	}}
	svc := &AccountTestService{
		modelDiscoverer: &UpstreamModelDiscoverer{
			httpUpstream: upstream,
			cfg:          upstreamModelSyncTestConfig(),
		},
	}

	models, err := svc.FetchUpstreamSupportedModels(context.Background(), &Account{
		ID:       7,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "openai-key",
			"base_url": "https://openai.example.com/v1",
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-5", "o3"}, models)
	require.Equal(t, "https://openai.example.com/v1/models", upstream.lastReq.URL.String())
	require.Equal(t, "Bearer openai-key", upstream.lastReq.Header.Get("Authorization"))
}

// Scenario: ID-only 模型列表从 Models.dev 补齐能力。
func TestSyncUpstreamModelCatalogEnrichesOpenCodeIDOnlyListAndPersistsSnapshot(t *testing.T) {
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"object":"list","data":[{"id":"x-preview-f-free","object":"model"}]}`)),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{
				"opencode": {
					"id": "opencode",
					"name": "OpenCode Zen",
					"api": "https://opencode.ai/zen/v1",
					"models": {
						"x-preview-f-free": {
							"id": "x-preview-f-free",
							"name": "Ox Alpha Free (Unlimited)",
							"description": "Stealth reasoning model for coding, agentic tasks, and tool use",
							"reasoning": true,
							"reasoning_options": [{"type":"effort","values":["low","high","max"]}],
							"modalities": {"input":["text","image","video"],"output":["text"]},
							"limit": {"context":1000000,"output":131072}
						}
					}
				}
			}`)),
		},
	}}
	repo := &upstreamModelMetadataRepoStub{}
	svc := &AccountTestService{
		accountRepo:  repo,
		httpUpstream: upstream,
		cfg:          upstreamModelSyncTestConfig(),
	}
	account := &Account{
		ID:       91,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":                 "opencode-key",
			"base_url":                "https://opencode.ai/zen/v1",
			"header_override_enabled": true,
			"header_overrides": map[string]any{
				"X-Custom-Account-Header": "account-secret",
			},
		},
	}

	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"x-preview-f-free"}, catalog.Models)
	require.Len(t, upstream.requests, 2)
	require.Equal(t, "https://opencode.ai/zen/v1/models", upstream.requests[0].URL.String())
	require.Equal(t, []string{"account-secret"}, headerValuesEqualFold(upstream.requests[0].Header, "X-Custom-Account-Header"))
	require.Equal(t, modelsDevRegistryURL, upstream.requests[1].URL.String())
	require.Empty(t, upstream.requests[1].Header.Get("Authorization"))
	require.Empty(t, upstream.requests[1].Header.Get("x-api-key"))
	require.Empty(t, headerValuesEqualFold(upstream.requests[1].Header, "X-Custom-Account-Header"))

	metadata := catalog.Metadata["x-preview-f-free"]
	require.Equal(t, "Ox Alpha Free (Unlimited)", metadata.DisplayName)
	require.NotNil(t, metadata.Reasoning)
	require.True(t, *metadata.Reasoning)
	require.Equal(t, []string{"low", "high", "max"}, metadata.SupportedReasoningLevels)
	require.Equal(t, []string{"text", "image"}, metadata.InputModalities)
	require.Equal(t, int64(1_000_000), metadata.ContextWindow)
	require.Equal(t, int64(131_072), metadata.MaxOutputTokens)
	require.Equal(t, int64(91), repo.accountID)

	rawSnapshot, ok := repo.updates[UpstreamModelMetadataExtraKey]
	require.True(t, ok)
	encoded, err := json.Marshal(rawSnapshot)
	require.NoError(t, err)
	var snapshot UpstreamModelMetadataSnapshot
	require.NoError(t, json.Unmarshal(encoded, &snapshot))
	require.Equal(t, "models.dev", snapshot.Source)
	require.Equal(t, metadata, snapshot.Models["x-preview-f-free"])
}

// Scenario: 不提供 /models 的兼容上游使用管理员已配置模型继续同步能力。
func TestSyncUpstreamModelCatalogUsesConfiguredModelsWhenListEndpointUnsupported(t *testing.T) {
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"not found"}`)),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{
				"configured-provider": {
					"id": "configured-provider",
					"name": "Configured Provider",
					"api": "https://provider.example/v1",
					"models": {
						"glm-5.3": {
							"id": "glm-5.3",
							"name": "GLM-5.3",
							"reasoning": true,
							"reasoning_options": [{"type":"effort","values":["low","medium","high"]}],
							"modalities": {"input":["text"],"output":["text"]},
							"limit": {"context":1000000,"output":131072}
						}
					}
				}
			}`)),
		},
	}}
	repo := &upstreamModelMetadataRepoStub{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
	account := &Account{
		ID: 97, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "key",
			"base_url": "https://provider.example/v1",
			"model_mapping": map[string]any{
				"public-glm": "glm-5.3",
				"duplicate":  "glm-5.3",
				"wildcard":   "glm-*",
				"empty":      "",
			},
		},
	}

	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"glm-5.3"}, catalog.Models)
	require.Empty(t, catalog.Warnings)
	require.Len(t, upstream.requests, 2)
	require.Equal(t, "https://provider.example/v1/models", upstream.requests[0].URL.String())
	require.Equal(t, modelsDevRegistryURL, upstream.requests[1].URL.String())
	metadata := catalog.Metadata["glm-5.3"]
	require.Equal(t, []string{"low", "medium", "high"}, metadata.SupportedReasoningLevels)
	require.Equal(t, []string{"text"}, metadata.InputModalities)
	require.Equal(t, int64(1_000_000), metadata.ContextWindow)
	require.NotNil(t, repo.updates)
}

func TestSyncUpstreamModelCatalogDoesNotUseConfiguredModelsForRealUpstreamFailures(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
	}{
		{name: "unauthorized", statusCode: http.StatusUnauthorized},
		{name: "rate limited", statusCode: http.StatusTooManyRequests},
		{name: "server error", statusCode: http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: tt.statusCode,
				Body:       io.NopCloser(strings.NewReader(`{"error":"failed"}`)),
			}}
			svc := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

			_, err := svc.SyncUpstreamModelCatalog(context.Background(), &Account{
				ID: 98, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Credentials: map[string]any{
					"api_key":       "key",
					"base_url":      "https://provider.example/v1",
					"model_mapping": map[string]any{"public-glm": "glm-5.3"},
				},
			})
			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			require.Equal(t, tt.statusCode, upstreamModelSyncStatusCode(err))
		})
	}
}

func TestSyncUpstreamModelCatalogRequiresConfiguredModelsForUnsupportedListEndpoint(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusMethodNotAllowed,
		Body:       io.NopCloser(strings.NewReader(`{"error":"method not allowed"}`)),
	}}
	svc := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	_, err := svc.SyncUpstreamModelCatalog(context.Background(), &Account{
		ID: 99, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "key", "base_url": "https://provider.example/v1"},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusMethodNotAllowed, upstreamModelSyncStatusCode(err))
	require.Len(t, upstream.requests, 1)
}

// Scenario: 完整上游模型清单优先保存能力。
func TestSyncUpstreamModelCatalogPrefersDirectUpstreamMetadata(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"models":[{
			"slug":"custom-thinking-model",
			"display_name":"Upstream Display",
			"description":"Upstream description",
			"default_reasoning_level":"high",
			"supported_reasoning_levels":[{"effort":"low"},{"effort":"high"},{"effort":"ultra"}],
			"input_modalities":["text","image"],
			"context_window":256000
		}]}`)),
	}}
	repo := &upstreamModelMetadataRepoStub{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), &Account{
		ID: 92, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "key", "base_url": "https://provider.example/v1"},
	})
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1, "complete upstream metadata must not be replaced by a registry fetch")
	metadata := catalog.Metadata["custom-thinking-model"]
	require.Equal(t, "Upstream Display", metadata.DisplayName)
	require.Equal(t, "high", metadata.DefaultReasoningLevel)
	require.Equal(t, []string{"low", "high", "ultra"}, metadata.SupportedReasoningLevels)
	require.Equal(t, []string{"text", "image"}, metadata.InputModalities)
	require.Equal(t, int64(256_000), metadata.ContextWindow)
}

// Scenario: 上游 /models 增删型号后，正式同步用最新清单替换能力快照。
func TestSyncUpstreamModelCatalogReplacesSnapshotWhenUpstreamModelsChange(t *testing.T) {
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"data":[
				{"id":"old-model","reasoning":false,"input_modalities":["text"],"context_window":128000},
				{"id":"kept-model","reasoning":false,"input_modalities":["text"],"context_window":128000}
			]}`)),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"data":[
				{"id":"kept-model","reasoning":false,"input_modalities":["text"],"context_window":128000},
				{"id":"new-model","reasoning":false,"input_modalities":["text"],"context_window":256000}
			]}`)),
		},
	}}
	repo := &upstreamModelMetadataRepoStub{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
	account := &Account{
		ID: 101, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "key",
			"base_url": "https://provider.example/v1",
		},
	}

	first, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"kept-model", "old-model"}, first.Models)

	second, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"kept-model", "new-model"}, second.Models)
	require.NotContains(t, second.Metadata, "old-model")
	require.Contains(t, second.Metadata, "new-model")

	encoded, err := json.Marshal(repo.updates[UpstreamModelMetadataExtraKey])
	require.NoError(t, err)
	var snapshot UpstreamModelMetadataSnapshot
	require.NoError(t, json.Unmarshal(encoded, &snapshot))
	require.NotContains(t, snapshot.Models, "old-model")
	require.Contains(t, snapshot.Models, "new-model")
}

// Scenario: 上游明确声明无推理能力时保存 false。
func TestSyncUpstreamModelCatalogPersistsExplicitNonReasoningCapability(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"models":[{
			"id":"company-coding-model",
			"display_name":"Company Coding Model",
			"reasoning":false,
			"input_modalities":["text"],
			"context_window":64000
		}]}`)),
	}}
	repo := &upstreamModelMetadataRepoStub{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), &Account{
		ID: 94, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "key", "base_url": "https://provider.example/v1"},
	})
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	metadata := catalog.Metadata["company-coding-model"]
	require.NotNil(t, metadata.Reasoning)
	require.False(t, *metadata.Reasoning)
	require.Empty(t, metadata.SupportedReasoningLevels)
	require.Equal(t, []string{"text"}, metadata.InputModalities)
	require.Equal(t, int64(64_000), metadata.ContextWindow)
	require.NotNil(t, repo.updates)
}

func TestSyncUpstreamModelCatalogClassifiesSnapshotPersistenceFailureAsInternal(t *testing.T) {
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"models":[{
			"id":"company-coding-model",
			"reasoning":false,
			"input_modalities":["text"],
			"context_window":64000
		}]}`)),
	}}
	repo := &upstreamModelMetadataRepoStub{err: errors.New("database unavailable")}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	_, err := svc.SyncUpstreamModelCatalog(context.Background(), &Account{
		ID: 95, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "key", "base_url": "https://provider.example/v1"},
	})
	require.Error(t, err)
	var syncErr *UpstreamModelSyncError
	require.ErrorAs(t, err, &syncErr)
	require.Equal(t, UpstreamModelSyncErrorInternal, syncErr.Kind)
}

// Scenario: 元数据源失败时保留已有快照。
func TestSyncUpstreamModelCatalogDoesNotOverwriteSnapshotWhenRegistryFails(t *testing.T) {
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"x-preview-f-free"}]}`))},
		{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(`{"error":"unavailable"}`))},
	}}
	repo := &upstreamModelMetadataRepoStub{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), &Account{
		ID: 93, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "key", "base_url": "https://opencode.ai/zen/v1"},
		Extra: map[string]any{UpstreamModelMetadataExtraKey: map[string]any{
			"source": "models.dev", "models": map[string]any{"x-preview-f-free": map[string]any{"reasoning": true}},
		}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"x-preview-f-free"}, catalog.Models)
	require.Empty(t, catalog.Metadata)
	require.Equal(t, []UpstreamModelSyncWarning{{
		Code:    UpstreamModelMetadataIncompleteCode,
		Message: "Model IDs were synced, but capability metadata is incomplete.",
	}}, catalog.Warnings)
	require.Nil(t, repo.updates, "a failed metadata enrichment must not erase a previously saved snapshot")
}

func TestSyncUpstreamModelCatalogDoesNotPersistPartialMetadataWhenRegistryFails(t *testing.T) {
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"models":[{
			"id":"partially-described-model",
			"display_name":"Partial Model"
		}]}`))},
		{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(`{"error":"unavailable"}`))},
	}}
	repo := &upstreamModelMetadataRepoStub{}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), &Account{
		ID: 96, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "key", "base_url": "https://provider.example/v1"},
		Extra: map[string]any{UpstreamModelMetadataExtraKey: map[string]any{
			"source": "upstream", "models": map[string]any{"partially-described-model": map[string]any{
				"reasoning": true, "supported_reasoning_levels": []any{"low", "high"},
			}},
		}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"partially-described-model"}, catalog.Models)
	require.Equal(t, "Partial Model", catalog.Metadata["partially-described-model"].DisplayName)
	require.Equal(t, UpstreamModelMetadataIncompleteCode, catalog.Warnings[0].Code)
	require.Nil(t, repo.updates, "partial metadata must not replace a more complete persisted snapshot")
}

func TestFetchUpstreamSupportedModelsUsesConfiguredBodyLimit(t *testing.T) {
	t.Parallel()

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`)),
	}}
	cfg := upstreamModelSyncTestConfig()
	cfg.Gateway.ModelsListReadMaxBytes = 8
	svc := &AccountTestService{modelDiscoverer: &UpstreamModelDiscoverer{httpUpstream: upstream, cfg: cfg}}

	_, err := svc.FetchUpstreamSupportedModels(context.Background(), &Account{
		ID:       7,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "openai-key",
			"base_url": "https://openai.example.com/v1",
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "response exceeds 8 bytes")
}

// Scenario: ollama.com 账号的模型 registry 元数据能匹配到 models.dev 的
// ollama-cloud provider（实测 provider ID 为 `ollama-cloud`，非 "ollama"）。
// registry 带 api 字段（当前真实形态 https://ollama.com/v1）时走 API-URL
// 匹配；api 字段缺失（registry 形态漂移）时 known-host 兜底仍命中；
// 反代 host 不继承官方 provider，避免跨厂商错误归因。
func TestMatchModelsDevProviderOllamaCloud(t *testing.T) {
	t.Parallel()

	newRegistry := func(withAPI bool) map[string]modelsDevProvider {
		provider := modelsDevProvider{
			ID:   "ollama-cloud",
			Name: "Ollama Cloud",
			Models: map[string]modelsDevModel{
				"gpt-oss:120b": {ID: "gpt-oss:120b", Name: "GPT-OSS 120B"},
			},
		}
		if withAPI {
			provider.API = "https://ollama.com/v1"
		}
		return map[string]modelsDevProvider{"ollama-cloud": provider}
	}

	// registry 带 api 字段：API-URL 匹配直接命中。
	for _, baseURL := range []string{
		"https://ollama.com/v1",
		"https://ollama.com",
	} {
		provider, ok := matchModelsDevProvider(newRegistry(true), baseURL)
		require.True(t, ok, baseURL)
		require.Equal(t, "ollama-cloud", provider.ID, baseURL)
		require.Contains(t, provider.Models, "gpt-oss:120b", baseURL)
	}

	// registry api 字段缺失（形态漂移）：known-host 兜底命中官方 host。
	provider, ok := matchModelsDevProvider(newRegistry(false), "https://ollama.com/v1")
	require.True(t, ok)
	require.Equal(t, "ollama-cloud", provider.ID)
	require.Contains(t, provider.Models, "gpt-oss:120b")

	// 反代/自定义 host 不命中：同前缀名字不得跨厂商归因到 ollama-cloud。
	_, ok = matchModelsDevProvider(newRegistry(true), "https://relay.example.com/v1")
	require.False(t, ok, "custom hosts must not inherit the official ollama-cloud provider by name")
}

func TestFetchUpstreamSupportedModelsParsesGrokAPIKeyResponse(t *testing.T) {
	t.Parallel()

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"grok-4.5"},{"id":"grok-4.5"},{"id":"grok-imagine"}]}`)),
	}}
	svc := &AccountTestService{
		modelDiscoverer: &UpstreamModelDiscoverer{
			httpUpstream: upstream,
			cfg:          upstreamModelSyncTestConfig(),
		},
	}

	models, err := svc.FetchUpstreamSupportedModels(context.Background(), &Account{
		ID:       9,
		Platform: PlatformGrok,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "xai-key",
			"base_url": "https://xai.example.com/v1",
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"grok-4.5", "grok-imagine"}, models)
	require.Equal(t, "https://xai.example.com/v1/models", upstream.lastReq.URL.String())
	require.Equal(t, "Bearer xai-key", upstream.lastReq.Header.Get("Authorization"))
}

func TestFetchUpstreamSupportedModelsParsesGrokOAuthResponse(t *testing.T) {
	t.Parallel()

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[{"model":"grok-4.5"},{"model":"grok-4.5"},{"modelId":"grok-build-0.1"}]}`)),
	}}
	svc := &AccountTestService{
		modelDiscoverer: &UpstreamModelDiscoverer{
			httpUpstream:      upstream,
			cfg:               upstreamModelSyncTestConfig(),
			grokTokenProvider: NewGrokTokenProvider(nil, nil),
		},
	}

	models, err := svc.FetchUpstreamSupportedModels(context.Background(), grokOAuthModelSyncTestAccount(""))
	require.NoError(t, err)
	require.Equal(t, []string{"grok-4.5", "grok-build-0.1"}, models)
	require.Equal(t, "https://cli-chat-proxy.grok.com/v1/models", upstream.lastReq.URL.String())
	require.Equal(t, "Bearer oauth-access-token", upstream.lastReq.Header.Get("Authorization"))
	require.Equal(t, grokCLIVersion, upstream.lastReq.Header.Get("X-Grok-Client-Version"))
	require.Equal(t, "interactive", upstream.lastReq.Header.Get("X-Grok-Client-Mode"))
	require.Equal(t, "grok-user-id", upstream.lastReq.Header.Get("X-UserID"))
	require.Equal(t, "grok-user@example.com", upstream.lastReq.Header.Get("X-Email"))
}

func TestBuildUpstreamModelsRequestGrokOAuthDoesNotSendIdentityToCustomBase(t *testing.T) {
	t.Parallel()

	svc := &UpstreamModelDiscoverer{
		cfg:               upstreamModelSyncTestConfig(),
		grokTokenProvider: NewGrokTokenProvider(nil, nil),
	}
	req, err := svc.buildUpstreamModelsRequest(context.Background(), grokOAuthModelSyncTestAccount("https://relay.example/v1"))
	require.NoError(t, err)
	require.Equal(t, "https://relay.example/v1/models", req.URL.String())
	require.Empty(t, req.Header.Get("X-UserID"))
	require.Empty(t, req.Header.Get("X-Email"))
}

func TestFetchUpstreamSupportedModelsDoesNotExposeUpstreamBody(t *testing.T) {
	t.Parallel()

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":"SECRET_TOKEN should not be exposed"}`)),
	}}
	svc := &AccountTestService{
		modelDiscoverer: &UpstreamModelDiscoverer{
			httpUpstream: upstream,
			cfg:          upstreamModelSyncTestConfig(),
		},
	}

	_, err := svc.FetchUpstreamSupportedModels(context.Background(), &Account{
		ID:       8,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "openai-key",
			"base_url": "https://openai.example.com/v1",
		},
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "SECRET_TOKEN")

	var syncErr *UpstreamModelSyncError
	require.True(t, errors.As(err, &syncErr))
	require.Equal(t, UpstreamModelSyncErrorUpstream, syncErr.Kind)
	require.NotContains(t, syncErr.SafeMessage(), "SECRET_TOKEN")
	require.Contains(t, syncErr.SafeMessage(), "HTTP 502")
}

func clineModelSyncResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// clineModelSyncAccount 只带 api_key：端点来自 provider profile（官方主机）。
func clineModelSyncAccount(id int64) *Account {
	return &Account{ID: id, Platform: PlatformCline, Type: AccountTypeAPIKey, Concurrency: 1,
		Credentials: map[string]any{"api_key": "cline_test_key", "api_protocol": APIProtocolAdaptive}}
}

const clineModelSyncListBody = `{"object":"list","data":[{"id":"z-ai/glm-5"},{"id":"anthropic/claude-sonnet-4-6"},{"id":"cline-free/nemotron"}]}`

// Scenario: 官方主机的 Cline 账号同步时补上 recommended-models 的 ClinePass 与免费模型（#8016）。
func TestFetchUpstreamSupportedModelsAddsClineRecommendedModels(t *testing.T) {
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		clineModelSyncResponse(http.StatusOK, clineModelSyncListBody),
		clineModelSyncResponse(http.StatusOK, `{
			"recommended":[{"id":"openai/recommended-only","name":"x"}],
			"free":[{"id":"cline-free/nemotron","name":"cline-free/nemotron"},{"id":"nvidia/nemotron-free","name":"Nemotron Free"}],
			"clinePass":[{"id":"cline-pass/glm-5.3-flash","name":"GLM"},{"id":"cline-pass/kimi-k3","name":"Kimi"},{"id":" "}],
			"clineCloud":[]}`),
	}}
	svc := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

	models, err := svc.FetchUpstreamSupportedModels(context.Background(), clineModelSyncAccount(81))
	require.NoError(t, err)
	require.Equal(t, []string{
		"anthropic/claude-sonnet-4-6",
		"cline-free/nemotron",
		"cline-pass/glm-5.3-flash",
		"cline-pass/kimi-k3",
		"nvidia/nemotron-free",
		"z-ai/glm-5",
	}, models)
	require.Len(t, upstream.requests, 2)
	require.Equal(t, "https://api.cline.bot/api/v1/models", upstream.requests[0].URL.String())
	require.Equal(t, clineRecommendedModelsURL, upstream.requests[1].URL.String())
	require.Equal(t, http.MethodGet, upstream.requests[1].Method)
	require.Equal(t, "Bearer cline_test_key", upstream.requests[1].Header.Get("Authorization"))
}

// Scenario: recommended-models 失败或返回坏数据时，同步结果与 /models 一致且不报错。
func TestFetchUpstreamSupportedModelsIgnoresClineRecommendedFailures(t *testing.T) {
	want := []string{"anthropic/claude-sonnet-4-6", "cline-free/nemotron", "z-ai/glm-5"}
	for name, resp := range map[string]*http.Response{
		"http 500":    clineModelSyncResponse(http.StatusInternalServerError, `{"clinePass":[{"id":"cline-pass/x"}]}`),
		"malformed":   clineModelSyncResponse(http.StatusOK, `<html>bad gateway</html>`),
		"wrong shape": clineModelSyncResponse(http.StatusOK, `{"clinePass":"cline-pass/x"}`),
	} {
		t.Run(name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				clineModelSyncResponse(http.StatusOK, clineModelSyncListBody), resp,
			}}
			svc := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

			models, err := svc.FetchUpstreamSupportedModels(context.Background(), clineModelSyncAccount(82))
			require.NoError(t, err)
			require.Equal(t, want, models)
			require.Len(t, upstream.requests, 2)
		})
	}
}

// Scenario: 自定义中转的 Cline 账号与其他平台账号（即使指向 Cline 主机）不发补充请求。
func TestFetchUpstreamSupportedModelsSkipsClineRecommendedOutsideOfficialCline(t *testing.T) {
	relay := clineModelSyncAccount(83)
	relay.Credentials["base_url"] = "https://relay.example.com/api/v1"
	openAI := &Account{ID: 84, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "openai-key", "base_url": "https://api.cline.bot/api/v1",
	}}
	for name, account := range map[string]*Account{"custom cline base": relay, "non-cline platform": openAI} {
		t.Run(name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				clineModelSyncResponse(http.StatusOK, clineModelSyncListBody),
				clineModelSyncResponse(http.StatusOK, `{"clinePass":[{"id":"cline-pass/glm-5.3-flash"}]}`),
			}}
			svc := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}

			models, err := svc.FetchUpstreamSupportedModels(context.Background(), account)
			require.NoError(t, err)
			require.Equal(t, []string{"anthropic/claude-sonnet-4-6", "cline-free/nemotron", "z-ai/glm-5"}, models)
			require.Len(t, upstream.requests, 1)
		})
	}
}
