package sim

import "fmt"

// Invariants is a run's registry of named invariants, which the run checks together at its check points.
type Invariants struct {
	list []invariant
	dump func(b []byte) []byte
}

type invariant struct {
	name     string
	check    func() error
	recorded *error
	off      bool
}

// Violation is an invariant a check found broken: its name, what its check reported and the run's
// state then, as the function given to Dump wrote it.
type Violation struct {
	Name string
	Err  error
	Dump []byte
}

func (v *Violation) Error() string {
	if len(v.Dump) == 0 {
		return fmt.Sprintf("invariant %q: %v", v.Name, v.Err)
	}
	return fmt.Sprintf("invariant %q: %v\nstate:\n%s", v.Name, v.Err, v.Dump)
}

func (v *Violation) Unwrap() error { return v.Err }

// Register adds the invariant name, which check reports broken by returning an error.
func (r *Invariants) Register(name string, check func() error) {
	if r.index(name) >= 0 {
		panic("sim: invariant " + name + " registered twice")
	}
	r.list = append(r.list, invariant{name: name, check: check})
}

// Record adds the invariant name, whose break the run records in *err as it sees it, so Recorded
// finds it at the step it was recorded.
func (r *Invariants) Record(name string, err *error) {
	r.Register(name, func() error { return *err })
	r.list[len(r.list)-1].recorded = err
}

// Recorded is the first invariant not turned off whose break the run recorded, nil for none: a
// check cheap enough for every step.
func (r *Invariants) Recorded() *Violation {
	for _, inv := range r.list {
		if !inv.off && inv.recorded != nil && *inv.recorded != nil {
			return &Violation{Name: inv.name, Err: *inv.recorded}
		}
	}
	return nil
}

// Dump has every Violation carry the run's state as f appends it, deterministic for a seed.
func (r *Invariants) Dump(f func(b []byte) []byte) { r.dump = f }

// Off stops checking the registered invariant name, for a run that breaks it on purpose.
func (r *Invariants) Off(name string) { r.list[r.find(name)].off = true }

// On checks the registered invariant name again after Off.
func (r *Invariants) On(name string) { r.list[r.find(name)].off = false }

// Only checks the registered invariant name alone, if registered, for a run that plants a bug which must break it.
func (r *Invariants) Only(name string) {
	for i := range r.list {
		r.list[i].off = r.list[i].name != name
	}
}

// Check runs every invariant not turned off, in the order registered, and returns the first broken one as a *Violation.
func (r *Invariants) Check() error {
	v := r.Broken()
	if v == nil {
		return nil
	}
	if r.dump != nil {
		v.Dump = r.dump(nil)
	}
	return v
}

// Broken is Check without the state dump, nil when every invariant holds: a run looking for the
// first sight of a broken invariant between its check points.
func (r *Invariants) Broken() *Violation {
	for _, inv := range r.list {
		if inv.off {
			continue
		}
		if err := inv.check(); err != nil {
			return &Violation{Name: inv.name, Err: err}
		}
	}
	return nil
}

func (r *Invariants) find(name string) int {
	if i := r.index(name); i >= 0 {
		return i
	}
	panic("sim: no invariant " + name)
}

func (r *Invariants) index(name string) int {
	for i, inv := range r.list {
		if inv.name == name {
			return i
		}
	}
	return -1
}
