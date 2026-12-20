package fuse

import "testing"

// Review #301: a fresh daemon's memfd holds write 0 in slot 0, a whole state an older copy can be.
func TestReview301AFreshMountsFirstStateIsWriteZero(t *testing.T) {
	d := New(Config{Volume: 1})
	fd, err := d.State()
	if err != nil {
		t.Fatal(err)
	}
	if st, err := ReadState(fd); err != nil || st.Seq != 0 {
		t.Fatalf("a fresh mount's state: write %d, %v", st.Seq, err)
	}
}
