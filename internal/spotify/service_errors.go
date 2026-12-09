package spotify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/spclient"
	spotifyapi "github.com/zmb3/spotify/v2"
)

const maxDiagnosticBytes = 200

// HTTPStatusError represents a typed non-success HTTP response from Spotify
// Web API endpoints (both direct PKCE and fallback librespot proxy paths).
type HTTPStatusError struct {
	Endpoint   string
	StatusCode int
	RetryAfter time.Duration
	Diagnostic string
	Err        error
}

func (e *HTTPStatusError) Error() string {
	prefix := e.Endpoint
	if prefix == "" {
		prefix = "spotify webapi"
	}
	if e.Diagnostic != "" {
		return fmt.Sprintf("%s: status %d: %s", prefix, e.StatusCode, e.Diagnostic)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: status %d: %v", prefix, e.StatusCode, e.Err)
	}
	return fmt.Sprintf("%s: status %d", prefix, e.StatusCode)
}

func (e *HTTPStatusError) Unwrap() error {
	if e.StatusCode == http.StatusTooManyRequests && e.RetryAfter > rateLimitMaxWait {
		return &RateLimitError{RetryAfter: e.RetryAfter}
	}
	return e.Err
}

// NewHTTPStatusError constructs a typed HTTPStatusError from a non-200 response
// with parsed Retry-After and a bounded, sanitized diagnostic string.
func NewHTTPStatusError(endpoint string, resp *http.Response, rawBody []byte) error {
	var statusCode int
	var retryAfter time.Duration
	if resp != nil {
		statusCode = resp.StatusCode
		retryAfter = ParseRetryAfter(resp.Header)
	}
	return &HTTPStatusError{
		Endpoint:   endpoint,
		StatusCode: statusCode,
		RetryAfter: retryAfter,
		Diagnostic: SanitizeHTTPDiagnostic(rawBody),
	}
}

// ParseRetryAfter parses an HTTP Retry-After header (delta-seconds or HTTP-date).
func ParseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(min(secs, math.MaxInt64/int64(time.Second))) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// SanitizeHTTPDiagnostic extracts a safe, single-line bounded error summary
// from a Spotify HTTP error body.
func SanitizeHTTPDiagnostic(rawBody []byte) string {
	if len(rawBody) == 0 {
		return ""
	}
	var wire struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	text := ""
	if json.Unmarshal(rawBody, &wire) == nil {
		text = strings.TrimSpace(wire.Error.Message)
		if text == "" {
			text = strings.TrimSpace(wire.ErrorDescription)
		}
	}
	if text == "" {
		text = strings.TrimSpace(string(rawBody))
	}
	var b strings.Builder
	b.Grow(min(len(text), maxDiagnosticBytes))
	prevSpace := false
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = r == ' '
		if b.Len() >= maxDiagnosticBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func IsTransientAPIError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*RateLimitError](err); ok {
		return false
	}
	if statusErr, ok := errors.AsType[*HTTPStatusError](err); ok {
		if statusErr.StatusCode == http.StatusTooManyRequests {
			return statusErr.RetryAfter <= rateLimitMaxWait
		}
		return statusErr.StatusCode >= 500
	}
	if apiErr, ok := errors.AsType[spotifyapi.Error](err); ok {
		return apiErr.Status == 429 || apiErr.Status >= 500
	}
	if forkHTTP, ok := errors.AsType[*golibrespot.HTTPStatusError](err); ok {
		return forkHTTP.StatusCode == 429 || forkHTTP.StatusCode >= 500
	}
	return false
}

func IsRateLimitError(err error) bool {
	return isRateLimitError(err)
}

// Longer waits are server penalties; sleeping them out masks the 429 as a downstream timeout.
const rateLimitMaxWait = 30 * time.Second

// Surfaces a 429 wait too long to absorb; short waits keep the coalescing retry.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("spotify rate limited, retry after %s", formatRetryAfter(e.RetryAfter))
}

func failFastRateLimit(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	if wait > rateLimitMaxWait {
		return &RateLimitError{RetryAfter: wait}
	}
	if dl, ok := ctx.Deadline(); ok && wait > time.Until(dl) {
		return &RateLimitError{RetryAfter: wait}
	}
	return nil
}

func formatRetryAfter(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int64(d/time.Hour))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int64(d/time.Minute))
	default:
		return fmt.Sprintf("%ds", int64(d/time.Second))
	}
}

func rateLimitNextStep(d time.Duration) string {
	if d >= time.Minute {
		return "rate limited — retry in about " + formatRetryAfter(d)
	}
	return "wait a few seconds and retry"
}

func RateLimitRetryAfter(err error) (time.Duration, bool) {
	if rateLimitErr, ok := errors.AsType[*RateLimitError](err); ok {
		return rateLimitErr.RetryAfter, true
	}
	if statusErr, ok := errors.AsType[*HTTPStatusError](err); ok && statusErr.StatusCode == http.StatusTooManyRequests {
		return statusErr.RetryAfter, true
	}
	if spRateErr, ok := errors.AsType[*spclient.RateLimitedError](err); ok {
		return spRateErr.RetryAfter, true
	}
	return 0, false
}

func RateLimitHint(err error) (string, bool) {
	wait, ok := RateLimitRetryAfter(err)
	if !ok {
		return "", false
	}
	if wait >= time.Minute {
		return "rate limited — retry in about " + formatRetryAfter(wait), true
	}
	return "Run 'orpheus auth login' to use your own API quota.", true
}

func IsForbidden(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := errors.AsType[spotifyapi.Error](err); ok && apiErr.Status == http.StatusForbidden {
		return true
	}
	if statusErr, ok := errors.AsType[*HTTPStatusError](err); ok && statusErr.StatusCode == http.StatusForbidden {
		return true
	}
	if forkHTTP, ok := errors.AsType[*golibrespot.HTTPStatusError](err); ok && forkHTTP.StatusCode == http.StatusForbidden {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(err.Error()), "forbidden")
}

func HTTPStatusFromError(err error) (status int, ok bool) {
	if err == nil {
		return 0, false
	}
	if apiErr, ok := errors.AsType[spotifyapi.Error](err); ok {
		return apiErr.Status, true
	}
	if statusErr, ok := errors.AsType[*HTTPStatusError](err); ok {
		return statusErr.StatusCode, true
	}
	if forkHTTP, ok := errors.AsType[*golibrespot.HTTPStatusError](err); ok {
		return forkHTTP.StatusCode, true
	}
	return 0, false
}

func isRetryableAPIError(err error) bool {
	return IsTransientAPIError(err)
}

func waitForAPIRetry(ctx context.Context, err error, attempt int) error {
	wait := retryDelayForAPIError(attempt)
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
		return err
	}
	if sleepErr := sleepWithContext(ctx, wait); sleepErr != nil {
		return err
	}
	return nil
}

func apiCallWithRetry[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	var zero T
	for attempt := 0; ; attempt++ {
		value, err := fn()
		if err == nil {
			return value, nil
		}
		if isRetryableAPIError(err) && !isRateLimitError(err) && attempt+1 < apiRetryMaxAttempts {
			if waitErr := waitForAPIRetry(ctx, err, attempt); waitErr != nil {
				return zero, waitErr
			}
			continue
		}
		return zero, err
	}
}

func retryDelayForAPIError(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	wait := min(apiRetryInitialDelay*time.Duration(1<<min(attempt, apiRetryExponentCap)), apiRetryMaxDelay)
	return wait
}

func isRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*RateLimitError](err); ok {
		return true
	}
	if statusErr, ok := errors.AsType[*HTTPStatusError](err); ok && statusErr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if apiErr, ok := errors.AsType[spotifyapi.Error](err); ok && apiErr.Status == http.StatusTooManyRequests {
		return true
	}
	if forkHTTP, ok := errors.AsType[*golibrespot.HTTPStatusError](err); ok && forkHTTP.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if _, ok := errors.AsType[*spclient.RateLimitedError](err); ok {
		return true
	}
	return false
}
