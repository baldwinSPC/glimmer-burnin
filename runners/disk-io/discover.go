// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bufio"
	"os"
	"regexp"
	"sort"
	"strings"
)

// Discovering the directories to test when DISK_IO_PATH is not set.
//
// The runner never writes to a device. It creates one file inside a directory
// that is already a mounted filesystem, so discovery answers a narrower question
// than "which drives exist": which directories THIS CONTAINER can see that are
// mounted from a local NVMe namespace. That is /proc/self/mountinfo (what the
// pod really has, which on a node is whatever spec.runner.hostPaths exposed)
// joined with /sys/block (which namespaces are real local NVMe). A drive with no
// mounted filesystem in the pod is not tested, and is not touched.
//
// DISK_IO_PATH always wins: an operator who names a directory gets exactly that.

var (
	nvmeNamespace = regexp.MustCompile(`^nvme[0-9]+n[0-9]+$`)
	// nvme0n1 and its partitions nvme0n1p2: the namespace is the part before p.
	nvmeSource = regexp.MustCompile(`^/dev/(nvme[0-9]+n[0-9]+)(p[0-9]+)?$`)
)

// mountDeniedPrefixes are paths a container runtime bind-mounts from the host's
// own filesystem. They can be backed by the node's NVMe and are not scratch
// space: /etc/hosts, the termination log and the service-account volume are
// the kubelet's, not a place to put a gigabyte.
var mountDeniedPrefixes = []string{"/proc", "/sys", "/dev", "/etc", "/run", "/var/run", "/var/lib/kubelet"}

// discoverNVMeDirs returns one writable directory per local NVMe namespace that
// has a read-write filesystem mounted in this container, ordered by namespace.
// isDir is a seam for tests; nothing here opens or creates a file.
func discoverNVMeDirs(mountinfo, sysBlock string, isDir func(string) bool) []string {
	entries, err := os.ReadDir(sysBlock)
	if err != nil {
		return nil
	}
	local := map[string]bool{}
	for _, e := range entries {
		if nvmeNamespace.MatchString(e.Name()) {
			local[e.Name()] = true
		}
	}
	if len(local) == 0 {
		return nil
	}

	f, err := os.Open(mountinfo)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }() // read-only

	byNS := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		mnt, ns, ok := parseMountLine(sc.Text())
		if !ok || !local[ns] || !isDir(mnt) || deniedMount(mnt) {
			continue
		}
		// The shortest path is the most general mount of that namespace, and a
		// stable choice when several are visible.
		if cur, seen := byNS[ns]; !seen || len(mnt) < len(cur) || (len(mnt) == len(cur) && mnt < cur) {
			byNS[ns] = mnt
		}
	}
	var nss []string
	for ns := range byNS {
		nss = append(nss, ns)
	}
	sort.Slice(nss, func(i, j int) bool { return controllerIndexN(nss[i]) < controllerIndexN(nss[j]) })
	var dirs []string
	for _, ns := range nss {
		dirs = append(dirs, byNS[ns])
	}
	return dirs
}

// controllerIndexN orders nvme2n1 before nvme10n1.
func controllerIndexN(ns string) int {
	ctrl := ns[:strings.LastIndex(ns, "n")]
	return controllerIndex(ctrl)*1000 + nsIndex(ns)
}

func nsIndex(ns string) int {
	i := strings.LastIndex(ns, "n")
	n := 0
	for _, c := range ns[i+1:] {
		n = n*10 + int(c-'0')
	}
	return n
}

// parseMountLine extracts the mount point and NVMe namespace from one
// mountinfo line, for a read-write mount whose source is an NVMe device.
//
// Format: id parent major:minor root mountpoint options [optional...] - fstype source superopts
func parseMountLine(line string) (mountPoint, namespace string, ok bool) {
	fields := strings.Fields(line)
	sep := -1
	for i, f := range fields {
		if f == "-" {
			sep = i
			break
		}
	}
	if sep < 6 || len(fields) < sep+3 {
		return "", "", false
	}
	if !hasOption(fields[5], "rw") {
		return "", "", false
	}
	m := nvmeSource.FindStringSubmatch(fields[sep+2])
	if m == nil {
		return "", "", false
	}
	return unescapeMount(fields[4]), m[1], true
}

func hasOption(opts, want string) bool {
	for _, o := range strings.Split(opts, ",") {
		if o == want {
			return true
		}
	}
	return false
}

// unescapeMount decodes the octal escapes mountinfo uses for space, tab, newline
// and backslash.
func unescapeMount(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func deniedMount(p string) bool {
	for _, d := range mountDeniedPrefixes {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}
