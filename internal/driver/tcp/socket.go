package tcp

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func sockaddr(ap netip.AddrPort) (int, unix.Sockaddr, error) {
	a := ap.Addr()
	if a.Is4() {
		return unix.AF_INET, &unix.SockaddrInet4{Port: int(ap.Port()), Addr: a.As4()}, nil
	}
	sa := &unix.SockaddrInet6{Port: int(ap.Port()), Addr: a.As16()}
	switch zone := a.Zone(); {
	case zone != "":
		i, err := net.InterfaceByName(zone)
		if err == nil {
			sa.ZoneId = uint32(i.Index)
			break
		}
		n, bad := strconv.ParseUint(zone, 10, 32)
		if bad != nil || n == 0 {
			return 0, nil, fmt.Errorf("interface %q: %w", zone, err)
		}
		sa.ZoneId = uint32(n)
	case a.IsLinkLocalUnicast():
		return 0, nil, fmt.Errorf("a link-local address needs its interface, as in %v%%eth0", a)
	}
	return unix.AF_INET6, sa, nil
}

// ListenTCP opens a non-blocking listening socket on ap, port 0 for any, whose connections have
// keepalives and a user timeout, and returns it and its port.
func ListenTCP(ap netip.AddrPort) (int, int, error) {
	fd, port, err := listenTCP(ap)
	if err != nil {
		return -1, 0, fmt.Errorf("listen on %v: %w", ap, err)
	}
	return fd, port, nil
}

func listenTCP(ap netip.AddrPort) (int, int, error) {
	family, sa, err := sockaddr(ap)
	if err != nil {
		return -1, 0, err
	}
	fd, err := socket(family)
	if err != nil {
		return -1, 0, err
	}
	err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
	if err == nil {
		err = liveness(fd)
	}
	if err == nil {
		err = unix.Bind(fd, sa)
	}
	if err == nil {
		err = unix.Listen(fd, 1024)
	}
	if err == nil {
		err = unix.SetNonblock(fd, true)
	}
	var bound unix.Sockaddr
	if err == nil {
		bound, err = unix.Getsockname(fd)
	}
	if err != nil {
		_ = unix.Close(fd)
		return -1, 0, err
	}
	switch b := bound.(type) {
	case *unix.SockaddrInet4:
		return fd, b.Port, nil
	case *unix.SockaddrInet6:
		return fd, b.Port, nil
	}
	return fd, 0, nil
}

// DialTCP opens a non-blocking stream to ap with TCP_NODELAY, keepalives and a user timeout, connected or connecting: a failed
// connect shows as an error on the connection's first read or write.
func DialTCP(ap netip.AddrPort) (int, error) {
	fd, err := dialTCP(ap)
	if err != nil {
		return -1, fmt.Errorf("dial %v: %w", ap, err)
	}
	return fd, nil
}

func dialTCP(ap netip.AddrPort) (int, error) {
	family, sa, err := sockaddr(ap)
	if err != nil {
		return -1, err
	}
	fd, err := socket(family)
	if err != nil {
		return -1, err
	}
	err = unix.SetNonblock(fd, true)
	if err == nil {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
	}
	if err == nil {
		err = liveness(fd)
	}
	if err == nil {
		if err = unix.Connect(fd, sa); err == unix.EINPROGRESS {
			err = nil
		}
	}
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// socket opens a stream socket, close-on-exec, under syscall.ForkLock as the net package does where
// there is no SOCK_CLOEXEC: a process started between its creation and its flag would hold it.
func socket(family int) (int, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	fd, err := unix.Socket(family, unix.SOCK_STREAM, 0)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	return fd, err
}

// cloexecAccept is unix.Accept, its connection close-on-exec as socket's.
func cloexecAccept(lfd int) (int, unix.Sockaddr, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	fd, sa, err := unix.Accept(lfd)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	return fd, sa, err
}
