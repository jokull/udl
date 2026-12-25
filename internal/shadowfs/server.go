package shadowfs

import (
	"net"

	nfs "github.com/willscott/go-nfs"
)

// Serve exports u over NFSv3 on ln until the listener is closed. The mount
// and NFS protocols are both served on the same port, so clients can mount
// with `-o port=N,mountport=N` and skip portmap entirely.
//
// statePath remembers the handles given out for local files, so a server
// restarted on the same port and state carries on where this one stopped.
func Serve(ln net.Listener, u *UnionFS, statePath string) error {
	h, err := newHandler(u, statePath)
	if err != nil {
		return err
	}
	defer h.state.Close()
	return nfs.Serve(ln, h)
}
