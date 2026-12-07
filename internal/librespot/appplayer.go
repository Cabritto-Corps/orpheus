package librespot

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/ap"
	"github.com/elxgy/go-librespot/dealer"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/spclient"
	"github.com/elxgy/go-librespot/tracks"
	"google.golang.org/protobuf/proto"

	"orpheus/internal/cache"
)

const (
	volumeUpdateDebounce = 100 * time.Millisecond
	connectStateDebounce = 75 * time.Millisecond

	// queueTopUpDelay keeps the extending fetch off the dealer-reply Run iteration.
	queueTopUpDelay = 250 * time.Millisecond

	endGuardMaxFailures = 3

	stateReconcileInterval = 30 * time.Second

	// deadTrackMemoryCap bounds session memory of permanently unplayable URIs;
	// oldest-first eviction keeps it tiny.
	deadTrackMemoryCap = 128
)

// sessionAPI is the slice of *session.Session used so tests run without a live session.
type sessionAPI interface {
	Events() player.EventManager
	Spclient() *spclient.Spclient
	Dealer() *dealer.Dealer
	Accesspoint() *ap.Accesspoint
}

type AppPlayer struct {
	runtime *Runtime
	sess    sessionAPI
	baseCtx context.Context

	stop       chan struct{}
	runDone    chan struct{}
	closeOnce  sync.Once
	runStarted atomic.Bool

	player            *player.Player
	initialVolumeOnce sync.Once
	volumeUpdate      chan float32

	spotConnId string

	suppressEmit bool

	prodInfo   *ap.ProductInfo
	prodInfoMu sync.RWMutex

	state           *State
	primaryStream   *player.Stream
	secondaryStream *player.Stream

	// autoplaySourceContextURI remembers the playlist/track context that
	// produced a Spotify autoplay station so subsequent station rollovers can
	// request more recommendations from the same source.
	autoplaySourceContextURI string

	prefetchTimer       *time.Timer
	shuffleRefreshTimer *time.Timer
	connectStateTimer   *time.Timer
	queueTopUpTimer     *time.Timer
	queueTopUpInFlight  bool
	topUpSuppressArm    bool
	prefetchJobs        chan prefetchJob
	prefetchDone        chan prefetchResult

	pendingConnectPut    bool
	pendingConnectReason connectpb.PutStateReason
	connectPutJobs       chan connectPutJob

	// queueMetaUpdated carries background metadata-batch completions to
	// Run: the resolving goroutine must never emit (state is Run-owned).
	queueMetaUpdated chan struct{}

	transitionCache       *transitionCache
	prefetchGen           atomic.Uint64
	shuffleRefreshPending bool
	shuffleRefreshGen     uint64

	queueMetaCache *cache.LRU[string, PlaybackStateQueueEntry]
	queueMetaMu    sync.RWMutex

	// metaBatchFetch overrides the spclient metadata batch in tests.
	metaBatchFetch func(ctx context.Context, uris []string) (map[string]spclient.ResolvedEntry, error)
	// newStreamFn overrides player.NewStream in tests.
	newStreamFn func(ctx context.Context, id golibrespot.SpotifyId, pos int64) (*player.Stream, error)
	// queueHeadWarmInFlight collapses overlapping head-image resolutions.
	queueHeadWarmInFlight atomic.Bool
	// queueSweepWarmInFlight collapses overlapping beyond-head sweeps.
	queueSweepWarmInFlight atomic.Bool

	queueMetaPending     atomic.Bool
	queueMetaRetryArmed  atomic.Bool
	queueMetaRetriesLeft atomic.Int32

	advanceInFlight       atomic.Bool
	connectionLostEmitted atomic.Bool
	endGuardFailures      int
	lastDroppedPlayback   uint64
	// terminalErrActive latches an unrecovered terminal error so reconcile cannot wipe its guidance.
	// Set on Error-only pushes; cleared by a committed load or dealer reconnect.
	terminalErrActive bool

	stopRecoveryURI      string
	stopRecoveryFailures int
	// deadTracks skips revisits of typed-permanent media failures (never transient); cleared per context load.
	deadTracks     map[string]struct{}
	deadTrackOrder []string
	// outputRecreateOnPlay marks a dead output: next play rebuilds via loadCurrentTrack
	// (plain fork Play answers success with no output); while set the reconcile
	// ticker skips re-push so it cannot wipe the terminal error.
	outputRecreateOnPlay bool
}

func (p *AppPlayer) setRunContext(ctx context.Context) {
	if ctx == nil {
		return
	}
	p.baseCtx = ctx
}

func (p *AppPlayer) ownerContext() context.Context {
	if p == nil || p.baseCtx == nil {
		return context.Background()
	}
	return p.baseCtx
}

type prefetchJob struct {
	gen     uint64
	nextURI string
	target  golibrespot.SpotifyId
}

type prefetchResult struct {
	gen     uint64
	nextURI string
	target  golibrespot.SpotifyId
	stream  *player.Stream
	err     error
}

func (p *AppPlayer) newApiResponseStatusTrack(media *golibrespot.Media, position int64) *ApiResponseStatusTrack {
	imageSize := p.runtime.Cfg.ImageSize
	if imageSize == "" {
		imageSize = "default"
	}
	prod := p.prodInfoSnapshot()
	// Cover art is optional until the first ProductInfo packet; guard the nil snapshot.
	var coverURL func([]byte) *string
	if prod != nil {
		coverURL = prod.ImageUrl
	} else {
		coverURL = func([]byte) *string { return nil }
	}
	if media.IsTrack() {
		track := media.Track()
		var artists []string
		for _, a := range track.GetArtist() {
			artists = append(artists, a.GetName())
		}
		album := track.GetAlbum()
		albumCoverId := golibrespot.GetBestImageIdForSize(album.GetCover(), imageSize)
		if albumCoverId == nil && album.GetCoverGroup() != nil {
			albumCoverId = golibrespot.GetBestImageIdForSize(album.GetCoverGroup().GetImage(), imageSize)
		}
		return &ApiResponseStatusTrack{
			Name:          track.GetName(),
			ArtistNames:   artists,
			AlbumName:     album.GetName(),
			AlbumCoverUrl: coverURL(albumCoverId),
			Position:      position,
		}
	}
	episode := media.Episode()
	showName := episode.GetShow().GetName()
	albumCoverId := golibrespot.GetBestImageIdForSize(episode.GetCoverImage().GetImage(), imageSize)
	return &ApiResponseStatusTrack{
		Name:          episode.GetName(),
		ArtistNames:   []string{showName},
		AlbumName:     showName,
		AlbumCoverUrl: coverURL(albumCoverId),
		Position:      position,
	}
}

func (p *AppPlayer) setProdInfo(prod *ap.ProductInfo) {
	p.prodInfoMu.Lock()
	defer p.prodInfoMu.Unlock()
	p.prodInfo = prod
}

// ProductInfo is replaced wholesale, never mutated, so snapshots stay valid after unlock.
func (p *AppPlayer) prodInfoSnapshot() *ap.ProductInfo {
	p.prodInfoMu.RLock()
	defer p.prodInfoMu.RUnlock()
	return p.prodInfo
}

func (p *AppPlayer) handleAccesspointPacket(pktType ap.PacketType, payload []byte) error {
	switch pktType {
	case ap.PacketTypeProductInfo:
		var prod ap.ProductInfo
		if err := xml.Unmarshal(payload, &prod); err != nil {
			return fmt.Errorf("failed unmarshalling ProductInfo: %w", err)
		}
		if len(prod.Products) != 1 {
			return fmt.Errorf("invalid ProductInfo")
		}
		p.setProdInfo(&prod)
		return nil
	case ap.PacketTypeCountryCode:
		// The fork's player reads the country code from its own goroutines: route
		// through its atomic setter, not the shared pointer.
		p.player.SetCountryCode(string(payload))
		return nil
	default:
		return nil
	}
}

func (p *AppPlayer) handleDealerMessage(ctx context.Context, msg dealer.Message) error {
	ctx, cancel := context.WithTimeout(ctx, spclientTimeout)
	defer cancel()
	if strings.HasPrefix(msg.Uri, "hm://pusher/v1/connections/") {
		p.spotConnId = msg.Headers["Spotify-Connection-Id"]
		// A fresh dealer connection ends the previous loss episode.
		p.connectionLostEmitted.Store(false)
		p.terminalErrActive = false
		if err := p.putConnectState(ctx, connectpb.PutStateReason_NEW_DEVICE); err != nil {
			return fmt.Errorf("failed initial state put: %w", err)
		}
		if !p.runtime.Cfg.ExternalVolume && len(p.runtime.Cfg.MixerDevice) == 0 {
			p.initialVolumeOnce.Do(func() {
				if lastVolume := p.runtime.State.LastVolume; !p.runtime.Cfg.IgnoreLastVolume && lastVolume != nil {
					p.updateVolume(*lastVolume)
				} else {
					p.updateVolume(p.runtime.Cfg.InitialVolume * player.MaxStateVolume / p.runtime.Cfg.VolumeSteps)
				}
			})
		}
	} else if strings.HasPrefix(msg.Uri, "hm://connect-state/v1/connect/volume") {
		var setVolCmd connectpb.SetVolumeCommand
		if err := proto.Unmarshal(msg.Payload, &setVolCmd); err != nil {
			return fmt.Errorf("failed unmarshalling SetVolumeCommand: %w", err)
		}
		p.updateVolume(uint32(setVolCmd.Volume))
	} else if strings.HasPrefix(msg.Uri, "hm://connect-state/v1/cluster") {
		var clusterUpdate connectpb.ClusterUpdate
		if err := proto.Unmarshal(msg.Payload, &clusterUpdate); err != nil {
			return fmt.Errorf("failed unmarshalling ClusterUpdate: %w", err)
		}
		cluster := clusterUpdate.GetCluster()
		if cluster == nil {
			return nil
		}
		stopBeingActive := p.state.active && cluster.GetActiveDeviceId() != p.runtime.DeviceId && cluster.GetPlayerState().GetTimestamp() > p.state.lastTransferTimestamp
		if !stopBeingActive {
			return nil
		}
		name := " "
		if device := cluster.GetDevice()[cluster.GetActiveDeviceId()]; device != nil {
			name = device.Name
		}
		p.runtime.Log.Infof("playback was transferred to %s", name)
		return p.stopPlayback(ctx)
	}
	return nil
}

func (p *AppPlayer) handlePlayerCommand(ctx context.Context, req dealer.RequestPayload) error {
	p.state.lastCommand = &req
	switch req.Command.Endpoint {
	case "transfer":
		if len(req.Command.Data) == 0 {
			return nil
		}
		var transferState connectpb.TransferState
		if err := proto.Unmarshal(req.Command.Data, &transferState); err != nil {
			return fmt.Errorf("failed unmarshalling TransferState: %w", err)
		}
		if transferState.CurrentSession == nil || transferState.CurrentSession.Context == nil {
			return fmt.Errorf("transfer state without current session context")
		}
		if transferState.Options == nil {
			transferState.Options = &connectpb.ContextPlayerOptions{}
		}
		if transferState.Playback == nil {
			return fmt.Errorf("transfer state without playback")
		}
		p.state.lastTransferTimestamp = transferState.Playback.Timestamp
		ctxTracks, err := tracks.NewTrackListFromContext(ctx, p.runtime.Log, p.sess.Spclient(), transferState.CurrentSession.Context, 0)
		if err != nil {
			return fmt.Errorf("failed creating track list: %w", err)
		}
		if sessId := transferState.CurrentSession.OriginalSessionId; sessId != nil {
			p.state.player.SessionId = *sessId
		} else {
			sessionId := make([]byte, 16)
			if _, err := rand.Read(sessionId); err != nil {
				p.runtime.Log.WithError(err).Warn("failed generating session ID")
			}
			p.state.player.SessionId = base64.StdEncoding.EncodeToString(sessionId)
		}
		p.state.setActive(true)
		p.state.player.IsPlaying = false
		p.state.player.IsBuffering = false
		p.state.player.Options = transferState.Options
		pause := transferState.Playback.IsPaused && req.Command.Options.RestorePaused != "resume"
		p.state.player.Timestamp = transferState.Playback.Timestamp
		p.state.player.PositionAsOfTimestamp = int64(transferState.Playback.PositionAsOfTimestamp)
		golibrespot.SetPaused(p.state.player, pause)
		p.state.player.PlayOrigin = transferState.CurrentSession.PlayOrigin
		if p.state.player.PlayOrigin == nil {
			p.state.player.PlayOrigin = &connectpb.PlayOrigin{}
		}
		p.state.player.PlayOrigin.DeviceIdentifier = req.SentByDeviceId
		p.state.player.ContextUri = transferState.CurrentSession.Context.Uri
		p.state.player.ContextUrl = transferState.CurrentSession.Context.Url
		p.state.player.ContextRestrictions = transferState.CurrentSession.Context.Restrictions
		p.state.player.Suppressions = transferState.CurrentSession.Suppressions
		p.state.player.ContextMetadata = map[string]string{}
		maps.Copy(p.state.player.ContextMetadata, transferState.CurrentSession.Context.Metadata)
		maps.Copy(p.state.player.ContextMetadata, ctxTracks.Metadata())
		contextSpotType := golibrespot.InferSpotifyIdTypeFromContextUri(p.state.player.ContextUri)
		// Unnamed transfer tracks start from the top (ContextTrackToProvidedTrack panics otherwise).
		if current := transferState.Playback.CurrentTrack; current != nil && (len(current.Uri) > 0 || len(current.Gid) > 0) {
			currentTrack := golibrespot.ContextTrackToProvidedTrack(contextSpotType, current)
			if err := ctxTracks.TrySeek(ctx, tracks.ProvidedTrackComparator(contextSpotType, currentTrack)); err != nil {
				return fmt.Errorf("failed seeking to track: %w", err)
			}
		}
		if err := ctxTracks.ToggleShuffle(ctx, transferState.Options.ShufflingContext); err != nil {
			return fmt.Errorf("failed shuffling context")
		}
		p.state.queueID = 0
		if transferState.Queue != nil {
			for _, track := range transferState.Queue.Tracks {
				if track.Uid == "" || track.Uid[0] != 'q' {
					continue
				}
				n, err := strconv.ParseUint(track.Uid[1:], 10, 64)
				if err != nil {
					continue
				}
				p.state.queueID = max(p.state.queueID, n)
			}
			for _, track := range transferState.Queue.Tracks {
				ctxTracks.AddToQueue(track)
			}
			ctxTracks.SetPlayingQueue(transferState.Queue.IsPlayingQueue)
		}
		p.state.tracks = ctxTracks
		p.syncPlayerTrackState(ctxTracks, nil)
		p.resetQueueMetaForContext()
		p.resetPlaybackCaches(true)
		if err := p.loadCurrentTrack(ctx, pause, true); err != nil {
			return fmt.Errorf("failed loading current track (transfer): %w", err)
		}
		p.scheduleQueueTopUp()
		return nil
	case "play":
		if req.Command.Context == nil {
			return fmt.Errorf("play command without context")
		}
		p.state.setActive(true)
		p.state.player.PlayOrigin = req.Command.PlayOrigin
		if p.state.player.PlayOrigin == nil {
			p.state.player.PlayOrigin = &connectpb.PlayOrigin{}
		}
		p.state.player.PlayOrigin.DeviceIdentifier = req.SentByDeviceId
		p.state.player.Suppressions = req.Command.Options.Suppressions
		if p.state.player.Options == nil {
			p.state.player.Options = &connectpb.ContextPlayerOptions{}
		}
		if req.Command.Options.PlayerOptionsOverride != nil {
			p.state.player.Options.ShufflingContext = req.Command.Options.PlayerOptionsOverride.ShufflingContext
			p.state.player.Options.RepeatingTrack = req.Command.Options.PlayerOptionsOverride.RepeatingTrack
			p.state.player.Options.RepeatingContext = req.Command.Options.PlayerOptionsOverride.RepeatingContext
		}
		var skipTo skipToFunc
		if len(req.Command.Options.SkipTo.TrackUri) > 0 || len(req.Command.Options.SkipTo.TrackUid) > 0 || req.Command.Options.SkipTo.TrackIndex > 0 {
			index := -1
			skipTo = func(track *connectpb.ContextTrack) bool {
				if len(req.Command.Options.SkipTo.TrackUid) > 0 && req.Command.Options.SkipTo.TrackUid == track.Uid {
					return true
				}
				if len(req.Command.Options.SkipTo.TrackUri) > 0 && req.Command.Options.SkipTo.TrackUri == track.Uri {
					return true
				}
				if req.Command.Options.SkipTo.TrackIndex != 0 && len(req.Command.Options.SkipTo.TrackUri) == 0 && len(req.Command.Options.SkipTo.TrackUid) == 0 {
					index += 1
					return index == req.Command.Options.SkipTo.TrackIndex
				}
				return false
			}
		}
		return p.loadContext(ctx, req.Command.Context, skipTo, req.Command.Options.InitiallyPaused, true)
	case "pause":
		return p.pause(ctx)
	case "resume":
		return p.play(ctx)
	case "seek_to":
		var position int64
		switch req.Command.Relative {
		case "current":
			position = p.currentPositionMs() + req.Command.Position
		case "beginning":
			position = req.Command.Position
		case "":
			if pos, ok := req.Command.Value.(float64); ok {
				position = int64(pos)
			} else {
				p.runtime.Log.Warnf("unsupported seek_to position type: %T", req.Command.Value)
				return nil
			}
		default:
			p.runtime.Log.Warnf("unsupported seek_to relative position: %s", req.Command.Relative)
			return nil
		}
		if err := p.seek(ctx, position); err != nil {
			return fmt.Errorf("failed seeking stream: %w", err)
		}
		return nil
	case "skip_prev":
		return p.skipPrev(ctx, req.Command.Options.AllowSeeking)
	case "skip_next":
		return p.skipNext(ctx, req.Command.Track)
	case "update_context":
		if req.Command.Context == nil {
			p.runtime.Log.Warn("ignoring context update without context")
			return nil
		}
		if req.Command.Context.Uri != p.state.player.ContextUri {
			p.runtime.Log.Warnf("ignoring context update for wrong uri: %s", req.Command.Context.Uri)
			return nil
		}
		p.state.player.ContextRestrictions = req.Command.Context.Restrictions
		if p.state.player.ContextMetadata == nil {
			p.state.player.ContextMetadata = map[string]string{}
		}
		maps.Copy(p.state.player.ContextMetadata, req.Command.Context.Metadata)
		p.updateState()
		return nil
	case "set_repeating_context":
		val, ok := req.Command.Value.(bool)
		if !ok {
			p.runtime.Log.Warnf("unsupported set_repeating_context value type: %T", req.Command.Value)
			return nil
		}
		return p.setOptions(ctx, &val, nil, nil, nil)
	case "set_repeating_track":
		val, ok := req.Command.Value.(bool)
		if !ok {
			p.runtime.Log.Warnf("unsupported set_repeating_track value type: %T", req.Command.Value)
			return nil
		}
		return p.setOptions(ctx, nil, &val, nil, nil)
	case "set_shuffling_context":
		val, ok := req.Command.Value.(bool)
		if !ok {
			p.runtime.Log.Warnf("unsupported set_shuffling_context value type: %T", req.Command.Value)
			return nil
		}
		return p.setOptions(ctx, nil, nil, &val, nil)
	case "set_options":
		return p.setOptions(ctx, req.Command.RepeatingContext, req.Command.RepeatingTrack, req.Command.ShufflingContext, req.Command.Modes)
	case "set_queue":
		p.setQueue(ctx, req.Command.PrevTracks, req.Command.NextTracks)
		return nil
	case "add_to_queue":
		p.addToQueue(ctx, req.Command.Track)
		return nil
	default:
		return fmt.Errorf("unsupported player command: %s", req.Command.Endpoint)
	}
}

func (p *AppPlayer) handleDealerRequest(ctx context.Context, req dealer.Request) error {
	ctx, cancel := context.WithTimeout(ctx, contextResolveTimeout)
	defer cancel()
	switch req.MessageIdent {
	case "hm://connect-state/v1/player/command":
		return p.handlePlayerCommand(ctx, req.Payload)
	default:
		p.runtime.Log.Warnf("unknown dealer request: %s", req.MessageIdent)
		return nil
	}
}

func (p *AppPlayer) handleTUICommand(ctx context.Context, cmd TUICommand) error {
	ctx, cancel := context.WithTimeout(ctx, contextResolveTimeout)
	defer cancel()
	if handled, err := p.handleTUIContextCommand(ctx, cmd); handled || err != nil {
		return err
	}
	if handled, err := p.handleTUIPlaybackCommand(ctx, cmd); handled || err != nil {
		return err
	}
	return fmt.Errorf("unknown TUI command: %d", cmd.Kind)
}

func (p *AppPlayer) emitPlaybackState() {
	p.emitPlaybackStateWithQueue(true)
}

func (p *AppPlayer) emitPlaybackStateLight() {
	p.emitPlaybackStateWithQueue(false)
}

func (p *AppPlayer) emitConnectionLost(reason string) {
	if p.connectionLostEmitted.Swap(true) {
		return
	}
	p.terminalErrActive = true
	p.runtime.Log.Errorf("connection lost: %s", reason)
	p.runtime.EmitPlaybackState(&PlaybackStateUpdate{Error: "connection lost: " + reason})
}

// Suppress reconcile while an unrecovered terminal error stands.
func (p *AppPlayer) shouldReconcilePush() bool {
	return p.state != nil && p.state.player != nil && p.state.player.ContextUri != "" && !p.terminalErrActive
}

// One full snapshot per drop episode, on the guard tick.
func (p *AppPlayer) maybeEmitAfterDrop() {
	if p == nil || p.runtime == nil {
		return
	}
	dropped := p.runtime.DroppedPlaybackStateUpdates()
	if dropped == p.lastDroppedPlayback {
		return
	}
	p.lastDroppedPlayback = dropped
	p.emitPlaybackState()
}

func (p *AppPlayer) emitPlaybackStateWithQueue(includeQueue bool) {
	if p.suppressEmit {
		return
	}
	u := p.buildPlaybackStateUpdate(includeQueue)
	if u != nil {
		p.runtime.EmitPlaybackState(u)
	}
}

func (p *AppPlayer) Close() {
	p.closeOnce.Do(func() {
		select {
		case p.stop <- struct{}{}:
		default:
		}
		// Wait only if Run started; runDone never closes otherwise.
		if p.runStarted.Load() {
			<-p.runDone
		}

		// Stop the player (output goroutine) before freeing cgo decoders; reversed,
		// the output goroutine reads a closed stream.
		p.player.Close()
		closeStream(p.primaryStream)
		closeStream(p.secondaryStream)
		p.clearTransitionStreamCache()
		p.prefetchTimer.Stop()
		p.shuffleRefreshTimer.Stop()
		p.connectStateTimer.Stop()
		p.queueTopUpTimer.Stop()
	})
}

func (p *AppPlayer) Run(ctx context.Context, tuiCmdCh <-chan TUICommand) {
	p.setRunContext(ctx)
	p.runStarted.Store(true)
	// The worker's own context decouples its exit from the caller's; LIFO defers
	// unblock Close() on every Run exit path.
	runCtx, runCancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		p.runPrefetchWorker(runCtx)
	})
	wg.Go(func() {
		p.runConnectPutWorker(runCtx)
	})
	defer close(p.runDone)
	defer wg.Wait()
	defer runCancel()

	err := p.sess.Dealer().Connect(ctx)
	if err != nil {
		p.runtime.Log.WithError(err).Error("failed connecting to dealer")
		return
	}
	apRecv := p.sess.Accesspoint().Receive(ap.PacketTypeProductInfo, ap.PacketTypeCountryCode)
	msgRecv := p.sess.Dealer().ReceiveMessage("hm://pusher/v1/connections/", "hm://connect-state/v1/")
	reqRecv := p.sess.Dealer().ReceiveRequest("hm://connect-state/v1/player/command")
	playerRecv := p.player.Receive()
	volumeTimer := time.NewTimer(time.Minute)
	volumeTimer.Stop()
	endTransitionGuardTicker := time.NewTicker(endTransitionGuardInterval)
	defer endTransitionGuardTicker.Stop()
	reconcileTicker := time.NewTicker(stateReconcileInterval)
	defer reconcileTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.stop:
			return
		case pkt, ok := <-apRecv:
			if !ok {
				apRecv = nil
				continue
			}
			if err := p.handleAccesspointPacket(pkt.Type, pkt.Payload); err != nil {
				p.runtime.Log.WithError(err).Warn("failed handling accesspoint packet")
			}
		case msg, ok := <-msgRecv:
			if !ok {
				msgRecv = nil
				p.emitConnectionLost("dealer message channel closed")
				continue
			}
			if err := p.handleDealerMessage(ctx, msg); err != nil {
				p.runtime.Log.WithError(err).Warn("failed handling dealer message")
			}
		case req, ok := <-reqRecv:
			if !ok {
				reqRecv = nil
				p.emitConnectionLost("dealer request channel closed")
				continue
			}
			if err := p.handleDealerRequest(ctx, req); err != nil {
				p.runtime.Log.WithError(err).Warn("failed handling dealer request")
				req.Reply(false)
			} else {
				req.Reply(true)
			}
		case cmd, ok := <-tuiCmdCh:
			if !ok {
				tuiCmdCh = nil
				continue
			}
			if err := p.handleTUICommand(ctx, cmd); err != nil {
				p.runtime.Log.WithError(err).Warn("failed handling TUI command")
			}
		case ev, ok := <-playerRecv:
			if !ok {
				playerRecv = nil
				continue
			}
			p.handlePlayerEvent(&ev)
		case <-p.prefetchTimer.C:
			p.prefetchNext(ctx)
		case <-p.shuffleRefreshTimer.C:
			p.handleShuffleCacheRefresh(ctx)
		case res := <-p.prefetchDone:
			p.handlePrefetchResult(res)
		case volume := <-p.volumeUpdate:
		drain:
			for {
				select {
				case v := <-p.volumeUpdate:
					volume = v
				default:
					break drain
				}
			}
			p.state.device.Volume = uint32(math.Round(float64(volume * player.MaxStateVolume)))
			volumeTimer.Reset(volumeUpdateDebounce)
		case <-volumeTimer.C:
			p.volumeUpdated(ctx)
		case <-p.connectStateTimer.C:
			p.flushConnectState()
		case <-p.queueTopUpTimer.C:
			p.topUpQueue(ctx)
		case <-p.queueMetaUpdated:
			p.handleQueueMetaUpdated()
		case <-endTransitionGuardTicker.C:
			p.maybeAdvanceOnTrackEndGuard()
			p.maybeEmitAfterDrop()
		case <-reconcileTicker.C:
			// Backstop for dropped sends (light path is in-memory only).
			// Skip while a terminal error stands.
			if p.shouldReconcilePush() {
				p.emitPlaybackStateLight()
			}
		}
	}
}
