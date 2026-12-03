package fbhttp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/asdine/storm/v3"
	"github.com/golang-jwt/jwt/v5"

	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/storage/bolt"
	"github.com/filebrowser/filebrowser/v2/users"
)

// rulesScopeStorage builds a bolt storage with the given global rules and
// fully-specified users. Unlike scopedUserStorage, the real users.Storage is
// used: each user's absolute Scope makes users.User.Clean build its own
// confining ScopedFs, exactly as in production.
func rulesScopeStorage(t *testing.T, key []byte, globalRules []rules.Rule, us ...*users.User) *storage.Storage {
	t.Helper()
	db, err := storm.Open(filepath.Join(t.TempDir(), "fb-rules-scope.db"))
	if err != nil {
		t.Fatalf("failed to open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := bolt.NewStorage(db)
	if err != nil {
		t.Fatalf("failed to get storage: %v", err)
	}
	if err := st.Settings.Save(&settings.Settings{Key: key, Rules: globalRules}); err != nil {
		t.Fatalf("failed to save settings: %v", err)
	}
	for _, u := range us {
		if err := st.Users.Save(u); err != nil {
			t.Fatalf("failed to save user %q: %v", u.Username, err)
		}
	}
	return st
}

func signRulesToken(t *testing.T, id uint, perm users.Permissions, key []byte) string {
	t.Helper()
	claims := &authToken{
		User: userInfo{ID: id, Username: "u", Perm: perm},
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	if err != nil {
		t.Fatalf("failed to sign token: %v", err)
	}
	return signed
}

func serveRulesRequest(t *testing.T, h handleFunc, st *storage.Storage, srv *settings.Server, token, target string) *httptest.ResponseRecorder {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("X-Auth", token)
	}
	rec := httptest.NewRecorder()
	handle(h, "", st, srv).ServeHTTP(rec, req)
	return rec
}

type listedItem struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

func listItemNames(t *testing.T, rec *httptest.ResponseRecorder) map[string]listedItem {
	t.Helper()
	var listing struct {
		Items []listedItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listing); err != nil {
		t.Fatalf("failed to decode listing %q: %v", rec.Body.String(), err)
	}
	out := make(map[string]listedItem, len(listing.Items))
	for _, it := range listing.Items {
		out[it.Name] = it
	}
	return out
}

// TestRulePrecedenceSameNameAcrossUserScopes reproduces the reported symptom:
// the same virtual file name "/report.txt" lives in two users' roots but the
// per-user rules give opposite decisions (a user deny overriding a global
// allow). The list endpoint and the raw/content endpoint must reach the same
// decision for each user.
func TestRulePrecedenceSameNameAcrossUserScopes(t *testing.T) {
	root := t.TempDir()
	aliceScope := filepath.Join(root, "alice")
	bobScope := filepath.Join(root, "bob")
	for _, d := range []string{aliceScope, bobScope} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(aliceScope, "report.txt"), []byte("ALICE-REPORT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bobScope, "report.txt"), []byte("BOB-REPORT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aliceScope, "global-secret.txt"), []byte("A-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bobScope, "global-secret.txt"), []byte("B-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	key := []byte("rule-precedence-key")
	perm := users.Permissions{Download: true}
	// A global allow on the shared name plus a global deny on the shared
	// secret name. Alice's own rule turns the report into a deny, which must
	// win over the global allow; Bob has no user rule and stays allowed.
	globalRules := []rules.Rule{
		{Path: "/report.txt", Allow: true},
		{Path: "/global-secret.txt", Allow: false},
	}
	alice := &users.User{
		ID: 1, Username: "alice", Password: "pw", Perm: perm, Scope: aliceScope,
		Rules: []rules.Rule{{Path: "/report.txt", Allow: false}},
	}
	bob := &users.User{
		ID: 2, Username: "bob", Password: "pw", Perm: perm, Scope: bobScope,
	}
	st := rulesScopeStorage(t, key, globalRules, alice, bob)
	srv := &settings.Server{}
	tokenA := signRulesToken(t, 1, perm, key)
	tokenB := signRulesToken(t, 2, perm, key)

	t.Run("alice is denied her report in both list and download", func(t *testing.T) {
		rec := serveRulesRequest(t, resourceGetHandler, st, srv, tokenA, "/")
		if rec.Code != http.StatusOK {
			t.Fatalf("list root = %d body=%q; want 200", rec.Code, rec.Body.String())
		}
		items := listItemNames(t, rec)
		if _, ok := items["report.txt"]; ok {
			t.Errorf("list exposed rule-denied report.txt for alice: %+v", items["report.txt"])
		}
		if _, ok := items["global-secret.txt"]; ok {
			t.Errorf("list exposed globally denied global-secret.txt for alice")
		}

		if rec := serveRulesRequest(t, resourceGetHandler, st, srv, tokenA, "/report.txt"); rec.Code != http.StatusForbidden {
			t.Errorf("resource info /report.txt = %d; want 403", rec.Code)
		}
		raw := serveRulesRequest(t, rawHandler, st, srv, tokenA, "/report.txt")
		if raw.Code != http.StatusForbidden {
			t.Errorf("download /report.txt = %d body=%q; want 403", raw.Code, raw.Body.String())
		}
		if rec := serveRulesRequest(t, rawHandler, st, srv, tokenA, "/global-secret.txt"); rec.Code != http.StatusForbidden {
			t.Errorf("global deny /global-secret.txt = %d; want 403", rec.Code)
		}
	})

	t.Run("bob is allowed his report in both list and download", func(t *testing.T) {
		rec := serveRulesRequest(t, resourceGetHandler, st, srv, tokenB, "/")
		if rec.Code != http.StatusOK {
			t.Fatalf("list root = %d body=%q; want 200", rec.Code, rec.Body.String())
		}
		items := listItemNames(t, rec)
		item, ok := items["report.txt"]
		if !ok {
			t.Fatalf("list omitted allowed report.txt for bob: %v", items)
		}
		if item.Path != "/report.txt" {
			t.Errorf("listed path = %q; want /report.txt (same virtual identity as download)", item.Path)
		}
		if _, ok := items["global-secret.txt"]; ok {
			t.Errorf("list exposed globally denied global-secret.txt for bob")
		}

		if rec := serveRulesRequest(t, resourceGetHandler, st, srv, tokenB, "/report.txt"); rec.Code != http.StatusOK {
			t.Errorf("resource info /report.txt = %d body=%q; want 200", rec.Code, rec.Body.String())
		}
		raw := serveRulesRequest(t, rawHandler, st, srv, tokenB, "/report.txt")
		if raw.Code != http.StatusOK {
			t.Fatalf("download /report.txt = %d body=%q; want 200", raw.Code, raw.Body.String())
		}
		if got := raw.Body.String(); got != "BOB-REPORT" {
			t.Errorf("download body = %q; want BOB-REPORT", got)
		}
		if rec := serveRulesRequest(t, rawHandler, st, srv, tokenB, "/global-secret.txt"); rec.Code != http.StatusForbidden {
			t.Errorf("global deny /global-secret.txt = %d; want 403", rec.Code)
		}
	})
}

// TestRuleSymlinkTargetSharesDecision ensures a symlink whose lexical name is
// allowed cannot reach a path the rules deny. This is the list/download
// consistency invariant for links: the listing must omit the link and the
// content read must be rejected, for both a direct link and a nested chain.
func TestRuleSymlinkTargetSharesDecision(t *testing.T) {
	scope := t.TempDir()
	if err := os.WriteFile(filepath.Join(scope, "secret.txt"), []byte("SECRET-TARGET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "ok.txt"), []byte("OK-TARGET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scope, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(scope, "outer"), 0o755); err != nil {
		t.Fatal(err)
	}
	links := []struct {
		linkPath string // virtual path of the link inside the scope
		target   string // on-disk target relative to the containing directory
	}{
		{"/link", "secret.txt"},            // direct link to denied file
		{"/oklink", "ok.txt"},              // direct link to allowed file
		{"/inner/link2", "../secret.txt"},  // nested chain member
		{"/outer/link1", "../inner/link2"}, // nested chain: outer -> inner/link2 -> secret
	}
	for _, l := range links {
		diskLink := filepath.Join(scope, filepath.FromSlash(l.linkPath))
		if err := os.Symlink(l.target, diskLink); err != nil {
			t.Skipf("cannot create symlink %s: %v", l.linkPath, err)
		}
	}

	key := []byte("symlink-rule-key")
	perm := users.Permissions{Download: true}
	u := &users.User{
		ID: 1, Username: "u", Password: "pw", Perm: perm, Scope: scope,
		Rules: []rules.Rule{{Path: "/secret.txt", Allow: false}},
	}
	st := rulesScopeStorage(t, key, nil, u)
	srv := &settings.Server{}
	token := signRulesToken(t, 1, perm, key)

	deniedLinks := map[string]string{
		"/link":        "SECRET-TARGET",
		"/outer/link1": "SECRET-TARGET",
		"/inner/link2": "SECRET-TARGET",
	}
	for linkPath, secretBody := range deniedLinks {
		t.Run("denied target via "+linkPath, func(t *testing.T) {
			raw := serveRulesRequest(t, rawHandler, st, srv, token, linkPath)
			if raw.Code == http.StatusOK {
				t.Fatalf("VULNERABLE: GET %s through link to rule-denied target returned 200 body=%q", linkPath, raw.Body.String())
			}
			if raw.Code != http.StatusForbidden && raw.Code != http.StatusNotFound {
				t.Errorf("GET %s = %d; want 403 (or 404)", linkPath, raw.Code)
			}
			if raw.Body.String() == secretBody {
				t.Errorf("denied target content leaked through %s", linkPath)
			}
		})
	}

	t.Run("allowed link still downloads and lists", func(t *testing.T) {
		raw := serveRulesRequest(t, rawHandler, st, srv, token, "/oklink")
		if raw.Code != http.StatusOK {
			t.Fatalf("GET /oklink = %d body=%q; want 200", raw.Code, raw.Body.String())
		}
		if got := raw.Body.String(); got != "OK-TARGET" {
			t.Errorf("allowed link body = %q; want OK-TARGET", got)
		}
		rec := serveRulesRequest(t, resourceGetHandler, st, srv, token, "/")
		items := listItemNames(t, rec)
		if _, ok := items["oklink"]; !ok {
			t.Errorf("allowed symlink missing from root listing: %v", items)
		}
		if _, ok := items["link"]; ok {
			t.Errorf("link to denied target must be omitted from listing: %+v", items["link"])
		}
	})

	t.Run("nested link to denied target omitted from its directory listing", func(t *testing.T) {
		rec := serveRulesRequest(t, resourceGetHandler, st, srv, token, "/outer")
		if rec.Code != http.StatusOK {
			t.Fatalf("list /outer = %d body=%q", rec.Code, rec.Body.String())
		}
		items := listItemNames(t, rec)
		if _, ok := items["link1"]; ok {
			t.Errorf("nested link1 to denied target must be omitted: %+v", items["link1"])
		}

		rec = serveRulesRequest(t, resourceGetHandler, st, srv, token, "/inner")
		items = listItemNames(t, rec)
		if _, ok := items["link2"]; ok {
			t.Errorf("link2 to denied target must be omitted from /inner listing: %+v", items["link2"])
		}
	})
}

// TestRuleChangesTakeEffectWithoutRestart verifies O4: rules are read from the
// store on every request, so saving a new deny (the same write the settings
// API performs) changes later list and download results with no restart.
func TestRuleChangesTakeEffectWithoutRestart(t *testing.T) {
	scope := t.TempDir()
	if err := os.WriteFile(filepath.Join(scope, "report.txt"), []byte("CURRENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	key := []byte("hot-reload-key")
	perm := users.Permissions{Download: true}
	u := &users.User{ID: 1, Username: "u", Password: "pw", Perm: perm, Scope: scope}
	st := rulesScopeStorage(t, key, nil, u)
	srv := &settings.Server{}
	token := signRulesToken(t, 1, perm, key)

	assertReport := func(t *testing.T, wantStatus int, wantBody string) {
		t.Helper()
		raw := serveRulesRequest(t, rawHandler, st, srv, token, "/report.txt")
		if raw.Code != wantStatus {
			t.Errorf("download /report.txt = %d; want %d (body=%q)", raw.Code, wantStatus, raw.Body.String())
		}
		if wantBody != "" && raw.Body.String() != wantBody {
			t.Errorf("body = %q; want %q", raw.Body.String(), wantBody)
		}
		rec := serveRulesRequest(t, resourceGetHandler, st, srv, token, "/")
		items := listItemNames(t, rec)
		_, listed := items["report.txt"]
		if wantStatus == http.StatusForbidden && listed {
			t.Error("report.txt still listed after rule change to deny")
		}
		if wantStatus == http.StatusOK && !listed {
			t.Error("report.txt missing from listing while download allowed")
		}
	}

	t.Run("allowed before change", func(t *testing.T) { assertReport(t, http.StatusOK, "CURRENT") })

	if err := st.Settings.Save(&settings.Settings{
		Key:   key,
		Rules: []rules.Rule{{Path: "/report.txt", Allow: false}},
	}); err != nil {
		t.Fatalf("save deny settings: %v", err)
	}
	t.Run("denied after rule save without restart", func(t *testing.T) { assertReport(t, http.StatusForbidden, "") })

	if err := st.Settings.Save(&settings.Settings{Key: key}); err != nil {
		t.Fatalf("save cleared settings: %v", err)
	}
	t.Run("allowed again after rule removal", func(t *testing.T) { assertReport(t, http.StatusOK, "CURRENT") })
}

// TestHiddenFileDecisionStableAcrossPathVariants pins the hide-dotfiles policy
// against canonicalization variants and against a symlink alias of a dotfile.
func TestHiddenFileDecisionStableAcrossPathVariants(t *testing.T) {
	scope := t.TempDir()
	if err := os.WriteFile(filepath.Join(scope, ".hidden.txt"), []byte("HIDDEN"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".hidden.txt", filepath.Join(scope, "hl")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	key := []byte("hidden-key")
	perm := users.Permissions{Download: true}
	u := &users.User{ID: 1, Username: "u", Password: "pw", Perm: perm, Scope: scope, HideDotfiles: true}
	st := rulesScopeStorage(t, key, nil, u)
	srv := &settings.Server{}
	token := signRulesToken(t, 1, perm, key)

	for _, target := range []string{"/.hidden.txt", "/./.hidden.txt"} {
		raw := serveRulesRequest(t, rawHandler, st, srv, token, target)
		if raw.Code != http.StatusForbidden {
			t.Errorf("GET %s = %d body=%q; want 403 for hidden file", target, raw.Code, raw.Body.String())
		}
	}

	// A request whose server-side path retains a repeated leading separator
	// must still hit the hidden-file gate after canonicalization. Build the
	// request with an explicit URL.Path so NewRequest's authority parsing does
	// not reinterpret the double slash as a host.
	{
		req, _ := http.NewRequest(http.MethodGet, "/", http.NoBody)
		req.URL.Path = "//.hidden.txt"
		req.Header.Set("X-Auth", token)
		rec := httptest.NewRecorder()
		handle(rawHandler, "", st, srv).ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET //.hidden.txt = %d body=%q; want 403 for hidden file", rec.Code, rec.Body.String())
		}
	}

	// A symlink alias of a hidden target must not expose it through the link.
	raw := serveRulesRequest(t, rawHandler, st, srv, token, "/hl")
	if raw.Code == http.StatusOK && raw.Body.String() == "HIDDEN" {
		t.Errorf("VULNERABLE: symlink alias /hl exposed hidden target: %q", raw.Body.String())
	}

	rec := serveRulesRequest(t, resourceGetHandler, st, srv, token, "/")
	items := listItemNames(t, rec)
	if _, ok := items[".hidden.txt"]; ok {
		t.Error("hidden dotfile present in listing")
	}
	if _, ok := items["hl"]; ok {
		t.Error("symlink alias of hidden dotfile present in listing")
	}
}
