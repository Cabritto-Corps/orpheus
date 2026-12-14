# First-time setup

Spotify Premium is required to use Orpheus for playback and to own a Personal Spotify app for the Web API. It uses two sign-ins: a PKCE Web API login saved as `token.json`, and a separate playback-engine login saved as `state.json`. A public Spotify desktop Client ID caused rate-limit and performance problems, so these flows cannot be combined behind a shared public ID.

## 1. Install and check the binary

Download the latest release from the [releases page](https://github.com/Cabritto-Corps/orpheus/releases) or build from source. Check the installed version with `orpheus --version` (`-v` and `version` are aliases). The installer puts starter files in the platform config directory; see [configuration](docs/config.md#config-directory-and-files) for Linux, macOS, XDG, and `ORPHEUS_CONFIG_DIR` paths.

## 2. Create a Spotify app

Open the [Developer Dashboard](https://developer.spotify.com/dashboard/) and choose **Create app**. Enter an app name and description, then:

- Add `http://127.0.0.1:8989/callback` under **Redirect URIs**.
- Select **Web API** only if asked to choose an API.
- Accept the developer terms and design guidelines, then save.

On the app overview, copy the **Client ID**. The owner already has access. To share the app, add up to five other Spotify users by name and email in **User Management**. Someone outside that list can authorize but receives a 403 from the Web API.

## 3. Enter your Client ID and authorize the Web API

Copy the app's Client ID. Start `orpheus`; if no Client ID or usable catalog token exists, the in-app setup guides you through entering it and authorizing the Web API. You can also set it yourself in `.env`:

```sh
SPOTIFY_CLIENT_ID=your_client_id_here
```

The current-directory `.env` is checked before the config-directory `.env`. Orpheus can save the Client ID from in-app setup while preserving other lines in the selected file. For manual Web API authorization, run `orpheus auth login`.

## 4. Sign in to playback

On the first player connection, complete the separate playback-engine sign-in shown by Orpheus. It saves its own playback session in `state.json`. The catalog and playback sign-ins are independent; a successful catalog login alone does not make playback ready.

### Playback troubleshooting

If `orpheus.log` shows `failed retrieving aes key with code 1` (Spotify `AesKeyError`) on a paid account, Spotify may require PlayPlay for that account. This has been reported on newer accounts even with Spotify Premium. Changing bitrate or signing in again has not resolved reported account-wide refusals. Code 2 can indicate Spotify throttling. Wait before retrying. See [go-librespot issue 279](https://github.com/devgianlu/go-librespot/issues/279), [librespot issue 1649](https://github.com/librespot-org/librespot/issues/1649), and [go-librespot PR 456](https://github.com/devgianlu/go-librespot/pull/456).

## 5. Use the player

Press `?` to see the active key bindings or `o` → **Keybinds** to change them. `ctrl+f` opens Spotify Search (`ctrl+l` and `f3` are aliases); `/` filters the current library list. In Search, type a query, use `↑` / `↓` to browse, and `enter` to play without leaving results. `tab` switches tabs. `orpheus check` reports local configuration warnings, credential-file presence, and catalog API access when a token exists; it does not validate playback-session readiness.

When testing source changes, run `make build` and restart the binary from the checkout rather than an older installed executable. See [configuration](docs/config.md) for settings, environment variables, and key bindings.
