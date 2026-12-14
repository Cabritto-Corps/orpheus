package tui

import (
	"errors"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"orpheus/internal/spotify"
)

var errAlbumsForbidden = errors.New("saved albums unavailable — run 'orpheus auth login'")

type activeError struct {
	err        error
	allowRetry bool
}

func (m *model) activeErrorBanner() activeError {
	if m.transport.playbackErr != nil {
		return activeError{err: m.transport.playbackErr}
	}
	switch m.ui.activeTab {
	case tabPlaylists:
		return activeError{err: m.browse.playlistsErr, allowRetry: true}
	case tabAlbums:
		if m.browse.playlistsErr != nil {
			return activeError{err: m.browse.playlistsErr, allowRetry: true}
		}
		if m.browse.albumsForbidden {
			return activeError{err: errAlbumsForbidden}
		}
	case tabRecents:
		if !m.browse.recentsLoading {
			return activeError{err: m.browse.recentsLoadErr, allowRetry: true}
		}
	case tabSearch:
		return activeError{err: m.browse.search.err, allowRetry: true}
	}
	return activeError{}
}

func (m *model) hasActiveErrorStrip() bool {
	return m.activeErrorBanner().err != nil
}

func formatErrorStrip(err error, allowRetry bool, m model) string {
	errPart, hintPart := formatErrorParts(err, allowRetry, m)
	return errPart + hintPart
}

func formatErrorParts(err error, allowRetry bool, m model) (errPart, hintPart string) {
	if err == nil || m.ui.width <= 0 {
		return "", ""
	}
	if hint, ok := spotify.RateLimitHint(err); ok {
		if wait, hasWait := spotify.RateLimitRetryAfter(err); hasWait && wait < time.Minute {
			errPart = "! rate limited — " + hint
		} else {
			errPart = "! " + hint
			allowRetry = false
		}
	} else {
		diagnosis := spotify.DiagnoseError(err)
		if cause := shortDiagnosis(diagnosis.Category); cause != "" && diagnosis.NextStep != "" {
			errPart = "! " + cause
			if diagnosis.Category != "auth-error" && diagnosis.Category != "media-restricted" && diagnosis.Category != "unsupported-format" {
				errPart += " — " + diagnosis.NextStep
			}
		} else {
			errPart = "! " + strings.Join(strings.Fields(err.Error()), " ")
		}
	}
	if m.ui.width >= 48 {
		dismiss := " · " + m.ui.keys.CloseModal.Help().Key + " dismiss"
		if allowRetry {
			hintPart = " · " + m.ui.keys.Refresh.Help().Key + " retry" + dismiss
		} else {
			hintPart = dismiss
		}
	}
	errW := lipgloss.Width(errPart)
	if errW >= m.ui.width || hintPart == "" {
		return fitCell(errPart, m.ui.width), ""
	}
	if errW+lipgloss.Width(hintPart) <= m.ui.width {
		return errPart, hintPart
	}
	return errPart, fitCell(hintPart, m.ui.width-errW)
}

func shortDiagnosis(category string) string {
	switch category {
	case "auth-error":
		return "Spotify: run 'orpheus auth login'"
	case "media-restricted":
		return "Track unavailable for account/region"
	case "unsupported-format":
		return "Track has no supported audio format"
	case "rate-limit":
		return "rate limited"
	case "forbidden":
		return "Spotify denied this request"
	case "scope-error":
		return "Spotify permission is missing"
	case "device-restricted":
		return "device is restricted"
	case "no-active-device":
		return "no active Spotify device"
	case "timeout":
		return "request timed out"
	case "spotify-server-error":
		return "Spotify is temporarily unavailable"
	case "transient-api-error":
		return "Spotify request failed"
	default:
		return ""
	}
}

func (m *model) setPlaybackErr(err error, terminal bool) {
	if err == nil {
		m.transport.playbackErr = nil
		m.transport.playbackErrTerminal = false
		return
	}
	if !terminal && m.transport.playbackErr != nil && m.transport.playbackErrTerminal {
		return
	}
	m.transport.playbackErr = err
	m.transport.playbackErrTerminal = terminal
}

func (m *model) dismissActiveError() {
	if m.transport.playbackErr != nil {
		m.setPlaybackErr(nil, false)
		return
	}
	switch m.ui.activeTab {
	case tabPlaylists:
		m.browse.playlistsErr = nil
	case tabAlbums:
		if m.browse.playlistsErr != nil {
			m.browse.playlistsErr = nil
		} else {
			m.browse.albumsForbidden = false
		}
	case tabRecents:
		m.browse.recentsLoadErr = nil
	case tabSearch:
		m.browse.search.err = nil
	}
}

func (m model) errorStripView() string {
	active := m.activeErrorBanner()
	if active.err == nil {
		return ""
	}
	errPart, hintPart := formatErrorParts(active.err, active.allowRetry, m)
	line := m.styles.styleError.Render(errPart)
	if hintPart != "" {
		line += m.styles.styleDimmed.Render(hintPart)
	}
	return lipgloss.NewStyle().Width(m.ui.width).MaxWidth(m.ui.width).Render(line)
}
