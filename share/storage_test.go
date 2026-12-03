package share

import (
	"errors"
	"sort"
	"testing"
	"time"
)

// mockBackend is an in-memory StorageBackend. failDeleteOn, when non-empty,
// makes Delete fail for the listed hashes (simulating a backend error) until
// the hash is removed from the set.
type mockBackend struct {
	links        map[string]*Link
	failDeleteOn map[string]bool
}

func newMockBackend(links ...*Link) *mockBackend {
	b := &mockBackend{links: map[string]*Link{}, failDeleteOn: map[string]bool{}}
	for _, l := range links {
		b.links[l.Hash] = l
	}
	return b
}

func (b *mockBackend) All() ([]*Link, error) {
	out := make([]*Link, 0, len(b.links))
	for _, l := range b.links {
		out = append(out, l)
	}
	return out, nil
}

func (b *mockBackend) FindByUserID(id uint) ([]*Link, error) {
	var out []*Link
	for _, l := range b.links {
		if l.UserID == id {
			out = append(out, l)
		}
	}
	return out, nil
}

func (b *mockBackend) GetByHash(hash string) (*Link, error) {
	l, ok := b.links[hash]
	if !ok {
		return nil, errors.New("not found")
	}
	return l, nil
}

func (b *mockBackend) GetPermanent(path string, id uint) (*Link, error) {
	for _, l := range b.links {
		if l.Path == path && l.UserID == id && l.Expire == 0 {
			return l, nil
		}
	}
	return nil, errors.New("not found")
}

func (b *mockBackend) Gets(path string, id uint) ([]*Link, error) {
	var out []*Link
	for _, l := range b.links {
		if l.Path == path && l.UserID == id {
			out = append(out, l)
		}
	}
	return out, nil
}

func (b *mockBackend) Save(l *Link) error {
	b.links[l.Hash] = l
	return nil
}

func (b *mockBackend) Delete(hash string) error {
	if b.failDeleteOn[hash] {
		return errors.New("delete failed")
	}
	delete(b.links, hash)
	return nil
}

func (b *mockBackend) DeleteWithPathPrefix(path string, userID uint) error {
	return nil
}

func expiredAt() int64 { return time.Now().Add(-time.Hour).Unix() }
func futureAt() int64  { return time.Now().Add(time.Hour).Unix() }

func hashes(links []*Link) []string {
	out := make([]string, 0, len(links))
	for _, l := range links {
		out = append(out, l.Hash)
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Consecutive expired links must all be cleaned up in a single scan, and the
// store must no longer contain them afterwards.
func TestPruneConsecutiveExpired(t *testing.T) {
	t.Parallel()

	back := newMockBackend(
		&Link{Hash: "exp-1", Path: "/a", UserID: 1, Expire: expiredAt()},
		&Link{Hash: "exp-2", Path: "/b", UserID: 1, Expire: expiredAt()},
		&Link{Hash: "exp-3", Path: "/c", UserID: 1, Expire: expiredAt()},
		&Link{Hash: "valid", Path: "/d", UserID: 1, Expire: futureAt()},
		&Link{Hash: "permanent", Path: "/e", UserID: 1},
	)
	s := NewStorage(back)

	links, err := s.All()
	if err != nil {
		t.Fatalf("All returned error: %v", err)
	}
	if got, want := hashes(links), []string{"permanent", "valid"}; !equalStrings(got, want) {
		t.Fatalf("All returned %v, want %v", got, want)
	}

	// The expired records must be gone from the store itself, so no consumer
	// (including one started after a restart) can see them again.
	remaining, err := back.All()
	if err != nil {
		t.Fatalf("backend All returned error: %v", err)
	}
	if got, want := hashes(remaining), []string{"permanent", "valid"}; !equalStrings(got, want) {
		t.Fatalf("store still contains %v, want %v", got, want)
	}
}

// FindByUserID and Gets must apply the same cleanup as All.
func TestPruneConsistentAcrossReads(t *testing.T) {
	t.Parallel()

	back := newMockBackend(
		&Link{Hash: "exp-1", Path: "/a", UserID: 1, Expire: expiredAt()},
		&Link{Hash: "exp-2", Path: "/a", UserID: 1, Expire: expiredAt()},
		&Link{Hash: "valid", Path: "/a", UserID: 1, Expire: futureAt()},
		&Link{Hash: "permanent", Path: "/a", UserID: 1},
		&Link{Hash: "other-user", Path: "/a", UserID: 2, Expire: expiredAt()},
	)
	s := NewStorage(back)

	links, err := s.FindByUserID(1)
	if err != nil {
		t.Fatalf("FindByUserID returned error: %v", err)
	}
	if got, want := hashes(links), []string{"permanent", "valid"}; !equalStrings(got, want) {
		t.Fatalf("FindByUserID returned %v, want %v", got, want)
	}

	links, err = s.Gets("/a", 2)
	if err != nil {
		t.Fatalf("Gets returned error: %v", err)
	}
	if got, want := hashes(links), []string{}; !equalStrings(got, want) {
		t.Fatalf("Gets returned %v, want %v", got, want)
	}

	remaining, err := back.All()
	if err != nil {
		t.Fatalf("backend All returned error: %v", err)
	}
	if got, want := hashes(remaining), []string{"permanent", "valid"}; !equalStrings(got, want) {
		t.Fatalf("store still contains %v, want %v", got, want)
	}
}

// When a delete fails mid-scan, the failed record stays visible (it still
// exists), already-processed records stay deleted, valid records stay
// untouched, and a later scan retries the failed deletion.
func TestPruneDeleteFailureKeepsItemAndAllowsRetry(t *testing.T) {
	t.Parallel()

	back := newMockBackend(
		&Link{Hash: "exp-ok", Path: "/a", UserID: 1, Expire: expiredAt()},
		&Link{Hash: "exp-fail", Path: "/b", UserID: 1, Expire: expiredAt()},
		&Link{Hash: "valid", Path: "/c", UserID: 1, Expire: futureAt()},
		&Link{Hash: "permanent", Path: "/d", UserID: 1},
	)
	back.failDeleteOn["exp-fail"] = true
	s := NewStorage(back)

	links, err := s.All()
	if err != nil {
		t.Fatalf("All returned error: %v", err)
	}
	if got, want := hashes(links), []string{"exp-fail", "permanent", "valid"}; !equalStrings(got, want) {
		t.Fatalf("first scan returned %v, want %v", got, want)
	}
	if _, ok := back.links["exp-ok"]; ok {
		t.Fatal("successfully deleted record reappeared in the store")
	}

	// Second scan after the backend recovers: the failed record is cleaned
	// up, and neither the valid nor the permanent record has disappeared.
	delete(back.failDeleteOn, "exp-fail")
	links, err = s.All()
	if err != nil {
		t.Fatalf("second All returned error: %v", err)
	}
	if got, want := hashes(links), []string{"permanent", "valid"}; !equalStrings(got, want) {
		t.Fatalf("second scan returned %v, want %v", got, want)
	}
}

// An expired link fetched by hash is reported as not existing — even if the
// cleanup delete fails — so it can never be used or probed.
func TestGetByHashExpired(t *testing.T) {
	t.Parallel()

	back := newMockBackend(
		&Link{Hash: "exp-fail", Path: "/a", UserID: 1, Expire: expiredAt()},
	)
	back.failDeleteOn["exp-fail"] = true
	s := NewStorage(back)

	if _, err := s.GetByHash("exp-fail"); err == nil {
		t.Fatal("GetByHash returned an expired link")
	}
}
