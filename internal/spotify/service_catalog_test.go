package spotify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func httpJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

func TestListAlbumTracksPageHTTPStatus(t *testing.T) {
	t.Run("success path and pagination", func(t *testing.T) {
		var request *http.Request
		s := &Service{itemsHTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			request = req
			return httpJSONResponse(http.StatusOK, `{"items":[{"id":"track-1","name":"Song One","duration_ms":123000,"artists":[{"name":"Artist One"},{"name":"Guest"}]},{"id":"track-2","name":"Song Two","duration_ms":234000,"artists":[{"name":"Artist Two"}]}],"next":"https://api.spotify.com/v1/albums/album-id/tracks?offset=27&limit=2"}`), nil
		})}}

		page, err := s.ListAlbumTracksPage(context.Background(), "album-id", 25, 2)
		if err != nil {
			t.Fatalf("ListAlbumTracksPage: %v", err)
		}
		if request == nil || request.Method != http.MethodGet || request.URL.Path != "/v1/albums/album-id/tracks" || request.URL.Query().Get("offset") != "25" || request.URL.Query().Get("limit") != "2" {
			t.Fatalf("unexpected album tracks request: %+v", request)
		}
		if page.Offset != 25 || page.Limit != 2 || page.NextOffset != 27 || !page.HasMore {
			t.Fatalf("pagination was not preserved: %+v", page)
		}
		if len(page.ItemIDs) != 2 || page.ItemIDs[0] != "track-1" || page.ItemIDs[1] != "track-2" {
			t.Fatalf("unexpected track ids: %#v", page.ItemIDs)
		}
		if len(page.ItemInfos) != 2 || page.ItemInfos[0].Artist != "Artist One, Guest" || page.ItemInfos[0].DurationMS != 123000 || page.ItemInfos[1].Name != "Song Two" {
			t.Fatalf("unexpected track information: %#v", page.ItemInfos)
		}
	})

	for _, tt := range []struct {
		status   int
		message  string
		category string
	}{
		{status: http.StatusUnauthorized, message: "unauthorized", category: "auth-error"},
		{status: http.StatusForbidden, message: "user is not allowed", category: "forbidden"},
	} {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			s := &Service{itemsHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return httpJSONResponse(tt.status, `{"error":{"message":"`+tt.message+`"}}`), nil
			})}}
			_, err := s.ListAlbumTracksPage(context.Background(), "album-id", 0, 50)
			if err == nil {
				t.Fatal("expected HTTP status error")
			}
			var statusErr *HTTPStatusError
			if !errors.As(err, &statusErr) || statusErr.Endpoint != "webapi album tracks" || statusErr.StatusCode != tt.status {
				t.Fatalf("error was not a typed album status error: %#v (%v)", statusErr, err)
			}
			status, ok := HTTPStatusFromError(err)
			if !ok || status != tt.status {
				t.Fatalf("HTTPStatusFromError = %d, %t; want %d", status, ok, tt.status)
			}
			diagnosis := DiagnoseError(err)
			if diagnosis.Category != tt.category || diagnosis.APIStatus != tt.status {
				t.Fatalf("unexpected HTTP diagnosis: %+v", diagnosis)
			}
		})
	}

	t.Run("429 retry after", func(t *testing.T) {
		s := &Service{itemsHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			resp := httpJSONResponse(http.StatusTooManyRequests, `{"error":{"message":"slow down"}}`)
			resp.Header.Set("Retry-After", "75")
			return resp, nil
		})}}
		_, err := s.ListAlbumTracksPage(context.Background(), "album-id", 0, 50)
		if err == nil {
			t.Fatal("expected HTTP status error")
		}
		if status, ok := HTTPStatusFromError(err); !ok || status != http.StatusTooManyRequests {
			t.Fatalf("HTTPStatusFromError = %d, %t; want 429", status, ok)
		}
		if !IsRateLimitError(err) {
			t.Fatal("429 was not classified as rate limit")
		}
		if wait, ok := RateLimitRetryAfter(err); !ok || wait != 75*time.Second {
			t.Fatalf("RateLimitRetryAfter = %s, %t; want 75s", wait, ok)
		}
		if diagnosis := DiagnoseError(err); diagnosis.Category != "rate-limit" || diagnosis.APIStatus != http.StatusTooManyRequests {
			t.Fatalf("unexpected 429 diagnosis: %+v", diagnosis)
		}
	})

	t.Run("noisy body diagnostic", func(t *testing.T) {
		body := strings.Repeat("Spotify rejected this request\n", 40)
		s := &Service{itemsHTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return httpJSONResponse(http.StatusBadGateway, body), nil
		})}}
		_, err := s.ListAlbumTracksPage(context.Background(), "album-id", 0, 50)
		if err == nil {
			t.Fatal("expected HTTP status error")
		}
		var statusErr *HTTPStatusError
		if !errors.As(err, &statusErr) {
			t.Fatalf("error was not typed: %v", err)
		}
		if len(statusErr.Diagnostic) > maxDiagnosticBytes || strings.ContainsAny(statusErr.Diagnostic, "\r\n") || strings.Contains(err.Error(), "\n") {
			t.Fatalf("noisy body produced an unbounded or multiline diagnostic: %q", err)
		}
		if strings.Contains(statusErr.Diagnostic, "Spotify rejected this request\n") {
			t.Fatalf("diagnostic retained a raw line break: %q", statusErr.Diagnostic)
		}
	})
}

func TestSavedTracksPreserveAllArtistsAndCover(t *testing.T) {
	s := &Service{itemsHTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/me/tracks" {
			t.Fatalf("unexpected saved tracks endpoint: %s", req.URL.Path)
		}
		return httpJSONResponse(http.StatusOK, `{
			"items": [{"track": {"id":"song", "name":"Saved song", "duration_ms":180000,
				"artists":[{"name":"zTokyo"},{"name":"Guest Singer"}],
				"album":{"images":[{"url":"cover-url", "width":640, "height":640}]}}}],
			"next":null
		}`), nil
	})}}
	page, err := s.ListSavedTracksPage(context.Background(), 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.ItemInfos) != 1 || page.ItemInfos[0].Artist != "zTokyo, Guest Singer" || page.ItemInfos[0].ImageURL != "cover-url" {
		t.Fatalf("saved song metadata lost: %#v", page)
	}
}

func TestRecentlyPlayedTracksParseTrackMetadata(t *testing.T) {
	s := &Service{itemsHTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/me/player/recently-played" || req.URL.Query().Get("limit") != "50" {
			t.Fatalf("unexpected recently played request: %s", req.URL.String())
		}
		return httpJSONResponse(http.StatusOK, `{
			"items": [{"track": {"id":"recent", "name":"Recent song", "duration_ms":180000,
				"artists":[{"name":"Artist One"},{"name":"Artist Two"}],
				"album":{"name":"Recent album", "images":[{"url":"recent-cover", "width":640, "height":640}]}}}]
		}`), nil
	})}}
	tracks, err := s.ListRecentlyPlayedTracks(context.Background(), 90)
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 || tracks[0].ID != "recent" || tracks[0].Artist != "Artist One, Artist Two" || tracks[0].Album != "Recent album" || tracks[0].ImageURL != "recent-cover" {
		t.Fatalf("recent track metadata lost: %#v", tracks)
	}
}

func TestListPlaylistItemsPageParsesItemAndTrack(t *testing.T) {
	s := &Service{
		itemsHTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/playlists/pl/items" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				}
				return httpJSONResponse(http.StatusOK, `{
					"items":[
						{"item":{"id":"item-1","name":"Song A","duration_ms":1000,"artists":[{"name":"Artist A"}]}},
						{"item":{"id":"track-2","name":"Song B","duration_ms":2000,"artists":[{"name":"Artist B"},{"name":"Guest Artist"}],"album":{"images":[{"url":"track-cover","width":640,"height":640}]}}}
					],
					"next":"https://api.spotify.com/v1/playlists/pl/items?offset=2&limit=2"
				}`), nil
			}),
		},
	}

	page, err := s.ListPlaylistItemsPage(context.Background(), "pl", 0, 2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.ItemIDs) != 2 || page.ItemIDs[0] != "item-1" || page.ItemIDs[1] != "track-2" {
		t.Fatalf("unexpected ids: %#v", page.ItemIDs)
	}
	if len(page.ItemInfos) != 2 || page.ItemInfos[1].Artist != "Artist B, Guest Artist" || page.ItemInfos[1].ImageURL != "track-cover" {
		t.Fatalf("unexpected infos: %#v", page.ItemInfos)
	}
	if !page.HasMore {
		t.Fatal("expected hasMore true")
	}
}

func TestListUserPlaylistsPageUsesItemsAndTracksTotals(t *testing.T) {
	s := &Service{
		itemsHTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/me/playlists" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				}
				return httpJSONResponse(http.StatusOK, `{
					"items":[
						{"id":"p1","name":"P1","uri":"spotify:playlist:p1","owner":{"id":"u1","display_name":"U1"},"images":[],"collaborative":false,"items":{"total":5},"tracks":{"total":3}},
						{"id":"p2","name":"P2","uri":"spotify:playlist:p2","owner":{"id":"u2","display_name":"U2"},"images":[],"collaborative":true,"tracks":{"total":7}}
					],
					"next":null
				}`), nil
			}),
		},
	}

	page, err := s.ListUserPlaylistsPage(context.Background(), 0, 2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("expected 2 playlists, got %d", len(page.Items))
	}
	if page.Items[0].TrackCount != 5 || page.Items[1].TrackCount != 7 {
		t.Fatalf("unexpected track counts: %d, %d", page.Items[0].TrackCount, page.Items[1].TrackCount)
	}
}

func TestListUserPlaylistsPageRequiresItemsHTTPClient(t *testing.T) {
	s := &Service{}
	_, err := s.ListUserPlaylistsPage(context.Background(), 0, 5)
	if err == nil || !strings.Contains(err.Error(), "items http client is not configured") {
		t.Fatalf("expected items http client error, got %v", err)
	}
}

func TestResolveContextImageURLPlaylist(t *testing.T) {
	s := &Service{
		itemsHTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/playlists/pl/images" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				}
				return httpJSONResponse(http.StatusOK, `[{"url":"https://i.scdn.co/image/p1"}]`), nil
			}),
		},
	}
	url, err := s.ResolveContextImageURL(context.Background(), ContextKindPlaylist, "pl")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "https://i.scdn.co/image/p1" {
		t.Fatalf("unexpected URL: %q", url)
	}
}

func TestResolveContextImageURLAlbum(t *testing.T) {
	s := &Service{
		itemsHTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/albums" || req.URL.Query().Get("ids") != "alb" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				}
				return httpJSONResponse(http.StatusOK, `{"albums":[{"id":"alb","images":[{"url":"https://i.scdn.co/image/a1"}]}]}`), nil
			}),
		},
	}
	url, err := s.ResolveContextImageURL(context.Background(), ContextKindAlbum, "alb")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if url != "https://i.scdn.co/image/a1" {
		t.Fatalf("unexpected URL: %q", url)
	}
}

func TestPickDisplayImageURLPrefersLargest(t *testing.T) {
	images := []PlaylistImage{
		{URL: "https://i.scdn.co/image/large", Width: 640, Height: 640},
		{URL: "https://i.scdn.co/image/mid", Width: 300, Height: 300},
		{URL: "https://i.scdn.co/image/small", Width: 64, Height: 64},
	}
	if got := pickDisplayImageURL(images); got != "https://i.scdn.co/image/large" {
		t.Fatalf("expected largest image, got %q", got)
	}
}

func TestPickDisplayImageURLFallsThrough(t *testing.T) {
	if got := pickDisplayImageURL([]PlaylistImage{{URL: "https://i.scdn.co/image/only", Width: 640}}); got != "https://i.scdn.co/image/only" {
		t.Fatalf("expected single image fallthrough, got %q", got)
	}
	if got := pickDisplayImageURL([]PlaylistImage{{URL: "https://i.scdn.co/image/unsized"}}); got != "https://i.scdn.co/image/unsized" {
		t.Fatalf("expected unsized fallthrough, got %q", got)
	}
	if got := pickDisplayImageURL([]PlaylistImage{{URL: "https://i.scdn.co/image/tiny", Width: 64}}); got != "https://i.scdn.co/image/tiny" {
		t.Fatalf("expected tiny-only fallthrough, got %q", got)
	}
	if got := pickDisplayImageURL(nil); got != "" {
		t.Fatalf("expected empty result, got %q", got)
	}
}

func TestResolveAlbumImagesBatchesTwentyPerRequest(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	s := &Service{
		itemsHTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/albums" {
					t.Errorf("unexpected request: %s %s", req.Method, req.URL.String())
					return httpJSONResponse(http.StatusBadRequest, `{}`), nil
				}
				mu.Lock()
				requests++
				mu.Unlock()
				ids := strings.Split(req.URL.Query().Get("ids"), ",")
				if len(ids) > albumBatchMaxIDs {
					t.Errorf("batch exceeds %d ids: %d", albumBatchMaxIDs, len(ids))
				}
				var sb strings.Builder
				sb.WriteString(`{"albums":[`)
				for i, id := range ids {
					if i > 0 {
						sb.WriteString(`,`)
					}
					fmt.Fprintf(&sb, `{"id":%q,"images":[{"url":%q,"width":640},{"url":%q,"width":300}]}`, id, "https://i.scdn.co/image/"+id+"/large", "https://i.scdn.co/image/"+id+"/mid")
				}
				sb.WriteString(`]}`)
				return httpJSONResponse(http.StatusOK, sb.String()), nil
			}),
		},
	}
	const total = 25
	type outcome struct {
		url string
		err error
	}
	results := make([]outcome, total)
	var resMu sync.Mutex
	var wg sync.WaitGroup
	for i := range total {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("album-%02d", i)
			url, err := s.ResolveContextImageURL(context.Background(), ContextKindAlbum, id)
			resMu.Lock()
			results[i] = outcome{url: url, err: err}
			resMu.Unlock()
		}(i)
	}
	wg.Wait()
	for i := range total {
		id := fmt.Sprintf("album-%02d", i)
		want := "https://i.scdn.co/image/" + id + "/large"
		if results[i].err != nil {
			t.Fatalf("album %s error: %v", id, results[i].err)
		}
		if results[i].url != want {
			t.Fatalf("album %s: expected largest %q, got %q", id, want, results[i].url)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 2 {
		t.Fatalf("expected 2 batched requests for 25 albums, got %d", requests)
	}
}

func TestListArtistAlbumsPageParsesAlbums(t *testing.T) {
	s := &Service{
		itemsHTTPClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/artists/a1/albums" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				}
				if req.URL.Query().Get("include_groups") != "album,single" {
					t.Fatalf("expected album,single groups, got %q", req.URL.Query().Get("include_groups"))
				}
				if req.URL.Query().Get("limit") != "10" {
					t.Fatalf("expected capped limit 10, got %q", req.URL.Query().Get("limit"))
				}
				return httpJSONResponse(http.StatusOK, `{
					"items":[
						{"id":"al1","name":"Album One","uri":"spotify:album:al1","total_tracks":2,"artists":[{"name":"A1"}],"images":[{"url":"cover-1","width":640,"height":640}]},
						{"id":"al2","name":"Single One","uri":"spotify:album:al2","total_tracks":1,"artists":[{"name":"A1"}],"images":[]}
					],
					"next":null
				}`), nil
			}),
		},
	}
	page, err := s.ListArtistAlbumsPage(context.Background(), "a1", 0, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].ID != "al1" || page.Items[1].ID != "al2" {
		t.Fatalf("unexpected albums: %#v", page.Items)
	}
	if page.Items[0].ImageURL != "cover-1" || page.Items[0].Kind != ContextKindAlbum {
		t.Fatalf("unexpected album metadata: %#v", page.Items[0])
	}
	if page.HasMore {
		t.Fatal("expected hasMore false")
	}
}

func TestListArtistAlbumsPageValidation(t *testing.T) {
	s := &Service{itemsHTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return httpJSONResponse(http.StatusOK, `{"items":[],"next":null}`), nil
	})}}
	if _, err := s.ListArtistAlbumsPage(context.Background(), "", 0, 50); err == nil {
		t.Fatal("expected error for empty artist ID")
	}
	if _, err := s.ListArtistAlbumsPage(context.Background(), "a1", -1, 50); err == nil {
		t.Fatal("expected error for negative offset")
	}
	if _, err := (&Service{}).ListArtistAlbumsPage(context.Background(), "a1", 0, 50); err == nil {
		t.Fatal("expected error without http client")
	}
}

type artistStubCatalog struct {
	PlaylistCatalog
	albums map[string][]string
	tracks map[string][]string
}

func (f artistStubCatalog) ListArtistAlbumsPage(_ context.Context, _ string, offset, limit int) (*PlaylistPage, error) {
	all := f.albums["a1"]
	if offset >= len(all) {
		return &PlaylistPage{Offset: offset, Limit: limit, NextOffset: offset}, nil
	}
	end := min(offset+limit, len(all))
	items := make([]PlaylistSummary, 0, end-offset)
	for _, id := range all[offset:end] {
		items = append(items, PlaylistSummary{ID: id, URI: "spotify:album:" + id, Kind: ContextKindAlbum})
	}
	return &PlaylistPage{Items: items, Offset: offset, Limit: limit, NextOffset: end, HasMore: end < len(all)}, nil
}

func (f artistStubCatalog) ListAlbumTracksPage(_ context.Context, albumID string, _, _ int) (*PlaylistItemsPage, error) {
	ids := f.tracks[albumID]
	out := &PlaylistItemsPage{NextOffset: len(ids)}
	for _, id := range ids {
		out.ItemIDs = append(out.ItemIDs, id)
		out.ItemInfos = append(out.ItemInfos, QueueItem{ID: id, Name: "Song " + id, Artist: "A1", DurationMS: 180000})
	}
	return out, nil
}

func TestCollectArtistTracksDedupesAcrossAlbums(t *testing.T) {
	catalog := artistStubCatalog{
		albums: map[string][]string{"a1": {"al1", "al2"}},
		tracks: map[string][]string{"al1": {"t1", "t2"}, "al2": {"t2", "t3"}},
	}
	tracks, err := CollectArtistTracks(context.Background(), catalog, "a1", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tracks) != 3 {
		t.Fatalf("expected 3 deduped tracks, got %v", tracks)
	}
	if tracks[0].Name != "Song t1" || tracks[0].Artist != "A1" || tracks[0].DurationMS != 180000 {
		t.Fatalf("track metadata lost: %#v", tracks[0])
	}
}

func TestCollectArtistTracksSkipsFailedAlbums(t *testing.T) {
	catalog := artistStubCatalog{
		albums: map[string][]string{"a1": {"al1", "al2"}},
		tracks: map[string][]string{"al2": {"t9"}},
	}
	tracks, err := CollectArtistTracks(context.Background(), catalog, "a1", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tracks) != 1 || tracks[0].ID != "t9" || tracks[0].Name != "Song t9" {
		t.Fatalf("expected surviving album tracks, got %v", tracks)
	}
}

func TestCollectArtistTracksErrorsWhenEmpty(t *testing.T) {
	catalog := artistStubCatalog{albums: map[string][]string{}, tracks: map[string][]string{}}
	if _, err := CollectArtistTracks(context.Background(), catalog, "a1", 50); err == nil {
		t.Fatal("expected error for artist with no tracks")
	}
	if _, err := CollectArtistTracks(context.Background(), catalog, "", 50); err == nil {
		t.Fatal("expected error for empty artist ID")
	}
	if _, err := CollectArtistTracks(context.Background(), nil, "a1", 50); err == nil {
		t.Fatal("expected error for nil catalog")
	}
}

func TestGetTrackAndAlbumContextAndRecentIDs(t *testing.T) {
	s := &Service{itemsHTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/tracks/t1":
			return httpJSONResponse(http.StatusOK, `{"id":"t1","name":"Song","artists":[{"id":"ar1","name":"Artist"}],"album":{"id":"al1","name":"Record","images":[{"url":"img"}]}}`), nil
		case "/v1/albums/al1":
			return httpJSONResponse(http.StatusOK, `{"id":"al1","name":"Record","artists":[{"id":"ar1","name":"Artist"}],"images":[{"url":"alb-img"}]}`), nil
		case "/v1/me/player/recently-played":
			return httpJSONResponse(http.StatusOK, `{"items":[{"track":{"id":"t2","name":"Recent","duration_ms":1000,"artists":[{"id":"ar2","name":"A2"}],"album":{"id":"al2","name":"RecAlb"}}}]}`), nil
		default:
			return httpJSONResponse(http.StatusNotFound, `{}`), nil
		}
	})}}
	ti, err := s.GetTrackContext(context.Background(), "t1")
	if err != nil || ti.AlbumID != "al1" || ti.ArtistID != "ar1" {
		t.Fatalf("GetTrackContext = (%+v, %v)", ti, err)
	}
	ai, err := s.GetAlbumContext(context.Background(), "al1")
	if err != nil || ai.ArtistID != "ar1" || ai.ImageURL != "alb-img" {
		t.Fatalf("GetAlbumContext = (%+v, %v)", ai, err)
	}
	rec, err := s.ListRecentlyPlayedTracks(context.Background(), 10)
	if err != nil || len(rec) != 1 || rec[0].AlbumID != "al2" || rec[0].ArtistID != "ar2" {
		t.Fatalf("ListRecentlyPlayedTracks = (%+v, %v)", rec, err)
	}
}
