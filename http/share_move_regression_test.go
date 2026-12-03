package fbhttp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/asdine/storm/v3"

	"github.com/filebrowser/filebrowser/v2/diskcache"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/share"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

func shareMoveTestStorage(t *testing.T, root string, key []byte) (*storage.Storage, *storm.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "filebrowser.db")
	db, err := storm.Open(dbPath)
	if err != nil {
		t.Fatalf("open storm db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("new storage: %v", err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: key}); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	return st, db
}

func serveShareMoveRequest(t *testing.T, handler http.Handler, method, target, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("X-Auth", token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeShareResponses(t *testing.T, rec *httptest.ResponseRecorder) []shareResponse {
	t.Helper()
	var links []shareResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &links); err != nil {
		t.Fatalf("decode share list %q: %v", rec.Body.String(), err)
	}
	return links
}

// The administrative file manager uses global, server-root-relative paths,
// while each non-admin share record is relative to that user's private scope.
// Renaming /users/alice/shared must rewrite Alice's recursive share records
// without touching Bob's identically named private share or a byte-prefix
// sibling.
func TestRenameUpdatesPrivateAndGlobalShareScopes(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	aliceScope := filepath.Join(root, "users", "alice")
	bobScope := filepath.Join(root, "users", "bob")
	for _, dir := range []string{
		filepath.Join(aliceScope, "shared", "dir"),
		filepath.Join(bobScope, "shared"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(aliceScope, "shared", "child.txt"):        "child",
		filepath.Join(aliceScope, "shared", "dir", "grand.txt"): "grand",
		filepath.Join(aliceScope, "shared-next.txt"):            "sibling",
		filepath.Join(bobScope, "shared", "secret.txt"):         "bob",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	key := []byte("share-move-test-key")
	st, db := shareMoveTestStorage(t, root, key)

	alicePerm := users.Permissions{Share: true, Download: true, Rename: true, Create: true, Modify: true}
	alice := &users.User{Username: "alice", Password: "pw", Scope: "/users/alice", Perm: alicePerm}
	if err := st.Users.Save(alice); err != nil {
		t.Fatalf("save alice: %v", err)
	}
	bobPerm := users.Permissions{Share: true, Download: true}
	bob := &users.User{Username: "bob", Password: "pw", Scope: "/users/bob", Perm: bobPerm}
	if err := st.Users.Save(bob); err != nil {
		t.Fatalf("save bob: %v", err)
	}
	adminPerm := users.Permissions{Admin: true, Share: true, Download: true, Rename: true, Create: true, Modify: true}
	admin := &users.User{Username: "admin", Password: "pw", Scope: "/", Perm: adminPerm}
	if err := st.Users.Save(admin); err != nil {
		t.Fatalf("save admin: %v", err)
	}

	links := []*share.Link{
		{Hash: "alice-root", UserID: alice.ID, Path: "/shared"},
		{Hash: "alice-child", UserID: alice.ID, Path: "/shared/child.txt"},
		{Hash: "alice-nested", UserID: alice.ID, Path: "/shared/dir/grand.txt"},
		{Hash: "alice-boundary", UserID: alice.ID, Path: "/shared-next.txt"},
		{Hash: "bob-root", UserID: bob.ID, Path: "/shared"},
		{Hash: "admin-global", UserID: admin.ID, Path: "/users/alice/shared"},
	}
	for _, link := range links {
		if err := st.Share.Save(link); err != nil {
			t.Fatalf("save share %s: %v", link.Hash, err)
		}
	}

	server := &settings.Server{Root: root}
	patchHandler := handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, server)
	adminToken := signShareTestToken(t, admin.ID, admin.Username, adminPerm, key)

	req := httptest.NewRequest(http.MethodPatch, "/users/alice/shared", nil)
	q := req.URL.Query()
	q.Set("action", "rename")
	q.Set("destination", "/users/alice/renamed")
	req.URL.RawQuery = q.Encode()
	req.Header.Set("X-Auth", adminToken)
	rec := httptest.NewRecorder()
	patchHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	for _, path := range []string{
		filepath.Join(aliceScope, "renamed", "child.txt"),
		filepath.Join(aliceScope, "renamed", "dir", "grand.txt"),
		filepath.Join(aliceScope, "shared-next.txt"),
		filepath.Join(bobScope, "shared", "secret.txt"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected path %s to exist: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(aliceScope, "shared")); !os.IsNotExist(err) {
		t.Errorf("old Alice directory still exists or stat error: %v", err)
	}

	wantPaths := map[string]string{
		"alice-root":     "/renamed",
		"alice-child":    "/renamed/child.txt",
		"alice-nested":   "/renamed/dir/grand.txt",
		"alice-boundary": "/shared-next.txt",
		"bob-root":       "/shared",
		"admin-global":   "/users/alice/renamed",
	}
	all, err := st.Share.All()
	if err != nil {
		t.Fatalf("list all shares: %v", err)
	}
	gotPaths := make(map[string]string, len(all))
	for _, link := range all {
		gotPaths[link.Hash] = link.Path
	}
	for hash, want := range wantPaths {
		if got := gotPaths[hash]; got != want {
			t.Errorf("share %s path = %q, want %q", hash, got, want)
		}
	}

	// The management list after a refresh must contain each hash once and the
	// rewritten paths.
	listHandler := handle(shareListHandler, "", st, server)
	adminList := serveShareMoveRequest(t, listHandler, http.MethodGet, "/shares", adminToken)
	if adminList.Code != http.StatusOK {
		t.Fatalf("admin share list = %d: %s", adminList.Code, adminList.Body.String())
	}
	adminLinks := decodeShareResponses(t, adminList)
	if len(adminLinks) != len(links) {
		t.Fatalf("admin list has %d links, want %d: %s", len(adminLinks), len(links), adminList.Body.String())
	}
	seenHashes := make(map[string]int, len(adminLinks))
	for _, link := range adminLinks {
		seenHashes[link.Hash]++
	}
	for hash, count := range seenHashes {
		if count != 1 {
			t.Errorf("admin list contains hash %s %d times", hash, count)
		}
	}

	// Alice reopening/refreshing her own share list sees only her private
	// records and their new scope-relative paths.
	aliceToken := signShareTestToken(t, alice.ID, alice.Username, alicePerm, key)
	aliceList := serveShareMoveRequest(t, listHandler, http.MethodGet, "/shares", aliceToken)
	if aliceList.Code != http.StatusOK {
		t.Fatalf("alice share list = %d: %s", aliceList.Code, aliceList.Body.String())
	}
	aliceLinks := decodeShareResponses(t, aliceList)
	if len(aliceLinks) != 4 {
		t.Fatalf("alice list has %d links, want 4: %s", len(aliceLinks), aliceList.Body.String())
	}
	alicePaths := map[string]bool{}
	for _, link := range aliceLinks {
		alicePaths[link.Path] = true
		if link.UserID != alice.ID {
			t.Errorf("Alice list contained link owned by %d", link.UserID)
		}
	}
	for _, want := range []string{"/renamed", "/renamed/child.txt", "/renamed/dir/grand.txt", "/shared-next.txt"} {
		if !alicePaths[want] {
			t.Errorf("Alice list missing rewritten path %q; got %v", want, alicePaths)
		}
	}

	// Reopen the durable database through a fresh storage handle, as a restart
	// would.
	if err := db.Close(); err != nil {
		t.Fatalf("close db before reopen: %v", err)
	}
	reopenedDB, err := storm.Open(filepath.Join(filepath.Dir(db.Path()), "filebrowser.db"))
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	t.Cleanup(func() { _ = reopenedDB.Close() })
	reopenedStore, err := bolt.NewStorage(reopenedDB)
	if err != nil {
		t.Fatalf("reopen storage: %v", err)
	}
	persisted, err := reopenedStore.Share.FindByUserID(alice.ID)
	if err != nil {
		t.Fatalf("read reopened Alice shares: %v", err)
	}
	persistedPaths := map[string]string{}
	for _, link := range persisted {
		persistedPaths[link.Hash] = link.Path
	}
	for hash, want := range map[string]string{
		"alice-root":  "/renamed",
		"alice-child": "/renamed/child.txt",
	} {
		if persistedPaths[hash] != want {
			t.Errorf("reopened share %s = %q, want %q", hash, persistedPaths[hash], want)
		}
	}
}

func TestRenameConcurrentMovesShareListHasNoDuplicates(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	const count = 24
	key := []byte("concurrent-share-move-key")
	st, _ := shareMoveTestStorage(t, root, key)
	perm := users.Permissions{Share: true, Download: true, Rename: true, Create: true, Modify: true}
	user := &users.User{Username: "mover", Password: "pw", Scope: "/", Perm: perm}
	if err := st.Users.Save(user); err != nil {
		t.Fatal(err)
	}

	links := make([]*share.Link, 0, count*2)
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("dir-%02d", i)
		dir := filepath.Join(root, name, "child")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		links = append(links,
			&share.Link{Hash: fmt.Sprintf("root-%02d", i), UserID: user.ID, Path: "/" + name},
			&share.Link{Hash: fmt.Sprintf("child-%02d", i), UserID: user.ID, Path: "/" + name + "/child/file.txt"},
		)
	}
	for _, link := range links {
		if err := st.Share.Save(link); err != nil {
			t.Fatalf("save %s: %v", link.Hash, err)
		}
	}

	server := &settings.Server{Root: root}
	handler := handle(resourcePatchHandler(diskcache.NewNoOp()), "", st, server)
	token := signShareTestToken(t, user.ID, user.Username, perm, key)

	var wg sync.WaitGroup
	statuses := make(chan int, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("dir-%02d", i)
			destination := fmt.Sprintf("moved-%02d", i)
			req := httptest.NewRequest(http.MethodPatch, "/"+name, nil)
			q := req.URL.Query()
			q.Set("action", "rename")
			q.Set("destination", "/"+destination)
			req.URL.RawQuery = q.Encode()
			req.Header.Set("X-Auth", token)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			statuses <- rec.Code
		}(i)
	}
	wg.Wait()
	close(statuses)

	for code := range statuses {
		if code != http.StatusOK {
			t.Fatalf("concurrent rename returned status %d", code)
		}
	}
	for i := 0; i < count; i++ {
		moved := filepath.Join(root, fmt.Sprintf("moved-%02d", i), "child", "file.txt")
		if _, err := os.Stat(moved); err != nil {
			t.Errorf("moved file %s missing: %v", moved, err)
		}
		old := filepath.Join(root, fmt.Sprintf("dir-%02d", i))
		if _, err := os.Stat(old); !os.IsNotExist(err) {
			t.Errorf("old directory %s still exists: %v", old, err)
		}
	}

	listHandler := handle(shareListHandler, "", st, server)
	rec := serveShareMoveRequest(t, listHandler, http.MethodGet, "/shares", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("list after concurrent moves = %d: %s", rec.Code, rec.Body.String())
	}
	list := decodeShareResponses(t, rec)
	if len(list) != len(links) {
		t.Fatalf("list length = %d, want %d; body=%s", len(list), len(links), rec.Body.String())
	}
	hashes := make(map[string]int, len(list))
	paths := make(map[string]bool, len(list))
	for _, link := range list {
		hashes[link.Hash]++
		paths[link.Path] = true
	}
	for hash, count := range hashes {
		if count != 1 {
			t.Errorf("hash %s duplicated %d times in share list", hash, count)
		}
	}
	for i := 0; i < count; i++ {
		rootPath := fmt.Sprintf("/moved-%02d", i)
		childPath := fmt.Sprintf("/moved-%02d/child/file.txt", i)
		if !paths[rootPath] {
			t.Errorf("share list missing %q; paths=%v", rootPath, paths)
		}
		if !paths[childPath] {
			t.Errorf("share list missing %q; paths=%v", childPath, paths)
		}
	}
}
