package fbhttp

import (
	"io"
	"io/fs"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/filebrowser/filebrowser/v2/share"
)

// shareAuthorization pins the authorization result of a public-share request
// to the generation of the link that produced it. File contents are streamed
// after the response has started, so a revocation, password change or owner
// permission change must be observable while the transfer is still in flight.
// The guard re-reads the link only after its generation (or the owner's update
// timestamp) changes; the common case is therefore just two in-memory checks
// per read.
type shareAuthorization struct {
	mu sync.Mutex

	d           *data
	request     *http.Request
	hash        string
	generation  uint64
	userID      uint
	userUpdated int64
	basePath    string
	expire      int64
}

func newShareAuthorization(d *data, request *http.Request, link *share.Link, generation uint64, basePath string) *shareAuthorization {
	return &shareAuthorization{
		d:           d,
		request:     request,
		hash:        link.Hash,
		generation:  generation,
		userID:      link.UserID,
		userUpdated: d.store.Users.LastUpdate(link.UserID),
		basePath:    basePath,
		expire:      link.Expire,
	}
}

// check reports whether the request is still allowed to read the shared
// content. It returns an error as soon as the share was revoked, expired,
// changed to point somewhere else, re-protected with a different password/token,
// or its owner lost share/download permission. Errors from the reader stop the
// transfer; the HTTP status is already on the wire by then.
func (a *shareAuthorization) check() error {
	if a == nil {
		return nil
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	currentGeneration := a.d.store.Share.Generation(a.hash)
	currentUserUpdated := a.d.store.Users.LastUpdate(a.userID)
	notExpired := a.expire == 0 || time.Now().Unix() < a.expire
	if currentGeneration == a.generation && currentUserUpdated == a.userUpdated && notExpired {
		return nil
	}

	link, generation, err := a.d.store.Share.GetByHashState(a.hash)
	if err != nil {
		return err
	}

	if slashClean(link.Path) != a.basePath || link.UserID != a.userID {
		return os.ErrPermission
	}

	status, err := authenticateShareRequest(a.request, link)
	if err != nil {
		return err
	}
	if status != 0 {
		return os.ErrPermission
	}

	user, err := a.d.store.Users.Get(a.d.server.Root, a.d.server.FollowExternalSymlinks, link.UserID)
	if err != nil {
		return err
	}
	if !user.Perm.Share || !user.Perm.Download {
		return os.ErrPermission
	}

	a.generation = generation
	a.userUpdated = a.d.store.Users.LastUpdate(link.UserID)
	a.expire = link.Expire
	return nil
}

// guardedReadSeeker revalidates the share before each read and seek. This is
// the hot path for a single-file public download.
type guardedReadSeeker struct {
	io.ReadSeeker
	check func() error
}

func (g *guardedReadSeeker) Read(p []byte) (int, error) {
	if err := g.check(); err != nil {
		return 0, err
	}
	return g.ReadSeeker.Read(p)
}

func (g *guardedReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := g.check(); err != nil {
		return 0, err
	}
	return g.ReadSeeker.Seek(offset, whence)
}

// guardedFile is the fs.File equivalent used by directory-archive downloads,
// whose files are opened lazily while the archive is being streamed.
type guardedFile struct {
	fs.File
	check func() error
}

func (g *guardedFile) Read(p []byte) (int, error) {
	if err := g.check(); err != nil {
		return 0, err
	}
	return g.File.Read(p)
}

// openFile opens a file through the request's filesystem, adding the share
// authorization guard when this request belongs to a public share.
func (d *data) openFile(path string) (fs.File, error) {
	file, err := d.user.Fs.Open(path)
	if err != nil {
		return nil, err
	}
	if d.shareAuth == nil {
		return file, nil
	}
	return &guardedFile{File: file, check: d.shareAuth.check}, nil
}
