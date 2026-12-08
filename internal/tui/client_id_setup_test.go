package tui

import (
	"testing"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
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
