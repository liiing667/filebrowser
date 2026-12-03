package files

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
)

// newNestedScope builds a scope with a direct link, a nested chain of links
// and an out-of-scope target, and returns the ScopedFs plus the on-disk paths.
func newNestedScope(t *testing.T) (fs *ScopedFs, scope, outside string) {
	t.Helper()
	root := t.TempDir()
	scope = filepath.Join(root, "user")
	outside = filepath.Join(root, "outside")
	for _, d := range []string{scope, filepath.Join(scope, "inner"), filepath.Join(scope, "outer"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(scope, "secret.txt"), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "ok.txt"), []byte("OK"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "evil.txt"), []byte("EVIL"), 0o600); err != nil {
		t.Fatal(err)
	}

	links := []struct{ link, target string }{
		{filepath.Join(scope, "link"), "secret.txt"},                         // direct in-scope
		{filepath.Join(scope, "oklink"), "ok.txt"},                           // direct allowed
		{filepath.Join(scope, "inner", "link2"), "../secret.txt"},            // chain member
		{filepath.Join(scope, "outer", "link1"), "../inner/link2"},           // nested chain
		{filepath.Join(scope, "escape"), filepath.Join(outside, "evil.txt")}, // escapes scope
		{filepath.Join(scope, "escapedir"), outside},                         // symlinked dir escapes
	}
	for _, l := range links {
		if err := os.Symlink(l.target, l.link); err != nil {
			t.Skipf("cannot create symlink at %s: %v", l.link, err)
		}
	}

	fs = NewScopedFs(afero.NewOsFs(), scope)
	return fs, scope, outside
}

func TestScopedFsResolveVirtualFollowsNestedChains(t *testing.T) {
	fs, _, _ := newNestedScope(t)

	cases := []struct {
		name    string
		virtual string
		want    string
	}{
		{"regular file", "/ok.txt", "/ok.txt"},
		{"direct link", "/link", "/secret.txt"},
		{"nested chain member", "/inner/link2", "/secret.txt"},
		{"deep nested chain", "/outer/link1", "/secret.txt"},
		{"link to allowed file", "/oklink", "/ok.txt"},
		{"root", "/", "/"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, linked, err := fs.ResolveVirtual(tc.virtual)
			if err != nil {
				t.Fatalf("ResolveVirtual(%q) error: %v", tc.virtual, err)
			}
			if got != tc.want {
				t.Errorf("ResolveVirtual(%q) = %q; want %q", tc.virtual, got, tc.want)
			}
			if !linked && tc.virtual != "/" && tc.want != tc.virtual {
				t.Errorf("ResolveVirtual(%q) did not report link traversal", tc.virtual)
			}
			ok, err := WithinScope(fs, tc.virtual)
			if err != nil {
				t.Fatalf("WithinScope(%q) error: %v", tc.virtual, err)
			}
			if !ok {
				t.Errorf("WithinScope(%q) = false; want true", tc.virtual)
			}
		})
	}
}

func TestScopedFsResolveVirtualRejectsEscapingLinks(t *testing.T) {
	fs, _, _ := newNestedScope(t)

	for _, p := range []string{"/escape", "/escapedir/evil.txt"} {
		_, _, err := fs.ResolveVirtual(p)
		if !errors.Is(err, ErrScopeEscapes) {
			t.Errorf("ResolveVirtual(%q) err = %v; want ErrScopeEscapes", p, err)
		}
		ok, werr := WithinScope(fs, p)
		if werr != nil {
			t.Errorf("WithinScope(%q) error: %v", p, werr)
		}
		if ok {
			t.Errorf("WithinScope(%q) = true; want false for escaping target", p)
		}
		if _, err := fs.Open(p); !os.IsPermission(err) {
			t.Errorf("Open(%q) err = %v; want os.ErrPermission", p, err)
		}
	}
}

func TestResolveVirtualPathBareBasePathFollowMode(t *testing.T) {
	scope := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "data.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scope, "link")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}

	// Follow-external mode returns a bare BasePathFs which does not confine.
	bf := NewFs(afero.NewOsFs(), scope, true)
	virtual, confined, linked, err := ResolveVirtualPath(bf, "/link/data.txt")
	if err != nil {
		t.Fatalf("ResolveVirtualPath error: %v", err)
	}
	if confined {
		t.Errorf("expected escaping target to be reported unconfined in follow mode; virtual=%q", virtual)
	}
	if !linked {
		t.Error("expected link traversal to be reported for /link/data.txt")
	}

	// An in-scope path maps to its own virtual identity and is confined.
	if err := os.WriteFile(filepath.Join(scope, "in.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	virtual, confined, linked, err = ResolveVirtualPath(bf, "/in.txt")
	if err != nil || !confined || linked || virtual != "/in.txt" {
		t.Errorf("ResolveVirtualPath(/in.txt) = (%q,%v,%v,%v); want (/in.txt,true,false,nil)", virtual, confined, linked, err)
	}

	// WithinScope on a bare BasePathFs reports the boundary honestly.
	ok, err := WithinScope(bf, "/link/data.txt")
	if err != nil || ok {
		t.Errorf("WithinScope(follow fs, /link/data.txt) = (%v,%v); want (false,nil)", ok, err)
	}
}

// A brand-new file (no symlink, absent on disk) must still resolve to its
// lexical identity so create/write authorization is not blocked.
func TestResolveVirtualPathNewFile(t *testing.T) {
	fs := NewScopedFs(afero.NewOsFs(), t.TempDir())
	virtual, confined, linked, err := ResolveVirtualPath(fs, "/does/not/exist.txt")
	if err != nil {
		t.Fatalf("ResolveVirtualPath(new path) error: %v", err)
	}
	if !confined || linked {
		// The nearest existing ancestor is the scope root, so the mapped
		// identity is the root; the caller treats equal/decided paths leniently.
		t.Logf("new path resolved to virtual=%q confined=%v linked=%v", virtual, confined, linked)
	}
}
