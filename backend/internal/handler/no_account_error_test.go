//go:build unit

package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/model"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

type fakeDiagnoser struct {
	calls []fakeDiagnoseCall
	resp  service.ModelAvailabilityDiagnosis
}

type fakeDiagnoseCall struct {
	GroupID  *int64
	Model    string
	Platform string
}

func (f *fakeDiagnoser) DiagnoseModelAvailabilityForPlatform(
	_ context.Context,
	groupID *int64,
	model, platform string,
) service.ModelAvailabilityDiagnosis {
	f.calls = append(f.calls, fakeDiagnoseCall{
		GroupID:  groupID,
		Model:    model,
		Platform: platform,
	})
	return f.resp
}

func ptrInt64(v int64) *int64 { return &v }

// newTestGinContextWithRequest wraps the bare newTestGinContext helper
// (defined in openai_gateway_cyber_test.go) by additionally attaching a stub
// *http.Request so the classifier can extract c.Request.Context().
func newTestGinContextWithRequest() *gin.Context {
	c := newTestGinContext()
	c.Request = httptest.NewRequest(http.MethodPost, "/test", nil)
	return c
}

func TestCompositeNoAccountRuleKeepsOtherClassifications(t *testing.T) {
	group := &service.Group{Platform: service.PlatformComposite}
	apiKey := &service.APIKey{Group: group}
	status := http.StatusBadRequest
	message := "No upstream account is currently available for this model."
	responses := service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{
		{Enabled: true, Priority: 1, MatchMode: model.MatchModeAll, ErrorCodes: []int{503}, ResponseCode: &status},
		{Enabled: true, Priority: 2, MatchMode: model.MatchModeAll, Keywords: []string{"composite_no_available_accounts"},
			Platforms: []string{service.PlatformZhipu}, ResponseCode: &status, CustomMessage: &message},
	}}, nil)

	for _, tt := range []struct {
		name         string
		selectionErr error
		status       int
		wantRewrite  bool
	}{
		{"candidate found in pool", service.ErrNoAvailableAccounts, http.StatusServiceUnavailable, true},
		{"scheduler lookup failure", fmt.Errorf("account store unavailable"), http.StatusServiceUnavailable, false},
		{"unsupported model", service.ErrNoAvailableAccounts, http.StatusNotFound, false},
		{"already classified as rate limited", service.ErrNoAvailableAccounts, http.StatusTooManyRequests, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestGinContextWithRequest()
			ctx := service.WithCompositeCandidatePlatforms(c.Request.Context(), []string{service.PlatformDeepseek, service.PlatformZhipu})
			c.Request = c.Request.WithContext(ctx)
			service.BindErrorPassthroughService(c, responses)
			original := noAccountErrorClassification{Status: tt.status, Message: "default message", RetryAfterSeconds: 30}
			original.applyRetryAfter(c)
			got := customizeCompositeNoAccountResponse(c, apiKey, tt.selectionErr, original)
			if tt.wantRewrite {
				require.Equal(t, status, got.Status)
				require.Equal(t, message, got.Message)
				require.Empty(t, c.Writer.Header().Get("Retry-After"))
				return
			}
			require.Equal(t, original, got)
		})
	}
}

func TestClassifyNoAccountError_NilDiagnoser_Falls503(t *testing.T) {
	c := newTestGinContextWithRequest()
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, nil, apiKey, nil, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.Equal(t, "api_error", cls.ErrType)
	require.False(t, cls.ModelNotFound)
}

// 选号失败分类必须用「上游路由模型」做诊断、用「客户端请求模型」写报错文案。
// /v1/images 曾把这两个位置传反，结果既查错了模型，又把内部映射模型泄漏给客户端。
func TestClassifyNoAccountError_DiagnosesRoutingModelButReportsDisplayModel(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "provider-image-model", "gpt-image-1", service.PlatformOpenAI)

	require.Equal(t, http.StatusNotFound, cls.Status)
	require.True(t, cls.ModelNotFound)
	require.Contains(t, cls.Message, "gpt-image-1")
	require.NotContains(t, cls.Message, "provider-image-model")
	require.Len(t, fd.calls, 1)
	require.Equal(t, "provider-image-model", fd.calls[0].Model)
}

func TestClassifySelectionFailureError_RateLimitedPool(t *testing.T) {
	fallback := noAccountErrorClassification{Status: http.StatusServiceUnavailable, ErrType: "api_error", Message: "Service temporarily unavailable"}

	got := classifySelectionFailureError(
		fmt.Errorf("no available accounts supporting model: gpt-5.6-sol (total=3 eligible=0 model_rate_limited=3)"),
		fallback,
	)

	require.Equal(t, http.StatusTooManyRequests, got.Status)
	require.Equal(t, "rate_limit_error", got.ErrType)
	require.Contains(t, got.Message, "rate-limited")
	require.Equal(t, fallback, classifySelectionFailureError(fmt.Errorf("model_rate_limited=0"), fallback))
	require.Equal(t, fallback, classifySelectionFailureError(fmt.Errorf("no available accounts"), fallback))
}

func TestClassifyNoAccountError_NilAPIKey_Falls503(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}

	cls := classifyNoAccountErrorFromGin(c, fd, nil, nil, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.False(t, cls.ModelNotFound)
	require.Empty(t, fd.calls, "diagnoser must not be consulted when apiKey missing")
}

func TestClassifyNoAccountError_NilGroupID_Falls503(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: nil}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.False(t, cls.ModelNotFound)
	require.Empty(t, fd.calls, "diagnoser must not be consulted when group not bound")
}

func TestClassifyNoAccountError_EmptyModel_Falls503(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "   ", "", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.False(t, cls.ModelNotFound)
	require.Empty(t, fd.calls)
}

func TestClassifyNoAccountError_ModelNotSupported_Returns404(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: ptrInt64(42)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5.1-codex-mini", "gpt-5.1-codex-mini", service.PlatformOpenAI)

	require.Equal(t, http.StatusNotFound, cls.Status)
	require.Equal(t, "model_not_found", cls.ErrType)
	require.True(t, cls.ModelNotFound)
	require.Contains(t, cls.Message, "gpt-5.1-codex-mini", "message must surface the requested model")

	require.Len(t, fd.calls, 1)
	require.Equal(t, "gpt-5.1-codex-mini", fd.calls[0].Model)
	require.Equal(t, service.PlatformOpenAI, fd.calls[0].Platform)
	require.NotNil(t, fd.calls[0].GroupID)
	require.Equal(t, int64(42), *fd.calls[0].GroupID)
	require.True(t, service.HasOpsClientBusinessLimited(c))
	require.Equal(t, service.OpsClientBusinessLimitedReasonLocalModelConfiguration, service.OpsClientBusinessLimitedReason(c))
}

func TestClassifyOpenAICompatibleNoAccountError_GrokUsesGrokPlatform(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	groupID := int64(43)
	apiKey := &service.APIKey{
		GroupID: &groupID,
		Group: &service.Group{
			ID:       groupID,
			Platform: service.PlatformGrok,
		},
	}

	cls := classifyOpenAICompatibleNoAccountErrorFromGin(c, fd, apiKey, nil, "grok-4.5", "grok-4.5")

	require.Equal(t, http.StatusNotFound, cls.Status)
	require.Equal(t, "model_not_found", cls.ErrType)
	require.True(t, cls.ModelNotFound)
	require.Len(t, fd.calls, 1)
	require.Equal(t, service.PlatformGrok, fd.calls[0].Platform)
	require.True(t, service.HasOpsClientBusinessLimited(c))
	require.Equal(t, service.OpsClientBusinessLimitedReasonLocalModelConfiguration, service.OpsClientBusinessLimitedReason(c))

	logErr := openAICompatibleSelectionErrorForLog(
		fmt.Errorf("no available OpenAI accounts supporting model: grok-4.5"),
		service.PlatformGrok,
	)
	require.EqualError(t, logErr, "no available Grok accounts supporting model: grok-4.5")
}

func TestClassifyNoAccountError_PureClassifierDoesNotMarkGinContext(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountError(c.Request.Context(), fd, apiKey, nil, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.True(t, cls.ModelNotFound)
	require.False(t, service.HasOpsClientBusinessLimited(c))
	require.Empty(t, service.OpsClientBusinessLimitedReason(c))
}

func TestClassifyNoAccountError_HasModelSupport_KeepsRoutingMessageGenerationToCaller(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status, "model exists somewhere — caller stays on 503")
	require.Equal(t, "api_error", cls.ErrType)
	require.False(t, cls.ModelNotFound)
}

func TestClassifyNoAccountError_ModelSupportedOnlyByRateLimitedAccount_Returns503(t *testing.T) {
	c := newTestGinContextWithRequest()
	// The diagnoser's configured-state lookup still sees the model-supporting
	// account even though normal scheduling has excluded it during cooldown.
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "claude-opus-4-8", "claude-opus-4-8", service.PlatformAnthropic)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.Equal(t, "api_error", cls.ErrType)
	require.False(t, cls.ModelNotFound, "temporary account cooldown must remain retryable")
}

func TestClassifyNoAccountError_NoAccountsInPool_Stays503(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: false, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status, "empty pool is a service-availability issue, not a model issue")
	require.False(t, cls.ModelNotFound)
}

func TestClassifyNoAccountError_DisplayModelOverridesRoutingForMessage(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5", "claude-3-fancy", service.PlatformOpenAI)

	require.True(t, cls.ModelNotFound)
	require.Contains(t, cls.Message, "claude-3-fancy", "user-facing message must reference the model the user asked for, not the post-mapping routing model")
	require.Len(t, fd.calls, 1)
	require.Equal(t, "gpt-5", fd.calls[0].Model, "diagnosis must run against the routing model (post group dispatch mapping)")
}

func TestClassifyNoAccountError_PricingUnavailable_Returns503(t *testing.T) {
	c := newTestGinContextWithRequest()
	// 池子完全健康：有账号、账号也支持该模型。旧口径下这会被判成 503「稍后重试」。
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}
	selErr := fmt.Errorf("%w for billing_kind=token upstream_model=%q", service.ErrModelPricingUnavailable, "kimi-k3")

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, selErr, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.Equal(t, "billing_configuration_error", cls.ErrType)
	require.True(t, cls.ModelNotFound, "调用方据此跳过 markOpsRoutingCapacityLimited*")
	require.True(t, cls.PricingUnavailable)
	require.Contains(t, cls.Message, "gpt-5")
	require.NotContains(t, cls.Message, "kimi-k3", "上游模型链是运维信息，不能进响应体")
	require.Empty(t, fd.calls, "错误已自述原因，不必再查账号池")
}

// 价格门禁与账号池状态无关：池子空、未绑定分组、模型名为空这些会让通用分支直接回落
// 503 的前置条件，都不该把定价缺失也拖回 503。
func TestClassifyNoAccountError_PricingUnavailable_IgnoresPoolPreconditions(t *testing.T) {
	selErr := fmt.Errorf("%w: no price", service.ErrModelPricingUnavailable)
	cases := []struct {
		name   string
		diag   service.ModelAvailabilityDiagnoser
		apiKey *service.APIKey
	}{
		{name: "nil diagnoser", apiKey: &service.APIKey{GroupID: ptrInt64(7)}},
		{name: "nil api key", diag: &fakeDiagnoser{}},
		{name: "no group bound", diag: &fakeDiagnoser{}, apiKey: &service.APIKey{}},
		{name: "empty pool", diag: &fakeDiagnoser{}, apiKey: &service.APIKey{GroupID: ptrInt64(7)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := classifyNoAccountErrorFromGin(
				newTestGinContextWithRequest(), tc.diag, tc.apiKey, selErr, "gpt-5", "gpt-5", service.PlatformOpenAI)
			require.Equal(t, http.StatusServiceUnavailable, cls.Status)
			require.True(t, cls.PricingUnavailable)
		})
	}
}

func TestClassifyNoAccountError_NonPricingErrorStillDiagnosesPool(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(
		c, fd, apiKey, service.ErrNoAvailableAccounts, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.False(t, cls.PricingUnavailable)
	require.Len(t, fd.calls, 1, "非定价原因仍要靠账号池诊断区分 404/503")
}

func TestClassifyOpenAICompatibleNoAccountError_PricingUnavailable_Returns503(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}}
	groupID := int64(43)
	apiKey := &service.APIKey{
		GroupID: &groupID,
		Group:   &service.Group{ID: groupID, Platform: service.PlatformGrok},
	}
	selErr := fmt.Errorf("%w: no price", service.ErrModelPricingUnavailable)

	cls := classifyOpenAICompatibleNoAccountErrorFromGin(c, fd, apiKey, selErr, "grok-4.5", "grok-4.5")

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.True(t, cls.PricingUnavailable)
	require.Empty(t, fd.calls)
}

func TestClassifyNoAccountError_FromGin_NilContextStillSafe(t *testing.T) {
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(nil, fd, apiKey, nil, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusNotFound, cls.Status, "even with a nil gin context the classifier must still run and yield a coherent response")
	require.True(t, cls.ModelNotFound)
	require.False(t, service.HasOpsClientBusinessLimited(nil))
	require.Empty(t, service.OpsClientBusinessLimitedReason(nil))
}

func TestClassifyGroupAccessSelectionError_PreservesTypedContract(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantReason string
		wantType   string
	}{
		{
			name:       "exclusive",
			err:        infraerrors.Forbidden(string(service.GroupAccessDenyGroupNotAllowed), "exclusive access required"),
			wantStatus: http.StatusForbidden,
			wantReason: string(service.GroupAccessDenyGroupNotAllowed),
			wantType:   "permission_error",
		},
		{
			name:       "vip",
			err:        infraerrors.Forbidden(string(service.GroupAccessDenyVIPOnly), "VIP access required"),
			wantStatus: http.StatusForbidden,
			wantReason: string(service.GroupAccessDenyVIPOnly),
			wantType:   "permission_error",
		},
		{
			name:       "profile missing",
			err:        infraerrors.InternalServer(string(service.GroupAccessDenyProfileMissing), "profile missing"),
			wantStatus: http.StatusInternalServerError,
			wantReason: string(service.GroupAccessDenyProfileMissing),
			wantType:   "api_error",
		},
		{
			name:       "invalid fallback",
			err:        infraerrors.ServiceUnavailable(string(service.GroupAccessDenyFallbackInvalidConfig), "invalid fallback"),
			wantStatus: http.StatusServiceUnavailable,
			wantReason: string(service.GroupAccessDenyFallbackInvalidConfig),
			wantType:   "api_error",
		},
		{
			name:       "inactive group keeps legacy contract",
			err:        infraerrors.BadRequest(string(service.GroupAccessDenyGroupInactive), "group inactive"),
			wantStatus: http.StatusBadRequest,
			wantReason: string(service.GroupAccessDenyGroupInactive),
			wantType:   "invalid_request_error",
		},
		{
			name:       "subscription required keeps legacy contract",
			err:        infraerrors.BadRequest(string(service.GroupAccessDenySubscriptionRequired), "subscription required"),
			wantStatus: http.StatusBadRequest,
			wantReason: string(service.GroupAccessDenySubscriptionRequired),
			wantType:   "invalid_request_error",
		},
		{
			name:       "write-time subscription reason is normalized for runtime",
			err:        infraerrors.BadRequest(string(service.GroupAccessDenyFallbackSubscription), "subscription forbidden"),
			wantStatus: http.StatusServiceUnavailable,
			wantReason: string(service.GroupAccessDenyFallbackInvalidConfig),
			wantType:   "api_error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := classifyGroupAccessSelectionError(fmt.Errorf("selection failed: %w", tt.err))
			require.True(t, ok)
			require.Equal(t, tt.wantStatus, got.Status)
			require.Equal(t, tt.wantReason, got.Reason)
			require.Equal(t, tt.wantType, got.OpenAIType)
			require.NotEmpty(t, got.Message)
		})
	}

	_, ok := classifyGroupAccessSelectionError(fmt.Errorf("%w: model", service.ErrNoAvailableAccounts))
	require.False(t, ok, "ordinary capacity errors must continue to the no-account classifier")
}

func TestHandleOpenAICompatibleGroupAccessSelectionErrorWritesStableCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	handled := handleOpenAICompatibleGroupAccessSelectionError(
		c,
		infraerrors.Forbidden(string(service.GroupAccessDenyVIPOnly), "VIP access required"),
		false,
	)

	require.True(t, handled)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.JSONEq(t, `{
		"type": "error",
		"error": {
			"type": "permission_error",
			"code": "GROUP_VIP_ONLY",
			"message": "VIP access required"
		}
	}`, recorder.Body.String())
}

func TestForkGatewaysClassifyEverySelectionFailureExit(t *testing.T) {
	for filename, expected := range map[string]int{
		"windsurf_gateway_handler.go": 3,
		"deepseek_gateway_handler.go": 3,
		"kimi_gateway_handler.go":     3,
		"minimax_gateway_handler.go":  3,
	} {
		t.Run(filename, func(t *testing.T) {
			source, err := os.ReadFile(filename)
			require.NoError(t, err)
			require.Equal(
				t,
				expected,
				strings.Count(
					string(source),
					"handleOpenAICompatibleGroupAccessSelectionError(c, err,",
				),
			)
		})
	}
}

// 权威的 404 model_not_found 不能被"账号被限流"的 429 盖掉。
//
// 选号失败的错误串同时携带多种过滤原因，例如
// "pool=9, filtered: model_not_supported=8 model_rate_limited=1"：8 个账号根本不支持该模型，
// 剩下 1 个恰好处于模型级冷却。此时 classifyNoAccountError 已通过持久化判据确认整个分组
// 没有账号能服务该模型（ModelNotFound=true），改判成 429 "All available accounts are
// currently rate-limited" 是错误诊断——重试永远不会成功，而把 429 当限流的客户端会反复
// 重试并吞掉 body（Codex 只显示 "exceeded retry limit"），恰好丢掉唯一说明真实原因的信息。
func TestClassifySelectionFailureError_ModelNotFoundIsNotOverriddenByRateLimited(t *testing.T) {
	modelNotFound := noAccountErrorClassification{
		Status:        http.StatusNotFound,
		ErrType:       "model_not_found",
		Message:       `Model "gpt-5.3-codex" is not supported by any configured account in this group`,
		ModelNotFound: true,
	}

	got := classifySelectionFailureError(
		fmt.Errorf("no available OpenAI accounts supporting model: gpt-5.3-codex "+
			"(pool=9, filtered: model_not_supported=8 model_rate_limited=1)"),
		modelNotFound,
	)

	require.Equal(t, modelNotFound, got,
		"分组里没有任何账号能服务该模型时，模型级冷却不该把 404 改判成 429")
}

// 真实调用点的顺序：先 classifyNoAccountErrorFromGin，再 classifySelectionFailureError。
// 覆盖这条链路是为了同时锁住 ops 归因——调用点用 ModelNotFound 决定是否标记
// routing capacity limited，一旦 404 被改判成 429，同一个请求会既被标成
// local model configuration 又被标成容量问题，自相矛盾。
func TestClassifySelectionFailureError_CallSiteChainKeepsModelNotFoundAttribution(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: false}}
	apiKey := &service.APIKey{GroupID: ptrInt64(43)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5.3-codex", "gpt-5.3-codex", service.PlatformOpenAI)
	cls = classifySelectionFailureError(
		fmt.Errorf("no available OpenAI accounts supporting model: gpt-5.3-codex "+
			"(pool=9, filtered: model_not_supported=8 model_rate_limited=1)"),
		cls,
	)

	require.Equal(t, http.StatusNotFound, cls.Status)
	require.Equal(t, "model_not_found", cls.ErrType)
	require.True(t, cls.ModelNotFound)
	require.Contains(t, cls.Message, "gpt-5.3-codex")
	require.True(t, service.HasOpsClientBusinessLimited(c))
	require.Equal(t, service.OpsClientBusinessLimitedReasonLocalModelConfiguration, service.OpsClientBusinessLimitedReason(c))
}

// 池子里确实存在能服务该模型、只是全部在冷却的账号时，429 改判仍需保留：
// 这种情况 fallback 是 503（HasModelSupport=true），重试是有意义的。
func TestClassifySelectionFailureError_StillUpgradesNonModelNotFoundFallback(t *testing.T) {
	fallback := noAccountErrorClassification{
		Status:  http.StatusServiceUnavailable,
		ErrType: "api_error",
		Message: "Service temporarily unavailable",
	}

	got := classifySelectionFailureError(
		fmt.Errorf("no available accounts supporting model: gpt-5.6-sol (total=3 eligible=0 model_rate_limited=3)"),
		fallback,
	)

	require.Equal(t, http.StatusTooManyRequests, got.Status)
	require.Equal(t, "rate_limit_error", got.ErrType)
	require.False(t, got.ModelNotFound)
}

func TestClassifyNoAccountError_GPT55Retirement(t *testing.T) {
	groupID := int64(1)
	apiKey := &service.APIKey{GroupID: &groupID}
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasRetiredSubscriptionModel: true}}
	cls := classifyNoAccountError(context.Background(), fd, apiKey, nil, "gpt-5.5", "legacy", service.PlatformOpenAI)
	require.Equal(t, http.StatusNotFound, cls.Status)
	require.Equal(t, "model_not_found", cls.ErrType)
	require.Contains(t, cls.Message, "retired")
	require.Contains(t, cls.Message, "API-key")
	fd.resp.HasModelSupport = true
	cls = classifyNoAccountError(context.Background(), fd, apiKey, nil, "gpt-5.5", "legacy", service.PlatformOpenAI)
	require.Equal(t, http.StatusServiceUnavailable, cls.Status, "a temporarily unavailable API pool is not a retirement error")
}

func TestGPT55RetirementEmptyListingDoesNotUseDefaults(t *testing.T) {
	require.Empty(t, modelListingSource(service.PlatformOpenAI, []string{}, []string{"gpt-5.5"}))
	require.Equal(t, []string{"gpt-5.5"}, modelListingSource(service.PlatformOpenAI, nil, []string{"gpt-5.5"}))
}

// The scheduler publishes the earliest cooldown among model-capable accounts;
// the classifier must turn it into Retry-After on both the 503 fallback and the
// 429 rate-limit verdict.
func TestClassifyNoAccountError_RateLimitedPoolCarriesRetryAfter(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{
		HasAccountsInPool: true,
		HasModelSupport:   true,
		RetryAfterSeconds: 59,
	}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5.6-sol", "gpt-5.6-sol", service.PlatformOpenAI)
	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.Equal(t, 59, cls.RetryAfterSeconds)
	require.Equal(t, "59", c.Writer.Header().Get("Retry-After"))

	cls = classifySelectionFailureError(
		fmt.Errorf("no available OpenAI accounts supporting model: gpt-5.6-sol (pool=3, filtered: model_rate_limited=3)"),
		cls,
	)
	require.Equal(t, http.StatusTooManyRequests, cls.Status)
	require.Equal(t, "rate_limit_error", cls.ErrType)
	require.Equal(t, 59, cls.RetryAfterSeconds, "the 429 upgrade must keep the recovery hint")
	require.Equal(t, "59", c.Writer.Header().Get("Retry-After"))
}

func TestClassifyNoAccountError_UnknownRecoveryOmitsRetryAfter(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{HasAccountsInPool: true, HasModelSupport: true}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5", "gpt-5", service.PlatformOpenAI)

	require.Equal(t, http.StatusServiceUnavailable, cls.Status)
	require.Zero(t, cls.RetryAfterSeconds)
	require.Empty(t, c.Writer.Header().Get("Retry-After"),
		"an unknown recovery time must not be invented")
}

func TestClassifyNoAccountError_ModelNotFoundOmitsRetryAfter(t *testing.T) {
	c := newTestGinContextWithRequest()
	fd := &fakeDiagnoser{resp: service.ModelAvailabilityDiagnosis{
		HasAccountsInPool: true,
		HasModelSupport:   false,
		RetryAfterSeconds: 59,
	}}
	apiKey := &service.APIKey{GroupID: ptrInt64(7)}

	cls := classifyNoAccountErrorFromGin(c, fd, apiKey, nil, "gpt-5.9-unknown", "gpt-5.9-unknown", service.PlatformOpenAI)

	require.Equal(t, http.StatusNotFound, cls.Status)
	require.True(t, cls.ModelNotFound)
	require.Zero(t, cls.RetryAfterSeconds)
	require.Empty(t, c.Writer.Header().Get("Retry-After"),
		"a permanent model configuration error has no recovery time")
}

// The scheduler now appends a model-cooldown reason breakdown to the legacy
// summary. The 429 upgrade must keep parsing the aggregate model_rate_limited
// count, and the breakdown keys must not be mistaken for it.
func TestClassifySelectionFailureError_NewReasonBreakdownStillUpgrades(t *testing.T) {
	fallback := noAccountErrorClassification{
		Status:  http.StatusServiceUnavailable,
		ErrType: "api_error",
		Message: "Service temporarily unavailable",
	}

	got := classifySelectionFailureError(
		fmt.Errorf("no available accounts supporting model: gpt-5.6-sol "+
			"(total=37 eligible=0 excluded=0 unschedulable=0 platform_filtered=0 model_unsupported=0 "+
			"model_rate_limited=36 model_rate_limited_reasons=other:2,upstream_404_model_not_found:34 profit_threshold=0 "+
			"profit_invalid_account_rate=0)"),
		fallback,
	)

	require.Equal(t, http.StatusTooManyRequests, got.Status)
	require.Equal(t, "rate_limit_error", got.ErrType)
	require.False(t, got.ModelNotFound)
}
