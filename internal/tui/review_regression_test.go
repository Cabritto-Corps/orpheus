package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

func rawOutput(t *testing.T, cmd tea.Cmd) string {
	t.Helper()
	if cmd == nil {
		return ""
	}
	msg := terminalDeliveryFilter(nil, cmd())
	raw, ok := msg.(tea.RawMsg)
	if !ok {
		if msg == nil {
			return ""
		}
		t.Fatalf("command returned %T, want tea.RawMsg", msg)
	}
	return fmt.Sprint(raw.Msg)
}

func runTerminalCommand(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	return terminalDeliveryFilter(nil, cmd())
}

func kittyModelForDelivery(t *testing.T) model {
	t.Helper()
	m := guardModel(t, frameVariant{width: 120, height: 40, tab: tabPlayer, playing: true})
	m.ui.imgs.protocol = imageProtocolKitty
	m.ui.imgs.protocolExplicit = false
	m.ui.imgs.encoded["cover-a"] = "QUFB"
	m.ui.imgs.encoded["cover-b"] = "QkJC"
	m.transport.status.TrackID = "track-a"
	m.transport.status.AlbumImageURL = "cover-a"
	return m
}

func TestKittyCommandsDeliverLatestReplacementOnce(t *testing.T) {
	t.Setenv("TMUX", "")
	m := kittyModelForDelivery(t)
	older := m.kittyOverlayCmd()
	oldID := m.ui.imgs.overlay.shownID
	m.transport.status.TrackID = "track-b"
	m.transport.status.AlbumImageURL = "cover-b"
	newer := m.kittyOverlayCmd()
	newID := m.ui.imgs.overlay.shownID
	if oldID == newID {
		t.Fatal("replacement reused the pending image ID")
	}

	out := rawOutput(t, older)
	if !strings.Contains(out, "a=T") || !strings.Contains(out, fmt.Sprintf("i=%d", newID)) || strings.Contains(out, fmt.Sprintf("i=%d", oldID)) {
		t.Fatalf("older command did not deliver only the latest cover: %q", out)
	}
	if got := rawOutput(t, newer); got != "" {
		t.Fatalf("replacement command emitted twice after the older command delivered it: %q", got)
	}
}

func TestKittyCommandsDiscardStalePlacementAcrossResizeFloor(t *testing.T) {
	t.Setenv("TMUX", "")
	m := kittyModelForDelivery(t)
	older := m.kittyOverlayCmd()
	_, _ = m.Update(tea.WindowSizeMsg{Width: 30, Height: 10})
	if got := rawOutput(t, older); strings.Contains(got, "a=T") || strings.Contains(got, "a=p") {
		t.Fatalf("pre-resize Kitty placement escaped after crossing below the frame floor: %q", got)
	}
}

func TestKittyCommandsFollowModalOpenAndCloseIntent(t *testing.T) {
	t.Setenv("TMUX", "")
	m := kittyModelForDelivery(t)
	older := m.kittyOverlayCmd()
	m.ui.helpOpen = true
	m.ui.imgs.setOverlaySuppressed(true)
	openCmd := m.kittyOverlayCmd()
	if got := rawOutput(t, older); strings.Contains(got, "a=T") || strings.Contains(got, "a=p") {
		t.Fatalf("stale cover was placed under an open modal: %q", got)
	}
	_ = rawOutput(t, openCmd)

	m.ui.helpOpen = false
	m.ui.imgs.setOverlaySuppressed(false)
	closeCmd := m.kittyOverlayCmd()
	closed := rawOutput(t, closeCmd)
	if !strings.Contains(closed, "a=T") {
		t.Fatalf("closing the modal did not restore the current cover: %q", closed)
	}
}

func TestKittyProtocolSwitchPurgesOnlyRenderedImage(t *testing.T) {
	t.Setenv("TMUX", "")
	m := kittyModelForDelivery(t)
	first := m.kittyOverlayCmd()
	firstOut := rawOutput(t, first)
	shownID := transmitIDOf(t, firstOut)

	m.transport.status.TrackID = "track-b"
	m.transport.status.AlbumImageURL = "cover-b"
	stale := m.kittyOverlayCmd()
	staleID := m.ui.imgs.overlay.shownID
	m.ui.imgs.setProtocol(imageProtocolNone)
	purge := m.kittyOverlayCmd()
	got := rawOutput(t, stale)
	if !strings.Contains(got, "a=d,d=I") || !strings.Contains(got, "i="+shownID) {
		t.Fatalf("protocol switch did not purge the image actually emitted: %q", got)
	}
	if strings.Contains(got, "a=T") || strings.Contains(got, "i="+fmt.Sprint(staleID)) {
		t.Fatalf("protocol switch emitted or purged an unrendered replacement: %q", got)
	}
	if got := rawOutput(t, purge); got != "" {
		t.Fatalf("pending purge was delivered more than once: %q", got)
	}
}

func TestKittyPurgeSurvivesEmptyFramesUntilFiltered(t *testing.T) {
	t.Setenv("TMUX", "")
	m := kittyModelForDelivery(t)
	first := rawOutput(t, m.kittyOverlayCmd())
	oldID := transmitIDOf(t, first)
	m.ui.imgs.setProtocol(imageProtocolNone)
	off := m.kittyOverlayCmd()
	second := m.kittyOverlayCmd()
	third := m.kittyOverlayCmd()
	if off == nil || second == nil || third == nil {
		t.Fatal("pending rendered-image purge was not carried through empty overlay updates")
	}
	out := rawOutput(t, off)
	if strings.Count(out, "a=d,d=I,i="+oldID) != 1 {
		t.Fatalf("pending image %s purge was not emitted exactly once after empty frames: %q", oldID, out)
	}
	if got := rawOutput(t, second) + rawOutput(t, third); strings.Contains(got, "a=d,d=I,i="+oldID) {
		t.Fatalf("purge for image %s was emitted more than once: %q", oldID, got)
	}
}

func TestKittyPurgeSurvivesProtocolRoundTripBeforeFilter(t *testing.T) {
	t.Setenv("TMUX", "")
	m := kittyModelForDelivery(t)
	first := rawOutput(t, m.kittyOverlayCmd())
	oldID := transmitIDOf(t, first)
	m.ui.imgs.setProtocol(imageProtocolNone)
	stale := m.kittyOverlayCmd()
	m.ui.imgs.setProtocol(imageProtocolKitty)
	m.transport.status.TrackID = "track-b"
	m.transport.status.AlbumImageURL = "cover-b"
	m.ui.imgs.encoded["cover-b"] = "QkJC"
	replacement := m.kittyOverlayCmd()
	out := rawOutput(t, stale)
	newID := fmt.Sprint(m.ui.imgs.overlay.shownID)
	if !strings.Contains(out, "a=T") || !strings.Contains(out, "i="+newID) {
		t.Fatalf("protocol round trip did not place the current cover: %q", out)
	}
	if strings.Count(out, "a=d,d=I,i="+oldID) != 1 {
		t.Fatalf("protocol round trip did not purge rendered image %s exactly once: %q", oldID, out)
	}
	if got := rawOutput(t, replacement); got != "" {
		t.Fatalf("replacement wake repeated the emitted purge or placement: %q", got)
	}
	if pending := m.ui.imgs.pendingKittyPurge(); pending != 0 {
		t.Fatalf("protocol round trip left image %d orphaned for a later purge", pending)
	}
	if got := fmt.Sprint(m.ui.imgs.overlay.renderedID); got != newID {
		t.Fatalf("renderer tracks image %s after placement, want %s", got, newID)
	}
}

func TestTerminalDeliveryUsesLatestQueuedStateAfterWakeEvaluation(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Run("theme", func(t *testing.T) {
		withTerminalBGState(t, "rgb:0000/0000/0000", "")
		m := NewLoaderModel()
		m.styles.colorProfile = colorprofile.TrueColor
		m.styles.colorPage = lipgloss.Color("#101216")
		older := m.terminalBGSyncCmd()()
		m.styles.colorPage = lipgloss.Color("#222426")
		newer := m.terminalBGSyncCmd()
		out := rawFromWake(t, older)
		if !strings.Contains(out, "rgb:2222/2424/2626") || strings.Contains(out, "rgb:1010/1212/1616") {
			t.Fatalf("evaluated old OSC 11 wake did not settle to the latest theme: %q", out)
		}
		if got := rawOutput(t, newer); got != "" {
			t.Fatalf("newer OSC 11 wake repeated delivery: %q", got)
		}
	})
	for _, tc := range []struct {
		name  string
		apply func(*model)
	}{
		{name: "floor", apply: func(m *model) {
			m.ui.width, m.ui.height = 30, 10
			m.kittyOverlayCmd()
		}},
		{name: "modal", apply: func(m *model) {
			m.ui.helpOpen = true
			m.ui.imgs.setOverlaySuppressed(true)
			m.kittyOverlayCmd()
		}},
		{name: "protocol", apply: func(m *model) {
			m.ui.imgs.setProtocol(imageProtocolNone)
			m.kittyOverlayCmd()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := kittyModelForDelivery(t)
			olderWake := m.kittyOverlayCmd()()
			tc.apply(&m)
			out := rawFromWake(t, olderWake)
			if strings.Contains(out, "a=T") || strings.Contains(out, "a=p") {
				t.Fatalf("already-evaluated Kitty wake ignored the latest %s state: %q", tc.name, out)
			}
		})
	}
}

func rawFromWake(t *testing.T, wake tea.Msg) string {
	t.Helper()
	msg := terminalDeliveryFilter(nil, wake)
	if msg == nil {
		return ""
	}
	raw, ok := msg.(tea.RawMsg)
	if !ok {
		t.Fatalf("terminal wake settled to %T, want tea.RawMsg or nil", msg)
	}
	return fmt.Sprint(raw.Msg)
}

func TestTerminalBGCommandsDeliverLatestThemeOnce(t *testing.T) {
	withTerminalBGState(t, "rgb:0000/0000/0000", "")
	m := NewLoaderModel()
	m.ui.terminalBG = terminalBGState{}
	m.styles.colorProfile = colorprofile.TrueColor
	m.styles.colorPage = lipgloss.Color("#101216")
	older := m.terminalBGSyncCmd()
	m.styles.colorPage = lipgloss.Color("#222426")
	newer := m.terminalBGSyncCmd()

	out := rawOutput(t, older)
	if !strings.Contains(out, "rgb:2222/2424/2626") || strings.Contains(out, "rgb:1010/1212/1616") {
		t.Fatalf("older OSC 11 command emitted a superseded theme: %q", out)
	}
	if got := rawOutput(t, newer); got != "" {
		t.Fatalf("latest OSC 11 target emitted more than once: %q", got)
	}
}

func TestTerminalBGNoopDoesNotCancelPendingTheme(t *testing.T) {
	withTerminalBGState(t, "rgb:0000/0000/0000", "")
	m := NewLoaderModel()
	m.ui.terminalBG = terminalBGState{}
	m.styles.colorProfile = colorprofile.TrueColor
	m.styles.colorPage = lipgloss.Color("#101216")
	older := m.terminalBGSyncCmd()
	if duplicate := m.terminalBGSyncCmd(); duplicate != nil {
		t.Fatal("unchanged theme produced a duplicate terminal command")
	}
	if got := rawOutput(t, older); !strings.Contains(got, "rgb:1010/1212/1616") {
		t.Fatalf("unchanged theme canceled the pending target: %q", got)
	}
}

func TestQueueJumpAcceptsSameTrackAuthoritativeQueue(t *testing.T) {
	m := NewLoaderModel()
	m.transport.status = &spotify.PlaybackStatus{TrackID: "track-a", TrackName: "Track A", ArtistName: "Artist", DurationMS: 180000}
	m.transport.queue = []spotify.QueueItem{{ID: "old", Name: "Old Queue"}}
	m.beginQueueJumpTransition(false)
	if !m.transport.transition.Pending() {
		t.Fatal("positional jump did not arm the transport transition")
	}
	if m.transport.pendingContextFrom != "" {
		t.Fatalf("positional jump armed the URI-only context guard for %q", m.transport.pendingContextFrom)
	}

	updated, _ := m.Update(playbackStateMsg{
		status:        &spotify.PlaybackStatus{TrackID: "track-a", TrackName: "Track A", ArtistName: "Artist", DurationMS: 180000, ProgressMS: 0},
		queue:         []spotify.QueueItem{{ID: "new", Name: "Authoritative Queue"}},
		queueIncluded: true,
	})
	got := updated.(model)
	if len(got.transport.queue) != 1 || got.transport.queue[0].ID != "new" {
		t.Fatalf("same-track full push did not replace the queue: %+v", got.transport.queue)
	}
}

func TestFailedQueueJumpRetryClearsContextGuard(t *testing.T) {
	cmdCh := make(chan librespot.TUICommand, 1)
	cmdCh <- librespot.TUICommand{Kind: librespot.TUICommandSetVolume}
	m := NewLoaderModel()
	m.tuiCmdCh = cmdCh
	m.transport.status = &spotify.PlaybackStatus{TrackID: "track-a", ContextURI: "spotify:playlist:context"}
	m.transport.queue = []spotify.QueueItem{{ID: "context-track", Queued: false}}

	retry := m.handleQueueKey(pressKey(tea.KeyEnter, "", 0))
	if retry == nil || m.transport.pendingContextFrom != "track-a" {
		t.Fatalf("full command channel did not schedule a guarded context-jump retry: retry=%v guard=%q", retry != nil, m.transport.pendingContextFrom)
	}
	failed, _ := m.handleTUICmdRetryMsg(tuiCmdRetryMsg{cmd: librespot.TUICommand{Kind: librespot.TUICommandPlayContextFromTrack}, left: 1})
	got := failed.(model)
	if got.transport.pendingContextFrom != "" || !got.transport.pendingContextFromAt.IsZero() {
		t.Fatalf("terminal send failure left the context guard armed: %q at %s", got.transport.pendingContextFrom, got.transport.pendingContextFromAt)
	}
	if !got.shouldApplyIncomingQueue("track-a") {
		t.Fatal("healthy same-track queue push was rejected after the send failure")
	}
}

func TestRecentsFilterKeepsIdentityAcrossPlaybackPush(t *testing.T) {
	m := NewLoaderModel()
	m.ui.width, m.ui.height = 80, 24
	m.ui.activeTab = tabRecents
	m.browse.librarySettled = true
	m.browse.recentsList.SetItems([]list.Item{
		trackItem{item: spotify.QueueItem{ID: "track-a", Name: "Track A", ImageURL: "cover-a"}},
		trackItem{item: spotify.QueueItem{ID: "track-b", Name: "Track B", ImageURL: "cover-b"}},
	})
	m.browse.sessionRecentTracks = []spotify.QueueItem{
		{ID: "track-a", Name: "Track A", ImageURL: "cover-a"},
		{ID: "track-b", Name: "Track B", ImageURL: "cover-b"},
	}
	m.browse.recentsList.Select(1)
	m.ui.imgs.protocol = imageProtocolKitty
	m.ui.imgs.encoded["cover-b"] = "QkJC"
	m.transport.status = &spotify.PlaybackStatus{TrackID: "old-current", TrackName: "Old Current", ArtistName: "Artist", DurationMS: 1000}

	opened, _ := m.handleRecentsKey(pressKey('/', "/", 0))
	m = opened.(model)
	if !m.browse.filterRestorable || m.browse.filterSavedRecent.item.ID != "track-b" {
		t.Fatalf("filter did not freeze the selected Recents identity: %+v", m.browse.filterSavedRecent)
	}
	updated, _ := m.Update(playbackStateMsg{status: &spotify.PlaybackStatus{
		TrackID: "new-current", TrackName: "New Current", ArtistName: "Artist", DurationMS: 1000,
	}})
	m = updated.(model)
	preview, ok := m.stableRecentSelection()
	if !ok || preview.item.ID != "track-b" {
		t.Fatalf("playback push changed the frozen Recents preview: %+v, ok=%v", preview, ok)
	}
	_ = m.kittyCoverOverlayFrame()
	if got := m.ui.imgs.kittyDisplayedURL(); got != "cover-b" {
		t.Fatalf("Kitty cover followed the rebuilt list instead of the frozen preview: %q", got)
	}

	cancelled, _ := m.handleRecentsKey(pressKey(tea.KeyEscape, "", 0))
	m = cancelled.(model)
	selected, ok := m.browse.recentsList.SelectedItem().(trackItem)
	if !ok || selected.item.ID != "track-b" {
		t.Fatalf("Escape restored the wrong Recents track: %+v, ok=%v", selected, ok)
	}
}

func TestMultilinePlaybackErrorsKeepReservedFooter(t *testing.T) {
	err := errors.Join(errors.New("first diagnosis\nsecond\tdiagnosis"), errors.New("joined cause\nmore detail"))
	for _, size := range [][2]int{{40, 12}, {64, 17}, {80, 24}, {100, 24}} {
		m := guardModel(t, frameVariant{width: size[0], height: size[1], tab: tabPlayer, playing: true})
		m.transport.playbackErr = err
		strip := m.errorStripView()
		if strings.Contains(strip, "\n") {
			t.Fatalf("%dx%d playback error retained a line break: %q", size[0], size[1], strip)
		}
		if got := lipgloss.Width(strip); got > size[0] {
			t.Fatalf("%dx%d error strip width %d exceeds pane", size[0], size[1], got)
		}
		frame := strings.Split(m.View().Content, "\n")
		if len(frame) > size[1]-1 {
			t.Errorf("%dx%d multiline error produced %d content rows, exceeding footer budget", size[0], size[1], len(frame))
		}
		footerRows := strings.Split(ansi.Strip(m.playerBarView()), "\n")
		footer := strings.TrimSpace(footerRows[len(footerRows)-1])
		lastRow := strings.TrimSpace(ansi.Strip(frame[len(frame)-1]))
		if !strings.Contains(lastRow, footer) {
			t.Errorf("%dx%d reserved footer row %q is missing from final row %q", size[0], size[1], footer, lastRow)
		}
		line := ansi.Strip(strip)
		if !strings.Contains(line, "first diagnosis second diagnosis") {
			t.Errorf("%dx%d error normalization dropped diagnostic text: %q", size[0], size[1], line)
		}
		if size[0] >= 80 && !strings.Contains(line, "joined cause more detail") {
			t.Errorf("%dx%d error normalization dropped the joined cause: %q", size[0], size[1], line)
		}
	}
}

func TestCompactClientIDSetupKeepsControlsAndCopiesFullRedirect(t *testing.T) {
	m := guardModel(t, frameVariant{width: 40, height: 12, tab: tabPlayer})
	uri := "http://127.0.0.1:8989/callback/" + strings.Repeat("long-redirect-segment/", 5)
	m.ui.clientIDSetupOpen = true
	m.ui.clientIDNotice = "Client ID is required before sign-in can continue."
	m.ui.config.RedirectURI = uri
	view := ansi.Strip(m.clientIDSetupModalView())
	for _, text := range []string{"Personal: Premium", "Redirect URI:", "Copy URI", "Client ID:", "Save Client ID", "Client ID is required"} {
		if !strings.Contains(view, text) {
			t.Errorf("compact setup modal hid %q: %q", text, view)
		}
	}
	rowOrder := []string{"Personal: Premium", "Redirect URI:", "Copy URI", "Client ID:", "Save Client ID", "Client ID is required"}
	previous := -1
	for _, text := range rowOrder {
		current := strings.Index(view, text)
		if current <= previous {
			t.Errorf("compact setup row %q is out of order: %q", text, view)
		}
		previous = current
	}
	redirectRows := 0
	for line := range strings.SplitSeq(view, "\n") {
		if strings.Contains(line, "Redirect URI:") {
			redirectRows++
			if lipgloss.Width(line) > 40 {
				t.Errorf("compact redirect row exceeds terminal width: %q", line)
			}
		}
	}
	if redirectRows != 1 {
		t.Fatalf("compact redirect URI used %d rows, want one: %q", redirectRows, view)
	}
	if strings.Contains(view, "Owner + 5 in User Management") {
		t.Fatal("compact setup hid the higher-priority notice to show the allowlist summary")
	}
	if strings.Contains(view, uri) {
		t.Fatal("compact setup modal wrapped the entire long Redirect URI into reserved control rows")
	}
	for _, size := range [][2]int{{40, 17}, {64, 17}, {80, 17}, {80, 24}} {
		next := m
		next.ui.width, next.ui.height = size[0], size[1]
		content := ansi.Strip(next.clientIDSetupModalView())
		for _, text := range []string{"Client ID", "Save Client ID", "Client ID is required"} {
			if !strings.Contains(content, text) {
				t.Errorf("%dx%d setup modal hid %q", size[0], size[1], text)
			}
		}
	}

	copyCmd := m.clientIDRedirectCopyCmdForTest(uri)
	msg, ok := copyCmd().(clientIDRedirectCopyMsg)
	if !ok || msg.uri != uri {
		t.Fatalf("Redirect URI copy action did not preserve the configured full URI: %+v, ok=%v", msg, ok)
	}
}

func (m model) clientIDRedirectCopyCmdForTest(uri string) tea.Cmd {
	return clientIDRedirectCopyCmd(uri, func(got string) error {
		if got != uri {
			return fmt.Errorf("copied %q, want %q", got, uri)
		}
		return nil
	})
}

func TestPrintableKeyClassificationKeepsShiftedAndLockTextInFilters(t *testing.T) {
	m := NewLoaderModel()
	m.ui.activeTab = tabPlaylists
	m.ui.keys.Search = key.NewBinding(key.WithKeys("x", "X"), key.WithHelp("x/X", "open Search"))
	m.browse.playlistList.SetItems(filterTestItems())
	opened, _ := m.handleKey(pressKey('/', "/", 0))
	m = opened.(model)
	if m.browse.playlistList.FilterState() != list.Filtering {
		t.Fatal("failed to open the playlist filter")
	}

	for _, msg := range []tea.KeyPressMsg{
		pressKey('x', "x", tea.ModNumLock),
		pressKey('X', "X", tea.ModShift|tea.ModCapsLock),
	} {
		if !isPrintableKeyPress(msg) {
			t.Errorf("text event was classified as a shortcut: %q", msg.String())
		}
		updated, _ := m.handleKey(msg)
		m = updated.(model)
		if m.ui.activeTab != tabPlaylists || m.browse.playlistList.FilterState() != list.Filtering {
			t.Fatalf("shifted/lock text escaped the active filter: tab=%q state=%v", m.ui.activeTab, m.browse.playlistList.FilterState())
		}
	}
	if got := m.browse.playlistList.FilterValue(); got != "xX" {
		t.Fatalf("filter text=%q, want shifted and lock-state characters xX", got)
	}
}

func TestKeyMatchingIgnoresOnlyTerminalLockFlags(t *testing.T) {
	binding := key.NewBinding(key.WithKeys("shift+x"))
	msg := pressKey('X', "X", tea.ModShift|tea.ModNumLock|tea.ModCapsLock)
	if !keyMatches(msg, binding) {
		t.Fatal("shifted rebound action did not match with terminal lock flags")
	}
	if isPrintableKeyPress(msg) == false {
		t.Fatal("shifted text carrying lock-state flags was not classified as printable")
	}
}
