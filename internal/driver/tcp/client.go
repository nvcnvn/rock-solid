package tcp

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Conn is a blocking connection to one loop for a tool off the data path, such as the operator's
// command line: it names itself with a hello as a loop does, then sends and receives messages in
// the driver's frames.
type Conn struct {
	c    net.Conn
	pool core.BufPool
	dec  decoder
	buf  []byte
	in   []byte
	f    frame
}

// connectWait is how long Dial waits for a connection, which the kernel of any machine that runs takes at once, or as Linux asks
// again after 1 s when the first packet was lost: one that is off says nothing, and its caller has others to ask.
const connectWait = 1500 * time.Millisecond

// Dial connects to node's loop at addr as self, its messages' buffers in pool, and waits for its hello, which must name node, as a
// driver does before it sends, giving up at deadline, or after connectWait without a connection.
func Dial(addr netip.AddrPort, node uint32, self core.NodeID, pool core.BufPool, deadline time.Time) (*Conn, error) {
	d := net.Dialer{Deadline: deadline, Timeout: connectWait}
	nc, err := d.Dial("tcp", addr.String())
	if err != nil {
		return nil, err
	}
	c := &Conn{c: nc, pool: pool, buf: make([]byte, aheadBytes)}
	var h [helloLen]byte
	if err := c.write(kindHello, putHello(h[:], self, rand.Uint64()), nil); err != nil {
		_ = nc.Close()
		return nil, err
	}
	if err := c.next(deadline); err != nil || c.f.kind != kindHello {
		_ = nc.Close()
		return nil, cmp.Or(err, ErrFrame)
	}
	if at, _ := getHello(c.f.inline); at.Node != node {
		_ = nc.Close()
		return nil, fmt.Errorf("node %d answers there, not node %d", at.Node, node)
	}
	return c, nil
}

func (c *Conn) write(kind byte, inline, data []byte) error {
	b := make([]byte, frameLen(len(inline), len(data)))
	putFrame(b, kind, inline, data)
	_, err := c.c.Write(b)
	return err
}

// Send sends m and frees its buffer.
func (c *Conn) Send(m *core.Msg) error {
	var data []byte
	if m.Buf != core.NoBuf {
		data = c.pool.Bytes(m.Buf)
		defer c.pool.Free(m.Buf)
	}
	return c.write(kindMsg, m.Inline(), data)
}

// Recv waits until deadline for the next message; its buffer is the caller's to free.
func (c *Conn) Recv(deadline time.Time, m *core.Msg) error {
	if err := c.next(deadline); err != nil {
		return err
	}
	*m = core.Msg{Buf: c.f.data}
	m.Len = uint16(copy(m.Body[:], c.f.inline))
	return nil
}

// next waits until deadline for the next frame, in c.f.
func (c *Conn) next(deadline time.Time) error {
	if err := c.c.SetReadDeadline(deadline); err != nil {
		return err
	}
	for {
		if ok, err := c.dec.take(c.pool, &c.in, &c.f); ok || err != nil {
			return err
		}
		n, err := c.c.Read(c.buf)
		if err != nil {
			return err
		}
		c.in = c.buf[:n]
	}
}

// Close closes the connection.
func (c *Conn) Close() error { return c.c.Close() }
