package librespot

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	golibrespot "github.com/elxgy/go-librespot"

	"orpheus/internal/config"
)

type warnCaptureLogger struct {
	noopLogger
	warnings *[]string
}

func (l warnCaptureLogger) Warn(args ...any) {
	*l.warnings = append(*l.warnings, fmt.Sprint(args...))
}

func (l warnCaptureLogger) Warnf(format string, args ...any) {
	*l.warnings = append(*l.warnings, fmt.Sprintf(format, args...))
}

func (l warnCaptureLogger) WithField(key string, value any) golibrespot.Logger {
	*l.warnings = append(*l.warnings, fmt.Sprintf("%s=%v", key, value))
	return l
}

func osSupportedBackends() (supported []string, foreign string) {
	if runtime.GOOS == "darwin" {
		return []string{"audio-toolbox", "pulseaudio"}, "alsa"
	}
	return []string{"pulseaudio", "alsa"}, "audio-toolbox"
}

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
	supported, foreign := osSupportedBackends()
	for _, backend := range supported {
		cfg := DefaultConfig()
		cfg.Bitrate = 320
		cfg.AudioBackend = " " + strings.ToUpper(backend) + " "
		cfg.AudioDevice = "hw:2,0"
		cfg.DisableAutoplay = true
		cfg.NormalisationEnabled = false
		cfg.NormalisationUseAlbumGain = true
		cfg.NormalisationPregain = -5.5
		cfg.CrossfadeSeconds = 4

		var warnings []string
		volCh := make(chan float32, 1)
		opts := newPlayerOptions(&Runtime{Log: warnCaptureLogger{warnings: &warnings}, Cfg: cfg}, nil, nil, volCh)
		if opts.NormalisationEnabled != cfg.NormalisationEnabled {
			t.Fatalf("NormalisationEnabled = %v, want %v", opts.NormalisationEnabled, cfg.NormalisationEnabled)
		}
		if opts.NormalisationUseAlbumGain != cfg.NormalisationUseAlbumGain {
			t.Fatalf("NormalisationUseAlbumGain = %v, want %v", opts.NormalisationUseAlbumGain, cfg.NormalisationUseAlbumGain)
		}
		if opts.NormalisationPregain != float32(-5.5) {
			t.Fatalf("NormalisationPregain = %v, want -5.5", opts.NormalisationPregain)
		}
		if opts.AudioBackend != backend {
			t.Fatalf("AudioBackend = %q, want %q", opts.AudioBackend, backend)
		}
		if opts.AudioDevice != "hw:2,0" {
			t.Fatalf("AudioDevice = %q, want hw:2,0", opts.AudioDevice)
		}
		if len(warnings) != 0 {
			t.Fatalf("unexpected warning for supported backend %q: %v", backend, warnings)
		}
	}

	for _, unsupported := range []string{"pipe", foreign} {
		cfg := DefaultConfig()
		cfg.AudioBackend = unsupported
		var warnings []string
		opts := newPlayerOptions(&Runtime{Log: warnCaptureLogger{warnings: &warnings}, Cfg: cfg}, nil, nil, make(chan float32, 1))
		if opts.AudioBackend != config.DefaultAudioBackend() {
			t.Fatalf("AudioBackend = %q, want fallback %q for %q", opts.AudioBackend, config.DefaultAudioBackend(), unsupported)
		}
		if len(warnings) == 0 {
			t.Fatalf("expected warning when falling back from unsupported backend %q", unsupported)
		}
	}
}

func TestNewRuntimeConfiguresHTTP2Keepalive(t *testing.T) {
	rt, err := NewRuntime(nil, nil, noopLogger{}, nil)
	if err != nil {
		t.Fatalf("NewRuntime() error = %v", err)
	}
	if rt.Client == nil {
		t.Fatal("rt.Client = nil, want configured HTTP client")
	}
	if rt.Client.Timeout != 30*time.Second {
		t.Fatalf("rt.Client.Timeout = %v, want 30s", rt.Client.Timeout)
	}
	tr, ok := rt.Client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("rt.Client.Transport = %T, want *http.Transport", rt.Client.Transport)
	}
	if tr.HTTP2 == nil {
		t.Fatal("tr.HTTP2 = nil, want HTTP/2 keepalive config")
	}
	if tr.HTTP2.SendPingTimeout <= 0 {
		t.Fatalf("tr.HTTP2.SendPingTimeout = %v, want > 0", tr.HTTP2.SendPingTimeout)
	}
	if tr.HTTP2.PingTimeout <= 0 {
		t.Fatalf("tr.HTTP2.PingTimeout = %v, want > 0", tr.HTTP2.PingTimeout)
	}
}
