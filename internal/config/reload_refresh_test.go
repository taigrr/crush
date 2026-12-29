package config

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// TestReloadDuringRefreshKeepsNewToken reproduces CFG-1: a reload reads the
// config files, a refresh then writes and applies a new token (its own
// auto-reload is skipped because the reload holds reloadMu), and the
// reload finally stores what it read, putting the old token back in
// memory.
func TestReloadDuringRefreshKeepsNewToken(t *testing.T) {
	isolated := t.TempDir()
	t.Setenv("HOME", isolated)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(isolated, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(isolated, ".local", "share"))
	t.Setenv("CRUSH_GLOBAL_CONFIG", filepath.Join(isolated, "global"))
	t.Setenv("CRUSH_GLOBAL_DATA", filepath.Join(isolated, "data"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"fresh","refresh_token":"refresh-2","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)

	workDir := t.TempDir()
	dataPath := GlobalConfigData()
	require.NoError(t, os.MkdirAll(filepath.Dir(dataPath), 0o755))
	expired := time.Now().Add(-time.Minute).Unix()
	disk := `{"providers":{"openai":{"oauth":{"access_token":"old","refresh_token":"refresh-1","expires_at":` +
		strconv.FormatInt(expired, 10) + `,"client":{"client_id":"oaiapp_issued","token_url":"` + srv.URL + `"}}}}}`
	require.NoError(t, os.WriteFile(dataPath, []byte(disk), 0o600))

	store, err := Load(workDir, t.TempDir(), false)
	require.NoError(t, err)
	before, ok := store.Config().Providers.Get("openai")
	require.True(t, ok)
	require.NotNil(t, before.OAuthToken)
	require.Equal(t, "old", before.OAuthToken.AccessToken)

	read, resume := make(chan struct{}), make(chan struct{})
	store.afterReloadRead = func() {
		store.afterReloadRead = nil
		close(read)
		<-resume
	}
	reloaded := make(chan error, 1)
	go func() { reloaded <- store.ReloadFromDisk(t.Context()) }()
	<-read

	refreshed := make(chan error, 1)
	go func() { refreshed <- store.RefreshOAuthToken(t.Context(), ScopeGlobal, "openai") }()
	// Before the fix the refresh completes while the reload is paused.
	// After the fix it waits for the reload, so resume on either signal.
	select {
	case err := <-refreshed:
		refreshed <- err
	case <-time.After(200 * time.Millisecond):
	}
	close(resume)
	require.NoError(t, <-reloaded)
	require.NoError(t, <-refreshed)

	data, err := os.ReadFile(dataPath)
	require.NoError(t, err)
	require.Equal(t, "fresh", gjson.GetBytes(data, "providers.openai.oauth.access_token").String())
	got, _ := store.Config().Providers.Get("openai")
	require.Equal(t, "fresh", got.OAuthToken.AccessToken, "memory must match the saved token")
}
