package diskcache_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
)

var (
	errCacheWrite  = errors.New("injected temporary write failure")
	errCacheRename = errors.New("injected rename failure")
)

type scriptedFaultFS struct {
	afero.Fs
	failingWrites  atomic.Int32
	failingRenames atomic.Int32
}

func isCacheTempPath(name string) bool {
	return strings.HasPrefix(filepath.Base(filepath.FromSlash(name)), ".cache-")
}

func (f *scriptedFaultFS) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	file, err := f.Fs.OpenFile(name, flag, mode)
	if err != nil {
		return nil, err
	}
	if isCacheTempPath(name) && f.failingWrites.Add(-1) >= 0 {
		return &partialWriteFile{File: file, failAfter: 16, injected: errCacheWrite}, nil
	}
	return file, nil
}

func (f *scriptedFaultFS) Rename(oldName, newName string) error {
	if isCacheTempPath(oldName) && f.failingRenames.Add(-1) >= 0 {
		return errCacheRename
	}
	return f.Fs.Rename(oldName, newName)
}

type partialWriteFile struct {
	afero.File
	failAfter int
	injected  error
	used      bool
}

func (f *partialWriteFile) Write(p []byte) (int, error) {
	if f.used {
		return 0, f.injected
	}
	f.used = true
	if len(p) <= f.failAfter {
		return f.File.Write(p)
	}
	if _, err := f.File.Write(p[:f.failAfter]); err != nil {
		return 0, err
	}
	return f.failAfter, f.injected
}

func testCacheTargetPath(key string) string {
	hashBytes := sha1.Sum([]byte(key))
	hash := hex.EncodeToString(hashBytes[:])
	return filepath.Join("/cache", hash[:1], hash[1:3], hash)
}

func requireNoCacheTemporaryFiles(t *testing.T, fs afero.Fs, dir string) {
	t.Helper()
	entries, err := afero.ReadDir(fs, dir)
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), ".cache-"),
			"temporary cache file was not reclaimed: %s", entry.Name())
	}
}

func TestFileCacheFailedWritePreservesLastCompleteValueAndRetries(t *testing.T) {
	ctx := context.Background()
	mem := afero.NewMemMapFs()
	faultFS := &scriptedFaultFS{Fs: mem}
	cache := diskcache.New(faultFS, "/cache")
	key := "preview-write-failure"

	oldValue := bytes.Repeat([]byte("old-complete-preview-value-"), 48)
	require.NoError(t, cache.Store(ctx, key, oldValue))

	targetPath := testCacheTargetPath(key)
	shardDir := filepath.Dir(targetPath)

	newValue := bytes.Repeat([]byte("new-complete-preview-value-"), 48)
	faultFS.failingWrites.Store(1)
	err := cache.Store(ctx, key, newValue)
	require.ErrorIs(t, err, errCacheWrite)

	got, exists, err := cache.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	require.True(t, bytes.Equal(got, oldValue), "Load exposed %q after failed update", got)

	direct, err := afero.ReadFile(mem, targetPath)
	require.NoError(t, err)
	require.True(t, bytes.Equal(direct, oldValue), "direct reader exposed %q after failed update", direct)
	requireNoCacheTemporaryFiles(t, mem, shardDir)

	// The mutex was released by the failed request and the next attempt uses a
	// fresh temporary file rather than inheriting the failed write state.
	require.NoError(t, cache.Store(ctx, key, newValue))

	got, exists, err = cache.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	require.True(t, bytes.Equal(got, newValue))

	direct, err = afero.ReadFile(mem, targetPath)
	require.NoError(t, err)
	require.True(t, bytes.Equal(direct, newValue))
	requireNoCacheTemporaryFiles(t, mem, shardDir)
}

func TestFileCacheFailedRenamePreservesLastCompleteValueAndCleansTemp(t *testing.T) {
	ctx := context.Background()
	mem := afero.NewMemMapFs()
	faultFS := &scriptedFaultFS{Fs: mem}
	cache := diskcache.New(faultFS, "/cache")
	key := "preview-rename-failure"

	oldValue := []byte("old-value")
	require.NoError(t, cache.Store(ctx, key, oldValue))

	targetPath := testCacheTargetPath(key)
	shardDir := filepath.Dir(targetPath)
	newValue := []byte("new-value")

	faultFS.failingRenames.Store(1)
	err := cache.Store(ctx, key, newValue)
	require.ErrorIs(t, err, errCacheRename)

	got, exists, err := cache.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, oldValue, got)

	direct, err := afero.ReadFile(mem, targetPath)
	require.NoError(t, err)
	require.Equal(t, oldValue, direct)
	requireNoCacheTemporaryFiles(t, mem, shardDir)

	require.NoError(t, cache.Store(ctx, key, newValue))
	got, exists, err = cache.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, newValue, got)
	requireNoCacheTemporaryFiles(t, mem, shardDir)
}

func TestFileCacheConcurrentFailureReadersSeeOnlyOldOrNewCompleteValue(t *testing.T) {
	ctx := context.Background()
	mem := afero.NewMemMapFs()
	faultFS := &scriptedFaultFS{Fs: mem}
	cache := diskcache.New(faultFS, "/cache")
	key := "preview-concurrent-failure"

	oldValue := bytes.Repeat([]byte("old-generation-"), 64)
	newValue := bytes.Repeat([]byte("new-generation-"), 64)
	require.NoError(t, cache.Store(ctx, key, oldValue))
	targetPath := testCacheTargetPath(key)

	stop := make(chan struct{})
	var readerWG sync.WaitGroup
	var badMu sync.Mutex
	var badObservations []string

	for range 4 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}

				got, exists, err := cache.Load(ctx, key)
				if err != nil || !exists || (!bytes.Equal(got, oldValue) && !bytes.Equal(got, newValue)) {
					badMu.Lock()
					badObservations = append(badObservations, fmt.Sprintf("Load(exists=%v,err=%v): %q", exists, err, got))
					badMu.Unlock()
					return
				}

				direct, err := afero.ReadFile(mem, targetPath)
				if err != nil || (!bytes.Equal(direct, oldValue) && !bytes.Equal(direct, newValue)) {
					badMu.Lock()
					badObservations = append(badObservations, fmt.Sprintf("direct: %q err=%v", direct, err))
					badMu.Unlock()
					return
				}
			}
		}()
	}

	// The first three attempts fail while writing their temporary files. The
	// fourth attempt retries on the same key and publishes the complete value.
	faultFS.failingWrites.Store(3)
	for attempt := 0; attempt < 6; attempt++ {
		err := cache.Store(ctx, key, newValue)
		if attempt < 3 {
			require.ErrorIs(t, err, errCacheWrite)
			got, _, loadErr := cache.Load(ctx, key)
			require.NoError(t, loadErr)
			require.Equal(t, oldValue, got)
		} else {
			require.NoError(t, err)
		}
	}

	close(stop)
	readerWG.Wait()
	require.Empty(t, badObservations, "readers observed a mixed or partial cache generation: %v", badObservations)
	requireNoCacheTemporaryFiles(t, mem, filepath.Dir(targetPath))

	got, exists, err := cache.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, newValue, got)
}

func TestFileCacheConcurrentWritersSameKeyPublishCompleteGenerations(t *testing.T) {
	ctx := context.Background()
	mem := afero.NewMemMapFs()
	cache := diskcache.New(mem, "/cache")
	key := "preview-concurrent-writers"

	oldValue := []byte("old-concurrent-generation")
	require.NoError(t, cache.Store(ctx, key, oldValue))
	targetPath := testCacheTargetPath(key)

	const writers = 12
	const writesPerWriter = 20
	expected := make(map[string]struct{}, writers*writesPerWriter+1)
	expected[string(oldValue)] = struct{}{}
	values := make([][]byte, 0, writers*writesPerWriter)
	for writer := 0; writer < writers; writer++ {
		for i := 0; i < writesPerWriter; i++ {
			value := []byte(fmt.Sprintf("complete-writer-%02d-write-%03d-%s",
				writer, i, strings.Repeat("x", 48)))
			values = append(values, value)
			expected[string(value)] = struct{}{}
		}
	}

	stop := make(chan struct{})
	var readerWG sync.WaitGroup
	var badMu sync.Mutex
	var badObservations []string

	observe := func(source string, value []byte, exists bool, err error) {
		if err != nil || !exists {
			badMu.Lock()
			badObservations = append(badObservations, fmt.Sprintf("%s exists=%v err=%v", source, exists, err))
			badMu.Unlock()
			return
		}
		if _, ok := expected[string(value)]; !ok {
			badMu.Lock()
			badObservations = append(badObservations, fmt.Sprintf("%s observed unexpected generation %q", source, value))
			badMu.Unlock()
		}
	}

	for range 8 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				got, exists, err := cache.Load(ctx, key)
				observe("Load", got, exists, err)
				direct, err := afero.ReadFile(mem, targetPath)
				observe("direct-file", direct, true, err)
			}
		}()
	}

	var writerWG sync.WaitGroup
	for writer := 0; writer < writers; writer++ {
		writerWG.Add(1)
		go func(writer int) {
			defer writerWG.Done()
			for i := 0; i < writesPerWriter; i++ {
				value := values[writer*writesPerWriter+i]
				if err := cache.Store(ctx, key, value); err != nil {
					t.Errorf("concurrent Store(writer=%d, write=%d): %v", writer, i, err)
					return
				}
			}
		}(writer)
	}

	writerWG.Wait()
	close(stop)
	readerWG.Wait()
	require.Empty(t, badObservations)

	final, exists, err := cache.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	_, ok := expected[string(final)]
	require.True(t, ok, "final value %q is not one of the published complete generations", final)
}

func TestFileCacheHitDeleteAndDiskRestart(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	key := "restart-preview-key"
	value := bytes.Repeat([]byte("durable-complete-preview-"), 64)

	cache := diskcache.New(afero.NewOsFs(), cacheDir)
	require.NoError(t, cache.Store(ctx, key, value))

	got, exists, err := cache.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, value, got)

	missing, exists, err := cache.Load(ctx, "never-stored-key")
	require.NoError(t, err)
	require.False(t, exists)
	require.Nil(t, missing)

	// A new cache instance over the same directory is the disk-restart path.
	restarted := diskcache.New(afero.NewOsFs(), cacheDir)
	got, exists, err = restarted.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, value, got)

	hashBytes := sha1.Sum([]byte(key))
	hash := hex.EncodeToString(hashBytes[:])
	targetPath := filepath.Join(cacheDir, hash[:1], hash[1:3], hash)
	direct, err := os.ReadFile(targetPath)
	require.NoError(t, err)
	require.Equal(t, value, direct)

	require.NoError(t, restarted.Delete(ctx, key))
	got, exists, err = restarted.Load(ctx, key)
	require.NoError(t, err)
	require.False(t, exists)
	require.Nil(t, got)

	// Deleting an already absent key remains successful.
	require.NoError(t, restarted.Delete(ctx, key))

	// The same key can be written again after deletion and survive another
	// restart.
	replacement := []byte("after-delete")
	require.NoError(t, restarted.Store(ctx, key, replacement))
	again := diskcache.New(afero.NewOsFs(), cacheDir)
	got, exists, err = again.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, replacement, got)
}
