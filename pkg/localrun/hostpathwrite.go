package localrun

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// A WRITABLE HOST PATH THE RUNNER CANNOT WRITE (#1134).
//
// disk-io and disk-soak write under the directory their DISK_IO_PATH or
// DISK_SOAK_PATH names, mounted from a writable hostPaths entry. A scratch
// directory made with `sudo mkdir` is root:root 0755, every runner image runs
// as 65532, and the runner Errors after its container has started — honestly,
// but with nothing to say which uid it was or what would fix it, and after a
// kill-mid-write check has run its whole sequence against a file that was never
// created.
//
// So before an attempt's container is created, each host directory a writable
// mount exposes AND a *_PATH variable names is checked against the identity the
// container will run as: the --user this dispatcher passes (the kind's
// non-root posture, or spec.runner.runAsUser), else the image's own USER, read
// from the image config by the runtime. A directory that identity cannot write
// refuses the test as a configuration Error, naming the uid and the chown or
// group that would fix it; no container starts.
//
// FAIL-CLOSED IN ONE DIRECTION ONLY. Anything the check cannot establish — an
// image USER given as a name, a runtime that cannot be asked, a runtime that
// remaps uids (rootless, userns-remap), a POSIX ACL, a group grant to a
// primary gid nobody knows — is a warning and the attempt runs: the runner's
// own "could not write" Error still stands, so an undetermined check never
// turns into a pass, and never blocks a run that might work.

// IdentityInspector is a runtime that can say who a container will run as on
// the host. Optional, as StreamingRuntime is: a runtime without it gets a
// warning instead of a check.
type IdentityInspector interface {
	// ImageUser is the image config's USER (`.Config.User`), "" when the
	// image sets none, which runs as root.
	ImageUser(ctx context.Context, image string) (string, error)
	// RemapsUIDs reports whether a container's uids are other than the host's
	// (rootless, or userns-remap), so host modes cannot be read against them.
	RemapsUIDs(ctx context.Context) (bool, error)
}

// ImageUser reads the image's configured USER from its config.
func (r *CLIRuntime) ImageUser(ctx context.Context, image string) (string, error) {
	out, err := exec.CommandContext(ctx, r.Binary, "image", "inspect", "--format", "{{.Config.User}}", image).Output()
	if err != nil {
		var ee *exec.ExitError
		var stderr []byte
		if errors.As(err, &ee) {
			stderr = ee.Stderr
		}
		return "", fmt.Errorf("%s image inspect %s: %s", r.Binary, image, failure(stderr, err))
	}
	return strings.TrimSpace(withoutShimBanner(string(out))), nil
}

// RemapsUIDs asks the runtime whether it runs rootless or with userns-remap.
func (r *CLIRuntime) RemapsUIDs(ctx context.Context) (bool, error) {
	format := "{{.SecurityOptions}}"
	if filepath.Base(r.Binary) == "podman" {
		format = "{{.Host.Security.Rootless}}"
	}
	out, err := exec.CommandContext(ctx, r.Binary, "info", "--format", format).Output()
	if err != nil {
		return false, fmt.Errorf("%s info: %w", r.Binary, err)
	}
	s := strings.ToLower(withoutShimBanner(string(out)))
	return strings.Contains(s, "rootless") || strings.Contains(s, "userns") || strings.TrimSpace(s) == "true", nil
}

// runnerIdentity is the uid and gids a container's process will hold.
type runnerIdentity struct {
	uid    uint32
	gid    *uint32 // nil: the primary gid is not known
	groups []uint32
	from   string
}

func (id runnerIdentity) String() string {
	if id.gid == nil {
		return fmt.Sprintf("uid %d (%s)", id.uid, id.from)
	}
	return fmt.Sprintf("%d:%d (%s)", id.uid, *id.gid, id.from)
}

// HostPathWriteCheck is the check the launch path makes, for a caller that
// makes it before anything runs (`burnin run --dry-run`). rt may be nil when
// no runtime could be found; the check then warns. refusal is "" when nothing
// is refused; each warning is a check that could not be made.
func HostPathWriteCheck(ctx context.Context, rt ContainerRuntime, spec RunSpec) (refusal string, warnings []string) {
	return hostPathWriteCheck(ctx, rt, spec)
}

// identityFor is who spec's container will run as, or why that is not known.
func identityFor(ctx context.Context, rt ContainerRuntime, spec RunSpec) (runnerIdentity, string) {
	if rt == nil {
		return runnerIdentity{}, "no container runtime was found to ask"
	}
	insp, ok := rt.(IdentityInspector)
	if !ok {
		return runnerIdentity{}, fmt.Sprintf("the %s runtime cannot say which uid the container runs as", rt.Name())
	}
	if remapped, err := insp.RemapsUIDs(ctx); err != nil {
		return runnerIdentity{}, "whether the runtime remaps uids is unknown: " + err.Error()
	} else if remapped {
		return runnerIdentity{}, "the runtime remaps container uids (rootless or userns-remap), so host modes say nothing about them"
	}
	var id runnerIdentity
	for _, g := range spec.GroupAdd {
		id.groups = append(id.groups, uint32(g))
	}
	if spec.User != nil {
		id.uid, id.from = uint32(*spec.User), "the --user this run passes"
		if spec.Group != nil {
			g := uint32(*spec.Group)
			id.gid = &g
		}
		return id, ""
	}
	user, err := insp.ImageUser(ctx, spec.Image)
	if err != nil {
		return runnerIdentity{}, "the image's USER could not be read: " + err.Error()
	}
	id.from = "the image's USER"
	if user == "" {
		zero := uint32(0)
		id.gid = &zero
		return id, ""
	}
	u, g, hasG := strings.Cut(user, ":")
	uid, err := strconv.ParseUint(u, 10, 32)
	if err != nil {
		return runnerIdentity{}, fmt.Sprintf("the image's USER is %q, a name this check does not resolve against the image's /etc/passwd", user)
	}
	id.uid = uint32(uid)
	if hasG {
		gid, err := strconv.ParseUint(g, 10, 32)
		if err != nil {
			return runnerIdentity{}, fmt.Sprintf("the image's USER is %q, whose group is a name this check does not resolve", user)
		}
		gg := uint32(gid)
		id.gid = &gg
	}
	return id, ""
}

// writablePath is a host directory a runner is told to write under.
type writablePath struct {
	host string // the directory on this host
	env  string // the variable naming it, in the container
}

// writablePaths are the host directories a writable mount exposes and a
// *_PATH variable names: DISK_IO_PATH, DISK_SOAK_PATH, and any runner's own.
// A writable mount no variable names (a device directory) is not a scratch
// directory and is not checked. A comma-separated value (DISK_IO_PATH may
// list several directories) is each of its entries.
func writablePaths(spec RunSpec) []writablePath {
	keys := sortedKeys(spec.Env)
	seen := map[string]bool{}
	var out []writablePath
	for _, k := range keys {
		if !strings.HasSuffix(k, "_PATH") {
			continue
		}
		for _, entry := range strings.Split(spec.Env[k], ",") {
			if entry = strings.TrimSpace(entry); path.IsAbs(entry) {
				out = appendWritable(out, seen, spec.Mounts, k, path.Clean(entry))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].host < out[j].host })
	return out
}

// appendWritable adds the host directory behind container path v, when a
// writable mount exposes it.
func appendWritable(out []writablePath, seen map[string]bool, mounts []Mount, k, v string) []writablePath {
	for _, m := range mounts {
		if m.ReadOnly || m.Target == "" {
			continue
		}
		t := path.Clean(m.Target)
		rel, ok := strings.CutPrefix(v, t)
		if !ok || (rel != "" && !strings.HasPrefix(rel, "/") && t != "/") {
			continue
		}
		host := filepath.Join(m.Source, filepath.FromSlash(rel))
		if !seen[host] {
			seen[host] = true
			out = append(out, writablePath{host: host, env: k})
		}
		return out
	}
	return out
}

// hostPathWriteCheck refuses spec when its runner cannot write a scratch
// directory it is told to write under, and warns when that cannot be told.
func hostPathWriteCheck(ctx context.Context, rt ContainerRuntime, spec RunSpec) (refusal string, warnings []string) {
	paths := writablePaths(spec)
	if len(paths) == 0 {
		return "", nil
	}
	id, unknown := identityFor(ctx, rt, spec)
	if unknown != "" {
		names := make([]string, len(paths))
		for i, p := range paths {
			names[i] = p.host
		}
		return "", []string{fmt.Sprintf("whether the runner can write %s was not checked before launch: %s; "+
			"a runner that cannot write it still Errors", strings.Join(names, ", "), unknown)}
	}
	var refusals []string
	for _, p := range paths {
		st, err := statScratchDir(p.host)
		if err != nil {
			continue // a missing path is the runtime's and the runner's to report
		}
		switch ok, why := st.writableBy(id); {
		case why != "":
			warnings = append(warnings, fmt.Sprintf("whether the runner (%s) can write %s (%s) was not checked before launch: %s; "+
				"a runner that cannot write it still Errors", id, p.host, p.env, why))
		case !ok:
			refusals = append(refusals, writeRefusal(p, st, id))
		}
	}
	return strings.Join(refusals, "; "), warnings
}

// dirStat is what the check reads of a host directory.
type dirStat struct {
	uid, gid uint32
	perm     uint32
	acl      bool
}

// writableBy applies the DAC rules for creating a file in a directory (write
// and search on the one class that applies), or says why it cannot.
func (d dirStat) writableBy(id runnerIdentity) (bool, string) {
	if id.uid == 0 {
		return true, ""
	}
	if d.acl {
		return false, "it carries a POSIX ACL, which this check does not evaluate"
	}
	const w = 0o3 // write and search, in one class's bits
	if d.uid == id.uid {
		return d.perm>>6&w == w, ""
	}
	inGroup := id.gid != nil && *id.gid == d.gid
	for _, g := range id.groups {
		inGroup = inGroup || g == d.gid
	}
	if inGroup {
		return d.perm>>3&w == w, ""
	}
	if id.gid == nil && d.perm>>3&w == w && d.perm&w != w {
		return false, fmt.Sprintf("it is writable by group %d, and the runner's primary gid is not known", d.gid)
	}
	return d.perm&w == w, ""
}

func writeRefusal(p writablePath, d dirStat, id runnerIdentity) string {
	owner := strconv.FormatUint(uint64(id.uid), 10)
	if id.gid != nil {
		owner += ":" + strconv.FormatUint(uint64(*id.gid), 10)
	}
	return fmt.Sprintf("%s (%s) is %d:%d %04o; the runner runs as %s and cannot write it, so no container is started for it. "+
		"Give it to the runner: sudo chown %s %s; or grant a group: sudo chgrp <gid> %s && sudo chmod g+rwx %s, "+
		"and add <gid> to spec.runner.supplementalGroups",
		p.host, p.env, d.uid, d.gid, d.perm, id, owner, p.host, p.host, p.host)
}
