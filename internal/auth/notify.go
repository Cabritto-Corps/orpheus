package auth

import (
	"errors"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

const (
	defaultTokenSaveMaxRetries = 3
	defaultTokenSaveRetryBase  = 2 * time.Second
	defaultTokenSaveRetryMax   = 30 * time.Second
)

type TokenChangeFunc func(newToken *oauth2.Token)

type TokenPersistFunc func(newToken *oauth2.Token) error

type TokenPersistErrorFunc func(err error)

// NotifyingTokenSource persists refreshed OAuth tokens in strict freshness
// order: a token is marked persisted only after a successful atomic save,
// concurrent callers for the same token coalesce, newer refreshes supersede
// older ones, and failed saves retry with bounded backoff while surfacing
// redacted warnings.
type NotifyingTokenSource struct {
	inner      oauth2.TokenSource
	persist    TokenPersistFunc
	onError    TokenPersistErrorFunc
	maxRetries int
	retryBase  time.Duration
	now        func() time.Time

	mu             sync.Mutex
	saveMu         sync.Mutex
	persistedToken string
	latestToken    string
	latestExpiry   time.Time
	latestSeq      uint64
	queuedToken    *oauth2.Token
	queuedSeq      uint64
	saveInFlight   bool
	failCount      int
	nextRetryAt    time.Time
}

func NewNotifyingTokenSourceWithInitial(src oauth2.TokenSource, fn TokenChangeFunc, initialAccessToken string) *NotifyingTokenSource {
	var persist TokenPersistFunc
	if fn != nil {
		persist = func(t *oauth2.Token) error {
			fn(t)
			return nil
		}
	}
	return NewPersistingTokenSource(src, persist, nil, initialAccessToken)
}

func NewPersistingTokenSource(src oauth2.TokenSource, persist TokenPersistFunc, onError TokenPersistErrorFunc, initialAccessToken string) *NotifyingTokenSource {
	return &NotifyingTokenSource{
		inner:          src,
		persist:        persist,
		onError:        onError,
		maxRetries:     defaultTokenSaveMaxRetries,
		retryBase:      defaultTokenSaveRetryBase,
		now:            time.Now,
		persistedToken: initialAccessToken,
		latestToken:    initialAccessToken,
	}
}

func (n *NotifyingTokenSource) Token() (*oauth2.Token, error) {
	t, err := n.inner.Token()
	if err != nil {
		return nil, err
	}
	if t == nil || n.persist == nil {
		return t, nil
	}

	seq, candidate, shouldSave := n.prepareSave(t)
	if !shouldSave {
		return t, nil
	}
	n.runOrderedSave(seq, candidate)
	return t, nil
}

func (n *NotifyingTokenSource) prepareSave(t *oauth2.Token) (uint64, *oauth2.Token, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if t.AccessToken == n.persistedToken {
		return 0, nil, false
	}

	// Never let an older refresh overwrite a newer credential.
	if n.latestToken != "" && t.AccessToken != n.latestToken &&
		!n.latestExpiry.IsZero() && !t.Expiry.IsZero() && t.Expiry.Before(n.latestExpiry) {
		return 0, nil, false
	}

	isNewToken := t.AccessToken != n.latestToken
	if isNewToken {
		n.latestToken = t.AccessToken
		n.latestExpiry = t.Expiry
		n.latestSeq++
		n.failCount = 0
		n.nextRetryAt = time.Time{}
	} else {
		if n.failCount >= n.maxRetries {
			return 0, nil, false
		}
		if !n.nextRetryAt.IsZero() && n.now().Before(n.nextRetryAt) {
			return 0, nil, false
		}
	}

	cp := cloneOAuthToken(t)
	if n.saveInFlight {
		if isNewToken {
			n.queuedToken = cp
			n.queuedSeq = n.latestSeq
		}
		return 0, nil, false
	}
	n.saveInFlight = true
	return n.latestSeq, cp, true
}

func (n *NotifyingTokenSource) runOrderedSave(seq uint64, candidate *oauth2.Token) {
	n.saveMu.Lock()
	defer n.saveMu.Unlock()

	for {
		n.mu.Lock()
		stale := seq < n.latestSeq
		n.mu.Unlock()

		var err error
		if !stale {
			err = n.persist(candidate)
		}

		n.mu.Lock()
		isCurrent := seq == n.latestSeq
		if !stale {
			if err == nil {
				if isCurrent {
					n.persistedToken = candidate.AccessToken
					n.failCount = 0
					n.nextRetryAt = time.Time{}
				}
			} else if isCurrent {
				n.failCount++
				backoff := min(n.retryBase<<min(n.failCount-1, 4), defaultTokenSaveRetryMax)
				n.nextRetryAt = n.now().Add(backoff)
			}
		}

		nextCandidate := n.queuedToken
		nextSeq := n.queuedSeq
		n.queuedToken = nil
		n.queuedSeq = 0
		if nextCandidate == nil {
			n.saveInFlight = false
		}
		n.mu.Unlock()

		if !stale && err != nil && n.onError != nil {
			n.onError(RedactTokenError(err, candidate.AccessToken, candidate.RefreshToken))
		}

		if nextCandidate == nil {
			return
		}
		candidate = nextCandidate
		seq = nextSeq
	}
}

func cloneOAuthToken(t *oauth2.Token) *oauth2.Token {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

// RedactTokenError removes any raw OAuth access or refresh token strings from an
// error message before logging or displaying it.
func RedactTokenError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, secret, "[redacted]")
	}
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}

var _ oauth2.TokenSource = (*NotifyingTokenSource)(nil)
