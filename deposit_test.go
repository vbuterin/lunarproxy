package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeScript writes an executable shell script standing in for a backend
// binary.
func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// freePort returns a local port nothing listens on, so depositZKAPI does not
// mistake a stray daemon for a funded profile.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// depositTestConfig saves a scratch config with a fake shadenet that marks
// that it ran and reports an existing stake.
func depositTestConfig(t *testing.T, cfg Config) (marker string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(dir, "config.json"))
	t.Setenv("PATH", "") // neither backend is installed
	depositInterrupted.Store(false)
	t.Cleanup(func() { depositInterrupted.Store(false) })

	snDir := filepath.Join(dir, "shadenet-state")
	if err := os.MkdirAll(snDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snDir, "identity.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker = filepath.Join(dir, "shadenet-ran")
	cfg.ShadenetDir = snDir
	cfg.ShadenetBin = writeScript(t, dir, "shadenet", ": > "+marker+"\necho 'member is already staked'\n")
	cfg.ZKAPIPort = freePort(t)
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return marker
}

func TestDepositAllContinuesPastMissingBackend(t *testing.T) {
	marker := depositTestConfig(t, Config{})
	err := cmdDeposit([]string{"all"})
	if err == nil {
		t.Fatal("deposit all succeeded without zkapi-clientd")
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("shadenet step did not run after zkapi failed: %v", statErr)
	}
	if !strings.Contains(err.Error(), "zkapi failed, shadenet done") {
		t.Fatalf("summary = %q, want it to name the failed and finished backends", err)
	}
}

func TestDepositAllStopsOnInterrupt(t *testing.T) {
	dir := t.TempDir()
	// A zkapi daemon that is interrupted by the user mid-flow: the script
	// sends lunarproxy the Ctrl-C itself (after a pause, so the handler is
	// installed). It ignores the forwarded SIGINT, like a child wedged in a
	// prompt, so lunarproxy's SIGKILL escalation is what ends it.
	zkapi := writeScript(t, dir, "zkapi-clientd", "trap '' INT\n/bin/sleep 0.5\nkill -INT $PPID\nexec /bin/sleep 30\n")
	marker := depositTestConfig(t, Config{ZKAPIBin: zkapi, ZKAPIConfigDir: dir})
	err := cmdDeposit([]string{"all"})
	if err == nil {
		t.Fatal("interrupted deposit all reported success")
	}
	if !depositInterrupted.Load() {
		t.Fatal("interrupt was not recorded")
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("shadenet step ran after a Ctrl-C: %v", statErr)
	}
}
