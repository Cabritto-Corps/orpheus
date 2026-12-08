package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

func TestTabBarCacheTracksCompactResize(t *testing.T) {
	m := guardModel(t, frameVariant{width: 40, height: 17, tab: tabPlayer, playing: true})
	if got := lipgloss.Height(m.tabBarView()); got != 2 {
		t.Fatalf("regular tab bar height=%d, want 2", got)
	}
	for _, height := range []int{16, 12} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: 40, Height: height})
		m = next.(model)
		if got := lipgloss.Height(m.tabBarView()); got != 1 {
			t.Errorf("40x%d tab bar height=%d, want compact single line", height, got)
		}
		lines := strings.Split(m.View().Content, "\n")
		if len(lines) != height-1 {
			t.Errorf("40x%d frame has %d rows, want %d plus reserved footer", height, len(lines), height-1)
		}
		got, want := ansi.Strip(lines[len(lines)-1]), ansi.Strip(m.playerBarView())
		if !strings.HasPrefix(got, want) || lipgloss.Width(got) != m.ui.width {
			t.Errorf("40x%d player bar is not on the final content row: got %q, want prefix %q at width %d", height, got, want, m.ui.width)
		}
	}
}

func TestStartupPanelsKeepPlayerBarAtBottom(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {40, 12}} {
		for _, activeTab := range []tab{tabPlaylists, tabAlbums, tabRecents, tabSearch, tabPlayer} {
			m := guardModel(t, frameVariant{width: size[0], height: size[1], tab: activeTab, loading: true})
			m.transport.playerConnecting = true
			frame := strings.Split(m.View().Content, "\n")
			if got, want := len(frame), size[1]-1; got != want {
				t.Errorf("%dx%d/%s startup frame rows=%d, want %d plus reserved footer", size[0], size[1], activeTab, got, want)
			}
		}
	}
}

func TestPlaybackErrorLayoutResizesListsAndKitty(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {40, 12}} {
		m := guardModel(t, frameVariant{width: size[0], height: size[1], tab: tabPlayer, playing: true})
		m.transport.status.AlbumImageURL = "cover"
		m.ui.imgs.protocol = imageProtocolKitty
		m.ui.imgs.encoded["cover"] = "QUFB"
		if size[0] >= 64 {
			if out := m.kittyOverlay(); out == "" {
				t.Fatal("expected the initial split preview placement")
			}
		}
		next, cmd := m.Update(playerBackendMsg{err: errors.New("playback failed")})
		m = next.(model)
		layout := m.bodyLayout()
		wantW, wantH, wantSearchH := m.ui.width-1, layout.bodyH-1, layout.bodyH-2
		if layout.split {
			wantW = layout.rightW - 1
		}
		if layout.compact {
			wantH, wantSearchH = layout.bodyH, layout.bodyH-1
		}
		wantW, wantH, wantSearchH = max(0, wantW), max(0, wantH), max(0, wantSearchH)
		if gotW, gotH := m.browse.playlistList.Width(), m.browse.playlistList.Height(); gotW != wantW || gotH != wantH {
			t.Errorf("%dx%d playlist list=%dx%d, want %dx%d after error layout", size[0], size[1], gotW, gotH, wantW, wantH)
		}
		if gotW, gotH := m.browse.search.list.Width(), m.browse.search.list.Height(); gotW != wantW || gotH != wantSearchH {
			t.Errorf("%dx%d search list=%dx%d, want %dx%d after error layout", size[0], size[1], gotW, gotH, wantW, wantSearchH)
		}
		if size[0] >= 64 {
			if cmd == nil {
				t.Fatal("80x24 layout change did not emit a Kitty command")
			}
			raw, ok := runTerminalCommand(cmd).(tea.RawMsg)
			if !ok || !strings.Contains(fmt.Sprint(raw.Msg), "a=T") {
				t.Errorf("80x24 layout change did not emit resized Kitty content: %T %v", raw, raw)
			}
		}
	}
}

func TestQueueGridPrioritizesTitleAtTightWidths(t *testing.T) {
	styles := buildThemeStyles(themePresetState("default"))
	for _, width := range []int{7, 8, 9, 40, 64} {
		grid := queueGridFor(width, false)
		if width >= 40 && (grid.titleW < 12 || grid.artistW > grid.titleW) {
			t.Errorf("width %d gives title=%d artist=%d; title should retain the primary width", width, grid.titleW, grid.artistW)
		}
		row := grid.row(styles, width, 1, "Track Title Has Enough Words", "Some Artist Name", 3721000, true, false)
		if got := lipgloss.Width(row); got != width {
			t.Errorf("width %d queue row occupies %d cells", width, got)
		}
		if strings.Contains(row, "\n") {
			t.Errorf("width %d queue row wrapped: %q", width, row)
		}
	}
	m := guardModel(t, frameVariant{width: 64, height: 17, tab: tabPlayer, playing: true})
	grid := queueGridFor(m.bodyLayout().rightW, false)
	if grid.titleW < 12 {
		t.Fatalf("64x17 split queue pane gives title only %d cells", grid.titleW)
	}
	row := grid.row(styles, m.bodyLayout().rightW, 1, "Track Title Has Enough Words", "Some Artist Name", 3721000, true, false)
	if got, want := lipgloss.Width(row), m.bodyLayout().rightW; got != want {
		t.Fatalf("64x17 queue row occupies %d cells in a %d-cell pane", got, want)
	}
}

func TestQueuePanelReservesOverflowRow(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {40, 12}} {
		m := guardModel(t, frameVariant{width: size[0], height: size[1], tab: tabPlayer, playing: true, hasQueue: true})
		panel := ansi.Strip(m.queuePanel(size[0], m.bodyLayout().bodyH))
		if !strings.Contains(panel, "+ ") {
			t.Errorf("%dx%d queue hides its overflow marker: %q", size[0], size[1], panel)
		}
		if !strings.Contains(panel, "Queue Track") {
			t.Errorf("%dx%d queue hides every track to make room for overflow", size[0], size[1])
		}
		if got, want := lipgloss.Height(panel), m.bodyLayout().bodyH; got != want {
			t.Errorf("%dx%d queue panel height=%d, want %d", size[0], size[1], got, want)
		}
	}
}

func TestAsciiCoverKeepsCellBudgetAndNoColorDisablesAutoKitty(t *testing.T) {
	m := testListModel()
	state := themePresetState("default")
	state.cover.Frame = "none"
	m.styles = buildThemeStyles(state)
	m.styles.colorProfile = colorprofile.Ascii
	m.ui.width, m.ui.height = 80, 24
	m.ui.imgs.setImage("cover", framedCoverTestImage(), 8, 8)
	const cols, rows = 16, 8
	assertBlockDimensions(t, m.coverOrPlaceholder("cover", cols, rows), cols, rows)

	env := map[string]string{"TERM": "xterm-kitty", "NO_COLOR": "1"}
	getenv := func(key string) string { return env[key] }
	if got := detectImageProtocol(getenv); got != imageProtocolNone {
		t.Fatalf("NO_COLOR auto-selected protocol %v, want none", got)
	}
	env["ORPHEUS_IMAGE_PROTOCOL"] = "kitty"
	if got := detectImageProtocol(getenv); got != imageProtocolKitty {
		t.Fatalf("explicit protocol override=%v, want kitty", got)
	}
}

func TestKeybindsTableHasAsciiCursorMarker(t *testing.T) {
	m := guardModel(t, frameVariant{width: 80, height: 24, tab: tabPlaylists})
	m.styles.colorProfile = colorprofile.Ascii
	m.ui.settings.keysCursor = 0
	view := strings.Split(ansi.Strip(m.settingsKeysTable(100, 20).View()), "\n")
	selected := actionRegistry[0].label
	selectedLine := ""
	for _, line := range view {
		if strings.Contains(line, selected) {
			selectedLine = line
			break
		}
	}
	if selectedLine == "" || !strings.Contains(selectedLine, "> ") {
		t.Fatalf("selected Keybinds row has no ASCII cursor: %q", selectedLine)
	}
}

func TestTrackPopupFilteringOwnsPaste(t *testing.T) {
	m := testListModel()
	m.ui.trackPopupOpen = true
	m.ui.trackPopupList = newTrackPopupList(m.styles, 80, 20)
	m.ui.trackPopupList.SetItems(popupItems(5))
	m.ui.trackPopupList.SetFilterText("Track")
	m.ui.trackPopupList.SetFilterState(list.Filtering)
	previous := m.ui.trackPopupList.FilterValue()
	next, _ := m.update(tea.PasteMsg{Content: " 3"})
	got := next.(model)
	if got.ui.trackPopupList.FilterValue() != previous+" 3" {
		t.Fatalf("popup paste value=%q, want %q", got.ui.trackPopupList.FilterValue(), previous+" 3")
	}
	if got.browse.search.input.Value() != "" {
		t.Fatalf("popup paste leaked into Search: %q", got.browse.search.input.Value())
	}
}

func TestQueueJumpArmsAndFreezesTransition(t *testing.T) {
	for _, row := range []struct {
		name   string
		cursor int
		kind   librespot.TUICommandKind
	}{{"queued", 0, librespot.TUICommandQueueJump}, {"context", 2, librespot.TUICommandPlayContextFromTrack}} {
		t.Run(row.name, func(t *testing.T) {
			m := queueRegionTestModel()
			m.transport.queueCursor = row.cursor
			m.transport.status.ProgressMS = 90000
			m.transport.status.DurationMS = 181000
			m.transport.interpolationSyncAt = time.Now()
			m.transport.interpolationProgressMS = 90000
			m.tuiCmdCh = make(chan librespot.TUICommand, 2)
			next, _ := m.handlePlaybackKey(tea.KeyPressMsg{Code: tea.KeyEnter})
			got := next.(model)
			if len(got.browse.sessionRecentTracks) != 1 || got.browse.sessionRecentTracks[0].DurationMS != 181000 {
				t.Fatalf("outgoing recent was not frozen before reset: %#v", got.browse.sessionRecentTracks)
			}
			wantContextGuard := row.kind == librespot.TUICommandPlayContextFromTrack
			if !got.transport.transition.Pending() {
				t.Fatalf("queue jump transition was not armed")
			}
			if wantContextGuard && (got.transport.pendingContextFrom != "spotify:track:playing" || got.transport.pendingContextFromAt.IsZero()) {
				t.Fatalf("context change guard was not armed: from=%q at=%s", got.transport.pendingContextFrom, got.transport.pendingContextFromAt)
			}
			if !wantContextGuard && (got.transport.pendingContextFrom != "" || !got.transport.pendingContextFromAt.IsZero()) {
				t.Fatalf("positional queue jump armed a URI-only guard: from=%q at=%s", got.transport.pendingContextFrom, got.transport.pendingContextFromAt)
			}
			if got.transport.status.ProgressMS != 0 || got.transport.status.DurationMS != 0 || !got.transport.interpolationSyncAt.IsZero() || got.transport.interpolationProgressMS != 0 {
				t.Fatalf("outgoing position was not reset: %+v", got.transport)
			}
			select {
			case cmd := <-got.tuiCmdCh:
				if cmd.Kind != row.kind {
					t.Fatalf("command kind=%v, want %v", cmd.Kind, row.kind)
				}
			default:
				t.Fatal("queue jump sent no command")
			}
			_, _ = got.handlePlaybackKey(tea.KeyPressMsg{Code: tea.KeyEnter})
			if len(got.tuiCmdCh) != 0 {
				t.Fatal("repeat Enter sent a second queue jump while transition was pending")
			}
		})
	}
}

func TestClientIDFieldUsesThemeBorder(t *testing.T) {
	m := testListModel()
	m.ui.width, m.ui.height = 80, 24
	m.ui.clientIDSetupOpen = true
	m.ui.config.RedirectURI = "http://127.0.0.1:8989/callback"
	state := themePresetState("default")
	state.glyphs.Border = "ascii"
	m.styles = buildThemeStyles(state)
	view := ansi.Strip(m.clientIDSetupModalView())
	if !strings.Contains(view, "+") || strings.ContainsAny(view, "╭╮╰╯") {
		t.Fatalf("Client ID setup border does not follow ASCII theme: %q", view)
	}
}

func TestClientIDActionsAndNoticeStayVisibleWhenFullCopyDoesNotFit(t *testing.T) {
	for _, width := range []int{40, 64, 80} {
		t.Run(fmt.Sprintf("%dx17", width), func(t *testing.T) {
			m := testListModel()
			m.ui.width, m.ui.height = width, 17
			m.ui.clientIDSetupOpen = true
			m.ui.config.RedirectURI = "http://127.0.0.1:8989/callback"
			m.ui.clientIDInput = "spotify-client-id"
			m.ui.clientIDNotice = "Client ID is invalid: check app settings"

			view := ansi.Strip(m.clientIDSetupModalView())
			for _, want := range []string{"Client ID: spotify-client-id", "Save Client ID", "Client ID is invalid"} {
				if !strings.Contains(view, want) {
					t.Errorf("%dx17 Client ID modal clipped %q: %q", width, want, view)
				}
			}
		})
	}
}

func TestNarrowRecentsUsesSharedEmptyAndLoadingCopy(t *testing.T) {
	m := guardModel(t, frameVariant{width: 60, height: 20, tab: tabRecents, empty: true})
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "No recent tracks") || strings.Contains(view, "No items.") {
		t.Fatalf("narrow Recents shows the wrong empty state: %q", view)
	}
	m.browse.recentsLoading = true
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Loading recent tracks") || strings.Contains(view, "No items.") {
		t.Fatalf("narrow Recents shows the wrong loading state: %q", view)
	}
}

func TestSplitRecentsStartupRightPaneShowsOnlyConnectingState(t *testing.T) {
	m := guardModel(t, frameVariant{width: 64, height: 17, tab: tabRecents, empty: true})
	m.browse.librarySettled = false
	view := ansi.Strip(m.recentsTabView())
	if !strings.Contains(view, startupText) || strings.Contains(view, "recent tracks") {
		t.Fatalf("split Recents startup pane shows inconsistent copy: %q", view)
	}
}

func TestAlbumsEmptyHintUsesConfiguredRefreshKey(t *testing.T) {
	m := guardModel(t, frameVariant{width: 80, height: 24, tab: tabAlbums, empty: true})
	m.transport.playerConnecting = false
	m.transport.statePushSeen = true
	m.transport.queueMetaPending = false
	m.transport.revealArmed = false
	m.browse.librarySettled = true
	m.browse.playlistsLoading = false
	m.ui.keys.Refresh = key.NewBinding(key.WithKeys("z"), key.WithHelp("z", "refresh"))
	view := ansi.Strip(m.albumBrowserPanel(80, m.bodyLayout().bodyH))
	if !strings.Contains(view, "press z to refresh") || strings.Contains(view, "press r to refresh") {
		t.Fatalf("Albums empty hint ignored configured key: %q", view)
	}
}

func TestTransitionHeaderAndAuthLoginBindingCopy(t *testing.T) {
	m := testListModel()
	m.ui.width, m.ui.height = 80, 24
	m.browse.librarySettled = true
	m.transport.status = &spotify.PlaybackStatus{TrackID: "track", TrackName: strings.Repeat("A", 100), Playing: true}
	m.transport.transition.Begin(time.Now(), "track")
	if strings.Contains(ansi.Strip(m.headerView()), "……") {
		t.Fatal("transition header doubled the truncation ellipsis")
	}
	m.ui.authLoginURL = "https://example.test/login"
	m.ui.authLoginOpen = false
	m.transport.status = nil
	m.browse.librarySettled = false
	if !strings.Contains(ansi.Strip(m.headerView()), "press l to open") {
		t.Fatal("Auth Login prompt does not match the lowercase binding")
	}
	next, _ := m.handleKey(pressRune('l'))
	if !next.(model).ui.authLoginOpen {
		t.Fatal("displayed lowercase Auth Login binding did not open the modal")
	}
}

func TestCompactRetryHintUsesConfiguredRefreshKey(t *testing.T) {
	m := guardModel(t, frameVariant{width: 40, height: 12, tab: tabPlaylists, empty: true})
	m.ui.keys.Refresh = key.NewBinding(key.WithKeys("z"), key.WithHelp("z", "refresh"))
	m.browse.playlistsErr = errors.New("playlist failure")
	if out := ansi.Strip(m.playlistBrowserPanel(40, m.bodyLayout().bodyH)); !strings.Contains(strings.ToLower(out), "press z to retry") {
		t.Fatalf("compact retry hint ignored configured key: %q", out)
	}
}

func TestOnboardingModalsSizeToContent(t *testing.T) {
	boxHeight := func(frame string) int {
		lines := strings.Split(ansi.Strip(frame), "\n")
		first, last := -1, -1
		for i, line := range lines {
			if strings.Contains(line, "╭") {
				first = i
			}
			if strings.Contains(line, "╰") {
				last = i
			}
		}
		if first < 0 || last < first {
			return -1
		}
		return last - first + 1
	}
	for _, size := range [][2]int{{80, 24}, {120, 40}, {40, 12}} {
		m := guardModel(t, frameVariant{width: size[0], height: size[1], tab: tabPlayer, modal: "client-id"})
		clientHeight := boxHeight(m.clientIDSetupModalView())
		m.ui.clientIDSetupOpen = false
		m.ui.authLoginOpen = true
		m.ui.authLoginURL = "https://example.test/login"
		authHeight := boxHeight(m.authLoginModalView())
		if size[0] > 40 && (clientHeight >= size[1]-2 || authHeight >= size[1]-2) {
			t.Errorf("%dx%d onboarding modal still fills terminal: Client ID=%d Auth=%d", size[0], size[1], clientHeight, authHeight)
		}
		if size[0] == 40 && (clientHeight > size[1]-2 || authHeight > size[1]-2) {
			t.Errorf("40x12 onboarding modal exceeds frame: Client ID=%d Auth=%d", clientHeight, authHeight)
		}
	}
}
