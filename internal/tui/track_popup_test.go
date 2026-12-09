package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"

	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

func popupItems(n int) []list.Item {
	items := make([]list.Item, 0, n)
	for i := range n {
		items = append(items, trackItem{item: spotify.QueueItem{
			ID: fmt.Sprintf("spotify:track:%011d", i), Name: fmt.Sprintf("Track %d", i), Artist: "Artist", DurationMS: 200000,
		}})
	}
	return items
}

func TestTrackPopupFooterVisible(t *testing.T) {
	st := buildThemeStyles(themePresetState("default"))
	popup := newTrackPopupList(st, 100, 40)
	popup.SetItems(popupItems(5))
	if view := popup.View(); !strings.Contains(view, "5 tracks") {
		t.Fatalf("single-page popup should show the item count, got %q", lastLine(view))
	}

	paged := newTrackPopupList(st, 100, 40)
	paged.SetItems(popupItems(80))
	view := paged.View()
	if !strings.Contains(view, "80 tracks") {
		t.Fatal("paged popup should show the item count")
	}
	if !strings.Contains(view, "•") {
		t.Fatal("paged popup should show pagination dots")
	}
}

func TestTrackPopupDotsOnFirstOpen(t *testing.T) {
	// First SetItems derived PerPage while TotalPages was still 0, overflowing
	// the modal budget by the pagination row — dots only appeared after resize.
	m := guardModel(t, frameVariant{name: "popup", width: 100, height: 40, tab: tabPlaylists})
	m.ui.trackPopupOpen = true
	m.ui.trackPopupList = newTrackPopupList(m.styles, m.ui.width, m.ui.height)
	m.ui.trackPopupWidth = m.ui.trackPopupList.Width() - 4
	qi := make([]spotify.QueueItem, 0, 80)
	for i := range 80 {
		qi = append(qi, spotify.QueueItem{ID: fmt.Sprintf("spotify:track:%011d", i), Name: fmt.Sprintf("Track %d", i), Artist: "Artist", DurationMS: 200000})
	}
	m.ui.trackPopupItems = qi
	m.retruncateTrackPopupTitles()

	view := m.trackPopupView()
	if !strings.Contains(view, "•") {
		t.Fatal("first-open popup view should show pagination dots")
	}
	if !strings.Contains(view, "80 tracks") {
		t.Fatal("first-open popup view should show the item count")
	}
}

func lastLine(s string) string {
	s = strings.TrimRight(s, "\n")
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func TestPlayFromTrackSeedsPopupMetadata(t *testing.T) {
	m := NewLoaderModel()
	m.tuiCmdCh = make(chan librespot.TUICommand, 2)
	m.ui.trackPopupURI = "spotify:playlist:pl"
	m.ui.trackPopupItems = []spotify.QueueItem{
		{ID: "t1", Name: "Song One", Artist: "Artist", DurationMS: 200000, ImageURL: "cover-1"},
		{ID: "t2", Name: "", Artist: "Artist", DurationMS: 200000},
	}
	next, _ := m.playFromTrack(trackPopupSelection{index: 0, id: "t1"})
	cmd := <-next.(model).tuiCmdCh
	if cmd.Kind != librespot.TUICommandPlayContextFromTrack || cmd.TrackID != "t1" {
		t.Fatalf("wrong play-from-track command: %#v", cmd)
	}
	if len(cmd.Seed) != 1 || cmd.Seed[0].ID != "t1" || cmd.Seed[0].Name != "Song One" || cmd.Seed[0].ImageURL != "cover-1" {
		t.Fatalf("popup play must seed named rows only: %#v", cmd.Seed)
	}
}

func TestTrackPopupSelectionPreservesDuplicateOccurrence(t *testing.T) {
	m := NewLoaderModel()
	m.ui.width, m.ui.height = 100, 40
	m.ui.trackPopupItems = []spotify.QueueItem{
		{ID: "same-track", Name: "First occurrence"},
		{ID: "same-track", Name: "Second occurrence"},
	}
	m.ui.trackPopupList = newTrackPopupList(m.styles, m.ui.width, m.ui.height)
	m.ui.trackPopupWidth = m.ui.trackPopupList.Width() - 4
	m.retruncateTrackPopupTitles()
	m.ui.trackPopupList.Select(1)

	selection, selected, err := m.selectedTrackPopupOccurrence()
	if err != nil || !selected || selection.index != 1 || selection.id != "same-track" {
		t.Fatalf("second duplicate selection = %+v, selected=%v, err=%v", selection, selected, err)
	}

	m.ui.trackPopupList.SetItems([]list.Item{trackItem{item: spotify.QueueItem{ID: "same-track"}}})
	m.ui.trackPopupList.Select(0)
	selection, selected, err = m.selectedTrackPopupOccurrence()
	if err != nil || !selected || selection.index != 0 {
		t.Fatalf("legacy selection should retain first-match behavior: %+v, selected=%v, err=%v", selection, selected, err)
	}

	m.ui.trackPopupList.SetItems([]list.Item{
		trackItem{item: spotify.QueueItem{ID: "same-track"}, occurrence: 2, hasOccurrence: true},
	})
	m.ui.trackPopupList.Select(0)
	selection, selected, err = m.selectedTrackPopupOccurrence()
	var occurrenceErr trackPopupOccurrenceError
	if !selected || !errors.As(err, &occurrenceErr) {
		t.Fatalf("stale selected occurrence must return its typed error: %+v, selected=%v, err=%v", selection, selected, err)
	}
	m.ui.trackPopupOpen = true
	next, _ := m.handleTrackPopupKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	got := next.(model)
	if got.ui.trackPopupOpen || !errors.As(got.transport.playbackErr, &occurrenceErr) {
		t.Fatalf("stale occurrence error was not surfaced after closing popup: open=%v error=%v",
			got.ui.trackPopupOpen, got.transport.playbackErr)
	}
}

func TestPlayFromTrackPopulatesOccurrenceFieldsAndSurfacesBackendError(t *testing.T) {
	m := NewLoaderModel()
	m.ui.width, m.ui.height = 100, 40
	m.tuiCmdCh = make(chan librespot.TUICommand, 2)
	m.ui.trackPopupOpen = true
	m.ui.trackPopupURI = "spotify:playlist:dup-pl"
	m.ui.trackPopupReqToken = 17
	m.ui.trackPopupList = newTrackPopupList(m.styles, m.ui.width, m.ui.height)
	m.ui.trackPopupWidth = m.ui.trackPopupList.Width() - 4

	// Feed popup items through StartContextTracksListener to confirm UID survives the bridge.
	resCh := make(chan librespot.ContextTracksResult, 1)
	msgs := make(chan tea.Msg, 1)
	ctx := t.Context()
	StartContextTracksListener(resCh, func(msg tea.Msg) { msgs <- msg }, ctx)
	resCh <- librespot.ContextTracksResult{
		ReqToken: 17,
		Entries: []librespot.PlaybackStateQueueEntry{
			{ID: "same-track", UID: "u0", Name: "Song", Artist: "Artist", DurationMS: 200000},
			{ID: "same-track", UID: "u1", Name: "Song", Artist: "Artist", DurationMS: 200000},
		},
	}
	var itemsMsg trackPopupItemsMsg
	select {
	case raw := <-msgs:
		var ok bool
		itemsMsg, ok = raw.(trackPopupItemsMsg)
		if !ok {
			t.Fatalf("expected trackPopupItemsMsg, got %T", raw)
		}
	case <-ctx.Done():
		t.Fatal("context canceled waiting for popup items")
	}
	next, _ := m.handleTrackPopupItemsMsg(itemsMsg)
	m = next.(model)
	m.ui.trackPopupList.Select(1)

	next, _ = m.handleTrackPopupKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(model)

	var cmd librespot.TUICommand
	select {
	case cmd = <-m.tuiCmdCh:
	default:
		t.Fatal("expected TUICommandPlayContextFromTrack on tuiCmdCh")
	}
	if cmd.Kind != librespot.TUICommandPlayContextFromTrack ||
		cmd.URI != "spotify:playlist:dup-pl" ||
		cmd.TrackID != "same-track" ||
		!cmd.HasTrackOccurrence ||
		cmd.TrackOccurrence != 1 ||
		cmd.TrackUID != "u1" ||
		cmd.ReqToken != 17 {
		t.Fatalf("unexpected play-from-track occurrence command: %#v", cmd)
	}

	// Backend reporting ErrTrackOccurrenceUnavailable must clear the pending transition
	// and surface cleanly in the shared error strip.
	stateCh := make(chan *librespot.PlaybackStateUpdate, 1)
	stateMsgs := make(chan tea.Msg, 1)
	StartPlaybackStateListener(stateCh, func(msg tea.Msg) { stateMsgs <- msg }, ctx)
	stateCh <- &librespot.PlaybackStateUpdate{
		StateGen: 1,
		OpGen:    2,
		ReqToken: cmd.ReqToken,
		Error:    librespot.ErrTrackOccurrenceUnavailable.Error(),
	}
	var stateMsg playbackStateMsg
	select {
	case raw := <-stateMsgs:
		var ok bool
		stateMsg, ok = raw.(playbackStateMsg)
		if !ok {
			t.Fatalf("expected playbackStateMsg, got %T", raw)
		}
	case <-ctx.Done():
		t.Fatal("context canceled waiting for playback error")
	}
	next, _ = m.handlePlaybackStateMsg(stateMsg)
	m = next.(model)
	if m.transport.transition.Pending() {
		t.Fatal("backend occurrence failure did not clear pending transition")
	}
	banner := m.activeErrorBanner()
	if banner.err == nil || banner.err.Error() != librespot.ErrTrackOccurrenceUnavailable.Error() {
		t.Fatalf("active error banner = %+v, want %q", banner, librespot.ErrTrackOccurrenceUnavailable.Error())
	}
	if strip := m.errorStripView(); !strings.Contains(strip, librespot.ErrTrackOccurrenceUnavailable.Error()) {
		t.Fatalf("error strip missing occurrence error: %q", strip)
	}
}
