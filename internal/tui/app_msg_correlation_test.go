package tui

import (
	"context"
	"errors"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

func TestCorrelatedFailureDeliveryAndStaleOpGenIgnored(t *testing.T) {
	ch := make(chan *librespot.PlaybackStateUpdate, 4)
	msgs := make(chan tea.Msg, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	StartPlaybackStateListener(ch, func(msg tea.Msg) { msgs <- msg }, ctx)

	now := time.Now()
	ch <- &librespot.PlaybackStateUpdate{
		StateGen:      10,
		OpGen:         5,
		ReqToken:      42,
		EmittedAt:     now,
		TrackID:       "track-a",
		Playing:       false,
		Error:         "playback stopped: no playable tracks available",
		TerminalError: true,
	}

	var got playbackStateMsg
	select {
	case msg := <-msgs:
		var ok bool
		got, ok = msg.(playbackStateMsg)
		if !ok {
			t.Fatalf("expected correlated playbackStateMsg, got %T", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for listener message")
	}

	m := NewLoaderModel()
	m.beginTransportTransition()
	m.transport.transition.startedAt = now.Add(-100 * time.Millisecond)

	next, _ := m.handlePlaybackStateMsg(got)
	m = next.(model)
	if m.transport.playbackErr == nil || m.transport.playbackErr.Error() != "playback stopped: no playable tracks available" {
		t.Fatalf("expected correlated terminal error, got %v", m.transport.playbackErr)
	}
	if m.transport.transition.Pending() {
		t.Fatal("correlated failure for active transition should clear awaiting state")
	}

	// Older OpGen result arriving later (even with higher seq) must be ignored.
	next, _ = m.handlePlaybackStateMsg(playbackStateMsg{
		seq:    11,
		opGen:  4,
		status: &spotify.PlaybackStatus{TrackID: "stale-track", Playing: true, OpGen: 4},
	})
	m = next.(model)
	if m.transport.status.TrackID != "track-a" {
		t.Fatalf("stale opGen overwrote track to %q", m.transport.status.TrackID)
	}
	if m.transport.playbackErr == nil {
		t.Fatal("stale opGen cleared active terminal error")
	}

	// Same-opGen non-recovery push must not wipe terminal error.
	next, _ = m.handlePlaybackStateMsg(playbackStateMsg{
		seq:    12,
		opGen:  5,
		status: &spotify.PlaybackStatus{TrackID: "track-a", Playing: false, ProgressMS: 5000, OpGen: 5},
	})
	m = next.(model)
	if m.transport.playbackErr == nil {
		t.Fatal("terminal error must persist until genuine recovery or newer intent")
	}

	// Newer successful OpGen clears the terminal error.
	next, _ = m.handlePlaybackStateMsg(playbackStateMsg{
		seq:    13,
		opGen:  6,
		status: &spotify.PlaybackStatus{TrackID: "track-b", Playing: true, ProgressMS: 100, OpGen: 6},
	})
	m = next.(model)
	if m.transport.playbackErr != nil || m.transport.playbackErrTerminal || m.transport.status.TerminalError {
		t.Fatalf("expected genuine recovery (newer OpGen) to clear error and terminal flags, got err=%v terminal=%t statusTerminal=%t",
			m.transport.playbackErr, m.transport.playbackErrTerminal, m.transport.status.TerminalError)
	}
}

func TestTerminalErrorEscDismissalSurvivesHeartbeatAndRecovery(t *testing.T) {
	m := NewLoaderModel()
	m.ui.activeTab = tabPlayer
	m.ui.width = 80
	m.ui.height = 24

	// 1. Terminal playback error arrives and syncs both terminal flags.
	next, _ := m.handlePlaybackStateMsg(playbackStateMsg{
		seq:         1,
		opGen:       5,
		err:         errors.New("playback stopped: no playable tracks available"),
		terminalErr: true,
		status:      &spotify.PlaybackStatus{TrackID: "track-a", Playing: false, ProgressMS: 1000, OpGen: 5, TerminalError: true},
	})
	m = next.(model)
	if m.transport.playbackErr == nil || !m.transport.playbackErrTerminal || !m.transport.status.TerminalError {
		t.Fatalf("terminal error flags out of sync: err=%v playbackErrTerminal=%t statusTerminal=%t",
			m.transport.playbackErr, m.transport.playbackErrTerminal, m.transport.status.TerminalError)
	}

	// A transient error cannot replace the active terminal error.
	next, _ = m.handlePlaybackStateMsg(playbackStateMsg{
		seq:    2,
		opGen:  5,
		err:    errors.New("temporary hiccup"),
		status: &spotify.PlaybackStatus{TrackID: "track-a", Playing: false, ProgressMS: 1000, OpGen: 5},
	})
	m = next.(model)
	if m.transport.playbackErr == nil || m.transport.playbackErr.Error() != "playback stopped: no playable tracks available" || !m.transport.playbackErrTerminal || !m.transport.status.TerminalError {
		t.Fatalf("transient error replaced terminal error: err=%v playbackErrTerminal=%t statusTerminal=%t",
			m.transport.playbackErr, m.transport.playbackErrTerminal, m.transport.status.TerminalError)
	}

	// 2. Pressing Esc dismisses the terminal error via dismissActiveError().
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	m = next.(model)
	if m.transport.playbackErr != nil || m.transport.playbackErrTerminal || m.hasActiveErrorStrip() {
		t.Fatalf("Esc did not dismiss terminal error: err=%v terminal=%t strip=%t",
			m.transport.playbackErr, m.transport.playbackErrTerminal, m.hasActiveErrorStrip())
	}

	// 3. Subsequent error-free heartbeats (including frozen same-opGen ones) must not resurrect it.
	for _, msg := range []playbackStateMsg{
		{seq: 3, opGen: 5, status: &spotify.PlaybackStatus{TrackID: "track-a", Playing: false, ProgressMS: 1000, OpGen: 5}},
		{seq: 4, opGen: 5, status: &spotify.PlaybackStatus{TrackID: "track-a", Playing: false, ProgressMS: 1000, OpGen: 5, TerminalError: true}},
	} {
		next, _ = m.handlePlaybackStateMsg(msg)
		m = next.(model)
		if m.transport.playbackErr != nil || m.transport.playbackErrTerminal || m.transport.status.TerminalError || m.hasActiveErrorStrip() {
			t.Fatalf("heartbeat seq=%d resurrected dismissed terminal error: err=%v playbackErrTerminal=%t statusTerminal=%t",
				msg.seq, m.transport.playbackErr, m.transport.playbackErrTerminal, m.transport.status.TerminalError)
		}
	}

	// 4. Genuine recovery (newer OpGen playing) stays clean and allows normal subsequent errors.
	next, _ = m.handlePlaybackStateMsg(playbackStateMsg{
		seq:    5,
		opGen:  6,
		status: &spotify.PlaybackStatus{TrackID: "track-b", Playing: true, ProgressMS: 200, OpGen: 6},
	})
	m = next.(model)
	if m.transport.playbackErr != nil || m.transport.playbackErrTerminal || m.transport.status.TerminalError || !m.transport.status.Playing {
		t.Fatalf("genuine recovery state mismatch: err=%v playbackErrTerminal=%t statusTerminal=%t playing=%t",
			m.transport.playbackErr, m.transport.playbackErrTerminal, m.transport.status.TerminalError, m.transport.status.Playing)
	}
}

func TestLatePreTransitionSnapshotCannotClearNewerTransition(t *testing.T) {
	m := NewLoaderModel()
	m.transport.status = &spotify.PlaybackStatus{TrackID: "track-1", Playing: true, ProgressMS: 10_000}
	m.beginTransportTransition()
	transitionStart := m.transport.transition.StartedAt()

	// A snapshot emitted BEFORE the transition started (even carrying a different track)
	// must NOT clear the newer pending transition.
	next, _ := m.handlePlaybackStateMsg(playbackStateMsg{
		seq:       1,
		emittedAt: transitionStart.Add(-200 * time.Millisecond),
		status:    &spotify.PlaybackStatus{TrackID: "track-old", Playing: true, ProgressMS: 500},
	})
	m = next.(model)
	if !m.transport.transition.Pending() {
		t.Fatal("late pre-transition snapshot cleared a newer transition")
	}

	// A late error emitted BEFORE the transition started must NOT clear the newer transition either.
	next, _ = m.handlePlaybackStateMsg(playbackStateMsg{
		seq:       2,
		emittedAt: transitionStart.Add(-50 * time.Millisecond),
		err:       errors.New("late failure"),
		status:    &spotify.PlaybackStatus{TrackID: "track-1", Playing: true},
	})
	m = next.(model)
	if !m.transport.transition.Pending() {
		t.Fatal("late pre-transition error cleared a newer transition")
	}

	// A fresh snapshot emitted AFTER the transition started resolves it normally.
	next, _ = m.handlePlaybackStateMsg(playbackStateMsg{
		seq:       3,
		emittedAt: transitionStart.Add(50 * time.Millisecond),
		status:    &spotify.PlaybackStatus{TrackID: "track-2", Playing: true, ProgressMS: 0},
	})
	m = next.(model)
	if m.transport.transition.Pending() {
		t.Fatal("fresh post-transition track change should clear pending transition")
	}
}

func TestQueueEditErrorListenerAndTUIUpdateNonTerminal(t *testing.T) {
	ch := make(chan *librespot.PlaybackStateUpdate, 8)
	msgs := make(chan tea.Msg, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	StartPlaybackStateListener(ch, func(msg tea.Msg) { msgs <- msg }, ctx)

	recvMsg := func() tea.Msg {
		t.Helper()
		select {
		case msg := <-msgs:
			return msg
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for listener message")
			return nil
		}
	}

	m := NewLoaderModel()
	m.ui.activeTab = tabPlayer
	m.ui.width = 80
	m.ui.height = 24
	m.transport.status = &spotify.PlaybackStatus{
		TrackID:    "track-1",
		TrackName:  "Current Song",
		ArtistName: "Artist",
		Playing:    true,
		ProgressMS: 4000,
		DurationMS: 200000,
		Volume:     75,
		OpGen:      5,
	}
	m.beginTransportTransition()
	now := time.Now()
	m.transport.transition.startedAt = now.Add(-50 * time.Millisecond)

	// Correlated non-terminal queue-edit failure (as emitted by emitQueueEditError / queueJumpAsync).
	ch <- &librespot.PlaybackStateUpdate{
		StateGen:   10,
		OpGen:      6,
		ReqToken:   42,
		EmittedAt:  now,
		DeviceID:   "dev-1",
		TrackID:    "track-1",
		Playing:    true,
		ProgressMS: 4000,
		DurationMS: 200000,
		Volume:     75,
		Error:      "queue changed — retry the edit",
	}

	msg := recvMsg()
	if _, isConnLost := msg.(connectionLostMsg); isConnLost {
		t.Fatalf("stale queue-edit error must not be classified as connectionLostMsg: %+v", msg)
	}
	if _, ok := msg.(playbackStateMsg); !ok {
		t.Fatalf("expected playbackStateMsg, got %T", msg)
	}

	next, _ := m.Update(msg)
	m = next.(model)
	if m.transport.playbackErr == nil || m.transport.playbackErr.Error() != "queue changed — retry the edit" {
		t.Fatalf("expected queue-edit error on strip, got %v", m.transport.playbackErr)
	}
	if m.transport.playbackErrTerminal || (m.transport.status != nil && m.transport.status.TerminalError) {
		t.Fatalf("stale queue-edit error must remain non-terminal: playbackErrTerminal=%t status=%+v",
			m.transport.playbackErrTerminal, m.transport.status)
	}
	if m.transport.transition.Pending() {
		t.Fatal("stale QueueJump error must clear pending transport transition")
	}
	if m.transport.status == nil || m.transport.status.TrackID != "track-1" || m.transport.status.TrackName != "Current Song" || !m.transport.status.Playing || m.transport.status.Volume != 75 {
		t.Fatalf("stale queue-edit error must preserve live status, got %+v", m.transport.status)
	}

	// Next valid advancing same-track update clears the non-terminal queue-edit error cleanly.
	ch <- &librespot.PlaybackStateUpdate{
		StateGen:   11,
		OpGen:      6,
		EmittedAt:  now.Add(2 * time.Second),
		DeviceID:   "dev-1",
		TrackID:    "track-1",
		Playing:    true,
		ProgressMS: 6000,
		DurationMS: 200000,
		Volume:     75,
	}
	next, _ = m.Update(recvMsg())
	m = next.(model)
	if m.transport.playbackErr != nil || m.transport.playbackErrTerminal || m.hasActiveErrorStrip() {
		t.Fatalf("next valid update must clear non-terminal queue-edit error: err=%v terminal=%t",
			m.transport.playbackErr, m.transport.playbackErrTerminal)
	}

	// Bare zero-field connection-loss updates still classify as terminal connectionLostMsg.
	ch <- &librespot.PlaybackStateUpdate{Error: "connection lost: eof"}
	connMsg := recvMsg()
	if _, ok := connMsg.(connectionLostMsg); !ok {
		t.Fatalf("expected bare connection-loss update to emit connectionLostMsg, got %T", connMsg)
	}
	next, _ = m.Update(connMsg)
	m = next.(model)
	if !m.transport.playbackErrTerminal || m.transport.playbackErr == nil {
		t.Fatalf("connectionLostMsg must set terminal error, got err=%v terminal=%t",
			m.transport.playbackErr, m.transport.playbackErrTerminal)
	}
}

func TestOutputRecoveryAndAdvanceNextListenerPreservesStatus(t *testing.T) {
	ch := make(chan *librespot.PlaybackStateUpdate, 8)
	msgs := make(chan tea.Msg, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	StartPlaybackStateListener(ch, func(msg tea.Msg) { msgs <- msg }, ctx)

	recvMsg := func() tea.Msg {
		t.Helper()
		select {
		case msg := <-msgs:
			return msg
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for listener message")
			return nil
		}
	}

	m := NewLoaderModel()
	m.ui.activeTab = tabPlayer
	m.ui.width = 80
	m.ui.height = 24
	m.transport.status = &spotify.PlaybackStatus{
		TrackID:    "track-1",
		TrackName:  "Recovered Song",
		ArtistName: "Artist",
		Playing:    true,
		ProgressMS: 12000,
		DurationMS: 200000,
		Volume:     80,
		OpGen:      5,
	}

	now := time.Now()
	// Authoritative output-recovery warning preserves live TrackID/Playing/Volume instead of blanking Now Playing.
	ch <- &librespot.PlaybackStateUpdate{
		StateGen:   10,
		OpGen:      5,
		EmittedAt:  now,
		DeviceID:   "dev-1",
		TrackID:    "track-1",
		Playing:    true,
		ProgressMS: 12000,
		DurationMS: 200000,
		Volume:     80,
		Error:      "output error — playback recovered",
	}
	msg := recvMsg()
	if _, ok := msg.(playbackStateMsg); !ok {
		t.Fatalf("expected playbackStateMsg for output recovery warning, got %T", msg)
	}
	next, _ := m.Update(msg)
	m = next.(model)
	if m.transport.playbackErr == nil || m.transport.playbackErr.Error() != "output error — playback recovered" || m.transport.playbackErrTerminal {
		t.Fatalf("expected non-terminal output-recovery warning, got err=%v terminal=%t",
			m.transport.playbackErr, m.transport.playbackErrTerminal)
	}
	if m.transport.status == nil || m.transport.status.TrackID != "track-1" || m.transport.status.TrackName != "Recovered Song" ||
		!m.transport.status.Playing || m.transport.status.Volume != 80 || m.transport.status.DurationMS != 200000 {
		t.Fatalf("output-recovery warning wiped live Now Playing status: %+v", m.transport.status)
	}

	// Authoritative end-guard terminal error preserves TrackID/metadata/Volume while marking TerminalError.
	ch <- &librespot.PlaybackStateUpdate{
		StateGen:      11,
		OpGen:         5,
		EmittedAt:     now.Add(100 * time.Millisecond),
		DeviceID:      "dev-1",
		TrackID:       "track-1",
		Playing:       false,
		ProgressMS:    199000,
		DurationMS:    200000,
		Volume:        80,
		Error:         "playback stuck: failed to advance to the next track",
		TerminalError: true,
	}
	msg = recvMsg()
	if _, ok := msg.(playbackStateMsg); !ok {
		t.Fatalf("expected playbackStateMsg for end-guard terminal error, got %T", msg)
	}
	next, _ = m.Update(msg)
	m = next.(model)
	if m.transport.playbackErr == nil || m.transport.playbackErr.Error() != "playback stuck: failed to advance to the next track" ||
		!m.transport.playbackErrTerminal || m.transport.status == nil || !m.transport.status.TerminalError {
		t.Fatalf("expected terminal end-guard error, got err=%v terminal=%t status=%+v",
			m.transport.playbackErr, m.transport.playbackErrTerminal, m.transport.status)
	}
	if m.transport.status.TrackID != "track-1" || m.transport.status.TrackName != "Recovered Song" || m.transport.status.Volume != 80 {
		t.Fatalf("end-guard terminal error wiped Now Playing snapshot fields: %+v", m.transport.status)
	}
}
