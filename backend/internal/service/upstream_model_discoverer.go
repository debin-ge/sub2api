package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/geminicli"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"
)

// ModelDiscoverer fetches the live model catalog available to an account.
type ModelDiscoverer interface {
	Discover(ctx context.Context, account *Account) ([]string, error)
}

// UpstreamModelDiscoverer discovers account-scoped models from live provider APIs.
type UpstreamModelDiscoverer struct {
	accountRepo               AccountRepository
	geminiTokenProvider       *GeminiTokenProvider
	claudeTokenProvider       *ClaudeTokenProvider
	openaiTokenProvider       *OpenAITokenProvider
	grokTokenProvider         *GrokTokenProvider
	antigravityGatewayService *AntigravityGatewayService
	httpUpstream              HTTPUpstream
	cfg                       *config.Config
	tlsFPProfileService       *TLSFingerprintProfileService
}

// NewUpstreamModelDiscoverer creates a reusable live upstream model discoverer.
func NewUpstreamModelDiscoverer(
	accountRepo AccountRepository,
	geminiTokenProvider *GeminiTokenProvider,
	claudeTokenProvider *ClaudeTokenProvider,
	openaiTokenProvider *OpenAITokenProvider,
	grokTokenProvider *GrokTokenProvider,
	antigravityGatewayService *AntigravityGatewayService,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
	tlsFPProfileService *TLSFingerprintProfileService,
) *UpstreamModelDiscoverer {
	return &UpstreamModelDiscoverer{
		accountRepo:               accountRepo,
		geminiTokenProvider:       geminiTokenProvider,
		claudeTokenProvider:       claudeTokenProvider,
		openaiTokenProvider:       openaiTokenProvider,
		grokTokenProvider:         grokTokenProvider,
		antigravityGatewayService: antigravityGatewayService,
		httpUpstream:              httpUpstream,
		cfg:                       cfg,
		tlsFPProfileService:       tlsFPProfileService,
	}
}

// UpstreamModelSyncErrorKind classifies model sync failures for safe HTTP mapping.
type UpstreamModelSyncErrorKind string

const (
	// UpstreamModelSyncErrorConfiguration means the account or server configuration cannot perform the sync.
	UpstreamModelSyncErrorConfiguration UpstreamModelSyncErrorKind = "configuration"
	// UpstreamModelSyncErrorUnsupported means the account format is intentionally unsupported for live model sync.
	UpstreamModelSyncErrorUnsupported UpstreamModelSyncErrorKind = "unsupported"
	// UpstreamModelSyncErrorUpstream means the configured upstream failed or returned an unusable response.
	UpstreamModelSyncErrorUpstream UpstreamModelSyncErrorKind = "upstream"
	// UpstreamModelSyncErrorInternal means persistence failed after a valid upstream response.
	UpstreamModelSyncErrorInternal UpstreamModelSyncErrorKind = "internal"
)

// UpstreamModelSyncError keeps internal failure details wrapped while exposing a safe client message.
type UpstreamModelSyncError struct {
	Kind       UpstreamModelSyncErrorKind
	Message    string
	StatusCode int
	Err        error
}

func (e *UpstreamModelSyncError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

func (e *UpstreamModelSyncError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// SafeMessage returns the sanitized message that can be sent to API clients.
func (e *UpstreamModelSyncError) SafeMessage() string {
	if e == nil || strings.TrimSpace(e.Message) == "" {
		return "Failed to sync upstream models"
	}
	return e.Message
}

func newUpstreamModelSyncConfigError(message string, err error) error {
	return &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorConfiguration, Message: message, Err: err}
}

func newUpstreamModelSyncUnsupportedError(message string, err error) error {
	return &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUnsupported, Message: message, Err: err}
}

func newUpstreamModelSyncUpstreamError(message string, err error) error {
	return &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, Message: message, Err: err}
}

func newUpstreamModelSyncInternalError(message string, err error) error {
	return &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorInternal, Message: message, Err: err}
}

// Discover fetches the live model list from the account's upstream API format.
func (d *UpstreamModelDiscoverer) Discover(ctx context.Context, account *Account) ([]string, error) {
	models, _, err := d.DiscoverWithBody(ctx, account)
	return models, err
}

// DiscoverWithBody returns the validated raw response alongside model IDs so
// capability metadata can be extracted without creating a second HTTP path.
func (d *UpstreamModelDiscoverer) DiscoverWithBody(ctx context.Context, account *Account) ([]string, []byte, error) {
	models, body, _, err := d.DiscoverWithRequest(ctx, account)
	return models, body, err
}

// DiscoverWithRequest also returns the model-list request (nil when none was
// sent) so callers can scope per-endpoint observations such as the Grok catalog.
func (d *UpstreamModelDiscoverer) DiscoverWithRequest(ctx context.Context, account *Account) ([]string, []byte, *http.Request, error) {
	if d == nil || account == nil {
		return nil, nil, nil, newUpstreamModelSyncConfigError("Account model discoverer is not configured", nil)
	}
	switch account.Platform {
	case PlatformAntigravity:
		switch account.Type {
		case AccountTypeOAuth:
			models, err := d.fetchAntigravityOAuthUpstreamModels(ctx, account)
			return models, nil, nil, err
		case AccountTypeAPIKey, AccountTypeUpstream:
			// Compatible static-key accounts use the configured HTTP upstream below.
		default:
			return nil, nil, nil, newUpstreamModelSyncUnsupportedError(
				fmt.Sprintf("Unsupported Antigravity account type for upstream model sync: %s", account.Type), nil,
			)
		}
	}
	if d.httpUpstream == nil {
		return nil, nil, nil, newUpstreamModelSyncConfigError("Upstream HTTP client is not configured", nil)
	}
	req, err := d.buildUpstreamModelsRequest(ctx, account)
	if err != nil {
		return nil, nil, nil, err
	}
	req = req.WithContext(WithHTTPUpstreamModelDiscovery(req.Context()))

	proxyURL := upstreamModelsProxyURL(account)
	resp, err := d.doUpstreamModelsRequest(req, proxyURL, account)
	if err != nil {
		return nil, nil, req, newUpstreamModelSyncUpstreamError("Failed to request upstream model list", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyLimit := resolveModelsListReadLimit(d.cfg)
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil {
		return nil, nil, req, newUpstreamModelSyncUpstreamError("Failed to read upstream model list", err)
	}
	if int64(len(body)) > bodyLimit {
		return nil, nil, req, newUpstreamModelSyncUpstreamError("Upstream model list response is too large", fmt.Errorf("response exceeds %d bytes", bodyLimit))
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, nil, req, &UpstreamModelSyncError{
			Kind: UpstreamModelSyncErrorUpstream, Message: fmt.Sprintf("Upstream model list request failed with HTTP %d", resp.StatusCode),
			StatusCode: resp.StatusCode, Err: fmt.Errorf("upstream model list returned HTTP %d", resp.StatusCode),
		}
	}

	models, err := parseDiscoveredUpstreamModelIDs(account.Platform, body)
	if errors.Is(err, errGrokCatalogEmpty) {
		return nil, nil, req, newUpstreamModelSyncUpstreamError("Upstream returned no supported models", err)
	}
	if err != nil {
		return nil, nil, req, newUpstreamModelSyncUpstreamError("Upstream model list response was not valid JSON", err)
	}
	if len(models) == 0 {
		return nil, nil, req, newUpstreamModelSyncUpstreamError("Upstream returned no supported models", nil)
	}

	return models, body, req, nil
}

func (d *UpstreamModelDiscoverer) buildUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	switch {
	case account.Platform == PlatformWindsurf:
		return d.buildWindsurfUpstreamModelsRequest(ctx, account)
	case account.Platform == PlatformByteDance:
		return d.buildByteDanceUpstreamModelsRequest(ctx, account)
	case account.Platform == PlatformRunware:
		return d.buildRunwareUpstreamModelsRequest(ctx, account)
	case account.Platform == PlatformWaveSpeed:
		return d.buildWaveSpeedUpstreamModelsRequest(ctx, account)
	case account.Platform == PlatformFal:
		// fal 的模型搜索属于 Platform API，Model API key 调不到；端点 ID 以模型页为准。
		return nil, newUpstreamModelSyncUnsupportedError("fal.ai has no model list endpoint for upstream model sync", nil)
	case account.Platform == PlatformAntigravity && account.Type == AccountTypeUpstream:
		return d.buildAntigravityUpstreamModelsRequest(ctx, account)
	case account.Platform == PlatformAntigravity:
		return d.buildAntigravityAPIKeyModelsRequest(ctx, account)
	case account.IsGrok():
		return d.buildGrokUpstreamModelsRequest(ctx, account)
	case account.IsCNProvider():
		// kimi/zhipu/deepseek（含本地 glm 别名）复用 OpenAI /v1/models，按 account_mode 选默认 base。
		return d.buildCNProviderUpstreamModelsRequest(ctx, account)
	case account.IsOpenCodeGo():
		// OpenCode Go/Zen 按 account_mode 选默认 base，复用 OpenAI 协议族 apiKey/baseURL 解析。
		return d.buildOpenCodeUpstreamModelsRequest(ctx, account)
	case providerSupportsLiveModelDiscovery(account.Platform):
		return d.buildDomesticCompatibleUpstreamModelsRequest(ctx, account)
	case account.IsOpenAI():
		return d.buildOpenAIUpstreamModelsRequest(ctx, account)
	case account.IsGemini():
		return d.buildGeminiUpstreamModelsRequest(ctx, account)
	case account.IsAnthropic():
		return d.buildAnthropicUpstreamModelsRequest(ctx, account)
	default:
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported platform for upstream model sync: %s", account.Platform), nil,
		)
	}
}

func (d *UpstreamModelDiscoverer) buildGrokUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account == nil {
		return nil, newUpstreamModelSyncConfigError("Account is required", nil)
	}

	var (
		authToken         string
		normalizedBaseURL string
		isOAuth           = account.IsGrokOAuth()
	)
	switch account.Type {
	case AccountTypeAPIKey:
		authToken = strings.TrimSpace(account.GetCredential("api_key"))
		if authToken == "" {
			return nil, newUpstreamModelSyncConfigError("No Grok API key is available", nil)
		}

		baseURL := strings.TrimSpace(account.GetCredential("base_url"))
		if baseURL == "" {
			baseURL = "https://api.x.ai"
		}
		validatedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid Grok base URL", err)
		}
		normalizedBaseURL = validatedBaseURL
	case AccountTypeOAuth:
		if d.grokTokenProvider == nil {
			return nil, newUpstreamModelSyncConfigError("Grok token provider is not configured", nil)
		}
		accessToken, err := d.grokTokenProvider.GetAccessTokenForManualTest(ctx, account)
		if err != nil {
			return nil, newUpstreamModelSyncUpstreamError("Failed to get Grok access token", err)
		}
		authToken = strings.TrimSpace(accessToken)
		if authToken == "" {
			return nil, newUpstreamModelSyncConfigError("No Grok access token is available", nil)
		}

		validator, err := grokBaseURLValidator(account, d.cfg)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid Grok base URL", err)
		}
		validatedBaseURL, err := validator(account.GetGrokBaseURL())
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid Grok base URL", err)
		}
		normalizedBaseURL = validatedBaseURL
	default:
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Grok account type for upstream model sync: %s", account.Type), nil,
		)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildOpenAIModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Grok model list URL", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+authToken)
	if isOAuth {
		applyGrokCLIHeaders(req.Header)
		if isGrokCLIProxyTarget(req.URL.String()) {
			if userID := strings.TrimSpace(account.GetCredential("sub")); userID != "" {
				req.Header.Set("X-UserID", userID)
			}
			if email := strings.TrimSpace(account.GetCredential("email")); email != "" {
				req.Header.Set("X-Email", email)
			}
		}
	}
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func (d *UpstreamModelDiscoverer) buildCNProviderUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account == nil || account.Type != AccountTypeAPIKey || !account.IsCNProvider() {
		return nil, newUpstreamModelSyncUnsupportedError("Unsupported CN provider account for upstream model sync", nil)
	}
	apiKey := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return nil, newUpstreamModelSyncConfigError("No compatible provider API key is available", nil)
	}
	baseURL := account.GetOpenAIFormatBaseURL()
	if strings.TrimSpace(baseURL) == "" {
		return nil, newUpstreamModelSyncConfigError("Compatible provider base URL is empty", nil)
	}
	validatedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid compatible provider model list URL", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildOpenAIModelsURL(validatedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid compatible provider model list URL", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func (d *UpstreamModelDiscoverer) buildDomesticCompatibleUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account == nil || account.Type != AccountTypeAPIKey || !providerSupportsLiveModelDiscovery(account.Platform) {
		return nil, newUpstreamModelSyncUnsupportedError("Unsupported compatible provider account for upstream model sync", nil)
	}

	var apiKey, baseURL string
	switch CanonicalCNPlatform(account.Platform) {
	case PlatformMiniMax:
		apiKey, baseURL = account.GetMiniMaxAPIKey(), account.GetMiniMaxOpenAIBaseURL()
	case PlatformZhipu:
		apiKey, baseURL = account.GetGLMAPIKey(), account.GetOpenAIBaseURL()
	case PlatformKimi:
		apiKey, baseURL = account.GetKimiAPIKey(), account.GetKimiOpenAIBaseURL()
	case PlatformDeepSeek:
		apiKey, baseURL = account.GetDeepSeekAPIKey(), account.GetDeepSeekOpenAIBaseURL()
	default:
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported compatible provider for upstream model sync: %s", account.Platform), nil,
		)
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, newUpstreamModelSyncConfigError("No compatible provider API key is available", nil)
	}

	validatedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid compatible provider model list URL", err)
	}
	modelsURL := strings.TrimRight(validatedBaseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid compatible provider model list URL", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func (d *UpstreamModelDiscoverer) buildOpenCodeUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account == nil || account.Type != AccountTypeAPIKey || !account.IsOpenCodeGo() {
		return nil, newUpstreamModelSyncUnsupportedError("Unsupported OpenCode account for upstream model sync", nil)
	}
	apiKey := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return nil, newUpstreamModelSyncConfigError("No OpenCode API key is available", nil)
	}
	baseURL := account.GetOpenAIFormatBaseURL()
	if strings.TrimSpace(baseURL) == "" {
		return nil, newUpstreamModelSyncConfigError("OpenCode base URL is empty", nil)
	}
	validatedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid OpenCode model list URL", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildOpenAIModelsURL(validatedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid OpenCode model list URL", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func (d *UpstreamModelDiscoverer) buildWindsurfUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	apiKey, err := validateWindsurfAccount(account)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Windsurf account configuration", err)
	}
	modelsURL := strings.TrimRight(account.GetWindsurfBaseURL(), "/") + "/v1/models"
	validatedURL, err := d.validateUpstreamBaseURL(modelsURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Windsurf model list URL", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, validatedURL, nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Windsurf model list URL", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// buildByteDanceUpstreamModelsRequest probes the OpenAI-shaped model list of an
// Ark account or of the relay that fronts it. Ark's own video API is the native
// asynchronous protocol, so the list endpoint is only a best-effort discovery:
// an upstream without /models answers 404 and the sync surfaces that verbatim
// rather than inventing a catalog.
func (d *UpstreamModelDiscoverer) buildByteDanceUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account == nil || account.Type != AccountTypeAPIKey {
		return nil, newUpstreamModelSyncUnsupportedError("Unsupported ByteDance account for upstream model sync", nil)
	}
	apiKey := strings.TrimSpace(account.GetCredential("api_key"))
	if apiKey == "" {
		return nil, newUpstreamModelSyncConfigError("No ByteDance API key is available", nil)
	}
	baseURL := strings.TrimSpace(account.GetCredential("base_url"))
	if baseURL == "" {
		baseURL = byteDanceDefaultBaseURL
	}
	validatedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid ByteDance base URL", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildOpenAIModelsURL(validatedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid ByteDance model list URL", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func (d *UpstreamModelDiscoverer) buildAnthropicUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account.IsBedrock() || account.Type == AccountTypeServiceAccount {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Anthropic account type for upstream model sync: %s", account.Type), nil,
		)
	}

	baseURL := "https://api.anthropic.com"
	authHeaderName := ""
	authHeaderValue := ""
	apiKeyAuthToken := ""
	betaHeader := ""

	if account.IsOAuth() {
		accessToken := strings.TrimSpace(account.GetCredential("access_token"))
		if accessToken == "" && d.claudeTokenProvider != nil {
			token, tokenErr := d.claudeTokenProvider.GetAccessToken(ctx, account)
			if tokenErr != nil {
				return nil, newUpstreamModelSyncUpstreamError("Failed to get Anthropic access token", tokenErr)
			}
			accessToken = strings.TrimSpace(token)
		}
		if accessToken == "" {
			return nil, newUpstreamModelSyncConfigError("No Anthropic access token is available", nil)
		}
		authHeaderName = "Authorization"
		authHeaderValue = "Bearer " + accessToken
		betaHeader = claude.DefaultBetaHeader
	} else if account.Type == AccountTypeAPIKey {
		apiKey := strings.TrimSpace(account.GetCredential("api_key"))
		if apiKey == "" {
			return nil, newUpstreamModelSyncConfigError("No Anthropic API key is available", nil)
		}
		baseURL = account.GetBaseURL()
		if strings.TrimSpace(baseURL) == "" {
			baseURL = "https://api.anthropic.com"
		}
		apiKeyAuthToken = apiKey
		betaHeader = claude.APIKeyBetaHeader
	} else {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Anthropic account type for upstream model sync: %s", account.Type), nil,
		)
	}

	normalizedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Anthropic base URL", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildV1ModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Anthropic model list URL", err)
	}
	for key, value := range claude.DefaultHeaders() {
		req.Header.Set(key, value)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", betaHeader)
	if authHeaderName != "" {
		req.Header.Set(authHeaderName, authHeaderValue)
	} else {
		setAnthropicAPIKeyAuthHeader(req.Header, account, apiKeyAuthToken, normalizedBaseURL)
	}
	// 账号级请求头覆写：模型列表探测与真实转发保持一致的最终头
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func (d *UpstreamModelDiscoverer) buildAntigravityAPIKeyModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account.Type != AccountTypeAPIKey {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Antigravity account type for upstream model sync: %s", account.Type), nil,
		)
	}
	apiKey := strings.TrimSpace(account.GetCredential("api_key"))
	if apiKey == "" {
		return nil, newUpstreamModelSyncConfigError("No Antigravity API key is available", nil)
	}

	baseURL := strings.TrimRight(strings.TrimSpace(account.GetCredential("base_url")), "/")
	if baseURL == "" {
		return nil, newUpstreamModelSyncConfigError("Antigravity API-key base URL is required for upstream model sync", nil)
	}
	if !strings.HasSuffix(strings.ToLower(baseURL), "/antigravity") {
		return nil, newUpstreamModelSyncUnsupportedError(
			"Antigravity API-key upstream model sync requires a compatible gateway base URL ending in /antigravity; use Antigravity OAuth for official Cloud Code upstreams",
			nil,
		)
	}
	normalizedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Antigravity base URL", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildV1ModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Antigravity model list URL", err)
	}
	for key, value := range claude.DefaultHeaders() {
		req.Header.Set(key, value)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", claude.APIKeyBetaHeader)
	req.Header.Set("x-api-key", apiKey)
	return req, nil
}

func (d *UpstreamModelDiscoverer) buildAntigravityUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account.Type != AccountTypeUpstream {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Antigravity account type for upstream model sync: %s", account.Type), nil,
		)
	}
	apiKey := strings.TrimSpace(account.GetCredential("api_key"))
	if apiKey == "" {
		return nil, newUpstreamModelSyncConfigError("No Antigravity upstream API key is available", nil)
	}

	baseURL := strings.TrimSpace(account.GetCredential("base_url"))
	if baseURL == "" {
		return nil, newUpstreamModelSyncConfigError("Antigravity upstream base URL is required for upstream model sync", nil)
	}
	normalizedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Antigravity upstream base URL", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildV1ModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Antigravity upstream model list URL", err)
	}
	for key, value := range claude.DefaultHeaders() {
		req.Header.Set(key, value)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", claude.APIKeyBetaHeader)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("x-api-key", apiKey)
	return req, nil
}

func (d *UpstreamModelDiscoverer) buildOpenAIUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	if account.Type == AccountTypeOAuth {
		credentialAccount, err := resolveCredentialAccount(ctx, d.accountRepo, account)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Failed to resolve OpenAI account credentials", err)
		}
		accessToken := ""
		if d.openaiTokenProvider != nil {
			token, tokenErr := d.openaiTokenProvider.GetAccessToken(ctx, credentialAccount)
			if tokenErr != nil {
				return nil, newUpstreamModelSyncUpstreamError("Failed to get OpenAI access token", tokenErr)
			}
			accessToken = strings.TrimSpace(token)
		} else {
			accessToken = strings.TrimSpace(credentialAccount.GetOpenAIAccessToken())
		}
		if accessToken == "" {
			return nil, newUpstreamModelSyncConfigError("No OpenAI access token is available", nil)
		}

		modelsURL, err := buildCodexModelsManifestURL(chatgptCodexModelsURL, false, codexCLIVersion)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid OpenAI Codex model list URL", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL.String(), nil)
		if err != nil {
			return nil, newUpstreamModelSyncConfigError("Invalid OpenAI Codex model list URL", err)
		}
		req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		req.Host = "chatgpt.com"
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("User-Agent", codexCLIUserAgent)
		req.Header.Set("Version", codexCLIVersion)
		req.Header.Set("originator", openai.CodexDefaultOriginator)
		setOpenAIChatGPTAccountHeaders(req.Header, credentialAccount)
		account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
		// Keep model discovery on the same authenticated Codex client contract
		// as the public manifest route. ChatGPT rejects a missing client_version
		// and mismatched originator/User-Agent identity before returning models.
		enforceCodexIdentityHeaders(req.Header)
		return req, nil
	}

	if account.Type != AccountTypeAPIKey {
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported OpenAI account type for upstream model sync: %s", account.Type), nil,
		)
	}
	apiKey := strings.TrimSpace(account.GetOpenAIApiKey())
	if apiKey == "" {
		return nil, newUpstreamModelSyncConfigError("No OpenAI API key is available", nil)
	}

	baseURL := account.GetOpenAIBaseURL()
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.openai.com"
	}
	normalizedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid OpenAI base URL", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildOpenAIModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid OpenAI model list URL", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	// 账号级请求头覆写：模型列表探测与真实转发保持一致的最终头
	account.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(req.Context()), req.Header)
	return req, nil
}

func geminiOAuthSupportsUpstreamModelDiscovery(account *Account) bool {
	return account != nil &&
		account.Platform == PlatformGemini &&
		account.Type == AccountTypeOAuth &&
		strings.TrimSpace(account.GetCredential("project_id")) == ""
}

func (d *UpstreamModelDiscoverer) buildGeminiUpstreamModelsRequest(ctx context.Context, account *Account) (*http.Request, error) {
	baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
	if strings.TrimSpace(baseURL) == "" {
		baseURL = geminicli.AIStudioBaseURL
	}
	normalizedBaseURL, err := d.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Gemini base URL", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildGeminiModelsURL(normalizedBaseURL), nil)
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Invalid Gemini model list URL", err)
	}
	req.Header.Set("Accept", "application/json")

	switch account.Type {
	case AccountTypeAPIKey:
		apiKey := strings.TrimSpace(account.GetCredential("api_key"))
		if apiKey == "" {
			return nil, newUpstreamModelSyncConfigError("No Gemini API key is available", nil)
		}
		req.Header.Set("x-goog-api-key", apiKey)
	case AccountTypeOAuth:
		if !geminiOAuthSupportsUpstreamModelDiscovery(account) {
			return nil, newUpstreamModelSyncUnsupportedError("Gemini Code Assist model listing is not supported by this sync button", nil)
		}
		if d.geminiTokenProvider == nil {
			return nil, newUpstreamModelSyncConfigError("Gemini token provider is not configured", nil)
		}
		accessToken, tokenErr := d.geminiTokenProvider.GetAccessToken(ctx, account)
		if tokenErr != nil {
			return nil, newUpstreamModelSyncUpstreamError("Failed to get Gemini access token", tokenErr)
		}
		accessToken = strings.TrimSpace(accessToken)
		if accessToken == "" {
			return nil, newUpstreamModelSyncConfigError("No Gemini access token is available", nil)
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
	default:
		return nil, newUpstreamModelSyncUnsupportedError(
			fmt.Sprintf("Unsupported Gemini account type for upstream model sync: %s", account.Type), nil,
		)
	}

	return req, nil
}

func (d *UpstreamModelDiscoverer) fetchAntigravityOAuthUpstreamModels(ctx context.Context, account *Account) ([]string, error) {
	if account == nil || account.Type != AccountTypeOAuth {
		return nil, newUpstreamModelSyncUnsupportedError("Antigravity Cloud Code model sync requires an OAuth account", nil)
	}
	if d.antigravityGatewayService == nil || d.antigravityGatewayService.GetTokenProvider() == nil {
		return nil, newUpstreamModelSyncConfigError("Antigravity token provider is not configured", nil)
	}

	accessToken, err := d.antigravityGatewayService.GetTokenProvider().GetAccessToken(ctx, account)
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Failed to get Antigravity access token", err)
	}
	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return nil, newUpstreamModelSyncConfigError("No Antigravity access token is available", nil)
	}

	client, err := antigravity.NewClient(upstreamModelsProxyURL(account))
	if err != nil {
		return nil, newUpstreamModelSyncConfigError("Failed to configure Antigravity client", err)
	}
	modelsResp, _, err := client.FetchAvailableModels(
		ctx,
		accessToken,
		strings.TrimSpace(account.GetCredential("project_id")),
		resolveModelsListReadLimit(d.cfg),
	)
	if err != nil {
		return nil, newUpstreamModelSyncUpstreamError("Failed to fetch Antigravity available models", err)
	}
	if modelsResp == nil || len(modelsResp.Models) == 0 {
		return nil, newUpstreamModelSyncUpstreamError("Upstream returned no supported models", nil)
	}

	models := make([]string, 0, len(modelsResp.Models))
	for modelID := range modelsResp.Models {
		models = append(models, strings.TrimSpace(modelID))
	}
	return dedupeAndSortModelIDs(models), nil
}

func (d *UpstreamModelDiscoverer) doUpstreamModelsRequest(req *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if d.tlsFPProfileService == nil {
		return d.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, nil)
	}
	return d.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, d.tlsFPProfileService.ResolveTLSProfile(account))
}

func (d *UpstreamModelDiscoverer) validateUpstreamBaseURL(raw string) (string, error) {
	return validateConfiguredUpstreamBaseURL(d.cfg, raw)
}

func validateConfiguredUpstreamBaseURL(cfg *config.Config, raw string) (string, error) {
	if cfg == nil {
		return "", errors.New("config is not available")
	}
	if !cfg.Security.URLAllowlist.Enabled {
		return urlvalidator.ValidateURLFormat(raw, cfg.Security.URLAllowlist.AllowInsecureHTTP)
	}
	return urlvalidator.ValidateHTTPSURL(raw, urlvalidator.ValidationOptions{
		AllowedHosts:     cfg.Security.URLAllowlist.UpstreamHosts,
		RequireAllowlist: true,
		AllowPrivate:     cfg.Security.URLAllowlist.AllowPrivateHosts,
	})
}

func upstreamModelsProxyURL(account *Account) string {
	if account != nil && account.ProxyID != nil && account.Proxy != nil {
		return account.Proxy.URL()
	}
	return ""
}

func buildV1ModelsURL(base string) string {
	normalized := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(normalized, "/v1/models") {
		return normalized
	}
	if strings.HasSuffix(normalized, "/v1") {
		return normalized + "/models"
	}
	return normalized + "/v1/models"
}

func buildOpenAIModelsURL(base string) string {
	return buildOpenAIEndpointURL(base, "/v1/models")
}

func buildGeminiModelsURL(base string) string {
	normalized := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(normalized, "/v1beta/models") {
		return normalized
	}
	if strings.HasSuffix(normalized, "/v1beta") {
		return normalized + "/models"
	}
	return normalized + "/v1beta/models"
}

type upstreamModelEntry struct {
	ID           string          `json:"id"`
	Model        string          `json:"model"`
	ModelID      string          `json:"modelId"`
	ModelIDSnake string          `json:"model_id"`
	Name         string          `json:"name"`
	Slug         string          `json:"slug"`
	Meta         json.RawMessage `json:"_meta"`
}

type upstreamModelEntryMetadata struct {
	ID           string `json:"id"`
	Slug         string `json:"slug"`
	Model        string `json:"model"`
	ModelID      string `json:"modelId"`
	ModelIDSnake string `json:"model_id"`
	Name         string `json:"name"`
}

func extractUpstreamModelIDs(body []byte) ([]string, error) {
	return extractUpstreamModelIDsWithSelector(body, upstreamModelEntryID)
}

func extractGrokUpstreamModelIDs(body []byte) ([]string, error) {
	return parseGrokCatalogModelIDs(body)
}

func extractUpstreamModelIDsWithSelector(body []byte, selectID func(upstreamModelEntry) string) ([]string, error) {
	var response struct {
		Data   []upstreamModelEntry `json:"data"`
		Models []upstreamModelEntry `json:"models"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		var arrayResponse []upstreamModelEntry
		if arrayErr := json.Unmarshal(body, &arrayResponse); arrayErr != nil {
			return nil, fmt.Errorf("parse upstream model list: %w", err)
		}

		models := make([]string, 0, len(arrayResponse))
		for _, entry := range arrayResponse {
			models = append(models, selectID(entry))
		}
		return dedupeAndSortModelIDs(models), nil
	}

	models := make([]string, 0, len(response.Data)+len(response.Models))
	for _, entry := range response.Data {
		models = append(models, selectID(entry))
	}
	for _, entry := range response.Models {
		models = append(models, selectID(entry))
	}

	if len(models) == 0 {
		var arrayResponse []upstreamModelEntry
		if err := json.Unmarshal(body, &arrayResponse); err == nil {
			for _, entry := range arrayResponse {
				models = append(models, selectID(entry))
			}
		}
	}

	return dedupeAndSortModelIDs(models), nil
}

func parseDiscoveredUpstreamModelIDs(platform string, body []byte) ([]string, error) {
	switch platform {
	case PlatformWindsurf:
		return parseWindsurfModelListBody(body)
	case PlatformGrok:
		return extractGrokUpstreamModelIDs(body)
	case PlatformRunware:
		return parseRunwareModelIndex(body)
	case PlatformWaveSpeed:
		return parseWaveSpeedModelList(body)
	default:
		return extractUpstreamModelIDs(body)
	}
}

func upstreamModelEntryID(entry upstreamModelEntry) string {
	modelID := strings.TrimSpace(entry.ID)
	if modelID == "" {
		modelID = strings.TrimSpace(entry.Slug)
	}
	if modelID == "" {
		modelID = strings.TrimSpace(entry.Name)
	}
	return strings.TrimPrefix(modelID, "models/")
}

func grokUpstreamModelEntryID(entry upstreamModelEntry) string {
	candidates := []string{
		entry.Model,
		entry.ModelID,
		entry.ModelIDSnake,
		entry.ID,
		entry.Slug,
	}
	if len(entry.Meta) > 0 {
		var meta upstreamModelEntryMetadata
		if err := json.Unmarshal(entry.Meta, &meta); err == nil {
			candidates = append(candidates,
				meta.Model,
				meta.ModelID,
				meta.ModelIDSnake,
				meta.ID,
				meta.Slug,
				meta.Name,
			)
		}
	}
	// `name` is a display label in the Grok catalog, so keep it as the final
	// compatibility fallback rather than preferring it over protocol model IDs.
	candidates = append(candidates, entry.Name)
	for _, candidate := range candidates {
		modelID := strings.TrimSpace(candidate)
		if modelID != "" {
			return strings.TrimPrefix(modelID, "models/")
		}
	}
	return ""
}

func dedupeAndSortModelIDs(models []string) []string {
	seen := make(map[string]struct{}, len(models))
	result := make([]string, 0, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		if _, exists := seen[model]; exists {
			continue
		}
		seen[model] = struct{}{}
		result = append(result, model)
	}
	sort.Strings(result)
	return result
}
