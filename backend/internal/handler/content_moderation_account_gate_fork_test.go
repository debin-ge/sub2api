//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Upstream's excluded-accounts feature defers the moderation pre-check until an
// account is selected. Fork entries that select their account later inside a
// task service must still run that check before accepting the request.
func TestRunDeferredAccountModerationNow_RunsPendingCheckWithoutAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var upstreamHits atomic.Int32
	modSvc, coord := newDeferredModerationTestSuite(t, &upstreamHits)

	groupID := int64(7)
	apiKey := &service.APIKey{ID: 11, GroupID: &groupID, Group: &service.Group{ID: groupID, Name: "OpenAI-VIP", Platform: "openai"}}
	subject := servermiddleware.AuthSubject{UserID: 99}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	stage1 := runSecurityAudit(c, nil, coord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIImages, "sora-2", []byte(`{"prompt":"please show risky-secret"}`), "http")
	require.NotNil(t, stage1)
	require.True(t, stage1.AllowNextStage, "with excluded accounts configured the pre-check is deferred")

	decision := runDeferredAccountModerationNow(c)
	require.NotNil(t, decision, "the deferred check must run when no account gate follows")
	require.False(t, decision.AllowNextStage)
	require.Equal(t, http.StatusForbidden, decision.HTTPStatus)
	require.Nil(t, runDeferredAccountModerationNow(c), "the pending check runs once")

	cleanRec := httptest.NewRecorder()
	cClean, _ := gin.CreateTestContext(cleanRec)
	cClean.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	stage1Clean := runSecurityAudit(cClean, nil, coord, modSvc, apiKey, subject, service.ContentModerationProtocolOpenAIImages, "sora-2", []byte(`{"prompt":"a calm lake at dawn"}`), "http")
	require.NotNil(t, stage1Clean)
	require.True(t, stage1Clean.AllowNextStage)
	require.Nil(t, runDeferredAccountModerationNow(cClean))
	require.Equal(t, int32(1), upstreamHits.Load(), "the clean request is checked against the moderation API once")

	cNone, _ := gin.CreateTestContext(httptest.NewRecorder())
	cNone.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	require.Nil(t, runDeferredAccountModerationNow(cNone), "nothing pending, nothing to run")
}

// Guards the wiring: the video entry's security audit (used by the Ark task,
// OpenAI video and Grok managed video submit paths) must reject blocked content
// even when the pre-check was deferred for account exclusion.
func TestVideoHandlerCheckSecurityAudit_EnforcesDeferredModeration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	modSvc, coord := newDeferredModerationTestSuite(t, nil)
	h := &VideoHandler{openAI: &OpenAIGatewayHandler{contentModerationService: modSvc, securityAuditCoordinator: coord}}

	groupID := int64(7)
	apiKey := &service.APIKey{ID: 11, GroupID: &groupID, Group: &service.Group{ID: groupID, Name: "OpenAI-VIP", Platform: "openai"}}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil).WithContext(context.Background())
	c.Set(string(servermiddleware.ContextKeyUser), servermiddleware.AuthSubject{UserID: 99})

	allowed := h.checkSecurityAudit(c, apiKey, service.VideoSubmitRequest{Model: "sora-2", Prompt: "please show risky-secret"})
	require.False(t, allowed, "a deferred moderation check must not be skipped on the video entry")
	require.Equal(t, http.StatusForbidden, rec.Code)
}
