package librespot

import (
	"testing"

	"orpheus/internal/config"
)

func TestDefaultConfigAudioDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.Bitrate != 160 {
		t.Fatalf("Bitrate = %d, want 160", cfg.Bitrate)
	}
	if cfg.AudioBackend != config.DefaultAudioBackend() {
		t.Fatalf("AudioBackend = %q, want %q", cfg.AudioBackend, config.DefaultAudioBackend())
	}
	if cfg.AudioDevice != "default" {
		t.Fatalf("AudioDevice = %q, want default", cfg.AudioDevice)
	}
	if cfg.DisableAutoplay {
		t.Fatal("DisableAutoplay = true, want false")
	}
	if !cfg.NormalisationEnabled {
		t.Fatal("NormalisationEnabled = false, want true")
	}
	if cfg.NormalisationUseAlbumGain {
		t.Fatal("NormalisationUseAlbumGain = true, want false")
	}
	if cfg.NormalisationPregain != 0 {
		t.Fatalf("NormalisationPregain = %v, want 0", cfg.NormalisationPregain)
	}
}

func TestNewPlayerOptionsPropagatesAudioSettings(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Bitrate = 320
	cfg.AudioBackend = "pipe"
	cfg.AudioDevice = "hw:2,0"
	cfg.DisableAutoplay = true
	cfg.NormalisationEnabled = false
	cfg.NormalisationUseAlbumGain = true
	cfg.NormalisationPregain = -5.5
	cfg.CrossfadeSeconds = 4

	volCh := make(chan float32, 1)
	opts := newPlayerOptions(&Runtime{Cfg: cfg}, nil, nil, volCh)
	if opts.NormalisationEnabled != cfg.NormalisationEnabled {
		t.Fatalf("NormalisationEnabled = %v, want %v", opts.NormalisationEnabled, cfg.NormalisationEnabled)
	}
	if opts.NormalisationUseAlbumGain != cfg.NormalisationUseAlbumGain {
		t.Fatalf("NormalisationUseAlbumGain = %v, want %v", opts.NormalisationUseAlbumGain, cfg.NormalisationUseAlbumGain)
	}
	if opts.NormalisationPregain != float32(-5.5) {
		t.Fatalf("NormalisationPregain = %v, want -5.5", opts.NormalisationPregain)
	}
	if opts.AudioBackend != "pipe" {
		t.Fatalf("AudioBackend = %q, want pipe", opts.AudioBackend)
	}
	if opts.AudioDevice != "hw:2,0" {
		t.Fatalf("AudioDevice = %q, want hw:2,0", opts.AudioDevice)
	}
}
