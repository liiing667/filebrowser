package files

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/afero"
)

// ScopedFs is an afero.Fs that confines every operation to a base directory and
// refuses to follow a symbolic link whose on-disk target resolves outside that
// base. It wraps an *afero.BasePathFs — which already provides the lexical
// confinement — and adds a per-operation scope check on every call that would
// dereference a symlink at the OS layer (open, stat, lstat, chmod, …).
type ScopedFs struct {
	base *afero.BasePathFs
}

var (
	_ afero.Fs      = (*ScopedFs)(nil)
	_ afero.Lstater = (*ScopedFs)(nil)
)

// maxSymlinkHops bounds how many dangling symlinks within() will follow before
// giving up, so a pathological chain cannot loop forever. It mirrors the kernel
// MAXSYMLINKS limit; the operation is rejected once the bound is exceeded.
const maxSymlinkHops = 255

func NewScopedFs(source afero.Fs, path string) *ScopedFs {
	if s, ok := source.(*ScopedFs); ok {
		source = s.base
	}
	return &ScopedFs{base: afero.NewBasePathFs(source, path).(*afero.BasePathFs)}
}

// NewFs builds a user filesystem rooted at path. When followExternal is true it
// returns a bare BasePathFs, so symlinks whose target resolves outside the scope
// are followed; otherwise it returns a ScopedFs that refuses to follow them.
func NewFs(source afero.Fs, path string, followExternal bool) afero.Fs {
	if followExternal {
		return afero.NewBasePathFs(source, path)
	}
	return NewScopedFs(source, path)
}

// BasePath returns the underlying *afero.BasePathFs of a user filesystem built
// by NewFs, whether it is a *ScopedFs or a bare *afero.BasePathFs, or nil if it
// is neither.
func BasePath(fs afero.Fs) *afero.BasePathFs {
	switch f := fs.(type) {
	case *ScopedFs:
		return f.BasePathFs()
	case *afero.BasePathFs:
		return f
	}
	return nil
}

// BasePathFs returns the underlying *afero.BasePathFs.
func (s *ScopedFs) BasePathFs() *afero.BasePathFs { return s.base }

// RealPath resolves a scoped path to the real on-disk path by delegating to
// the underlying BasePathFs. This is needed by callers that need the actual
// filesystem path (e.g. disk.UsageWithContext).
func (s *ScopedFs) RealPath(name string) (string, error) {
	return s.base.RealPath(name)
}

// guard returns an error if name's on-disk target resolves outside the scope.
func (s *ScopedFs) guard(name string) error {
	ok, err := s.within(name)
	if err != nil {
		return err
	}
	if !ok {
		return os.ErrPermission
	}
	return nil
}

// ErrScopeEscapes marks a resolved path that leaves the root of a confining
// ScopedFs.
var ErrScopeEscapes = errors.New("resolved path escapes the scoped filesystem root")

// resolve follows symbolic links in p and returns the final resolved on-disk
// path together with the real (symlink-resolved) scoped root. It is the shared
// core of within and ScopedFs.ResolveVirtual.
//
// Paths that do not exist yet (e.g. a brand-new file being created) are
// validated against their nearest existing ancestor, so legitimate new files
// are always allowed. A dangling symlink — a link whose target does not exist
// yet — is the exception: it is followed to where it points and validated
// there, so a write cannot dereference the link to create a file outside the
// scope. Nested chains are followed hop by hop up to maxSymlinkHops.
func (s *ScopedFs) resolve(p string) (resolved, root string, linked bool, err error) {
	root, err = filepath.EvalSymlinks(afero.FullBaseFsPath(s.base, "/"))
	if err != nil {
		return "", "", false, err
	}

	target := afero.FullBaseFsPath(s.base, p)
	// Detect symlink components on the lexical path up front (the successful
	// EvalSymlinks below hides which components were links).
	linked = diskPathHasSymlink(afero.FullBaseFsPath(s.base, "/"), target)
	resolved, err = filepath.EvalSymlinks(target)
	// When target does not resolve, work out where the operation would actually
	// land. A non-existent regular path resolves to the file that would be
	// created inside its containing directory, so walk up to the nearest
	// existing ancestor and validate that. But when target itself is a dangling
	// symlink, follow it one level instead: validating its lexical parent would
	// wrongly accept a link pointing outside the scope, letting a write follow
	// the link and create the file out of bounds.
	for hops := 0; errors.Is(err, fs.ErrNotExist); {
		if fi, lerr := os.Lstat(target); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			linked = true
			hops++
			if hops > maxSymlinkHops {
				return "", root, linked, os.ErrPermission
			}
			dest, rerr := os.Readlink(target)
			if rerr != nil {
				return "", root, linked, rerr
			}
			if !filepath.IsAbs(dest) {
				// Resolve the link relative to the directory that really contains
				// it, not its lexical parent: a symlinked ancestor could otherwise
				// shift the computed target back into scope while the real write
				// lands outside it. The parent is guaranteed to resolve here
				// because os.Lstat above already traversed it.
				base, berr := filepath.EvalSymlinks(filepath.Dir(target))
				if berr != nil {
					return "", root, linked, berr
				}
				dest = filepath.Join(base, dest)
			}
			target = filepath.Clean(dest)
		} else {
			parent := filepath.Dir(target)
			if parent == target {
				break
			}
			target = parent
		}
		resolved, err = filepath.EvalSymlinks(target)
	}
	if err != nil {
		return "", root, linked, err
	}
	return resolved, root, linked, nil
}

// within reports whether the on-disk target of p — after resolving any symbolic
// links, including nested chains — stays within the scoped root. It exists to
// stop a symlink that lives lexically inside the scope but points outside it
// from being followed for reads, writes, or shares.
func (s *ScopedFs) within(p string) (bool, error) {
	resolved, root, _, err := s.resolve(p)
	if err != nil {
		return false, err
	}

	// Compare against root with a trailing separator so a sibling like
	// "/srvother" is not treated as being inside "/srv". When root is itself the
	// filesystem boundary (e.g. "/"), it already ends in a separator, so avoid
	// producing "//" — which no path would match — and accept any path under it.
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}

	return resolved == root || strings.HasPrefix(resolved, prefix), nil
}

// ResolveVirtual returns the canonical slash-separated virtual path of the
// target p actually resolves to, relative to the scoped root. Unlike the
// lexical name a caller handed in, this identity follows nested symlink
// chains, so rule and hidden-file checks can be applied to the file that will
// really be read. When the resolved target escapes the scope it returns
// ErrScopeEscapes.
func (s *ScopedFs) ResolveVirtual(p string) (string, bool, error) {
	resolved, root, linked, err := s.resolve(p)
	if err != nil {
		return "", false, err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return "", linked, err
	}
	if rel == "." {
		return "/", linked, nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", linked, ErrScopeEscapes
	}
	return "/" + filepath.ToSlash(rel), linked, nil
}

// WithinScope reports whether p's resolved target stays within fsys's root.
// It is the scope-aware successor of the historical files.WithinScope helper
// and supports both the confining ScopedFs and a bare afero.BasePathFs (used
// when FollowExternalSymlinks is enabled). Filesystems without a scope layer
// are considered in-scope.
func WithinScope(fsys afero.Fs, p string) (bool, error) {
	switch f := fsys.(type) {
	case *ScopedFs:
		return f.within(p)
	case *afero.BasePathFs:
		_, confined, _, err := resolveBasePathVirtual(f, p)
		if err != nil {
			return false, err
		}
		return confined, nil
	default:
		return true, nil
	}
}

// ResolveVirtualPath maps a virtual path to the canonical virtual identity of
// the file it resolves to through symlinks, relative to fsys's root. The
// boolean reports whether the target stays inside the root; a confining
// ScopedFs reports ErrScopeEscapes instead of an out-of-root identity.
func ResolveVirtualPath(fsys afero.Fs, p string) (virtual string, confined bool, linked bool, err error) {
	switch f := fsys.(type) {
	case *ScopedFs:
		v, l, err := f.ResolveVirtual(p)
		if errors.Is(err, ErrScopeEscapes) {
			return "", false, l, ErrScopeEscapes
		}
		if err != nil {
			return "", false, l, err
		}
		return v, true, l, nil
	case *afero.BasePathFs:
		v, c, l, err := resolveBasePathVirtual(f, p)
		return v, c, l, err
	default:
		// No scope/symlink layer to inspect: the cleaned lexical name is the
		// only identity available.
		return canonicalSlash(p), true, false, nil
	}
}

// resolveBasePathVirtual resolves p inside a bare BasePathFs and maps the real
// target back to a slash virtual path relative to the base root.
func resolveBasePathVirtual(b *afero.BasePathFs, p string) (string, bool, bool, error) {
	root := afero.FullBaseFsPath(b, "/")
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	target := afero.FullBaseFsPath(b, p)
	linked := diskPathHasSymlink(afero.FullBaseFsPath(b, "/"), target)
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", false, linked, err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return "", false, linked, err
	}
	if rel == "." {
		return "/", true, linked, nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "/" + filepath.ToSlash(rel), false, linked, nil
	}
	return "/" + filepath.ToSlash(rel), true, linked, nil
}

// diskPathHasSymlink reports whether any component of full below root is a
// symbolic link. Components that do not exist yet make the answer false for
// the not-yet-created tail; the resolution loop handles dangling links.
func diskPathHasSymlink(root, full string) bool {
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	cur := root
	for _, comp := range strings.Split(filepath.ToSlash(rel), "/") {
		if comp == "" || comp == "." {
			continue
		}
		cur = filepath.Join(cur, comp)
		fi, lerr := os.Lstat(cur)
		if lerr != nil {
			return false
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// canonicalSlash normalizes a virtual name to an absolute slash path.
func canonicalSlash(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func (s *ScopedFs) Create(name string) (afero.File, error) {
	if err := s.guard(name); err != nil {
		return nil, err
	}
	return s.base.Create(name)
}

func (s *ScopedFs) Mkdir(name string, perm os.FileMode) error {
	if err := s.guard(name); err != nil {
		return err
	}
	return s.base.Mkdir(name, perm)
}

func (s *ScopedFs) MkdirAll(path string, perm os.FileMode) error {
	if err := s.guard(path); err != nil {
		return err
	}
	return s.base.MkdirAll(path, perm)
}

func (s *ScopedFs) Open(name string) (afero.File, error) {
	if err := s.guard(name); err != nil {
		return nil, err
	}
	return s.base.Open(name)
}

func (s *ScopedFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if err := s.guard(name); err != nil {
		return nil, err
	}
	return s.base.OpenFile(name, flag, perm)
}

func (s *ScopedFs) Remove(name string) error {
	if err := s.guard(name); err != nil {
		return err
	}
	return s.base.Remove(name)
}

func (s *ScopedFs) RemoveAll(path string) error {
	if err := s.guard(path); err != nil {
		return err
	}
	return s.base.RemoveAll(path)
}

func (s *ScopedFs) Rename(oldname, newname string) error {
	if err := s.guard(oldname); err != nil {
		return err
	}
	if err := s.guard(newname); err != nil {
		return err
	}
	return s.base.Rename(oldname, newname)
}

func (s *ScopedFs) Stat(name string) (os.FileInfo, error) {
	if err := s.guard(name); err != nil {
		return nil, err
	}
	return s.base.Stat(name)
}

func (s *ScopedFs) Name() string { return "ScopedFs" }

func (s *ScopedFs) Chmod(name string, mode os.FileMode) error {
	if err := s.guard(name); err != nil {
		return err
	}
	return s.base.Chmod(name, mode)
}

func (s *ScopedFs) Chown(name string, uid, gid int) error {
	if err := s.guard(name); err != nil {
		return err
	}
	return s.base.Chown(name, uid, gid)
}

func (s *ScopedFs) Chtimes(name string, atime, mtime time.Time) error {
	if err := s.guard(name); err != nil {
		return err
	}
	return s.base.Chtimes(name, atime, mtime)
}

func (s *ScopedFs) LstatIfPossible(name string) (os.FileInfo, bool, error) {
	if err := s.guard(name); err != nil {
		return nil, false, err
	}
	return s.base.LstatIfPossible(name)
}
