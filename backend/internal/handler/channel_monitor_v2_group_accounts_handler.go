package handler

import (
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

// GroupAccounts serves GET /channel-monitor-v2/group-accounts (user) and
// /admin/channel-monitor-v2/group-accounts (admin): per-group account
// availability counts for the monitored groups the viewer can see. Accepts
// the same platform / group_id filters as the other V2 endpoints.
func (h *ChannelMonitorV2Handler) GroupAccounts(c *gin.Context) {
	filter, ok := h.parseFilter(c)
	if !ok {
		return
	}
	// Ordinary users are limited to the groups they can use; admins see the
	// full monitor scope. Counts carry no account identities either way.
	if !h.scopeFilter(c, &filter, channelMonitorV2IsAdmin(c)) {
		return
	}
	result, err := h.service.GroupAccounts(c.Request.Context(), filter)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, result)
}

// AdminGroupAccountMatrix serves GET
// /admin/channel-monitor-v2/group-accounts/:group_id: the account rows under
// one matrix row, each with its current state and per-bucket traffic health.
// Takes the matrix query (range, model) plus exactly one platform — the row's.
// Admin route only: the payload contains account names and error messages.
func (h *ChannelMonitorV2Handler) AdminGroupAccountMatrix(c *gin.Context) {
	groupID, err := strconv.ParseInt(c.Param("group_id"), 10, 64)
	if err != nil || groupID <= 0 {
		response.BadRequest(c, "invalid group_id")
		return
	}
	filter, ok := h.parseFilter(c)
	if !ok {
		return
	}
	result, err := h.service.GroupAccountMatrix(c.Request.Context(), filter, groupID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, result)
}
