package rules

import "testing"

func TestCanonicalPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty becomes root", "", "/"},
		{"root", "/", "/"},
		{"already canonical", "/uploads/file.txt", "/uploads/file.txt"},
		{"missing leading slash", "uploads/file.txt", "/uploads/file.txt"},
		{"dot segment", "/uploads/./file.txt", "/uploads/file.txt"},
		{"parent segment", "/uploads/../secret.txt", "/secret.txt"},
		{"repeated separators", "/uploads//file.txt", "/uploads/file.txt"},
		{"trailing slash on file", "/uploads/file.txt/", "/uploads/file.txt"},
		{"root trailing slash", "//", "/"},
		// Backslashes are ordinary filename characters on the slash-only
		// virtual identity; host-separator conversion happens before this.
		{"backslash is a name char", `/a\b/secret.txt`, `/a\b/secret.txt`},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := CanonicalPath(tc.in); got != tc.want {
				t.Errorf("CanonicalPath(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Canonicalization must not change rule decisions: the same rule matches the
// canonical form whether the caller spelled the path with a dot segment or
// repeated separators.
func TestCanonicalPathKeepsRuleDecisionStable(t *testing.T) {
	t.Parallel()

	r := &Rule{Path: "/secret.txt", Allow: false}
	for _, p := range []string{"/secret.txt", "/./secret.txt", "/a/../secret.txt", "//secret.txt"} {
		canonical := CanonicalPath(p)
		if !r.Matches(canonical, false) {
			t.Errorf("rule /secret.txt does not match canonical %q of %q", canonical, p)
		}
	}
}
