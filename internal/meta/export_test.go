package meta

import (
	"bytes"
	"errors"
	"testing"
)

func exportFile(t testing.TB, blocks ...ExportBlock) []byte {
	t.Helper()
	f := []byte(ExportMagic)
	for i := range blocks {
		var err error
		if f, err = AppendExportBlock(f, &blocks[i]); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func sampleExport() []ExportBlock {
	return []ExportBlock{
		{Kind: ExportGroup, Group: 1, Index: 42, Ctl: true},
		{Kind: ExportKVs, KVs: []KV{{Key: b("\x01\x01a"), Value: b("pool")}, {Key: b("\x01\x06"), Value: nil}}},
		{Kind: ExportGroupEnd, Count: 2},
		{Kind: ExportGroup, Group: 7, Index: 1 << 40},
		{Kind: ExportKVs, KVs: []KV{{Key: b("\x03a"), Value: b("1")}}},
		{Kind: ExportKVs, KVs: []KV{{Key: b("\x03b"), Value: bytes.Repeat(b("v"), MaxValue)}}},
		{Kind: ExportGroupEnd, Count: 2},
		{Kind: ExportEnd, Count: 2, At: 1_764_900_000_000_000_000},
	}
}

// readExport decodes f whole and checks its order, as `rock-solid meta export` and restore read one.
func readExport(f []byte) ([]ExportBlock, error) {
	if !bytes.HasPrefix(f, []byte(ExportMagic)) {
		return nil, ErrBadExport
	}
	f = f[len(ExportMagic):]
	var o ExportOrder
	var out []ExportBlock
	for len(f) > 0 {
		var b ExportBlock
		n, err := DecodeExportBlock(f, &b)
		if err != nil {
			return out, err
		}
		if err := o.Feed(&b); err != nil {
			return out, err
		}
		out, f = append(out, b), f[n:]
	}
	if !o.Ended() {
		return out, ErrBadExport
	}
	return out, nil
}

func TestExportRoundTrip(t *testing.T) {
	want := sampleExport()
	got, err := readExport(exportFile(t, want...))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d blocks, want %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Kind != w.Kind || g.Group != w.Group || g.Index != w.Index || g.Ctl != w.Ctl || g.Count != w.Count || g.At != w.At || len(g.KVs) != len(w.KVs) {
			t.Fatalf("block %d: %+v, want %+v", i, g, w)
		}
		for j := range w.KVs {
			if !bytes.Equal(g.KVs[j].Key, w.KVs[j].Key) || !bytes.Equal(g.KVs[j].Value, w.KVs[j].Value) {
				t.Fatalf("block %d pair %d: %q=%q, want %q=%q", i, j, g.KVs[j].Key, g.KVs[j].Value, w.KVs[j].Key, w.KVs[j].Value)
			}
		}
	}
}

func TestExportRefusesDamage(t *testing.T) {
	whole := exportFile(t, sampleExport()...)
	flipped := bytes.Clone(whole)
	flipped[len(ExportMagic)+9] ^= 1
	s := sampleExport()
	for name, f := range map[string][]byte{
		"a flipped bit":          flipped,
		"cut short in a frame":   whole[:len(whole)-3],
		"cut short before end":   exportFile(t, s[:7]...),
		"a pair count off":       exportFile(t, s[0], s[1], ExportBlock{Kind: ExportGroupEnd, Count: 3}, s[7]),
		"a group count off":      exportFile(t, s[0], s[1], s[2], ExportBlock{Kind: ExportEnd, Count: 2}),
		"keys out of order":      exportFile(t, s[3], s[5], s[4], s[6], ExportBlock{Kind: ExportEnd, Count: 1}),
		"a group twice":          exportFile(t, s[0], s[1], s[2], s[0], s[1], s[2], ExportBlock{Kind: ExportEnd, Count: 2}),
		"pairs outside a group":  exportFile(t, s[1], s[7]),
		"a block past the end":   exportFile(t, append(sampleExport(), sampleExport()[0])...),
		"another file's magic":   append([]byte("rsmeta\x00\x02"), whole[len(ExportMagic):]...),
		"an unknown block kind ": exportFile(t, s[0], ExportBlock{Kind: 'Q'}),
	} {
		if _, err := readExport(f); !errors.Is(err, ErrBadExport) {
			t.Errorf("%s: %v, want ErrBadExport", name, err)
		}
	}
	big := ExportBlock{Kind: ExportKVs}
	for range MaxExportBlock / MaxValue {
		big.KVs = append(big.KVs, KV{Key: b("k"), Value: make([]byte, MaxValue)})
	}
	if _, err := AppendExportBlock(nil, &big); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a block past MaxExportBlock: %v, want ErrTooLarge", err)
	}
}

// A frame that decodes encodes back to the same bytes, and its pairs are within the limits.
func FuzzExportBlock(f *testing.F) {
	for _, blk := range sampleExport() {
		fr, _ := AppendExportBlock(nil, &blk)
		f.Add(fr)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var blk ExportBlock
		n, err := DecodeExportBlock(data, &blk)
		if err != nil {
			return
		}
		for _, kv := range blk.KVs {
			if len(kv.Key) == 0 || len(kv.Key) > MaxKey || len(kv.Value) > MaxValue {
				t.Fatalf("decoded pair %q=%q past the limits", kv.Key, kv.Value)
			}
		}
		enc, err := AppendExportBlock(nil, &blk)
		if err != nil || !bytes.Equal(enc, data[:n]) {
			t.Fatalf("decoded %+v encodes to %x (%v), not %x", blk, enc, err, data[:n])
		}
		var o ExportOrder
		_ = o.Feed(&blk)
	})
}
