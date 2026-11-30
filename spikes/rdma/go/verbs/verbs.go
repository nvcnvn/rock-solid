// Package verbs reaches libibverbs without cgo: purego loads it at run time and calls its
// exported functions, and the data path calls the provider's function pointers in ibv_context's
// ops, which verbs.h's static inline ibv_post_send, ibv_post_recv and ibv_poll_cq call too.
// Every structure libibverbs reads or writes lives in off-heap memory (Arena), so the collector
// never sees a pointer C holds.
package verbs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

var fn struct {
	getDeviceList, freeDeviceList, getDeviceName, openDevice, closeDevice uintptr
	queryPort, queryGID, allocPD, deallocPD, regMR, deregMR               uintptr
	createChannel, destroyChannel, createCQ, destroyCQ, getCQEvent, ackCQ uintptr
	createQP, modifyQP, destroyQP                                         uintptr
}

// Load opens libibverbs; an error means the node has no rdma-core and talks TCP.
func Load() error {
	lib, err := purego.Dlopen("libibverbs.so.1", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return err
	}
	for name, p := range map[string]*uintptr{
		"ibv_get_device_list": &fn.getDeviceList, "ibv_free_device_list": &fn.freeDeviceList,
		"ibv_get_device_name": &fn.getDeviceName, "ibv_open_device": &fn.openDevice,
		"ibv_close_device": &fn.closeDevice, "ibv_query_port": &fn.queryPort, "ibv_query_gid": &fn.queryGID,
		"ibv_alloc_pd": &fn.allocPD, "ibv_dealloc_pd": &fn.deallocPD, "ibv_reg_mr": &fn.regMR,
		"ibv_dereg_mr": &fn.deregMR, "ibv_create_comp_channel": &fn.createChannel,
		"ibv_destroy_comp_channel": &fn.destroyChannel, "ibv_create_cq": &fn.createCQ,
		"ibv_destroy_cq": &fn.destroyCQ, "ibv_get_cq_event": &fn.getCQEvent, "ibv_ack_cq_events": &fn.ackCQ,
		"ibv_create_qp": &fn.createQP, "ibv_modify_qp": &fn.modifyQP, "ibv_destroy_qp": &fn.destroyQP,
	} {
		if *p, err = purego.Dlsym(lib, name); err != nil {
			return err
		}
	}
	return nil
}

func call(f uintptr, args ...uintptr) uintptr {
	r, _, _ := purego.SyscallN(f, args...)
	return r
}

func u32(p uintptr) uint32  { return *(*uint32)(unsafe.Pointer(p)) }
func ptr(p uintptr) uintptr { return *(*uintptr)(unsafe.Pointer(p)) }
func cstr(p uintptr) string {
	var b []byte
	for ; *(*byte)(unsafe.Pointer(p)) != 0; p++ {
		b = append(b, *(*byte)(unsafe.Pointer(p)))
	}
	return string(b)
}

// Arena is off-heap memory for the structures libibverbs reads and writes.
type Arena struct {
	b    []byte
	used int
}

// NewArena maps n bytes.
func NewArena(n int) (*Arena, error) {
	b, err := unix.Mmap(-1, 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	return &Arena{b: b}, err
}

// Take carves n zeroed bytes, 8-aligned, and returns their address.
func (a *Arena) Take(n int) uintptr {
	n = (n + 7) &^ 7
	if a.used+n > len(a.b) {
		panic("verbs: arena full")
	}
	p := uintptr(unsafe.Pointer(&a.b[a.used]))
	a.used += n
	return p
}

// Bytes is the arena memory at p, n long.
func Bytes(p uintptr, n int) []byte { return unsafe.Slice((*byte)(unsafe.Pointer(p)), n) }

// Addr is b's first byte's address.
func Addr(b []byte) uintptr { return uintptr(unsafe.Pointer(unsafe.SliceData(b))) }

func put8(p uintptr, off int, v uint8)   { *(*uint8)(unsafe.Pointer(p + uintptr(off))) = v }
func put32(p uintptr, off int, v uint32) { *(*uint32)(unsafe.Pointer(p + uintptr(off))) = v }
func put64(p uintptr, off int, v uint64) { *(*uint64)(unsafe.Pointer(p + uintptr(off))) = v }
func get32(p uintptr, off int) uint32    { return *(*uint32)(unsafe.Pointer(p + uintptr(off))) }
func get64(p uintptr, off int) uint64    { return *(*uint64)(unsafe.Pointer(p + uintptr(off))) }

// Device is an open device's context, its protection domain and the port and GID it talks on.
type Device struct {
	Name     string
	ctx, pd  uintptr
	Port     uint8
	GIDIndex int
	GID      [16]byte
	MTU      uint32
	scratch  *Arena
	poll     uintptr
	notify   uintptr
	send     uintptr
	recv     uintptr
}

// OpenFirst opens the first device and finds its RoCE v2 IPv4 GID on port 1.
func OpenFirst() (*Device, error) {
	a, err := NewArena(64 << 10)
	if err != nil {
		return nil, err
	}
	nump := a.Take(4)
	list := call(fn.getDeviceList, nump)
	if list == 0 || u32(nump) == 0 {
		return nil, errors.New("verbs: no RDMA device")
	}
	defer call(fn.freeDeviceList, list)
	dev := ptr(list)
	d := &Device{Name: cstr(call(fn.getDeviceName, dev)), Port: 1, scratch: a}
	if d.ctx = call(fn.openDevice, dev); d.ctx == 0 {
		return nil, fmt.Errorf("verbs: open %s failed", d.Name)
	}
	pa := a.Take(portAttrSize + 64)
	if r := call(fn.queryPort, d.ctx, uintptr(d.Port), pa); r != 0 {
		return nil, fmt.Errorf("verbs: query port: %d", int32(r))
	}
	d.MTU = get32(pa, paActiveMTU)
	gid := a.Take(16)
	d.GIDIndex = -1
	for i := 0; i < 16 && d.GIDIndex < 0; i++ {
		if call(fn.queryGID, d.ctx, uintptr(d.Port), uintptr(i), gid) != 0 {
			break
		}
		g := Bytes(gid, 16)
		if binary.BigEndian.Uint64(g) == 0 && binary.BigEndian.Uint32(g[8:]) == 0xffff {
			d.GIDIndex = i
			copy(d.GID[:], g)
		}
	}
	if d.GIDIndex < 0 {
		return nil, errors.New("verbs: no IPv4 RoCE v2 GID")
	}
	if d.pd = call(fn.allocPD, d.ctx); d.pd == 0 {
		return nil, errors.New("verbs: alloc pd failed")
	}
	d.poll, d.notify = ptr(d.ctx+ctxPollCQ), ptr(d.ctx+ctxReqNotifyCQ)
	d.send, d.recv = ptr(d.ctx+ctxPostSend), ptr(d.ctx+ctxPostRecv)
	return d, nil
}

// Access flags for RegMR.
const (
	AccessLocalWrite  = 1
	AccessRemoteWrite = 2
	AccessRemoteRead  = 4
)

// MR is a registered memory region.
type MR struct {
	p          uintptr
	Lkey, Rkey uint32
}

// RegMR registers b, which must stay mapped until DeregMR.
func (d *Device) RegMR(b []byte, access int) (MR, error) {
	p, _, errno := purego.SyscallN(fn.regMR, d.pd, Addr(b), uintptr(len(b)), uintptr(access))
	if p == 0 {
		return MR{}, fmt.Errorf("verbs: reg_mr %d bytes: %w", len(b), unix.Errno(errno))
	}
	return MR{p: p, Lkey: u32(p + mrLkey), Rkey: u32(p + mrRkey)}, nil
}

// DeregMR undoes RegMR.
func (d *Device) DeregMR(m MR) { call(fn.deregMR, m.p) }

// Channel is a completion channel: Fd turns readable when an armed CQ gets a completion.
type Channel struct {
	p  uintptr
	Fd int
}

// NewChannel makes a completion channel with a non-blocking fd.
func (d *Device) NewChannel() (*Channel, error) {
	p := call(fn.createChannel, d.ctx)
	if p == 0 {
		return nil, errors.New("verbs: create comp channel failed")
	}
	c := &Channel{p: p, Fd: int(int32(u32(p + channelFd)))}
	return c, unix.SetNonblock(c.Fd, true)
}

// CQ is a completion queue.
type CQ struct {
	d    *Device
	p    uintptr
	out  uintptr // two pointer slots for ibv_get_cq_event
	acks uint32
	a    *args
}

// NewCQ makes a CQ of n entries reporting to ch, or to nobody with ch nil.
func (d *Device) NewCQ(n int, ch *Channel) (*CQ, error) {
	var chp uintptr
	if ch != nil {
		chp = ch.p
	}
	p := call(fn.createCQ, d.ctx, uintptr(n), 0, chp, 0)
	if p == 0 {
		return nil, errors.New("verbs: create cq failed")
	}
	return &CQ{d: d, p: p, out: d.scratch.Take(16), a: (*args)(unsafe.Pointer(d.scratch.Take(int(unsafe.Sizeof(args{})))))}, nil
}

// Poll fills wcs, an arena block of n work completions, and returns how many it filled.
func (c *CQ) Poll(wcs uintptr, n int) int {
	return int(int32(call4(c.a, c.d.poll, c.p, uintptr(n), wcs, 0)))
}

// Arm asks for a channel event on the next completion.
func (c *CQ) Arm() error {
	if r := call4(c.a, c.d.notify, c.p, 0, 0, 0); int32(r) != 0 {
		return fmt.Errorf("verbs: req_notify_cq: %d", int32(r))
	}
	return nil
}

// Events takes every event waiting on ch, which must be c's, and reports whether there was one;
// the acks are batched and sent before Destroy.
func (c *CQ) Events(ch *Channel) bool {
	got := false
	for {
		if r := call4(c.a, fn.getCQEvent, ch.p, c.out, c.out+8, 0); int32(r) != 0 {
			break
		}
		got = true
		if c.acks++; c.acks == 1024 {
			call4(c.a, fn.ackCQ, c.p, uintptr(c.acks), 0, 0)
			c.acks = 0
		}
	}
	return got
}

// Destroy acks what Events took and destroys c.
func (c *CQ) Destroy() {
	if c.acks > 0 {
		call(fn.ackCQ, c.p, uintptr(c.acks))
	}
	call(fn.destroyCQ, c.p)
}

// QP is a reliable-connection queue pair.
type QP struct {
	d    *Device
	p    uintptr
	Num  uint32
	bad  uintptr
	attr uintptr
	a    *args
}

// NewQP makes an RC QP on cq for both directions.
func (d *Device) NewQP(a *Arena, cq *CQ, sendWR, recvWR, sendSGE int) (*QP, error) {
	ia := a.Take(qpInitSize)
	put64(ia, qiSendCQ, uint64(cq.p))
	put64(ia, qiRecvCQ, uint64(cq.p))
	put32(ia, qiMaxSendWR, uint32(sendWR))
	put32(ia, qiMaxRecvWR, uint32(recvWR))
	put32(ia, qiMaxSendSGE, uint32(sendSGE))
	put32(ia, qiMaxRecvSGE, 1)
	put32(ia, qiType, 2) // IBV_QPT_RC
	p, _, errno := purego.SyscallN(fn.createQP, d.pd, ia)
	if p == 0 {
		return nil, fmt.Errorf("verbs: create qp: %w", unix.Errno(errno))
	}
	return &QP{d: d, p: p, Num: u32(p + qpNum), bad: a.Take(8), attr: a.Take(qpAttrSize), a: (*args)(unsafe.Pointer(a.Take(int(unsafe.Sizeof(args{})))))}, nil
}

// Remote is what a peer tells over TCP to connect its QP to ours.
type Remote struct {
	QPN, PSN uint32
	GID      [16]byte
}

// Connect moves q through INIT, RTR and RTS to the peer's QP, with transport retries bounded
// (retry_cnt 6, rnr_retry 6), since Soft-RoCE treats 7 as forever.
func (q *QP) Connect(psn uint32, r Remote) error {
	const (
		init_ = 1
		rtr   = 2
		rts   = 3
	)
	a := q.attr
	clear(Bytes(a, qpAttrSize))
	put32(a, qaState, init_)
	put8(a, qaPort, q.d.Port)
	put32(a, qaAccess, AccessLocalWrite|AccessRemoteWrite|AccessRemoteRead)
	// IBV_QP_STATE | IBV_QP_PKEY_INDEX | IBV_QP_PORT | IBV_QP_ACCESS_FLAGS
	if err := q.modify(1 | 16 | 32 | 8); err != nil {
		return fmt.Errorf("INIT: %w", err)
	}
	clear(Bytes(a, qpAttrSize))
	put32(a, qaState, rtr)
	put32(a, qaPathMTU, q.d.MTU)
	put32(a, qaDestQPN, r.QPN)
	put32(a, qaRQPSN, r.PSN)
	put8(a, qaMaxDestRdAtomic, 1)
	put8(a, qaMinRNRTimer, 12) // 0.64 ms
	copy(Bytes(a+qaDGID, 16), r.GID[:])
	put8(a, qaSGIDIndex, uint8(q.d.GIDIndex))
	put8(a, qaHopLimit, 64)
	put8(a, qaIsGlobal, 1)
	put8(a, qaAHPort, q.d.Port)
	// STATE | AV | PATH_MTU | DEST_QPN | RQ_PSN | MAX_DEST_RD_ATOMIC | MIN_RNR_TIMER
	if err := q.modify(1 | 128 | 256 | 1<<20 | 1<<12 | 1<<17 | 1<<15); err != nil {
		return fmt.Errorf("RTR: %w", err)
	}
	clear(Bytes(a, qpAttrSize))
	put32(a, qaState, rts)
	put32(a, qaSQPSN, psn)
	put8(a, qaTimeout, 14) // 67 ms
	put8(a, qaRetryCnt, 6)
	put8(a, qaRNRRetry, 6)
	put8(a, qaMaxRdAtomic, 1)
	// STATE | TIMEOUT | RETRY_CNT | RNR_RETRY | SQ_PSN | MAX_QP_RD_ATOMIC
	if err := q.modify(1 | 512 | 1024 | 2048 | 1<<16 | 1<<13); err != nil {
		return fmt.Errorf("RTS: %w", err)
	}
	return nil
}

func (q *QP) modify(mask int) error {
	if r := call(fn.modifyQP, q.p, q.attr, uintptr(mask)); r != 0 {
		return unix.Errno(r)
	}
	return nil
}

// Destroy destroys q; its CQ may still hold its completions.
func (q *QP) Destroy() { call(fn.destroyQP, q.p) }

// PostSend posts the chain of send WRs at wr.
func (q *QP) PostSend(wr uintptr) error {
	if r := call4(q.a, q.d.send, q.p, wr, q.bad, 0); int32(r) != 0 {
		return unix.Errno(int32(r))
	}
	return nil
}

// PostRecv posts the chain of receive WRs at wr.
func (q *QP) PostRecv(wr uintptr) error {
	if r := call4(q.a, q.d.recv, q.p, wr, q.bad, 0); int32(r) != 0 {
		return unix.Errno(r)
	}
	return nil
}

// Send opcodes and flags.
const (
	OpSend        = 2
	OpSendWithImm = 3
	FlagSignaled  = 2
)

// SetSendWR fills the send WR at wr with one SGE at sge.
func SetSendWR(wr, sge uintptr, id uint64, next uintptr, addr uint64, n, lkey uint32, op, flags int, imm uint32) {
	put64(sge, 0, addr)
	put32(sge, 8, n)
	put32(sge, 12, lkey)
	put64(wr, swrID, id)
	put64(wr, swrNext, uint64(next))
	put64(wr, swrSGList, uint64(sge))
	put32(wr, swrNumSGE, 1)
	put32(wr, swrOpcode, uint32(op))
	put32(wr, swrFlags, uint32(flags))
	put32(wr, swrImm, imm)
}

// SetRecvWR fills the receive WR at wr with one SGE at sge.
func SetRecvWR(wr, sge uintptr, id uint64, next uintptr, addr uint64, n, lkey uint32) {
	put64(sge, 0, addr)
	put32(sge, 8, n)
	put32(sge, 12, lkey)
	put64(wr, rwrID, id)
	put64(wr, rwrNext, uint64(next))
	put64(wr, rwrSGList, uint64(sge))
	put32(wr, rwrNumSGE, 1)
}

// WC is a work completion read out of the arena.
type WC struct {
	ID      uint64
	Status  uint32
	Opcode  uint32
	ByteLen uint32
	Imm     uint32
	QPN     uint32
	HasImm  bool
}

// SendWRSize and the rest size the arena blocks a caller lays out.
const (
	SendWRSize = sendWRSize
	RecvWRSize = recvWRSize
	SGESize    = sgeSize
	WCSize     = wcSize
)

// ReadWC reads the i'th completion of the block at wcs.
func ReadWC(wcs uintptr, i int) WC {
	p := wcs + uintptr(i*wcSize)
	return WC{ID: get64(p, wcID), Status: get32(p, wcStatus), Opcode: get32(p, wcOpcode), ByteLen: get32(p, wcByteLen),
		Imm: get32(p, wcImm), QPN: get32(p, wcQPNum), HasImm: get32(p, wcFlags)&2 != 0}
}

// SetSendWRNoSGE makes the send WR at wr carry no bytes.
func SetSendWRNoSGE(wr uintptr) {
	put64(wr, swrSGList, 0)
	put32(wr, swrNumSGE, 0)
}

// SetSendWRNext points the send WR at wr to next, 0 ending the chain.
func SetSendWRNext(wr, next uintptr) { put64(wr, swrNext, uint64(next)) }

// PollPurego is Poll through purego.SyscallN, for comparing the two.
func (c *CQ) PollPurego(wcs uintptr, n int) int {
	r, _, _ := purego.SyscallN(c.d.poll, c.p, uintptr(n), wcs)
	return int(int32(r))
}

// PollFn is poll_cq's address and c's, for calling it some other way.
func (c *CQ) PollFn() (fn, cq uintptr) { return c.d.poll, c.p }
