package spotify

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	spotifyapi "github.com/zmb3/spotify/v2"
)

func TestIsForbidden(t *testing.T) {
	if !IsForbidden(spotifyapi.Error{Status: 403, Message: "forbidden"}) {
		t.Fatal("expected spotify 403 to be forbidden")
	}
	if !IsForbidden(&HTTPStatusError{StatusCode: 403, Err: spotifyapi.Error{Status: 403, Message: "forbidden"}}) {
		t.Fatal("expected wrapped 403 to be forbidden")
	}
	if IsForbidden(errors.New("playlist named forbidden love failed")) {
		t.Fatal("untyped error containing substring 'forbidden' must not classify as 403")
	}
}

func TestRetryDelayForAPIErrorCapsAtMax(t *testing.T) {
	wait := retryDelayForAPIError(99)
	if wait != apiRetryMaxDelay {
		t.Fatalf("expected retry delay to cap at %s, got %s", apiRetryMaxDelay, wait)
	}
	if retryDelayForAPIError(0) <= 0*time.Millisecond {
		t.Fatal("expected positive retry delay")
	}
}

func TestAPICallWithRetryRetriesTransientThenSucceeds(t *testing.T) {
	attempts := 0
	start := time.Now()
	got, err := apiCallWithRetry(context.Background(), func() (int, error) {
		attempts++
		if attempts == 1 {
			return 0, spotifyapi.Error{Status: 500, Message: "server error"}
		}
		return 42, nil
	})
	if err != nil {
		t.Fatalf("expected retry to eventually succeed, got error: %v", err)
	}
	if got != 42 {
		t.Fatalf("expected value from successful retry, got %d", got)
	}
	if attempts != 2 {
		t.Fatalf("expected exactly one retry, got %d attempts", attempts)
	}
	if elapsed := time.Since(start); elapsed < apiRetryInitialDelay {
		t.Fatalf("expected backoff wait before retry, got elapsed=%s", elapsed)
	}
}

func TestAPICallWithRetryDoesNotRetryRateLimit(t *testing.T) {
	attempts := 0
	_, err := apiCallWithRetry(context.Background(), func() (int, error) {
		attempts++
		return 0, spotifyapi.Error{Status: 429, Message: "too many requests"}
	})
	if err == nil {
		t.Fatal("expected rate-limit error to be returned")
	}
	if attempts != 1 {
		t.Fatalf("expected rate-limit error to skip retries, got %d attempts", attempts)
	}
}

func TestWaitForAPIRetryReturnsOriginalErrorWhenDeadlineTooSoon(t *testing.T) {
	orig := errors.New("boom")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	start := time.Now()
	got := waitForAPIRetry(ctx, orig, 0)
	if !errors.Is(got, orig) {
		t.Fatalf("expected original error when retry wait exceeds deadline, got %v", got)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("expected fast return when retry cannot fit deadline, got %s", elapsed)
	}
}

func TestHTTPStatusErrorShortVsLongRateLimitAndDiagnosis(t *testing.T) {
	shortResp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"5"}},
	}
	shortErr := NewHTTPStatusError("webapi playlists", shortResp, []byte(`{"error":{"message":"slow down"}}`))
	if !IsRateLimitError(shortErr) {
		t.Fatal("short 429 must be classified as rate limit")
	}
	if !IsTransientAPIError(shortErr) {
		t.Fatal("short 429 (<=30s) must remain retriable/transient")
	}
	if d, ok := RateLimitRetryAfter(shortErr); !ok || d != 5*time.Second {
		t.Fatalf("expected RetryAfter 5s, got %s (ok=%t)", d, ok)
	}
	if status, ok := HTTPStatusFromError(shortErr); !ok || status != http.StatusTooManyRequests {
		t.Fatalf("expected status 429, got %d (ok=%t)", status, ok)
	}
	if diag := DiagnoseError(shortErr); diag.Category != "rate-limit" || diag.APIStatus != 429 || !strings.Contains(diag.NextStep, "few seconds") {
		t.Fatalf("unexpected short 429 diagnosis: %+v", diag)
	}

	longResp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"3600"}},
	}
	longErr := NewHTTPStatusError("webapi playlists", longResp, []byte(`{"error":{"message":"penalty"}}`))
	if !IsRateLimitError(longErr) {
		t.Fatal("long 429 must be classified as rate limit")
	}
	if IsTransientAPIError(longErr) {
		t.Fatal("wait-too-long 429 (>30s) must NOT be transient/auto-retried")
	}
	if _, ok := errors.AsType[*RateLimitError](longErr); !ok {
		t.Fatal("wait-too-long 429 must unwrap to *RateLimitError")
	}
	if diag := DiagnoseError(longErr); diag.Category != "rate-limit" || !strings.Contains(diag.NextStep, "1h") {
		t.Fatalf("unexpected long 429 diagnosis: %+v", diag)
	}

	// Typed fork errors and untyped text must classify cleanly without substring misfires.
	if diag := DiagnoseError(golibrespot.ErrMediaRestricted); diag.Category != "media-restricted" {
		t.Fatalf("expected media-restricted, got %+v", diag)
	}
	if diag := DiagnoseError(errors.New("track titled rate limit love failed")); diag.Category != "unknown" {
		t.Fatalf("untyped text should not misfire as rate-limit, got %+v", diag)
	}
}

func TestSanitizeHTTPDiagnosticBoundsAndStripsControlChars(t *testing.T) {
	noisy := "line1\r\n\x1b[31m" + strings.Repeat("a", 300)
	got := SanitizeHTTPDiagnostic([]byte(noisy))
	if len(got) > maxDiagnosticBytes {
		t.Fatalf("diagnostic exceeded cap: len=%d", len(got))
	}
	if strings.ContainsAny(got, "\r\n\x1b") {
		t.Fatalf("diagnostic kept control characters: %q", got)
	}
}

func TestParseRetryAfterCapsDurationOverflow(t *testing.T) {
	h := http.Header{"Retry-After": []string{"9223372036854775807"}}
	if got, want := ParseRetryAfter(h), time.Duration(math.MaxInt64/int64(time.Second))*time.Second; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
