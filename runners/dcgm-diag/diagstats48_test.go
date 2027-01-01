// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// DCGM 4.8 (#1317): dcgmi refuses --statspath and runs nothing; its
// replacement, --stats-prefix, takes a file-name prefix, and nvvs writes
// <prefix>_<plugin>.<ext> into the "nvvs" directory next to the host engine's
// log. This stand-in behaves that way, as dcgmi 4.8.0 and nv-hostengine 4.8.0
// did on a GB10 node: --statspath is a parse error with exit 254 and no
// document, and --stats-prefix writes next to the log file the stand-in host
// engine was started with (-f).

func fakeDCGM48(t *testing.T) (dcgmi, engine, argvLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-ins are shell scripts")
	}
	dir := t.TempDir()
	argvLog = filepath.Join(dir, "argv.log")
	engineArgs := filepath.Join(dir, "engine-args")
	doc, err := filepath.Abs(filepath.Join("testdata", "gb10-level1.json"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "stats_memory.json")
	if err := os.WriteFile(src, []byte(fakeStatsPayload), 0o644); err != nil {
		t.Fatal(err)
	}
	engine = filepath.Join(dir, "nv-hostengine")
	if err := os.WriteFile(engine, []byte(`#!/bin/sh
printf '%s\n' "$@" > '`+engineArgs+`'
exec sleep 300
`), 0o755); err != nil {
		t.Fatal(err)
	}
	dcgmi = filepath.Join(dir, "dcgmi")
	script := `#!/bin/sh
echo "$*" >> '` + argvLog + `'
case "$1" in
discovery)
  # like the real one, answer only once the engine is up (it records its argv first)
  i=0; while [ ! -s '` + engineArgs + `' ] && [ $i -lt 100 ]; do sleep 0.05; i=$((i+1)); done
  echo "1 GPU found." ;;
diag)
  if [ "$2" = "--help" ]; then
    echo "      --stats-prefix prefix    Filename prefix for statistics files"
    exit 0
  fi
  prefix=""
  while [ $# -gt 0 ]; do
    case "$1" in
    --statspath)
      echo "Error: --statspath is no longer supported; use --stats-prefix with a filename prefix only." >&2
      echo "An error occurred trying to parse the command line." >&2
      exit 254 ;;
    --stats-prefix) prefix="$2" ;;
    esac
    shift
  done
  if [ -n "$prefix" ]; then
    log=$(grep -A1 -x -- '-f' '` + engineArgs + `' | tail -1)
    if [ -z "$log" ]; then log=/var/log/nv-hostengine.log; fi
    nvvs="$(dirname "$log")/nvvs"
    mkdir -p "$nvvs" && cp '` + src + `' "$nvvs/${prefix}_memory.json"
  fi
  cat '` + doc + `'
  ;;
esac
exit 0
`
	if err := os.WriteFile(dcgmi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dcgmi, engine, argvLog
}

func runWithFakeDCGM48(t *testing.T, stats string) (runner.Result, int, string) {
	t.Helper()
	dcgmi, engine, argvLog := fakeDCGM48(t)
	t.Setenv("BURNIN_DCGM_BIN", dcgmi)
	t.Setenv("BURNIN_DCGM_HOSTENGINE_ADDRESS", "")
	t.Setenv("BURNIN_NV_HOSTENGINE_BIN", engine)
	t.Setenv("BURNIN_DURATION_SECONDS", "60")
	t.Setenv("BURNIN_DCGM_SAMPLE_INTERVAL_SECONDS", "60")
	t.Setenv(envStats, stats)
	stdout, code := captureRun(t)
	return runner.Parse("dcgm-diag", stdout, code), code, diagArgv(t, argvLog)
}

// With a dcgmi that takes --stats-prefix, the runner passes that instead of
// --statspath, so the diagnostic runs; the files DCGM wrote next to the
// runner's own engine log come back as artifacts, and the verdict is the one
// the run gets with the stats off.
func TestStatsWithDCGM48UseStatsPrefix(t *testing.T) {
	off, offCode, _ := runWithFakeDCGM48(t, "")
	res, code, argv := runWithFakeDCGM48(t, "1")

	if strings.Contains(argv, "--statspath") {
		t.Fatalf("dcgmi diag argv %q carries --statspath, which DCGM 4.8 refuses", argv)
	}
	if !strings.Contains(argv, " --stats-prefix "+statsPrefixName) {
		t.Fatalf("dcgmi diag argv %q has no --stats-prefix %s", argv, statsPrefixName)
	}
	if code != offCode || res.Verdict != off.Verdict || res.Message != off.Message {
		t.Errorf("stats on: exit %d, %v %q; off: exit %d, %v %q; asking for evidence changed the verdict",
			code, res.Verdict, res.Message, offCode, off.Verdict, off.Message)
	}
	name := statsArtifactPrefix + statsPrefixName + "_memory.json"
	a, ok := artifactNamed(res, name)
	if !ok {
		t.Fatalf("no %s artifact; artifacts: %+v", name, res.Artifacts)
	}
	if a.Payload != fakeStatsPayload {
		t.Errorf("stats payload = %q, want %q", a.Payload, fakeStatsPayload)
	}
	ia, ok := artifactNamed(res, statsIndexArtifact)
	if !ok {
		t.Fatalf("no %s artifact", statsIndexArtifact)
	}
	var idx statsIndex
	if err := json.Unmarshal([]byte(ia.Payload), &idx); err != nil {
		t.Fatalf("index does not parse: %v\n%s", err, ia.Payload)
	}
	if idx.StatsPrefix != statsPrefixName || filepath.Base(idx.StatsPath) != "nvvs" {
		t.Errorf("index = %+v, want statsPrefix %q and the nvvs directory", idx, statsPrefixName)
	}
	if _, err := os.Stat(filepath.Dir(idx.StatsPath)); !os.IsNotExist(err) {
		t.Errorf("stats scratch directory %q still exists after the run (%v)", filepath.Dir(idx.StatsPath), err)
	}
}

// The engine's command line was replaced, so where its log (and the stats)
// would go is unknown: no stats flag, the diagnostic still runs, and the index
// says why there are no files.
func TestStatsWithDCGM48AndOverriddenEngineArgs(t *testing.T) {
	t.Setenv("BURNIN_NV_HOSTENGINE_ARGS", "-n -b 127.0.0.1 -p 5555 --home-dir /tmp")
	res, _, argv := runWithFakeDCGM48(t, "1")
	if strings.Contains(argv, "--statspath") || strings.Contains(argv, "--stats-prefix") {
		t.Fatalf("dcgmi diag argv %q carries a stats flag", argv)
	}
	if strings.Contains(res.Message, "statspath") || strings.Contains(res.Message, "parse the command line") {
		t.Fatalf("the diagnostic did not run: %s", res.Message)
	}
	ia, ok := artifactNamed(res, statsIndexArtifact)
	if !ok {
		t.Fatalf("no %s artifact", statsIndexArtifact)
	}
	var idx statsIndex
	if err := json.Unmarshal([]byte(ia.Payload), &idx); err != nil {
		t.Fatal(err)
	}
	if len(idx.Files) != 0 || !strings.Contains(idx.Note, "BURNIN_NV_HOSTENGINE_ARGS") {
		t.Errorf("index = %+v, want no files and a note naming BURNIN_NV_HOSTENGINE_ARGS", idx)
	}
}
