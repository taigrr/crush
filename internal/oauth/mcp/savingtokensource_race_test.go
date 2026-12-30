package mcpoauth

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// gatedSource returns tokens in call order; the first call blocks after
// fetching until release is closed, modelling a caller descheduled between
// src.Token and the compare.
type gatedSource struct {
	mu      sync.Mutex
	calls   int
	toks    []*oauth2.Token
	entered chan struct{}
	release chan struct{}
}

func (g *gatedSource) Token() (*oauth2.Token, error) {
	g.mu.Lock()
	i := g.calls
	g.calls++
	g.mu.Unlock()
	if i == 0 {
		close(g.entered)
		<-g.release
	}
	return g.toks[i], nil
}

// TestSavingTokenSource_ConcurrentNoStaleOverwrite reproduces OA-4 and
// OA-5: a slow Token call holding an older token must not persist it after
// a concurrent call persisted the newer one, and no token is saved twice.
func TestSavingTokenSource_ConcurrentNoStaleOverwrite(t *testing.T) {
	t.Parallel()

	now := time.Now()
	initial := &oauth2.Token{AccessToken: "v0", Expiry: now}
	older := &oauth2.Token{AccessToken: "v1", Expiry: now.Add(time.Hour)}
	newer := &oauth2.Token{AccessToken: "v2", Expiry: now.Add(2 * time.Hour)}
	src := &gatedSource{
		toks:    []*oauth2.Token{older, newer, newer},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}

	var mu sync.Mutex
	var saved []string
	savedCh := make(chan string, 8)
	ts := NewSavingTokenSource(src, nil, initial, func(_ *oauth2.Config, tok *oauth2.Token) {
		mu.Lock()
		saved = append(saved, tok.AccessToken)
		mu.Unlock()
		savedCh <- tok.AccessToken
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = ts.Token()
	}()
	<-src.entered

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = ts.Token()
	}()
	// On the unfixed code the second call saves v2 while the first is
	// parked; with the fix it waits behind the first call.
	select {
	case <-savedCh:
	case <-time.After(200 * time.Millisecond):
	}
	close(src.release)
	wg.Wait()

	// A third call returns v2 again and must not re-save it.
	_, err := ts.Token()
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, saved)
	require.Equal(t, "v2", saved[len(saved)-1], "older token overwrote newer: %v", saved)
	counts := map[string]int{}
	for _, s := range saved {
		counts[s]++
	}
	for k, n := range counts {
		require.Equal(t, 1, n, "token %s saved %d times: %v", k, n, saved)
	}
}
