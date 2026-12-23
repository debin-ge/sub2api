package service

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveBillingServiceTier(t *testing.T) {
	tests := []struct {
		name     string
		req      string
		observed string
		billing  string
		mismatch bool
	}{
		{name: "openai priority answered as default", req: "priority", observed: "default", billing: "priority", mismatch: true},
		{name: "anthropic fast answered as standard", req: "fast", observed: "standard", billing: "fast", mismatch: true},
		{name: "ultrafast answered as priority", req: "ultrafast", observed: "priority", billing: "ultrafast", mismatch: true},
		{name: "priority answered as flex", req: "priority", observed: "flex", billing: "priority", mismatch: true},
		{name: "untiered request answered as priority", req: "", observed: "priority", billing: "", mismatch: true},
		{name: "flex answered as default", req: "flex", observed: "default", billing: "flex", mismatch: true},
		{name: "priority honoured", req: "priority", observed: "priority", billing: "priority"},
		{name: "fast and priority are the same price level", req: "fast", observed: "priority", billing: "fast"},
		{name: "no declaration keeps request", req: "priority", observed: "", billing: "priority"},
		{name: "no request no declaration", req: "", observed: "", billing: ""},
		{name: "default echoed for untiered request", req: "", observed: "default", billing: ""},
		{name: "unknown response tier ignored", req: "priority", observed: "turbo", billing: "priority"},
		{name: "case and whitespace normalised", req: " Priority ", observed: "DEFAULT", billing: "priority", mismatch: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveBillingServiceTier(tt.req, tt.observed)
			require.Equal(t, tt.billing, got.Requested)
			require.Equal(t, tt.mismatch, got.Mismatch)
		})
	}
}

func TestCodexOAuthResponseTierIsNonAuthoritative(t *testing.T) {
	require.True(t, codexOAuthResponseTierIsNonAuthoritative("default"))
	require.False(t, codexOAuthResponseTierIsNonAuthoritative("standard"))
	require.False(t, codexOAuthResponseTierIsNonAuthoritative("flex"))
}

// 上游 v0.2.29 的「忽略 default 档位降级」是账号级可选项；本 fork 无条件按出站档位计费，
// 该选项只影响审计日志：开启后（且地址是自定义中转）不再为例行的 default 回显记录差异。
func TestServiceTierDefaultEchoBillsRequestedTierAndOptInOnlySilencesAudit(t *testing.T) {
	relay := func(extra map[string]any, baseURL string) *Account {
		return &Account{
			Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
			Credentials: map[string]any{"base_url": baseURL}, Extra: extra,
		}
	}
	optIn := map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true}
	for _, tc := range []struct {
		name     string
		account  *Account
		observed string
		audited  bool
	}{
		{name: "relay without opt-in", account: relay(nil, "https://relay.example/v1"), observed: "default", audited: true},
		{name: "relay opted in", account: relay(optIn, "https://relay.example/v1"), observed: "default"},
		{name: "opt-in does not hide other tiers", account: relay(optIn, "https://relay.example/v1"), observed: "flex", audited: true},
		{name: "opt-in is inert on the official endpoint", account: relay(optIn, "https://api.openai.com/v1"), observed: "default", audited: true},
		{name: "codex oauth", account: &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, observed: "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, requested := range []string{"priority", "ultrafast"} {
				var buf bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
				resolution := ResolveBillingServiceTier(requested, tc.observed)
				logServiceTierBillingMismatch("test", tc.account, "req-1", resolution)
				slog.SetDefault(previous)

				require.Equal(t, requested, resolution.Requested, "billing must follow the outbound tier")
				require.Equal(t, tc.audited, buf.Len() > 0)
			}
		})
	}
}
