package tui

import (
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/table"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"orpheus/internal/config"
)

// resolvedPreset is the theme actually running, so picker and editor operate on it.
func newSettingsModel(cfg config.Config, resolvedPreset string) settingsModel {
	return settingsModel{
		themePreset:      resolvedPreset,
		keysPath:         cfg.KeysPath,
		themePath:        cfg.ThemePath,
		configPath:       cfg.SettingsPath,
		crossfadeEnabled: cfg.Crossfade,
		crossfadeSeconds: cfg.CrossfadeSeconds,
		cacheEnabled:     cfg.AudioCacheEnabled,
		cacheSizeMB:      cfg.AudioCacheSizeMB,
		imageStyle:       imageStyleOrDefault(cfg.ImageStyle),
		imageStyleSet:    config.NormalizeImageStyle(cfg.ImageStyle) != "",
	}
}

func (m model) cachedThemeOverrides() map[string]any {
	if o := m.ui.settings.themeOverrides; o != nil {
		return o
	}
	return loadThemeOverrides(m.ui.settings.themePath)
}

func (m model) openSettings() (tea.Model, tea.Cmd) {
	m.ui.settings.themeOverrides = loadThemeOverrides(m.ui.settings.themePath)
	m.ui.settings.open = true
	m.ui.settings.mode = settingsModeRoot
	m.ui.settings.cursor = 0
	m.ui.settings.captureKey = ""
	m.ui.settings.pendingKey = ""
	m.ui.settings.conflicts = keyConflictActions(m.ui.keys)
	// Hide the cover at once with a pure delete.
	return m, m.kittyOverlayCmd()
}

func (m model) handleSettingsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := &m.ui.settings

	switch s.mode {
	case settingsModeCapture:
		return m.handleSettingsCapture(msg)
	case settingsModeThemeOptions:
		return m.handleSettingsThemeOptions(msg)
	case settingsModeKeys:
		return m.handleSettingsKeysMode(msg)
	case settingsModeTheme:
		return m.handleSettingsTheme(msg)
	default:
		return m.handleSettingsRoot(msg)
	}
}

func (m model) handleSettingsRoot(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := m.ui.keys
	s := &m.ui.settings
	switch {
	case keyMatches(msg, k.CloseModal):
		s.open = false
		return m, m.kittyOverlayCmd()
	case keyMatches(msg, k.QueueUp):
		s.cursor = (s.cursor + len(settingsRootRows) - 1) % len(settingsRootRows)
		return m, nil
	case keyMatches(msg, k.QueueDown):
		s.cursor = (s.cursor + 1) % len(settingsRootRows)
		return m, nil
	case keyMatches(msg, k.Select):
		return settingsRootRows[s.cursor].activate(m)
	case keyMatches(msg, k.VolUp):
		if adjust := settingsRootRows[s.cursor].adjust; adjust != nil {
			return adjust(m, 1)
		}
	case keyMatches(msg, k.VolDown):
		if adjust := settingsRootRows[s.cursor].adjust; adjust != nil {
			return adjust(m, -1)
		}
	}
	return m, nil
}

func (m model) handleSettingsThemeOptions(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := &m.ui.settings
	k := m.ui.keys
	switch {
	case keyMatches(msg, k.CloseModal):
		return m.themeOptionsRevert()
	case keyMatches(msg, k.QueueUp):
		s.optionsCursor = (s.optionsCursor + themeOptionsRowCount() - 1) % themeOptionsRowCount()
		return m, nil
	case keyMatches(msg, k.QueueDown):
		s.optionsCursor = (s.optionsCursor + 1) % themeOptionsRowCount()
		return m, nil
	case keyMatches(msg, k.Select):
		if themeOptionsRow(s.optionsCursor).kind == optionSave {
			return m.themeOptionsSave()
		}
		if themeOptionsRow(s.optionsCursor).kind == optionReset {
			return m.themeOptionsReset()
		}
		return m.themeOptionsCycle(1)
	case keyMatches(msg, k.VolUp):
		return m.themeOptionsCycle(1)
	case keyMatches(msg, k.VolDown):
		return m.themeOptionsCycle(-1)
	}
	return m, nil
}

type settingsRowKind int

const (
	settingsRowOpen settingsRowKind = iota
	settingsRowAdjustable
)

// Adding a row is one entry here.
type settingsRow struct {
	label    string
	kind     settingsRowKind
	value    func(m model) string
	activate func(m model) (tea.Model, tea.Cmd)
	adjust   func(m model, step int) (tea.Model, tea.Cmd)
}

var settingsRootRows = []settingsRow{
	{
		label: "Theme",
		kind:  settingsRowOpen,
		value: func(m model) string { return m.themeValue(m.ui.settings.themePreset) },
		activate: func(m model) (tea.Model, tea.Cmd) {
			m.openThemePicker()
			return m, nil
		},
	},
	{
		label: "Theme options",
		kind:  settingsRowOpen,
		value: func(m model) string { return "edit..." },
		activate: func(m model) (tea.Model, tea.Cmd) {
			m.openThemeOptions()
			return m, nil
		},
	},
	{
		label: "Keybinds",
		kind:  settingsRowOpen,
		value: func(m model) string { return "edit..." },
		activate: func(m model) (tea.Model, tea.Cmd) {
			m.ui.settings.mode = settingsModeKeys
			m.ui.settings.keysCursor = 0
			m.ui.settings.captureKey = ""
			return m, nil
		},
	},
	{
		label: "Crossfade",
		kind:  settingsRowAdjustable,
		value: func(m model) string {
			s := m.ui.settings
			gauge := ""
			if s.crossfadeEnabled {
				gauge = " " + m.styles.gradientBar(s.crossfadeSeconds/30, gaugeW)
			}
			return settingsCrossfadeLabel(&s) + gauge
		},
		activate: func(m model) (tea.Model, tea.Cmd) {
			s := &m.ui.settings
			s.crossfadeEnabled = !s.crossfadeEnabled
			s.restartRequiredCrossfade = true
			m.saveAppSettings()
			return m, nil
		},
		adjust: func(m model, step int) (tea.Model, tea.Cmd) {
			s := &m.ui.settings
			if !s.crossfadeEnabled {
				return m, nil
			}
			s.crossfadeSeconds = clampCrossfadeSeconds(s.crossfadeSeconds + float64(step))
			s.restartRequiredCrossfade = true
			m.saveAppSettings()
			return m, nil
		},
	},
	{
		label: "Audio cache",
		kind:  settingsRowAdjustable,
		value: func(m model) string {
			s := m.ui.settings
			gauge := ""
			if s.cacheEnabled {
				gauge = " " + m.styles.gradientBar(float64(s.cacheSizeMB-64)/float64(4096-64), gaugeW)
			}
			return settingsCacheLabel(&s) + gauge
		},
		activate: func(m model) (tea.Model, tea.Cmd) {
			s := &m.ui.settings
			s.cacheEnabled = !s.cacheEnabled
			s.restartRequiredCache = true
			m.saveAppSettings()
			return m, nil
		},
		adjust: func(m model, step int) (tea.Model, tea.Cmd) {
			s := &m.ui.settings
			if !s.cacheEnabled {
				return m, nil
			}
			s.cacheSizeMB = clampCacheSizeMB(s.cacheSizeMB + int64(step)*256)
			s.restartRequiredCache = true
			m.saveAppSettings()
			return m, nil
		},
	},
	{
		label: "Images",
		kind:  settingsRowAdjustable,
		value: func(m model) string {
			s := m.ui.settings
			return settingsImageLabel(&s)
		},
		activate: func(m model) (tea.Model, tea.Cmd) {
			s := &m.ui.settings
			s.imageStyle = cycleImageStyle(s.imageStyle, 1)
			s.imageStyleSet = true
			m.saveAppSettings()
			return m.applyImageStyle()
		},
		adjust: func(m model, step int) (tea.Model, tea.Cmd) {
			s := &m.ui.settings
			s.imageStyle = cycleImageStyle(s.imageStyle, step)
			s.imageStyleSet = true
			m.saveAppSettings()
			return m.applyImageStyle()
		},
	},
}

var imageStyleChoices = []string{config.ImageStyleRendered, config.ImageStylePixelated}

func cycleImageStyle(style string, step int) string {
	return cycleValue(imageStyleChoices, imageStyleOrDefault(style), step)
}

func settingsImageLabel(s *settingsModel) string {
	return imageStyleOrDefault(s.imageStyle)
}

func (m model) applyImageStyle() (tea.Model, tea.Cmd) {
	return m.applyImageStyleWithEnv(os.Getenv)
}

func (m model) applyImageStyleWithEnv(getenv func(string) string) (tea.Model, tea.Cmd) {
	if m.ui.imgs == nil {
		return m, nil
	}
	style := imageStyleOrDefault(m.ui.settings.imageStyle)
	m.ui.imgs.setImageStyle(style, true, getenv)
	// Clear so a stored kitty failure cannot override the newly selected style.
	m.ui.cover.kittyFellBack = false
	m.ui.cover.kittyRecoveryStreak = 0
	m.ui.cover.playerCoverFailStreak = 0
	return m, m.reloadCurrentKittyCoverCmd()
}

// Re-encodes the retained source image so the new style applies without waiting for a reload.
func (m model) reloadCurrentKittyCoverCmd() tea.Cmd {
	if m.ui.imgs == nil || m.ui.imgs.protocolForRender() != imageProtocolKitty {
		return nil
	}
	var url string
	switch m.ui.activeTab {
	case tabPlaylists:
		url = selectedImageURLFromList(m.browse.playlistList)
	case tabAlbums:
		url = selectedImageURLFromList(m.browse.albumList)
	case tabSearch:
		url = selectedSearchImageURL(m.browse.search.list)
	case tabRecents:
		url = selectedRecentImageURL(m.browse.recentsList)
	case tabPlayer:
		if m.transport.status != nil {
			url = m.transport.status.AlbumImageURL
		}
	}
	if strings.TrimSpace(url) == "" {
		return nil
	}
	img, ok := m.ui.imgs.getImage(url)
	if !ok {
		return nil
	}
	if cmd := m.loadImageCmd(url, true); cmd != nil {
		return cmd
	}
	// No loader here (notably tests): encode inline.
	if err := m.ui.imgs.ensureKittyEncoding(url, img); err != nil {
		slog.Warn("kitty re-encode failed", "url", url, "error", err)
		return nil
	}
	m.ui.imgs.forceKittyRedraw()
	return nil
}

func clampCrossfadeSeconds(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 30 {
		return 30
	}
	return v
}

func clampCacheSizeMB(v int64) int64 {
	const min, max = int64(64), int64(4096)
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func (m *model) openThemePicker() {
	s := &m.ui.settings
	s.mode = settingsModeTheme
	s.themeBackup = s.themePreset
	s.themeCursor = max(0, slices.Index(settingsThemeOrder, themePresetName(s.themePreset)))
}

func (m model) themePreviewApply(name string) (tea.Model, tea.Cmd) {
	return m.themeOptionsApply(resolveThemeState(name, m.cachedThemeOverrides()))
}

func (m model) handleSettingsTheme(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := &m.ui.settings
	k := m.ui.keys
	switch {
	case keyMatches(msg, k.QueueUp):
		s.themeCursor = (s.themeCursor + len(settingsThemeOrder) - 1) % len(settingsThemeOrder)
		return m.themePreviewApply(settingsThemeOrder[s.themeCursor])
	case keyMatches(msg, k.QueueDown):
		s.themeCursor = (s.themeCursor + 1) % len(settingsThemeOrder)
		return m.themePreviewApply(settingsThemeOrder[s.themeCursor])
	case keyMatches(msg, k.Select):
		picked := settingsThemeOrder[s.themeCursor]
		s.themePreset = themePresetName(picked)
		if err := SaveThemePreset(s.themePath, picked); err != nil {
			s.saveErr = "theme save failed: " + err.Error()
			slog.Warn("failed saving theme preset", "path", s.themePath, "error", err)
			return m, nil
		}
		s.saveErr = ""
		m.ui.settings.themeOverrides = nil
		s.mode = settingsModeRoot
		m.refreshLikedSongsArt()
		return m, nil
	case keyMatches(msg, k.CloseModal):
		// Set the mode first: value receivers copy the model.
		s.mode = settingsModeRoot
		s.themePreset = s.themeBackup
		return m.themeOptionsApplyAndRefresh(resolveThemeState(s.themeBackup, m.cachedThemeOverrides()))
	}
	return m, nil
}

func (m *model) saveAppSettings() {
	s := &m.ui.settings
	enabled := s.crossfadeEnabled
	seconds := s.crossfadeSeconds
	cacheEnabled := s.cacheEnabled
	sizeMB := s.cacheSizeMB
	var images *config.ImageStyleSettings
	if s.imageStyleSet {
		style := imageStyleOrDefault(s.imageStyle)
		images = &config.ImageStyleSettings{Style: &style}
	}
	if err := config.SaveAppSettings(s.configPath, config.AppSettings{
		Crossfade:  &config.CrossfadeSettings{Enabled: &enabled, Seconds: &seconds},
		AudioCache: &config.AudioCacheSettings{Enabled: &cacheEnabled, SizeMB: &sizeMB},
		Images:     images,
	}); err != nil {
		s.saveErr = "save failed: " + err.Error()
		slog.Warn("failed writing config.json", "path", s.configPath, "error", err)
		return
	}
	s.saveErr = ""
}

func (m model) handleSettingsKeysMode(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k := m.ui.keys
	switch {
	case keyMatches(msg, k.CloseModal):
		m.ui.settings.mode = settingsModeRoot
		return m, nil
	case keyMatches(msg, k.QueueUp):
		m.ui.settings.keysCursor = (m.ui.settings.keysCursor + len(actionRegistry) - 1) % len(actionRegistry)
		return m, nil
	case keyMatches(msg, k.QueueDown):
		m.ui.settings.keysCursor = (m.ui.settings.keysCursor + 1) % len(actionRegistry)
		return m, nil
	case keyMatches(msg, k.Select):
		action := actionRegistry[m.ui.settings.keysCursor].action
		m.ui.settings.mode = settingsModeCapture
		m.ui.settings.captureKey = action
		return m, nil
	}
	return m, nil
}

func (m model) handleSettingsCapture(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := &m.ui.settings
	if isCancelPress(msg) {
		s.mode = settingsModeKeys
		s.captureKey = ""
		s.pendingKey = ""
		return m, nil
	}

	keyName := captureKeyName(msg)
	if s.pendingKey != "" {

		if isConfirmPress(msg) {
			err := m.applyCapture(s.captureKey, s.pendingKey)
			s.mode = settingsModeKeys
			s.captureKey = ""
			s.pendingKey = ""
			if err != nil {
				s.saveErr = "key save failed: " + err.Error()
				slog.Warn("rebind not persisted", "error", err)
			} else {
				s.saveErr = ""
			}
			return m, nil
		}
		if keyName != "" {
			s.pendingKey = keyName
		}
		return m, nil
	}

	if keyName == "" {
		return m, nil
	}
	s.pendingKey = keyName
	return m, nil
}

func (m *model) applyCapture(action, keyName string) error {
	s := &m.ui.settings
	overrides := LoadKeys(s.keysPath)
	if overrides == nil {
		overrides = map[string][]string{}
	}
	if action == "quit" {
		if !slices.Contains(overrides[action], "ctrl+c") {
			overrides[action] = append(append([]string{}, overrides[action]...), "ctrl+c")
		}
		if !slices.Contains(overrides[action], keyName) {
			overrides[action] = []string{keyName, "ctrl+c"}
		} else {
			overrides[action] = []string{keyName}
		}
	} else {
		overrides[action] = []string{keyName}
	}
	if err := SaveKeys(s.keysPath, overrides); err != nil {
		slog.Warn("failed saving keys file", "path", s.keysPath, "error", err)
		return err
	}

	m.ui.keys = newKeysFromConfig(overrides)
	s.conflicts = keyConflictActions(m.ui.keys)
	return nil
}

func captureKeyName(msg tea.KeyPressMsg) string {
	k := msg.Key()
	// Esc cancels and Enter confirms, so neither is capturable — by identity, however close/select are rebound.
	if k.Code == tea.KeyEscape || k.Code == tea.KeyEnter {
		return ""
	}
	if isModifierCode(k.Code) {
		return ""
	}
	if k.Mod == 0 {
		return msg.String()
	}
	return msg.Keystroke()
}

func (m model) settingsKeysTable(w, h int) *table.Model {
	// Rows mirror the live keyMap — no cache.
	keyW := 6
	for _, entry := range actionRegistry {
		if lw := lipgloss.Width(m.primaryKeyLabel(entry.action)); lw+2 > keyW {
			keyW = lw + 2
		}
	}
	colsW := max(2, w-4)
	keyW = min(keyW, colsW-1)
	cols := []table.Column{
		{Title: "Action", Width: colsW - keyW},
		{Title: "Key", Width: keyW},
	}
	shown, start := scrollRows(actionRegistry, m.ui.settings.keysCursor, max(1, h-1))
	rows := make([]table.Row, 0, len(shown))
	for i, entry := range shown {
		cursor := "  "
		if start+i == m.ui.settings.keysCursor {
			cursor = "> "
		}
		rows = append(rows, table.Row{cursor + entry.label, m.primaryKeyLabel(entry.action)})
	}
	t := table.New(
		table.WithColumns(cols),
		table.WithRows(rows),
		table.WithHeight(h),
	)
	t.SetStyles(m.styles.tableStyles())
	t.SetHeight(h)
	// Width is load-bearing: a zero-width viewport drops every row.
	t.SetWidth(w)
	t.SetCursor(m.ui.settings.keysCursor - start)
	return &t
}

func (s *themeStyles) tableStyles() table.Styles {
	st := table.DefaultStyles()
	st.Header = st.Header.
		BorderStyle(lipgloss.NormalBorder()).
		BorderForeground(s.colorDivider).
		BorderBottom(true).
		Bold(false).
		Foreground(s.colorMutedBlue)
	st.Selected = st.Selected.
		Border(lipgloss.NormalBorder(), false, false, false, false).
		Foreground(s.colorSelectionFg).
		Background(s.colorSelectionBg)
	return st
}

func (m model) themePickerView(modalW, innerH int) string {
	s := m.ui.settings
	overrides := m.cachedThemeOverrides()
	listH := max(3, innerH-6)

	entries := (listH + 1) / 2
	shown, offset := scrollRows(settingsThemeOrder, s.themeCursor, entries)
	var rows []string
	for j, name := range shown {
		i := offset + j
		colors := resolveThemeColors(name, overrides)
		marker := "  "
		if themePresetName(s.themePreset) == themePresetName(name) {
			marker = "✓ "
		}
		bar := m.styles.swatchBar(themeSwatches(colors))
		row := " " + marker + " " + padCell(name, 14) + " " + bar
		rows = append(rows, m.styles.modalRow(row, "", s.themeCursor == i, modalW))
		if i < len(settingsThemeOrder)-1 {
			rows = append(rows, m.styles.modalRow("", "", false, modalW))
		}
	}

	var body strings.Builder
	body.WriteString("\n" + lipgloss.JoinVertical(lipgloss.Left, rows...) + "\n")
	k := m.ui.keys
	hint := m.styles.hintLine([]key.Binding{
		key.NewBinding(key.WithKeys(k.QueueUp.Keys()...), key.WithHelp(k.QueueUp.Help().Key+"/"+k.QueueDown.Help().Key, "preview")),
		withDesc(k.Select, "save"),
		withDesc(k.CloseModal, "revert"),
	}, modalW-modalContentInset)
	return m.styles.modalFrame(m.ui.width, m.ui.height, m.styles.styleModalTitle.Render("Theme"), hint, body.String(), modalW, innerH)
}

func (m model) settingsModalView() string {
	modalW := m.ui.width - 4
	innerH := max(6, m.ui.height-2)

	s := m.ui.settings

	switch s.mode {
	case settingsModeThemeOptions:
		return m.themeOptionsView(modalW, innerH)

	case settingsModeCapture:
		var body string
		if s.pendingKey == "" {
			body = "\n" + m.styles.styleTrackPopupLoading.Render("  Press any key to bind \""+settingsActionLabel(s.captureKey)+"\"") + "\n"
		} else {
			pending := m.styles.styleTrackPopupTitle.Render(shortKeyLabel([]string{s.pendingKey}))
			body = "\n  bind \"" + settingsActionLabel(s.captureKey) + "\" to " + pending + "\n"
		}
		return m.styles.modalFrame(m.ui.width, m.ui.height, m.styles.styleModalTitle.Render("Settings"),
			m.styles.styleModalHint.Render(m.styles.hintLine([]key.Binding{withDesc(m.ui.keys.Select, "confirm"), withDesc(m.ui.keys.CloseModal, "cancel")}, modalW-modalContentInset)), body, modalW, 7)

	case settingsModeTheme:
		return m.themePickerView(modalW, innerH)

	case settingsModeKeys:
		bodyRows := max(0, innerH-4)
		conflicts := sortedConflictActions(s.conflicts)
		saveErrRows := 0
		if s.saveErr != "" {
			saveErrRows = 1
		}
		conflictBudget := max(0, bodyRows-saveErrRows-3)
		shownConflicts := min(len(conflicts), maxConflictHintLines, conflictBudget)
		hasConflictOverflow := len(conflicts) > shownConflicts
		if hasConflictOverflow {
			shownConflicts = max(0, shownConflicts-1)
		}
		conflictLines := make([]string, 0, shownConflicts+1)
		for _, action := range conflicts[:shownConflicts] {
			conflictLines = append(conflictLines, m.styles.styleError.Render("⚠ conflict: "+settingsActionLabel(action)))
		}
		if hasConflictOverflow && len(conflictLines) < conflictBudget {
			conflictLines = append(conflictLines, m.styles.styleError.Render(fmt.Sprintf("⚠ %d more conflicts", len(conflicts)-shownConflicts)))
		}
		tableH := max(3, bodyRows-saveErrRows-len(conflictLines))
		_, _, contentW := modalRect(m.ui.width, m.ui.height, modalW, innerH)
		t := m.settingsKeysTable(contentW, tableH)
		var body strings.Builder
		body.WriteString(t.View())
		if s.saveErr != "" {
			body.WriteString("\n" + m.styles.styleError.Render("⚠ "+truncate(s.saveErr, contentW-2)))
		}
		for _, line := range conflictLines {
			body.WriteString("\n" + line)
		}
		return m.styles.modalFrame(m.ui.width, m.ui.height, m.styles.styleModalTitle.Render("Keybinds"),
			m.styles.styleModalHint.Render(m.styles.hintLine([]key.Binding{withDesc(m.ui.keys.Select, "rebind"), withDesc(m.ui.keys.CloseModal, "back")}, modalW-modalContentInset)), body.String(), modalW, innerH)

	default:
		bodyRows := max(0, innerH-4)
		warnings := config.Warnings()
		warningRows := 0
		if len(warnings) > 0 {
			warningRows = 1
		}
		restartNotice := restartNotice(s)
		restartRows := 0
		if restartNotice != "" {
			restartRows = 1
		}
		saveErrRows := 0
		if s.saveErr != "" {
			saveErrRows = 1
		}
		hintRows := min(1, bodyRows)
		rowBudget := max(0, bodyRows-hintRows-warningRows-saveErrRows-restartRows)
		window, start := scrollRows(settingsRootRows, s.cursor, rowBudget)
		rows := make([]string, 0, len(window))
		for offset, row := range window {
			i := start + offset
			rows = append(rows, m.styles.modalRow(row.label, row.value(m), s.cursor == i, modalW))
		}
		var body strings.Builder
		body.WriteString(lipgloss.JoinVertical(lipgloss.Left, rows...))
		if hintRows > 0 {
			body.WriteString("\n" + m.styles.styleModalHint.Render(m.styles.hintLine([]key.Binding{
				withDesc(m.ui.keys.Select, "change"),
				withDesc(m.ui.keys.VolUp, "adjust"),
				withDesc(m.ui.keys.VolDown, "adjust"),
			}, modalW-modalContentInset)))
		}
		if s.saveErr != "" {
			body.WriteString("\n" + m.styles.styleError.Render("⚠ "+truncate(s.saveErr, modalW-modalContentInset-2)))
		}
		if restartNotice != "" {
			body.WriteString("\n" + m.styles.styleModalHint.Render(truncate(restartNotice, modalW-modalContentInset-2)))
		}
		if len(warnings) > 0 {
			warning := "⚠ " + warnings[0]
			if len(warnings) > 1 {
				warning += fmt.Sprintf(" (+%d more)", len(warnings)-1)
			}
			body.WriteString("\n" + m.styles.styleError.Render(truncate(warning, modalW-modalContentInset-2)))
		}
		return m.styles.modalFrame(m.ui.width, m.ui.height, m.styles.styleModalTitle.Render("Settings"),
			m.styles.styleModalHint.Render(m.styles.hintLine([]key.Binding{m.ui.keys.CloseModal}, modalW-modalContentInset)), body.String(), modalW, innerH)
	}
}

func (m model) themeValue(preset string) string {
	colors := resolveThemeColors(preset, m.cachedThemeOverrides())
	return preset + "  " + m.styles.swatchBar(themeSwatches(colors))
}

func settingsActionLabel(action string) string {
	for _, entry := range actionRegistry {
		if entry.action == action {
			return entry.label
		}
	}
	return action
}

func settingsCrossfadeLabel(s *settingsModel) string {
	label := "off"
	if s.crossfadeEnabled {
		label = "on, " + strconv.FormatFloat(s.crossfadeSeconds, 'f', -1, 64)
	}
	return label
}

func settingsCacheLabel(s *settingsModel) string {
	label := "off"
	if s.cacheEnabled {
		label = "on, " + strconv.FormatInt(s.cacheSizeMB, 10) + "MB"
	}
	return label
}

func restartNotice(s settingsModel) string {
	switch {
	case s.restartRequiredCrossfade && s.restartRequiredCache:
		return "Changes apply after restart"
	case s.restartRequiredCrossfade:
		return "Crossfade applies after restart"
	case s.restartRequiredCache:
		return "Audio cache applies after restart"
	default:
		return ""
	}
}

func (m model) primaryKeyLabel(action string) string {
	def, ok := defaultKeysForAction(m.ui.keys, action)
	if !ok || len(def) == 0 {
		return "-"
	}
	return shortKeyLabel(def)
}

const maxConflictHintLines = 3

func (m *model) rethemeBrowseLists() {
	// In-place: SetDelegate keeps items, cursor and pagination (no teardown).
	m.browse.playlistList.SetDelegate(newCachedPlaylistDelegate(m.styles))
	m.browse.albumList.SetDelegate(newCachedPlaylistDelegate(m.styles))
	m.browse.search.list.SetDelegate(newCachedPlaylistDelegate(m.styles))
	m.browse.recentsList.SetDelegate(newCachedPlaylistDelegate(m.styles))
	applyListStyles(&m.browse.playlistList, m.styles)
	applyListStyles(&m.browse.albumList, m.styles)
	applyListStyles(&m.browse.search.list, m.styles)
	applyListStyles(&m.browse.recentsList, m.styles)
}
