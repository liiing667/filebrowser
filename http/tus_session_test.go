package fbhttp

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// createRaw performs the TUS creation request and returns the full response so
// negative paths can assert on the status.
func (f *tusTestFixture) createRaw(t *testing.T, name string, length int, override string) *http.Response {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost,
		f.srv.URL+"/api/tus/"+name+"?override="+url.QueryEscape(override), http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Auth", f.token)
	req.Header.Set("Upload-Length", strconv.Itoa(length))

	res, err := f.client.Do(req)
	if err != nil {
		t.Fatalf("POST create: %v", err)
	}
	return res
}

// sessionID extracts the upload session from a Location URL.
func sessionID(t *testing.T, location string) string {
	t.Helper()

	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse Location %q: %v", location, err)
	}
	id := u.Query().Get(uploadSessionQuery)
	if id == "" {
		t.Fatalf("Location %q carries no %s", location, uploadSessionQuery)
	}
	return id
}

// patchAll streams payload to uploadURL in chunkSize PATCH requests and fails
// the test on any non-204 response.
func (f *tusTestFixture) patchAll(t *testing.T, uploadURL string, payload []byte, chunkSize int) {
	t.Helper()

	for offset := 0; offset < len(payload); {
		end := min(offset+chunkSize, len(payload))
		res, _ := f.patch(t, uploadURL, offset, payload[offset:end])
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			t.Fatalf("PATCH at offset %d: status %d body %q", offset, res.StatusCode, body)
		}
		offset = end
	}
}

// Success path 1: a multi-chunk upload that is interrupted and then resumed via
// a HEAD-driven offset, exactly like a browser refresh / network drop.
func TestTusSessionResumeAfterInterruption(t *testing.T) {
	const chunkSize = 32 * 1024
	const fileSize = chunkSize*2 + 99

	f := newTusTestFixture(t)
	payload := testPayload(fileSize)
	uploadURL := f.create(t, "resume-session.bin", fileSize)
	wantSession := sessionID(t, uploadURL)

	// Land the first chunk, then stop talking to the server: the client gave
	// up but the session and partial file stay cached.
	res, _ := f.patch(t, uploadURL, 0, payload[:chunkSize])
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("first PATCH: status %d", res.StatusCode)
	}

	// A fresh client session re-synchronises through HEAD and resumes from the
	// reported offset against the same upload session.
	req, err := http.NewRequest(http.MethodHead, uploadURL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Auth", f.token)
	headRes, err := f.client.Do(req)
	if err != nil {
		t.Fatalf("HEAD: %v", err)
	}
	headRes.Body.Close()
	if headRes.StatusCode != http.StatusOK {
		t.Fatalf("HEAD: status %d", headRes.StatusCode)
	}
	offset, err := strconv.Atoi(headRes.Header.Get("Upload-Offset"))
	if err != nil || offset != chunkSize {
		t.Fatalf("HEAD offset = %q, want %d", headRes.Header.Get("Upload-Offset"), chunkSize)
	}

	f.patchAll(t, uploadURL, payload[offset:], chunkSize)

	got, err := os.ReadFile(filepath.Join(f.scope, "resume-session.bin"))
	if err != nil {
		t.Fatalf("read uploaded file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("resumed upload differs from the source payload")
	}

	// Completion must have released the session.
	key := uploadKey{UserID: 1, Path: filepath.Join(f.scope, "resume-session.bin"), SessionID: wantSession}
	if _, err := f.cache.GetLength(key); err == nil {
		t.Fatal("session remained cached after completion")
	}
}

// Success path 2: overriding an already completed same-name file starts a new
// session and replaces the contents, while the old session cannot be revived.
func TestTusSessionOverrideStartsNewSession(t *testing.T) {
	const size = 4096

	f := newTusTestFixture(t)
	first := testPayload(size)
	firstURL := f.create(t, "override.bin", size)
	firstSession := sessionID(t, firstURL)
	f.patchAll(t, firstURL, first, 1024)

	// Second round with override=true: a brand-new session for the same path.
	res := f.createRaw(t, "override.bin", size, "true")
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("override create: status %d body %q", res.StatusCode, body)
	}
	secondURL := f.srv.URL + res.Header.Get("Location")
	secondSession := sessionID(t, secondURL)
	if secondSession == firstSession {
		t.Fatal("override reused the previous session id instead of minting a new one")
	}

	second := make([]byte, size)
	for i := range second {
		second[i] = byte((i * 7) % 251)
	}
	f.patchAll(t, secondURL, second, 2048)

	got, err := os.ReadFile(filepath.Join(f.scope, "override.bin"))
	if err != nil {
		t.Fatalf("read overridden file: %v", err)
	}
	if !bytes.Equal(got, second) {
		t.Fatal("override did not replace the file contents")
	}

	// The stale session id must no longer be serviceable.
	staleReq, err := http.NewRequest(http.MethodPatch, firstURL, strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	staleReq.Header.Set("X-Auth", f.token)
	staleReq.Header.Set("Content-Type", "application/offset+octet-stream")
	staleReq.Header.Set("Upload-Offset", "0")
	staleRes, err := f.client.Do(staleReq)
	if err != nil {
		t.Fatalf("stale PATCH: %v", err)
	}
	staleRes.Body.Close()
	if staleRes.StatusCode != http.StatusNotFound {
		t.Fatalf("stale session PATCH: status %d, want 404", staleRes.StatusCode)
	}
}

// The core guarantee: two clients creating an upload for the same target path
// concurrently resolve to exactly one committed session. The loser gets 409
// and its writes are rejected, so the winner's partial file is never corrupted.
func TestTusConcurrentSameNameOnlyOneSessionCommits(t *testing.T) {
	const chunkSize = 16 * 1024
	const fileSize = chunkSize * 4

	f := newTusTestFixture(t)
	payload := testPayload(fileSize)

	const contenders = 8
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		locations []string
		conflicts int
	)

	start := make(chan struct{})
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res := f.createRaw(t, "race.bin", fileSize, "false")
			defer res.Body.Close()
			_, _ = io.Copy(io.Discard, res.Body)
			mu.Lock()
			defer mu.Unlock()
			if res.StatusCode == http.StatusCreated {
				locations = append(locations, f.srv.URL+res.Header.Get("Location"))
			} else if res.StatusCode == http.StatusConflict {
				conflicts++
			} else {
				t.Errorf("unexpected create status %d", res.StatusCode)
			}
		}()
	}
	close(start)
	wg.Wait()

	if len(locations) != 1 {
		t.Fatalf("expected exactly 1 winning session, got %d (conflicts=%d)", len(locations), conflicts)
	}
	if conflicts != contenders-1 {
		t.Fatalf("expected %d conflicts, got %d", contenders-1, conflicts)
	}

	// The unique winner completes a clean multi-chunk upload.
	f.patchAll(t, locations[0], payload, chunkSize)
	got, err := os.ReadFile(filepath.Join(f.scope, "race.bin"))
	if err != nil {
		t.Fatalf("read race file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("winning session's file differs from the payload")
	}
}

// After the losing session has expired and its partial file been reaped, a new
// same-name creation takes over the path automatically — stale caches give way.
func TestTusExpiredSessionMakesWayAndCleansPartial(t *testing.T) {
	f := newTusTestFixture(t)

	partial := filepath.Join(f.scope, "stale.bin")
	firstURL := f.create(t, "stale.bin", 128)
	res, _ := f.patch(t, firstURL, 0, []byte("partial-data"))
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("partial PATCH: status %d", res.StatusCode)
	}
	if _, err := os.Stat(partial); err != nil {
		t.Fatalf("partial file missing: %v", err)
	}

	// While the session is alive, a second creation is refused and the partial
	// file stays byte-for-byte intact.
	refused := f.createRaw(t, "stale.bin", 256, "true")
	refused.Body.Close()
	if refused.StatusCode != http.StatusConflict {
		t.Fatalf("active-session create: status %d, want 409", refused.StatusCode)
	}
	if data, err := os.ReadFile(partial); err != nil || string(data) != "partial-data" {
		t.Fatalf("partial file was disturbed: %q err=%v", data, err)
	}

	// Shrink the live session's TTL (the production TTL is a fixed three
	// minutes) so the real background reaper, scoped removal callback and
	// occupancy release all run within the test window.
	mem, ok := f.cache.(*memoryUploadCache)
	if !ok {
		t.Fatalf("fixture cache is %T, want *memoryUploadCache", f.cache)
	}
	mem.mu.Lock()
	var active uploadKey
	for _, k := range mem.paths {
		active = k
	}
	mem.mu.Unlock()
	item := mem.cache.Get(active)
	if item == nil {
		t.Fatal("active session disappeared before its TTL was shortened")
	}
	mem.cache.Set(active, item.Value(), 50*time.Millisecond)

	// Expiry must remove both the cache occupancy and the abandoned partial
	// file through the scoped callback.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(partial); os.IsNotExist(err) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial file not cleaned after TTL expiry: %v", err)
	}

	// The new session now takes over and uploads successfully.
	secondURL := f.create(t, "stale.bin", 5)
	f.patchAll(t, secondURL, []byte("fresh"), 5)
	if data, err := os.ReadFile(partial); err != nil || string(data) != "fresh" {
		t.Fatalf("post-expiry upload content = %q err=%v", data, err)
	}
}

// A PATCH/HEAD carrying an unknown or missing session id is rejected with 404
// rather than silently attaching to whatever session happens to own the path.
func TestTusUnknownSessionRejected(t *testing.T) {
	f := newTusTestFixture(t)
	uploadURL := f.create(t, "guarded.bin", 16)

	u, err := url.Parse(uploadURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set(uploadSessionQuery, "deadbeefdeadbeefdeadbeefdeadbeef")
	u.RawQuery = q.Encode()
	forged := u.String()

	res, _ := f.patch(t, forged, 0, []byte("x"))
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("forged-session PATCH: status %d, want 404", res.StatusCode)
	}

	headReq, err := http.NewRequest(http.MethodHead, forged, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	headReq.Header.Set("X-Auth", f.token)
	headRes, err := f.client.Do(headReq)
	if err != nil {
		t.Fatalf("forged HEAD: %v", err)
	}
	headRes.Body.Close()
	if headRes.StatusCode != http.StatusNotFound {
		t.Fatalf("forged-session HEAD: status %d, want 404", headRes.StatusCode)
	}

	// The genuine session still works and owns the path.
	f.patchAll(t, uploadURL, []byte("0123456789abcdef"), 16)
}
