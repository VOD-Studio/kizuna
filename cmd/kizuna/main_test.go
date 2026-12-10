package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version"} {
		var out, errOut bytes.Buffer
		if code := run([]string{arg}, &out, &errOut); code != 0 {
			t.Fatalf("run(%q) exit = %d, stderr = %q", arg, code, errOut.String())
		}
		if strings.TrimSpace(out.String()) == "" {
			t.Fatalf("run(%q) printed no version", arg)
		}
	}
}

func TestRunUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(nil, &out, &errOut); code != 2 {
		t.Fatalf("run() exit = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "用法") {
		t.Fatalf("stderr = %q, want usage", errOut.String())
	}
}
