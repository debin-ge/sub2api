package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWireGenUsesInternalRelayHTTPUpstream guards the only wiring point of the
// internal relay marker boundary. Upstream merges that restore NewHTTPUpstream
// in repository.ProviderSet still compile, but would silently put relayed
// traffic back into business statistics.
func TestWireGenUsesInternalRelayHTTPUpstream(t *testing.T) {
	generated, err := os.ReadFile("wire_gen.go")
	require.NoError(t, err)
	source := string(generated)

	require.Contains(t, source, "repository.ProvideHTTPUpstream(",
		"wire must build HTTPUpstream through repository.ProvideHTTPUpstream; keep it in repository.ProviderSet and rerun go generate ./cmd/server")
	require.NotContains(t, source, "repository.NewHTTPUpstream(",
		"an unwrapped HTTPUpstream bypasses the internal relay marker boundary")
}
