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
