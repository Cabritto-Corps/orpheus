package tui

import (
	"strings"
	"unicode"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/atotto/clipboard"

	"orpheus/internal/config"
)

const spotifyDashboardURL = "https://developer.spotify.com/dashboard"
const spotifySetupTutorialURL = "https://github.com/Cabritto-Corps/orpheus/blob/main/tutorial.md"

type clientIDRedirectCopyMsg struct {
	uri string
	err error
}

func (m model) handleClientIDSetupKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.Code == tea.KeyEscape || (!m.ui.clientIDEditing || !isPrintableKeyPress(msg)) && keyMatches(msg, m.ui.keys.CloseModal) {
		if m.ui.clientIDComplete {
			m.ui.clientIDSetupOpen = false
		} else {
			m.ui.clientIDEditing = false
		}
		return m, nil
	}
	if m.ui.clientIDSaving || m.ui.clientIDComplete {
		return m, nil
	}
	if m.ui.clientIDEditing && msg.Code == 'v' && msg.Mod&tea.ModCtrl != 0 {
		return m, func() tea.Msg {
			text, err := clipboard.ReadAll()
			return clientIDPasteMsg{text: text, err: err}
		}
	}
	if !m.ui.clientIDEditing {
		switch {
		case keyMatches(msg, key.NewBinding(key.WithKeys("i"))):
			m.ui.clientIDEditing = true
			m.ui.clientIDNotice = "Type or paste your Spotify Client ID, then press enter to save."
			return m, nil
		case keyMatches(msg, key.NewBinding(key.WithKeys("o"))):
			cmd, err := browserCommand(spotifyDashboardURL)
			if err != nil {
				m.ui.clientIDNotice = "Could not open your browser: " + err.Error()
				return m, nil
			}
			return m, tea.ExecProcess(cmd, func(err error) tea.Msg { return clientIDBrowserMsg{err: err} })
		case keyMatches(msg, key.NewBinding(key.WithKeys("c"))):
			return m, func() tea.Msg { return clientIDCopyMsg{err: clipboard.WriteAll(spotifyDashboardURL)} }
		case keyMatches(msg, key.NewBinding(key.WithKeys("r", "R"))):
			return m, clientIDRedirectCopyCmd(m.ui.config.RedirectURI, clipboard.WriteAll)
		case keyMatches(msg, key.NewBinding(key.WithKeys("t"))):
			cmd, err := browserCommand(spotifySetupTutorialURL)
			if err != nil {
				m.ui.clientIDNotice = "Could not open the setup guide: " + err.Error()
				return m, nil
			}
			return m, tea.ExecProcess(cmd, func(err error) tea.Msg { return clientIDGuideBrowserMsg{err: err} })
		}
		return m, nil
	}
	switch {
	case msg.Code == tea.KeyEnter:
		id := strings.TrimSpace(m.ui.clientIDInput)
		if id == "" {
			m.ui.clientIDNotice = "Enter the Client ID from your Spotify app."
			return m, nil
		}
		m.ui.clientIDSaving = true
		path := m.ui.config.EnvPath
		return m, func() tea.Msg { return clientIDSavedMsg{err: config.SaveSpotifyClientID(path, id)} }
	case msg.Code == tea.KeyBackspace || msg.Code == tea.KeyDelete:
		if runes := []rune(m.ui.clientIDInput); len(runes) > 0 {
			m.ui.clientIDInput = string(runes[:len(runes)-1])
		}
		m.ui.clientIDNotice = ""
	case msg.Text != "":
		m.ui.clientIDInput += strings.Map(func(r rune) rune {
			if r < 32 || r == 127 {
				return -1
			}
			return r
		}, msg.Text)
		m.ui.clientIDNotice = ""
	}
	return m, nil
}

func clientIDRedirectCopyCmd(uri string, write func(string) error) tea.Cmd {
	return func() tea.Msg { return clientIDRedirectCopyMsg{uri: uri, err: write(uri)} }
}

func cleanClientIDPaste(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
}

func (m model) clientIDSetupModalView() string {
	w := min(68, m.ui.width-4)
	field := m.ui.clientIDInput
	if field == "" {
		if m.ui.clientIDEditing {
			field = "Type or paste your Client ID here"
		} else {
			field = "Press i to enter Client ID"
		}
	}
	if m.ui.clientIDEditing && !m.ui.clientIDComplete {
		field = "▏" + field
	}
	if m.ui.clientIDComplete {
		field = m.styles.styleDimmed.Render("Saved")
	}
	contentW := max(12, w-modalContentInset)
	uriLabel := "Redirect URI: "
	copyURIRow := m.styles.modalRow("Copy URI", "r", false, w)
	switch {
	case m.ui.clientIDEditing:
		copyURIRow = m.styles.styleDimmed.Render(fitCell("Editing Client ID", contentW))
	case m.ui.clientIDSaving:
		copyURIRow = m.styles.styleDimmed.Render(fitCell("Copy unavailable while saving", contentW))
	case m.ui.clientIDComplete:
		copyURIRow = m.styles.styleDimmed.Render(fitCell("Setup complete", contentW))
	}
	compactRows := []string{
		fitCell("Personal: Premium · Web API only", contentW),
		fitCell(uriLabel+truncate(m.ui.config.RedirectURI, max(1, contentW-lipgloss.Width(uriLabel))), contentW),
		copyURIRow,
		fitCell("Client ID: "+field, contentW),
		m.styles.modalRow("Save Client ID", "enter", false, w),
	}
	if m.ui.clientIDSaving {
		compactRows[4] = fitCell("Saving Client ID…", contentW)
	}
	if m.ui.clientIDNotice != "" {
		compactRows = append(compactRows, m.styles.styleModalHint.Render(fitCell(m.ui.clientIDNotice, contentW)))
	} else {
		compactRows = append(compactRows, m.styles.styleModalHint.Render(fitCell("Owner + 5 in User Management", contentW)))
	}
	compactBody := lipgloss.JoinVertical(lipgloss.Left, compactRows...)
	fullBody := lipgloss.JoinVertical(lipgloss.Left,
		"Create a Personal app with Spotify Premium.",
		"Redirect URI",
		m.styles.styleModalHint.Render(m.ui.config.RedirectURI),
		"Choose Web API only if asked.",
		"The owner has access automatically.",
		"Add up to 5 others in User Management.",
		m.styles.modalRow("Open dashboard", "o", false, w),
		m.styles.modalRow("Open setup guide", "t", false, w),
		m.styles.modalRow("Copy dashboard link", "c", false, w),
		lipgloss.NewStyle().Width(max(12, w-modalContentInset)).Border(m.styles.themeBorder()).Padding(0, 1).Render(field),
		m.styles.modalRow("Save Client ID", "enter", false, w),
	)
	if m.ui.clientIDSaving {
		fullBody = lipgloss.JoinVertical(lipgloss.Left, fullBody, "", "Saving Client ID…")
	}
	if m.ui.clientIDNotice != "" {
		fullBody = lipgloss.JoinVertical(lipgloss.Left, fullBody, "", m.styles.styleModalHint.Render(m.ui.clientIDNotice))
	}
	compact := m.bodyLayout().compact || contentSizedModalHeight(m.ui.width, m.ui.height, w, fullBody) > max(4, m.ui.height-2)
	body := fullBody
	if compact {
		body = compactBody
	}
	hint := "o dashboard · t guide · c copy · i edit ID · r copy URI"
	if m.ui.clientIDEditing {
		hint = "terminal paste · enter save · " + modalEditExitHint(m.ui.keys.CloseModal)
	}
	if m.ui.clientIDComplete {
		hint = modalCloseHint(m.ui.keys.CloseModal) + " · continuing to sign-in"
	}
	wantedH := contentSizedModalHeight(m.ui.width, m.ui.height, w, body)
	return m.styles.modalFrame(m.ui.width, m.ui.height,
		m.styles.styleModalTitle.Render("Spotify Web API setup"),
		m.styles.styleModalHint.Render(hint), body, w, wantedH)
}
