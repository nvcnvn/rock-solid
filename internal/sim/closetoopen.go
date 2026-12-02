package sim

import "github.com/nvcnvn/rock-solid/internal/core"

// CloseToOpen checks file operations recorded as a Mount's processes record them for close-to-open
// consistency: a read in a handle opened after a close of a handle that wrote the file returns
// the bytes that close covers, none older. A close that failed promises nothing, and an fsync of
// its handle that failed excuses the writes before it: a write lost after it was acknowledged is
// reported once to each handle, at whichever comes first, so a clean close after that covers only
// the writes since, and only reads from at or past the first of them are checked. It returns the index of the first read that breaks the
// rule, and false if none does. The histories it checks are written so that a read's words name
// what it saw: every 8-byte word a handle writes holds that handle's ID, which rises from one
// writing handle of a file to the next, above its offset/8 (id<<32 | offset/8); one handle writes
// a file at a time, over every byte the file holds, and reads are of whole words. So every word of
// a read below the end of the last close before its open is that close's or a later writer's, at
// its own offset, and a word past that end is a later writer's or still zero.
func CloseToOpen(ops []Op) (int, bool) {
	type closed struct {
		at            core.Tick
		id, end, from uint64
	}
	type session struct {
		ino           uint64
		open          core.Tick
		id, end, from uint64
		cut           bool
	}
	var sessions []session
	held := map[uint32]int{}
	closes := map[uint64][]closed{}
	reads := map[int]int{}
	for i, op := range ops {
		s, ok := held[op.Client]
		switch op.Input[0] & 0xff {
		case FileOpen:
			if op.Done && op.Output[0] == 0 {
				held[op.Client] = len(sessions)
				sessions = append(sessions, session{ino: op.Output[1], open: op.Invoke})
			}
		case FileWrite:
			if ok && op.Done && op.Output[0] == 0 {
				sessions[s].id = op.Input[3] >> 32
				if sessions[s].cut {
					sessions[s].from = min(sessions[s].from, op.Input[1])
				}
				sessions[s].end = max(sessions[s].end, op.Input[1]+op.Output[1])
			}
		case FileFsync:
			if ok && op.Done && op.Output[0] != 0 {
				sessions[s].id, sessions[s].end, sessions[s].from, sessions[s].cut = 0, 0, ^uint64(0), true
			}
		case FileClose:
			if ok && op.Done && op.Output[0] == 0 && sessions[s].id != 0 {
				closes[sessions[s].ino] = append(closes[sessions[s].ino], closed{op.Complete, sessions[s].id, sessions[s].end, sessions[s].from})
			}
			delete(held, op.Client)
		case FileRead, FileMapRead:
			if ok {
				reads[i] = s
			}
		}
	}
	for i, op := range ops {
		s, ok := reads[i]
		if !ok || !op.Done || op.Output[0] != 0 {
			continue
		}
		var id, end, from uint64
		for _, c := range closes[sessions[s].ino] {
			if c.at < sessions[s].open {
				if c.id > id {
					id, from = c.id, c.from
				}
				end = max(end, c.end)
			}
		}
		off, n, got, least, zero := op.Input[1], op.Input[2], op.Output[1], op.Output[2], op.Output[3]
		if end > off && got < min(n, end-off) || off >= from && got > 0 && (least < max(id, 1) || zero < min(off+got, end)) {
			return i, true
		}
	}
	return 0, false
}
