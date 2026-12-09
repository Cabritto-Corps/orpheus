package librespot

import (
	"context"
	"testing"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/player"
)

func mustID(uri string) golibrespot.SpotifyId {
	id, err := golibrespot.SpotifyIdFromUri(uri)
	if err != nil {
		panic(err)
	}
	return *id
}

func newTestAppPlayer() *AppPlayer {
	return &AppPlayer{transitionCache: newTransitionCache()}
}

func TestPutAndHasTransitionCachedStream(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	stream := &player.Stream{}

	if !p.putTransitionCachedStream(id, stream) {
		t.Fatal("expected put to succeed")
	}
	if !p.hasTransitionCachedStream(id) {
		t.Fatal("expected has to return true")
	}
}

func TestPutDuplicateReturnsFalse(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	p.putTransitionCachedStream(id, &player.Stream{})

	if p.putTransitionCachedStream(id, &player.Stream{}) {
		t.Fatal("expected duplicate put to return false")
	}
}

func TestPutNilStreamReturnsFalse(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	if p.putTransitionCachedStream(id, nil) {
		t.Fatal("expected put nil to return false")
	}
}

func TestTakeRemovesAndReturns(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	stream := &player.Stream{}
	p.putTransitionCachedStream(id, stream)

	taken := p.takeTransitionCachedStream(id)
	if taken != stream {
		t.Fatal("expected same stream")
	}
	if p.hasTransitionCachedStream(id) {
		t.Fatal("expected stream to be removed after take")
	}
}

func TestTakeNonexistentReturnsNil(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	if p.takeTransitionCachedStream(id) != nil {
		t.Fatal("expected nil for nonexistent")
	}
}

func TestEvictionRespectsCacheSize(t *testing.T) {
	p := newTestAppPlayer()

	ids := []string{
		"spotify:track:7GhIk7Il098yCjg4BQjzvb",
		"spotify:track:2WfaOiMkCvy7F5fcp2zZ8L",
		"spotify:track:4cOdK2wGLETKBW3PvgPWqT",
		"spotify:track:6rqhFgbbKwnb9MLmUQDhG6",
		"spotify:track:3n3Ppam7vgaVa1iaRUc9Lp",
	}

	for _, uri := range ids {
		p.putTransitionCachedStream(mustID(uri), &player.Stream{})
	}

	for _, uri := range ids {
		if !p.hasTransitionCachedStream(mustID(uri)) {
			t.Fatalf("expected %s to remain cached (under cap)", uri)
		}
	}

	var gid [16]byte
	for i := range transitionStreamCacheMax + 1 {
		gid[0] = byte(i + 1)
		gid[1] = byte(i >> 8)
		sid := golibrespot.SpotifyIdFromGid(golibrespot.SpotifyIdTypeTrack, gid[:])
		p.putTransitionCachedStream(sid, &player.Stream{})
	}

	firstURI := ids[0]
	if p.hasTransitionCachedStream(mustID(firstURI)) {
		t.Fatalf("expected %s to be evicted after filling past cap", firstURI)
	}
}

func TestClearTransitionStreamCache(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	p.putTransitionCachedStream(id, &player.Stream{})

	p.clearTransitionStreamCache()
	if p.hasTransitionCachedStream(id) {
		t.Fatal("expected cache to be empty after clear")
	}
}

func TestClearTransitionStreamCacheAlsoClearsPending(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	p.markPrefetchPending(id, 1)

	p.clearTransitionStreamCache()
	if p.hasPrefetchPending(id) {
		t.Fatal("expected clear to also reset prefetch pending set")
	}
}

func TestBumpPrefetchGeneration(t *testing.T) {
	p := newTestAppPlayer()
	g1 := p.bumpPrefetchGeneration()
	g2 := p.bumpPrefetchGeneration()
	if g2 <= g1 {
		t.Fatalf("expected generation to increase, got %d -> %d", g1, g2)
	}
}

func TestBumpPrefetchGenerationResetsPending(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	p.markPrefetchPending(id, 1)

	p.bumpPrefetchGeneration()
	if p.hasPrefetchPending(id) {
		t.Fatal("expected bump to reset prefetch pending set")
	}
}

func TestMarkAndHasPrefetchPending(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")

	if !p.markPrefetchPending(id, 1) {
		t.Fatal("expected first mark to succeed")
	}
	if !p.hasPrefetchPending(id) {
		t.Fatal("expected has to return true")
	}
	if p.markPrefetchPending(id, 1) {
		t.Fatal("expected duplicate mark to return false")
	}
}

func TestClearPrefetchPending(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	p.markPrefetchPending(id, 1)

	p.clearPrefetchPending(id, 1)
	if p.hasPrefetchPending(id) {
		t.Fatal("expected pending to be cleared")
	}
}

func TestClearPrefetchPendingStaleGenerationKeepsMark(t *testing.T) {
	p := newTestAppPlayer()
	id := mustID("spotify:track:7GhIk7Il098yCjg4BQjzvb")
	p.markPrefetchPending(id, 2)

	p.clearPrefetchPending(id, 1)
	if !p.hasPrefetchPending(id) {
		t.Fatal("a stale result must not clear a newer pending mark")
	}
	p.clearPrefetchPending(id, 2)
	if p.hasPrefetchPending(id) {
		t.Fatal("expected pending to be cleared by the matching generation")
	}
}

func TestCachePromotionPreservesStagedAtTTL(t *testing.T) {
	u1, u2 := makeTrackURI(21), makeTrackURI(22)
	pl := newPipeBackedPlayer(t)
	p, _ := newSkipTestPlayer(t, pl, []string{u1, u2})
	p.prefetchJobs = make(chan prefetchJob, 4)

	id1 := mustID(u1)
	id2 := mustID(u2)
	s1, _ := newSkipTestStream(t, u1, 60_000)
	s2, src2 := newSkipTestStream(t, u2, 60_000)
	s1.RequestedId = id1
	s2.RequestedId = id2

	if !p.state.tracks.GoStart(context.Background()) {
		t.Fatal("expected GoStart to select u1")
	}
	p.syncPlayerTrackState(p.state.tracks, nil)
	p.primaryStream = s1

	origStagedAt := time.Now().Add(-10 * time.Minute)
	if !p.putTransitionCachedStreamAt(id2, s2, origStagedAt) {
		t.Fatal("expected s2 to enter transitionCache")
	}

	// Simulate an in-flight outputSecondary blocking initial promotion, then clearing.
	blocker, _ := newSkipTestStream(t, u1, 60_000)
	p.outputOpMu.Lock()
	p.outputSecondary = blocker
	p.outputOpMu.Unlock()

	if p.stageSecondaryStreamAt(s2, origStagedAt) {
		t.Fatal("expected stageSecondaryStreamAt to fail while outputSecondary is occupied")
	}
	if p.secondaryStream != nil || !p.secondaryStreamStagedAt.IsZero() {
		t.Fatalf("failed stageSecondaryStreamAt must not mutate owner secondary state: stream=%v stagedAt=%v", p.secondaryStream, p.secondaryStreamStagedAt)
	}

	p.outputOpMu.Lock()
	p.outputSecondary = nil
	p.outputOpMu.Unlock()

	// Promoting from transitionCache via prefetchNext must preserve origStagedAt.
	p.prefetchNext(context.Background())
	if p.secondaryStream != s2 {
		t.Fatalf("expected s2 to be promoted from transitionCache, got %v", p.secondaryStream)
	}
	if !p.secondaryStreamStagedAt.Equal(origStagedAt) {
		t.Fatalf("secondaryStreamStagedAt = %v, want preserved %v", p.secondaryStreamStagedAt, origStagedAt)
	}
	if src2.isClosed() {
		t.Fatal("promoted cached stream must remain open")
	}
}
