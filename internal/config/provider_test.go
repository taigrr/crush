package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviders_ReturnsEmbedded(t *testing.T) {
	cfg := &Config{
		Options: &Options{},
	}

	providers, err := Providers(cfg)
	require.NoError(t, err)
	require.NotNil(t, providers)
	require.Greater(t, len(providers), 5, "Expected embedded providers")
}

func TestProviders_NilConfigReturnsEmbedded(t *testing.T) {
	providers, err := Providers(nil)
	require.NoError(t, err)
	require.Greater(t, len(providers), 5, "Expected embedded providers")

	providers, err = Providers(&Config{})
	require.NoError(t, err)
	require.Greater(t, len(providers), 5, "Expected embedded providers with nil Options")
}

func TestProviders_DisableDefaultProvidersReturnsNone(t *testing.T) {
	cfg := &Config{
		Options: &Options{DisableDefaultProviders: true},
	}

	providers, err := Providers(cfg)
	require.NoError(t, err)
	require.Empty(t, providers, "Expected no embedded providers when defaults are disabled")

	// Re-enabling must still yield the embedded catalog.
	cfg.Options.DisableDefaultProviders = false
	providers, err = Providers(cfg)
	require.NoError(t, err)
	require.Greater(t, len(providers), 5, "Expected embedded providers")
}

func TestProviders_CalledMultipleTimesReturnsSame(t *testing.T) {
	cfg := &Config{
		Options: &Options{},
	}

	providers1, err := Providers(cfg)
	require.NoError(t, err)

	providers2, err := Providers(cfg)
	require.NoError(t, err)

	require.Equal(t, len(providers1), len(providers2))
}

func TestProviders_AnthropicAndBedrockDefaultToOpus56(t *testing.T) {
	t.Parallel()

	providers, err := Providers(nil)
	require.NoError(t, err)

	want := map[string]string{
		"anthropic": "claude-opus-5-6",
		"bedrock":   "us.anthropic.claude-opus-5-6",
	}
	for _, p := range providers {
		id, ok := want[string(p.ID)]
		if !ok {
			continue
		}
		require.Equal(t, id, p.DefaultLargeModelID, "provider %s", p.ID)
		var found bool
		for _, m := range p.Models {
			if m.ID == id {
				found = true
				break
			}
		}
		require.True(t, found, "provider %s missing default model %s", p.ID, id)
		delete(want, string(p.ID))
	}
	require.Empty(t, want, "providers not found")
}
