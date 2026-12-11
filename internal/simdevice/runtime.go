package simdevice

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// WriteRuntime writes a container-runtime stand-in to path (name it docker,
// podman or nerdctl and put its directory first on PATH). `run ... IMAGE ...`
// prints what Stdout(kind) gives for the kind images maps IMAGE to, and exits
// with its code: the runner image is replaced by this node's simulated output,
// and nothing else about the dispatcher changes. Every call's argv is appended,
// one line per call, to ArgvLog(path).
func (n *Node) WriteRuntime(path string, images map[string]string) error {
	dir := path + ".d"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for image, kind := range images {
		stdout, code, err := n.Stdout(kind)
		if err != nil {
			return err
		}
		key := imageKey(image)
		if err := writeAll(map[string]string{
			filepath.Join(dir, key+".stdout"): stdout,
			filepath.Join(dir, key+".exit"):   strconv.Itoa(code) + "\n",
		}); err != nil {
			return err
		}
	}
	return writeExec(path, fmt.Sprintf(`#!/bin/sh
# Container-runtime stand-in written by internal/simdevice.
dir='%s'
printf '%%s\n' "$*" >>"$dir/argv"
if [ "$1" != run ]; then
	echo "simulated runtime: only run is simulated: $*" >&2
	exit 2
fi
for a in "$@"; do
	key=$(printf '%%s' "$a" | tr '/:' '__')
	if [ -f "$dir/$key.stdout" ]; then
		cat "$dir/$key.stdout"
		IFS= read -r code <"$dir/$key.exit"
		exit "$code"
	fi
done
echo "simulated runtime: no simulated image in: $*" >&2
exit 125
`, dir))
}

// ArgvLog is where the runtime stand-in at path records its calls.
func ArgvLog(path string) string { return filepath.Join(path+".d", "argv") }

func imageKey(image string) string {
	return strings.NewReplacer("/", "_", ":", "_").Replace(image)
}
