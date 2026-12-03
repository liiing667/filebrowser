package fbhttp

import (
	"errors"
	"path/filepath"

	"github.com/filebrowser/filebrowser/v2/share"
)

// moveSharesForRename relocates the share records affected by a successful
// rename/move.
//
// Regular users operate in their own private scope, so the request paths are
// already the scope-relative paths stored on share.Link. An administrator may
// operate in the global server namespace while shares owned by other users are
// stored relative to those users' private scope roots. Resolve both endpoints
// through each owner's root before rewriting records; this prevents a global
// /shared rename from touching an unrelated private /shared share and ensures
// that renaming /users/alice/shared moves Alice's /shared shares.
func moveSharesForRename(d *data, src, dst string) error {
	fold := d.server.CaseInsensitiveFs

	if !d.user.Perm.Admin {
		return d.store.Share.MovePathPrefixWithFold(src, dst, d.user.ID, fold)
	}

	owners, err := d.store.Users.Gets(d.server.Root, d.server.FollowExternalSymlinks)
	if err != nil {
		return err
	}

	sourceAbsolute := filepath.Clean(d.user.FullPath(src))
	destinationAbsolute := filepath.Clean(d.user.FullPath(dst))

	var errs []error
	handledActorScope := false

	for _, owner := range owners {
		if owner == nil {
			continue
		}

		ownerRoot := filepath.Clean(owner.FullPath("/"))
		oldVirtual, oldInScope := share.RelativePathWithinRoot(ownerRoot, sourceAbsolute, fold)
		newVirtual, newInScope := share.RelativePathWithinRoot(ownerRoot, destinationAbsolute, fold)
		if !oldInScope || !newInScope {
			continue
		}

		if owner.ID == d.user.ID {
			handledActorScope = true
		}

		if err := d.store.Share.MovePathPrefixWithFold(oldVirtual, newVirtual, owner.ID, fold); err != nil {
			errs = append(errs, err)
		}
	}

	if !handledActorScope {
		// Test doubles or alternate user stores may return the authenticated
		// user through withUser but not enumerate it in Gets. Preserve the
		// direct actor-namespace behavior in that case.
		if err := d.store.Share.MovePathPrefixWithFold(src, dst, d.user.ID, fold); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
