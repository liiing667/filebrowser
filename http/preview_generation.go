package fbhttp

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"sync"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/spf13/afero"
)

// previewPathGate serializes the in-process part of a same-path replacement and
// preview snapshot. Content-addressed cache keys and atomic cache files are the
// cross-process/crash boundary; this gate prevents a local request from mixing
// two replacement generations while computing and publishing a preview.
type previewPathGate struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

var previewPathGates = &previewPathGate{locks: make(map[string]*sync.Mutex)}

func (g *previewPathGate) Lock(key string) func() {
	g.mu.Lock()
	mu, ok := g.locks[key]
	if !ok {
		mu = &sync.Mutex{}
		g.locks[key] = mu
	}
	g.mu.Unlock()

	mu.Lock()
	return mu.Unlock
}

func previewPathKey(file *files.FileInfo) string {
	return file.RealPath()
}

// openPreviewContent hashes the complete source and rewinds the same handle for
// image decoding. The cache version and the rendered bytes therefore refer to
// one open file generation even if another process replaces the path while the
// preview is being generated.
func openPreviewContent(file *files.FileInfo) (afero.File, string, os.FileInfo, error) {
	fd, err := file.Fs.Open(file.Path)
	if err != nil {
		return nil, "", nil, err
	}

	hash := sha256.New()
	if _, err := io.Copy(hash, fd); err != nil {
		_ = fd.Close()
		return nil, "", nil, err
	}
	if _, err := fd.Seek(0, io.SeekStart); err != nil {
		_ = fd.Close()
		return nil, "", nil, err
	}
	info, err := fd.Stat()
	if err != nil {
		_ = fd.Close()
		return nil, "", nil, err
	}

	return fd, hex.EncodeToString(hash.Sum(nil)), info, nil
}
