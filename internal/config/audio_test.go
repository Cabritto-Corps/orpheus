package config

import (
	"os"
	"path/filepath"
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

	t.Setenv("orpheus_bitrate", "320")
	t.Setenv("orpheus_audio_backend", " ALSA ")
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
	if cfg.AudioBitrate != 320 || cfg.AudioBackend != "alsa" || cfg.AudioDevice != "hw:1,0" ||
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
	if cfg.AudioBackend != "alsa" || cfg.AudioDevice != "hw:1,0" || !cfg.DisableAutoplay ||
		cfg.AudioNormalisationEnabled || !cfg.AudioNormalisationUseAlbumGain {
		t.Fatalf("omitted config.json fields lost env fallback: %+v", cfg)
	}

	// Full config.json overrides all env values.
	fullJSON := `{
		"audio": {
			"bitrate": 160,
			"backend": "pipe",
			"device": "  plug:dmix  ",
			"disable_autoplay": false,
			"normalisation_enabled": true,
			"normalisation_use_album_gain": false,
			"normalisation_pregain": -12
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(fullJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() full config.json error = %v", err)
	}
	if cfg.AudioBitrate != 160 || cfg.AudioBackend != "pipe" || cfg.AudioDevice != "plug:dmix" ||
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
		loaded.Audio.Backend == nil || *loaded.Audio.Backend != "pipe" {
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

	t.Setenv("orpheus_bitrate", "320")
	t.Setenv("orpheus_audio_backend", "pipe")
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
}
