package main

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/group"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// A collective needs N machines, and at enrollment time none of them is a
// cluster member.
//
// # There is no --role, and that is not an omission
//
// Group scope has no roles. The env contract is BURNIN_RANK, BURNIN_NRANKS,
// BURNIN_ROOT_HOST and BURNIN_ROOT_NODE, and BURNIN_ROLE is DELIBERATELY
// ABSENT — a runner keying off server/client must fail loudly rather than
// treating rank 4 as a client. Offering --role here would let someone set it
// for a Group test and get exactly the silent misconfiguration the operator
// refuses to produce.
//
// # There is no gate on rank 0 being Ready, and that is not an omission either
//
// In a cluster the operator starts rank 0 and creates no other rank until it is
// Ready. Here there is no controller watching pods, so the ordering is the
// OPERATOR-IN-A-HUMAN's: start rank 0, wait for its listener, then start the
// rest. That is documented rather than faked, because a gate this command
// pretended to enforce would be worse than one it plainly does not have.
//
// The runners' connect-with-retry is the real gate, exactly as in a cluster: a
// rank that starts before the root must retry into success, never report a
// fabric fault.

// groupFlags are the N-host flags.
type groupFlags struct {
	rank   int
	nranks int
	root   string
	// collective names the collective; every rank of one is given the same value.
	collective string
	// rankSet records whether --rank was given at all, because rank 0 is a
	// legal value and its zero value is indistinguishable from absence. Getting
	// this wrong would make every machine that forgot the flag believe it was
	// the root.
	rankSet bool
}

// rendezvous validates the flags and builds what the plan needs.
//
// Strict, for the reason pairFlags is strict: every mistake caught here would
// otherwise surface as a rank that hangs waiting for a peer that never
// rendezvous'd, and a hang in a collective reads as a fabric fault.
func (f groupFlags) rendezvous(node string) (*localrun.Rendezvous, error) {
	if !f.rankSet && f.nranks == 0 && f.root == "" {
		return nil, nil
	}
	if !f.rankSet {
		return nil, fmt.Errorf("--nranks needs --rank: which rank is this machine?")
	}
	if f.nranks < 2 {
		return nil, fmt.Errorf(
			"--nranks is %d; a collective needs at least 2 ranks, and a group of one measures no interconnect at all",
			f.nranks)
	}
	if f.rank < 0 || f.rank >= f.nranks {
		return nil, fmt.Errorf("--rank %d is not a rank of %d: ranks are 0..%d", f.rank, f.nranks, f.nranks-1)
	}
	if f.rank != group.RootRank && f.root == "" {
		return nil, fmt.Errorf(
			"--rank %d needs --root <ip|host>: the address rank %d serves the rendezvous on",
			f.rank, group.RootRank)
	}

	rank := int32(f.rank)
	return &localrun.Rendezvous{
		Rank:   &rank,
		NRanks: int32(f.nranks),
		// The root's own address, which rank 0 does not need and every other
		// rank does. Rank 0 is told its own name for the messages a runner
		// prints, never for addressing.
		RootHost:     f.root,
		RootNode:     node,
		CollectiveID: f.collective,
	}, nil
}

// isGroup reports whether these flags describe a Group-scope run.
func (f groupFlags) isGroup() bool { return f.rankSet }

// rendezvous picks between the Pair and Group forms, refusing both at once.
//
// A machine is one end of a link or one rank of a collective, never both, and
// the two carry DIFFERENT env contracts — Pair sets BURNIN_ROLE and Group
// deliberately does not. Accepting both would produce a pod holding a rank AND
// a role, which is the one shape every fabric runner is written to refuse.
func (f runFlags) rendezvous(node string) (*localrun.Rendezvous, error) {
	if f.group.isGroup() && f.pair.role != "" {
		return nil, fmt.Errorf(
			"--rank and --role together: a machine is one end of a LINK or one rank of a COLLECTIVE, "+
				"never both. Pair scope sets BURNIN_ROLE and Group scope deliberately does not, so a runner "+
				"handed both would read rank %d as a client", f.group.rank)
	}
	if f.group.isGroup() {
		return f.group.rendezvous(node)
	}
	return f.pair.rendezvous()
}

// groupDeciding reports whether this rank writes the collective's envelope.
//
// NO RANK DOES, and that is the difference from Pair.
//
// At Pair scope the client holds both halves of the measurement — perftest and
// nccl-tests report there — so it can render the link's verdict alone. A
// collective's verdict is not held by any one rank: rank 0 has the bandwidth
// figure, but "did every rank take part" is a fact no rank can see. So every
// rank writes its OWN record and the verdict is rendered by `burnin merge`,
// which is the only thing that can count to N.
//
// Doing it any other way would mean rank 0 declaring a verdict for machines it
// never heard from, which is exactly what pkg/group.Verdict refuses.
// collectiveIDRE is what a collective id may look like: long enough to be
// chosen on purpose, and plain enough to be typed and compared by eye.
var collectiveIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{8,128}$`)

// checkCollectiveID refuses a rank started without the id that ties its record
// to the other ranks of the same run.
func checkCollectiveID(id string) error {
	if id == "" {
		return fmt.Errorf("--rank needs --collective-id <value>: one string, the same on every rank of this run " +
			"and new for each run (for example `uuidgen`), so `burnin merge` can refuse records from other runs")
	}
	if !collectiveIDRE.MatchString(id) {
		return fmt.Errorf("--collective-id must be 8-128 characters of letters, digits, '.', '_' or '-'")
	}
	return nil
}

func groupDeciding(*localrun.Rendezvous) bool { return false }

// rankRecordName is where one rank writes its record inside --results-dir.
//
// Rank-numbered rather than node-named, because the merge has to detect a
// MISSING rank and a filename derived from a node it never heard from is not
// something it can look for. Zero-padded so a shell glob lists them in rank
// order, which is the order a person reads them in.
func rankRecordName(rank int) string {
	return fmt.Sprintf("rank-%02d.json", rank)
}

// describeMissing renders the ranks a merge did not find.
//
// Named in full and never summarised: "the collective was not measured" is not
// something a person can act on, and "rank 3 and rank 7 never reported" is.
func describeMissing(missing []int) string {
	parts := make([]string, 0, len(missing))
	for _, r := range missing {
		parts = append(parts, fmt.Sprintf("rank %d", r))
	}
	return strings.Join(parts, ", ")
}

// The three things `burnin run` says about an end that does not decide.
//
// Pair scope and Group scope differ here, and the Pair wording printed on a
// Group rank is wrong in a way that matters: it tells the operator "the
// client's result is the link's verdict" on a run that has no client and no
// link, and says nothing about `burnin merge`, which is the only thing that
// renders a collective's verdict. Seen on two GB10 ranks run by hand (#415).

// rendezvousPlanLines is the --dry-run header for a Pair end or a Group rank.
func rendezvousPlanLines(rz *localrun.Rendezvous) string {
	var b strings.Builder
	if rz.Rank != nil {
		fmt.Fprintf(&b, "rank: %d of %d", *rz.Rank, rz.NRanks)
		if rz.RootHost != "" {
			fmt.Fprintf(&b, "   root: %s", rz.RootHost)
		}
		if rz.CollectiveID != "" {
			fmt.Fprintf(&b, "   collective: %s", rz.CollectiveID)
		}
		b.WriteString("\n(no rank decides; `burnin merge` over every rank's results renders the collective's verdict)")
		return b.String()
	}
	fmt.Fprintf(&b, "role: %s", rz.Role)
	if rz.PeerHost != "" {
		fmt.Fprintf(&b, "   peer: %s", rz.PeerHost)
	}
	if rz.PeerNode != "" {
		fmt.Fprintf(&b, "   peer node: %s", rz.PeerNode)
	}
	if deciding(rz) {
		b.WriteString("\n(this end decides the link's verdict)")
	} else {
		b.WriteString("\n(the client end decides; this end writes a record)")
	}
	return b.String()
}

// nonDecidingNote is printed after the summary of an end that does not decide.
func nonDecidingNote(rz *localrun.Rendezvous) string {
	if rz != nil && rz.Rank != nil {
		return fmt.Sprintf("This is rank %d of %d. No rank decides a collective: `burnin merge` over every\n"+
			"rank's results directory renders its verdict. What is written here is this rank's record.", *rz.Rank, rz.NRanks)
	}
	return "This is the SERVER end. The client's result is the link's verdict;\n" +
		"what is written here is a record of this end, not a second opinion."
}

// notDeliveringNote says why --sink-url was not used by an end that does not decide.
func notDeliveringNote(rz *localrun.Rendezvous) string {
	if rz != nil && rz.Rank != nil {
		return "not delivering from a group rank — `burnin merge --sink-url` sends the collective's envelope"
	}
	return "not delivering from the server end — the client sends the link's envelope"
}
