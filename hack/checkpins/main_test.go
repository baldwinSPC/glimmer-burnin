package main

import "testing"

func TestBuildRevision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    map[string]any
		want   string
		wantOK bool
	}{
		{
			name: "present",
			cfg: map[string]any{
				"config": map[string]any{
					"Labels": map[string]any{
						"org.opencontainers.image.revision": "abc123",
					},
				},
			},
			want:   "abc123",
			wantOK: true,
		},
		{
			name:   "no config",
			cfg:    map[string]any{},
			wantOK: false,
		},
		{
			name: "no labels",
			cfg: map[string]any{
				"config": map[string]any{},
			},
			wantOK: false,
		},
		{
			name: "empty revision — absence is not a declaration",
			cfg: map[string]any{
				"config": map[string]any{
					"Labels": map[string]any{
						"org.opencontainers.image.revision": "",
					},
				},
			},
			wantOK: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := buildRevision(tc.cfg)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("buildRevision(%v) = (%q, %v), want (%q, %v)", tc.cfg, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// The #693 move rewrote `COPY a.cc b.h c.h /src/` as `COPY a.cc /src/` plus
// `COPY --from=common b.h c.h /src/`. Both build the same image, so both must
// normalise to the same text, and the shared files must be reported so their
// content is compared too.
func TestNormaliseDockerfileSeesThroughTheSharedTreeMove(t *testing.T) {
	before := `# a comment
FROM x AS build
COPY devlog.h /src/devlog.h
RUN true
COPY main.cc rocm_targets b.h a.h /src/
COPY kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/
COPY --from=build /out/bin /bin
`
	after := `# a comment, reworded
FROM x AS build
COPY --from=common devlog.h /src/devlog.h

RUN   true
COPY main.cc rocm_targets /src/
COPY --from=common a.h b.h /src/
COPY --from=common kmsg/kmsg_watch.h kmsg/kernsig_table.h /src/kmsg/
COPY --from=build /out/bin /bin
`
	b, bShared := normaliseDockerfile(before)
	a, aShared := normaliseDockerfile(after)
	if a != b {
		t.Errorf("the same build normalised differently:\n--- before\n%s\n--- after\n%s", b, a)
	}
	if len(bShared) != 0 {
		t.Errorf("before the move nothing came from common, got %v", bShared)
	}
	want := map[string]bool{"devlog.h": true, "a.h": true, "b.h": true, "kmsg/kmsg_watch.h": true, "kmsg/kernsig_table.h": true}
	if len(aShared) != len(want) {
		t.Errorf("shared files %v, want %v", aShared, want)
	}
	for _, f := range aShared {
		if !want[f] {
			t.Errorf("unexpected shared file %s", f)
		}
	}
}

// What must still read as a change: a real instruction edit, a COPY moved to
// the other side of a RUN, a different destination, and a stage COPY.
func TestNormaliseDockerfileStillSeesRealChanges(t *testing.T) {
	base := "FROM x\nCOPY a.h /src/\nRUN make\n"
	for name, other := range map[string]string{
		"instruction":   "FROM x\nCOPY a.h /src/\nRUN make -j2\n",
		"order":         "FROM x\nRUN make\nCOPY a.h /src/\n",
		"destination":   "FROM x\nCOPY a.h /opt/\nRUN make\n",
		"another file":  "FROM x\nCOPY a.h b.h /src/\nRUN make\n",
		"from a stage":  "FROM x\nCOPY --from=x a.h /src/\nRUN make\n",
		"a chmod flag":  "FROM x\nCOPY --chmod=755 a.h /src/\nRUN make\n",
		"a new base":    "FROM y\nCOPY a.h /src/\nRUN make\n",
		"a removed RUN": "FROM x\nCOPY a.h /src/\n",
	} {
		b, _ := normaliseDockerfile(base)
		o, _ := normaliseDockerfile(other)
		if b == o {
			t.Errorf("%s: a real change normalised away:\n%s", name, o)
		}
	}
}

func TestReachesImage(t *testing.T) {
	for rel, want := range map[string]bool{
		"main.go": true, "soak.cu": true, "kmsg/kmsg_watch.h": true, "rocm_targets": true,
		"README.md": false, "main_test.go": false, "kmsg/kmsg_watch_test.cc": false,
		"testdata/x.json": false, "sub/testdata/y": false,
	} {
		if got := reachesImage(rel); got != want {
			t.Errorf("reachesImage(%q) = %v, want %v", rel, got, want)
		}
	}
}
