package spotify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/spclient"
	spotifyapi "github.com/zmb3/spotify/v2"
	"golang.org/x/oauth2"
)

var (
	ErrNoActiveTrack = errors.New("no active track")
)

type ErrorDiagnosis struct {
	Category   string
	NextStep   string
	APIStatus  int
	APIMessage string
}

type API interface {
	PlayerState(ctx context.Context, opts ...spotifyapi.RequestOption) (*spotifyapi.PlayerState, error)
	CurrentUser(ctx context.Context) (*spotifyapi.PrivateUser, error)
	CurrentUsersAlbums(ctx context.Context, opts ...spotifyapi.RequestOption) (*spotifyapi.SavedAlbumPage, error)
	GetQueue(ctx context.Context) (*spotifyapi.Queue, error)
	Search(ctx context.Context, query string, t spotifyapi.SearchType, opts ...spotifyapi.RequestOption) (*spotifyapi.SearchResult, error)
}

const (
	apiRetryInitialDelay = 250 * time.Millisecond
	apiRetryMaxDelay     = 8 * time.Second
	apiRetryMaxAttempts  = 4
	apiRetryExponentCap  = 5
	rateLimitRetryDelay  = 5 * time.Second
)

type Options struct {
	ItemsHTTPClient *http.Client
}

type Service struct {
	client           API
	itemsHTTPClient  *http.Client
	currentUserIDMu  sync.RWMutex
	currentUserID    string
	currentUserIDSet bool
	albumBatchMu     sync.Mutex
	albumBatch       *albumImageBatcher
}

type PlaybackStatus struct {
	DeviceName    string
	DeviceID      string
	TrackID       string
	Volume        int
	TrackName     string
	ArtistName    string
	AlbumName     string
	AlbumID       string
	ArtistID      string
	AlbumImageURL string
	Playing       bool
	ProgressMS    int
	DurationMS    int
	ShuffleState  bool
	RepeatContext bool
	RepeatTrack   bool
	ContextURI    string
	OpGen         uint64
	ReqToken      int
	EmittedAt     time.Time
	TerminalError bool
}

type QueueItem struct {
	ID         string
	UID        string
	Name       string
	Artist     string
	Album      string
	AlbumID    string
	ArtistID   string
	DurationMS int
	ImageURL   string
	// Queued marks manual-queue entries; unset means a context track.
	Queued bool
}

type PlaylistSummary struct {
	ID            string
	Name          string
	URI           string
	Kind          string
	Owner         string
	OwnerID       string
	Collaborative bool
	TrackCount    int
	ImageURL      string
}

type PlaylistPage struct {
	Items      []PlaylistSummary
	Offset     int
	Limit      int
	NextOffset int
	HasMore    bool
}

type PlaylistItemsPage struct {
	ItemIDs    []string
	ItemInfos  []QueueItem
	Offset     int
	Limit      int
	NextOffset int
	HasMore    bool
}

type SearchResultItem struct {
	ID         string
	Name       string
	URI        string
	Kind       string
	Owner      string
	AlbumName  string
	AlbumID    string
	ArtistID   string
	ImageURL   string
	DurationMS int
	TrackCount int
	Genres     []string
}

type ContextTargetInfo struct {
	AlbumID    string
	AlbumName  string
	ArtistID   string
	ArtistName string
	ImageURL   string
}

type SearchPage struct {
	Items      []SearchResultItem
	Offset     int
	Limit      int
	NextOffset int
	HasMore    bool
}

type PlaylistCatalog interface {
	ListUserPlaylistsPage(ctx context.Context, offset, limit int) (*PlaylistPage, error)
	ListSavedAlbumsPage(ctx context.Context, offset, limit int) (*PlaylistPage, error)
	ListSavedTracksPage(ctx context.Context, offset, limit int) (*PlaylistItemsPage, error)
	ListRecentlyPlayedTracks(ctx context.Context, limit int) ([]QueueItem, error)
	ListPlaylistItemsPage(ctx context.Context, playlistID string, offset, limit int) (*PlaylistItemsPage, error)
	ListAlbumTracksPage(ctx context.Context, albumID string, offset, limit int) (*PlaylistItemsPage, error)
	ListArtistAlbumsPage(ctx context.Context, artistID string, offset, limit int) (*PlaylistPage, error)
	GetTrackContext(ctx context.Context, trackID string) (*ContextTargetInfo, error)
	GetAlbumContext(ctx context.Context, albumID string) (*ContextTargetInfo, error)
	ResolveContextImageURL(ctx context.Context, kind, id string) (string, error)
	SearchPage(ctx context.Context, query string, offset, limit int) (*SearchPage, error)
}

const (
	ContextKindPlaylist   = "playlist"
	ContextKindAlbum      = "album"
	ContextKindLikedSongs = "liked-songs"
)

func diagnoseHTTPStatus(status int, message string, retryAfter time.Duration) ErrorDiagnosis {
	diag := ErrorDiagnosis{
		Category:   "api-error",
		APIStatus:  status,
		APIMessage: message,
	}
	switch {
	case status == http.StatusTooManyRequests:
		diag.Category = "rate-limit"
		diag.NextStep = rateLimitNextStep(retryAfter)
	case status == http.StatusUnauthorized:
		diag.Category = "auth-error"
		diag.NextStep = "re-run orpheus auth login"
	case status == http.StatusForbidden:
		if strings.Contains(strings.ToLower(message), "scope") {
			diag.Category = "scope-error"
		} else {
			diag.Category = "forbidden"
		}
		diag.NextStep = "re-run orpheus auth login; playback may require Spotify Premium"
	case status >= 500:
		diag.Category = "spotify-server-error"
		diag.NextStep = "retry shortly; server-side Spotify issues are usually transient"
	}
	return diag
}

func DiagnoseError(err error) ErrorDiagnosis {
	if err == nil {
		return ErrorDiagnosis{Category: "none"}
	}

	switch {
	case errors.Is(err, ErrNoActiveTrack):
		return ErrorDiagnosis{Category: "no-active-track"}
	case errors.Is(err, context.Canceled):
		return ErrorDiagnosis{Category: "canceled"}
	case errors.Is(err, golibrespot.ErrMediaRestricted):
		return ErrorDiagnosis{
			Category: "media-restricted",
			NextStep: "this track is unavailable for your account or region",
		}
	case errors.Is(err, golibrespot.ErrNoSupportedFormats):
		return ErrorDiagnosis{
			Category: "unsupported-format",
			NextStep: "this track has no playable audio format",
		}
	}

	if rateLimitErr, ok := errors.AsType[*RateLimitError](err); ok {
		return ErrorDiagnosis{
			Category:  "rate-limit",
			APIStatus: http.StatusTooManyRequests,
			NextStep:  rateLimitNextStep(rateLimitErr.RetryAfter),
		}
	}
	if spRateErr, ok := errors.AsType[*spclient.RateLimitedError](err); ok {
		return ErrorDiagnosis{
			Category:  "rate-limit",
			APIStatus: http.StatusTooManyRequests,
			NextStep:  rateLimitNextStep(spRateErr.RetryAfter),
		}
	}
	if statusErr, ok := errors.AsType[*HTTPStatusError](err); ok {
		return diagnoseHTTPStatus(statusErr.StatusCode, statusErr.Diagnostic, statusErr.RetryAfter)
	}
	if apiErr, ok := errors.AsType[spotifyapi.Error](err); ok {
		return diagnoseHTTPStatus(apiErr.Status, apiErr.Message, 0)
	}
	if forkHTTP, ok := errors.AsType[*golibrespot.HTTPStatusError](err); ok {
		return diagnoseHTTPStatus(forkHTTP.StatusCode, forkHTTP.Endpoint, 0)
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return ErrorDiagnosis{
			Category: "timeout",
			NextStep: "retry shortly; if recurring, check connectivity and Spotify API limits",
		}
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return ErrorDiagnosis{
			Category: "timeout",
			NextStep: "retry shortly; if recurring, check connectivity",
		}
	}
	if IsTransientAPIError(err) {
		return ErrorDiagnosis{
			Category: "transient-api-error",
			NextStep: "retry shortly",
		}
	}

	return ErrorDiagnosis{Category: "unknown"}
}

func NewService(client API, opts Options) *Service {
	return &Service{
		client:          client,
		itemsHTTPClient: opts.ItemsHTTPClient,
	}
}

func (s *Service) CurrentUserID(ctx context.Context) (string, error) {
	s.currentUserIDMu.RLock()
	if s.currentUserIDSet {
		id := s.currentUserID
		s.currentUserIDMu.RUnlock()
		return id, nil
	}
	s.currentUserIDMu.RUnlock()
	s.currentUserIDMu.Lock()
	defer s.currentUserIDMu.Unlock()
	if s.currentUserIDSet {
		return s.currentUserID, nil
	}
	u, err := s.client.CurrentUser(ctx)
	if err != nil {
		return "", fmt.Errorf("current user: %w", err)
	}
	if u != nil {
		s.currentUserID = u.ID
	}
	s.currentUserIDSet = true
	return s.currentUserID, nil
}

type rateLimitTransport struct {
	base      http.RoundTripper
	mu        sync.Mutex
	waitUntil time.Time
}

func newRateLimitTransport(base http.RoundTripper) *rateLimitTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &rateLimitTransport{base: base}
}

func (t *rateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var bodyBytes []byte
	if req.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}

	for {
		t.mu.Lock()
		waitUntil := t.waitUntil
		t.mu.Unlock()

		if d := time.Until(waitUntil); d > 0 {
			if failErr := failFastRateLimit(req.Context(), d); failErr != nil {
				return nil, failErr
			}
			if err := sleepWithContext(req.Context(), d); err != nil {
				return nil, err
			}
		}

		if bodyBytes != nil {
			req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			req.ContentLength = int64(len(bodyBytes))
		}

		resp, err := t.base.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			return resp, nil
		}

		delay := ParseRetryAfter(resp.Header)
		if delay <= 0 {
			delay = rateLimitRetryDelay
		}

		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		t.mu.Lock()
		if next := time.Now().Add(delay); next.After(t.waitUntil) {
			t.waitUntil = next
		}
		t.mu.Unlock()

		if failErr := failFastRateLimit(req.Context(), delay); failErr != nil {
			return nil, failErr
		}

		if err := sleepWithContext(req.Context(), delay); err != nil {
			return nil, err
		}
	}
}

func NewClient(_ context.Context, tokenSource oauth2.TokenSource) *spotifyapi.Client {
	base := http.DefaultTransport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		clone := t.Clone()
		clone.ResponseHeaderTimeout = 15 * time.Second
		clone.MaxIdleConnsPerHost = 20
		clone.MaxConnsPerHost = 32
		clone.IdleConnTimeout = 90 * time.Second
		base = clone
	}
	apiClient := &http.Client{
		Transport: newRateLimitTransport(&oauth2.Transport{
			Base:   base,
			Source: oauth2.ReuseTokenSource(nil, tokenSource),
		}),
	}
	return spotifyapi.New(apiClient)
}

const spotifyAPIBase = "https://api.spotify.com/v1/"

func NewItemsHTTPClient(tokenSource oauth2.TokenSource) *http.Client {
	base := http.DefaultTransport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		clone := t.Clone()
		clone.ResponseHeaderTimeout = 15 * time.Second
		clone.MaxIdleConnsPerHost = 20
		clone.MaxConnsPerHost = 32
		clone.IdleConnTimeout = 90 * time.Second
		base = clone
	}
	return &http.Client{
		Transport: newRateLimitTransport(&oauth2.Transport{
			Base:   base,
			Source: oauth2.ReuseTokenSource(nil, tokenSource),
		}),
	}
}

func (s *Service) Status(ctx context.Context) (*PlaybackStatus, error) {
	state, err := s.playerStateWithRetry(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch player state: %w", err)
	}
	if state == nil || state.Item == nil {
		return nil, ErrNoActiveTrack
	}
	status := &PlaybackStatus{
		DeviceName:    state.Device.Name,
		DeviceID:      string(state.Device.ID),
		TrackID:       string(state.Item.ID),
		Volume:        int(state.Device.Volume),
		TrackName:     state.Item.Name,
		AlbumName:     state.Item.Album.Name,
		AlbumID:       string(state.Item.Album.ID),
		Playing:       state.Playing,
		ProgressMS:    int(state.Progress),
		DurationMS:    int(state.Item.Duration),
		ShuffleState:  state.ShuffleState,
		RepeatContext: strings.EqualFold(state.RepeatState, "context"),
		RepeatTrack:   strings.EqualFold(state.RepeatState, "track"),
	}
	if len(state.Item.Artists) > 0 {
		status.ArtistName = state.Item.Artists[0].Name
		status.ArtistID = string(state.Item.Artists[0].ID)
	}
	if len(state.Item.Album.Images) > 0 {
		status.AlbumImageURL = state.Item.Album.Images[0].URL
	}
	return status, nil
}

func (s *Service) GetQueue(ctx context.Context) ([]QueueItem, error) {
	q, err := apiCallWithRetry(ctx, func() (*spotifyapi.Queue, error) {
		return s.client.GetQueue(ctx)
	})
	if err != nil {
		return nil, fmt.Errorf("fetch queue: %w", err)
	}
	if q == nil || len(q.Items) == 0 {
		return nil, nil
	}
	out := make([]QueueItem, 0, len(q.Items))
	for _, t := range q.Items {
		item := QueueItem{ID: string(t.ID), Name: t.Name, Album: t.Album.Name, AlbumID: string(t.Album.ID), DurationMS: int(t.Duration)}
		if len(t.Artists) > 0 {
			item.Artist = t.Artists[0].Name
			item.ArtistID = string(t.Artists[0].ID)
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *Service) playerStateWithRetry(ctx context.Context) (*spotifyapi.PlayerState, error) {
	return apiCallWithRetry(ctx, func() (*spotifyapi.PlayerState, error) {
		return s.client.PlayerState(ctx)
	})
}
