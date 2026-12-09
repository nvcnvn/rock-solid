package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// pg give-up's confirm says what this run drops: a give-up drops the unfound chunks the primary's
// report names, at most chunkstore.MaxReportUnfound, and the rest stay unfound for another give-up,
// so with more unfound it must not say every one of them is dropped.
func TestGiveUpConfirmSaysWhatThisRunDrops(t *testing.T) {
	total := uint32(chunkstore.MaxReportUnfound + 36)
	send := func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
		return meta.AdminAnswer{GiveUp: chunkstore.GiveUp{Interval: 7}, Unfound: total}, nil
	}
	var out bytes.Buffer
	adminWith(send, []string{"pg", "give-up", "1", "3", "-ctl", "1=127.0.0.1:1"}, strings.NewReader("n\n"), &out, &out)
	if strings.Contains(out.String(), fmt.Sprintf("the %d chunks its primary reports unfound are dropped", total)) {
		t.Errorf("it says all %d unfound chunks are dropped, but one give-up drops at most %d:\n%s", total, chunkstore.MaxReportUnfound, out.String())
	}
}

// A script whose stdin is /dev/null, as a Kubernetes Job's or a systemd unit's is, reads EOF at the
// confirm: it is not run, and what it prints names -yes, as the refusal of a pipe does.
func TestConfirmOnDevNullNamesYes(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	var out bytes.Buffer
	code := adminWith(func(adminConfig, *meta.Admin) (meta.AdminAnswer, error) {
		t.Fatal("sent with no answer")
		return meta.AdminAnswer{}, nil
	}, []string{"disk", "lost", "4", "-ctl", "1=127.0.0.1:1"}, null, &out, &out)
	if code != 1 || !strings.Contains(out.String(), "-yes") {
		t.Errorf("exit %d, it said:\n%s", code, out.String())
	}
}
