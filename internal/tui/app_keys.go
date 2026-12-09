package tui

import (
	"errors"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	golibrespot "github.com/elxgy/go-librespot"

	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

func (m model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	m.syncListKeyMaps()
	k := m.ui.keys
	filtering := m.isFiltering()

	// ctrl+c is quit's guaranteed key through modals, capture, and filter mode.
	if isQuitSignal(msg) {
		return m, tea.Quit
	}

	// An open modal owns every other key (focus trap); Esc always closes.
	if kind := m.modalKind(); kind != modalNone {
		return m.routeModalKey(msg, kind)
	}
	// Search is a global navigation command: it must work even if a local
	// list filter is open, where most other global shortcuts are suppressed.
	searchEditing := m.ui.activeTab == tabSearch && m.browse.search.input.Focused()
	if !searchEditing && (!filtering || !isPrintableKeyPress(msg)) && keyMatches(msg, k.Search) {
		m.ui.activeTab = tabSearch
		m.resetLibraryFilterOnEntry()
		focus := m.browse.search.input.Focus()
		return m, tea.Batch(focus, m.loadSelectedSearchCoverCmd(), m.kittyOverlayCmd())
	}
	if searchEditing {
		return m.handleSearchKey(msg)
	}
	if !filtering && keyMatches(msg, k.CloseModal) && m.hasActiveErrorStrip() {
		m.dismissActiveError()
		return m, nil
	}

	switch {
	case keyMatches(msg, k.Quit):
		if !filtering {
			return m, tea.Quit
		}
	case keyMatches(msg, k.ToggleHelp):
		if !filtering {
			m.ui.helpOpen = !m.ui.helpOpen
			if m.ui.helpOpen {
				m.ensureHelpViewport()
			}
			// Hide the cover with the modal frame; closing re-places it without waiting for a tick.
			return m, m.kittyOverlayCmd()
		}
	case keyMatches(msg, k.Settings):
		if !filtering {
			return m.openSettings()
		}
	}

	if keyMatches(msg, k.Tab) {
		if !filtering {
			previousTab := m.ui.activeTab
			var focusCmd tea.Cmd
			switch m.ui.activeTab {
			case tabPlaylists:
				m.ui.activeTab = tabAlbums
			case tabAlbums:
				m.ui.activeTab = tabRecents
			case tabRecents:
				m.ui.activeTab = tabSearch
				focusCmd = m.browse.search.input.Focus()
			case tabSearch:
				m.ui.activeTab = tabPlayer
			case tabPlayer:
				m.ui.activeTab = tabPlaylists
			}
			m.resetLibraryFilterOnEntry()
			m.normalizeLibraryPagination()
			var recentsCmd tea.Cmd
			if previousTab != tabRecents && m.ui.activeTab == tabRecents {
				recentsCmd = m.focusCurrentRecentOnEntry()
			}
			m.ui.coverRefreshTick = 0
			return m, tea.Batch(focusCmd, recentsCmd, m.loadVisiblePlaylistCoversCmd(), m.loadSelectedSearchCoverCmd(), m.kittyOverlayCmd())
		}
	}
	if !filtering && m.ui.authLoginURL != "" && !m.ui.authLoginOpen &&
		keyMatches(msg, key.NewBinding(key.WithKeys("l"))) {
		m.ui.authLoginOpen = true
		m.ui.authLoginNotice = ""
		return m, nil
	}

	if !filtering {
		if action := m.matchGlobalPlaybackKey(msg); action != "" {
			m.enqueuePlaybackInput(action)
			return m, m.pumpInputExecutor()
		}
	}

	switch m.ui.activeTab {
	case tabRecents:
		return m.handleRecentsKey(msg)
	case tabPlaylists:
		return m.handlePlaylistKey(msg)
	case tabAlbums:
		return m.handleAlbumKey(msg)
	case tabSearch:
		return m.handleSearchKey(msg)
	default:
		return m.handlePlaybackKey(msg)
	}
}

func isPrintableKeyPress(msg tea.KeyPressMsg) bool {
	mod := normalizeKeyModifiers(msg.Mod)
	mod &^= tea.ModShift
	return mod == 0 && msg.Text != ""
}

func (m *model) resetLibraryFilterOnEntry() {
	switch m.ui.activeTab {
	case tabRecents:
		m.browse.recentsList.ResetFilter()
	case tabPlaylists:
		m.browse.playlistList.ResetFilter()
	case tabAlbums:
		m.browse.albumList.ResetFilter()
	}
	m.browse.filterRestorable = false
	m.browse.filterSavedRecent = trackItem{}
	m.browse.filterSavedRecentID = ""
	m.browse.filterSavedRecentValid = false
}

func (m model) handleRecentsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := m.ui.keys
	filtering := m.browse.recentsList.FilterState() == list.Filtering
	if !filtering && keyMatches(msg, k.Refresh) {
		m.browse.recentsLoadErr = nil
		cmd := m.loadRecentsLibraryCmd()
		m.browse.recentsLoading = cmd != nil
		return m, cmd
	}
	if keyMatches(msg, k.Select) && (!filtering || !isPrintableKeyPress(msg)) {
		if m.transport.transition.Pending() {
			return m, nil
		}
		if selected, ok := m.browse.recentsList.SelectedItem().(trackItem); ok {
			return m.playRecentSong(selected.item)
		}
	}
	if !filtering && keyMatches(msg, k.QueueAdd) {
		if selected, ok := m.browse.recentsList.SelectedItem().(trackItem); ok {
			return m, m.queueTrack(selected.item)
		}
		return m, nil
	}
	return m.updateRecentsList(msg)
}

func (m model) updateRecentsList(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	previous := selectedRecentImageURL(m.browse.recentsList)
	previousID := ""
	if selected, ok := m.browse.recentsList.SelectedItem().(trackItem); ok {
		previousID = recentIdentity(selected.item.ID)
	}
	previousPage := m.browse.recentsList.Paginator.Page
	cmd := m.updateBrowseList(&m.browse.recentsList, msg)
	current := selectedRecentImageURL(m.browse.recentsList)
	currentID := ""
	if selected, ok := m.browse.recentsList.SelectedItem().(trackItem); ok {
		currentID = recentIdentity(selected.item.ID)
	}
	if previousID != currentID || previousPage != m.browse.recentsList.Paginator.Page {
		m.browse.recentsSelectionTouched = true
	}
	cmds := []tea.Cmd{cmd, m.scheduleNavDebounceCmd(), m.kittyOverlayCmd()}
	if current != "" && current != previous {
		cmds = append(cmds, m.loadImageCmd(current, true))
	}
	return m, tea.Batch(cmds...)
}

func spotifyTrackURI(uriOrID string) string {
	s := strings.TrimSpace(uriOrID)
	if s == "" || strings.HasPrefix(s, "spotify:") {
		return s
	}
	return "spotify:track:" + s
}

func (m *model) queueTrack(track spotify.QueueItem) tea.Cmd {
	uri := spotifyTrackURI(track.ID)
	if uri == "" {
		return nil
	}
	var seeds []librespot.PlaybackStateQueueEntry
	if strings.TrimSpace(track.Name) != "" {
		seeds = []librespot.PlaybackStateQueueEntry{{
			ID:         track.ID,
			Name:       track.Name,
			Artist:     track.Artist,
			DurationMS: track.DurationMS,
			ImageURL:   track.ImageURL,
		}}
	}
	return m.sendTUICommandOrRetry(librespot.TUICommand{
		Kind: librespot.TUICommandQueueAdd,
		URI:  uri,
		Seed: seeds,
	})
}

func (m model) playRecentSong(track spotify.QueueItem) (tea.Model, tea.Cmd) {
	uri := spotifyTrackURI(track.ID)
	next, cmd := m.playSingleTrack(tabRecents, uri, track.ImageURL, []librespot.PlaybackStateQueueEntry{
		{ID: track.ID, Name: track.Name, Artist: track.Artist, DurationMS: track.DurationMS, ImageURL: track.ImageURL},
	})
	played := next.(model)
	return played, tea.Batch(cmd, played.kittyOverlayCmd())
}

// updateBrowseList forwards a key to a browse list and restores the
// pre-filter selection when search is cancelled: bubbles resets the cursor
// to the top on filter open and never puts it back, so the preview art
// would snap to whatever the filter landed on. Enter keeps the filtered
// selection — only cancel restores.
func (m *model) updateBrowseList(l *list.Model, msg tea.KeyPressMsg) tea.Cmd {
	pre := l.FilterState()
	preIdx := l.GlobalIndex()
	var preRecent trackItem
	var hasPreRecent bool
	if l == &m.browse.recentsList {
		preRecent, hasPreRecent = recentTrackItem(l.SelectedItem())
	}
	var cmd tea.Cmd
	*l, cmd = l.Update(msg)
	post := l.FilterState()
	switch {
	case pre != list.Filtering && post == list.Filtering:
		m.browse.filterSavedIdx = preIdx
		m.browse.filterRestorable = true
		if l == &m.browse.recentsList {
			m.browse.filterSavedRecent = preRecent
			m.browse.filterSavedRecentValid = hasPreRecent
			if m.browse.filterSavedRecentValid {
				m.browse.filterSavedRecentID = recentIdentity(m.browse.filterSavedRecent.item.ID)
			} else {
				m.browse.filterSavedRecentID = ""
			}
		}
	case pre == list.Filtering && post == list.Filtering:
		// typing: keep armed
	case pre == list.Filtering && post == list.Unfiltered:
		if m.browse.filterRestorable {
			if l == &m.browse.recentsList {
				m.restoreRecentFilterSelection(l)
			} else if m.browse.filterSavedIdx < len(l.Items()) {
				l.Select(m.browse.filterSavedIdx)
			}
		}
		m.browse.filterRestorable = false
		m.browse.filterSavedRecentValid = false
		m.browse.filterSavedRecentID = ""
	default:
		// accept (FilterApplied) and navigation disarm
		m.browse.filterRestorable = false
		m.browse.filterSavedRecentValid = false
		m.browse.filterSavedRecentID = ""
	}
	return cmd
}

func recentTrackItem(item list.Item) (trackItem, bool) {
	track, ok := item.(trackItem)
	return track, ok
}

func (m *model) restoreRecentFilterSelection(l *list.Model) {
	items := l.Items()
	if m.browse.filterSavedRecentID != "" {
		for i, item := range items {
			if track, ok := item.(trackItem); ok && recentIdentity(track.item.ID) == m.browse.filterSavedRecentID {
				l.Select(i)
				return
			}
		}
	}
	if len(items) > 0 {
		l.Select(min(m.browse.filterSavedIdx, len(items)-1))
	}
}

func (m model) handlePlaylistKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	return m.handleLibraryListKey(msg, tabPlaylists)
}

func (m model) handleAlbumKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	return m.handleLibraryListKey(msg, tabAlbums)
}

func (m *model) handleLibraryListKey(msg tea.KeyPressMsg, target tab) (tea.Model, tea.Cmd) {
	library := &m.browse.playlistList
	if target == tabAlbums {
		library = &m.browse.albumList
	}
	k := m.ui.keys
	if library.FilterState() == list.Filtering {
		if !isPrintableKeyPress(msg) && keyMatches(msg, k.Select) {
			if sel, ok := library.SelectedItem().(playlistItem); ok {
				return m.selectAndPlayPlaylist(sel)
			}
		}
		return m.updateLibraryList(library, msg)
	}
	if keyMatches(msg, k.PlayPause) {
		if sel, ok := library.SelectedItem().(playlistItem); ok {
			return m.openTrackPopup(sel)
		}
		return *m, nil
	}
	switch {
	case keyMatches(msg, k.Refresh):
		m.browse.playlistsLoading = true
		m.browse.albumsForbidden = false
		m.browse.playlistsErr = nil
		m.browse.playlistsRetryCount = 0
		return *m, m.loadPlaylistsCmd()
	case keyMatches(msg, k.Select):
		sel, ok := library.SelectedItem().(playlistItem)
		if !ok {
			return *m, nil
		}
		return m.selectAndPlayPlaylist(sel)
	}
	return m.updateLibraryList(library, msg)
}

func (m *model) updateLibraryList(library *list.Model, msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	prevURL := selectedImageURLFromList(*library)
	cmd := m.updateBrowseList(library, msg)
	nextURL := selectedImageURLFromList(*library)
	cmds := []tea.Cmd{cmd, m.scheduleNavDebounceCmd(), m.kittyOverlayCmd()}
	if nextURL != "" && nextURL != prevURL {
		cmds = append(cmds, m.loadImageCmd(nextURL, false))
	}
	return *m, tea.Batch(cmds...)
}

// routeModalKey dispatches a key to the open dialog; quit-first already ran in handleKey.
func (m model) routeModalKey(msg tea.KeyPressMsg, kind modalKind) (tea.Model, tea.Cmd) {
	k := m.ui.keys
	if kind == modalClientIDSetup {
		return m.handleClientIDSetupKey(msg)
	}
	if kind == modalAuthLogin {
		return m.handleAuthLoginKey(msg)
	}
	if kind == modalHelp {
		if keyMatches(msg, k.CloseModal) || keyMatches(msg, k.ToggleHelp) {
			m.ui.helpOpen = false
		}
		switch {
		case keyMatches(msg, k.QueueUp):
			// Reassign: scrollHelp has a value receiver, so discarding its
			// return silently threw the scrolled copy away.
			m = m.scrollHelp(-3)
		case keyMatches(msg, k.QueueDown):
			m = m.scrollHelp(3)
		}
		return m, m.kittyOverlayCmd()
	}
	if kind == modalTrackPopup {
		return m.handleTrackPopupKey(msg)
	}
	if kind == modalArtistChoice {
		return m.handleArtistChoiceKey(msg)
	}
	return m.handleSettingsKey(msg)
}

func (m model) isFiltering() bool {
	if m.ui.activeTab == tabSearch && m.browse.search.input.Focused() {
		return true
	}
	for _, l := range m.filterableLists() {
		if l.FilterState() == list.Filtering {
			return true
		}
	}
	return false
}

// Queue commands address the visible view: position 0 is the first shown entry.
func (m *model) handleQueueKey(msg tea.KeyPressMsg) tea.Cmd {
	k := m.ui.keys
	q := m.visibleQueue()
	if keyMatches(msg, k.QueueClear) {
		if !slices.ContainsFunc(q, func(e spotify.QueueItem) bool { return e.Queued }) {
			m.setPlaybackErr(errors.New("no queued tracks to clear"), false)
			return nil
		}
		return m.sendTUICommandOrRetry(librespot.TUICommand{Kind: librespot.TUICommandQueueClear})
	}
	if len(q) == 0 {
		return nil
	}

	cursor := min(m.transport.queueCursor, len(q)-1)
	switch {
	case keyMatches(msg, k.QueueUp):
		if cursor > 0 {
			m.transport.queueCursor = cursor - 1
		}
		return nil
	case keyMatches(msg, k.QueueDown):
		if cursor < len(q)-1 {
			m.transport.queueCursor = cursor + 1
		}
		return nil
	case keyMatches(msg, k.QueueJump):
		// Jump loads a track, so it must not fire mid-transition like next/prev.
		if m.transport.transition.Pending() {
			return nil
		}
		if q[cursor].Queued {
			m.beginQueueJumpTransition(false)
			return m.sendTUICommandOrRetry(librespot.TUICommand{Kind: librespot.TUICommandQueueJump, QueueIndex: cursor})
		}
		if uri := m.currentContextURI(); uri != "" {
			m.beginQueueJumpTransition(true)
			return m.sendTUICommandOrRetry(librespot.TUICommand{Kind: librespot.TUICommandPlayContextFromTrack, URI: uri, TrackID: q[cursor].ID})
		}
		m.beginQueueJumpTransition(false)
		return m.sendTUICommandOrRetry(librespot.TUICommand{Kind: librespot.TUICommandQueueJump, QueueIndex: cursor})
	case keyMatches(msg, k.QueueRemove):
		return m.sendTUICommandOrRetry(librespot.TUICommand{Kind: librespot.TUICommandQueueRemove, QueueIndex: cursor})
	case keyMatches(msg, k.QueueMoveUp):
		if cursor > 0 {
			if q[cursor].Queued != q[cursor-1].Queued {
				m.setPlaybackErr(errors.New("can't move across queue and context rows"), false)
				return nil
			}
			return m.sendTUICommandOrRetry(librespot.TUICommand{Kind: librespot.TUICommandQueueReorder, QueueIndex: cursor, QueueTargetIndex: cursor - 1})
		}
		return nil
	case keyMatches(msg, k.QueueMoveDown):
		if cursor < len(q)-1 {
			if q[cursor].Queued != q[cursor+1].Queued {
				m.setPlaybackErr(errors.New("can't move across queue and context rows"), false)
				return nil
			}
			return m.sendTUICommandOrRetry(librespot.TUICommand{Kind: librespot.TUICommandQueueReorder, QueueIndex: cursor, QueueTargetIndex: cursor + 1})
		}
		return nil
	default:
		return nil
	}
}

func (m *model) beginQueueJumpTransition(contextChange bool) {
	status := m.transport.status
	m.freezeSessionTrack(status)
	if status != nil {
		status.ProgressMS = 0
		status.DurationMS = 0
	}
	if contextChange && status != nil {
		m.transport.pendingContextFrom = golibrespot.NormalizeSpotifyId(status.TrackID)
		m.transport.pendingContextFromAt = time.Now()
	} else {
		m.transport.pendingContextFrom = ""
		m.transport.pendingContextFromAt = time.Time{}
	}
	m.transport.interpolationSyncAt = time.Time{}
	m.transport.interpolationProgressMS = 0
	m.beginTransportTransition()
}

// New filterable surfaces register their list here.
func (m *model) allFilterLists() []*list.Model {
	return []*list.Model{&m.browse.recentsList, &m.browse.playlistList, &m.browse.albumList, &m.browse.search.list, &m.ui.trackPopupList}
}

// Tab-scoping is load-bearing: an inactive tab's filter must not freeze the new tab's keys.
func (m *model) filterableLists() []*list.Model {
	if m.ui.trackPopupOpen {
		return []*list.Model{&m.ui.trackPopupList}
	}
	switch m.ui.activeTab {
	case tabRecents:
		return []*list.Model{&m.browse.recentsList}
	case tabPlaylists:
		return []*list.Model{&m.browse.playlistList}
	case tabAlbums:
		return []*list.Model{&m.browse.albumList}
	case tabSearch:
		return nil
	}
	return nil
}

// Snapshot of bubbles' shipping page-key defaults; reconciliation subtracts
// claimed keys from them.
var (
	defaultListNextPage = list.DefaultKeyMap().NextPage
	defaultListPrevPage = list.DefaultKeyMap().PrevPage
)

// Runs on every keypress — the capture flow replaces m.ui.keys wholesale —
// so bubbles dispatches nothing the app owns: its quit binding stays
// disabled and app-owned page keys unbound.
func (m *model) syncListKeyMaps() {
	claimed := make(map[string]struct{}, 64)
	for _, meta := range actionRegistry {
		for _, spec := range meta.bind(m.ui.keys).Keys() {
			claimed[canonicalKeySpec(spec)] = struct{}{}
		}
	}
	for _, l := range m.allFilterLists() {
		l.KeyMap.Filter = m.ui.keys.Filter
		l.DisableQuitKeybindings()
		l.KeyMap.NextPage = unclaimedListKeys(defaultListNextPage, claimed)
		l.KeyMap.PrevPage = unclaimedListKeys(defaultListPrevPage, claimed)
	}
}

func unclaimedListKeys(def key.Binding, claimed map[string]struct{}) key.Binding {
	var keep []string
	for _, spec := range def.Keys() {
		if _, ok := claimed[canonicalKeySpec(spec)]; !ok {
			keep = append(keep, spec)
		}
	}
	help := def.Help()
	return key.NewBinding(key.WithKeys(keep...), key.WithHelp(help.Key, help.Desc))
}

func (m model) matchGlobalPlaybackKey(msg tea.KeyPressMsg) playbackInputKind {
	k := m.ui.keys
	switch {
	case keyMatches(msg, k.VolUp):
		return playbackInputVolUp
	case keyMatches(msg, k.VolDown):
		return playbackInputVolDown
	default:
		return ""
	}
}

func (m model) handlePlaybackKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := m.ui.keys
	if cmd := m.handleQueueKey(msg); cmd != nil {
		return m, cmd
	}
	if keyMatches(msg, k.QueueClear) {
		return m, nil
	}
	if m.shouldBlockTransportInput(msg) {
		switch {
		case keyMatches(msg, k.PlayPause):
			m.enqueuePlaybackInput(playbackInputPlayPause)
		case keyMatches(msg, k.Next):
			m.enqueuePlaybackInput(playbackInputNext)
		case keyMatches(msg, k.Prev):
			m.enqueuePlaybackInput(playbackInputPrev)
		case keyMatches(msg, k.Shuffle):
			m.enqueuePlaybackInput(playbackInputShuffle)
		case keyMatches(msg, k.Loop):
			m.enqueuePlaybackInput(playbackInputLoop)
		}
		return m, nil
	}
	var action playbackInputKind
	switch {
	case keyMatches(msg, k.PlayPause):
		action = playbackInputPlayPause
	case keyMatches(msg, k.Next):
		action = playbackInputNext
	case keyMatches(msg, k.Prev):
		action = playbackInputPrev
	case keyMatches(msg, k.Shuffle):
		action = playbackInputShuffle
	case keyMatches(msg, k.Loop):
		action = playbackInputLoop
	case keyMatches(msg, k.VolUp):
		action = playbackInputVolUp
	case keyMatches(msg, k.VolDown):
		action = playbackInputVolDown
	case keyMatches(msg, k.SeekBack):
		action = playbackInputSeekBack
	case keyMatches(msg, k.SeekFwd):
		action = playbackInputSeekFwd
	default:
		return m, nil
	}
	m.enqueuePlaybackInput(action)
	return m, m.pumpInputExecutor()
}

type trackPopupItemsMsg struct {
	token int
	items []spotify.QueueItem
}

// newTrackPopupList uses shared chrome with readable status and pagination dots on dark themes.
func newTrackPopupList(s *themeStyles, termW, termH int) list.Model {
	_, listW, listH := popupModalSize(termW, termH)
	popup := list.New(nil, newTrackPopupDelegate(s), listW, listH)
	popup.SetShowTitle(false)
	popup.SetShowStatusBar(true)
	popup.SetFilteringEnabled(true)
	popup.SetShowFilter(true)
	popup.SetShowHelp(false)
	popup.FilterInput.Prompt = "/ "
	popup.SetStatusBarItemName("track", "tracks")
	popup.Styles.Filter.Focused.Prompt = lipgloss.NewStyle().Foreground(s.colorMutedBlue)
	popup.Styles.Filter.Blurred.Prompt = lipgloss.NewStyle().Foreground(s.colorMutedBlue)
	popup.Styles.StatusBar = lipgloss.NewStyle().Foreground(s.colorOffWhite).PaddingLeft(1)
	popup.Styles.ActivePaginationDot = lipgloss.NewStyle().Foreground(s.colorBlue).SetString(" •")
	popup.Styles.InactivePaginationDot = lipgloss.NewStyle().Foreground(s.colorDimBlue).SetString(" •")
	return popup
}

func (m model) openTrackPopup(sel playlistItem) (tea.Model, tea.Cmd) {
	m.ui.trackPopupOpen = true
	m.ui.trackPopupReqToken++
	m.ui.trackPopupWaitTicks = 0
	m.ui.trackPopupKind = sel.summary.Kind
	m.ui.trackPopupID = sel.summary.ID
	m.ui.trackPopupURI = sel.summary.URI
	m.ui.trackPopupName = sel.summary.Name
	m.ui.trackPopupItems = nil

	popup := newTrackPopupList(m.styles, m.ui.width, m.ui.height)
	m.ui.trackPopupList = popup
	m.ui.trackPopupWidth = m.ui.trackPopupList.Width() - 4

	if m.tuiCmdCh != nil && m.contextTracksCh != nil {
		select {
		case m.tuiCmdCh <- librespot.TUICommand{
			Kind:     librespot.TUICommandGetContextTracks,
			URI:      sel.summary.URI,
			ReqToken: m.ui.trackPopupReqToken,
			ResultCh: m.contextTracksCh,
		}:
		default:
			// Without a reply, a full backend queue would leave the popup on "Loading…" forever.
			m.ui.trackPopupOpen = false
			m.setPlaybackErr(errors.New("couldn't load tracks — player busy"), false)
		}
	} else {
		m.ui.trackPopupItems = []spotify.QueueItem{}
	}
	// Hide the cover at once with a pure delete.
	return m, m.kittyOverlayCmd()
}

func (m model) handleTrackPopupKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := m.ui.keys
	if m.ui.trackPopupList.FilterState() == list.Filtering {
		// Bubbles consumes the first esc/enter in search; close/play only see non-search keys.
		var cmd tea.Cmd
		m.ui.trackPopupList, cmd = m.ui.trackPopupList.Update(msg)
		return m, cmd
	}
	switch {
	case keyMatches(msg, k.CloseModal):
		m.ui.trackPopupOpen = false
		return m, m.kittyOverlayCmd()
	case keyMatches(msg, k.Quit):
		return m, nil
	case keyMatches(msg, k.QueueAdd):
		if selected, ok := m.ui.trackPopupList.SelectedItem().(trackItem); ok {
			item := selected.item
			if selected.hasOccurrence && selected.occurrence >= 0 && selected.occurrence < len(m.ui.trackPopupItems) {
				item = m.ui.trackPopupItems[selected.occurrence]
			}
			return m, m.queueTrack(item)
		}
		return m, nil
	case keyMatches(msg, k.Select):
		selection, selected, err := m.selectedTrackPopupOccurrence()
		if err != nil {
			m.ui.trackPopupOpen = false
			m.setPlaybackErr(err, false)
			return m, m.kittyOverlayCmd()
		}
		if !selected {
			return m, nil
		}
		m.ui.trackPopupOpen = false
		return m.playFromTrack(selection)
	}
	var cmd tea.Cmd
	m.ui.trackPopupList, cmd = m.ui.trackPopupList.Update(msg)
	return m, cmd
}

type trackPopupSelection struct {
	index         int
	id            string
	uid           string
	hasOccurrence bool
}

type trackPopupOccurrenceError struct{}

func (trackPopupOccurrenceError) Error() string {
	return "selected track occurrence is no longer available in this playlist"
}

func (m model) selectedTrackPopupOccurrence() (trackPopupSelection, bool, error) {
	selected, ok := m.ui.trackPopupList.SelectedItem().(trackItem)
	if !ok {
		return trackPopupSelection{}, false, nil
	}
	if selected.hasOccurrence {
		if selected.occurrence < 0 || selected.occurrence >= len(m.ui.trackPopupItems) ||
			m.ui.trackPopupItems[selected.occurrence].ID != selected.item.ID {
			return trackPopupSelection{}, true, trackPopupOccurrenceError{}
		}
		item := m.ui.trackPopupItems[selected.occurrence]
		if selected.item.UID != "" && item.UID != "" && item.UID != selected.item.UID {
			return trackPopupSelection{}, true, trackPopupOccurrenceError{}
		}
		uid := item.UID
		if uid == "" {
			uid = selected.item.UID
		}
		return trackPopupSelection{index: selected.occurrence, id: selected.item.ID, uid: uid, hasOccurrence: true}, true, nil
	}
	for i, item := range m.ui.trackPopupItems {
		if item.ID == selected.item.ID {
			return trackPopupSelection{index: i, id: selected.item.ID, uid: item.UID, hasOccurrence: false}, true, nil
		}
	}
	return trackPopupSelection{}, true, trackPopupOccurrenceError{}
}

func (m model) playFromTrack(selection trackPopupSelection) (tea.Model, tea.Cmd) {
	m.preparePlaybackTransition(tabPlayer)

	trackID := selection.id

	if m.tuiCmdCh != nil {
		seeds := make([]librespot.PlaybackStateQueueEntry, 0, len(m.ui.trackPopupItems))
		for _, item := range m.ui.trackPopupItems {
			if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.Name) == "" {
				continue
			}
			seeds = append(seeds, librespot.PlaybackStateQueueEntry{ID: item.ID, Name: item.Name, Artist: item.Artist, DurationMS: item.DurationMS, ImageURL: item.ImageURL})
		}
		cmd := librespot.TUICommand{
			Kind:               librespot.TUICommandPlayContextFromTrack,
			URI:                m.ui.trackPopupURI,
			TrackID:            trackID,
			HasTrackOccurrence: selection.hasOccurrence,
			TrackOccurrence:    selection.index,
			TrackUID:           selection.uid,
			ReqToken:           m.ui.trackPopupReqToken,
			Seed:               seeds,
		}
		return m, m.sendTUICommandOrRetry(cmd)
	}

	return m, nil
}

func (m model) selectAndPlayPlaylist(sel playlistItem) (tea.Model, tea.Cmd) {
	m.preparePlaybackTransition(tabPlayer)
	cmds := make([]tea.Cmd, 0, 2)
	if m.tuiCmdCh != nil {
		cmds = append(cmds, m.sendTUICommandOrRetry(librespot.TUICommand{
			Kind: librespot.TUICommandPlayContext,
			URI:  sel.summary.URI,
		}))
	}
	cmds = append(cmds, m.loadImageCmd(sel.summary.ImageURL, true))
	return m, tea.Batch(cmds...)
}

func (m *model) preparePlaybackTransition(targetTab tab) {
	m.ui.activeTab = targetTab
	m.setPlaybackErr(nil, false)
	m.freezeSessionTrack(m.transport.status)
	if m.transport.status != nil {
		if trackID := strings.TrimSpace(m.transport.status.TrackID); trackID != "" {
			m.transport.pendingContextFrom = golibrespot.NormalizeSpotifyId(trackID)
			m.transport.pendingContextFromAt = time.Now()
		}
		m.transport.status.ProgressMS = 0
		m.transport.status.DurationMS = 0
	}
	m.transport.queue = nil
	m.transport.queueHasMore = false
	m.transport.stableQueueLen = 0
	m.transport.interpolationSyncAt = time.Time{}
	m.transport.interpolationProgressMS = 0
	m.beginTransportTransition()
}
