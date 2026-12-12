// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"testing"
)

// No RDMA device is the documented Skip (README, Contract), with its marker —
// the same condition ib-write-bw skips on. It once fell through discoverPorts'
// errNoRDMA into "enumerating RDMA devices" and exited 3, so a node with no
// fabric was retried as unjudged instead of reported as inapplicable.
func TestNoRDMADeviceIsADeclaredSkip(t *testing.T) {
	if _, err := os.Stat(sysInfiniband); err == nil {
		t.Skipf("%s exists on this host; the no-RDMA path cannot be reached here", sysInfiniband)
	}
	t.Setenv("BURNIN_ROLE", pairRoleClient)
	t.Setenv("BURNIN_PEER_HOST", "server.example.invalid")
	t.Setenv("BURNIN_DURATION_SECONDS", "600")
	t.Setenv("BURNIN_RANK", "")
	_ = os.Unsetenv("BURNIN_RANK")
	t.Setenv("BURNIN_NRANKS", "")
	_ = os.Unsetenv("BURNIN_NRANKS")

	if got := run(); got != exitSkip {
		t.Fatalf("exit = %d, want %d (FABRIC_SOAK_SKIP: no RDMA device)", got, exitSkip)
	}
}

// A Pair-only runner refuses Group scope as an Error, never a Skip —
// docs/runner-contract.md §5 and issue #118.
func TestGroupScopeIsAnErrorNotASkip(t *testing.T) {
	t.Setenv("BURNIN_RANK", "3")
	t.Setenv("BURNIN_NRANKS", "8")
	t.Setenv("BURNIN_ROLE", "")
	_ = os.Unsetenv("BURNIN_ROLE")

	if got := run(); got != exitError {
		t.Fatalf("exit = %d, want %d — a Skip certifies a collective nobody ran", got, exitError)
	}
}

// Either Group variable alone is Group scope, as fabric-bw reads it. With only
// BURNIN_NRANKS set this once fell through to the no-role Skip.
func TestGroupSizeAloneIsAnError(t *testing.T) {
	t.Setenv("BURNIN_NRANKS", "8")
	t.Setenv("BURNIN_RANK", "")
	_ = os.Unsetenv("BURNIN_RANK")
	t.Setenv("BURNIN_ROLE", "")
	_ = os.Unsetenv("BURNIN_ROLE")

	if got := run(); got != exitError {
		t.Fatalf("exit = %d, want %d — a Skip certifies a collective nobody ran", got, exitError)
	}
}

// Node scope (no rendezvous variables at all) stays an honest Skip.
func TestNodeScopeStillSkips(t *testing.T) {
	t.Setenv("BURNIN_ROLE", "")
	_ = os.Unsetenv("BURNIN_ROLE")
	t.Setenv("BURNIN_RANK", "")
	_ = os.Unsetenv("BURNIN_RANK")
	t.Setenv("BURNIN_NRANKS", "")
	_ = os.Unsetenv("BURNIN_NRANKS")

	if got := run(); got != exitSkip {
		t.Fatalf("exit = %d, want %d", got, exitSkip)
	}
}
