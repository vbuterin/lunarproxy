package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// statusOutput runs cmdStatus against the config at path and returns what it
// printed.
func statusOutput(t *testing.T, path string) string {
	t.Helper()
	t.Setenv("LUNARPROXY_CONFIG", path)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	runErr := cmdStatus(nil)
	os.Stdout = stdout
	w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatalf("cmdStatus: %v", runErr)
	}
	return string(out)
}

func TestStatusWithoutConfig(t *testing.T) {
	out := statusOutput(t, filepath.Join(t.TempDir(), "config.json"))
	for _, want := range []string{
		"no active configuration; run lunarproxy start in a terminal to set it up\n",
		"transport: (not set)\n",
		"(profile (not set), zkapi)",
		"lunarproxy: 127.0.0.1:8790 reachable=",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}
}

func TestStatusPartialConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := (&Config{ZKAPIMode: "none"}).save(path); err != nil {
		t.Fatal(err)
	}
	out := statusOutput(t, path)
	for _, want := range []string{
		"transport is not set; run lunarproxy start in a terminal to set it up\n",
		"transport: (not set)\n",
		"direct API: (not set)\n",
		"lunarproxy: 127.0.0.1:8790 reachable=",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}
}

func TestStatusCompleteConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := &Config{
		Listen:       "127.0.0.1:1",
		Transport:    "direct",
		ZKAPIMode:    "none",
		DirectAPIURL: "http://127.0.0.1:9999",
	}
	if err := cfg.save(path); err != nil {
		t.Fatal(err)
	}
	out := statusOutput(t, path)
	if strings.Contains(out, "run lunarproxy start") || strings.Contains(out, "(not set)") {
		t.Errorf("complete config reported as unset:\n%s", out)
	}
	if !strings.Contains(out, "lunarproxy: 127.0.0.1:1 reachable=false\n") {
		t.Errorf("status ignored the saved listen address:\n%s", out)
	}
}
