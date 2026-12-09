package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func isolateAudioEnv(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Chdir(tmp)
	t.Setenv("ORPHEUS_CONFIG_DIR", tmp)
	cfgPath := filepath.Join(tmp, "config.json")
	t.Setenv("orpheus_config_file", cfgPath)
	for _, key := range []string{
		"orpheus_bitrate",
		"orpheus_audio_backend",
		"orpheus_audio_device",
		"orpheus_disable_autoplay",
		"orpheus_normalisation_enabled",
		"orpheus_normalisation_use_album_gain",
		"orpheus_normalisation_pregain",
	} {
		t.Setenv(key, "")
	}
	return cfgPath
}

func osBackendPair() (defaultBackend, altBackend, foreignBackend string) {
	if runtime.GOOS == "darwin" {
		return "audio-toolbox", "pulseaudio", "alsa"
	}
	return "pulseaudio", "alsa", "audio-toolbox"
}

func TestAudioBackendOSSupport(t *testing.T) {
	if got := defaultAudioBackendForOS("linux"); got != "pulseaudio" {
		t.Fatalf("defaultAudioBackendForOS(linux) = %q, want pulseaudio", got)
	}
	if got := defaultAudioBackendForOS("darwin"); got != "audio-toolbox" {
		t.Fatalf("defaultAudioBackendForOS(darwin) = %q, want audio-toolbox", got)
	}

	cases := []struct {
		goos   string
		raw    string
		want   string
		wantOK bool
	}{
		{goos: "linux", raw: "pulseaudio", want: "pulseaudio", wantOK: true},
		{goos: "linux", raw: " ALSA ", want: "alsa", wantOK: true},
		{goos: "linux", raw: "pipe", want: "", wantOK: false},
		{goos: "linux", raw: "audio-toolbox", want: "", wantOK: false},
		{goos: "linux", raw: "oss", want: "", wantOK: false},
		{goos: "linux", raw: "", want: "", wantOK: false},
		{goos: "darwin", raw: "audio-toolbox", want: "audio-toolbox", wantOK: true},
		{goos: "darwin", raw: " PULSEAUDIO ", want: "pulseaudio", wantOK: true},
		{goos: "darwin", raw: "pipe", want: "", wantOK: false},
		{goos: "darwin", raw: "alsa", want: "", wantOK: false},
		{goos: "darwin", raw: "oss", want: "", wantOK: false},
		{goos: "darwin", raw: "", want: "", wantOK: false},
	}
	for _, tc := range cases {
		got, ok := normalizeAudioBackendForOS(tc.raw, tc.goos)
		if got != tc.want || ok != tc.wantOK {
			t.Fatalf("normalizeAudioBackendForOS(%q, %q) = (%q, %t), want (%q, %t)",
				tc.raw, tc.goos, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestLoadFromEnvAudioDefaults(t *testing.T) {
	isolateAudioEnv(t)

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if len(Warnings()) != 0 {
		t.Fatalf("expected no warnings, got %v", Warnings())
	}
	if cfg.AudioBitrate != 160 {
		t.Fatalf("AudioBitrate = %d, want 160", cfg.AudioBitrate)
	}
	if cfg.AudioBackend != DefaultAudioBackend() {
		t.Fatalf("AudioBackend = %q, want %q", cfg.AudioBackend, DefaultAudioBackend())
	}
	if cfg.AudioDevice != "default" {
		t.Fatalf("AudioDevice = %q, want %q", cfg.AudioDevice, "default")
	}
	if cfg.DisableAutoplay {
		t.Fatal("DisableAutoplay = true, want false")
	}
	if !cfg.AudioNormalisationEnabled {
		t.Fatal("AudioNormalisationEnabled = false, want true")
	}
	if cfg.AudioNormalisationUseAlbumGain {
		t.Fatal("AudioNormalisationUseAlbumGain = true, want false")
	}
	if cfg.AudioNormalisationPregain != 0 {
		t.Fatalf("AudioNormalisationPregain = %v, want 0", cfg.AudioNormalisationPregain)
	}
}

func TestLoadFromEnvAudioEnvAndConfigPrecedence(t *testing.T) {
	cfgPath := isolateAudioEnv(t)
	defaultBackend, altBackend, _ := osBackendPair()

	t.Setenv("orpheus_bitrate", "320")
	t.Setenv("orpheus_audio_backend", " "+strings.ToUpper(altBackend)+" ")
	t.Setenv("orpheus_audio_device", "  hw:1,0  ")
	t.Setenv("orpheus_disable_autoplay", "true")
	t.Setenv("orpheus_normalisation_enabled", "false")
	t.Setenv("orpheus_normalisation_use_album_gain", "true")
	t.Setenv("orpheus_normalisation_pregain", "-4.5")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() with env error = %v", err)
	}
	if len(Warnings()) != 0 {
		t.Fatalf("unexpected warnings with valid env: %v", Warnings())
	}
	if cfg.AudioBitrate != 320 || cfg.AudioBackend != altBackend || cfg.AudioDevice != "hw:1,0" ||
		!cfg.DisableAutoplay || cfg.AudioNormalisationEnabled || !cfg.AudioNormalisationUseAlbumGain ||
		cfg.AudioNormalisationPregain != -4.5 {
		t.Fatalf("env audio config mismatch: %+v", cfg)
	}

	// Partial config.json overrides only specified keys and preserves env fallbacks.
	if err := os.WriteFile(cfgPath, []byte(`{"audio":{"bitrate":96,"normalisation_pregain":2.5}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() partial config.json error = %v", err)
	}
	if cfg.AudioBitrate != 96 {
		t.Fatalf("AudioBitrate = %d, want 96", cfg.AudioBitrate)
	}
	if cfg.AudioNormalisationPregain != 2.5 {
		t.Fatalf("AudioNormalisationPregain = %v, want 2.5", cfg.AudioNormalisationPregain)
	}
	if cfg.AudioBackend != altBackend || cfg.AudioDevice != "hw:1,0" || !cfg.DisableAutoplay ||
		cfg.AudioNormalisationEnabled || !cfg.AudioNormalisationUseAlbumGain {
		t.Fatalf("omitted config.json fields lost env fallback: %+v", cfg)
	}

	// Full config.json overrides all env values.
	fullJSON := fmt.Sprintf(`{
		"audio": {
			"bitrate": 160,
			"backend": %q,
			"device": "  plug:dmix  ",
			"disable_autoplay": false,
			"normalisation_enabled": true,
			"normalisation_use_album_gain": false,
			"normalisation_pregain": -12
		}
	}`, defaultBackend)
	if err := os.WriteFile(cfgPath, []byte(fullJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() full config.json error = %v", err)
	}
	if cfg.AudioBitrate != 160 || cfg.AudioBackend != defaultBackend || cfg.AudioDevice != "plug:dmix" ||
		cfg.DisableAutoplay || !cfg.AudioNormalisationEnabled || cfg.AudioNormalisationUseAlbumGain ||
		cfg.AudioNormalisationPregain != -12 {
		t.Fatalf("full config.json did not override env: %+v", cfg)
	}

	// Saving another section preserves the audio settings block.
	style := ImageStylePixelated
	if err := SaveAppSettings(cfgPath, AppSettings{
		Images: &ImageStyleSettings{Style: &style},
	}); err != nil {
		t.Fatalf("SaveAppSettings error = %v", err)
	}
	loaded := LoadAppSettings(cfgPath)
	if loaded.Audio == nil || loaded.Audio.Bitrate == nil || *loaded.Audio.Bitrate != 160 ||
		loaded.Audio.Backend == nil || *loaded.Audio.Backend != defaultBackend {
		t.Fatalf("SaveAppSettings dropped audio block: %+v", loaded.Audio)
	}
	if loaded.Images == nil || loaded.Images.Style == nil || *loaded.Images.Style != ImageStylePixelated {
		t.Fatalf("SaveAppSettings did not persist images block: %+v", loaded.Images)
	}
}

func TestLoadFromEnvAudioInvalidEnvWarnsAndFallsBack(t *testing.T) {
	isolateAudioEnv(t)

	t.Setenv("orpheus_bitrate", "128")
	t.Setenv("orpheus_audio_backend", "oss")
	t.Setenv("orpheus_audio_device", "   ")
	t.Setenv("orpheus_disable_autoplay", "maybe")
	t.Setenv("orpheus_normalisation_enabled", "nope")
	t.Setenv("orpheus_normalisation_use_album_gain", "bad")
	t.Setenv("orpheus_normalisation_pregain", "12.5")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.AudioBitrate != 160 || cfg.AudioBackend != DefaultAudioBackend() || cfg.AudioDevice != "default" ||
		cfg.DisableAutoplay || !cfg.AudioNormalisationEnabled || cfg.AudioNormalisationUseAlbumGain ||
		cfg.AudioNormalisationPregain != 0 {
		t.Fatalf("invalid env values did not fall back to defaults: %+v", cfg)
	}

	warnings := strings.Join(Warnings(), "\n")
	for _, key := range []string{
		"orpheus_bitrate",
		"orpheus_audio_backend",
		"orpheus_audio_device",
		"orpheus_disable_autoplay",
		"orpheus_normalisation_enabled",
		"orpheus_normalisation_use_album_gain",
		"orpheus_normalisation_pregain",
	} {
		if !strings.Contains(warnings, key) {
			t.Fatalf("expected warning for %s in %q", key, warnings)
		}
	}

	for _, badPregain := range []string{"-12.1", "NaN", "Inf", "-Inf", "loud"} {
		t.Setenv("orpheus_normalisation_pregain", badPregain)
		cfg, err = LoadFromEnv()
		if err != nil {
			t.Fatalf("LoadFromEnv(%s) error = %v", badPregain, err)
		}
		if cfg.AudioNormalisationPregain != 0 {
			t.Fatalf("pregain %q = %v, want 0", badPregain, cfg.AudioNormalisationPregain)
		}
	}
}

func TestLoadFromEnvAudioInvalidConfigJSONWarnsAndFallsBack(t *testing.T) {
	cfgPath := isolateAudioEnv(t)
	_, altBackend, foreignBackend := osBackendPair()

	t.Setenv("orpheus_bitrate", "320")
	t.Setenv("orpheus_audio_backend", altBackend)
	t.Setenv("orpheus_audio_device", "hw:0,1")
	t.Setenv("orpheus_normalisation_pregain", "-3")

	badJSON := `{
		"audio": {
			"bitrate": 256,
			"backend": "oss",
			"device": "   ",
			"normalisation_pregain": 18
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(badJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.AudioBitrate != 160 {
		t.Fatalf("AudioBitrate = %d, want default 160 on invalid config.json", cfg.AudioBitrate)
	}
	if cfg.AudioBackend != DefaultAudioBackend() {
		t.Fatalf("AudioBackend = %q, want %q on invalid config.json", cfg.AudioBackend, DefaultAudioBackend())
	}
	if cfg.AudioDevice != "default" {
		t.Fatalf("AudioDevice = %q, want default on invalid config.json", cfg.AudioDevice)
	}
	if cfg.AudioNormalisationPregain != 0 {
		t.Fatalf("AudioNormalisationPregain = %v, want 0 on invalid config.json", cfg.AudioNormalisationPregain)
	}

	warnings := strings.Join(Warnings(), "\n")
	for _, key := range []string{
		"audio.bitrate",
		"audio.backend",
		"audio.device",
		"audio.normalisation_pregain",
	} {
		if !strings.Contains(warnings, key) {
			t.Fatalf("expected warning for %s in %q", key, warnings)
		}
	}

	for _, unsupported := range []string{"pipe", foreignBackend} {
		t.Run("env_"+unsupported, func(t *testing.T) {
			isolateAudioEnv(t)
			t.Setenv("orpheus_audio_backend", unsupported)
			cfg, err := LoadFromEnv()
			if err != nil {
				t.Fatalf("LoadFromEnv(%q) error = %v", unsupported, err)
			}
			if cfg.AudioBackend != DefaultAudioBackend() {
				t.Fatalf("AudioBackend = %q, want %q for unsupported env backend %q", cfg.AudioBackend, DefaultAudioBackend(), unsupported)
			}
			if w := strings.Join(Warnings(), "\n"); !strings.Contains(w, "orpheus_audio_backend") {
				t.Fatalf("expected orpheus_audio_backend warning for %q, got %q", unsupported, w)
			}
		})

		t.Run("json_"+unsupported, func(t *testing.T) {
			p := isolateAudioEnv(t)
			t.Setenv("orpheus_audio_backend", altBackend)
			body := fmt.Sprintf(`{"audio":{"backend":%q}}`, unsupported)
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadFromEnv()
			if err != nil {
				t.Fatalf("LoadFromEnv(json %q) error = %v", unsupported, err)
			}
			if cfg.AudioBackend != DefaultAudioBackend() {
				t.Fatalf("AudioBackend = %q, want %q for unsupported json backend %q", cfg.AudioBackend, DefaultAudioBackend(), unsupported)
			}
			if w := strings.Join(Warnings(), "\n"); !strings.Contains(w, "audio.backend") {
				t.Fatalf("expected audio.backend warning for %q, got %q", unsupported, w)
			}
		})
	}
}
