package tests

import (
	"context"
	"testing"

	golibrespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/tracks"
)

func newIntegrationTrackList(t *testing.T, uris []string) *tracks.List {
	t.Helper()
	ctxTracks := make([]*connectpb.ContextTrack, 0, len(uris))
	for _, uri := range uris {
		ctxTracks = append(ctxTracks, &connectpb.ContextTrack{Uri: uri})
	}
	tl, err := tracks.NewTrackListFromContext(context.Background(), &golibrespot.NullLogger{}, nil, &connectpb.Context{
		Uri:   "spotify:playlist:integration-test",
		Pages: []*connectpb.ContextPage{{Tracks: ctxTracks}},
	}, 0)
	if err != nil {
		t.Fatalf("new track list: %v", err)
	}
	if !tl.GoStart(context.Background()) {
		t.Fatal("expected GoStart to select track 0")
	}
	return tl
}

func TestShuffleStartPosAdvancesWithPlayback(t *testing.T) {
	uris := []string{
		"spotify:track:1111111111111111111111",
		"spotify:track:2222222222222222222222",
		"spotify:track:3333333333333333333333",
		"spotify:track:4444444444444444444444",
	}
	tl := newIntegrationTrackList(t, uris)
	if got := tl.ShuffleStartPos(); got != 0 {
		t.Fatalf("unshuffled ShuffleStartPos = %d, want 0", got)
	}
	if !tl.GoNext(context.Background()) {
		t.Fatal("expected GoNext to advance to track 1")
	}
	if err := tl.ToggleShuffle(context.Background(), true); err != nil {
		t.Fatalf("ToggleShuffle(true): %v", err)
	}
	if got := tl.ShuffleStartPos(); got != 1 {
		t.Fatalf("shuffled ShuffleStartPos after 1 advance = %d, want 1", got)
	}
	if cur := tl.CurrentTrack(); cur == nil || cur.Uri != uris[1] {
		t.Fatalf("shuffle must preserve current track %s, got %+v", uris[1], cur)
	}
}

func TestUpcomingTracksAndUpcomingQueuePreserveManualEntries(t *testing.T) {
	uris := []string{
		"spotify:track:1111111111111111111111",
		"spotify:track:2222222222222222222222",
		"spotify:track:3333333333333333333333",
	}
	q1 := "spotify:track:9999999999999999999991"
	q2 := "spotify:track:9999999999999999999992"

	tl := newIntegrationTrackList(t, uris)
	tl.AddToQueue(&connectpb.ContextTrack{Uri: q1, Uid: "q1"})
	tl.AddToQueue(&connectpb.ContextTrack{Uri: q2, Uid: "q2"})

	upcoming := tl.UpcomingTracks(context.Background(), 10)
	if len(upcoming) != 4 {
		t.Fatalf("expected 4 upcoming tracks (2 queued + 2 context), got %d", len(upcoming))
	}
	if upcoming[0].Uri != q1 || upcoming[1].Uri != q2 || upcoming[2].Uri != uris[1] || upcoming[3].Uri != uris[2] {
		t.Fatalf("unexpected upcoming order: %+v", upcoming)
	}

	// Advancing onto q1 leaves only q2 in UpcomingQueue().
	if !tl.GoNext(context.Background()) {
		t.Fatal("expected GoNext onto queued track q1")
	}
	if cur := tl.CurrentTrack(); cur == nil || cur.Uri != q1 {
		t.Fatalf("expected current track %s, got %+v", q1, cur)
	}
	carry := tl.UpcomingQueue()
	if len(carry) != 1 || carry[0].Uri != q2 {
		t.Fatalf("expected UpcomingQueue=[%s], got %+v", q2, carry)
	}
}

func TestNormalizeSpotifyIdRoundTrip(t *testing.T) {
	uri := "spotify:track:7GhIk7Il098yCjg4BQjzvb"
	id := golibrespot.NormalizeSpotifyId(uri)
	if id != "7GhIk7Il098yCjg4BQjzvb" {
		t.Fatalf("expected base62 id, got %s", id)
	}

	plain := golibrespot.NormalizeSpotifyId("7GhIk7Il098yCjg4BQjzvb")
	if plain != "7GhIk7Il098yCjg4BQjzvb" {
		t.Fatalf("expected plain id unchanged, got %s", plain)
	}
}

func TestSpotifyIdTypeConstants(t *testing.T) {
	if golibrespot.SpotifyIdTypeTrack == golibrespot.SpotifyIdTypeEpisode ||
		golibrespot.SpotifyIdTypeTrack == golibrespot.SpotifyIdTypePlaylist {
		t.Fatal("SpotifyIdType constants must be distinct")
	}
}

func TestMaxStateVolumeConstant(t *testing.T) {
	if golibrespot.MaxStateVolume == 0 {
		t.Fatal("MaxStateVolume should be non-zero")
	}
	if golibrespot.MaxStateVolume != 65535 {
		t.Fatalf("expected 65535, got %d", golibrespot.MaxStateVolume)
	}
}
