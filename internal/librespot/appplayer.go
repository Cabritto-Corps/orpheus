package librespot

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/xml"
	"errors"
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
	playerpb "github.com/elxgy/go-librespot/proto/spotify/player"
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

	pendingResultRetryDelay = 50 * time.Millisecond

	// transferSeekTolerance bounds acceptable clock drift before a Jam continuation seeks.
	transferSeekTolerance = 3 * time.Second

	// deadTrackMemoryCap bounds session memory of permanently unplayable URIs;
	// oldest-first eviction keeps it tiny.
	deadTrackMemoryCap = 128
)

// sessionAPI is the slice of *session.Session used so tests run without a live session.
type sessionAPI interface {
	Username() string
	Events() player.EventManager
	Spclient() *spclient.Spclient
	Dealer() *dealer.Dealer
	Accesspoint() *ap.Accesspoint
}

type AppPlayer struct {
	runtime *Runtime
	sess    sessionAPI

	ownerMu     sync.RWMutex
	baseCtx     context.Context
	ownerCancel context.CancelFunc

	stop       chan struct{}
	runDone    chan struct{}
	closeOnce  sync.Once
	runStarted atomic.Bool

	player            *player.Player
	initialVolumeOnce sync.Once
	volumeUpdate      chan float32

	spotConnId    string
	connGen       uint64
	latestConnGen atomic.Uint64

	suppressEmit bool

	prodInfo   *ap.ProductInfo
	prodInfoMu sync.RWMutex

	state                   *State
	primaryStream           *player.Stream
	installedStream         *player.Stream
	secondaryStream         *player.Stream
	secondaryStreamStagedAt time.Time
	activeStreamGen         uint64

	// outputOpMu serializes SetPrimaryStream / output recreation without touching Run state.
	outputOpMu      sync.Mutex
	outputStream    *player.Stream
	outputStreamGen uint64
	outputSecondary *player.Stream

	// autoplaySourceContextURI remembers the playlist/track context that
	// produced a Spotify autoplay station so subsequent station rollovers can
	// request more recommendations from the same source.
	autoplaySourceContextURI string

	// tracksOrderMutated tracks whether p.state.tracks.playbackOrder diverged
	// from canonical 0-based context order (shuffle, wrap, reorder, or remove).
	tracksOrderMutated bool

	prefetchTimer           *time.Timer
	shuffleRefreshTimer     *time.Timer
	connectStateTimer       *time.Timer
	queueTopUpTimer         *time.Timer
	pendingResultRetryTimer *time.Timer
	queueTopUpInFlight      bool
	topUpSuppressArm        bool
	prefetchJobs            chan prefetchJob
	prefetchDone            chan prefetchResult

	loadGen             uint64
	latestLoadGen       atomic.Uint64
	activeLoadCancel    context.CancelFunc
	activeLoadDealerReq *dealer.Request
	loadJobs            chan loadJob
	loadDone            chan loadOpResult

	listGen           uint64
	pageFetchInFlight bool
	activePageCancel  context.CancelFunc
	pendingPageAction *pendingPageAction
	pageJobs          chan pageFetchJob
	pageDone          chan pageFetchResult

	volumePersistJobs chan uint32

	pendingConnectPut    bool
	pendingConnectReason connectpb.PutStateReason
	connectPutLane       *connectPutLane

	// queueMetaUpdated carries background metadata-batch completions to
	// Run: the resolving goroutine must never emit (state is Run-owned).
	queueMetaUpdated chan struct{}

	transitionCache       *transitionCache
	prefetchGen           atomic.Uint64
	shuffleRefreshPending bool
	shuffleRefreshGen     uint64

	queueMetaCache *cache.LRU[string, PlaybackStateQueueEntry]
	queueMetaMu    sync.RWMutex

	// Test hooks for deterministic fault-injection without live Spotify services.
	metaBatchFetch        func(ctx context.Context, uris []string) (map[string]spclient.ResolvedEntry, error)
	newStreamFn           func(ctx context.Context, id golibrespot.SpotifyId, pos int64) (*player.Stream, error)
	resolveContextFn      func(ctx context.Context, uri string) (*connectpb.Context, error)
	resolveAutoplayFn     func(ctx context.Context, req *playerpb.AutoplayContextRequest) (*connectpb.Context, error)
	resolveTrackListFn    func(ctx context.Context, spotCtx *connectpb.Context) (*tracks.List, error)
	putConnectStateFn     func(ctx context.Context, job connectPutJob) error
	persistVolumeFn       func(vol uint32) error
	testSkipDealerConnect bool
	testApRecv            <-chan ap.Packet
	testMsgRecv           <-chan dealer.Message
	testReqRecv           <-chan dealer.Request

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

	opGen               uint64
	stateGen            uint64
	terminalErrActive   bool
	terminalErr         string
	terminalErrOpGen    uint64
	terminalErrReqToken int
	pendingRetryErr     *PlaybackStateUpdate
	pendingResultRetry  bool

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

func (p *AppPlayer) setRunContext(ctx context.Context, cancel context.CancelFunc) {
	if p == nil {
		return
	}
	p.ownerMu.Lock()
	if ctx != nil {
		p.baseCtx = ctx
	}
	p.ownerCancel = cancel
	p.ownerMu.Unlock()
}

func (p *AppPlayer) ownerContext() context.Context {
	if p == nil {
		return context.Background()
	}
	p.ownerMu.RLock()
	ctx := p.baseCtx
	p.ownerMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (p *AppPlayer) cancelOwner() {
	if p == nil {
		return
	}
	p.ownerMu.RLock()
	cancel := p.ownerCancel
	p.ownerMu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

func (p *AppPlayer) nextOpGen() uint64 {
	p.opGen++
	return p.opGen
}

func (p *AppPlayer) nextStateGen() uint64 {
	p.stateGen++
	return p.stateGen
}

func (p *AppPlayer) clearTerminalError() {
	p.terminalErrActive = false
	p.terminalErr = ""
	p.terminalErrOpGen = 0
	p.terminalErrReqToken = 0
	p.pendingRetryErr = nil
}

func (p *AppPlayer) setTerminalError(opGen uint64, reqToken int, msg string) {
	p.terminalErrActive = true
	p.terminalErr = msg
	p.terminalErrOpGen = opGen
	p.terminalErrReqToken = reqToken
}

func (p *AppPlayer) emitAuthoritativeUpdate(u *PlaybackStateUpdate) bool {
	if p == nil || p.runtime == nil || u == nil {
		return true
	}
	u.StateGen = p.nextStateGen()
	if u.OpGen == 0 {
		u.OpGen = p.opGen
	}
	if u.EmittedAt.IsZero() {
		u.EmittedAt = time.Now()
	}
	if p.runtime.TryEmitPlaybackState(u) {
		return true
	}
	p.pendingResultRetry = true
	if u.Error != "" {
		copyErr := *u
		p.pendingRetryErr = &copyErr
	}
	stopAndResetTimer(p.pendingResultRetryTimer, pendingResultRetryDelay)
	return false
}

// emitCommandFailure publishes a correlated error snapshot, retaining terminal
// failures across channel drops.
func (p *AppPlayer) emitCommandFailure(opGen uint64, reqToken int, msg string, terminal bool) {
	if terminal {
		p.setTerminalError(opGen, reqToken, msg)
	}
	errUpdate := p.buildPlaybackStateUpdate(false)
	if errUpdate == nil {
		errUpdate = &PlaybackStateUpdate{}
		if p.runtime != nil {
			errUpdate.DeviceName = p.runtime.Cfg.DeviceName
			errUpdate.DeviceID = p.runtime.DeviceId
		}
	}
	errUpdate.Error = msg
	errUpdate.OpGen = opGen
	errUpdate.ReqToken = reqToken
	errUpdate.TerminalError = terminal
	p.emitAuthoritativeUpdate(errUpdate)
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
		var artistID string
		for _, a := range track.GetArtist() {
			artists = append(artists, a.GetName())
			if artistID == "" && len(a.GetGid()) == 16 {
				artistID = golibrespot.GidToBase62(a.GetGid())
			}
		}
		album := track.GetAlbum()
		var albumID string
		if len(album.GetGid()) == 16 {
			albumID = golibrespot.GidToBase62(album.GetGid())
		}
		albumCoverId := golibrespot.GetBestImageIdForSize(album.GetCover(), imageSize)
		if albumCoverId == nil && album.GetCoverGroup() != nil {
			albumCoverId = golibrespot.GetBestImageIdForSize(album.GetCoverGroup().GetImage(), imageSize)
		}
		return &ApiResponseStatusTrack{
			Name:          track.GetName(),
			ArtistNames:   artists,
			AlbumName:     album.GetName(),
			AlbumID:       albumID,
			ArtistID:      artistID,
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
	if strings.HasPrefix(msg.Uri, "hm://pusher/v1/connections/") {
		p.spotConnId = msg.Headers["Spotify-Connection-Id"]
		p.connGen++
		p.latestConnGen.Store(p.connGen)
		// A fresh dealer connection ends the previous loss episode.
		p.connectionLostEmitted.Store(false)
		p.clearTerminalError()
		if p.connectPutLane != nil {
			p.enqueueConnectStateImmediate(connectpb.PutStateReason_NEW_DEVICE)
		} else {
			putCtx, cancel := context.WithTimeout(ctx, spclientTimeout)
			err := p.putConnectState(putCtx, connectpb.PutStateReason_NEW_DEVICE)
			cancel()
			if err != nil {
				return fmt.Errorf("failed initial state put: %w", err)
			}
		}
		if !p.runtime.Cfg.ExternalVolume && len(p.runtime.Cfg.MixerDevice) == 0 {
			p.initialVolumeOnce.Do(func() {
				var lastVol *uint32
				if p.runtime.State != nil {
					p.runtime.State.Lock()
					if p.runtime.State.LastVolume != nil {
						v := *p.runtime.State.LastVolume
						lastVol = &v
					}
					p.runtime.State.Unlock()
				}
				if !p.runtime.Cfg.IgnoreLastVolume && lastVol != nil {
					p.updateVolume(*lastVol)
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
	return p.handlePlayerCommandWithReply(ctx, req, nil)
}

func (p *AppPlayer) handlePlayerCommandWithReply(ctx context.Context, req dealer.RequestPayload, dealerReq *dealer.Request) error {
	p.state.lastCommand = &req
	switch req.Command.Endpoint {
	case "transfer":
		return p.handleTransferCommand(ctx, req, dealerReq)
	case "play":
		return p.handleRemotePlayCommand(ctx, req, dealerReq)
	case "pause":
		err := p.pause(ctx)
		replyDealer(dealerReq, err == nil)
		return err
	case "resume":
		err := p.play(ctx)
		replyDealer(dealerReq, err == nil)
		return err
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
				replyDealer(dealerReq, true)
				return nil
			}
		default:
			p.runtime.Log.Warnf("unsupported seek_to relative position: %s", req.Command.Relative)
			replyDealer(dealerReq, true)
			return nil
		}
		if err := p.seek(ctx, position); err != nil {
			replyDealer(dealerReq, false)
			return fmt.Errorf("failed seeking stream: %w", err)
		}
		replyDealer(dealerReq, true)
		return nil
	case "skip_prev":
		if p.asyncEnabled() {
			return p.skipPrevAsync(req.Command.Options.AllowSeeking, p.nextOpGen(), 0, dealerReq)
		}
		err := p.skipPrev(ctx, req.Command.Options.AllowSeeking)
		replyDealer(dealerReq, err == nil)
		return err
	case "skip_next":
		if p.asyncEnabled() {
			return p.skipNextAsync(req.Command.Track, p.nextOpGen(), 0, dealerReq)
		}
		err := p.skipNext(ctx, req.Command.Track)
		replyDealer(dealerReq, err == nil)
		return err
	case "update_context":
		if req.Command.Context == nil {
			p.runtime.Log.Warn("ignoring context update without context")
			replyDealer(dealerReq, true)
			return nil
		}
		if !p.sameContextURI(req.Command.Context.Uri, p.state.player.ContextUri) {
			p.runtime.Log.Warnf("ignoring context update for wrong uri: %s", req.Command.Context.Uri)
			replyDealer(dealerReq, true)
			return nil
		}
		p.state.player.ContextRestrictions = req.Command.Context.Restrictions
		if p.state.player.ContextMetadata == nil {
			p.state.player.ContextMetadata = map[string]string{}
		}
		maps.Copy(p.state.player.ContextMetadata, req.Command.Context.Metadata)
		p.updateState()
		replyDealer(dealerReq, true)
		return nil
	case "set_repeating_context":
		val, ok := req.Command.Value.(bool)
		if !ok {
			p.runtime.Log.Warnf("unsupported set_repeating_context value type: %T", req.Command.Value)
			replyDealer(dealerReq, true)
			return nil
		}
		return p.applySetOptions(ctx, &val, nil, nil, nil, 0, dealerReq)
	case "set_repeating_track":
		val, ok := req.Command.Value.(bool)
		if !ok {
			p.runtime.Log.Warnf("unsupported set_repeating_track value type: %T", req.Command.Value)
			replyDealer(dealerReq, true)
			return nil
		}
		return p.applySetOptions(ctx, nil, &val, nil, nil, 0, dealerReq)
	case "set_shuffling_context":
		val, ok := req.Command.Value.(bool)
		if !ok {
			p.runtime.Log.Warnf("unsupported set_shuffling_context value type: %T", req.Command.Value)
			replyDealer(dealerReq, true)
			return nil
		}
		return p.applySetOptions(ctx, nil, nil, &val, nil, 0, dealerReq)
	case "set_options":
		return p.applySetOptions(ctx, req.Command.RepeatingContext, req.Command.RepeatingTrack, req.Command.ShufflingContext, req.Command.Modes, 0, dealerReq)
	case "set_queue":
		p.setQueue(ctx, req.Command.PrevTracks, req.Command.NextTracks)
		replyDealer(dealerReq, true)
		return nil
	case "add_to_queue":
		p.addToQueue(ctx, req.Command.Track)
		replyDealer(dealerReq, true)
		return nil
	default:
		replyDealer(dealerReq, false)
		return fmt.Errorf("unsupported player command: %s", req.Command.Endpoint)
	}
}

func replyDealer(req *dealer.Request, ok bool) {
	if req != nil {
		req.Reply(ok)
	}
}

func (p *AppPlayer) handleRemotePlayCommand(ctx context.Context, req dealer.RequestPayload, dealerReq *dealer.Request) error {
	if req.Command.Context == nil {
		replyDealer(dealerReq, false)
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
		skipToOpts := req.Command.Options.SkipTo
		index := -1
		skipTo = func(track *connectpb.ContextTrack) bool {
			if len(skipToOpts.TrackUid) > 0 && skipToOpts.TrackUid == track.Uid {
				return true
			}
			if len(skipToOpts.TrackUri) > 0 && skipToOpts.TrackUri == track.Uri {
				return true
			}
			if skipToOpts.TrackIndex != 0 && len(skipToOpts.TrackUri) == 0 && len(skipToOpts.TrackUid) == 0 {
				index += 1
				return index == skipToOpts.TrackIndex
			}
			return false
		}
	}
	if p.asyncEnabled() {
		p.loadContextAsync(req.Command.Context, skipTo, req.Command.Options.InitiallyPaused, true, false, "", p.nextOpGen(), 0, dealerReq)
		return nil
	}
	err := p.loadContext(ctx, req.Command.Context, skipTo, req.Command.Options.InitiallyPaused, true)
	replyDealer(dealerReq, err == nil)
	return err
}

func (p *AppPlayer) handleTransferCommand(ctx context.Context, req dealer.RequestPayload, dealerReq *dealer.Request) error {
	alwaysPlay := req.Command.Options.RestoreTrack == "always_play_something" || req.Command.Options.AlwaysPlaySomething
	if len(req.Command.Data) == 0 {
		if alwaysPlay {
			p.state.setActive(true)
			p.abandonTransfer()
		}
		replyDealer(dealerReq, true)
		return nil
	}
	var transferState connectpb.TransferState
	if err := proto.Unmarshal(req.Command.Data, &transferState); err != nil {
		replyDealer(dealerReq, false)
		return fmt.Errorf("failed unmarshalling TransferState: %w", err)
	}
	if transferState.Options == nil {
		transferState.Options = &connectpb.ContextPlayerOptions{}
	}
	if transferState.CurrentSession == nil || transferState.CurrentSession.Context == nil {
		if transferState.Playback != nil {
			if single := singleTrackContextFromContextTrack(transferState.Playback.CurrentTrack); single != nil {
				if transferState.CurrentSession == nil {
					transferState.CurrentSession = &connectpb.Session{}
				}
				transferState.CurrentSession.Context = single
			}
		}
	}
	if transferState.CurrentSession == nil || transferState.CurrentSession.Context == nil {
		if alwaysPlay {
			p.state.setActive(true)
			p.abandonTransfer()
			replyDealer(dealerReq, true)
			return nil
		}
		replyDealer(dealerReq, false)
		return fmt.Errorf("transfer state without current session context")
	}
	if transferState.Playback == nil {
		replyDealer(dealerReq, false)
		return fmt.Errorf("transfer state without playback")
	}

	p.state.lastTransferTimestamp = transferState.Playback.Timestamp
	pause := transferState.Playback.IsPaused && req.Command.Options.RestorePaused != "resume"
	continuation := p.transferContinues(req, &transferState)

	if p.asyncEnabled() {
		p.startTransferAsync(&transferState, req.SentByDeviceId, pause, continuation, p.nextOpGen(), dealerReq)
		return nil
	}
	err := p.executeTransferSync(ctx, &transferState, req.SentByDeviceId, pause, continuation)
	replyDealer(dealerReq, err == nil)
	return err
}

func (p *AppPlayer) applyTransferSession(transferState *connectpb.TransferState, sentBy string, resolvedMeta map[string]string) {
	if sessId := transferState.CurrentSession.OriginalSessionId; sessId != nil {
		p.state.player.SessionId = *sessId
	} else {
		sessionId := make([]byte, 16)
		if _, err := rand.Read(sessionId); err != nil {
			p.runtime.Log.WithError(err).Warn("failed generating session ID")
		}
		p.state.player.SessionId = base64.StdEncoding.EncodeToString(sessionId)
	}
	p.state.player.Options = transferState.Options
	p.state.player.PlayOrigin = transferState.CurrentSession.PlayOrigin
	if p.state.player.PlayOrigin == nil {
		p.state.player.PlayOrigin = &connectpb.PlayOrigin{}
	}
	p.state.player.PlayOrigin.DeviceIdentifier = sentBy
	spotCtx := transferState.CurrentSession.Context
	p.state.player.ContextUri = spotCtx.Uri
	p.state.player.ContextUrl = spotCtx.Url
	p.state.player.ContextRestrictions = spotCtx.Restrictions
	p.state.player.Suppressions = transferState.CurrentSession.Suppressions
	p.state.player.ContextMetadata = map[string]string{}
	maps.Copy(p.state.player.ContextMetadata, spotCtx.Metadata)
	maps.Copy(p.state.player.ContextMetadata, resolvedMeta)
}

func (p *AppPlayer) transferContinues(req dealer.RequestPayload, transferState *connectpb.TransferState) bool {
	retain := strings.TrimSpace(req.Command.Options.RetainSession)
	if retain == "" || retain == "false" || !p.state.active || p.primaryStream == nil {
		return false
	}
	current := transferState.Playback.CurrentTrack
	spotId, ok := contextTrackSpotifyID(current)
	if !ok || !p.primaryStream.Is(spotId) {
		return false
	}
	if uid, playing := current.GetUid(), p.state.player.Track.GetUid(); uid != "" && playing != "" && uid != playing {
		return false
	}
	return true
}

func contextTrackSpotifyID(track *connectpb.ContextTrack) (golibrespot.SpotifyId, bool) {
	if track == nil {
		return golibrespot.SpotifyId{}, false
	}
	if len(track.Uri) > 0 {
		id, err := golibrespot.SpotifyIdFromUri(track.Uri)
		if err == nil && id != nil {
			return *id, true
		}
	}
	if len(track.Gid) > 0 {
		return golibrespot.SpotifyIdFromGid(golibrespot.SpotifyIdTypeTrack, track.Gid), true
	}
	return golibrespot.SpotifyId{}, false
}

func singleTrackContextFromContextTrack(track *connectpb.ContextTrack) *connectpb.Context {
	id, ok := contextTrackSpotifyID(track)
	if !ok {
		return nil
	}
	cloned := proto.Clone(track).(*connectpb.ContextTrack)
	if cloned.Uri == "" {
		cloned.Uri = id.Uri()
	}
	return &connectpb.Context{
		Uri: id.Uri(),
		Pages: []*connectpb.ContextPage{{
			Tracks: []*connectpb.ContextTrack{cloned},
		}},
	}
}

func playingQueuedTrack(queue *connectpb.Queue, current *connectpb.ContextTrack) bool {
	if !queue.GetIsPlayingQueue() || len(queue.GetTracks()) == 0 || current == nil {
		return false
	}
	head := queue.GetTracks()[0]
	if head.GetUid() != "" && current.GetUid() != "" {
		return head.GetUid() == current.GetUid()
	}
	return tracks.ContextTrackComparator(golibrespot.SpotifyIdTypeTrack, current)(head)
}

func highestQueueID(queue *connectpb.Queue) uint64 {
	var maxID uint64
	if queue == nil {
		return 0
	}
	for _, track := range queue.Tracks {
		if track.Uid == "" || track.Uid[0] != 'q' {
			continue
		}
		n, err := strconv.ParseUint(track.Uid[1:], 10, 64)
		if err != nil {
			continue
		}
		maxID = max(maxID, n)
	}
	return maxID
}

type preparedTransfer struct {
	ctxTracks       *tracks.List
	resolvedCtx     *connectpb.Context
	refusedFallback bool
}

func (p *AppPlayer) prepareTransferTrackList(ctx context.Context, transferState *connectpb.TransferState) (preparedTransfer, error) {
	spotCtx := transferState.CurrentSession.Context
	current := transferState.Playback.CurrentTrack
	queue := transferState.Queue
	shuffle := transferState.Options.GetShufflingContext()

	ctxTracks, err := p.newTrackList(ctx, spotCtx)
	var refusedFallback bool
	resolvedCtx := spotCtx
	if err != nil {
		var resolveErr *spclient.ContextResolveError
		if errors.As(err, &resolveErr) && resolveErr.IsAccessDenied() {
			fallbackCtx := singleTrackContextFromContextTrack(current)
			if fallbackCtx == nil {
				return preparedTransfer{}, fmt.Errorf("failed creating track list: %w", err)
			}
			fallbackList, fbErr := tracks.NewTrackListFromContext(ctx, p.runtime.Log, nil, fallbackCtx, 0)
			if fbErr != nil {
				return preparedTransfer{}, fmt.Errorf("failed creating fallback track list: %w", fbErr)
			}
			ctxTracks = fallbackList
			resolvedCtx = fallbackCtx
			refusedFallback = true
		} else {
			return preparedTransfer{}, fmt.Errorf("failed creating track list: %w", err)
		}
	}

	contextSpotType := golibrespot.InferSpotifyIdTypeFromContextUri(resolvedCtx.Uri)
	if uid := transferState.CurrentSession.GetCurrentUid(); !refusedFallback && uid != "" && playingQueuedTrack(queue, current) &&
		ctxTracks.Seek(ctx, tracks.ContextTrackComparator(contextSpotType, &connectpb.ContextTrack{Uid: uid})) == nil {
		if ctxTracks.GoPrev() {
			p.runtime.Log.Debugf("transfer plays a queued track, context resumes at %s", uid)
		} else if ctxTracks.GoBeforeStart(ctx) {
			p.runtime.Log.Debugf("transfer plays a queued track ahead of context start %s", uid)
		}
	} else if !refusedFallback && playingQueuedTrack(queue, current) && ctxTracks.GoBeforeStart(ctx) {
		p.runtime.Log.Debugf("transfer plays a queued track ahead of context start (uid %q not found)", transferState.CurrentSession.GetCurrentUid())
	} else if current != nil && (len(current.Uri) > 0 || len(current.Gid) > 0) {
		currentTrack := golibrespot.ContextTrackToProvidedTrack(contextSpotType, current)
		if err := ctxTracks.TrySeek(ctx, tracks.ProvidedTrackComparator(contextSpotType, currentTrack)); err != nil {
			return preparedTransfer{}, fmt.Errorf("failed seeking to track: %w", err)
		}
	} else {
		if !ctxTracks.GoStart(ctx) {
			return preparedTransfer{}, fmt.Errorf("transferred context %s has no tracks", resolvedCtx.Uri)
		}
	}

	if !refusedFallback {
		if err := ctxTracks.ToggleShuffle(ctx, shuffle); err != nil {
			return preparedTransfer{}, fmt.Errorf("failed shuffling context: %w", err)
		}
	}

	if queue != nil {
		for _, track := range queue.Tracks {
			ctxTracks.AddToQueue(track)
		}
		ctxTracks.SetPlayingQueue(queue.IsPlayingQueue)
	}
	return preparedTransfer{
		ctxTracks:       ctxTracks,
		resolvedCtx:     resolvedCtx,
		refusedFallback: refusedFallback,
	}, nil
}

func (p *AppPlayer) executeTransferSync(ctx context.Context, transferState *connectpb.TransferState, sentBy string, pause, continuation bool) error {
	keptStream := p.primaryStream
	prep, err := p.prepareTransferTrackList(ctx, transferState)
	if err != nil {
		return err
	}
	return p.commitTransferOnOwner(ctx, transferState, prep, sentBy, pause, continuation, keptStream, p.opGen, nil)
}

func (p *AppPlayer) startTransferAsync(transferState *connectpb.TransferState, sentBy string, pause, continuation bool, opGen uint64, dealerReq *dealer.Request) {
	tsCopy := proto.Clone(transferState).(*connectpb.TransferState)
	keptStream := p.primaryStream

	if !continuation {
		p.state.setActive(true)
		p.applyTransferSession(tsCopy, sentBy, nil)
		p.state.player.IsPlaying = true
		p.state.player.IsBuffering = true
		p.state.player.Timestamp = tsCopy.Playback.Timestamp
		p.state.player.PositionAsOfTimestamp = int64(tsCopy.Playback.PositionAsOfTimestamp)
		golibrespot.SetPaused(p.state.player, pause)
		p.state.player.Track = nil
		if current := tsCopy.Playback.CurrentTrack; current != nil && (len(current.Uri) > 0 || len(current.Gid) > 0) {
			contextSpotType := golibrespot.InferSpotifyIdTypeFromContextUri(p.state.player.ContextUri)
			p.state.player.Track = golibrespot.ContextTrackToProvidedTrack(contextSpotType, current)
		}
		p.state.player.PrevTracks = nil
		p.state.player.NextTracks = nil
		p.state.player.Index = nil
		p.enqueueConnectStateImmediate(connectpb.PutStateReason_PLAYER_STATE_CHANGED)
		p.emitPlaybackStateLight()
	}

	gen, opCtx, opCancel := p.beginLoad(dealerReq)
	p.submitLoadJob(loadJob{
		gen:       gen,
		ctx:       opCtx,
		cancel:    opCancel,
		dealerReq: dealerReq,
		run: func(jobCtx context.Context) loadOpResult {
			resolveCtx, cancel := context.WithTimeout(jobCtx, contextResolveTimeout)
			defer cancel()
			prep, err := p.prepareTransferTrackList(resolveCtx, tsCopy)
			if err != nil {
				return loadOpResult{
					err: err,
					apply: func(ap *AppPlayer) {
						ap.runtime.Log.WithError(err).Warn("transfer context resolution failed; abandoning transfer")
						if !continuation {
							ap.abandonTransfer()
						}
						replyDealer(dealerReq, false)
					},
				}
			}
			return loadOpResult{
				apply: func(ap *AppPlayer) {
					if commitErr := ap.commitTransferOnOwner(ap.ownerContext(), tsCopy, prep, sentBy, pause, continuation, keptStream, opGen, dealerReq); commitErr != nil {
						ap.runtime.Log.WithError(commitErr).Warn("failed committing transferred playback")
						if !continuation {
							ap.abandonTransfer()
						}
						replyDealer(dealerReq, false)
					}
				},
			}
		},
	})
}

func (p *AppPlayer) commitTransferOnOwner(
	ctx context.Context,
	transferState *connectpb.TransferState,
	prep preparedTransfer,
	sentBy string,
	pause, continuation bool,
	keptStream *player.Stream,
	opGen uint64,
	dealerReq *dealer.Request,
) error {
	keep := continuation && p.primaryStream != nil && p.primaryStream == keptStream
	if prep.refusedFallback {
		transferState.CurrentSession.Context = prep.resolvedCtx
		if transferState.Options != nil {
			transferState.Options.ShufflingContext = false
		}
	}
	p.state.setActive(true)
	p.applyTransferSession(transferState, sentBy, prep.ctxTracks.Metadata())
	if !keep {
		p.state.player.IsPlaying = false
		p.state.player.IsBuffering = false
		p.state.player.Timestamp = transferState.Playback.Timestamp
		p.state.player.PositionAsOfTimestamp = int64(transferState.Playback.PositionAsOfTimestamp)
		golibrespot.SetPaused(p.state.player, pause)
	}
	p.state.queueID = highestQueueID(transferState.Queue)
	p.installTrackList(prep.ctxTracks)
	if !prep.refusedFallback && transferState.Options != nil && transferState.Options.ShufflingContext {
		p.tracksOrderMutated = true
	}
	p.syncPlayerTrackState(prep.ctxTracks, nil)
	p.resetQueueMetaForContext()
	p.resetPlaybackCaches(true)
	p.scheduleQueueTopUp()

	if keep {
		p.continueTransferredPlayback(ctx, transferState.Playback, pause)
		replyDealer(dealerReq, true)
		return nil
	}
	if p.asyncEnabled() {
		p.startTrackLoadAsync(pause, true, false, "transfer", opGen, 0, dealerReq, nil)
		return nil
	}
	if err := p.loadCurrentTrack(ctx, pause, true); err != nil {
		return fmt.Errorf("failed loading current track (transfer): %w", err)
	}
	return nil
}

func (p *AppPlayer) continueTransferredPlayback(ctx context.Context, playback *connectpb.Playback, paused bool) {
	want := int64(playback.GetPositionAsOfTimestamp())
	if !playback.GetIsPaused() {
		if elapsed := time.Now().UnixMilli() - playback.GetTimestamp(); elapsed > 0 && elapsed < int64(10*time.Minute/time.Millisecond) {
			want += elapsed
		}
	}
	delta := want - p.currentPositionMs()
	if delta < 0 {
		delta = -delta
	}
	if delta > transferSeekTolerance.Milliseconds() {
		if err := p.seek(ctx, want); err != nil {
			p.runtime.Log.WithError(err).Warn("failed seeking to transferred position")
		}
	}
	p.state.player.IsPlaying = true
	p.state.player.IsBuffering = false
	var err error
	switch {
	case paused && !p.state.player.IsPaused:
		err = p.pause(ctx)
	case !paused && p.state.player.IsPaused:
		err = p.play(ctx)
	default:
		golibrespot.SetPaused(p.state.player, paused)
		p.updateState()
		p.schedulePrefetchNext()
		p.emitPlaybackState()
	}
	if err != nil {
		p.runtime.Log.WithError(err).Warn("failed applying transferred pause state")
	}
}

// abandonTransfer rolls back a claimed transfer that could not be loaded while
// leaving the device active and idle so the caller can start another item.
func (p *AppPlayer) abandonTransfer() {
	p.cancelActiveLoad()
	p.stopPlayerOutput()
	p.resetPlaybackCaches(true)
	p.installTrackList(nil)
	p.state.queueID = 0
	p.state.player.ContextUri = ""
	p.state.player.ContextUrl = ""
	p.state.player.ContextMetadata = nil
	p.state.player.ContextRestrictions = nil
	p.state.player.Track = nil
	p.state.player.PrevTracks = nil
	p.state.player.NextTracks = nil
	p.state.player.Index = nil
	p.setPlayerTransportState(false, false, false)
	p.setPlayerPositionAtNow(0)
	p.enqueueConnectStateImmediate(connectpb.PutStateReason_PLAYER_STATE_CHANGED)
	p.emitPlaybackState()
}

func (p *AppPlayer) dispatchDealerRequest(ctx context.Context, req dealer.Request) bool {
	if !req.Claim() {
		if p.runtime != nil && p.runtime.Log != nil {
			p.runtime.Log.WithField("endpoint", req.Payload.Command.Endpoint).Debug("discarding expired or already-claimed dealer request")
		}
		return false
	}
	switch req.MessageIdent {
	case "hm://connect-state/v1/player/command":
		reqCopy := req
		if err := p.handlePlayerCommandWithReply(ctx, req.Payload, &reqCopy); err != nil {
			p.runtime.Log.WithError(err).Warn("failed handling dealer request")
			reqCopy.Reply(false)
		}
	default:
		p.runtime.Log.Warnf("unknown dealer request: %s", req.MessageIdent)
		req.Reply(true)
	}
	return true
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
	msg := "connection lost: " + reason
	p.setTerminalError(p.opGen, 0, msg)
	p.runtime.Log.Errorf("connection lost: %s", reason)
	errUpdate := p.buildPlaybackStateUpdate(false)
	if errUpdate == nil {
		errUpdate = &PlaybackStateUpdate{}
	}
	errUpdate.Error = msg
	errUpdate.TerminalError = true
	p.emitAuthoritativeUpdate(errUpdate)
}

func (p *AppPlayer) handlePermanentSessionLoss(reason string) {
	p.emitConnectionLost(reason)
	p.cancelActiveLoad()
	p.cancelActivePageFetch()
	p.cancelOwner()
}

// Suppress reconcile while an unrecovered terminal error stands.
func (p *AppPlayer) shouldReconcilePush() bool {
	return p.state != nil && p.state.player != nil && p.state.player.ContextUri != "" && !p.terminalErrActive
}

// Re-emit dropped snapshots and any retained terminal error until delivered.
func (p *AppPlayer) maybeEmitAfterDrop() {
	if p == nil || p.runtime == nil {
		return
	}
	dropped := p.runtime.DroppedPlaybackStateUpdates()
	if dropped == p.lastDroppedPlayback && !p.pendingResultRetry {
		return
	}
	u := p.buildPlaybackStateUpdate(true)
	if u != nil {
		if !p.emitAuthoritativeUpdate(u) {
			return
		}
	}
	if p.pendingRetryErr != nil {
		retryErr := *p.pendingRetryErr
		if !p.emitAuthoritativeUpdate(&retryErr) {
			return
		}
		p.pendingRetryErr = nil
	} else if p.terminalErrActive && p.terminalErr != "" {
		errUpdate := p.buildPlaybackStateUpdate(false)
		if errUpdate == nil {
			errUpdate = &PlaybackStateUpdate{}
		}
		errUpdate.Error = p.terminalErr
		errUpdate.OpGen = p.terminalErrOpGen
		errUpdate.ReqToken = p.terminalErrReqToken
		errUpdate.TerminalError = true
		if !p.emitAuthoritativeUpdate(errUpdate) {
			return
		}
	}
	p.lastDroppedPlayback = p.runtime.DroppedPlaybackStateUpdates()
	p.pendingResultRetry = false
}

func (p *AppPlayer) emitPlaybackStateWithQueue(includeQueue bool) {
	if p.suppressEmit {
		return
	}
	u := p.buildPlaybackStateUpdate(includeQueue)
	if u != nil {
		p.emitAuthoritativeUpdate(u)
	}
}

func (p *AppPlayer) Close() {
	p.closeOnce.Do(func() {
		p.cancelOwner()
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
		p.outputOpMu.Lock()
		p.latestLoadGen.Add(1)
		if p.player != nil {
			p.player.Close()
		}
		outputStream, outputSecondary := p.outputStream, p.outputSecondary
		p.outputStream, p.outputSecondary = nil, nil
		p.outputOpMu.Unlock()
		for {
			select {
			case job := <-p.loadJobs:
				p.releaseStagedLoad(job)
				if job.cancel != nil {
					job.cancel()
				}
				replyDealer(job.dealerReq, false)
			default:
				goto drained
			}
		}
	drained:
		seen := make(map[*player.Stream]bool)
		for _, stream := range []*player.Stream{outputStream, outputSecondary, p.primaryStream, p.installedStream, p.secondaryStream} {
			if stream != nil && !seen[stream] {
				seen[stream] = true
				closeStream(stream)
			}
		}
		p.clearTransitionStreamCache()
		stopTimer(p.prefetchTimer)
		stopTimer(p.shuffleRefreshTimer)
		stopTimer(p.connectStateTimer)
		stopTimer(p.queueTopUpTimer)
		stopTimer(p.pendingResultRetryTimer)
	})
}

func (p *AppPlayer) Run(ctx context.Context, tuiCmdCh <-chan TUICommand) {
	runCtx, runCancel := context.WithCancel(ctx)
	p.setRunContext(runCtx, runCancel)
	p.runStarted.Store(true)
	if p.loadJobs == nil {
		p.loadJobs = make(chan loadJob, 16)
	}
	if p.loadDone == nil {
		p.loadDone = make(chan loadOpResult, 16)
	}
	if p.pageJobs == nil {
		p.pageJobs = make(chan pageFetchJob, 2)
	}
	if p.pageDone == nil {
		p.pageDone = make(chan pageFetchResult, 2)
	}
	if p.volumePersistJobs == nil {
		p.volumePersistJobs = make(chan uint32, 1)
	}
	if p.connectPutLane == nil {
		p.connectPutLane = newConnectPutLane()
	}
	if p.pendingResultRetryTimer == nil {
		p.pendingResultRetryTimer = time.NewTimer(math.MaxInt64)
		p.pendingResultRetryTimer.Stop()
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		p.runPrefetchWorker(runCtx)
	})
	wg.Go(func() {
		p.runConnectPutWorker(runCtx)
	})
	for range loadWorkerCount {
		wg.Go(func() {
			p.runLoadWorker(runCtx)
		})
	}
	wg.Go(func() {
		p.runPageWorker(runCtx)
	})
	wg.Go(func() {
		p.runVolumePersistWorker(runCtx)
	})
	// LIFO defers: cancel active ops and runCtx -> join workers -> close runDone.
	defer close(p.runDone)
	defer wg.Wait()
	defer func() {
		p.cancelActiveLoad()
		p.cancelActivePageFetch()
		if p.activeLoadDealerReq != nil {
			p.activeLoadDealerReq.Reply(false)
			p.activeLoadDealerReq = nil
		}
		runCancel()
	}()

	var apRecv <-chan ap.Packet
	var msgRecv <-chan dealer.Message
	var reqRecv <-chan dealer.Request
	if p.testSkipDealerConnect {
		apRecv = p.testApRecv
		msgRecv = p.testMsgRecv
		reqRecv = p.testReqRecv
	} else {
		if err := p.sess.Dealer().Connect(runCtx); err != nil {
			p.runtime.Log.WithError(err).Error("failed connecting to dealer")
			return
		}
		apRecv = p.sess.Accesspoint().Receive(ap.PacketTypeProductInfo, ap.PacketTypeCountryCode)
		msgRecv = p.sess.Dealer().ReceiveMessage("hm://pusher/v1/connections/", "hm://connect-state/v1/")
		reqRecv = p.sess.Dealer().ReceiveRequest("hm://connect-state/v1/player/command")
	}

	var playerRecv <-chan player.Event
	if p.player != nil {
		playerRecv = p.player.Receive()
	}
	volumeTimer := time.NewTimer(time.Minute)
	volumeTimer.Stop()
	defer volumeTimer.Stop()
	endTransitionGuardTicker := time.NewTicker(endTransitionGuardInterval)
	defer endTransitionGuardTicker.Stop()
	reconcileTicker := time.NewTicker(stateReconcileInterval)
	defer reconcileTicker.Stop()
	for {
		select {
		case <-runCtx.Done():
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
				p.handlePermanentSessionLoss("dealer message channel closed")
				return
			}
			if err := p.handleDealerMessage(runCtx, msg); err != nil {
				p.runtime.Log.WithError(err).Warn("failed handling dealer message")
			}
		case req, ok := <-reqRecv:
			if !ok {
				p.handlePermanentSessionLoss("dealer request channel closed")
				return
			}
			p.dispatchDealerRequest(runCtx, req)
		case cmd, ok := <-tuiCmdCh:
			if !ok {
				tuiCmdCh = nil
				continue
			}
			if err := p.handleTUICommand(runCtx, cmd); err != nil {
				p.runtime.Log.WithError(err).Warn("failed handling TUI command")
			}
		case ev, ok := <-playerRecv:
			if !ok {
				playerRecv = nil
				continue
			}
			p.handlePlayerEvent(&ev)
		case res := <-p.loadDone:
			p.handleLoadResult(res)
		case res := <-p.pageDone:
			p.handlePageFetchResult(res)
		case <-p.prefetchTimer.C:
			p.prefetchNext(runCtx)
		case <-p.shuffleRefreshTimer.C:
			p.handleShuffleCacheRefresh(runCtx)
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
			p.volumeUpdated(runCtx)
		case <-p.connectStateTimer.C:
			p.flushConnectState()
		case <-p.queueTopUpTimer.C:
			p.topUpQueue(runCtx)
		case <-p.queueMetaUpdated:
			p.handleQueueMetaUpdated()
		case <-p.pendingResultRetryTimer.C:
			p.maybeEmitAfterDrop()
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
