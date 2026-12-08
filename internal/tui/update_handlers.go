package tui

import (
	"errors"
	"log/slog"
	"strings"
	"time"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"

	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

func (m model) handleWindowSizeMsg(msg tea.WindowSizeMsg) (tea.Model, tea.Cmd) {
	m.ui.width = msg.Width
	m.ui.height = msg.Height

	m.ui.imgs.invalidateCovers()

	if m.ui.helpOpen {
		m.ensureHelpViewport()
	}

	if m.ui.trackPopupOpen {
		_, listW, listH := popupModalSize(m.ui.width, m.ui.height)
		m.ui.trackPopupList.SetSize(listW, listH)
		m.ui.trackPopupWidth = listW - 4
		m.retruncateTrackPopupTitles()
	}

	return m, tea.Batch(
		m.loadVisiblePlaylistCoversCmd(),
		m.loadSelectedSearchCoverCmd(),
	)
}

func (m *model) syncBodySizes() {
	layout := m.bodyLayout()
	listInnerW := m.ui.width - 1
	listInnerH := layout.bodyH - 4
	searchListH := listInnerH - 2
	if layout.split {
		listInnerW = layout.rightW - 1
	}
	if layout.compact {
		listInnerH = layout.bodyH
		searchListH = layout.bodyH - 1
	}
	listInnerW = max(0, listInnerW)
	listInnerH = max(0, listInnerH)
	searchListH = max(0, searchListH)

	m.browse.playlistList.SetSize(listInnerW, listInnerH)
	m.browse.albumList.SetSize(listInnerW, listInnerH)
	m.browse.recentsList.SetSize(listInnerW, listInnerH)
	m.browse.search.list.SetSize(listInnerW, searchListH)
	m.browse.search.input.SetWidth(max(10, listInnerW-18))
	m.normalizeLibraryPagination()
}

func (m model) nextTickInterval() time.Duration {
	if m.transport.playerConnecting {
		return uiTickInterval
	}
	if m.transport.status != nil && m.transport.status.Playing {
		return uiTickInterval
	}
	if m.transport.transition.Pending() {
		return uiTickInterval
	}
	if m.modalKind() != modalNone {
		return uiTickInterval
	}
	if len(m.transport.inputQueue) > 0 {
		return uiTickInterval
	}
	if m.browse.playlistsLoading {
		return uiTickInterval
	}
	if m.transport.volDebouncePending >= 0 || m.transport.seekDebouncePending >= 0 {
		return uiTickInterval
	}
	if m.ui.startupCoverBoostTicks > 0 {
		return uiTickInterval
	}
	if len(m.ui.cover.imageRetryCount) > 0 || len(m.ui.cover.resolveInFlight) > 0 {
		return uiTickInterval
	}
	if m.ui.cover.queue != nil && m.ui.cover.queue.Len() > 0 {
		return uiTickInterval
	}
	if m.ui.imgs != nil {
		m.ui.imgs.mu.RLock()
		pending := len(m.ui.imgs.inflight) > 0
		m.ui.imgs.mu.RUnlock()
		if pending {
			return uiTickInterval
		}
	}
	return uiIdleTickInterval
}

func (m model) handleTickMsg() (tea.Model, tea.Cmd) {
	m.maybeClearTransportTransition(m.transport.status)
	m.interpolatePlaybackProgress(uiTickInterval)
	// Drive the list spinner from the app tick; it is already the clock.
	m.ui.spinner, _ = m.ui.spinner.Update(spinner.TickMsg{Time: time.Now(), ID: m.ui.spinner.ID()})
	popupTimeoutCmd := m.tickTrackPopupWait()
	inputCmd := m.pumpInputExecutor()
	var startupCoverCmd tea.Cmd
	if m.ui.startupCoverBoostTicks > 0 {
		m.ui.startupCoverBoostTicks--
		startupCoverCmd = m.drainCoverQueueCmd(coverQueueDrainBatch * 2)
	}

	m.ui.coverRefreshTick++
	m.ui.playerCoverRefreshTick++
	m.ui.libraryCoverRefreshTick++
	m.ui.libraryMetaRefreshTick++
	var coverCmd tea.Cmd
	var playerCoverCmd tea.Cmd
	var libraryCoverCmd tea.Cmd
	var metadataCmd tea.Cmd
	if m.ui.activeTab != tabPlayer && m.ui.coverRefreshTick >= coverRefreshEvery {
		m.ui.coverRefreshTick = 0
		coverCmd = m.loadVisiblePlaylistCoversCmd()
	}
	if m.ui.activeTab == tabPlayer && m.transport.status != nil {
		url := strings.TrimSpace(m.transport.status.AlbumImageURL)
		if url != "" && m.ui.imgs.shouldQueuePriorityLoad(url) {
			playerCoverCmd = m.loadImageCmd(url, true)
			m.ui.playerCoverRefreshTick = 0
		} else if m.ui.playerCoverRefreshTick >= playerCoverRefreshEvery {
			m.ui.playerCoverRefreshTick = 0
			playerCoverCmd = m.loadImageCmd(url, true)
		}
	}
	if m.ui.libraryCoverRefreshTick >= libraryCoverRefreshEvery {
		m.ui.libraryCoverRefreshTick = 0
		libraryCoverCmd = m.loadLibraryCoversCmd(libraryCoverRefreshBatch)
	}
	if m.ui.libraryMetaRefreshTick >= libraryMetaRefreshEvery {
		m.ui.libraryMetaRefreshTick = 0
		if m.hasMissingLibraryImageURLs() {
			metadataCmd = m.queueMissingLibraryImageResolvesCmd(libraryCoverRefreshBatch)
		}
	}

	cmds := make([]tea.Cmd, 0, 8)
	cmds = append(cmds, m.tickCmdWithInterval(m.nextTickInterval()), inputCmd, m.kittyOverlayCmd())
	if popupTimeoutCmd != nil {
		cmds = append(cmds, popupTimeoutCmd)
	}
	if startupCoverCmd != nil {
		cmds = append(cmds, startupCoverCmd)
	}
	if coverCmd != nil {
		cmds = append(cmds, coverCmd)
	}
	if playerCoverCmd != nil {
		cmds = append(cmds, playerCoverCmd)
	}
	if libraryCoverCmd != nil {
		cmds = append(cmds, libraryCoverCmd)
	}
	if metadataCmd != nil {
		cmds = append(cmds, metadataCmd)
	}
	return m, tea.Batch(cmds...)
}

func (m model) handlePlaylistsMsg(msg playlistsMsg) (tea.Model, tea.Cmd) {
	m.browse.playlistsLoading = false
	// Startup reveal gate resolves on the first load outcome, not on success.
	m.browse.librarySettled = true
	if msg.err != nil {
		m.browse.playlistsErr = msg.err
		slog.Error("fetch playlists failed", "error", msg.err)
		if spotify.IsTransientAPIError(msg.err) && !spotify.IsRateLimitError(msg.err) && m.browse.playlistsRetryCount < 2 {
			m.browse.playlistsRetryCount++
			m.browse.playlistsLoading = true
			return m, m.loadPlaylistsCmd()
		}
		return m, nil
	}
	m.browse.playlistsErr = nil
	m.browse.playlistsRetryCount = 0
	m.browse.albumsForbidden = msg.albumsForbidden

	prevPlaylistIndex := m.browse.playlistList.GlobalIndex()
	prevAlbumIndex := m.browse.albumList.GlobalIndex()

	plItems := make([]list.Item, 0, len(msg.items)+1)
	plItems = append(plItems, playlistItem{summary: spotify.PlaylistSummary{
		ID:       "liked-songs",
		Name:     "Liked Songs",
		URI:      "spotify:collection",
		Kind:     spotify.ContextKindLikedSongs,
		Owner:    "You",
		ImageURL: likedSongsImageURL,
	}})
	alItems := make([]list.Item, 0, len(msg.items))
	seenPl := make(map[string]struct{}, len(plItems))
	for _, item := range plItems {
		pl, ok := item.(playlistItem)
		if !ok {
			continue
		}
		if pl.summary.Kind == spotify.ContextKindLikedSongs {
			continue
		}
		seenPl[pl.summary.ID] = struct{}{}
	}
	seenAl := make(map[string]struct{}, len(alItems))
	for _, item := range alItems {
		pl, ok := item.(playlistItem)
		if !ok {
			continue
		}
		seenAl[pl.summary.ID] = struct{}{}
	}

	missingImageURLs := 0
	for _, pl := range msg.items {
		item := playlistItem{summary: pl}
		if pl.Kind == spotify.ContextKindAlbum {
			if _, exists := seenAl[pl.ID]; !exists {
				alItems = append(alItems, item)
				seenAl[pl.ID] = struct{}{}
			}
		} else {
			if _, exists := seenPl[pl.ID]; !exists {
				plItems = append(plItems, item)
				seenPl[pl.ID] = struct{}{}
			}
		}
	}

	for _, item := range plItems {
		pl, ok := item.(playlistItem)
		if ok && strings.TrimSpace(pl.summary.ImageURL) == "" {
			missingImageURLs++
		}
	}
	for _, item := range alItems {
		al, ok := item.(playlistItem)
		if ok && strings.TrimSpace(al.summary.ImageURL) == "" {
			missingImageURLs++
		}
	}

	if m.browse.playlistList.FilterState() == list.Unfiltered {
		m.browse.playlistList.SetItems(plItems)
		if len(plItems) > 0 {
			idx := min(max(prevPlaylistIndex, 0), len(plItems)-1)
			m.browse.playlistList.Select(idx)
		}
	}
	if m.browse.albumList.FilterState() == list.Unfiltered {
		m.browse.albumList.SetItems(alItems)
		if len(alItems) > 0 {
			idx := min(max(prevAlbumIndex, 0), len(alItems)-1)
			m.browse.albumList.Select(idx)
		}
	}
	playlistPreviewURL := selectedImageURLFromList(m.browse.playlistList)
	if playlistPreviewURL == "" && len(plItems) > 0 {
		if first, ok := plItems[0].(playlistItem); ok {
			playlistPreviewURL = strings.TrimSpace(first.summary.ImageURL)
		}
	}
	albumPreviewURL := selectedImageURLFromList(m.browse.albumList)
	if albumPreviewURL == "" && len(alItems) > 0 {
		if first, ok := alItems[0].(playlistItem); ok {
			albumPreviewURL = strings.TrimSpace(first.summary.ImageURL)
		}
	}

	slog.Info("library items loaded", "playlists", len(plItems), "albums", len(alItems), "missing_image_urls", missingImageURLs)
	recentsCmd := m.loadRecentsLibraryCmd()
	m.browse.recentsLoading = recentsCmd != nil
	refreshCmd := m.refreshRecentsList()
	return m, tea.Batch(
		refreshCmd,
		recentsCmd,
		m.loadImageCmd(playlistPreviewURL, true),
		m.loadImageCmd(albumPreviewURL, true),
		m.loadVisiblePlaylistCoversCmd(),
		m.loadLibraryCoversCmd(len(plItems)+len(alItems)),
		m.queueMissingLibraryImageResolvesCmd(missingImageURLs),
	)
}

func (m model) handleRecentsLibraryMsg(msg recentsLibraryMsg) (tea.Model, tea.Cmd) {
	m.browse.recentsLoading = false
	m.browse.recentsLoadErr = msg.err
	m.browse.apiRecentTracks = mergeRecentTracks(msg.recentTracks)
	cmd := m.refreshRecentsList()
	return m, tea.Batch(cmd, m.loadVisiblePlaylistCoversCmd(), m.loadImageCmd(selectedRecentImageURL(m.browse.recentsList), true))
}

func (m model) handleNavDebounceMsg(msg navDebounceMsg) (tea.Model, tea.Cmd) {
	if msg.token != m.ui.navToken {
		return m, nil
	}
	if m.ui.activeTab == tabPlayer {
		return m, nil
	}
	if m.ui.activeTab == tabSearch {
		m, more := m.loadMoreSearchIfNeeded()
		return m, tea.Batch(more, m.loadSelectedSearchCoverCmd(), m.drainCoverQueueCmd(coverQueueDrainBatch))
	}
	return m, tea.Batch(
		m.loadVisiblePlaylistCoversCmd(),
		m.drainCoverQueueCmd(coverQueueDrainBatch),
	)
}

func (m model) loadSelectedSearchCoverCmd() tea.Cmd {
	if m.ui.activeTab != tabSearch {
		return nil
	}
	return m.loadImageCmd(selectedSearchImageURL(m.browse.search.list), true)
}

func (m model) handleImageLoadedMsg(msg imageLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.url == "" {
		return m, nil
	}
	if msg.err == nil {
		if m.shouldForceKittyRedrawForLoadedURL(msg.url) {
			m.ui.imgs.forceKittyRedraw()
		}
		if m.transport.status != nil && strings.TrimSpace(m.transport.status.AlbumImageURL) == strings.TrimSpace(msg.url) {
			m.ui.cover.playerCoverFailStreak = 0
		}
		m.maybeRecoverKittyProtocol()
		m.ui.cover.clearRetry(msg.url)
		return m, m.kittyOverlayCmd()
	}
	if m.transport.status != nil && strings.TrimSpace(m.transport.status.AlbumImageURL) == strings.TrimSpace(msg.url) {
		m.ui.cover.playerCoverFailStreak++
		m.maybeFallbackFromKittyOnPlayerFailures(msg.url)
	}
	return m.handleImageLoadFailure(msg.url, msg.err)
}

// Shared retry ladder for single and batch image loads. A server penalty
// skips the ladder entirely: mark-and-park instead of retrying into it,
// and park the background sweep for the server's wait (priority loads
// keep flowing). shouldQueueLoad's fail cooldown paces re-evaluation.
func (m model) handleImageLoadFailure(url string, err error) (model, tea.Cmd) {
	if spotify.IsRateLimitError(err) {
		m.ui.imgs.markFailed(url)
		m.ui.cover.clearRetry(url)
		if wait, ok := spotify.RateLimitRetryAfter(err); ok {
			m.ui.cover.pauseSweep(min(wait, sweepPauseMax))
		} else {
			m.ui.cover.pauseSweep(time.Minute)
		}
		return m, nil
	}
	attempt := m.ui.cover.imageRetryCount[url] + 1
	if attempt > imageLoadRetryMax {
		m.ui.cover.clearRetry(url)
		m.ui.imgs.markFailed(url)
		slog.Warn("image load retries exhausted", "url", url, "error", err)
		if m.libraryHasImageURL(url) {
			return m, m.queueResolvesForImageURLCmd(url, libraryCoverRefreshBatch)
		}
		return m, nil
	}
	_, token := m.ui.cover.nextRetry(url)
	return m, m.imageRetryCmd(url, attempt, token)
}

func (m model) handleImageRetryMsg(msg imageRetryMsg) (tea.Model, tea.Cmd) {
	if msg.url == "" {
		return m, nil
	}
	if current := m.ui.cover.retryToken(msg.url); current != msg.token {
		return m, nil
	}
	if !m.needsImageURL(msg.url) {
		m.ui.cover.clearRetry(msg.url)
		return m, nil
	}
	return m, m.loadImageCmd(msg.url, false)
}

func (m model) handleCoverImageResolvedMsg(msg coverImageResolvedMsg) (tea.Model, tea.Cmd) {
	key := coverResolveKey(msg.kind, msg.id)
	delete(m.ui.cover.resolveInFlight, key)
	if msg.err != nil {
		if spotify.IsRateLimitError(msg.err) {
			if wait, ok := spotify.RateLimitRetryAfter(msg.err); ok {
				m.ui.cover.pauseSweep(min(wait, sweepPauseMax))
			} else {
				m.ui.cover.pauseSweep(time.Minute)
			}
		}
		slog.Warn("resolve context image URL failed", "kind", msg.kind, "id", msg.id, "error", msg.err)
		return m, nil
	}
	if strings.TrimSpace(msg.url) == "" {
		return m, nil
	}
	if !m.applyResolvedContextImageURL(msg.kind, msg.id, msg.url) {
		return m, nil
	}
	return m, m.loadImageCmd(msg.url, false)
}

func (m model) handleTUICmdRetryMsg(msg tuiCmdRetryMsg) (tea.Model, tea.Cmd) {
	if m.trySendTUICommand(msg.cmd) {
		return m, nil
	}
	if msg.left <= 1 {
		// The command never reached the player: surface it instead of returning stale.
		m.transport.playbackErr = errors.New("command could not be sent — player busy")
		m.transport.transition.Clear()
		if msg.cmd.Kind == librespot.TUICommandQueueJump || msg.cmd.Kind == librespot.TUICommandPlayContextFromTrack || msg.cmd.Kind == librespot.TUICommandPlayContext {
			m.transport.pendingContextFrom = ""
			m.transport.pendingContextFromAt = time.Time{}
		}
		return m, nil
	}
	return m, m.tuiCmdRetryCmd(msg.cmd, msg.left-1)
}

func (m model) handleVolDebounceMsg(msg volDebounceMsg) (tea.Model, tea.Cmd) {
	if msg.token != m.transport.volDebounceToken || m.transport.volDebouncePending < 0 {
		return m, nil
	}
	target := m.transport.volDebouncePending
	if m.tuiCmdCh != nil {
		select {
		case m.tuiCmdCh <- librespot.TUICommand{Kind: librespot.TUICommandSetVolume, Volume: target}:
			m.transport.volDebouncePending = -1
			m.transport.volSentTarget = target
			m.transport.volSentAt = time.Now()
		default:
			m.transport.volDebouncePending = target
			m.transport.volDebounceToken++
			return m, m.volDebounceCmd(m.transport.volDebounceToken)
		}
		return m, m.pumpInputExecutor()
	}
	return m, nil
}

func (m model) handleSeekDebounceMsg(msg seekDebounceMsg) (tea.Model, tea.Cmd) {
	if msg.token != m.transport.seekDebounceToken || m.transport.seekDebouncePending < 0 {
		return m, nil
	}
	target := m.clampSeekTarget(m.transport.seekDebouncePending)
	m.transport.seekDebouncePending = -1
	m.transport.seekSentTarget = target
	m.transport.seekSentAt = time.Now()
	if m.transport.status != nil {
		m.transport.status.ProgressMS = target
		m.resetInterpolationBaseline()
	}
	if m.tuiCmdCh != nil {
		select {
		case m.tuiCmdCh <- librespot.TUICommand{Kind: librespot.TUICommandSeek, Position: int64(target)}:
		default:
			m.transport.seekDebouncePending = target
			m.transport.seekDebounceToken++
			return m, m.seekDebounceCmd(m.transport.seekDebounceToken)
		}
		return m, m.pumpInputExecutor()
	}
	return m, nil
}

func (m model) handleFilterMatchesMsg(msg list.FilterMatchesMsg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	if m.ui.helpOpen {
		m.ensureHelpViewport()
	}

	if m.ui.trackPopupOpen {
		m.ui.trackPopupList, cmd = m.ui.trackPopupList.Update(msg)
		return m, cmd
	}
	switch m.ui.activeTab {
	case tabRecents:
		m.browse.recentsList, cmd = m.browse.recentsList.Update(msg)
	case tabPlaylists:
		m.browse.playlistList, cmd = m.browse.playlistList.Update(msg)
	case tabAlbums:
		m.browse.albumList, cmd = m.browse.albumList.Update(msg)
	}
	return m, cmd
}

func (m model) handleTrackPopupItemsMsg(msg trackPopupItemsMsg) (tea.Model, tea.Cmd) {
	if !m.ui.trackPopupOpen {
		return m, nil
	}
	if msg.token != m.ui.trackPopupReqToken {
		return m, nil
	}
	m.ui.trackPopupWaitTicks = 0
	m.ui.trackPopupItems = msg.items
	m.retruncateTrackPopupTitles()
	return m, nil
}

func (m *model) retruncateTrackPopupTitles() {
	maxTitleW := max(m.ui.trackPopupWidth-6, 10)
	items := make([]list.Item, 0, len(m.ui.trackPopupItems))
	for i, qi := range m.ui.trackPopupItems {
		qi.Name = truncate(qi.Name, maxTitleW)
		items = append(items, trackItem{item: qi, occurrence: i, hasOccurrence: true})
	}
	m.ui.trackPopupList.SetItems(items)
	// The first SetItems leaves TotalPages at 0, so re-run SetSize; otherwise the modal clamp cuts the dots.
	m.ui.trackPopupList.SetSize(m.ui.trackPopupList.Width(), m.ui.trackPopupList.Height())
}

// Close the popup when a pending load never gets a reply.
func (m *model) tickTrackPopupWait() tea.Cmd {
	if !m.ui.trackPopupOpen || m.ui.trackPopupItems != nil {
		return nil
	}
	m.ui.trackPopupWaitTicks++
	if m.ui.trackPopupWaitTicks < trackPopupLoadTimeoutTicks {
		return nil
	}
	m.ui.trackPopupOpen = false
	m.transport.playbackErr = errors.New("couldn't load tracks — timed out")
	return nil
}

func (m model) handleCoverImageURLsBatchResolvedMsg(msg coverImageURLsBatchResolvedMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	for _, r := range msg.results {
		key := coverResolveKey(r.kind, r.id)
		delete(m.ui.cover.resolveInFlight, key)
		if r.err != nil {
			if spotify.IsRateLimitError(r.err) {
				if wait, ok := spotify.RateLimitRetryAfter(r.err); ok {
					m.ui.cover.pauseSweep(min(wait, sweepPauseMax))
				} else {
					m.ui.cover.pauseSweep(time.Minute)
				}
			}
			continue
		}
		if strings.TrimSpace(r.url) == "" {
			continue
		}
		if !m.applyResolvedContextImageURL(r.kind, r.id, r.url) {
			continue
		}
		cmds = append(cmds, m.loadImageCmd(r.url, false))
	}
	if len(cmds) == 0 {
		return m, nil
	}
	return m, tea.Batch(cmds...)
}

func (m model) handleImagesBatchLoadedMsg(msg imagesBatchLoadedMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	for _, r := range msg.results {
		m.ui.imgs.finishLoad(r.url)
		if r.err != nil {
			var retryCmd tea.Cmd
			m, retryCmd = m.handleImageLoadFailure(r.url, r.err)
			if retryCmd != nil {
				cmds = append(cmds, retryCmd)
			}
			continue
		}
		m.ui.imgs.clearFailed(r.url)
		if m.shouldForceKittyRedrawForLoadedURL(r.url) {
			m.ui.imgs.forceKittyRedraw()
		}
	}
	if cmd := m.drainCoverQueueCmd(coverQueueDrainBatch); cmd != nil {
		cmds = append(cmds, cmd)
	}
	// Batch loads can also complete covers: restore art immediately.
	if cmd := m.kittyOverlayCmd(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if len(cmds) == 0 {
		return m, nil
	}
	return m, tea.Batch(cmds...)
}
