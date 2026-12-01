package tcp

import (
	"time"

	"golang.org/x/sys/unix"
)

// userTimeout ends a connection whose data or keepalive probes go unacknowledged this long, or
// whose peer's window stays shut as long: the control plane's failover budget (ops.Failover), by
// which the core has acted on its own deadlines. keepIdle and keepInterval, in seconds, probe an
// idle connection, so a silent drop ends it as one that carries data.
const (
	userTimeout  = 7500 * time.Millisecond
	keepIdle     = 2
	keepInterval = 1
)

// liveness sets fd's keepalives and user timeout; an accepted socket inherits its listener's.
func liveness(fd int) error {
	err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1)
	if err == nil {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, keepIdle)
	}
	if err == nil {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, keepInterval)
	}
	if err == nil {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(userTimeout/time.Millisecond))
	}
	return err
}
