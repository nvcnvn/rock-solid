package raftshard

import "go.etcd.io/raft/v3/raftpb"

// plants are bugs a test plants: a removed replica that stops at once, as if its node deleted it, one that does so as soon as its plan drops it, one that takes a removal notice from a peer that applied less than it, one that asks and takes one while its own configuration lacks it, and one that applies its removal to its Raft configuration and so campaigns no more; election timeouts from crypto/rand, every message of a Ready sent before its flush, followers that vote and campaign while they support a leader, a learner promoted before it caught up, a replacement added as a voter, a learner held to the current commit index, lease reads before an entry of the leader's term commits, snapshots kept from the last compaction instead of built at the applied index, a leader counting a fortification under whatever support epoch its lease from the peer now runs, as if grantors renewed a lapsed grant under its old epoch, a leader serving lease reads after MsgTimeoutNow left, one serving them again in that term once its transfer aborted, a vote granted to every candidate, a follower serving lease reads while it supports its leader, a follower that never asks its leader's node about the leader, a replica that does not lead answering an ask about it with silence, a leader serving lease reads after it applied its own removal, rounds that write only their own Ready's hard state and none for a Ready that commits a configuration change and moves only the commit index, a configuration change applied, and its commit sent, before that commit index is durable, a restart that tells etcd-raft every entry it knows committed is applied, so it campaigns with a committed configuration change unapplied, a swap applied one change at a time, so the replica counts its incoming half alone, and a leader that proposes the swap and the leave behind a learner's addition before it applied any, a halted leader that keeps leading, a restart that starts etcd-raft at its base's commit index, not its hard state's, a replica restarted in place that forgets the fortification it gave its leader, a leader whose round hung answering an ask about it with silence, and one that keeps its lease.
type plants struct {
	unseeded, early, disloyal, eager, voterFirst, current, uncommitted, staleSnapshot bool
	noEpochBump, transferKeepsLease, voteEveryone, followerReads                      bool
	noSupportAsk, removedKeepsLease, oldHardState, noConfRound                        bool
	deletesAtOnce, appliesRemoval, notLeadingSilent, deletesOnPlan, noticeAnyIndex    bool
	noticeNonMember, campaignUnapplied, jointOneHalf, oneAtATime, haltedKeepsLeading  bool
	restartCommitAtBase, abortKeepsTerm, stalePlan, restartForgetsSupport, hungSilent bool
	hungKeepsLease, growsNever                                                        bool
}

// atBase is the restartCommitAtBase plant's storage: it starts etcd-raft at its base's commit index.
type atBase struct{ *Storage }

func (a atBase) InitialState() (raftpb.HardState, raftpb.ConfState, error) {
	hs, cs, err := a.Storage.InitialState()
	hs.Commit = a.Base().Index
	return hs, cs, err
}

// PlantVoteEveryone plants a vote granted to every candidate, for the runs of other packages that read a voter's facts.
func (s *Shard) PlantVoteEveryone() { s.plant.voteEveryone = true }

// PlantGuessDead plants the disk's owner taking every piece of a failed checkpoint's unfinished flush for dead, the runs its shard's tree keeps among them.
func (h *Host) PlantGuessDead() { h.plantGuessDead = true }

// PlantBaseNumbers plants checkpoints numbered by their base alone, so two begun at one base share a number.
func (h *Host) PlantBaseNumbers() { h.plantBaseNumbers = true }

// ReviewCounts is what a host's checkpoints did: those begun, those begun at the base of the one before, those failed, and the
// replies dropped as stale with none running and with one running.
type ReviewCounts struct{ Begun, SameBase, Failed, StaleIdle, StaleRunning int }

// Review counts the checkpoints of every host of the process, for the review's runs alone.
var Review ReviewCounts

func (h *Host) stale(cp uint64) {
	if h.cp == 0 {
		Review.StaleIdle++
	} else {
		Review.StaleRunning++
	}
}
