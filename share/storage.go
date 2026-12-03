package share

import (
	"time"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

// StorageBackend is the interface to implement for a share storage.
type StorageBackend interface {
	All() ([]*Link, error)
	FindByUserID(id uint) ([]*Link, error)
	GetByHash(hash string) (*Link, error)
	GetPermanent(path string, id uint) (*Link, error)
	Gets(path string, id uint) ([]*Link, error)
	Save(s *Link) error
	Delete(hash string) error
	DeleteWithPathPrefix(path string, userID uint) error
}

// Storage is a storage.
type Storage struct {
	back StorageBackend
}

// NewStorage creates a share links storage from a backend.
func NewStorage(back StorageBackend) *Storage {
	return &Storage{back: back}
}

// All wraps a StorageBackend.All.
func (s *Storage) All() ([]*Link, error) {
	links, err := s.back.All()
	if err != nil {
		return nil, err
	}

	return s.pruneExpired(links), nil
}

// FindByUserID wraps a StorageBackend.FindByUserID.
func (s *Storage) FindByUserID(id uint) ([]*Link, error) {
	links, err := s.back.FindByUserID(id)
	if err != nil {
		return nil, err
	}

	return s.pruneExpired(links), nil
}

// GetByHash wraps a StorageBackend.GetByHash.
func (s *Storage) GetByHash(hash string) (*Link, error) {
	link, err := s.back.GetByHash(hash)
	if err != nil {
		return nil, err
	}

	if link.Expire != 0 && link.Expire <= time.Now().Unix() {
		// Best-effort cleanup. Even if the delete fails, the link is
		// expired and must not be usable, so report it as not existing —
		// exactly like a link that was never created or already removed,
		// so expired/deleted hashes cannot be told apart for probing.
		_ = s.Delete(link.Hash)
		return nil, fberrors.ErrNotExist
	}

	return link, nil
}

// GetPermanent wraps a StorageBackend.GetPermanent
func (s *Storage) GetPermanent(path string, id uint) (*Link, error) {
	return s.back.GetPermanent(path, id)
}

// Gets wraps a StorageBackend.Gets
func (s *Storage) Gets(path string, id uint) ([]*Link, error) {
	links, err := s.back.Gets(path, id)
	if err != nil {
		return nil, err
	}

	return s.pruneExpired(links), nil
}

// pruneExpired deletes expired links from the backend and returns the links
// that are still live. Permanent links (Expire == 0) and links expiring in
// the future are always kept. Expired links are deleted best-effort: if a
// deletion fails, the link is kept in the result — the record still exists
// in the store — so callers keep seeing it and a later read retries the
// cleanup. Links already deleted and links still valid are never affected
// by repeated scans.
func (s *Storage) pruneExpired(links []*Link) []*Link {
	now := time.Now().Unix()
	live := make([]*Link, 0, len(links))
	for _, link := range links {
		if link.Expire == 0 || link.Expire > now {
			live = append(live, link)
			continue
		}
		if err := s.Delete(link.Hash); err != nil {
			live = append(live, link)
		}
	}
	return live
}

// Save wraps a StorageBackend.Save
func (s *Storage) Save(l *Link) error {
	return s.back.Save(l)
}

// Delete wraps a StorageBackend.Delete
func (s *Storage) Delete(hash string) error {
	return s.back.Delete(hash)
}

func (s *Storage) DeleteWithPathPrefix(path string, userID uint) error {
	return s.back.DeleteWithPathPrefix(path, userID)
}
