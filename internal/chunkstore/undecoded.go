package chunkstore

// Undecoded counts by kind the frames a machine dropped since it started because they did not decode, under 0 those
// of another wire version or of no kind this release knows.
type Undecoded [kindEnd]uint64

// OK reports that a frame of kind k decoded, err nil, and counts it otherwise.
func (u *Undecoded) OK(k Kind, err error) bool {
	if err != nil {
		u[k]++
	}
	return err == nil
}

var kindNames = [kindEnd]string{0: "unknown", KindHello: "hello", KindWrite: "write", KindReplicaWrite: "replica write", KindPunch: "punch", KindReplicaPunch: "replica punch",
	KindAck: "ack", KindReply: "reply", KindRead: "read", KindReadReply: "read reply", KindLeaseRequest: "lease request", KindGrant: "lease grant", KindHeartbeat: "heartbeat",
	KindReport: "disk report", KindMemberTimeout: "member timeout", KindProbe: "probe", KindProbeReply: "probe reply", KindPeer: "peering ask", KindPeerReply: "peering reply",
	KindPersist: "decision", KindPersistAck: "decision ack", KindRecover: "recovery write", KindRecoverRead: "recovery read"}

// Name is what facts call the kind.
func (k Kind) Name() string { return kindNames[k] }

// Undecoded counts the frames the replica dropped because they did not decode.
func (r *Replica) Undecoded() *Undecoded { return &r.undecoded }
