package config

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRefreshOAuthToken_ConcurrentRotatingRefresh reproduces AUTH-1: two
// refreshes of a rotating token race. The provider revokes refresh-1 once
// it has been used, so the second exchange fails. Without in-process
// deduplication the loser returns that failure before the winner persists
// its token, even though a fresh token is about to be available.
func TestRefreshOAuthToken_ConcurrentRotatingRefresh(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	winnerStarted, resumeWinner := make(chan struct{}), make(chan struct{})
	loserArrived := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(winnerStarted)
			<-resumeWinner
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"fresh","refresh_token":"refresh-2","expires_in":3600}`)
			return
		}
		close(loserArrived)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
	}))
	t.Cleanup(srv.Close)

	old := chatGPTToken("old")
	old.ExpiresAt = time.Now().Add(-time.Minute).Unix()
	old.Client.TokenURL = srv.URL
	store, disk := chatGPTStore(t,
		`{"providers":{"openai":{"oauth":{"access_token":"old","refresh_token":"refresh-1"}}}}`,
		ProviderConfig{APIKey: "old", OAuthToken: old})

	winner := make(chan error, 1)
	go func() { winner <- store.RefreshOAuthToken(t.Context(), ScopeGlobal, "openai") }()
	<-winnerStarted

	loser := make(chan error, 1)
	go func() { loser <- store.RefreshOAuthToken(t.Context(), ScopeGlobal, "openai") }()

	// Before the fix the loser reaches the provider, is rejected and
	// returns while the winner is still blocked. After the fix the loser
	// waits for the winner, so give it a moment to arrive before resuming.
	var loserErr error
	loserDone := false
	select {
	case <-loserArrived:
		loserErr = <-loser
		loserDone = true
	case <-time.After(200 * time.Millisecond):
	}
	close(resumeWinner)
	require.NoError(t, <-winner)
	if !loserDone {
		loserErr = <-loser
	}
	require.NoError(t, loserErr, "the losing refresh must adopt the winner's token")
	require.EqualValues(t, 1, requests.Load(), "only one exchange may use refresh-1")
	require.Equal(t, "fresh", disk().Get("oauth.access_token").String())
	got, _ := store.Config().Providers.Get("openai")
	require.Equal(t, "fresh", got.APIKey)
}

// TestRefreshOAuthToken_KeepsConcurrentProviderEdit reproduces CFG-2:
// applyToken used to write back the provider config snapshot taken when
// the refresh started, discarding edits made while the exchange ran.
func TestRefreshOAuthToken_KeepsConcurrentProviderEdit(t *testing.T) {
	t.Parallel()

	started, resume := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-resume
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"fresh","refresh_token":"refresh-2","expires_in":3600}`)
	}))
	t.Cleanup(srv.Close)

	old := chatGPTToken("old")
	old.ExpiresAt = time.Now().Add(-time.Minute).Unix()
	old.Client.TokenURL = srv.URL
	store, _ := chatGPTStore(t,
		`{"providers":{"openai":{"oauth":{"access_token":"old","refresh_token":"refresh-1"}}}}`,
		ProviderConfig{APIKey: "old", OAuthToken: old, Name: "before"})

	done := make(chan error, 1)
	go func() { done <- store.RefreshOAuthToken(t.Context(), ScopeGlobal, "openai") }()
	<-started
	edited, _ := store.Config().Providers.Get("openai")
	edited.Name = "edited"
	store.Config().Providers.Set("openai", edited)
	close(resume)
	require.NoError(t, <-done)

	got, _ := store.Config().Providers.Get("openai")
	require.Equal(t, "fresh", got.APIKey)
	require.Equal(t, "edited", got.Name, "the refresh must not revert a concurrent provider edit")
}
