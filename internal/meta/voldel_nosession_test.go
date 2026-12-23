package meta

import "testing"

// In a cluster no client ever mounted, a volume's deletion is listed in a table that has handed out
// no session, and a new leader reads back what the old one committed.
func TestADeletionBeforeTheFirstSessionIsReadBack(t *testing.T) {
	r := newCtlRun(t)
	for range 3 {
		r.hearDeleting()
		r.sessStep()
	}
	s := r.ctl.SessionTable()
	if len(s.Deleting) != 1 || !s.Deleting[0].Acked {
		t.Fatalf("every node holds version %d, which lists %+v", s.Version, s.Deleting)
	}
	got := r.load(r.l).SessionTable()
	if got.Version != s.Version || got.Next != s.Next || len(got.Deleting) != 1 {
		t.Fatalf("a new leader reads %+v, the old one held %+v", got, s)
	}
}
