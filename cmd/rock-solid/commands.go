package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
)

// command is one command of the command line: its words, the arguments after them and what it does.
type command struct {
	path, args, help string
}

// commands are every command, in the order the usage and docs/operator/reference/cli.md list them;
// TestCLIReference fails when one stops reaching a flag set or a subcommand is missing.
var commands = []command{
	{"ctl", "", "run a control-plane voter"},
	{"node", "", "run a storage node (-role storage), a metadata-only node (-role meta) or a client daemon that mounts a volume (-role client)"},
	{"holder", "", "keep each mount's /dev/fuse descriptor across its daemon's restart (Linux)"},
	{"csi controller", "", "serve the CSI controller"},
	{"csi node", "", "serve the CSI node plugin"},
	{"csi mounter", "", "run a node's mounts for the CSI node plugin, each a client daemon of its own"},
	{"status", "[mounts]", "the cluster's health, worst first; its exit code is the state"},
	{"explain", "pg|pool|mount|node|disk|group|volume <name>", "why one thing is in the state status gives it"},
	{"facts", "[<node>]", "the disagreements between the node reports and the cluster map, or one node's report"},
	{"audit", "", "check the node reports against the rules the protocol keeps"},
	{"exporter", "", "serve the health state and rules as Prometheus metrics"},
	{"ui", "", "serve the overview to the operator's browser, at the URL it prints"},
	{"support-bundle", "", "write one tar.gz of every node's facts, rings and recorder files, names redacted"},
	{"support-bundle token", "<name>", "print the token that replaced a name under a bundle's key"},
	{"debug check", "<bundle>", "check a bundle's trace files against the rules a daemon's lines keep"},
	{"debug replay", "<bundle>", "rebuild a bundle's nodes and faults as a simulator scenario"},
	{"inspect", "/dev/disk/by-id/<id>", "read a stopped node's disk offline"},
	{"node safe-to-stop", "<node>", "whether a node may stop, from the facts"},
	{"node maintenance", "<node>", "mark a node's disks in maintenance for a while, or end it"},
	{"node refill", "<node>", "refill a down node's members now"},
	{"node hold", "<node>", "hold a down node's refills for a while, or end the hold"},
	{"node out-of-service", "<node>", "let Kubernetes move a down node's pods"},
	{"disk drain", "<disk>", "move every PG member off a disk"},
	{"disk undrain", "<disk>", "end a disk's drain, take it back if it is out of use, and reset its flicker count"},
	{"disk remove", "<disk>", "remove a drained disk, or an empty one no pool takes"},
	{"disk lost", "<disk>", "declare a down disk lost for good"},
	{"disk failed", "", "list the devices nodes left failed at start, with each one's path and reason"},
	{"pool", "<pool>", "create or change a pool"},
	{"pg give-up", "<pool> <pg>", "give up what a PG's lost disks alone held"},
	{"pg edit", "<pool> <pg> <disk,...>", "reorder a PG's members, primary first, unpinned, so that placement may order them again"},
	{"pg pin", "<pool> <pg> [<disk,...>]", "pin a PG, in that order if given"},
	{"pg unpin", "<pool> <pg>", "unpin a PG"},
	{"volume create", "", "make a filesystem volume"},
	{"volume show", "<volume>|<CSI name>", "print a volume's record and the client nodes CSI claimed for its mounts"},
	{"volume list", "", "print every volume's record"},
	{"volume resize", "<volume>|<CSI name>", "grow a volume to -size bytes; a volume never shrinks"},
	{"meta export", "", "write a verified export of all metadata"},
	{"meta restore", "", "load every metadata group from an export, with the storage nodes and clients stopped"},
	{"meta free-lost", "", "free the chunks of files and volumes a restore lost, from the lists its -disks printed"},
	{"meta replace-voter", "", "replace a control-plane voter whose disk was lost"},
	{"meta voter-addr", "", "correct the address the voters dial a voter at"},
	{"upgrade", "", "restart the nodes one at a time onto a new binary; --pause, --resume, --finalize"},
}

// newFlagSet is flag.NewFlagSet; TestCLIReference replaces it to read each command's flags.
var newFlagSet = flag.NewFlagSet

// usage lists every command.
func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: rock-solid <command> [arguments] [flags]; <command> -h lists its flags")
	for _, c := range commands {
		fmt.Fprintf(w, "  %-40s %s\n", strings.TrimSpace(c.path+" "+c.args), c.help)
	}
}
