package librespot

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	playerpb "github.com/elxgy/go-librespot/proto/spotify/player"
	"github.com/elxgy/go-librespot/tracks"

	"orpheus/internal/playbackdomain"
)

const autoplayResolveRetryDelay = 500 * time.Millisecond

// prefetchFanOutMax bounds streams warmed per pass: warming the whole cache hammers
// spclient for tracks the user likely never reaches; the next few cover skips.
const prefetchFanOutMax = 3

func (p *AppPlayer) prefetchCandidateIDs() []golibrespot.SpotifyId {
	if p.state == nil || p.state.tracks == nil || p.state.player == nil {
		return nil
	}
	candidates := make([]golibrespot.SpotifyId, 0, prefetchFanOutMax)
	seen := make(map[string]struct{}, prefetchFanOutMax)
	repeatTrack := p.state.player.Options != nil && p.state.player.Options.RepeatingTrack
	appendCandidate := func(uri string) {
		id, err := golibrespot.SpotifyIdFromUri(strings.TrimSpace(uri))
		if err != nil {
			return
		}
		key := id.Uri()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, *id)
	}

	if repeatTrack && p.state.player.Track != nil {
		appendCandidate(p.state.player.Track.Uri)
	}
	if next := p.state.tracks.PeekNextLoaded(); next != nil {
		appendCandidate(next.Uri)
	}
	for i := 0; i < len(p.state.player.NextTracks) && len(candidates) < prefetchFanOutMax; i++ {
		appendCandidate(p.state.player.NextTracks[i].Uri)
	}
	if n := len(p.state.player.PrevTracks); n > 0 && len(candidates) < prefetchFanOutMax {
		appendCandidate(p.state.player.PrevTracks[n-1].Uri)
	}
	return candidates
}

func (p *AppPlayer) hasPendingOutputSecondary() bool {
	p.outputOpMu.Lock()
	pending := p.outputSecondary != nil
	p.outputOpMu.Unlock()
	return pending
}

func (p *AppPlayer) stageSecondaryStream(stream *player.Stream) bool {
	return p.stageSecondaryStreamAt(stream, time.Now())
}

func (p *AppPlayer) stageSecondaryStreamAt(stream *player.Stream, stagedAt time.Time) bool {
	if stream == nil {
		return false
	}
	if stagedAt.IsZero() {
		stagedAt = time.Now()
	}
	p.outputOpMu.Lock()
	if p.outputSecondary != nil {
		p.outputOpMu.Unlock()
		return false
	}
	if p.player != nil {
		p.player.SetSecondaryStream(stream.Source)
		p.outputSecondary = stream
	}
	p.outputOpMu.Unlock()
	p.secondaryStream = stream
	p.secondaryStreamStagedAt = stagedAt
	return true
}

func (p *AppPlayer) clearSecondaryStream() {
	stream := p.secondaryStream
	p.outputOpMu.Lock()
	if stream != nil && p.outputSecondary == stream && p.player != nil {
		p.player.SetSecondaryStream(nil)
		p.outputSecondary = nil
	}
	p.outputOpMu.Unlock()
	closeStreamAsync(stream)
	p.secondaryStream = nil
	p.secondaryStreamStagedAt = time.Time{}
}

func (p *AppPlayer) stopPlayerOutput() {
	p.outputOpMu.Lock()
	p.loadGen = p.latestLoadGen.Add(1)
	if p.player != nil {
		p.player.Stop()
	}
	primary, secondary := p.outputStream, p.outputSecondary
	p.outputStream, p.outputSecondary = nil, nil
	p.outputOpMu.Unlock()
	seen := make(map[*player.Stream]bool)
	for _, stream := range []*player.Stream{primary, secondary, p.primaryStream, p.installedStream, p.secondaryStream} {
		if stream != nil && !seen[stream] {
			seen[stream] = true
			closeStreamAsync(stream)
		}
	}
	p.primaryStream, p.installedStream, p.secondaryStream = nil, nil, nil
	p.secondaryStreamStagedAt = time.Time{}
}

func closeStream(s *player.Stream) {
	if s == nil {
		return
	}
	_ = s.Close()
}

func closeStreamAsync(s *player.Stream) {
	if s == nil {
		return
	}
	go closeStream(s)
}

func (p *AppPlayer) resetPlaybackCaches(stopShuffleRefresh bool) {
	p.clearTransitionStreamCache()
	p.bumpPrefetchGeneration()
	p.clearSecondaryStream()
	if stopShuffleRefresh {
		p.shuffleRefreshPending = false
		stopTimer(p.shuffleRefreshTimer)
	}
}

func (p *AppPlayer) resetTrackTransitionPosition() {
	p.setPlayerPositionAtNow(0)
}

func (p *AppPlayer) setPlayerPositionAtNow(position int64) {
	if p == nil || p.state == nil || p.state.player == nil {
		return
	}
	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = position
}

func (p *AppPlayer) setPlayerTransportState(playing, buffering, paused bool) {
	if p == nil || p.state == nil || p.state.player == nil {
		return
	}
	p.state.player.IsPlaying = playing
	p.state.player.IsBuffering = buffering
	golibrespot.SetPaused(p.state.player, paused)
}

func (p *AppPlayer) currentPositionMs() int64 {
	if p.state == nil || p.state.player == nil {
		return 0
	}
	pos := golibrespot.TrackPosition(p.state.player, 0)
	if p.state.player.Duration > 0 && pos > p.state.player.Duration {
		return p.state.player.Duration
	}
	return pos
}

func (p *AppPlayer) loadCurrentTrackFromTransition(ctx context.Context, paused, drop bool, reason string) error {
	p.resetTrackTransitionPosition()
	if err := p.loadCurrentTrack(ctx, paused, drop); err != nil {
		return fmt.Errorf("failed loading current track (%s): %w", reason, err)
	}
	return nil
}

const (
	shuffleCacheRefreshDelay   = 2 * time.Second
	prefetchLeadTime           = 30 * time.Second
	prefetchImmediateThreshold = 10 * time.Second
	endTransitionGuardInterval = 500 * time.Millisecond
	endTransitionGuardLeewayMs = int64(50)
)

func stopAndResetTimer(t *time.Timer, d time.Duration) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

func stopTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (p *AppPlayer) scheduleShuffleCacheRefresh() {
	p.shuffleRefreshPending = true
	p.shuffleRefreshGen = p.prefetchGen.Load()
	stopAndResetTimer(p.shuffleRefreshTimer, shuffleCacheRefreshDelay)
}

func (p *AppPlayer) handleShuffleCacheRefresh(ctx context.Context) {
	if !p.shuffleRefreshPending {
		return
	}
	p.shuffleRefreshPending = false
	if p.shuffleRefreshGen != p.prefetchGen.Load() {
		return
	}
	p.prefetchNext(ctx)
}

func (p *AppPlayer) prefetchNext(_ context.Context) {
	candidates := p.prefetchCandidateIDs()
	if len(candidates) == 0 {
		return
	}
	nextURI := candidates[0].Uri()
	gen := p.prefetchGen.Load()
	repeatTrack := p.state != nil && p.state.player != nil && p.state.player.Options != nil && p.state.player.Options.RepeatingTrack
	for i := range candidates {
		id := candidates[i]
		// In repeat-track mode the next track is the current one: keep the primary a
		// prefetch target, routed to the transition cache instead of the secondary slot.
		if p.primaryStream != nil && p.primaryStream.Is(id) && !repeatTrack {
			continue
		}
		if p.secondaryStream != nil && p.secondaryStream.Is(id) {
			continue
		}
		if p.isDeadTrack(id.Uri()) {
			continue
		}
		if i == 0 && !repeatTrack && p.secondaryStream == nil && id.Uri() == nextURI && !p.hasPendingOutputSecondary() {
			if cached, stagedAt, ok := p.takeFreshTransitionCachedStreamWithStagedAt(id); ok {
				if !p.stageSecondaryStreamAt(cached, stagedAt) {
					if !p.putTransitionCachedStreamAt(id, cached, stagedAt) {
						closeStreamAsync(cached)
					}
				}
				continue
			}
		}
		if p.hasTransitionCachedStream(id) {
			continue
		}
		if p.hasPrefetchPending(id) {
			continue
		}
		if !p.markPrefetchPending(id, gen) {
			continue
		}
		select {
		case p.prefetchJobs <- prefetchJob{gen: gen, nextURI: nextURI, target: id}:
		default:
			p.clearPrefetchPending(id, gen)
			return
		}
	}
}

// scheduleQueueTopUp arms the deferred extending fetch: Run emits loaded pages
// only, and this single bounded fetch keeps the full queue visible without
// stalling emits.
func (p *AppPlayer) scheduleQueueTopUp() {
	if p == nil || p.queueTopUpInFlight {
		return
	}
	// A top-up's own emit would otherwise re-arm forever at the cap, stalling Run
	// and starving skips on slow networks. One top-up per triggering event.
	if p.topUpSuppressArm {
		p.topUpSuppressArm = false
		return
	}
	p.queueTopUpInFlight = true
	stopAndResetTimer(p.queueTopUpTimer, queueTopUpDelay)
}

// topUpQueue extends the loaded queue off-loop using detached paging when Run is
// active so network page fetches never stall the owner loop.
func (p *AppPlayer) topUpQueue(ctx context.Context) {
	if p.state == nil || p.state.tracks == nil || p.primaryStream == nil {
		p.queueTopUpInFlight = false
		return
	}
	if p.asyncEnabled() {
		eof, err := p.requestDetachedPage(pendingPageAction{kind: pageActionTopUp}, queueTopUpTimeout)
		if err != nil {
			p.queueTopUpInFlight = false
			if p.runtime != nil && p.runtime.Log != nil {
				p.runtime.Log.WithError(err).Debug("queue top-up page fetch skipped")
			}
			return
		}
		if eof {
			p.queueTopUpInFlight = false
		}
		return
	}
	p.queueTopUpInFlight = false
	ctx, cancel := context.WithTimeout(ctx, queueTopUpTimeout)
	defer cancel()
	full := p.state.tracks.UpcomingTracks(ctx, queueOverrideMaxTracks)
	if ctx.Err() != nil || len(full) == 0 {
		return
	}
	p.syncPlayerTrackState(p.state.tracks, nil)
	p.topUpSuppressArm = true
	p.updateState()
	p.emitPlaybackState()
	// New pages arrive imageless: sweep them in the background so a skip
	// into the extended region is as warm as the head.
	p.maybeSweepQueueImages()
}

func (p *AppPlayer) schedulePrefetchNext() {
	if p.state.player.IsPaused || p.primaryStream == nil {
		stopTimer(p.prefetchTimer)
		return
	}
	if p.secondaryStream == nil {
		stopAndResetTimer(p.prefetchTimer, 0)
		p.runtime.Log.Tracef("prefetch immediately (no secondary stream)")
		return
	}
	untilTrackEnd := time.Duration(p.primaryStream.Media.Duration()-int32(p.currentPositionMs())) * time.Millisecond
	untilTrackEnd -= prefetchLeadTime
	if untilTrackEnd < 0 {
		untilTrackEnd = 0
	}
	if untilTrackEnd < prefetchImmediateThreshold {
		stopAndResetTimer(p.prefetchTimer, 0)
		p.runtime.Log.Tracef("prefetch as soon as possible")
	} else {
		stopAndResetTimer(p.prefetchTimer, untilTrackEnd)
		p.runtime.Log.Tracef("scheduling prefetch in %.0fs", untilTrackEnd.Seconds())
	}
}

func (p *AppPlayer) createStream(ctx context.Context, spotId golibrespot.SpotifyId, pos int64) (*player.Stream, error) {
	if p.newStreamFn != nil {
		return p.newStreamFn(ctx, spotId, pos)
	}
	return p.player.NewStream(ctx, p.runtime.Client, spotId, p.runtime.Cfg.Bitrate, pos)
}

func (p *AppPlayer) runPrefetchWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-p.prefetchJobs:
			jobCtx, cancel := context.WithTimeout(p.ownerContext(), prefetchJobTimeout)
			stream, err := p.createStream(jobCtx, job.target, 0)
			cancel()
			if ctx.Err() != nil {
				closeStreamAsync(stream)
				return
			}
			select {
			case <-ctx.Done():
				closeStreamAsync(stream)
				return
			case p.prefetchDone <- prefetchResult{gen: job.gen, nextURI: job.nextURI, target: job.target, stream: stream, err: err}:
			}
		}
	}
}

func (p *AppPlayer) handlePrefetchResult(res prefetchResult) {
	p.clearPrefetchPending(res.target, res.gen)
	if res.gen != p.prefetchGen.Load() {
		p.runtime.Log.WithField("uri", res.target.Uri()).Tracef("dropping stale prefetch result (res_gen=%d current_gen=%d)", res.gen, p.prefetchGen.Load())
		closeStreamAsync(res.stream)
		return
	}
	if res.err != nil {
		p.runtime.Log.WithError(res.err).WithField("uri", res.target.String()).Warnf("failed prefetching %s stream", res.target.Type())
		return
	}
	if p.primaryStream != nil && p.primaryStream.Is(res.target) {
		closeStreamAsync(res.stream)
		return
	}
	if p.secondaryStream != nil && p.secondaryStream.Is(res.target) {
		closeStreamAsync(res.stream)
		return
	}
	if p.hasTransitionCachedStream(res.target) {
		closeStreamAsync(res.stream)
		return
	}
	repeatTrack := p.state != nil &&
		p.state.player != nil &&
		p.state.player.Options != nil &&
		p.state.player.Options.RepeatingTrack
	if repeatTrack {
		// The advance path clears the secondary slot but keeps the transition cache,
		// so a repeat-one loop stays gapless.
		p.runtime.Log.WithField("uri", res.target.Uri()).Trace("repeat-track mode: keeping prefetched stream in transition cache")
		if !p.putTransitionCachedStream(res.target, res.stream) {
			closeStreamAsync(res.stream)
		}
		return
	}
	if res.nextURI == res.target.Uri() && p.secondaryStream == nil && p.stageSecondaryStreamAt(res.stream, time.Now()) {
		return
	}
	if !p.putTransitionCachedStream(res.target, res.stream) {
		closeStreamAsync(res.stream)
	}
}

func (p *AppPlayer) syncPlayerTrackState(trackList *tracks.List, nextHint []*connectpb.ContextTrack) {
	if p.state == nil || p.state.player == nil || trackList == nil {
		return
	}
	p.state.player.Track = trackList.CurrentTrack()
	p.state.player.PrevTracks = trackList.PrevTracks()
	p.state.player.NextTracks = trackList.NextTracksLoaded(nextHint)
	p.state.player.Index = trackList.Index()
}

func (p *AppPlayer) logRepeatShuffleInvariant(source string) {
	if p.state == nil || p.state.player == nil || p.state.player.Options == nil {
		return
	}
	if p.state.player.Options.RepeatingTrack && p.state.player.Options.ShufflingContext {
		p.runtime.Log.WithField("source", source).Debug("repeat-track active while shuffle-context is enabled")
	}
}

func (p *AppPlayer) logEndOfTrackInvariant() {
	if p.state == nil || p.state.player == nil {
		return
	}
	trackPos := golibrespot.TrackPosition(p.state.player, 0)
	duration := int64(0)
	if p.primaryStream != nil {
		duration = int64(p.primaryStream.Media.Duration())
	}
	if duration > 0 && trackPos+2000 < duration && !p.state.player.IsPaused {
		p.runtime.Log.WithField("position_ms", trackPos).
			WithField("duration_ms", duration).
			Warn("end-of-track event received before expected media end")
	}
}

func (p *AppPlayer) runAdvanceNextTransition(source string, forceNext, dropTransition bool) (bool, error) {
	if p.advanceInFlight.Load() {
		p.runtime.Log.WithField("source", source).Debug("ignoring transition while another transition is in flight")
		return false, nil
	}
	p.advanceInFlight.Store(true)
	defer p.advanceInFlight.Store(false)
	transitionCtx, transitionCancel := context.WithTimeout(p.ownerContext(), trackTransitionTimeout)
	hasNextTrack, err := p.advanceNext(transitionCtx, forceNext, dropTransition)
	transitionCancel()
	if err != nil {
		if source == "end_guard" || source == "player_not_playing" {
			// Bounded retry: an uncapped end-of-track ticker would retry a failing
			// advance forever, each attempt able to block Run for a full timeout.
			p.endGuardFailures++
			if p.endGuardFailures >= endGuardMaxFailures {
				p.runtime.Log.WithError(err).WithField("source", source).
					Errorf("giving up end-of-track advance after %d failures", p.endGuardFailures)
				p.emitCommandFailure(p.opGen, 0, "playback stuck: failed to advance to the next track", true)
				return false, nil
			}
		}
		p.runtime.Log.WithError(err).WithField("source", source).Error("failed advancing to next track")
		p.emitPlaybackState()
		return false, err
	}
	if source == "end_guard" || source == "player_not_playing" {
		p.endGuardFailures = 0
	}
	if !hasNextTrack && !p.terminalErrActive {
		p.emitPlaybackState()
	}
	return hasNextTrack, nil
}

func (p *AppPlayer) maybeAdvanceOnTrackEndGuard() {
	if p == nil || p.state == nil || p.state.player == nil || p.primaryStream == nil {
		return
	}
	if p.state.player.IsPaused || !p.state.player.IsPlaying {
		return
	}
	duration := int64(p.primaryStream.Media.Duration())
	if duration <= 0 {
		return
	}
	position := p.currentPositionMs()
	if position+endTransitionGuardLeewayMs < duration {
		return
	}
	dropTransition := p.state.player.Options != nil && p.state.player.Options.RepeatingTrack
	if p.asyncEnabled() {
		p.startAdvanceNextAsync("end_guard", false, dropTransition, p.nextOpGen(), 0, nil)
		return
	}
	_, _ = p.runAdvanceNextTransition("end_guard", false, dropTransition)
}

func (p *AppPlayer) handlePlayerEvent(ev *player.Event) {
	if p == nil || p.state == nil || p.state.player == nil || ev == nil {
		return
	}
	if p.state.player.Options == nil {
		p.state.player.Options = &connectpb.ContextPlayerOptions{}
	}
	// Drop delayed end/stop signals from a superseded primary stream while
	// preserving events from the incoming stream (ev.StreamGen >= activeStreamGen).
	if ev.StreamGen > 0 && p.activeStreamGen > 0 && ev.StreamGen < p.activeStreamGen {
		if ev.Type == player.EventTypeNotPlaying || ev.Type == player.EventTypeStop {
			if p.runtime != nil && p.runtime.Log != nil {
				p.runtime.Log.WithField("ev_gen", ev.StreamGen).WithField("active_gen", p.activeStreamGen).Debug("ignoring stale player event")
			}
			return
		}
	}
	switch ev.Type {
	case player.EventTypePlay:
		p.state.player.IsPlaying = true
		golibrespot.SetPaused(p.state.player, false)
		p.state.player.IsBuffering = false
		p.updateState()
		var currentTrack *connectpb.ProvidedTrack
		if p.state.tracks != nil {
			currentTrack = p.state.tracks.CurrentTrack()
		}
		if p.sess != nil && p.sess.Events() != nil {
			p.sess.Events().OnPlayerPlay(p.primaryStream, p.state.player.ContextUri, p.state.player.Options.ShufflingContext, p.state.player.PlayOrigin, currentTrack, golibrespot.TrackPosition(p.state.player, 0))
		}
		p.emitPlaybackStateLight()
	case player.EventTypeResume:
		p.state.player.IsPlaying = true
		golibrespot.SetPaused(p.state.player, false)
		p.state.player.IsBuffering = false
		p.updateState()
		if p.sess != nil && p.sess.Events() != nil {
			p.sess.Events().OnPlayerResume(p.primaryStream, golibrespot.TrackPosition(p.state.player, 0))
		}
		p.emitPlaybackStateLight()
	case player.EventTypePause:
		p.state.player.IsPlaying = true
		golibrespot.SetPaused(p.state.player, true)
		p.state.player.IsBuffering = false
		p.updateState()
		var currentTrack *connectpb.ProvidedTrack
		if p.state.tracks != nil {
			currentTrack = p.state.tracks.CurrentTrack()
		}
		if p.sess != nil && p.sess.Events() != nil {
			p.sess.Events().OnPlayerPause(p.primaryStream, p.state.player.ContextUri, p.state.player.Options.ShufflingContext, p.state.player.PlayOrigin, currentTrack, golibrespot.TrackPosition(p.state.player, 0))
		}
		p.emitPlaybackStateLight()
	case player.EventTypeNotPlaying:
		if p.primaryStream != nil {
			duration := int64(p.primaryStream.Media.Duration())
			if duration > 0 && p.currentPositionMs()+endTransitionGuardLeewayMs < duration {
				break
			}
		}
		if p.sess != nil && p.sess.Events() != nil {
			p.sess.Events().OnPlayerEnd(p.primaryStream, golibrespot.TrackPosition(p.state.player, 0))
		}
		p.logEndOfTrackInvariant()
		dropTransition := p.state != nil &&
			p.state.player != nil &&
			p.state.player.Options != nil &&
			p.state.player.Options.RepeatingTrack
		if p.asyncEnabled() {
			p.startAdvanceNextAsync("player_not_playing", false, dropTransition, p.nextOpGen(), 0, nil)
			return
		}
		_, _ = p.runAdvanceNextTransition("player_not_playing", false, dropTransition)
	case player.EventTypeStop:
		p.handleUnexpectedStop(ev.Source)
	default:
		p.runtime.Log.WithField("event_type", ev.Type).Error("received unhandled player event")
	}
}

type stopRecoveryAction int

const (
	stopActionIgnore stopRecoveryAction = iota
	stopActionPaused
	stopActionReload
	stopActionAdvance
	stopActionGiveUp
)

// planStopRecovery answers a fork output-device Stop. Stop fires both for output
// failures and our own Stop() (which nils the primary first), so only a live,
// unpaused primary means something broke mid-track. Same-track commits keep the
// guard so repeated failures accumulate instead of looping reloads.
func (p *AppPlayer) planStopRecovery() (stopRecoveryAction, string) {
	if p.state == nil || p.state.player == nil || p.primaryStream == nil {
		return stopActionIgnore, ""
	}
	if !p.state.player.IsPlaying && !p.state.player.IsPaused {
		return stopActionIgnore, ""
	}
	if p.state.player.IsPaused {
		return stopActionPaused, ""
	}
	uri := ""
	if p.state.player.Track != nil {
		uri = p.state.player.Track.Uri
	}
	if uri == "" {
		return stopActionIgnore, ""
	}
	if p.stopRecoveryFailures >= endGuardMaxFailures {
		return stopActionGiveUp, uri
	}
	if p.stopRecoveryURI != "" && p.stopRecoveryURI == uri {
		p.stopRecoveryFailures++
		return stopActionAdvance, uri
	}
	p.stopRecoveryURI = uri
	p.stopRecoveryFailures++
	return stopActionReload, uri
}

// resetStopRecoveryGuard clears the stop-recovery episode; fresh user-driven
// loads call this directly so failures on one track accumulate toward the cap.
func (p *AppPlayer) resetStopRecoveryGuard() {
	p.stopRecoveryURI = ""
	p.stopRecoveryFailures = 0
}

// maybeResetStopRecoveryGuard clears the guard when the committed track differs;
// a same-track commit is the recovery's own reload and must keep the guard, or
// one persistently failing track reloads forever.
func (p *AppPlayer) maybeResetStopRecoveryGuard(committedURI string) {
	if p.stopRecoveryURI == "" || committedURI != p.stopRecoveryURI {
		p.resetStopRecoveryGuard()
	}
}

// isStaleStopSource reports whether a fork Stop names a superseded source: the
// output loop reads ahead while Run loads the next track, so a previous-track
// Stop can arrive after the new commit. A nil source is never stale.
func (p *AppPlayer) isStaleStopSource(failedSource golibrespot.AudioSource) bool {
	if failedSource == nil || p.primaryStream == nil || p.primaryStream.Source == nil {
		return false
	}
	return p.primaryStream.Source != failedSource
}

// isUnplayableMediaError reports typed permanent failures, safe to remember and
// skip without retry; everything else stays retryable.
func isUnplayableMediaError(err error) bool {
	return errors.Is(err, golibrespot.ErrMediaRestricted) ||
		errors.Is(err, golibrespot.ErrNoSupportedFormats)
}

func (p *AppPlayer) rememberDeadTrack(uri string) {
	if uri == "" {
		return
	}
	if p.deadTracks == nil {
		p.deadTracks = make(map[string]struct{})
	}
	if _, ok := p.deadTracks[uri]; ok {
		return
	}
	if len(p.deadTrackOrder) >= deadTrackMemoryCap {
		delete(p.deadTracks, p.deadTrackOrder[0])
		p.deadTrackOrder = p.deadTrackOrder[1:]
	}
	p.deadTracks[uri] = struct{}{}
	p.deadTrackOrder = append(p.deadTrackOrder, uri)
}

func (p *AppPlayer) isDeadTrack(uri string) bool {
	if uri == "" {
		return false
	}
	_, ok := p.deadTracks[uri]
	return ok
}

func (p *AppPlayer) clearDeadTracks() {
	p.deadTracks = nil
	p.deadTrackOrder = nil
}

// handleUnexpectedStop answers a fork output-device Stop with a bounded, visible
// recovery (Stop advances and surfaces nothing, so without this the player sits
// silent). The error-only push must be the final send: a state push resets the
// TUI's playback error.
func (p *AppPlayer) handleUnexpectedStop(failedSource golibrespot.AudioSource) {
	if p.isStaleStopSource(failedSource) {
		p.runtime.Log.Debug("ignoring stale stop for a superseded source")
		p.emitPlaybackStateLight()
		return
	}
	action, uri := p.planStopRecovery()
	switch action {
	case stopActionPaused:
		p.runtime.Log.Warn("output stopped while paused")
		// Stay paused but mark the transport dead: only a not-playing state routes
		// the next press to Resume, and that play recreates the gone output.
		p.outputRecreateOnPlay = true
		p.setPlayerTransportState(false, false, true)
		p.emitCommandFailure(p.opGen, 0, "playback stopped — press play to retry", true)
	case stopActionReload:
		p.emitTransportStoppedSnapshot()
		if p.asyncEnabled() {
			p.reloadAfterOutputFailureAsync(uri)
			return
		}
		p.reloadAfterOutputFailure(uri)
	case stopActionAdvance:
		p.emitTransportStoppedSnapshot()
		if p.asyncEnabled() {
			p.advanceAfterOutputFailureAsync()
			return
		}
		p.advanceAfterOutputFailure()
	case stopActionGiveUp:
		p.runtime.Log.WithField("uri", uri).Error("giving up output-error recovery after repeated failures")
		// Same transport-dead reasoning: report stopped so the toggle reaches Resume.
		p.outputRecreateOnPlay = true
		p.setPlayerTransportState(false, false, false)
		p.emitCommandFailure(p.opGen, 0, "playback stopped after repeated output errors — press play to retry", true)
	default:
		p.emitPlaybackStateLight()
	}
}

// Publish an idle snapshot before recovery performs slow stream/network work.
func (p *AppPlayer) emitTransportStoppedSnapshot() {
	p.setPlayerPositionAtNow(p.currentPositionMs())
	p.setPlayerTransportState(false, false, false)
	p.emitPlaybackStateLight()
}

// Rebuilds once; failure falls through to the advance path instead of looping.
func (p *AppPlayer) reloadAfterOutputFailure(uri string) {
	p.runtime.Log.WithField("uri", uri).Warn("output device failed, reloading current track")
	p.dropSuspectCachedStream(uri)
	p.setPlayerPositionAtNow(p.currentPositionMs())
	stopCtx, stopCancel := context.WithTimeout(p.ownerContext(), trackTransitionTimeout)
	defer stopCancel()
	if err := p.loadCurrentTrack(stopCtx, false, true); err != nil {
		p.runtime.Log.WithError(err).Error("output-error reload failed, advancing to next track")
		p.advanceAfterOutputFailure()
		return
	}
	p.emitCommandFailure(p.opGen, 0, "output error — playback recovered", false)
}

func (p *AppPlayer) advanceAfterOutputFailure() {
	advanced, err := p.runAdvanceNextTransition("output_error_recovery", true, true)
	msg := "output error — skipped to next track"
	switch {
	case err != nil:
		p.runtime.Log.WithError(err).Error("output-error advance failed")
		msg = "output error — could not advance, press next to continue"
		p.setTerminalError(p.opGen, 0, msg)
	case !advanced:
		// Contention and an exhausted queue are indistinguishable; only a manual next helps.
		msg = "output error — press next to continue"
		p.setTerminalError(p.opGen, 0, msg)
	}
	p.emitCommandFailure(p.opGen, 0, msg, p.terminalErrActive)
}

// dropSuspectCachedStream discards the pre-failure cached copy so recovery builds
// a fresh stream; re-promoting it risks replaying the same failure.
func (p *AppPlayer) dropSuspectCachedStream(uri string) {
	if p.transitionCache == nil || uri == "" {
		return
	}
	id, err := golibrespot.SpotifyIdFromUri(uri)
	if err != nil {
		return
	}
	if cached := p.takeTransitionCachedStream(*id); cached != nil {
		p.runtime.Log.WithField("uri", uri).Debug("dropping pre-failure cached stream before reload")
		closeStreamAsync(cached)
	}
}

type skipToFunc func(*connectpb.ContextTrack) bool

func carryManualQueue(prev, next *tracks.List) {
	if prev == nil || next == nil {
		return
	}
	for _, track := range prev.UpcomingQueue() {
		next.AddToQueue(track)
	}
}

func (p *AppPlayer) loadContext(ctx context.Context, spotCtx *connectpb.Context, skipTo skipToFunc, paused, drop bool) error {
	// A user-driven context load abandons the old stop-recovery episode and dead-track
	// memory: both track one context's failures, and a new track set re-proves both.
	p.resetStopRecoveryGuard()
	p.clearDeadTracks()
	ctxTracks, err := p.newTrackList(ctx, spotCtx)
	if err != nil {
		return fmt.Errorf("failed creating track list: %w", err)
	}
	return p.commitLoadedContext(ctx, spotCtx, ctxTracks, skipTo, paused, drop, true, true, false)
}

func (p *AppPlayer) loadContextForOccurrence(ctx context.Context, spotCtx *connectpb.Context, target trackOccurrenceTarget, paused, drop, wrapFromCurrent bool) error {
	ctxTracks, err := p.newTrackList(ctx, spotCtx)
	if err != nil {
		return fmt.Errorf("failed creating track list: %w", err)
	}
	if err := ctxTracks.Seek(ctx, target.matcher()); err != nil {
		return fmt.Errorf("%w: %w", ErrTrackOccurrenceUnavailable, err)
	}
	allowShuffle := p.state != nil && p.state.player != nil && p.state.player.Options != nil && p.state.player.Options.ShufflingContext
	if spotCtx.Restrictions != nil && len(spotCtx.Restrictions.DisallowTogglingShuffleReasons) > 0 {
		allowShuffle = false
	}
	if err := ctxTracks.ToggleShuffle(ctx, allowShuffle); err != nil {
		return fmt.Errorf("failed shuffling context: %w", err)
	}
	if wrapFromCurrent {
		ctxTracks.WrapPlaybackFromCurrent()
	}
	p.resetStopRecoveryGuard()
	p.clearDeadTracks()
	p.prepareLocalPlayOrigin()
	err = p.commitLoadedContext(ctx, spotCtx, ctxTracks, nil, paused, drop, true, false, true)
	if allowShuffle || wrapFromCurrent {
		p.tracksOrderMutated = true
	}
	return err
}

// loadAutoplayContext deliberately starts from the station's first available
// page. Spotify station page URLs can return 404 beyond that page; the normal
// context seek eagerly loads every page and then clears the track list on error.
func (p *AppPlayer) loadAutoplayContext(ctx context.Context, spotCtx *connectpb.Context, drop bool) error {
	p.resetStopRecoveryGuard()
	p.clearDeadTracks()
	ctxTracks, err := p.newTrackList(ctx, spotCtx)
	if err != nil {
		return fmt.Errorf("failed creating autoplay track list: %w", err)
	}
	if !ctxTracks.GoNext(ctx) {
		return fmt.Errorf("autoplay station %s has no tracks on its first page", spotCtx.Uri)
	}
	// Shuffling a station also forces a full-page scan, which is unsupported for
	// the ephemeral radio-router station URLs. Keep the first-page order instead.
	if p.state.player.Options == nil {
		p.state.player.Options = &connectpb.ContextPlayerOptions{}
	}
	p.state.player.Options.ShufflingContext = false
	return p.commitLoadedContext(ctx, spotCtx, ctxTracks, nil, false, drop, false, false, false)
}

func (p *AppPlayer) commitLoadedContext(
	ctx context.Context,
	spotCtx *connectpb.Context,
	ctxTracks *tracks.List,
	skipTo skipToFunc,
	paused, drop, loadAllTracks, prepareTrackList, strictOccurrence bool,
) error {
	previousContextURI := strings.TrimSpace(p.state.player.ContextUri)
	newContextURI := strings.TrimSpace(spotCtx.Uri)
	if newContextURI != "" && !strings.HasPrefix(newContextURI, "spotify:station:") {
		p.autoplaySourceContextURI = newContextURI
	} else if p.autoplaySourceContextURI == "" && previousContextURI != "" && !strings.HasPrefix(previousContextURI, "spotify:station:") {
		p.autoplaySourceContextURI = previousContextURI
	}
	golibrespot.SetPaused(p.state.player, paused)
	sessionId := make([]byte, 16)
	if _, err := rand.Read(sessionId); err != nil {
		p.runtime.Log.WithError(err).Warn("failed generating session ID")
	}
	p.state.player.SessionId = base64.StdEncoding.EncodeToString(sessionId)
	p.state.player.ContextUri = spotCtx.Uri
	p.state.player.ContextUrl = spotCtx.Url
	p.state.player.Restrictions = spotCtx.Restrictions
	p.state.player.ContextRestrictions = spotCtx.Restrictions
	if spotCtx.Restrictions != nil {
		if len(spotCtx.Restrictions.DisallowTogglingShuffleReasons) > 0 {
			p.state.player.Options.ShufflingContext = false
		}
		if len(spotCtx.Restrictions.DisallowTogglingRepeatTrackReasons) > 0 {
			p.state.player.Options.RepeatingTrack = false
		}
		if len(spotCtx.Restrictions.DisallowTogglingRepeatContextReasons) > 0 {
			p.state.player.Options.RepeatingContext = false
		}
	}
	if p.state.player.ContextMetadata == nil {
		p.state.player.ContextMetadata = map[string]string{}
	}
	maps.Copy(p.state.player.ContextMetadata, spotCtx.Metadata)
	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = 0
	if prepareTrackList {
		if skipTo == nil {
			if err := ctxTracks.TrySeek(ctx, func(_ *connectpb.ContextTrack) bool { return true }); err != nil {
				return fmt.Errorf("failed seeking to track: %w", err)
			}
		} else if err := ctxTracks.TrySeek(ctx, skipTo); err != nil {
			return fmt.Errorf("failed seeking to track: %w", err)
		}
		if err := ctxTracks.ToggleShuffle(ctx, p.state.player.Options.ShufflingContext); err != nil {
			return fmt.Errorf("failed shuffling context: %w", err)
		}
	}
	carryManualQueue(p.state.tracks, ctxTracks)
	p.installTrackList(ctxTracks)
	if prepareTrackList && p.state.player.Options != nil && p.state.player.Options.ShufflingContext {
		p.tracksOrderMutated = true
	}
	p.resetQueueMetaForContext()
	p.resetPlaybackCaches(true)
	p.syncPlayerTrackState(ctxTracks, nil)
	var allTracks []*connectpb.ProvidedTrack
	if loadAllTracks {
		allTracks = ctxTracks.AllTracks(ctx)
		// Refresh Connect's queue after all pages are loaded.
		p.syncPlayerTrackState(ctxTracks, nil)
	}
	// Head cover URLs are computed on Run (tracks.List is single-goroutine);
	// the batch itself runs off it.
	headURIs := headImageURIs(ctxTracks.UpcomingTracksLoaded(headImageWindow), p.queueHeadImageMissing, headImageWindow)
	p.scheduleQueueTopUp()
	p.queueHeadWarmInFlight.Store(true)
	currentURI := ""
	if p.state.player.Track != nil {
		currentURI = p.state.player.Track.Uri
	}
	go func() {
		defer p.queueMetaPending.Store(false)
		defer p.queueHeadWarmInFlight.Store(false)
		metaCtx, metaCancel := context.WithTimeout(p.ownerContext(), metadataSweepTimeout)
		defer metaCancel()
		sweepStart := time.Now()
		p.resolveContextQueueMetadata(metaCtx, allTracks, headURIs, currentURI)
		p.runtime.Log.WithField("elapsed_ms", time.Since(sweepStart).Milliseconds()).WithField("tracks", len(allTracks)).Debug("queue metadata sweep finished")
	}()
	if err := p.loadCurrentTrack(ctx, paused, drop); err != nil {
		if isUnplayableMediaError(err) {
			if strictOccurrence {
				return fmt.Errorf("%w: %w", ErrTrackOccurrenceUnavailable, err)
			}
			p.rememberDeadTrack(p.currentTrackURI())
			p.runtime.Log.WithError(err).Info("first track unplayable, skipping to next")
			if _, advErr := p.advanceNext(ctx, true, drop); advErr != nil {
				return fmt.Errorf("failed loading current track (load context): %w", advErr)
			}
			return nil
		}
		return fmt.Errorf("failed loading current track (load context): %w", err)
	}
	return nil
}

func (p *AppPlayer) loadCurrentTrack(ctx context.Context, paused, drop bool) error {
	if p.state == nil || p.state.player == nil || p.state.player.Track == nil || p.state.player.Track.Uri == "" {
		return fmt.Errorf("no current track")
	}
	// Defer closing the old primary until SetPrimaryStream replaces it: closing first
	// leaves the output goroutine reading a closed cgo decoder.
	var oldStream *player.Stream
	var setPrimaryDone bool
	defer func() {
		if setPrimaryDone {
			closeStreamAsync(oldStream)
		} else if oldStream != nil && p.primaryStream == nil {
			p.primaryStream = oldStream
		}
	}()

	if p.primaryStream != nil {
		p.sess.Events().OnPrimaryStreamUnload(p.primaryStream, p.currentPositionMs())
		oldStream = p.primaryStream
		p.primaryStream = nil
	}
	spotId, err := golibrespot.SpotifyIdFromUri(p.state.player.Track.Uri)
	if err != nil {
		return fmt.Errorf("failed parsing uri: %w", err)
	}
	if spotId.Type() != golibrespot.SpotifyIdTypeTrack && spotId.Type() != golibrespot.SpotifyIdTypeEpisode {
		return fmt.Errorf("unsupported spotify type: %s", spotId.Type())
	}
	// Read the intended start position BEFORE the wall-clock rebase: UpdateTimestamp
	// inflates PositionAsOfTimestamp, and a "fresh start" inferred from the inflated
	// value misses the staged transition-cache promotion. Callers encode intent in the
	// pre-rebase value: 0 on advance/skip/transfer, setPlayerPositionAtNow on reloads.
	trackPosition := max(p.state.player.PositionAsOfTimestamp, 0)
	golibrespot.UpdateTimestamp(p.state.player, 0)
	if p.state.player.PositionAsOfTimestamp < 0 {
		p.state.player.PositionAsOfTimestamp = 0
	}
	p.setPlayerTransportState(true, true, paused)
	p.state.player.PlaybackSpeed = 0
	var prefetched bool
	var promotedSecondary bool
	if p.secondaryStream != nil && p.secondaryStream.Is(*spotId) {
		if stagedStreamMaxAge > 0 && !p.secondaryStreamStagedAt.IsZero() && time.Since(p.secondaryStreamStagedAt) > stagedStreamMaxAge {
			p.clearSecondaryStream()
		} else {
			// Promote without clearing the player's secondary slot: SetSecondaryStream(nil)
			// closes the displaced source, which mid-track is this very stream.
			// SetPrimaryStream drops the alias.
			p.primaryStream = p.secondaryStream
			p.secondaryStream = nil
			p.secondaryStreamStagedAt = time.Time{}
			promotedSecondary = true
			prefetched = true
		}
	}
	if p.primaryStream == nil {
		if trackPosition == 0 {
			if cached := p.takeFreshTransitionCachedStream(*spotId); cached != nil {
				p.primaryStream = cached
				prefetched = true
			}
		}
		if p.primaryStream == nil {
			p.clearSecondaryStream()
			prefetched = false
			var err error
			p.primaryStream, err = p.createStream(ctx, *spotId, trackPosition)
			if err != nil {
				return fmt.Errorf("failed creating stream for %s: %w", spotId, err)
			}
		}
	}
	p.outputOpMu.Lock()
	if err := p.player.SetPrimaryStream(p.primaryStream.Source, paused, drop); err != nil {
		failed := p.primaryStream
		p.primaryStream = oldStream
		oldStream = nil
		if promotedSecondary && p.outputSecondary == failed {
			// The alias survived SetPrimaryStream; clear it so the dead stream cannot
			// auto-promote when the old track ends.
			p.player.SetSecondaryStream(nil)
			p.outputSecondary = nil
		}
		p.outputOpMu.Unlock()
		if failed != nil && failed != p.primaryStream {
			closeStreamAsync(failed)
		}
		return fmt.Errorf("failed setting stream for %s: %w", spotId, err)
	}
	setPrimaryDone = true
	prevOutput := p.outputStream
	p.outputStream = p.primaryStream
	p.outputStreamGen = p.player.StreamGen()
	streamGen := p.outputStreamGen
	if promotedSecondary && p.outputSecondary == p.primaryStream {
		p.outputSecondary = nil
	}
	p.outputOpMu.Unlock()
	if prevOutput != oldStream && prevOutput != p.primaryStream {
		closeStreamAsync(prevOutput)
	}
	p.installedStream = p.primaryStream
	p.activeStreamGen = streamGen
	// Any committed load revives the output; a same-track commit keeps the
	// stop-recovery guard.
	p.outputRecreateOnPlay = false
	p.clearTerminalError()
	p.maybeResetStopRecoveryGuard(spotId.Uri())
	// A promoted secondary is already playing (the fork crossfaded into it ahead of
	// this advance): seeking to 0 would rewind the fade-consumed decoder and restart
	// the heard track. Fresh decoders start at 0, so seek only for nonzero resume.
	if trackPosition != 0 || !promotedSecondary {
		if err := p.player.SeekMs(trackPosition); err != nil {
			p.runtime.Log.WithError(err).WithField("position_ms", trackPosition).Warn("seek after load failed")
		}
	}
	p.sess.Events().PostPrimaryStreamLoad(p.primaryStream, paused)
	p.runtime.Log.WithField("uri", spotId.Uri()).Infof("loaded %s %s (paused: %t, position: %dms, duration: %dms, prefetched: %t)", spotId.Type(), strconv.QuoteToGraphic(p.primaryStream.Media.Name()), paused, trackPosition, p.primaryStream.Media.Duration(), prefetched)
	golibrespot.UpdateTimestamp(p.state.player, 0)
	p.state.player.PlaybackId = hex.EncodeToString(p.primaryStream.PlaybackId)
	p.state.player.Duration = int64(p.primaryStream.Media.Duration())
	if p.state.player.Duration > 0 && p.state.player.PositionAsOfTimestamp > p.state.player.Duration {
		p.state.player.PositionAsOfTimestamp = p.state.player.Duration
	}
	p.setPlayerTransportState(true, false, paused)
	p.updateState()
	p.schedulePrefetchNext()
	p.emitPlaybackState()
	// Warm the coming covers ahead of the next skip; no-op when warm or busy.
	p.maybeWarmQueueHeadImages()
	return nil
}

func (p *AppPlayer) setOptions(ctx context.Context, repeatingContext *bool, repeatingTrack *bool, shufflingContext *bool, modes map[string]string) error {
	var scheduleQueueTopUp bool
	if p == nil || p.state == nil || p.state.player == nil {
		return nil
	}
	if p.state.player.Options == nil {
		// A modes-only set_options has nothing to resolve without existing options.
		if len(modes) == 0 {
			return nil
		}
		p.state.player.Options = &connectpb.ContextPlayerOptions{}
	}
	curr := playbackdomain.TraversalOptions{
		RepeatContext: p.state.player.Options.RepeatingContext,
		RepeatTrack:   p.state.player.Options.RepeatingTrack,
		Shuffle:       p.state.player.Options.ShufflingContext,
	}
	next := playbackdomain.ResolveOptions(curr, repeatingContext, repeatingTrack, shufflingContext)

	// Toggle shuffle first: it is the only fallible operation, so repeat options stay
	// unchanged on failure.
	if p.state.tracks != nil && next.Shuffle != curr.Shuffle {
		if err := p.state.tracks.ToggleShuffle(ctx, next.Shuffle); err != nil {
			p.runtime.Log.WithError(err).Errorf("failed toggling shuffle context (value: %t)", next.Shuffle)
			return err
		}
		if next.Shuffle {
			p.tracksOrderMutated = true
		}
		p.state.player.Options.ShufflingContext = next.Shuffle
		p.resetPlaybackCaches(true)
		p.syncPlayerTrackState(p.state.tracks, nil)
		if next.Shuffle {
			p.scheduleShuffleCacheRefresh()
		}
		scheduleQueueTopUp = true
	}

	var requiresUpdate bool
	if next.RepeatContext != curr.RepeatContext {
		p.state.player.Options.RepeatingContext = next.RepeatContext
		requiresUpdate = true
	}
	if next.RepeatTrack != curr.RepeatTrack {
		p.state.player.Options.RepeatingTrack = next.RepeatTrack
		p.bumpPrefetchGeneration()
		if next.RepeatTrack {
			p.clearSecondaryStream()
		}
		requiresUpdate = true
	}
	if next.Shuffle != curr.Shuffle {
		requiresUpdate = true
	}
	// Modes are opaque echo state, merged without changing playback.
	for k, v := range modes {
		if p.state.player.Options.Modes[k] != v {
			if p.state.player.Options.Modes == nil {
				p.state.player.Options.Modes = map[string]string{}
			}
			p.state.player.Options.Modes[k] = v
			requiresUpdate = true
		}
	}
	if requiresUpdate {
		p.logRepeatShuffleInvariant("set_options")
		p.updateState()
		p.emitPlaybackState()
	}
	if scheduleQueueTopUp {
		p.scheduleQueueTopUp()
	}
	return nil
}

func (p *AppPlayer) addToQueue(_ context.Context, track *connectpb.ContextTrack) {
	if p == nil || p.state == nil || p.state.tracks == nil {
		if p != nil && p.runtime != nil {
			p.runtime.Log.Warnf("cannot add to queue without a context")
		}
		return
	}
	if track == nil || strings.TrimSpace(track.Uri) == "" {
		return
	}
	if track.Uid == "" {
		p.state.queueID++
		track.Uid = fmt.Sprintf("q%d", p.state.queueID)
	}
	p.state.tracks.AddToQueue(track)
	p.afterQueueEdit()
}

func (p *AppPlayer) queueAdd(cmd TUICommand) error {
	if p == nil {
		return errors.New("cannot add to queue without a context")
	}
	uri := strings.TrimSpace(cmd.URI)
	if uri == "" {
		p.emitCommandFailure(p.nextOpGen(), cmd.ReqToken, "empty track URI", false)
		return errors.New("empty track URI")
	}
	if strings.HasPrefix(uri, "spotify:album:") ||
		strings.HasPrefix(uri, "spotify:artist:") ||
		strings.HasPrefix(uri, "spotify:playlist:") {
		p.emitCommandFailure(p.nextOpGen(), cmd.ReqToken, "only tracks can be queued", false)
		return errors.New("only tracks can be queued")
	}
	if !strings.HasPrefix(uri, "spotify:") {
		uri = "spotify:track:" + uri
	}
	if p.state == nil || p.state.tracks == nil {
		p.emitCommandFailure(p.nextOpGen(), cmd.ReqToken, "Start playback to queue a track", false)
		return errors.New("cannot add to queue without a context")
	}
	if len(cmd.Seed) > 0 {
		p.seedQueueMeta(cmd.Seed)
	}
	p.addToQueue(context.Background(), &connectpb.ContextTrack{Uri: uri})
	return nil
}

func (p *AppPlayer) queueClear(cmd TUICommand) error {
	if p == nil {
		return errors.New("no queue loaded")
	}
	if p.state == nil || p.state.tracks == nil {
		p.emitCommandFailure(p.nextOpGen(), cmd.ReqToken, "no queue loaded", false)
		return errors.New("no queue loaded")
	}
	if p.state.tracks.UpNextManualCount() == 0 {
		p.emitCommandFailure(p.nextOpGen(), cmd.ReqToken, "no queued tracks to clear", false)
		return nil
	}
	p.state.tracks.SetQueue(nil, nil)
	p.afterQueueEdit()
	return nil
}

func (p *AppPlayer) queueRemove(index int) error {
	if p.state == nil || p.state.tracks == nil {
		return errors.New("no queue loaded")
	}
	if !p.state.tracks.RemoveUpNext(index) {
		p.emitQueueEditError("queue changed — retry the edit")
		return errors.New("queue remove out of range")
	}
	p.tracksOrderMutated = true
	p.afterQueueEdit()
	return nil
}

func (p *AppPlayer) queueReorder(from, to int) error {
	if p.state == nil || p.state.tracks == nil {
		return errors.New("no queue loaded")
	}
	if !p.state.tracks.ReorderUpNext(from, to) {
		p.emitQueueEditError("queue changed — retry the edit")
		return errors.New("queue reorder out of range")
	}
	p.tracksOrderMutated = true
	p.afterQueueEdit()
	return nil
}

// Surface stale-index edits as playback errors; Run only logs.
func (p *AppPlayer) emitQueueEditError(msg string) {
	p.emitCommandFailure(p.opGen, 0, msg, false)
}

func (p *AppPlayer) queueJump(ctx context.Context, index int) error {
	if p.state == nil || p.state.tracks == nil {
		return errors.New("no queue loaded")
	}
	if !p.state.tracks.GoToQueueEntry(index) {
		p.emitQueueEditError("queue changed — retry the edit")
		return errors.New("queue jump out of range")
	}
	p.syncPlayerTrackState(p.state.tracks, nil)
	p.updateState()
	p.emitPlaybackState()
	if p.player == nil {
		return nil
	}
	if err := p.loadCurrentTrackFromTransition(ctx, false, true, "queue jump"); err != nil {
		p.runtime.Log.WithError(err).Error("failed loading queue-jump target")
	}
	return nil
}

func (p *AppPlayer) invalidateStaleSecondaryStream() {
	if p == nil {
		return
	}
	var next *connectpb.ContextTrack
	if p.state != nil && p.state.tracks != nil {
		next = p.state.tracks.PeekNextLoaded()
	}
	if p.secondaryStream != nil {
		if next != nil {
			if id, err := golibrespot.SpotifyIdFromUri(strings.TrimSpace(next.Uri)); err == nil && p.secondaryStream.Is(*id) {
				return
			}
		}
		p.clearSecondaryStream()
	}
	p.bumpPrefetchGeneration()
}

func (p *AppPlayer) afterQueueEdit() {
	p.syncPlayerTrackState(p.state.tracks, nil)
	p.updateState()
	p.invalidateStaleSecondaryStream()
	p.schedulePrefetchNext()
	p.emitPlaybackState()
}

func (p *AppPlayer) setQueue(_ context.Context, prev []*connectpb.ContextTrack, next []*connectpb.ContextTrack) {
	if p.state.tracks == nil {
		p.runtime.Log.Warnf("cannot set queue without a context")
		return
	}
	p.state.tracks.SetQueue(prev, next)
	p.syncPlayerTrackState(p.state.tracks, next)
	p.updateState()
	p.invalidateStaleSecondaryStream()
	p.schedulePrefetchNext()
	p.emitPlaybackState()
}

func (p *AppPlayer) play(_ context.Context) error {
	if p.primaryStream == nil {
		return fmt.Errorf("no primary stream")
	}
	if p.outputRecreateOnPlay {
		// The last stop closed the output and fork Play answers silent success with
		// out == nil, so rebuild the output instead of reporting playing with no audio.
		return p.retryPlaybackAfterOutputFailure()
	}
	seekPos := golibrespot.TrackPosition(p.state.player, 0)
	seekPos = max(0, min(seekPos, int64(p.primaryStream.Media.Duration())))
	if err := p.player.SeekMs(seekPos); err != nil {
		return fmt.Errorf("failed seeking before play: %w", err)
	}
	if err := p.player.Play(); err != nil {
		return fmt.Errorf("failed starting playback: %w", err)
	}
	streamPos := p.currentPositionMs()
	p.setPlayerPositionAtNow(streamPos)
	p.setPlayerTransportState(true, false, false)
	p.updateState()
	p.schedulePrefetchNext()
	p.emitPlaybackStateLight()
	return nil
}

// retryPlaybackAfterOutputFailure rebuilds the output for an explicit play press;
// unlike the automatic reload it never advances: a failure stays put and says so.
func (p *AppPlayer) retryPlaybackAfterOutputFailure() error {
	uri := ""
	if p.state.player.Track != nil {
		uri = p.state.player.Track.Uri
	}
	p.runtime.Log.WithField("uri", uri).Warn("recreating dead output for manual play retry")
	p.dropSuspectCachedStream(uri)
	p.setPlayerPositionAtNow(p.currentPositionMs())
	retryCtx, retryCancel := context.WithTimeout(p.ownerContext(), trackTransitionTimeout)
	defer retryCancel()
	if err := p.loadCurrentTrack(retryCtx, false, true); err != nil {
		p.runtime.Log.WithError(err).Error("manual play retry failed")
		p.emitCommandFailure(p.opGen, 0, "could not restart playback — press next to continue", true)
		return fmt.Errorf("failed restarting playback after output failure: %w", err)
	}
	return nil
}

func (p *AppPlayer) pause(_ context.Context) error {
	if p.primaryStream == nil {
		return fmt.Errorf("no primary stream")
	}
	streamPos := p.currentPositionMs()
	if err := p.player.Pause(); err != nil {
		return fmt.Errorf("failed pausing playback: %w", err)
	}
	p.setPlayerPositionAtNow(streamPos)
	p.setPlayerTransportState(true, false, true)
	p.updateState()
	p.emitPlaybackStateLight()
	return nil
}

func (p *AppPlayer) seek(_ context.Context, position int64) error {
	if p.primaryStream == nil {
		return fmt.Errorf("no primary stream")
	}
	requestedPosition := position
	oldPosition := p.currentPositionMs()
	duration := int64(p.primaryStream.Media.Duration())
	position = max(0, min(position, duration))
	if position != requestedPosition {
		p.runtime.Log.WithField("requested_ms", requestedPosition).
			WithField("bounded_ms", position).
			WithField("duration_ms", duration).
			Warn("seek target clamped to valid range")
	}
	if position == duration {
		p.runtime.Log.WithField("repeat_track", p.state.player.Options != nil && p.state.player.Options.RepeatingTrack).
			WithField("repeat_context", p.state.player.Options != nil && p.state.player.Options.RepeatingContext).
			WithField("shuffle_context", p.state.player.Options != nil && p.state.player.Options.ShufflingContext).
			Debug("seek landed at track end")
	}
	if err := p.player.SeekMs(position); err != nil {
		return err
	}
	p.setPlayerPositionAtNow(position)
	p.updateState()
	p.schedulePrefetchNext()
	p.sess.Events().OnPlayerSeek(p.primaryStream, oldPosition, position)
	p.emitPlaybackStateLight()
	return nil
}

func (p *AppPlayer) skipPrev(ctx context.Context, allowSeeking bool) error {
	if p.state == nil || p.state.player == nil || p.state.player.Track == nil {
		return fmt.Errorf("no current track")
	}
	if allowSeeking && p.currentPositionMs() > 3000 {
		return p.seek(ctx, 0)
	}
	p.sess.Events().OnPlayerSkipBackward(p.primaryStream, p.currentPositionMs())
	if p.state.tracks != nil {
		p.state.tracks.GoPrev()
		p.syncPlayerTrackState(p.state.tracks, nil)
	}
	if err := p.loadCurrentTrackFromTransition(ctx, p.state.player.IsPaused, true, "skip prev"); err != nil {
		// Emit even on failure: the TUI releases a transport transition only on update.
		p.emitPlaybackState()
		return err
	}
	return nil
}

func (p *AppPlayer) skipNext(ctx context.Context, track *connectpb.ContextTrack) error {
	if p == nil || p.state == nil || p.state.tracks == nil {
		return nil
	}
	if p.sess != nil && p.sess.Events() != nil {
		p.sess.Events().OnPlayerSkipForward(p.primaryStream, p.currentPositionMs(), track != nil)
	}
	if track != nil {
		contextSpotType := golibrespot.InferSpotifyIdTypeFromContextUri(p.state.player.ContextUri)
		if err := p.state.tracks.TrySeek(ctx, tracks.ContextTrackComparator(contextSpotType, track)); err != nil {
			return err
		}
		p.bumpPrefetchGeneration()
		p.syncPlayerTrackState(p.state.tracks, nil)
		if err := p.loadCurrentTrackFromTransition(ctx, p.state.player.IsPaused, true, "skip next"); err != nil {
			// Emit even on failure: the TUI releases a transport transition only on update.
			p.emitPlaybackState()
			return err
		}
		return nil
	}
	// Share the transition wrapper with auto-advance so a failed skip emits state
	// and cannot interleave with an in-flight advance.
	if _, err := p.runAdvanceNextTransition("skip_next", true, true); err != nil {
		return fmt.Errorf("failed skipping to next track: %w", err)
	}
	return nil
}

type advanceNextSelection struct {
	hasNextTrack   bool
	trackChanged   bool
	wrappedContext bool
}

func (p *AppPlayer) selectAdvanceNextTarget(ctx context.Context, forceNext bool) advanceNextSelection {
	var selection advanceNextSelection
	if p.state == nil || p.state.player == nil || p.state.tracks == nil {
		return selection
	}
	repeatingTrack := p.state.player.Options != nil && p.state.player.Options.RepeatingTrack
	if !forceNext && repeatingTrack {
		selection.hasNextTrack = true
		return selection
	}
	selection.hasNextTrack = p.state.tracks.GoNext(ctx)
	selection.trackChanged = true
	if selection.hasNextTrack {
		return selection
	}
	selection.wrappedContext = p.state.tracks.GoStart(ctx)
	selection.hasNextTrack = selection.wrappedContext
	repeatingContext := p.state.player.Options != nil && p.state.player.Options.RepeatingContext
	if !repeatingContext {
		selection.hasNextTrack = false
		selection.wrappedContext = false
	}
	return selection
}

func (p *AppPlayer) applyAdvanceNextSelection(_ context.Context, selection advanceNextSelection, forceNext bool) {
	if p.state == nil || p.state.player == nil {
		return
	}
	if selection.trackChanged && p.state.tracks != nil {
		p.syncPlayerTrackState(p.state.tracks, nil)
	}
	if !forceNext && p.state.player.Options != nil && p.state.player.Options.RepeatingTrack && !selection.trackChanged && selection.hasNextTrack {
		p.clearSecondaryStream()
	}
	p.state.player.IsPaused = !selection.hasNextTrack
}

func (p *AppPlayer) currentTrackID() string {
	if p.state == nil || p.state.player == nil || p.state.player.Track == nil {
		return ""
	}
	return golibrespot.NormalizeSpotifyId(p.state.player.Track.Uri)
}

func (p *AppPlayer) logAdvanceInvariants(forceNext bool, selection advanceNextSelection, beforeTrackID string) {
	if p.state == nil || p.state.player == nil {
		return
	}
	afterTrackID := p.currentTrackID()
	repeatTrack := p.state.player.Options != nil && p.state.player.Options.RepeatingTrack
	repeatContext := p.state.player.Options != nil && p.state.player.Options.RepeatingContext
	if !forceNext && repeatTrack && beforeTrackID != "" && afterTrackID != "" && beforeTrackID != afterTrackID {
		p.runtime.Log.WithField("before", beforeTrackID).WithField("after", afterTrackID).Warn("repeat-track invariant violated: current track changed on auto-advance")
	}
	if selection.wrappedContext && !repeatContext {
		p.runtime.Log.Warn("repeat-context invariant violated: wrapped context while repeat context is disabled")
	}
	if selection.hasNextTrack && afterTrackID == "" {
		p.runtime.Log.Warn("transition invariant violated: next track was selected but current track is empty")
	}
	if !selection.hasNextTrack && !forceNext && repeatTrack {
		p.runtime.Log.Warn("repeat-track invariant violated: no next track selected during auto-advance")
	}
}

const (
	maxUnplayableRealLoads = 10
	maxDeadTrackVisits     = 256
)

type trackOccurrence struct {
	page  uint32
	track uint32
	uid   string
	uri   string
}

func (p *AppPlayer) currentTrackURI() string {
	if p == nil || p.state == nil || p.state.player == nil || p.state.player.Track == nil {
		return ""
	}
	return p.state.player.Track.Uri
}

func (p *AppPlayer) currentContextOccurrence() (trackOccurrence, bool) {
	if p == nil || p.state == nil || p.state.player == nil || p.state.player.Track == nil {
		return trackOccurrence{}, false
	}
	tr := p.state.player.Track
	if tr.Metadata != nil && tr.Metadata["is_queued"] == "true" {
		return trackOccurrence{}, false
	}
	var page, track uint32
	if p.state.tracks != nil {
		if idx := p.state.tracks.Index(); idx != nil {
			page = idx.Page
			track = idx.Track
		}
	} else if idx := p.state.player.Index; idx != nil {
		page = idx.Page
		track = idx.Track
	}
	return trackOccurrence{
		page:  page,
		track: track,
		uid:   tr.Uid,
		uri:   tr.Uri,
	}, true
}

func (p *AppPlayer) stopOnUnplayableExhaustion(reason string, reqTokens ...int) {
	reqToken := 0
	if len(reqTokens) != 0 {
		reqToken = reqTokens[0]
	}
	p.runtime.Log.Warn(reason)
	p.cancelActiveLoad()
	p.stopPlayerOutput()
	p.setPlayerTransportState(false, false, false)
	p.setTerminalError(p.opGen, reqToken, reason)
	p.emitPlaybackState()
	errUpdate := p.buildPlaybackStateUpdate(false)
	if errUpdate == nil {
		errUpdate = &PlaybackStateUpdate{}
	}
	errUpdate.Error = reason
	errUpdate.ReqToken = reqToken
	errUpdate.OpGen = p.opGen
	errUpdate.TerminalError = true
	p.emitAuthoritativeUpdate(errUpdate)
}

func (p *AppPlayer) advanceNext(ctx context.Context, forceNext, drop bool) (bool, error) {
	beforeTrackID := p.currentTrackID()
	selection := p.selectAdvanceNextTarget(ctx, forceNext)
	p.applyAdvanceNextSelection(ctx, selection, forceNext)
	uri := p.currentTrackURI()
	hasNextTrack := selection.hasNextTrack
	if !hasNextTrack && !p.runtime.Cfg.DisableAutoplay {
		// Autoplay resolution can take several seconds. Publish the ended
		// transport before doing network work so the client does not keep
		// animating the previous track as if it were still audible.
		p.emitTransportStoppedSnapshot()
		p.state.player.Suppressions = &connectpb.Suppressions{}
		autoplayContext := autoplayContextURI(p.state.player.ContextUri, p.autoplaySourceContextURI)
		var prevTrackUris []string
		if p.state.tracks != nil {
			for _, track := range p.state.tracks.AllTracks(ctx) {
				prevTrackUris = append(prevTrackUris, track.Uri)
			}
		}
		if len(prevTrackUris) == 0 {
			p.runtime.Log.Warnf("cannot resolve autoplay station because there are no previous tracks in context %s", p.state.player.ContextUri)
			return false, nil
		}
		spotCtx, err := resolveAutoplayContextWithRetry(ctx, func(resolveCtx context.Context) (*connectpb.Context, error) {
			return p.sess.Spclient().ContextResolveAutoplay(resolveCtx, &playerpb.AutoplayContextRequest{
				ContextUri:     new(autoplayContext),
				RecentTrackUri: prevTrackUris,
			})
		}, waitAutoplayResolveRetry)
		if err != nil {
			p.runtime.Log.WithError(err).Warnf("failed resolving station for %s", autoplayContext)
			return false, nil
		}
		if err := p.loadAutoplayContext(ctx, spotCtx, drop); err != nil {
			p.runtime.Log.WithError(err).Warnf("failed loading station for %s", p.state.player.ContextUri)
			return false, nil
		}
		return true, nil
	}
	if !hasNextTrack {
		p.setPlayerTransportState(false, false, false)
	}
	p.logAdvanceInvariants(forceNext, selection, beforeTrackID)

	if !hasNextTrack {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if uri == "" || p.isDeadTrack(uri) {
			return false, nil
		}
		if err := p.loadCurrentTrackFromTransition(ctx, true, drop, "advance next"); err != nil {
			if isUnplayableMediaError(err) {
				p.rememberDeadTrack(uri)
				return false, nil
			}
			return false, fmt.Errorf("failed loading current track (advance to %s): %w", uri, err)
		}
		return false, nil
	}

	// Only real loads count toward maxUnplayableRealLoads: remembered-dead
	// occurrences still count toward cycle detection and maxDeadTrackVisits so a
	// repeat context of unavailable tracks terminates promptly.
	visited := make(map[trackOccurrence]struct{})
	visits := 0
	attempts := 0
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if occ, ok := p.currentContextOccurrence(); ok {
			if _, seen := visited[occ]; seen {
				p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available")
				return false, nil
			}
			visited[occ] = struct{}{}
		}
		visits++
		if visits > maxDeadTrackVisits {
			p.stopOnUnplayableExhaustion("playback stopped: too many unavailable tracks")
			return false, nil
		}
		if p.isDeadTrack(uri) {
			p.runtime.Log.WithField("uri", uri).Info("skipping known-dead track (no retry)")
			uri, hasNextTrack = p.advanceToNextCandidate(ctx)
			if !hasNextTrack {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available")
				return false, nil
			}
			continue
		}
		if err := p.loadCurrentTrackFromTransition(ctx, false, drop, "advance next"); err != nil {
			if isUnplayableMediaError(err) {
				p.rememberDeadTrack(uri)
				attempts++
				p.runtime.Log.WithError(err).Infof("skipping unplayable media (attempt %d/%d): %s", attempts, maxUnplayableRealLoads, uri)
				if attempts >= maxUnplayableRealLoads {
					p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available")
					return false, nil
				}
				uri, hasNextTrack = p.advanceToNextCandidate(ctx)
				if !hasNextTrack {
					if err := ctx.Err(); err != nil {
						return false, err
					}
					p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available")
					return false, nil
				}
				continue
			}
			return false, fmt.Errorf("failed loading current track (advance to %s): %w", uri, err)
		}
		return true, nil
	}
}

func resolveAutoplayContextWithRetry(
	ctx context.Context,
	resolve func(context.Context) (*connectpb.Context, error),
	wait func(context.Context, time.Duration) error,
) (*connectpb.Context, error) {
	for attempt := 1; ; attempt++ {
		spotCtx, err := resolve(ctx)
		if err == nil && spotCtx != nil && strings.TrimSpace(spotCtx.Uri) != "" {
			return spotCtx, nil
		}
		if err == nil {
			err = errors.New("spotify returned an empty autoplay context URI")
		}
		delay := time.Duration(min(attempt, 6)) * autoplayResolveRetryDelay
		if waitErr := wait(ctx, delay); waitErr != nil {
			if err != nil {
				return nil, errors.Join(err, waitErr)
			}
			return nil, waitErr
		}
	}
}

func waitAutoplayResolveRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func autoplayContextURI(current, source string) string {
	current = strings.TrimSpace(current)
	source = strings.TrimSpace(source)
	if strings.HasPrefix(current, "spotify:station:") && source != "" {
		return source
	}
	return current
}

// Shared dead/unplayable skip step; leaves the attempt counter untouched.
func (p *AppPlayer) advanceToNextCandidate(ctx context.Context) (string, bool) {
	selection := p.selectAdvanceNextTarget(ctx, true)
	if !selection.hasNextTrack {
		p.runtime.Log.Warnf("no more tracks after skipping unplayable media")
		p.state.player.IsPlaying = false
		p.state.player.IsPaused = false
		p.state.player.IsBuffering = false
		return "", false
	}
	p.applyAdvanceNextSelection(ctx, selection, true)
	hasNextTrack := selection.hasNextTrack
	uri := ""
	if p.state.player.Track != nil {
		uri = p.state.player.Track.Uri
	}
	return uri, hasNextTrack
}

func (p *AppPlayer) apiVolume() uint32 {
	if p == nil || p.state == nil || p.state.device == nil || p.runtime == nil {
		return 0
	}
	return uint32(math.Round(float64(p.state.device.Volume*p.runtime.Cfg.VolumeSteps) / player.MaxStateVolume))
}

func (p *AppPlayer) updateVolume(newVal uint32) {
	if newVal > player.MaxStateVolume {
		newVal = player.MaxStateVolume
	}
	if p.player != nil {
		p.player.SetVolume(newVal)
	}
	p.enqueueVolumePersist(newVal)
	// Drain any pending report so a fresh value is never lost to the cap-1 buffer.
	select {
	case <-p.volumeUpdate:
	default:
	}
	select {
	case p.volumeUpdate <- float32(newVal) / player.MaxStateVolume:
	default:
	}
}

func (p *AppPlayer) volumeUpdated(_ context.Context) {
	if job, ok := p.buildConnectPut(connectpb.PutStateReason_VOLUME_CHANGED); ok {
		p.enqueueConnectPut(job)
	}
	p.emitPlaybackStateLight()
}

func (p *AppPlayer) stopPlayback(ctx context.Context) error {
	p.cancelActiveLoad()
	p.cancelActivePageFetch()
	p.stopPlayerOutput()
	p.resetPlaybackCaches(true)
	p.installTrackList(nil)
	p.state.reset()
	if p.connectPutLane != nil {
		p.enqueueConnectStateImmediate(connectpb.PutStateReason_BECAME_INACTIVE)
	} else if err := p.putConnectState(ctx, connectpb.PutStateReason_BECAME_INACTIVE); err != nil {
		return fmt.Errorf("failed inactive state put: %w", err)
	}
	p.emitPlaybackState()
	return nil
}
