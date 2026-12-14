package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validConfig() Config {
	return Config{
		RedirectURI: "http://127.0.0.1:8989/callback",
		DeviceName:  "test",
		TokenPath:   "/tmp/token.json",
		Scopes:      []string{"streaming"},
	}
}

func TestValidateOK(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}
}

func TestValidateRejectsEmptyRedirectURI(t *testing.T) {
	cfg := validConfig()
	cfg.RedirectURI = ""
	err := cfg.Validate()
	if err == nil || err.Error() != "spotify_redirect_uri must not be empty" {
		t.Fatalf("Validate() error = %v, want empty redirect diagnostic", err)
	}
}

func TestValidateRedirectURIs(t *testing.T) {
	tests := []struct {
		name string
		uri  string
		want string
	}{
		{name: "default IPv4 loopback", uri: "http://127.0.0.1:8989/callback"},
		{name: "IPv4 without port", uri: "http://127.0.0.1/callback"},
		{name: "custom IPv4 port", uri: "http://127.0.0.1:4321/callback"},
		{name: "mixed-case HTTP", uri: "HtTp://127.0.0.1:8989/callback"},
		{name: "bracketed IPv6 loopback", uri: "http://[::1]/callback"},
		{name: "bracketed IPv6 loopback with port", uri: "http://[::1]:8989/callback"},
		{name: "HTTPS hostname", uri: "https://example.com/callback"},
		{name: "mixed-case HTTPS", uri: "HTTPS://example.com/callback"},
		{name: "relative URL", uri: "/callback", want: "spotify_redirect_uri must be an absolute URL with a scheme and host"},
		{name: "missing scheme", uri: "127.0.0.1:8989/callback", want: "spotify_redirect_uri must be an absolute URL with a scheme and host"},
		{name: "missing host", uri: "https:///callback", want: "spotify_redirect_uri must be an absolute URL with a scheme and host"},
		{name: "malformed URL", uri: "http://%zz/callback", want: "spotify_redirect_uri must be an absolute URL with a scheme and host"},
		{name: "localhost", uri: "http://localhost:8989/callback", want: "spotify_redirect_uri cannot use localhost. Use http://127.0.0.1:8989/callback"},
		{name: "mixed-case localhost over HTTPS", uri: "HTTPS://LOCALHOST/callback", want: "spotify_redirect_uri cannot use localhost. Use http://127.0.0.1:8989/callback"},
		{name: "localhost root dot", uri: "https://localhost./callback", want: "spotify_redirect_uri cannot use localhost. Use http://127.0.0.1:8989/callback"},
		{name: "non-loopback HTTP", uri: "http://example.com/callback", want: "spotify_redirect_uri requires HTTPS or HTTP on 127.0.0.1 or [::1]"},
		{name: "alternate IPv4 loopback", uri: "http://127.0.0.2:8989/callback", want: "spotify_redirect_uri requires HTTPS or HTTP on 127.0.0.1 or [::1]"},
		{name: "unsupported scheme", uri: "ftp://127.0.0.1:8989/callback", want: "spotify_redirect_uri requires HTTPS or HTTP on 127.0.0.1 or [::1]"},
		{name: "unbracketed IPv6", uri: "http://::1/callback", want: "spotify_redirect_uri requires HTTPS or HTTP on 127.0.0.1 or [::1]"},
		{name: "empty explicit port", uri: "http://127.0.0.1:/callback", want: "spotify_redirect_uri requires HTTPS or HTTP on 127.0.0.1 or [::1]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.RedirectURI = tt.uri
			err := cfg.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want success", err)
				}
				if cfg.RedirectURI != tt.uri {
					t.Fatalf("Validate() changed RedirectURI to %q", cfg.RedirectURI)
				}
				return
			}
			if err == nil || err.Error() != tt.want {
				t.Fatalf("Validate() error = %v, want %q", err, tt.want)
			}
			if strings.Contains(err.Error(), tt.uri) {
				t.Fatalf("validation error echoed the redirect URI: %v", err)
			}
		})
	}
}

func TestValidateRejectsEmptyDeviceName(t *testing.T) {
	cfg := validConfig()
	cfg.DeviceName = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for empty device name")
	}
}

func TestValidateRejectsEmptyTokenPath(t *testing.T) {
	cfg := validConfig()
	cfg.TokenPath = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for empty token path")
	}
}

func TestValidateRejectsEmptyScopes(t *testing.T) {
	cfg := validConfig()
	cfg.Scopes = nil
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for empty scopes")
	}
}

func TestValidateMultipleErrors(t *testing.T) {
	cfg := validConfig()
	cfg.RedirectURI = ""
	cfg.DeviceName = ""
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "spotify_redirect_uri must not be empty") || !strings.Contains(err.Error(), "spotify_device_name must not be empty") {
		t.Fatalf("Validate() did not retain joined diagnostics: %v", err)
	}
}

func TestValidateForAuthRequiresClientID(t *testing.T) {
	cfg := validConfig()
	err := cfg.ValidateForAuth()
	want := "spotify_client_id / SPOTIFY_CLIENT_ID is not set\n" +
		"Create a Personal app at https://developer.spotify.com/dashboard with a Spotify Premium account.\n" +
		"Add http://127.0.0.1:8989/callback and set SPOTIFY_CLIENT_ID to the app's Client ID."
	if err == nil || err.Error() != want {
		t.Fatalf("ValidateForAuth() = %v, want %q", err, want)
	}
}

func TestValidateForAuthOK(t *testing.T) {
	cfg := validConfig()
	cfg.SpotifyClientID = "abc123"
	if err := cfg.ValidateForAuth(); err != nil {
		t.Fatalf("expected valid, got: %v", err)
	}
}

func TestEnvBool(t *testing.T) {
	t.Setenv("EBT", "true")
	if !envBool("EBT", false) {
		t.Fatal("expected true")
	}

	t.Setenv("EBF", "false")
	if envBool("EBF", true) {
		t.Fatal("expected false")
	}

	if !envBool("EB_EMPTY_NEVER_SET_12345", true) {
		t.Fatal("expected fallback for unset var")
	}

	t.Setenv("EBBAD", "notabool")
	if envBool("EBBAD", false) {
		t.Fatal("expected fallback (false) on parse error")
	}
}

func TestSplitCSV(t *testing.T) {
	got := splitCSV("a, b, c")
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("unexpected: %v", got)
	}

	got = splitCSV(",,")
	if len(got) != 0 {
		t.Fatalf("expected empty, got %v", got)
	}

	got = splitCSV("single")
	if len(got) != 1 || got[0] != "single" {
		t.Fatalf("unexpected: %v", got)
	}
}

func TestLoadEnvFileFallsBackToConfigDir(t *testing.T) {
	tmp := t.TempDir()
	configDir := filepath.Join(tmp, "orpheus")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(configDir, ".env")
	if err := os.WriteFile(envPath, []byte("ORPHEUS_TEST_FROM_CONFIG_DIR=from-config-env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORPHEUS_CONFIG_DIR", configDir)
	os.Unsetenv("ORPHEUS_TEST_FROM_CONFIG_DIR")

	emptyDir := t.TempDir()
	t.Chdir(emptyDir)

	loadEnvFile()

	if got := os.Getenv("ORPHEUS_TEST_FROM_CONFIG_DIR"); got != "from-config-env" {
		t.Fatalf("expected env var from config-dir .env, got %q", got)
	}
}

func TestSaveSpotifyClientIDPreservesEnvEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("# keep this\nOTHER_SETTING=hello\nSPOTIFY_CLIENT_ID=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveSpotifyClientID(path, "new-client-id"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{"# keep this", "OTHER_SETTING=hello", `SPOTIFY_CLIENT_ID="new-client-id"`} {
		if !strings.Contains(got, want) {
			t.Errorf("saved env missing %q: %s", want, got)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected private .env mode 0600, stat=%v err=%v", info, err)
	}
}

func TestLoadEnvFileCwdTakesPrecedence(t *testing.T) {
	tmp := t.TempDir()
	configDir := filepath.Join(tmp, "orpheus")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, ".env"), []byte("ORPHEUS_PRECEDENCE_TEST=from-config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cwdDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwdDir, ".env"), []byte("ORPHEUS_PRECEDENCE_TEST=from-cwd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORPHEUS_CONFIG_DIR", configDir)
	os.Unsetenv("ORPHEUS_PRECEDENCE_TEST")
	t.Chdir(cwdDir)

	loadEnvFile()

	if got := os.Getenv("ORPHEUS_PRECEDENCE_TEST"); got != "from-cwd" {
		t.Fatalf("expected cwd .env to take precedence, got %q", got)
	}
}

func TestDefaultConfigDirRespectsEnv(t *testing.T) {
	t.Setenv("ORPHEUS_CONFIG_DIR", "/custom/orpheus")
	got, err := DefaultConfigDir()
	if err != nil || got != "/custom/orpheus" {
		t.Fatalf("expected /custom/orpheus, got %q err=%v", got, err)
	}
}

func TestAudioCacheEnvParsing(t *testing.T) {
	t.Setenv("orpheus_audio_cache_enabled", "true")
	t.Setenv("orpheus_audio_cache_size_mb", "2048")
	t.Setenv("orpheus_audio_cache_dir", "/tmp/orpheus-cache-test")

	t.Setenv("ORPHEUS_CONFIG_DIR", t.TempDir())

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if !cfg.AudioCacheEnabled {
		t.Fatal("expected audio cache enabled")
	}
	if cfg.AudioCacheSizeMB != 2048 {
		t.Fatalf("AudioCacheSizeMB = %d, want 2048", cfg.AudioCacheSizeMB)
	}
	if cfg.AudioCacheDir != "/tmp/orpheus-cache-test" {
		t.Fatalf("AudioCacheDir = %q", cfg.AudioCacheDir)
	}
}

func TestAudioCacheEnvDefaults(t *testing.T) {
	os.Unsetenv("orpheus_audio_cache_enabled")
	os.Unsetenv("orpheus_audio_cache_size_mb")

	t.Setenv("ORPHEUS_CONFIG_DIR", t.TempDir())

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.AudioCacheEnabled {
		t.Fatal("audio cache must default to disabled")
	}
	if cfg.AudioCacheSizeMB != 1024 {
		t.Fatalf("AudioCacheSizeMB default = %d, want 1024", cfg.AudioCacheSizeMB)
	}
}

func TestAudioCacheEnvMalformedFallsBack(t *testing.T) {
	t.Setenv("orpheus_audio_cache_enabled", "true")
	t.Setenv("orpheus_audio_cache_size_mb", "lots")

	t.Setenv("ORPHEUS_CONFIG_DIR", t.TempDir())

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.AudioCacheSizeMB != 1024 {
		t.Fatalf("malformed size should fall back to default, got %d", cfg.AudioCacheSizeMB)
	}
}

func TestCrossfadeEnvParsing(t *testing.T) {
	t.Setenv("orpheus_crossfade", "true")
	t.Setenv("orpheus_crossfade_seconds", "6.5")

	t.Setenv("ORPHEUS_CONFIG_DIR", t.TempDir())

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if !cfg.Crossfade {
		t.Fatal("expected crossfade enabled")
	}
	if cfg.CrossfadeSeconds != 6.5 {
		t.Fatalf("CrossfadeSeconds = %v, want 6.5", cfg.CrossfadeSeconds)
	}
}

func TestCrossfadeEnvDefaults(t *testing.T) {
	os.Unsetenv("orpheus_crossfade")
	os.Unsetenv("orpheus_crossfade_seconds")

	t.Setenv("ORPHEUS_CONFIG_DIR", t.TempDir())

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.Crossfade {
		t.Fatal("crossfade must default to disabled")
	}
	if cfg.CrossfadeSeconds != 3 {
		t.Fatalf("CrossfadeSeconds default = %v, want 3", cfg.CrossfadeSeconds)
	}
}

func TestCrossfadeEnvMalformedFallsBack(t *testing.T) {
	t.Setenv("orpheus_crossfade", "true")
	t.Setenv("orpheus_crossfade_seconds", "lots")

	t.Setenv("ORPHEUS_CONFIG_DIR", t.TempDir())

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.CrossfadeSeconds != 3 {
		t.Fatalf("malformed CrossfadeSeconds = %v, want default 3", cfg.CrossfadeSeconds)
	}
}

func TestCrossfadeNegativeSecondsRejected(t *testing.T) {
	t.Setenv("orpheus_crossfade", "true")
	t.Setenv("orpheus_crossfade_seconds", "-2")

	t.Setenv("ORPHEUS_CONFIG_DIR", t.TempDir())

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	if cfg.CrossfadeSeconds != 3 {
		t.Fatalf("negative CrossfadeSeconds = %v, want default 3", cfg.CrossfadeSeconds)
	}
}
