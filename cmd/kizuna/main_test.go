package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/VOD-Studio/kizuna/conformance"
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

func TestRunConformanceList(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"conformance", "--list"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("conformance --list exit = %d, stderr = %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "outbox.monotonic_cursor") || !strings.Contains(out.String(), "shadow_users.cannot_login") {
		t.Fatalf("unexpected --list output:\n%s", out.String())
	}
}

func TestRunConformanceRefSiteTextAndJSONFile(t *testing.T) {
	jsonPath := filepath.Join(t.TempDir(), "report.json")
	var out, errOut bytes.Buffer
	code := run([]string{
		"conformance",
		"--refsite",
		"--format", "text",
		"--json-out", jsonPath,
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("conformance --refsite exit = %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "Summary: PASS") {
		t.Fatalf("stdout missing PASS summary:\n%s", out.String())
	}

	raw, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("read json-out: %v", err)
	}
	var report conformance.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode json-out: %v", err)
	}
	if !report.Passed() || report.Summary.Passed != len(conformance.DefaultCases()) {
		t.Fatalf("unexpected JSON report summary: %+v", report.Summary)
	}
}

func TestRunConformanceJSONStdoutAndGroupFilter(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{
		"conformance",
		"--refsite",
		"--groups", "auth,capabilities",
		"--format", "json",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("conformance json exit = %d, stderr = %q", code, errOut.String())
	}
	var report conformance.Report
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode stdout json: %v\nraw:\n%s", err, out.String())
	}
	if report.Summary.Total != 3 || !report.Passed() {
		t.Fatalf("unexpected filtered report summary: %+v", report.Summary)
	}
}

func TestRunConformanceRequiresTargetOrRefSite(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"conformance"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("conformance without target exit = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "--target") {
		t.Fatalf("stderr = %q, want --target hint", errOut.String())
	}
}

func TestKeysLifecycleCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	runOK := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 0 {
			t.Fatalf("run(%v) exit = %d, stderr = %q", args, code, errOut.String())
		}
		return out.String()
	}
	runOK("keys", "init", "--file", path)
	var out, errOut bytes.Buffer
	if code := run([]string{"keys", "init", "--file", path}, &out, &errOut); code != 1 {
		t.Fatalf("second init exit = %d, want 1", code)
	}
	prepared := runOK("keys", "prepare", "--file", path)
	fields := strings.Fields(strings.SplitN(prepared, "\n", 2)[0])
	newKID := fields[len(fields)-1]
	listed := runOK("keys", "list", "--file", path)
	if strings.Count(listed, "\n") != 2 || !strings.Contains(listed, newKID+" ") || !strings.Contains(listed, "verify_only") {
		t.Fatalf("list after prepare:\n%s", listed)
	}
	runOK("keys", "activate", "--file", path, newKID)
	if code := run([]string{"keys", "retire", "--file", path, newKID}, &out, &errOut); code != 1 {
		t.Fatalf("retiring the active key exit = %d, want 1", code)
	}
	if code := run([]string{"keys", "rotate", "--file", path}, &out, &errOut); code != 2 {
		t.Fatalf("unknown keys subcommand exit = %d, want 2", code)
	}
	if code := run([]string{"room", "delete"}, &out, &errOut); code != 2 {
		t.Fatalf("unknown room subcommand exit = %d, want 2", code)
	}
}

func TestAdminSubcommandValidation(t *testing.T) {
	for _, args := range [][]string{
		{"peers"},
		{"peers", "unknown"},
		{"blocks"},
		{"blocks", "unknown"},
		{"dead-letters"},
		{"dead-letters", "unknown"},
		{"profiles"},
		{"profiles", "unknown"},
		{"room", "unknown"},
	} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 {
			t.Errorf("run(%v) exit = %d, want 2", args, code)
		}
	}
}
