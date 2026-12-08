package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

func TestQueueRowCursorMarkerAtAllWidths(t *testing.T) {
	// Selected rows need a non-color marker; unselected keep the lead space.
	st := buildThemeStyles(themePresetState("default"))
	for _, w := range []int{7, 8, 9, 28, 39, 40, 80} {
		grid := queueGridFor(w, false)
		sel := grid.row(st, w, 1, "Title", "Artist", 225000, true, false)
		plain := grid.row(st, w, 1, "Title", "Artist", 225000, false, false)
		if lipgloss.Width(sel) != lipgloss.Width(plain) {
			t.Fatalf("w=%d: marker must not change row width", w)
		}
		if !strings.Contains(sel, ">") {
			t.Fatalf("w=%d: selected row carries no marker: %q", w, sel)
		}
		if strings.HasPrefix(plain, ">") {
			t.Fatalf("w=%d: unselected row must not carry a marker: %q", w, plain)
		}
	}
}

func TestQueueRowNeverExceedsPaneWidth(t *testing.T) {
	st := buildThemeStyles(themePresetState("default"))
	long := strings.Repeat("abcdefghij", 8)
	for _, w := range []int{7, 8, 9, 28, 30, 39, 40, 80} {
		grid := queueGridFor(w, false)
		for _, selected := range []bool{false, true} {
			row := grid.row(st, w, 1, long, long, 225000, selected, false)
			if got := lipgloss.Width(row); got > w {
				t.Fatalf("w=%d selected=%v: queue row width %d exceeds pane", w, selected, got)
			}
		}
	}
}

func TestQueueGutterAppearsOnlyForManualItems(t *testing.T) {
	styles := buildThemeStyles(themePresetState("default"))
	ascii := buildThemeStyles(themePresetState("default"))
	ascii.colorProfile = colorprofile.Ascii
	for _, width := range []int{7, 8, 9, 28, 64, 80} {
		plain := queueGridFor(width, false)
		manual := queueGridFor(width, true)
		if plain.queuedW != 0 || manual.queuedW != 1 {
			t.Fatalf("width %d queued gutters = %d/%d, want 0/1", width, plain.queuedW, manual.queuedW)
		}
		if width <= 9 && manual.titleW != width-2 {
			t.Fatalf("width %d tiny queued titleW=%d, want %d", width, manual.titleW, width-2)
		}
		if width == 28 && manual.durW == 0 {
			t.Fatalf("width 28 queued grid dropped duration column: %+v", manual)
		}
		contextRow := ansi.Strip(manual.row(styles, width, 1, "Context", "Artist", 225000, false, false))
		manualRow := ansi.Strip(manual.row(styles, width, 2, "Manual", "Artist", 225000, false, true))
		asciiRow := ansi.Strip(manual.row(ascii, width, 2, "Manual", "Artist", 225000, true, true))
		if len(contextRow) < 2 || contextRow[1] != ' ' {
			t.Fatalf("context row gutter is not blank: %q", contextRow)
		}
		if len(manualRow) < 2 || manualRow[1] != '+' {
			t.Fatalf("manual row gutter = %q, want '+' after cursor", manualRow)
		}
		if !strings.HasPrefix(asciiRow, ">+") {
			t.Fatalf("width %d ASCII queued selected row = %q, want '>+' prefix", width, asciiRow)
		}
		if got := lipgloss.Width(manualRow); got != width {
			t.Fatalf("width %d manual row occupies %d cells", width, got)
		}
		if width >= 10 {
			hdr := ansi.Strip(manual.header(styles))
			if titleIdx, rowIdx := strings.Index(hdr, "Title"), strings.Index(manualRow, "Manual"); titleIdx != rowIdx {
				t.Fatalf("width %d header Title col %d != row Title col %d (%q vs %q)", width, titleIdx, rowIdx, hdr, manualRow)
			}
		}
	}
}

func TestQueueRowAsciiSelectionMarkerAndUnicodeFit(t *testing.T) {
	st := buildThemeStyles(themePresetState("default"))
	st.colorProfile = colorprofile.Ascii
	title := "界e\u0301 🎵 mixed-width title"
	for _, w := range []int{7, 8, 9, 28, 39, 40} {
		grid := queueGridFor(w, false)
		selected := grid.row(st, w, 1, title, "歌手 artist", 225000, true, false)
		plain := grid.row(st, w, 1, title, "歌手 artist", 225000, false, false)
		if got := lipgloss.Width(selected); got != w {
			t.Errorf("w=%d: selected row width=%d, want %d", w, got, w)
		}
		if !strings.HasPrefix(ansi.Strip(selected), ">") {
			t.Errorf("w=%d: ASCII selection lacks a visible marker: %q", w, selected)
		}
		if strings.HasPrefix(ansi.Strip(plain), ">") {
			t.Errorf("w=%d: unselected row has a cursor marker: %q", w, plain)
		}
		if strings.Count(selected, "\n") != 0 {
			t.Errorf("w=%d: Unicode queue row wrapped: %q", w, selected)
		}
	}
}

// Hour-plus durations overflowed the shrunk duration column and the panel
// clipped the queue bottom; the cell truncates like every other.
func TestQueueRowLongDurationsFitPaneWidth(t *testing.T) {
	st := buildThemeStyles(themePresetState("default"))
	long := strings.Repeat("abcdefghij", 8)
	for _, w := range []int{28, 30, 39, 40, 50} {
		for _, durMS := range []int{3721000, 360000000} {
			grid := queueGridFor(w, false)
			for _, selected := range []bool{false, true} {
				row := grid.row(st, w, 1, long, long, durMS, selected, false)
				if got := lipgloss.Width(row); got != w {
					t.Errorf("w=%d dur=%d selected=%v: row width %d, want %d", w, durMS, selected, got, w)
				}
				if strings.Count(row, "\n") != 0 {
					t.Errorf("w=%d dur=%d selected=%v: row spans lines", w, durMS, selected)
				}
			}
		}
	}
}

func TestQueueRowCursorGlyphOptions(t *testing.T) {
	// plain is the accepted color-only trade (no lead mark); no option may
	// shift row width.
	want := map[string]string{
		"arrow": ">",
		"note":  "♪",
		"dot":   "●",
		"play":  "▶",
		"plain": "",
	}
	for _, glyph := range glyphQueueCursorChoices {
		mark, ok := want[glyph]
		if !ok {
			t.Fatalf("untested cursor glyph %q: extend the pin", glyph)
		}
		base := themePresetState("default")
		base.glyphs.QueueCursor = glyph
		st := buildThemeStyles(base)
		st.colorProfile = colorprofile.TrueColor
		for _, w := range []int{39, 40, 80} {
			grid := queueGridFor(w, false)
			sel := ansi.Strip(grid.row(st, w, 1, "Title", "Artist", 225000, true, false))
			plain := ansi.Strip(grid.row(st, w, 1, "Title", "Artist", 225000, false, false))
			if lipgloss.Width(sel) != lipgloss.Width(plain) {
				t.Fatalf("glyph %q w=%d: cursor must not change row width", glyph, w)
			}
			if mark == "" {
				if strings.HasPrefix(sel, ">") || strings.Contains(sel, "♪●▶") {
					t.Fatalf("glyph %q w=%d: plain must carry no lead mark: %q", glyph, w, sel)
				}
				continue
			}
			if !strings.HasPrefix(sel, mark) {
				t.Fatalf("glyph %q w=%d: selected row must lead with %q: %q", glyph, w, mark, sel)
			}
		}
	}
}
