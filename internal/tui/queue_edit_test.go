package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"

	"orpheus/internal/config"
	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

func newQueueKeyTestModel() model {
	m := newModel(context.Background(), nil, config.Config{DeviceName: "orpheus"}, nil, nil, nil)
	m.transport.status = &spotify.PlaybackStatus{TrackID: "spotify:track:playing", ContextURI: "spotify:playlist:testctx"}
	m.transport.queue = []spotify.QueueItem{
		{ID: "spotify:track:a", Name: "A", Queued: true},
		{ID: "spotify:track:b", Name: "B", Queued: true},
		{ID: "spotify:track:c", Name: "C", Queued: true},
	}
	m.transport.stableQueueLen = len(m.transport.queue)
	return m
}

func TestQueueCursorMoves(t *testing.T) {
	m := newQueueKeyTestModel()
	// The pushed queue is already the visible view.
	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: tea.KeyDown})
	m = next.(model)
	if m.transport.queueCursor != 1 {
		t.Fatalf("cursor = %d, want 1", m.transport.queueCursor)
	}
	next, _ = m.handlePlaybackKey(tea.KeyPressMsg{Code: tea.KeyUp})
	m = next.(model)
	if m.transport.queueCursor != 0 {
		t.Fatalf("cursor = %d, want 0", m.transport.queueCursor)
	}
	next, _ = m.handlePlaybackKey(tea.KeyPressMsg{Code: tea.KeyUp})
	m = next.(model)
	if m.transport.queueCursor != 0 {
		t.Fatalf("cursor = %d, want 0 (clamped)", m.transport.queueCursor)
	}
}

func TestQueueRemoveSendsCommand(t *testing.T) {
	m := newQueueKeyTestModel()
	cmdCh := make(chan librespot.TUICommand, 1)
	m.tuiCmdCh = cmdCh
	defer close(cmdCh)

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = next.(model)

	select {
	case cmd := <-cmdCh:
		if cmd.Kind != librespot.TUICommandQueueRemove || cmd.QueueIndex != 0 {
			t.Fatalf("unexpected command %+v", cmd)
		}
	default:
		t.Fatal("expected a remove command on the channel")
	}
}

func TestQueueJumpBlockedDuringTransition(t *testing.T) {
	m := newQueueKeyTestModel()
	cmdCh := make(chan librespot.TUICommand, 1)
	defer close(cmdCh)
	m.tuiCmdCh = cmdCh
	m.transport.transition.Begin(time.Now(), "spotify:track:a")

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(model)

	select {
	case cmd := <-cmdCh:
		t.Fatalf("jump must be blocked during transition, got %+v", cmd)
	default:
	}
}

func TestQueueCursorClampedOnQueueChange(t *testing.T) {
	m := newQueueKeyTestModel()
	m.transport.queueCursor = 2

	m.applyMergedQueue(m.transport.queue[:1], false, false, false)
	if m.transport.queueCursor != 0 {
		t.Fatalf("cursor = %d, want 0 after queue shrink", m.transport.queueCursor)
	}
}

func TestQueueRemoveFollowsReboundKey(t *testing.T) {
	m := newQueueKeyTestModel()
	m.ui.keys.QueueRemove = key.NewBinding(key.WithKeys("z"), key.WithHelp("z", "remove from queue"))
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: 'z', Text: "z"})
	m = next.(model)
	select {
	case cmd := <-cmdCh:
		if cmd.Kind != librespot.TUICommandQueueRemove || cmd.QueueIndex != 0 {
			t.Fatalf("unexpected command %+v", cmd)
		}
	default:
		t.Fatal("expected a remove command on the rebound key")
	}

	// The old literal no longer removes: dispatch follows the binding.
	next, _ = m.handlePlaybackKey(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = next.(model)
	select {
	case cmd := <-cmdCh:
		t.Fatalf("rebound remove must not fire on the old literal, got %+v", cmd)
	default:
	}
}

func TestFilterFollowsReboundKey(t *testing.T) {
	m := newQueueKeyTestModel()
	m.ui.activeTab = tabPlaylists
	m.browse.playlistList.SetItems([]list.Item{
		playlistItem{summary: spotify.PlaylistSummary{ID: "pl1", URI: "spotify:playlist:pl1", Name: "One"}},
	})
	m.ui.keys.Filter = key.NewBinding(key.WithKeys("f"), key.WithHelp("f", "search"))

	next, _ := m.handleKey(tea.KeyPressMsg{Code: 'f', Text: "f"})
	m = next.(model)
	if m.browse.playlistList.FilterState() != list.Filtering {
		t.Fatal("expected the rebound filter key to start filtering")
	}

	m2 := newQueueKeyTestModel()
	m2.ui.activeTab = tabPlaylists
	m2.browse.playlistList.SetItems([]list.Item{
		playlistItem{summary: spotify.PlaylistSummary{ID: "pl1", URI: "spotify:playlist:pl1", Name: "One"}},
	})
	next, _ = m2.handleKey(tea.KeyPressMsg{Code: 'f', Text: "f"})
	m2 = next.(model)
	if m2.browse.playlistList.FilterState() == list.Filtering {
		t.Fatal("unbound key must not start filtering with default bindings")
	}
}

func queueRegionTestModel() model {
	m := newQueueKeyTestModel()
	m.transport.queue = []spotify.QueueItem{
		{ID: "spotify:track:q1", Name: "Q1", Queued: true},
		{ID: "spotify:track:q2", Name: "Q2", Queued: true},
		{ID: "spotify:track:c1", Name: "C1"},
		{ID: "spotify:track:c2", Name: "C2"},
	}
	return m
}

func drainCmdCh(ch chan librespot.TUICommand) *librespot.TUICommand {
	select {
	case cmd := <-ch:
		return &cmd
	default:
		return nil
	}
}

func TestQueueRemoveContextRowSends(t *testing.T) {
	m := queueRegionTestModel()
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh
	m.transport.queueCursor = 2

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = next.(model)
	if m.transport.playbackErr != nil {
		t.Fatalf("context-row remove must not hint, got %v", m.transport.playbackErr)
	}
	cmd := drainCmdCh(cmdCh)
	if cmd == nil || cmd.Kind != librespot.TUICommandQueueRemove || cmd.QueueIndex != 2 {
		t.Fatalf("expected remove 2, got %+v", cmd)
	}
}

func TestQueueReorderContextRowsSend(t *testing.T) {
	m := queueRegionTestModel()
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh
	m.transport.queueCursor = 2

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: ']', Text: "]"})
	m = next.(model)
	if m.transport.playbackErr != nil {
		t.Fatalf("context reorder must not hint, got %v", m.transport.playbackErr)
	}
	cmd := drainCmdCh(cmdCh)
	if cmd == nil || cmd.Kind != librespot.TUICommandQueueReorder || cmd.QueueIndex != 2 || cmd.QueueTargetIndex != 3 {
		t.Fatalf("expected reorder 2->3, got %+v", cmd)
	}
}

func TestQueueReorderIntoContextRowHints(t *testing.T) {
	m := queueRegionTestModel()
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh
	m.transport.queueCursor = 1

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: ']', Text: "]"})
	m = next.(model)
	if m.transport.playbackErr == nil {
		t.Fatal("expected a hint error moving a queued row into context rows")
	}
	if cmd := drainCmdCh(cmdCh); cmd != nil {
		t.Fatalf("cross-region reorder must not send, got %+v", cmd)
	}
}

func TestQueueReorderManualRowsStillSend(t *testing.T) {
	m := queueRegionTestModel()
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh
	m.transport.queueCursor = 0

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: ']', Text: "]"})
	m = next.(model)
	if m.transport.playbackErr != nil {
		t.Fatalf("manual reorder must not hint, got %v", m.transport.playbackErr)
	}
	cmd := drainCmdCh(cmdCh)
	if cmd == nil || cmd.Kind != librespot.TUICommandQueueReorder || cmd.QueueIndex != 0 || cmd.QueueTargetIndex != 1 {
		t.Fatalf("expected reorder 0->1, got %+v", cmd)
	}
}

func TestQueueJumpContextRowPlaysFromTrack(t *testing.T) {
	m := queueRegionTestModel()
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh
	m.transport.queueCursor = 2

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(model)
	cmd := drainCmdCh(cmdCh)
	if cmd == nil || cmd.Kind != librespot.TUICommandPlayContextFromTrack {
		t.Fatalf("context-row enter must play from track, got %+v", cmd)
	}
	if cmd.URI != "spotify:playlist:testctx" || cmd.TrackID != "spotify:track:c1" {
		t.Fatalf("wrong play-from-track target: %+v", cmd)
	}
	if m.transport.pendingContextFrom != "spotify:track:playing" {
		t.Fatalf("pendingContextFrom = %q, want current track", m.transport.pendingContextFrom)
	}
}

func TestQueueJumpManualRowJumps(t *testing.T) {
	m := queueRegionTestModel()
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh
	m.transport.queueCursor = 0

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(model)
	cmd := drainCmdCh(cmdCh)
	if cmd == nil || cmd.Kind != librespot.TUICommandQueueJump || cmd.QueueIndex != 0 {
		t.Fatalf("queued-row enter must jump, got %+v", cmd)
	}
}

func TestQueueHeadMatchingCurrentStaysVisible(t *testing.T) {
	// The old ID-based head strip hid this row and shifted every command.
	m := newQueueKeyTestModel()
	m.transport.queue = []spotify.QueueItem{
		{ID: "spotify:track:playing", Name: "Same", Queued: true},
		{ID: "spotify:track:other", Name: "Other", Queued: true},
	}
	if got := len(m.visibleQueue()); got != 2 {
		t.Fatalf("visible rows = %d, want 2 (no head strip)", got)
	}
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh
	m.transport.queueCursor = 0
	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: 'x', Text: "x"})
	m = next.(model)
	cmd := drainCmdCh(cmdCh)
	if cmd == nil || cmd.Kind != librespot.TUICommandQueueRemove || cmd.QueueIndex != 0 {
		t.Fatalf("duplicate head remove must address 0, got %+v", cmd)
	}
}

func TestQueueAddFromSearchRecentsAndTrackPopup(t *testing.T) {
	t.Run("search_track_queues_without_transition_and_non_track_hints", func(t *testing.T) {
		m := newQueueKeyTestModel()
		cmdCh := make(chan librespot.TUICommand, 2)
		m.tuiCmdCh = cmdCh
		m.ui.activeTab = tabSearch
		m.browse.search.input.Blur()
		m.browse.search.list.SetItems([]list.Item{
			searchResultItem{result: spotify.SearchResultItem{
				ID: "t1", URI: "spotify:track:t1", Name: "Track One", Kind: "track", Owner: "Artist", DurationMS: 180000, ImageURL: "cover-1",
			}},
			searchResultItem{result: spotify.SearchResultItem{
				ID: "a1", URI: "spotify:album:a1", Name: "Album One", Kind: "album", Owner: "Artist",
			}},
		})
		m.browse.search.list.Select(0)

		next, _ := m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
		got := next.(model)
		if got.ui.activeTab != tabSearch || got.transport.transition.Pending() {
			t.Fatalf("queue add changed tab/transition: tab=%v pending=%t", got.ui.activeTab, got.transport.transition.Pending())
		}
		cmd := drainCmdCh(cmdCh)
		if cmd == nil || cmd.Kind != librespot.TUICommandQueueAdd || cmd.URI != "spotify:track:t1" || len(cmd.Seed) != 1 || cmd.Seed[0].Name != "Track One" {
			t.Fatalf("unexpected search queue add command: %+v", cmd)
		}

		got.browse.search.list.Select(1)
		next, _ = got.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
		got = next.(model)
		if got.transport.playbackErr == nil || !strings.Contains(got.transport.playbackErr.Error(), "only tracks can be queued") {
			t.Fatalf("expected non-track hint on album queue attempt, got %v", got.transport.playbackErr)
		}
		if cmd := drainCmdCh(cmdCh); cmd != nil {
			t.Fatalf("non-track queue attempt must not send command, got %+v", cmd)
		}
	})

	t.Run("recents_queues_without_switching_tab", func(t *testing.T) {
		m := newQueueKeyTestModel()
		cmdCh := make(chan librespot.TUICommand, 2)
		m.tuiCmdCh = cmdCh
		m.ui.activeTab = tabRecents
		m.browse.recentsList.SetItems([]list.Item{
			trackItem{item: spotify.QueueItem{ID: "recent-1", Name: "Recent Song", Artist: "Recent Artist", DurationMS: 190000, ImageURL: "cover-r"}},
		})
		m.browse.recentsList.Select(0)

		next, _ := m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
		got := next.(model)
		if got.ui.activeTab != tabRecents || got.transport.transition.Pending() {
			t.Fatalf("recents queue add changed tab/transition: tab=%v pending=%t", got.ui.activeTab, got.transport.transition.Pending())
		}
		cmd := drainCmdCh(cmdCh)
		if cmd == nil || cmd.Kind != librespot.TUICommandQueueAdd || cmd.URI != "spotify:track:recent-1" || len(cmd.Seed) != 1 || cmd.Seed[0].Name != "Recent Song" {
			t.Fatalf("unexpected recents queue add command: %+v", cmd)
		}
	})

	t.Run("track_popup_queues_same_uri_repeatedly_and_stays_open", func(t *testing.T) {
		m := newQueueKeyTestModel()
		cmdCh := make(chan librespot.TUICommand, 4)
		m.tuiCmdCh = cmdCh
		m.ui.width, m.ui.height = 100, 40
		m.ui.trackPopupOpen = true
		m.ui.trackPopupURI = "spotify:playlist:pl"
		m.ui.trackPopupList = newTrackPopupList(m.styles, m.ui.width, m.ui.height)
		m.ui.trackPopupWidth = m.ui.trackPopupList.Width() - 4
		m.ui.trackPopupItems = []spotify.QueueItem{
			{ID: "dup-1", Name: "Long Original Popup Track Name", Artist: "Artist", DurationMS: 200000, ImageURL: "cover-p"},
		}
		m.retruncateTrackPopupTitles()
		m.ui.trackPopupList.Select(0)

		next, _ := m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
		got := next.(model)
		if !got.ui.trackPopupOpen {
			t.Fatal("track popup closed on queue add")
		}
		next, _ = got.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
		got = next.(model)
		if !got.ui.trackPopupOpen {
			t.Fatal("track popup closed on duplicate queue add")
		}
		first := drainCmdCh(cmdCh)
		second := drainCmdCh(cmdCh)
		if first == nil || second == nil || first.Kind != librespot.TUICommandQueueAdd || second.Kind != librespot.TUICommandQueueAdd {
			t.Fatalf("expected two queue add commands, got %+v, %+v", first, second)
		}
		if first.URI != "spotify:track:dup-1" || len(first.Seed) != 1 || first.Seed[0].Name != "Long Original Popup Track Name" {
			t.Fatalf("unexpected popup queue add payload: %+v", first)
		}
	})
}

func TestQueueAddAndClearIgnoredWhileTypingInFiltersAndSearch(t *testing.T) {
	m := newQueueKeyTestModel()
	cmdCh := make(chan librespot.TUICommand, 4)
	m.tuiCmdCh = cmdCh
	m.ui.width, m.ui.height = 100, 40

	m.ui.activeTab = tabSearch
	m.browse.search.input.Focus()
	next, _ := m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	next, _ = next.(model).Update(tea.KeyPressMsg{Code: 'X', Mod: tea.ModShift, Text: "X"})
	got := next.(model)
	if got.browse.search.input.Value() != "aX" {
		t.Fatalf("search input = %q, want aX", got.browse.search.input.Value())
	}

	got.ui.activeTab = tabRecents
	got.browse.search.input.Blur()
	got.browse.recentsList.SetItems([]list.Item{
		trackItem{item: spotify.QueueItem{ID: "r1", Name: "aX Track"}},
	})
	got.syncBodySizes()
	next, _ = got.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	next, _ = next.(model).Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	next, _ = next.(model).Update(tea.KeyPressMsg{Code: 'X', Mod: tea.ModShift, Text: "X"})
	got = next.(model)
	if got.browse.recentsList.FilterValue() != "aX" {
		t.Fatalf("recents filter = %q, want aX", got.browse.recentsList.FilterValue())
	}

	got.ui.trackPopupOpen = true
	got.ui.trackPopupList = newTrackPopupList(got.styles, got.ui.width, got.ui.height)
	got.ui.trackPopupWidth = got.ui.trackPopupList.Width() - 4
	got.ui.trackPopupItems = []spotify.QueueItem{{ID: "p1", Name: "Alpha"}}
	got.retruncateTrackPopupTitles()
	next, _ = got.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	next, _ = next.(model).Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	got = next.(model)
	if !got.ui.trackPopupOpen || got.ui.trackPopupList.FilterValue() != "a" {
		t.Fatalf("popup filter = (%t, %q), want (true, a)", got.ui.trackPopupOpen, got.ui.trackPopupList.FilterValue())
	}
	if cmd := drainCmdCh(cmdCh); cmd != nil {
		t.Fatalf("filter/search typing sent unexpected command: %+v", cmd)
	}
}

func TestQueueClearOnPlayerWorksFromAnyCursorAndWhenEmpty(t *testing.T) {
	m := queueRegionTestModel()
	cmdCh := make(chan librespot.TUICommand, 2)
	m.tuiCmdCh = cmdCh
	m.transport.queueCursor = 3 // context row, not manual row

	next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: 'X', Mod: tea.ModShift, Text: "X"})
	m = next.(model)
	cmd := drainCmdCh(cmdCh)
	if cmd == nil || cmd.Kind != librespot.TUICommandQueueClear {
		t.Fatalf("expected TUICommandQueueClear regardless of cursor row, got %+v", cmd)
	}
	m.applyMergedQueue(m.transport.queue[2:], false, true, false)
	if m.transport.queueCursor != 1 {
		t.Fatalf("cursor = %d, want 1 after clearing manual rows", m.transport.queueCursor)
	}

	next, _ = m.handlePlaybackKey(tea.KeyPressMsg{Code: 'X', Mod: tea.ModShift, Text: "X"})
	m = next.(model)
	if m.transport.playbackErr == nil || m.transport.playbackErr.Error() != "no queued tracks to clear" || m.transport.playbackErrTerminal {
		t.Fatalf("expected non-terminal empty-clear hint, got err=%v terminal=%t", m.transport.playbackErr, m.transport.playbackErrTerminal)
	}
	if cmd := drainCmdCh(cmdCh); cmd != nil {
		t.Fatalf("empty queue clear must not send command, got %+v", cmd)
	}
}

func TestIdleQueueAddErrorSurfacesOnErrorStripWithoutConnectionLost(t *testing.T) {
	stateCh := make(chan *librespot.PlaybackStateUpdate, 2)
	msgs := make(chan tea.Msg, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartPlaybackStateListener(stateCh, func(msg tea.Msg) { msgs <- msg }, ctx)

	stateCh <- &librespot.PlaybackStateUpdate{
		Error:    "Start playback to queue a track",
		StateGen: 1,
		OpGen:    1,
		ReqToken: 21,
	}

	var received tea.Msg
	select {
	case received = <-msgs:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for playbackStateMsg")
	}
	if _, isConnLost := received.(connectionLostMsg); isConnLost {
		t.Fatalf("correlated idle queue error was misclassified as connectionLostMsg: %+v", received)
	}

	m := guardModel(t, frameVariant{width: 80, height: 24, tab: tabSearch})
	next, _ := m.Update(received)
	got := next.(model)
	if got.transport.playbackErr == nil || got.transport.playbackErr.Error() != "Start playback to queue a track" {
		t.Fatalf("playbackErr = %v, want Start playback to queue a track", got.transport.playbackErr)
	}
	if !strings.Contains(got.errorStripView(), "Start playback to queue a track") {
		t.Fatalf("error strip missing idle queue hint: %q", got.errorStripView())
	}
}
