package fbhttp

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// On expiry the memory upload cache must delete an abandoned upload through the
// registered scoped removal callback, not with a raw os.Remove on the cached
// path. This test registers an entry keyed by a real file's path whose callback
// does not delete the file; if the old raw os.Remove behaviour were still in
// place the file (whose path is part of the key) would be removed.
func TestMemoryUploadCacheEvictionUsesRemovalCallback(t *testing.T) {
	c := newMemoryUploadCache()
	t.Cleanup(c.Close)

	f := filepath.Join(t.TempDir(), "partial.upload")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var once sync.Once
	key := uploadKey{UserID: 1, Path: f, SessionID: "session-a"}
	// Deliberately do NOT delete the file here.
	c.cache.Set(key, memoryUploadEntry{size: 1, remove: func() error {
		once.Do(func() { close(done) })
		return nil
	}}, time.Millisecond)
	c.mu.Lock()
	c.paths[key.scope()] = key
	c.mu.Unlock()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("eviction did not invoke the removal callback")
	}

	if _, err := os.Stat(f); err != nil {
		t.Fatalf("file at the cache key was deleted, so eviction bypassed the callback (raw os.Remove?): %v", err)
	}

	// Expiry must also release the path occupancy so a later session can start.
	c.mu.Lock()
	_, occupied := c.paths[key.scope()]
	c.mu.Unlock()
	if occupied {
		t.Fatal("expiry did not release the path occupancy")
	}
}

// A second Register for the same user/path while the first session is active
// must be rejected: concurrent same-name uploads resolve to one determined
// session, and the existing entry (with its removal callback) is untouched.
func TestMemoryUploadCacheRejectsConcurrentSamePathSession(t *testing.T) {
	c := newMemoryUploadCache()
	t.Cleanup(c.Close)

	removed := make(chan string, 2)
	first := uploadKey{UserID: 7, Path: "/data/movie.bin", SessionID: "session-a"}
	second := uploadKey{UserID: 7, Path: "/data/movie.bin", SessionID: "session-b"}

	if err := c.Register(first, 100, func() error { removed <- "a"; return nil }); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	if err := c.Register(second, 100, func() error { removed <- "b"; return nil }); !errors.Is(err, ErrUploadInProgress) {
		t.Fatalf("second Register: got %v, want ErrUploadInProgress", err)
	}

	// The rejected session must not be queryable, and the first one survives.
	if _, err := c.GetLength(second); err == nil {
		t.Fatal("rejected session was visible in the cache")
	}
	if size, err := c.GetLength(first); err != nil || size != 100 {
		t.Fatalf("original session altered: size=%d err=%v", size, err)
	}
	c.mu.Lock()
	occupant := c.paths[first.scope()]
	c.mu.Unlock()
	if occupant != first {
		t.Fatal("path occupancy was changed by the rejected registration")
	}

	// Completing the original session frees the path for a fresh session.
	c.Complete(first)
	if err := c.Register(second, 200, nil); err != nil {
		t.Fatalf("Register after Complete: %v", err)
	}
	if size, err := c.GetLength(second); err != nil || size != 200 {
		t.Fatalf("new session not active: size=%d err=%v", size, err)
	}
}

// Once the previous session's TTL has elapsed, a new Register for the same
// user/path must take over: the stale entry's removal callback runs (deleting
// the abandoned partial file) and the new session becomes the sole occupant.
func TestMemoryUploadCacheStaleSessionMakesWay(t *testing.T) {
	c := newMemoryUploadCache()
	t.Cleanup(c.Close)

	partial := filepath.Join(t.TempDir(), "partial.bin")
	if err := os.WriteFile(partial, []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}

	stale := uploadKey{UserID: 3, Path: partial, SessionID: "old"}
	fresh := uploadKey{UserID: 3, Path: partial, SessionID: "new"}

	removed := make(chan struct{}, 1)
	remove := func() error {
		if err := os.Remove(partial); err != nil {
			return err
		}
		close(removed)
		return nil
	}
	// Insert with a short TTL through the underlying cache (the production TTL
	// is a fixed three minutes) and mirror the path occupancy that Register
	// would have recorded.
	c.cache.Set(stale, memoryUploadEntry{size: 10, remove: remove}, 50*time.Millisecond)
	c.mu.Lock()
	c.paths[stale.scope()] = stale
	c.mu.Unlock()

	// Wait for the stale entry to expire.
	select {
	case <-removed:
	case <-time.After(2 * time.Second):
		t.Fatal("stale session expiry did not run the removal callback")
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("abandoned partial file still present: %v", err)
	}

	if err := c.Register(fresh, 20, nil); err != nil {
		t.Fatalf("fresh Register after expiry: %v", err)
	}
	if size, err := c.GetLength(fresh); err != nil || size != 20 {
		t.Fatalf("fresh session not active: size=%d err=%v", size, err)
	}
	c.mu.Lock()
	occupant := c.paths[fresh.scope()]
	c.mu.Unlock()
	if occupant != fresh {
		t.Fatal("fresh session did not take over the path occupancy")
	}
}

// Sessions for different users targeting the same path are independent and
// must not block one another.
func TestMemoryUploadCacheSeparatesUsers(t *testing.T) {
	c := newMemoryUploadCache()
	t.Cleanup(c.Close)

	a := uploadKey{UserID: 1, Path: "/shared/name.bin", SessionID: "a"}
	b := uploadKey{UserID: 2, Path: "/shared/name.bin", SessionID: "b"}

	if err := c.Register(a, 10, nil); err != nil {
		t.Fatalf("user 1 Register: %v", err)
	}
	if err := c.Register(b, 20, nil); err != nil {
		t.Fatalf("user 2 Register blocked by user 1: %v", err)
	}
	if size, _ := c.GetLength(a); size != 10 {
		t.Fatalf("user 1 session lost: %d", size)
	}
	if size, _ := c.GetLength(b); size != 20 {
		t.Fatalf("user 2 session lost: %d", size)
	}
}

// Under heavy concurrent Register calls for the same user/path, exactly one
// session must win and the occupancy index must never end up corrupted.
func TestMemoryUploadCacheRegisterConcurrentStress(t *testing.T) {
	c := newMemoryUploadCache()
	t.Cleanup(c.Close)

	const goroutines = 200
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		wins    int
		rejects int
	)
	start := make(chan struct{})

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			key := uploadKey{UserID: 9, Path: "/hot/path.bin", SessionID: "s" + strconv.Itoa(i)}
			err := c.Register(key, 1, nil)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				wins++
			} else {
				rejects++
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if wins != 1 {
		t.Fatalf("wins=%d, want exactly 1", wins)
	}
	if rejects != goroutines-1 {
		t.Fatalf("rejects=%d, want %d", rejects, goroutines-1)
	}
	c.mu.Lock()
	occupants := len(c.paths)
	c.mu.Unlock()
	if occupants != 1 {
		t.Fatalf("occupancy map size=%d, want 1", occupants)
	}
}
