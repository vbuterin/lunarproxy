package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// linuxOnly skips tests of process identity, which lunarproxy reads from
// /proc. Elsewhere processIdentity and processArgs report nothing, stale
// pidfiles are dropped without signaling, and orphans are not reaped by
// command line.
func linuxOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("process identity is read from /proc, which only Linux has")
	}
}

func TestChildPIDFileReapsOrphan(t *testing.T) {
	linuxOnly(t)
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	pidfile := childPIDPath("test-sleep", "127.0.0.1:1")
	child, err := startChildWithPIDFile("sleep", []string{sleep, "30"}, os.Environ(), "", pidfile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pidfile); err != nil {
		t.Fatalf("pidfile not written: %v", err)
	}
	if err := reapChildPIDFile(pidfile, sleep); err != nil {
		t.Fatal(err)
	}
	if err := child.wait(); err == nil {
		t.Fatal("reaped child exited successfully, want signal")
	}
	if _, err := os.Stat(pidfile); !os.IsNotExist(err) {
		t.Fatalf("pidfile survived reap: %v", err)
	}
}

func TestChildPIDFileDoesNotKillReusedPID(t *testing.T) {
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	pidfile := childPIDPath("test-reuse", "127.0.0.1:1")
	// Record our own PID with an unrelated executable. Reaping must remove
	// the stale record without signaling this process.
	if err := writeChildPIDFile(pidfile, os.Getpid(), os.Getpid(), "/bin/false"); err != nil {
		t.Fatal(err)
	}
	if err := reapChildPIDFile(pidfile, "/bin/false"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pidfile); !os.IsNotExist(err) {
		t.Fatalf("pidfile survived: %v", err)
	}
}

func waitArgs(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if args, ok := processArgs(pid); ok && len(args) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("child command line did not appear")
}

func TestReapMatchingProcesses(t *testing.T) {
	linuxOnly(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	cmd := exec.Command(sleep, "37")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitArgs(t, cmd.Process.Pid)
	if err := reapMatchingProcesses(sleep, "37"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("matching child was not terminated")
	}
}

func TestReapMatchingLeavesOtherArgs(t *testing.T) {
	linuxOnly(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	cmd := exec.Command(sleep, "38")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitArgs(t, cmd.Process.Pid)
	if err := reapMatchingProcesses(sleep, "39"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := processIdentity(cmd.Process.Pid); !ok {
		t.Fatal("non-matching child was terminated")
	}
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
}

func TestInstanceLockIsExclusive(t *testing.T) {
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	cfg := &Config{Listen: "127.0.0.1:18790"}
	first, err := acquireInstanceLock(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := acquireInstanceLock(cfg)
	if err == nil {
		second.Close()
		t.Fatal("second instance lock succeeded")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := acquireInstanceLock(cfg)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	third.Close()
}

func TestRestartDelayCaps(t *testing.T) {
	if restartDelay(1) != time.Second || restartDelay(2) != 2*time.Second {
		t.Fatalf("unexpected backoff: %v %v", restartDelay(1), restartDelay(2))
	}
	if restartDelay(99) != 30*time.Second {
		t.Fatalf("backoff did not cap: %v", restartDelay(99))
	}
}
