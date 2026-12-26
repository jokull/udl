package shadowfs

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/go-git/go-billy/v5"
	lru "github.com/hashicorp/golang-lru/v2"
	nfs "github.com/willscott/go-nfs"
	nfsfile "github.com/willscott/go-nfs/file"
	nfshelper "github.com/willscott/go-nfs/helpers"
)

// A handle names one version of one file, and is computed from it, never
// invented. So a restarted server mints and accepts the same handles, and a
// client reading across the restart carries on. A handle whose file is gone
// answers ESTALE, as does one whose size turned out wrong; it never reads
// another file's bytes.
//
//	shadow item  path, friend, part and size  known from the manifest
//	local file   path and inode               remembered in the state file
//	directory    path                         remembered in the state file
type handle [sha256.Size]byte

type target struct {
	path  string // cleaned virtual path, "" for the root
	item  *Item  // set for a shadow item
	inode uint64 // set for a local file; 0 for a directory
}

func (t target) handle() handle {
	version := "dir"
	switch {
	case t.item != nil:
		version = "item\x00" + t.item.version
	case t.inode != 0:
		version = "local\x00" + strconv.FormatUint(t.inode, 10)
	}
	return sha256.Sum256([]byte(t.path + "\x00" + version))
}

// handler gives go-nfs its handles and directory listings.
type handler struct {
	nfs.Handler
	fs       *UnionFS
	listings *lru.Cache[uint64, []fs.FileInfo]

	mu      sync.Mutex
	targets map[handle]target
	indexed *lowerLayer // the layer whose items are in targets
	state   *os.File    // local handles given out, appended as they are minted
}

// newHandler loads the local handles an earlier process gave out from
// statePath, which must be on a volume that answers without the library drive.
func newHandler(u *UnionFS, statePath string) (*handler, error) {
	listings, err := lru.New[uint64, []fs.FileInfo](64)
	if err != nil {
		return nil, err
	}
	h := &handler{
		Handler:  nfshelper.NewNullAuthHandler(u),
		fs:       u,
		listings: listings,
		targets:  make(map[handle]target),
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		return nil, err
	}
	h.state, err = os.OpenFile(statePath, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	lines := bufio.NewScanner(h.state)
	for lines.Scan() {
		inode, quoted, _ := strings.Cut(lines.Text(), " ")
		n, err := strconv.ParseUint(inode, 10, 64)
		if err != nil {
			continue // a line cut short by a crash
		}
		p, err := strconv.Unquote(quoted)
		if err != nil {
			continue
		}
		t := target{path: p, inode: n}
		h.targets[t.handle()] = t
	}
	if err := lines.Err(); err != nil {
		h.state.Close()
		return nil, fmt.Errorf("read %s: %w", statePath, err)
	}
	// End a cut-short line so the next append starts on its own.
	if _, err := h.state.WriteString("\n"); err != nil {
		h.state.Close()
		return nil, err
	}
	return h, nil
}

// index adds the current manifest's items. Items from earlier manifests stay:
// a client may still be reading them.
func (h *handler) index() {
	l := h.fs.lower.Load()
	if h.indexed == l {
		return
	}
	for p, it := range l.items {
		t := target{path: p, item: it}
		h.targets[t.handle()] = t
	}
	h.indexed = l
}

func (h *handler) ToHandle(f billy.Filesystem, elem []string) []byte {
	if pinned, ok := f.(*pinnedItem); ok {
		id := pinned.target.handle()
		return id[:]
	}
	p, _ := h.fs.clean(h.fs.Join(elem...))
	t := h.fs.resolve(p)
	id := t.handle()

	h.mu.Lock()
	defer h.mu.Unlock()
	h.index()
	if _, known := h.targets[id]; !known {
		h.targets[id] = t
		if t.item == nil {
			// Losing this line costs one stale handle after a restart.
			if _, err := fmt.Fprintf(h.state, "%d %s\n", t.inode, strconv.Quote(p)); err != nil {
				nfs.Log.Errorf("shadowfs: remember handle: %v", err)
			}
		}
	}
	return id[:]
}

func (h *handler) FromHandle(b []byte) (billy.Filesystem, []string, error) {
	stale := &nfs.NFSStatusError{NFSStatus: nfs.NFSStatusStale}
	if len(b) != sha256.Size {
		return nil, nil, stale
	}
	h.mu.Lock()
	h.index()
	t, ok := h.targets[handle(b)]
	h.mu.Unlock()
	if !ok {
		return nil, nil, stale
	}
	var elem []string
	if t.path != "" {
		elem = strings.Split(t.path, "/")
	}
	if t.item != nil {
		if h.fs.corrected(t.path, t.item) {
			// Reading on would end the film where the wrong size does. Stale
			// makes the client look the name up again.
			return nil, nil, stale
		}
		return &pinnedItem{UnionFS: h.fs, target: t}, elem, nil
	}
	if now := h.fs.resolve(t.path); now.item != nil || now.inode != t.inode {
		return nil, nil, stale
	}
	return h.fs, elem, nil
}

func (h *handler) InvalidateHandle(billy.Filesystem, []byte) error { return nil }

// HandleLimit bounds how many entries go-nfs puts in one listing reply.
func (h *handler) HandleLimit() int { return 1 << 20 }

// VerifierFor and DataForVerifier let a client page through one consistent
// listing. The verifier depends only on the names, so paging also survives a
// restart.
func (h *handler) VerifierFor(dir string, contents []fs.FileInfo) uint64 {
	sum := sha256.New()
	sum.Write([]byte(dir))
	for _, fi := range contents {
		sum.Write([]byte{0})
		sum.Write([]byte(fi.Name()))
	}
	v := binary.BigEndian.Uint64(sum.Sum(nil))
	h.listings.Add(v, contents)
	return v
}

func (h *handler) DataForVerifier(_ string, verifier uint64) []fs.FileInfo {
	contents, _ := h.listings.Get(verifier)
	return contents
}

// resolve says what p names now. The local layer wins.
func (u *UnionFS) resolve(p string) target {
	it, isItem := u.lower.Load().items[p]
	fi, err := os.Lstat(u.upperPath(p))
	switch {
	case err == nil && fi.IsDir():
		return target{path: p}
	case err == nil:
		if info := nfsfile.GetInfo(fi); info != nil {
			return target{path: p, inode: info.Fileid}
		}
	case isItem:
		return target{path: p, item: it}
	}
	return target{path: p}
}

// pinnedItem is the union as seen through an item's handle: the item's own
// path reads that version, even after the manifest or a local file replaced it.
type pinnedItem struct {
	*UnionFS
	target target
}

func (f *pinnedItem) Open(name string) (billy.File, error) {
	return &unionFile{fs: f.UnionFS, item: f.target.item, name: name, vpath: f.target.path}, nil
}

func (f *pinnedItem) OpenFile(name string, flag int, _ os.FileMode) (billy.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		return nil, billy.ErrReadOnly
	}
	return f.Open(name)
}

func (f *pinnedItem) Stat(name string) (os.FileInfo, error) { return f.Lstat(name) }

func (f *pinnedItem) Lstat(string) (os.FileInfo, error) {
	return &itemInfo{item: f.target.item, mod: f.target.item.mod}, nil
}
