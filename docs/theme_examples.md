# Theme examples

Copy any block into `<config-dir>/theme.json` and restart Orpheus. The config directory is `$XDG_CONFIG_HOME/orpheus` (or `~/.config/orpheus`) on Linux, `~/Library/Application Support/orpheus` on macOS, or the value of `ORPHEUS_CONFIG_DIR`. Or paste the values into the Theme options editor and save from there — same result.

See [theming](theming.md) for what every key does.

## A preset with a solid background

One uniform page surface — no lifted header band, modal boxes flattened into the page color:

```json
{
  "preset": "tokyo_night",
  "backgrounds": { "style": "solid" }
}
```

## A transparent background

Nothing painted behind the frame — your terminal's own background shows through:

```json
{
  "preset": "tokyo_night",
  "backgrounds": { "style": "transparent" }
}
```

## Custom accent

Keep the preset, change the accent. The light accent is derived from it:

```json
{
  "preset": "catppuccin",
  "blue": "#F5A97F",
  "blue_light": "#FABDA4"
}
```

## Square and sharp

ASCII borders, line progress bars, and a dot queue marker:

```json
{
  "preset": "gruvbox",
  "glyphs": {
    "border": "ascii",
    "queue_cursor": "dot",
    "play_pause": "ascii",
    "bar": "line"
  },
  "typography": { "bold_titles": true, "italic_descriptions": false },
  "cover": { "frame": "thick" }
}
```

## Warm dark page

The page color drives the whole frame as one uniform surface:

```json
{
  "preset": "kanagawa",
  "page": "#17130E",
  "backgrounds": { "style": "solid" }
}
```

Set `panel` too if you want modal boxes in a specific color instead of the derived one:

```json
{
  "preset": "kanagawa",
  "page": "#17130E",
  "panel": "#241D14"
}
```

## Everything custom

A full theme from scratch, no preset dependency left:

```json
{
  "preset": "default",
  "blue": "#E06C75",
  "blue_light": "#F0959C",
  "off_white": "#DCD7CF",
  "gray": "#8B857D",
  "muted_blue": "#9E8878",
  "dim_blue": "#3B3630",
  "divider": "#2C2823",
  "error": "#D16552",
  "scrim": "#141210",
  "selection_fg": "#DCD7CF",
  "selection_bg": "#43362E",
  "page": "#12100D",
  "glyphs": {
    "border": "double",
    "queue_cursor": "play",
    "play_pause": "bold",
    "spinner": "points",
    "bar": "block"
  },
  "typography": { "bold_titles": true, "italic_descriptions": true },
  "cover": { "frame": "rounded" },
  "backgrounds": { "style": "solid" }
}
```

## ANSI only (for limited terminals)

Uses terminal palette indices instead of hex. Note the page must be hex for the terminal-background sync above to work — a fully ANSI theme keeps its frame but the padding around the grid stays the terminal default:

```json
{
  "preset": "minimal",
  "glyphs": { "border": "ascii", "queue_cursor": "arrow" }
}
```

Remember hex and ANSI can be mixed in the same theme, one per color.
