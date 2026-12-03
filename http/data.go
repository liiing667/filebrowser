package fbhttp

import (
	"errors"
	"log"
	"net/http"
	gopath "path"
	"strconv"

	"github.com/tomasen/realip"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/rules"
	"github.com/filebrowser/filebrowser/v2/runner"
	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/storage"
	"github.com/filebrowser/filebrowser/v2/users"
)

type handleFunc func(w http.ResponseWriter, r *http.Request, d *data) (int, error)

type data struct {
	*runner.Runner
	settings *settings.Settings
	server   *settings.Server
	store    *storage.Storage
	user     *users.User
	raw      interface{}

	// checkerPrefix is prepended to every path before evaluating rules. It is
	// set when the user's filesystem has been rebased onto a subdirectory (as
	// done for public shares), so that rules — which are relative to the user's
	// original scope — are still matched against the real path instead of the
	// rebased one. Empty for regular requests.
	checkerPrefix string
}

// Check implements rules.Checker.
func (d *data) Check(path string) bool {
	virtualPath := d.rulePath(path)

	// The hidden-file preference is a hard display/read gate evaluated on the
	// canonical virtual identity, so a path variant cannot dodge it.
	if d.user.HideDotfiles && rules.MatchHidden(virtualPath) {
		return false
	}

	// Global rules are applied first, then the user's own rules; a matching
	// user rule is the later decision and therefore wins (e.g. a per-user
	// deny overrides a global allow for the same virtual name).
	if !d.decideRules(virtualPath) {
		return false
	}

	// A symlink carries an allowed lexical name but may land on a different
	// identity that the rules (or the hidden-file preference) deny. Evaluate
	// the resolved target with the same decision so listings and content reads
	// can never disagree through a link, including nested chains.
	return d.checkResolvedIdentity(path, virtualPath)
}

// CheckRules reports whether the global and user rules allow path. Unlike
// Check, it ignores HideDotfiles: hiding dotfiles is a display preference, so
// it must not stop a user from operating on a tree that contains one.
func (d *data) CheckRules(path string) bool {
	return d.decideRules(d.rulePath(path))
}

// decideRules evaluates global rules followed by user rules against an
// already-canonical virtual path. Within each tier rules are applied in
// authoring order and the last matching rule wins; the user tier runs last, so
// a user decision always takes precedence over the global one.
func (d *data) decideRules(virtualPath string) bool {
	allow := true
	for _, rule := range d.settings.Rules {
		if rule.Matches(virtualPath, d.server.CaseInsensitiveFs) {
			allow = rule.Allow
		}
	}
	for _, rule := range d.user.Rules {
		if rule.Matches(virtualPath, d.server.CaseInsensitiveFs) {
			allow = rule.Allow
		}
	}
	return allow
}

// checkResolvedIdentity re-applies the hidden-file and rule decisions to the
// canonical virtual identity a symlink chain actually resolves to. It is a
// no-op for ordinary paths (the resolved identity equals the lexical one).
// Resolution failures for not-yet-existing paths leave the lexical decision in
// charge; scope escapes on a confining filesystem are denied here as well,
// matching the ScopedFs operation guard.
func (d *data) checkResolvedIdentity(reqPath, lexicalVirtual string) bool {
	targetVirtual, confined, linked, err := files.ResolveVirtualPath(d.user.Fs, reqPath)
	if err != nil {
		if errors.Is(err, files.ErrScopeEscapes) {
			return false
		}
		// The path may not exist yet (a create/rename target) or the
		// filesystem cannot resolve it; the lexical decision and the
		// filesystem layer own those cases.
		return true
	}
	if !linked || !confined {
		// Opt-in follow-external mode uses a bare BasePathFs; the administrator
		// explicitly accepted external targets, and ordinary paths need no
		// extra decision; keep the lexical decision in both cases.
		return true
	}
	targetRulePath := d.rulePath(targetVirtual)
	if targetRulePath == lexicalVirtual {
		return true
	}
	if d.user.HideDotfiles && rules.MatchHidden(targetRulePath) {
		return false
	}
	return d.decideRules(targetRulePath)
}

// rulePath canonicalizes path into the form the rules are written in.
func (d *data) rulePath(path string) string {
	// Rules are written as "/"-separated virtual paths, but callers hand us
	// paths built by the OS as well as ones taken from the request: afero.Walk
	// and filepath.Join use "\" on Windows, where the filesystem also treats it
	// as a separator. Canonicalize first so the authorization decision does not
	// depend on which separator the caller happened to use.
	path = slashClean(path)

	// When the filesystem has been rebased (e.g. a public share rooted at a
	// subdirectory), the incoming path is relative to that root. Resolve it
	// back to the user's original scope before matching rules, otherwise rules
	// targeting paths below the share root would be silently bypassed.
	if d.checkerPrefix != "" {
		path = rules.CanonicalPath(gopath.Join(d.checkerPrefix, path))
	}

	return path
}

func handle(fn handleFunc, prefix string, store *storage.Storage, server *settings.Server) http.Handler {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range globalHeaders {
			w.Header().Set(k, v)
		}

		settings, err := store.Settings.Get()
		if err != nil {
			log.Fatalf("ERROR: couldn't get settings: %v\n", err)
			return
		}

		status, err := fn(w, r, &data{
			Runner:   &runner.Runner{Enabled: server.EnableExec, Settings: settings},
			store:    store,
			settings: settings,
			server:   server,
		})

		if status >= 400 || err != nil {
			clientIP := realip.FromRequest(r)
			log.Printf("%s: %v %s %v", r.URL.Path, status, clientIP, err)
		}

		if status != 0 {
			txt := http.StatusText(status)
			if status == http.StatusBadRequest && err != nil {
				txt += " (" + err.Error() + ")"
			}
			http.Error(w, strconv.Itoa(status)+" "+txt, status)
			return
		}
	})

	return stripPrefix(prefix, handler)
}
