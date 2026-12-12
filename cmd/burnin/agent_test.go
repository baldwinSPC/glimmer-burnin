package main

import (
	"strings"
	"testing"
)

func TestAgentRefusesArguments(t *testing.T) {
	err := runAgent([]string{"--socket=/nonexistent/a.sock", "stray"})
	if err == nil || !strings.Contains(err.Error(), "no arguments") {
		t.Fatalf("runAgent with a positional argument = %v, want a refusal before anything starts", err)
	}
}
