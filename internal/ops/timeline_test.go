package ops

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// The timeline holds the window's recorder, audit and Kubernetes events oldest first, each with
// its meaning; events each within IncidentGap of the one before are one incident's steps, a lone
// one is none; past MaxTimelineEvents the oldest are counted, not held; and each node's reach
// names its retention, a node with no recorder and a read cut at the fetch limit.
func TestTimelineTellsIncidentsInSteps(t *testing.T) {
	until := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return until.Add(-d) }
	rec := func(d time.Duration, node uint32, name trace.Name, f ...uint64) trace.Placed {
		r := trace.Record{Name: name}
		copy(r.Fields[:], f)
		return trace.Placed{Wall: at(d).UnixMicro(), Node: node, Record: r}
	}
	st := &Status{Nodes: []NodeStatus{{Node: 1, Read: true, Recorder: Recorder{Dir: "/r", KeepS: 7 * 86400, KeepBytes: 2 << 30}},
		{Node: 2, Read: true, Recorder: Recorder{Dir: "/r"}}, {Node: 3, Read: true}, {Node: 4}},
		Groups: []GroupStatus{{Control: true, AuditLog: []AuditRecord{{At: uint64(at(50 * time.Minute).Unix()), Command: "node hold", Args: "2 -for 1h", Operator: "alice"}}}}}
	in := TimelineInput{Window: "1h", From: at(time.Hour), Until: until,
		Placed: []trace.Placed{rec(2*time.Hour, 1, trace.EvResumed), rec(10*time.Minute, 2, trace.EvPeerLost, 1<<32),
			rec(10*time.Minute-time.Second, 1, trace.OutActivate, 1<<32|3, 9), rec(30*time.Minute, 1, trace.EvLinkClosed, 1<<32, uint64(trace.CloseTimeout), 0)},
		Kube:      []KubeEvent{{At: at(9 * time.Minute), Type: "Warning", Reason: "NodeNotReady", Kind: "Pod", Namespace: "web", Name: "web-0", Message: "Node is not ready"}},
		Recorders: []RecorderRead{{Node: 1, Since: at(3 * time.Hour)}, {Node: 2, Cut: true, Since: at(20 * time.Minute)}}}
	tl := st.Timeline(in)
	var got []string
	for _, e := range tl.Events {
		if e.Meaning == "" {
			t.Errorf("%s has no meaning", e.Text)
		}
		got = append(got, e.Source+" "+e.Text+" "+string(rune('0'+e.Incident)))
	}
	want := []string{"audit node hold 2 -for 1h by alice 0", "recorder closed its connection to node-1 0", "recorder lost its link to node-1 1",
		"recorder PG 1.3 active in interval 9 1", "kubernetes Warning NodeNotReady: Pod web/web-0 1"}
	if !slices.Equal(got, want) {
		t.Fatalf("events\n%q\nwant\n%q", got, want)
	}
	if len(tl.Incidents) != 1 || !strings.HasPrefix(tl.Incidents[0].Text, "3 events over 1m0s from node-2, node-1 and Kubernetes, starting with node-2 lost its link to node-1") {
		t.Fatalf("incidents %+v", tl.Incidents)
	}
	reach := map[uint32]string{}
	for _, r := range tl.Recorders {
		reach[r.Node] = r.Text
	}
	for node, want := range map[uint32]string{1: "keeps 7 days or 2.0 GiB", 2: "Older files were left unread", 3: "runs with no recorder", 4: "was not read"} {
		if !strings.Contains(reach[node], want) {
			t.Errorf("node %d's reach %q does not say %q", node, reach[node], want)
		}
	}
	in.Placed, in.Kube = nil, nil
	for i := range MaxTimelineEvents + 5 {
		in.Placed = append(in.Placed, rec(time.Duration(i)*time.Second, 1, trace.EvResumed))
	}
	if tl := st.Timeline(in); len(tl.Events) != MaxTimelineEvents || tl.Older != 6 || tl.Events[len(tl.Events)-1].At != "2026-12-08T09:30:00.000Z" {
		t.Fatalf("past the cap: %d events, %d older, newest %s", len(tl.Events), tl.Older, tl.Events[len(tl.Events)-1].At)
	}
}

// Every name the recorder keeps on disk, its clock lines aside, has words and a meaning.
func TestEveryRecordedNameHasAMeaning(t *testing.T) {
	for n := trace.Name(1); n.Kind() != 0; n++ {
		r := trace.Record{Name: n}
		if text, meaning := recordWords(&r); n.Persisted() && n != trace.OutClock && (meaning == "" || text == "") {
			t.Errorf("%s: %q, %q", n, text, meaning)
		}
	}
}

// Kubernetes' events decode alike from kubectl's list and a bundle's items, placed at their last time.
func TestDecodeEventsReadsListsAndBundles(t *testing.T) {
	item := `{"type":"Warning","reason":"FailedMount","message":"m","firstTimestamp":"2026-12-08T09:00:00Z","lastTimestamp":"2026-12-08T09:05:00Z","eventTime":null,"involvedObject":{"kind":"Pod","name":"p","namespace":"n"}}`
	a, err := DecodeEvents([]byte(`{"items":[` + item + `]}`))
	b, err2 := DecodeEvents([]byte(`[` + item + `]`))
	if err != nil || err2 != nil || len(a) != 1 || !slices.Equal(a, b) || a[0].At.Minute() != 5 || a[0].Name != "p" || a[0].Reason != "FailedMount" {
		t.Fatalf("%+v %v / %+v %v", a, err, b, err2)
	}
}
