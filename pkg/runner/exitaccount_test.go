package runner

import "testing"

func TestExitAccount(t *testing.T) {
	for code, want := range map[int]string{
		0:   "",
		1:   "",
		2:   "",
		3:   "",
		137: "killed by signal 9 (SIGKILL, exit 137)",
		143: "killed by signal 15 (SIGTERM, exit 143)",
		139: "killed by signal 11 (SIGSEGV, exit 139)",
		168: "killed by signal 40 (exit 168)",
		128: "exited 128, which is not a runner-contract code",
		226: "exited 226, which is not a runner-contract code",
		-1:  "exited -1, which is not a runner-contract code",
	} {
		if got := ExitAccount(code); got != want {
			t.Errorf("ExitAccount(%d) = %q, want %q", code, got, want)
		}
	}
}

func TestOOMAccount(t *testing.T) {
	cases := []struct {
		code  int
		state OOMState
		limit string
		want  string
	}{
		{137, OOMKilled, "", "out of memory (OOMKilled)"},
		{137, OOMKilled, "4Gi", "out of memory (OOMKilled; memory limit 4Gi)"},
		{137, OOMUnknown, "", "OOM state unknown"},
		{137, OOMNotKilled, "", ""},
		// Only a SIGKILL can be an OOM kill, so an unknown state elsewhere is
		// not worth a word.
		{143, OOMUnknown, "", ""},
	}
	for _, c := range cases {
		if got := OOMAccount(c.code, c.state, c.limit); got != c.want {
			t.Errorf("OOMAccount(%d, %v, %q) = %q, want %q", c.code, c.state, c.limit, got, c.want)
		}
	}
}
