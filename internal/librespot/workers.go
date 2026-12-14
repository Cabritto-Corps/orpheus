package librespot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/dealer"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	playerpb "github.com/elxgy/go-librespot/proto/spotify/player"
	"github.com/elxgy/go-librespot/tracks"
)

const loadWorkerCount = 2

type loadJob struct {
	gen               uint64
	ctx               context.Context
	cancel            context.CancelFunc
	dealerReq         *dealer.Request
	staged            *player.Stream
	promotedSecondary bool
	run               func(ctx context.Context) loadOpResult
}

type loadOpResult struct {
	gen               uint64
	stream            *player.Stream
	installed         bool
	streamGen         uint64
	promotedSecondary bool
	dealerReq         *dealer.Request
	err               error
	apply             func(p *AppPlayer)
}

type pageActionKind int

const (
	pageActionTopUp pageActionKind = iota
	pageActionAdvance
	pageActionSkipTo
	pageActionPlayFromTrack
	pageActionShuffle
)

type pendingPageAction struct {
	kind            pageActionKind
	opGen           uint64
	reqToken        int
	dealerReq       *dealer.Request
	source          string
	forceNext       bool
	drop            bool
	targetTrack     *connectpb.ContextTrack
	contextURI      string
	trackID         string
	hasOccurrence   bool
	trackOccurrence int
	trackUID        string
	targetShuffle   bool
	repeatContext   *bool
	repeatTrack     *bool
	modes           map[string]string
	advState        *advanceLoopState
}

type pageFetchJob struct {
	listGen uint64
	ctx     context.Context
	cancel  context.CancelFunc
	fetch   tracks.PageFetch
}

type pageFetchResult struct {
	listGen uint64
	result  tracks.PageResult
	err     error
}

type advanceLoopState struct {
	source             string
	drop               bool
	opGen              uint64
	reqToken           int
	dealerReq          *dealer.Request
	visited            map[trackOccurrence]struct{}
	visits             int
	attempts           int
	lastKeyCode        uint16
	lastWasKey         bool
	consecutiveCodeOne int
}

func (p *AppPlayer) asyncEnabled() bool {
	return p != nil && p.runStarted.Load() && p.loadJobs != nil && p.loadDone != nil
}

func (p *AppPlayer) beginLoad(dealerReq *dealer.Request, keepAdvance ...bool) (uint64, context.Context, context.CancelFunc) {
	keep := len(keepAdvance) > 0 && keepAdvance[0]
	p.cancelActiveLoad()
	if keep {
		p.advanceInFlight.Store(true)
	}
	gen := p.latestLoadGen.Add(1)
	p.loadGen = gen
	if p.activeLoadDealerReq != nil {
		p.activeLoadDealerReq.Reply(false)
	}
	p.activeLoadDealerReq = dealerReq
	opCtx, opCancel := context.WithCancel(p.ownerContext())
	p.activeLoadCancel = opCancel
	return gen, opCtx, opCancel
}

func (p *AppPlayer) cancelActiveLoad() {
	if p.activeLoadCancel != nil {
		p.activeLoadCancel()
		p.activeLoadCancel = nil
	}
	p.advanceInFlight.Store(false)
}

func (p *AppPlayer) clearActiveLoadDealerReq(req *dealer.Request) {
	if req != nil && p.activeLoadDealerReq == req {
		p.activeLoadDealerReq = nil
	}
}

func (p *AppPlayer) releaseStagedLoad(job loadJob) {
	if job.staged == nil {
		return
	}
	p.outputOpMu.Lock()
	if job.promotedSecondary && p.outputSecondary == job.staged && p.player != nil {
		p.player.SetSecondaryStream(nil)
		p.outputSecondary = nil
	}
	p.outputOpMu.Unlock()
	closeStreamAsync(job.staged)
}

func (p *AppPlayer) submitLoadJob(job loadJob) {
	if p.loadJobs == nil {
		p.releaseStagedLoad(job)
		if job.cancel != nil {
			job.cancel()
		}
		return
	}
	for {
		select {
		case p.loadJobs <- job:
			return
		default:
			select {
			case dropped := <-p.loadJobs:
				p.releaseStagedLoad(dropped)
				if dropped.cancel != nil {
					dropped.cancel()
				}
				if dropped.dealerReq != nil {
					dropped.dealerReq.Reply(false)
				}
			default:
				p.releaseStagedLoad(job)
				if job.cancel != nil {
					job.cancel()
				}
				return
			}
		}
	}
}

func (p *AppPlayer) runLoadWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-p.loadJobs:
			res := p.execLoadJob(ctx, job)
			if job.cancel != nil {
				job.cancel()
			}
			if ctx.Err() != nil {
				if !res.installed && res.stream != nil && !res.promotedSecondary {
					closeStreamAsync(res.stream)
				}
				if res.dealerReq != nil {
					res.dealerReq.Reply(false)
				}
				return
			}
			select {
			case <-ctx.Done():
				if !res.installed && res.stream != nil && !res.promotedSecondary {
					closeStreamAsync(res.stream)
				}
				if res.dealerReq != nil {
					res.dealerReq.Reply(false)
				}
				return
			case p.loadDone <- res:
			}
		}
	}
}

func (p *AppPlayer) execLoadJob(runCtx context.Context, job loadJob) loadOpResult {
	if runCtx.Err() != nil || job.ctx.Err() != nil || job.gen != p.latestLoadGen.Load() {
		p.releaseStagedLoad(job)
		return loadOpResult{gen: job.gen, dealerReq: job.dealerReq, err: context.Canceled}
	}
	res := job.run(job.ctx)
	res.gen = job.gen
	if res.dealerReq == nil {
		res.dealerReq = job.dealerReq
	}
	return res
}

func (p *AppPlayer) handleLoadResult(res loadOpResult) {
	if res.gen != p.loadGen {
		if !res.installed && res.stream != nil && res.stream != p.installedStream && res.stream != p.primaryStream && res.stream != p.secondaryStream {
			closeStreamAsync(res.stream)
		}
		replyDealer(res.dealerReq, false)
		return
	}
	if res.installed {
		p.outputOpMu.Lock()
		current := p.outputStream == res.stream && p.outputStreamGen == res.streamGen
		p.outputOpMu.Unlock()
		if !current || res.streamGen < p.activeStreamGen {
			replyDealer(res.dealerReq, false)
			return
		}
		p.installedStream = res.stream
		p.activeStreamGen = res.streamGen
	}
	p.clearActiveLoadDealerReq(res.dealerReq)
	if res.apply != nil {
		res.apply(p)
	}
}

// installStreamOffLoop serializes SetPrimaryStream / output recreation without
// touching Run-owned state. If a staged stream fails installation, it attempts
// one bounded fresh cold reload before returning an error.
func (p *AppPlayer) installStreamOffLoop(
	ctx context.Context,
	gen uint64,
	stream *player.Stream,
	spotId golibrespot.SpotifyId,
	trackPosition int64,
	paused, drop, promotedSecondary, fromStaged bool,
) (*player.Stream, uint64, bool, error) {
	if p.player == nil {
		if stream != nil && !promotedSecondary {
			closeStreamAsync(stream)
		}
		return nil, 0, false, fmt.Errorf("player not initialized")
	}

	p.outputOpMu.Lock()
	if ctx.Err() != nil || gen != p.latestLoadGen.Load() {
		p.outputOpMu.Unlock()
		if stream != nil {
			p.releaseStagedLoad(loadJob{staged: stream, promotedSecondary: promotedSecondary})
		}
		return nil, 0, false, context.Canceled
	}
	err := p.player.SetPrimaryStream(stream.Source, paused, drop)
	if err == nil {
		sGen := p.player.StreamGen()
		prevOutput := p.outputStream
		p.outputStream, p.outputStreamGen = stream, sGen
		if promotedSecondary && p.outputSecondary == stream {
			p.outputSecondary = nil
		}
		if trackPosition != 0 || !promotedSecondary {
			if seekErr := p.player.SeekMs(trackPosition); seekErr != nil && p.runtime != nil && p.runtime.Log != nil {
				p.runtime.Log.WithError(seekErr).WithField("position_ms", trackPosition).Warn("seek after load failed")
			}
		}
		p.outputOpMu.Unlock()
		if prevOutput != stream {
			closeStreamAsync(prevOutput)
		}
		return stream, sGen, true, nil
	}

	if promotedSecondary && p.outputSecondary == stream {
		p.player.SetSecondaryStream(nil)
		p.outputSecondary = nil
	}
	p.outputOpMu.Unlock()
	closeStreamAsync(stream)

	if !fromStaged || errors.Is(err, player.ErrPlayerClosed) || ctx.Err() != nil || gen != p.latestLoadGen.Load() {
		return nil, 0, false, fmt.Errorf("failed setting stream for %s: %w", spotId, err)
	}

	// One bounded fresh reload when a staged stream fails installation.
	fresh, freshErr := p.createStream(ctx, spotId, trackPosition)
	if freshErr != nil {
		return nil, 0, false, fmt.Errorf("failed creating fresh stream for %s: %w", spotId, freshErr)
	}

	p.outputOpMu.Lock()
	if ctx.Err() != nil || gen != p.latestLoadGen.Load() {
		p.outputOpMu.Unlock()
		closeStreamAsync(fresh)
		return nil, 0, false, context.Canceled
	}
	if setErr := p.player.SetPrimaryStream(fresh.Source, paused, drop); setErr != nil {
		p.outputOpMu.Unlock()
		closeStreamAsync(fresh)
		return nil, 0, false, fmt.Errorf("failed setting fresh stream for %s: %w", spotId, setErr)
	}
	sGen := p.player.StreamGen()
	prevOutput := p.outputStream
	p.outputStream, p.outputStreamGen = fresh, sGen
	if seekErr := p.player.SeekMs(trackPosition); seekErr != nil && p.runtime != nil && p.runtime.Log != nil {
		p.runtime.Log.WithError(seekErr).WithField("position_ms", trackPosition).Warn("seek after fresh load failed")
	}
	p.outputOpMu.Unlock()
	if prevOutput != fresh {
		closeStreamAsync(prevOutput)
	}
	return fresh, sGen, true, nil
}

func (p *AppPlayer) installTrackList(tl *tracks.List) {
	p.listGen++
	p.cancelActivePageFetch()
	p.clearPendingPageAction(nil)
	stopTimer(p.queueTopUpTimer)
	p.pageFetchInFlight = false
	p.tracksOrderMutated = false
	p.state.tracks = tl
}

func (p *AppPlayer) clearPendingPageAction(nextReq *dealer.Request) {
	action := p.pendingPageAction
	if action == nil {
		return
	}
	if action.kind == pageActionTopUp {
		p.queueTopUpInFlight = false
	}
	if action.kind == pageActionAdvance {
		p.advanceInFlight.Store(false)
	}
	if action.dealerReq != nil && action.dealerReq != nextReq {
		action.dealerReq.Reply(false)
	}
	p.pendingPageAction = nil
}

func (p *AppPlayer) cancelActivePageFetch() {
	if p.activePageCancel != nil {
		p.activePageCancel()
		p.activePageCancel = nil
	}
}

// requestDetachedPage fetches the next page of p.state.tracks off-loop with at
// most one in-flight page per live list. Returns (eof=true, nil) when all pages
// are already loaded in memory so callers can proceed synchronously without I/O.
func (p *AppPlayer) requestDetachedPage(action pendingPageAction, timeout time.Duration) (bool, error) {
	if p.state == nil || p.state.tracks == nil {
		return true, nil
	}
	fetch, err := p.state.tracks.NextPageFetch()
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// User head actions supersede background top-ups; keep the latest head op.
	if p.pendingPageAction == nil || p.pendingPageAction.kind == pageActionTopUp || action.kind != pageActionTopUp {
		p.clearPendingPageAction(action.dealerReq)
		act := action
		p.pendingPageAction = &act
		if action.kind == pageActionAdvance {
			p.advanceInFlight.Store(true)
		}
	}
	if p.pageFetchInFlight {
		return false, nil
	}
	if p.pageJobs == nil {
		return false, fmt.Errorf("page worker not initialized")
	}
	p.pageFetchInFlight = true
	pageCtx, pageCancel := context.WithTimeout(p.ownerContext(), timeout)
	p.activePageCancel = pageCancel
	job := pageFetchJob{
		listGen: p.listGen,
		ctx:     pageCtx,
		cancel:  pageCancel,
		fetch:   fetch,
	}
	select {
	case p.pageJobs <- job:
	default:
		pageCancel()
		p.activePageCancel = nil
		p.pageFetchInFlight = false
		return false, fmt.Errorf("page fetch queue full")
	}
	return false, nil
}

func (p *AppPlayer) runPageWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-p.pageJobs:
			res, err := job.fetch.FetchPage(job.ctx)
			if job.cancel != nil {
				job.cancel()
			}
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case p.pageDone <- pageFetchResult{listGen: job.listGen, result: res, err: err}:
			}
		}
	}
}

func (p *AppPlayer) handlePageFetchResult(res pageFetchResult) {
	if res.listGen != p.listGen {
		return
	}
	p.pageFetchInFlight = false
	p.activePageCancel = nil
	if p.state == nil || p.state.tracks == nil {
		return
	}
	action := p.pendingPageAction
	p.pendingPageAction = nil
	if res.err != nil {
		if p.runtime != nil && p.runtime.Log != nil && !errors.Is(res.err, context.Canceled) {
			p.runtime.Log.WithError(res.err).Warn("detached context page fetch failed")
		}
		p.failPendingPageAction(action, res.err)
		return
	}
	if err := p.state.tracks.ApplyPage(res.result); err != nil {
		if p.runtime != nil && p.runtime.Log != nil {
			p.runtime.Log.WithError(err).Debug("ignoring stale or empty context page result")
		}
		p.failPendingPageAction(action, err)
		return
	}
	p.resumePendingPageAction(action)
}

func (p *AppPlayer) failPendingPageAction(action *pendingPageAction, err error) {
	if action == nil {
		return
	}
	if action.kind == pageActionTopUp {
		p.queueTopUpInFlight = false
		return
	}
	if action.dealerReq != nil {
		action.dealerReq.Reply(false)
	}
	if action.opGen != p.opGen {
		if action.kind == pageActionAdvance && p.activeLoadCancel == nil {
			p.advanceInFlight.Store(false)
		}
		return
	}
	if action.kind == pageActionAdvance {
		p.advanceInFlight.Store(false)
	}
	p.emitCommandFailure(action.opGen, action.reqToken, fmt.Sprintf("failed loading more tracks: %v", err), false)
}

func (p *AppPlayer) resumePendingPageAction(action *pendingPageAction) {
	if action == nil {
		return
	}
	switch action.kind {
	case pageActionTopUp:
		p.queueTopUpInFlight = false
		p.syncPlayerTrackState(p.state.tracks, nil)
		p.topUpSuppressArm = true
		p.updateState()
		p.emitPlaybackState()
		p.maybeSweepQueueImages()
	case pageActionAdvance:
		if action.opGen != p.opGen {
			if p.activeLoadCancel == nil {
				p.advanceInFlight.Store(false)
			}
			if action.dealerReq != nil {
				action.dealerReq.Reply(false)
			}
			return
		}
		if action.advState != nil {
			if p.stepAdvanceCandidateAsync(action.advState) {
				p.continueAdvanceLoop(action.advState)
			}
		} else {
			p.advanceInFlight.Store(false)
			p.startAdvanceNextAsync(action.source, action.forceNext, action.drop, action.opGen, action.reqToken, action.dealerReq)
		}
	case pageActionSkipTo:
		if action.opGen != p.opGen {
			if action.dealerReq != nil {
				action.dealerReq.Reply(false)
			}
			return
		}
		p.continueSkipToAsync(action)
	case pageActionPlayFromTrack:
		if action.opGen != p.opGen {
			return
		}
		p.continuePlayFromTrackAsync(action)
	case pageActionShuffle:
		if action.opGen != p.opGen {
			if action.dealerReq != nil {
				action.dealerReq.Reply(false)
			}
			return
		}
		p.continueShuffleAsync(action)
	}
}

func (p *AppPlayer) enqueueVolumePersist(val uint32) {
	if p == nil || p.volumePersistJobs == nil {
		p.persistVolumeValue(val)
		return
	}
	select {
	case <-p.volumePersistJobs:
	default:
	}
	select {
	case p.volumePersistJobs <- val:
	default:
	}
}

func (p *AppPlayer) runVolumePersistWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case val := <-p.volumePersistJobs:
			p.persistVolumeValue(val)
		}
	}
}

func (p *AppPlayer) persistVolumeValue(val uint32) {
	if p == nil {
		return
	}
	if p.persistVolumeFn != nil {
		if err := p.persistVolumeFn(val); err != nil && p.runtime != nil && p.runtime.Log != nil {
			p.runtime.Log.WithError(err).Error("failed writing state after volume change")
		}
		return
	}
	if p.runtime == nil || p.runtime.State == nil {
		return
	}
	v := val
	p.runtime.State.Lock()
	p.runtime.State.LastVolume = &v
	p.runtime.State.Unlock()
	if err := p.runtime.State.Write(); err != nil && p.runtime.Log != nil {
		p.runtime.Log.WithError(err).Error("failed writing state after volume change")
	}
}

func (p *AppPlayer) normalizeContextURI(uri string) string {
	if uri != "spotify:collection" {
		return uri
	}
	if p.sess != nil && p.sess.Username() != "" {
		return "spotify:user:" + p.sess.Username() + ":collection"
	}
	return "spotify:collection:tracks"
}

func (p *AppPlayer) sameContextURI(a, b string) bool {
	if a == "spotify:collection:tracks" {
		a = "spotify:collection"
	}
	if b == "spotify:collection:tracks" {
		b = "spotify:collection"
	}
	return p.normalizeContextURI(a) == p.normalizeContextURI(b)
}

func (p *AppPlayer) resolveContext(ctx context.Context, uri string) (*connectpb.Context, error) {
	uri = p.normalizeContextURI(uri)
	if p.resolveContextFn != nil {
		return p.resolveContextFn(ctx, uri)
	}
	return p.sess.Spclient().ContextResolve(ctx, uri)
}

func (p *AppPlayer) resolveAutoplayContext(ctx context.Context, req *playerpb.AutoplayContextRequest) (*connectpb.Context, error) {
	if p.resolveAutoplayFn != nil {
		return p.resolveAutoplayFn(ctx, req)
	}
	return p.sess.Spclient().ContextResolveAutoplay(ctx, req)
}

func (p *AppPlayer) newTrackList(ctx context.Context, spotCtx *connectpb.Context) (*tracks.List, error) {
	if p.resolveTrackListFn != nil {
		return p.resolveTrackListFn(ctx, spotCtx)
	}
	var sp = p.sess.Spclient()
	return tracks.NewTrackListFromContext(ctx, p.runtime.Log, sp, spotCtx, 0)
}

func collectLoadedTrackURIs(tl *tracks.List) []string {
	if tl == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(t *connectpb.ProvidedTrack) {
		if t == nil || t.Uri == "" {
			return
		}
		if _, ok := seen[t.Uri]; ok {
			return
		}
		seen[t.Uri] = struct{}{}
		out = append(out, t.Uri)
	}
	for _, t := range tl.PrevTracks() {
		add(t)
	}
	add(tl.CurrentTrack())
	for _, t := range tl.UpcomingTracksLoaded(queueOverrideMaxTracks) {
		add(t)
	}
	return out
}
