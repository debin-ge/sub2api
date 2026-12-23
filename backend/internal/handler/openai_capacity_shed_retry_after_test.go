//go:build unit

package handler

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func capacityShedSSEOverloadResponse(retryAfterSec string) *http.Response {
	stream := fmt.Sprintf(
		"event: response.created\n"+
			"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_shed\"}}\n\n"+
			"event: error\n"+
			"data: {\"type\":\"error\",\"error\":{\"type\":\"service_unavailable_error\",\"code\":\"server_is_overloaded\",\"message\":\"Our servers are currently overloaded. Please try again later.\",\"headers\":{\"retry-after\":%q}}}\n\n",
		retryAfterSec,
	)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(bytes.NewBufferString(stream)),
	}
}

func capacityShedHTTPOverloadResponse(retryAfterMs string) *http.Response {
	h := http.Header{"Content-Type": []string{"application/json"}}
	if retryAfterMs != "" {
		h.Set("Retry-After-Ms", retryAfterMs)
	}
	return &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     h,
		Body: io.NopCloser(bytes.NewBufferString(
			`{"error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`,
		)),
	}
}

func TestOpenAIGatewayHandlerResponses_LongOverloadRetryAfterSwitchesImmediately(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := newAstraProCapturedUpstream(capacityShedSSEOverloadResponse("315"), astra200())
	handler := newOpenAIResponsesFailoverTestHandler(t, upstream)
	c, rec := newAstraProFailoverContext(t, astraProRequestBody)

	handler.Responses(c)

	_, accountIDs, _ := upstream.snapshot()
	require.Equal(t, []int64{1, 2}, accountIDs)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "completed", gjson.GetBytes(rec.Body.Bytes(), "status").String())
}

// 本 fork 的降载恢复是广度优先：第 1 轮零睡眠换号扫池，短 Retry-After 也不例外，
// 同账号退避重试从第 2 轮起才启用（见 OpenAICapacityRecoveryState）。
func TestOpenAIGatewayHandlerResponses_ShortOverloadRetryAfterSweepsPoolFirst(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := newAstraProCapturedUpstream(capacityShedHTTPOverloadResponse("10"), astra200())
	handler := newOpenAIResponsesFailoverTestHandler(t, upstream)
	c, rec := newAstraProFailoverContext(t, astraProRequestBody)

	handler.Responses(c)

	_, accountIDs, _ := upstream.snapshot()
	require.Equal(t, []int64{1, 2}, accountIDs)
	require.Equal(t, http.StatusOK, rec.Code)
}

// 本 fork 默认整池反复重扫直到客户端断开；运维设置轮次上限后，整池都要求长时间等待时
// 一轮即以 503 结束，且每个账号只尝试一次。
func TestOpenAIGatewayHandlerResponses_AllAccountsLongOverloadStopsAtRoundLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := newAstraProCapturedUpstream(
		capacityShedSSEOverloadResponse("315"),
		capacityShedSSEOverloadResponse("335"),
	)
	handler := newOpenAIResponsesFailoverTestHandler(t, upstream)
	handler.cfg.Gateway.OpenAICapacityRetryMaxRounds = 1
	c, rec := newAstraProFailoverContext(t, astraProRequestBody)

	handler.Responses(c)

	_, accountIDs, _ := upstream.snapshot()
	require.Equal(t, []int64{1, 2}, accountIDs)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "servers are currently overloaded")
}

// 第 2 轮起的同账号重试尊重上游 Retry-After：超过单次重试预算就不再原地重放。
func TestOpenAICapacityRecoverySameAccountRetryHonorsLongRetryAfter(t *testing.T) {
	recovery := NewOpenAICapacityRecoveryState(nil)
	recovery.round = 2

	_, _, ok := recovery.BeginSameAccountRetry(1, &service.UpstreamFailoverError{UpstreamRetryAfter: 315 * time.Second})
	require.False(t, ok)

	count, delay, ok := recovery.BeginSameAccountRetry(1, &service.UpstreamFailoverError{UpstreamRetryAfter: 2 * time.Second, SameAccountRetryDelay: 2 * time.Second})
	require.True(t, ok)
	require.Equal(t, 1, count)
	require.Equal(t, 2*time.Second, delay)
}
