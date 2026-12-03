package share

import (
	"sync"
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

	// Share authorization is checked for the whole lifetime of a download, not
	// just when the request starts. Keeping the last link read in memory makes
	// that check cheap, while the per-hash generation makes a link mutation
	// observable immediately: Save and Delete bump the generation, so an
	// in-flight reader cannot keep using the authorization result that was
	// cached before the mutation.
	mux         sync.RWMutex
	cache       map[string]*Link
	generations map[string]uint64
	nextGen     uint64
}

// NewStorage creates a share links storage from a backend.
func NewStorage(back StorageBackend) *Storage {
	return &Storage{
		back:        back,
		cache:       make(map[string]*Link),
		generations: make(map[string]uint64),
	}
}

// All wraps a StorageBackend.All.
func (s *Storage) All() ([]*Link, error) {
	links, err := s.back.All()

	if err != nil {
		return nil, err
	}

	links, err = s.pruneExpired(links)
	if err != nil {
		return nil, err
	}
	s.remember(links)
	return links, nil
}

// FindByUserID wraps a StorageBackend.FindByUserID.
func (s *Storage) FindByUserID(id uint) ([]*Link, error) {
	links, err := s.back.FindByUserID(id)

	if err != nil {
		return nil, err
	}

	links, err = s.pruneExpired(links)
	if err != nil {
		return nil, err
	}
	s.remember(links)
	return links, nil
}

// GetByHash wraps a StorageBackend.GetByHash.
func (s *Storage) GetByHash(hash string) (*Link, error) {
	link, _, err := s.GetByHashState(hash)
	return link, err
}

// GetByHashState returns the link and the generation of the authorization
// decision that produced it. Callers that keep a request alive after it has
// been authorized can compare Generation(hash) with the returned value to tell
// whether the link was mutated in between.
func (s *Storage) GetByHashState(hash string) (*Link, uint64, error) {
	for {
		now := time.Now().Unix()

		s.mux.RLock()
		link, cached := s.cache[hash]
		generation := s.generations[hash]
		if cached {
			if isExpired(link, now) {
				s.mux.RUnlock()
				return nil, generation, s.expire(hash)
			}
			clone := cloneLink(link)
			s.mux.RUnlock()
			return clone, generation, nil
		}
		s.mux.RUnlock()

		link, err := s.back.GetByHash(hash)
		if err != nil {
			return nil, s.Generation(hash), err
		}
		if link == nil {
			return nil, generation, fberrors.ErrNotExist
		}

		if isExpired(link, time.Now().Unix()) {
			return nil, generation, s.expire(hash)
		}

		s.mux.Lock()
		// A Save/Delete may have changed the backend while we read it. Do not
		// publish a result from the old generation over the new one.
		if s.generations[hash] != generation {
			s.mux.Unlock()
			continue
		}
		clone := cloneLink(link)
		s.cache[hash] = clone
		s.mux.Unlock()
		return cloneLink(clone), generation, nil
	}
}

// Generation returns the mutation generation of a share's cached
// authorization. A changed generation means the link must be read again before
// its authorization result can be reused.
func (s *Storage) Generation(hash string) uint64 {
	s.mux.RLock()
	defer s.mux.RUnlock()
	return s.generations[hash]
}

// GetPermanent wraps a StorageBackend.GetPermanent
func (s *Storage) GetPermanent(path string, id uint) (*Link, error) {
	link, err := s.back.GetPermanent(path, id)
	if err != nil {
		return nil, err
	}
	s.remember([]*Link{link})
	return link, nil
}

// Gets wraps a StorageBackend.Gets
func (s *Storage) Gets(path string, id uint) ([]*Link, error) {
	links, err := s.back.Gets(path, id)

	if err != nil {
		return nil, err
	}

	links, err = s.pruneExpired(links)
	if err != nil {
		return nil, err
	}
	s.remember(links)
	return links, nil
}

// Save wraps a StorageBackend.Save
func (s *Storage) Save(l *Link) error {
	if err := s.back.Save(l); err != nil {
		return err
	}

	s.mux.Lock()
	s.cache[l.Hash] = cloneLink(l)
	s.generations[l.Hash] = s.nextGeneration()
	s.mux.Unlock()
	return nil
}

// Delete wraps a StorageBackend.Delete
func (s *Storage) Delete(hash string) error {
	if err := s.back.Delete(hash); err != nil {
		return err
	}

	s.mux.Lock()
	delete(s.cache, hash)
	s.generations[hash] = s.nextGeneration()
	s.mux.Unlock()
	return nil
}

func (s *Storage) DeleteWithPathPrefix(path string, userID uint) error {
	err := s.back.DeleteWithPathPrefix(path, userID)

	// The backend may have removed some or all matching links even when it
	// returns a joined error. Drop every cached authorization result: the ones
	// that are still present will be reloaded from the backend on the next
	// request, and the ones that were deleted will fail the lookup.
	s.mux.Lock()
	for hash := range s.cache {
		delete(s.cache, hash)
		s.generations[hash] = s.nextGeneration()
	}
	s.mux.Unlock()
	return err
}

func (s *Storage) pruneExpired(links []*Link) ([]*Link, error) {
	now := time.Now().Unix()
	kept := links[:0]
	for _, link := range links {
		if isExpired(link, now) {
			if err := s.Delete(link.Hash); err != nil {
				return nil, err
			}
			continue
		}
		kept = append(kept, link)
	}
	return kept, nil
}

func (s *Storage) expire(hash string) error {
	if err := s.back.Delete(hash); err != nil {
		return err
	}

	s.mux.Lock()
	delete(s.cache, hash)
	s.generations[hash] = s.nextGeneration()
	s.mux.Unlock()
	return fberrors.ErrNotExist
}

// remember refreshes the cached authorization result for links that were read
// through another storage consumer (listing, gets, permanent lookup). A
// different value is a mutation for the in-flight guards even when it did not
// go through Save, so it advances the generation as well.
func (s *Storage) remember(links []*Link) {
	s.mux.Lock()
	defer s.mux.Unlock()
	for _, link := range links {
		if link == nil {
			continue
		}
		clone := cloneLink(link)
		if cached, ok := s.cache[link.Hash]; ok && *cached == *clone {
			continue
		}
		s.cache[link.Hash] = clone
		s.generations[link.Hash] = s.nextGeneration()
	}
}

func (s *Storage) nextGeneration() uint64 {
	s.nextGen++
	return s.nextGen
}

func isExpired(link *Link, now int64) bool {
	return link.Expire != 0 && link.Expire <= now
}

func cloneLink(link *Link) *Link {
	if link == nil {
		return nil
	}
	clone := *link
	return &clone
}
