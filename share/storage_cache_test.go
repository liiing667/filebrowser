package share

import (
	"errors"
	"sync"
	"testing"
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

type cacheTestBackend struct {
	mu      sync.Mutex
	links   map[string]*Link
	gets    int
	failGet error
}

func newCacheTestBackend(links ...*Link) *cacheTestBackend {
	b := &cacheTestBackend{links: make(map[string]*Link)}
	for _, link := range links {
		b.links[link.Hash] = cloneLink(link)
	}
	return b
}

func (b *cacheTestBackend) All() ([]*Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	links := make([]*Link, 0, len(b.links))
	for _, link := range b.links {
		links = append(links, cloneLink(link))
	}
	return links, nil
}

func (b *cacheTestBackend) FindByUserID(id uint) ([]*Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var links []*Link
	for _, link := range b.links {
		if link.UserID == id {
			links = append(links, cloneLink(link))
		}
	}
	return links, nil
}

func (b *cacheTestBackend) GetByHash(hash string) (*Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gets++
	if b.failGet != nil {
		return nil, b.failGet
	}
	link, ok := b.links[hash]
	if !ok {
		return nil, fberrors.ErrNotExist
	}
	return cloneLink(link), nil
}

func (b *cacheTestBackend) GetPermanent(path string, id uint) (*Link, error) {
	return nil, fberrors.ErrNotExist
}

func (b *cacheTestBackend) Gets(path string, id uint) ([]*Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var links []*Link
	for _, link := range b.links {
		if link.Path == path && link.UserID == id {
			links = append(links, cloneLink(link))
		}
	}
	if len(links) == 0 {
		return nil, fberrors.ErrNotExist
	}
	return links, nil
}

func (b *cacheTestBackend) Save(link *Link) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.links[link.Hash] = cloneLink(link)
	return nil
}

func (b *cacheTestBackend) Delete(hash string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.links, hash)
	return nil
}

func (b *cacheTestBackend) DeleteWithPathPrefix(path string, userID uint) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for hash, link := range b.links {
		if link.UserID == userID && link.Path == path {
			delete(b.links, hash)
		}
	}
	return nil
}

func (b *cacheTestBackend) getCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gets
}

func TestStorageCacheServesAndInvalidatesLinkResults(t *testing.T) {
	t.Parallel()

	backend := newCacheTestBackend(&Link{Hash: "h", Path: "/original", UserID: 1})
	storage := NewStorage(backend)

	link, generation, err := storage.GetByHashState("h")
	if err != nil {
		t.Fatalf("GetByHashState: %v", err)
	}
	if link.Path != "/original" {
		t.Fatalf("path = %q, want /original", link.Path)
	}

	if _, _, err := storage.GetByHashState("h"); err != nil {
		t.Fatalf("second GetByHashState: %v", err)
	}
	if calls := backend.getCount(); calls != 1 {
		t.Fatalf("backend gets = %d, want cache hit (1)", calls)
	}

	// A saved link must replace the cached authorization result immediately.
	if err := storage.Save(&Link{Hash: "h", Path: "/updated", UserID: 1}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	link, updatedGeneration, err := storage.GetByHashState("h")
	if err != nil {
		t.Fatalf("GetByHashState after Save: %v", err)
	}
	if link.Path != "/updated" {
		t.Fatalf("stale cached path = %q, want /updated", link.Path)
	}
	if updatedGeneration == generation {
		t.Fatal("Save did not advance the link generation")
	}

	// Deleting removes the cached result. A re-created link must be reloaded
	// from the backend instead of falling back to the deleted generation.
	if err := storage.Delete("h"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := storage.GetByHashState("h"); !errors.Is(err, fberrors.ErrNotExist) {
		t.Fatalf("GetByHashState after Delete = %v, want ErrNotExist", err)
	}
	if err := storage.Save(&Link{Hash: "h", Path: "/recreated", UserID: 2}); err != nil {
		t.Fatalf("Save recreated: %v", err)
	}
	link, _, err = storage.GetByHashState("h")
	if err != nil || link.Path != "/recreated" || link.UserID != 2 {
		t.Fatalf("recreated link = %#v, err = %v", link, err)
	}
}

func TestStorageFailureDoesNotPublishStaleAuthorization(t *testing.T) {
	t.Parallel()

	backend := newCacheTestBackend(&Link{Hash: "h", Path: "/original", UserID: 1})
	storage := NewStorage(backend)

	if _, _, err := storage.GetByHashState("h"); err != nil {
		t.Fatalf("prime cache: %v", err)
	}

	// Invalidate the cached generation through the normal mutation path. The
	// subsequent lookup fails, but the failure must not leave the old cached
	// authorization in place for the next consumer.
	if err := storage.Delete("h"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	backend.mu.Lock()
	backend.failGet = errors.New("backend temporarily unavailable")
	backend.mu.Unlock()
	if _, _, err := storage.GetByHashState("h"); !errors.Is(err, backend.failGet) {
		t.Fatalf("GetByHashState failure = %v", err)
	}

	backend.mu.Lock()
	backend.failGet = nil
	backend.links["h"] = &Link{Hash: "h", Path: "/replacement", UserID: 1}
	backend.mu.Unlock()

	link, _, err := storage.GetByHashState("h")
	if err != nil || link.Path != "/replacement" {
		t.Fatalf("recovered link = %#v, err = %v", link, err)
	}
}

func TestStorageExpiryInvalidatesCache(t *testing.T) {
	t.Parallel()

	expired := &Link{Hash: "expired", Path: "/expired", UserID: 1, Expire: time.Now().Add(-time.Minute).Unix()}
	backend := newCacheTestBackend(expired)
	storage := NewStorage(backend)

	if _, _, err := storage.GetByHashState("expired"); !errors.Is(err, fberrors.ErrNotExist) {
		t.Fatalf("expired GetByHashState = %v, want ErrNotExist", err)
	}
	backend.mu.Lock()
	_, stillThere := backend.links["expired"]
	backend.mu.Unlock()
	if stillThere {
		t.Fatal("expired link was not deleted from the backend")
	}

	permanent := &Link{Hash: "permanent", Path: "/permanent", UserID: 1}
	if err := storage.Save(permanent); err != nil {
		t.Fatalf("Save permanent: %v", err)
	}
	if link, _, err := storage.GetByHashState("permanent"); err != nil || link.Expire != 0 {
		t.Fatalf("permanent link = %#v, err = %v", link, err)
	}
}

func TestStorageDeleteWithPathPrefixInvalidatesCachedLinks(t *testing.T) {
	t.Parallel()

	backend := newCacheTestBackend(
		&Link{Hash: "a", Path: "/a", UserID: 1},
		&Link{Hash: "b", Path: "/b", UserID: 1},
	)
	storage := NewStorage(backend)

	for _, hash := range []string{"a", "b"} {
		if _, _, err := storage.GetByHashState(hash); err != nil {
			t.Fatalf("prime %s: %v", hash, err)
		}
	}

	if err := storage.DeleteWithPathPrefix("/a", 1); err != nil {
		t.Fatalf("DeleteWithPathPrefix: %v", err)
	}

	if _, _, err := storage.GetByHashState("a"); !errors.Is(err, fberrors.ErrNotExist) {
		t.Fatalf("deleted link = %v, want ErrNotExist", err)
	}
	link, _, err := storage.GetByHashState("b")
	if err != nil || link.Path != "/b" {
		t.Fatalf("unrelated link = %#v, err = %v", link, err)
	}
}

func TestStorageListingRefreshesAuthorizationCache(t *testing.T) {
	t.Parallel()

	backend := newCacheTestBackend(&Link{Hash: "h", Path: "/old", UserID: 1})
	storage := NewStorage(backend)

	if link, _, err := storage.GetByHashState("h"); err != nil || link.Path != "/old" {
		t.Fatalf("prime = %#v, err = %v", link, err)
	}

	// A link changed by another storage consumer must not leave the cached
	// authorization result serving the old path.
	backend.mu.Lock()
	backend.links["h"] = &Link{Hash: "h", Path: "/new", UserID: 1}
	backend.mu.Unlock()

	if _, err := storage.All(); err != nil {
		t.Fatalf("All: %v", err)
	}
	link, _, err := storage.GetByHashState("h")
	if err != nil || link.Path != "/new" {
		t.Fatalf("after listing = %#v, err = %v", link, err)
	}
}
