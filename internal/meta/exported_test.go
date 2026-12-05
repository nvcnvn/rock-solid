package meta

import (
	"strings"
	"testing"
)

// An export's verdict is answered once it commits under ctl/export, keeping the newest verified
// export's time through a failed one, with no audit entry, and a new leader reads the record back.
// The verdict the record holds is answered again as recorded, so a retry is idempotent; one taken
// earlier, or at the same second with the other verdict, is refused naming the recorded time.
func TestAnExportVerdictCommitsAndANewLeaderReadsIt(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.run(StepInterval * 3)
	r.answers()
	const day = 86400
	r.admin(1, Admin{Op: AdminExported, Export: ExportRecord{At: 100, Every: day, Verified: true}})
	if got := r.answers(); len(got) != 0 {
		t.Fatalf("answered before the record committed: %+v", got)
	}
	r.run(StepInterval * 5)
	r.admin(2, Admin{Op: AdminExported, Export: ExportRecord{At: 200, Every: day}})
	r.run(StepInterval * 5)
	r.admin(3, Admin{Op: AdminExported, Export: ExportRecord{At: 200, Every: day}})
	r.admin(4, Admin{Op: AdminExported, Export: ExportRecord{At: 150, Every: day, Verified: true}})
	r.admin(5, Admin{Op: AdminExported, Export: ExportRecord{At: 200, Every: day, Verified: true}})
	r.run(StepInterval * 5)
	got := r.answers()
	for i := uint64(1); i <= 3; i++ {
		if len(got[i]) != 1 || got[i][0].Refused != "" {
			t.Fatalf("export %d answered %+v", i, got[i])
		}
	}
	for i := uint64(4); i <= 5; i++ {
		if len(got[i]) != 1 || !strings.Contains(got[i][0].Refused, ErrExportBehind.Error()) || !strings.Contains(got[i][0].Refused, "taken at 200") {
			t.Fatalf("export %d answered %+v", i, got[i])
		}
	}
	want := ExportRecord{At: 200, LastVerified: 100, Every: day}
	if e := r.h.Control().Export(); e != want {
		t.Fatalf("the committed record is %+v, want %+v", e, want)
	}
	c, err := NewControl(r.h.Shard().State(), 9)
	if err != nil || c.Export() != want {
		t.Fatalf("a new leader reads %+v, %v", c.Export(), err)
	}
	if _, ok := r.h.Shard().State().Tree().Get(auditKey(0)); ok {
		t.Fatal("an export's verdict wrote an audit entry")
	}
}
