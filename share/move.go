package share

import (
	"errors"
	"path"
	"path/filepath"
	"strings"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

// MovePathPrefix rewrites links owned by userID whose stored virtual path is
// oldPath or a descendant of oldPath so that they use newPath. Share hashes,
// passwords, tokens and expiration times are preserved; only the path identity
// follows the moved resource.
func (s *Storage) MovePathPrefix(oldPath, newPath string, userID uint) error {
	return s.MovePathPrefixWithFold(oldPath, newPath, userID, false)
}

// MovePathPrefixWithFold is MovePathPrefix with optional case-insensitive
// segment matching for case-insensitive filesystems.
func (s *Storage) MovePathPrefixWithFold(oldPath, newPath string, userID uint, fold bool) error {
	oldPath = CanonicalPath(oldPath)
	newPath = CanonicalPath(newPath)
	if oldPath == newPath {
		return nil
	}

	s.moveMu.Lock()
	defer s.moveMu.Unlock()

	links, err := s.FindByUserID(userID)
	if errors.Is(err, fberrors.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	var errs []error
	for _, link := range links {
		moved, ok := RelocatePathFold(link.Path, oldPath, newPath, fold)
		if !ok {
			continue
		}

		link.Path = moved
		if err := s.Save(link); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// CanonicalPath normalizes a share path to the absolute, "/"-separated form
// used by the HTTP API and storage layer.
func CanonicalPath(p string) string {
	// Share paths are virtual "/" paths. On Windows a legacy record or a
	// host-derived caller may contain "\\"; normalize it before comparing
	// segments. On POSIX, backslash is a legal filename character and the HTTP
	// canonicalizer deliberately leaves it alone, so use filepath.ToSlash
	// rather than an unconditional replacement.
	p = filepath.ToSlash(p)
	if p == "" || p[0] != '/' {
		p = "/" + p
	}
	return path.Clean(p)
}

// RelativePathWithinRoot converts an absolute filesystem path under root into
// the virtual "/"-separated path used by share records. It is used to map an
// administrator's global request namespace onto a user's private scope.
// Segment comparison is optional case-insensitive for case-insensitive FS.
func RelativePathWithinRoot(root, target string, fold bool) (string, bool) {
	rootSegments := absolutePathSegments(root)
	targetSegments := absolutePathSegments(target)

	if len(targetSegments) < len(rootSegments) {
		return "", false
	}

	for i, rootSegment := range rootSegments {
		targetSegment := targetSegments[i]
		if fold {
			if !strings.EqualFold(rootSegment, targetSegment) {
				return "", false
			}
		} else if rootSegment != targetSegment {
			return "", false
		}
	}

	relative := targetSegments[len(rootSegments):]
	if len(relative) == 0 {
		return "/", true
	}
	return "/" + strings.Join(relative, "/"), true
}

func absolutePathSegments(p string) []string {
	p = filepath.ToSlash(filepath.Clean(p))
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// RelocatePath returns the new path for a stored share path when it equals
// oldPath or lies below it. The boolean is false for unrelated paths and for
// byte-prefix siblings such as /shared-next when moving /shared.
func RelocatePath(stored, oldPath, newPath string) (string, bool) {
	return RelocatePathFold(stored, oldPath, newPath, false)
}

// relocateSharePath is the package-local spelling used by focused regression
// tests for the prefix relocation helper.
func relocateSharePath(stored, oldPath, newPath string) (string, bool) {
	return RelocatePath(stored, oldPath, newPath)
}

// RelocatePathFold is RelocatePath with case-insensitive segment matching.
// Matching is always segment-aware, so case folding never makes /shared match
// /shared-next.
func RelocatePathFold(stored, oldPath, newPath string, fold bool) (string, bool) {
	storedSegments := pathSegments(stored)
	oldSegments := pathSegments(oldPath)
	newSegments := pathSegments(newPath)

	if len(storedSegments) < len(oldSegments) {
		return CanonicalPath(stored), false
	}

	for i, oldSegment := range oldSegments {
		storedSegment := storedSegments[i]
		if fold {
			if !strings.EqualFold(storedSegment, oldSegment) {
				return CanonicalPath(stored), false
			}
		} else if storedSegment != oldSegment {
			return CanonicalPath(stored), false
		}
	}

	relocated := make([]string, 0, len(newSegments)+len(storedSegments)-len(oldSegments))
	relocated = append(relocated, newSegments...)
	relocated = append(relocated, storedSegments[len(oldSegments):]...)
	return joinPathSegments(relocated), true
}

func relocateSharePathFold(stored, oldPath, newPath string, fold bool) (string, bool) {
	return RelocatePathFold(stored, oldPath, newPath, fold)
}

func pathSegments(p string) []string {
	p = CanonicalPath(p)
	if p == "/" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(p, "/"), "/")
}

func joinPathSegments(segments []string) string {
	if len(segments) == 0 {
		return "/"
	}
	return "/" + strings.Join(segments, "/")
}
