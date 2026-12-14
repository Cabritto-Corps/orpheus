package librespot

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
	"github.com/elxgy/go-librespot/audio"
	"github.com/elxgy/go-librespot/dealer"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	devicespb "github.com/elxgy/go-librespot/proto/spotify/connectstate/devices"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
	"github.com/elxgy/go-librespot/spclient"
	"github.com/elxgy/go-librespot/tracks"

	"orpheus/internal/cache"
)

type fakeAudioSource struct {
	mu     sync.Mutex
	closed bool
}

func (f *fakeAudioSource) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeAudioSource) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeAudioSource) SetPositionMs(int64) error { return nil }

func (f *fakeAudioSource) PositionMs() int64 { return 0 }

// Read ends immediately, like a decoder at end of media.
func (f *fakeAudioSource) Read([]float32) (int, error) { return 0, io.EOF }

type fakeSession struct {
	events   player.EventManager
	username string
}

func (s fakeSession) Username() string { return s.username }

func (s fakeSession) Events() player.EventManager  { return s.events }
func (s fakeSession) Spclient() *spclient.Spclient { return nil }
func (s fakeSession) Dealer() *dealer.Dealer       { return nil }
func (s fakeSession) Accesspoint() *ap.Accesspoint { return nil }

type noopEventManager struct{}

func (noopEventManager) PreStreamLoadNew([]byte, golibrespot.SpotifyId, int64) {}
func (noopEventManager) PostStreamResolveAudioFile([]byte, int32, *golibrespot.Media, *metadatapb.AudioFile) {
}
func (noopEventManager) PostStreamRequestAudioKey([]byte)                               {}
func (noopEventManager) PostStreamResolveStorage([]byte)                                {}
func (noopEventManager) PostStreamInitHttpChunkReader([]byte, *audio.HttpChunkedReader) {}
func (noopEventManager) OnPrimaryStreamUnload(*player.Stream, int64)                    {}
func (noopEventManager) PostPrimaryStreamLoad(*player.Stream, bool)                     {}
func (noopEventManager) OnPlayerPlay(*player.Stream, string, bool, *connectpb.PlayOrigin, *connectpb.ProvidedTrack, int64) {
}
func (noopEventManager) OnPlayerResume(*player.Stream, int64) {}
func (noopEventManager) OnPlayerPause(*player.Stream, string, bool, *connectpb.PlayOrigin, *connectpb.ProvidedTrack, int64) {
}
func (noopEventManager) OnPlayerSeek(*player.Stream, int64, int64)       {}
func (noopEventManager) OnPlayerSkipForward(*player.Stream, int64, bool) {}
func (noopEventManager) OnPlayerSkipBackward(*player.Stream, int64)      {}
func (noopEventManager) OnPlayerEnd(*player.Stream, int64)               {}
func (noopEventManager) Close()                                          {}

// newPipeBackedPlayer runs stream-slot bookkeeping exactly as in production.
func newPipeBackedPlayer(t *testing.T) *player.Player {
	t.Helper()

	outPath := filepath.Join(t.TempDir(), "audio.raw")
	if err := os.WriteFile(outPath, nil, 0o600); err != nil {
		t.Fatalf("create output file: %v", err)
	}
	pl, err := player.NewPlayer(&player.Options{
		Log:                   noopLogger{},
		Events:                noopEventManager{},
		AudioBackend:          "pipe",
		AudioOutputPipe:       outPath,
		AudioOutputPipeFormat: "s16le",
		VolumeUpdate:          make(chan float32, 4),
	})
	if err != nil {
		t.Fatalf("new player: %v", err)
	}
	t.Cleanup(pl.Close)
	return pl
}

func newSkipTestStream(t *testing.T, uri string, durationMs int32) (*player.Stream, *fakeAudioSource) {
	t.Helper()

	id, err := golibrespot.SpotifyIdFromUri(uri)
	if err != nil {
		t.Fatalf("parse uri %s: %v", uri, err)
	}
	name, duration := "test", durationMs
	src := &fakeAudioSource{}
	return &player.Stream{
		Media: golibrespot.NewMediaFromTrack(&metadatapb.Track{
			Gid:      id.Id(),
			Name:     &name,
			Duration: &duration,
		}),
		Source: src,
	}, src
}

func newSkipTestPlayer(t *testing.T, pl *player.Player, uris []string) (*AppPlayer, <-chan *PlaybackStateUpdate) {
	t.Helper()

	var tl *tracks.List
	if len(uris) > 0 {
		tracksInCtx := make([]*connectpb.ContextTrack, 0, len(uris))
		for _, uri := range uris {
			tracksInCtx = append(tracksInCtx, &connectpb.ContextTrack{Uri: uri})
		}
		var err error
		tl, err = tracks.NewTrackListFromContext(context.Background(), &golibrespot.NullLogger{}, nil, &connectpb.Context{
			Uri:   "spotify:playlist:test",
			Pages: []*connectpb.ContextPage{{Tracks: tracksInCtx}},
		}, 0)
		if err != nil {
			t.Fatalf("new track list: %v", err)
		}
	}

	updates := make(chan *PlaybackStateUpdate, 8)
	baseCtx, baseCancel := context.WithCancel(context.Background())
	t.Cleanup(baseCancel)
	p := &AppPlayer{
		runtime: &Runtime{
			Log:             noopLogger{},
			Cfg:             DefaultConfig(),
			PlaybackStateCh: updates,
		},
		sess:                fakeSession{events: noopEventManager{}},
		baseCtx:             baseCtx,
		ownerCancel:         baseCancel,
		player:              pl,
		volumeUpdate:        make(chan float32, 1),
		prefetchTimer:       time.NewTimer(time.Hour),
		shuffleRefreshTimer: time.NewTimer(time.Hour),
		connectStateTimer:   time.NewTimer(time.Hour),
		queueTopUpTimer:     time.NewTimer(time.Hour),
		transitionCache:     newTransitionCache(),
		queueMetaCache:      cache.NewLRU[string, PlaybackStateQueueEntry](8),
	}
	p.state = &State{
		device: golibrespot.DefaultDeviceInfo(golibrespot.DeviceInfoOpts{
			DeviceName:  "test",
			DeviceType:  devicespb.DeviceType_COMPUTER,
			ClientId:    golibrespot.ClientIdHex,
			VolumeSteps: p.runtime.Cfg.VolumeSteps,
		}),
		player: golibrespot.NewPlayerState(),
		tracks: tl,
	}
	if tl != nil {
		// A fresh track list has no current track until playback starts on it.
		tl.GoStart(context.Background())
		p.syncPlayerTrackState(tl, nil)
	}
	return p, updates
}

func TestSeekCurrentContextTrackSelectsLoadedAutoplayItem(t *testing.T) {
	first := "spotify:track:1111111111111111111111"
	second := "spotify:track:2222222222222222222222"
	p, _ := newSkipTestPlayer(t, nil, []string{first, second})
	p.state.player.ContextUri = "spotify:station:test"

	if !p.seekCurrentContextTrack(context.Background(), p.state.player.ContextUri, trackOccurrenceTarget{trackID: "2222222222222222222222"}) {
		t.Fatal("expected loaded autoplay item to be selectable without resolving the station again")
	}
	if got := p.state.tracks.CurrentTrack().Uri; got != second {
		t.Fatalf("selected track = %q, want %q", got, second)
	}
}

func TestSeekCurrentContextTrackMissLeavesTrackListUsable(t *testing.T) {
	first := "spotify:track:1111111111111111111111"
	p, _ := newSkipTestPlayer(t, nil, []string{first})
	p.state.player.ContextUri = "spotify:station:test"

	if p.seekCurrentContextTrack(context.Background(), p.state.player.ContextUri, trackOccurrenceTarget{trackID: "9999999999999999999999"}) {
		t.Fatal("unexpectedly found a track outside the active context")
	}
	if got := p.state.tracks.CurrentTrack().Uri; got != first {
		t.Fatalf("failed lookup corrupted current context track: got %q, want %q", got, first)
	}
}

func waitClosed(t *testing.T, src *fakeAudioSource) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !src.isClosed() {
		if time.Now().After(deadline) {
			t.Fatal("expected stream to be closed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A manual skip lands on the prefetched stream before auto-promotion: clearing
// the secondary slot first would close the very stream being promoted.
func TestSkipNextKeepsPrefetchedStreamAlive(t *testing.T) {
	currentURI := "spotify:track:0000000000000000000000"
	nextURI := "spotify:track:0000000000000000000001"

	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{currentURI, nextURI})

	current, currentSrc := newSkipTestStream(t, currentURI, 30_000)
	prefetched, prefetchedSrc := newSkipTestStream(t, nextURI, 30_000)
	p.primaryStream = current
	p.secondaryStream = prefetched
	// Mirror handlePrefetchResult: alias the prefetched stream into the secondary slot.
	p.player.SetSecondaryStream(prefetched.Source)

	if err := p.skipNext(context.Background(), nil); err != nil {
		t.Fatalf("skipNext: %v", err)
	}

	if prefetchedSrc.isClosed() {
		t.Fatal("skip closed the prefetched stream while promoting it")
	}
	if p.primaryStream != prefetched {
		t.Fatal("expected the prefetched stream to become the primary stream")
	}
	if p.secondaryStream != nil {
		t.Fatal("expected the secondary slot to be empty after promotion")
	}
	waitClosed(t, currentSrc)
}

// A failed skip must still push state; the TUI releases transitions only on update.
func TestSkipNextEmitsStateWhenLoadFails(t *testing.T) {
	currentURI := "spotify:track:0000000000000000000000"

	p, updates := newSkipTestPlayer(t, nil, []string{currentURI, "not-a-spotify-uri"})
	current, _ := newSkipTestStream(t, currentURI, 30_000)
	p.primaryStream = current

	if err := p.skipNext(context.Background(), nil); err == nil {
		t.Fatal("expected skipNext to fail on an unloadable track")
	}

	select {
	case u := <-updates:
		if u == nil {
			t.Fatal("expected a non-nil playback state update")
		}
	default:
		t.Fatal("expected a playback state push so the TUI can leave the awaiting-transport state")
	}
}

func TestDeadTrackMemoryBound(t *testing.T) {
	p, _ := newStopRecoveryTestPlayer(t)

	if p.isDeadTrack("spotify:track:0000000000000000000000") {
		t.Fatal("empty memory must know nothing")
	}
	p.rememberDeadTrack("")
	if p.isDeadTrack("") {
		t.Fatal("empty URIs must never be recorded")
	}

	uri := "spotify:track:0000000000000000000000"
	p.rememberDeadTrack(uri)
	p.rememberDeadTrack(uri)
	if !p.isDeadTrack(uri) {
		t.Fatal("recorded URI must be dead")
	}
	if len(p.deadTrackOrder) != 1 {
		t.Fatalf("duplicate records must not grow the order, got %d", len(p.deadTrackOrder))
	}

	for i := range deadTrackMemoryCap + 10 {
		p.rememberDeadTrack("spotify:track:dead" + string(rune('a'+i%26)) + string(rune('a'+i/26)))
	}
	if len(p.deadTrackOrder) != deadTrackMemoryCap {
		t.Fatalf("memory must stay capped at %d, got %d", deadTrackMemoryCap, len(p.deadTrackOrder))
	}
	if len(p.deadTracks) != deadTrackMemoryCap {
		t.Fatalf("map and order must agree, got %d vs %d", len(p.deadTracks), len(p.deadTrackOrder))
	}
	if p.isDeadTrack(uri) {
		t.Fatal("oldest entry must have been evicted past the cap")
	}

	p.clearDeadTracks()
	if p.isDeadTrack("spotify:track:deadab") || len(p.deadTrackOrder) != 0 {
		t.Fatal("clear must empty the memory")
	}
}

func TestIsUnplayableMediaError(t *testing.T) {
	if !isUnplayableMediaError(wrapForTest(t, golibrespot.ErrMediaRestricted)) {
		t.Fatal("restricted media is permanently unplayable")
	}
	if !isUnplayableMediaError(wrapForTest(t, golibrespot.ErrNoSupportedFormats)) {
		t.Fatal("unsupported formats are permanently unplayable")
	}
	if isUnplayableMediaError(context.DeadlineExceeded) {
		t.Fatal("transient failures must stay retryable")
	}
	if isUnplayableMediaError(nil) {
		t.Fatal("nil is not a failure")
	}
}

func wrapForTest(t *testing.T, err error) error {
	t.Helper()
	return &testWrappingError{err: err}
}

type testWrappingError struct{ err error }

func (e *testWrappingError) Error() string { return "wrapped: " + e.err.Error() }
func (e *testWrappingError) Unwrap() error { return e.err }

// Dead tracks past the skip cap must still reach the live track: known-dead
// tracks step over without attempts, or the loop gives up after maxRetries.
func TestAdvanceNextSkipsKnownDeadWithoutBurningAttempts(t *testing.T) {
	const liveIdx = 12
	var uris []string
	for i := 0; i <= liveIdx; i++ {
		uris = append(uris, "spotify:track:40000000000000000000"+string([]byte{'0' + byte(i/10), '0' + byte(i%10)}))
	}

	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), uris)
	current, _ := newSkipTestStream(t, uris[0], 30_000)
	p.primaryStream = current
	for i := 1; i <= liveIdx; i++ {
		stream, _ := newSkipTestStream(t, uris[i], 30_000)
		id, err := golibrespot.SpotifyIdFromUri(uris[i])
		if err != nil {
			t.Fatalf("parse uri: %v", err)
		}
		if !p.putTransitionCachedStream(*id, stream) {
			t.Fatalf("seed cache for %s", uris[i])
		}
	}
	// Eleven dead tracks with a ten-attempt cap: only no-burn memory crosses.
	for i := 1; i < liveIdx; i++ {
		p.rememberDeadTrack(uris[i])
	}

	hasNext, err := p.advanceNext(context.Background(), true, false)
	if err != nil {
		t.Fatalf("advanceNext: %v", err)
	}
	if !hasNext {
		t.Fatal("expected to reach the live track, not exhaust the queue")
	}
	if !p.state.player.IsPlaying {
		t.Fatal("expected playback to continue on the live track, not give up")
	}
	if got := p.state.player.Track.Uri; got != uris[liveIdx] {
		t.Fatalf("expected to land on %s, got %s", uris[liveIdx], got)
	}
	// The dead tracks were never loaded: their streams sit untouched.
	id1, _ := golibrespot.SpotifyIdFromUri(uris[1])
	if !p.hasTransitionCachedStream(*id1) {
		t.Fatal("known-dead streams must not be promoted")
	}
}

// A stale clock must still take the staged stream on fresh start: the rebase
// inflates the position, and deriving "fresh start" from it cold-loads instead —
// panicking on the test nil spclient, losing the gapless transition in prod.
func TestLoadCurrentTrackTakesStagedStreamWithStaleClock(t *testing.T) {
	uri := "spotify:track:0000000000000000000007"
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{uri})
	staged, _ := newSkipTestStream(t, uri, 30_000)
	id, err := golibrespot.SpotifyIdFromUri(uri)
	if err != nil {
		t.Fatalf("parse uri: %v", err)
	}
	if !p.putTransitionCachedStream(*id, staged) {
		t.Fatal("seed cache")
	}
	p.state.player.Timestamp = time.Now().UnixMilli() - 50
	p.state.player.PlaybackSpeed = 1
	p.state.player.IsPlaying = true

	if err := p.loadCurrentTrack(context.Background(), false, false); err != nil {
		t.Fatalf("loadCurrentTrack: %v", err)
	}
	if p.primaryStream != staged {
		t.Fatal("fresh start must take the staged stream, not cold-load")
	}
}

func makeTrackURI(idx int) string {
	return "spotify:track:500000000000000000" + string([]byte{
		'0' + byte((idx/1000)%10),
		'0' + byte((idx/100)%10),
		'0' + byte((idx/10)%10),
		'0' + byte(idx%10),
	})
}

func TestAdvanceNextRepeatContextAllDeadStopsAfterOneCycle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		uris    []string
		shuffle bool
	}{
		{"single-track", []string{makeTrackURI(1)}, false},
		{"multi-track", []string{makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)}, false},
		{"shuffled-multi-track", []string{makeTrackURI(1), makeTrackURI(2), makeTrackURI(3), makeTrackURI(4)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, updates := newSkipTestPlayer(t, newPipeBackedPlayer(t), tc.uris)
			p.state.player.Options.RepeatingContext = true
			if tc.shuffle {
				if err := p.state.tracks.ToggleShuffle(context.Background(), true); err != nil {
					t.Fatalf("toggle shuffle: %v", err)
				}
				p.state.player.Options.ShufflingContext = true
			}
			for _, uri := range tc.uris {
				p.rememberDeadTrack(uri)
			}
			loadCalls := 0
			p.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
				loadCalls++
				return nil, golibrespot.ErrMediaRestricted
			}

			done := make(chan struct{})
			var hasNext bool
			var err error
			go func() {
				hasNext, err = p.advanceNext(context.Background(), true, false)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("repeat-context dead-track recovery spun instead of terminating")
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if hasNext {
				t.Fatal("expected exhausted repeat context to return hasNext=false")
			}
			if loadCalls != 0 {
				t.Fatalf("remembered dead tracks should not trigger real loads, got %d", loadCalls)
			}
			if p.state.player.IsPlaying || p.state.player.IsPaused || p.state.player.IsBuffering {
				t.Fatalf("expected stopped transport, got playing=%t paused=%t buffering=%t",
					p.state.player.IsPlaying, p.state.player.IsPaused, p.state.player.IsBuffering)
			}
			if !p.terminalErrActive {
				t.Fatal("expected authoritative terminal error latch on exhaustion")
			}
			var errMsgs []string
			for len(updates) > 0 {
				if u := <-updates; u.Error != "" {
					errMsgs = append(errMsgs, u.Error)
				}
			}
			if len(errMsgs) != 1 {
				t.Fatalf("expected exactly one stopped error push, got %d (%v)", len(errMsgs), errMsgs)
			}
		})
	}
}

func TestAdvanceNextRepeatContextDuplicatesReachValidSuccessor(t *testing.T) {
	dead := makeTrackURI(10)
	live := makeTrackURI(20)
	// Duplicate dead URIs before a valid successor must not trip cycle detection early.
	uris := []string{makeTrackURI(1), dead, dead, live}
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), uris)
	p.state.player.Options.RepeatingContext = true

	realLoads := 0
	p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		realLoads++
		if id.Uri() == dead {
			return nil, golibrespot.ErrMediaRestricted
		}
		s, _ := newSkipTestStream(t, id.Uri(), 30_000)
		return s, nil
	}

	hasNext, err := p.advanceNext(context.Background(), true, false)
	if err != nil {
		t.Fatalf("advanceNext: %v", err)
	}
	if !hasNext {
		t.Fatal("expected to reach the live successor past duplicate dead URIs")
	}
	if got := p.currentTrackURI(); got != live {
		t.Fatalf("landed on %q, want %q", got, live)
	}
	// First dead URI burned 1 real load, second occurrence was skipped via deadTracks, live track used 1 load.
	if realLoads != 2 {
		t.Fatalf("expected 2 real loads (1 dead + 1 live), got %d", realLoads)
	}
}

func TestAdvanceNextDistinguishesPermanentAndTransientErrors(t *testing.T) {
	t.Run("transient-not-remembered", func(t *testing.T) {
		uris := []string{makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)}
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), uris)
		p.state.player.Options.RepeatingContext = true
		p.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
			return nil, context.DeadlineExceeded
		}
		hasNext, err := p.advanceNext(context.Background(), true, false)
		if err == nil {
			t.Fatal("expected transient error to propagate")
		}
		if hasNext {
			t.Fatal("expected hasNext=false on transient failure")
		}
		if p.isDeadTrack(uris[1]) {
			t.Fatal("transient failure must never poison deadTracks")
		}
	})

	t.Run("permanent-cap-stops", func(t *testing.T) {
		uris := make([]string, 0, maxUnplayableRealLoads+3)
		for i := range maxUnplayableRealLoads + 3 {
			uris = append(uris, makeTrackURI(100+i))
		}
		p, updates := newSkipTestPlayer(t, newPipeBackedPlayer(t), uris)
		p.state.player.Options.RepeatingContext = true
		loads := 0
		p.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
			loads++
			return nil, golibrespot.ErrNoSupportedFormats
		}
		hasNext, err := p.advanceNext(context.Background(), true, false)
		if err != nil {
			t.Fatalf("unexpected error on permanent exhaustion: %v", err)
		}
		if hasNext {
			t.Fatal("expected hasNext=false at real-load cap")
		}
		if loads != maxUnplayableRealLoads {
			t.Fatalf("expected %d real loads, got %d", maxUnplayableRealLoads, loads)
		}
		var sawErr bool
		for len(updates) > 0 {
			if u := <-updates; u.Error != "" {
				sawErr = true
			}
		}
		if !sawErr {
			t.Fatal("expected authoritative stopped error after hitting real-load cap")
		}
	})
}

func TestAdvanceNextRespectsVisitBudgetAndCancellation(t *testing.T) {
	t.Run("visit-budget", func(t *testing.T) {
		uris := make([]string, 0, maxDeadTrackVisits+20)
		dead := makeTrackURI(999)
		uris = append(uris, makeTrackURI(1))
		for range maxDeadTrackVisits + 19 {
			uris = append(uris, dead)
		}
		p, updates := newSkipTestPlayer(t, newPipeBackedPlayer(t), uris)
		p.state.player.Options.RepeatingContext = true
		p.rememberDeadTrack(dead)

		hasNext, err := p.advanceNext(context.Background(), true, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if hasNext {
			t.Fatal("expected visit budget exhaustion to stop")
		}
		var sawErr bool
		for len(updates) > 0 {
			if u := <-updates; u.Error != "" {
				sawErr = true
			}
		}
		if !sawErr {
			t.Fatal("expected authoritative stopped error on visit budget exhaustion")
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		uris := []string{makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)}
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), uris)
		p.state.player.Options.RepeatingContext = true
		p.rememberDeadTrack(uris[1])
		p.rememberDeadTrack(uris[2])

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := p.advanceNext(ctx, true, false)
		if err != context.Canceled {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}
