package fbhttp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jellydator/ttlcache/v3"
)

const uploadCacheTTL = 3 * time.Minute

// ErrUploadInProgress is returned when a second upload session is created for
// a user/path pair whose previous session is still active. Only one
// determined session is allowed to commit for a given target at a time.
var ErrUploadInProgress = errors.New("an upload for this path is already in progress")

// uploadKey identifies a single resumable upload session. It scopes the
// session by the uploading user (UserID), the in-scope target path (Path) and
// a unique, per-creation session identifier (SessionID). Keying by the session
// instead of the path alone means a cancelled batch upload's cache record and
// partial file can no longer be silently overwritten by the next upload of the
// same name.
type uploadKey struct {
	UserID    uint
	Path      string
	SessionID string
}

// String renders the key for backends (such as redis) that need a flat key.
// The path is quoted so a delimiter character inside it cannot merge fields.
func (k uploadKey) String() string {
	return strings.Join([]string{
		strconv.FormatUint(uint64(k.UserID), 10),
		strconv.QuoteToASCII(k.Path),
		k.SessionID,
	}, "|")
}

// pathScope is the per-target part of an uploadKey, without the session.
type pathScope struct {
	UserID uint
	Path   string
}

func (k uploadKey) scope() pathScope {
	return pathScope{UserID: k.UserID, Path: k.Path}
}

// UploadCache is an interface for tracking active uploads.
// Allows for different backends (e.g. in-memory or redis)
// to support both single instance and multi replica deployments.
type UploadCache interface {
	// Register stores an upload with its expected file size. remove is called if
	// the upload expires before completion, to delete the partial file; it must
	// route through the uploading user's scoped filesystem so that eviction
	// cannot follow a symlink out of the user's scope.
	//
	// A stale (expired but not yet reaped) entry for the same user/path pair is
	// evicted first — invoking its removal callback — so an abandoned partial
	// file makes way for the new session. A still-active entry makes Register
	// return ErrUploadInProgress.
	Register(key uploadKey, fileSize int64, remove func() error) error

	// Complete removes an upload from the cache
	Complete(key uploadKey)

	// GetLength returns the expected file size for an active upload session.
	GetLength(key uploadKey) (int64, error)

	// Touch refreshes the TTL for an active upload session.
	Touch(key uploadKey)

	// Close cleans up any resources
	Close()
}

// memoryUploadEntry is the value stored for each active upload.
type memoryUploadEntry struct {
	size   int64
	remove func() error
}

// memoryUploadCache is an upload cache for single replica deployments
type memoryUploadCache struct {
	cache *ttlcache.Cache[uploadKey, memoryUploadEntry]

	// paths maps a (user, path) pair to the session key currently occupying it.
	// It is the mechanism that makes same-name, concurrent uploads resolve to a
	// single determined session. The map is kept in lockstep with the ttlcache
	// via its eviction callback, including TTL-driven expiry.
	// mu guards paths (and serialises the claim decision in Register); the
	// ttlcache keeps its own internal lock, and the eviction callback only
	// re-enters this mutex, never the other way around.
	mu    sync.Mutex
	paths map[pathScope]uploadKey
}

func newMemoryUploadCache() *memoryUploadCache {
	c := &memoryUploadCache{
		cache: ttlcache.New[uploadKey, memoryUploadEntry](),
		paths: make(map[pathScope]uploadKey),
	}

	c.cache.OnEviction(func(_ context.Context, reason ttlcache.EvictionReason, item *ttlcache.Item[uploadKey, memoryUploadEntry]) {
		// Drop the path occupancy regardless of why the session went away.
		c.mu.Lock()
		c.releasePath(item.Key())
		c.mu.Unlock()

		if reason == ttlcache.EvictionReasonExpired {
			fmt.Printf("deleting incomplete upload file: \"%s\"\n", item.Key())
			// Delete through the scoped removal callback rather than a raw
			// os.Remove on the cached path, so an ancestor directory swapped for
			// a symlink during the TTL window cannot redirect the delete outside
			// the user's scope.
			if remove := item.Value().remove; remove != nil {
				if err := remove(); err != nil {
					fmt.Printf("failed to delete incomplete upload file %q: %v\n", item.Key(), err)
				}
			}
		}
	})
	go c.cache.Start()

	return c
}

// releasePath clears the path occupancy only if it still points at this
// session; a newer session must never be unlocked by an older entry's
// eviction.
func (c *memoryUploadCache) releasePath(key uploadKey) {
	if current, ok := c.paths[key.scope()]; ok && current == key {
		delete(c.paths, key.scope())
	}
}

func (c *memoryUploadCache) Register(key uploadKey, fileSize int64, remove func() error) error {
	scope := key.scope()

	c.mu.Lock()
	defer c.mu.Unlock()

	if active, ok := c.paths[scope]; ok {
		// A plain Get returns nil once the item's TTL has elapsed (even before
		// the background goroutine runs its eviction callback), and probing
		// must not extend the previous session's lifetime.
		item := c.cache.Get(active, ttlcache.WithDisableTouchOnHit[uploadKey, memoryUploadEntry]())
		if item != nil {
			// A live session still owns this target path: concurrent same-name
			// uploads must resolve to that single determined session.
			return ErrUploadInProgress
		}

		// The previous session is stale: evict it explicitly so its scoped
		// removal callback deletes the abandoned partial file before the new
		// session takes over the target path.
		c.cache.Delete(active)
	}

	c.cache.Set(key, memoryUploadEntry{size: fileSize, remove: remove}, uploadCacheTTL)
	c.paths[scope] = key
	return nil
}

func (c *memoryUploadCache) Complete(key uploadKey) {
	c.cache.Delete(key)
}

func (c *memoryUploadCache) GetLength(key uploadKey) (int64, error) {
	item := c.cache.Get(key)
	if item == nil {
		return 0, fmt.Errorf("no active upload found for the given path")
	}
	return item.Value().size, nil
}

func (c *memoryUploadCache) Touch(key uploadKey) {
	c.cache.Touch(key)
}

func (c *memoryUploadCache) Close() {
	c.cache.Stop()
}

// NewUploadCache creates a new upload cache.
// If redisURL is empty, an in-memory cache will be used (suitable for single instance deployments).
// Otherwise, Redis will be used for the cache (suitable for multi-instance deployments).
// The redisURL can include credentials, e.g. redis://user:pass@host:port
func NewUploadCache(redisURL string) (UploadCache, error) {
	if redisURL != "" {
		return newRedisUploadCache(redisURL)
	}
	return newMemoryUploadCache(), nil
}
