package proxy

import (
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

//go:cgo_import_dynamic libc_launch_activate_socket launch_activate_socket "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_free free "/usr/lib/libSystem.B.dylib"

// libcCall is what golang.org/x/sys/unix uses to call libSystem without cgo.
//
//go:linkname libcCall syscall.syscall
func libcCall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

// Set in socket_launchd_darwin.s.
var (
	launchActivateSocketAddr uintptr
	freeAddr                 uintptr
)

// launchdSocketName is the entry in the launchd job's <Sockets> dict to adopt.
// Override with $PROXY_MCP_LAUNCHD_SOCKET if the .plist names it differently.
const launchdSocketName = "Listeners"

// launchdListener adopts a launchd socket-activation fd, the macOS analogue of
// systemd's LISTEN_FDS. It returns nil (not under launchd, or no such socket)
// so buildListener falls through to systemd/self-bind. This is what gives the
// brew/launchd service idle-shutdown parity with the systemd .socket path: the
// process exits when idle (--idle-timeout) and launchd re-launches it on the
// next connection, with zero resident footprint in between.
func launchdListener() net.Listener {
	name := launchdSocketName
	if env := os.Getenv("PROXY_MCP_LAUNCHD_SOCKET"); env != "" {
		name = env
	}
	fd, err := launchActivateSocket(name)
	if err != nil {
		// ENOENT (no such socket) and ESRCH (not managed by launchd) just mean "not
		// launched this way" — stay quiet and let the caller self-bind.
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ESRCH) {
			log.Printf("launchd: %v", err)
		}
		return nil
	}
	f := os.NewFile(fd, "launchd-activation-socket")
	if f == nil {
		return nil
	}
	defer func() { _ = f.Close() }() // net.FileListener dups the fd
	ln, err := net.FileListener(f)
	if err != nil {
		log.Printf("launchd: adopting activation socket failed: %v", err)
		return nil
	}
	log.Printf("launchd activation: adopted listener on %s", ln.Addr())
	return ln
}

// launchActivateSocket checks out the first listening fd the .plist's <Sockets>
// entry created. launch_activate_socket is the only supported launchd API for it;
// it returns an errno and allocates the fd array, which the caller frees.
func launchActivateSocket(name string) (uintptr, error) {
	cName, err := syscall.BytePtrFromString(name)
	if err != nil {
		return 0, fmt.Errorf("socket name %q: %w", name, err)
	}
	fds, count := new(*uint32), new(uintptr)
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(cName)
	pinner.Pin(fds)
	pinner.Pin(count)
	rc, _, _ := libcCall(
		launchActivateSocketAddr,
		uintptr(unsafe.Pointer(cName)), //nolint:gosec // pinned for the call
		uintptr(unsafe.Pointer(fds)),   //nolint:gosec // pinned for the call
		uintptr(unsafe.Pointer(count)), //nolint:gosec // pinned for the call
	)
	// A C int leaves the upper half of its register undefined.
	if errno := syscall.Errno(rc & math.MaxUint32); errno != 0 {
		return 0, fmt.Errorf("launch_activate_socket(%q): %w", name, errno)
	}
	defer func() {
		_, _, _ = libcCall(freeAddr, uintptr(unsafe.Pointer(*fds)), 0, 0) //nolint:gosec // malloc'd by launchd
	}()
	if *count < 1 {
		return 0, fmt.Errorf("launch_activate_socket(%q): %w", name, syscall.ENOENT)
	}
	return uintptr(**fds), nil
}
