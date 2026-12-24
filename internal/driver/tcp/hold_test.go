package tcp

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// fill takes every block left in p.
func fill(p *loop.Pool) []core.IOBuf {
	var held []core.IOBuf
	for {
		b, err := p.Alloc(core.BlockSize)
		if err != nil {
			return held
		}
		held = append(held, b)
	}
}

func release(p *loop.Pool, held []core.IOBuf) {
	for _, b := range held {
		p.Free(b)
	}
}

// retry moves the clock past a held connection's next retry and passes every loop.
func (r *rig) retry() {
	r.s.Advance(r.s.Time() + holdRetry)
	r.step(20)
}

// reach sends from a to b once and checks the link is up.
func (r *rig) reach(a, b *node) {
	r.t.Helper()
	a.send(b.id, "hi", nil, true)
	a.fire()
	r.step(20)
	if a.links() != 1 {
		r.t.Fatalf("a holds %d links, lost %v", a.links(), a.m.lost)
	}
}

// payloads are three messages' data, each one a #22 peering reply's size.
func payloads() [][]byte {
	var ps [][]byte
	for i := range 3 {
		ps = append(ps, bytes.Repeat([]byte{byte('a' + i)}, 28<<10))
	}
	return ps
}

// got checks b received the "hi" of reach and then ps, in order, and nobody lost a link.
func got(t *testing.T, a, b *node, ps [][]byte) {
	t.Helper()
	var names []string
	for _, ev := range b.m.recvs {
		names = append(names, string(ev.Msg.Inline()))
	}
	if !slices.Equal(names, []string{"hi", "m0", "m1", "m2"}) || len(a.m.lost)+len(b.m.lost) != 0 {
		t.Fatalf("b got %q; a lost %v, b lost %v", names, a.m.lost, b.m.lost)
	}
	for i, p := range ps {
		if !bytes.Equal(b.m.data[i], p) {
			t.Fatalf("message %d's data differs", i)
		}
	}
}

// A sender whose pool is full holds its frames and the link, and sends them once the pool has
// room: nothing is lost and no PeerLost is delivered. The sends are not replies, so their buffers
// stay the machine's and sending them frees no room; the driver keeps them, not a copy, while held.
func TestAFullSendersPoolHoldsTheLinkAndLosesNothing(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	ps := payloads()
	var sent []core.IOBuf
	for i, p := range ps {
		a.send(b.id, fmt.Sprint("m", i), p, false)
		sent = append(sent, a.m.sends[i].Msg.Buf)
	}
	held := fill(a.pool)
	a.fire()
	r.step(20)
	if len(b.m.recvs) != 1 || a.links() != 1 || a.l.Pending().Deadline == 0 {
		t.Fatalf("with a's pool full b got %d messages, a holds %d links, pending %+v", len(b.m.recvs), a.links(), a.l.Pending())
	}
	r.retry()
	if len(b.m.recvs) != 1 || a.links() != 1 {
		t.Fatalf("a retry with a's pool still full: b got %d messages, a holds %d links", len(b.m.recvs), a.links())
	}
	if l := link(a.d, b.id.Node); l.Held < holdRetry || l.HeldBytes < 3*28<<10 || a.d.heldBytes() >= 28<<10 {
		t.Fatalf("a's link to b while held: %+v, %d bytes on the heap", l, a.d.heldBytes())
	}
	release(a.pool, held)
	r.retry()
	got(t, a, b, ps)
	if l := link(a.d, b.id.Node); l.Held != 0 || l.HeldBytes != 0 {
		t.Fatalf("a's link to b once sent: %+v", l)
	}
	release(a.pool, sent)
	if a.pool.Live() != 0 || a.d.heldBytes() != 0 {
		t.Fatalf("a keeps %d buffers and %d held bytes", a.pool.Live(), a.d.heldBytes())
	}
}

// A receiver whose pool is full stops reading the link, keeping what it read, and delivers every
// frame in order once the pool has room.
func TestAFullReceiversPoolHoldsTheLinkAndLosesNothing(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	held := fill(b.pool)
	ps := payloads()
	for i, p := range ps {
		a.send(b.id, fmt.Sprint("m", i), p, true)
	}
	a.fire()
	r.step(20)
	r.retry()
	if len(b.m.recvs) != 1 || b.links() != 1 || b.d.heldBytes() == 0 {
		t.Fatalf("with b's pool full b got %d messages, holds %d links and %d bytes", len(b.m.recvs), b.links(), b.d.heldBytes())
	}
	if l := link(b.d, a.id.Node); l.Held < holdRetry || l.HeldBytes == 0 {
		t.Fatalf("b's link to a while held: %+v", l)
	}
	release(b.pool, held)
	r.retry()
	got(t, a, b, ps)
	if l := link(b.d, a.id.Node); l.Held != 0 || l.HeldBytes != 0 {
		t.Fatalf("b's link to a once read: %+v", l)
	}
	if b.pool.Live() != 0 || b.d.heldBytes() != 0 {
		t.Fatalf("b keeps %d buffers and %d held bytes", b.pool.Live(), b.d.heldBytes())
	}
}

// A pool with room for a frame but not for a batch buffer sends the frame at once: #22's member
// closed its link for want of 512 KiB to send a 28 KB reply.
func TestASendAsksThePoolOnlyForItsFrameWhenShort(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	ps := payloads()[:1]
	a.send(b.id, "m0", ps[0], true)
	held := fill(a.pool)
	release(a.pool, held[:8])
	a.fire()
	r.step(20)
	var names []string
	for _, ev := range b.m.recvs {
		names = append(names, string(ev.Msg.Inline()))
	}
	if !slices.Equal(names, []string{"hi", "m0"}) || len(a.m.lost) != 0 {
		t.Fatalf("b got %q, a lost %v", names, a.m.lost)
	}
	release(a.pool, held[8:])
}

// A link held for want of a buffer for holdLimit closes, for no_buffer, and the link counts each
// such close: #124's frame no buffer fitted closed its link every few seconds with no other trace.
func TestALinkHeldTooLongCloses(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	for i := range 2 {
		r.reach(a, b)
		held := fill(a.pool)
		a.send(b.id, "m", nil, true)
		a.fire()
		r.step(20)
		start := r.s.Time()
		for len(a.m.lost) == i && r.s.Time()-start <= holdLimit {
			r.retry()
		}
		if len(a.m.lost) != i+1 || r.s.Time()-start < holdLimit {
			t.Fatalf("lost %v after %d of hold", a.m.lost, r.s.Time()-start)
		}
		release(a.pool, held)
	}
	r.retry()
	if l := link(a.d, b.id.Node); l.Why != trace.CloseNoBuffer || l.NoBuffer != 2 || l.NoBufferAge != holdRetry {
		t.Fatalf("a's link to b closed for %q, %d times for no_buffer, the last %d ago", l.Reason(), l.NoBuffer, l.NoBufferAge)
	}
}

// The pool's refusal leaves a frame's header and inline bytes in the decoder and the bytes after them unconsumed, so
// the frame decodes once the pool has room.
func TestADecoderRetriesAFrameThePoolRefused(t *testing.T) {
	pool := testPool(core.BlockSize)
	stream := encode(kindMsg, []byte("x"), []byte("data"))
	full, _ := pool.Alloc(1)
	var d decoder
	var f frame
	in := slices.Clone(stream)
	if ok, err := d.take(pool, &in, &f); ok || err == nil || len(in) != len(stream)-headerLen-1 {
		t.Fatalf("with the pool full: %v, %v, %d bytes left", ok, err, len(in))
	}
	pool.Free(full)
	if ok, err := d.take(pool, &in, &f); !ok || err != nil || string(f.inline) != "x" || string(pool.Bytes(f.data)[:4]) != "data" {
		t.Fatalf("once freed: %v, %v, %q", ok, err, f.inline)
	}
	pool.Free(f.data)
}

// Sends to a held link keep at most maxHeld on the heap, and the one past it closes the link for
// no_buffer.
func TestHeldSendsStopAtMaxHeld(t *testing.T) {
	r := newRig(t, 2, 8<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	held := fill(a.pool)
	inline := strings.Repeat("m", core.MaxInlineMsg)
	for range maxHeld/frameLen(len(inline), 0) + 1 {
		a.send(b.id, inline, nil, false)
	}
	a.fire()
	r.step(20)
	if a.d.heldBytes() > maxHeld || len(a.m.lost) == 0 {
		t.Fatalf("held %d bytes (max %d), lost %v", a.d.heldBytes(), maxHeld, a.m.lost)
	}
	if l := link(a.d, b.id.Node); l.Why != trace.CloseNoBuffer {
		t.Fatalf("closed for %q", l.Reason())
	}
	release(a.pool, held)
}

// A pool that frees a little at a time unloads a held link's frames in part, and a send made
// while some still wait goes behind them: the peer gets every frame whole, in order. Held data goes
// in place, so the part is the inline frames' bytes, more than the block freed.
func TestAPartialUnloadKeepsOrder(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	want := []string{"hi"}
	for i := range 40 {
		want = append(want, fmt.Sprintf("k%02d", i)+strings.Repeat("x", 200))
		a.send(b.id, want[len(want)-1], nil, false)
	}
	ps := payloads()
	var held []core.IOBuf
	for i, p := range ps {
		a.send(b.id, fmt.Sprint("m", i), p, false)
		held = append(held, a.m.sends[len(a.m.sends)-1].Msg.Buf)
		want = append(want, fmt.Sprint("m", i))
	}
	held = append(held, fill(a.pool)...)
	a.fire()
	r.step(20)
	release(a.pool, held[len(held)-1:])
	held = held[:len(held)-1]
	r.retry()
	if link(a.d, b.id.Node).HeldBytes == 0 {
		t.Fatalf("all unloaded at once; the test needs a partial unload")
	}
	a.send(b.id, "m3", nil, true)
	want = append(want, "m3")
	a.fire()
	for range 50 {
		r.retry()
	}
	release(a.pool, held)
	r.retry()
	if !slices.Equal(b.names(), want) || len(a.m.lost)+len(b.m.lost) != 0 {
		t.Fatalf("b got %q; lost %v %v", b.names(), a.m.lost, b.m.lost)
	}
	for i, p := range ps {
		if !bytes.Equal(b.m.data[i], p) {
			t.Fatalf("message %d's data differs", i)
		}
	}
}

// A chunk write's frame (4 MiB of data and its head) that the sender's pool has no run for is held
// like any other frame, rather than closing its link at once: a mount whose pool is pinned by the
// very flushes that wait on the frame would close the link on every resend.
func TestAChunkWritesFrameIsHeldWhenTheSendersPoolIsShort(t *testing.T) {
	r := newRig(t, 2, 16<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	a.send(b.id, "w", bytes.Repeat([]byte{7}, core.ChunkSize), false)
	held := append([]core.IOBuf{a.m.sends[0].Msg.Buf}, fill(a.pool)...)
	a.fire()
	r.step(20)
	if len(a.m.lost) != 0 || a.links() != 1 {
		t.Fatalf("a chunk write's frame with a's pool short: lost %v, a holds %d links, closed for %q", a.m.lost, a.links(), func() string { l := link(a.d, b.id.Node); return l.Reason() }())
	}
	release(a.pool, held)
}

// A receiver that closes a link for want of a run for a frame's data records the run it lacked,
// which status compares with the loop's largest free run: #124's frame was a chunk write's 4 MiB.
func TestAReceiverRecordsTheRunAFrameLacked(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	held := fill(b.pool)
	a.send(b.id, "w", bytes.Repeat([]byte{7}, 64<<10), true)
	a.fire()
	r.step(20)
	for range holdLimit/holdRetry + 2 {
		r.retry()
	}
	if n, _, need := b.d.Starved(); n != 1 || need != 64<<10 {
		t.Fatalf("b closed %d links for want of a buffer, the last lacking %d bytes", n, need)
	}
	release(b.pool, held)
}

// A mount flushing two chunks to one primary with its pool short sends two chunk write frames on
// one link in a pass: the link holds both by their pool buffers, as the heap could keep neither.
func TestTwoChunkWriteFramesOnOneLinkAreHeldWhenTheSendersPoolIsShort(t *testing.T) {
	r := newRig(t, 2, 16<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	a.send(b.id, "w1", bytes.Repeat([]byte{7}, core.ChunkSize), false)
	a.send(b.id, "w2", bytes.Repeat([]byte{8}, core.ChunkSize), false)
	held := append([]core.IOBuf{a.m.sends[0].Msg.Buf, a.m.sends[1].Msg.Buf}, fill(a.pool)...)
	a.fire()
	r.step(20)
	if len(a.m.lost) != 0 || a.links() != 1 {
		t.Fatalf("two chunk write frames with a's pool short: lost %v, a holds %d links", a.m.lost, a.links())
	}
	release(a.pool, held)
}

// A frame sent on a link that holds a chunk write's frame waits behind it.
func TestAFrameAfterAHeldChunkWriteFrameIsHeld(t *testing.T) {
	r := newRig(t, 2, 16<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	a.send(b.id, "w1", bytes.Repeat([]byte{7}, core.ChunkSize), false)
	held := append([]core.IOBuf{a.m.sends[0].Msg.Buf}, fill(a.pool)...)
	a.fire()
	r.step(20)
	a.send(b.id, "small", nil, false)
	a.fire()
	r.step(20)
	if len(a.m.lost) != 0 || a.links() != 1 {
		t.Fatalf("an inline frame after a held chunk write frame: lost %v, a holds %d links", a.m.lost, a.links())
	}
	release(a.pool, held)
}

// While one link holds a chunk write's frame, a frame another link has no buffer for is held too:
// the chunk frame's data is not on the heap, so it leaves the heap's bound to the others.
func TestAFrameOnAnotherLinkIsHeldBesideAChunkWriteFrame(t *testing.T) {
	r := newRig(t, 3, 16<<20)
	a, b, c := r.nodes[0], r.nodes[1], r.nodes[2]
	r.reach(a, b)
	a.send(c.id, "hi", nil, true)
	a.fire()
	r.step(20)
	a.send(b.id, "w1", bytes.Repeat([]byte{7}, core.ChunkSize), false)
	held := append([]core.IOBuf{a.m.sends[0].Msg.Buf}, fill(a.pool)...)
	a.fire()
	r.step(20)
	a.send(c.id, "small", nil, false)
	a.fire()
	r.step(20)
	if len(a.m.lost) != 0 || a.links() != 2 {
		t.Fatalf("an inline frame to c while a chunk write frame to b is held: lost %v, a holds %d links", a.m.lost, a.links())
	}
	release(a.pool, held)
}

// A Reply buffer a held link keeps is freed once it is sent to every peer it went to, not when
// the pass that sent it ends.
func TestAHeldReplyIsFreedOnceSentToEveryPeer(t *testing.T) {
	r := newRig(t, 3, 1<<20)
	a, b, c := r.nodes[0], r.nodes[1], r.nodes[2]
	r.reach(a, b)
	a.send(c.id, "hi", nil, true)
	a.fire()
	r.step(20)
	data := bytes.Repeat([]byte{9}, 64<<10)
	a.send(b.id, "r", data, true)
	both := a.m.sends[len(a.m.sends)-1]
	both.Peer = c.id
	a.m.sends = append(a.m.sends, both)
	held := fill(a.pool)
	a.fire()
	r.step(20)
	if a.pool.Live() != len(held)+1 || a.links() != 2 {
		t.Fatalf("held: a keeps %d buffers besides the pool's %d, holds %d links", a.pool.Live()-len(held), len(held), a.links())
	}
	release(a.pool, held)
	r.retry()
	for _, n := range []*node{b, c} {
		if len(n.m.data) != 1 || !bytes.Equal(n.m.data[0], data) {
			t.Fatalf("node %d got %d data buffers", n.id.Node, len(n.m.data))
		}
	}
	if a.pool.Live() != 0 || len(a.m.lost) != 0 {
		t.Fatalf("a keeps %d buffers, lost %v", a.pool.Live(), a.m.lost)
	}
}

// A Reply buffer a held link keeps is freed when the link closes, before its PeerLost.
func TestAHeldReplyIsFreedWhenItsLinkCloses(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	a.send(b.id, "r", bytes.Repeat([]byte{9}, 64<<10), true)
	held := fill(a.pool)
	a.fire()
	r.step(20)
	for start := r.s.Time(); len(a.m.lost) == 0 && r.s.Time()-start <= holdLimit; {
		r.retry()
	}
	if len(a.m.lost) != 1 || a.pool.Live() != len(held) {
		t.Fatalf("lost %v, a keeps %d buffers besides the pool's %d", a.m.lost, a.pool.Live()-len(held), len(held))
	}
	release(a.pool, held)
}

// A chunk client resends a write to a new primary after ClientResendAfter and frees its buffer
// once any peer's final answer arrives (chunkstore.Client.recv and release): the old primary's
// answer frees it while the resend still waits on a held link. The driver copied a send's data at
// Execute, so the client was free to; a held send that keeps the buffer by its handle reads it
// after the free.
func TestAResendHeldOnAnotherLinkSurvivesTheBufferFreedOnTheFirstAnswer(t *testing.T) {
	r := newRig(t, 3, 1<<20)
	a, b, c := r.nodes[0], r.nodes[1], r.nodes[2]
	r.reach(a, b)
	a.send(c.id, "hi", nil, true)
	a.fire()
	r.step(20)
	data := bytes.Repeat([]byte{9}, 64<<10)
	a.send(b.id, "w", data, false)
	w := a.m.sends[len(a.m.sends)-1]
	a.fire()
	r.step(20)
	held := fill(a.pool)
	w.Peer = c.id
	a.m.sends = append(a.m.sends, w)
	a.fire()
	r.step(20)
	a.pool.Free(w.Msg.Buf)
	release(a.pool, held)
	r.retry()
	if len(c.m.data) != 1 || !bytes.Equal(c.m.data[0], data) || len(a.m.lost) != 0 {
		t.Fatalf("c got %d data buffers; a lost %v", len(c.m.data), a.m.lost)
	}
}

// A fenced session's chunk client frees every write's buffer at once (chunkstore.Client.Abandon,
// "every send must have been executed"), with no PeerLost: a send held for want of a buffer still
// names one, and the pool those frees refill unloads it next.
func TestASendHeldWhenItsClientIsAbandonedSurvivesTheFree(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	data := bytes.Repeat([]byte{5}, 64<<10)
	a.send(b.id, "w", data, false)
	w := a.m.sends[len(a.m.sends)-1]
	held := fill(a.pool)
	a.fire()
	r.step(20)
	a.pool.Free(w.Msg.Buf)
	release(a.pool, held)
	r.retry()
	if l := link(b.d, a.id.Node); l.Why == trace.CloseBadFrame || len(b.m.data) == 1 && !bytes.Equal(b.m.data[0], data) {
		t.Fatalf("b closed for %q, got %d data buffers", l.Reason(), len(b.m.data))
	}
}

// A recovery image the chunk store took from its pool's reserve, because writes it holds back
// fill the rest, leaves the loop in a send; the send must get it out with that ordinary room still
// full, or the image never reaches the member lacking the chunk and the writes wait for ever, as in
// #194. It goes in the pass it is sent, without a hold, where a driver framing every send in
// ordinary room held the link and then closed it for no_buffer.
func TestAnImageInThePoolsReserveIsSentWithTheRestOfThePoolFull(t *testing.T) {
	const reserve = 256 << 10
	r := newRig(t, 2, 1<<20+reserve)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	r.reach(a, b)
	held := fill(a.pool)
	img, err := a.pool.AllocReserved(64 << 10)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{7}, 64<<10)
	copy(a.pool.Bytes(img), data)
	send := core.Action{Kind: core.ActNetSend, Peer: b.id, Reserve: true}
	if err := send.Msg.SetInline([]byte("image")); err != nil {
		t.Fatal(err)
	}
	send.Msg.Buf = img
	a.m.sends = append(a.m.sends, send)
	a.fire()
	r.step(20)
	if len(b.m.recvs) != 2 || !bytes.Equal(b.m.data[0], data) || len(a.m.lost) != 0 {
		t.Fatalf("b got %d messages, a lost %v; a's link to b: %+v", len(b.m.recvs), a.m.lost, link(a.d, b.id.Node))
	}
	release(a.pool, held)
	a.pool.Free(img)
}

// sendReserved queues a send to peer of data in a buffer of nd's pool's reserve, as a recovery
// image is, and returns the buffer.
func (nd *node) sendReserved(peer core.NodeID, inline string, data []byte) core.IOBuf {
	img, err := nd.pool.AllocReserved(len(data))
	if err != nil {
		panic(err)
	}
	copy(nd.pool.Bytes(img), data)
	a := core.Action{Kind: core.ActNetSend, Peer: peer, Reserve: true}
	if err := a.Msg.SetInline([]byte(inline)); err != nil {
		panic(err)
	}
	a.Msg.Buf = img
	nd.m.sends = append(nd.m.sends, a)
	return img
}

// names is the inline bytes of the messages nd received, in order.
func (nd *node) names() []string {
	var names []string
	for _, ev := range nd.m.recvs {
		names = append(names, string(ev.Msg.Inline()))
	}
	return names
}

// The receiving side of the image above: a member or primary whose pool is full outside the
// reserve, as the writes held for the recovery leave it, takes the image into its own reserve, where
// a frame's data from ordinary room held the link and closed it for no_buffer.
func TestAnImageFromTheSendersReserveIsReceivedIntoTheReceiversReserve(t *testing.T) {
	const reserve = 256 << 10
	r := newRig(t, 2, 1<<20+reserve)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	b.pool.Reserve(reserve)
	r.reach(a, b)
	held := fill(b.pool)
	data := bytes.Repeat([]byte{7}, 64<<10)
	img := a.sendReserved(b.id, "image", data)
	a.fire()
	r.step(20)
	for start := r.s.Time(); len(b.m.recvs) < 2 && len(a.m.lost)+len(b.m.lost) == 0 && r.s.Time()-start <= holdLimit; {
		r.retry()
	}
	if len(b.m.recvs) != 2 || !bytes.Equal(b.m.data[0], data) || len(a.m.lost)+len(b.m.lost) != 0 {
		t.Fatalf("b got %q, lost %v %v; b's link to a: %+v", b.names(), a.m.lost, b.m.lost, link(b.d, a.id.Node))
	}
	release(b.pool, held)
	a.pool.Free(img)
}

// An image sent behind a small frame the full pool held, as a reply is, still goes out: the
// bytes before its data, no more than its head and that frame, take a buffer from the reserve, and
// its data goes in place, where unloading took ordinary room only. While held, the link's facts
// count the image's bytes as from the reserve.
func TestAnImageBehindASmallHeldFrameGoesOutWithThePoolFull(t *testing.T) {
	const reserve = 256 << 10
	r := newRig(t, 2, 1<<20+reserve)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	r.reach(a, b)
	held := fill(a.pool)
	a.send(b.id, "ack", nil, false)
	data := bytes.Repeat([]byte{7}, 200<<10)
	img := a.sendReserved(b.id, "image", data)
	a.fire()
	r.step(20)
	if l := link(a.d, b.id.Node); l.HeldBytes == 0 || l.HeldReserve != len(data) {
		t.Fatalf("a's link to b holds %d bytes, %d of them from the reserve; the test needs the ack and the image held", l.HeldBytes, l.HeldReserve)
	}
	for start := r.s.Time(); len(b.m.recvs) < 3 && len(a.m.lost) == 0 && r.s.Time()-start <= holdLimit; {
		r.retry()
	}
	if !slices.Equal(b.names(), []string{"hi", "ack", "image"}) || !bytes.Equal(b.m.data[0], data) || len(a.m.lost) != 0 {
		t.Fatalf("b got %q, a lost %v; a's link to b: %+v", b.names(), a.m.lost, link(a.d, b.id.Node))
	}
	release(a.pool, held)
	a.pool.Free(img)
}

// A link a full pool holds gathers every small frame its machine sends meanwhile, a member's
// acknowledgments and the loop pair's heartbeats, each inline only. An image sent behind several of
// them still goes out: their bytes take blocks of the reserve, where unloading once took a reserve
// block only for the bytes of a head, and the image waited for ordinary room until the link closed
// for no_buffer.
func TestAnImageBehindSeveralSmallHeldFramesGoesOutWithThePoolFull(t *testing.T) {
	const reserve = 256 << 10
	r := newRig(t, 2, 1<<20+reserve)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	r.reach(a, b)
	held := fill(a.pool)
	ack := strings.Repeat("k", 60)
	for range 4 {
		a.send(b.id, ack, nil, false)
	}
	data := bytes.Repeat([]byte{7}, 200<<10)
	img := a.sendReserved(b.id, "image", data)
	a.fire()
	r.step(20)
	for start := r.s.Time(); len(b.m.recvs) < 6 && len(a.m.lost) == 0 && r.s.Time()-start <= holdLimit; {
		r.retry()
	}
	if want := []string{"hi", ack, ack, ack, ack, "image"}; !slices.Equal(b.names(), want) || len(a.m.lost) != 0 {
		t.Fatalf("b got %d messages, a lost %v; a's link to b: %+v", len(b.m.recvs), a.m.lost, link(a.d, b.id.Node))
	}
	release(a.pool, held)
	a.pool.Free(img)
}

// A reply's image sent in place to two peers, as a primary sends a recovery's to the members
// lacking the chunk, reaches both with the frames after it, and goes back to the pool once both
// links have written it, not at the machine's free.
func TestAnImageSentInPlaceToTwoPeersIsFreedOnceBothWroteIt(t *testing.T) {
	const reserve = 256 << 10
	r := newRig(t, 3, 1<<20+reserve)
	a, b, c := r.nodes[0], r.nodes[1], r.nodes[2]
	a.pool.Reserve(reserve)
	a.send(b.id, "hi", nil, true)
	a.send(c.id, "hi", nil, true)
	a.fire()
	r.step(20)
	data := bytes.Repeat([]byte{7}, 64<<10)
	a.sendReserved(b.id, "image", data)
	a.m.sends[0].Reply = true
	a.m.sends = append(a.m.sends, a.m.sends[0])
	a.m.sends[1].Peer = c.id
	a.send(b.id, "to b", nil, false)
	a.send(c.id, "to c", nil, false)
	a.fire()
	r.step(200)
	for _, x := range []*node{b, c} {
		if want := []string{"hi", "image", "to " + string(rune('a'+x.id.Node-1))}; !slices.Equal(x.names(), want) || !bytes.Equal(x.m.data[0], data) {
			t.Fatalf("node %d got %q, want %q; lost %v %v", x.id.Node, x.names(), want, a.m.lost, x.m.lost)
		}
	}
	if u := a.pool.Use(); u.ReserveUsed != 0 || u.Live != 0 {
		t.Fatalf("a's pool once both links wrote the image: %+v", u)
	}
}

// An image whose head fits the link's last batch buffer but whose data finds the link's queue full
// (the loop's maxIOV frames) waits whole, its data held behind its queued head, and goes out in
// order with what is sent after it.
func TestAnImageWhoseDataFindsTheQueueFullWaitsWhole(t *testing.T) {
	const reserve = 1 << 20
	r := newRig(t, 2, 2<<20+reserve)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	r.reach(a, b)
	block := bytes.Repeat([]byte{7}, core.BlockSize)
	image := func(name string) {
		a.sendReserved(b.id, name, block)
		a.m.sends[len(a.m.sends)-1].Reply = true
	}
	a.send(b.id, "ack", nil, false)
	want := []string{"hi", "ack"}
	for i := range 31 {
		image(fmt.Sprint("image", i))
		want = append(want, fmt.Sprint("image", i))
	}
	big := bytes.Repeat([]byte{8}, 38*core.BlockSize)
	a.send(b.id, "ack", nil, false)
	a.send(b.id, "big", big, true)
	image("last")
	a.send(b.id, "after", nil, false)
	want = append(want, "ack", "big", "last", "after")
	a.fire()
	r.step(20)
	for start := r.s.Time(); len(b.m.recvs) < len(want) && len(a.m.lost)+len(b.m.lost) == 0 && r.s.Time()-start <= holdLimit; {
		r.retry()
	}
	if !slices.Equal(b.names(), want) || len(a.m.lost)+len(b.m.lost) != 0 {
		t.Fatalf("b got %q, lost %v %v", b.names(), a.m.lost, b.m.lost)
	}
	if !bytes.Equal(b.m.data[31], big) || !bytes.Equal(b.m.data[32], block) {
		t.Fatal("the data after the full queue differs")
	}
	if u := a.pool.Use(); u.Live != 0 {
		t.Fatalf("a's pool once all was written: %+v", u)
	}
}

// A connection a loop holds back for want of a buffer reads as unread for its peer alone, from the
// first refusal to the frame's delivery or the close, and a frame behind the one that waits, small
// enough for the room left, is not delivered before it: what an owner of a file's group must not count
// as its mount's silence (#529).
func TestAHeldConnectionReadsAsUnreadForItsPeer(t *testing.T) {
	r := newRig(t, 3, 1<<20)
	a, b, c := r.nodes[0], r.nodes[1], r.nodes[2]
	r.reach(a, b)
	r.reach(c, b)
	want := func(when string, unread bool) {
		t.Helper()
		if b.d.Unread(a.id) != unread || b.d.Unread(c.id) {
			t.Fatalf("%s, a's connection is unread %v and c's %v, want %v and false", when, b.d.Unread(a.id), b.d.Unread(c.id), unread)
		}
	}
	want("with room", false)
	held := fill(b.pool)
	a.send(b.id, "write", make([]byte, 28<<10), true)
	a.send(b.id, "answer", nil, true)
	a.fire()
	r.step(20)
	r.retry()
	want("with b's pool full", true)
	if n := len(b.m.recvs); n != 2 {
		t.Fatalf("b got %d messages with its pool full, want the 2 hellos' alone", n)
	}
	release(b.pool, held)
	r.retry()
	want("once read", false)
	if n := len(b.m.recvs); n != 4 {
		t.Fatalf("b got %d messages once its pool had room, want 4", n)
	}
	held = fill(b.pool)
	a.send(b.id, "write", make([]byte, 28<<10), true)
	a.fire()
	r.step(20)
	for start := r.s.Time(); len(b.m.lost) == 0 && r.s.Time()-start <= holdLimit; {
		want("held again", true)
		r.retry()
	}
	want("once closed", false)
	release(b.pool, held)
}
