package librespot

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/dealer"
	"github.com/elxgy/go-librespot/player"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/spclient"
	"github.com/elxgy/go-librespot/tracks"
)

func waitSourceClosed(t *testing.T, src *fakeAudioSource) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !src.isClosed() {
		if time.Now().After(deadline) {
			t.Fatal("stream was not closed")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOutOfOrderInstalledLoadResultKeepsCurrentStream(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	s1, src1 := newSkipTestStream(t, makeTrackURI(1), 60000)
	s2, src2 := newSkipTestStream(t, makeTrackURI(2), 60000)
	p.latestLoadGen.Store(1)
	p.loadGen = 1
	id1, _ := golibrespot.SpotifyIdFromUri(makeTrackURI(1))
	_, g1, _, err := p.installStreamOffLoop(context.Background(), 1, s1, *id1, 0, true, false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	p.latestLoadGen.Store(2)
	p.loadGen = 2
	id2, _ := golibrespot.SpotifyIdFromUri(makeTrackURI(2))
	_, g2, _, err := p.installStreamOffLoop(context.Background(), 2, s2, *id2, 0, true, false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	p.handleLoadResult(loadOpResult{gen: 2, stream: s2, streamGen: g2, installed: true})
	p.handleLoadResult(loadOpResult{gen: 1, stream: s1, streamGen: g1, installed: true})
	waitSourceClosed(t, src1)
	if src2.isClosed() || p.installedStream != s2 || p.activeStreamGen != g2 {
		t.Fatal("stale result replaced or closed the active stream")
	}
	p.Close()
}

func TestStaleInstalledResultDuringNewLoadKeepsOutput(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	stream, src := newSkipTestStream(t, makeTrackURI(1), 60000)
	id, _ := golibrespot.SpotifyIdFromUri(makeTrackURI(1))
	p.latestLoadGen.Store(1)
	_, gen, _, err := p.installStreamOffLoop(context.Background(), 1, stream, *id, 0, true, false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	p.loadGen = 2
	p.latestLoadGen.Store(2)
	p.handleLoadResult(loadOpResult{gen: 1, stream: stream, streamGen: gen, installed: true})
	if p.installedStream != nil || p.activeStreamGen != 0 || src.isClosed() {
		t.Fatal("stale result changed ownership of the still-installed output")
	}
	p.Close()
	waitSourceClosed(t, src)
}

func TestStalePageResultKeepsNewFetch(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.listGen = 2
	p.pageFetchInFlight = true
	p.activePageCancel = cancel
	p.handlePageFetchResult(pageFetchResult{listGen: 1})
	if !p.pageFetchInFlight || p.activePageCancel == nil || ctx.Err() != nil {
		t.Fatal("stale result changed the newer page fetch")
	}
	p.Close()
}

func TestCancelledStagedLoadKeepsNewerSecondary(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	old, oldSrc := newSkipTestStream(t, makeTrackURI(1), 60000)
	newer, newSrc := newSkipTestStream(t, makeTrackURI(2), 60000)
	p.outputOpMu.Lock()
	p.player.SetSecondaryStream(newer.Source)
	p.outputSecondary = newer
	p.outputOpMu.Unlock()
	p.releaseStagedLoad(loadJob{staged: old, promotedSecondary: true})
	waitSourceClosed(t, oldSrc)
	p.outputOpMu.Lock()
	got := p.outputSecondary
	p.outputOpMu.Unlock()
	if got != newer || newSrc.isClosed() {
		t.Fatal("cancelled old load detached newer secondary")
	}
	cached, cachedSrc := newSkipTestStream(t, makeTrackURI(3), 60000)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.execLoadJob(context.Background(), loadJob{ctx: ctx, staged: cached})
	waitSourceClosed(t, cachedSrc)
	p.Close()
}

func TestLoadQueueOverflowReleasesDroppedSecondary(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	old, oldSrc := newSkipTestStream(t, makeTrackURI(1), 60000)
	newer, newSrc := newSkipTestStream(t, makeTrackURI(2), 60000)
	p.loadJobs = make(chan loadJob, 1)
	p.outputOpMu.Lock()
	p.player.SetSecondaryStream(newer.Source)
	p.outputSecondary = newer
	p.outputOpMu.Unlock()
	p.loadJobs <- loadJob{staged: old, promotedSecondary: true}
	p.submitLoadJob(loadJob{})
	waitSourceClosed(t, oldSrc)
	p.outputOpMu.Lock()
	got := p.outputSecondary
	p.outputOpMu.Unlock()
	if got != newer || newSrc.isClosed() {
		t.Fatal("dropping an older job disturbed the current secondary")
	}
	p.Close()
}

func TestStopFencesPendingStreamInstallation(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	stream, src := newSkipTestStream(t, makeTrackURI(1), 60000)
	id, _ := golibrespot.SpotifyIdFromUri(makeTrackURI(1))
	p.latestLoadGen.Store(1)
	p.loadGen = 1
	start := make(chan struct{})
	doneInstall, doneStop := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(doneInstall)
		<-start
		_, _, _, _ = p.installStreamOffLoop(context.Background(), 1, stream, *id, 0, true, false, false, false)
	}()
	go func() { defer close(doneStop); <-start; p.stopPlayerOutput() }()
	close(start)
	<-doneInstall
	<-doneStop
	p.outputOpMu.Lock()
	active := p.outputStream
	p.outputOpMu.Unlock()
	if active != nil {
		t.Fatal("stream survived the stop barrier")
	}
	waitSourceClosed(t, src)
	p.Close()
}

func TestPublicStopPathsFencePendingStreamInstallation(t *testing.T) {
	stopPaths := []struct {
		name string
		stop func(p *AppPlayer)
	}{
		{
			name: "stopPlayback",
			stop: func(p *AppPlayer) {
				if err := p.stopPlayback(context.Background()); err != nil {
					t.Errorf("stopPlayback: %v", err)
				}
			},
		},
		{
			name: "abandonTransfer",
			stop: func(p *AppPlayer) {
				p.abandonTransfer()
			},
		},
		{
			name: "stopOnUnplayableExhaustion",
			stop: func(p *AppPlayer) {
				p.stopOnUnplayableExhaustion("playback stopped: no playable tracks available", 42)
			},
		},
	}

	for _, tc := range stopPaths {
		t.Run(tc.name, func(t *testing.T) {
			idPrev, _ := golibrespot.SpotifyIdFromUri(makeTrackURI(1))
			idRace, _ := golibrespot.SpotifyIdFromUri(makeTrackURI(2))

			for iter := range 16 {
				p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1), makeTrackURI(2)})
				p.connectPutLane = newConnectPutLane()
				p.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
				p.state.setActive(true)

				var prevSrc *fakeAudioSource
				if iter%2 == 0 {
					prevStream, src := newSkipTestStream(t, makeTrackURI(1), 60_000)
					prevSrc = src
					gen0 := p.latestLoadGen.Add(1)
					p.loadGen = gen0
					installedPrev, sGen0, installed, err := p.installStreamOffLoop(context.Background(), gen0, prevStream, *idPrev, 0, false, true, false, false)
					if err != nil || !installed {
						t.Fatalf("seed prev stream: err=%v installed=%t", err, installed)
					}
					p.handleLoadResult(loadOpResult{
						gen:       gen0,
						stream:    installedPrev,
						streamGen: sGen0,
						installed: true,
						apply: func(ap *AppPlayer) {
							ap.primaryStream = installedPrev
							ap.setPlayerTransportState(true, false, false)
						},
					})
				}

				raceStream, raceSrc := newSkipTestStream(t, makeTrackURI(2), 60_000)
				gen := p.latestLoadGen.Add(1)
				p.loadGen = gen

				start := make(chan struct{})
				doneInstall := make(chan loadOpResult, 1)
				go func() {
					<-start
					s, sGen, installed, err := p.installStreamOffLoop(context.Background(), gen, raceStream, *idRace, 0, false, true, false, false)
					doneInstall <- loadOpResult{
						gen:       gen,
						stream:    s,
						streamGen: sGen,
						installed: installed,
						err:       err,
						apply: func(ap *AppPlayer) {
							if err == nil && installed {
								ap.primaryStream = s
								ap.setPlayerTransportState(true, false, false)
							}
						},
					}
				}()

				close(start)
				tc.stop(p)
				genAfterStop := p.player.StreamGen()
				res := <-doneInstall

				if gotGen := p.player.StreamGen(); gotGen != genAfterStop {
					t.Fatalf("iter %d: SetPrimaryStream resurrected playback after %s (streamGen %d -> %d)", iter, tc.name, genAfterStop, gotGen)
				}

				p.handleLoadResult(res)

				p.outputOpMu.Lock()
				outPrimary, outSecondary := p.outputStream, p.outputSecondary
				p.outputOpMu.Unlock()
				if outPrimary != nil || outSecondary != nil {
					t.Fatalf("iter %d: output streams survived %s (primary=%v secondary=%v)", iter, tc.name, outPrimary != nil, outSecondary != nil)
				}
				if p.primaryStream != nil || p.installedStream != nil || p.state.player.IsPlaying {
					t.Fatalf("iter %d: owner playback state resurrected after %s (primary=%v installed=%v playing=%t)", iter, tc.name, p.primaryStream != nil, p.installedStream != nil, p.state.player.IsPlaying)
				}
				waitSourceClosed(t, raceSrc)
				if prevSrc != nil {
					waitSourceClosed(t, prevSrc)
				}
				p.Close()
			}
		})
	}
}

func TestCloseReleasesUnreportedAndQueuedStreams(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	stream, src := newSkipTestStream(t, makeTrackURI(1), 60000)
	queued, queuedSrc := newSkipTestStream(t, makeTrackURI(2), 60000)
	p.loadJobs = make(chan loadJob, 1)
	p.loadJobs <- loadJob{staged: queued}
	p.latestLoadGen.Store(1)
	p.loadGen = 1
	id, _ := golibrespot.SpotifyIdFromUri(makeTrackURI(1))
	if _, _, _, err := p.installStreamOffLoop(context.Background(), 1, stream, *id, 0, true, false, false, false); err != nil {
		t.Fatal(err)
	}
	p.Close()
	waitSourceClosed(t, src)
	waitSourceClosed(t, queuedSrc)
}

func TestAdvanceCancellationAndLoadOwnership(t *testing.T) {
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
	p.advanceInFlight.Store(true)
	_, _, cancel := p.beginLoad(nil, true)
	if !p.advanceInFlight.Load() {
		t.Fatal("advance load lost its guard")
	}
	cancel()
	_, _, cancel = p.beginLoad(nil)
	defer cancel()
	if p.advanceInFlight.Load() {
		t.Fatal("superseding load retained advance guard")
	}
	p.Close()
}

func TestAutoAdvanceResumesAcrossPageBoundary(t *testing.T) {
	for _, source := range []string{"player_not_playing", "end_guard", "output_error_recovery"} {
		t.Run(source, func(t *testing.T) {
			u1, u2 := makeTrackURI(1), makeTrackURI(2)
			sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(&connectpb.ContextPage{PageUrl: "hm://page/1", Tracks: []*connectpb.ContextTrack{{Uri: u2, Uid: "u2"}}})
			})
			tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, &connectpb.Context{Uri: "spotify:playlist:paged", Pages: []*connectpb.ContextPage{{PageUrl: "hm://page/0", NextPageUrl: "hm://page/1", Tracks: []*connectpb.ContextTrack{{Uri: u1, Uid: "u1"}}}}}, 0)
			if err != nil {
				t.Fatal(err)
			}
			tl.GoNext(context.Background())
			p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{u1})
			p.state.tracks = tl
			p.syncPlayerTrackState(tl, nil)
			p.pageJobs = make(chan pageFetchJob, 1)
			p.pageDone = make(chan pageFetchResult, 1)
			p.loadJobs = make(chan loadJob, 1)
			p.loadDone = make(chan loadOpResult, 1)
			p.runStarted.Store(true)
			p.newStreamFn = func(_ context.Context, id golibrespot.SpotifyId, _ int64) (*player.Stream, error) {
				stream, _ := newSkipTestStream(t, id.Uri(), 60000)
				return stream, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			donePage, doneLoad := make(chan struct{}), make(chan struct{})
			go func() { defer close(donePage); p.runPageWorker(ctx) }()
			go func() { defer close(doneLoad); p.runLoadWorker(ctx) }()
			p.startAdvanceNextAsync(source, false, false, p.opGen, 0, nil)
			select {
			case result := <-p.pageDone:
				p.handlePageFetchResult(result)
			case <-time.After(time.Second):
				t.Fatal("page did not complete")
			}
			if !p.advanceInFlight.Load() {
				t.Fatal("guard cleared during pending load")
			}
			select {
			case result := <-p.loadDone:
				p.handleLoadResult(result)
			case <-time.After(time.Second):
				t.Fatal("track did not load")
			}
			if p.state.player.Track == nil || p.state.player.Track.Uri != u2 || p.advanceInFlight.Load() {
				t.Fatal("advance did not finish on page 1")
			}
			cancel()
			<-donePage
			<-doneLoad
			p.runStarted.Store(false)
			p.Close()
		})
	}
}

func newTestDealerRequest(t *testing.T) (*dealer.Request, <-chan bool) {
	t.Helper()

	replies := make(chan bool, 4)
	var srvWG sync.WaitGroup
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			defer conn.Close()

			sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			accept := base64.StdEncoding.EncodeToString(sum[:])
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
				"Upgrade: websocket\r\n" +
				"Connection: Upgrade\r\n" +
				"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
			if err := rw.Flush(); err != nil {
				return
			}

			raw := dealer.RawMessage{
				Type:         "request",
				MessageIdent: "hm://connect-state/v1/player/command",
				Key:          "test-req-key",
			}
			raw.Payload.Compressed = []byte(`{"message_id":1,"sent_by_device_id":"dev-a","command":{"endpoint":"transfer"}}`)
			framePayload, err := json.Marshal(raw)
			if err != nil {
				return
			}
			var hdr []byte
			hdr = append(hdr, 0x81)
			switch {
			case len(framePayload) < 126:
				hdr = append(hdr, byte(len(framePayload)))
			default:
				hdr = append(hdr, 126, byte(len(framePayload)>>8), byte(len(framePayload)))
			}
			if _, err := rw.Write(hdr); err != nil {
				return
			}
			if _, err := rw.Write(framePayload); err != nil {
				return
			}
			if err := rw.Flush(); err != nil {
				return
			}

			br := bufio.NewReader(rw.Reader)
			for {
				var fh [2]byte
				if _, err := io.ReadFull(br, fh[:]); err != nil {
					return
				}
				opcode := fh[0] & 0x0f
				masked := fh[1]&0x80 != 0
				n := uint64(fh[1] & 0x7f)
				switch n {
				case 126:
					var ext [2]byte
					if _, err := io.ReadFull(br, ext[:]); err != nil {
						return
					}
					n = uint64(binary.BigEndian.Uint16(ext[:]))
				case 127:
					var ext [8]byte
					if _, err := io.ReadFull(br, ext[:]); err != nil {
						return
					}
					n = binary.BigEndian.Uint64(ext[:])
				}
				var mask [4]byte
				if masked {
					if _, err := io.ReadFull(br, mask[:]); err != nil {
						return
					}
				}
				body := make([]byte, n)
				if _, err := io.ReadFull(br, body); err != nil {
					return
				}
				if masked {
					for i := range body {
						body[i] ^= mask[i%4]
					}
				}
				if opcode == 0x08 {
					return
				}
				if opcode == 0x01 {
					var rep dealer.Reply
					if json.Unmarshal(body, &rep) == nil && rep.Type == "reply" {
						select {
						case replies <- rep.Payload.Success:
						default:
						}
					}
				}
			}
		}()
	}))
	t.Cleanup(func() {
		srv.Close()
		srvWG.Wait()
	})

	host := strings.TrimPrefix(srv.URL, "https://")
	ctx, cancel := context.WithCancel(context.Background())
	d := dealer.NewDealer(
		noopLogger{},
		srv.Client(),
		func(context.Context) string { return host },
		func(context.Context, bool) (string, error) { return "test-token", nil },
		ctx,
	)
	t.Cleanup(func() {
		d.Close()
		cancel()
	})

	if err := d.Connect(ctx); err != nil {
		t.Fatalf("dealer connect: %v", err)
	}
	reqCh := d.ReceiveRequest("hm://connect-state/v1/player/command")
	select {
	case req := <-reqCh:
		if !req.Claim() {
			t.Fatal("failed to claim test dealer request")
		}
		return &req, replies
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for test dealer request")
		return nil, nil
	}
}

func TestFailedJamContinuationPreservesLivePlaybackAndRepliesFalse(t *testing.T) {
	uLive := makeTrackURI(1)
	uNext := makeTrackURI(2)

	ts := &connectpb.TransferState{
		Options: &connectpb.ContextPlayerOptions{},
		CurrentSession: &connectpb.Session{
			Context: &connectpb.Context{
				Uri: "spotify:playlist:jam-next",
				Pages: []*connectpb.ContextPage{{
					Tracks: []*connectpb.ContextTrack{{Uri: uNext, Uid: "u2"}},
				}},
			},
		},
		Playback: &connectpb.Playback{
			CurrentTrack: &connectpb.ContextTrack{Uri: uNext, Uid: "u2"},
			Timestamp:    time.Now().UnixMilli(),
		},
	}

	setupLivePlayer := func(t *testing.T) (*AppPlayer, *player.Stream, *fakeAudioSource, context.CancelFunc, <-chan struct{}) {
		t.Helper()
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{uLive})
		p.connectPutLane = newConnectPutLane()
		p.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
		p.loadJobs = make(chan loadJob, 4)
		p.loadDone = make(chan loadOpResult, 4)
		p.state.setActive(true)
		p.state.player.ContextUri = "spotify:playlist:live"
		p.state.player.Track = &connectpb.ProvidedTrack{Uri: uLive}
		p.setPlayerTransportState(true, false, false)

		sLive, srcLive := newSkipTestStream(t, uLive, 60_000)
		p.primaryStream = sLive
		p.installedStream = sLive
		if err := p.player.SetPrimaryStream(sLive.Source, false, false); err != nil {
			t.Fatalf("seed live primary stream: %v", err)
		}
		gen := p.player.StreamGen()
		p.outputOpMu.Lock()
		p.outputStream = sLive
		p.outputStreamGen = gen
		p.outputOpMu.Unlock()
		p.activeStreamGen = gen

		ctx, cancel := context.WithCancel(context.Background())
		p.setRunContext(ctx, cancel)
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			p.runLoadWorker(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			<-workerDone
			p.runStarted.Store(false)
			p.Close()
		})
		return p, sLive, srcLive, cancel, workerDone
	}

	t.Run("continuation_resolve_failure", func(t *testing.T) {
		p, sLive, srcLive, _, _ := setupLivePlayer(t)
		p.resolveTrackListFn = func(context.Context, *connectpb.Context) (*tracks.List, error) {
			return nil, errors.New("500 resolve failure")
		}
		req, replies := newTestDealerRequest(t)

		p.startTransferAsync(ts, "dev-a", false, true, p.nextOpGen(), req)
		select {
		case res := <-p.loadDone:
			p.handleLoadResult(res)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for failed resolve result")
		}

		if p.primaryStream != sLive || srcLive.isClosed() {
			t.Fatal("failed continuation resolve closed or cleared live primaryStream")
		}
		if !p.state.player.IsPlaying || p.state.player.IsPaused || p.state.player.IsBuffering {
			t.Fatalf("live transport state altered: playing=%t paused=%t buffering=%t", p.state.player.IsPlaying, p.state.player.IsPaused, p.state.player.IsBuffering)
		}
		if p.state.player.ContextUri != "spotify:playlist:live" || p.state.player.Track == nil || p.state.player.Track.Uri != uLive {
			t.Fatalf("live context/track altered: ctx=%q track=%+v", p.state.player.ContextUri, p.state.player.Track)
		}
		select {
		case ok := <-replies:
			if ok {
				t.Fatal("expected dealer reply false on failed continuation resolve")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dealer reply")
		}
	})

	t.Run("continuation_commit_failure", func(t *testing.T) {
		p, sLive, srcLive, _, _ := setupLivePlayer(t)
		// Capture a different keptStream so commitTransferOnOwner takes the non-keep
		// sync loadCurrentTrack path (runStarted is false) and returns a commit error.
		p.primaryStream = nil
		p.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
			return nil, errors.New("stream load error")
		}
		req, replies := newTestDealerRequest(t)

		p.startTransferAsync(ts, "dev-a", false, true, p.nextOpGen(), req)
		res := <-p.loadDone
		p.primaryStream = sLive
		p.handleLoadResult(res)

		if p.primaryStream != sLive || srcLive.isClosed() {
			t.Fatal("failed continuation commit called abandonTransfer and closed live primaryStream")
		}
		if p.state.tracks == nil || p.state.player.ContextUri == "" {
			t.Fatalf("failed continuation commit wiped state via abandonTransfer: tracksNil=%t ctx=%q", p.state.tracks == nil, p.state.player.ContextUri)
		}
		select {
		case ok := <-replies:
			if ok {
				t.Fatal("expected dealer reply false on failed continuation commit")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dealer reply")
		}
	})

	t.Run("non_continuation_failure_abandons_transfer", func(t *testing.T) {
		p, _, srcLive, _, _ := setupLivePlayer(t)
		p.resolveTrackListFn = func(context.Context, *connectpb.Context) (*tracks.List, error) {
			return nil, errors.New("500 resolve failure")
		}
		req, replies := newTestDealerRequest(t)

		p.startTransferAsync(ts, "dev-a", false, false, p.nextOpGen(), req)
		select {
		case res := <-p.loadDone:
			p.handleLoadResult(res)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for failed non-continuation result")
		}

		if p.primaryStream != nil || p.installedStream != nil {
			t.Fatal("non-continuation transfer failure did not clear streams")
		}
		waitSourceClosed(t, srcLive)
		if p.state.player.IsPlaying || p.state.player.IsBuffering || p.state.player.ContextUri != "" || p.state.player.Track != nil || p.state.tracks != nil {
			t.Fatalf("non-continuation transfer failure did not abandon transfer state: playing=%t buffering=%t ctx=%q track=%v tracksNil=%t",
				p.state.player.IsPlaying, p.state.player.IsBuffering, p.state.player.ContextUri, p.state.player.Track, p.state.tracks == nil)
		}
		select {
		case ok := <-replies:
			if ok {
				t.Fatal("expected dealer reply false on failed non-continuation transfer")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dealer reply")
		}
	})
}

func TestSupersededPendingPageActionsResetInFlightState(t *testing.T) {
	newTwoPageList := func(t *testing.T, uri string) *tracks.List {
		t.Helper()
		sp := newTestSpclient(t, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(&connectpb.ContextPage{
				PageUrl: "hm://page/1",
				Tracks:  []*connectpb.ContextTrack{{Uri: makeTrackURI(2), Uid: "u2"}},
			})
		})
		tl, err := tracks.NewTrackListFromContext(context.Background(), noopLogger{}, sp, &connectpb.Context{
			Uri: uri,
			Pages: []*connectpb.ContextPage{{
				PageUrl:     "hm://page/0",
				NextPageUrl: "hm://page/1",
				Tracks:      []*connectpb.ContextTrack{{Uri: makeTrackURI(1), Uid: "u1"}},
			}},
		}, 0)
		if err != nil {
			t.Fatalf("new track list: %v", err)
		}
		tl.GoNext(context.Background())
		return tl
	}

	t.Run("head_action_supersedes_topup", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.state.tracks = newTwoPageList(t, "spotify:playlist:topup-head")
		p.pageJobs = make(chan pageFetchJob, 2)
		p.queueTopUpInFlight = true

		eof, err := p.requestDetachedPage(pendingPageAction{kind: pageActionTopUp}, time.Second)
		if err != nil || eof {
			t.Fatalf("topup requestDetachedPage: eof=%t err=%v", eof, err)
		}
		eof, err = p.requestDetachedPage(pendingPageAction{kind: pageActionShuffle, targetShuffle: true}, time.Second)
		if err != nil || eof {
			t.Fatalf("shuffle requestDetachedPage: eof=%t err=%v", eof, err)
		}
		if p.queueTopUpInFlight {
			t.Fatal("superseding pageActionTopUp via head action left queueTopUpInFlight wedged true")
		}
		p.scheduleQueueTopUp()
		if !p.queueTopUpInFlight {
			t.Fatal("subsequent scheduleQueueTopUp did not arm after supersession reset")
		}
	})

	t.Run("installTrackList_supersedes_topup_and_stops_timer", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.state.tracks = newTwoPageList(t, "spotify:playlist:topup-list-1")
		p.pageJobs = make(chan pageFetchJob, 2)

		p.scheduleQueueTopUp()
		if !p.queueTopUpInFlight {
			t.Fatal("expected scheduleQueueTopUp to arm queueTopUpInFlight")
		}
		eof, err := p.requestDetachedPage(pendingPageAction{kind: pageActionTopUp}, time.Second)
		if err != nil || eof {
			t.Fatalf("topup requestDetachedPage: eof=%t err=%v", eof, err)
		}

		p.installTrackList(newTwoPageList(t, "spotify:playlist:topup-list-2"))
		if p.queueTopUpInFlight {
			t.Fatal("installTrackList left queueTopUpInFlight true")
		}
		if p.queueTopUpTimer.Stop() {
			t.Fatal("installTrackList did not stop queueTopUpTimer")
		}
		if p.pendingPageAction != nil {
			t.Fatal("installTrackList did not clear pendingPageAction")
		}
		p.scheduleQueueTopUp()
		if !p.queueTopUpInFlight || !p.queueTopUpTimer.Stop() {
			t.Fatal("subsequent scheduleQueueTopUp failed to arm timer after installTrackList")
		}
	})

	t.Run("superseding_pending_advance_resets_advanceInFlight", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.state.tracks = newTwoPageList(t, "spotify:playlist:adv-supersede")
		p.pageJobs = make(chan pageFetchJob, 2)

		eof, err := p.requestDetachedPage(pendingPageAction{kind: pageActionAdvance, source: "end_guard"}, time.Second)
		if err != nil || eof {
			t.Fatalf("advance requestDetachedPage: eof=%t err=%v", eof, err)
		}
		if !p.advanceInFlight.Load() {
			t.Fatal("expected pending pageActionAdvance to set advanceInFlight")
		}
		eof, err = p.requestDetachedPage(pendingPageAction{kind: pageActionShuffle, targetShuffle: true}, time.Second)
		if err != nil || eof {
			t.Fatalf("shuffle requestDetachedPage: eof=%t err=%v", eof, err)
		}
		if p.advanceInFlight.Load() {
			t.Fatal("superseding pending pageActionAdvance via head action left advanceInFlight true")
		}

		eof, err = p.requestDetachedPage(pendingPageAction{kind: pageActionAdvance, source: "player_not_playing"}, time.Second)
		if err != nil || eof {
			t.Fatalf("second advance requestDetachedPage: eof=%t err=%v", eof, err)
		}
		if !p.advanceInFlight.Load() {
			t.Fatal("expected second pageActionAdvance to set advanceInFlight")
		}
		p.installTrackList(nil)
		if p.advanceInFlight.Load() {
			t.Fatal("installTrackList left advanceInFlight true after clearing pageActionAdvance")
		}
	})
}

func TestConnectPutLaneNonReplaceableBackoffIgnoresSameConnGenWake(t *testing.T) {
	t.Run("same_connGen_wake_preserves_backoff", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			reason   connectpb.PutStateReason
			inactive bool
		}{
			{name: "NEW_DEVICE", reason: connectpb.PutStateReason_NEW_DEVICE, inactive: false},
			{name: "BECAME_INACTIVE", reason: connectpb.PutStateReason_BECAME_INACTIVE, inactive: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
				t.Cleanup(p.Close)
				p.connectPutLane = newConnectPutLane()
				p.connGen = 1
				p.latestConnGen.Store(1)

				var attempts atomic.Int32
				firstEntered := make(chan time.Time, 1)
				secondEntered := make(chan time.Time, 1)
				p.putConnectStateFn = func(context.Context, connectPutJob) error {
					switch attempts.Add(1) {
					case 1:
						firstEntered <- time.Now()
						return &spclient.RateLimitedError{RetryAfter: 120 * time.Millisecond}
					default:
						secondEntered <- time.Now()
						return nil
					}
				}

				done := make(chan struct{})
				go func() {
					defer close(done)
					p.deliverConnectPutWithRetry(context.Background(), connectPutJob{
						reason:      tc.reason,
						inactive:    tc.inactive,
						replaceable: false,
						connId:      "conn-1",
						connGen:     1,
					})
				}()

				t1 := <-firstEntered
				for _, reason := range []connectpb.PutStateReason{
					connectpb.PutStateReason_PLAYER_STATE_CHANGED,
					connectpb.PutStateReason_VOLUME_CHANGED,
					connectpb.PutStateReason_PLAYER_STATE_CHANGED,
					connectpb.PutStateReason_VOLUME_CHANGED,
				} {
					p.connectPutLane.enqueue(connectPutJob{
						reason:      reason,
						replaceable: true,
						connId:      "conn-1",
						connGen:     1,
					})
					time.Sleep(10 * time.Millisecond)
				}

				select {
				case t2 := <-secondEntered:
					if elapsed := t2.Sub(t1); elapsed < 90*time.Millisecond {
						t.Fatalf("%s backoff aborted early by same-connGen wake: %s < 90ms", tc.name, elapsed)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("timed out waiting for %s retry attempt", tc.name)
				}
				<-done
			})
		}
	})

	t.Run("newer_connGen_exits_promptly", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.connectPutLane = newConnectPutLane()
		p.connGen = 1
		p.latestConnGen.Store(1)

		var attempts atomic.Int32
		firstEntered := make(chan struct{}, 1)
		p.putConnectStateFn = func(context.Context, connectPutJob) error {
			attempts.Add(1)
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			return &spclient.RateLimitedError{RetryAfter: 5 * time.Second}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			p.deliverConnectPutWithRetry(context.Background(), connectPutJob{
				reason:      connectpb.PutStateReason_NEW_DEVICE,
				replaceable: false,
				connId:      "conn-1",
				connGen:     1,
			})
		}()

		<-firstEntered
		p.latestConnGen.Store(2)
		p.connectPutLane.enqueue(connectPutJob{
			reason:      connectpb.PutStateReason_NEW_DEVICE,
			replaceable: false,
			connId:      "conn-2",
			connGen:     2,
		})

		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("newer connGen did not exit retry backoff promptly")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
	})

	t.Run("context_cancel_exits_promptly", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.connectPutLane = newConnectPutLane()
		p.connGen = 1
		p.latestConnGen.Store(1)

		var attempts atomic.Int32
		firstEntered := make(chan struct{}, 1)
		p.putConnectStateFn = func(context.Context, connectPutJob) error {
			attempts.Add(1)
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			return &spclient.RateLimitedError{RetryAfter: 5 * time.Second}
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.deliverConnectPutWithRetry(ctx, connectPutJob{
				reason:      connectpb.PutStateReason_BECAME_INACTIVE,
				inactive:    true,
				replaceable: false,
				connId:      "conn-1",
				connGen:     1,
			})
		}()

		<-firstEntered
		cancel()

		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("context cancellation did not exit retry backoff promptly")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
	})
}

func TestRecoverableColdLoadFailureRestoresPlaybackSpeedAndPauseState(t *testing.T) {
	u1 := makeTrackURI(1)
	for _, tc := range []struct {
		name       string
		prevPaused bool
		wantSpeed  float64
	}{
		{name: "playing_restores_speed_1", prevPaused: false, wantSpeed: 1},
		{name: "paused_stays_paused_speed_0", prevPaused: true, wantSpeed: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{u1})
			p.loadJobs = make(chan loadJob, 4)
			p.loadDone = make(chan loadOpResult, 4)
			p.runStarted.Store(true)

			s1, src1 := newSkipTestStream(t, u1, 60_000)
			p.primaryStream = s1
			p.installedStream = s1
			p.setPlayerTransportState(true, false, tc.prevPaused)
			p.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
				return nil, errors.New("temporary cdn error")
			}

			ctx, cancel := context.WithCancel(context.Background())
			p.setRunContext(ctx, cancel)
			workerDone := make(chan struct{})
			go func() {
				defer close(workerDone)
				p.runLoadWorker(ctx)
			}()
			t.Cleanup(func() {
				cancel()
				<-workerDone
				p.runStarted.Store(false)
				p.Close()
			})

			p.startTrackLoadAsync(false, true, true, "load track", p.nextOpGen(), 0, nil, nil)
			if !p.state.player.IsBuffering || p.state.player.PlaybackSpeed != 0 {
				t.Fatalf("expected buffering state during load, got buffering=%t speed=%v", p.state.player.IsBuffering, p.state.player.PlaybackSpeed)
			}

			select {
			case res := <-p.loadDone:
				p.handleLoadResult(res)
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for load failure result")
			}

			if p.primaryStream != s1 || src1.isClosed() {
				t.Fatal("recoverable cold-load failure closed or dropped live primaryStream")
			}
			if !p.state.player.IsPlaying || p.state.player.IsBuffering {
				t.Fatalf("unexpected transport flags: playing=%t buffering=%t", p.state.player.IsPlaying, p.state.player.IsBuffering)
			}
			if p.state.player.IsPaused != tc.prevPaused {
				t.Fatalf("IsPaused = %t, want %t", p.state.player.IsPaused, tc.prevPaused)
			}
			if p.state.player.PlaybackSpeed != tc.wantSpeed {
				t.Fatalf("PlaybackSpeed = %v, want %v", p.state.player.PlaybackSpeed, tc.wantSpeed)
			}
		})
	}
}

func TestAsyncUnplayableExhaustionPropagatesReqToken(t *testing.T) {
	u1, u2 := makeTrackURI(1), makeTrackURI(2)

	for _, tc := range []struct {
		name          string
		repeatContext bool
		reqToken      int
	}{
		{name: "no_next_track_exhaustion", repeatContext: false, reqToken: 31415},
		{name: "repeat_cycle_exhaustion", repeatContext: true, reqToken: 27182},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRunHarness(t, []string{u1, u2})
			h.player.state.player.Options.RepeatingContext = tc.repeatContext
			if tc.repeatContext {
				h.player.rememberDeadTrack(u1)
			}
			s1, _ := newControllableTestStream(t, u1, 60_000)
			h.player.primaryStream = s1
			h.player.installedStream = s1
			if err := h.player.player.SetPrimaryStream(s1.Source, false, false); err != nil {
				t.Fatalf("seed primary: %v", err)
			}
			gen := h.player.player.StreamGen()
			h.player.outputOpMu.Lock()
			h.player.outputStream = s1
			h.player.outputStreamGen = gen
			h.player.outputOpMu.Unlock()
			h.player.activeStreamGen = gen
			h.player.setPlayerTransportState(true, false, false)

			h.player.newStreamFn = func(context.Context, golibrespot.SpotifyId, int64) (*player.Stream, error) {
				return nil, golibrespot.ErrMediaRestricted
			}
			h.player.putConnectStateFn = func(context.Context, connectPutJob) error { return nil }
			h.start(t)

			h.tuiCmdCh <- TUICommand{Kind: TUICommandSkipNext, ReqToken: tc.reqToken}

			term := waitForUpdate(t, h.updates, 2*time.Second, func(u *PlaybackStateUpdate) bool {
				return u.TerminalError && u.Error == "playback stopped: no playable tracks available"
			})
			if term.ReqToken != tc.reqToken {
				t.Fatalf("emitted TerminalError ReqToken = %d, want %d", term.ReqToken, tc.reqToken)
			}

			// Stop Run before reading owner-held terminal error state under -race.
			h.player.Close()
			if !h.player.terminalErrActive || h.player.terminalErrReqToken != tc.reqToken || h.player.terminalErr != "playback stopped: no playable tracks available" {
				t.Fatalf("retained terminal error state = (active=%t, token=%d, err=%q), want (true, %d, exhaustion)",
					h.player.terminalErrActive, h.player.terminalErrReqToken, h.player.terminalErr, tc.reqToken)
			}
		})
	}
}

func TestStaleOpGenPendingPageAdvanceResetsAdvanceInFlight(t *testing.T) {
	t.Run("fail_resets_when_no_active_load", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.opGen = 2
		p.advanceInFlight.Store(true)
		p.activeLoadCancel = nil

		p.failPendingPageAction(&pendingPageAction{kind: pageActionAdvance, opGen: 1}, errors.New("page fetch failed"))
		if p.advanceInFlight.Load() {
			t.Fatal("failPendingPageAction with stale opGen left advanceInFlight wedged true")
		}
	})

	t.Run("fail_preserves_when_active_load_exists", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.opGen = 2
		p.advanceInFlight.Store(true)
		p.activeLoadCancel = func() {}

		p.failPendingPageAction(&pendingPageAction{kind: pageActionAdvance, opGen: 1}, errors.New("page fetch failed"))
		if !p.advanceInFlight.Load() {
			t.Fatal("failPendingPageAction cleared advanceInFlight while a newer active load owned it")
		}
	})

	t.Run("resume_resets_when_no_active_load", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.opGen = 2
		p.advanceInFlight.Store(true)
		p.activeLoadCancel = nil

		p.resumePendingPageAction(&pendingPageAction{kind: pageActionAdvance, opGen: 1})
		if p.advanceInFlight.Load() {
			t.Fatal("resumePendingPageAction with stale opGen left advanceInFlight wedged true")
		}
	})

	t.Run("resume_preserves_when_active_load_exists", func(t *testing.T) {
		p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{makeTrackURI(1)})
		t.Cleanup(p.Close)
		p.opGen = 2
		p.advanceInFlight.Store(true)
		p.activeLoadCancel = func() {}

		p.resumePendingPageAction(&pendingPageAction{kind: pageActionAdvance, opGen: 1})
		if !p.advanceInFlight.Load() {
			t.Fatal("resumePendingPageAction cleared advanceInFlight while a newer active load owned it")
		}
	})
}
