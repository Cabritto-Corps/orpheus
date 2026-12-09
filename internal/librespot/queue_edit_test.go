package librespot

import (
	"context"
	"testing"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	devicespb "github.com/elxgy/go-librespot/proto/spotify/connectstate/devices"
	"github.com/elxgy/go-librespot/tracks"
)

func newQueueEditTestPlayer(t *testing.T, queueUris []string) *AppPlayer {
	t.Helper()

	spotCtx := &connectpb.Context{
		Uri: "spotify:playlist:test",
		Pages: []*connectpb.ContextPage{
			{Tracks: []*connectpb.ContextTrack{{Uri: "spotify:track:0000000000000000000000"}}},
		},
	}
	tl, err := tracks.NewTrackListFromContext(context.Background(), &golibrespot.NullLogger{}, nil, spotCtx, 0)
	if err != nil {
		t.Fatalf("failed building track list: %v", err)
	}
	for _, uri := range queueUris {
		tl.AddToQueue(&connectpb.ContextTrack{Uri: uri})
	}

	runtime := &Runtime{
		Log:             noopLogger{},
		PlaybackStateCh: make(chan *PlaybackStateUpdate, 8),
	}
	p := &AppPlayer{
		runtime:           runtime,
		connectStateTimer: time.NewTimer(time.Hour),
		prefetchTimer:     time.NewTimer(time.Hour),
	}
	p.runtime.Cfg = DefaultConfig()
	p.state = &State{
		device: golibrespot.DefaultDeviceInfo(golibrespot.DeviceInfoOpts{
			DeviceName:  "test",
			DeviceType:  devicespb.DeviceType_COMPUTER,
			ClientId:    golibrespot.ClientIdHex,
			VolumeSteps: p.runtime.Cfg.VolumeSteps,
		}),
		player: golibrespot.NewPlayerState(),
	}
	p.state.tracks = tl
	return p
}

func visibleIDs(p *AppPlayer) []string {
	var out []string
	for _, tr := range p.state.tracks.UpcomingTracksLoaded(64) {
		out = append(out, tr.Uri)
	}
	return out
}

func TestQueueRemoveCommand(t *testing.T) {
	p := newQueueEditTestPlayer(t, []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222", "spotify:track:3333333333333333333333"})

	handled, err := p.handleTUIPlaybackCommand(context.Background(), TUICommand{Kind: TUICommandQueueRemove, QueueIndex: 1})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	ids := visibleIDs(p)
	if len(ids) != 2 || ids[1] != "spotify:track:3333333333333333333333" {
		t.Fatalf("after remove, queue = %v", ids)
	}
}

func TestQueueRemoveOutOfRangeSurfacesError(t *testing.T) {
	p := newQueueEditTestPlayer(t, []string{"spotify:track:1111111111111111111111"})
	ch := make(chan *PlaybackStateUpdate, 8)
	p.runtime.PlaybackStateCh = ch

	if _, err := p.handleTUIPlaybackCommand(context.Background(), TUICommand{Kind: TUICommandQueueRemove, QueueIndex: 5}); err == nil {
		t.Fatal("expected an error for out-of-range remove")
	}
	if ids := visibleIDs(p); len(ids) != 1 {
		t.Fatalf("out-of-range remove must not mutate, queue = %v", ids)
	}
	select {
	case u := <-ch:
		if u.Error == "" {
			t.Fatal("expected an Error push for out-of-range remove")
		}
	default:
		t.Fatal("expected an Error push on the playback channel")
	}
}

func TestQueueReorderCommand(t *testing.T) {
	p := newQueueEditTestPlayer(t, []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222", "spotify:track:3333333333333333333333"})

	if _, err := p.handleTUIPlaybackCommand(context.Background(), TUICommand{Kind: TUICommandQueueReorder, QueueIndex: 2, QueueTargetIndex: 0}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ids := visibleIDs(p)
	if ids[0] != "spotify:track:3333333333333333333333" || ids[2] != "spotify:track:2222222222222222222222" {
		t.Fatalf("after reorder queue = %v", ids)
	}
}

func newContextEditTestPlayer(t *testing.T, uris []string) *AppPlayer {
	t.Helper()
	var page []*connectpb.ContextTrack
	for _, uri := range uris {
		page = append(page, &connectpb.ContextTrack{Uri: uri})
	}
	spotCtx := &connectpb.Context{
		Uri:   "spotify:playlist:test",
		Pages: []*connectpb.ContextPage{{Tracks: page}},
	}
	tl, err := tracks.NewTrackListFromContext(context.Background(), &golibrespot.NullLogger{}, nil, spotCtx, 0)
	if err != nil {
		t.Fatalf("failed building track list: %v", err)
	}
	if err := tl.Seek(context.Background(), func(track *connectpb.ContextTrack) bool { return track.Uri == uris[0] }); err != nil {
		t.Fatalf("seek failed: %v", err)
	}

	runtime := &Runtime{
		Log:             noopLogger{},
		PlaybackStateCh: make(chan *PlaybackStateUpdate, 8),
	}
	p := &AppPlayer{
		runtime:           runtime,
		connectStateTimer: time.NewTimer(time.Hour),
		prefetchTimer:     time.NewTimer(time.Hour),
	}
	p.runtime.Cfg = DefaultConfig()
	p.state = &State{
		device: golibrespot.DefaultDeviceInfo(golibrespot.DeviceInfoOpts{
			DeviceName:  "test",
			DeviceType:  devicespb.DeviceType_COMPUTER,
			ClientId:    golibrespot.ClientIdHex,
			VolumeSteps: p.runtime.Cfg.VolumeSteps,
		}),
		player: golibrespot.NewPlayerState(),
	}
	p.state.tracks = tl
	return p
}

func TestQueueReorderContextCommand(t *testing.T) {
	p := newContextEditTestPlayer(t, []string{"spotify:track:0000000000000000000000", "spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222", "spotify:track:3333333333333333333333"})

	if _, err := p.handleTUIPlaybackCommand(context.Background(), TUICommand{Kind: TUICommandQueueReorder, QueueIndex: 0, QueueTargetIndex: 2}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ids := visibleIDs(p)
	want := []string{"spotify:track:2222222222222222222222", "spotify:track:3333333333333333333333", "spotify:track:1111111111111111111111"}
	if len(ids) != len(want) {
		t.Fatalf("after reorder queue = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("after reorder queue = %v, want %v", ids, want)
		}
	}
}

func TestQueueRemoveContextCommand(t *testing.T) {
	p := newContextEditTestPlayer(t, []string{"spotify:track:0000000000000000000000", "spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222"})

	if _, err := p.handleTUIPlaybackCommand(context.Background(), TUICommand{Kind: TUICommandQueueRemove, QueueIndex: 1}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ids := visibleIDs(p)
	if len(ids) != 1 || ids[0] != "spotify:track:1111111111111111111111" {
		t.Fatalf("after remove queue = %v", ids)
	}
}

func TestQueueRemoveNilState(t *testing.T) {
	p := &AppPlayer{runtime: &Runtime{Log: noopLogger{}}}
	if _, err := p.handleTUIPlaybackCommand(context.Background(), TUICommand{Kind: TUICommandQueueRemove}); err == nil {
		t.Fatal("expected an error with no queue loaded")
	}
}

func TestQueueJumpCommandPromotesTarget(t *testing.T) {
	p := newQueueEditTestPlayer(t, []string{"spotify:track:1111111111111111111111", "spotify:track:2222222222222222222222"})
	// The full load path needs a live player; assert the promotion and state-sync side.
	p.player = nil

	if _, err := p.handleTUIPlaybackCommand(context.Background(), TUICommand{Kind: TUICommandQueueJump, QueueIndex: 1}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.state.player.Track == nil || p.state.player.Track.Uri != "spotify:track:2222222222222222222222" {
		t.Fatalf("jump must promote the target to current track, got %v", p.state.player.Track)
	}
	if ids := visibleIDs(p); len(ids) != 0 {
		t.Fatalf("promoted entry must leave the up-next view, got %v", ids)
	}
}

func TestQueueAddAndClearNilReceiverDoNotPanic(t *testing.T) {
	var p *AppPlayer
	for _, uri := range []string{"", "spotify:album:1111111111111111111111", "spotify:track:1111111111111111111111"} {
		if err := p.queueAdd(TUICommand{URI: uri}); err == nil {
			t.Fatalf("nil queueAdd(%q) expected error", uri)
		}
	}
	if err := p.queueClear(TUICommand{}); err == nil {
		t.Fatal("nil queueClear expected error")
	}
}

func TestSetQueueClearsStaleSecondaryStream(t *testing.T) {
	u1, u2, q1 := makeTrackURI(1), makeTrackURI(2), makeTrackURI(91)
	p, _ := newSkipTestPlayer(t, newPipeBackedPlayer(t), []string{u1, u2})
	staleU2, staleSrc := newSkipTestStream(t, u2, 60_000)
	p.stageSecondaryStream(staleU2)

	p.setQueue(context.Background(), nil, []*connectpb.ContextTrack{{
		Uri:      q1,
		Uid:      "q1",
		Metadata: map[string]string{"is_queued": "true"},
	}})

	p.outputOpMu.Lock()
	sec := p.outputSecondary
	p.outputOpMu.Unlock()
	if p.secondaryStream != nil || sec != nil {
		t.Fatalf("setQueue left stale secondaryStream/outputSecondary installed (%v / %v)", p.secondaryStream != nil, sec != nil)
	}
	waitClosed(t, staleSrc)
}
