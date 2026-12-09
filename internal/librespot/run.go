package librespot

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	golibrespotcache "github.com/elxgy/go-librespot/cache"
	"github.com/elxgy/go-librespot/player"
	"github.com/elxgy/go-librespot/session"

	"orpheus/internal/cache"
	"orpheus/internal/config"
)

func NewAppPlayer(ctx context.Context, runtime *Runtime, sess *session.Session) (*AppPlayer, error) {
	volumeUpdate := make(chan float32, 1)

	p := &AppPlayer{
		runtime:           runtime,
		sess:              sess,
		baseCtx:           ctx,
		stop:              make(chan struct{}, 1),
		runDone:           make(chan struct{}),
		volumeUpdate:      volumeUpdate,
		prefetchJobs:      make(chan prefetchJob, 16),
		prefetchDone:      make(chan prefetchResult, 16),
		loadJobs:          make(chan loadJob, 16),
		loadDone:          make(chan loadOpResult, 16),
		pageJobs:          make(chan pageFetchJob, 2),
		pageDone:          make(chan pageFetchResult, 2),
		volumePersistJobs: make(chan uint32, 1),
		connectPutLane:    newConnectPutLane(),
		// Cap-1: overlapping batch completions coalesce into one delivery.
		queueMetaUpdated: make(chan struct{}, 1),
		queueMetaCache:   cache.NewLRU[string, PlaybackStateQueueEntry](8192),
	}
	var audioCache *golibrespotcache.Cache
	if runtime.Cfg.AudioCacheEnabled {
		dir := runtime.Cfg.AudioCacheDir
		if dir == "" {
			if base, err := os.UserCacheDir(); err == nil {
				dir = filepath.Join(base, "orpheus", "audio-cache")
			} else if fallback, err := config.DefaultConfigDir(); err == nil {
				dir = filepath.Join(fallback, "cache", "audio")
			}
		}
		ac, err := golibrespotcache.New(runtime.Log, dir, runtime.Cfg.AudioCacheSizeMB*1024*1024)
		if err != nil {
			runtime.Log.WithError(err).Warn("audio cache disabled")
		} else {
			audioCache = ac
		}
	}

	p.prefetchTimer = time.NewTimer(math.MaxInt64)
	p.prefetchTimer.Stop()
	p.shuffleRefreshTimer = time.NewTimer(math.MaxInt64)
	p.shuffleRefreshTimer.Stop()
	p.connectStateTimer = time.NewTimer(math.MaxInt64)
	p.connectStateTimer.Stop()
	p.queueTopUpTimer = time.NewTimer(math.MaxInt64)
	p.queueTopUpTimer.Stop()
	p.pendingResultRetryTimer = time.NewTimer(math.MaxInt64)
	p.pendingResultRetryTimer.Stop()
	p.transitionCache = newTransitionCache()

	p.initState()

	pl, err := player.NewPlayer(newPlayerOptions(runtime, sess, audioCache, volumeUpdate))
	if err != nil {
		return nil, fmt.Errorf("new player: %w", err)
	}
	p.player = pl
	return p, nil
}

func newPlayerOptions(runtime *Runtime, sess *session.Session, audioCache *golibrespotcache.Cache, volumeUpdate chan float32) *player.Options {
	cfg := DefaultConfig()
	if runtime != nil && runtime.Cfg != nil {
		cfg = runtime.Cfg
	}
	backend, ok := config.NormalizeAudioBackend(cfg.AudioBackend)
	if !ok {
		fallback := config.DefaultAudioBackend()
		if runtime != nil && runtime.Log != nil && strings.TrimSpace(cfg.AudioBackend) != "" {
			runtime.Log.WithField("backend", cfg.AudioBackend).WithField("default", fallback).Warn("unsupported audio backend, using default")
		}
		backend = fallback
	}
	opts := &player.Options{
		FlacEnabled:               cfg.FlacEnabled,
		Cache:                     audioCache,
		CrossfadeSamples:          int(cfg.CrossfadeSeconds * float64(player.SampleRate*player.Channels)),
		NormalisationEnabled:      cfg.NormalisationEnabled,
		NormalisationUseAlbumGain: cfg.NormalisationUseAlbumGain,
		NormalisationPregain:      float32(cfg.NormalisationPregain),
		CountryCode:               new(string),
		AudioBackend:              backend,
		AudioDevice:               cfg.AudioDevice,
		MixerDevice:               cfg.MixerDevice,
		MixerControlName:          cfg.MixerControlName,
		AudioBufferTime:           cfg.AudioBufferTime,
		AudioPeriodCount:          cfg.AudioPeriodCount,
		ExternalVolume:            cfg.ExternalVolume,
		VolumeUpdate:              volumeUpdate,
	}
	if runtime != nil {
		opts.Log = runtime.Log
	}
	if sess != nil {
		opts.Spclient = sess.Spclient()
		opts.AudioKey = sess.AudioKey()
		opts.Events = sess.Events()
	}
	return opts
}
