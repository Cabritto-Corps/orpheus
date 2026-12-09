package librespot

import (
	"testing"

	"github.com/elxgy/go-librespot/spclient"
)

func TestSetCachedQueueMetaAndGetCachedQueueMeta(t *testing.T) {
	p := &AppPlayer{}

	p.setCachedQueueMeta("track-1", PlaybackStateQueueEntry{
		ID:         "track-1",
		Name:       "Track 1",
		Artist:     "Artist 1",
		DurationMS: 1234,
	})

	got := p.getCachedQueueMeta("track-1")
	if got == nil || got.Name != "Track 1" || got.Artist != "Artist 1" {
		t.Fatalf("expected cached entry, got %+v", got)
	}

	missing := p.getCachedQueueMeta("nonexistent")
	if missing != nil {
		t.Fatalf("expected nil for missing key, got %+v", missing)
	}
}

func TestResetQueueMetaForContextCreatesCache(t *testing.T) {
	p := &AppPlayer{}
	p.resetQueueMetaForContext()
	if p.queueMetaCache == nil {
		t.Fatal("expected cache to be created")
	}
}

func TestSeedAndMergeQueueMetaPreserveExistingFields(t *testing.T) {
	p := newTestAppPlayer()
	prod := testQueueProdInfo(t)
	p.prodInfo = &prod

	const id = "7GhIk7Il098yCjg4BQjzvb"
	const uri = "spotify:track:" + id
	p.seedQueueMeta([]PlaybackStateQueueEntry{{
		ID:         uri,
		Name:       "Seeded Name",
		Artist:     "Seeded Artist",
		AlbumID:    "alb-1",
		ArtistID:   "art-1",
		DurationMS: 180000,
		ImageURL:   "https://i.scdn.co/image/seeded",
	}})

	// A partial seed must preserve existing Artist, AlbumID, ArtistID, DurationMS, and ImageURL.
	p.seedQueueMeta([]PlaybackStateQueueEntry{{
		ID:   id,
		Name: "Updated Name",
	}})
	got := p.getCachedQueueMeta(id)
	if got == nil || got.Name != "Updated Name" || got.Artist != "Seeded Artist" ||
		got.AlbumID != "alb-1" || got.ArtistID != "art-1" || got.DurationMS != 180000 ||
		got.ImageURL != "https://i.scdn.co/image/seeded" {
		t.Fatalf("partial seed dropped existing metadata: %+v", got)
	}

	// Batch resolution without AlbumCoverFileId (and with no AlbumID/ArtistID) must preserve cached fields.
	if p.mergeQueueBatchResult(map[string]spclient.ResolvedEntry{
		uri: {Name: "Updated Name", Artist: "", DurationMS: 0},
	}) {
		t.Fatal("batch merge preserving existing name and cover must report unchanged")
	}
	got = p.getCachedQueueMeta(id)
	if got == nil || got.Artist != "Seeded Artist" || got.AlbumID != "alb-1" || got.ArtistID != "art-1" ||
		got.DurationMS != 180000 || got.ImageURL != "https://i.scdn.co/image/seeded" {
		t.Fatalf("batch merge clobbered cached fields: %+v", got)
	}

	// A newer non-empty cover updates ImageURL while preserving AlbumID and ArtistID.
	if !p.mergeQueueBatchResult(map[string]spclient.ResolvedEntry{
		uri: {Name: "Updated Name", Artist: "Batch Artist", DurationMS: 185000, AlbumCoverFileId: []byte{0xab}},
	}) {
		t.Fatal("new cover image must report changed")
	}
	got = p.getCachedQueueMeta(id)
	if got == nil || got.Artist != "Batch Artist" || got.AlbumID != "alb-1" || got.ArtistID != "art-1" ||
		got.DurationMS != 185000 || got.ImageURL != "https://i.scdn.co/image/ab" {
		t.Fatalf("batch cover update lost AlbumID/ArtistID or failed to update fields: %+v", got)
	}

	// Explicit non-empty seed fields override previous values.
	p.seedQueueMeta([]PlaybackStateQueueEntry{{
		ID:       id,
		Name:     "Updated Name",
		AlbumID:  "alb-2",
		ArtistID: "art-2",
		ImageURL: "https://i.scdn.co/image/override",
	}})
	got = p.getCachedQueueMeta(id)
	if got == nil || got.AlbumID != "alb-2" || got.ArtistID != "art-2" || got.ImageURL != "https://i.scdn.co/image/override" {
		t.Fatalf("explicit seed override failed: %+v", got)
	}
}
