package fbhttp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/asticode/go-astisub"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
	"github.com/filebrowser/filebrowser/v2/files"
)

var (
	srtLineBreakTag = regexp.MustCompile(`(?i)<br(?:\s+[^>]*)?\s*/?>`)
	utf8BOM         = []byte{0xEF, 0xBB, 0xBF}

	// subtitleVTTResults is process-local and content-addressed. It only stores
	// complete conversions, so an interrupted or invalid build can never be
	// observed as a cached half VTT document.
	subtitleVTTResults = newSubtitleVTTResultCache()
)

var subtitleHandler = withUser(func(w http.ResponseWriter, r *http.Request, d *data) (int, error) {
	if !d.user.Perm.Download {
		return http.StatusAccepted, nil
	}

	file, err := files.NewFileInfo(&files.FileOptions{
		Fs:         d.user.Fs,
		Path:       r.URL.Path,
		Modify:     d.user.Perm.Modify,
		Expand:     false,
		ReadHeader: d.server.TypeDetectionByHeader,
		Checker:    d,
	})
	if err != nil {
		return errToStatus(err), err
	}

	if file.IsDir {
		return http.StatusBadRequest, nil
	}

	return subtitleFileHandler(w, r, file)
})

func subtitleFileHandler(w http.ResponseWriter, r *http.Request, file *files.FileInfo) (int, error) {
	// if its not a subtitle file, reject
	if !files.IsSupportedSubtitle(file.Name) {
		return http.StatusBadRequest, nil
	}

	ext := strings.ToLower(filepath.Ext(file.Name))

	// WebVTT is already the output format. Serve the original bytes through
	// the standard content handler so range/conditional behavior stays
	// identical to the previous endpoint.
	if ext == ".vtt" {
		return serveOriginalSubtitle(w, r, file)
	}

	fd, err := file.Fs.Open(file.Path)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	defer fd.Close()

	content, err := io.ReadAll(fd)
	if err != nil {
		// A source read interruption is a transport/storage failure, not an
		// invalid subtitle. Do not cache it; a later request retries from the
		// same file.
		return http.StatusInternalServerError, fmt.Errorf("reading subtitle %q: %w", file.Path, err)
	}

	var format string
	switch ext {
	case ".srt":
		format = "srt"
		content = normalizeSRTContent(content)
	case ".ass", ".ssa":
		format = strings.TrimPrefix(ext, ".")
		content = stripUTF8BOM(content)
	default:
		return http.StatusBadRequest, fmt.Errorf("%w: unsupported subtitle extension %q", fberrors.ErrInvalidRequestParams, ext)
	}

	cacheKey := subtitleCacheKey(format, content)
	vtt, err := subtitleVTTResults.GetOrBuild(cacheKey, func() ([]byte, error) {
		return convertSubtitleToWebVTT(format, content)
	})
	if err != nil {
		// Decode/validation failures are caused by the request's subtitle
		// content and must be reported as a client request error. No response
		// headers or body have been written yet.
		return http.StatusBadRequest, err
	}

	return serveConvertedSubtitle(w, r, file, vtt)
}

func serveOriginalSubtitle(w http.ResponseWriter, r *http.Request, file *files.FileInfo) (int, error) {
	fd, err := file.Fs.Open(file.Path)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	defer fd.Close()

	writeSubtitleResponseHeaders(w, r, file)
	w.Header().Set("Content-Type", "text/vtt")
	if err := serveSubtitleContent(w, r, file, fd); err != nil {
		// The status line and possibly partial bytes are already on the wire.
		// Returning the error lets the wrapper log the disconnect without
		// trying to send a second status; the original result remains complete
		// and retryable.
		return 0, err
	}
	return 0, nil
}

func serveConvertedSubtitle(w http.ResponseWriter, r *http.Request, file *files.FileInfo, vtt []byte) (int, error) {
	writeSubtitleResponseHeaders(w, r, file)
	// force type to text/vtt
	w.Header().Set("Content-Type", "text/vtt")

	if err := serveSubtitleContent(w, r, file, bytes.NewReader(vtt)); err != nil {
		return 0, err
	}
	return 0, nil
}

type subtitleWriteTracker struct {
	http.ResponseWriter
	writeErr error
}

func (w *subtitleWriteTracker) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

// serveSubtitleContent uses the standard content handler (ranges, conditional
// requests and chunked copying for large documents), while retaining any write
// error so an early client disconnect is visible to the handler. The cached
// complete VTT is never mutated by a failed delivery.
func serveSubtitleContent(w http.ResponseWriter, r *http.Request, file *files.FileInfo, content io.ReadSeeker) error {
	tracker := &subtitleWriteTracker{ResponseWriter: w}
	http.ServeContent(tracker, r, file.Name, file.ModTime, content)
	return tracker.writeErr
}

func writeSubtitleResponseHeaders(w http.ResponseWriter, r *http.Request, file *files.FileInfo) {
	setContentDisposition(w, r, file)
	w.Header().Add("Content-Security-Policy", `script-src 'none';`)
	w.Header().Set("Cache-Control", "private")
}

func convertSubtitleToWebVTT(format string, content []byte) ([]byte, error) {
	var (
		sub *astisub.Subtitles
		err error
	)

	switch format {
	case "srt":
		sub, err = astisub.ReadFromSRT(bytes.NewReader(content))
	case "ass", "ssa":
		sub, err = astisub.ReadFromSSA(bytes.NewReader(content))
	default:
		return nil, fmt.Errorf("%w: unsupported subtitle format %q", fberrors.ErrInvalidRequestParams, format)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", fberrors.ErrInvalidRequestParams, err)
	}
	if sub == nil || len(sub.Items) == 0 || !hasUsableSubtitleText(sub) {
		return nil, fmt.Errorf("%w: no valid subtitle cues with text", fberrors.ErrInvalidRequestParams)
	}

	var buf bytes.Buffer
	if err := sub.WriteToWebVTT(&buf); err != nil {
		return nil, fmt.Errorf("%w: %v", fberrors.ErrInvalidRequestParams, err)
	}
	vtt := buf.Bytes()
	if len(vtt) == 0 || !bytes.HasPrefix(vtt, []byte("WEBVTT")) {
		return nil, fmt.Errorf("%w: converted WebVTT is empty", fberrors.ErrInvalidRequestParams)
	}
	return vtt, nil
}

func hasUsableSubtitleText(sub *astisub.Subtitles) bool {
	for _, item := range sub.Items {
		if item != nil && strings.TrimSpace(item.String()) != "" {
			return true
		}
	}
	return false
}

func subtitleCacheKey(format string, content []byte) string {
	sum := sha256.Sum256(content)
	return "subtitle-vtt:" + format + ":" + hex.EncodeToString(sum[:])
}

func normalizeSRTContent(content []byte) []byte {
	content = stripUTF8BOM(content)
	content = bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
	content = bytes.ReplaceAll(content, []byte("\r"), []byte("\n"))
	return normalizeSRTLineBreaks(content)
}

func stripUTF8BOM(content []byte) []byte {
	return bytes.TrimPrefix(content, utf8BOM)
}

func normalizeSRTLineBreaks(content []byte) []byte {
	content = stripUTF8BOM(content)
	return srtLineBreakTag.ReplaceAll(content, []byte("\n"))
}
