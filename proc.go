package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// tcpReachable reports whether a host:port accepts a TCP connection.
func tcpReachable(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 1500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// childEnv builds the environment for child daemons: the current environment
// plus optional KEY=VALUE lines from the configured env file. Values are never
// printed or logged.
func childEnv(envFile string) ([]string, error) {
	env := os.Environ()
	if envFile == "" {
		return env, nil
	}
	raw, err := os.ReadFile(envFile)
	if err != nil {
		return nil, fmt.Errorf("read env file: %w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, errors.New("env file: line without '='")
		}
		env = append(env, key+"="+value)
	}
	return env, nil
}

// zkapiEnv builds the environment for zkapi-clientd children: the ambient
// environment, the env file, plus the configured sepolia testnet password as
// OA_ZKAPI_TESTNET_PASSWORD — the daemon's highest-precedence source, so the
// password is set once in lunarproxy's config and never prompted for.
func (c *Config) zkapiEnv() ([]string, error) {
	env, err := childEnv(c.EnvFile)
	if err != nil {
		return nil, err
	}
	if c.TestnetPassword != "" {
		env = envOverride(env, "OA_ZKAPI_TESTNET_PASSWORD", c.TestnetPassword)
	}
	return env, nil
}

// envOverride strips any existing KEY= entries from env and appends KEY=VALUE,
// so the value wins over both the ambient environment and the env file.
func envOverride(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+value)
}

// supervisedChild runs a daemon child in its own process group and streams
// every output line to lunarproxy's stdout and to the Lines channel (closed
// once both output streams are drained). Done receives cmd.Wait's result as
// soon as the child process exits — even while output still streams, because
// a managed grandchild (e.g. the wallet companion) can inherit the write ends
// and hold them open for a long time.
type supervisedChild struct {
	name    string
	cmd     *exec.Cmd
	Lines   chan string
	Done    chan error    // one-shot exit notification (one consumer)
	doneCh  chan struct{} // closed on exit (any number of waiters)
	pidfile string
	pgid    int
	mu      sync.Mutex
	exitErr error
	killed  bool
	tail    *lineTail // recent output, for crash context in the supervisor
}

// lineTail keeps the most recent n lines of a child's output — fed straight
// from the scanner, so it works even when nobody drains the Lines channel.
type lineTail struct {
	mu    sync.Mutex
	lines []string
	n     int
}

func newLineTail(n int) *lineTail { return &lineTail{n: n} }

func (lt *lineTail) add(line string) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	lt.lines = append(lt.lines, line)
	if len(lt.lines) > lt.n {
		lt.lines = lt.lines[len(lt.lines)-lt.n:]
	}
}

func (lt *lineTail) snapshot() []string {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return append([]string(nil), lt.lines...)
}

func startChild(name string, argv []string, env []string, cwd string) (*supervisedChild, error) {
	return startChildWithPIDFile(name, argv, env, cwd, "")
}

// startChildWithPIDFile starts a child in its own process group, records its
// identity for stale-process reaping, and arranges for the kernel to kill it
// if lunarproxy dies without cleanup.
func startChildWithPIDFile(name string, argv []string, env []string, cwd, pidfile string) (*supervisedChild, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	setParentDeathSignal(cmd)
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pgid := cmd.Process.Pid
	if pidfile != "" {
		if err := writeChildPIDFile(pidfile, cmd.Process.Pid, pgid, argv[0]); err != nil {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			return nil, fmt.Errorf("record %s pidfile: %w", name, err)
		}
	}
	// The child holds its own copies of the write ends; drop ours so the
	// readers see EOF when the child exits.
	_ = stdoutW.Close()
	_ = stderrW.Close()

	child := &supervisedChild{
		name: name, cmd: cmd, Lines: make(chan string, 128), Done: make(chan error, 1),
		doneCh: make(chan struct{}), pidfile: pidfile, pgid: pgid, tail: newLineTail(6),
	}
	go func() {
		var wg sync.WaitGroup
		wg.Add(2)
		for _, r := range []io.Reader{stdoutR, stderrR} {
			go func(r io.Reader) {
				defer wg.Done()
				scanner := bufio.NewScanner(r)
				scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
				for scanner.Scan() {
					line := scanner.Text()
					child.tail.add(line)
					if verbose {
						fmt.Println(line)
					}
					select {
					case child.Lines <- line:
					default:
					}
				}
			}(r)
		}
		wg.Wait()
		close(child.Lines)
	}()
	// Wait independently of the output drain: the exit must surface even if a
	// grandchild keeps the pipes open. cmd.Wait cannot race the scanners —
	// these are our own os.Pipe pairs, which Wait never closes.
	go func() {
		err := cmd.Wait()
		child.mu.Lock()
		child.exitErr = err
		child.mu.Unlock()
		close(child.doneCh)
		child.Done <- err
	}()
	return child, nil
}

// wait blocks until the child exits and returns its exit status.
func (c *supervisedChild) wait() error {
	<-c.doneCh
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exitErr
}

// exited reports whether the child has already exited.
func (c *supervisedChild) exited() bool {
	select {
	case <-c.doneCh:
		return true
	default:
		return false
	}
}

// cleanup kills any surviving process-group members (for example a wallet
// companion orphaned by a crashing daemon) and removes the pidfile. The
// child itself has normally already exited when this runs.
func (c *supervisedChild) cleanup() {
	if c == nil {
		return
	}
	if c.pgid > 1 {
		_ = syscall.Kill(-c.pgid, syscall.SIGKILL)
	}
	removeChildPIDFile(c.pidfile)
}

// tailNote renders the last few captured child lines as error context when a
// child fails. In verbose mode the lines were already echoed live, so nothing
// is added; the scanner state machine keeps working either way because it
// reads the Lines channel, not this echo.
func tailNote(lines []string) string {
	if verbose || len(lines) == 0 {
		return ""
	}
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	return "\n  last output:\n    " + strings.Join(lines, "\n    ")
}

// splitLines splits captured command output into non-empty lines.
func splitLines(s string) []string {
	s = strings.TrimRight(s, "\r\n")
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// signal sends sig to the child's whole process group.
func (c *supervisedChild) signal(sig syscall.Signal) {
	if c.cmd.Process == nil {
		return
	}
	c.mu.Lock()
	if sig == syscall.SIGKILL {
		if c.killed {
			c.mu.Unlock()
			return
		}
		c.killed = true
	}
	c.mu.Unlock()
	_ = syscall.Kill(-c.cmd.Process.Pid, sig)
}

// installSignalHandler forwards the first SIGINT/SIGTERM to onSignal.
func installSignalHandler(onSignal func(syscall.Signal)) {
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig, ok := <-sigs
		if !ok {
			return
		}
		// Restore default dispositions so a SECOND Ctrl-C or SIGTERM kills
		// lunarproxy immediately, even if graceful shutdown wedges on a
		// child that ignores the forwarded signal.
		signal.Stop(sigs)
		signal.Reset(syscall.SIGINT, syscall.SIGTERM)
		if s, isSignal := sig.(syscall.Signal); isSignal {
			onSignal(s)
		}
	}()
}

// The shutdown registry lets one signal handler stop every live child at any
// phase — including during startup, before the supervision loop runs. Children
// live in their own process groups, so a terminal Ctrl-C reaches only
// lunarproxy; without forwarding, the proxy and daemon would be orphaned.
var (
	shutdownMu   sync.Mutex
	shutdownRan  bool
	liveChildren = map[*supervisedChild]struct{}{}
	liveAPIStop  func()
)

func registerChild(c *supervisedChild) {
	if c == nil {
		return
	}
	shutdownMu.Lock()
	liveChildren[c] = struct{}{}
	shutdownMu.Unlock()
}

func unregisterChild(c *supervisedChild) {
	if c == nil {
		return
	}
	shutdownMu.Lock()
	delete(liveChildren, c)
	shutdownMu.Unlock()
}

func registerAPIStop(f func()) {
	shutdownMu.Lock()
	liveAPIStop = f
	shutdownMu.Unlock()
}

// handleShutdownSignal stops the API, then every live child (SIGINT, then a
// group SIGKILL after a bounded grace), then exits. Safe against double-fire.
func handleShutdownSignal(sig syscall.Signal) {
	shutdownMu.Lock()
	if shutdownRan {
		shutdownMu.Unlock()
		return
	}
	shutdownRan = true
	children := make([]*supervisedChild, 0, len(liveChildren))
	for c := range liveChildren {
		children = append(children, c)
	}
	apiStop := liveAPIStop
	shutdownMu.Unlock()
	fmt.Printf("\nlunarproxy: shutting down (%v)…\n", sig)
	if apiStop != nil {
		apiStop()
	}
	stopAll(children...)
	os.Exit(0)
}

// stdinIsTTY reports whether lunarproxy's own stdin is a real terminal
// (TCGETS succeeds), i.e. whether an interactive child flow (password
// prompts) can work. A character device alone is not enough — /dev/null
// would pass that check.
func stdinIsTTY() bool {
	var termios [64]byte
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, os.Stdin.Fd(),
		syscall.TIOCGETA, uintptr(unsafe.Pointer(&termios[0])), 0, 0, 0)
	return errno == 0
}

// waitForPort polls a TCP address until it accepts, or the deadline passes.
func waitForPort(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if tcpReachable(addr) {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("%s did not open within %s", addr, timeout)
}
