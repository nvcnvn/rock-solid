package trace

import (
	"bytes"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

var everyName = []string{
	"1000252 2 event pass=81 NetRecv peer=5 msg=write",
	"1000252 2 event pass=81 PeerLost peer=5.1",
	"1001207 2 event pass=82 DiskDone io=41 err=ok",
	"1001207 2 event pass=82 Timer timer=9",
	"1001207 2 event pass=82 Timer timer=poll",
	"1001207 2 event pass=82 Timer timer=meta+2",
	"1001207 2 event pass=82 Resumed",
	"1000253 2 action pass=81 NetSend peer=7.3 msg=peering_reply",
	"1000253 2 action pass=81 DiskRead io=40 lba=67 len=4096",
	"1000253 2 action pass=81 DiskWrite round=7 io=41 lba=67 len=12288 vec=3",
	"1000253 2 action pass=81 DiskFsync round=7 io=42 linked=1",
	"1000253 2 action pass=81 DiskTrim io=43 lba=1024 len=1048576",
	"1000253 2 action pass=81 SetTimer timer=9 at=2000000",
	"1000253 2 action pass=81 SetTimer timer=purg+0 at=2000000",
	"1000253 2 action pass=81 Entry round=7 type=freeze vol=1 inode=2 index=3",
	"1000250 2 syscall pass=81 epoll_wait ready=3",
	"1000251 2 syscall pass=81 read fd=17 bytes=4096",
	"1000254 2 syscall pass=81 writev fd=21 iov=3 bytes=12416",
	"1000254 2 syscall pass=81 io_uring_enter submit=2 wait=0 took=1 errno=0",
	"1000254 2 syscall pass=81 timerfd_settime at=2000000",
	"1000254 2 syscall pass=81 eventfd_write fd=9",
	"1000254 2 syscall pass=81 epoll_ctl fd=7 in=1 out=1",
	"1000254 2 syscall pass=81 close fd=7",
	"1000255 2 output pass=81 Durable round=7 lsn=12",
	"1000255 2 output pass=81 Failed err=nospace",
	"1000255 2 output pass=81 CheckpointDone lsn=12",
	"1001207 2 event pass=82 Crash",
	"1001207 2 event pass=82 Restart",
	"1000253 2 event pass=81 Drop peer=7.3 msg=write_reply",
	"1001207 2 event pass=82 Pause stop=1 lost=0 len=2500000",
	"1001207 2 event pass=83 Resume",
	"1000255 2 output pass=81 Table epoch=3",
	"1000255 2 output pass=81 PGEntry pg=1 interval=2 activated=1 minlive=2",
	"1000255 2 output pass=81 Member pg=1 disk=2 mark=0 leaving=0",
	"1000255 2 output pass=81 Adopt epoch=3",
	"1000255 2 output pass=81 Send id=1 chunk=9 pg=1 span=4096 identity=4294967297",
	"1000255 2 output pass=81 Order id=1 chunk=9 version=4294967297 identity=4294967297",
	"1000255 2 output pass=81 Logged chunk=9 version=4294967297",
	"1000255 2 output pass=81 Committed chunk=9 version=4294967297",
	"1000255 2 output pass=81 PeerReply pg=1 interval=2 disk=2 decided=1 lost=0",
	"1000255 2 output pass=81 PeerChunk disk=2 chunk=9 whole=4294967297 logged=4294967297 list=0",
	"1000255 2 output pass=81 Decide pg=1 interval=2",
	"1000255 2 output pass=81 Kept chunk=9 kept=4294967297",
	"1000255 2 output pass=81 Persisted pg=1 interval=2 disk=2",
	"1000255 2 output pass=81 Activate pg=1 interval=2",
	"1000255 2 output pass=81 Recovered chunk=9 version=4294967297 source=3 interval=2",
	"1000255 2 output pass=81 Recovering chunk=9 source=3 interval=2 version=4",
	"1000255 2 output pass=81 Reported pg=1 interval=2",
	"1000255 2 output pass=81 Ask pg=1 interval=2",
	"1000255 2 output pass=81 Format disk=5",
	"1000256 2 output pass=82 Lost disk=5",
	"1000255 2 output pass=81 Accepted chunk=9 version=4294967297",
	"1000255 2 output pass=81 MemberFail chunk=9 version=4294967297 gone=1 recover=0 unready=0",
	"1000255 2 output pass=81 PastInterval pg=1 interval=3 minlive=2",
	"1000255 2 output pass=81 Fail chunk=9 version=4294967297",
	"1000255 2 output pass=81 Listed disk=2 chunk=9 version=4294967297",
	"1000255 2 output pass=81 RecoverOrder chunk=9 source=3 interval=2",
	"3000100 0 output pass=210 Handoff to=3 disk=1 records=12 batch=7",
	"3000105 3 event pass=88 Take from=0 disk=1 records=12 batch=7",
	"3001061 3 output pass=90 Notice to=0 disk=1 lsn=812 batches=7",
	"3000107 3 event pass=89 PoolWait from=0 disk=1 records=12 batch=7",
	"1000255 2 output pass=81 RecoverRead chunk=9 interval=2",
	"1000255 2 output pass=81 RaftEntry index=110 term=1 kind=2 change=50177",
	"1000255 2 output pass=81 RaftSnap index=111 term=1 voters=14 outgoing=0 learners=16",
	"1000255 2 output pass=81 RaftState term=2 lead=2 commit=9 applied=8 flags=1",
	"1000256 2 output pass=82 RaftForced to=4",
	"1000256 2 output pass=82 RaftPlan voters=26 boot=14",
	"1000256 2 output pass=82 RaftSupport lead=2 fort=24 end=0",
	"1000257 2 output pass=83 Reanswer chunk=9 version=4294967298 id=5",
	"1000258 2 output pass=84 Stale id=5 chunk=9 identity=4294967297",
	"1000259 2 output pass=85 Trim chunk=9 identity=4294967297 oldest=6",
	"1000260 2 output pass=86 Heard id=5 version=4294967298",
	"1000261 2 output pass=87 Resends disk=1",
	"1000262 2 output pass=88 ResendEntry disk=1 chunk=9 version=4294967298 identity=4294967297 request=5",
	"1000263 2 output pass=89 PastRefused chunk=9 version=4294967298 interval=2",
	"1000264 65535 output pass=0 Clock boot=1000264 raw=1000200 wall=1764410000000000 run=7 stalled=0",
	"1000265 2 output pass=90 Gap lost=12",
	"0 1.0 output pass=0 LeaseRates raw=960 slew=1226",
	"10000 1.0 output pass=0 LeaseGrant grantor=2 support=1 bound=1040000 margin=45000 held=3",
	"20000 2.0 output pass=0 LeaseBeat peer=1 how=1 held=0",
	"1000000 1.0 output pass=0 LeaseFault fault=2 cut=999990",
	"1000000 1.0 output pass=0 LeaseHeld grantor=2 valid=1 live=1",
	"1000000 1.0 event pass=0 LinkClosed peer=3.1 why=no_buffer errno=0",
	"1000263 2 output pass=90 OwnFail chunk=9 version=4294967298",
	"1000263 2 output pass=91 Full copies=1",
	"1000263 2 output pass=92 FullRead chunk=9 disk=2",
	"1000264 2 output pass=93 Repaired chunk=9 block=3 version=4294967298 mapped=4294967298",
	"1000265 2 output pass=94 PeerDoubt disk=2 chunk=9 doubt=4294967298",
	"1000266 2 output pass=95 BaseAsk chunk=9 version=4294967298 block=3 disk=1",
	"1000267 2 output pass=96 BaseAnswer chunk=9 version=4294967298 block=3 node=0 status=5",
	"1000268 2 output pass=97 BaseEnd chunk=9 version=4294967298 block=3 how=1",
	"1000269 2 output pass=98 File ino=9 session=7 step=9 v=8192 w=4096",
	"1000269 0 output pass=98 Rot disk=2 chunk=9 block=3 version=4294967298",
	"1000270 0 output pass=99 Left pg=1 disk=2",
	"1000271 0 output pass=100 Purge ino=9 step=5 a=0 b=4 c=1",
	"1000272 2 output pass=101 Mapped disk=2 chunk=9 interval=3 mapped=4294967298",
}

const scenarioExample = `1000250 2 syscall pass=81 epoll_wait ready=3
1000251 2 syscall pass=81 read fd=17 bytes=4096
1000252 2 event pass=81 NetRecv peer=5 msg=write
1000253 2 action pass=81 DiskWrite round=7 io=41 lba=67 len=12288 vec=3
1000253 2 action pass=81 DiskFsync round=7 io=42 linked=1
1000254 2 syscall pass=81 writev fd=21 iov=3 bytes=12416
1001207 2 event pass=82 DiskDone io=41 err=ok
1001208 2 event pass=82 DiskDone io=42 err=ok
1001208 2 output pass=82 Durable round=7 lsn=12
1001209 3.2 syscall pass=81 epoll_wait ready=3
`

func TestRecordIs64Bytes(t *testing.T) {
	if got := reflect.TypeFor[Record]().Size(); got != RecordSize {
		t.Fatalf("Record is %d bytes, want %d", got, RecordSize)
	}
}

func TestEveryNameHasALine(t *testing.T) {
	seen := make([]bool, numNames)
	for _, line := range everyName {
		r, err := Parse([]byte(line))
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		seen[r.Name] = true
	}
	for n := Name(1); n < numNames; n++ {
		if !seen[n] {
			t.Errorf("no line for %s", n)
		}
	}
}

func TestEveryKindRoundTrips(t *testing.T) {
	for _, line := range append(everyName, strings.Split(strings.TrimSuffix(scenarioExample, "\n"), "\n")...) {
		r, err := Parse([]byte(line))
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		if got := string(r.Append(nil)); got != line {
			t.Fatalf("re-encoded %q as %q", line, got)
		}
		again, err := Parse(r.Append(nil))
		if err != nil || again != r {
			t.Fatalf("%q parsed back to %+v, %v; want %+v", line, again, err, r)
		}
	}
}

func TestParseFillsFieldsInSchemaOrder(t *testing.T) {
	r, err := Parse([]byte("1000253 3.2 action pass=81 DiskWrite round=7 io=41 lba=67 len=12288 vec=3"))
	if err != nil {
		t.Fatal(err)
	}
	want := Record{Tick: 1000253, Pass: 81, Node: 3, Loop: 2, Sim: true, Name: ActDiskWrite, Fields: [MaxFields]uint64{7, 41, 67, 12288, 3}}
	if r != want {
		t.Fatalf("got %+v, want %+v", r, want)
	}
	r, err = Parse([]byte("7 1.0 event pass=3 Drop peer=2 msg=write"))
	if err != nil {
		t.Fatal(err)
	}
	want = Record{Tick: 7, Pass: 3, Node: 1, Sim: true, Name: EvDrop, Fields: [MaxFields]uint64{Peer(core.NodeID{Node: 2}), uint64(MsgWrite)}}
	if r != want {
		t.Fatalf("got %+v, want %+v", r, want)
	}
	r, err = Parse([]byte("5 0 event pass=1 NetRecv peer=5.2 msg=cut"))
	if err != nil {
		t.Fatal(err)
	}
	if PeerID(r.Fields[0]) != (core.NodeID{Node: 5, Loop: 2}) || Msg(r.Fields[1]) != MsgCut || r.Kind() != KindEvent {
		t.Fatalf("got %+v", r)
	}
}

func TestRandomRecordsRoundTrip(t *testing.T) {
	rng := core.NewRand(1)
	for range 10000 {
		r := randomRecord(rng)
		line := r.Append(nil)
		got, err := Parse(line)
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		if got != r {
			t.Fatalf("%q parsed to %+v, want %+v", line, got, r)
		}
	}
}

func TestEveryKindRejectsBrokenLines(t *testing.T) {
	for _, line := range everyName {
		toks := strings.Split(line, " ")
		fields := toks[5:]
		bad := [][2]string{
			{"extra field", line + " x=1"},
			{"repeated field", line + " " + toks[len(toks)-1]},
			{"unknown kind", strings.Join(append([]string{toks[0], toks[1], "evnt"}, toks[3:]...), " ")},
			{"non-numeric tick", "12a " + strings.Join(toks[1:], " ")},
			{"negative tick", "-1 " + strings.Join(toks[1:], " ")},
			{"overflowed tick", "18446744073709551616 " + strings.Join(toks[1:], " ")},
			{"leading zero", "0" + line},
			{"empty", ""},
			{"trailing space", line + " "},
			{"double space", strings.Replace(line, " ", "  ", 1)},
			{"no pass", strings.Join(append(toks[:3:3], toks[4:]...), " ")},
			{"unknown name", strings.Join(append(toks[:4:4], append([]string{"Nope"}, fields...)...), " ")},
		}
		if len(fields) > 0 {
			bad = append(bad,
				[2]string{"missing field", strings.Join(toks[:len(toks)-1], " ")},
				[2]string{"unknown field", strings.Join(toks[:5], " ") + " bogus=1" + strings.TrimPrefix(strings.Join(fields, " "), fields[0])})
		}
		if len(fields) > 1 {
			swapped := append([]string{}, fields...)
			swapped[0], swapped[1] = swapped[1], swapped[0]
			bad = append(bad, [2]string{"out of order", strings.Join(append(toks[:5:5], swapped...), " ")})
		}
		for _, c := range bad {
			if _, err := Parse([]byte(c[1])); !errors.Is(err, ErrSyntax) {
				t.Errorf("%s: %q gave %v, want ErrSyntax", c[0], c[1], err)
			}
		}
	}
}

func TestParseRejectsNonCanonicalValues(t *testing.T) {
	for _, line := range []string{
		"1 2 action pass=1 NetRecv peer=5 msg=write",
		"1 2 event pass=1 NetRecv peer=5.0 msg=write",
		"1 2 event pass=1 NetRecv peer=05 msg=write",
		"1 2 event pass=1 NetRecv peer=5 msg=gossip",
		"1 2 event pass=1 NetRecv peer=4294967296 msg=write",
		"1 2 event pass=1 DiskDone io=1 err=OK",
		"1 2 action pass=1 DiskFsync round=1 io=2 linked=2",
		"1 2 action pass=1 Entry round=1 type=delete vol=1 inode=2 index=3",
		"1 65536 event pass=1 Resumed",
		"1 4294967296.1 event pass=1 Resumed",
		"1 .1 event pass=1 Resumed",
		"1 1. event pass=1 Resumed",
		"1 2 event pass=01 Resumed",
		"1 2 event pass= Resumed",
		"1 2 event pass=1 Resumed\n",
		"1 2 event pass=1 Timer timer",
		"1 2 syscall pass=1 read bytes=1 fd=17",
	} {
		if _, err := Parse([]byte(line)); !errors.Is(err, ErrSyntax) {
			t.Errorf("%q gave %v, want ErrSyntax", line, err)
		}
	}
}

func TestTwoEncodingsOfOneInputAreByteIdentical(t *testing.T) {
	encode := func() []byte {
		rng := core.NewRand(7)
		var b []byte
		for range 1000 {
			r := randomRecord(rng)
			b = r.Append(b)
			b = append(b, '\n')
		}
		return b
	}
	if a, b := encode(), encode(); !bytes.Equal(a, b) {
		t.Fatal("one seed gave two traces")
	}
}

func TestAppendAllocatesNothing(t *testing.T) {
	r, err := Parse([]byte(everyName[7]))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 0, 256)
	if n := testing.AllocsPerRun(1000, func() { buf = r.Append(buf[:0]) }); n != 0 {
		t.Fatalf("Append allocates %v times", n)
	}
}

func BenchmarkAppend(b *testing.B) {
	r, err := Parse([]byte(everyName[7]))
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 0, 256)
	b.ReportAllocs()
	for b.Loop() {
		buf = r.Append(buf[:0])
	}
}

func randomRecord(rng *core.Rand) Record {
	r := Record{
		Tick: core.Tick(rng.Uint64() >> rng.Below(64)),
		Pass: rng.Uint64() >> rng.Below(64),
		Loop: uint16(rng.Uint32()),
		Name: Name(rng.Range(1, uint64(numNames)-1)),
	}
	if rng.Chance(1, 2) {
		r.Node, r.Sim = rng.Uint32(), true
	}
	for i, f := range schemas[r.Name].fields {
		switch f.typ {
		case typeNum:
			r.Fields[i] = rng.Uint64() >> rng.Below(64)
		case typeBool:
			r.Fields[i] = rng.Below(2)
		case typePeer:
			r.Fields[i] = Peer(core.NodeID{Node: rng.Uint32(), Loop: uint32(rng.Below(4))})
		case typeMsg:
			r.Fields[i] = rng.Below(uint64(len(msgText)))
		case typeResult:
			r.Fields[i] = rng.Below(uint64(len(resultText)))
		case typeEntry:
			r.Fields[i] = rng.Below(uint64(len(entryText)))
		case typeClose:
			r.Fields[i] = rng.Below(uint64(len(closeText)))
		}
	}
	return r
}

func TestAMessageTypePastTheNamedOnesRoundTrips(t *testing.T) {
	r := Record{Tick: 1, Pass: 2, Node: 1, Sim: true, Name: EvNetRecv, Fields: [MaxFields]uint64{Peer(core.NodeID{Node: 2}), 515}}
	got, err := Parse(r.Append(nil))
	if err != nil || got != r {
		t.Fatalf("got %+v, %v, want %+v", got, err, r)
	}
}

func TestATimerIDWithANamePrintsAsItAndOnlyAsIt(t *testing.T) {
	for _, c := range []struct {
		id   uint64
		text string
	}{
		{0x706f6c6c, "poll"},
		{0x6d657461<<32 | 2, "meta+2"},
		{0x70757267 << 32, "purg+0"},
		{1, "1"},
		{9, "9"},
		{0x706f6c6c00 | 'x', ""},
		{1<<32 | 0x706f6c6c, ""},
		{0x4d657461 << 32, ""},
	} {
		if c.text == "" {
			c.text = strconv.FormatUint(c.id, 10)
		}
		r := Record{Tick: 1, Loop: 2, Pass: 3, Name: EvTimer}
		r.Fields[0] = c.id
		line := "1 2 event pass=3 Timer timer=" + c.text
		if got := string(r.Append(nil)); got != line {
			t.Errorf("timer %#x printed %q, want %q", c.id, got, line)
		}
		if back, err := Parse([]byte(line)); err != nil || back != r {
			t.Errorf("%q parsed back to %+v, %v; want %+v", line, back, err, r)
		}
	}
	for _, text := range []string{"1886351468", "Poll", "pollx", "poll+", "poll++1", "pol", "meta+01", "meta+4294967296", "poll1", "1poll"} {
		if _, err := Parse([]byte("1 2 event pass=3 Timer timer=" + text)); !errors.Is(err, ErrSyntax) {
			t.Errorf("timer=%s gave %v, want ErrSyntax", text, err)
		}
	}
}
