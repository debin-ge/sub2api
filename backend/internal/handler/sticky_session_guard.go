package handler

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"go.uber.org/zap"
)

type stickyGroupRollbackState struct {
	groupID          *int64
	initialized      bool
	initialKnown     bool
	initialAccountID int64
	cleared          bool
	tentativeAccount int64
}

// stickySessionRollbackGuard tracks per-group tentative sticky bindings written
// during account selection or post-slot admission and rolls them back atomically
// if the request exits without being served by upstream.
type stickySessionRollbackGuard struct {
	gatewayService *service.GatewayService
	sessionKey     string
	byGroup        map[int64]*stickyGroupRollbackState
	served         bool
}

func newStickySessionRollbackGuard(gatewayService *service.GatewayService, sessionKey string) *stickySessionRollbackGuard {
	return &stickySessionRollbackGuard{
		gatewayService: gatewayService,
		sessionKey:     sessionKey,
	}
}

func stickyGroupKey(groupID *int64) int64 {
	if groupID == nil {
		return 0
	}
	return *groupID
}

func cloneGroupIDPtr(groupID *int64) *int64 {
	if groupID == nil {
		return nil
	}
	v := *groupID
	return &v
}

func effectiveStickyGroupID(groupID *int64, selection *service.AccountSelectionResult) *int64 {
	if selection != nil && selection.EffectiveGroup != nil {
		id := selection.EffectiveGroup.ID
		return &id
	}
	return cloneGroupIDPtr(groupID)
}

func (g *stickySessionRollbackGuard) stateFor(groupID *int64) *stickyGroupRollbackState {
	if g.byGroup == nil {
		g.byGroup = make(map[int64]*stickyGroupRollbackState, 1)
	}
	key := stickyGroupKey(groupID)
	st, ok := g.byGroup[key]
	if !ok {
		st = &stickyGroupRollbackState{groupID: cloneGroupIDPtr(groupID)}
		g.byGroup[key] = st
	}
	return st
}

func (g *stickySessionRollbackGuard) RecordSelection(groupID *int64, selection *service.AccountSelectionResult) {
	if g == nil || g.sessionKey == "" || selection == nil || selection.Account == nil {
		return
	}
	effGroupID := effectiveStickyGroupID(groupID, selection)
	st := g.stateFor(effGroupID)
	if !st.initialized {
		st.initialized = true
		st.initialKnown = selection.StickyInitialKnown()
		st.initialAccountID = selection.StickyInitialAccountID()
	}
	if selection.StickySessionCleared() {
		st.cleared = true
	}
	if selection.StickySessionBound() {
		st.tentativeAccount = selection.Account.ID
	}
}

func (g *stickySessionRollbackGuard) RecordPostAdmissionBind(groupID *int64, bound bool, accountID int64) {
	if g == nil || g.sessionKey == "" || !bound || accountID <= 0 {
		return
	}
	st := g.stateFor(groupID)
	if !st.initialKnown {
		return
	}
	if st.cleared || accountID != st.initialAccountID {
		st.tentativeAccount = accountID
	}
}

func (g *stickySessionRollbackGuard) MarkAccountCleared(groupID *int64, accountID int64) {
	if g == nil || g.sessionKey == "" || accountID <= 0 || g.byGroup == nil {
		return
	}
	if st, ok := g.byGroup[stickyGroupKey(groupID)]; ok && st.initialAccountID == accountID {
		st.cleared = true
	}
}

func (g *stickySessionRollbackGuard) ShouldRefreshOnSuccess(groupID *int64, accountID int64) bool {
	if g == nil || g.sessionKey == "" || accountID <= 0 {
		return false
	}
	if g.byGroup == nil {
		return true
	}
	st, ok := g.byGroup[stickyGroupKey(groupID)]
	if !ok || !st.initialized || !st.initialKnown {
		return true
	}
	return st.initialAccountID == 0 || st.initialAccountID == accountID
}

// ReplaceableAccountIDs returns the bindings the terminal write may overwrite.
//
// Selection follows the priority-preserving rule (bindStickySessionPreservingPriority):
// a later, lower-priority fallback never takes over the key, so a tentative
// binding that differs from the served account always names a higher- or
// equal-priority account that must stay bound (or was rebound by another
// request). It is therefore not added to base; only a failed request rolls it
// back, see RollbackIfUnserved.
func (g *stickySessionRollbackGuard) ReplaceableAccountIDs(_ *int64, _ int64, base []int64) []int64 {
	return append([]int64(nil), base...)
}

func (g *stickySessionRollbackGuard) MarkServed() {
	if g != nil {
		g.served = true
	}
}

func (g *stickySessionRollbackGuard) RollbackIfUnserved(ctx context.Context, reqLog *zap.Logger) {
	if g == nil || g.served || g.sessionKey == "" || g.gatewayService == nil || len(g.byGroup) == 0 {
		return
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, st := range g.byGroup {
		if st.tentativeAccount <= 0 {
			continue
		}
		restoreID := st.initialAccountID
		if !st.initialKnown || st.cleared || restoreID == st.tentativeAccount {
			restoreID = 0
		}
		if err := g.gatewayService.RollbackTentativeStickySession(rollbackCtx, st.groupID, g.sessionKey, st.tentativeAccount, restoreID); err != nil && reqLog != nil {
			reqLog.Warn("gateway.rollback_tentative_sticky_session_failed",
				zap.Int64("tentative_account_id", st.tentativeAccount),
				zap.Int64("restore_account_id", restoreID),
				zap.Error(err),
			)
		}
		st.tentativeAccount = 0
	}
}

func (g *stickySessionRollbackGuard) ResetForFallbackGroup(ctx context.Context, reqLog *zap.Logger) {
	if g == nil {
		return
	}
	g.RollbackIfUnserved(ctx, reqLog)
	g.byGroup = nil
}
