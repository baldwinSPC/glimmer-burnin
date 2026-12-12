package report

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// PerDeviceArtifact is the runner's per-device table. A Node verdict is gated
// on the worst device and the envelope carries only that fold; this is where
// the other devices' readings are.
const PerDeviceArtifact = "per-device.json"

// artifactsFromDir resolves the per-device tables a results directory holds.
//
// Layout: <dir>/<node>/<test>/per-device.json. It is driven by the envelopes'
// own artifact references, so a file is read only when a delivery said the
// test produced it, and never guessed at. A referenced file that is absent is
// simply not supplied — renderers say so; one whose bytes do not match the
// recorded digest is an ERROR, because evidence that changed since it was
// recorded must not be presented as what the run produced.
func artifactsFromDir(dir string, envs []*contract.Envelope) ([]Artifact, error) {
	var out []Artifact
	seen := map[string]bool{}
	for _, e := range envs {
		for _, r := range e.Results {
			if len(r.Nodes) != 1 || !isPathElement(r.Nodes[0]) || !isPathElement(r.Name) {
				continue
			}
			for _, ref := range r.Artifacts {
				if ref.Name != PerDeviceArtifact || ref.Dropped != "" {
					continue
				}
				path := filepath.Join(dir, r.Nodes[0], r.Name, PerDeviceArtifact)
				if seen[path] {
					continue
				}
				seen[path] = true
				data, err := os.ReadFile(path)
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if err := VerifyDigest(data, ref.Digest); err != nil {
					return nil, fmt.Errorf("%s: %w", path, err)
				}
				out = append(out, Artifact{Node: r.Nodes[0], Test: r.Name, Name: ref.Name,
					MediaType: ref.MediaType, Payload: data, Digest: ref.Digest})
			}
		}
	}
	return out, nil
}

func isPathElement(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`)
}

// VerifyDigest checks a payload against a recorded "sha256:<hex>". An empty
// digest means none was recorded and verifies nothing.
func VerifyDigest(data []byte, digest string) error {
	if digest == "" {
		return nil
	}
	sum := sha256.Sum256(data)
	if want := "sha256:" + hex.EncodeToString(sum[:]); digest != want {
		return fmt.Errorf("artifact does not match its recorded digest (recorded %s, content %s)", digest, want)
	}
	return nil
}
