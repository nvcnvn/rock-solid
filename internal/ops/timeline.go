package ops

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// Timeline is the timeline screen's document: the recorders' events, the control plane's audit
// entries and Kubernetes' events from From to Until, oldest first, each with what it means; the
// runs of them close together as incidents; how far back each node's recorder reaches; and the
// support bundle that saves the window.
type Timeline struct {
	Window string `json:"window"`
	From   string `json:"from"`
	Until  string `json:"until"`
	// Events are the window's newest MaxTimelineEvents, and Older counts those left out before them.
	Events    []TimelineEvent `json:"events"`
	Older     int             `json:"older"`
	Incidents []Incident      `json:"incidents"`
	Recorders []RecorderReach `json:"recorders"`
	// Audit says which audit entries the timeline holds, and Kubernetes whether its events were read.
	Audit      string `json:"audit"`
	Kubernetes string `json:"kubernetes"`
	// Bundle is the command that saves the window, and Redaction what it hides.
	Bundle    string `json:"bundle"`
	Redaction string `json:"redaction"`
}

// TimelineEvent is one event: when, in UTC, the node it happened on (0 for Kubernetes'), its
// source (recorder, audit or kubernetes), what happened, what that means, and the number of the
// incident it is a step of, 0 for none.
type TimelineEvent struct {
	At       string `json:"at"`
	Node     uint32 `json:"node"`
	Source   string `json:"source"`
	Text     string `json:"text"`
	Meaning  string `json:"meaning"`
	Incident int    `json:"incident"`
	wall     int64
}

// Incident is a run of events each within IncidentGap of the one before: its number, its span and
// a line naming its size, nodes and first event.
type Incident struct {
	Number int    `json:"number"`
	From   string `json:"from"`
	Until  string `json:"until"`
	Text   string `json:"text"`
}

// RecorderReach is how far back a node's recorder reaches in this read: since its oldest record
// read, "" for none, and the retention it keeps in words.
type RecorderReach struct {
	Node  uint32 `json:"node"`
	Since string `json:"since"`
	Text  string `json:"text"`
}

// RecorderRead is what the collector read of a node's recorder files: its oldest record's time,
// whether older files in the window were left unread, past the fetch limit or for CutBy's reason,
// or why none were read.
type RecorderRead struct {
	Node  uint32
	Since time.Time
	Cut   bool
	CutBy string
	Err   string
}

// KubeEvent is a Kubernetes event: when it last happened, its type and reason, the object it is
// about and its message.
type KubeEvent struct {
	At                                           time.Time
	Type, Reason, Kind, Namespace, Name, Message string
}

// TimelineInput is what the timeline is built from beside the status: the window, its name, the
// recorders' placed records, Kubernetes' events or why there are none, and each read recorder.
type TimelineInput struct {
	Window      string
	From, Until time.Time
	Placed      []trace.Placed
	Kube        []KubeEvent
	KubeErr     string
	Recorders   []RecorderRead
}

const (
	// MaxTimelineEvents is the most events a timeline holds.
	MaxTimelineEvents = 1000
	// IncidentGap is the longest quiet between two steps of one incident.
	IncidentGap = 2 * time.Minute
)

// timeStamp is t in UTC to the millisecond, as the page parses it.
func timeStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// Timeline is the timeline of in, with the audit entries of st's control-plane group and the
// retention of st's nodes.
func (st *Status) Timeline(in TimelineInput) Timeline {
	from, until := in.From.UnixMicro(), in.Until.UnixMicro()
	var evs []TimelineEvent
	add := func(wall int64, e TimelineEvent) {
		if wall >= from && wall <= until {
			e.wall, e.At = wall, timeStamp(time.UnixMicro(wall))
			evs = append(evs, e)
		}
	}
	for _, p := range in.Placed {
		text, meaning := placedWords(&p)
		add(p.Wall, TimelineEvent{Node: p.Node, Source: "recorder", Text: text, Meaning: meaning})
	}
	audit := "No control-plane voter was read, so no audit entry shows."
	for _, g := range st.Groups {
		if !g.Control {
			continue
		}
		audit = fmt.Sprintf("The audit entries are the control plane's newest %d, as its voters' facts carry them; rock-solid audit lists them all.", MaxAuditLog)
		for _, a := range g.AuditLog {
			add(int64(a.At)*1e6, TimelineEvent{Source: "audit", Text: auditText(a), Meaning: auditMeaning(a)})
		}
	}
	for _, k := range in.Kube {
		obj := strings.Trim(k.Namespace+"/"+k.Name, "/")
		add(k.At.UnixMicro(), TimelineEvent{Source: "kubernetes", Text: fmt.Sprintf("%s %s: %s %s", k.Type, k.Reason, k.Kind, obj),
			Meaning: cmp.Or(k.Message, "Kubernetes gave no message.")})
	}
	slices.SortStableFunc(evs, func(a, b TimelineEvent) int { return cmp.Compare(a.wall, b.wall) })
	t := Timeline{Window: in.Window, From: timeStamp(in.From), Until: timeStamp(in.Until), Audit: audit,
		Kubernetes: cmp.Or(in.KubeErr, "Kubernetes' events are those its API still held at the read; it keeps them about an hour by default."),
		Bundle:     "rock-solid support-bundle --since " + bundleSince(in.Window),
		Redaction:  "The bundle holds every node's facts, memory rings and the recorder files of the window, and Kubernetes' objects cut to an allowlist. Names (nodes, pods, volumes, addresses, paths, event messages) become keyed tokens; the key is written beside the bundle, never in it, so only you can map a token back with rock-solid support-bundle token. --no-redact keeps the names."}
	if len(evs) > MaxTimelineEvents {
		t.Older, evs = len(evs)-MaxTimelineEvents, evs[len(evs)-MaxTimelineEvents:]
	}
	t.Events, t.Incidents = evs, incidents(evs)
	t.Recorders = st.recorderReach(in.Recorders)
	if t.Events == nil {
		t.Events = []TimelineEvent{}
	}
	return t
}

// incidents numbers each run of at least two events of evs, each within IncidentGap of the one
// before, and returns the runs.
func incidents(evs []TimelineEvent) []Incident {
	out := []Incident{}
	for i := 0; i < len(evs); {
		j := i + 1
		for j < len(evs) && evs[j].wall-evs[j-1].wall <= IncidentGap.Microseconds() {
			j++
		}
		if j-i >= 2 {
			n := len(out) + 1
			var who []string
			for k := i; k < j; k++ {
				evs[k].Incident = n
				if w := eventWho(evs[k]); !slices.Contains(who, w) {
					who = append(who, w)
				}
			}
			first := evs[i].Text
			if evs[i].Source == "recorder" {
				first = NodeName(evs[i].Node) + " " + first
			}
			span := time.Duration(evs[j-1].wall-evs[i].wall) * time.Microsecond
			out = append(out, Incident{Number: n, From: evs[i].At, Until: evs[j-1].At,
				Text: fmt.Sprintf("%d events over %s from %s, starting with %s", j-i, span.Round(time.Second), andList(who), first)})
		}
		i = j
	}
	return out
}

// eventWho is who an event comes from: a node, an operator or Kubernetes.
func eventWho(e TimelineEvent) string {
	switch {
	case e.Source == "audit":
		return "an operator"
	case e.Source == "kubernetes":
		return "Kubernetes"
	}
	return NodeName(e.Node)
}

// andList is words joined by commas, the last by "and".
func andList(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// recorderReach is each node's recorder reach: its retention, and the reach of its read in reads.
func (st *Status) recorderReach(reads []RecorderRead) []RecorderReach {
	out := []RecorderReach{}
	for _, n := range st.Nodes {
		if n.Node == 0 {
			continue
		}
		r := RecorderReach{Node: n.Node}
		name := NodeName(n.Node)
		i := slices.IndexFunc(reads, func(r RecorderRead) bool { return r.Node == n.Node })
		switch {
		case !n.Read:
			r.Text = name + " was not read, so neither was its recorder."
		case n.Recorder.Dir == "":
			r.Text = name + " runs with no recorder (its -recorder is empty): its history is in its memory rings alone, which a support bundle saves."
		case i < 0:
			r.Text = name + "'s recorder files were not read."
		case reads[i].Err != "":
			r.Text = name + "'s recorder files were not read: " + strings.TrimSuffix(reads[i].Err, ".") + "."
		default:
			rd := reads[i]
			keep := "its retention is not reported by its release"
			if n.Recorder.KeepS > 0 {
				keep = fmt.Sprintf("it keeps %s or %s of files, whichever ends first", days(time.Duration(n.Recorder.KeepS)*time.Second), gibOrMib(n.Recorder.KeepBytes))
			}
			if rd.Since.IsZero() && rd.Cut {
				r.Text = fmt.Sprintf("%s's newest recorder file alone is past the %s the UI reads a node; a support bundle saves it. %s.", name, mib(MaxRecorderRead), capitalize(keep))
				break
			}
			if rd.Since.IsZero() {
				r.Text = fmt.Sprintf("%s's recorder holds no record yet; %s.", name, keep)
				break
			}
			r.Since = timeStamp(rd.Since)
			r.Text = fmt.Sprintf("%s's records here start at %s; %s.", name, Stamp(rd.Since), keep)
			switch {
			case rd.CutBy != "":
				r.Text += " Older files were left unread: " + strings.TrimSuffix(rd.CutBy, ".") + "; a support bundle saves them all."
			case rd.Cut:
				r.Text += " Older files were left unread: the UI reads at most the newest " + mib(MaxRecorderRead) + " a node; a support bundle saves them all."
			}
		}
		out = append(out, r)
	}
	return out
}

// MaxRecorderRead is the most bytes of a node's recorder files the timeline reads, newest first.
const MaxRecorderRead = 16 << 20

func capitalize(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// days is d in whole days when it is some, else as time prints it.
func days(d time.Duration) string {
	if d >= 24*time.Hour && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", d/(24*time.Hour))
	}
	return d.String()
}

func pgOf(v uint64) string { return fmt.Sprintf("PG %d.%d", v>>32, uint32(v)) }

// closeWhy is what each reason a network driver ended a connection means.
var closeWhy = []string{"for no reason given", "since the peer closed it, as it does stopping or restarting",
	"since the network or the peer reset it", "since the peer acknowledged nothing within the network timeout",
	"on a socket error", "since it had no buffer for a message, a limit of its own", "since a message was past its size limit",
	"since its send queue was full", "since the peer sent a frame that does not decode", "since a newer connection replaced it"}

// bundleSince is window as support-bundle's --since takes it: a Go duration, which has no days.
func bundleSince(window string) string {
	if n, err := strconv.Atoi(strings.TrimSuffix(window, "d")); err == nil && strings.HasSuffix(window, "d") {
		return strconv.Itoa(24*n) + "h"
	}
	return window
}

// placedWords is what a placed record says and what it means: a restart or a stand-still its clock
// line records, a record this release does not know, or the record's own words.
func placedWords(p *trace.Placed) (text, meaning string) {
	switch {
	case p.Unknown != "":
		return "unknown record " + p.Unknown, "A record this release of rock-solid does not know, as a newer release writes: a UI of the node's release says what it means."
	case p.Record.Name != trace.OutClock:
		return recordWords(&p.Record)
	case p.Restart:
		return "restarted", "The node's daemon started again, a new process after a crash, an upgrade or a stop: its links and PGs come back as it rejoins, and what it held in memory alone is gone."
	}
	d := (time.Duration(p.Record.Fields[4]) * time.Microsecond).Round(time.Millisecond)
	return "stood still for " + d.String(), "The daemon ran nothing for that long, as a host suspend, a paused VM or a stalled loop does: its peers may have counted it gone, and it checks its leases and peers again before relying on them."
}

// recordWords is what a recorder record says and what it means; the recorder keeps on disk only the
// names whose rate follows membership and leadership (trace.Name.Persisted).
func recordWords(r *trace.Record) (text, meaning string) {
	f := r.Fields
	switch r.Name {
	case trace.EvPeerLost:
		return "lost its link to " + NodeName(trace.PeerID(f[0]).Node),
			"A loop's link to that node broke or went unanswered: what it waits on there stalls until a link is back or the control plane marks the node down."
	case trace.EvLinkClosed:
		why := fmt.Sprint(f[1])
		if f[1] < uint64(len(closeWhy)) {
			why = closeWhy[f[1]]
		}
		if f[2] != 0 {
			why += fmt.Sprintf(" (errno %d)", f[2])
		}
		return fmt.Sprintf("closed its connection to %s", NodeName(trace.PeerID(f[0]).Node)),
			"The network driver ended the connection " + why + "; a new one opens when either side sends again."
	case trace.EvResumed:
		return "resumed after standing still", "The node's clocks show it stood still, as a host suspend or a paused VM does: it checks its leases and peers again before relying on them."
	case trace.OutAdopt:
		return fmt.Sprintf("took placement table %d", f[0]), "A disk on the node took a new version of the placement table, the control plane's map of the disks each PG's copies are on; members change after a failure, a return or a drain."
	case trace.OutAsk:
		return fmt.Sprintf("%s: a member asked for a new interval after %d", pgOf(f[0]), f[1]), "A member of the PG, its primary or one that restarted, asked the control plane for a new interval: its members changed or one restarted, so the copies must agree again before it takes writes."
	case trace.OutDecide:
		return fmt.Sprintf("%s peered in interval %d", pgOf(f[0]), f[1]), "The PG's primary decided which version of each chunk its copies keep; activation follows."
	case trace.OutActivate:
		return fmt.Sprintf("%s active in interval %d", pgOf(f[0]), f[1]), "The PG serves reads and writes again."
	case trace.OutReported:
		return fmt.Sprintf("%s recovered in interval %d", pgOf(f[0]), f[1]), "Every copy of the PG is whole again: its primary reported its recovery done."
	case trace.OutFormat:
		return fmt.Sprintf("started on disk %d formatted again", f[0]), "The node started on a disk formatted since its last start: what the disk held is gone, and its PGs copy it back from their other copies."
	case trace.OutLost:
		return fmt.Sprintf("disk %d declared lost", f[0]), "An operator declared the disk lost for good: its copies are rebuilt from the others."
	case trace.OutRaftState:
		return fmt.Sprintf("Raft term %d, leader replica %d, commit %d", f[0], f[1], f[2]), "A metadata replica's Raft state changed: a new term or leader means an election ran."
	case trace.OutGap:
		if r.Loop == math.MaxUint16 {
			return fmt.Sprintf("the recorder lost %d lines", f[0]), "The recorder's writes to its disk failed, so the node's history has a hole of that many lines here: check the recorder's disk."
		}
		return fmt.Sprintf("%d records lost", f[0]), "Records were overwritten before the recorder read them, or turned away past 64 PeerLost a second: the loop's history has a hole of that many records here."
	}
	line := r.Append(nil)
	_, after, _ := strings.Cut(string(line), " pass=")
	_, after, _ = strings.Cut(after, " ")
	return after, ""
}

// auditWhat is what each command an audit entry names does, as its usage says.
var auditWhat = map[string]string{
	"node maintenance":    "Marks the node's disks in maintenance, or ends the mark with -end.",
	"node refill":         "Refills a down node's members now, rather than at its deadline.",
	"node hold":           "Holds a down node's refills, or ends the hold with -end.",
	"node out-of-service": "Lets Kubernetes move a down node's pods and detach their volumes, or ends that with -end.",
	"disk lost":           "Declares a down disk lost for good: its copies are rebuilt from the others.",
	"disk drain":          "Moves every PG member off the disk.",
	"disk undrain":        "Ends the disk's drain.",
	"disk remove":         "Removes a drained disk.",
	"pool":                "Creates or changes a pool.",
	"pg give-up":          "Gives up what the PG's lost disks alone held: those writes are gone.",
	"pg edit":             "Reorders the PG's members, primary first, unpinned.",
	"pg pin":              "Pins the PG's members.",
	"pg unpin":            "Unpins the PG.",
	"meta replace-voter":  "Replaces a fenced control-plane voter.",
	"meta voter-addr":     "Changes a control-plane voter's address.",
	"upgrade --finalize":  "Raises the cluster's format level to its release.",
}

func auditText(a AuditRecord) string {
	return fmt.Sprintf("%s by %s", strings.TrimSpace(a.Command+" "+a.Args), cmp.Or(a.Operator, "an unnamed operator"))
}

func auditMeaning(a AuditRecord) string {
	m := cmp.Or(auditWhat[a.Command], "An operator command the control plane committed.")
	if a.Note != "" {
		m += " The leader noted: " + a.Note
	}
	return m
}

// DecodeEvents reads Kubernetes' events from kubectl's list, or from a support bundle's
// kube/Event.json, which holds its items alone.
func DecodeEvents(b []byte) ([]KubeEvent, error) {
	type event struct {
		Type, Reason, Message         string
		FirstTimestamp, LastTimestamp string
		EventTime                     string
		Object                        struct{ Kind, Name, Namespace string } `json:"involvedObject"`
	}
	var list struct{ Items []event }
	if err := json.Unmarshal(b, &list.Items); err != nil {
		if err := json.Unmarshal(b, &list); err != nil {
			return nil, fmt.Errorf("ops: Kubernetes events: %w", err)
		}
	}
	var out []KubeEvent
	for _, e := range list.Items {
		at, err := time.Parse(time.RFC3339Nano, cmp.Or(e.LastTimestamp, e.EventTime, e.FirstTimestamp))
		if err != nil {
			continue
		}
		out = append(out, KubeEvent{At: at, Type: e.Type, Reason: e.Reason, Kind: e.Object.Kind, Namespace: e.Object.Namespace, Name: e.Object.Name, Message: e.Message})
	}
	return out, nil
}
