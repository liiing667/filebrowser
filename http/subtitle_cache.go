package fbhttp

import (
	"container/list"
	"sync"
)

// subtitleVTTCall represents one in-progress conversion for a content-addressed
// subtitle result. Waiters share the same completed value; a failed build is
// removed so the next request can retry instead of observing a half result.
type subtitleVTTCall struct {
	done chan struct{}
	vtt  []byte
	err  error
}

type subtitleVTTCacheEntry struct {
	key string
	vtt []byte
}

// subtitleVTTResultCache stores only complete WebVTT documents. It coalesces
// concurrent builds for one key and keeps a small LRU of successful results.
// There is deliberately no failed-entry cache: transient read/conversion
// failures must be retryable on the next request.
type subtitleVTTResultCache struct {
	mu         sync.Mutex
	active     map[string]*subtitleVTTCall
	values     map[string]*list.Element
	lru        *list.List
	maxEntries int
}

func newSubtitleVTTResultCache() *subtitleVTTResultCache {
	return &subtitleVTTResultCache{
		active:     make(map[string]*subtitleVTTCall),
		values:     make(map[string]*list.Element),
		lru:        list.New(),
		maxEntries: 128,
	}
}

// GetOrBuild returns the cached complete document when available. Concurrent
// callers for the same key wait for the leader's build rather than starting
// duplicate conversions.
func (c *subtitleVTTResultCache) GetOrBuild(key string, build func() ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	if element, ok := c.values[key]; ok {
		c.lru.MoveToFront(element)
		cached := element.Value.(*subtitleVTTCacheEntry)
		c.mu.Unlock()
		return cached.vtt, nil
	}
	if call, ok := c.active[key]; ok {
		c.mu.Unlock()
		<-call.done
		return call.vtt, call.err
	}

	call := &subtitleVTTCall{done: make(chan struct{})}
	c.active[key] = call
	c.mu.Unlock()

	call.vtt, call.err = build()

	c.mu.Lock()
	delete(c.active, key)
	if call.err == nil {
		element := c.lru.PushFront(&subtitleVTTCacheEntry{key: key, vtt: call.vtt})
		c.values[key] = element
		for c.lru.Len() > c.maxEntries {
			oldest := c.lru.Back()
			c.lru.Remove(oldest)
			entry := oldest.Value.(*subtitleVTTCacheEntry)
			delete(c.values, entry.key)
		}
	}
	close(call.done)
	c.mu.Unlock()

	return call.vtt, call.err
}

func (c *subtitleVTTResultCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}
