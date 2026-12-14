package librespot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
	"github.com/elxgy/go-librespot/audio"
	"github.com/elxgy/go-librespot/dealer"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	metadatapb "github.com/elxgy/go-librespot/proto/spotify/metadata"
	"github.com/elxgy/go-librespot/spclient"
	"github.com/elxgy/go-librespot/tracks"
	"google.golang.org/protobuf/proto"
)

type runHarness struct {
	streamMu sync.RWMutex
	streamFn func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error)
	player   *AppPlayer
	tuiCmdCh chan TUICommand
	updates  <-chan *PlaybackStateUpdate
	msgCh    chan dealer.Message
	reqCh    chan dealer.Request
	apCh     chan ap.Packet
	cancel   context.CancelFunc
}

func newRunHarness(t *testing.T, uris []string) *runHarness {
	t.Helper()
	pl := newPipeBackedPlayer(t)
	p, updates := newSkipTestPlayer(t, pl, uris)
	p.stop = make(chan struct{}, 1)
	p.runDone = make(chan struct{})
	p.prefetchJobs = make(chan prefetchJob, 16)
	p.prefetchDone = make(chan prefetchResult, 16)
	p.queueMetaUpdated = make(chan struct{}, 1)
	p.connectPutLane = newConnectPutLane()
	p.testSkipDealerConnect = true
	p.runtime.Cfg.DisableAutoplay = true

	msgCh := make(chan dealer.Message, 8)
	reqCh := make(chan dealer.Request, 8)
	apCh := make(chan ap.Packet, 8)
	p.testMsgRecv = msgCh
	p.testReqRecv = reqCh
	p.testApRecv = apCh

	return &runHarness{
		player:   p,
		tuiCmdCh: make(chan TUICommand, 8),
		updates:  updates,
		msgCh:    msgCh,
		reqCh:    reqCh,
		apCh:     apCh,
	}
}

func (h *runHarness) start(t *testing.T) {
	t.Helper()
	h.streamFn = h.player.newStreamFn
	if h.streamFn != nil {
		h.player.newStreamFn = func(ctx context.Context, id golibrespot.SpotifyId, pos int64) (*player.Stream, error) {
			h.streamMu.RLock()
			fn := h.streamFn
			h.streamMu.RUnlock()
			return fn(ctx, id, pos)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go h.player.Run(ctx, h.tuiCmdCh)
	deadline := time.Now().Add(2 * time.Second)
	for !h.player.runStarted.Load() {
		if time.Now().After(deadline) {
			t.Fatal("AppPlayer.Run did not start")
		}
		time.Sleep(time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		h.player.Close()
	})
}

func (h *runHarness) setStreamFn(fn func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error)) {
	h.streamMu.Lock()
	h.streamFn = fn
	h.streamMu.Unlock()
}

func waitForUpdate(t *testing.T, ch <-chan *PlaybackStateUpdate, timeout time.Duration, pred func(*PlaybackStateUpdate) bool) *PlaybackStateUpdate {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case u := <-ch:
			if u != nil && pred(u) {
				return u
			}
		case <-deadline:
			t.Fatalf("timed out after %s waiting for matching PlaybackStateUpdate", timeout)
			return nil
		}
	}
}

func newTestSpclient(t *testing.T, handler http.HandlerFunc) *spclient.Spclient {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "https://")
	sp, err := spclient.NewSpclient(
		context.Background(),
		noopLogger{},
		srv.Client(),
		func(context.Context) string { return host },
		func(context.Context, bool) (string, error) { return "test-token", nil },
		"test-device",
		"test-client-token",
	)
	if err != nil {
		t.Fatalf("new spclient: %v", err)
	}
	return sp
}

func TestRunRemainsResponsiveDuringBlockedColdLoadAndCancelsOnClose(t *testing.T) {
	u1 := makeTrackURI(1)
	u2 := makeTrackURI(2)
	h := newRunHarness(t, []string{u1})

	// Seed an active playing stream so Pause/Volume work immediately.
	s1, _ := newSkipTestStream(t, u1, 60_000)
	h.player.primaryStream = s1
	h.player.installedStream = s1
	if err := h.player.player.SetPrimaryStream(s1.Source, false, false); err != nil {
		t.Fatalf("seed primary stream: %v", err)
	}
	h.player.activeStreamGen = h.player.player.StreamGen()
	h.player.setPlayerTransportState(true, false, false)

	loadStarted := make(chan struct{})
	loadCanceled := make(chan struct{})
	h.player.resolveContextFn = func(ctx context.Context, uri string) (*connectpb.Context, error) {
		close(loadStarted)
		<-ctx.Done()
		close(loadCanceled)
		return nil, ctx.Err()
	}
	h.player.newStreamFn = func(ctx context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		s, _ := newSkipTestStream(t, id.Uri(), 60_000)
		return s, nil
	}
	h.player.persistVolumeFn = func(uint32) error { return nil }
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }

	h.start(t)

	// Kick off a blocked context load.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContext, URI: "spotify:playlist:slow"}
	select {
	case <-loadStarted:
	case <-time.After(time.Second):
		t.Fatal("expected blocked context resolve to start off-loop")
	}

	// Unrelated owner commands must complete well under 250ms while resolve is blocked.
	start := time.Now()
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPause}
	waitForUpdate(t, h.updates, 250*time.Millisecond, func(u *PlaybackStateUpdate) bool {
		return !u.Playing && u.Error == ""
	})
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("pause latency during blocked load = %s, want <= 250ms", elapsed)
	}

	// A newer play request must supersede and cancel the blocked load without promoting it.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayTrack, URI: u2}
	select {
	case <-loadCanceled:
	case <-time.After(time.Second):
		t.Fatal("newer play request did not cancel older blocked context resolve")
	}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u2) && u.Playing
	})

	// Hold a new cold stream load and verify Close() exits within 2s.
	streamBlocked := make(chan struct{})
	h.setStreamFn(func(ctx context.Context, _ golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		select {
		case <-streamBlocked:
		default:
			close(streamBlocked)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayTrack, URI: u1}
	select {
	case <-streamBlocked:
	case <-time.After(time.Second):
		t.Fatal("expected blocked NewStream to start")
	}

	closeStart := time.Now()
	h.player.Close()
	if elapsed := time.Since(closeStart); elapsed > 2*time.Second {
		t.Fatalf("Close() during blocked NewStream took %s, want <= 2s", elapsed)
	}
}

func TestRunRetainsActiveStreamOnRecoverableFailureAndNoLatePromotion(t *testing.T) {
	u1 := makeTrackURI(1)
	u2 := makeTrackURI(2)
	u3 := makeTrackURI(3)
	h := newRunHarness(t, []string{u1})

	s1, src1 := newSkipTestStream(t, u1, 60_000)
	h.player.primaryStream = s1
	h.player.installedStream = s1
	if err := h.player.player.SetPrimaryStream(s1.Source, false, false); err != nil {
		t.Fatalf("seed primary: %v", err)
	}
	h.player.activeStreamGen = h.player.player.StreamGen()
	h.player.setPlayerTransportState(true, false, false)

	// Recoverable cold-load failure for u2 must keep s1 alive.
	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		if id.Uri() == u2 {
			return nil, errors.New("temporary cdn failure")
		}
		s, _ := newSkipTestStream(t, id.Uri(), 60_000)
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)

	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayTrack, URI: u2, ReqToken: 77}
	errU := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.Error != ""
	})
	if errU.ReqToken != 77 {
		t.Fatalf("expected correlated ReqToken 77 on failure, got %d", errU.ReqToken)
	}
	if src1.isClosed() {
		t.Fatal("recoverable preparation failure closed the active playing stream")
	}

	// Late slow stream for u2 must be closed off-loop and never promoted after u3 wins.
	u2Started := make(chan struct{})
	u2Release := make(chan struct{})
	var lateSrc *fakeAudioSource
	var mu sync.Mutex
	h.setStreamFn(func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		if id.Uri() == u2 {
			close(u2Started)
			<-u2Release
			s, src := newSkipTestStream(t, u2, 60_000)
			mu.Lock()
			lateSrc = src
			mu.Unlock()
			return s, nil
		}
		s, _ := newSkipTestStream(t, id.Uri(), 60_000)
		return s, nil
	})

	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayTrack, URI: u2}
	<-u2Started
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayTrack, URI: u3}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u3) && u.Playing
	})
	close(u2Release)

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		src := lateSrc
		mu.Unlock()
		if src != nil && src.isClosed() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("superseded late stream was not closed off-loop")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDetachedPagingTopUpAndSkipKeepRunResponsive(t *testing.T) {
	u1 := makeTrackURI(1)
	u2 := makeTrackURI(2)
	u3 := makeTrackURI(3)

	pageStarted := make(chan struct{}, 1)
	pageRelease := make(chan struct{})
	sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case pageStarted <- struct{}{}:
		default:
		}
		select {
		case <-pageRelease:
		case <-r.Context().Done():
			return
		}
		page := connectpb.ContextPage{
			PageUrl: "hm://page/1",
			Tracks: []*connectpb.ContextTrack{
				{Uri: u2, Uid: "t2"},
				{Uri: u3, Uid: "t3"},
			},
		}
		_ = json.NewEncoder(w).Encode(&page)
	})

	multiCtx := &connectpb.Context{
		Uri: "spotify:playlist:paged",
		Pages: []*connectpb.ContextPage{{
			PageUrl:     "hm://page/0",
			NextPageUrl: "hm://page/1",
			Tracks:      []*connectpb.ContextTrack{{Uri: u1, Uid: "t1"}},
		}},
	}
	tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, multiCtx, 0)
	if err != nil {
		t.Fatalf("new track list: %v", err)
	}
	if !tl.GoNext(context.Background()) {
		t.Fatal("expected initial track on page 0")
	}

	h := newRunHarness(t, []string{u1})
	h.player.state.tracks = tl
	h.player.syncPlayerTrackState(tl, nil)
	s1, _ := newSkipTestStream(t, u1, 60_000)
	h.player.primaryStream = s1
	h.player.installedStream = s1
	if err := h.player.player.SetPrimaryStream(s1.Source, false, false); err != nil {
		t.Fatalf("seed primary: %v", err)
	}
	h.player.activeStreamGen = h.player.player.StreamGen()
	h.player.setPlayerTransportState(true, false, false)
	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		s, _ := newSkipTestStream(t, id.Uri(), 60_000)
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)

	// Skip past the end of page 0 triggers detached page 1 fetch off-loop.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext}
	select {
	case <-pageStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected detached page fetch to start")
	}

	// Pause must be served within 250ms while page 1 fetch is blocked.
	pauseStart := time.Now()
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPause}
	waitForUpdate(t, h.updates, 250*time.Millisecond, func(u *PlaybackStateUpdate) bool {
		return !u.Playing && u.Error == ""
	})
	if elapsed := time.Since(pauseStart); elapsed > 250*time.Millisecond {
		t.Fatalf("pause latency during blocked page fetch = %s, want <= 250ms", elapsed)
	}

	close(pageRelease)
	// Page 1 applies on Run and skip resumes onto u2!
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u2)
	})
}

func TestConnectPutLaneSingleFlightRetryAndConnGenFence(t *testing.T) {
	oldBase := connectPutRetryBase
	connectPutRetryBase = 15 * time.Millisecond
	t.Cleanup(func() { connectPutRetryBase = oldBase })

	h := newRunHarness(t, []string{makeTrackURI(1)})
	var inFlight atomic.Int32
	var maxConcurrent atomic.Int32
	var attempts atomic.Int32
	var mu sync.Mutex
	var seenReasons []connectpb.PutStateReason
	var seenConnGens []uint64
	putBlock := make(chan struct{})
	firstPutEntered := make(chan struct{}, 1)
	delivered := make(chan struct{}, 8)

	h.player.putConnectStateFn = func(ctx context.Context, job connectPutJob) error {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		n := attempts.Add(1)
		if n == 1 {
			select {
			case firstPutEntered <- struct{}{}:
			default:
			}
			select {
			case <-putBlock:
			case <-ctx.Done():
				return ctx.Err()
			}
			// Fail first attempt with transient 500 to test retry.
			return errors.New("put state request failed with status 500")
		}
		mu.Lock()
		seenReasons = append(seenReasons, job.reason)
		seenConnGens = append(seenConnGens, job.connGen)
		mu.Unlock()
		select {
		case delivered <- struct{}{}:
		default:
		}
		return nil
	}
	h.player.persistVolumeFn = func(uint32) error { return nil }
	h.start(t)

	// Fire NEW_DEVICE on connection 1.
	h.msgCh <- dealer.Message{
		Uri:     "hm://pusher/v1/connections/conn-1",
		Headers: map[string]string{"Spotify-Connection-Id": "conn-1"},
	}
	select {
	case <-firstPutEntered:
	case <-time.After(time.Second):
		t.Fatal("expected NEW_DEVICE PUT to enter worker")
	}

	// While PUT 1 is blocked, Run must stay responsive to volume commands (< 250ms).
	volStart := time.Now()
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSetVolume, Volume: 20}
	if elapsed := time.Since(volStart); elapsed > 250*time.Millisecond {
		t.Fatalf("volume enqueue stalled: %s", elapsed)
	}

	// Release PUT 1 (it fails with 500 -> worker retries NEW_DEVICE -> succeeds).
	close(putBlock)
	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("expected retried NEW_DEVICE PUT to succeed")
	}

	if maxConcurrent.Load() > 1 {
		t.Fatalf("observed %d concurrent Connect PUTs, want at most 1", maxConcurrent.Load())
	}

	// Now send a newer connection ID (connGen 2): older connGen jobs must be fenced.
	h.msgCh <- dealer.Message{
		Uri:     "hm://pusher/v1/connections/conn-2",
		Headers: map[string]string{"Spotify-Connection-Id": "conn-2"},
	}
	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("expected conn-2 NEW_DEVICE PUT")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenConnGens) < 2 || seenConnGens[len(seenConnGens)-1] != 2 {
		t.Fatalf("expected latest delivered connGen=2, got %v (reasons=%v)", seenConnGens, seenReasons)
	}
}

func TestPermanentDealerLossExitsRunAndCancelsInFlightLoad(t *testing.T) {
	h := newRunHarness(t, []string{makeTrackURI(1)})
	loadStarted := make(chan struct{})
	loadCanceled := make(chan struct{})
	h.player.resolveContextFn = func(ctx context.Context, _ string) (*connectpb.Context, error) {
		close(loadStarted)
		<-ctx.Done()
		close(loadCanceled)
		return nil, ctx.Err()
	}
	h.start(t)

	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContext, URI: "spotify:playlist:stalled"}
	<-loadStarted

	// Closing msgCh simulates permanent dealer loss after fork exhausts reconnects.
	close(h.msgCh)

	select {
	case <-loadCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("permanent dealer loss did not cancel in-flight off-loop load")
	}
	select {
	case <-h.player.runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("AppPlayer.Run did not exit cleanly after permanent dealer loss")
	}
	waitForUpdate(t, h.updates, time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TerminalError && strings.Contains(u.Error, "connection lost")
	})
}

func TestTransferRegressionsAndUpstreamFixes(t *testing.T) {
	t.Run("71fc389_keep_manual_queue_on_new_context", func(t *testing.T) {
		u1, u2, u3, q1, q2 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3), makeTrackURI(91), makeTrackURI(92)
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{u1, u2})
		p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			s, _ := newSkipTestStream(t, id.Uri(), 30_000)
			return s, nil
		}
		p.addToQueue(context.Background(), &connectpb.ContextTrack{Uri: q1})
		p.addToQueue(context.Background(), &connectpb.ContextTrack{Uri: q2})

		newCtx := &connectpb.Context{
			Uri:   "spotify:playlist:new",
			Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: u3}}}},
		}
		if err := p.loadContext(context.Background(), newCtx, nil, false, true); err != nil {
			t.Fatalf("loadContext: %v", err)
		}
		upcoming := p.state.tracks.UpcomingTracksLoaded(10)
		if len(upcoming) < 2 || upcoming[0].Uri != q1 || upcoming[1].Uri != q2 {
			t.Fatalf("expected manual queue [%s, %s] preserved ahead of new context, got %+v", q1, q2, upcoming)
		}
	})

	t.Run("2083520_keep_context_place_when_transfer_plays_queued_track", func(t *testing.T) {
		ctxTracks := make([]*connectpb.ContextTrack, 7)
		for i := range ctxTracks {
			ctxTracks[i] = &connectpb.ContextTrack{Uri: makeTrackURI(10 + i), Uid: "u" + string(rune('0'+i))}
		}
		queuedTrack := &connectpb.ContextTrack{Uri: makeTrackURI(99), Uid: "q1", Metadata: map[string]string{"is_queued": "true"}}
		ts := &connectpb.TransferState{
			Options: &connectpb.ContextPlayerOptions{},
			CurrentSession: &connectpb.Session{
				CurrentUid: "u5",
				Context: &connectpb.Context{
					Uri:   "spotify:playlist:jam",
					Pages: []*connectpb.ContextPage{{Tracks: ctxTracks}},
				},
			},
			Playback: &connectpb.Playback{
				CurrentTrack: queuedTrack,
				Timestamp:    time.Now().UnixMilli(),
			},
			Queue: &connectpb.Queue{
				Tracks:         []*connectpb.ContextTrack{queuedTrack},
				IsPlayingQueue: true,
			},
		}
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			s, _ := newSkipTestStream(t, id.Uri(), 30_000)
			return s, nil
		}
		payload, _ := proto.Marshal(ts)
		var req dealer.RequestPayload
		req.Command.Endpoint = "transfer"
		req.Command.Data = payload
		if err := p.handlePlayerCommand(context.Background(), req); err != nil {
			t.Fatalf("transfer: %v", err)
		}
		if got := p.currentTrackURI(); got != queuedTrack.Uri {
			t.Fatalf("expected queued track %s playing first, got %s", queuedTrack.Uri, got)
		}
		if !p.state.tracks.GoNext(context.Background()) {
			t.Fatal("expected context to resume after queue")
		}
		if got := p.state.tracks.CurrentTrack().Uri; got != ctxTracks[5].Uri {
			t.Fatalf("after queue finished, expected context track 5 (%s), got %s", ctxTracks[5].Uri, got)
		}
		if !p.state.tracks.GoNext(context.Background()) || p.state.tracks.CurrentTrack().Uri != ctxTracks[6].Uri {
			t.Fatalf("expected track 6 (%s) next, got %+v", ctxTracks[6].Uri, p.state.tracks.CurrentTrack())
		}
	})

	t.Run("8822669_empty_current_track_starts_at_top", func(t *testing.T) {
		u1, u2 := makeTrackURI(1), makeTrackURI(2)
		ts := &connectpb.TransferState{
			Options: &connectpb.ContextPlayerOptions{},
			CurrentSession: &connectpb.Session{
				Context: &connectpb.Context{
					Uri:   "spotify:playlist:top",
					Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: u1}, {Uri: u2}}}},
				},
			},
			Playback: &connectpb.Playback{CurrentTrack: nil, Timestamp: time.Now().UnixMilli()},
		}
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(9)})
		p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			s, _ := newSkipTestStream(t, id.Uri(), 30_000)
			return s, nil
		}
		payload, _ := proto.Marshal(ts)
		var req dealer.RequestPayload
		req.Command.Endpoint = "transfer"
		req.Command.Data = payload
		if err := p.handlePlayerCommand(context.Background(), req); err != nil {
			t.Fatalf("transfer with nil current track: %v", err)
		}
		if got := p.currentTrackURI(); got != u1 {
			t.Fatalf("expected track 0 (%s), got %s", u1, got)
		}
	})

	t.Run("11ba5c8_always_play_something_takes_over_idle", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		p.connectPutLane = newConnectPutLane()
		var req dealer.RequestPayload
		req.Command.Endpoint = "transfer"
		req.Command.Options.RestoreTrack = "always_play_something"
		if err := p.handlePlayerCommand(context.Background(), req); err != nil {
			t.Fatalf("empty transfer with always_play_something: %v", err)
		}
		if !p.state.active {
			t.Fatal("expected device to become active idle on always_play_something")
		}
		if p.state.player.IsPlaying || p.state.player.IsBuffering {
			t.Fatal("expected idle state (not playing/buffering)")
		}
	})

	t.Run("2a1795c_fallback_on_403_context_resolve_error", func(t *testing.T) {
		curURI := makeTrackURI(41)
		qURI := makeTrackURI(42)
		ts := &connectpb.TransferState{
			Options: &connectpb.ContextPlayerOptions{},
			CurrentSession: &connectpb.Session{
				Context: &connectpb.Context{Uri: "spotify:playlist:private-jam"},
			},
			Playback: &connectpb.Playback{
				CurrentTrack: &connectpb.ContextTrack{Uri: curURI},
				Timestamp:    time.Now().UnixMilli(),
			},
			Queue: &connectpb.Queue{
				Tracks: []*connectpb.ContextTrack{{Uri: qURI, Uid: "q1"}},
			},
		}
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		p.resolveTrackListFn = func(context.Context, *connectpb.Context) (*tracks.List, error) {
			return nil, &spclient.ContextResolveError{StatusCode: http.StatusForbidden}
		}
		p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			s, _ := newSkipTestStream(t, id.Uri(), 30_000)
			return s, nil
		}
		payload, _ := proto.Marshal(ts)
		var req dealer.RequestPayload
		req.Command.Endpoint = "transfer"
		req.Command.Data = payload
		if err := p.handlePlayerCommand(context.Background(), req); err != nil {
			t.Fatalf("403 transfer fallback failed: %v", err)
		}
		if got := p.currentTrackURI(); got != curURI {
			t.Fatalf("expected fallback track %s, got %s", curURI, got)
		}
		upcoming := p.state.tracks.UpcomingTracksLoaded(5)
		if len(upcoming) != 1 || upcoming[0].Uri != qURI {
			t.Fatalf("expected transferred queue [%s] preserved on 403 fallback, got %+v", qURI, upcoming)
		}
	})

	t.Run("ac1d343_retain_session_keeps_live_stream", func(t *testing.T) {
		u1, u2 := makeTrackURI(51), makeTrackURI(52)
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{u1})
		s1, src1 := newSkipTestStream(t, u1, 60_000)
		p.state.setActive(true)
		p.primaryStream = s1
		p.installedStream = s1
		p.setPlayerTransportState(true, false, false)
		p.setPlayerPositionAtNow(10_000)

		newStreamCalls := 0
		p.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
			newStreamCalls++
			return nil, errors.New("must not recreate stream on retain_session continuation")
		}
		ts := &connectpb.TransferState{
			Options: &connectpb.ContextPlayerOptions{},
			CurrentSession: &connectpb.Session{
				Context: &connectpb.Context{
					Uri:   "spotify:playlist:jam-updated",
					Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: u1}, {Uri: u2}}}},
				},
			},
			Playback: &connectpb.Playback{
				CurrentTrack:          &connectpb.ContextTrack{Uri: u1},
				Timestamp:             time.Now().UnixMilli(),
				PositionAsOfTimestamp: 10_500, // within 3s tolerance -> no seek/reload
			},
		}
		payload, _ := proto.Marshal(ts)
		var req dealer.RequestPayload
		req.Command.Endpoint = "transfer"
		req.Command.Options.RetainSession = "retain_original"
		req.Command.Data = payload
		if err := p.handlePlayerCommand(context.Background(), req); err != nil {
			t.Fatalf("retain_session continuation transfer failed: %v", err)
		}
		if newStreamCalls != 0 {
			t.Fatalf("expected 0 NewStream calls, got %d", newStreamCalls)
		}
		if p.primaryStream != s1 || src1.isClosed() {
			t.Fatal("expected live primaryStream to remain uninterrupted")
		}
	})

	t.Run("b0dacd9_abandon_transfer_on_failure_and_loadgen_guard", func(t *testing.T) {
		h := newRunHarness(t, []string{makeTrackURI(1)})
		failResolve := make(chan struct{})
		resolveEntered := make(chan struct{}, 1)
		h.player.resolveTrackListFn = func(ctx context.Context, spotCtx *connectpb.Context) (*tracks.List, error) {
			if spotCtx.Uri == "spotify:playlist:broken" {
				select {
				case resolveEntered <- struct{}{}:
				default:
				}
				select {
				case <-failResolve:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return nil, errors.New("500 internal error")
			}
			return tracks.NewTrackListFromContext(ctx, noopLogger{}, nil, spotCtx, 0)
		}
		h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			s, _ := newSkipTestStream(t, id.Uri(), 30_000)
			return s, nil
		}
		h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
		h.start(t)

		// First: unclaimed/expired dealer.Request must be discarded without mutating state.
		var expiredReq dealer.Request
		expiredReq.MessageIdent = "hm://connect-state/v1/player/command"
		expiredReq.Payload.Command.Endpoint = "pause"
		h.reqCh <- expiredReq

		// Now test abandonTransfer via async resolve failure on a fresh harness without racing Run.
		h2 := newRunHarness(t, []string{makeTrackURI(1)})
		h2.player.resolveTrackListFn = func(context.Context, *connectpb.Context) (*tracks.List, error) {
			return nil, errors.New("500 internal error")
		}
		h2.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
		h2.player.loadJobs = make(chan loadJob, 4)
		h2.player.loadDone = make(chan loadOpResult, 4)
		h2.player.runStarted.Store(true)
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		h2.player.setRunContext(ctx2, cancel2)
		go h2.player.runLoadWorker(ctx2)

		ts := &connectpb.TransferState{
			Options:        &connectpb.ContextPlayerOptions{},
			CurrentSession: &connectpb.Session{Context: &connectpb.Context{Uri: "spotify:playlist:broken"}},
			Playback:       &connectpb.Playback{CurrentTrack: &connectpb.ContextTrack{Uri: makeTrackURI(61)}, Timestamp: time.Now().UnixMilli()},
		}
		h2.player.startTransferAsync(ts, "dev-a", false, false, h2.player.nextOpGen(), nil)
		res := <-h2.player.loadDone
		h2.player.handleLoadResult(res)
		if h2.player.state.player.IsPlaying || h2.player.state.player.IsBuffering || h2.player.state.player.ContextUri != "" {
			t.Fatalf("abandonTransfer did not reset state: playing=%t buffering=%t ctx=%q",
				h2.player.state.player.IsPlaying, h2.player.state.player.IsBuffering, h2.player.state.player.ContextUri)
		}

		// Superseded loadGen must NOT undo a newer play.
		h2.player.startTransferAsync(ts, "dev-a", false, false, h2.player.nextOpGen(), nil)
		resStale := <-h2.player.loadDone
		// Simulate a newer play advancing loadGen and setting context.
		h2.player.loadGen++
		h2.player.state.player.ContextUri = "spotify:playlist:newer"
		h2.player.state.player.IsPlaying = true
		h2.player.handleLoadResult(resStale)
		if h2.player.state.player.ContextUri != "spotify:playlist:newer" || !h2.player.state.player.IsPlaying {
			t.Fatal("stale failed transfer undid a newer play")
		}
		close(failResolve)
		_ = resolveEntered
	})
}

func TestStreamGenFilteringNilTrackSafetyAndNoSkipSupersede(t *testing.T) {
	u1, u2 := makeTrackURI(1), makeTrackURI(2)
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{u1, u2})
	s1, _ := newSkipTestStream(t, u1, 60_000)
	p.primaryStream = s1
	p.installedStream = s1
	p.activeStreamGen = 5
	p.setPlayerTransportState(true, false, false)
	p.setPlayerPositionAtNow(60_000)

	// 3a3181a: stale NotPlaying / Stop (StreamGen < activeStreamGen) must be ignored.
	p.handlePlayerEvent(&player.Event{Type: player.EventTypeNotPlaying, StreamGen: 4})
	if got := p.currentTrackURI(); got != u1 {
		t.Fatalf("stale NotPlaying advanced track to %s, want %s", got, u1)
	}
	p.handlePlayerEvent(&player.Event{Type: player.EventTypeStop, StreamGen: 4})
	if p.stopRecoveryFailures != 0 {
		t.Fatalf("stale Stop armed recovery guard: %d", p.stopRecoveryFailures)
	}

	// 20315b5: nil Track during async resolve must not panic on player events or seek.
	p.state.player.Track = nil
	p.handlePlayerEvent(&player.Event{Type: player.EventTypePause, StreamGen: 5})
	p.handlePlayerEvent(&player.Event{Type: player.EventTypePlay, StreamGen: 5})
	_ = p.seek(context.Background(), 1000)

	// 85c8ec4: skipNext with nil tracks must not supersede an in-flight loadGen.
	p.state.tracks = nil
	p.loadGen = 9
	p.latestLoadGen.Store(9)
	if err := p.skipNext(context.Background(), &connectpb.ContextTrack{Uri: u2}); err != nil {
		t.Fatalf("skipNext with nil tracks: %v", err)
	}
	if p.loadGen != 9 {
		t.Fatalf("skipNext without context superseded loadGen: got %d, want 9", p.loadGen)
	}
}

func TestExpiredStagedStreamBypassedForFreshLoad(t *testing.T) {
	oldMaxAge := stagedStreamMaxAge
	stagedStreamMaxAge = 10 * time.Millisecond
	t.Cleanup(func() { stagedStreamMaxAge = oldMaxAge })

	uri := makeTrackURI(71)
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{uri})
	stale, staleSrc := newSkipTestStream(t, uri, 30_000)
	id, _ := golibrespot.SpotifyIdFromUri(uri)
	p.transitionCache.PutAt(*id, stale, time.Now().Add(-time.Second))

	fresh, _ := newSkipTestStream(t, uri, 30_000)
	freshCalls := 0
	p.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
		freshCalls++
		return fresh, nil
	}

	if err := p.loadCurrentTrack(context.Background(), false, false); err != nil {
		t.Fatalf("loadCurrentTrack: %v", err)
	}
	if freshCalls != 1 {
		t.Fatalf("expected 1 fresh cold load for expired staged stream, got %d", freshCalls)
	}
	if p.primaryStream != fresh {
		t.Fatal("expected fresh stream to be installed instead of expired staged stream")
	}
	waitClosed(t, staleSrc)
}

func TestSaturatedPlaybackChannelRetainsAndRedeliversTerminalError(t *testing.T) {
	for _, message := range []string{"playback stopped: no playable tracks available", "Spotify throttled (2). Retry later"} {
		t.Run(message, func(t *testing.T) {
			p, ch := newStopRecoveryTestPlayer(t)
			// Saturate the playback state channel completely.
			for len(ch) < cap(ch) {
				ch <- &PlaybackStateUpdate{TrackID: "filler"}
			}

			p.emitCommandFailure(42, 99, message, true)
			if !p.pendingResultRetry || p.pendingRetryErr == nil {
				t.Fatal("expected dropped terminal failure to arm retry with retained error")
			}

			// Drain the channel and run drop recovery.
			for len(ch) > 0 {
				<-ch
			}
			p.maybeEmitAfterDrop()

			var sawSnapshot, sawErr bool
			for len(ch) > 0 {
				u := <-ch
				if u.Error == "" && u.QueueIncluded {
					sawSnapshot = true
				}
				if u.Error == message && u.TerminalError && u.OpGen == 42 && u.ReqToken == 99 {
					sawErr = true
				}
			}
			if !sawSnapshot || !sawErr {
				t.Fatalf("expected both full snapshot (%t) and retained correlated terminal error (%t) after drain", sawSnapshot, sawErr)
			}
		})
	}
}

func TestClusterTransferAwayAndVolumePersistNeverBlockRun(t *testing.T) {
	u1 := makeTrackURI(1)
	h := newRunHarness(t, []string{u1})
	h.player.state.setActive(true)
	s1, _ := newSkipTestStream(t, u1, 60_000)
	h.player.primaryStream = s1
	h.player.installedStream = s1
	if err := h.player.player.SetPrimaryStream(s1.Source, false, false); err != nil {
		t.Fatalf("seed primary: %v", err)
	}
	h.player.activeStreamGen = h.player.player.StreamGen()

	inactiveStarted := make(chan struct{}, 1)
	inactiveRelease := make(chan struct{})
	h.player.putConnectStateFn = func(ctx context.Context, job connectPutJob) error {
		if job.inactive {
			select {
			case inactiveStarted <- struct{}{}:
			default:
			}
			select {
			case <-inactiveRelease:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	volStarted := make(chan struct{}, 1)
	volRelease := make(chan struct{})
	var volWrites atomic.Int32
	h.player.persistVolumeFn = func(uint32) error {
		if volWrites.Add(1) == 1 {
			select {
			case volStarted <- struct{}{}:
			default:
			}
			<-volRelease
		}
		return nil
	}
	h.start(t)

	// Block disk volume persistence and send several volume commands: Run must stay < 250ms.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSetVolume, Volume: 10}
	select {
	case <-volStarted:
	case <-time.After(time.Second):
		t.Fatal("expected volume persist worker to start")
	}
	start := time.Now()
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSetVolume, Volume: 20}
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSetVolume, Volume: 30}

	// Trigger cluster transfer-away while BECAME_INACTIVE PUT stalls.
	clusterPayload, _ := proto.Marshal(&connectpb.ClusterUpdate{
		Cluster: &connectpb.Cluster{
			ActiveDeviceId: "other-speaker",
			PlayerState:    &connectpb.PlayerState{Timestamp: time.Now().UnixMilli() + 1000},
		},
	})
	h.msgCh <- dealer.Message{
		Uri:     "hm://connect-state/v1/cluster",
		Payload: clusterPayload,
	}
	select {
	case <-inactiveStarted:
	case <-time.After(time.Second):
		t.Fatal("expected BECAME_INACTIVE PUT on dedicated worker")
	}
	// Run must stay responsive while both BECAME_INACTIVE and volume persist are stalled.
	waitForUpdate(t, h.updates, 250*time.Millisecond, func(u *PlaybackStateUpdate) bool {
		return !u.Playing
	})
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("Run stalled during transfer-away + volume write: %s", elapsed)
	}
	close(volRelease)
	close(inactiveRelease)
}

func TestDetachedPagingShuffleFetchesPagesOffLoop(t *testing.T) {
	u1, u2, u3 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)
	pageStarted := make(chan struct{}, 1)
	pageRelease := make(chan struct{})
	sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case pageStarted <- struct{}{}:
		default:
		}
		select {
		case <-pageRelease:
		case <-r.Context().Done():
			return
		}
		page := connectpb.ContextPage{
			PageUrl: "hm://page/1",
			Tracks:  []*connectpb.ContextTrack{{Uri: u2, Uid: "t2"}, {Uri: u3, Uid: "t3"}},
		}
		_ = json.NewEncoder(w).Encode(&page)
	})
	tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, &connectpb.Context{
		Uri: "spotify:playlist:shuffle-paged",
		Pages: []*connectpb.ContextPage{{
			PageUrl:     "hm://page/0",
			NextPageUrl: "hm://page/1",
			Tracks:      []*connectpb.ContextTrack{{Uri: u1, Uid: "t1"}},
		}},
	}, 0)
	if err != nil {
		t.Fatalf("new track list: %v", err)
	}
	tl.GoNext(context.Background())

	h := newRunHarness(t, []string{u1})
	h.player.state.tracks = tl
	h.player.syncPlayerTrackState(tl, nil)
	s1, _ := newSkipTestStream(t, u1, 60_000)
	h.player.primaryStream = s1
	h.player.installedStream = s1
	if err := h.player.player.SetPrimaryStream(s1.Source, false, false); err != nil {
		t.Fatalf("seed primary: %v", err)
	}
	h.player.activeStreamGen = h.player.player.StreamGen()
	h.player.setPlayerTransportState(true, false, false)
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)

	h.tuiCmdCh <- TUICommand{Kind: TUICommandShuffle}
	select {
	case <-pageStarted:
	case <-time.After(time.Second):
		t.Fatal("expected shuffle to trigger detached page fetch")
	}

	// Pause must remain responsive (< 250ms) while shuffle pages load.
	pStart := time.Now()
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPause}
	waitForUpdate(t, h.updates, 250*time.Millisecond, func(u *PlaybackStateUpdate) bool {
		return !u.Playing && u.Error == ""
	})
	if elapsed := time.Since(pStart); elapsed > 250*time.Millisecond {
		t.Fatalf("pause latency during shuffle paging = %s, want <= 250ms", elapsed)
	}

	close(pageRelease)
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.ShuffleState
	})
}

type controllableAudioSource struct {
	mu       sync.Mutex
	closed   bool
	allowEOF bool
}

func (f *controllableAudioSource) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *controllableAudioSource) triggerEOF() {
	f.mu.Lock()
	f.allowEOF = true
	f.mu.Unlock()
}

func (f *controllableAudioSource) SetPositionMs(int64) error { return nil }
func (f *controllableAudioSource) PositionMs() int64         { return 0 }

func (f *controllableAudioSource) Read(buf []float32) (int, error) {
	f.mu.Lock()
	done := f.closed || f.allowEOF
	f.mu.Unlock()
	if done {
		return 0, io.EOF
	}
	n := min(len(buf), 2)
	clear(buf[:n])
	time.Sleep(2 * time.Millisecond)
	return n, nil
}

func newControllableTestStream(t *testing.T, uri string, durationMs int32) (*player.Stream, *controllableAudioSource) {
	t.Helper()
	id, err := golibrespot.SpotifyIdFromUri(uri)
	if err != nil {
		t.Fatalf("parse uri %s: %v", uri, err)
	}
	name, duration := "test", durationMs
	src := &controllableAudioSource{}
	return &player.Stream{
		Media: golibrespot.NewMediaFromTrack(&metadatapb.Track{
			Gid:      id.Id(),
			Name:     &name,
			Duration: &duration,
		}),
		Source: src,
	}, src
}

func seedActiveControllablePrimary(t *testing.T, h *runHarness, tl *tracks.List, uri string, durationMs int32, posMs int64) *controllableAudioSource {
	t.Helper()
	h.player.state.tracks = tl
	h.player.syncPlayerTrackState(tl, nil)
	s, src := newControllableTestStream(t, uri, durationMs)
	h.player.primaryStream = s
	h.player.installedStream = s
	if err := h.player.player.SetPrimaryStream(s.Source, false, false); err != nil {
		t.Fatalf("seed primary stream: %v", err)
	}
	gen := h.player.player.StreamGen()
	h.player.outputOpMu.Lock()
	h.player.outputStream = s
	h.player.outputStreamGen = gen
	h.player.outputOpMu.Unlock()
	h.player.activeStreamGen = gen
	h.player.setPlayerTransportState(true, false, false)
	h.player.setPlayerPositionAtNow(posMs)
	return src
}

func TestTransferQueuedTrackAheadOfContextStart(t *testing.T) {
	u0, u1, u2 := makeTrackURI(10), makeTrackURI(11), makeTrackURI(12)
	queuedTrack := &connectpb.ContextTrack{
		Uri:      makeTrackURI(99),
		Uid:      "q0",
		Metadata: map[string]string{"is_queued": "true"},
	}

	cases := []struct {
		name         string
		currentUID   string
		aheadOfStart bool
		wantUpcoming []string
		wantResume   []string
	}{
		{
			name:         "current_uid_at_index_0",
			currentUID:   "u0",
			aheadOfStart: true,
			wantUpcoming: []string{u0, u1, u2},
			wantResume:   []string{u0, u1},
		},
		{
			name:         "unknown_current_uid",
			currentUID:   "u9",
			aheadOfStart: true,
			wantUpcoming: []string{u0, u1, u2},
			wantResume:   []string{u0, u1},
		},
		{
			name:         "mid_context_uid_preserved",
			currentUID:   "u1",
			aheadOfStart: false,
			wantUpcoming: []string{u1, u2},
			wantResume:   []string{u1, u2},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctxTracks := []*connectpb.ContextTrack{
				{Uri: u0, Uid: "u0"},
				{Uri: u1, Uid: "u1"},
				{Uri: u2, Uid: "u2"},
			}
			ts := &connectpb.TransferState{
				Options: &connectpb.ContextPlayerOptions{},
				CurrentSession: &connectpb.Session{
					CurrentUid: tc.currentUID,
					Context: &connectpb.Context{
						Uri:   "spotify:playlist:queued-start",
						Pages: []*connectpb.ContextPage{{Tracks: ctxTracks}},
					},
				},
				Playback: &connectpb.Playback{
					CurrentTrack: queuedTrack,
					Timestamp:    time.Now().UnixMilli(),
				},
				Queue: &connectpb.Queue{
					Tracks:         []*connectpb.ContextTrack{queuedTrack},
					IsPlayingQueue: true,
				},
			}

			p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
			p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				s, _ := newSkipTestStream(t, id.Uri(), 30_000)
				return s, nil
			}
			payload, err := proto.Marshal(ts)
			if err != nil {
				t.Fatalf("marshal transfer state: %v", err)
			}
			var req dealer.RequestPayload
			req.Command.Endpoint = "transfer"
			req.Command.Data = payload
			if err := p.handlePlayerCommand(context.Background(), req); err != nil {
				t.Fatalf("transfer failed: %v", err)
			}

			if cur := p.state.tracks.CurrentTrack(); cur == nil || cur.Uri != queuedTrack.Uri {
				t.Fatalf("CurrentTrack() = %+v, want %s", cur, queuedTrack.Uri)
			}
			upcoming := p.state.tracks.UpcomingTracksLoaded(10)
			if len(upcoming) != len(tc.wantUpcoming) {
				t.Fatalf("UpcomingTracksLoaded(10) len = %d, want %d (%+v)", len(upcoming), len(tc.wantUpcoming), upcoming)
			}
			for i, wantURI := range tc.wantUpcoming {
				if upcoming[i].Uri != wantURI {
					t.Fatalf("upcoming[%d] = %s, want %s", i, upcoming[i].Uri, wantURI)
				}
			}

			if tc.aheadOfStart {
				p.setPlayerPositionAtNow(500)
				if err := p.handleTUICommand(context.Background(), TUICommand{Kind: TUICommandSkipPrev}); err != nil {
					t.Fatalf("SkipPrev (< 3s) ahead of context start failed: %v", err)
				}
				if cur := p.state.tracks.CurrentTrack(); cur == nil || cur.Uri != queuedTrack.Uri {
					t.Fatalf("after SkipPrev (< 3s), CurrentTrack() = %+v, want %s", cur, queuedTrack.Uri)
				}
				if got := p.currentTrackURI(); got != queuedTrack.Uri {
					t.Fatalf("after SkipPrev (< 3s), currentTrackURI() = %q, want %s", got, queuedTrack.Uri)
				}
				afterUpcoming := p.state.tracks.UpcomingTracksLoaded(10)
				if len(afterUpcoming) != len(tc.wantUpcoming) {
					t.Fatalf("after SkipPrev (< 3s), upcoming len = %d, want %d (%+v)", len(afterUpcoming), len(tc.wantUpcoming), afterUpcoming)
				}
				for i, wantURI := range tc.wantUpcoming {
					if afterUpcoming[i].Uri != wantURI {
						t.Fatalf("after SkipPrev (< 3s), upcoming[%d] = %s, want %s", i, afterUpcoming[i].Uri, wantURI)
					}
				}
			}

			for i, wantURI := range tc.wantResume {
				if !p.state.tracks.GoNext(context.Background()) {
					t.Fatalf("GoNext step %d returned false, want %s", i, wantURI)
				}
				if got := p.state.tracks.CurrentTrack().Uri; got != wantURI {
					t.Fatalf("after GoNext step %d, CurrentTrack() = %s, want %s", i, got, wantURI)
				}
			}
		})
	}

	t.Run("live_run_skip_prev_ahead_of_index_0", func(t *testing.T) {
		ctxTracks := []*connectpb.ContextTrack{
			{Uri: u0, Uid: "u0"},
			{Uri: u1, Uid: "u1"},
			{Uri: u2, Uid: "u2"},
		}
		ts := &connectpb.TransferState{
			Options: &connectpb.ContextPlayerOptions{},
			CurrentSession: &connectpb.Session{
				CurrentUid: "u0",
				Context: &connectpb.Context{
					Uri:   "spotify:playlist:queued-start-live",
					Pages: []*connectpb.ContextPage{{Tracks: ctxTracks}},
				},
			},
			Playback: &connectpb.Playback{
				CurrentTrack:          queuedTrack,
				PositionAsOfTimestamp: 500,
				Timestamp:             time.Now().UnixMilli(),
			},
			Queue: &connectpb.Queue{
				Tracks:         []*connectpb.ContextTrack{queuedTrack},
				IsPlayingQueue: true,
			},
		}

		h := newRunHarness(t, []string{makeTrackURI(1)})
		var streamLoads atomic.Int32
		h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			streamLoads.Add(1)
			s, _ := newControllableTestStream(t, id.Uri(), 30_000)
			return s, nil
		}
		h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }

		payload, err := proto.Marshal(ts)
		if err != nil {
			t.Fatalf("marshal transfer state: %v", err)
		}
		var req dealer.RequestPayload
		req.Command.Endpoint = "transfer"
		req.Command.Data = payload
		if err := h.player.handlePlayerCommand(context.Background(), req); err != nil {
			t.Fatalf("transfer failed: %v", err)
		}
		h.player.setPlayerPositionAtNow(500)
		for len(h.updates) > 0 {
			<-h.updates
		}
		h.start(t)

		h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipPrev}

		wantID := golibrespot.NormalizeSpotifyId(queuedTrack.Uri)
		wantQueueIDs := []string{
			golibrespot.NormalizeSpotifyId(u0),
			golibrespot.NormalizeSpotifyId(u1),
			golibrespot.NormalizeSpotifyId(u2),
		}
		deadline := time.After(2 * time.Second)
		for {
			select {
			case u := <-h.updates:
				if u == nil {
					continue
				}
				if u.Error != "" {
					t.Fatalf("live SkipPrev (< 3s) ahead of index 0 emitted error %q (trackID=%q, queueLen=%d)", u.Error, u.TrackID, len(u.Queue))
				}
				if streamLoads.Load() >= 2 && u.TrackID == wantID && u.Playing && u.QueueIncluded {
					if len(u.Queue) != len(wantQueueIDs) {
						t.Fatalf("queue len after live SkipPrev = %d, want %d", len(u.Queue), len(wantQueueIDs))
					}
					for i, wantQ := range wantQueueIDs {
						if u.Queue[i].ID != wantQ {
							t.Fatalf("queue[%d].ID = %q, want %q", i, u.Queue[i].ID, wantQ)
						}
					}
					return
				}
			case <-deadline:
				t.Fatal("timed out waiting for live SkipPrev (< 3s) to restart queued track ahead of index 0")
			}
		}
	})
}

func TestRunAutoAdvanceAcrossPageBoundary(t *testing.T) {
	u1, u2, u3 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)

	for _, mode := range []string{"player_not_playing", "end_guard"} {
		t.Run(mode, func(t *testing.T) {
			var pageFetches atomic.Int32
			pageStarted := make(chan struct{}, 1)
			sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
				pageFetches.Add(1)
				select {
				case pageStarted <- struct{}{}:
				default:
				}
				_ = json.NewEncoder(w).Encode(&connectpb.ContextPage{
					PageUrl: "hm://page/1",
					Tracks:  []*connectpb.ContextTrack{{Uri: u2, Uid: "u2"}, {Uri: u3, Uid: "u3"}},
				})
			})

			tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, &connectpb.Context{
				Uri: "spotify:playlist:auto-paged",
				Pages: []*connectpb.ContextPage{{
					PageUrl:     "hm://page/0",
					NextPageUrl: "hm://page/1",
					Tracks:      []*connectpb.ContextTrack{{Uri: u1, Uid: "u1"}},
				}},
			}, 0)
			if err != nil {
				t.Fatalf("new track list: %v", err)
			}
			if !tl.GoNext(context.Background()) {
				t.Fatal("expected initial track u1")
			}

			h := newRunHarness(t, []string{u1})
			src1 := seedActiveControllablePrimary(t, h, tl, u1, 60_000, 60_000)
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				s, _ := newControllableTestStream(t, id.Uri(), 60_000)
				return s, nil
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.start(t)

			if mode == "player_not_playing" {
				src1.triggerEOF()
				select {
				case <-pageStarted:
				case <-time.After(350 * time.Millisecond):
					t.Fatal("expected player_not_playing to trigger page fetch before end_guard")
				}
			} else {
				select {
				case <-pageStarted:
				case <-time.After(2 * time.Second):
					t.Fatal("expected end_guard ticker to trigger page fetch")
				}
			}

			waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.TrackID == golibrespot.NormalizeSpotifyId(u2) && u.Playing && u.QueueIncluded && u.Error == ""
			})
			if pageFetches.Load() != 1 {
				t.Fatalf("page fetches = %d, want 1", pageFetches.Load())
			}
			if h.player.advanceInFlight.Load() {
				t.Fatal("advanceInFlight remained set after page-boundary auto-advance completed")
			}
		})
	}
}

func TestRunInterruptInFlightAdvanceResetsGuardAndAllowsSubsequentAdvance(t *testing.T) {
	u1, u2 := makeTrackURI(1), makeTrackURI(2)
	u10, u11 := makeTrackURI(10), makeTrackURI(11)

	for _, mode := range []string{"new_context_play", "stop_command"} {
		t.Run(mode, func(t *testing.T) {
			pageStarted := make(chan struct{}, 1)
			pageRelease := make(chan struct{})
			var releaseOnce sync.Once
			releasePage := func() { releaseOnce.Do(func() { close(pageRelease) }) }
			t.Cleanup(releasePage)

			sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
				select {
				case pageStarted <- struct{}{}:
				default:
				}
				select {
				case <-pageRelease:
				case <-r.Context().Done():
					return
				}
				_ = json.NewEncoder(w).Encode(&connectpb.ContextPage{
					PageUrl: "hm://page/1",
					Tracks:  []*connectpb.ContextTrack{{Uri: u2, Uid: "u2"}},
				})
			})

			tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, &connectpb.Context{
				Uri: "spotify:playlist:interrupt-paged",
				Pages: []*connectpb.ContextPage{{
					PageUrl:     "hm://page/0",
					NextPageUrl: "hm://page/1",
					Tracks:      []*connectpb.ContextTrack{{Uri: u1, Uid: "u1"}},
				}},
			}, 0)
			if err != nil {
				t.Fatalf("new track list: %v", err)
			}
			if !tl.GoNext(context.Background()) {
				t.Fatal("expected initial track u1")
			}

			h := newRunHarness(t, []string{u1})
			h.player.state.setActive(true)
			src1 := seedActiveControllablePrimary(t, h, tl, u1, 60_000, 60_000)

			var srcMu sync.Mutex
			var src10 *controllableAudioSource
			resolveStarted := make(chan struct{}, 1)
			resolveRelease := make(chan struct{})
			var resolveReleaseOnce sync.Once
			releaseResolve := func() { resolveReleaseOnce.Do(func() { close(resolveRelease) }) }
			t.Cleanup(releaseResolve)
			h.player.resolveContextFn = func(ctx context.Context, uri string) (*connectpb.Context, error) {
				if mode == "new_context_play" {
					select {
					case resolveStarted <- struct{}{}:
					default:
					}
					select {
					case <-resolveRelease:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return &connectpb.Context{
					Uri: uri,
					Pages: []*connectpb.ContextPage{{
						Tracks: []*connectpb.ContextTrack{
							{Uri: u10, Uid: "u10"},
							{Uri: u11, Uid: "u11"},
						},
					}},
				}, nil
			}
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				s, src := newControllableTestStream(t, id.Uri(), 60_000)
				if id.Uri() == u10 {
					srcMu.Lock()
					src10 = src
					srcMu.Unlock()
				}
				return s, nil
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.start(t)

			// Trigger an in-flight auto-advance across the blocked page boundary.
			src1.triggerEOF()
			select {
			case <-pageStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("expected auto-advance page fetch to start")
			}
			if !h.player.advanceInFlight.Load() {
				t.Fatal("expected advanceInFlight to be true while page-boundary advance is blocked")
			}

			if mode == "new_context_play" {
				h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContext, URI: "spotify:playlist:replacement"}
				select {
				case <-resolveStarted:
				case <-time.After(2 * time.Second):
					t.Fatal("expected superseding context resolve to start")
				}
				if h.player.advanceInFlight.Load() {
					t.Fatal("advanceInFlight remained set after superseding context play started")
				}
				releaseResolve()
				waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
					return u.TrackID == golibrespot.NormalizeSpotifyId(u10) && u.Playing && u.QueueIncluded && u.Error == ""
				})
				releasePage()
				if h.player.advanceInFlight.Load() {
					t.Fatal("advanceInFlight remained set after superseding context play committed")
				}
			} else {
				clusterPayload, err := proto.Marshal(&connectpb.ClusterUpdate{
					Cluster: &connectpb.Cluster{
						ActiveDeviceId: "other-device",
						PlayerState:    &connectpb.PlayerState{Timestamp: time.Now().UnixMilli() + 1000},
					},
				})
				if err != nil {
					t.Fatalf("marshal cluster update: %v", err)
				}
				h.msgCh <- dealer.Message{
					Uri:     "hm://connect-state/v1/cluster",
					Payload: clusterPayload,
				}
				waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
					return !u.Playing && u.TrackID == ""
				})
				releasePage()
				if h.player.advanceInFlight.Load() {
					t.Fatal("advanceInFlight remained set after stop command")
				}
				h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContext, URI: "spotify:playlist:after-stop"}
				waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
					return u.TrackID == golibrespot.NormalizeSpotifyId(u10) && u.Playing && u.QueueIncluded && u.Error == ""
				})
			}

			// Verify subsequent auto-advance from u10 to u11 still works cleanly.
			h.tuiCmdCh <- TUICommand{Kind: TUICommandSeek, Position: 59_980}
			waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.TrackID == golibrespot.NormalizeSpotifyId(u10) && u.ProgressMS >= 59_000
			})
			srcMu.Lock()
			s10 := src10
			srcMu.Unlock()
			if s10 == nil {
				t.Fatal("expected stream source for u10")
			}
			s10.triggerEOF()

			waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.TrackID == golibrespot.NormalizeSpotifyId(u11) && u.Playing && u.QueueIncluded && u.Error == ""
			})
			if h.player.advanceInFlight.Load() {
				t.Fatal("advanceInFlight remained set after subsequent auto-advance")
			}
		})
	}
}

func TestRunSkipPrevSeekDuringPendingPageAdvanceAllowsSubsequentEOFAdvance(t *testing.T) {
	u1, u2 := makeTrackURI(1), makeTrackURI(2)

	pageStarted := make(chan struct{}, 1)
	pageRelease := make(chan struct{})
	var releaseOnce sync.Once
	releasePage := func() { releaseOnce.Do(func() { close(pageRelease) }) }
	t.Cleanup(releasePage)

	sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case pageStarted <- struct{}{}:
		default:
		}
		select {
		case <-pageRelease:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(&connectpb.ContextPage{
			PageUrl: "hm://page/1",
			Tracks:  []*connectpb.ContextTrack{{Uri: u2, Uid: "u2"}},
		})
	})

	tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, &connectpb.Context{
		Uri: "spotify:playlist:rewind-pending-advance",
		Pages: []*connectpb.ContextPage{{
			PageUrl:     "hm://page/0",
			NextPageUrl: "hm://page/1",
			Tracks:      []*connectpb.ContextTrack{{Uri: u1, Uid: "u1"}},
		}},
	}, 0)
	if err != nil {
		t.Fatalf("new track list: %v", err)
	}
	if !tl.GoNext(context.Background()) {
		t.Fatal("expected initial track u1")
	}

	h := newRunHarness(t, []string{u1})
	src1 := seedActiveControllablePrimary(t, h, tl, u1, 60_000, 60_000)
	var u2Loads atomic.Int32
	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		if id.Uri() == u2 {
			u2Loads.Add(1)
		}
		s, _ := newControllableTestStream(t, id.Uri(), 60_000)
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)

	// Wait for end_guard to arm a pending pageActionAdvance across page 0 -> page 1.
	select {
	case <-pageStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected end_guard to trigger pending page advance")
	}
	if !h.player.advanceInFlight.Load() {
		t.Fatal("expected advanceInFlight to be true while pageActionAdvance is pending")
	}

	// Rewinding (> 3s) via SkipPrev supersedes the pending advance and seeks to 0ms.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipPrev}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u1) && u.ProgressMS < 3000 && u.Playing && u.Error == ""
	})
	if h.player.advanceInFlight.Load() {
		t.Fatal("advanceInFlight remained wedged true after SkipPrev rewind superseded pending page advance")
	}

	// Complete the detached page fetch, advance to track end, and trigger natural EOF on u1: it must advance to u2.
	releasePage()
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSeek, Position: 59_980}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u1) && u.ProgressMS >= 59_000 && u.Error == ""
	})
	src1.triggerEOF()

	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u2) && u.Playing && u.QueueIncluded && u.Error == ""
	})
	if u2Loads.Load() != 1 {
		t.Fatalf("u2Loads = %d, want 1", u2Loads.Load())
	}
	if h.player.advanceInFlight.Load() {
		t.Fatal("advanceInFlight remained set after subsequent natural EOF advance")
	}
}

func TestRunUnplayableLastSlotOnPage0AdvancesToPage1WithoutFalseExhaustion(t *testing.T) {
	u1, u2, u3 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)

	for _, tc := range []struct {
		name       string
		preDead    bool
		viaAutoEnd bool
	}{
		{name: "media_restricted_on_last_slot_page_0", preDead: false, viaAutoEnd: false},
		{name: "known_dead_on_last_slot_page_0", preDead: true, viaAutoEnd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pageFetches atomic.Int32
			sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
				pageFetches.Add(1)
				_ = json.NewEncoder(w).Encode(&connectpb.ContextPage{
					PageUrl: "hm://page/1",
					Tracks:  []*connectpb.ContextTrack{{Uri: u3, Uid: "u3"}},
				})
			})

			tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, &connectpb.Context{
				Uri: "spotify:playlist:dead-boundary",
				Pages: []*connectpb.ContextPage{{
					PageUrl:     "hm://page/0",
					NextPageUrl: "hm://page/1",
					Tracks: []*connectpb.ContextTrack{
						{Uri: u1, Uid: "u1"},
						{Uri: u2, Uid: "u2"},
					},
				}},
			}, 0)
			if err != nil {
				t.Fatalf("new track list: %v", err)
			}
			if !tl.GoNext(context.Background()) {
				t.Fatal("expected initial track u1")
			}

			h := newRunHarness(t, []string{u1})
			h.player.state.player.Options.RepeatingContext = true
			if tc.preDead {
				h.player.rememberDeadTrack(u2)
			}
			posMs := int64(0)
			if tc.viaAutoEnd {
				posMs = 60_000
			}
			src1 := seedActiveControllablePrimary(t, h, tl, u1, 60_000, posMs)
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				if id.Uri() == u2 {
					return nil, golibrespot.ErrMediaRestricted
				}
				s, _ := newControllableTestStream(t, id.Uri(), 60_000)
				return s, nil
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.start(t)

			if tc.viaAutoEnd {
				src1.triggerEOF()
			} else {
				h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext}
			}

			deadline := time.After(3 * time.Second)
			for {
				select {
				case u := <-h.updates:
					if u == nil {
						continue
					}
					if u.TerminalError || strings.Contains(u.Error, "no playable tracks available") || u.Error != "" {
						t.Fatalf("unexpected error while advancing across page boundary: %+v", u)
					}
					if u.TrackID == golibrespot.NormalizeSpotifyId(u3) && u.Playing && u.QueueIncluded {
						if pageFetches.Load() != 1 {
							t.Fatalf("page fetches = %d, want 1", pageFetches.Load())
						}
						if h.player.advanceInFlight.Load() {
							t.Fatal("advanceInFlight remained set after advancing to page 1")
						}
						return
					}
				case <-deadline:
					t.Fatal("timed out waiting for playback to advance across page 0 dead track to page 1")
				}
			}
		})
	}
}

func TestRunQueueAddAndClearPreservePlayingQueuedHeadAndContextOrder(t *testing.T) {
	u1, u2, u3, q1, q2 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3), makeTrackURI(91), makeTrackURI(92)
	h := newRunHarness(t, []string{u1, u2, u3})
	var connectPuts atomic.Int32
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error {
		connectPuts.Add(1)
		return nil
	}
	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		s, _ := newControllableTestStream(t, id.Uri(), 60_000)
		return s, nil
	}
	h.start(t)

	h.tuiCmdCh <- TUICommand{Kind: TUICommandShuffle}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.ShuffleState
	})

	h.tuiCmdCh <- TUICommand{
		Kind:     TUICommandQueueAdd,
		URI:      q1,
		ReqToken: 11,
		Seed:     []PlaybackStateQueueEntry{{ID: q1, Name: "Queued One", Artist: "Artist A", DurationMS: 123000}},
	}
	h.tuiCmdCh <- TUICommand{
		Kind:     TUICommandQueueAdd,
		URI:      q1,
		ReqToken: 12,
		Seed:     []PlaybackStateQueueEntry{{ID: q1, Name: "Queued One", Artist: "Artist A", DurationMS: 123000}},
	}
	h.tuiCmdCh <- TUICommand{
		Kind:     TUICommandQueueAdd,
		URI:      q2,
		ReqToken: 13,
		Seed:     []PlaybackStateQueueEntry{{ID: q2, Name: "Queued Two", Artist: "Artist B", DurationMS: 145000}},
	}

	q1ID := golibrespot.NormalizeSpotifyId(q1)
	q2ID := golibrespot.NormalizeSpotifyId(q2)
	added := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.QueueIncluded && len(u.Queue) >= 3 &&
			u.Queue[0].Queued && u.Queue[0].ID == q1ID && u.Queue[0].Name == "Queued One" &&
			u.Queue[1].Queued && u.Queue[1].ID == q1ID &&
			u.Queue[2].Queued && u.Queue[2].ID == q2ID
	})
	if added.Queue[0].UID == "" || added.Queue[1].UID == "" || added.Queue[0].UID == added.Queue[1].UID {
		t.Fatalf("duplicate queued URIs must retain distinct UIDs, got %+v", added.Queue[:2])
	}

	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueReorder, QueueIndex: 1, QueueTargetIndex: 2}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.QueueIncluded && len(u.Queue) >= 3 && u.Queue[1].ID == q2ID && u.Queue[2].ID == q1ID
	})

	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueJump, QueueIndex: 0}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == q1ID && u.QueueIncluded && len(u.Queue) >= 2 &&
			u.Queue[0].Queued && u.Queue[0].ID == q2ID &&
			u.Queue[1].Queued && u.Queue[1].ID == q1ID
	})

	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueRemove, QueueIndex: 0}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == q1ID && u.QueueIncluded && len(u.Queue) >= 2 &&
			u.Queue[0].Queued && u.Queue[0].ID == q1ID && !u.Queue[1].Queued
	})

	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueClear, ReqToken: 14}
	cleared := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		if !u.QueueIncluded || u.TrackID != q1ID || len(u.Queue) == 0 {
			return false
		}
		for _, entry := range u.Queue {
			if entry.Queued {
				return false
			}
		}
		return true
	})
	if !cleared.ShuffleState || !cleared.Playing {
		t.Fatalf("clear queue must preserve active shuffle and playing queued head, got %+v", cleared)
	}

	putsBeforeEmptyClear := connectPuts.Load()
	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueClear, ReqToken: 15}
	emptyHint := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.ReqToken == 15 && u.Error != ""
	})
	if emptyHint.Error != "no queued tracks to clear" || emptyHint.TerminalError || emptyHint.StateGen == 0 || emptyHint.OpGen == 0 {
		t.Fatalf("unexpected empty-clear update: %+v", emptyHint)
	}
	if connectPuts.Load() != putsBeforeEmptyClear {
		t.Fatalf("empty queue clear triggered connect state PUT (%d -> %d)", putsBeforeEmptyClear, connectPuts.Load())
	}

	h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext}
	nextCtx := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID != "" && u.TrackID != q1ID && u.TrackID != q2ID && u.Playing
	})
	u1ID := golibrespot.NormalizeSpotifyId(u1)
	u2ID := golibrespot.NormalizeSpotifyId(u2)
	u3ID := golibrespot.NormalizeSpotifyId(u3)
	if nextCtx.TrackID != u1ID && nextCtx.TrackID != u2ID && nextCtx.TrackID != u3ID {
		t.Fatalf("skip after clear landed on unexpected track %q", nextCtx.TrackID)
	}
}

func TestRunQueueAddWithoutActiveContextEmitsCorrelatedError(t *testing.T) {
	u1 := makeTrackURI(7)
	h := newRunHarness(t, nil)
	h.player.state.tracks = nil
	h.player.state.player.Track = nil
	h.player.state.player.ContextUri = ""
	h.start(t)

	h.tuiCmdCh <- TUICommand{
		Kind:     TUICommandQueueAdd,
		URI:      u1,
		ReqToken: 21,
		Seed:     []PlaybackStateQueueEntry{{ID: u1, Name: "Track"}},
	}
	u := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.ReqToken == 21 && u.Error != ""
	})
	if u.Error != "Start playback to queue a track" {
		t.Fatalf("error = %q, want Start playback to queue a track", u.Error)
	}
	if u.StateGen == 0 || u.OpGen == 0 || u.TerminalError {
		t.Fatalf("idle queue add error must be correlated non-terminal update, got %+v", u)
	}
	h.cancel()
	h.player.Close()
	<-h.player.runDone
	if h.player.state.tracks != nil {
		t.Fatal("idle queue add must not auto-start or populate a context")
	}
}

func TestRunQueueEditReplacesStaleSecondaryStream(t *testing.T) {
	u1, u2, u3, q1, q2 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3), makeTrackURI(91), makeTrackURI(92)
	h := newRunHarness(t, []string{u1, u2, u3})
	seedActiveControllablePrimary(t, h, h.player.state.tracks, u1, 60_000, 0)

	var srcMu sync.Mutex
	sourcesByURI := make(map[string][]*controllableAudioSource)
	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		s, src := newControllableTestStream(t, id.Uri(), 60_000)
		srcMu.Lock()
		sourcesByURI[id.Uri()] = append(sourcesByURI[id.Uri()], src)
		srcMu.Unlock()
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)

	waitOutputSecondary := func(wantURI string) *player.Stream {
		t.Helper()
		wantID, err := golibrespot.SpotifyIdFromUri(wantURI)
		if err != nil {
			t.Fatalf("parse uri %s: %v", wantURI, err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			h.player.outputOpMu.Lock()
			sec := h.player.outputSecondary
			h.player.outputOpMu.Unlock()
			if sec != nil && sec.Is(*wantID) {
				return sec
			}
			if time.Now().After(deadline) {
				gotURI := "<nil>"
				if sec != nil {
					gotURI = sec.RequestedId.Uri()
				}
				t.Fatalf("timed out waiting for outputSecondary %s (got %s)", wantURI, gotURI)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	waitControllableClosed := func(src *controllableAudioSource) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			src.mu.Lock()
			closed := src.closed
			src.mu.Unlock()
			if closed {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for displaced secondary source to close")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u2) && u.Playing
	})
	staleU3 := waitOutputSecondary(u3)

	// Queueing q1 while u3 is staged must replace outputSecondary with q1 and close u3.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueAdd, URI: q1, ReqToken: 1}
	waitOutputSecondary(q1)
	waitControllableClosed(staleU3.Source.(*controllableAudioSource))

	// Add q2, skip to q1 so q2 stages as secondary, then clear the pending manual queue.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueAdd, URI: q2, ReqToken: 2}
	q1ID := golibrespot.NormalizeSpotifyId(q1)
	q2ID := golibrespot.NormalizeSpotifyId(q2)
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.QueueIncluded && len(u.Queue) >= 2 && u.Queue[0].ID == q1ID && u.Queue[1].ID == q2ID
	})

	h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == q1ID && u.Playing
	})
	stagedQ2 := waitOutputSecondary(q2)

	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueClear, ReqToken: 3}
	waitOutputSecondary(u3)
	waitControllableClosed(stagedQ2.Source.(*controllableAudioSource))

	// Natural track end on q1 must advance onto u3 rather than cleared q2.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSeek, Position: 59_980}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == q1ID && u.ProgressMS >= 59_000 && u.Error == ""
	})
	srcMu.Lock()
	q1Sources := sourcesByURI[q1]
	var q1Src *controllableAudioSource
	if len(q1Sources) > 0 {
		q1Src = q1Sources[len(q1Sources)-1]
	}
	srcMu.Unlock()
	if q1Src == nil {
		t.Fatal("missing source for q1")
	}
	q1Src.triggerEOF()

	u3ID := golibrespot.NormalizeSpotifyId(u3)
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == u3ID && u.Playing && u.Error == ""
	})
}

func TestSecondaryStagingSkipsWhileOutputSecondaryInFlight(t *testing.T) {
	u1, u2, u3 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3)
	pl := newPipeBackedPlayer(t)
	p, _ := newSkipTestPlayer(t, pl, []string{u1, u2, u3})
	p.prefetchJobs = make(chan prefetchJob, 8)

	id2, err := golibrespot.SpotifyIdFromUri(u2)
	if err != nil {
		t.Fatalf("parse uri %s: %v", u2, err)
	}
	id3, err := golibrespot.SpotifyIdFromUri(u3)
	if err != nil {
		t.Fatalf("parse uri %s: %v", u3, err)
	}

	s1, _ := newSkipTestStream(t, u1, 60_000)
	s2, src2 := newSkipTestStream(t, u2, 60_000)
	s3Cached, src3Cached := newSkipTestStream(t, u3, 60_000)
	s3Prefetch, src3Prefetch := newSkipTestStream(t, u3, 60_000)
	s1.RequestedId = mustID(u1)
	s2.RequestedId = *id2
	s3Cached.RequestedId = *id3
	s3Prefetch.RequestedId = *id3

	p.outputOpMu.Lock()
	if err := p.player.SetPrimaryStream(s1.Source, false, true); err != nil {
		p.outputOpMu.Unlock()
		t.Fatalf("install primary s1: %v", err)
	}
	p.outputStream = s1
	p.outputOpMu.Unlock()
	p.primaryStream = s1

	if !p.stageSecondaryStream(s2) {
		t.Fatal("expected initial s2 staging to succeed")
	}

	// Simulate startTrackLoadAsync promoting s2 to loadWorker: owner clears
	// secondaryStream while outputSecondary still holds s2 until installStreamOffLoop.
	if !p.state.tracks.GoNext(context.Background()) {
		t.Fatal("expected GoNext to u2")
	}
	p.syncPlayerTrackState(p.state.tracks, nil)
	p.secondaryStream = nil
	p.secondaryStreamStagedAt = time.Time{}

	origStagedAt := time.Now().Add(-5 * time.Minute)
	if !p.putTransitionCachedStreamAt(*id3, s3Cached, origStagedAt) {
		t.Fatal("expected s3Cached to enter transitionCache")
	}

	// prefetchNext must not displace in-flight outputSecondary s2.
	p.prefetchNext(context.Background())
	if src2.isClosed() {
		t.Fatal("prefetchNext closed in-flight promoted outputSecondary stream")
	}
	if p.secondaryStream != nil || !p.hasPendingOutputSecondary() {
		t.Fatalf("expected outputSecondary to remain pending without staging s3: secondary=%v pending=%v", p.secondaryStream, p.hasPendingOutputSecondary())
	}
	if !p.hasTransitionCachedStream(*id3) || src3Cached.isClosed() {
		t.Fatal("expected s3Cached to remain open in transitionCache while outputSecondary is pending")
	}

	// Drop cached entry so handlePrefetchResult attempts direct secondary staging.
	taken := p.takeTransitionCachedStream(*id3)
	if taken != s3Cached {
		t.Fatal("expected to take s3Cached")
	}
	_ = s3Cached.Close()

	// handlePrefetchResult must also leave in-flight outputSecondary intact and cache s3Prefetch.
	p.handlePrefetchResult(prefetchResult{
		gen:     p.prefetchGen.Load(),
		nextURI: u3,
		target:  *id3,
		stream:  s3Prefetch,
	})
	if src2.isClosed() {
		t.Fatal("handlePrefetchResult closed in-flight promoted outputSecondary stream")
	}
	if p.secondaryStream != nil || !p.hasPendingOutputSecondary() {
		t.Fatalf("expected handlePrefetchResult to defer secondary staging: secondary=%v pending=%v", p.secondaryStream, p.hasPendingOutputSecondary())
	}
	if !p.hasTransitionCachedStream(*id3) || src3Prefetch.isClosed() {
		t.Fatal("expected handlePrefetchResult to cache s3Prefetch when outputSecondary is busy")
	}

	// Once loadWorker promotes s2 to primary and clears outputSecondary, prefetchNext promotes s3Prefetch.
	p.outputOpMu.Lock()
	if err := p.player.SetPrimaryStream(s2.Source, false, true); err != nil {
		p.outputOpMu.Unlock()
		t.Fatalf("promote s2 to primary: %v", err)
	}
	p.outputStream = s2
	p.outputSecondary = nil
	p.outputOpMu.Unlock()
	p.primaryStream = s2
	if src2.isClosed() {
		t.Fatal("promoted primary s2 must remain open")
	}

	p.prefetchNext(context.Background())
	if p.secondaryStream != s3Prefetch || !p.hasPendingOutputSecondary() || p.hasTransitionCachedStream(*id3) || src3Prefetch.isClosed() {
		t.Fatalf("expected s3Prefetch to promote once outputSecondary cleared: secondary=%v cached=%v closed=%v",
			p.secondaryStream, p.hasTransitionCachedStream(*id3), src3Prefetch.isClosed())
	}
}

func TestRunSkipThenQueueAddKeepsPromotedSecondaryOpen(t *testing.T) {
	u0, u1, u2, u3, q1 := makeTrackURI(10), makeTrackURI(11), makeTrackURI(12), makeTrackURI(13), makeTrackURI(95)
	h := newRunHarness(t, []string{u0, u1, u2, u3})
	seedActiveControllablePrimary(t, h, h.player.state.tracks, u0, 60_000, 0)

	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		s, _ := newControllableTestStream(t, id.Uri(), 60_000)
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)

	id2 := mustID(u2)
	id3 := mustID(u3)
	idQ1 := mustID(q1)

	// Skip onto u1 so u2 stages as outputSecondary and u3 warms in transitionCache.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u1) && u.Playing && u.Error == ""
	})

	deadline := time.Now().Add(3 * time.Second)
	var stagedU2 *player.Stream
	for {
		h.player.outputOpMu.Lock()
		sec := h.player.outputSecondary
		h.player.outputOpMu.Unlock()
		if sec != nil && sec.Is(id2) && h.player.hasTransitionCachedStream(id3) {
			stagedU2 = sec
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for u2 secondary + u3 cached (sec=%v u3Cached=%v)", sec, h.player.hasTransitionCachedStream(id3))
		}
		time.Sleep(5 * time.Millisecond)
	}
	srcU2 := stagedU2.Source.(*controllableAudioSource)

	// Back-to-back SkipNext + QueueAdd races prefetch promotion against loadWorker's
	// installation of promoted secondary stream u2.
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext}
	h.tuiCmdCh <- TUICommand{Kind: TUICommandQueueAdd, URI: q1, ReqToken: 1}

	// Wait until loadWorker finishes installing promoted u2 as active outputStream.
	deadline = time.Now().Add(3 * time.Second)
	for {
		h.player.outputOpMu.Lock()
		activeOut := h.player.outputStream
		h.player.outputOpMu.Unlock()
		if activeOut == stagedU2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for promoted u2 to become active outputStream (got %v)", activeOut)
		}
		time.Sleep(5 * time.Millisecond)
	}

	srcU2.mu.Lock()
	u2Closed := srcU2.closed
	srcU2.mu.Unlock()
	if u2Closed {
		t.Fatal("promoted primary stream u2 was closed before or during installation")
	}

	// After u2 finishes installing, queued q1 must stage cleanly as secondary without closing u2.
	deadline = time.Now().Add(3 * time.Second)
	for {
		h.player.outputOpMu.Lock()
		sec := h.player.outputSecondary
		h.player.outputOpMu.Unlock()
		if sec != nil && sec.Is(idQ1) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for q1 to stage after u2 promotion (sec=%v)", sec)
		}
		time.Sleep(5 * time.Millisecond)
	}

	srcU2.mu.Lock()
	u2Closed = srcU2.closed
	srcU2.mu.Unlock()
	if u2Closed {
		t.Fatal("promoted primary stream u2 was closed after q1 staged as secondary")
	}

	// Natural EOF on live promoted u2 must advance cleanly onto q1.
	u2ID := golibrespot.NormalizeSpotifyId(u2)
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSeek, Position: 59_980}
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == u2ID && u.ProgressMS >= 59_000 && u.Error == ""
	})
	srcU2.triggerEOF()
	waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(q1) && u.Playing && u.Error == ""
	})
}

func TestRunLikedSongsContext(t *testing.T) {
	for _, tc := range []struct{ name, username, resolved, returned string }{
		{"named", "alice", "spotify:user:alice:collection", "spotify:collection:tracks"},
		{"anonymous", "", "spotify:collection:tracks", "spotify:collection:tracks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u1, u2 := makeTrackURI(1), makeTrackURI(2)
			h := newRunHarness(t, []string{u1})
			h.player.sess = fakeSession{events: noopEventManager{}, username: tc.username}
			calls := make(chan string, 8)
			h.player.resolveContextFn = func(_ context.Context, uri string) (*connectpb.Context, error) {
				calls <- uri
				returned := tc.returned
				if strings.HasPrefix(uri, "spotify:user:other:") {
					returned = uri
				}
				return &connectpb.Context{Uri: returned, Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{
					{Uri: u1, Uid: "one", Metadata: map[string]string{"title": "One"}},
					{Uri: u2, Uid: "two", Metadata: map[string]string{"title": "Two"}},
				}}}}, nil
			}
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				s, _ := newControllableTestStream(t, id.Uri(), 60000)
				return s, nil
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.start(t)
			results := make(chan ContextTracksResult, 1)
			h.tuiCmdCh <- TUICommand{Kind: TUICommandGetContextTracks, URI: "spotify:collection", ReqToken: 41, ResultCh: results}
			select {
			case got := <-results:
				if got.ReqToken != 41 || len(got.Entries) != 2 || got.Entries[0].UID != "one" || got.Entries[1].UID != "two" {
					t.Fatalf("listing: %+v", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("listing timed out")
			}
			if got := <-calls; got != tc.resolved {
				t.Fatalf("listing URI %q", got)
			}
			h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContextFromTrack, URI: "spotify:collection", TrackID: golibrespot.NormalizeSpotifyId(u2), HasTrackOccurrence: true, TrackOccurrence: 1, TrackUID: "two", ReqToken: 42}
			waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.Playing && u.TrackID == golibrespot.NormalizeSpotifyId(u2) && u.ContextURI == tc.returned
			})
			if got := <-calls; got != tc.resolved {
				t.Fatalf("popup URI %q", got)
			}
			h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContext, URI: "spotify:collection", ReqToken: 43}
			waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.Playing && u.TrackID == golibrespot.NormalizeSpotifyId(u1) && u.ContextURI == tc.returned
			})
			if got := <-calls; got != tc.resolved {
				t.Fatalf("library URI %q", got)
			}
			h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContextFromTrack, URI: "spotify:collection", TrackID: golibrespot.NormalizeSpotifyId(u2), HasTrackOccurrence: true, TrackOccurrence: 1, TrackUID: "two", ReqToken: 44}
			waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.Playing && u.TrackID == golibrespot.NormalizeSpotifyId(u2) && u.ContextURI == tc.returned
			})
			select {
			case got := <-calls:
				t.Fatalf("unexpected active-list resolve %q", got)
			default:
			}
			h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContextFromTrack, URI: "spotify:user:other:collection", TrackID: golibrespot.NormalizeSpotifyId(u1), HasTrackOccurrence: true, TrackUID: "one", ReqToken: 45}
			waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool { return u.ContextURI == "spotify:user:other:collection" && u.Playing })
			if got := <-calls; got != "spotify:user:other:collection" {
				t.Fatalf("foreign URI %q", got)
			}
		})
	}
}

func TestLikedSongsDealerContextAliases(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	p.sess = fakeSession{events: noopEventManager{}, username: "alice"}
	p.state.player.ContextUri = "spotify:user:alice:collection"
	var req dealer.RequestPayload
	req.Command.Endpoint = "update_context"
	req.Command.Context = &connectpb.Context{Uri: "spotify:collection:tracks", Metadata: map[string]string{"alias": "accepted"}}
	if err := p.handlePlayerCommand(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if p.state.player.ContextMetadata["alias"] != "accepted" {
		t.Fatal("local alias rejected")
	}
	req.Command.Context = &connectpb.Context{Uri: "spotify:user:other:collection", Metadata: map[string]string{"foreign": "wrong"}}
	if err := p.handlePlayerCommand(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if p.state.player.ContextMetadata["foreign"] != "" {
		t.Fatal("foreign collection accepted")
	}
}

func TestRunAudioKeyRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, product, want string
		codes               []int
		wantLoads           int32
	}{
		{"one_skip", "premium", "", []int{1, 0}, 2},
		{"two_skips", "premium", "", []int{1, 1, 0}, 3},
		{"paid_three", "premium", "Possible PlayPlay (1). See orpheus.log", []int{1, 1, 1, 0}, 3},
		{"free_one", " FrEe ", "Free account: Spotify Premium required", []int{1}, 1},
		{"unknown_one", "other", "Audio key denied (1). See orpheus.log", []int{1}, 1},
		{"missing_product", "", "Audio key denied (1). See orpheus.log", []int{1}, 1},
		{"open", "open", "Free account: Spotify Premium required", []int{1}, 1},
		{"family", "family", "Possible PlayPlay (1). See orpheus.log", []int{1}, 1},
		{"duo", "duo", "Possible PlayPlay (1). See orpheus.log", []int{1}, 1},
		{"student", "student", "Possible PlayPlay (1). See orpheus.log", []int{1}, 1},
		{"repeat_cycle", "premium", "Possible PlayPlay (1). See orpheus.log", []int{1, 1}, 2},
		{"throttle", "premium", "Spotify throttled (2). Retry later", []int{2, 0}, 1},
		{"other", "premium", "Key code 42 denied. See orpheus.log", []int{42}, 1},
		{"streak_reset", "premium", "", []int{1, 1, -1, 1, 1, 0}, 6},
		{"other_cap", "premium", "Key code 42 denied. See orpheus.log", []int{42, 42, 42, 42, 42, 42, 42, 42, 42, 42, 0}, 10},
		{"ordinary_cap", "premium", "playback stopped: no playable tracks available", []int{-1, -1, -1, -1, -1, -1, -1, -1, -1, -1, 0}, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRunHarness(t, []string{makeTrackURI(99)})
			h.player.state.player.Options.RepeatingContext = tc.name == "repeat_cycle"
			var loads atomic.Int32
			ctx := &connectpb.Context{Uri: "spotify:playlist:key-test", Pages: []*connectpb.ContextPage{{}}}
			for i := range tc.codes {
				ctx.Pages[0].Tracks = append(ctx.Pages[0].Tracks, &connectpb.ContextTrack{Uri: makeTrackURI(i + 1)})
			}
			h.player.resolveContextFn = func(context.Context, string) (*connectpb.Context, error) { return ctx, nil }
			h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				index := loads.Add(1) - 1
				if int(index) >= len(tc.codes) {
					s, _ := newControllableTestStream(t, id.Uri(), 60000)
					return s, nil
				}
				switch code := tc.codes[index]; {
				case code < 0:
					return nil, golibrespot.ErrMediaRestricted
				case code > 0:
					return nil, errors.Join(golibrespot.ErrMediaRestricted, &audio.KeyProviderError{Code: uint16(code)})
				default:
					s, _ := newControllableTestStream(t, id.Uri(), 60000)
					return s, nil
				}
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.start(t)
			if tc.name != "missing_product" {
				h.apCh <- ap.Packet{Type: ap.PacketTypeProductInfo, Payload: []byte("<products><product><type>" + tc.product + "</type></product></products>")}
				deadline := time.Now().Add(2 * time.Second)
				for h.player.prodInfoSnapshot() == nil {
					if time.Now().After(deadline) {
						t.Fatal("product packet not processed")
					}
					time.Sleep(time.Millisecond)
				}
			}
			select {
			case u := <-h.updates:
				if u.Error != "" {
					t.Fatalf("product packet emitted error: %+v", u)
				}
			default:
			}
			h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContext, URI: ctx.Uri, ReqToken: 73}
			got := waitForUpdate(t, h.updates, 3*time.Second, func(u *PlaybackStateUpdate) bool {
				if tc.want != "" {
					return u.TerminalError && u.Error == tc.want
				}
				return u.Playing && u.TrackID == golibrespot.NormalizeSpotifyId(makeTrackURI(len(tc.codes))) && u.Error == ""
			})
			if tc.want != "" && (got.ReqToken != 73 || got.OpGen == 0) {
				t.Fatalf("correlation: %+v", got)
			}
			if tc.want != "" && loads.Load() != tc.wantLoads {
				t.Fatalf("loads=%d want %d", loads.Load(), tc.wantLoads)
			}
			if tc.name == "throttle" {
				h.setStreamFn(func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
					s, _ := newControllableTestStream(t, id.Uri(), 60000)
					return s, nil
				})
				h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayTrack, URI: makeTrackURI(1), ReqToken: 74}
				waitForUpdate(t, h.updates, 3*time.Second, func(u *PlaybackStateUpdate) bool {
					return u.Playing && u.TrackID == golibrespot.NormalizeSpotifyId(makeTrackURI(1)) && u.Error == ""
				})
			}
		})
	}
}

func TestRunAudioKeyRefusalsStrictOccurrenceRetainsPrimary(t *testing.T) {
	u1, u2 := makeTrackURI(1), makeTrackURI(2)
	h := newRunHarness(t, []string{u1})
	ctx := &connectpb.Context{Uri: "spotify:playlist:key-direct", Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: u1, Uid: "one"}, {Uri: u2, Uid: "two"}}}}}
	tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, nil, ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !tl.GoStart(context.Background()) {
		t.Fatal("missing first track")
	}
	h.player.state.player.ContextUri = ctx.Uri
	seedActiveControllablePrimary(t, h, tl, u1, 60000, 0)
	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		if id.Uri() == u2 {
			return nil, errors.Join(golibrespot.ErrMediaRestricted, &audio.KeyProviderError{Code: 1})
		}
		s, _ := newControllableTestStream(t, id.Uri(), 60000)
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContextFromTrack, URI: ctx.Uri, TrackID: golibrespot.NormalizeSpotifyId(u2), HasTrackOccurrence: true, TrackOccurrence: 1, TrackUID: "two", ReqToken: 82}
	u := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool { return u.Error == "Audio key denied (1). See orpheus.log" })
	if u.TerminalError || !u.Playing || u.ReqToken != 82 {
		t.Fatalf("primary not retained: %+v", u)
	}
}

func TestRunAudioKeyRefusalsAcrossDetachedPage(t *testing.T) {
	u1, u2, u3, u4 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(3), makeTrackURI(4)
	sp := newTestSpclient(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(&connectpb.ContextPage{PageUrl: "hm://page/1", Tracks: []*connectpb.ContextTrack{{Uri: u3}, {Uri: u4}}})
	})
	tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, &connectpb.Context{Uri: "spotify:playlist:paged-key", Pages: []*connectpb.ContextPage{{PageUrl: "hm://page/0", NextPageUrl: "hm://page/1", Tracks: []*connectpb.ContextTrack{{Uri: u1}, {Uri: u2}}}}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !tl.GoNext(context.Background()) {
		t.Fatal("missing first track")
	}
	h := newRunHarness(t, []string{u1})
	seedActiveControllablePrimary(t, h, tl, u1, 60000, 0)
	h.player.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		if id.Uri() == u2 || id.Uri() == u3 {
			return nil, errors.Join(golibrespot.ErrMediaRestricted, &audio.KeyProviderError{Code: 1})
		}
		s, _ := newControllableTestStream(t, id.Uri(), 60000)
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)
	h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext}
	waitForUpdate(t, h.updates, 3*time.Second, func(u *PlaybackStateUpdate) bool {
		return u.TrackID == golibrespot.NormalizeSpotifyId(u4) && u.Playing && u.Error == ""
	})
}

func TestRunAudioKeyRefusalsStrictOccurrenceWithoutPrimary(t *testing.T) {
	u1 := makeTrackURI(1)
	h := newRunHarness(t, []string{u1})
	ctx := &connectpb.Context{Uri: "spotify:playlist:direct-key", Pages: []*connectpb.ContextPage{{Tracks: []*connectpb.ContextTrack{{Uri: u1, Uid: "one"}}}}}
	h.player.resolveContextFn = func(context.Context, string) (*connectpb.Context, error) { return ctx, nil }
	h.player.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
		return nil, errors.Join(golibrespot.ErrMediaRestricted, &audio.KeyProviderError{Code: 2})
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayContextFromTrack, URI: ctx.Uri, TrackID: golibrespot.NormalizeSpotifyId(u1), HasTrackOccurrence: true, TrackUID: "one", ReqToken: 85}
	u := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool { return u.Error == "Spotify throttled (2). Retry later" })
	if !u.TerminalError || u.Playing || u.ReqToken != 85 {
		t.Fatalf("direct failure: %+v", u)
	}
}

func TestRunAudioKeyRefusalsOutputRetryStops(t *testing.T) {
	u1 := makeTrackURI(1)
	h := newRunHarness(t, []string{u1})
	h.player.outputRecreateOnPlay = true
	h.player.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
		return nil, errors.Join(golibrespot.ErrMediaRestricted, &audio.KeyProviderError{Code: 2})
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)
	h.tuiCmdCh <- TUICommand{Kind: TUICommandResume, ReqToken: 86}
	u := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool { return u.Error == "Spotify throttled (2). Retry later" })
	if !u.TerminalError || u.Playing || u.ReqToken != 86 {
		t.Fatalf("output retry: %+v", u)
	}
}

func TestRunAudioKeyRefusalsSupersededLoadDoesNotStopReplacement(t *testing.T) {
	u1, u2 := makeTrackURI(1), makeTrackURI(2)
	h := newRunHarness(t, []string{u1})
	started := make(chan struct{})
	h.player.newStreamFn = func(ctx context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
		if id.Uri() == u1 {
			close(started)
			<-ctx.Done()
			return nil, errors.Join(golibrespot.ErrMediaRestricted, &audio.KeyProviderError{Code: 1})
		}
		s, _ := newControllableTestStream(t, id.Uri(), 60000)
		return s, nil
	}
	h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
	h.start(t)
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayTrack, URI: u1, ReqToken: 90}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first load did not start")
	}
	h.tuiCmdCh <- TUICommand{Kind: TUICommandPlayTrack, URI: u2, ReqToken: 91}
	waitForUpdate(t, h.updates, 3*time.Second, func(u *PlaybackStateUpdate) bool {
		if u.TerminalError {
			t.Fatalf("superseded failure stopped replacement: %+v", u)
		}
		return u.Playing && u.TrackID == golibrespot.NormalizeSpotifyId(u2) && u.Error == "" && u.QueueIncluded
	})
}
