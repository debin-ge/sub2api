package internalrelay

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSignerRoundTripAndRejectsInvalidMarkers(t *testing.T) {
	now := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	signer := NewSigner("test-jwt-secret-32-bytes-long-value")
	marker, err := signer.Sign(42, "client:outer-request", now)
	require.NoError(t, err)

	metadata, err := signer.Verify(marker, now.Add(4*time.Minute))
	require.NoError(t, err)
	require.Equal(t, int64(42), metadata.AccountID)
	require.Equal(t, "client:outer-request", metadata.ParentRequestID)
	require.Equal(t, markerVersion, metadata.Version)

	parts := strings.Split(marker, ".")
	require.Len(t, parts, 2)
	tamperedPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"v":"v1","a":43,"iat":1,"p":"client:outer-request"}`))
	_, err = signer.Verify(tamperedPayload+"."+parts[1], now)
	require.Error(t, err)

	_, err = signer.Verify(marker, now.Add(markerLifetime+time.Second))
	require.Error(t, err)

	_, err = NewSigner("different-jwt-secret-32-bytes-long").Verify(marker, now)
	require.Error(t, err)
}

func TestSignerSupportsBackgroundMarkerWithoutParent(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	signer := NewSigner("test-jwt-secret-32-bytes-long-value")

	marker, err := signer.Sign(42, "", now)
	require.NoError(t, err)
	metadata, err := signer.Verify(marker, now)
	require.NoError(t, err)
	require.Empty(t, metadata.ParentRequestID)
	require.Equal(t, int64(42), metadata.AccountID)

	_, err = signer.Sign(42, "upstream:not-a-client-id", now)
	require.Error(t, err, "a present parent must stay in the client: namespace")
	_, err = signer.Sign(42, "client:"+strings.Repeat("x", maxParentBytes), now)
	require.Error(t, err)
	_, err = signer.Sign(0, "", now)
	require.Error(t, err)
}

func TestUsageRequestIDRoundTrip(t *testing.T) {
	marked := MarkUsageRequestID("client:outer-request", "client:inner-request")
	require.True(t, strings.HasPrefix(marked, UsageRequestIDPrefix))
	require.Contains(t, marked, ":client:inner-request")

	parent, ok := ParseUsageRequestID(marked)
	require.True(t, ok)
	require.Equal(t, "client:outer-request", parent)
	require.Equal(t, marked, MarkUsageRequestID(parent, marked), "marking must be idempotent")

	_, ok = ParseUsageRequestID("client:ordinary-request")
	require.False(t, ok)
}

func TestUsageRequestIDWithoutParent(t *testing.T) {
	marked := MarkUsageRequestID("", "client:inner-request")
	require.Equal(t, UsageRequestIDPrefix+":client:inner-request", marked)

	parent, ok := ParseUsageRequestID(marked)
	require.True(t, ok)
	require.Empty(t, parent)
	require.Equal(t, marked, MarkUsageRequestID("", marked), "marking must be idempotent")

	require.Empty(t, MarkUsageRequestID("client:outer", ""), "an empty inner request ID stays empty")
	_, ok = ParseUsageRequestID(UsageRequestIDPrefix + ":")
	require.False(t, ok, "the inner request ID is mandatory")
	_, ok = ParseUsageRequestID(UsageRequestIDPrefix + "!!!:client:inner")
	require.False(t, ok, "an undecodable parent is not a relay row")
}

func TestIsLoopbackBaseURL(t *testing.T) {
	for _, raw := range []string{
		"http://localhost:8080",
		"HTTP://LOCALHOST:8080",
		"https://127.0.0.1/v1",
		"http://127.255.10.20:9000",
		"http://[::1]:8080/v1",
	} {
		require.Truef(t, IsLoopbackBaseURL(raw), "expected loopback URL: %s", raw)
	}
	for _, raw := range []string{
		"127.0.0.1:8080",
		"ftp://127.0.0.1",
		"https://localhost.example.com",
		"https://10.0.0.1",
		"https://example.com",
	} {
		require.Falsef(t, IsLoopbackBaseURL(raw), "expected non-loopback URL: %s", raw)
	}
}

func TestLoopbackOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"http://localhost:8080/v1":         "http://localhost:8080",
		"HTTP://LOCALHOST:8080":            "http://localhost:8080",
		"ws://localhost:8080/v1/responses": "http://localhost:8080",
		"http://127.0.0.1":                 "http://127.0.0.1:80",
		"ws://127.0.0.1:80/v1":             "http://127.0.0.1:80",
		"https://127.10.0.1/v1":            "https://127.10.0.1:443",
		"wss://127.10.0.1:443":             "https://127.10.0.1:443",
		"http://[::1]:8080":                "http://[::1]:8080",
		"http://[0:0:0:0:0:0:0:1]:8080":    "http://[::1]:8080",
		"http://[::ffff:127.0.0.1]:8080":   "http://127.0.0.1:8080",
	} {
		got, ok := LoopbackOrigin(raw)
		require.Truef(t, ok, "expected loopback origin for %s", raw)
		require.Equalf(t, want, got, "origin of %s", raw)
	}
	for _, raw := range []string{
		"",
		"127.0.0.1:8080",
		"ftp://127.0.0.1",
		"http://localhost.example.com",
		"http://10.0.0.1:8080",
		"https://api.openai.com/v1",
		"http://[::2]:8080",
	} {
		_, ok := LoopbackOrigin(raw)
		require.Falsef(t, ok, "expected no loopback origin for %q", raw)
	}
}
