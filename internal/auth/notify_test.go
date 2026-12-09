package auth

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type mockTokenSource struct {
	token *oauth2.Token
	err   error
}

func (m *mockTokenSource) Token() (*oauth2.Token, error) {
	return m.token, m.err
}

func TestNotifyingCallsOnChange(t *testing.T) {
	called := false
	var got *oauth2.Token

	src := &mockTokenSource{token: &oauth2.Token{AccessToken: "new-token"}}
	nts := NewNotifyingTokenSourceWithInitial(src, func(tk *oauth2.Token) {
		called = true
		got = tk
	}, "old-token")

	result, err := nts.Token()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Fatal("expected onChange to be called")
	}
	if got.AccessToken != "new-token" {
		t.Fatalf("expected new-token, got %s", got.AccessToken)
	}
	if result.AccessToken != "new-token" {
		t.Fatalf("expected new-token, got %s", result.AccessToken)
	}
}

func TestNotifyingSkipsWhenUnchanged(t *testing.T) {
	called := false

	src := &mockTokenSource{token: &oauth2.Token{AccessToken: "same"}}
	nts := NewNotifyingTokenSourceWithInitial(src, func(tk *oauth2.Token) {
		called = true
	}, "same")

	_, err := nts.Token()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called {
		t.Fatal("expected onChange NOT to be called when token unchanged")
	}
}

func TestNotifyingNilOnChange(t *testing.T) {
	src := &mockTokenSource{token: &oauth2.Token{AccessToken: "new"}}
	nts := NewNotifyingTokenSourceWithInitial(src, nil, "old")

	_, err := nts.Token()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestNotifyingPropagatesError(t *testing.T) {
	src := &mockTokenSource{err: fmt.Errorf("token source failed")}
	nts := NewNotifyingTokenSourceWithInitial(src, nil, "")

	_, err := nts.Token()
	if err == nil {
		t.Fatal("expected error from inner token source")
	}
}

func TestPersistingTokenSourceRetriesFailedSaveAndRedactsWarning(t *testing.T) {
	now := time.Now()
	var attempts atomic.Int32
	var warnings []string

	src := &mockTokenSource{token: &oauth2.Token{
		AccessToken:  "secret-access-token-123",
		RefreshToken: "secret-refresh-token-456",
		Expiry:       now.Add(time.Hour),
	}}
	nts := NewPersistingTokenSource(src, func(tk *oauth2.Token) error {
		if attempts.Add(1) == 1 {
			return fmt.Errorf("disk full saving %s / %s", tk.AccessToken, tk.RefreshToken)
		}
		return nil
	}, func(err error) {
		warnings = append(warnings, err.Error())
	}, "initial-token")
	nts.now = func() time.Time { return now }

	// First call fails save: must NOT mark persisted and must redact secrets from warning.
	if _, err := nts.Token(); err != nil {
		t.Fatalf("Token() should still return valid token when persist fails: %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 save attempt, got %d", attempts.Load())
	}
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d", len(warnings))
	}
	if strings.Contains(warnings[0], "secret-access-token-123") || strings.Contains(warnings[0], "secret-refresh-token-456") {
		t.Fatalf("warning leaked raw token secret: %q", warnings[0])
	}

	// Immediate second call within backoff window must coalesce without hitting disk.
	if _, err := nts.Token(); err != nil {
		t.Fatalf("Token() during backoff: %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected retry to wait for backoff, got %d attempts", attempts.Load())
	}

	// Advance past backoff: retry succeeds and marks token persisted.
	now = now.Add(defaultTokenSaveRetryBase + time.Second)
	if _, err := nts.Token(); err != nil {
		t.Fatalf("Token() after backoff: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected retry attempt 2 to run and succeed, got %d", attempts.Load())
	}

	// Further calls for the same persisted token must not save again.
	now = now.Add(time.Minute)
	if _, err := nts.Token(); err != nil {
		t.Fatalf("Token() after persist: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("persisted token should not be saved again, got %d attempts", attempts.Load())
	}
}

func TestPersistingTokenSourceBoundsSameTokenRetries(t *testing.T) {
	now := time.Now()
	var attempts atomic.Int32
	src := &mockTokenSource{token: &oauth2.Token{AccessToken: "stuck-token"}}
	nts := NewPersistingTokenSource(src, func(*oauth2.Token) error {
		attempts.Add(1)
		return errors.New("permission denied")
	}, nil, "old")
	nts.now = func() time.Time { return now }

	for range defaultTokenSaveMaxRetries + 5 {
		if _, err := nts.Token(); err != nil {
			t.Fatalf("Token(): %v", err)
		}
		now = now.Add(time.Minute)
	}
	if got := attempts.Load(); got != defaultTokenSaveMaxRetries {
		t.Fatalf("expected retries capped at %d, got %d", defaultTokenSaveMaxRetries, got)
	}
}

func TestPersistingTokenSourceOrdersWritesNewerWins(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore(filepath.Join(dir, "token.json"))

	base := time.Now()
	t1 := &oauth2.Token{AccessToken: "token-older", Expiry: base.Add(10 * time.Minute)}
	t2 := &oauth2.Token{AccessToken: "token-newer", Expiry: base.Add(60 * time.Minute)}

	var curMu sync.Mutex
	cur := t1
	src := &funcTokenSource{fn: func() (*oauth2.Token, error) {
		curMu.Lock()
		defer curMu.Unlock()
		return cur, nil
	}}

	t1Entered := make(chan struct{})
	t1Release := make(chan struct{})
	var firstSaved atomic.Bool
	nts := NewPersistingTokenSource(src, func(tk *oauth2.Token) error {
		if tk.AccessToken == "token-older" && firstSaved.CompareAndSwap(false, true) {
			close(t1Entered)
			<-t1Release
		}
		return store.Save(tk)
	}, nil, "initial")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = nts.Token()
	}()
	<-t1Entered

	// While older refresh is saving, newer refresh arrives and queues behind saveMu.
	curMu.Lock()
	cur = t2
	curMu.Unlock()
	if _, err := nts.Token(); err != nil {
		t.Fatalf("Token(t2): %v", err)
	}
	close(t1Release)
	wg.Wait()

	// After both finish, an even later call returning older t1 must NOT overwrite t2.
	curMu.Lock()
	cur = t1
	curMu.Unlock()
	if _, err := nts.Token(); err != nil {
		t.Fatalf("Token(stale t1): %v", err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.AccessToken != "token-newer" {
		t.Fatalf("on-disk token = %q, want token-newer (older refresh must not overwrite newer)", loaded.AccessToken)
	}
}

type funcTokenSource struct {
	fn func() (*oauth2.Token, error)
}

func (f *funcTokenSource) Token() (*oauth2.Token, error) { return f.fn() }
