# Configuration

Orpheus stores settings, themes, key bindings, and credentials in its config directory. It creates files when needed and preserves unrelated user settings.

## Config directory and files

`ORPHEUS_CONFIG_DIR` selects the config directory when set. Otherwise Orpheus uses the platform config location:

- Linux: `$XDG_CONFIG_HOME/orpheus`, or `~/.config/orpheus` when `XDG_CONFIG_HOME` is unset.
- macOS: `~/Library/Application Support/orpheus`.

| File | Purpose |
| --- | --- |
| `.env` | Spotify Client ID and environment overrides |
| `config.json` | Settings managed by the Settings modal |
| `theme.json` | Theme overrides |
| `keys.json` | Key binding overrides |
| `token.json` | Spotify Web API catalog login from `orpheus auth login` |
| `state.json` | Spotify playback session credentials from the player sign-in |
| `orpheus.log` | Application log (unless `ORPHEUS_LOG_FILE` overrides it) |

The catalog and playback credentials are separate by design. The Web API uses PKCE and stores its token in `token.json`; the playback engine has its own sign-in and stores its session in `state.json`. A public Spotify desktop Client ID caused rate-limit and performance problems, so Orpheus requires your own Spotify app's `SPOTIFY_CLIENT_ID` and keeps both flows. Having either file only confirms that a local file exists; it does not prove the credentials are valid or that playback is ready.

Deleting `token.json` requires `orpheus auth login` again for catalog access. Deleting `state.json` makes the player request its playback sign-in again. Removing `theme.json` or `keys.json` restores that file's defaults.

## First-time setup and diagnostics

Create a Personal app in the [Spotify Developer Dashboard](https://developer.spotify.com/dashboard/) with a Spotify Premium account. Register `http://127.0.0.1:8989/callback`. If asked to choose an API, select Web API only. The owner already has access. Add up to five other users in User Management. Set your Client ID in `.env`, or start Orpheus and use its in-app setup prompt to enter and save it. The setup writes the Client ID to the selected `.env` without discarding other lines. See the [tutorial](../tutorial.md) for setup steps and playback troubleshooting.

`orpheus auth login` authorizes the Web API catalog. The player's first playback connection uses the separate playback sign-in. Both are needed for full catalog and playback use. See the [tutorial](../tutorial.md) for the sequence and why the logins stay separate.

`orpheus check` first reports local config warnings and whether `token.json` and `state.json` exist, then runs Spotify API checks if the catalog token is present. Presence is not credential validation or a playback readiness test. `orpheus --version` (also `-v` or `version`) prints the build version.

## `.env` loading and saving

Orpheus loads one `.env` file: it checks the current working directory first, then the config directory. Existing process environment variables take precedence over values loaded from the file. For a globally installed binary, keep `.env` in the config directory so it works from any working directory.

The in-app Client ID setup can create or update the selected `.env` atomically and preserves its other lines. A `.env` beside the repository is gitignored; never commit Client IDs, tokens, or other credentials.

## Key bindings (`keys.json`)

Every listed action can be rebound in **Settings → Keybinds** (`o`) or in `keys.json`. Each value may be one string or an array of strings; arrays assign aliases. The file only needs actions you want to override. Named keys and modifiers are lowercase, such as `ctrl+f`, `f3`, `tab`, or `up`; printable character keys are case-sensitive (for example, `x` vs `X`). The `quit` action always retains `ctrl+c`, even if you omit it from the override.

| Action | Default key(s) |
| --- | --- |
| `play_pause` | `space` |
| `next` | `n` |
| `prev` | `p` |
| `shuffle` | `s` |
| `loop` | `l` |
| `vol_up` | `+`, `=` |
| `vol_down` | `-` |
| `seek_back` | `left` |
| `seek_fwd` | `right` |
| `tab` | `tab` |
| `tab_prev` | `shift+tab` |
| `tab_1` | `1` |
| `tab_2` | `2` |
| `tab_3` | `3` |
| `tab_4` | `4` |
| `tab_5` | `5` |
| `jump_context` | `g` |
| `refresh` | `r` |
| `filter` | `/` |
| `search` | `ctrl+f`, `ctrl+l`, `f3` |
| `select` | `enter`, `return` |
| `toggle_help` | `?` |
| `settings` | `o` |
| `close_modal` | `esc` |
| `quit` | `q`, `ctrl+c` (always retained) |
| `queue_up` | `up`, `k` |
| `queue_down` | `down`, `j` |
| `queue_jump` | `enter`, `return` |
| `queue_add` | `a` |
| `queue_remove` | `x`, `d` |
| `queue_clear` | `X` |
| `queue_move_up` | `[` |
| `queue_move_down` | `]` |

```json
{
  "search": ["ctrl+f", "ctrl+l", "f3"],
  "filter": "/",
  "queue_remove": ["x", "d"]
}
```

Spotify Search opens the Search tab. `/` filters the current local list. Some terminals reserve `ctrl+l` for screen redraw; `ctrl+f` and `f3` are alternatives.

## `config.json`

Settings changed in the modal are written here. A value present in `config.json` takes precedence over its environment fallback; omitted values continue to use the environment or defaults.

```json
{
  "crossfade": { "enabled": true, "seconds": 4 },
  "audio_cache": { "enabled": true, "size_mb": 2048 },
  "images": { "style": "pixelated" },
  "audio": {
    "bitrate": 320,
    "backend": "pulseaudio",
    "device": "default",
    "disable_autoplay": false,
    "normalisation_enabled": true,
    "normalisation_use_album_gain": false,
    "normalisation_pregain": 0
  }
}
```

The optional `"audio"` section controls playback quality, output backend, autoplay, and ReplayGain loudness normalization (`config.json` overrides `orpheus_*` environment variables, which override built-in defaults; omitted keys inherit the environment or default). Changes under `"audio"` are applied when creating the playback engine, so restart Orpheus for updates to take effect:

- `bitrate`: `96`, `160` (default), or `320` kbps. Requesting `320` kbps requires Spotify Premium and stream availability for that track/session; if unavailable, playback uses the best supported format Spotify offers.
- `backend`: `pulseaudio` or `alsa` on Linux (default `pulseaudio`); `audio-toolbox` or `pulseaudio` on macOS (default `audio-toolbox`).
- `device`: non-empty ALSA audio output device name (applies to the `alsa` backend; default `"default"`).
- `disable_autoplay`: when `true`, playback stops after the context/queue ends instead of rolling over to Spotify autoplay recommendations (default `false`).
- `normalisation_enabled`: enable ReplayGain loudness normalization (default `true`).
- `normalisation_use_album_gain`: normalize using album gain instead of track gain (default `false`).
- `normalisation_pregain`: gain offset in dB from `-12` to `12` (default `0`).

The **Images** setting selects `rendered` or `pixelated` cover art. `rendered` uses Kitty graphics when supported, with the half-block ANSI renderer as a fallback. `pixelated` uses half-block ANSI art. This applies to the large cover and Search/Recents thumbnails. Kitty graphics in tmux require `set -g allow-passthrough on` (tmux 3.3+); Orpheus wraps Kitty sequences for tmux when `$TMUX` is set.

An explicit `config.json` image style wins over `ORPHEUS_IMAGE_PROTOCOL`. Without an explicit style, the environment can force `kitty`, `ansi`, or `none`.

## Environment variables

### Spotify app

| Variable | Default | Purpose |
| --- | --- | --- |
| `SPOTIFY_CLIENT_ID` | required | Personal app Client ID from the [developer dashboard](https://developer.spotify.com/dashboard/) |
| `spotify_redirect_uri` | `http://127.0.0.1:8989/callback` | Use the same URI in Orpheus and the Dashboard. Use HTTPS or HTTP on `127.0.0.1` or `[::1]`. Use an explicit loopback IP and port for local sign-in. |
| `spotify_scopes` | `streaming,user-read-playback-state,user-modify-playback-state,user-read-currently-playing,user-read-recently-played,playlist-read-private,playlist-read-collaborative,user-library-read` | Comma-separated Web API scopes |
| `spotify_device_name` | `orpheus` | Device name shown in Spotify's device picker |

### Playback and hooks

| Variable | Default | Purpose |
| --- | --- | --- |
| `orpheus_crossfade` | `false` | Enable crossfade |
| `orpheus_crossfade_seconds` | `3` | Crossfade duration, 0–30 seconds |
| `orpheus_audio_cache_enabled` | `false` | Enable encrypted on-disk audio cache |
| `orpheus_audio_cache_size_mb` | `1024` | Cache limit, 64–4096 MB |
| `orpheus_audio_cache_dir` | platform cache directory | Optional cache location; by default `os.UserCacheDir()/orpheus/audio-cache` (`~/.cache/orpheus/audio-cache` on Linux and `~/Library/Caches/orpheus/audio-cache` on macOS). If the user cache directory cannot be resolved, Orpheus falls back to `<config-dir>/cache/audio`. |
| `orpheus_bitrate` | `160` | Stream bitrate in kbps (`96`, `160`, or `320`; `320` depends on Spotify Premium and format availability) |
| `orpheus_audio_backend` | `pulseaudio` (Linux), `audio-toolbox` (macOS) | Audio output backend (`pulseaudio` or `alsa` on Linux; `audio-toolbox` or `pulseaudio` on macOS) |
| `orpheus_audio_device` | `default` | Audio output device name for the `alsa` backend (non-empty trimmed string) |
| `orpheus_disable_autoplay` | `false` | Disable Spotify autoplay radio after the queue finishes |
| `orpheus_normalisation_enabled` | `true` | Enable loudness normalization |
| `orpheus_normalisation_use_album_gain` | `false` | Use album gain instead of track gain for loudness normalization |
| `orpheus_normalisation_pregain` | `0` | Loudness pregain offset in dB (`-12` to `12`) |
| `orpheus_on_song_change` | empty | Optional command template run after a track change |

For `orpheus_on_song_change`, `{track}`, `{artist}`, and `{id}` are replaced with the current track name, artist, and Spotify track ID. The command also receives `ORPHEUS_TRACK`, `ORPHEUS_ARTIST`, and `ORPHEUS_TRACK_ID` environment variables. Orpheus splits the expanded string on whitespace into an executable and arguments; it does not interpret shell quoting, pipes, or other shell syntax. The command has a 10-second timeout, and its stdout and stderr are discarded so they do not corrupt the terminal display.

### Appearance

| Variable | Default | Purpose |
| --- | --- | --- |
| `orpheus_theme` | `default` | Theme preset name ([theming guide](theming.md)) |
| `orpheus_theme_file` | `<config-dir>/theme.json` | Theme file path |
| `orpheus_keys_file` | `<config-dir>/keys.json` | Key binding file path |
| `orpheus_nerd_fonts` | `auto` | `auto`, `true`, or `false`; `auto` detects Nerd Fonts through `fc-list`. Invalid values are logged and fall back to auto-detection. |
| `ORPHEUS_IMAGE_PROTOCOL` | automatic | Force `kitty`, `ansi`, or `none` when `config.json` does not set an image style |

### Files and logging

| Variable | Default | Purpose |
| --- | --- | --- |
| `orpheus_config_file` | `<config-dir>/config.json` | Settings file path |
| `orpheus_token_path` | `<config-dir>/token.json` | Web API token path |
| `orpheus_log_file` | `<config-dir>/orpheus.log` | Application log path; `ORPHEUS_LOG_FILE` takes precedence when set |

## Invalid values

Invalid settings such as `orpheus_crossfade_seconds=abc`, unsupported `orpheus_bitrate`/`audio.bitrate`, unsupported `audio.backend`, blank `audio.device`, or out-of-range `normalisation_pregain` fall back to defaults and appear as warnings from the Settings modal and `orpheus check`. Invalid values for `orpheus_nerd_fonts` are logged and use automatic detection; they are not included in `config.Warnings()`.

## See also

- [Tutorial](../tutorial.md) — first-time setup
- [Theming](theming.md) — themes and the options editor
