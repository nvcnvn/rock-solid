package ops

import (
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Link is the node's connection to a peer node: how many times it broke in the last hour and how
// long ago it last broke, and why and how long ago it last closed within the hour, "" for no close:
// an end or error of the socket (peer_closed, reset, timeout, error with its errno) or a limit of
// the node's own driver (no_buffer, too_big, queue_full, bad_frame, replaced, stalled); and while one of its
// loops' connections is held for a pool buffer, the longest such hold so far and the bytes the held
// connections keep waiting on the Go heap; and the connections its loops closed for no_buffer while
// those closes came within the hour of each other, and the newest one's age; and the sends its loops lost for want of a connection
// since the node started, the newest within the hour, its age and why: the last dial's errno
// name, the dialer's error such as "no address for 3:0", hello_not_queued when the connection took no
// hello, or dial_backoff while it waits to dial again.
type Link struct {
	Node           uint32    `json:"node"`
	LostHour       uint32    `json:"lost_last_hour"`
	LastBreakAgeUs core.Tick `json:"last_break_age_us"`
	LastClose      string    `json:"last_close" name:"no"`
	LastCloseAgeUs core.Tick `json:"last_close_age_us"`
	HeldUs         core.Tick `json:"held_us"`
	HeldBytes      uint64    `json:"held_bytes"`
	// HeldReserveBytes is the part of HeldBytes that is a recovery's image.
	HeldReserveBytes uint64    `json:"held_reserve_bytes"`
	NoBuffer         uint32    `json:"no_buffer_closes"`
	NoBufferAgeUs    core.Tick `json:"last_no_buffer_age_us"`
	OverLimit        uint32    `json:"over_limit_closes"`
	OverLimitAgeUs   core.Tick `json:"last_over_limit_age_us"`
	SendsLost        uint64    `json:"sends_lost"`
	SendLostAgeUs    core.Tick `json:"last_send_lost_age_us"`
	SendLost         string    `json:"last_send_lost" name:"no"`
}

// Closed is the link's last close as status and explain print it.
func (l *Link) Closed() string {
	if l.LastClose == "" {
		return ""
	}
	return fmt.Sprintf("last closed %s ago: %s", us(l.LastCloseAgeUs), l.LastClose)
}

// Held is the link's hold as explain prints it, "" while none of its connections is held.
func (l *Link) Held() string {
	if l.HeldUs == 0 {
		return ""
	}
	s := fmt.Sprintf("held %s for a buffer, %.1f MiB waiting", us(l.HeldUs), float64(l.HeldBytes)/(1<<20))
	if l.HeldReserveBytes > 0 {
		s += fmt.Sprintf(", %.1f MiB of it a recovery's image", float64(l.HeldReserveBytes)/(1<<20))
	}
	return s
}

// OverLimitText is the link's closes over a limit as status and explain print them.
func (l *Link) OverLimitText() string {
	return fmt.Sprintf("closed %d times with more to send than a link holds, the last %s ago", l.OverLimit, us(l.OverLimitAgeUs))
}

// TooLongText is the messages the loop did not send for their length as status and explain print them.
func (l *Loop) TooLongText() string {
	return fmt.Sprintf("%d messages not sent since it started, over the %d MiB one may carry, the longest %.1f MiB", l.TooLong, core.MaxMsgData>>20, float64(l.Longest)/(1<<20))
}

// DroppedFrames is how many frames of one kind a loop dropped because they did not decode, unknown for one of another
// wire version or of a kind its release does not know: since the loop started, a control-plane leader's disk reports,
// timeouts and probe replies since it began to lead.
type DroppedFrames struct {
	Loop   uint32 `json:"loop"`
	Kind   string `json:"kind" name:"no"`
	Frames uint64 `json:"frames"`
}

// AppendDropped appends to dst the kinds loop dropped frames of.
func AppendDropped(dst []DroppedFrames, loop uint32, u *chunkstore.Undecoded) []DroppedFrames {
	for k, n := range u {
		if n > 0 {
			dst = append(dst, DroppedFrames{Loop: loop, Kind: chunkstore.Kind(k).Name(), Frames: n})
		}
	}
	return dst
}
