package tui

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/list"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"

	"orpheus/internal/spotify"
)

// startupText is the single hold message for every startup-gated surface:
// attaching the session and loading the library are one connecting phase to
// the user, and three messages only made the hold look random.
const startupText = "connecting to Spotify..."

// stablePreview freezes the preview subject on the pre-filter selection
// while search is open: the filter cursor resets to the top and re-seats
// per keystroke, so a live preview would swap art (and in kitty retransmit)
// per keystroke. Unfiltered frames refresh the memory, filtering frames
// serve it; pointer-shared so every model copy agrees.
type stablePreview struct {
	mu          sync.Mutex
	playlist    playlistItem
	hasPlaylist bool
	album       playlistItem
	hasAlbum    bool
}

func (s *stablePreview) forPlaylists(filtering bool, live playlistItem, ok bool) (playlistItem, bool) {
	if s == nil {
		return live, ok
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !filtering {
		s.playlist, s.hasPlaylist = live, ok
		return live, ok
	}
	if !s.hasPlaylist {
		return live, ok
	}
	return s.playlist, true
}

func (s *stablePreview) forAlbums(filtering bool, live playlistItem, ok bool) (playlistItem, bool) {
	if s == nil {
		return live, ok
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !filtering {
		s.album, s.hasAlbum = live, ok
		return live, ok
	}
	if !s.hasAlbum {
		return live, ok
	}
	return s.album, true
}

// stablePlaylistSelection is the preview subject: the live cursor, except
// while the filter input is open, when it holds the pre-filter selection.
// Playback actions keep reading the live cursor; only display freezes.
func (m model) stablePlaylistSelection() (playlistItem, bool) {
	live, ok := m.selectedPlaylist()
	if m.styles == nil || m.styles.previewStable == nil {
		return live, ok
	}
	return m.styles.previewStable.forPlaylists(m.browse.playlistList.FilterState() == list.Filtering, live, ok)
}

func (m model) stableAlbumSelection() (playlistItem, bool) {
	live, ok := m.selectedAlbum()
	if m.styles == nil || m.styles.previewStable == nil {
		return live, ok
	}
	return m.styles.previewStable.forAlbums(m.browse.albumList.FilterState() == list.Filtering, live, ok)
}

func (m model) stableRecentSelection() (trackItem, bool) {
	if m.browse.recentsList.FilterState() == list.Filtering && m.browse.filterRestorable {
		items := m.browse.recentsList.Items()
		if m.browse.filterSavedIdx >= 0 && m.browse.filterSavedIdx < len(items) {
			item, ok := items[m.browse.filterSavedIdx].(trackItem)
			return item, ok
		}
	}
	item, ok := m.browse.recentsList.SelectedItem().(trackItem)
	return item, ok
}

// The single startup sync gate: everything lands together at the library
// settle, subject to the first pushed playback state (an idle backend
// releases on the grace deadline instead).
func (m model) startupPending() bool {
	switch {
	case m.transport.playerConnecting:
		return true
	case !m.browse.librarySettled:
		return true
	case m.transport.queueMetaPending && time.Now().Before(m.transport.queueMetaRevealEnd):
		return true
	case m.transport.status != nil || m.transport.statePushSeen:
		return false
	default:
		return m.transport.revealArmed && time.Now().Before(m.transport.revealGraceEnd)
	}
}

func (m model) playlistsTabView() string {
	layout := m.bodyLayout()
	if !layout.split {
		return m.playlistBrowserPanel(m.ui.width, layout.bodyH)
	}
	left := m.coverPreviewPanel(layout.leftW-1, layout.bodyH, layout.coverCols, layout.coverRows)
	divider := m.styles.verticalDivider(layout.bodyH)
	right := m.playlistBrowserPanel(layout.rightW, layout.bodyH)

	return lipgloss.JoinHorizontal(lipgloss.Top, left, divider, right)
}

func (m model) playlistBrowserPanel(w, h int) string {
	if m.startupPending() {
		return boundedPanel(w, h, m.styles.styleDimmed.Render(m.ui.spinner.View()+" "+startupText))
	}
	count := len(m.browse.playlistList.Items())
	label := m.styles.styleSectionLabel.Render("Playlists")
	countStr := m.styles.styleDimmed.Render(fmt.Sprintf("%d playlists", count))
	labelLine := label + "\n" + countStr + "\n" + m.styles.sectionDivider(w-1)

	var inner string
	if m.browse.playlistsErr != nil && len(m.browse.playlistList.Items()) == 0 {
		errStr := "failed to load: " + m.browse.playlistsErr.Error()
		rateHint := ""
		if hint, ok := spotify.RateLimitHint(m.browse.playlistsErr); ok {
			rateHint = "\n" + m.styles.styleDimmed.Render(hint)
		}
		inner = m.styles.styleError.Render(truncate(errStr, w-2)) + rateHint + "\n" + m.styles.styleDimmed.Render(m.ui.keys.Refresh.Help().Key+" to retry")
	} else if m.startupPending() || (m.browse.playlistsLoading && len(m.browse.playlistList.Items()) == 0) {
		// "No playlists yet" during load reads as data loss; keep spinning.
		inner = m.styles.styleDimmed.Render(m.ui.spinner.View() + " " + startupText)
	} else if len(m.browse.playlistList.Items()) == 0 {
		inner = m.styles.styleDimmed.Render("No playlists yet — press " + m.ui.keys.Refresh.Help().Key + " to refresh")
	} else {
		inner = m.browse.playlistList.View()
	}
	if m.browse.albumsForbidden {
		inner += "\n" + m.styles.styleDimmed.Render("saved albums unavailable: re-run 'orpheus auth login' (needs user-library-read)")
	}

	if m.bodyLayout().compact {
		if m.browse.playlistsErr != nil && len(m.browse.playlistList.Items()) == 0 {
			inner = m.styles.styleError.Render(truncate("failed to load — press "+m.ui.keys.Refresh.Help().Key+" to retry", w))
		}
		return boundedPanel(w, h, inner)
	}

	content := labelLine + "\n" + inner
	return boundedPanel(w, h, content)
}

func (m model) coverPreviewPanel(w, h, coverCols, coverRows int) string {
	label := m.styles.styleSectionLabel.Render("Preview")
	labelLine := label + "\n" + m.styles.sectionDivider(w)
	innerW := w - 2

	if m.startupPending() {
		content := labelLine
		return boundedPanel(w, h, content)
	}

	var coverStr string
	pl, plOk := m.stablePlaylistSelection()
	if plOk && pl.summary.ImageURL != "" {
		coverStr = m.coverOrPlaceholder(pl.summary.ImageURL, coverCols, coverRows)
	} else {
		coverStr = m.placeholderArt(coverCols, coverRows)
	}

	meta := ""
	if plOk {
		ownerLine := truncate("playlist by "+pl.summary.Owner, innerW)
		if pl.summary.Kind == spotify.ContextKindAlbum {
			ownerLine = truncate("album by "+pl.summary.Owner, innerW)
		}
		meta = "\n" +
			m.styles.stylePlaylistName.Render(truncate(pl.summary.Name, innerW)) + "\n" +
			m.styles.stylePlaylistOwner.Render(ownerLine)
	} else {
		meta = "\n" + m.styles.styleDimmed.Render("select an item")
	}

	content := labelLine + "\n" + coverStr + meta
	return boundedPanel(w, h, content)
}

func (m model) playbackScreenView() string {
	layout := m.bodyLayout()
	if !layout.split {
		return m.queuePanel(m.ui.width, layout.bodyH)
	}
	left := m.albumCoverPanel(layout.leftW-1, layout.bodyH, layout.coverCols, layout.coverRows)
	divider := m.styles.verticalDivider(layout.bodyH)
	right := m.queuePanel(layout.rightW, layout.bodyH)

	return lipgloss.JoinHorizontal(lipgloss.Top, left, divider, right)
}

func (m model) albumsTabView() string {
	layout := m.bodyLayout()
	if !layout.split {
		return m.albumBrowserPanel(m.ui.width, layout.bodyH)
	}
	left := m.albumPreviewPanel(layout.leftW-1, layout.bodyH, layout.coverCols, layout.coverRows)
	divider := m.styles.verticalDivider(layout.bodyH)
	right := m.albumBrowserPanel(layout.rightW, layout.bodyH)

	return lipgloss.JoinHorizontal(lipgloss.Top, left, divider, right)
}

func (m model) searchTabView() string {
	layout := m.bodyLayout()
	if !layout.split {
		return m.searchBrowserPanel(m.ui.width, layout.bodyH)
	}
	left := m.searchPreviewPanel(layout.leftW-1, layout.bodyH, layout.coverCols, layout.coverRows)
	divider := m.styles.verticalDivider(layout.bodyH)
	right := m.searchBrowserPanel(layout.rightW, layout.bodyH)
	return lipgloss.JoinHorizontal(lipgloss.Top, left, divider, right)
}

func (m model) recentsTabView() string {
	layout := m.bodyLayout()
	if !layout.split {
		w := m.ui.width
		if m.startupPending() {
			return boundedPanel(w, layout.bodyH, m.styles.styleDimmed.Render(m.ui.spinner.View()+" "+startupText))
		}
		if layout.compact {
			return boundedPanel(w, layout.bodyH, m.recentsListBody())
		}
		label := m.styles.styleSectionLabel.Render("Recents")
		count := m.recentsCountLabel()
		return boundedPanel(w, layout.bodyH, label+"\n"+count+"\n"+m.styles.sectionDivider(w-1)+"\n"+m.recentsListBody())
	}
	left := m.recentsPreviewPanel(layout.leftW-1, layout.bodyH, layout.coverCols, layout.coverRows)
	divider := m.styles.verticalDivider(layout.bodyH)
	w := layout.rightW
	if m.startupPending() {
		right := boundedPanel(w, layout.bodyH, m.recentsListBody())
		return lipgloss.JoinHorizontal(lipgloss.Top, left, divider, right)
	}
	label := m.styles.styleSectionLabel.Render("Recents")
	count := m.recentsCountLabel()
	inner := m.recentsListBody()
	if m.browse.recentsLoadErr != nil && !m.browse.recentsLoading {
		inner += "\n" + m.styles.styleDimmed.Render("Some Spotify sources could not be loaded; re-run 'orpheus auth login' to refresh permissions")
	}
	right := boundedPanel(w, layout.bodyH, label+"\n"+count+"\n"+m.styles.sectionDivider(w-1)+"\n"+inner)
	return lipgloss.JoinHorizontal(lipgloss.Top, left, divider, right)
}

func (m model) recentsListBody() string {
	if m.startupPending() {
		return m.styles.styleDimmed.Render(m.ui.spinner.View() + " " + startupText)
	}
	if len(m.browse.recentsList.Items()) == 0 {
		if m.browse.recentsLoading {
			return m.styles.styleDimmed.Render(m.ui.spinner.View() + " Loading recent tracks…")
		}
		return m.styles.styleDimmed.Render("No recent tracks")
	}
	return m.browse.recentsList.View()
}

func (m model) recentsCountLabel() string {
	count := len(m.browse.recentsList.Items())
	label := fmt.Sprintf("%d recent tracks", count)
	if count == maxRecentsTracks {
		label += " (max 100)"
	}
	if m.browse.recentsLoading {
		label += " • loading recent tracks…"
	} else if m.browse.recentsLoadErr != nil {
		label += " • some sources unavailable"
	}
	return m.styles.styleDimmed.Render(label)
}

func (m model) recentsPreviewPanel(w, h, coverCols, coverRows int) string {
	label := m.styles.styleSectionLabel.Render("Preview")
	content := label + "\n" + m.styles.sectionDivider(w)
	if m.startupPending() {
		return boundedPanel(w, h, content)
	}
	selected, ok := m.stableRecentSelection()
	if !ok {
		content += "\n" + m.placeholderArt(coverCols, coverRows) + "\n" + m.styles.styleDimmed.Render("your recent tracks")
	} else {
		cover := m.placeholderArt(coverCols, coverRows)
		if selected.item.ImageURL != "" {
			cover = m.coverOrPlaceholder(selected.item.ImageURL, coverCols, coverRows)
		}
		content += "\n" + cover + "\n" +
			m.styles.stylePlaylistName.Render(truncate(selected.item.Name, max(1, w-2))) + "\n" +
			m.styles.stylePlaylistOwner.Render(truncate(selected.item.Artist, max(1, w-2)))
		if album := strings.TrimSpace(selected.item.Album); album != "" {
			content += "\n" + m.styles.stylePlaylistOwner.Render(truncate(album, max(1, w-2)))
		}
	}
	return boundedPanel(w, h, content)
}

func (m model) searchBrowserPanel(w, h int) string {
	if m.startupPending() {
		return boundedPanel(w, h, m.styles.styleDimmed.Render(m.ui.spinner.View()+" "+startupText))
	}
	s := m.browse.search
	label := m.styles.styleSectionLabel.Render("Search")
	status := "type at least 2 characters"
	switch {
	case s.loading && len(s.list.Items()) > 0:
		status = "loading more…"
	case s.err != nil:
		status = "search failed — press " + m.ui.keys.Refresh.Help().Key + " to retry"
	case len(s.list.Items()) > 0 && s.hasMore:
		status = fmt.Sprintf("%d+ results", len(s.list.Items()))
	case len(s.list.Items()) > 0:
		status = fmt.Sprintf("%d results", len(s.list.Items()))
	case s.query != "" && !s.loading:
		status = "no results"
	}
	status = truncate(status, max(1, w-2))
	labelLine := label + "\n" + m.styles.styleDimmed.Render(status) + "\n" + m.styles.sectionDivider(w-1)
	inputLine := s.input.View()
	var inner string
	switch {
	case s.err != nil && len(s.list.Items()) == 0:
		inner = m.styles.styleError.Render(truncate(s.err.Error(), w-2))
	case len(s.list.Items()) == 0 && s.query == "":
		inner = ""
	case len(s.list.Items()) == 0 && !s.loading:
		inner = m.styles.styleDimmed.Render("No results for this search")
	case s.loading && len(s.list.Items()) == 0:
		inner = m.styles.styleDimmed.Render(m.ui.spinner.View() + " searching Spotify...")
	default:
		inner = s.list.View()
	}
	if m.bodyLayout().compact {
		content := inputLine + "\n" + inner
		if len(s.list.Items()) == 0 {
			content += "\n" + m.styles.styleDimmed.Render(status)
		}
		return boundedPanel(w, h, content)
	}
	return boundedPanel(w, h, labelLine+"\n"+inputLine+"\n\n"+inner)
}

func (m model) searchPreviewPanel(w, h, coverCols, coverRows int) string {
	labelLine := m.styles.styleSectionLabel.Render("Preview") + "\n" + m.styles.sectionDivider(w)
	if m.startupPending() {
		return boundedPanel(w, h, labelLine)
	}
	cover := m.placeholderArt(coverCols, coverRows)
	content := labelLine + "\n" + cover
	if selected, ok := m.browse.search.list.SelectedItem().(searchResultItem); ok {
		if selected.result.ImageURL != "" {
			cover = m.coverOrPlaceholder(selected.result.ImageURL, coverCols, coverRows)
		}
		lines := []string{labelLine, cover,
			m.styles.stylePlaylistName.Render(truncate(selected.result.Name, max(1, w-2)))}
		sub := strings.TrimSpace(selected.result.Owner)
		if selected.result.Kind == "album" && selected.result.TrackCount > 0 {
			sub += fmt.Sprintf(" • %d tracks", selected.result.TrackCount)
		}
		if selected.result.Kind == "artist" {
			sub = strings.Join(selected.result.Genres, ", ")
		}
		if sub != "" {
			lines = append(lines, m.styles.stylePlaylistOwner.Render(truncate(sub, max(1, w-2))))
		}
		if album := strings.TrimSpace(selected.result.AlbumName); selected.result.Kind == "track" && album != "" {
			lines = append(lines, m.styles.stylePlaylistOwner.Render(truncate(album, max(1, w-2))))
		}
		content = lipgloss.JoinVertical(lipgloss.Left, lines...)
	}
	return boundedPanel(w, h, content)
}

func (m model) albumBrowserPanel(w, h int) string {
	if m.startupPending() {
		return boundedPanel(w, h, m.styles.styleDimmed.Render(m.ui.spinner.View()+" "+startupText))
	}
	count := len(m.browse.albumList.Items())
	label := m.styles.styleSectionLabel.Render("Albums")
	countStr := m.styles.styleDimmed.Render(fmt.Sprintf("%d albums", count))
	labelLine := label + "\n" + countStr + "\n" + m.styles.sectionDivider(w-1)

	var inner string
	if m.browse.playlistsErr != nil && len(m.browse.albumList.Items()) == 0 {
		errStr := "failed to load: " + m.browse.playlistsErr.Error()
		rateHint := ""
		if hint, ok := spotify.RateLimitHint(m.browse.playlistsErr); ok {
			rateHint = "\n" + m.styles.styleDimmed.Render(hint)
		}
		inner = m.styles.styleError.Render(truncate(errStr, w-2)) + rateHint + "\n" + m.styles.styleDimmed.Render(m.ui.keys.Refresh.Help().Key+" to retry")
	} else if m.startupPending() || (m.browse.playlistsLoading && len(m.browse.albumList.Items()) == 0) {
		inner = m.styles.styleDimmed.Render(m.ui.spinner.View() + " " + startupText)
	} else if m.browse.albumsForbidden && len(m.browse.albumList.Items()) == 0 {
		inner = m.styles.styleDimmed.Render("saved albums unavailable — re-run 'orpheus auth login' (needs user-library-read)")
	} else if len(m.browse.albumList.Items()) == 0 {
		inner = m.styles.styleDimmed.Render("No saved albums yet — press " + m.ui.keys.Refresh.Help().Key + " to refresh")
	} else {
		inner = m.browse.albumList.View()
	}

	content := labelLine + "\n" + inner
	if m.bodyLayout().compact {
		if m.browse.playlistsErr != nil && len(m.browse.albumList.Items()) == 0 {
			inner = m.styles.styleError.Render(truncate("failed to load — press "+m.ui.keys.Refresh.Help().Key+" to retry", w))
		}
		return boundedPanel(w, h, inner)
	}
	return boundedPanel(w, h, content)
}

func (m model) albumPreviewPanel(w, h, coverCols, coverRows int) string {
	label := m.styles.styleSectionLabel.Render("Preview")
	labelLine := label + "\n" + m.styles.sectionDivider(w)
	innerW := w - 2

	if m.startupPending() {
		content := labelLine
		return boundedPanel(w, h, content)
	}

	var coverStr string
	al, alOk := m.stableAlbumSelection()
	if alOk && al.summary.ImageURL != "" {
		coverStr = m.coverOrPlaceholder(al.summary.ImageURL, coverCols, coverRows)
	} else {
		coverStr = m.placeholderArt(coverCols, coverRows)
	}

	meta := ""
	if alOk {
		meta = "\n" +
			m.styles.stylePlaylistName.Render(truncate(al.summary.Name, innerW)) + "\n" +
			m.styles.stylePlaylistOwner.Render(truncate("album by "+al.summary.Owner, innerW))
	} else {
		meta = "\n" + m.styles.styleDimmed.Render("select an album")
	}

	content := labelLine + "\n" + coverStr + meta
	return boundedPanel(w, h, content)
}

func (m model) albumCoverPanel(w, h, coverCols, coverRows int) string {
	label := m.styles.styleSectionLabel.Render("Now Playing")
	labelLine := label + "\n" + m.styles.sectionDivider(w-1)
	innerW := w - 2

	if m.startupPending() {
		content := labelLine
		return boundedPanel(w, h, content)
	}

	var coverStr string
	if m.transport.status != nil && m.transport.status.AlbumImageURL != "" {
		coverStr = m.coverOrPlaceholder(m.transport.status.AlbumImageURL, coverCols, coverRows)
	} else {
		coverStr = m.placeholderArt(coverCols, coverRows)
	}

	var meta string
	if m.transport.status != nil {
		trackName := m.transport.status.TrackName
		artistName := m.transport.status.ArtistName
		albumName := m.transport.status.AlbumName
		if trackName == "" {
			trackName = "Unknown track"
		}
		if artistName == "" {
			artistName = "-"
		}
		meta = "\n" +
			m.styles.styleTrackName.Render(truncate(trackName, innerW)) + "\n" +
			m.styles.styleArtistName.Render(truncate(artistName, innerW))
		if albumName != "" {
			meta += "\n" + m.styles.styleAlbumName.Render(truncate(albumName, innerW))
		}
	} else {
		meta = "\n" + m.styles.styleDimmed.Render("nothing playing")
	}

	content := labelLine + "\n" + coverStr + meta
	return boundedPanel(w, h, content)
}

func (m model) queuePanel(w, h int) string {
	if m.startupPending() {
		return boundedPanel(w, h, m.styles.styleDimmed.Render("  "+startupText))
	}
	label := m.styles.styleSectionLabel.Render("Up Next")
	divLine := m.styles.sectionDivider(w)

	grid := queueGridFor(w)
	colHeader := grid.header(m.styles)
	colDivider := m.styles.sectionDivider(w)

	compact := m.bodyLayout().compact
	headerLines := 4
	lines := []string{label, divLine, colHeader, colDivider}
	if compact {
		headerLines = 1
		lines = []string{fitCell(colHeader, w)}
	}

	displayQueue := m.visibleQueue()

	statusLines := 0
	if m.transport.status == nil {
		lines = append(lines, m.styles.styleDimmed.Render("  nothing playing"))
		statusLines = 1
	}

	if len(displayQueue) == 0 {
		if m.transport.status != nil {
			lines = append(lines, m.styles.styleDimmed.Render("  queue is empty"))
		}
	} else {
		maxRows := max(0, h-headerLines-statusLines)
		if (len(displayQueue) > maxRows || m.transport.queueHasMore) && maxRows > 1 {
			maxRows--
		}
		cursor := min(m.transport.queueCursor, len(displayQueue)-1)
		window, start := scrollRows(displayQueue, cursor, maxRows)
		for i, q := range window {
			qi := start + i
			row := grid.row(m.styles, w, qi+1, q.Name, q.Artist, q.DurationMS, qi == cursor)
			lines = append(lines, row)
		}

		stableVisibleQueueLen := m.transport.stableQueueLen
		if hidCurrent := len(m.transport.queue) > 0 && len(displayQueue) == len(m.transport.queue)-1; hidCurrent && stableVisibleQueueLen > 0 {
			stableVisibleQueueLen--
		}
		notVisible := max(0, max(stableVisibleQueueLen, len(displayQueue))-(start+len(window)))
		if (notVisible > 0 || m.transport.queueHasMore) && len(lines) < h {
			marker := "+ more"
			if notVisible > 0 && !m.transport.queueHasMore {
				marker = fmt.Sprintf("+ %d more", notVisible)
			}
			lines = append(lines, m.styles.styleDimmed.Render("  "+marker))
		}
	}

	content := lipgloss.JoinVertical(lipgloss.Left, lines...)
	return boundedPanel(w, h, content)
}

func boundedPanel(w, h int, content string) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	return lipgloss.NewStyle().Width(w).Height(h).MaxHeight(h).Render(content)
}

// Single artRect source: ANSI and kitty can never disagree; the protocol
// read rides the cache lock so render sites do not race on it.
func (m model) coverOrPlaceholder(url string, cols, rows int) string {
	rect := m.coverArt(cols, rows)
	if m.ui.imgs == nil {
		return m.placeholderArt(cols, rows)
	}
	if m.ui.imgs.protocolForRender() == imageProtocolKitty {
		if m.ui.imgs.hasKittyEncoding(url) {
			if rect.framed {
				return m.styles.coverFrameBox(cols, rows)
			}
			return m.blankArt(cols, rows)
		}
		return m.placeholderArt(cols, rows)
	}
	if s, ok := m.ui.imgs.cover(url, rect.cols, rect.rows, m.styles.colorProfile); ok {
		if s == "" {
			if rect.framed {
				return m.styles.coverFrameBox(cols, rows)
			}
			return m.blankArt(cols, rows)
		}
		if rect.framed {
			return m.styles.coverFrameBoxWith(s, cols, rows)
		}
		return s
	}
	return m.placeholderArt(cols, rows)
}

// Blank by design: the kitty image sits over these cells at the inset offset.
func (s *themeStyles) coverFrameBox(cols, rows int) string {
	return s.coverFrameBoxWith(strings.Repeat(" ", cols-2), cols, rows)
}

func (s *themeStyles) coverFrameBoxWith(art string, cols, rows int) string {
	border, _ := s.coverFrameBorder()
	// lipgloss v2 Width/Height are total block budgets: the cell dims
	// already include the border ring, so an exactly-sized render must
	// not be shrunk again (that re-wraps every art row).
	return lipgloss.NewStyle().
		Border(border).
		BorderForeground(s.colorBlue).
		Width(cols).
		Height(rows).
		Render(art)
}

func (m model) blankArt(cols, rows int) string {
	if cols <= 0 || rows <= 0 {
		return ""
	}
	line := strings.Repeat(" ", cols)
	var sb strings.Builder
	sb.WriteString(line)
	for i := 1; i < rows; i++ {
		sb.WriteByte('\n')
		sb.WriteString(line)
	}
	return sb.String()
}

// Must match the loaded cover's shell exactly or the border pops in and
// out around decode — the cover reads as moving.
func (m model) placeholderArt(cols, rows int) string {
	if cols <= 2 || rows <= 2 {
		return ""
	}
	if m.styles.coverFrameFits(cols, rows) {
		return m.styles.coverFrameBox(cols, rows)
	}
	return m.blankArt(cols, rows)
}

// Header and rows share the constants so the grid aligns.
type queueGrid struct {
	width   int
	lead    int
	idxW    int
	titleW  int
	artistW int
	durW    int
}

func queueGridFor(w int) queueGrid {
	g := queueGrid{width: w, lead: 1}
	if w <= 9 {
		g.titleW = max(1, w-g.lead)
		return g
	}
	if w >= 10 {
		g.idxW = 4
	}
	if w >= 19 {
		g.durW = 8
	}
	const titleFloor = 12
	used := func() int {
		n := g.lead
		if g.idxW > 0 {
			n += g.idxW + 1
		}
		if g.durW > 0 {
			n += g.durW + 1
		}
		if g.artistW > 0 {
			n += g.artistW + 2
		}
		return n
	}
	remaining := w - used()
	artistW := min(20, remaining*2/5)
	artistW = min(artistW, remaining-titleFloor-2)
	if artistW >= 8 {
		g.artistW = artistW
	}
	if w-used() < titleFloor && g.artistW > 0 {
		g.artistW = 0
	}
	if w-used() < titleFloor && g.durW > 0 {
		g.durW = 0
	}
	if w-used() < titleFloor && g.idxW > 0 {
		g.idxW = 0
	}
	g.titleW = max(1, w-used())
	return g
}

func (g queueGrid) header(s *themeStyles) string {
	var b strings.Builder
	b.WriteString(strings.Repeat(" ", g.lead))
	if g.idxW > 0 {
		b.WriteString(strings.Repeat(" ", g.idxW+1))
	}
	b.WriteString(s.styleQueueHeader.Render(padCell("Title", g.titleW)))
	if g.artistW > 0 {
		b.WriteString("  " + s.styleQueueHeader.Render(padCell("Artist", g.artistW)))
	}
	if g.durW > 0 {
		b.WriteString(" " + s.styleQueueHeader.Render(alignRight("Len", g.durW)))
	}
	return fitCell(b.String(), g.width)
}

// One style owns the whole padded row: nested styled fragments break
// background painting.
func (g queueGrid) row(s *themeStyles, w, num int, title, artist string, durMS int, selected bool) string {
	name := truncate(title, g.titleW)
	artist = truncate(artist, g.artistW)
	dur := ""
	if durMS > 0 {
		dur = fmtDuration(durMS)
	}

	var b strings.Builder
	// The marker swaps one lead space, so row widths never change; mono terminals need it.
	lead := strings.Repeat(" ", g.lead)
	mark := s.themeCursorGlyph()
	if s.colorProfile <= colorprofile.Ascii {
		mark = ">"
	}
	if selected && mark != "" {
		lead = mark + strings.Repeat(" ", max(0, g.lead-1))
	}
	b.WriteString(lead)
	if g.idxW > 0 {
		b.WriteString(alignRight(fmt.Sprintf("%d.", num), g.idxW))
		b.WriteString(" ")
	}
	b.WriteString(padCell(name, g.titleW))
	if g.artistW > 0 {
		b.WriteString("  ")
		b.WriteString(padCell(artist, g.artistW))
	}
	if g.durW > 0 {
		b.WriteString(" ")
		b.WriteString(alignRight(truncate(dur, g.durW), g.durW))
	}

	row := b.String()
	if pad := w - lipgloss.Width(row); pad > 0 {
		row += strings.Repeat(" ", pad)
	}
	row = fitCell(row, w)
	switch {
	case selected && w >= 40:
		return s.styleQueueSelected.Render(row)
	case selected:
		return s.styleQueueCursor.Render(row)
	default:
		return s.styleQueueTrack.Render(row)
	}
}
