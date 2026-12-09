package librespot

import (
	"context"
	"strings"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	connectpb "github.com/elxgy/go-librespot/proto/spotify/connectstate"
	"github.com/elxgy/go-librespot/spclient"

	"orpheus/internal/cache"
)

func queueMetaImageURL(p *AppPlayer, coverFileId []byte) string {
	prod := p.prodInfoSnapshot()
	if prod == nil || len(coverFileId) == 0 {
		return ""
	}
	if u := prod.ImageUrl(coverFileId); u != nil {
		return *u
	}
	return ""
}

func (p *AppPlayer) getCachedQueueMeta(id string) *PlaybackStateQueueEntry {
	p.queueMetaMu.RLock()
	defer p.queueMetaMu.RUnlock()
	if p.queueMetaCache == nil {
		return nil
	}
	if e, ok := p.queueMetaCache.Peek(id); ok {
		return &e
	}
	return nil
}

func (p *AppPlayer) setCachedQueueMeta(id string, e PlaybackStateQueueEntry) {
	p.queueMetaMu.Lock()
	defer p.queueMetaMu.Unlock()
	if p.queueMetaCache == nil {
		p.queueMetaCache = cache.NewLRU[string, PlaybackStateQueueEntry](8192)
	}
	p.queueMetaCache.Set(id, e)
}

func (p *AppPlayer) resetQueueMetaForContext() {
	p.queueMetaMu.Lock()
	defer p.queueMetaMu.Unlock()
	if p.queueMetaCache == nil {
		p.queueMetaCache = cache.NewLRU[string, PlaybackStateQueueEntry](8192)
	}
	p.queueMetaPending.Store(true)
	p.queueMetaRetriesLeft.Store(int32(queueMetaRetryBudget))
}

func mergeCachedQueueEntry(e PlaybackStateQueueEntry, prev *PlaybackStateQueueEntry) PlaybackStateQueueEntry {
	if prev != nil {
		if e.Name == "" {
			e.Name = prev.Name
		}
		if (e.Artist == "" || e.Artist == "-") && prev.Artist != "" && prev.Artist != "-" {
			e.Artist = prev.Artist
		}
		if e.AlbumID == "" {
			e.AlbumID = prev.AlbumID
		}
		if e.ArtistID == "" {
			e.ArtistID = prev.ArtistID
		}
		if e.ImageURL == "" {
			e.ImageURL = prev.ImageURL
		}
		if e.DurationMS <= 0 && prev.DurationMS > 0 {
			e.DurationMS = prev.DurationMS
		}
	}
	if e.Artist == "" {
		e.Artist = "-"
	}
	return e
}

func (p *AppPlayer) mergeAndStoreQueueMeta(id string, e PlaybackStateQueueEntry) (prev *PlaybackStateQueueEntry, merged PlaybackStateQueueEntry) {
	p.queueMetaMu.Lock()
	defer p.queueMetaMu.Unlock()
	if p.queueMetaCache == nil {
		p.queueMetaCache = cache.NewLRU[string, PlaybackStateQueueEntry](8192)
	}
	if existing, ok := p.queueMetaCache.Peek(id); ok {
		prevCopy := existing
		prev = &prevCopy
	}
	merged = mergeCachedQueueEntry(e, prev)
	p.queueMetaCache.Set(id, merged)
	return prev, merged
}

func (p *AppPlayer) seedQueueMeta(seeds []PlaybackStateQueueEntry) {
	for _, e := range seeds {
		id := golibrespot.NormalizeSpotifyId(e.ID)
		if id == "" || strings.TrimSpace(e.Name) == "" {
			continue
		}
		e.ID = id
		p.mergeAndStoreQueueMeta(id, e)
	}
}

const (
	headImageWindow       = 8
	queueImageSweepWindow = 128
	queueMetaBatchChunk   = 100
)

// Callers pass an already-read slice: tracks.List must never be touched off the Run goroutine.
func headImageURIs(upcoming []*connectpb.ProvidedTrack, missing func(id string) bool, n int) []string {
	if n <= 0 {
		return nil
	}
	var out []string
	for _, t := range upcoming {
		if len(out) >= n {
			break
		}
		if t == nil {
			continue
		}
		id := golibrespot.NormalizeSpotifyId(t.Uri)
		if id == "" || !missing(id) {
			continue
		}
		out = append(out, t.Uri)
	}
	return out
}

func (p *AppPlayer) queueHeadImageMissing(id string) bool {
	e := p.getCachedQueueMeta(id)
	return e == nil || strings.TrimSpace(e.ImageURL) == ""
}

func (p *AppPlayer) resolveContextQueueMetadata(ctx context.Context, all []*connectpb.ProvidedTrack, headURIs []string, currentURI string) {
	if len(all) == 0 && len(headURIs) == 0 {
		return
	}

	all = orderUpcomingFirst(all, currentURI)
	seen := make(map[string]struct{}, len(all))
	toResolve := make([]string, 0, len(all))
	changed := false
	for _, t := range all {
		if t == nil {
			continue
		}
		id := golibrespot.NormalizeSpotifyId(t.Uri)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		if p.getCachedQueueMeta(id) != nil {
			continue
		}
		e := PlaybackStateQueueEntry{ID: id}
		if t.Metadata != nil {
			e.Name = metadataValue(t.Metadata, "title", "name", "track_name", "entity_name", "track_title")
			e.Artist = metadataValue(t.Metadata, "artist_name", "artist", "artists", "show_name", "album_artist_name")
			e.DurationMS = metadataDurationMS(t.Metadata)
		}
		if e.Name != "" {
			if e.Artist == "" {
				e.Artist = "-"
			}
			p.setCachedQueueMeta(id, e)
			changed = true
			continue
		}
		toResolve = append(toResolve, t.Uri)
	}

	// Named head entries never enter the batch above, so the prefetch would never see their
	// covers; union them. Membership traces toResolve, not seen (seen holds cached never-queued ids).
	queued := make(map[string]struct{}, len(toResolve)+len(headURIs))
	for _, uri := range toResolve {
		queued[golibrespot.NormalizeSpotifyId(uri)] = struct{}{}
	}
	for _, uri := range headURIs {
		id := golibrespot.NormalizeSpotifyId(uri)
		if id == "" {
			continue
		}
		if _, exists := queued[id]; exists {
			continue
		}
		queued[id] = struct{}{}
		if !p.queueHeadImageMissing(id) {
			continue
		}
		toResolve = append(toResolve, uri)
	}

	if changed {
		p.queueMetaPending.Store(false)
		p.signalQueueMetaUpdated()
	}
	p.resolveQueueMetadataBatch(ctx, toResolve)
}

func orderUpcomingFirst(all []*connectpb.ProvidedTrack, currentURI string) []*connectpb.ProvidedTrack {
	id := golibrespot.NormalizeSpotifyId(currentURI)
	if id == "" {
		return all
	}
	for i, t := range all {
		if t == nil {
			continue
		}
		if golibrespot.NormalizeSpotifyId(t.Uri) == id {
			return append(all[i+1:], all[:i+1]...)
		}
	}
	return all
}

func (p *AppPlayer) resolveQueueMetadataBatch(ctx context.Context, uris []string) bool {
	if len(uris) == 0 {
		return false
	}
	if p.metaBatchFetch == nil && (p.sess == nil || p.sess.Spclient() == nil) {
		return false
	}
	changed := false
	var failed []string
	for start := 0; start < len(uris); start += queueMetaBatchChunk {
		if ctx.Err() != nil {
			failed = append(failed, uris[start:]...)
			break
		}
		end := min(start+queueMetaBatchChunk, len(uris))
		chunkCtx, cancel := context.WithTimeout(ctx, metadataBatchTimeout)
		ok := p.resolveQueueMetadataChunk(chunkCtx, uris[start:end])
		cancel()
		if !ok {
			failed = append(failed, uris[start:end]...)
			continue
		}
		changed = true
		p.queueMetaPending.Store(false)
		p.signalQueueMetaUpdated()
	}
	if len(failed) > 0 {
		p.scheduleQueueMetaRetry(failed)
	} else if p.runtime != nil {
		p.runtime.Log.WithField("tracks", len(uris)).Debug("queue metadata batch resolved")
	}
	return changed
}

func (p *AppPlayer) scheduleQueueMetaRetry(uris []string) {
	if p == nil || len(uris) == 0 || p.ownerContext().Err() != nil {
		return
	}
	if !p.queueMetaRetryArmed.CompareAndSwap(false, true) {
		return
	}
	if p.queueMetaRetriesLeft.Load() <= 0 {
		p.queueMetaRetryArmed.Store(false)
		if p.queueMetaPending.CompareAndSwap(true, false) {
			p.signalQueueMetaUpdated()
		}
		return
	}
	p.queueMetaRetriesLeft.Add(-1)
	delay := queueMetaRetryDelay
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-p.ownerContext().Done():
			p.queueMetaRetryArmed.Store(false)
			return
		}
		p.queueMetaRetryArmed.Store(false)
		metaCtx, cancel := context.WithTimeout(p.ownerContext(), metadataBatchTimeout)
		defer cancel()
		p.resolveQueueMetadataBatch(metaCtx, uris)
	}()
}

func (p *AppPlayer) resolveQueueMetadataChunk(ctx context.Context, uris []string) bool {
	if len(uris) == 0 {
		return false
	}
	fetch := p.metaBatchFetch
	if fetch == nil {
		if p.sess == nil || p.sess.Spclient() == nil {
			return false
		}
		fetch = func(ctx context.Context, uris []string) (map[string]spclient.ResolvedEntry, error) {
			return p.sess.Spclient().ResolveTrackOrEpisodeMetadataBatch(ctx, uris)
		}
	}
	batch, err := fetch(ctx, uris)
	if err != nil {
		if ctx.Err() == nil && p.runtime != nil {
			p.runtime.Log.WithError(err).Warn("batch metadata resolution failed")
		}
		return false
	}
	if p.runtime != nil {
		p.runtime.Log.WithField("resolved", len(batch)).WithField("requested", len(uris)).Debug("metadata chunk resolved")
	}
	return p.mergeQueueBatchResult(batch)
}

// Reports changed only when an entry is new or gained a name or cover image, so unchanged
// re-resolves cannot re-arm the delivery signal (a persistently unresolvable head would loop).
func (p *AppPlayer) mergeQueueBatchResult(batch map[string]spclient.ResolvedEntry) (changed bool) {
	for uri, entry := range batch {
		id := golibrespot.NormalizeSpotifyId(uri)
		if id == "" {
			continue
		}
		e := PlaybackStateQueueEntry{
			ID:         id,
			Name:       entry.Name,
			Artist:     entry.Artist,
			DurationMS: entry.DurationMS,
			ImageURL:   queueMetaImageURL(p, entry.AlbumCoverFileId),
		}
		prev, merged := p.mergeAndStoreQueueMeta(id, e)
		if prev == nil || prev.Name != merged.Name || prev.ImageURL != merged.ImageURL {
			changed = true
		}
	}
	return changed
}

// Skips the head window outright — the head warm owns it; refetching it here would double every batch.
func (p *AppPlayer) maybeSweepQueueImages() {
	if p == nil || p.state == nil || p.state.tracks == nil {
		return
	}
	if !p.queueSweepWarmInFlight.CompareAndSwap(false, true) {
		return
	}
	upcoming := p.state.tracks.UpcomingTracksLoaded(headImageWindow + queueImageSweepWindow)
	if len(upcoming) > headImageWindow {
		upcoming = upcoming[headImageWindow:]
	} else {
		upcoming = nil
	}
	uris := headImageURIs(upcoming, p.queueHeadImageMissing, queueImageSweepWindow)
	if len(uris) == 0 {
		p.queueSweepWarmInFlight.Store(false)
		return
	}
	go func() {
		defer p.queueSweepWarmInFlight.Store(false)
		metaCtx, metaCancel := context.WithTimeout(p.ownerContext(), metadataSweepTimeout)
		defer metaCancel()
		p.resolveQueueMetadataBatch(metaCtx, uris)
	}()
}

// Run-side cheap cache check, then one collapsing background batch; the single funnel for track loads.
func (p *AppPlayer) maybeWarmQueueHeadImages() {
	if p == nil || p.state == nil || p.state.tracks == nil {
		return
	}
	if !p.queueHeadWarmInFlight.CompareAndSwap(false, true) {
		return
	}
	uris := headImageURIs(p.state.tracks.UpcomingTracksLoaded(headImageWindow), p.queueHeadImageMissing, headImageWindow)
	if len(uris) == 0 {
		p.queueHeadWarmInFlight.Store(false)
		return
	}
	go func() {
		defer p.queueHeadWarmInFlight.Store(false)
		metaCtx, metaCancel := context.WithTimeout(p.ownerContext(), metadataSweepTimeout)
		defer metaCancel()
		p.resolveQueueMetadataBatch(metaCtx, uris)
	}()
}

// Cap-1 non-blocking signal: overlapping batches coalesce into one delivery; nil channel (tests) skips.
func (p *AppPlayer) signalQueueMetaUpdated() {
	if p == nil {
		return
	}
	select {
	case p.queueMetaUpdated <- struct{}{}:
	default:
	}
}

// Delivers a completed batch: re-emit so the TUI prefetch sees new covers, then re-warm heads it
// didn't cover — mid-flight skips leave new heads no other trigger would warm.
func (p *AppPlayer) handleQueueMetaUpdated() {
	if p == nil || p.state == nil || p.state.tracks == nil {
		return
	}
	p.emitPlaybackState()
	p.maybeWarmQueueHeadImages()
	p.maybeSweepQueueImages()
}
