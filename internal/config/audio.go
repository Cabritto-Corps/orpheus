package config

import (
	"log/slog"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
)

const (
	DefaultAudioBitrate              = 160
	DefaultAudioDevice               = "default"
	DefaultDisableAutoplay           = false
	DefaultNormalisationEnabled      = true
	DefaultNormalisationUseAlbumGain = false
	DefaultNormalisationPregain      = 0.0
	minNormalisationPregainDB        = -12.0
	maxNormalisationPregainDB        = 12.0
)

// DefaultAudioBackend returns the native playback backend for the current OS.
func DefaultAudioBackend() string {
	return defaultAudioBackendForOS(runtime.GOOS)
}

func defaultAudioBackendForOS(goos string) string {
	if goos == "darwin" {
		return "audio-toolbox"
	}
	return "pulseaudio"
}

func isValidAudioBitrate(bitrate int) bool {
	switch bitrate {
	case 96, 160, 320:
		return true
	default:
		return false
	}
}

// NormalizeAudioBackend validates and normalizes an audio backend supported on the current OS.
func NormalizeAudioBackend(raw string) (string, bool) {
	return normalizeAudioBackendForOS(raw, runtime.GOOS)
}

func normalizeAudioBackendForOS(raw, goos string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if goos == "darwin" {
		switch v {
		case "audio-toolbox", "pulseaudio":
			return v, true
		default:
			return "", false
		}
	}
	switch v {
	case "pulseaudio", "alsa":
		return v, true
	default:
		return "", false
	}
}

func isValidNormalisationPregain(pregain float64) bool {
	return !math.IsNaN(pregain) && !math.IsInf(pregain, 0) &&
		pregain >= minNormalisationPregainDB && pregain <= maxNormalisationPregainDB
}

func envAudioBitrate(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || !isValidAudioBitrate(v) {
		warnConfigValue(key, raw)
		slog.Warn("invalid audio bitrate, using default", "key", key, "value", raw, "default", fallback)
		return fallback
	}
	return v
}

func envAudioBackend(key, fallback string) string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, ok := NormalizeAudioBackend(raw)
	if !ok {
		warnConfigValue(key, raw)
		slog.Warn("invalid audio backend, using default", "key", key, "value", raw, "default", fallback)
		return fallback
	}
	return v
}

func envAudioDevice(key, fallback string) string {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		warnConfigValue(key, raw)
		slog.Warn("invalid audio device, using default", "key", key, "value", raw, "default", fallback)
		return fallback
	}
	return trimmed
}

func envNormalisationPregain(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || !isValidNormalisationPregain(v) {
		warnConfigValue(key, raw)
		slog.Warn("invalid normalisation pregain, using default", "key", key, "value", raw, "default", fallback)
		return fallback
	}
	return v
}

func applyAudioSettings(cfg *Config, s *AudioSettings) {
	if s == nil {
		return
	}
	if s.Bitrate != nil {
		if isValidAudioBitrate(*s.Bitrate) {
			cfg.AudioBitrate = *s.Bitrate
		} else {
			warnConfigValue("audio.bitrate", strconv.Itoa(*s.Bitrate))
			slog.Warn("invalid audio bitrate in config file, using default", "value", *s.Bitrate, "default", DefaultAudioBitrate)
			cfg.AudioBitrate = DefaultAudioBitrate
		}
	}
	if s.Backend != nil {
		if backend, ok := NormalizeAudioBackend(*s.Backend); ok {
			cfg.AudioBackend = backend
		} else {
			warnConfigValue("audio.backend", *s.Backend)
			fallback := DefaultAudioBackend()
			slog.Warn("invalid audio backend in config file, using default", "value", *s.Backend, "default", fallback)
			cfg.AudioBackend = fallback
		}
	}
	if s.Device != nil {
		if device := strings.TrimSpace(*s.Device); device != "" {
			cfg.AudioDevice = device
		} else {
			warnConfigValue("audio.device", *s.Device)
			slog.Warn("invalid audio device in config file, using default", "value", *s.Device, "default", DefaultAudioDevice)
			cfg.AudioDevice = DefaultAudioDevice
		}
	}
	if s.DisableAutoplay != nil {
		cfg.DisableAutoplay = *s.DisableAutoplay
	}
	if s.NormalisationEnabled != nil {
		cfg.AudioNormalisationEnabled = *s.NormalisationEnabled
	}
	if s.NormalisationUseAlbumGain != nil {
		cfg.AudioNormalisationUseAlbumGain = *s.NormalisationUseAlbumGain
	}
	if s.NormalisationPregain != nil {
		if isValidNormalisationPregain(*s.NormalisationPregain) {
			cfg.AudioNormalisationPregain = *s.NormalisationPregain
		} else {
			warnConfigValue("audio.normalisation_pregain", strconv.FormatFloat(*s.NormalisationPregain, 'f', -1, 64))
			slog.Warn("invalid normalisation pregain in config file, using default", "value", *s.NormalisationPregain, "default", DefaultNormalisationPregain)
			cfg.AudioNormalisationPregain = DefaultNormalisationPregain
		}
	}
}
