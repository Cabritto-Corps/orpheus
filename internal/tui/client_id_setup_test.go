package tui

import (
	"strings"
	"testing"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestClientIDPrintableCloseBindingRemainsTextWhileEditing(t *testing.T) {
	m := testListModel()
	m.ui.clientIDSetupOpen = true
	m.ui.clientIDEditing = true
	m.ui.keys.CloseModal = key.NewBinding(key.WithKeys("q"), key.WithHelp("q", "close"))

	next, _ := m.handleClientIDSetupKey(pressRune('q'))
	got := next.(model)
	if !got.ui.clientIDSetupOpen || !got.ui.clientIDEditing || got.ui.clientIDInput != "q" {
		t.Fatalf("printable close binding did not stay with the editor: open=%v editing=%v input=%q",
			got.ui.clientIDSetupOpen, got.ui.clientIDEditing, got.ui.clientIDInput)
	}
	if hint := modalEditExitHint(got.ui.keys.CloseModal); hint != "esc stop editing" {
		t.Fatalf("text-input exit hint should show only the usable Escape action, got %q", hint)
	}

	next, _ = got.handleClientIDSetupKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	got = next.(model)
	if !got.ui.clientIDSetupOpen || got.ui.clientIDEditing {
		t.Fatalf("Escape should leave editing without closing required setup: open=%v editing=%v",
			got.ui.clientIDSetupOpen, got.ui.clientIDEditing)
	}
}

func TestCompactClientIDCopyShortcutMatchesAvailableAction(t *testing.T) {
	states := []struct {
		name string
		set  func(*model)
		want string
		copy bool
	}{
		{name: "idle", want: "Copy URI", copy: true},
		{name: "editing", set: func(m *model) { m.ui.clientIDEditing = true }, want: "Editing Client ID"},
		{name: "saving", set: func(m *model) { m.ui.clientIDSaving = true }, want: "Copy unavailable while saving"},
		{name: "complete", set: func(m *model) { m.ui.clientIDComplete = true }, want: "Setup complete"},
	}
	row := -1
	for _, state := range states {
		t.Run(state.name, func(t *testing.T) {
			m := testListModel()
			m.ui.width, m.ui.height = 40, 12
			m.ui.clientIDSetupOpen = true
			if state.set != nil {
				state.set(&m)
			}
			lines := strings.Split(ansi.Strip(m.clientIDSetupModalView()), "\n")
			found := -1
			for i, line := range lines {
				if strings.Contains(line, state.want) {
					found = i
					if state.copy && !strings.Contains(line, "r │") {
						t.Fatalf("idle Copy URI row does not advertise its r binding: %q", line)
					}
					if !state.copy && strings.Contains(line, "r │") {
						t.Fatalf("%s state advertises the unavailable r shortcut: %q", state.name, line)
					}
					break
				}
			}
			if found < 0 {
				t.Fatalf("modal did not show %q: %q", state.want, lines)
			}
			if !strings.Contains(lines[found-1], "Redirect URI:") || !strings.Contains(lines[found+1], "Client ID:") {
				t.Fatalf("%s state changed compact row order: %q", state.name, lines)
			}
			if row == -1 {
				row = found
			} else if found != row {
				t.Fatalf("Copy URI status moved from row %d to row %d", row, found)
			}
		})
	}

	m := testListModel()
	m.ui.width, m.ui.height = 40, 12
	m.ui.clientIDSetupOpen = true
	view := ansi.Strip(m.clientIDSetupModalView())
	if !strings.Contains(view, "Owner + 5 in User Management") {
		t.Fatalf("compact setup without a notice hid the owner access summary: %q", view)
	}
}
