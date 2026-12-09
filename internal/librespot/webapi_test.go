package librespot

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"orpheus/internal/spotify"
)

func TestListUserPlaylistsPageNegativeOffset(t *testing.T) {
	c := &playlistCatalog{}
	_, err := c.ListUserPlaylistsPage(context.Background(), -1, 50)
	if err == nil {
		t.Fatal("expected error for negative offset")
	}
}

func TestListSavedAlbumsPageNegativeOffset(t *testing.T) {
	c := &playlistCatalog{}
	_, err := c.ListSavedAlbumsPage(context.Background(), -1, 50)
	if err == nil {
		t.Fatal("expected error for negative offset")
	}
}

func TestListPlaylistItemsPageEmptyID(t *testing.T) {
	c := &playlistCatalog{}
	_, err := c.ListPlaylistItemsPage(context.Background(), "", 0, 50)
	if err == nil {
		t.Fatal("expected error for empty playlist ID")
	}
}

func TestListPlaylistItemsPageNegativeOffset(t *testing.T) {
	c := &playlistCatalog{}
	_, err := c.ListPlaylistItemsPage(context.Background(), "abc", -1, 50)
	if err == nil {
		t.Fatal("expected error for negative offset")
	}
}

func TestResolveContextImageURLEmptyID(t *testing.T) {
	c := &playlistCatalog{}
	_, err := c.ResolveContextImageURL(context.Background(), spotify.ContextKindPlaylist, "")
	if err == nil {
		t.Fatal("expected error for empty ID")
	}
}

func TestResolveContextImageURLUnsupportedKind(t *testing.T) {
	c := &playlistCatalog{}
	_, err := c.ResolveContextImageURL(context.Background(), "artist", "some-id")
	if err == nil {
		t.Fatal("expected error for unsupported kind")
	}
}

func TestFallbackWebAPIReturnsTypedHTTPStatusAndRetryAfter(t *testing.T) {
	t.Run("long-429", func(t *testing.T) {
		c := &playlistCatalog{
			doFunc: func(context.Context, string, string, url.Values, []byte) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"120"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"rate limit exceeded"}}`)),
				}, nil
			},
		}
		_, err := c.ListUserPlaylistsPage(context.Background(), 0, 50)
		if err == nil {
			t.Fatal("expected error")
		}
		status, ok := spotify.HTTPStatusFromError(err)
		if !ok || status != http.StatusTooManyRequests {
			t.Fatalf("expected typed 429 status, got %d (ok=%t) err=%v", status, ok, err)
		}
		wait, ok := spotify.RateLimitRetryAfter(err)
		if !ok || wait != 120*time.Second {
			t.Fatalf("expected RetryAfter 120s, got %s (ok=%t)", wait, ok)
		}
		if spotify.IsTransientAPIError(err) {
			t.Fatal("long 429 from fallback catalog must not be transient")
		}
		if diag := spotify.DiagnoseError(err); diag.Category != "rate-limit" || !strings.Contains(diag.NextStep, "2m") {
			t.Fatalf("unexpected diagnosis: %+v", diag)
		}
	})

	t.Run("short-429-retriable", func(t *testing.T) {
		c := &playlistCatalog{
			doFunc: func(context.Context, string, string, url.Values, []byte) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"3"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"try again"}}`)),
				}, nil
			},
		}
		_, err := c.ListSavedAlbumsPage(context.Background(), 0, 50)
		if !spotify.IsRateLimitError(err) || !spotify.IsTransientAPIError(err) {
			t.Fatalf("expected short 429 to be retriable rate limit, err=%v", err)
		}
	})

	t.Run("forbidden-typed", func(t *testing.T) {
		c := &playlistCatalog{
			doFunc: func(context.Context, string, string, url.Values, []byte) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"insufficient scope"}}`)),
				}, nil
			},
		}
		_, err := c.ListPlaylistItemsPage(context.Background(), "pl-1", 0, 50)
		if !spotify.IsForbidden(err) {
			t.Fatalf("expected typed forbidden error, got %v", err)
		}
		var httpErr *spotify.HTTPStatusError
		if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusForbidden {
			t.Fatalf("expected *spotify.HTTPStatusError 403, got %v", err)
		}
		if diag := spotify.DiagnoseError(err); diag.Category != "scope-error" {
			t.Fatalf("expected scope-error diagnosis, got %+v", diag)
		}
	})
}

func TestFallbackWebAPIGetTrackAndAlbumContextAndIDs(t *testing.T) {
	c := &playlistCatalog{
		doFunc: func(_ context.Context, _, path string, _ url.Values, _ []byte) (*http.Response, error) {
			switch path {
			case "v1/tracks/t1":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"id":"t1","name":"Song","artists":[{"id":"ar1","name":"Artist"}],"album":{"id":"al1","name":"Record","images":[{"url":"img"}]}}`)),
				}, nil
			case "v1/albums/al1":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"id":"al1","name":"Record","artists":[{"id":"ar1","name":"Artist"}],"images":[{"url":"alb-img"}]}`)),
				}, nil
			case "v1/me/player/recently-played":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"items":[{"track":{"id":"t2","name":"Recent","duration_ms":1000,"artists":[{"id":"ar2","name":"A2"}],"album":{"id":"al2","name":"RecAlb"}}}]}`)),
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
		},
	}
	ti, err := c.GetTrackContext(context.Background(), "t1")
	if err != nil || ti.AlbumID != "al1" || ti.ArtistID != "ar1" || ti.AlbumName != "Record" || ti.ArtistName != "Artist" {
		t.Fatalf("GetTrackContext = (%+v, %v)", ti, err)
	}
	ai, err := c.GetAlbumContext(context.Background(), "al1")
	if err != nil || ai.AlbumID != "al1" || ai.ArtistID != "ar1" || ai.ImageURL != "alb-img" {
		t.Fatalf("GetAlbumContext = (%+v, %v)", ai, err)
	}
	rec, err := c.ListRecentlyPlayedTracks(context.Background(), 10)
	if err != nil || len(rec) != 1 || rec[0].AlbumID != "al2" || rec[0].ArtistID != "ar2" {
		t.Fatalf("ListRecentlyPlayedTracks = (%+v, %v)", rec, err)
	}
}
