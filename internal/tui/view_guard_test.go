package tui

import (
	"fmt"
	"strings"
	"testing"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"orpheus/internal/config"
	"orpheus/internal/spotify"
)

type frameVariant struct {
	name     string
	width    int
	height   int
	tab      tab
	playing  bool
	hasQueue bool
	empty    bool
	loading  bool
	modal    string
	erroring bool
}

func guardModel(tb testing.TB, v frameVariant) model {
	tb.Helper()
	m := newModel(tb.Context(), nil, config.Config{DeviceName: "orpheus"}, nil, nil, nil)
	m.browse.librarySettled = !v.loading
	m.ui.width = v.width
	m.ui.height = v.height
	m.ui.nerdFonts = false
	m.ui.activeTab = v.tab
	if v.playing {
		m.transport.status = &spotify.PlaybackStatus{
			DeviceName: "orpheus test device with a rather long name",
			TrackID:    "spotify:track:7GhIk7Il098yCjg4BQjzvb",
			TrackName:  "An Absurdly Long Track Title That Must Truncate Somewhere 界e\u0301 🎵 Émoji Cömbo",
			ArtistName: "An Artist With A Very Long Name And A Sequel",
			AlbumName:  "Some Album Title That Is Also Fairly Long (Deluxe Edition)",
			Playing:    v.playing,
			ProgressMS: 90000,
			DurationMS: 3721000,
			Volume:     100,
		}
	}
	if v.hasQueue {
		m.transport.queue = make([]spotify.QueueItem, 30)
		for i := range m.transport.queue {
			m.transport.queue[i] = spotify.QueueItem{
				Name:       fmt.Sprintf("Queue Track %d — Extended Remix Featuring A Guest 🎧", i),
				Artist:     "Some Artist Name",
				DurationMS: 3721000,
			}
		}
		m.transport.stableQueueLen = len(m.transport.queue)
	}
	if !v.empty {
		items := make([]list.Item, 40)
		for i := range items {
			items[i] = playlistItem{summary: spotify.PlaylistSummary{
				ID:         fmt.Sprintf("pl%d", i),
				URI:        fmt.Sprintf("spotify:playlist:pl%d", i),
				Name:       fmt.Sprintf("Playlist number %d with a long name that wraps", i),
				Owner:      "A Owner Name",
				TrackCount: 42,
			}}
		}
		m.browse.playlistList.SetItems(items)
		m.browse.albumList.SetItems(items[:20])
		recent := make([]list.Item, 10)
		for i := range recent {
			recent[i] = trackItem{item: spotify.QueueItem{Name: fmt.Sprintf("Recent song %d", i), Artist: "Saved artist", DurationMS: 180000}}
		}
		m.browse.recentsList.SetItems(recent)
	}
	if v.erroring {
		m.browse.playlistsErr = fmt.Errorf("429 too many requests: %s", strings.Repeat("quota exceeded 界e\u0301 ", 16))
		m.transport.playbackErr = fmt.Errorf("playback unavailable: %s", strings.Repeat("service timeout 界e\u0301 ", 16))
	}
	m2, err := m.handleWindowSizeMsg(tea.WindowSizeMsg{Width: v.width, Height: v.height})
	if err != nil {
		tb.Fatalf("window size: %v", err)
	}
	m = m2.(model)
	switch v.modal {
	case "settings":
		m2, _ := m.openSettings()
		m = m2.(model)
	case "settings-theme":
		m2, _ := m.openSettings()
		m = m2.(model)
		m.ui.settings.mode = settingsModeTheme
	case "settings-theme-options":
		m2, _ := m.openSettings()
		m = m2.(model)
		m.openThemeOptions()
	case "settings-keys":
		m2, _ := m.openSettings()
		m = m2.(model)
		m.ui.settings.mode = settingsModeKeys
	case "settings-capture":
		m2, _ := m.openSettings()
		m = m2.(model)
		m.ui.settings.mode = settingsModeCapture
		m.ui.settings.captureKey = "play_pause"
	case "settings-warning":
		m2, _ := m.openSettings()
		m = m2.(model)
		m.ui.settings.saveErr = "save failed: " + strings.Repeat("permission denied 界e\u0301 ", 8)
	case "client-id":
		m.ui.clientIDSetupOpen = true
		m.ui.clientIDEditing = true
		m.ui.clientIDNotice = "Could not save Client ID: " + strings.Repeat("permission denied ", 4)
		m.ui.config.RedirectURI = "http://127.0.0.1:8989/callback"
	case "auth-login":
		m.ui.authLoginOpen = true
		m.ui.authLoginURL = "https://accounts.spotify.com/authorize?client_id=example&redirect_uri=http%3A%2F%2F127.0.0.1%3A8989%2Fcallback"
		m.ui.authLoginNotice = "Login page opened. " + strings.Repeat("Complete authorization in your browser. ", 2)
	case "help":
		m.ui.helpOpen = true
		m.ensureHelpViewport()
	case "popup":
		m.ui.trackPopupOpen = true
		m.ui.trackPopupName = "Some Playlist Name"
		items := []spotify.QueueItem{}
		for i := range 8 {
			items = append(items, spotify.QueueItem{
				ID: fmt.Sprintf("spotify:track:%011d", i), Name: fmt.Sprintf("Track %d", i), Artist: "Artist", DurationMS: 200000,
			})
		}
		m.ui.trackPopupItems = items
		_, listW, listH := popupModalSize(v.width, v.height)
		popup := list.New(nil, newTrackPopupDelegate(m.styles), listW, listH)
		popup.SetShowTitle(false)
		popup.SetShowStatusBar(true)
		popup.SetFilteringEnabled(true)
		popup.SetShowFilter(true)
		popup.SetShowHelp(false)
		m.ui.trackPopupList = popup
		m.ui.trackPopupWidth = listW - 4
		m.retruncateTrackPopupTitles()
	case "artist-choice":
		m.ui.artistChoiceOpen = true
		m.ui.artistChoiceResult = spotify.SearchResultItem{ID: "artist-id", URI: "spotify:artist:artist-id", Kind: "artist", Name: "Some Artist With A Long Name"}
		m.ui.artistChoiceCursor = 1
	}
	return m
}

func assertFrameContract(t *testing.T, name string, frame string, w, h int) {
	t.Helper()
	lines := strings.Split(frame, "\n")
	if len(lines) > h {
		shortened := lines[min(3, len(lines)-1):]
		t.Errorf("%s: frame has %d lines, terminal %d; lines %d..: %q",
			name, len(lines), h, min(3, len(lines)-1)+1, strings.Join(shortened, " | "))
	}
	for i, line := range lines {
		if lw := lipgloss.Width(line); lw > w {
			t.Errorf("%s: line %d is %d cols (max %d): %q", name, i+1, lw, w, line)
		}
	}
}

func TestViewFrameContract(t *testing.T) {
	sizes := [][2]int{
		{1, 1}, {30, 10}, {39, 12}, {40, 11}, {40, 12}, {41, 13},
		{40, 13}, {40, 14}, {40, 15}, {40, 16}, {40, 17},
		{45, 16}, {46, 16}, {47, 16}, {53, 17}, {54, 17}, {55, 17},
		{63, 17}, {64, 17}, {65, 17}, {79, 17}, {80, 17}, {81, 17},
		{50, 16}, {60, 20}, {80, 24}, {120, 40},
		{71, 20}, {72, 20}, {73, 20}, {55, 20}, {56, 20}, {57, 20},
		{39, 20}, {40, 20}, {41, 20},
	}
	for _, size := range sizes {
		for _, tb := range []tab{tabRecents, tabPlaylists, tabAlbums, tabSearch, tabPlayer} {
			for _, variant := range []frameVariant{
				{name: "playing", hasQueue: true, playing: true},
				{name: "idle", hasQueue: true},
				{name: "empty", empty: true},
				{name: "errors", hasQueue: true, erroring: true},
			} {
				variant.width, variant.height, variant.tab = size[0], size[1], tb
				name := fmt.Sprintf("%dx%d/%s/%s", size[0], size[1], tabName(tb), variant.name)
				m := guardModel(t, variant)
				assertFrameContract(t, name, m.View().Content, variant.width, variant.height)
			}
		}
	}
}

func TestViewFrameContractAllThemes(t *testing.T) {
	sizes := [][2]int{{40, 12}, {120, 40}}
	for _, themeName := range themeRegistryNames() {
		for _, size := range sizes {
			for _, tb := range []tab{tabRecents, tabPlaylists, tabAlbums, tabSearch, tabPlayer} {
				variant := frameVariant{name: themeName, width: size[0], height: size[1], tab: tb, hasQueue: true}
				m := guardModel(t, variant)
				// Retheme the lists too, so delegate rows (not just chrome)
				// render in the theme under test.
				m.styles = buildThemeStyles(themePresetState(themeName))
				m.rethemeBrowseLists()
				name := fmt.Sprintf("%dx%d/%s/%s", size[0], size[1], themeName, tabName(variant.tab))
				assertFrameContract(t, name, m.View().Content, variant.width, variant.height)
			}
		}
	}
}

func TestViewFrameContractBackgroundModes(t *testing.T) {
	sizes := [][2]int{{60, 20}, {120, 40}}
	for _, style := range backgroundStyleChoices {
		for _, size := range sizes {
			for _, tb := range []tab{tabRecents, tabPlaylists, tabAlbums, tabSearch, tabPlayer} {
				variant := frameVariant{name: "bg-" + style, width: size[0], height: size[1], tab: tb, hasQueue: true}
				m := guardModel(t, variant)
				st := themePresetState("default")
				st.backgrounds.Style = style
				m.styles = buildThemeStyles(st)
				m.rethemeBrowseLists()
				name := fmt.Sprintf("%dx%d/bg-%s/%s", size[0], size[1], style, tabName(variant.tab))
				assertFrameContract(t, name, m.View().Content, variant.width, variant.height)
			}
		}
	}
}

func TestViewFrameContractColorProfiles(t *testing.T) {
	profiles := []struct {
		name    string
		mode    colorprofile.Profile
		term    string
		noColor string
	}{
		{name: "ascii-no-color", mode: colorprofile.Ascii, term: "dumb", noColor: "1"},
		{name: "ansi", mode: colorprofile.ANSI256, term: "xterm-256color", noColor: "0"},
		{name: "truecolor", mode: colorprofile.TrueColor, term: "xterm-256color", noColor: "0"},
	}
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) {
			t.Setenv("TERM", profile.term)
			t.Setenv("NO_COLOR", profile.noColor)
			for _, tb := range []tab{tabRecents, tabPlaylists, tabAlbums, tabSearch, tabPlayer} {
				variant := frameVariant{name: profile.name, width: 80, height: 24, tab: tb, playing: true, hasQueue: true, erroring: true}
				m := guardModel(t, variant)
				m.styles.colorProfile = profile.mode
				m.rethemeBrowseLists()
				assertFrameContract(t, profile.name+"/"+tabName(tb), m.View().Content, variant.width, variant.height)
			}
		})
	}
}

func TestTabBarCompactAbbreviationsAndActiveMarker(t *testing.T) {
	labels := map[tab]string{
		tabPlaylists: "List",
		tabAlbums:    "Alb",
		tabRecents:   "Recent",
		tabSearch:    "Find",
		tabPlayer:    "Play",
	}
	for _, tb := range []tab{tabPlaylists, tabAlbums, tabRecents, tabSearch, tabPlayer} {
		m := guardModel(t, frameVariant{width: 40, height: 12, tab: tb})
		bar := m.tabBarView()
		plain := ansi.Strip(bar)
		if w := lipgloss.Width(plain); w > 40 {
			t.Errorf("active tab %s: compact bar width %d exceeds 40", tabName(tb), w)
		}
		if strings.Contains(plain, ">") {
			t.Errorf("active tab %s: compact bar still renders an arrow marker: %q", tabName(tb), plain)
		}
		active := m.styles.styleTabActive.Render(" " + labels[tb] + " ")
		if !strings.Contains(bar, active) {
			t.Errorf("active tab %s: compact bar missing highlighted label %q: %q", tabName(tb), labels[tb], plain)
		}
	}
}

func TestTabBarFitsWidthBudgetAcrossBreakpoints(t *testing.T) {
	for _, size := range [][2]int{{40, 12}, {40, 17}, {44, 17}, {54, 17}, {80, 24}} {
		wantH := 2
		if size[1] <= 16 {
			wantH = 1
		}
		for _, tb := range []tab{tabRecents, tabPlaylists, tabAlbums, tabSearch, tabPlayer} {
			m := guardModel(t, frameVariant{width: size[0], height: size[1], tab: tb})
			bar := m.tabBarView()
			if got := lipgloss.Height(bar); got != wantH {
				t.Fatalf("%dx%d/%s: tab bar height %d, want %d", size[0], size[1], tabName(tb), got, wantH)
			}
			for i, line := range strings.Split(bar, "\n") {
				if w := lipgloss.Width(line); w > size[0] {
					t.Errorf("%dx%d/%s: tab bar line %d is %d cells (max %d): %q", size[0], size[1], tabName(tb), i+1, w, size[0], ansi.Strip(line))
				}
			}
		}
	}
}

func TestSplitBreakpointAndCoverBudgetSharedByEveryTab(t *testing.T) {
	cases := []struct {
		width, height int
		wantSplit     bool
	}{{63, 17, false}, {64, 17, true}, {65, 17, true}, {80, 16, false}, {80, 17, true}}
	for _, size := range cases {
		for _, tb := range []tab{tabRecents, tabPlaylists, tabAlbums, tabSearch, tabPlayer} {
			m := guardModel(t, frameVariant{width: size.width, height: size.height, tab: tb, hasQueue: true})
			layout := m.bodyLayout()
			if layout.split != size.wantSplit {
				t.Errorf("%s %dx%d split=%v, want %v", tabName(tb), size.width, size.height, layout.split, size.wantSplit)
			}
			if !layout.split {
				continue
			}
			if layout.rightW < minRightW || layout.coverCols < 6 || layout.coverRows < 3 {
				t.Errorf("%s %dx%d has unusable split budget: %+v", tabName(tb), size.width, size.height, layout)
			}
			cover := m.coverArt(layout.coverCols, layout.coverRows)
			wantRow := layout.bodyStartRow1Based
			if cover.framed {
				wantRow++
			}
			if cover.empty() || cover.row != wantRow {
				t.Errorf("%s %dx%d artwork does not share body origin: rect=%+v layout=%+v", tabName(tb), size.width, size.height, cover, layout)
			}
		}
	}
}

func TestViewFrameContractModals(t *testing.T) {
	sizes := [][2]int{{39, 20}, {40, 12}, {41, 20}, {50, 16}, {64, 17}, {80, 24}, {120, 40}}
	for _, size := range sizes {
		for _, modal := range []string{"settings", "settings-warning", "settings-theme", "settings-theme-options", "settings-keys", "settings-capture", "help", "popup", "artist-choice", "client-id", "auth-login"} {
			variant := frameVariant{name: modal, width: size[0], height: size[1], tab: tabPlayer, playing: true, hasQueue: true, modal: modal}
			m := guardModel(t, variant)
			assertFrameContract(t, fmt.Sprintf("modal-%s-%dx%d", modal, size[0], size[1]), m.View().Content, variant.width, variant.height)
		}
	}
}

func TestStartupGateUsesOneFrameAcrossTabs(t *testing.T) {
	for _, size := range [][2]int{{40, 12}, {80, 24}} {
		for _, tb := range []tab{tabRecents, tabPlaylists, tabAlbums, tabSearch, tabPlayer} {
			m := guardModel(t, frameVariant{width: size[0], height: size[1], tab: tb, loading: true, hasQueue: true})
			m.transport.playerConnecting = true
			waiting := m.View().Content
			name := fmt.Sprintf("startup/%dx%d/%s", size[0], size[1], tabName(tb))
			assertFrameContract(t, name+"/held", waiting, size[0], size[1])
			if !strings.Contains(waiting, startupText) {
				t.Fatalf("%s: startup gate did not hold the body: %q", name, waiting)
			}

			m.transport.playerConnecting = false
			m.transport.statePushSeen = true
			m.browse.librarySettled = true
			released := m.View().Content
			assertFrameContract(t, name+"/released", released, size[0], size[1])
			if strings.Contains(released, startupText) {
				t.Fatalf("%s: startup gate did not release atomically: %q", name, released)
			}
		}
	}
}

func TestCompactModalActionsAndSaveErrorsRemainVisible(t *testing.T) {
	client := guardModel(t, frameVariant{width: 40, height: 12, tab: tabPlayer, modal: "client-id"})
	clientFrame := client.View().Content
	for _, want := range []string{"Redirect URI", "127.0.0.1", "Editing Client ID", "Save Client ID", "Could not save Client ID"} {
		if !strings.Contains(clientFrame, want) {
			t.Errorf("client-ID modal lost %q at 40x12: %q", want, clientFrame)
		}
	}

	auth := guardModel(t, frameVariant{width: 40, height: 12, tab: tabPlayer, modal: "auth-login"})
	authFrame := auth.View().Content
	for _, want := range []string{"Open login page", "Copy login link"} {
		if !strings.Contains(authFrame, want) {
			t.Errorf("auth modal lost action %q at 40x12: %q", want, authFrame)
		}
	}

	settings := guardModel(t, frameVariant{width: 40, height: 12, tab: tabPlayer, modal: "settings-warning"})
	settings.ui.settings.cursor = len(settingsRootRows) - 1
	settingsFrame := settings.View().Content
	assertFrameContract(t, "settings/save-error", settingsFrame, 40, 12)
	if !strings.Contains(settingsFrame, "save failed") {
		t.Fatalf("settings hid the save error under its rows at 40x12: %q", settingsFrame)
	}
}

func TestSettingsConflictAndSaveErrorBudgetAtCompactSize(t *testing.T) {
	m := guardModel(t, frameVariant{width: 40, height: 12, tab: tabPlayer, modal: "settings-keys"})
	m.ui.settings.saveErr = "key save failed: permission denied"
	m.ui.settings.conflicts = map[string]bool{
		"play_pause": true, "next": true, "prev": true, "shuffle": true, "loop": true,
	}
	frame := m.View().Content
	assertFrameContract(t, "settings-keys/conflicts", frame, 40, 12)
	if !strings.Contains(frame, "key save failed") {
		t.Fatalf("keybind save failure was hidden by conflicts: %q", frame)
	}
	if !strings.Contains(frame, "more conflicts") {
		t.Fatalf("overflow conflict count was not shown: %q", frame)
	}
}

func TestSettingsWarningsAndSaveErrorStayVisibleAtCompactSize(t *testing.T) {
	t.Setenv("ORPHEUS_CONFIG_DIR", t.TempDir())
	t.Setenv("orpheus_crossfade_seconds", "not-a-number")
	if _, err := config.LoadFromEnv(); err != nil {
		t.Fatalf("load warning fixture: %v", err)
	}
	defer func() {
		t.Setenv("orpheus_crossfade_seconds", "")
		_, _ = config.LoadFromEnv()
	}()
	if len(config.Warnings()) == 0 {
		t.Fatal("invalid config value did not populate the Settings warning")
	}

	m := guardModel(t, frameVariant{width: 40, height: 12, tab: tabPlayer, modal: "settings-warning"})
	m.ui.settings.cursor = len(settingsRootRows) - 1
	frame := m.View().Content
	assertFrameContract(t, "settings/warnings", frame, 40, 12)
	for _, want := range []string{"orpheus_crossfade_seconds", "save failed"} {
		if !strings.Contains(frame, want) {
			t.Errorf("compact Settings hid %q with warnings and a save error: %q", want, frame)
		}
	}
}

func TestPopupListSizeInvariantUnderResize(t *testing.T) {
	// Hop between sizes: same-size round trips miss one-directional drift.
	v := frameVariant{name: "popup", width: 120, height: 40, tab: tabPlayer, playing: true, hasQueue: true, modal: "popup"}
	m := guardModel(t, v)
	_, wantW, wantH := popupModalSize(120, 40)
	if gotW, gotH := m.ui.trackPopupList.Width(), m.ui.trackPopupList.Height(); gotW != wantW || gotH != wantH {
		t.Fatalf("open at 120x40: list %dx%d, want %dx%d", gotW, gotH, wantW, wantH)
	}
	for _, size := range [][2]int{{60, 20}, {120, 40}} {
		m2, _ := m.handleWindowSizeMsg(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = m2.(model)
		_, wantW, wantH := popupModalSize(size[0], size[1])
		if gotW, gotH := m.ui.trackPopupList.Width(), m.ui.trackPopupList.Height(); gotW != wantW || gotH != wantH {
			t.Fatalf("resized to %dx%d: list %dx%d, want %dx%d", size[0], size[1], gotW, gotH, wantW, wantH)
		}
	}
}

func TestKittyOverlaySilentBelowFrameThreshold(t *testing.T) {
	t.Setenv("TMUX", "")
	v := frameVariant{name: "tiny", width: 30, height: 10, tab: tabPlayer, playing: true}
	m := guardModel(t, v)
	m.ui.imgs.protocol = imageProtocolKitty
	m.transport.status.AlbumImageURL = "u1"
	m.ui.imgs.encoded["u1"] = "QUFB"
	if out := m.kittyOverlay(); out != "" {
		t.Fatalf("expected no overlay bytes below the frame threshold, got %q", out)
	}

	// After shrinking, delete the live placement but place nothing.
	m.ui.width, m.ui.height = 120, 40
	if first := m.kittyOverlay(); first == "" {
		t.Fatal("expected initial kitty render at full size")
	}
	m.ui.width, m.ui.height = 30, 10
	small := m.kittyOverlay()
	for _, want := range []string{"a=T", "a=p"} {
		if strings.Contains(small, want) {
			t.Fatalf("expected no placement %q below the frame threshold, got %q", want, small)
		}
	}
	if !m.ui.imgs.overlay.pendingRestore {
		t.Fatal("expected the hidden overlay placement to be marked for restoration")
	}
}

func TestModalHeaderNeverOverflows(t *testing.T) {
	// title+hint at exactly the inner width used to overflow via the max(2,...) gap floor.
	cases := []struct{ title, hint string }{
		{strings.Repeat("T", 30), strings.Repeat("H", 30)},
		{strings.Repeat("T", 60), strings.Repeat("H", 60)},
		{"Settings", "enter: change   +/-: adjust"},
		{"Theme", "↑/↓: preview   enter: save   esc: revert"},
		{"", "only-hint"},
		{"only-title", ""},
	}
	for _, size := range []int{34, 40, 60, 100} {
		for _, c := range cases {
			header := modalHeader(c.title, c.hint, size)
			if w := lipgloss.Width(header); w > size {
				t.Fatalf("innerW %d: header %d wide for %q/%q", size, w, c.title, c.hint)
			}
		}
	}
}

func tabName(t tab) string {
	switch t {
	case tabRecents:
		return "recents"
	case tabPlaylists:
		return "playlists"
	case tabAlbums:
		return "albums"
	case tabSearch:
		return "search"
	default:
		return "player"
	}
}
