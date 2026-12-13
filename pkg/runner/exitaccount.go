package runner

import "fmt"

// ContractExitCode reports whether code is one the runner contract defines: 0
// pass, 1 fail, 2 not applicable, 3 the runner's own error. Any other code was
// not chosen by the runner, so it delivered no verdict whatever it printed.
func ContractExitCode(code int) bool { return code >= 0 && code <= 3 }

// SignalFromExit is the signal a container's main process died of, read from
// the shell convention every container runtime and the kubelet follow: exit
// 128+N for signal N. ok is false for any code outside 129-192.
func SignalFromExit(code int) (signal int, ok bool) {
	if code > 128 && code <= 128+64 {
		return code - 128, true
	}
	return 0, false
}

// linuxSignals names the signals by their Linux numbers. A runner always runs
// in a Linux container, whatever OS the dispatcher runs on, so this is a fixed
// table rather than the host's syscall package, whose numbers differ on darwin.
var linuxSignals = map[int]string{
	1: "SIGHUP", 2: "SIGINT", 3: "SIGQUIT", 4: "SIGILL", 5: "SIGTRAP", 6: "SIGABRT",
	7: "SIGBUS", 8: "SIGFPE", 9: "SIGKILL", 10: "SIGUSR1", 11: "SIGSEGV", 12: "SIGUSR2",
	13: "SIGPIPE", 14: "SIGALRM", 15: "SIGTERM", 16: "SIGSTKFLT", 17: "SIGCHLD",
	18: "SIGCONT", 19: "SIGSTOP", 20: "SIGTSTP", 21: "SIGTTIN", 22: "SIGTTOU",
	23: "SIGURG", 24: "SIGXCPU", 25: "SIGXFSZ", 26: "SIGVTALRM", 27: "SIGPROF",
	28: "SIGWINCH", 29: "SIGIO", 30: "SIGPWR", 31: "SIGSYS",
}

// SIGKILL is the only signal an out-of-memory kill delivers.
const SIGKILL = 9

// ExitAccount describes an exit code the runner contract does not define, in
// one wording for both dispatchers: "killed by signal 9 (SIGKILL, exit 137)"
// for 128+N, and the raw code otherwise. It is "" for a contract code, which is
// the runner's own verdict and needs no account.
func ExitAccount(code int) string {
	if ContractExitCode(code) {
		return ""
	}
	if sig, ok := SignalFromExit(code); ok {
		if name, known := linuxSignals[sig]; known {
			return fmt.Sprintf("killed by signal %d (%s, exit %d)", sig, name, code)
		}
		return fmt.Sprintf("killed by signal %d (exit %d)", sig, code)
	}
	return fmt.Sprintf("exited %d, which is not a runner-contract code", code)
}

// OOMState is what the container runtime said about an out-of-memory kill.
type OOMState int

const (
	// OOMUnknown: the runtime could not be asked, or did not answer.
	OOMUnknown OOMState = iota
	// OOMNotKilled: the runtime says the container was not OOM-killed.
	OOMNotKilled
	// OOMKilled: the runtime says the container was OOM-killed.
	OOMKilled
)

// OOMAccount is the out-of-memory clause that follows ExitAccount, or "" when
// there is nothing to add. Only a SIGKILL can be an OOM kill, so only then is
// an unknown state worth saying; limit is the container's memory limit, ""
// when it had none or it is not known.
func OOMAccount(code int, state OOMState, limit string) string {
	switch {
	case state == OOMKilled && limit != "":
		return fmt.Sprintf("out of memory (OOMKilled; memory limit %s)", limit)
	case state == OOMKilled:
		return "out of memory (OOMKilled)"
	case state == OOMUnknown && code == 128+SIGKILL:
		return "OOM state unknown"
	}
	return ""
}
