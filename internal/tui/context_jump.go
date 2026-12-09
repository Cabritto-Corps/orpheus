package tui

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"orpheus/internal/spotify"
)

var orderedTabs = []tab{tabPlaylists, tabAlbums, tabRecents, tabSearch, tabPlayer}

func nextTab(current tab, delta int) tab {
	idx := slices.Index(orderedTabs, current)
	if idx < 0 {
		idx = 0
	}
	return orderedTabs[(idx+delta+len(orderedTabs))%len(orderedTabs)]
}

func (m model) switchToTab(target tab) (tea.Model, tea.Cmd) {
	previousTab := m.ui.activeTab
	m.ui.activeTab = target
	m.ui.contextJumpReqToken++
	var focusCmd tea.Cmd
	if target == tabSearch {
		focusCmd = m.browse.search.input.Focus()
	} else if previousTab == tabSearch {
		m.browse.search.input.Blur()
	}
	m.resetLibraryFilterOnEntry()
	m.normalizeLibraryPagination()
	var recentsCmd tea.Cmd
	if previousTab != tabRecents && target == tabRecents {
		recentsCmd = m.focusCurrentRecentOnEntry()
	}
	m.ui.coverRefreshTick = 0
	return m, tea.Batch(
		focusCmd,
		recentsCmd,
		m.loadVisiblePlaylistCoversCmd(),
		m.loadSelectedSearchCoverCmd(),
		m.kittyOverlayCmd(),
	)
}

type contextJumpMsg struct {
	token            int
	expectedTab      tab
	expectedModal    modalKind
	expectedPopupURI string
	preferArtist     bool
	fallbackName     string
	fallbackArtist   string
	fallbackImageURL string
	info             *spotify.ContextTargetInfo
	err              error
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func isNonMusicURI(uriOrID string) bool {
	s := strings.ToLower(strings.TrimSpace(uriOrID))
	return strings.HasPrefix(s, "spotify:episode:") || strings.HasPrefix(s, "spotify:show:") || strings.HasPrefix(s, "spotify:local:")
}

func (m model) jumpToContext() (tea.Model, tea.Cmd) {
	if m.ui.trackPopupOpen {
		return m.jumpFromTrackPopup()
	}
	switch m.ui.activeTab {
	case tabAlbums:
		sel, ok := m.browse.albumList.SelectedItem().(playlistItem)
		if !ok {
			return m, nil
		}
		return m.jumpToAlbumArtist(sel.summary.ID, sel.summary.OwnerID, sel.summary.Owner, sel.summary.ImageURL)
	case tabSearch:
		item, ok := m.browse.search.list.SelectedItem().(searchResultItem)
		if !ok {
			return m, nil
		}
		switch item.result.Kind {
		case "artist":
			return m.openArtistModal(item.result.ID, item.result.Name, item.result.ImageURL)
		case "album":
			return m.jumpToAlbumArtist(item.result.ID, item.result.ArtistID, item.result.Owner, item.result.ImageURL)
		case "track":
			return m.jumpFromTrackMeta(item.result.ID, item.result.AlbumID, item.result.AlbumName, item.result.ArtistID, item.result.Owner, item.result.ImageURL)
		default:
			m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
			return m, nil
		}
	case tabRecents:
		selected, ok := m.browse.recentsList.SelectedItem().(trackItem)
		if !ok {
			return m, nil
		}
		return m.jumpFromTrackMeta(selected.item.ID, selected.item.AlbumID, selected.item.Album, selected.item.ArtistID, selected.item.Artist, selected.item.ImageURL)
	case tabPlayer:
		if st := m.transport.status; st != nil && strings.TrimSpace(st.TrackID) != "" {
			return m.jumpFromTrackMeta(st.TrackID, st.AlbumID, st.AlbumName, st.ArtistID, st.ArtistName, st.AlbumImageURL)
		}
		if q := m.visibleQueue(); len(q) > 0 {
			row := q[min(m.transport.queueCursor, len(q)-1)]
			return m.jumpFromTrackMeta(row.ID, row.AlbumID, row.Album, row.ArtistID, row.Artist, row.ImageURL)
		}
		m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
		return m, nil
	case tabPlaylists:
		if sel, ok := m.browse.playlistList.SelectedItem().(playlistItem); ok && sel.summary.Kind == spotify.ContextKindAlbum {
			return m.jumpToAlbumArtist(sel.summary.ID, sel.summary.OwnerID, sel.summary.Owner, sel.summary.ImageURL)
		}
		m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
		return m, nil
	default:
		return m, nil
	}
}

func (m model) jumpFromTrackPopup() (tea.Model, tea.Cmd) {
	selected, ok := m.ui.trackPopupList.SelectedItem().(trackItem)
	if !ok {
		return m, nil
	}
	item := selected.item
	if selected.hasOccurrence && selected.occurrence >= 0 && selected.occurrence < len(m.ui.trackPopupItems) {
		item = m.ui.trackPopupItems[selected.occurrence]
	}
	popupURI := strings.TrimSpace(m.ui.trackPopupURI)
	if strings.HasPrefix(popupURI, "spotify:album:") {
		albumID := strings.TrimPrefix(popupURI, "spotify:album:")
		if item.AlbumID == "" || strings.TrimSpace(item.AlbumID) == albumID {
			if artistID := strings.TrimSpace(item.ArtistID); artistID != "" {
				return m.openArtistModal(artistID, firstNonEmpty(item.Artist, artistID), item.ImageURL)
			}
			if !isNonMusicURI(item.ID) {
				if trackID := recentIdentity(item.ID); trackID != "" {
					if catalog := m.resolveCatalog(); catalog != nil {
						return m.startContextJumpLookup(true, trackID, "", item.Album, item.Artist, item.ImageURL, catalog)
					}
				}
			}
			if albumID != "" {
				if catalog := m.resolveCatalog(); catalog != nil {
					return m.startContextJumpLookup(true, "", albumID, m.ui.trackPopupName, item.Artist, item.ImageURL, catalog)
				}
			}
			m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
			return m, nil
		}
	}
	return m.jumpFromTrackMeta(item.ID, item.AlbumID, item.Album, item.ArtistID, item.Artist, item.ImageURL)
}

func (m model) jumpToAlbumArtist(albumID, artistID, artistName, imageURL string) (tea.Model, tea.Cmd) {
	if artistID = strings.TrimSpace(artistID); artistID != "" {
		return m.openArtistModal(artistID, firstNonEmpty(artistName, artistID), imageURL)
	}
	if albumID = recentIdentity(albumID); albumID != "" {
		if catalog := m.resolveCatalog(); catalog != nil {
			return m.startContextJumpLookup(true, "", albumID, "", artistName, imageURL, catalog)
		}
	}
	m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
	return m, nil
}

func (m model) jumpFromTrackMeta(trackURIOrID, albumID, albumName, artistID, artistName, imageURL string) (tea.Model, tea.Cmd) {
	albumID = strings.TrimSpace(albumID)
	artistID = strings.TrimSpace(artistID)
	if albumID != "" {
		return m.openAlbumModal(albumID, albumName, artistID, artistName, imageURL)
	}
	if artistID != "" {
		return m.openArtistModal(artistID, firstNonEmpty(artistName, artistID), imageURL)
	}
	if isNonMusicURI(trackURIOrID) {
		m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
		return m, nil
	}
	if trackID := recentIdentity(trackURIOrID); trackID != "" {
		if catalog := m.resolveCatalog(); catalog != nil {
			return m.startContextJumpLookup(false, trackID, "", albumName, artistName, imageURL, catalog)
		}
	}
	m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
	return m, nil
}

func (m model) openAlbumModal(albumID, albumName, artistID, artistName, imageURL string) (tea.Model, tea.Cmd) {
	albumID = recentIdentity(albumID)
	if albumID == "" {
		m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
		return m, nil
	}
	return m.openTrackPopup(playlistItem{summary: spotify.PlaylistSummary{
		ID:       albumID,
		Name:     firstNonEmpty(albumName, "Album"),
		URI:      "spotify:album:" + albumID,
		Kind:     spotify.ContextKindAlbum,
		Owner:    strings.TrimSpace(artistName),
		OwnerID:  strings.TrimSpace(artistID),
		ImageURL: strings.TrimSpace(imageURL),
	}})
}

func (m model) openArtistModal(artistID, artistName, imageURL string) (tea.Model, tea.Cmd) {
	artistID = recentIdentity(artistID)
	if artistID == "" {
		m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
		return m, nil
	}
	m.ui.trackPopupOpen = false
	return m.openArtistChoice(spotify.SearchResultItem{
		ID:       artistID,
		ArtistID: artistID,
		Name:     firstNonEmpty(artistName, artistID),
		URI:      "spotify:artist:" + artistID,
		Kind:     "artist",
		ImageURL: strings.TrimSpace(imageURL),
	})
}

func (m model) startContextJumpLookup(preferArtist bool, trackID, albumID, fallbackName, fallbackArtist, fallbackImageURL string, catalog spotify.PlaylistCatalog) (tea.Model, tea.Cmd) {
	m.ui.contextJumpReqToken++
	token := m.ui.contextJumpReqToken
	expectedTab := m.ui.activeTab
	expectedModal := m.modalKind()
	expectedPopupURI := m.ui.trackPopupURI
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, catalogRequestTimeout)
		defer cancel()
		var info *spotify.ContextTargetInfo
		var err error
		if trackID != "" {
			info, err = catalog.GetTrackContext(ctx, trackID)
		} else {
			info, err = catalog.GetAlbumContext(ctx, albumID)
		}
		return contextJumpMsg{
			token:            token,
			expectedTab:      expectedTab,
			expectedModal:    expectedModal,
			expectedPopupURI: expectedPopupURI,
			preferArtist:     preferArtist,
			fallbackName:     fallbackName,
			fallbackArtist:   fallbackArtist,
			fallbackImageURL: fallbackImageURL,
			info:             info,
			err:              err,
		}
	}
}

func (m model) handleContextJumpMsg(msg contextJumpMsg) (tea.Model, tea.Cmd) {
	if msg.token != m.ui.contextJumpReqToken || m.modalKind() != msg.expectedModal || m.ui.activeTab != msg.expectedTab {
		return m, nil
	}
	if msg.expectedModal == modalTrackPopup && m.ui.trackPopupURI != msg.expectedPopupURI {
		return m, nil
	}
	if msg.err != nil {
		if statusErr, ok := errors.AsType[*spotify.HTTPStatusError](msg.err); ok && statusErr.StatusCode == http.StatusNotFound {
			m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
			return m, nil
		}
		m.setPlaybackErr(msg.err, false)
		return m, nil
	}
	if msg.info == nil {
		m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
		return m, nil
	}
	if msg.preferArtist {
		if artistID := strings.TrimSpace(msg.info.ArtistID); artistID != "" {
			return m.openArtistModal(artistID, firstNonEmpty(msg.info.ArtistName, msg.fallbackArtist, artistID), firstNonEmpty(msg.info.ImageURL, msg.fallbackImageURL))
		}
		m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
		return m, nil
	}
	if albumID := strings.TrimSpace(msg.info.AlbumID); albumID != "" {
		return m.openAlbumModal(albumID, firstNonEmpty(msg.info.AlbumName, msg.fallbackName), msg.info.ArtistID, firstNonEmpty(msg.info.ArtistName, msg.fallbackArtist), firstNonEmpty(msg.info.ImageURL, msg.fallbackImageURL))
	}
	if artistID := strings.TrimSpace(msg.info.ArtistID); artistID != "" {
		return m.openArtistModal(artistID, firstNonEmpty(msg.info.ArtistName, msg.fallbackArtist, artistID), firstNonEmpty(msg.info.ImageURL, msg.fallbackImageURL))
	}
	m.setPlaybackErr(errors.New("album/artist unavailable for this item"), false)
	return m, nil
}
