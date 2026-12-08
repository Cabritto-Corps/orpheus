package librespot

import (
	"context"
	"errors"
	"sync"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/dealer"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/spclient"
	"github.com/elxgy/go-librespot/tracks"
	"google.golang.org/protobuf/proto"
)

const (
	connectPutMaxRetries = 3
	connectPutQueueCap   = 8
)

var (
	connectPutRetryBase    = 250 * time.Millisecond
	connectPutRetryMax     = 2 * time.Second
	connectPutRateLimitCap = 10 * time.Second
)

type State struct {
	active      bool
	activeSince time.Time

	device *connectpb.DeviceInfo
	player *connectpb.PlayerState

	tracks  *tracks.List
	queueID uint64

	lastCommand           *dealer.RequestPayload
	lastTransferTimestamp int64
}

func (s *State) setActive(val bool) {
	if val {
		if s.active {
			return
		}
		s.active = true
		s.activeSince = time.Now()
	} else {
		s.active = false
		s.activeSince = time.Time{}
	}
}

func (s *State) reset() {
	s.active = false
	s.activeSince = time.Time{}
	s.player = golibrespot.NewPlayerState()
}

func (p *AppPlayer) initState() {
	cfg := p.runtime.Cfg
	p.state = &State{
		lastCommand: nil,
		device: golibrespot.DefaultDeviceInfo(golibrespot.DeviceInfoOpts{
			DeviceName:      cfg.DeviceName,
			DeviceId:        p.runtime.DeviceId,
			DeviceType:      p.runtime.DeviceType,
			ClientId:        golibrespot.ClientIdHex,
			VolumeSteps:     cfg.VolumeSteps,
			ZeroconfEnabled: cfg.ZeroconfEnabled,
		}),
	}
	p.state.reset()
}

func (p *AppPlayer) updateState() {
	p.scheduleConnectState(connectpb.PutStateReason_PLAYER_STATE_CHANGED)
}

func (p *AppPlayer) scheduleConnectState(reason connectpb.PutStateReason) {
	if p == nil {
		return
	}
	if p.connectStateTimer == nil {
		job, ok := p.buildConnectPut(reason)
		if !ok {
			return
		}
		if p.connectPutLane != nil {
			p.enqueueConnectPut(job)
			return
		}
		if p.sess == nil && p.putConnectStateFn == nil {
			return
		}
		ctx, cancel := context.WithTimeout(p.ownerContext(), shuffleContextTimeout)
		defer cancel()
		if err := p.sendConnectPut(ctx, job); err != nil && p.runtime != nil && p.runtime.Log != nil {
			p.runtime.Log.WithError(err).Error("failed put state after update")
		}
		return
	}
	p.pendingConnectReason = reason
	p.pendingConnectPut = true
	stopAndResetTimer(p.connectStateTimer, connectStateDebounce)
}

// connectPutJob carries a pre-marshalled Connect-state snapshot built on Run so
// the worker never reads Run-mutated proto structs.
type connectPutJob struct {
	reason      connectpb.PutStateReason
	inactive    bool
	replaceable bool
	connId      string
	connGen     uint64
	body        []byte
}

// connectPutLane serializes all Connect-state PUTs on one worker: non-replaceable
// transitions (NEW_DEVICE, BECAME_INACTIVE) keep order while replaceable state
// snapshots coalesce to the newest one, fenced by connection generation.
type connectPutLane struct {
	mu      sync.Mutex
	ordered []connectPutJob
	latest  *connectPutJob
	wake    chan struct{}
}

func newConnectPutLane() *connectPutLane {
	return &connectPutLane{
		wake: make(chan struct{}, 1),
	}
}

func (l *connectPutLane) enqueue(job connectPutJob) {
	l.mu.Lock()
	// Drop any queued jobs from an older dealer connection generation.
	if len(l.ordered) > 0 {
		kept := l.ordered[:0]
		for _, j := range l.ordered {
			if j.connGen >= job.connGen {
				kept = append(kept, j)
			}
		}
		l.ordered = kept
	}
	if l.latest != nil && l.latest.connGen < job.connGen {
		l.latest = nil
	}

	if job.replaceable {
		copyJob := job
		l.latest = &copyJob
	} else {
		if job.inactive {
			// Going inactive supersedes any pending active snapshot on the same connection.
			l.latest = nil
		}
		if len(l.ordered) >= connectPutQueueCap {
			l.ordered = l.ordered[1:]
		}
		l.ordered = append(l.ordered, job)
	}
	l.mu.Unlock()

	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *connectPutLane) dequeue(minConnGen uint64) (connectPutJob, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for len(l.ordered) > 0 {
		job := l.ordered[0]
		l.ordered = l.ordered[1:]
		if job.connGen < minConnGen {
			continue
		}
		return job, true
	}
	if l.latest != nil {
		job := *l.latest
		l.latest = nil
		if job.connGen >= minConnGen {
			return job, true
		}
	}
	return connectPutJob{}, false
}

func (l *connectPutLane) hasPending(minConnGen uint64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, j := range l.ordered {
		if j.connGen >= minConnGen {
			return true
		}
	}
	return l.latest != nil && l.latest.connGen >= minConnGen
}

func (p *AppPlayer) flushConnectState() {
	if p == nil || !p.pendingConnectPut {
		return
	}
	reason := p.pendingConnectReason
	p.pendingConnectPut = false
	if job, ok := p.buildConnectPut(reason); ok {
		p.enqueueConnectPut(job)
	}
}

func (p *AppPlayer) enqueueConnectStateImmediate(reason connectpb.PutStateReason) {
	if p == nil {
		return
	}
	if reason == connectpb.PutStateReason_BECAME_INACTIVE || reason == connectpb.PutStateReason_NEW_DEVICE {
		p.pendingConnectPut = false
		stopTimer(p.connectStateTimer)
	}
	if job, ok := p.buildConnectPut(reason); ok {
		p.enqueueConnectPut(job)
	}
}

func (p *AppPlayer) enqueueConnectPut(job connectPutJob) {
	if p == nil || p.connectPutLane == nil {
		return
	}
	p.connectPutLane.enqueue(job)
}

func (p *AppPlayer) runConnectPutWorker(ctx context.Context) {
	if p.connectPutLane == nil {
		return
	}
	for {
		job, ok := p.connectPutLane.dequeue(p.latestConnGen.Load())
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-p.connectPutLane.wake:
				continue
			}
		}
		p.deliverConnectPutWithRetry(ctx, job)
	}
}

func (p *AppPlayer) deliverConnectPutWithRetry(ctx context.Context, job connectPutJob) {
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil || job.connGen < p.latestConnGen.Load() {
			return
		}
		jobCtx, cancel := context.WithTimeout(p.ownerContext(), shuffleContextTimeout)
		err := p.sendConnectPut(jobCtx, job)
		cancel()
		if err == nil {
			return
		}
		if ctx.Err() != nil || job.connGen < p.latestConnGen.Load() {
			return
		}
		if attempt >= connectPutMaxRetries {
			if p.runtime != nil && p.runtime.Log != nil {
				p.runtime.Log.WithError(err).WithField("reason", job.reason.String()).Error("failed put state (background)")
			}
			return
		}
		// If a newer snapshot arrived while this replaceable push failed, switch to it immediately.
		if job.replaceable && p.connectPutLane.hasPending(p.latestConnGen.Load()) {
			return
		}
		delay := connectPutBackoffDelay(err, attempt)
		timer := time.NewTimer(delay)
	waitRetry:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-p.connectPutLane.wake:
				if job.connGen < p.latestConnGen.Load() || (job.replaceable && p.connectPutLane.hasPending(p.latestConnGen.Load())) {
					timer.Stop()
					return
				}
			case <-timer.C:
				break waitRetry
			}
		}
	}
}

func connectPutBackoffDelay(err error, attempt int) time.Duration {
	var rateErr *spclient.RateLimitedError
	if errors.As(err, &rateErr) && rateErr.RetryAfter > 0 {
		return min(rateErr.RetryAfter, connectPutRateLimitCap)
	}
	delay := connectPutRetryBase << min(attempt, 4)
	return min(delay, connectPutRetryMax)
}

func (p *AppPlayer) sendConnectPut(ctx context.Context, job connectPutJob) error {
	if p.putConnectStateFn != nil {
		return p.putConnectStateFn(ctx, job)
	}
	if p.sess == nil || p.sess.Spclient() == nil {
		return nil
	}
	if job.inactive {
		return p.sess.Spclient().PutConnectStateInactive(ctx, job.connId, false)
	}
	_, err := p.sess.Spclient().PutConnectStateRaw(ctx, job.connId, job.reason, job.body)
	return err
}

func (p *AppPlayer) putConnectState(ctx context.Context, reason connectpb.PutStateReason) error {
	job, ok := p.buildConnectPut(reason)
	if !ok {
		return nil
	}
	return p.sendConnectPut(ctx, job)
}

func (p *AppPlayer) buildConnectPut(reason connectpb.PutStateReason) (connectPutJob, bool) {
	if p == nil || p.state == nil {
		return connectPutJob{}, false
	}
	if reason == connectpb.PutStateReason_BECAME_INACTIVE {
		return connectPutJob{
			reason:      reason,
			inactive:    true,
			replaceable: false,
			connId:      p.spotConnId,
			connGen:     p.connGen,
		}, true
	}

	var hasBeenPlayingForMs uint64
	if p.state.active && !p.state.activeSince.IsZero() {
		if t := time.Since(p.state.activeSince); t > 0 {
			hasBeenPlayingForMs = uint64(t.Milliseconds())
		}
	}

	var lastCmdMsgId uint32
	var lastCmdSentBy string
	if p.state.lastCommand != nil {
		lastCmdMsgId = p.state.lastCommand.MessageId
		lastCmdSentBy = p.state.lastCommand.SentByDeviceId
	}

	putStateReq := golibrespot.BuildPutStateRequest(golibrespot.PutStateOpts{
		Device:                    p.state.device,
		PlayerState:               p.state.player,
		Active:                    p.state.active,
		ActiveSince:               p.state.activeSince,
		LastCommandMsgId:          lastCmdMsgId,
		LastCommandSentByDeviceId: lastCmdSentBy,
		HasBeenPlayingForMs:       hasBeenPlayingForMs,
	}, reason)

	body, err := proto.Marshal(putStateReq)
	if err != nil {
		if p.runtime != nil && p.runtime.Log != nil {
			p.runtime.Log.WithError(err).Error("failed marshalling PutStateRequest")
		}
		return connectPutJob{}, false
	}

	replaceable := reason != connectpb.PutStateReason_NEW_DEVICE && reason != connectpb.PutStateReason_BECAME_INACTIVE
	return connectPutJob{
		reason:      reason,
		replaceable: replaceable,
		connId:      p.spotConnId,
		connGen:     p.connGen,
		body:        body,
	}, true
}
