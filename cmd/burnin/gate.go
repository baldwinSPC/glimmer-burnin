package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/internal/integrate"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/history"
)

const gateUsage = `burnin gate — is the hardware with this serial certified?

USAGE
  burnin gate --store DIR --serial SERIAL [--json]

EXIT
  0  pass     the node holding this serial has a latest verdict of passed
  1  fail     its latest verdict is failed
  2  unknown  anything else: the serial is not in any ingested inventory, is in
              several, or the node's latest verdict is inconclusive or measured
  3  error    bad flags, an unreadable store, an empty or placeholder serial

HOW IT ANSWERS
  From the history store ("burnin history ingest"), with no service of its own.
  The serial is digested the way the fingerprint probe digests it (trimmed,
  SHA-256, first 16 hex) and looked up among the serial-digest metrics the probe
  records (gpu, system, board, nvme, dimm). The probe's results must have been
  ingested; a serial it never read is "unknown", not "pass". Per node the newest
  sighting is its current inventory, so a card moved to another node is attributed
  to where it was last seen. The verdict is the same fail-closed one
  "burnin integrate" uses.
`

func runGate(args []string) error {
	fs := flag.NewFlagSet("gate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, gateUsage) }
	store := fs.String("store", "", "history store directory")
	serial := fs.String("serial", "", "the hardware serial")
	asJSON := fs.Bool("json", false, "print the answer as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitWith(exitError, err)
	}
	if *store == "" || *serial == "" {
		return exitWith(exitError, errors.New("--store and --serial are required"))
	}
	s := history.Open(*store)
	res, err := integrate.Gate(func(fn func(*contract.Envelope) error) error {
		return s.Scan(time.Time{}, time.Time{}, fn)
	}, *serial)
	if err != nil {
		return exitWith(exitError, err)
	}
	if *asJSON {
		b, _ := json.Marshal(map[string]any{
			"answer": res.Answer, "node": res.Node, "serialKind": res.Kind, "outcome": res.Outcome,
			"runUid": res.RunUID, "at": res.At, "reason": res.Reason,
		})
		fmt.Println(string(b))
	} else {
		line := string(res.Answer)
		if res.Node != "" {
			line += " node=" + res.Node
		}
		if res.Outcome != "" {
			line += " verdict=" + string(res.Outcome)
		}
		if res.Reason != "" {
			line += " (" + res.Reason + ")"
		}
		fmt.Println(line)
	}
	switch res.Answer {
	case integrate.GatePass:
		return nil
	case integrate.GateFail:
		return exitWith(exitFail, nil)
	}
	return exitWith(exitNothingJudged, nil)
}
