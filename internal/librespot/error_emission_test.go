package librespot

import (
	"context"
	"errors"
	"testing"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
)

func assertNotBareConnectionLostShape(t *testing.T, u *PlaybackStateUpdate) {
	t.Helper()
	if u.StateGen == 0 && u.OpGen == 0 && u.DeviceID == "" && u.TrackID == "" && !u.QueueIncluded {
		t.Fatalf("error update matches bare connectionLostMsg predicate: %+v", u)
	}
	if u.StateGen == 0 {
		t.Fatalf("expected StateGen > 0 on authoritative error update, got %+v", u)
	}
	if u.EmittedAt.IsZero() {
		t.Fatalf("expected non-zero EmittedAt on authoritative error update, got %+v", u)
	}
}

func TestQueueEditErrorsEmitAuthoritativeNonTerminalUpdate(t *testing.T) {
	const trackURI = "spotify:track:1111111111111111111111"
	const trackID = "1111111111111111111111"

	p := newQueueEditTestPlayer(t, []string{"spotify:track:2222222222222222222222"})
	p.runtime.DeviceId = "dev-queue"
	p.state.device.Volume = player.MaxStateVolume / 2
	p.state.player.Track = &connectpb.ProvidedTrack{Uri: trackURI}
	p.state.player.IsPlaying = true
	p.state.player.IsPaused = false
	p.opGen = 4
	ch := make(chan *PlaybackStateUpdate, 8)
	p.runtime.PlaybackStateCh = ch

	for _, tc := range []struct {
		name         string
		trigger      func() error
		wantOpGen    uint64
		wantReqToken int
	}{
		{
			name:         "queueRemove",
			trigger:      func() error { return p.queueRemove(99) },
			wantOpGen:    4,
			wantReqToken: 0,
		},
		{
			name:         "queueReorder",
			trigger:      func() error { return p.queueReorder(99, 0) },
			wantOpGen:    4,
			wantReqToken: 0,
		},
		{
			name:         "queueJump",
			trigger:      func() error { return p.queueJump(context.Background(), 99) },
			wantOpGen:    4,
			wantReqToken: 0,
		},
		{
			name:         "queueJumpAsync",
			trigger:      func() error { return p.queueJumpAsync(99, 7, 42) },
			wantOpGen:    7,
			wantReqToken: 42,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.trigger(); err == nil {
				t.Fatalf("%s: expected out-of-range error", tc.name)
			}
			u := drainPlaybackUpdate(t, ch)
			assertNotBareConnectionLostShape(t, u)
			if u.Error != "queue changed — retry the edit" {
				t.Fatalf("Error = %q, want %q", u.Error, "queue changed — retry the edit")
			}
			if u.TerminalError {
				t.Fatalf("stale queue edit must be non-terminal, got %+v", u)
			}
			if u.OpGen != tc.wantOpGen || u.ReqToken != tc.wantReqToken {
				t.Fatalf("correlation = (opGen=%d, reqToken=%d), want (%d, %d)", u.OpGen, u.ReqToken, tc.wantOpGen, tc.wantReqToken)
			}
			if u.TrackID != trackID || !u.Playing || u.Volume == 0 || u.DeviceID != "dev-queue" {
				t.Fatalf("snapshot fields lost on queue-edit error: %+v", u)
			}
			assertNoPlaybackUpdate(t, ch)
		})
	}

	t.Run("minimal_and_nil_state", func(t *testing.T) {
		minimalCh := make(chan *PlaybackStateUpdate, 4)
		minimal := &AppPlayer{
			runtime: &Runtime{
				Log:             noopLogger{},
				Cfg:             DefaultConfig(),
				DeviceId:        "dev-minimal",
				PlaybackStateCh: minimalCh,
			},
		}
		minimal.emitCommandFailure(3, 11, "nil state failure", false)
		u := drainPlaybackUpdate(t, minimalCh)
		assertNotBareConnectionLostShape(t, u)
		if u.DeviceID != "dev-minimal" || u.OpGen != 3 || u.ReqToken != 11 || u.TerminalError {
			t.Fatalf("unexpected nil-state failure update: %+v", u)
		}

		minimal.state = &State{player: golibrespot.NewPlayerState()}
		minimal.state.player.Track = &connectpb.ProvidedTrack{Uri: trackURI}
		minimal.emitCommandFailure(4, 12, "nil device failure", false)
		u = drainPlaybackUpdate(t, minimalCh)
		assertNotBareConnectionLostShape(t, u)
		if u.TrackID != trackID || u.Volume != 0 || u.OpGen != 4 || u.ReqToken != 12 {
			t.Fatalf("unexpected minimal-state failure update: %+v", u)
		}
	})
}

func TestOutputRecoveryAndAdvanceNextEmitAuthoritativeSnapshots(t *testing.T) {
	const uri1 = "spotify:track:1111111111111111111111"
	const uri2 = "spotify:track:2222222222222222222222"
	const id1 = "1111111111111111111111"

	t.Run("commitTrackLoadOnOwner_output_error_reload", func(t *testing.T) {
		p, ch := newStopRecoveryTestPlayer(t)
		p.runtime.DeviceId = "dev-rec"
		p.state.device.Volume = player.MaxStateVolume / 2
		p.state.player.Track = &connectpb.ProvidedTrack{Uri: uri1}
		stream, _ := newSkipTestStream(t, uri1, 240000)
		spotID, err := golibrespot.SpotifyIdFromUri(uri1)
		if err != nil {
			t.Fatalf("parse uri: %v", err)
		}

		p.commitTrackLoadOnOwner(stream, *spotID, 12000, false, false, "output_error_reload", 5, nil, nil)

		statePush := drainPlaybackUpdate(t, ch)
		if statePush.Error != "" || statePush.TrackID != id1 || !statePush.Playing {
			t.Fatalf("unexpected initial state push: %+v", statePush)
		}
		warnPush := drainPlaybackUpdate(t, ch)
		assertNotBareConnectionLostShape(t, warnPush)
		if warnPush.Error != "output error — playback recovered" || warnPush.TerminalError {
			t.Fatalf("unexpected reload warning push: %+v", warnPush)
		}
		if warnPush.OpGen != 5 || warnPush.TrackID != id1 || !warnPush.Playing || warnPush.Volume == 0 || warnPush.DurationMS != 240000 {
			t.Fatalf("reload warning lost live snapshot fields: %+v", warnPush)
		}
		assertNoPlaybackUpdate(t, ch)
	})

	t.Run("commitTrackLoadOnOwner_output_error_recovery", func(t *testing.T) {
		p, ch := newStopRecoveryTestPlayer(t)
		p.runtime.DeviceId = "dev-rec"
		p.state.device.Volume = player.MaxStateVolume / 2
		p.state.player.Track = &connectpb.ProvidedTrack{Uri: uri2}
		stream, _ := newSkipTestStream(t, uri2, 180000)
		spotID, err := golibrespot.SpotifyIdFromUri(uri2)
		if err != nil {
			t.Fatalf("parse uri: %v", err)
		}

		p.commitTrackLoadOnOwner(stream, *spotID, 0, false, false, "advance", 6, nil, &advanceLoopState{source: "output_error_recovery"})

		_ = drainPlaybackUpdate(t, ch)
		warnPush := drainPlaybackUpdate(t, ch)
		assertNotBareConnectionLostShape(t, warnPush)
		if warnPush.Error != "output error — skipped to next track" || warnPush.TerminalError {
			t.Fatalf("unexpected recovery skip warning push: %+v", warnPush)
		}
		if warnPush.OpGen != 6 || warnPush.TrackID != "2222222222222222222222" || !warnPush.Playing || warnPush.Volume == 0 || warnPush.DurationMS != 180000 {
			t.Fatalf("recovery skip warning lost live snapshot fields: %+v", warnPush)
		}
		assertNoPlaybackUpdate(t, ch)
	})

	t.Run("reloadAfterOutputFailure_sync", func(t *testing.T) {
		pl := newPipeBackedPlayer(t)
		p, updates := newSkipTestPlayer(t, pl, []string{uri1, uri2})
		p.runtime.DeviceId = "dev-sync"
		p.state.device.Volume = player.MaxStateVolume / 2
		p.state.player.Track = &connectpb.ProvidedTrack{Uri: uri1}
		p.state.player.IsPlaying = true
		p.opGen = 9
		p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			s, _ := newSkipTestStream(t, id.Uri(), 210000)
			return s, nil
		}

		p.reloadAfterOutputFailure(uri1)

		var last *PlaybackStateUpdate
		for len(updates) > 0 {
			last = <-updates
		}
		if last == nil {
			t.Fatal("expected playback updates from reloadAfterOutputFailure")
		}
		assertNotBareConnectionLostShape(t, last)
		if last.Error != "output error — playback recovered" || last.TerminalError {
			t.Fatalf("unexpected sync reload warning: %+v", last)
		}
		if last.OpGen != 9 || last.TrackID != id1 || !last.Playing || last.Volume == 0 {
			t.Fatalf("sync reload warning lost snapshot fields: %+v", last)
		}
	})

	t.Run("retryPlaybackAfterOutputFailure_sync", func(t *testing.T) {
		pl := newPipeBackedPlayer(t)
		p, updates := newSkipTestPlayer(t, pl, []string{uri1})
		p.runtime.DeviceId = "dev-retry"
		p.state.device.Volume = player.MaxStateVolume / 2
		p.state.player.Track = &connectpb.ProvidedTrack{Uri: uri1}
		p.state.player.IsPlaying = false
		p.opGen = 10
		p.newStreamFn = func(_ context.Context, _ golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			return nil, errors.New("audio device unavailable")
		}

		if err := p.retryPlaybackAfterOutputFailure(); err == nil {
			t.Fatal("expected manual play retry error")
		}
		if len(updates) != 1 {
			t.Fatalf("expected exactly 1 correlated terminal update (no redundant light push), got %d", len(updates))
		}
		u := <-updates
		assertNotBareConnectionLostShape(t, u)
		if u.Error != "could not restart playback — press next to continue" || !u.TerminalError || !p.terminalErrActive {
			t.Fatalf("expected terminal retry failure, got update=%+v active=%t", u, p.terminalErrActive)
		}
		if u.OpGen != 10 || u.TrackID != id1 || u.Volume == 0 {
			t.Fatalf("retry failure lost snapshot fields: %+v", u)
		}
	})

	t.Run("runAdvanceNextTransition_end_guard_exhaustion", func(t *testing.T) {
		pl := newPipeBackedPlayer(t)
		p, updates := newSkipTestPlayer(t, pl, []string{uri1, uri2})
		p.runtime.DeviceId = "dev-adv"
		p.state.device.Volume = player.MaxStateVolume / 2
		p.state.player.Track = &connectpb.ProvidedTrack{Uri: uri1}
		p.state.player.IsPlaying = true
		p.opGen = 12
		p.endGuardFailures = endGuardMaxFailures - 1
		p.newStreamFn = func(_ context.Context, _ golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
			return nil, errors.New("transient load failure")
		}

		if hasNext, err := p.runAdvanceNextTransition("end_guard", false, true); hasNext || err != nil {
			t.Fatalf("expected exhausted end_guard to stop cleanly, got hasNext=%t err=%v", hasNext, err)
		}
		var errPush *PlaybackStateUpdate
		for len(updates) > 0 {
			u := <-updates
			if u.Error != "" {
				errPush = u
			}
		}
		if errPush == nil {
			t.Fatal("expected terminal error update from exhausted end_guard")
		}
		assertNotBareConnectionLostShape(t, errPush)
		if errPush.Error != "playback stuck: failed to advance to the next track" || !errPush.TerminalError || !p.terminalErrActive {
			t.Fatalf("unexpected end_guard terminal update: %+v active=%t", errPush, p.terminalErrActive)
		}
		if errPush.OpGen != 12 || errPush.TrackID == "" || errPush.Volume == 0 || errPush.DeviceID != "dev-adv" {
			t.Fatalf("end_guard terminal update lost snapshot fields: %+v", errPush)
		}
	})
}
