package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

// redirectedConsole captures what the stage functions print when stdout is
// not a terminal (a log file, journald, a pipe).
func redirectedConsole(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdout, oldTTY := os.Stdout, console.tty
	os.Stdout, console.tty = w, false
	console.live, console.text, console.printed = false, "", ""
	defer func() { os.Stdout, console.tty = oldStdout, oldTTY }()
	run()
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

// The README promises that redirected output shows the first and the final
// value of the live response counter. The final one was dropped whenever the
// counter had moved in between, which is every streamed reply: logs showed
// "Received response: [12 chars]" for a 28-character answer.
func TestRedirectedConsolePrintsFirstAndFinalCount(t *testing.T) {
	got := redirectedConsole(t, func() {
		liveLine("Received response: [12 chars]")
		liveLine("Received response: [20 chars]")
		liveLine("Received response: [28 chars]")
		doneLine("Received response: [28 chars]")
	})
	want := "Received response: [12 chars]\nReceived response: [28 chars]\n"
	if got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
}

func TestRedirectedConsolePrintsAnUnchangedCountOnce(t *testing.T) {
	got := redirectedConsole(t, func() {
		liveLine("Received response: [25 chars]")
		doneLine("Received response: [25 chars]")
	})
	if want := "Received response: [25 chars]\n"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
}

// A stage line that interrupts a counter must not leave a blank line behind
// in a log: the counter's line was already ended when it was printed.
func TestRedirectedConsoleNoBlankLineOnInterrupt(t *testing.T) {
	got := redirectedConsole(t, func() {
		liveLine("Received response: [6 chars]")
		say(`Request received: "next". Sending to remote model`)
	})
	if strings.Contains(got, "\n\n") {
		t.Errorf("blank line in redirected output: %q", got)
	}
}
