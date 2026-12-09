package librespot

import (
	"sync"
	"time"

	golibrespot "github.com/elxgy/go-librespot"
	"github.com/elxgy/go-librespot/player"
)

const transitionStreamCacheMax = 16

// stagedStreamMaxAge bounds how long a prefetched CDN stream can sit idle
// before we bypass it and build a fresh stream.
var stagedStreamMaxAge = 15 * time.Minute

func streamCacheKey(id golibrespot.SpotifyId) string {
	return id.Uri()
}

type cachedStreamEntry struct {
	stream   *player.Stream
	stagedAt time.Time
}

type transitionCache struct {
	mu      sync.Mutex
	streams map[string]cachedStreamEntry
	order   []string
	pending map[string]uint64
}

func newTransitionCache() *transitionCache {
	return &transitionCache{
		streams: make(map[string]cachedStreamEntry, transitionStreamCacheMax),
		pending: make(map[string]uint64, transitionStreamCacheMax),
	}
}

func (c *transitionCache) Has(id golibrespot.SpotifyId) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.streams[streamCacheKey(id)]
	return ok
}

func (c *transitionCache) Take(id golibrespot.SpotifyId) *player.Stream {
	return c.TakeFresh(id, 0)
}

func (c *transitionCache) TakeFresh(id golibrespot.SpotifyId, maxAge time.Duration) *player.Stream {
	stream, _, _ := c.TakeFreshWithStagedAt(id, maxAge)
	return stream
}

func (c *transitionCache) TakeFreshWithStagedAt(id golibrespot.SpotifyId, maxAge time.Duration) (*player.Stream, time.Time, bool) {
	key := streamCacheKey(id)
	c.mu.Lock()
	if c.streams == nil {
		c.mu.Unlock()
		return nil, time.Time{}, false
	}
	entry, ok := c.streams[key]
	if !ok {
		c.mu.Unlock()
		return nil, time.Time{}, false
	}
	delete(c.streams, key)
	for i := range c.order {
		if c.order[i] == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.mu.Unlock()
	if maxAge > 0 && !entry.stagedAt.IsZero() && time.Since(entry.stagedAt) > maxAge {
		closeStreamAsync(entry.stream)
		return nil, time.Time{}, false
	}
	return entry.stream, entry.stagedAt, true
}

func (c *transitionCache) Put(id golibrespot.SpotifyId, stream *player.Stream) bool {
	return c.PutAt(id, stream, time.Now())
}

func (c *transitionCache) PutAt(id golibrespot.SpotifyId, stream *player.Stream, stagedAt time.Time) bool {
	if stream == nil {
		return false
	}
	key := streamCacheKey(id)
	c.mu.Lock()
	if c.streams == nil {
		c.streams = make(map[string]cachedStreamEntry, transitionStreamCacheMax)
	}
	if _, exists := c.streams[key]; exists {
		c.mu.Unlock()
		return false
	}
	var evicted *player.Stream
	if len(c.order) >= transitionStreamCacheMax {
		evict := c.order[0]
		c.order = c.order[1:]
		evicted = c.streams[evict].stream
		delete(c.streams, evict)
	}
	c.order = append(c.order, key)
	c.streams[key] = cachedStreamEntry{stream: stream, stagedAt: stagedAt}
	c.mu.Unlock()
	closeStreamAsync(evicted)
	return true
}

func (c *transitionCache) Clear() {
	c.mu.Lock()
	streams := c.streams
	c.streams = make(map[string]cachedStreamEntry, transitionStreamCacheMax)
	c.order = nil
	c.pending = make(map[string]uint64, transitionStreamCacheMax)
	c.mu.Unlock()
	for _, entry := range streams {
		closeStreamAsync(entry.stream)
	}
}

func (c *transitionCache) HasPending(id golibrespot.SpotifyId) bool {
	key := streamCacheKey(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.pending[key]
	return ok
}

func (c *transitionCache) MarkPending(id golibrespot.SpotifyId, gen uint64) bool {
	key := streamCacheKey(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = make(map[string]uint64, transitionStreamCacheMax)
	}
	if _, exists := c.pending[key]; exists {
		return false
	}
	c.pending[key] = gen
	return true
}

func (c *transitionCache) ClearPending(id golibrespot.SpotifyId, gen uint64) {
	key := streamCacheKey(id)
	c.mu.Lock()
	if c.pending[key] == gen {
		delete(c.pending, key)
	}
	c.mu.Unlock()
}

func (c *transitionCache) ResetPending() {
	c.mu.Lock()
	c.pending = make(map[string]uint64, transitionStreamCacheMax)
	c.mu.Unlock()
}

func (p *AppPlayer) hasTransitionCachedStream(id golibrespot.SpotifyId) bool {
	return p.transitionCache.Has(id)
}

func (p *AppPlayer) takeTransitionCachedStream(id golibrespot.SpotifyId) *player.Stream {
	if p.transitionCache == nil {
		return nil
	}
	return p.transitionCache.Take(id)
}

func (p *AppPlayer) takeFreshTransitionCachedStream(id golibrespot.SpotifyId) *player.Stream {
	stream, _, _ := p.takeFreshTransitionCachedStreamWithStagedAt(id)
	return stream
}

func (p *AppPlayer) takeFreshTransitionCachedStreamWithStagedAt(id golibrespot.SpotifyId) (*player.Stream, time.Time, bool) {
	if p.transitionCache == nil {
		return nil, time.Time{}, false
	}
	return p.transitionCache.TakeFreshWithStagedAt(id, stagedStreamMaxAge)
}

func (p *AppPlayer) putTransitionCachedStream(id golibrespot.SpotifyId, stream *player.Stream) bool {
	return p.putTransitionCachedStreamAt(id, stream, time.Now())
}

func (p *AppPlayer) putTransitionCachedStreamAt(id golibrespot.SpotifyId, stream *player.Stream, stagedAt time.Time) bool {
	if p.transitionCache == nil {
		return false
	}
	return p.transitionCache.PutAt(id, stream, stagedAt)
}

func (p *AppPlayer) clearTransitionStreamCache() {
	p.transitionCache.Clear()
}

func (p *AppPlayer) bumpPrefetchGeneration() uint64 {
	next := p.prefetchGen.Add(1)
	if p.transitionCache != nil {
		p.transitionCache.ResetPending()
	}
	return next
}

func (p *AppPlayer) hasPrefetchPending(id golibrespot.SpotifyId) bool {
	return p.transitionCache.HasPending(id)
}

func (p *AppPlayer) markPrefetchPending(id golibrespot.SpotifyId, gen uint64) bool {
	return p.transitionCache.MarkPending(id, gen)
}

func (p *AppPlayer) clearPrefetchPending(id golibrespot.SpotifyId, gen uint64) {
	p.transitionCache.ClearPending(id, gen)
}
