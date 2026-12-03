package diskcache

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/spf13/afero"
)

type FileCache struct {
	fs afero.Fs

	// granular locks
	scopedLocks struct {
		sync.Mutex
		sync.Once
		locks map[string]sync.Locker
	}
}

func New(fs afero.Fs, root string) *FileCache {
	return &FileCache{
		fs: afero.NewBasePathFs(fs, root),
	}
}

func (f *FileCache) Store(_ context.Context, key string, value []byte) error {
	mu := f.getScopedLocks(key)
	mu.Lock()
	defer mu.Unlock()

	fileName := f.getFileName(key)
	if err := f.fs.MkdirAll(filepath.Dir(fileName), 0700); err != nil {
		return err
	}

	// Publish through a temporary file in the same directory and an atomic
	// rename. A reader must never observe a partially written cache generation,
	// especially when a preview is republished concurrently after a replacement.
	tmp, err := afero.TempFile(f.fs, filepath.Dir(fileName), ".cache-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanupTemp := func() { _ = f.fs.Remove(tmpName) }

	if _, err := tmp.Write(value); err != nil {
		_ = tmp.Close()
		cleanupTemp()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanupTemp()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanupTemp()
		return err
	}
	if err := f.fs.Chmod(tmpName, 0700); err != nil {
		cleanupTemp()
		return err
	}
	if err := f.fs.Rename(tmpName, fileName); err != nil {
		cleanupTemp()
		return err
	}

	// Best-effort directory sync makes the rename durable after a crash. The
	// cache is reconstructible, so a sync failure does not invalidate the write.
	if dir, err := f.fs.Open(filepath.Dir(fileName)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}

	return nil
}

func (f *FileCache) Load(_ context.Context, key string) (value []byte, exist bool, err error) {
	mu := f.getScopedLocks(key)
	mu.Lock()
	defer mu.Unlock()

	r, ok, err := f.open(key)
	if err != nil || !ok {
		return nil, ok, err
	}
	defer r.Close()

	value, err = io.ReadAll(r)
	if err != nil {
		return nil, false, err
	}
	return value, true, nil
}

func (f *FileCache) Delete(_ context.Context, key string) error {
	mu := f.getScopedLocks(key)
	mu.Lock()
	defer mu.Unlock()

	fileName := f.getFileName(key)
	if err := f.fs.Remove(fileName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (f *FileCache) open(key string) (afero.File, bool, error) {
	fileName := f.getFileName(key)
	file, err := f.fs.Open(fileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return file, true, nil
}

// getScopedLocks pull lock from the map if found or create a new one
func (f *FileCache) getScopedLocks(key string) (lock sync.Locker) {
	f.scopedLocks.Do(func() { f.scopedLocks.locks = map[string]sync.Locker{} })

	f.scopedLocks.Lock()
	lock, ok := f.scopedLocks.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		f.scopedLocks.locks[key] = lock
	}
	f.scopedLocks.Unlock()

	return lock
}

func (f *FileCache) getFileName(key string) string {
	hasher := sha1.New()
	_, _ = hasher.Write([]byte(key))
	hash := hex.EncodeToString(hasher.Sum(nil))
	return fmt.Sprintf("%s/%s/%s", hash[:1], hash[1:3], hash)
}
