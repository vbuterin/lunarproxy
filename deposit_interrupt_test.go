package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A child that exits promptly on the forwarded SIGINT must end the deposit
// flow: the SIGKILL watchdog started by the signal handler must not swallow
// the exit notification the main loop waits on.
func TestRunResumableReturnsAfterInterrupt(t *testing.T) {
	dir := t.TempDir()
	// The script sends lunarproxy the Ctrl-C itself (after a pause, so the
	// handler is installed), then dies on the SIGINT lunarproxy forwards.
	bin := filepath.Join(dir, "zkapi-clientd")
	script := "#!/bin/sh\n/bin/sleep 0.5\nkill -INT $PPID\nexec /bin/sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- runResumable("zkapi", []string{bin}, &Config{}, 0, true) }()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "zkapi exited") {
			t.Fatalf("err = %v, want the child's exit", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runResumable did not return after the child exited on SIGINT")
	}
}
