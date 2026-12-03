package fbhttp

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/users"
)

var errGSBSubtitleDisconnected = errors.New("client disconnected during subtitle response")
var errGSBSubtitleReadInterrupted = errors.New("subtitle source read interrupted")

func gsbSubtitleTestFile(t *testing.T, fs afero.Fs, name, content string) *files.FileInfo {
	t.Helper()
	if err := afero.WriteFile(fs, name, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	info, err := fs.Stat(name)
	if err != nil {
		t.Fatalf("stat %s: %v", name, err)
	}
	return &files.FileInfo{
		Fs:      fs,
		Path:    name,
		Name:    filepath.Base(name),
		Size:    info.Size(),
		ModTime: info.ModTime(),
		Mode:    info.Mode(),
	}
}

func gsbSubtitleTestRequest(path string) *http.Request {
	return httptest.NewRequest(http.MethodGet, path+"?inline=true", http.NoBody)
}

func gsbInvokeSubtitle(t *testing.T, file *files.FileInfo, req *http.Request) (*httptest.ResponseRecorder, int, error) {
	t.Helper()
	if req == nil {
		req = gsbSubtitleTestRequest(file.Path)
	}
	rec := httptest.NewRecorder()
	status, err := subtitleFileHandler(rec, req, file)
	return rec, status, err
}

func TestGSBSubtitleNormalizeBOMAndLineEndings(t *testing.T) {
	input := append([]byte{0xEF, 0xBB, 0xBF}, []byte("1\r\n00:00:01,000 --> 00:00:02,000\r\nFirst<br>Second<BR/>Third<br />Fourth\r\n\r\n")...)
	got := string(normalizeSRTContent(input))
	if strings.Contains(got, "\ufeff") {
		t.Fatalf("normalized content still contains BOM: %q", got)
	}
	if strings.Contains(got, "\r") {
		t.Fatalf("normalized content still contains CR: %q", got)
	}
	want := "1\n00:00:01,000 --> 00:00:02,000\nFirst\nSecond\nThird\nFourth\n\n"
	if got != want {
		t.Fatalf("normalizeSRTContent() = %q, want %q", got, want)
	}
}

func TestGSBSubtitleBOMSRTConvertsAndPreservesBreaks(t *testing.T) {
	content := string(append([]byte{0xEF, 0xBB, 0xBF}, []byte(
		"1\n"+
			"00:00:01,000 --> 00:00:02,000\n"+
			"First<br>Second<BR/>Third<br />\n\n")...))
	file := gsbSubtitleTestFile(t, afero.NewMemMapFs(), "/bom.srt", content)

	rec, status, err := gsbInvokeSubtitle(t, file, nil)
	if err != nil || status != 0 {
		t.Fatalf("BOM SRT conversion failed: status=%d err=%v", status, err)
	}
	body := rec.Body.String()
	if strings.Contains(body, "\ufeff") {
		t.Fatalf("WebVTT contains BOM: %q", body)
	}
	if !strings.Contains(body, "First\nSecond\nThird") {
		t.Fatalf("WebVTT did not preserve converted line breaks: %q", body)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/vtt" {
		t.Fatalf("Content-Type = %q, want text/vtt", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private" {
		t.Fatalf("Cache-Control = %q, want private", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "script-src 'none'") {
		t.Fatalf("CSP = %q, want script-src 'none'", got)
	}
}

func TestGSBSubtitleInvalidContentBadRequest(t *testing.T) {
	cases := map[string]string{
		"empty":               "",
		"bom only":            string([]byte{0xEF, 0xBB, 0xBF}),
		"plain text":          "this is not a subtitle\nanother line\n",
		"missing timing":      "1\nHello world\n\n",
		"bad timestamp":       "1\n00:00:01,000 --> not-a-time\nHello\n\n",
		"timing without text": "1\n00:00:01,000 --> 00:00:02,000\n\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			file := gsbSubtitleTestFile(t, afero.NewMemMapFs(), "/broken.srt", content)
			rec, status, err := gsbInvokeSubtitle(t, file, nil)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; err=%v body=%q", status, http.StatusBadRequest, err, rec.Body.String())
			}
			if err == nil {
				t.Fatal("expected an error for invalid subtitle content")
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("invalid subtitle published response body before error: %q", rec.Body.String())
			}
		})
	}

	t.Run("ass without events", func(t *testing.T) {
		content := "[Script Info]\nTitle: empty\n\n[Events]\n" +
			"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n"
		file := gsbSubtitleTestFile(t, afero.NewMemMapFs(), "/broken.ass", content)
		rec, status, err := gsbInvokeSubtitle(t, file, nil)
		if status != http.StatusBadRequest || err == nil {
			t.Fatalf("empty ASS: status=%d err=%v body=%q", status, err, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("empty ASS published body: %q", rec.Body.String())
		}
	})
}

func TestGSBSubtitleASSAndVTTPathsRemainCompatible(t *testing.T) {
	t.Run("ass converts to vtt", func(t *testing.T) {
		content := "[Script Info]\nTitle: Normal ASS\n\n" +
			"[Events]\n" +
			"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
			"Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,ASS hello\n"
		file := gsbSubtitleTestFile(t, afero.NewMemMapFs(), "/sample.ass", content)
		rec, status, err := gsbInvokeSubtitle(t, file, nil)
		if err != nil || status != 0 {
			t.Fatalf("ASS conversion failed: status=%d err=%v", status, err)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "WEBVTT") || !strings.Contains(body, "ASS hello") {
			t.Fatalf("ASS WebVTT output missing expected content: %q", body)
		}
	})

	t.Run("vtt is served unchanged", func(t *testing.T) {
		content := "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nOriginal VTT line\n"
		file := gsbSubtitleTestFile(t, afero.NewMemMapFs(), "/sample.vtt", content)
		rec, status, err := gsbInvokeSubtitle(t, file, nil)
		if err != nil || status != 0 {
			t.Fatalf("VTT serving failed: status=%d err=%v", status, err)
		}
		if got := rec.Body.String(); got != content {
			t.Fatalf("VTT body changed:\ngot  %q\nwant %q", got, content)
		}
	})
}

func TestGSBSubtitleHTTPErrorsAndRawDownload(t *testing.T) {
	key := []byte("subtitle-http-test-key")
	scope := t.TempDir()
	st := scopedUserStorage(t, scope, users.Permissions{Download: true}, key)
	token := signToken(t, users.Permissions{Download: true}, key)

	goodSRT := "1\n00:00:01,000 --> 00:00:02,000\nHTTP good subtitle\n\n"
	if err := os.WriteFile(filepath.Join(scope, "good.srt"), []byte(goodSRT), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "bad.srt"), []byte("garbage without cues\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	get := func(handler handleFunc, prefix, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
		req.Header.Set("X-Auth", token)
		rec := httptest.NewRecorder()
		handle(handler, prefix, st, &settings.Server{}).ServeHTTP(rec, req)
		return rec
	}

	bad := get(subtitleHandler, "/api/subtitle", "/api/subtitle/bad.srt?inline=true")
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid subtitle HTTP status = %d, want 400; body=%q", bad.Code, bad.Body.String())
	}
	if !strings.Contains(bad.Body.String(), "400 Bad Request") {
		t.Fatalf("error response did not use request-error status text: %q", bad.Body.String())
	}

	good := get(subtitleHandler, "/api/subtitle", "/api/subtitle/good.srt?inline=true")
	if good.Code != http.StatusOK {
		t.Fatalf("valid subtitle HTTP status = %d, want 200; body=%q", good.Code, good.Body.String())
	}
	if !strings.Contains(good.Body.String(), "HTTP good subtitle") {
		t.Fatalf("converted HTTP body missing cue: %q", good.Body.String())
	}

	raw := get(rawHandler, "/api/raw", "/api/raw/good.srt")
	if raw.Code != http.StatusOK {
		t.Fatalf("raw download status = %d, want 200; body=%q", raw.Code, raw.Body.String())
	}
	if raw.Body.String() != goodSRT {
		t.Fatalf("raw SRT download changed:\ngot  %q\nwant %q", raw.Body.String(), goodSRT)
	}
	if cd := raw.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("raw Content-Disposition = %q, want attachment", cd)
	}
}

func TestGSBSubtitleCacheCoalescesAndRetriesFailures(t *testing.T) {
	cache := newSubtitleVTTResultCache()
	key := "concurrent-key"
	var builds atomic.Int32
	release := make(chan struct{})
	build := func() ([]byte, error) {
		builds.Add(1)
		<-release
		return []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\ncached\n"), nil
	}

	const callers = 16
	var wg sync.WaitGroup
	results := make([][]byte, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = cache.GetOrBuild(key, build)
		}(i)
	}

	deadline := time.Now().Add(2 * time.Second)
	for builds.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("concurrent builds = %d, want exactly 1", got)
	}
	close(release)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
		if string(results[i]) != string(results[0]) {
			t.Fatalf("caller %d received divergent cached result", i)
		}
	}
	if _, err := cache.GetOrBuild(key, build); err != nil {
		t.Fatalf("cached hit failed: %v", err)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("cache hit triggered another build: builds=%d", got)
	}
	if cache.size() != 1 {
		t.Fatalf("cache size = %d, want 1", cache.size())
	}

	failureKey := "failure-key"
	var failureBuilds atomic.Int32
	failureBuild := func() ([]byte, error) {
		if failureBuilds.Add(1) == 1 {
			return nil, errGSBSubtitleReadInterrupted
		}
		return []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nrecovered\n"), nil
	}
	if _, err := cache.GetOrBuild(failureKey, failureBuild); !errors.Is(err, errGSBSubtitleReadInterrupted) {
		t.Fatalf("first failed build error = %v, want interruption", err)
	}
	recovered, err := cache.GetOrBuild(failureKey, failureBuild)
	if err != nil {
		t.Fatalf("retry after failure failed: %v", err)
	}
	if !strings.Contains(string(recovered), "recovered") {
		t.Fatalf("retry result = %q", recovered)
	}
	if got := failureBuilds.Load(); got != 2 {
		t.Fatalf("failure key builds = %d, want 2 (failed attempt plus retry)", got)
	}
}

func gsbLongSubtitleSRT(cues int, marker string) string {
	var b strings.Builder
	for i := 0; i < cues; i++ {
		start := time.Duration(i) * time.Second
		end := start + time.Second
		fmt.Fprintf(&b, "%d\n", i+1)
		fmt.Fprintf(&b, "%s --> %s\n", gsbFormatSRTTime(start), gsbFormatSRTTime(end))
		fmt.Fprintf(&b, "%s-%05d long cue text\n\n", marker, i)
	}
	return b.String()
}

func gsbFormatSRTTime(d time.Duration) string {
	hours := int(d.Hours())
	minutes := int(d.Minutes()) % 60
	seconds := int(d.Seconds()) % 60
	millis := int(d.Milliseconds()) % 1000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", hours, minutes, seconds, millis)
}

func TestGSBSubtitleConcurrentLongRequestsStable(t *testing.T) {
	const cues = 2500
	const marker = "LONGSUBTITLEMARKER"
	content := gsbLongSubtitleSRT(cues, marker)
	file := gsbSubtitleTestFile(t, afero.NewMemMapFs(), "/long.srt", content)

	const callers = 12
	var wg sync.WaitGroup
	bodies := make([]string, callers)
	statuses := make([]int, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			status, err := subtitleFileHandler(rec, gsbSubtitleTestRequest(file.Path), file)
			statuses[i] = status
			errs[i] = err
			if rec != nil {
				bodies[i] = rec.Body.String()
			}
		}(i)
	}
	wg.Wait()

	want := bodies[0]
	if want == "" || !strings.HasPrefix(want, "WEBVTT") {
		t.Fatalf("first long response is not complete WebVTT: %q", want[:min(100, len(want))])
	}
	if strings.Count(want, marker+"-") != cues {
		t.Fatalf("long VTT contains %d marker cues, want %d", strings.Count(want, marker+"-"), cues)
	}
	if !strings.Contains(want, marker+"-00000") || !strings.Contains(want, fmt.Sprintf("%s-%05d", marker, cues-1)) {
		t.Fatal("long VTT is missing first or last cue")
	}
	for i := 0; i < callers; i++ {
		if errs[i] != nil || statuses[i] != 0 {
			t.Fatalf("caller %d failed: status=%d err=%v", i, statuses[i], errs[i])
		}
		if bodies[i] != want {
			t.Fatalf("caller %d returned a different long VTT result", i)
		}
	}

	// A later duplicate request receives the same stable complete document.
	rec, status, err := gsbInvokeSubtitle(t, file, nil)
	if err != nil || status != 0 || rec.Body.String() != want {
		t.Fatalf("duplicate request did not return stable result: status=%d err=%v", status, err)
	}
}

type gsbPartialSubtitleWriter struct {
	*httptest.ResponseRecorder
	limit   int
	written int
}

func (w *gsbPartialSubtitleWriter) Write(p []byte) (int, error) {
	if w.written >= w.limit {
		return 0, errGSBSubtitleDisconnected
	}
	remaining := w.limit - w.written
	if len(p) > remaining {
		p = p[:remaining]
	}
	n, err := w.ResponseRecorder.Write(p)
	w.written += n
	if w.written >= w.limit {
		return n, errGSBSubtitleDisconnected
	}
	return n, err
}

func TestGSBSubtitleEarlyDisconnectKeepsRetryableResult(t *testing.T) {
	const cues = 3000
	const marker = "DISCONNECTMARKER"
	content := gsbLongSubtitleSRT(cues, marker)
	file := gsbSubtitleTestFile(t, afero.NewMemMapFs(), "/disconnect.srt", content)

	partial := &gsbPartialSubtitleWriter{
		ResponseRecorder: httptest.NewRecorder(),
		limit:            256,
	}
	req := gsbSubtitleTestRequest(file.Path)
	status, err := subtitleFileHandler(partial, req, file)
	if status != 0 || !errors.Is(err, errGSBSubtitleDisconnected) {
		t.Fatalf("disconnected delivery: status=%d err=%v, want wrapped disconnect error", status, err)
	}
	if partial.written > 256 || partial.Body.Len() > 256 {
		t.Fatalf("disconnected writer published %d bytes, expected at most 256", partial.Body.Len())
	}
	if strings.Contains(partial.Body.String(), marker+"-02999") {
		t.Fatal("partial response contained the final cue that should only exist in complete result")
	}

	for i := 0; i < 5; i++ {
		rec, status, retryErr := gsbInvokeSubtitle(t, file, nil)
		if retryErr != nil || status != 0 {
			t.Fatalf("retry %d after disconnect failed: status=%d err=%v", i, status, retryErr)
		}
		body := rec.Body.String()
		if !strings.HasPrefix(body, "WEBVTT") || !strings.Contains(body, fmt.Sprintf("%s-%05d", marker, cues-1)) {
			t.Fatalf("retry %d did not return the complete cached result", i)
		}
		if strings.Count(body, marker+"-") != cues {
			t.Fatalf("retry %d has %d cues, want %d", i, strings.Count(body, marker+"-"), cues)
		}
	}
}

type gsbInterruptingSubtitleFS struct {
	afero.Fs
	failAfter int64
}

func (fs *gsbInterruptingSubtitleFS) Open(name string) (afero.File, error) {
	file, err := fs.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return &gsbInterruptingSubtitleFile{File: file, remaining: fs.failAfter}, nil
}

type gsbInterruptingSubtitleFile struct {
	afero.File
	remaining int64
}

func (f *gsbInterruptingSubtitleFile) Read(p []byte) (int, error) {
	if f.remaining <= 0 {
		return 0, errGSBSubtitleReadInterrupted
	}
	if int64(len(p)) > f.remaining {
		p = p[:f.remaining]
	}
	n, err := f.File.Read(p)
	f.remaining -= int64(n)
	if err != nil {
		return n, err
	}
	if f.remaining <= 0 {
		return n, errGSBSubtitleReadInterrupted
	}
	return n, nil
}

func TestGSBSubtitleLargeReadInterruptionRetryable(t *testing.T) {
	content := gsbLongSubtitleSRT(1200, "READINTERRUPTMARKER")
	fs := afero.NewMemMapFs()
	good := gsbSubtitleTestFile(t, fs, "/large.srt", content)

	interrupted := *good
	interrupted.Fs = &gsbInterruptingSubtitleFS{Fs: fs, failAfter: 128}
	rec, status, err := gsbInvokeSubtitle(t, &interrupted, nil)
	if status != http.StatusInternalServerError {
		t.Fatalf("interrupted read status = %d, want 500", status)
	}
	if !errors.Is(err, errGSBSubtitleReadInterrupted) {
		t.Fatalf("interrupted read error = %v, want source interruption", err)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("interrupted read published response body: %q", rec.Body.String())
	}

	retry, status, err := gsbInvokeSubtitle(t, good, nil)
	if err != nil || status != 0 {
		t.Fatalf("retry after source interruption failed: status=%d err=%v", status, err)
	}
	if !strings.Contains(retry.Body.String(), "READINTERRUPTMARKER-01199") {
		t.Fatal("retry did not return the complete large subtitle")
	}
}

func TestGSBSubtitleRepeatedRequestsUseCache(t *testing.T) {
	oldCache := subtitleVTTResults
	cache := newSubtitleVTTResultCache()
	subtitleVTTResults = cache
	t.Cleanup(func() { subtitleVTTResults = oldCache })

	file := gsbSubtitleTestFile(t, afero.NewMemMapFs(), "/cached-repeat.srt",
		"1\n00:00:01,000 --> 00:00:02,000\nCached repeat cue\n\n")

	first, status, err := gsbInvokeSubtitle(t, file, nil)
	if err != nil || status != 0 {
		t.Fatalf("first cached request failed: status=%d err=%v", status, err)
	}
	if cache.size() != 1 {
		t.Fatalf("cache size after first request = %d, want 1", cache.size())
	}
	second, status, err := gsbInvokeSubtitle(t, file, nil)
	if err != nil || status != 0 {
		t.Fatalf("second cached request failed: status=%d err=%v", status, err)
	}
	if cache.size() != 1 {
		t.Fatalf("cache size after repeated request = %d, want 1", cache.size())
	}
	if second.Body.String() != first.Body.String() {
		t.Fatal("repeated cached response changed")
	}
}
