package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

func cmdDeposit(args []string) error {
	cfg, _, err := loadConfig()
	if err != nil {
		return err
	}
	target := "all"
	if len(args) > 1 {
		return errors.New("usage: lunarproxy deposit [zkapi|shadenet|all]")
	}
	if len(args) == 1 {
		target = args[0]
	}
	switch target {
	case "zkapi":
		return depositZKAPI(cfg)
	case "shadenet":
		return depositShadenet(cfg)
	case "all":
		return depositAll(cfg)
	default:
		return fmt.Errorf("unknown deposit target %q (zkapi, shadenet or all)", target)
	}
}

// depositInterrupted records a Ctrl-C or SIGTERM forwarded to a deposit
// child, so `deposit all` pauses there instead of moving on.
var depositInterrupted atomic.Bool

// depositSteps is the order `deposit all` runs the backends in.
var depositSteps = []struct {
	name string
	run  func(*Config) error
}{
	{"zkapi", depositZKAPI},
	{"shadenet", depositShadenet},
}

// depositAll runs every backend's flow. They are independent (each funds its
// own address), so a failure in one, such as a backend that is not installed
// yet, does not skip the other. An interrupt stops everything, like a single
// flow.
func depositAll(cfg *Config) error {
	var results []string
	failed := false
	for i, step := range depositSteps {
		if i > 0 {
			fmt.Println()
		}
		err := step.run(cfg)
		if depositInterrupted.Load() {
			return err
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "lunarproxy: %s: %v\n", step.name, err)
			results = append(results, step.name+" failed")
			failed = true
			continue
		}
		results = append(results, step.name+" done")
	}
	if failed {
		return fmt.Errorf("deposit all: %s; fix the errors above and rerun (both flows resume)", strings.Join(results, ", "))
	}
	return nil
}

// errSetupNeeded wraps a child exit whose output says the profile needs the
// daemon's interactive `config --setup` flow (password prompts, wallet
// creation). lunarproxy runs that flow itself and then retries.
var errSetupNeeded = errors.New("the zkapi profile needs interactive setup")

// setupMarker is the phrase the zkapi daemon prints when it refuses to run
// for lack of setup ("Run zkapi-clientd config --setup …").
const setupMarker = "config --setup"

// drainLines prints and scans whatever is still buffered on a finished
// child's Lines channel, allowing the scanner a moment to flush the tail
// that arrived between the child's exit and the Done notification.
func drainLines(name string, child *supervisedChild, info *DepositInfo, ready *bool) {
	if child.Lines == nil {
		return
	}
	deadline := time.After(700 * time.Millisecond)
	for {
		select {
		case line, ok := <-child.Lines:
			if !ok {
				child.Lines = nil
				return
			}
			if _, update := scanFundingLine(line, info, ready); update {
				printDepositBanner(name, *info)
			}
		case <-deadline:
			return
		}
	}
}

// runResumable starts a child, streams its output, scans for deposit banners
// and forwards SIGINT/SIGTERM to the child. It returns nil when the deposit
// completed. A timeout of 0 means wait indefinitely (on-chain deposits).
// With stopOnReady the child is stopped as soon as readiness is reported
// (zkapi serve keeps running otherwise); without it the child is expected to
// exit on its own (shadenet register-member does).
func runResumable(name string, argv []string, cfg *Config, timeout time.Duration, stopOnReady bool) error {
	env, err := childEnv(cfg.EnvFile)
	if err != nil {
		return err
	}
	// Only zkapi-clientd children need the sepolia password; the shadenet
	// binary ignores the variable.
	if name == "zkapi" && cfg.TestnetPassword != "" {
		env = envOverride(env, "OA_ZKAPI_TESTNET_PASSWORD", cfg.TestnetPassword)
	}
	child, err := startChild(name, argv, env, "")
	if err != nil {
		return err
	}
	defer child.cleanup()
	installSignalHandler(func(sig syscall.Signal) {
		depositInterrupted.Store(true)
		fmt.Printf("\nlunarproxy: stopping %s (%v)…\n", name, sig)
		child.signal(syscall.SIGINT)
		// A child wedged in an interactive prompt can ignore SIGINT; force-kill
		// the group so the flow always terminates.
		go func() {
			select {
			case <-child.Done:
			case <-time.After(5 * time.Second):
				child.signal(syscall.SIGKILL)
			}
		}()
	})

	info := &DepositInfo{}
	ready := false
	var tail []string // last lines, inspected when the child exits
	var deadline <-chan time.Time
	if timeout > 0 {
		deadline = time.After(timeout)
	}
	for {
		select {
		case line, ok := <-child.Lines:
			if !ok {
				child.Lines = nil
				continue
			}
			tail = append(tail, line)
			if len(tail) > 12 {
				tail = tail[1:]
			}
			if _, update := scanFundingLine(line, info, &ready); update {
				printDepositBanner(name, *info)
			}
			if ready && stopOnReady {
				fmt.Printf("lunarproxy: %s reports the deposit as done; stopping it.\n", name)
				child.signal(syscall.SIGINT)
				select {
				case <-child.Done:
				case <-time.After(15 * time.Second):
					child.signal(syscall.SIGKILL)
					<-child.Done
				}
				return nil
			}
		case err := <-child.Done:
			drainLines(name, child, info, &ready)
			if err != nil && !ready {
				for _, line := range tail {
					if strings.Contains(line, setupMarker) {
						return fmt.Errorf("%w (%s exited: %v)%s", errSetupNeeded, name, err, tailNote(tail))
					}
				}
				return fmt.Errorf("%s exited: %w%s (the flow is resumable; rerun the same command)", name, err, tailNote(tail))
			}
			if !ready {
				fmt.Printf("lunarproxy: %s finished without an explicit readiness report; if this was unexpected, rerun the same command (it resumes).\n", name)
			}
			return nil
		case <-deadline:
			child.signal(syscall.SIGKILL)
			return fmt.Errorf("%s timed out after %s (resumable; rerun the same command)", name, timeout)
		}
	}
}

func depositZKAPI(cfg *Config) error {
	fmt.Println("== lunarproxy deposit: zkAPI (private balance) ==")
	bin, err := cfg.zkapiBinary()
	if err != nil {
		return err
	}
	if cfg.ZKAPIConfigDir == "" {
		return errors.New("no zkapi profile configured; run lunarproxy config --zkapi-config-dir DIR (lunarproxy deposit zkapi then runs the interactive setup)")
	}
	if tcpReachable(fmt.Sprintf("127.0.0.1:%d", cfg.zkapiPort())) {
		fmt.Println("  a zkapi daemon is already running; treating the profile as funded (nothing to deposit).")
		return nil
	}
	argv := []string{bin, "--config-dir", cfg.ZKAPIConfigDir, "serve"}
	env, err := cfg.zkapiEnv()
	if err != nil {
		return err
	}
	fmt.Printf("  starting %s serve (Ctrl-C pauses; the flow is resumable)\n", filepath.Base(bin))
	// No deadline: waiting for on-chain funds can legitimately take hours.
	// zkapi serve keeps running once funded, so stop it at readiness. If the
	// profile has never been set up (password prompts, wallet creation), run
	// the daemon's interactive setup flow and retry.
	err = runResumable("zkapi", argv, cfg, 0, true)
	if errors.Is(err, errSetupNeeded) {
		fmt.Println("  the profile needs interactive setup; running it (answer the prompts; resumable)")
		if err := runInteractive(bin, []string{"--config-dir", cfg.ZKAPIConfigDir, "config", "--setup"}, env); err != nil {
			return fmt.Errorf("zkapi setup exited: %w", err)
		}
		fmt.Printf("  setup done; resuming %s serve\n", filepath.Base(bin))
		err = runResumable("zkapi", argv, cfg, 0, true)
	}
	if err != nil {
		return err
	}
	fmt.Println("== zkAPI deposit complete: the private note is open and funded. Run lunarproxy start to serve. ==")
	return nil
}

func depositShadenet(cfg *Config) error {
	fmt.Println("== lunarproxy deposit: ShadeNet (membership stake) ==")
	bin, err := cfg.shadenetBinary()
	if err != nil {
		return err
	}
	dir := cfg.ShadenetDir
	if dir == "" {
		home, e := os.UserHomeDir()
		if e != nil {
			return e
		}
		dir = filepath.Join(home, ".config", "shadenet")
	}
	identity := filepath.Join(dir, "identity.json")
	configPath := filepath.Join(dir, "config.toml")
	env, err := childEnv(cfg.EnvFile)
	if err != nil {
		return err
	}
	if _, err := os.Stat(identity); errors.Is(err, os.ErrNotExist) {
		fmt.Printf("  no identity in %s; running shadenet init (interactive)\n", dir)
		if err := runInteractive(bin, []string{"init", "--dir", dir}, env); err != nil {
			return err
		}
	}
	argv := []string{bin, "--config", configPath, "register-member", "--identity", identity}
	fmt.Println("  starting shadenet register-member (Ctrl-C pauses; it resumes)")
	// No deadline: waiting for on-chain funds can legitimately take hours.
	// register-member exits on its own once staked (or when already staked).
	if err := runResumable("shadenet", argv, cfg, 0, false); err != nil {
		return err
	}
	fmt.Println("== ShadeNet stake complete (or already staked). ==")
	return nil
}

// runInteractive runs a child with lunarproxy's own stdin/stdout/stderr so
// prompts (shadenet init) work, and forwards Ctrl-C to the child's group.
func runInteractive(bin string, args []string, env []string) error {
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	setParentDeathSignal(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	installSignalHandler(func(sig syscall.Signal) {
		depositInterrupted.Store(true)
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		// Same escalation as runResumable: never hang on a child that
		// swallows SIGINT while blocked on terminal input.
		go func() {
			time.Sleep(5 * time.Second)
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}()
	})
	return cmd.Wait()
}
