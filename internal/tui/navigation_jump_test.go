package tui

import (
	"errors"
	"strings"
	"testing"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"

	"orpheus/internal/config"
	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
)

func TestDirectTabReverseTabAndVimNavigation(t *testing.T) {
	m := NewLoaderModel()
	m.ui.width, m.ui.height = 100, 40
	m.browse.playlistList.SetItems(filterTestItems())
	m.browse.albumList.SetItems(filterTestItems())
	m.browse.recentsList.SetItems([]list.Item{
		trackItem{item: spotify.QueueItem{ID: "r1", Name: "R1"}},
		trackItem{item: spotify.QueueItem{ID: "r2", Name: "R2"}},
	})
	m.browse.search.list.SetItems([]list.Item{
		searchResultItem{result: spotify.SearchResultItem{ID: "s1", Name: "S1", Kind: "track"}},
		searchResultItem{result: spotify.SearchResultItem{ID: "s2", Name: "S2", Kind: "track"}},
	})
	m.transport.queue = []spotify.QueueItem{
		{ID: "q1", Name: "Q1", Queued: true},
		{ID: "q2", Name: "Q2", Queued: true},
	}
	m.syncBodySizes()

	// 1-5 direct tabs, including Search focus and blur on departure.
	for _, tc := range []struct {
		key         rune
		want        tab
		wantFocused bool
	}{
		{'3', tabRecents, false},
		{'4', tabSearch, true},
		{'5', tabPlayer, false},
		{'2', tabAlbums, false},
		{'1', tabPlaylists, false},
	} {
		if m.browse.search.input.Focused() {
			next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
			m = next.(model)
		}
		next, _ := m.Update(pressRune(tc.key))
		m = next.(model)
		if m.ui.activeTab != tc.want {
			t.Fatalf("key %q landed on %v, want %v", string(tc.key), m.ui.activeTab, tc.want)
		}
		if m.browse.search.input.Focused() != tc.wantFocused {
			t.Fatalf("tab %v search focus = %t, want %t", tc.want, m.browse.search.input.Focused(), tc.wantFocused)
		}
	}

	// Shift+Tab cycles backward across all 5 tabs, blurring Search when leaving it.
	for _, want := range []tab{tabPlayer, tabSearch, tabRecents, tabAlbums, tabPlaylists} {
		next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
		m = next.(model)
		if m.ui.activeTab != want {
			t.Fatalf("shift+tab landed on %v, want %v", m.ui.activeTab, want)
		}
		if want == tabSearch && !m.browse.search.input.Focused() {
			t.Fatal("shift+tab into Search did not focus input")
		}
		if want != tabSearch && m.browse.search.input.Focused() {
			t.Fatalf("shift+tab out of Search onto %v kept search input focused", want)
		}
	}

	// j/k move browse lists, Player queue, unfocused Search, and Artist Choice.
	next, _ := m.Update(pressRune('j'))
	m = next.(model)
	if m.browse.playlistList.Index() != 1 {
		t.Fatalf("playlist j moved index to %d, want 1", m.browse.playlistList.Index())
	}
	next, _ = m.Update(pressRune('k'))
	m = next.(model)
	if m.browse.playlistList.Index() != 0 {
		t.Fatalf("playlist k moved index to %d, want 0", m.browse.playlistList.Index())
	}

	next, _ = m.Update(pressRune('5'))
	m = next.(model)
	next, _ = m.Update(pressRune('j'))
	m = next.(model)
	if m.transport.queueCursor != 1 {
		t.Fatalf("player queue j moved cursor to %d, want 1", m.transport.queueCursor)
	}
	next, _ = m.Update(pressRune('k'))
	m = next.(model)
	if m.transport.queueCursor != 0 {
		t.Fatalf("player queue k moved cursor to %d, want 0", m.transport.queueCursor)
	}

	next, _ = m.Update(pressRune('4'))
	m = next.(model)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape}) // blur Search
	m = next.(model)
	next, _ = m.Update(pressRune('j'))
	m = next.(model)
	if m.browse.search.list.Index() != 1 {
		t.Fatalf("unfocused search j moved index to %d, want 1", m.browse.search.list.Index())
	}
	next, _ = m.Update(pressRune('k'))
	m = next.(model)
	if m.browse.search.list.Index() != 0 {
		t.Fatalf("unfocused search k moved index to %d, want 0", m.browse.search.list.Index())
	}

	next, _ = m.openArtistChoice(spotify.SearchResultItem{ID: "ar1", Name: "Artist", Kind: "artist"})
	m = next.(model)
	next, _ = m.Update(pressRune('j'))
	m = next.(model)
	if m.ui.artistChoiceCursor != 1 {
		t.Fatalf("artist choice j moved cursor to %d, want 1", m.ui.artistChoiceCursor)
	}
	next, _ = m.Update(pressRune('k'))
	m = next.(model)
	if m.ui.artistChoiceCursor != 0 {
		t.Fatalf("artist choice k moved cursor to %d, want 0", m.ui.artistChoiceCursor)
	}
}

func TestNavigationShortcutsStayIsolatedDuringTextInputAndFilters(t *testing.T) {
	m := NewLoaderModel()
	m.ui.width, m.ui.height = 100, 40
	m.browse.recentsList.SetItems([]list.Item{
		trackItem{item: spotify.QueueItem{ID: "r1", Name: "12345gjk"}},
	})
	m.syncBodySizes()

	// Focused Search input: typing 1-5, g, j, k inserts text, never jumps or switches tabs.
	m.ui.activeTab = tabSearch
	m.browse.search.input.Focus()
	for _, ch := range []rune{'1', '2', '3', '4', '5', 'g', 'j', 'k'} {
		next, _ := m.Update(pressRune(ch))
		m = next.(model)
	}
	if m.ui.activeTab != tabSearch || m.modalKind() != modalNone {
		t.Fatalf("search text input triggered navigation/modal: tab=%v modal=%v", m.ui.activeTab, m.modalKind())
	}
	if got := m.browse.search.input.Value(); got != "12345gjk" {
		t.Fatalf("search input value = %q, want 12345gjk", got)
	}

	// Filtering Recents: typing 1-5, g, j, k stays inside filter input.
	m.browse.search.input.Blur()
	m.ui.activeTab = tabRecents
	next, _ := m.Update(pressRune('/'))
	m = next.(model)
	for _, ch := range []rune{'1', '2', '3', '4', '5', 'g', 'j', 'k'} {
		next, _ = m.Update(pressRune(ch))
		m = next.(model)
	}
	if m.ui.activeTab != tabRecents || m.modalKind() != modalNone {
		t.Fatalf("recents filter input triggered navigation/modal: tab=%v modal=%v", m.ui.activeTab, m.modalKind())
	}
	if got := m.browse.recentsList.FilterValue(); got != "12345gjk" {
		t.Fatalf("recents filter value = %q, want 12345gjk", got)
	}
}

func TestCustomKeysConfigSupportsNewShortcutsAndConflicts(t *testing.T) {
	path := writeKeysFile(t, `{
		"tab_prev": "shift+tab",
		"tab_1": "f1",
		"jump_context": "G",
		"queue_up": ["up", "w"],
		"queue_down": ["down", "s"]
	}`)
	overrides := LoadKeys(path)
	km := newKeysFromConfig(overrides)
	if !keyMatches(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}, km.TabPrev) {
		t.Fatal("shift+tab did not match TabPrev")
	}
	if !keyMatches(tea.KeyPressMsg{Code: tea.KeyF1}, km.Tab1) {
		t.Fatal("f1 did not match rebound Tab1")
	}
	if !keyMatches(tea.KeyPressMsg{Code: 'G', Mod: tea.ModShift, Text: "G"}, km.JumpContext) {
		t.Fatal("G did not match rebound JumpContext")
	}
	// s collides with default Shuffle in newKeysFromConfig -> keyConflictActions catches it.
	conflicts := keyConflictActions(km)
	if !conflicts["queue_down"] || !conflicts["shuffle"] {
		t.Fatalf("expected queue_down/shuffle conflict, got %v", conflicts)
	}
	if len(keyConflictActions(newKeys())) != 0 {
		t.Fatalf("default keys must have zero conflicts, got %v", keyConflictActions(newKeys()))
	}
}

func TestContextJumpAcrossAllSurfacesAndStaleTokenDrop(t *testing.T) {
	t.Run("albums_search_recents_and_album_popup_chaining_never_touch_playback", func(t *testing.T) {
		m := NewLoaderModel()
		cmdCh := make(chan librespot.TUICommand, 8)
		ctxCh := make(chan librespot.ContextTracksResult, 4)
		m.tuiCmdCh = cmdCh
		m.contextTracksCh = ctxCh
		m.ui.width, m.ui.height = 100, 40

		m.browse.albumList.SetItems([]list.Item{
			playlistItem{summary: spotify.PlaylistSummary{
				ID: "alb1", Name: "Album One", URI: "spotify:album:alb1",
				Kind: spotify.ContextKindAlbum, Owner: "Artist One", OwnerID: "art1", ImageURL: "alb-art",
			}},
		})
		m.browse.albumList.Select(0)
		m.browse.recentsList.SetItems([]list.Item{
			trackItem{item: spotify.QueueItem{
				ID: "rec1", Name: "Recent Track", Artist: "Artist Two", Album: "Album Two",
				AlbumID: "alb2", ArtistID: "art2", ImageURL: "rec-art",
			}},
		})
		m.browse.recentsList.Select(0)
		m.browse.search.list.SetItems([]list.Item{
			searchResultItem{result: spotify.SearchResultItem{
				ID: "st1", Name: "Search Track", Kind: "track", Owner: "Artist Three",
				AlbumName: "Album Three", AlbumID: "alb3", ArtistID: "art3", ImageURL: "st-art",
			}},
			searchResultItem{result: spotify.SearchResultItem{
				ID: "sa1", Name: "Search Album", Kind: "album", Owner: "Artist Four",
				AlbumID: "sa1", ArtistID: "art4", ImageURL: "sa-art",
			}},
			searchResultItem{result: spotify.SearchResultItem{
				ID: "sar1", Name: "Search Artist", Kind: "artist", ArtistID: "sar1", ImageURL: "sar-art",
			}},
		})
		m.syncBodySizes()

		// Albums tab g -> opens ArtistChoice for owner artist.
		m.ui.activeTab = tabAlbums
		next, _ := m.Update(pressRune('g'))
		got := next.(model)
		if !got.ui.artistChoiceOpen || got.ui.artistChoiceResult.ID != "art1" || got.transport.transition.Pending() {
			t.Fatalf("albums g jump = (%t, %q, pending=%t)", got.ui.artistChoiceOpen, got.ui.artistChoiceResult.ID, got.transport.transition.Pending())
		}
		next, _ = got.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		got = next.(model)

		// Recents tab g -> opens album TrackPopup, then g inside album TrackPopup chains to ArtistChoice.
		got.ui.activeTab = tabRecents
		next, _ = got.Update(pressRune('g'))
		got = next.(model)
		if !got.ui.trackPopupOpen || got.ui.trackPopupURI != "spotify:album:alb2" {
			t.Fatalf("recents g jump opened (%t, %q), want spotify:album:alb2", got.ui.trackPopupOpen, got.ui.trackPopupURI)
		}
		ctxCmd := drainCmdCh(cmdCh)
		if ctxCmd == nil || ctxCmd.Kind != librespot.TUICommandGetContextTracks || ctxCmd.URI != "spotify:album:alb2" {
			t.Fatalf("expected TUICommandGetContextTracks for album, got %+v", ctxCmd)
		}
		got.ui.trackPopupItems = []spotify.QueueItem{
			{ID: "rec1", Name: "Recent Track", Artist: "Artist Two", AlbumID: "alb2", ArtistID: "art2", ImageURL: "rec-art"},
		}
		got.retruncateTrackPopupTitles()
		got.ui.trackPopupList.Select(0)
		next, _ = got.Update(pressRune('g'))
		got = next.(model)
		if got.ui.trackPopupOpen || !got.ui.artistChoiceOpen || got.ui.artistChoiceResult.ID != "art2" {
			t.Fatalf("album popup g chain = (popup=%t artist=%t id=%q)", got.ui.trackPopupOpen, got.ui.artistChoiceOpen, got.ui.artistChoiceResult.ID)
		}
		next, _ = got.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		got = next.(model)

		// Search unfocused track/album/artist g jumps.
		got.ui.activeTab = tabSearch
		got.browse.search.input.Blur()
		got.browse.search.list.Select(0)
		next, _ = got.Update(pressRune('g'))
		got = next.(model)
		if !got.ui.trackPopupOpen || got.ui.trackPopupURI != "spotify:album:alb3" {
			t.Fatalf("search track g jump failed: (%t, %q)", got.ui.trackPopupOpen, got.ui.trackPopupURI)
		}
		_ = drainCmdCh(cmdCh)
		next, _ = got.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		got = next.(model)

		got.browse.search.list.Select(1)
		next, _ = got.Update(pressRune('g'))
		got = next.(model)
		if !got.ui.artistChoiceOpen || got.ui.artistChoiceResult.ID != "art4" {
			t.Fatalf("search album g jump failed: (%t, %q)", got.ui.artistChoiceOpen, got.ui.artistChoiceResult.ID)
		}
		next, _ = got.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		got = next.(model)

		got.browse.search.list.Select(2)
		next, _ = got.Update(pressRune('g'))
		got = next.(model)
		if !got.ui.artistChoiceOpen || got.ui.artistChoiceResult.ID != "sar1" {
			t.Fatalf("search artist g jump failed: (%t, %q)", got.ui.artistChoiceOpen, got.ui.artistChoiceResult.ID)
		}
		if cmd := drainCmdCh(cmdCh); cmd != nil {
			t.Fatalf("browsing via g must never send playback command, got %+v", cmd)
		}
	})

	t.Run("player_tab_on_demand_lookup_and_stale_token_drop_and_missing_hint", func(t *testing.T) {
		lookups := 0
		catalog := fakeCatalog{
			trackContext: func(id string) (*spotify.ContextTargetInfo, error) {
				lookups++
				if id == "missing-track" {
					return &spotify.ContextTargetInfo{}, nil
				}
				return &spotify.ContextTargetInfo{
					AlbumID: "resolved-alb", AlbumName: "Resolved Album",
					ArtistID: "resolved-art", ArtistName: "Resolved Artist", ImageURL: "res-img",
				}, nil
			},
		}
		m := newModel(t.Context(), catalog, config.Config{DeviceName: "orpheus"}, make(chan librespot.TUICommand, 4), make(chan librespot.ContextTracksResult, 2), nil)
		m.ui.width, m.ui.height = 100, 40
		m.ui.activeTab = tabPlayer
		m.transport.status = &spotify.PlaybackStatus{TrackID: "track-no-ids", TrackName: "Track"}

		// Press g, execute lookup, but switch tab before reply arrives -> stale reply drops silently.
		next, cmd := m.Update(pressRune('g'))
		if cmd == nil {
			t.Fatal("expected on-demand GetTrackContext cmd when IDs are absent")
		}
		lookupMsg := cmd()
		if lookups != 1 {
			t.Fatalf("lookups = %d, want 1", lookups)
		}
		switched, _ := next.(model).Update(pressRune('3'))
		dropped, _ := switched.(model).Update(lookupMsg)
		if dropped.(model).modalKind() != modalNone || dropped.(model).ui.activeTab != tabRecents {
			t.Fatalf("stale contextJumpMsg opened modal or changed tab: modal=%v tab=%v", dropped.(model).modalKind(), dropped.(model).ui.activeTab)
		}

		// Now stay on Player tab and accept fresh reply -> opens album popup.
		m.ui.activeTab = tabPlayer
		next, cmd = m.Update(pressRune('g'))
		resMsg := cmd()
		opened, _ := next.(model).Update(resMsg)
		got := opened.(model)
		if !got.ui.trackPopupOpen || got.ui.trackPopupURI != "spotify:album:resolved-alb" {
			t.Fatalf("fresh lookup did not open album popup: (%t, %q)", got.ui.trackPopupOpen, got.ui.trackPopupURI)
		}

		// Close popup and test episode / missing ID hint.
		next, _ = got.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		got = next.(model)
		got.transport.status = &spotify.PlaybackStatus{TrackID: "spotify:episode:ep123", TrackName: "Podcast Ep"}
		next, cmd = got.Update(pressRune('g'))
		if cmd != nil {
			t.Fatal("episode URI must not trigger track lookup")
		}
		got = next.(model)
		if got.transport.playbackErr == nil || !strings.Contains(got.transport.playbackErr.Error(), "album/artist unavailable") {
			t.Fatalf("expected unavailable hint for episode, got %v", got.transport.playbackErr)
		}

		// Missing both IDs after lookup -> unavailable hint.
		got.setPlaybackErr(nil, false)
		got.transport.status = &spotify.PlaybackStatus{TrackID: "missing-track"}
		next, cmd = got.Update(pressRune('g'))
		if cmd == nil {
			t.Fatal("expected lookup cmd")
		}
		next, _ = next.(model).Update(cmd())
		got = next.(model)
		if got.transport.playbackErr == nil || !strings.Contains(got.transport.playbackErr.Error(), "album/artist unavailable") {
			t.Fatalf("expected unavailable hint for empty lookup, got %v", got.transport.playbackErr)
		}

		// Lookup error surfaces cleanly on shared error strip.
		got.setPlaybackErr(nil, false)
		errCatalog := fakeCatalog{
			trackContext: func(string) (*spotify.ContextTargetInfo, error) {
				return nil, errors.New("lookup failed")
			},
		}
		got.catalog = errCatalog
		got.catalogSource = newCatalogSource(errCatalog)
		next, cmd = got.Update(pressRune('g'))
		next, _ = next.(model).Update(cmd())
		got = next.(model)
		if got.transport.playbackErr == nil || !strings.Contains(got.transport.playbackErr.Error(), "lookup failed") {
			t.Fatalf("expected lookup error on playbackErr, got %v", got.transport.playbackErr)
		}

		// When no playing track is present, g falls back to selected queue row.
		got.setPlaybackErr(nil, false)
		got.transport.status = nil
		got.transport.queue = []spotify.QueueItem{
			{ID: "q-row", Name: "Queued Row", AlbumID: "q-alb", Album: "Queued Album", ArtistID: "q-art", Artist: "Queued Artist"},
		}
		got.transport.queueCursor = 0
		next, _ = got.Update(pressRune('g'))
		got = next.(model)
		if !got.ui.trackPopupOpen || got.ui.trackPopupURI != "spotify:album:q-alb" {
			t.Fatalf("player queue row fallback g failed: (%t, %q)", got.ui.trackPopupOpen, got.ui.trackPopupURI)
		}
	})
}
