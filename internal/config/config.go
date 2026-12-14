package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/joho/godotenv"
)

type Config struct {
	SpotifyClientID                string
	RedirectURI                    string
	Scopes                         []string
	DeviceName                     string
	TokenPath                      string
	SettingsPath                   string
	KeysPath                       string
	Theme                          string
	ThemePath                      string
	EnvPath                        string
	NerdFonts                      bool
	OnSongChange                   string
	LogFile                        string
	AudioCacheEnabled              bool
	AudioCacheSizeMB               int64
	AudioCacheDir                  string
	Crossfade                      bool
	CrossfadeSeconds               float64
	ImageStyle                     string
	AudioBitrate                   int
	AudioBackend                   string
	AudioDevice                    string
	DisableAutoplay                bool
	AudioNormalisationEnabled      bool
	AudioNormalisationUseAlbumGain bool
	AudioNormalisationPregain      float64
}

func LoadFromEnv() (Config, error) {
	configWarnings = nil
	loadEnvFile()

	cfg := Config{
		SpotifyClientID:                envAny("spotify_client_id", "SPOTIFY_CLIENT_ID"),
		RedirectURI:                    envDefault("spotify_redirect_uri", "http://127.0.0.1:8989/callback"),
		Scopes:                         splitCSV(envDefault("spotify_scopes", "streaming,user-read-playback-state,user-modify-playback-state,user-read-currently-playing,user-read-recently-played,playlist-read-private,playlist-read-collaborative,user-library-read")),
		DeviceName:                     envDefault("spotify_device_name", "orpheus"),
		TokenPath:                      envDefault("orpheus_token_path", defaultTokenPath()),
		SettingsPath:                   envDefault("orpheus_config_file", defaultSettingsPath()),
		KeysPath:                       envDefault("orpheus_keys_file", defaultKeysPath()),
		Theme:                          envDefault("orpheus_theme", "default"),
		ThemePath:                      envDefault("orpheus_theme_file", defaultThemePath()),
		EnvPath:                        resolveEnvFilePath(),
		NerdFonts:                      resolveNerdFonts(os.Getenv("orpheus_nerd_fonts")),
		OnSongChange:                   envDefault("orpheus_on_song_change", ""),
		LogFile:                        envDefault("orpheus_log_file", defaultLogPath()),
		AudioCacheEnabled:              envBool("orpheus_audio_cache_enabled", false),
		AudioCacheSizeMB:               envInt64("orpheus_audio_cache_size_mb", 1024),
		AudioCacheDir:                  envDefault("orpheus_audio_cache_dir", ""),
		Crossfade:                      envBool("orpheus_crossfade", false),
		CrossfadeSeconds:               envFloat64("orpheus_crossfade_seconds", 3),
		AudioBitrate:                   envAudioBitrate("orpheus_bitrate", DefaultAudioBitrate),
		AudioBackend:                   envAudioBackend("orpheus_audio_backend", DefaultAudioBackend()),
		AudioDevice:                    envAudioDevice("orpheus_audio_device", DefaultAudioDevice),
		DisableAutoplay:                envBool("orpheus_disable_autoplay", DefaultDisableAutoplay),
		AudioNormalisationEnabled:      envBool("orpheus_normalisation_enabled", DefaultNormalisationEnabled),
		AudioNormalisationUseAlbumGain: envBool("orpheus_normalisation_use_album_gain", DefaultNormalisationUseAlbumGain),
		AudioNormalisationPregain:      envNormalisationPregain("orpheus_normalisation_pregain", DefaultNormalisationPregain),
	}

	ApplyAppSettings(&cfg, LoadAppSettings(cfg.SettingsPath))

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) ValidateForAuth() error {
	if c.SpotifyClientID == "" {
		return errors.New(strings.Join([]string{
			"spotify_client_id / SPOTIFY_CLIENT_ID is not set",
			"Create a Personal app at https://developer.spotify.com/dashboard with a Spotify Premium account.",
			"Add http://127.0.0.1:8989/callback and set SPOTIFY_CLIENT_ID to the app's Client ID.",
		}, "\n"))
	}
	return nil
}

func (c Config) Validate() error {
	var errs []error
	if c.RedirectURI == "" {
		errs = append(errs, errors.New("spotify_redirect_uri must not be empty"))
	} else if err := validateRedirectURI(c.RedirectURI); err != nil {
		errs = append(errs, err)
	}
	if c.DeviceName == "" {
		errs = append(errs, errors.New("spotify_device_name must not be empty"))
	}
	if c.TokenPath == "" {
		errs = append(errs, errors.New("orpheus_token_path must not be empty"))
	}
	if len(c.Scopes) == 0 {
		errs = append(errs, errors.New("spotify_scopes must define at least one scope"))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func validateRedirectURI(redirectURI string) error {
	parsed, err := url.Parse(redirectURI)
	if err != nil {
		if hasUnbracketedIPv6HTTPAuthority(redirectURI) {
			return errors.New("spotify_redirect_uri requires HTTPS or HTTP on 127.0.0.1 or [::1]")
		}
		return errors.New("spotify_redirect_uri must be an absolute URL with a scheme and host")
	}
	if !parsed.IsAbs() || parsed.Scheme == "" || parsed.Host == "" || parsed.Hostname() == "" {
		return errors.New("spotify_redirect_uri must be an absolute URL with a scheme and host")
	}

	hostname := parsed.Hostname()
	if strings.EqualFold(hostname, "localhost") || strings.EqualFold(hostname, "localhost.") {
		return errors.New("spotify_redirect_uri cannot use localhost. Use http://127.0.0.1:8989/callback")
	}
	if strings.EqualFold(parsed.Scheme, "https") {
		return nil
	}
	if strings.EqualFold(parsed.Scheme, "http") &&
		((hostname == "127.0.0.1" && hasOptionalPort(parsed.Host, "127.0.0.1")) ||
			(hostname == "::1" && hasOptionalPort(parsed.Host, "[::1]"))) {
		return nil
	}
	return errors.New("spotify_redirect_uri requires HTTPS or HTTP on 127.0.0.1 or [::1]")
}

func hasOptionalPort(host, address string) bool {
	if host == address {
		return true
	}
	prefix := address + ":"
	if !strings.HasPrefix(host, prefix) {
		return false
	}
	port := strings.TrimPrefix(host, prefix)
	if port == "" {
		return false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func hasUnbracketedIPv6HTTPAuthority(redirectURI string) bool {
	scheme, rest, ok := strings.Cut(redirectURI, "://")
	if !ok || !strings.EqualFold(scheme, "http") {
		return false
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	return !strings.ContainsAny(rest, "[]") && strings.Contains(rest, ":") && net.ParseIP(rest) != nil
}

func envAny(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func envDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		warnConfigValue(key, raw)
		slog.Warn("invalid boolean value, using default", "key", key, "value", raw, "default", fallback)
		return fallback
	}
	return v
}

// fc-list is the proxy: nerd glyphs only render if the terminal selects a Nerd Font.
func resolveNerdFonts(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return nerdFontsInstalled()
	case "auto":
		return nerdFontsInstalled()
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		slog.Warn("invalid orpheus_nerd_fonts value, auto-detecting", "value", raw)
		return nerdFontsInstalled()
	}
}

var nerdFontsInstalled = sync.OnceValue(detectNerdFontsInstalled)

func detectNerdFontsInstalled() bool {
	out, err := exec.Command("fc-list", ":", "family").Output()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), "nerd font")
}

func envFloat64(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < 0 {
		warnConfigValue(key, raw)
		slog.Warn("invalid float value, using default", "key", key, "value", raw, "default", fallback)
		return fallback
	}
	return v
}

func envInt64(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		warnConfigValue(key, raw)
		slog.Warn("invalid integer value, using default", "key", key, "value", raw, "default", fallback)
		return fallback
	}
	return v
}

func splitCSV(input string) []string {
	parts := strings.Split(input, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

func DefaultConfigDir() (string, error) {
	if v := strings.TrimSpace(os.Getenv("ORPHEUS_CONFIG_DIR")); v != "" {
		return v, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "orpheus"), nil
}

func loadEnvFile() {
	if path := resolveEnvFilePath(); path != "" {
		if loadErr := godotenv.Load(path); loadErr != nil {
			slog.Warn("failed to parse .env file", "path", path, "error", loadErr)
		}
	}
}

func resolveEnvFilePath() string {
	if _, err := os.Stat(".env"); err == nil {
		return ".env"
	}
	dir, err := DefaultConfigDir()
	if err != nil {
		return ""
	}
	path := filepath.Join(dir, ".env")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	return ""
}

// SaveSpotifyClientID persists the user's Web API app ID without changing other
// environment entries. The file is private because it contains user config.
func SaveSpotifyClientID(path, clientID string) error {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || strings.ContainsAny(clientID, "\r\n") {
		return errors.New("invalid Spotify Client ID")
	}
	if path == "" {
		if _, err := os.Stat(".env"); err == nil {
			path = ".env"
		} else {
			dir, err := DefaultConfigDir()
			if err != nil {
				return err
			}
			path = filepath.Join(dir, ".env")
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var lines []string
	if f, err := os.Open(path); err == nil {
		s := bufio.NewScanner(f)
		for s.Scan() {
			lines = append(lines, s.Text())
		}
		readErr := s.Err()
		_ = f.Close()
		if readErr != nil {
			return readErr
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	replaced := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimPrefix(line, "export "))
		if strings.HasPrefix(trimmed, "SPOTIFY_CLIENT_ID=") || strings.HasPrefix(trimmed, "spotify_client_id=") {
			lines[i] = "SPOTIFY_CLIENT_ID=" + strconv.Quote(clientID)
			replaced = true
		}
	}
	if !replaced {
		lines = append(lines, "SPOTIFY_CLIENT_ID="+strconv.Quote(clientID))
	}
	content := strings.Join(lines, "\n") + "\n"
	tmp, err := os.CreateTemp(filepath.Dir(path), ".env-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.WriteString(tmp, content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("save Spotify Client ID: %w", err)
	}
	return nil
}

var configWarnings []string

func warnConfigValue(key, value string) {
	configWarnings = append(configWarnings, key+" = "+value+" ignored (invalid value)")
}

// Warnings preserves load order for the settings UI.
func Warnings() []string {
	return append([]string(nil), configWarnings...)
}

func defaultTokenPath() string {
	dir, err := DefaultConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return ".orpheus-token.json"
	}
	return filepath.Join(dir, "token.json")
}

func defaultKeysPath() string {
	dir, err := DefaultConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return "keys.json"
	}
	return filepath.Join(dir, "keys.json")
}

func defaultThemePath() string {
	dir, err := DefaultConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return "theme.json"
	}
	return filepath.Join(dir, "theme.json")
}

func defaultLogPath() string {
	dir, err := DefaultConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Join(dir, "orpheus.log")
}
