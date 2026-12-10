package buildinfo

import "testing"

func TestVersionPrefersInjectedValue(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })

	version = "0.1.0"
	if got := Version(); got != "0.1.0" {
		t.Fatalf("Version() = %q, want %q", got, "0.1.0")
	}
}

func TestVersionFallsBackWhenNotInjected(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })

	version = ""
	if got := Version(); got == "" {
		t.Fatal("Version() returned empty string")
	}
}
