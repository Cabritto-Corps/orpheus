package librespot

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/dealer"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	playerpb "github.com/elxgy/go-librespot/proto/spotify/player"
	"github.com/elxgy/go-librespot/tracks"
	"google.golang.org/protobuf/proto"

	"orpheus/internal/playbackdomain"
)

type preparedContext struct {
	spotCtx   *connectpb.Context
	ctxTracks *tracks.List
	allTracks []*connectpb.ProvidedTrack
}

func (p *AppPlayer) resolveAndLoadContextAsync(
	uri string,
	skipTo skipToFunc,
	paused, drop, wrapFromCurrent bool,
	targetID string,
	opGen uint64,
	reqToken int,
	dealerReq *dealer.Request,
) {
	shuffle := p.state != nil && p.state.player != nil && p.state.player.Options != nil && p.state.player.Options.ShufflingContext
	gen, opCtx, opCancel := p.beginLoad(dealerReq)
	p.submitLoadJob(loadJob{
		gen:       gen,
		ctx:       opCtx,
		cancel:    opCancel,
		dealerReq: dealerReq,
		run: func(jobCtx context.Context) loadOpResult {
			resolveCtx, cancel := context.WithTimeout(jobCtx, contextResolveTimeout)
			defer cancel()
			spotCtx, err := p.resolveContext(resolveCtx, uri)
			if err != nil {
				return loadOpResult{
					err: err,
					apply: func(ap *AppPlayer) {
						ap.runtime.Log.WithError(err).Warn("failed resolving context")
						ap.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed resolving context: %v", err), false)
						replyDealer(dealerReq, false)
					},
				}
			}
			prep, err := p.prepareContextTrackList(resolveCtx, spotCtx, skipTo, shuffle, wrapFromCurrent, targetID)
			if err != nil {
				return loadOpResult{
					err: err,
					apply: func(ap *AppPlayer) {
						ap.runtime.Log.WithError(err).Warn("failed preparing context track list")
						ap.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed loading playlist: %v", err), false)
						replyDealer(dealerReq, false)
					},
				}
			}
			return loadOpResult{
				apply: func(ap *AppPlayer) {
					ap.installPreparedContextOnOwner(prep, paused, drop, false, opGen, reqToken, dealerReq)
				},
			}
		},
	})
}

func (p *AppPlayer) loadContextAsync(
	spotCtx *connectpb.Context,
	skipTo skipToFunc,
	paused, drop, wrapFromCurrent bool,
	targetID string,
	opGen uint64,
	reqToken int,
	dealerReq *dealer.Request,
) {
	ctxCopy := proto.Clone(spotCtx).(*connectpb.Context)
	shuffle := p.state != nil && p.state.player != nil && p.state.player.Options != nil && p.state.player.Options.ShufflingContext
	gen, opCtx, opCancel := p.beginLoad(dealerReq)
	p.submitLoadJob(loadJob{
		gen:       gen,
		ctx:       opCtx,
		cancel:    opCancel,
		dealerReq: dealerReq,
		run: func(jobCtx context.Context) loadOpResult {
			resolveCtx, cancel := context.WithTimeout(jobCtx, contextResolveTimeout)
			defer cancel()
			prep, err := p.prepareContextTrackList(resolveCtx, ctxCopy, skipTo, shuffle, wrapFromCurrent, targetID)
			if err != nil {
				return loadOpResult{
					err: err,
					apply: func(ap *AppPlayer) {
						ap.runtime.Log.WithError(err).Warn("failed preparing context")
						ap.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed loading context: %v", err), false)
						replyDealer(dealerReq, false)
					},
				}
			}
			return loadOpResult{
				apply: func(ap *AppPlayer) {
					ap.installPreparedContextOnOwner(prep, paused, drop, false, opGen, reqToken, dealerReq)
				},
			}
		},
	})
}

func (p *AppPlayer) prepareContextTrackList(
	ctx context.Context,
	spotCtx *connectpb.Context,
	skipTo skipToFunc,
	shuffle, wrapFromCurrent bool,
	targetID string,
) (preparedContext, error) {
	ctxTracks, err := p.newTrackList(ctx, spotCtx)
	if err != nil {
		return preparedContext{}, fmt.Errorf("failed creating track list: %w", err)
	}
	if skipTo == nil {
		if err := ctxTracks.TrySeek(ctx, func(_ *connectpb.ContextTrack) bool { return true }); err != nil {
			return preparedContext{}, fmt.Errorf("failed seeking to track: %w", err)
		}
	} else if err := ctxTracks.TrySeek(ctx, skipTo); err != nil {
		return preparedContext{}, fmt.Errorf("failed seeking to track: %w", err)
	}
	allowShuffle := shuffle
	if spotCtx.Restrictions != nil && len(spotCtx.Restrictions.DisallowTogglingShuffleReasons) > 0 {
		allowShuffle = false
	}
	if err := ctxTracks.ToggleShuffle(ctx, allowShuffle); err != nil {
		return preparedContext{}, fmt.Errorf("failed shuffling context: %w", err)
	}
	if wrapFromCurrent {
		if targetID != "" && ctxTracks.CurrentTrack() != nil {
			currentID := golibrespot.NormalizeSpotifyId(ctxTracks.CurrentTrack().Uri)
			if currentID != targetID {
				p.runtime.Log.Warnf("track %s not found in context, started from beginning", targetID)
			}
		}
		ctxTracks.WrapPlaybackFromCurrent()
	}
	allTracks := ctxTracks.AllTracks(ctx)
	return preparedContext{
		spotCtx:   spotCtx,
		ctxTracks: ctxTracks,
		allTracks: allTracks,
	}, nil
}

func (p *AppPlayer) resolveAndLoadStationAsync(
	contextURI string,
	recentTrackURIs []string,
	drop bool,
	opGen uint64,
	reqToken int,
) {
	recentCopy := append([]string(nil), recentTrackURIs...)
	gen, opCtx, opCancel := p.beginLoad(nil)
	p.submitLoadJob(loadJob{
		gen:    gen,
		ctx:    opCtx,
		cancel: opCancel,
		run: func(jobCtx context.Context) loadOpResult {
			resolveCtx, cancel := context.WithTimeout(jobCtx, contextResolveTimeout)
			defer cancel()
			stationCtx, err := resolveAutoplayContextWithRetry(resolveCtx, func(rCtx context.Context) (*connectpb.Context, error) {
				return p.resolveAutoplayContext(rCtx, &playerpb.AutoplayContextRequest{
					ContextUri:     new(contextURI),
					RecentTrackUri: recentCopy,
				})
			}, waitAutoplayResolveRetry)
			if err != nil {
				return loadOpResult{
					err: err,
					apply: func(ap *AppPlayer) {
						ap.runtime.Log.WithError(err).Warnf("failed resolving station for %s", contextURI)
						ap.advanceInFlight.Store(false)
						ap.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed starting radio station: %v", err), false)
					},
				}
			}
			ctxTracks, err := p.newTrackList(resolveCtx, stationCtx)
			if err != nil {
				return loadOpResult{
					err: err,
					apply: func(ap *AppPlayer) {
						ap.runtime.Log.WithError(err).Warnf("failed creating station track list for %s", stationCtx.Uri)
						ap.advanceInFlight.Store(false)
						ap.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed loading radio station: %v", err), false)
					},
				}
			}
			if !ctxTracks.GoNext(resolveCtx) {
				emptyErr := fmt.Errorf("autoplay station %s has no tracks on its first page", stationCtx.Uri)
				return loadOpResult{
					err: emptyErr,
					apply: func(ap *AppPlayer) {
						ap.runtime.Log.WithError(emptyErr).Warn("autoplay station empty")
						ap.advanceInFlight.Store(false)
						ap.emitCommandFailure(opGen, reqToken, "radio station has no playable tracks", false)
					},
				}
			}
			return loadOpResult{
				apply: func(ap *AppPlayer) {
					ap.installPreparedContextOnOwner(preparedContext{
						spotCtx:   stationCtx,
						ctxTracks: ctxTracks,
					}, false, drop, true, opGen, reqToken, nil)
				},
			}
		},
	})
}

func (p *AppPlayer) installPreparedContextOnOwner(
	prep preparedContext,
	paused, drop, isAutoplay bool,
	opGen uint64,
	reqToken int,
	dealerReq *dealer.Request,
) {
	p.resetStopRecoveryGuard()
	p.clearDeadTracks()

	previousContextURI := strings.TrimSpace(p.state.player.ContextUri)
	newContextURI := strings.TrimSpace(prep.spotCtx.Uri)
	if newContextURI != "" && !strings.HasPrefix(newContextURI, "spotify:station:") {
		p.autoplaySourceContextURI = newContextURI
	} else if p.autoplaySourceContextURI == "" && previousContextURI != "" && !strings.HasPrefix(previousContextURI, "spotify:station:") {
		p.autoplaySourceContextURI = previousContextURI
	}
	if p.state.player.Options == nil {
		p.state.player.Options = &connectpb.ContextPlayerOptions{}
	}
	if isAutoplay {
		p.state.player.Options.ShufflingContext = false
	}
	golibrespot.SetPaused(p.state.player, paused)
	sessionId := make([]byte, 16)
	if _, err := rand.Read(sessionId); err != nil {
		p.runtime.Log.WithError(err).Warn("failed generating session ID")
	}
	p.state.player.SessionId = base64.StdEncoding.EncodeToString(sessionId)
	p.state.player.ContextUri = prep.spotCtx.Uri
	p.state.player.ContextUrl = prep.spotCtx.Url
	p.state.player.Restrictions = prep.spotCtx.Restrictions
	p.state.player.ContextRestrictions = prep.spotCtx.Restrictions
	if prep.spotCtx.Restrictions != nil {
		if len(prep.spotCtx.Restrictions.DisallowTogglingShuffleReasons) > 0 {
			p.state.player.Options.ShufflingContext = false
		}
		if len(prep.spotCtx.Restrictions.DisallowTogglingRepeatTrackReasons) > 0 {
			p.state.player.Options.RepeatingTrack = false
		}
		if len(prep.spotCtx.Restrictions.DisallowTogglingRepeatContextReasons) > 0 {
			p.state.player.Options.RepeatingContext = false
		}
	}
	if p.state.player.ContextMetadata == nil {
		p.state.player.ContextMetadata = map[string]string{}
	}
	maps.Copy(p.state.player.ContextMetadata, prep.spotCtx.Metadata)
	p.setPlayerPositionAtNow(0)

	carryManualQueue(p.state.tracks, prep.ctxTracks)
	p.installTrackList(prep.ctxTracks)
	p.resetQueueMetaForContext()
	p.resetPlaybackCaches(true)
	p.syncPlayerTrackState(prep.ctxTracks, nil)

	headURIs := headImageURIs(prep.ctxTracks.UpcomingTracksLoaded(headImageWindow), p.queueHeadImageMissing, headImageWindow)
	p.scheduleQueueTopUp()
	p.queueHeadWarmInFlight.Store(true)
	currentURI := p.currentTrackURI()
	allTracks := prep.allTracks
	go func() {
		defer p.queueMetaPending.Store(false)
		defer p.queueHeadWarmInFlight.Store(false)
		metaCtx, metaCancel := context.WithTimeout(p.ownerContext(), metadataSweepTimeout)
		defer metaCancel()
		sweepStart := time.Now()
		p.resolveContextQueueMetadata(metaCtx, allTracks, headURIs, currentURI)
		p.runtime.Log.WithField("elapsed_ms", time.Since(sweepStart).Milliseconds()).WithField("tracks", len(allTracks)).Debug("queue metadata sweep finished")
	}()

	adv := &advanceLoopState{
		source:    "load_context",
		drop:      drop,
		opGen:     opGen,
		reqToken:  reqToken,
		dealerReq: dealerReq,
		visited:   make(map[trackOccurrence]struct{}),
	}
	if occ, ok := p.currentContextOccurrence(); ok {
		adv.visited[occ] = struct{}{}
	}
	adv.visits = 1
	p.startTrackLoadAsync(paused, drop, false, "load context", opGen, reqToken, dealerReq, adv)
}

func (p *AppPlayer) playFromCurrentContextTrackAsync(contextURI, targetID string, opGen uint64, reqToken int) {
	if p.state != nil && p.state.player != nil && p.state.tracks != nil &&
		strings.TrimSpace(p.state.player.ContextUri) == strings.TrimSpace(contextURI) {
		eof, err := p.requestDetachedPage(pendingPageAction{
			kind:       pageActionPlayFromTrack,
			opGen:      opGen,
			reqToken:   reqToken,
			contextURI: contextURI,
			trackID:    targetID,
		}, contextResolveTimeout)
		if err != nil {
			p.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed loading context pages: %v", err), false)
			return
		}
		if !eof {
			return
		}
		if p.seekCurrentContextTrack(context.Background(), contextURI, targetID) {
			p.prepareLocalPlayOrigin()
			golibrespot.SetPaused(p.state.player, false)
			p.bumpPrefetchGeneration()
			p.syncPlayerTrackState(p.state.tracks, nil)
			p.resetTrackTransitionPosition()
			p.startTrackLoadAsync(false, true, false, "play loaded context track", opGen, reqToken, nil, nil)
			return
		}
	}
	p.prepareLocalPlayOrigin()
	skipTo := func(track *connectpb.ContextTrack) bool {
		return golibrespot.NormalizeSpotifyId(track.Uri) == targetID
	}
	p.resolveAndLoadContextAsync(contextURI, skipTo, false, true, true, targetID, opGen, reqToken, nil)
}

func (p *AppPlayer) continuePlayFromTrackAsync(action *pendingPageAction) {
	p.playFromCurrentContextTrackAsync(action.contextURI, action.trackID, action.opGen, action.reqToken)
}

func (p *AppPlayer) skipPrevAsync(allowSeeking bool, opGen uint64, reqToken int, dealerReq *dealer.Request) error {
	if p.state == nil || p.state.player == nil || p.state.player.Track == nil {
		replyDealer(dealerReq, false)
		return fmt.Errorf("no current track")
	}
	if allowSeeking && p.currentPositionMs() > 3000 {
		if p.pendingPageAction != nil && p.pendingPageAction.kind == pageActionAdvance {
			p.clearPendingPageAction(nil)
		}
		err := p.seek(context.Background(), 0)
		replyDealer(dealerReq, err == nil)
		return err
	}
	if p.sess != nil && p.sess.Events() != nil {
		p.sess.Events().OnPlayerSkipBackward(p.primaryStream, p.currentPositionMs())
	}
	if p.state.tracks != nil {
		p.state.tracks.GoPrev()
		p.syncPlayerTrackState(p.state.tracks, nil)
	}
	p.resetTrackTransitionPosition()
	p.startTrackLoadAsync(p.state.player.IsPaused, true, false, "skip prev", opGen, reqToken, dealerReq, nil)
	return nil
}

func (p *AppPlayer) skipNextAsync(track *connectpb.ContextTrack, opGen uint64, reqToken int, dealerReq *dealer.Request) error {
	if p.state == nil || p.state.tracks == nil {
		replyDealer(dealerReq, true)
		return nil
	}
	if p.sess != nil && p.sess.Events() != nil {
		p.sess.Events().OnPlayerSkipForward(p.primaryStream, p.currentPositionMs(), track != nil)
	}
	if track != nil {
		eof, err := p.requestDetachedPage(pendingPageAction{
			kind:        pageActionSkipTo,
			opGen:       opGen,
			reqToken:    reqToken,
			dealerReq:   dealerReq,
			targetTrack: track,
		}, contextResolveTimeout)
		if err != nil {
			replyDealer(dealerReq, false)
			p.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed loading next track: %v", err), false)
			return err
		}
		if !eof {
			return nil
		}
		p.finishSkipToOnOwner(track, opGen, reqToken, dealerReq)
		return nil
	}
	p.startAdvanceNextAsync("skip_next", true, true, opGen, reqToken, dealerReq)
	return nil
}

func (p *AppPlayer) continueSkipToAsync(action *pendingPageAction) {
	eof, err := p.requestDetachedPage(*action, contextResolveTimeout)
	if err != nil {
		replyDealer(action.dealerReq, false)
		p.emitCommandFailure(action.opGen, action.reqToken, fmt.Sprintf("failed loading next track: %v", err), false)
		return
	}
	if !eof {
		return
	}
	p.finishSkipToOnOwner(action.targetTrack, action.opGen, action.reqToken, action.dealerReq)
}

func (p *AppPlayer) finishSkipToOnOwner(track *connectpb.ContextTrack, opGen uint64, reqToken int, dealerReq *dealer.Request) {
	if p.state == nil || p.state.tracks == nil {
		replyDealer(dealerReq, false)
		return
	}
	contextSpotType := golibrespot.InferSpotifyIdTypeFromContextUri(p.state.player.ContextUri)
	if err := p.state.tracks.TrySeek(context.Background(), tracks.ContextTrackComparator(contextSpotType, track)); err != nil {
		replyDealer(dealerReq, false)
		p.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed seeking to track: %v", err), false)
		return
	}
	p.bumpPrefetchGeneration()
	p.syncPlayerTrackState(p.state.tracks, nil)
	p.resetTrackTransitionPosition()
	p.startTrackLoadAsync(p.state.player.IsPaused, true, false, "skip next", opGen, reqToken, dealerReq, nil)
}

func (p *AppPlayer) queueJumpAsync(index int, opGen uint64, reqToken int) error {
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
	p.resetTrackTransitionPosition()
	p.startTrackLoadAsync(false, true, false, "queue jump", opGen, reqToken, nil, nil)
	return nil
}

func (p *AppPlayer) applySetOptions(
	ctx context.Context,
	repeatingContext, repeatingTrack, shufflingContext *bool,
	modes map[string]string,
	reqToken int,
	dealerReq *dealer.Request,
) error {
	if p == nil || p.state == nil || p.state.player == nil {
		replyDealer(dealerReq, true)
		return nil
	}
	currShuffle := p.state.player.Options != nil && p.state.player.Options.ShufflingContext
	curr := playbackdomain.TraversalOptions{
		RepeatContext: p.state.player.Options != nil && p.state.player.Options.RepeatingContext,
		RepeatTrack:   p.state.player.Options != nil && p.state.player.Options.RepeatingTrack,
		Shuffle:       currShuffle,
	}
	next := playbackdomain.ResolveOptions(curr, repeatingContext, repeatingTrack, shufflingContext)

	// Enabling shuffle requires all pages to be loaded; fetch them off-loop first.
	if p.asyncEnabled() && p.state.tracks != nil && next.Shuffle && !curr.Shuffle {
		opGen := p.nextOpGen()
		eof, err := p.requestDetachedPage(pendingPageAction{
			kind:          pageActionShuffle,
			opGen:         opGen,
			reqToken:      reqToken,
			dealerReq:     dealerReq,
			targetShuffle: next.Shuffle,
			repeatContext: repeatingContext,
			repeatTrack:   repeatingTrack,
			modes:         maps.Clone(modes),
		}, contextResolveTimeout)
		if err != nil {
			replyDealer(dealerReq, false)
			p.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed preparing shuffle: %v", err), false)
			return err
		}
		if !eof {
			return nil
		}
	}
	err := p.setOptions(ctx, repeatingContext, repeatingTrack, shufflingContext, modes)
	replyDealer(dealerReq, err == nil)
	return err
}

func (p *AppPlayer) continueShuffleAsync(action *pendingPageAction) {
	eof, err := p.requestDetachedPage(*action, contextResolveTimeout)
	if err != nil {
		replyDealer(action.dealerReq, false)
		p.emitCommandFailure(action.opGen, action.reqToken, fmt.Sprintf("failed preparing shuffle: %v", err), false)
		return
	}
	if !eof {
		return
	}
	target := action.targetShuffle
	if err := p.setOptions(context.Background(), action.repeatContext, action.repeatTrack, &target, action.modes); err != nil {
		replyDealer(action.dealerReq, false)
		p.emitCommandFailure(action.opGen, action.reqToken, fmt.Sprintf("failed toggling shuffle: %v", err), false)
		return
	}
	replyDealer(action.dealerReq, true)
}

func (p *AppPlayer) startAdvanceNextAsync(source string, forceNext, drop bool, opGen uint64, reqToken int, dealerReq *dealer.Request) {
	if p.state == nil || p.state.tracks == nil {
		replyDealer(dealerReq, true)
		return
	}
	if p.advanceInFlight.Load() && source != "skip_next" {
		p.runtime.Log.WithField("source", source).Debug("ignoring transition while another transition is in flight")
		replyDealer(dealerReq, true)
		return
	}
	p.advanceInFlight.Store(true)

	repeatingTrack := p.state.player.Options != nil && p.state.player.Options.RepeatingTrack
	if forceNext || !repeatingTrack {
		if p.state.tracks.PeekNextLoaded() == nil {
			eof, err := p.requestDetachedPage(pendingPageAction{
				kind:      pageActionAdvance,
				opGen:     opGen,
				reqToken:  reqToken,
				dealerReq: dealerReq,
				source:    source,
				forceNext: forceNext,
				drop:      drop,
			}, trackTransitionTimeout)
			if err != nil {
				p.advanceInFlight.Store(false)
				replyDealer(dealerReq, false)
				p.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed loading next track page: %v", err), false)
				return
			}
			if !eof {
				return
			}
		}
	}

	beforeTrackID := p.currentTrackID()
	selection := p.selectAdvanceNextTarget(context.Background(), forceNext)
	p.applyAdvanceNextSelection(context.Background(), selection, forceNext)
	uri := p.currentTrackURI()
	hasNextTrack := selection.hasNextTrack

	if !hasNextTrack && !p.runtime.Cfg.DisableAutoplay {
		p.emitTransportStoppedSnapshot()
		p.state.player.Suppressions = &connectpb.Suppressions{}
		p.startAutoplayResolveAsync(drop, opGen, reqToken)
		replyDealer(dealerReq, true)
		return
	}
	if !hasNextTrack {
		p.setPlayerTransportState(false, false, false)
		p.logAdvanceInvariants(forceNext, selection, beforeTrackID)
		p.advanceInFlight.Store(false)
		if uri == "" || p.isDeadTrack(uri) {
			p.emitPlaybackState()
			replyDealer(dealerReq, true)
			return
		}
		p.resetTrackTransitionPosition()
		p.startTrackLoadAsync(true, drop, false, "advance next", opGen, reqToken, dealerReq, nil)
		return
	}
	p.logAdvanceInvariants(forceNext, selection, beforeTrackID)

	adv := &advanceLoopState{
		source:    source,
		drop:      drop,
		opGen:     opGen,
		reqToken:  reqToken,
		dealerReq: dealerReq,
		visited:   make(map[trackOccurrence]struct{}),
	}
	p.continueAdvanceLoop(adv)
}

func (p *AppPlayer) startAutoplayResolveAsync(drop bool, opGen uint64, reqToken int) {
	autoplayContext := autoplayContextURI(p.state.player.ContextUri, p.autoplaySourceContextURI)
	prevTrackUris := collectLoadedTrackURIs(p.state.tracks)
	if len(prevTrackUris) == 0 {
		p.advanceInFlight.Store(false)
		p.runtime.Log.Warnf("cannot resolve autoplay station because there are no previous tracks in context %s", p.state.player.ContextUri)
		p.emitPlaybackState()
		return
	}
	p.resolveAndLoadStationAsync(autoplayContext, prevTrackUris, drop, opGen, reqToken)
}

func (p *AppPlayer) continueAdvanceLoop(adv *advanceLoopState) {
	for {
		if p.ownerContext().Err() != nil {
			p.advanceInFlight.Store(false)
			replyDealer(adv.dealerReq, false)
			return
		}
		if occ, ok := p.currentContextOccurrence(); ok {
			if _, seen := adv.visited[occ]; seen {
				p.advanceInFlight.Store(false)
				p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available", adv.reqToken)
				replyDealer(adv.dealerReq, false)
				return
			}
			adv.visited[occ] = struct{}{}
		}
		adv.visits++
		if adv.visits > maxDeadTrackVisits {
			p.advanceInFlight.Store(false)
			p.stopOnUnplayableExhaustion("playback stopped: too many unavailable tracks", adv.reqToken)
			replyDealer(adv.dealerReq, false)
			return
		}
		uri := p.currentTrackURI()
		if p.isDeadTrack(uri) {
			p.runtime.Log.WithField("uri", uri).Info("skipping known-dead track (no retry)")
			if !p.stepAdvanceCandidateAsync(adv) {
				return
			}
			continue
		}
		p.resetTrackTransitionPosition()
		p.startTrackLoadAsync(false, adv.drop, false, "advance next", adv.opGen, adv.reqToken, adv.dealerReq, adv)
		return
	}
}

// stepAdvanceCandidateAsync advances one candidate within an async advance loop,
// using detached paging if at a page boundary. Returns true if ready to inspect
// the next candidate immediately, false if paused for paging or exhausted.
func (p *AppPlayer) stepAdvanceCandidateAsync(adv *advanceLoopState) bool {
	if p.state == nil || p.state.tracks == nil {
		p.advanceInFlight.Store(false)
		p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available", adv.reqToken)
		replyDealer(adv.dealerReq, false)
		return false
	}
	if p.state.tracks.PeekNextLoaded() == nil {
		eof, err := p.requestDetachedPage(pendingPageAction{
			kind:      pageActionAdvance,
			opGen:     adv.opGen,
			reqToken:  adv.reqToken,
			dealerReq: adv.dealerReq,
			source:    adv.source,
			forceNext: true,
			drop:      adv.drop,
			advState:  adv,
		}, trackTransitionTimeout)
		if err != nil {
			p.advanceInFlight.Store(false)
			replyDealer(adv.dealerReq, false)
			p.emitCommandFailure(adv.opGen, adv.reqToken, fmt.Sprintf("failed loading next track page: %v", err), false)
			return false
		}
		if !eof {
			return false
		}
	}
	_, hasNext := p.advanceToNextCandidate(context.Background())
	if !hasNext {
		p.advanceInFlight.Store(false)
		p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available", adv.reqToken)
		replyDealer(adv.dealerReq, false)
		return false
	}
	return true
}

func (p *AppPlayer) reloadAfterOutputFailureAsync(uri string) {
	p.runtime.Log.WithField("uri", uri).Warn("output device failed, reloading current track")
	p.dropSuspectCachedStream(uri)
	p.setPlayerPositionAtNow(p.currentPositionMs())
	p.startTrackLoadAsync(false, true, true, "output_error_reload", p.nextOpGen(), 0, nil, nil)
}

func (p *AppPlayer) advanceAfterOutputFailureAsync() {
	if p.advanceInFlight.Load() {
		p.setTerminalError(p.opGen, 0, "output error — press next to continue")
		p.emitCommandFailure(p.opGen, 0, "output error — press next to continue", true)
		return
	}
	p.startAdvanceNextAsync("output_error_recovery", true, true, p.nextOpGen(), 0, nil)
}

func (p *AppPlayer) retryPlaybackAfterOutputFailureAsync(opGen uint64, reqToken int) {
	uri := p.currentTrackURI()
	p.runtime.Log.WithField("uri", uri).Warn("recreating dead output for manual play retry")
	p.dropSuspectCachedStream(uri)
	p.setPlayerPositionAtNow(p.currentPositionMs())
	p.startTrackLoadAsync(false, true, true, "output_error_retry", opGen, reqToken, nil, nil)
}

// startTrackLoadAsync prepares a stream off-loop (promoting a fresh staged copy
// when available or calling createStream otherwise), installs it on the serialized
// output lane, and commits results back on Run. Active p.primaryStream is retained
// on any recoverable preparation failure.
func (p *AppPlayer) startTrackLoadAsync(
	paused, drop, skipStaged bool,
	reason string,
	opGen uint64,
	reqToken int,
	dealerReq *dealer.Request,
	adv *advanceLoopState,
) {
	uri := p.currentTrackURI()
	if uri == "" {
		p.advanceInFlight.Store(false)
		replyDealer(dealerReq, false)
		p.emitCommandFailure(opGen, reqToken, "no current track", false)
		return
	}
	spotId, err := golibrespot.SpotifyIdFromUri(uri)
	if err != nil {
		p.advanceInFlight.Store(false)
		replyDealer(dealerReq, false)
		p.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed parsing uri: %v", err), false)
		return
	}
	if spotId.Type() != golibrespot.SpotifyIdTypeTrack && spotId.Type() != golibrespot.SpotifyIdTypeEpisode {
		p.advanceInFlight.Store(false)
		replyDealer(dealerReq, false)
		p.emitCommandFailure(opGen, reqToken, fmt.Sprintf("unsupported spotify type: %s", spotId.Type()), false)
		return
	}

	prevPaused := p.state.player.IsPaused
	trackPosition := max(p.state.player.PositionAsOfTimestamp, 0)
	golibrespot.UpdateTimestamp(p.state.player, 0)
	if p.state.player.PositionAsOfTimestamp < 0 {
		p.state.player.PositionAsOfTimestamp = 0
	}
	p.setPlayerTransportState(true, true, paused)
	p.state.player.PlaybackSpeed = 0

	var staged *player.Stream
	var promotedSecondary bool
	if !skipStaged {
		if p.secondaryStream != nil && p.secondaryStream.Is(*spotId) {
			if stagedStreamMaxAge > 0 && !p.secondaryStreamStagedAt.IsZero() && time.Since(p.secondaryStreamStagedAt) > stagedStreamMaxAge {
				p.clearSecondaryStream()
			} else {
				staged = p.secondaryStream
				p.secondaryStream = nil
				p.secondaryStreamStagedAt = time.Time{}
				promotedSecondary = true
			}
		} else if trackPosition == 0 {
			staged = p.takeFreshTransitionCachedStream(*spotId)
		}
	}
	if staged == nil {
		p.clearSecondaryStream()
	}

	idVal := *spotId
	fromStaged := staged != nil
	gen, opCtx, opCancel := p.beginLoad(dealerReq, adv != nil)
	p.submitLoadJob(loadJob{
		gen:               gen,
		ctx:               opCtx,
		cancel:            opCancel,
		dealerReq:         dealerReq,
		staged:            staged,
		promotedSecondary: promotedSecondary,
		run: func(jobCtx context.Context) loadOpResult {
			loadCtx, cancel := context.WithTimeout(jobCtx, trackTransitionTimeout)
			defer cancel()

			stream := staged
			if stream == nil {
				var createErr error
				stream, createErr = p.createStream(loadCtx, idVal, trackPosition)
				if createErr != nil {
					return loadOpResult{
						err: createErr,
						apply: func(ap *AppPlayer) {
							ap.handleTrackLoadFailureOnOwner(uri, reason, opGen, reqToken, dealerReq, adv, prevPaused, fmt.Errorf("failed creating stream for %s: %w", idVal, createErr))
						},
					}
				}
			}

			installedStream, sGen, installed, installErr := p.installStreamOffLoop(
				loadCtx, gen, stream, idVal, trackPosition, paused, drop, promotedSecondary, fromStaged,
			)
			if installErr != nil {
				return loadOpResult{
					stream:            installedStream,
					installed:         installed,
					streamGen:         sGen,
					promotedSecondary: promotedSecondary,
					err:               installErr,
					apply: func(ap *AppPlayer) {
						ap.handleTrackLoadFailureOnOwner(uri, reason, opGen, reqToken, dealerReq, adv, prevPaused, installErr)
					},
				}
			}

			return loadOpResult{
				stream:            installedStream,
				installed:         true,
				streamGen:         sGen,
				promotedSecondary: promotedSecondary,
				apply: func(ap *AppPlayer) {
					ap.commitTrackLoadOnOwner(installedStream, idVal, trackPosition, paused, fromStaged, reason, opGen, dealerReq, adv)
				},
			}
		},
	})
}

func (p *AppPlayer) commitTrackLoadOnOwner(
	stream *player.Stream,
	spotId golibrespot.SpotifyId,
	trackPosition int64,
	paused, prefetched bool,
	reason string,
	opGen uint64,
	dealerReq *dealer.Request,
	adv *advanceLoopState,
) {
	if p.primaryStream != nil && p.primaryStream != stream && p.sess != nil && p.sess.Events() != nil {
		p.sess.Events().OnPrimaryStreamUnload(p.primaryStream, p.currentPositionMs())
	}
	p.primaryStream = stream
	p.advanceInFlight.Store(false)
	p.endGuardFailures = 0
	p.outputRecreateOnPlay = false
	p.clearTerminalError()
	p.maybeResetStopRecoveryGuard(spotId.Uri())
	if p.sess != nil && p.sess.Events() != nil {
		p.sess.Events().PostPrimaryStreamLoad(p.primaryStream, paused)
	}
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
	p.maybeWarmQueueHeadImages()
	if reason == "output_error_reload" {
		p.emitAuthoritativeUpdate(&PlaybackStateUpdate{Error: "output error — playback recovered", OpGen: opGen})
	} else if adv != nil && adv.source == "output_error_recovery" {
		p.emitAuthoritativeUpdate(&PlaybackStateUpdate{Error: "output error — skipped to next track", OpGen: opGen})
	}
	replyDealer(dealerReq, true)
}

func (p *AppPlayer) handleTrackLoadFailureOnOwner(
	uri, reason string,
	opGen uint64,
	reqToken int,
	dealerReq *dealer.Request,
	adv *advanceLoopState,
	prevPaused bool,
	err error,
) {
	if errors.Is(err, context.Canceled) {
		p.advanceInFlight.Store(false)
		replyDealer(dealerReq, false)
		return
	}
	if reason == "output_error_reload" {
		p.runtime.Log.WithError(err).Error("output-error reload failed, advancing to next track")
		p.advanceAfterOutputFailureAsync()
		return
	}
	if reason == "output_error_retry" {
		p.runtime.Log.WithError(err).Error("manual play retry failed")
		p.emitCommandFailure(opGen, reqToken, "could not restart playback — press next to continue", true)
		return
	}
	if adv != nil && isUnplayableMediaError(err) {
		p.rememberDeadTrack(uri)
		adv.attempts++
		p.runtime.Log.WithError(err).Infof("skipping unplayable media (attempt %d/%d): %s", adv.attempts, maxUnplayableRealLoads, uri)
		if adv.attempts >= maxUnplayableRealLoads {
			p.advanceInFlight.Store(false)
			p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available", adv.reqToken)
			replyDealer(dealerReq, false)
			return
		}
		if p.stepAdvanceCandidateAsync(adv) {
			p.continueAdvanceLoop(adv)
		}
		return
	}
	p.advanceInFlight.Store(false)
	// Retain the active stream on recoverable preparation failure; clear buffering if a stream is live.
	if p.primaryStream != nil {
		p.state.player.IsBuffering = false
		golibrespot.SetPaused(p.state.player, prevPaused)
	} else {
		p.setPlayerTransportState(false, false, false)
	}
	if adv != nil && (adv.source == "end_guard" || adv.source == "player_not_playing") {
		p.endGuardFailures++
		if p.endGuardFailures >= endGuardMaxFailures {
			p.runtime.Log.WithError(err).WithField("source", adv.source).
				Errorf("giving up end-of-track advance after %d failures", p.endGuardFailures)
			p.emitCommandFailure(opGen, reqToken, "playback stuck: failed to advance to the next track", true)
			return
		}
		p.runtime.Log.WithError(err).WithField("source", adv.source).Error("failed advancing to next track")
		p.emitPlaybackState()
		return
	}
	if adv != nil && adv.source == "output_error_recovery" {
		p.runtime.Log.WithError(err).Error("output-error advance failed")
		p.emitCommandFailure(opGen, reqToken, "output error — could not advance, press next to continue", true)
		return
	}
	p.runtime.Log.WithError(err).WithField("reason", reason).Error("failed loading track")
	p.emitCommandFailure(opGen, reqToken, fmt.Sprintf("failed loading track: %v", err), false)
	replyDealer(dealerReq, false)
}
