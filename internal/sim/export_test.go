package sim

// Queued is the requests the daemon has not read.
func (m *Mount) Queued() [][]byte { return m.queue }
