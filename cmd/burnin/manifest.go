package main

import (
	"fmt"
	"os"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/plan"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// pinManifest is the bare-metal half of spec.manifestRef: the operator reads
// the ConfigMap at start and pins the manifest on every test (see
// internal/controller/manifest.go); this does the same from --manifest, or
// from a ConfigMap document in the suite. A profile that names a manifest the
// suite does not hold is refused rather than run without it, because every
// conformance gate would then fail closed and read as a hardware verdict.
func (s *suite) pinManifest(p *localrun.Plan, profileName, file string) error {
	var raw []byte
	var from string
	switch profile, err := s.profile(profileName); {
	case err != nil:
		return err
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("--manifest: %w", err)
		}
		raw, from = b, file
	case profile.Spec.ManifestRef != nil:
		ref := profile.Spec.ManifestRef
		key := ref.Key
		if key == "" {
			key = api.ManifestKeyDefault
		}
		cm, ok := s.ConfigMaps[ref.Name]
		if !ok {
			return fmt.Errorf("profile %s names manifestRef ConfigMap %q, which is not in this suite — "+
				"add the ConfigMap document, or pass --manifest FILE", profile.Name, ref.Name)
		}
		if ref.PerModel {
			byModel, err := plan.ParseModelManifests(cm.Data)
			if err != nil {
				return fmt.Errorf("manifestRef ConfigMap %q (perModel): %w", ref.Name, err)
			}
			plan.WithModelManifests(p.Tests, byModel)
			return nil
		}
		data, ok := cm.Data[key]
		if !ok {
			return fmt.Errorf("manifestRef ConfigMap %q has no key %q", ref.Name, key)
		}
		raw, from = []byte(data), fmt.Sprintf("ConfigMap %s key %s", ref.Name, key)
	default:
		return nil
	}
	m, err := verdict.ParseManifest(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", from, err)
	}
	plan.WithManifest(p.Tests, &m)
	return nil
}
