package handler

import (
	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/gin-gonic/gin"
)

// runDeferredAccountModerationNow runs a content moderation check that
// runSecurityAudit deferred for account exclusion, right away and without an
// account.
//
// Upstream's excluded-accounts feature (v0.2.27) makes runSecurityAudit skip
// the legacy moderation pre-check when excluded accounts are configured and
// leaves it pending until the handler calls rejectSelectedAccountIfModerated
// with the selected account. Fork entries that only pick their upstream account
// later, inside a task service (video tasks, Grok managed video), never reach
// that call, so without this the pending check would never run and the request
// would skip moderation entirely. These entries keep their pre-exclusion
// behavior: a synchronous pre-check, with no per-account exemption.
//
// It returns nil when nothing was pending or the check allows the request.
func runDeferredAccountModerationNow(c *gin.Context) *securityaudit.Decision {
	if c == nil || c.Request == nil {
		return nil
	}
	raw, exists := c.Get(pendingAccountModerationContextKey)
	if !exists || raw == nil {
		return nil
	}
	delete(c.Keys, pendingAccountModerationContextKey)
	pending, ok := raw.(*pendingAccountModeration)
	if !ok || pending == nil || pending.svc == nil {
		return nil
	}

	checkInput := pending.input
	checkInput.AccountID = 0
	legacyDecision := runContentModerationWithInput(c.Request.Context(), pending.reqLog, pending.svc, checkInput)
	if legacyDecision == nil || !legacyDecision.Blocked {
		return nil
	}
	return &securityaudit.Decision{
		Kind:           securityaudit.DecisionBlock,
		HTTPStatus:     contentModerationStatus(legacyDecision),
		ErrorCode:      "content_policy_violation",
		ClientMessage:  legacyDecision.Message,
		AllowNextStage: false,
		Legacy: &securityaudit.LegacyDecision{
			Allowed:    legacyDecision.Allowed,
			Blocked:    legacyDecision.Blocked,
			Flagged:    legacyDecision.Flagged,
			Message:    legacyDecision.Message,
			StatusCode: legacyDecision.StatusCode,
			ErrorCode:  "content_policy_violation",
			Action:     legacyDecision.Action,
		},
	}
}
