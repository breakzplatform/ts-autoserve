package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The version a release stamps in with -ldflags is what both spellings print.
func TestVersionFromLdflags(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "ts-autoserve")
	build := exec.Command("go", "build", "-ldflags", "-X main.version=v9.8.7", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"version"}, {"-version"}} {
		out, err := exec.Command(bin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "ts-autoserve v9.8.7" {
			t.Errorf("%v printed %q, want ts-autoserve v9.8.7", args, got)
		}
	}
}
