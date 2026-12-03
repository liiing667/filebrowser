package share_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/filebrowser/filebrowser/v2/share"
)

type moveFakeBackend struct {
	mu      sync.Mutex
	links   map[string]*share.Link
	saveErr error
}

func newMoveFakeBackend(links ...*share.Link) *moveFakeBackend {
	b := &moveFakeBackend{links: make(map[string]*share.Link)}
	for _, link := range links {
		b.links[link.Hash] = link
	}
	return b
}

func (b *moveFakeBackend) All() ([]*share.Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*share.Link, 0, len(b.links))
	for _, link := range b.links {
		out = append(out, link)
	}
	return out, nil
}

func (b *moveFakeBackend) FindByUserID(id uint) ([]*share.Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*share.Link
	for _, link := range b.links {
		if link.UserID == id {
			out = append(out, link)
		}
	}
	if len(out) == 0 {
		return out, errors.New("no links")
	}
	return out, nil
}

func (b *moveFakeBackend) GetByHash(hash string) (*share.Link, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.links[hash], nil
}

func (b *moveFakeBackend) GetPermanent(string, uint) (*share.Link, error) {
	return nil, nil
}

func (b *moveFakeBackend) Gets(string, uint) ([]*share.Link, error) {
	return nil, nil
}

func (b *moveFakeBackend) Save(link *share.Link) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.saveErr != nil {
		return b.saveErr
	}
	b.links[link.Hash] = link
	return nil
}

func (b *moveFakeBackend) Delete(hash string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.links, hash)
	return nil
}

func (b *moveFakeBackend) DeleteWithPathPrefix(string, uint) error {
	return nil
}

func TestMovePathPrefixRelocatesRecursiveSharesAndPreservesOwners(t *testing.T) {
	t.Parallel()

	backend := newMoveFakeBackend(
		&share.Link{Hash: "root", Path: "/shared", UserID: 1},
		&share.Link{Hash: "child", Path: "/shared/child.txt", UserID: 1},
		&share.Link{Hash: "nested", Path: "/shared/dir/grandchild.txt", UserID: 1},
		&share.Link{Hash: "boundary", Path: "/shared-next/file.txt", UserID: 1},
		&share.Link{Hash: "other-user", Path: "/shared/other.txt", UserID: 2},
		&share.Link{Hash: "trailing", Path: "/shared/dir/", UserID: 1},
	)
	store := share.NewStorage(backend)

	if err := store.MovePathPrefix("/shared/", "/renamed/", 1); err != nil {
		t.Fatalf("MovePathPrefix returned error: %v", err)
	}

	want := map[string]string{
		"root":       "/renamed",
		"child":      "/renamed/child.txt",
		"nested":     "/renamed/dir/grandchild.txt",
		"boundary":   "/shared-next/file.txt",
		"other-user": "/shared/other.txt",
		"trailing":   "/renamed/dir",
	}
	for hash, wantPath := range want {
		got := backend.links[hash]
		if got == nil {
			t.Errorf("link %s disappeared", hash)
			continue
		}
		if got.Path != wantPath {
			t.Errorf("link %s path = %q, want %q", hash, got.Path, wantPath)
		}
	}

	if got := backend.links["root"]; got == nil || got.Hash != "root" || got.UserID != 1 {
		t.Fatalf("share identity was not preserved: %#v", got)
	}
}

func TestMovePathPrefixCaseFoldUsesSegmentBoundary(t *testing.T) {
	t.Parallel()

	backend := newMoveFakeBackend(
		&share.Link{Hash: "exact", Path: "/Shared", UserID: 1},
		&share.Link{Hash: "child", Path: "/Shared/File.TXT", UserID: 1},
		&share.Link{Hash: "sibling", Path: "/shared-next/File.TXT", UserID: 1},
	)
	store := share.NewStorage(backend)

	if err := store.MovePathPrefixWithFold("/shared", "/renamed", 1, true); err != nil {
		t.Fatalf("MovePathPrefixWithFold returned error: %v", err)
	}

	want := map[string]string{
		"exact":   "/renamed",
		"child":   "/renamed/File.TXT",
		"sibling": "/shared-next/File.TXT",
	}
	for hash, wantPath := range want {
		if got := backend.links[hash].Path; got != wantPath {
			t.Errorf("%s path = %q, want %q", hash, got, wantPath)
		}
	}

	// On a case-sensitive filesystem the case variant must not match.
	backend2 := newMoveFakeBackend(&share.Link{Hash: "exact", Path: "/Shared", UserID: 1})
	store2 := share.NewStorage(backend2)
	if err := store2.MovePathPrefix("/shared", "/renamed", 1); err != nil {
		t.Fatalf("case-sensitive move returned error: %v", err)
	}
	if got := backend2.links["exact"].Path; got != "/Shared" {
		t.Fatalf("case-sensitive move changed %q to %q", "/Shared", got)
	}
}

func TestMovePathPrefixFollowsSequentialRenames(t *testing.T) {
	t.Parallel()

	backend := newMoveFakeBackend(
		&share.Link{Hash: "root", Path: "/a", UserID: 1},
		&share.Link{Hash: "child", Path: "/a/b.txt", UserID: 1},
		&share.Link{Hash: "sibling", Path: "/a-c.txt", UserID: 1},
	)
	store := share.NewStorage(backend)

	if err := store.MovePathPrefix("/a", "/x", 1); err != nil {
		t.Fatalf("first move: %v", err)
	}
	if err := store.MovePathPrefix("/x", "/y", 1); err != nil {
		t.Fatalf("second move: %v", err)
	}

	want := map[string]string{
		"root":    "/y",
		"child":   "/y/b.txt",
		"sibling": "/a-c.txt",
	}
	for hash, wantPath := range want {
		if got := backend.links[hash].Path; got != wantPath {
			t.Errorf("%s = %q, want %q", hash, got, wantPath)
		}
	}
}

func TestMovePathPrefixConcurrentMovesKeepOneRecordPerHash(t *testing.T) {
	t.Parallel()

	links := make([]*share.Link, 0, 64)
	for i := 0; i < 32; i++ {
		hash := "share-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		links = append(links, &share.Link{Hash: hash, Path: "/dirs/" + hash, UserID: 1})
	}
	backend := newMoveFakeBackend(links...)
	store := share.NewStorage(backend)

	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			oldPrefix := "/dirs"
			newPrefix := "/moved-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
			errs <- store.MovePathPrefix(oldPrefix, newPrefix, 1)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent move returned error: %v", err)
		}
	}

	all, err := backend.All()
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]int, len(all))
	for _, link := range all {
		seen[link.Hash]++
		if link.UserID != 1 {
			t.Errorf("unexpected owner %d for %s", link.UserID, link.Hash)
		}
	}
	if len(all) != len(links) {
		t.Fatalf("store has %d links, want %d", len(all), len(links))
	}
	for hash, count := range seen {
		if count != 1 {
			t.Errorf("hash %s appears %d times", hash, count)
		}
	}
}

func TestRelocatePathSegmentBoundaries(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		stored string
		old    string
		new    string
		want   string
		ok     bool
	}{
		{name: "exact", stored: "/a", old: "/a", new: "/b", want: "/b", ok: true},
		{name: "descendant", stored: "/a/c", old: "/a", new: "/b", want: "/b/c", ok: true},
		{name: "trailing separators", stored: "/a/c/", old: "/a/", new: "/b/", want: "/b/c", ok: true},
		{name: "segment boundary", stored: "/ab", old: "/a", new: "/b", ok: false},
		{name: "unrelated", stored: "/c", old: "/a", new: "/b", ok: false},
		{name: "root prefix", stored: "/a/b", old: "/", new: "/root", want: "/root/a/b", ok: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := share.RelocatePath(tc.stored, tc.old, tc.new)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (got path %q)", ok, tc.ok, got)
			}
			if ok && got != tc.want {
				t.Fatalf("path = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRelativePathWithinRootDistinguishesPrivateAndGlobalScopes(t *testing.T) {
	t.Parallel()

	const serverRoot = "/srv/filebrowser"
	aliceRoot := serverRoot + "/users/alice"
	bobRoot := serverRoot + "/users/bob"

	cases := []struct {
		name   string
		root   string
		target string
		fold   bool
		want   string
		ok     bool
	}{
		{name: "private share", root: aliceRoot, target: aliceRoot + "/shared/child.txt", want: "/shared/child.txt", ok: true},
		{name: "global admin path under private root mapping", root: serverRoot, target: aliceRoot + "/shared", want: "/users/alice/shared", ok: true},
		{name: "unrelated private scope", root: aliceRoot, target: bobRoot + "/shared", ok: false},
		{name: "byte prefix sibling", root: aliceRoot, target: aliceRoot + "/shared-next", want: "/shared-next", ok: true},
		{name: "case folded", root: aliceRoot, target: aliceRoot + "/Shared/File.TXT", fold: true, want: "/Shared/File.TXT", ok: true},
		{name: "root case mismatch is rejected case-sensitively", root: serverRoot + "/Users/Alice", target: aliceRoot + "/shared", fold: false, ok: false},
		{name: "root case mismatch accepted with fold", root: serverRoot + "/Users/Alice", target: aliceRoot + "/Shared", fold: true, want: "/Shared", ok: true},
		{name: "root itself", root: aliceRoot, target: aliceRoot, want: "/", ok: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := share.RelativePathWithinRoot(tc.root, tc.target, tc.fold)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (path %q)", ok, tc.ok, got)
			}
			if ok && got != tc.want {
				t.Fatalf("relative path = %q, want %q", got, tc.want)
			}
		})
	}
}
