package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	golibrespot "github.com/elxgy/go-librespot"
	spotifyapi "github.com/zmb3/spotify/v2"

	"orpheus/internal/spotify"
)

func TestPlaybackErrorSetterPreservesTerminalFailure(t *testing.T) {
	m := NewLoaderModel()
	terminal := errors.New("backend disconnected")
	m.setPlaybackErr(terminal, true)
	m.setPlaybackErr(errors.New("player busy"), false)
	if m.transport.playbackErr != terminal || !m.transport.playbackErrTerminal {
		t.Fatalf("transient error replaced terminal failure: err=%v terminal=%t", m.transport.playbackErr, m.transport.playbackErrTerminal)
	}
	m.setPlaybackErr(nil, false)
	if m.transport.playbackErr != nil || m.transport.playbackErrTerminal {
		t.Fatalf("cleared error retained terminal state: err=%v terminal=%t", m.transport.playbackErr, m.transport.playbackErrTerminal)
	}
}

func TestPlaybackErrorAppearsOnEveryTabAndReleasesStartup(t *testing.T) {
	for _, activeTab := range []tab{tabPlaylists, tabAlbums, tabRecents, tabSearch, tabPlayer} {
		m := guardModel(t, frameVariant{width: 80, height: 24, tab: activeTab, loading: true})
		m.transport.playerConnecting = true
		m.setPlaybackErr(errors.New("backend failed"), true)
		if m.startupPending() {
			t.Errorf("%s remains startup-gated after playback error", activeTab)
		}
		if got := m.activeErrorBanner().err.Error(); got != "backend failed" {
			t.Errorf("%s playback banner=%q", activeTab, got)
		}
		if !strings.Contains(m.View().Content, "backend failed") {
			t.Errorf("%s view hides playback error", activeTab)
		}
	}
}

func TestActiveErrorBannerPriorityAndTabErrors(t *testing.T) {
	m := NewLoaderModel()
	m.ui.activeTab = tabPlaylists
	m.browse.playlistsErr = errors.New("playlist fetch failed")
	m.setPlaybackErr(errors.New("transient playback issue"), false)
	if got := m.activeErrorBanner().err.Error(); got != "transient playback issue" {
		t.Fatalf("transient playback banner = %q", got)
	}
	m.setPlaybackErr(errors.New("terminal playback issue"), true)
	if got := m.activeErrorBanner().err.Error(); got != "terminal playback issue" {
		t.Fatalf("terminal playback banner = %q", got)
	}
	m.setPlaybackErr(nil, false)
	if got := m.activeErrorBanner().err.Error(); got != "playlist fetch failed" {
		t.Fatalf("playlist banner = %q", got)
	}
	m.browse.playlistsErr = nil
	m.ui.activeTab = tabAlbums
	m.browse.albumsForbidden = true
	if got := m.activeErrorBanner(); got.allowRetry || got.err == nil || !strings.Contains(got.err.Error(), "auth login") {
		t.Fatalf("forbidden album banner = %#v", got)
	}
}

func TestErrorStripFormatsRateLimitsAndDiagnoses(t *testing.T) {
	m := NewLoaderModel()
	m.ui.width = 120
	short := formatErrorStrip(&spotify.RateLimitError{RetryAfter: 20_000_000_000}, true, m)
	if !strings.Contains(short, "rate limited —") || !strings.Contains(short, "retry") || !strings.Contains(short, "dismiss") || strings.Contains(short, "\n") {
		t.Fatalf("short rate limit strip = %q", short)
	}
	long := formatErrorStrip(&spotify.RateLimitError{RetryAfter: 2 * time.Hour}, true, m)
	if !strings.Contains(long, "retry in about") || strings.Contains(long, " retry ·") {
		t.Fatalf("long rate limit strip = %q", long)
	}
	diagnosed := formatErrorStrip(spotifyapi.Error{Status: 403, Message: "forbidden"}, true, m)
	if !strings.Contains(diagnosed, "Spotify denied this request") || !strings.Contains(diagnosed, "orpheus auth login") {
		t.Fatalf("diagnosed 403 error strip = %q", diagnosed)
	}
	m.ui.keys.Refresh = key.NewBinding(key.WithKeys("z"), key.WithHelp("z", "refresh"))
	if got := formatErrorStrip(errors.New("local issue"), true, m); !strings.Contains(got, "z retry") {
		t.Fatalf("error strip ignored rebound retry key: %q", got)
	}
	m.ui.width = 40
	if narrow := formatErrorStrip(errors.New("local issue"), true, m); strings.Contains(narrow, "retry") || strings.Contains(narrow, "dismiss") {
		t.Fatalf("narrow error strip kept action hints: %q", narrow)
	}
}

func TestErrorStripDimsActionHintsAndCoversQueueFailure(t *testing.T) {
	m := guardModel(t, frameVariant{width: 120, height: 24, tab: tabPlaylists})
	m.styles = buildThemeStyles(themePresetState("default"))
	m.styles.colorProfile = colorprofile.TrueColor
	m.browse.playlistsErr = spotifyapi.Error{Status: 403, Message: "forbidden"}
	strip := m.errorStripView()
	wantHint := " · " + m.ui.keys.Refresh.Help().Key + " retry · " + m.ui.keys.CloseModal.Help().Key + " dismiss"
	if !strings.Contains(strip, m.styles.styleDimmed.Render(wantHint)) {
		t.Fatalf("error strip did not dim action hints: %q", strip)
	}

	player := guardModel(t, frameVariant{width: 80, height: 24, tab: tabPlayer, hasQueue: true})
	player.transport.queue = []spotify.QueueItem{
		{ID: "playing", Name: "Playing", Queued: true},
		{ID: "queued", Name: "Queued", Queued: true},
		{ID: "context", Name: "Context", Queued: false},
	}
	player.transport.queueCursor = 1
	player.handleQueueKey(pressKey(']', "]", 0))
	if player.transport.playbackErr == nil {
		t.Fatal("invalid queue reorder did not populate playbackErr")
	}
	if banner := player.activeErrorBanner(); banner.allowRetry || !strings.Contains(player.View().Content, "can't move across queue and context rows") {
		t.Fatalf("queue failure banner = %#v", banner)
	}
}

func TestErrorStripReservesOneRowAcrossTabsAndSizes(t *testing.T) {
	for _, size := range [][2]int{{40, 12}, {64, 17}, {80, 24}} {
		for _, tab := range []tab{tabPlaylists, tabAlbums, tabRecents, tabSearch, tabPlayer} {
			m := guardModel(t, frameVariant{width: size[0], height: size[1], tab: tab, playing: true})
			if tab != tabPlayer {
				m.browse.playlistsErr = errors.New("catalog failed")
			}
			if tab == tabRecents {
				m.browse.playlistsErr = nil
				m.browse.recentsLoadErr = errors.New("recents failed")
			}
			if tab == tabSearch {
				m.browse.playlistsErr = nil
				m.browse.search.err = errors.New("search failed")
			}
			if tab == tabPlayer {
				m.setPlaybackErr(errors.New("playback failed"), false)
			}
			layout := m.bodyLayout()
			if layout.bodyH <= 0 || !m.hasActiveErrorStrip() {
				t.Fatalf("%dx%d %s did not reserve error content: %#v", size[0], size[1], tab, layout)
			}
			frame := strings.Split(m.View().Content, "\n")
			if got, want := len(frame), size[1]-1; got != want {
				t.Errorf("%dx%d %s frame rows=%d, want %d plus footer", size[0], size[1], tab, got, want)
			}
			if got := lipgloss.Height(m.errorStripView()); got != 1 {
				t.Errorf("%dx%d %s error strip height=%d", size[0], size[1], tab, got)
			}
		}
	}
}

func TestErrorStripDismissalRespectsSearchFocusAndListFilter(t *testing.T) {
	m := guardModel(t, frameVariant{width: 80, height: 24, tab: tabSearch})
	m.browse.search.err = errors.New("search failed")
	m.browse.search.input.Focus()
	got, _ := m.handleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	next := got.(model)
	if next.browse.search.input.Focused() || next.browse.search.err == nil {
		t.Fatal("first Escape while Search was focused must blur without dismissing the error")
	}
	got, _ = next.handleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	if got.(model).browse.search.err != nil {
		t.Fatal("Escape with blurred Search did not dismiss the active error")
	}

	filtered := guardModel(t, frameVariant{width: 80, height: 24, tab: tabPlaylists})
	filtered.browse.playlistsErr = errors.New("playlist fetch failed")
	filtered.browse.playlistList, _ = filtered.browse.playlistList.Update(tea.KeyPressMsg{Code: '/', Text: "/"})
	got, _ = filtered.handleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	if got.(model).browse.playlistsErr == nil {
		t.Fatal("Escape while list filtering dismissed the active error")
	}
}

func TestEmptyCatalogErrorKeepsOneLineRetryHint(t *testing.T) {
	for _, activeTab := range []tab{tabPlaylists, tabAlbums, tabRecents, tabSearch} {
		m := guardModel(t, frameVariant{width: 80, height: 24, tab: activeTab, empty: true})
		m.browse.librarySettled = true
		detail := "private catalog failure detail"
		switch activeTab {
		case tabPlaylists, tabAlbums:
			m.browse.playlistsErr = errors.New(detail)
		case tabRecents:
			detail = "private recents failure detail"
			m.browse.recentsLoadErr = errors.New(detail)
		case tabSearch:
			detail = "private search failure detail"
			m.browse.search.err = errors.New(detail)
		}
		view := m.mainView()
		if !strings.Contains(view, "Press r to retry") {
			t.Errorf("%s empty error view has no retry hint: %q", activeTab, view)
		}
		if count := strings.Count(view, detail); count != 1 {
			t.Errorf("%s error detail appears %d times, want one shared strip: %q", activeTab, count, view)
		}
	}
}

func TestErrorStripCompactPlaybackDiagnoses(t *testing.T) {
	m := NewLoaderModel()
	m.ui.width = 40
	cases := []struct {
		err  error
		want string
	}{
		{spotifyapi.Error{Status: 401}, "Spotify: run 'orpheus auth login'"},
		{golibrespot.ErrMediaRestricted, "Track unavailable for account/region"},
		{golibrespot.ErrNoSupportedFormats, "Track has no supported audio format"},
	}
	for _, tc := range cases {
		if got := formatErrorStrip(tc.err, false, m); got != "! "+tc.want {
			t.Errorf("got %q, want %q", got, "! "+tc.want)
		}
	}
	for _, msg := range []string{"Free account: Spotify Premium required", "Possible PlayPlay (1). See orpheus.log", "Audio key denied (1). See orpheus.log", "Spotify throttled (2). Retry later", "Key code 65535 denied. See orpheus.log"} {
		if got := formatErrorStrip(errors.New(msg), false, m); got != "! "+msg {
			t.Errorf("got %q, want %q", got, "! "+msg)
		}
	}
}
