package librespot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/tracks"
)

func dupSinglePageContext(uri string, withUIDs bool) *connectpb.Context {
	u1, u2, u3 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)
	uids := [4]string{"", "", "", ""}
	if withUIDs {
		uids = [4]string{"a0", "b0", "a1", "c0"}
	}
	return &connectpb.Context{
		Uri: uri,
		Pages: []*connectpb.ContextPage{{
			PageUrl: "hm://page/0",
			Tracks: []*connectpb.ContextTrack{
				{Uri: u1, Uid: uids[0]},
				{Uri: u2, Uid: uids[1]},
				{Uri: u1, Uid: uids[2]},
				{Uri: u3, Uid: uids[3]},
			},
		}},
	}
}

func TestPlayContextFromTrackDuplicateOccurrenceSamePage(t *testing.T) {
	u1, u2, u3 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)
	id1 := golibrespot.NormalizeSpotifyId(u1)
	id3 := golibrespot.NormalizeSpotifyId(u3)
	ctxURI := "spotify:playlist:dup-same-page"

	for _, tc := range []struct {
		name     string
		coldLoad bool
		shuffle  bool
		withUID  bool
	}{
		{name: "cold_unshuffled_with_uid", coldLoad: true, shuffle: false, withUID: true},
		{name: "cold_unshuffled_index_only", coldLoad: true, shuffle: false, withUID: false},
		{name: "cold_shuffled_with_uid", coldLoad: true, shuffle: true, withUID: true},
		{name: "cold_shuffled_index_only", coldLoad: true, shuffle: true, withUID: false},
		{name: "active_unshuffled_with_uid", coldLoad: false, shuffle: false, withUID: true},
		{name: "active_unshuffled_index_only", coldLoad: false, shuffle: false, withUID: false},
		{name: "active_shuffled_with_uid", coldLoad: false, shuffle: true, withUID: true},
		{name: "active_shuffled_index_only", coldLoad: false, shuffle: true, withUID: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRunHarness(t, []string{makeTrackURI(9)})
			var resolveCalls atomic.Int32
			h.player.resolveContextFn = func(_ context.Context, uri string) (*connectpb.Context, error) {
				resolveCalls.Add(1)
				return dupSinglePageContext(uri, tc.withUID), nil
			}
			var loadedCount atomic.Int32
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				loadedCount.Add(1)
				s, _ := newControllableTestStream(t, id.Uri(), 60_000)
				return s, nil
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.player.state.player.Options.ShufflingContext = tc.shuffle

			if !tc.coldLoad {
				spotCtx := dupSinglePageContext(ctxURI, tc.withUID)
				tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, nil, spotCtx, 0)
				if err != nil {
					t.Fatalf("new track list: %v", err)
				}
				if !tl.GoStart(context.Background()) {
					t.Fatal("failed starting active list")
				}
				if tc.shuffle {
					if err := tl.ToggleShuffle(context.Background(), true); err != nil {
						t.Fatalf("shuffle active list: %v", err)
					}
					h.player.tracksOrderMutated = true
				}
				h.player.state.player.ContextUri = ctxURI
				seedActiveControllablePrimary(t, h, tl, u1, 60_000, 1_000)
			}

			h.start(t)

			trackUID := ""
			if tc.withUID {
				trackUID = "a1"
			}
			h.tuiCmdCh <- TUICommand{
				Kind:               TUICommandPlayContextFromTrack,
				URI:                ctxURI,
				TrackID:            id1,
				HasTrackOccurrence: true,
				TrackOccurrence:    2,
				TrackUID:           trackUID,
				ReqToken:           11,
			}

			got := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return loadedCount.Load() >= 1 && u.ContextURI == ctxURI && u.TrackID == id1 && u.Playing && u.QueueIncluded && u.Error == ""
			})
			if !tc.shuffle {
				if len(got.Queue) == 0 || got.Queue[0].ID != id3 {
					t.Fatalf("unshuffled next track after 2nd duplicate occurrence = %+v, want head %q (not %q)", got.Queue, id3, golibrespot.NormalizeSpotifyId(u2))
				}
			}

			h.player.Close()
			idx := h.player.state.tracks.Index()
			if idx == nil || idx.Track != 2 {
				t.Fatalf("selected canonical track index = %+v, want track 2", idx)
			}
			if tc.withUID {
				if cur := h.player.state.tracks.CurrentTrack(); cur == nil || cur.Uid != "a1" {
					t.Fatalf("CurrentTrack = %+v, want uid a1", cur)
				}
			}
			if !tc.coldLoad && (tc.withUID || !tc.shuffle) && resolveCalls.Load() != 0 {
				t.Fatalf("expected in-place active-context seek without re-resolve, got %d resolve calls", resolveCalls.Load())
			}
			if !tc.coldLoad && !tc.withUID && tc.shuffle && resolveCalls.Load() != 1 {
				t.Fatalf("expected shuffled index-only active seek to re-resolve canonical order, got %d resolve calls", resolveCalls.Load())
			}
		})
	}
}

func TestPlayContextFromTrackDuplicateAcrossPages(t *testing.T) {
	u1, u2, u3 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)
	id1 := golibrespot.NormalizeSpotifyId(u1)
	id3 := golibrespot.NormalizeSpotifyId(u3)
	ctxURI := "spotify:playlist:dup-paged"

	for _, tc := range []struct {
		name     string
		coldLoad bool
		withUID  bool
	}{
		{name: "active_detached_paging_with_uid", coldLoad: false, withUID: true},
		{name: "active_detached_paging_index_only", coldLoad: false, withUID: false},
		{name: "cold_load_across_pages_with_uid", coldLoad: true, withUID: true},
		{name: "cold_load_across_pages_index_only", coldLoad: true, withUID: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p0u0, p0u1, p1u0, p1u1 := "", "", "", ""
			if tc.withUID {
				p0u0, p0u1, p1u0, p1u1 = "p0-a", "p0-b", "p1-a", "p1-c"
			}
			var pageFetches atomic.Int32
			pageStarted := make(chan struct{}, 1)
			pageRelease := make(chan struct{})
			sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
				pageFetches.Add(1)
				select {
				case pageStarted <- struct{}{}:
				default:
				}
				if !tc.coldLoad {
					select {
					case <-pageRelease:
					case <-r.Context().Done():
						return
					}
				}
				_ = json.NewEncoder(w).Encode(&connectpb.ContextPage{
					PageUrl: "hm://page/1",
					Tracks: []*connectpb.ContextTrack{
						{Uri: u1, Uid: p1u0},
						{Uri: u3, Uid: p1u1},
					},
				})
			})
			newPage0Ctx := func() *connectpb.Context {
				return &connectpb.Context{
					Uri: ctxURI,
					Pages: []*connectpb.ContextPage{{
						PageUrl:     "hm://page/0",
						NextPageUrl: "hm://page/1",
						Tracks: []*connectpb.ContextTrack{
							{Uri: u1, Uid: p0u0},
							{Uri: u2, Uid: p0u1},
						},
					}},
				}
			}

			h := newRunHarness(t, []string{makeTrackURI(9)})
			h.player.resolveTrackListFn = func(ctx context.Context, spotCtx *connectpb.Context) (*tracks.List, error) {
				return tracks.NewTrackListFromContext(ctx, noopLogger{}, sp, spotCtx, 0)
			}
			h.player.resolveContextFn = func(context.Context, string) (*connectpb.Context, error) {
				return newPage0Ctx(), nil
			}
			var loadedCount atomic.Int32
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				loadedCount.Add(1)
				s, _ := newControllableTestStream(t, id.Uri(), 60_000)
				return s, nil
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }

			if !tc.coldLoad {
				tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, newPage0Ctx(), 0)
				if err != nil {
					t.Fatalf("new track list: %v", err)
				}
				if !tl.GoNext(context.Background()) {
					t.Fatal("expected initial track on page 0")
				}
				h.player.state.player.ContextUri = ctxURI
				seedActiveControllablePrimary(t, h, tl, u1, 60_000, 1_000)
			}

			h.start(t)

			h.tuiCmdCh <- TUICommand{
				Kind:               TUICommandPlayContextFromTrack,
				URI:                ctxURI,
				TrackID:            id1,
				HasTrackOccurrence: true,
				TrackOccurrence:    2,
				TrackUID:           p1u0,
				ReqToken:           22,
			}

			if !tc.coldLoad {
				select {
				case <-pageStarted:
				case <-time.After(2 * time.Second):
					t.Fatal("expected detached page 1 fetch to start")
				}
				// Owner loop must remain responsive while detached page fetch is blocked.
				h.tuiCmdCh <- TUICommand{Kind: TUICommandPause}
				waitForUpdate(t, h.updates, 250*time.Millisecond, func(u *PlaybackStateUpdate) bool {
					return !u.Playing && u.Error == ""
				})
				close(pageRelease)
			}

			got := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return loadedCount.Load() >= 1 && u.ContextURI == ctxURI && u.TrackID == id1 && u.Playing && u.QueueIncluded && u.Error == ""
			})
			if len(got.Queue) == 0 || got.Queue[0].ID != id3 {
				t.Fatalf("expected queue head %q after page-1 duplicate occurrence, got %+v", id3, got.Queue)
			}
			if pageFetches.Load() != 1 {
				t.Fatalf("page fetches = %d, want 1", pageFetches.Load())
			}

			h.player.Close()
			idx := h.player.state.tracks.Index()
			if idx == nil || idx.Page != 1 || idx.Track != 0 {
				t.Fatalf("selected canonical index = %+v, want page 1 track 0", idx)
			}
			if tc.withUID {
				if cur := h.player.state.tracks.CurrentTrack(); cur == nil || cur.Uid != "p1-a" {
					t.Fatalf("CurrentTrack = %+v, want uid p1-a", cur)
				}
			}
		})
	}
}

func TestPlayContextFromTrackStaleOccurrenceFailsWithoutClobberingPlayback(t *testing.T) {
	uLive := makeTrackURI(50)
	u1 := makeTrackURI(1)
	id1 := golibrespot.NormalizeSpotifyId(u1)
	ctxURI := "spotify:playlist:stale-occ"

	cases := []struct {
		name  string
		index int
		uid   string
	}{
		{name: "out_of_range_index", index: 9, uid: ""},
		{name: "mismatched_track_id_at_index", index: 1, uid: ""},
		{name: "mismatched_uid", index: 0, uid: "stale-uid"},
	}

	for _, tc := range cases {
		t.Run("async_"+tc.name, func(t *testing.T) {
			h := newRunHarness(t, []string{uLive})
			tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, nil, &connectpb.Context{
				Uri:   "spotify:playlist:live",
				Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: uLive, Uid: "live-0"}}}},
			}, 0)
			if err != nil {
				t.Fatalf("new live list: %v", err)
			}
			tl.GoStart(context.Background())
			h.player.state.player.ContextUri = "spotify:playlist:live"
			srcLive := seedActiveControllablePrimary(t, h, tl, uLive, 60_000, 10_000)
			sLive := h.player.primaryStream

			h.player.resolveContextFn = func(_ context.Context, uri string) (*connectpb.Context, error) {
				return dupSinglePageContext(uri, true), nil
			}
			var loadCalls atomic.Int32
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				loadCalls.Add(1)
				s, _ := newControllableTestStream(t, id.Uri(), 60_000)
				return s, nil
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.start(t)

			h.tuiCmdCh <- TUICommand{
				Kind:               TUICommandPlayContextFromTrack,
				URI:                ctxURI,
				TrackID:            id1,
				HasTrackOccurrence: true,
				TrackOccurrence:    tc.index,
				TrackUID:           tc.uid,
				ReqToken:           91,
			}

			errU := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.Error != ""
			})
			if errU.Error != ErrTrackOccurrenceUnavailable.Error() {
				t.Fatalf("error = %q, want %q", errU.Error, ErrTrackOccurrenceUnavailable.Error())
			}
			if errU.ReqToken != 91 {
				t.Fatalf("ReqToken = %d, want 91", errU.ReqToken)
			}
			if loadCalls.Load() != 0 {
				t.Fatalf("stale occurrence must not load fallback stream, got %d loads", loadCalls.Load())
			}

			h.player.Close()
			if h.player.primaryStream != sLive {
				t.Fatal("stale occurrence replaced active primaryStream")
			}
			if got := h.player.currentTrackURI(); got != uLive {
				t.Fatalf("stale occurrence altered current track to %q, want %q", got, uLive)
			}
			if h.player.state.player.ContextUri != "spotify:playlist:live" {
				t.Fatalf("stale occurrence altered ContextUri to %q", h.player.state.player.ContextUri)
			}
			_ = srcLive
		})

		t.Run("sync_"+tc.name, func(t *testing.T) {
			p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{uLive})
			t.Cleanup(p.Close)
			p.state.player.ContextUri = "spotify:playlist:live"
			sLive, srcLive := newSkipTestStream(t, uLive, 60_000)
			p.primaryStream = sLive
			p.installedStream = sLive
			p.setPlayerTransportState(true, false, false)

			p.resolveContextFn = func(_ context.Context, uri string) (*connectpb.Context, error) {
				return dupSinglePageContext(uri, true), nil
			}
			p.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
				t.Fatal("sync stale occurrence must not call newStreamFn")
				return nil, nil
			}

			err := p.handleTUICommand(context.Background(), TUICommand{
				Kind:               TUICommandPlayContextFromTrack,
				URI:                ctxURI,
				TrackID:            id1,
				HasTrackOccurrence: true,
				TrackOccurrence:    tc.index,
				TrackUID:           tc.uid,
			})
			if !errors.Is(err, ErrTrackOccurrenceUnavailable) {
				t.Fatalf("sync error = %v, want ErrTrackOccurrenceUnavailable", err)
			}
			if p.primaryStream != sLive || srcLive.isClosed() || p.currentTrackURI() != uLive {
				t.Fatal("sync stale occurrence clobbered active stream or track")
			}
		})
	}
}

func TestPlayContextFromTrackUnavailableCanonicalTargetDoesNotAutoSkip(t *testing.T) {
	uLive := makeTrackURI(50)
	u2 := makeTrackURI(2)
	id2 := golibrespot.NormalizeSpotifyId(u2)
	ctxURI := "spotify:playlist:unplayable-occ"

	for _, mediaErr := range []error{golibrespot.ErrMediaRestricted, golibrespot.ErrNoSupportedFormats} {
		t.Run("async_"+mediaErr.Error(), func(t *testing.T) {
			h := newRunHarness(t, []string{uLive})
			tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, nil, &connectpb.Context{
				Uri:   "spotify:playlist:live",
				Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: uLive, Uid: "live-0"}}}},
			}, 0)
			if err != nil {
				t.Fatalf("new live list: %v", err)
			}
			tl.GoStart(context.Background())
			h.player.state.player.ContextUri = "spotify:playlist:live"
			seedActiveControllablePrimary(t, h, tl, uLive, 60_000, 10_000)
			sLive := h.player.primaryStream

			h.player.resolveContextFn = func(_ context.Context, uri string) (*connectpb.Context, error) {
				return dupSinglePageContext(uri, true), nil
			}
			var attempted []string
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				attempted = append(attempted, id.Uri())
				if id.Uri() == u2 {
					return nil, mediaErr
				}
				s, _ := newControllableTestStream(t, id.Uri(), 60_000)
				return s, nil
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.start(t)

			h.tuiCmdCh <- TUICommand{
				Kind:               TUICommandPlayContextFromTrack,
				URI:                ctxURI,
				TrackID:            id2,
				HasTrackOccurrence: true,
				TrackOccurrence:    1,
				TrackUID:           "b0",
				ReqToken:           73,
			}

			errU := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.Error != ""
			})
			if errU.Error != ErrTrackOccurrenceUnavailable.Error() {
				t.Fatalf("error = %q, want %q", errU.Error, ErrTrackOccurrenceUnavailable.Error())
			}
			if errU.ReqToken != 73 {
				t.Fatalf("ReqToken = %d, want 73", errU.ReqToken)
			}

			h.player.Close()
			if len(attempted) != 1 || attempted[0] != u2 {
				t.Fatalf("attempted streams = %v, want only [%s] (no auto-skip)", attempted, u2)
			}
			if h.player.primaryStream != sLive {
				t.Fatal("unplayable canonical target clobbered live primaryStream")
			}
		})

		t.Run("sync_"+mediaErr.Error(), func(t *testing.T) {
			p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{uLive})
			t.Cleanup(p.Close)
			sLive, srcLive := newSkipTestStream(t, uLive, 60_000)
			p.primaryStream = sLive
			p.installedStream = sLive
			p.setPlayerTransportState(true, false, false)

			p.resolveContextFn = func(_ context.Context, uri string) (*connectpb.Context, error) {
				return dupSinglePageContext(uri, true), nil
			}
			var attempted []string
			p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				attempted = append(attempted, id.Uri())
				if id.Uri() == u2 {
					return nil, mediaErr
				}
				s, _ := newSkipTestStream(t, id.Uri(), 60_000)
				return s, nil
			}

			err := p.handleTUICommand(context.Background(), TUICommand{
				Kind:               TUICommandPlayContextFromTrack,
				URI:                ctxURI,
				TrackID:            id2,
				HasTrackOccurrence: true,
				TrackOccurrence:    1,
				TrackUID:           "b0",
			})
			if !errors.Is(err, ErrTrackOccurrenceUnavailable) {
				t.Fatalf("sync error = %v, want ErrTrackOccurrenceUnavailable", err)
			}
			if len(attempted) != 1 || attempted[0] != u2 {
				t.Fatalf("sync attempted streams = %v, want only [%s] (no auto-skip)", attempted, u2)
			}
			if p.primaryStream != sLive || srcLive.isClosed() {
				t.Fatal("sync unplayable canonical target clobbered live primaryStream")
			}
		})
	}
}

func TestPlayContextFromTrackLegacyWithoutOccurrenceKeepsFirstMatch(t *testing.T) {
	u1, u2 := makeTrackURI(1), makeTrackURI(2)
	id1 := golibrespot.NormalizeSpotifyId(u1)
	id2 := golibrespot.NormalizeSpotifyId(u2)
	ctxURI := "spotify:playlist:legacy-dup"

	h := newRunHarness(t, []string{makeTrackURI(9)})
	h.player.resolveContextFn = func(_ context.Context, uri string) (*connectpb.Context, error) {
		return dupSinglePageContext(uri, true), nil
	}
	var loadedCount atomic.Int32
	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		loadedCount.Add(1)
		s, _ := newControllableTestStream(t, id.Uri(), 60_000)
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)

	h.tuiCmdCh <- TUICommand{
		Kind:               TUICommandPlayContextFromTrack,
		URI:                ctxURI,
		TrackID:            id1,
		HasTrackOccurrence: false,
	}

	got := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return loadedCount.Load() >= 1 && u.ContextURI == ctxURI && u.TrackID == id1 && u.Playing && u.QueueIncluded && u.Error == ""
	})
	if len(got.Queue) == 0 || got.Queue[0].ID != id2 {
		t.Fatalf("legacy first-match next track = %+v, want head %q", got.Queue, id2)
	}

	h.player.Close()
	if cur := h.player.state.tracks.CurrentTrack(); cur == nil || cur.Uid != "a0" {
		t.Fatalf("legacy first-match CurrentTrack = %+v, want uid a0", cur)
	}
}
