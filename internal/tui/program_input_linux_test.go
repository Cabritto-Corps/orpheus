package tui

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"golang.org/x/sys/unix"

	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

type programTestModel struct {
	state     model
	intercept func(*programTestModel, tea.Msg) (tea.Cmd, bool)
}

func (m *programTestModel) Init() tea.Cmd { return nil }

func (m *programTestModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.intercept != nil {
		if cmd, handled := m.intercept(m, msg); handled {
			return m, cmd
		}
	}
	next, cmd := m.state.Update(msg)
	m.state = next.(model)
	return m, cmd
}

func (m *programTestModel) View() tea.View { return m.state.View() }

type observedBuffer struct {
	mu      sync.Mutex
	content bytes.Buffer
	changed chan struct{}
}

func newObservedBuffer() *observedBuffer {
	return &observedBuffer{changed: make(chan struct{}, 1)}
}

func (b *observedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.content.Write(p)
	b.mu.Unlock()
	select {
	case b.changed <- struct{}{}:
	default:
	}
	return n, err
}

func (b *observedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.content.String()
}

type runningProgram struct {
	program *tea.Program
	input   *os.File
	slave   *os.File
	output  *observedBuffer
	done    chan error
	model   *programTestModel
}

func openProgramPTY(t *testing.T, width, height int) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open PTY master: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		t.Fatalf("unlock PTY: %v", err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		master.Close()
		t.Fatalf("read PTY number: %v", err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		t.Fatalf("open PTY slave: %v", err)
	}
	if err := unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(width), Row: uint16(height)}); err != nil {
		master.Close()
		slave.Close()
		t.Fatalf("set PTY size: %v", err)
	}
	return master, slave
}

func startProgramTest(t *testing.T, state model, width, height int, termProgram string) *runningProgram {
	return startProgramTestWithIntercept(t, state, width, height, termProgram, nil)
}

func startProgramTestWithIntercept(t *testing.T, state model, width, height int, termProgram string, intercept func(*programTestModel, tea.Msg) (tea.Cmd, bool)) *runningProgram {
	t.Helper()
	master, slave := openProgramPTY(t, width, height)
	output := newObservedBuffer()
	state.ui.width, state.ui.height = width, height
	model := &programTestModel{state: state, intercept: intercept}
	program := tea.NewProgram(model,
		tea.WithFilter(terminalDeliveryFilter),
		tea.WithInput(slave),
		tea.WithOutput(slave),
		tea.WithColorProfile(colorprofile.TrueColor),
		tea.WithWindowSize(width, height),
		tea.WithEnvironment([]string{"TERM=xterm-256color", "TERM_PROGRAM=" + termProgram}),
		tea.WithoutSignalHandler(),
	)
	running := &runningProgram{
		program: program,
		input:   master,
		slave:   slave,
		output:  output,
		done:    make(chan error, 1),
		model:   model,
	}
	go func() {
		_, err := program.Run()
		running.done <- err
	}()
	go func() {
		buffer := make([]byte, 4096)
		var received bytes.Buffer
		replied := false
		for {
			n, err := master.Read(buffer)
			if n > 0 {
				chunk := buffer[:n]
				_, _ = output.Write(chunk)
				_, _ = received.Write(chunk)
				if !replied && bytes.Contains(received.Bytes(), []byte("\x1b[?2026$p")) {
					replied = true
					_, _ = master.Write([]byte("\x1b[?2026;2$y"))
				}
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		program.Kill()
		_ = master.Close()
		_ = slave.Close()
	})
	running.waitOutput(t, "\x1b[2J")
	return running
}

func (p *runningProgram) send(t *testing.T, input string) {
	t.Helper()
	if _, err := io.WriteString(p.input, input); err != nil {
		t.Fatalf("write input: %v", err)
	}
}

func (p *runningProgram) stop(t *testing.T) model {
	t.Helper()
	p.send(t, "\x03")
	select {
	case err := <-p.done:
		if err != nil {
			t.Fatalf("program run: %v", err)
		}
	case <-time.After(5 * time.Second):
		p.program.Kill()
		t.Fatal("program did not quit on Ctrl+C")
	}
	return p.model.state
}

func (p *runningProgram) waitOutput(t *testing.T, marker string) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		if strings.Contains(p.output.String(), marker) {
			return
		}
		select {
		case err := <-p.done:
			t.Fatalf("program stopped before output %q: %v; output=%q", marker, err, p.output.String())
		case <-p.output.changed:
		case <-timer.C:
			t.Fatalf("program output did not contain %q: %q", marker, p.output.String())
		}
	}
}

func (p *runningProgram) waitOutputCount(t *testing.T, marker string, count int) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		if strings.Count(p.output.String(), marker) >= count {
			return
		}
		select {
		case err := <-p.done:
			t.Fatalf("program stopped before %q appeared %d times: %v", marker, count, err)
		case <-p.output.changed:
		case <-timer.C:
			t.Fatalf("program output did not contain %q %d times: %q", marker, count, p.output.String())
		}
	}
}

func (p *runningProgram) waitOutputAfter(t *testing.T, first, next string) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		output := p.output.String()
		if at := strings.LastIndex(output, first); at >= 0 && strings.Contains(output[at+len(first):], next) {
			return
		}
		select {
		case err := <-p.done:
			t.Fatalf("program stopped before %q followed by %q: %v", first, next, err)
		case <-p.output.changed:
		case <-timer.C:
			t.Fatalf("program output did not contain %q followed by %q: %q", first, next, p.output.String())
		}
	}
}

func TestProgramCtrlCQuitsBelowFrameFloor(t *testing.T) {
	p := startProgramTest(t, NewLoaderModel(), 1, 1, "Apple_Terminal")
	got := p.stop(t)
	if frame := got.View().Content; lipgloss.Width(frame) > 1 || strings.Contains(frame, "\n") {
		t.Fatalf("pre-size frame does not fit 1x1: %q", frame)
	}
}

func TestProgramBracketedPasteHasOneFocusedOwner(t *testing.T) {
	m := NewLoaderModel()
	m.ui.clientIDSetupOpen = true
	m.ui.clientIDEditing = true
	m.ui.config.RedirectURI = "http://127.0.0.1:8989/callback"
	p := startProgramTest(t, m, 40, 12, "Apple_Terminal")
	p.send(t, "\x1b[200~spotify-client-id\x1b[201~")
	p.waitOutput(t, "spotify-client-id")
	got := p.stop(t)
	if got.ui.clientIDInput != "spotify-client-id" {
		t.Fatalf("bracketed paste inserted %q, want one client ID", got.ui.clientIDInput)
	}
	if got.browse.search.input.Value() != "" {
		t.Fatalf("client ID paste leaked into Search: %q", got.browse.search.input.Value())
	}
}

func TestProgramBracketedPasteUpdatesEveryLibraryFilter(t *testing.T) {
	tests := []struct {
		name  string
		tab   tab
		items []list.Item
		value func(model) string
	}{
		{
			name:  "playlists",
			tab:   tabPlaylists,
			items: filterTestItems(),
			value: func(m model) string { return m.browse.playlistList.FilterValue() },
		},
		{
			name:  "albums",
			tab:   tabAlbums,
			items: filterTestItems(),
			value: func(m model) string { return m.browse.albumList.FilterValue() },
		},
		{
			name: "recents",
			tab:  tabRecents,
			items: []list.Item{
				trackItem{item: spotify.QueueItem{ID: "track-a", Name: "Track A", Artist: "Artist"}},
				trackItem{item: spotify.QueueItem{ID: "track-b", Name: "Track B", Artist: "Artist"}},
			},
			value: func(m model) string { return m.browse.recentsList.FilterValue() },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := NewLoaderModel()
			m.ui.activeTab = tc.tab
			switch tc.tab {
			case tabPlaylists:
				m.browse.playlistList.SetItems(tc.items)
			case tabAlbums:
				m.browse.albumList.SetItems(tc.items)
			case tabRecents:
				m.browse.recentsList.SetItems(tc.items)
			}
			p := startProgramTest(t, m, 80, 24, "Apple_Terminal")
			p.send(t, "/")
			p.send(t, "\x1b[200~-pasted\x1b[201~")
			p.waitOutput(t, "-pasted")
			got := p.stop(t)
			if value := tc.value(got); value != "-pasted" {
				t.Fatalf("%s filter value=%q after paste, want -pasted", tc.name, value)
			}
		})
	}
}

func TestProgramSerializesLatestOSC11AfterReversedDelivery(t *testing.T) {
	withTerminalBGState(t, "rgb:0000/0000/0000", "")
	m := NewLoaderModel()
	m.styles.colorProfile = colorprofile.TrueColor
	m.styles.colorPage = lipgloss.Color("#101216")
	m.ui.terminalBG = terminalBGState{}
	older := m.terminalBGSyncCmd()()
	newerWake := make(chan tea.Msg, 1)
	intercept := func(programModel *programTestModel, msg tea.Msg) (tea.Cmd, bool) {
		if _, ok := msg.(reverseOSC11DeliveryMsg); !ok {
			return nil, false
		}
		programModel.state.styles.colorPage = lipgloss.Color("#222426")
		newer := programModel.state.terminalBGSyncCmd()
		newerWake <- newer()
		return tea.Raw("ORPHEUS_STATE_READY"), true
	}
	p := startProgramTestWithIntercept(t, m, 80, 24, "Ghostty", intercept)
	p.waitOutput(t, "\x1b[?2026$p")
	p.program.Send(reverseOSC11DeliveryMsg{})
	p.waitOutput(t, "ORPHEUS_STATE_READY")
	newer := <-newerWake
	beforeDelivery := len(p.output.String())
	p.program.Send(newer)
	p.program.Send(older)
	const barrier = "ORPHEUS_OSC11_WIRE_BARRIER"
	p.program.Send(tea.Raw(barrier)())
	p.waitOutput(t, barrier)
	const current = "\x1b]11;rgb:2222/2424/2626"
	output := p.output.String()
	delivery := output[beforeDelivery:]
	if !strings.Contains(delivery, current) {
		t.Fatalf("latest OSC 11 target did not reach the PTY after both wakes and barrier: %q", delivery)
	}
	if strings.Contains(delivery, "\x1b]11;rgb:1010/1212/1616") {
		t.Fatalf("superseded OSC 11 theme reached the PTY: %q", delivery)
	}
	openMarker, closeMarker := "\x1b[?2026h", "\x1b[?2026l"
	openAt := strings.Index(delivery, openMarker)
	if openAt < 0 {
		t.Fatalf("reversed OSC 11 delivery has no DEC 2026 opening marker after the wire barrier: %q", delivery)
	}
	closeRel := strings.Index(delivery[openAt+len(openMarker):], closeMarker)
	if closeRel < 0 || !strings.Contains(delivery[openAt+len(openMarker):openAt+len(openMarker)+closeRel], "Orpheus") {
		t.Fatalf("reversed OSC 11 delivery lacks a matching DEC 2026 closing marker around its rendered frame: %q", delivery)
	}
	if !strings.Contains(delivery, current) || !strings.HasSuffix(delivery, barrier) {
		t.Fatalf("latest OSC 11 target and wire barrier were not both captured: %q", delivery)
	}
	p.stop(t)
}

type reverseOSC11DeliveryMsg struct{}

type terminalWakeStateMsg struct {
	mode string
}

func TestProgramFiltersEvaluatedKittyWakeAgainstLatestState(t *testing.T) {
	t.Setenv("TMUX", "")
	for _, mode := range []string{"floor", "modal", "protocol"} {
		t.Run(mode, func(t *testing.T) {
			m := kittyModelForDelivery(t)
			oldWake := m.kittyOverlayCmd()()
			intercept := func(programModel *programTestModel, msg tea.Msg) (tea.Cmd, bool) {
				trigger, ok := msg.(terminalWakeStateMsg)
				if !ok {
					return nil, false
				}
				switch trigger.mode {
				case "floor":
					next, _ := programModel.state.Update(tea.WindowSizeMsg{Width: 30, Height: 10})
					programModel.state = next.(model)
				case "modal":
					programModel.state.ui.helpOpen = true
					programModel.state.ui.imgs.setOverlaySuppressed(true)
					programModel.state.kittyOverlayCmd()
				case "protocol":
					programModel.state.ui.imgs.setProtocol(imageProtocolNone)
					programModel.state.kittyOverlayCmd()
				}
				return tea.Raw("ORPHEUS_KITTY_STATE_READY"), true
			}
			p := startProgramTestWithIntercept(t, m, 80, 24, "Ghostty", intercept)
			p.program.Send(terminalWakeStateMsg{mode: mode})
			p.waitOutput(t, "ORPHEUS_KITTY_STATE_READY")
			beforeDelivery := len(p.output.String())
			p.program.Send(oldWake)
			const barrier = "ORPHEUS_KITTY_WIRE_BARRIER"
			p.program.Send(tea.Raw(barrier)())
			p.waitOutput(t, barrier)
			delivery := p.output.String()[beforeDelivery:]
			if strings.Contains(delivery, "a=T") || strings.Contains(delivery, "a=p") {
				t.Fatalf("already-evaluated Kitty placement reached PTY after %s update: %q", mode, delivery)
			}
			p.stop(t)
		})
	}
}

func TestProgramReboundSearchLetterStaysText(t *testing.T) {
	m := NewLoaderModel()
	m.ui.activeTab = tabSearch
	m.browse.search.input.Focus()
	m.ui.keys.Search = key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "open Search tab"))
	p := startProgramTest(t, m, 80, 24, "Apple_Terminal")
	p.send(t, "x")
	got := p.stop(t)
	if got.ui.activeTab != tabSearch || got.browse.search.input.Value() != "x" {
		t.Fatalf("rebound search letter was consumed as navigation: tab=%q value=%q", got.ui.activeTab, got.browse.search.input.Value())
	}
}

func TestProgramTabIntoSearchKeepsFocus(t *testing.T) {
	m := NewLoaderModel()
	m.ui.activeTab = tabRecents
	m.browse.librarySettled = true
	p := startProgramTest(t, m, 80, 24, "Apple_Terminal")
	p.send(t, "\tx")
	got := p.stop(t)
	if got.ui.activeTab != tabSearch || !got.browse.search.input.Focused() || got.browse.search.input.Value() != "x" {
		t.Fatalf("Tab did not focus Search before typing: tab=%q focused=%v value=%q", got.ui.activeTab, got.browse.search.input.Focused(), got.browse.search.input.Value())
	}
}

func TestProgramTrackPopupPasteReachesFilter(t *testing.T) {
	m := NewLoaderModel()
	m.ui.activeTab = tabPlaylists
	m.ui.trackPopupOpen = true
	m.ui.trackPopupList = newTrackPopupList(m.styles, 80, 20)
	m.ui.trackPopupList.SetItems(popupItems(5))
	m.ui.trackPopupList.SetFilterText("Track")
	m.ui.trackPopupList.SetFilterState(list.Filtering)
	m.ui.trackPopupItems = make([]spotify.QueueItem, 5)
	p := startProgramTest(t, m, 80, 24, "Apple_Terminal")
	p.send(t, "\x1b[200~ 3\x1b[201~")
	p.waitOutput(t, " 3")
	got := p.stop(t)
	if got.ui.trackPopupList.FilterValue() != "Track 3" {
		t.Fatalf("Track Popup paste value=%q, want %q", got.ui.trackPopupList.FilterValue(), "Track 3")
	}
	if got.browse.search.input.Value() != "" {
		t.Fatalf("Track Popup paste leaked to Search: %q", got.browse.search.input.Value())
	}
}

func TestProgramRecentsPlayFreezesOutgoingTrackBeforeRepeatEnter(t *testing.T) {
	m := NewLoaderModel()
	m.ui.activeTab = tabRecents
	m.tuiCmdCh = make(chan librespot.TUICommand, 4)
	m.transport.status = &spotify.PlaybackStatus{
		TrackID: "outgoing", TrackName: "Outgoing title", ArtistName: "Outgoing artist",
		AlbumName: "Outgoing album", DurationMS: 181000, ProgressMS: 91000, Playing: true,
	}
	m.browse.recentsList.SetItems([]list.Item{
		trackItem{item: spotify.QueueItem{ID: "target", Name: "Target", Artist: "Target artist", DurationMS: 200000}},
	})
	p := startProgramTest(t, m, 80, 24, "Apple_Terminal")
	p.send(t, "\r\r")
	got := p.stop(t)
	if len(got.browse.sessionRecentTracks) != 1 || got.browse.sessionRecentTracks[0].ID != "outgoing" || got.browse.sessionRecentTracks[0].DurationMS != 181000 {
		t.Fatalf("outgoing recent snapshot was not frozen intact: %#v", got.browse.sessionRecentTracks)
	}
	if !got.transport.transition.Pending() || got.transport.transition.FromTrack() != "outgoing" {
		t.Fatalf("context transition did not capture the outgoing track: %+v", got.transport.transition)
	}
	if got.transport.pendingContextFrom != "outgoing" || got.transport.pendingContextFromAt.IsZero() {
		t.Fatalf("context jump was not timestamped: id=%q at=%s", got.transport.pendingContextFrom, got.transport.pendingContextFromAt)
	}
	if len(got.tuiCmdCh) != 1 {
		t.Fatalf("repeated Enter sent %d playback commands, want one", len(got.tuiCmdCh))
	}
	if got.transport.status.ProgressMS != 0 || got.transport.status.DurationMS != 0 {
		t.Fatalf("context jump did not keep the duration/progress reset: %+v", got.transport.status)
	}
}

func TestProgramTabTransitionEmitsKittyOverlayImmediately(t *testing.T) {
	m := NewLoaderModel()
	m.ui.activeTab = tabPlayer
	m.ui.imgs.protocol = imageProtocolKitty
	m.ui.imgs.encoded["cover"] = "QUFB"
	m.browse.playlistList.SetItems([]list.Item{playlistItem{summary: spotify.PlaylistSummary{
		ID: "playlist", Name: "Playlist", ImageURL: "cover",
	}}})
	p := startProgramTest(t, m, 120, 40, "Apple_Terminal")
	p.send(t, "\t")
	p.waitOutput(t, "a=T,z=-1;")
	got := p.stop(t)
	if got.ui.activeTab != tabPlaylists {
		t.Fatalf("tab key landed on %q, want playlists", got.ui.activeTab)
	}
}

func TestProgramSerializesOSC11AndKittyWithBubbleTeaSyncOutput(t *testing.T) {
	withTerminalBGState(t, "rgb:0000/0000/0000", rgbSpec8(16, 18, 22))
	m := NewLoaderModel()
	m.ui.activeTab = tabPlaylists
	m.ui.imgs.protocol = imageProtocolKitty
	m.ui.imgs.encoded["cover"] = "QUFB"
	m.browse.playlistList.SetItems([]list.Item{playlistItem{summary: spotify.PlaylistSummary{
		ID: "playlist", Name: "Playlist", ImageURL: "cover",
	}}})
	m.ui.settings.open = true
	m.ui.settings.mode = settingsModeThemeOptions
	m.ui.settings.optionsCursor = 1
	m.ui.settings.themeOptionsPreset = "default"
	m.ui.settings.themeStatePending = themePresetState("default")
	m.ui.settings.themeStatePending.colors.Page = "#101216"
	m.ui.settings.themeStateBackup = themePresetState("default")
	m.styles = buildThemeStyles(m.ui.settings.themeStatePending)
	m.styles.colorProfile = colorprofile.TrueColor
	m.ui.terminalBG = terminalBGState{}
	p := startProgramTest(t, m, 120, 40, "Ghostty")
	p.waitOutput(t, "\x1b[?2026$p")
	p.send(t, "\x1b")
	p.waitOutput(t, "\x1b]11;rgb:0a0a/0d0d/1212")
	p.waitOutputCount(t, "Theme options", 2)
	p.waitOutputAfter(t, "\x1b[?2026h", "\x1b[?2026l")
	if !strings.Contains(p.output.String(), "\x1b[?2026h") {
		t.Fatalf("Bubble Tea did not bracket the update with DEC 2026 after the terminal reported support: %q", p.output.String())
	}
	p.send(t, "\x1b")
	p.waitOutput(t, "a=T,z=-1;")
	output := p.output.String()
	oscAt := strings.Index(output, "\x1b]11;rgb:")
	kittyAt := strings.Index(output, "a=T,z=-1;")
	if oscAt < 0 || kittyAt < 0 || oscAt >= kittyAt {
		t.Fatalf("OSC 11 and Kitty packets were not serialized in update order: OSC=%d Kitty=%d", oscAt, kittyAt)
	}
	got := p.stop(t)
	if got.ui.activeTab != tabPlaylists {
		t.Fatalf("theme modal changed active tab to %q", got.ui.activeTab)
	}
}
