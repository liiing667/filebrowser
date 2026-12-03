package fbhttp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/img"
	"github.com/spf13/afero"
)

type gsb66282PreviewService struct {
	calls atomic.Int32
}

func (s *gsb66282PreviewService) FormatFromExtension(ext string) (img.Format, error) {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg":
		return img.FormatJpeg, nil
	case ".png":
		return img.FormatPng, nil
	default:
		return img.FormatJpeg, img.ErrUnsupportedFormat
	}
}

func (s *gsb66282PreviewService) Resize(_ context.Context, in io.Reader, _ int, _ int, out io.Writer, _ ...img.Option) error {
	s.calls.Add(1)
	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	_, err = out.Write(append([]byte("GSB66282-PREVIEW:"), data...))
	return err
}

func gsb66282ServePreview(
	cache FileCache,
	svc ImgService,
	fs afero.Fs,
	path string,
	size PreviewSize,
	enableThumbnails, resizePreview bool,
) ([]byte, error) {
	file := &files.FileInfo{
		Fs:        fs,
		Path:      path,
		Name:      filepath.Base(path),
		Extension: filepath.Ext(path),
		Type:      "image",
	}
	req := httptest.NewRequest(http.MethodGet, "/preview/"+size.String()+path+"?inline=true", http.NoBody)
	rec := httptest.NewRecorder()
	if status, err := handleImagePreview(rec, req, svc, cache, file, size, enableThumbnails, resizePreview); err != nil {
		return nil, fmt.Errorf("handler status=%d: %w", status, err)
	}
	if rec.Code != http.StatusOK {
		return nil, fmt.Errorf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes(), nil
}

func TestGSB66282ContentVersionedPreviewReplacesSameNameImage(t *testing.T) {
	root := t.TempDir()
	userRoot := filepath.Join(root, "user")
	if err := os.MkdirAll(userRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	fs := afero.NewBasePathFs(afero.NewOsFs(), userRoot)
	cache := diskcache.New(afero.NewOsFs(), filepath.Join(root, "cache"))
	svc := &gsb66282PreviewService{}

	oldJPEG := []byte("old-jpeg-generation-" + strings.Repeat("o", 32))
	if err := afero.WriteFile(fs, "/sample.jpg", oldJPEG, 0o644); err != nil {
		t.Fatal(err)
	}

	thumbOld, err := gsb66282ServePreview(cache, svc, fs, "/sample.jpg", PreviewSizeThumb, true, true)
	if err != nil {
		t.Fatalf("old thumb: %v", err)
	}
	if !bytes.Contains(thumbOld, oldJPEG) {
		t.Fatalf("old thumb = %q, want old content", thumbOld)
	}
	bigOld, err := gsb66282ServePreview(cache, svc, fs, "/sample.jpg", PreviewSizeBig, true, true)
	if err != nil {
		t.Fatalf("old big: %v", err)
	}
	if !bytes.Contains(bigOld, oldJPEG) {
		t.Fatalf("old big = %q, want old content", bigOld)
	}
	if got := svc.calls.Load(); got != 2 {
		t.Fatalf("render calls before replacement = %d, want 2", got)
	}

	newJPEG := []byte("new-jpeg-generation-" + strings.Repeat("n", 32))
	if _, err := writeFile(fs, "/sample.jpg", bytes.NewReader(newJPEG), 0o644, 0o755); err != nil {
		t.Fatalf("atomic replacement: %v", err)
	}
	// Deliberately move the timestamp backwards. The cache identity must be the
	// complete content hash, not ModTime.Unix().
	if err := os.Chtimes(filepath.Join(userRoot, "sample.jpg"), time.Unix(100, 0), time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}

	thumbNew, err := gsb66282ServePreview(cache, svc, fs, "/sample.jpg", PreviewSizeThumb, true, true)
	if err != nil {
		t.Fatalf("new thumb: %v", err)
	}
	if bytes.Contains(thumbNew, oldJPEG) || !bytes.Contains(thumbNew, newJPEG) {
		t.Fatalf("new thumb = %q, want only new generation", thumbNew)
	}
	bigNew, err := gsb66282ServePreview(cache, svc, fs, "/sample.jpg", PreviewSizeBig, true, true)
	if err != nil {
		t.Fatalf("new big: %v", err)
	}
	if bytes.Contains(bigNew, oldJPEG) || !bytes.Contains(bigNew, newJPEG) {
		t.Fatalf("new big = %q, want only new generation", bigNew)
	}
	if got := svc.calls.Load(); got != 4 {
		t.Fatalf("render calls after replacement = %d, want 4", got)
	}

	// The original download path bypasses preview cache and must read the
	// complete published replacement bytes.
	rawReq := httptest.NewRequest(http.MethodGet, "/raw/sample.jpg?inline=true", http.NoBody)
	rawRec := httptest.NewRecorder()
	rawFile := &files.FileInfo{
		Fs:        fs,
		Path:      "/sample.jpg",
		Name:      "sample.jpg",
		Extension: ".jpg",
	}
	if status, err := rawFileHandler(rawRec, rawReq, rawFile); err != nil {
		t.Fatalf("raw download after replacement status=%d: %v", status, err)
	}
	if rawRec.Code != http.StatusOK {
		t.Fatalf("raw download status=%d body=%q", rawRec.Code, rawRec.Body.String())
	}
	if !bytes.Equal(rawRec.Body.Bytes(), newJPEG) {
		t.Fatalf("raw download = %q, want complete new JPEG %q", rawRec.Body.Bytes(), newJPEG)
	}

	// A new cache instance over the same durable directory is a restart. The
	// content-versioned keys must still hit the complete published artifacts.
	restartedCache := diskcache.New(afero.NewOsFs(), filepath.Join(root, "cache"))
	restartedSvc := &gsb66282PreviewService{}
	thumbRestart, err := gsb66282ServePreview(restartedCache, restartedSvc, fs, "/sample.jpg", PreviewSizeThumb, true, true)
	if err != nil {
		t.Fatalf("restart thumb: %v", err)
	}
	if !bytes.Contains(thumbRestart, newJPEG) {
		t.Fatalf("restart thumb = %q, want new content", thumbRestart)
	}
	bigRestart, err := gsb66282ServePreview(restartedCache, restartedSvc, fs, "/sample.jpg", PreviewSizeBig, true, true)
	if err != nil {
		t.Fatalf("restart big: %v", err)
	}
	if !bytes.Contains(bigRestart, newJPEG) {
		t.Fatalf("restart big = %q, want new content", bigRestart)
	}
	if got := restartedSvc.calls.Load(); got != 0 {
		t.Fatalf("restarted cache rendered %d times, want cache hits only", got)
	}

	// PNG support and the existing thumbnail/resize switches must remain.
	pngContent := []byte("png-generation-" + strings.Repeat("p", 24))
	if err := afero.WriteFile(fs, "/sample.png", pngContent, 0o644); err != nil {
		t.Fatal(err)
	}
	rawThumbDisabled, err := gsb66282ServePreview(cache, svc, fs, "/sample.png", PreviewSizeThumb, false, true)
	if err != nil {
		t.Fatalf("thumbnail switch off: %v", err)
	}
	if !bytes.Equal(rawThumbDisabled, pngContent) {
		t.Fatalf("thumb switch off returned %q, want original PNG", rawThumbDisabled)
	}
	rawBigDisabled, err := gsb66282ServePreview(cache, svc, fs, "/sample.png", PreviewSizeBig, true, false)
	if err != nil {
		t.Fatalf("big resize switch off: %v", err)
	}
	if !bytes.Equal(rawBigDisabled, pngContent) {
		t.Fatalf("big switch off returned %q, want original PNG", rawBigDisabled)
	}
	pngPreview, err := gsb66282ServePreview(cache, svc, fs, "/sample.png", PreviewSizeThumb, true, true)
	if err != nil {
		t.Fatalf("PNG thumbnail: %v", err)
	}
	if !bytes.Contains(pngPreview, pngContent) {
		t.Fatalf("PNG preview = %q, want PNG content", pngPreview)
	}
}

func TestGSB66282PreviewCacheKeyUsesContentNotCoarseModTime(t *testing.T) {
	fs := afero.NewMemMapFs()
	path := "/image.jpg"
	if err := afero.WriteFile(fs, path, []byte("aaa"), 0o644); err != nil {
		t.Fatal(err)
	}
	file := &files.FileInfo{
		Fs:        fs,
		Path:      path,
		Name:      "image.jpg",
		Extension: ".jpg",
		Size:      3,
		ModTime:   time.Unix(123, 0),
	}
	oldKey := previewCacheKey(file, PreviewSizeThumb)

	if err := afero.WriteFile(fs, path, []byte("bbb"), 0o644); err != nil {
		t.Fatal(err)
	}
	newKey := previewCacheKey(file, PreviewSizeThumb)
	if oldKey == newKey {
		t.Fatalf("cache key did not change after same-size replacement: %s", oldKey)
	}
	if !strings.Contains(newKey, "sha256:") {
		t.Fatalf("content key %q does not bind a SHA-256 content version", newKey)
	}
}

func TestGSB66282ConcurrentReplacementsAndPreviewsStayOnCompleteGenerations(t *testing.T) {
	root := t.TempDir()
	userRoot := filepath.Join(root, "user")
	if err := os.MkdirAll(userRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	fs := afero.NewBasePathFs(afero.NewOsFs(), userRoot)
	path := "/concurrent.jpg"
	generation0 := bytes.Repeat([]byte("GENERATION-ZERO-"), 32)
	generation1 := bytes.Repeat([]byte("GENERATION-ONE--"), 32)
	if _, err := writeFile(fs, path, bytes.NewReader(generation0), 0o644, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := diskcache.New(afero.NewOsFs(), filepath.Join(root, "cache"))
	svc := &gsb66282PreviewService{}
	pathKey := filepath.Join(userRoot, "concurrent.jpg")

	var wg sync.WaitGroup
	var mu sync.Mutex
	var badBodies []string
	for worker := 0; worker < 10; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				generation := generation0
				if (worker+i)%2 == 1 {
					generation = generation1
				}

				unlock := previewPathGates.Lock(pathKey)
				_, err := writeFile(fs, path, bytes.NewReader(generation), 0o644, 0o755)
				unlock()
				if err != nil {
					t.Errorf("concurrent write: %v", err)
					return
				}

				body, err := gsb66282ServePreview(cache, svc, fs, path, PreviewSizeThumb, true, true)
				if err != nil {
					t.Errorf("concurrent preview: %v", err)
					return
				}
				if !bytes.Contains(body, generation0) && !bytes.Contains(body, generation1) {
					mu.Lock()
					badBodies = append(badBodies, string(body))
					mu.Unlock()
				}
			}
		}(worker)
	}
	wg.Wait()

	if len(badBodies) != 0 {
		t.Fatalf("observed %d mixed/incomplete preview generations; first=%q", len(badBodies), badBodies[0])
	}
}

func TestGSB66282DiskCacheStoreLoadDeleteRoundTrip(t *testing.T) {
	cache := diskcache.New(afero.NewMemMapFs(), "/cache")
	ctx := context.Background()
	value := bytes.Repeat([]byte("complete-cache-value-"), 16)
	if err := cache.Store(ctx, "generation-key", value); err != nil {
		t.Fatal(err)
	}
	got, ok, err := cache.Load(ctx, "generation-key")
	if err != nil || !ok {
		t.Fatalf("load ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got, value) {
		t.Fatalf("cached value length=%d, want %d", len(got), len(value))
	}
	if err := cache.Delete(ctx, "generation-key"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := cache.Load(ctx, "generation-key"); err != nil || ok {
		t.Fatalf("after delete ok=%v err=%v", ok, err)
	}
}
