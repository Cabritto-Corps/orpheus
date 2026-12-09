package tui

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

type keyMap struct {
	Tab           key.Binding
	TabPrev       key.Binding
	Tab1          key.Binding
	Tab2          key.Binding
	Tab3          key.Binding
	Tab4          key.Binding
	Tab5          key.Binding
	JumpContext   key.Binding
	PlayPause     key.Binding
	Next          key.Binding
	Prev          key.Binding
	Shuffle       key.Binding
	Loop          key.Binding
	VolUp         key.Binding
	VolDown       key.Binding
	SeekBack      key.Binding
	SeekFwd       key.Binding
	Refresh       key.Binding
	Filter        key.Binding
	Search        key.Binding
	ToggleHelp    key.Binding
	Select        key.Binding
	CloseModal    key.Binding
	Quit          key.Binding
	Settings      key.Binding
	QueueUp       key.Binding
	QueueDown     key.Binding
	QueueJump     key.Binding
	QueueAdd      key.Binding
	QueueRemove   key.Binding
	QueueClear    key.Binding
	QueueMoveUp   key.Binding
	QueueMoveDown key.Binding
}

func newKeys() keyMap {
	return keyMap{
		Tab:         key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "switch tab")),
		TabPrev:     key.NewBinding(key.WithKeys("shift+tab"), key.WithHelp("shift+tab", "prev tab")),
		Tab1:        key.NewBinding(key.WithKeys("1"), key.WithHelp("1", "playlists")),
		Tab2:        key.NewBinding(key.WithKeys("2"), key.WithHelp("2", "albums")),
		Tab3:        key.NewBinding(key.WithKeys("3"), key.WithHelp("3", "recents")),
		Tab4:        key.NewBinding(key.WithKeys("4"), key.WithHelp("4", "search")),
		Tab5:        key.NewBinding(key.WithKeys("5"), key.WithHelp("5", "player")),
		JumpContext: key.NewBinding(key.WithKeys("g"), key.WithHelp("g", "jump to album/artist")),
		PlayPause:   key.NewBinding(key.WithKeys(" "), key.WithHelp("space", "play/pause")),
		Next:        key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "next")),
		Prev:        key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "prev")),
		Shuffle:     key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "shuffle")),
		Loop:        key.NewBinding(key.WithKeys("l"), key.WithHelp("l", "repeat")),
		VolUp:       key.NewBinding(key.WithKeys("+", "="), key.WithHelp("+", "vol+")),
		VolDown:     key.NewBinding(key.WithKeys("-"), key.WithHelp("-", "vol-")),
		SeekBack:    key.NewBinding(key.WithKeys("left"), key.WithHelp("←", "-5s")),
		SeekFwd:     key.NewBinding(key.WithKeys("right"), key.WithHelp("→", "+5s")),
		Refresh:     key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "refresh")),
		Filter:      key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "search")),
		// Ctrl+L is swallowed by some terminal emulators as a redraw command;
		// keep it as an alias but offer Ctrl+F and F3 as reliable alternatives.
		Search:        key.NewBinding(key.WithKeys("ctrl+f", "ctrl+l", "f3"), key.WithHelp("ctrl+f", "open Search tab")),
		ToggleHelp:    key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "help")),
		Select:        key.NewBinding(key.WithKeys("enter", "return"), key.WithHelp("enter", "play")),
		CloseModal:    key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "close")),
		Quit:          key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
		QueueUp:       key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑", "queue up")),
		QueueDown:     key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↓", "queue down")),
		QueueJump:     key.NewBinding(key.WithKeys("enter", "return"), key.WithHelp("enter", "play from queue")),
		QueueAdd:      key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "queue track")),
		QueueRemove:   key.NewBinding(key.WithKeys("x", "d"), key.WithHelp("x", "remove from queue")),
		QueueClear:    key.NewBinding(key.WithKeys("X"), key.WithHelp("X", "clear queue")),
		QueueMoveUp:   key.NewBinding(key.WithKeys("["), key.WithHelp("[", "move queue entry up")),
		QueueMoveDown: key.NewBinding(key.WithKeys("]"), key.WithHelp("]", "move queue entry down")),
		Settings:      key.NewBinding(key.WithKeys("o"), key.WithHelp("o", "settings")),
	}
}

// actionRegistry is the single ordered source for every bindable action;
// order defines help group and settings menu order.
type actionMeta struct {
	action string
	group  string
	label  string
	desc   string
	bind   func(keyMap) key.Binding
	set    func(*keyMap, []string)
}

var actionRegistry = []actionMeta{
	{"play_pause", "Playback", "play/pause", "play/pause", func(k keyMap) key.Binding { return k.PlayPause }, func(m *keyMap, keys []string) { m.PlayPause = overrideBinding(m.PlayPause, keys) }},
	{"next", "Playback", "next track", "next track", func(k keyMap) key.Binding { return k.Next }, func(m *keyMap, keys []string) { m.Next = overrideBinding(m.Next, keys) }},
	{"prev", "Playback", "previous track", "previous track", func(k keyMap) key.Binding { return k.Prev }, func(m *keyMap, keys []string) { m.Prev = overrideBinding(m.Prev, keys) }},
	{"shuffle", "Playback", "shuffle", "shuffle", func(k keyMap) key.Binding { return k.Shuffle }, func(m *keyMap, keys []string) { m.Shuffle = overrideBinding(m.Shuffle, keys) }},
	{"loop", "Playback", "repeat", "repeat", func(k keyMap) key.Binding { return k.Loop }, func(m *keyMap, keys []string) { m.Loop = overrideBinding(m.Loop, keys) }},
	{"vol_up", "Playback", "volume up", "volume up", func(k keyMap) key.Binding { return k.VolUp }, func(m *keyMap, keys []string) { m.VolUp = overrideBinding(m.VolUp, keys) }},
	{"vol_down", "Playback", "volume down", "volume down", func(k keyMap) key.Binding { return k.VolDown }, func(m *keyMap, keys []string) { m.VolDown = overrideBinding(m.VolDown, keys) }},
	{"seek_back", "Playback", "seek back", "seek back", func(k keyMap) key.Binding { return k.SeekBack }, func(m *keyMap, keys []string) { m.SeekBack = overrideBinding(m.SeekBack, keys) }},
	{"seek_fwd", "Playback", "seek forward", "seek forward", func(k keyMap) key.Binding { return k.SeekFwd }, func(m *keyMap, keys []string) { m.SeekFwd = overrideBinding(m.SeekFwd, keys) }},
	{"tab", "Navigation", "switch tab", "switch tab", func(k keyMap) key.Binding { return k.Tab }, func(m *keyMap, keys []string) { m.Tab = overrideBinding(m.Tab, keys) }},
	{"tab_prev", "Navigation", "previous tab", "prev tab", func(k keyMap) key.Binding { return k.TabPrev }, func(m *keyMap, keys []string) { m.TabPrev = overrideBinding(m.TabPrev, keys) }},
	{"tab_1", "Navigation", "playlists tab", "playlists tab", func(k keyMap) key.Binding { return k.Tab1 }, func(m *keyMap, keys []string) { m.Tab1 = overrideBinding(m.Tab1, keys) }},
	{"tab_2", "Navigation", "albums tab", "albums tab", func(k keyMap) key.Binding { return k.Tab2 }, func(m *keyMap, keys []string) { m.Tab2 = overrideBinding(m.Tab2, keys) }},
	{"tab_3", "Navigation", "recents tab", "recents tab", func(k keyMap) key.Binding { return k.Tab3 }, func(m *keyMap, keys []string) { m.Tab3 = overrideBinding(m.Tab3, keys) }},
	{"tab_4", "Navigation", "search tab", "search tab", func(k keyMap) key.Binding { return k.Tab4 }, func(m *keyMap, keys []string) { m.Tab4 = overrideBinding(m.Tab4, keys) }},
	{"tab_5", "Navigation", "player tab", "player tab", func(k keyMap) key.Binding { return k.Tab5 }, func(m *keyMap, keys []string) { m.Tab5 = overrideBinding(m.Tab5, keys) }},
	{"jump_context", "Navigation", "jump to album/artist", "album / artist", func(k keyMap) key.Binding { return k.JumpContext }, func(m *keyMap, keys []string) { m.JumpContext = overrideBinding(m.JumpContext, keys) }},
	{"refresh", "Navigation", "refresh library", "refresh library", func(k keyMap) key.Binding { return k.Refresh }, func(m *keyMap, keys []string) { m.Refresh = overrideBinding(m.Refresh, keys) }},
	{"filter", "Navigation", "search filter", "search filter", func(k keyMap) key.Binding { return k.Filter }, func(m *keyMap, keys []string) { m.Filter = overrideBinding(m.Filter, keys) }},
	{"search", "Navigation", "open Search tab", "open Search tab", func(k keyMap) key.Binding { return k.Search }, func(m *keyMap, keys []string) { m.Search = overrideBinding(m.Search, keys) }},
	{"select", "Navigation", "select / play", "select / play", func(k keyMap) key.Binding { return k.Select }, func(m *keyMap, keys []string) { m.Select = overrideBinding(m.Select, keys) }},
	{"toggle_help", "Navigation", "toggle help", "toggle help", func(k keyMap) key.Binding { return k.ToggleHelp }, func(m *keyMap, keys []string) { m.ToggleHelp = overrideBinding(m.ToggleHelp, keys) }},
	{"settings", "Navigation", "open settings", "open settings", func(k keyMap) key.Binding { return k.Settings }, func(m *keyMap, keys []string) { m.Settings = overrideBinding(m.Settings, keys) }},
	{"close_modal", "Navigation", "close modal", "close modal", func(k keyMap) key.Binding { return k.CloseModal }, func(m *keyMap, keys []string) { m.CloseModal = overrideBinding(m.CloseModal, keys) }},
	{"quit", "Navigation", "quit (ctrl+c always quits)", "quit", func(k keyMap) key.Binding { return k.Quit }, func(m *keyMap, keys []string) {
		if !slices.Contains(keys, "ctrl+c") {
			keys = append(append([]string{}, keys...), "ctrl+c")
		}
		m.Quit = overrideBinding(m.Quit, keys)
	}},
	{"queue_up", "Queue", "queue cursor up", "cursor up", func(k keyMap) key.Binding { return k.QueueUp }, func(m *keyMap, keys []string) { m.QueueUp = overrideBinding(m.QueueUp, keys) }},
	{"queue_down", "Queue", "queue cursor down", "cursor down", func(k keyMap) key.Binding { return k.QueueDown }, func(m *keyMap, keys []string) { m.QueueDown = overrideBinding(m.QueueDown, keys) }},
	{"queue_jump", "Queue", "play from queue row", "play from row", func(k keyMap) key.Binding { return k.QueueJump }, func(m *keyMap, keys []string) { m.QueueJump = overrideBinding(m.QueueJump, keys) }},
	{"queue_add", "Queue", "queue track", "queue track", func(k keyMap) key.Binding { return k.QueueAdd }, func(m *keyMap, keys []string) { m.QueueAdd = overrideBinding(m.QueueAdd, keys) }},
	{"queue_remove", "Queue", "remove queue row", "remove row", func(k keyMap) key.Binding { return k.QueueRemove }, func(m *keyMap, keys []string) { m.QueueRemove = overrideBinding(m.QueueRemove, keys) }},
	{"queue_clear", "Queue", "clear pending queue", "clear queue", func(k keyMap) key.Binding { return k.QueueClear }, func(m *keyMap, keys []string) { m.QueueClear = overrideBinding(m.QueueClear, keys) }},
	{"queue_move_up", "Queue", "move queue row up", "move row up", func(k keyMap) key.Binding { return k.QueueMoveUp }, func(m *keyMap, keys []string) { m.QueueMoveUp = overrideBinding(m.QueueMoveUp, keys) }},
	{"queue_move_down", "Queue", "move queue row down", "move row down", func(k keyMap) key.Binding { return k.QueueMoveDown }, func(m *keyMap, keys []string) { m.QueueMoveDown = overrideBinding(m.QueueMoveDown, keys) }},
}

// Keys right-align at their column's edge and come from the live keyMap so rebinds reflect.
func (m model) helpGroupLines(title string, labelWidth, colW int) []string {
	lines := []string{m.styles.styleSectionLabel.Render(title)}
	for _, action := range actionRegistry {
		if action.group != title {
			continue
		}
		keys, ok := defaultKeysForAction(m.ui.keys, action.action)
		if !ok {
			continue
		}
		keyLabel := shortKeyLabel(keys)
		keyW := lipgloss.Width(keyLabel)
		rowLabelW := min(labelWidth, max(0, colW-keyW-1))
		valW := max(0, colW-rowLabelW)
		lines = append(lines, m.styles.styleQueueTrack.Render(padCell(fitCell(action.desc, rowLabelW), rowLabelW))+
			m.styles.styleTrackPopupTitle.Render(alignRight(fitCell(keyLabel, valW), valW)))
	}
	return lines
}

func helpGroupTitles() []string {
	titles := []string{}
	for _, meta := range actionRegistry {
		if !slices.Contains(titles, meta.group) {
			titles = append(titles, meta.group)
		}
	}
	return titles
}

func (m model) helpGroupedBody(contentW, availH int) string {
	groups := helpGroupTitles()
	labelWidth := 0
	maxKeyW := 6
	for _, action := range actionRegistry {
		if lw := lipgloss.Width(action.desc); lw > labelWidth {
			labelWidth = lw
		}
		if keys, ok := defaultKeysForAction(m.ui.keys, action.action); ok {
			if kw := lipgloss.Width(shortKeyLabel(keys)) + 1; kw > maxKeyW {
				maxKeyW = kw
			}
		}
	}
	labelWidth += 4

	const gutter = 4
	colW := (contentW - (len(groups)-1)*gutter) / len(groups)
	if colW >= labelWidth+maxKeyW {
		cols := make([][]string, 0, len(groups))
		for _, title := range groups {
			cols = append(cols, m.helpGroupLines(title, labelWidth, colW))
		}
		three := joinTopAligned(cols...)
		if lipgloss.Width(three) <= contentW {
			return three + "\n\n" + m.styles.styleTrackPopupHint.Render("ctrl+c always quits")
		}
	}

	// Stacked fallback for narrow terminals.
	labelWidth = min(labelWidth, max(8, contentW-maxKeyW))
	parts := make([]string, 0, len(groups))
	for _, title := range groups {
		parts = append(parts, strings.Join(m.helpGroupLines(title, labelWidth, contentW), "\n"))
	}
	// No clipping here: the caller (help viewport) decides overflow.
	return strings.Join(parts, "\n\n") + "\n\n" + m.styles.styleTrackPopupHint.Render("ctrl+c always quits")
}

func joinTopAligned(cols ...[]string) string {
	blocks := make([]string, 0, len(cols))
	for _, col := range cols {
		blocks = append(blocks, strings.Join(col, "\n"))
	}
	out := blocks[0]
	for _, b := range blocks[1:] {
		out = lipgloss.JoinHorizontal(lipgloss.Top, out, "    ", b)
	}
	return out
}

// Key identity: dispatch reduces bindings and presses to the same v2 identity
// (modifier flags + base code), so aliases and reordered modifiers resolve to one key.

// isQuitSignal is structurally Ctrl+C and nothing else; it deliberately does
// not consult the registry, so the rebindable quit binding cannot punch through modals.
func isQuitSignal(msg tea.KeyPressMsg) bool {
	k := msg.Key()
	if k.Mod&tea.ModCtrl == 0 {
		return false
	}
	return k.Code == 'c' || k.Code == 'C' || k.Text == "c" || k.Text == "C"
}

// Capture controls match by identity, so they hold however close/select are rebound.
func isCancelPress(msg tea.KeyPressMsg) bool {
	return msg.Key().Code == tea.KeyEscape
}

func isConfirmPress(msg tea.KeyPressMsg) bool {
	return msg.Key().Code == tea.KeyEnter
}

// Bare modifiers carry no base key and can never match a binding on their own.
func isModifierCode(code rune) bool {
	switch code {
	case tea.KeyLeftShift, tea.KeyRightShift,
		tea.KeyLeftAlt, tea.KeyRightAlt,
		tea.KeyLeftCtrl, tea.KeyRightCtrl,
		tea.KeyLeftSuper, tea.KeyRightSuper,
		tea.KeyLeftHyper, tea.KeyRightHyper,
		tea.KeyLeftMeta, tea.KeyRightMeta:
		return true
	}
	return false
}

var keySpecModifiers = []struct {
	name string
	mod  tea.KeyMod
}{
	{"ctrl", tea.ModCtrl},
	{"alt", tea.ModAlt},
	{"shift", tea.ModShift},
	{"meta", tea.ModMeta},
	{"hyper", tea.ModHyper},
	{"super", tea.ModSuper},
	{"capslock", tea.ModCapsLock},
	{"scrolllock", tea.ModScrollLock},
	{"numlock", tea.ModNumLock},
}

func keyModFlag(s string) (tea.KeyMod, bool) {
	for _, m := range keySpecModifiers {
		if s == m.name {
			return m.mod, true
		}
	}
	return 0, false
}

func isKeyModName(s string) bool {
	_, ok := keyModFlag(s)
	return ok
}

// Aliases share a code, so they match the same press.
func keySpecBaseCode(name string) (rune, bool) {
	switch name {
	case "enter", "return":
		return tea.KeyEnter, true
	case "tab":
		return tea.KeyTab, true
	case "esc", "escape":
		return tea.KeyEscape, true
	case "space":
		return tea.KeySpace, true
	case "up":
		return tea.KeyUp, true
	case "down":
		return tea.KeyDown, true
	case "left":
		return tea.KeyLeft, true
	case "right":
		return tea.KeyRight, true
	case "home":
		return tea.KeyHome, true
	case "end":
		return tea.KeyEnd, true
	case "pgup":
		return tea.KeyPgUp, true
	case "pgdown":
		return tea.KeyPgDown, true
	case "delete":
		return tea.KeyDelete, true
	case "backspace":
		return tea.KeyBackspace, true
	case "insert":
		return tea.KeyInsert, true
	}
	return 0, false
}

// ok=false means the string names no key (loaders drop it).
func parseKeySpec(spec string) (mod tea.KeyMod, code rune, text string, ok bool) {
	if spec == "" {
		return 0, 0, "", false
	}
	parts := strings.Split(spec, "+")
	base := parts[len(parts)-1]
	modParts := parts[:len(parts)-1]
	if base == "" {
		// A trailing "+" names the plus key itself ("ctrl++"); "ctrl+" names no key.
		if len(parts) == 2 && parts[0] != "" {
			return 0, 0, "", false
		}
		base = "+"
		modParts = parts[:len(parts)-2]
	}
	for _, part := range modParts {
		flag, ok := keyModFlag(part)
		if !ok {
			return 0, 0, "", false
		}
		mod |= flag
	}
	if base == " " {
		code = tea.KeySpace
	} else if c, named := keySpecBaseCode(base); named {
		code = c
	} else if utf8.RuneCountInString(base) == 1 {
		code, _ = utf8.DecodeRuneInString(base)
	} else {
		return 0, 0, "", false
	}
	// Mirrors ultraviolet's matcher so "shift+j" matches a bare "J" press.
	if rest := mod &^ (tea.ModShift | tea.ModCapsLock); rest == 0 && text == "" && unicode.IsPrint(code) {
		if mod&(tea.ModShift|tea.ModCapsLock) != 0 {
			text = string(unicode.ToUpper(code))
		} else {
			text = string(code)
		}
	}
	return mod, code, text, true
}

// The comparison itself is ultraviolet's; this wrapper only rewrites the two
// forms uv cannot parse: a "return" base (uv knows just "enter") and
// a literal "+" base (a trailing "+" is uv's separator, with no
// escape for naming the plus key itself).
func matchKeySpec(k tea.Key, spec string) bool {
	if isLiteralPlusSpec(spec) {
		mod, code, text, ok := parseKeySpec(spec)
		if !ok {
			return false
		}
		// Same comparison ultraviolet performs (mod+code, else text);
		// kept inline because no uv-parseable spelling names this key.
		return (k.Mod == mod && k.Code == code) || (k.Text != "" && k.Text == text)
	}
	return uv.Key(k).MatchString(foldReturnSpec(spec))
}

// isLiteralPlusSpec reports whether spec binds the literal "+" key: a
// trailing "+" with no key after it. parseKeySpec stays the authority
// on the shape (a lone "ctrl+" still names no key).
func isLiteralPlusSpec(spec string) bool {
	return strings.HasSuffix(spec, "+")
}

// ultraviolet's vocabulary has no "return" alias; non-final segments are validated
// modifiers, so the fold cannot rescue a malformed binding.
func foldReturnSpec(spec string) string {
	if spec == "return" {
		return "enter"
	}
	if rest, found := strings.CutSuffix(spec, "+return"); found {
		return rest + "+enter"
	}
	return spec
}

// The modifier vocabulary stays local because uv's renderer drops the lock
// modifiers the conflict scan must keep distinct.
func canonicalKeySpec(spec string) string {
	mod, code, _, ok := parseKeySpec(spec)
	if !ok {
		return spec
	}
	var b strings.Builder
	for _, m := range keySpecModifiers {
		if mod&m.mod != 0 {
			b.WriteString(m.name)
			b.WriteByte('+')
		}
	}
	b.WriteString(uv.Key{Code: code}.Keystroke())
	return b.String()
}
