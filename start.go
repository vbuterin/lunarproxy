package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func cmdStart(args []string) error {
	cfg, path, err := loadConfig()
	if err != nil {
		if !stdinIsTTY() {
			return err
		}
		fmt.Printf("Configuration could not be read: %v\n", err)
		if !askYesNo("Would you like to create a new configuration?", true) {
			return err
		}
		cfg = &Config{}
		if err := runSetupWizard(cfg, path); err != nil {
			return err
		}
	} else {
		cfg, err = ensureConfigured(cfg, path)
		if err != nil {
			return err
		}
	}
	instanceLock, err := acquireInstanceLock(cfg)
	if err != nil {
		return err
	}
	defer instanceLock.Close()
	if len(args) > 0 {
		return errors.New("start takes no arguments")
	}
	if cfg.Transport == "" {
		return errors.New("no transport configured; run lunarproxy config --transport tor|shadenet|direct")
	}
	directMode := cfg.ZKAPIMode == "none"
	var bin, zkAddr string
	if !directMode {
		if cfg.ZKAPIConfigDir == "" {
			return errors.New("no zkapi profile configured; run lunarproxy config --zkapi-config-dir DIR")
		}
		bin, err = cfg.zkapiBinary()
		if err != nil {
			return err
		}
		zkAddr = fmt.Sprintf("127.0.0.1:%d", cfg.zkapiPort())
	}
	// One env for all children below. It carries the configured testnet
	// password (OA_ZKAPI_TESTNET_PASSWORD) for the zkapi children; the shadenet
	// proxy and apply children ignore the variable. Direct-API mode does not
	// need zkapi's environment.
	env, err := cfg.zkapiEnv()
	if directMode {
		env, err = childEnv(cfg.EnvFile)
	}
	if err != nil {
		return err
	}

	// The shutdown handler goes in FIRST: Ctrl-C at any phase — proxy
	// bootstrap, daemon readiness, setup prompts, the supervision loop —
	// must stop the children, not orphan them.
	installSignalHandler(handleShutdownSignal)

	// 1. Transport.
	var transportChild *supervisedChild
	switch cfg.Transport {
	case "direct":
		fmt.Println("transport: direct HTTPS (no proxy)")
	case "tor":
		if !tcpReachable(cfg.TorAddr) {
			return fmt.Errorf("tor is not reachable at %s; start your system Tor daemon (lunarproxy does not manage it), or switch transport", cfg.TorAddr)
		}
		fmt.Printf("transport: tor at %s (system daemon; reachable)\n", cfg.TorAddr)
	case "shadenet":
		if tcpReachable(cfg.ShadenetAddr) {
			fmt.Printf("transport: shadenet at %s (reusing the running proxy)\n", cfg.ShadenetAddr)
		} else {
			snBin, err := cfg.shadenetBinary()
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
			configPath := filepath.Join(dir, "config.toml")
			if _, err := os.Stat(configPath); errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("shadenet state not found at %s; run lunarproxy deposit shadenet first", configPath)
			}
			argv := []string{snBin, "--config", configPath, "proxy", "--preopen"}
			pidfile := shadenetPIDFile(cfg)
			_ = reapMatchingProcesses(snBin, "--config", configPath, "proxy")
			_ = reapChildPIDFile(pidfile, snBin)
			transportChild, err = startChildWithPIDFile("shadenet", argv, env, "", pidfile)
			if err != nil {
				return err
			}
			registerChild(transportChild)
			fmt.Printf("transport: started shadenet proxy (%s) for %s\n", filepath.Base(snBin), cfg.ShadenetAddr)
			token, tokErr := cfg.resolveToken("")
			if tokErr != nil || token == "" {
				stopAll(transportChild, nil)
				return errors.New("shadenet transport needs a token; run lunarproxy config --shadenet-token @FILE")
			}
			fmt.Println("transport: connecting to shadenet (waiting for tunnel admission)…")
			if err := waitProxyReady(transportChild, cfg.ShadenetAddr, token); err != nil {
				stopAll(transportChild, nil)
				return err
			}
			fmt.Printf("transport: shadenet connected (%s)\n", cfg.ShadenetAddr)
		}
	default:
		return fmt.Errorf("unknown transport %q", cfg.Transport)
	}

	var zkChild *supervisedChild
	if !directMode {
		// 2. Apply the transport settings to the zkapi profile.
		relayArgs := []string{}
		switch cfg.Transport {
		case "tor":
			relayArgs = append(relayArgs, "--relay-url", "tor://"+cfg.TorAddr)
		case "shadenet":
			relayArgs = append(relayArgs, "--relay-url", "shadenet://"+cfg.ShadenetAddr)
			token, err := cfg.resolveToken("")
			if err != nil {
				return err
			}
			if token == "" {
				return errors.New("shadenet transport needs a token; run lunarproxy config --shadenet-token @FILE")
			}
			relayArgs = append(relayArgs, "--shadenet-token", token)
		case "direct":
			relayArgs = append(relayArgs, "--relay-url=")
		}
		switch cfg.ZKAPIMode {
		case "testnet":
			relayArgs = append(relayArgs, "--network", "sepolia")
		case "mainnet":
			relayArgs = append(relayArgs, "--network", "mainnet")
		}
		// Rewriting now lives in lunarproxy. Older daemons may still have a
		// rewriter in their profile, so ask them to clear it; newer daemons
		// have no such flag and are retried without it.
		runApply := func(args []string) ([]byte, error) {
			apply := exec.Command(bin, append([]string{"--config-dir", cfg.ZKAPIConfigDir, "config"}, args...)...)
			apply.Env = env
			var out bytes.Buffer
			apply.Stdout = &out
			apply.Stderr = &out
			err := apply.Run()
			return out.Bytes(), err
		}
		clearArgs := append(append([]string{}, relayArgs...), "--clear-rewriter")
		out, err := runApply(clearArgs)
		if err != nil && bytes.Contains(out, []byte("clear-rewriter")) {
			out, err = runApply(relayArgs)
		}
		if err != nil {
			return fmt.Errorf("applying settings to the zkapi profile failed: %w%s", err, tailNote(splitLines(string(out))))
		}
		fmt.Println("zkapi profile updated (transport" + rewriteNote(cfg) + ")")

		// 3. zkapi daemon: reuse a running one, otherwise start and wait for
		// readiness (printing deposit banners if the balance is short; running
		// the interactive setup once if the profile needs it).
		if tcpReachable(zkAddr) {
			fmt.Printf("zkapi: reusing the running daemon at %s\n", zkAddr)
		} else {
			_ = reapChildPIDFile(zkapiPIDFile(cfg), bin)
			zkChild, err = startZKAPIDaemon(bin, cfg, env, zkAddr)
			if err != nil {
				stopAll(nil, transportChild)
				return err
			}
		}
	}

	// 4. lunarproxy's own OpenAI-compatible API. The rewriter transcript
	// lives here; the daemon only sees normalized text.
	rewriter, err := newRewriterState(cfg)
	if err != nil {
		stopAll(zkChild, transportChild)
		return err
	}
	var backend apiBackend
	var mc *modelCache
	if directMode {
		target, err := parseDirectAPIURL(cfg.DirectAPIURL)
		if err != nil {
			if rewriter != nil {
				_ = rewriter.Close()
			}
			stopAll(zkChild, transportChild)
			return err
		}
		transport, err := directTransport(cfg)
		if err != nil {
			if rewriter != nil {
				_ = rewriter.Close()
			}
			stopAll(zkChild, transportChild)
			return err
		}
		mc = &modelCache{
			zkURL:        directBaseURL(cfg.DirectAPIURL),
			path:         modelsCachePath(),
			client:       &http.Client{Transport: transport},
			apiKey:       cfg.DirectAPIKey,
			upstreamName: "direct API endpoint",
		}
		backend = apiBackend{
			target:      target,
			transport:   transport,
			upstreamKey: cfg.DirectAPIKey,
			name:        "direct API endpoint",
		}
	} else {
		target, err := parseDirectAPIURL("http://" + zkAddr)
		if err != nil {
			if rewriter != nil {
				_ = rewriter.Close()
			}
			stopAll(zkChild, transportChild)
			return err
		}
		mc = &modelCache{zkURL: "http://" + zkAddr, path: modelsCachePath(), upstreamName: "zkapi daemon"}
		backend = apiBackend{target: target, name: "zkapi daemon", healthAddr: zkAddr}
	}
	mc.loadPersisted()
	// Do not prefetch the model catalog here. On ShadeNet a cold catalog
	// fetch can hold a session stream for minutes and starve the first chat;
	// the cache is refreshed on demand, and the POST gate keeps it out of
	// active conversations.
	stopAPI, err := serveAPI(cfg.Listen, backend, cfg.APIKey, mc, rewriter)
	if err != nil {
		if rewriter != nil {
			_ = rewriter.Close()
		}
		stopAll(zkChild, transportChild)
		return err
	}
	registerAPIStop(func() {
		stopAPI()
		if rewriter != nil {
			_ = rewriter.Close()
		}
	})
	fmt.Printf("lunarproxy: OpenAI-compatible API on http://%s/v1 (Ctrl-C stops everything; a second Ctrl-C force-quits)\n", cfg.Listen)
	// 5. Supervise until interrupted. A crashed child is reaped as a process
	// group (so orphaned grandchildren cannot survive), then restarted with
	// capped exponential backoff. The restart budget resets after a healthy
	// run, so a transient crash does not consume it permanently.
	var zArgs, sArgs []string
	if zkChild != nil {
		zArgs = zkChild.cmd.Args
	}
	if transportChild != nil {
		sArgs = transportChild.cmd.Args
	}
	z := &supervisedState{name: "zkapi", child: zkChild, lastStart: time.Now(), lastArgs: zArgs}
	s := &supervisedState{name: "shadenet", child: transportChild, lastStart: time.Now(), lastArgs: sArgs}
	states := []*supervisedState{z, s}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		<-ticker.C
		for _, st := range states {
			if st.child != nil {
				select {
				case <-st.child.doneCh:
					exitErr := st.child.wait()
					tail := st.child.tail.snapshot()
					st.child.cleanup()
					unregisterChild(st.child)
					st.child = nil
					if time.Since(st.lastStart) > 5*time.Minute {
						st.restarts = 0
					}
					now := time.Now()
					if !st.scheduleRestart(now) {
						stopAll(z.child, s.child)
						return fmt.Errorf("%s exited repeatedly; stopping (rerun lunarproxy start)%s", st.name, tailNote(tail))
					}
					delay := st.nextRestart.Sub(now)
					fmt.Printf("lunarproxy: %s exited (%v); restarting in %s (%d/8)%s\n", st.name, exitErr, delay, st.restarts, tailNote(tail))
				default:
				}
			}
			if st.child == nil && !st.nextRestart.IsZero() && !time.Now().Before(st.nextRestart) {
				st.nextRestart = time.Time{}
				var next *supervisedChild
				var err error
				switch st.name {
				case "zkapi":
					pidfile := zkapiPIDFile(cfg)
					_ = reapMatchingProcesses(bin, "--config-dir", cfg.ZKAPIConfigDir, "serve")
					_ = reapChildPIDFile(pidfile, bin)
					next, err = startChildWithPIDFile("zkapi", z.lastArgs, env, "", pidfile)
				case "shadenet":
					pidfile := shadenetPIDFile(cfg)
					_ = reapChildPIDFile(pidfile, s.lastArgs[0])
					next, err = startChildWithPIDFile("shadenet", s.lastArgs, env, "", pidfile)
				}
				if err != nil {
					if !st.scheduleRestart(time.Now()) {
						stopAll(z.child, s.child)
						return fmt.Errorf("%s restart failed after %d attempts; stopping: %w", st.name, st.restarts, err)
					}
					fmt.Printf("lunarproxy: %s restart failed: %v\n", st.name, err)
					continue
				}
				st.child = next
				st.lastStart = time.Now()
				registerChild(next)
			}
		}
	}
}

type supervisedState struct {
	name        string
	child       *supervisedChild
	restarts    int
	lastStart   time.Time
	nextRestart time.Time
	lastArgs    []string
}

// scheduleRestart reserves the next attempt after either a crash or a failed launch.
func (st *supervisedState) scheduleRestart(now time.Time) bool {
	if st.restarts >= 8 {
		return false
	}
	st.restarts++
	st.nextRestart = now.Add(restartDelay(st.restarts))
	return true
}

func restartDelay(attempt int) time.Duration {
	delay := time.Second
	for i := 1; i < attempt && delay < 30*time.Second; i++ {
		delay *= 2
	}
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	return delay
}

func zkapiPIDFile(cfg *Config) string {
	return childPIDPath("zkapi", fmt.Sprintf("127.0.0.1:%d", cfg.zkapiPort()))
}

func shadenetPIDFile(cfg *Config) string {
	return childPIDPath("shadenet", cfg.ShadenetAddr)
}

// waitProxyReady waits until the spawned shadenet proxy can serve tunnels.
// The proxy prints a one-shot "ready" line, but a transient RPC failure
// during the startup admission check can leave it in a recoverable
// "not_admitted" state — so after the line (or its absence) the live
// GET /_shadenet/status endpoint is polled for state=="ready".
func waitProxyReady(child *supervisedChild, addr, token string) error {
	statusURL := "http://" + addr + "/_shadenet/status"
	deadline := time.After(10 * time.Minute)
	check := time.NewTicker(10 * time.Second)
	defer check.Stop()
	for {
		select {
		case line, ok := <-child.Lines:
			if !ok {
				child.Lines = nil
				continue
			}
			if strings.HasPrefix(strings.TrimRight(line, "\r"), "ready") {
				return nil
			}
		case err := <-child.Done:
			info := &DepositInfo{}
			ready := false
			drainLines("shadenet proxy", child, info, &ready)
			return fmt.Errorf("shadenet proxy exited during startup: %v", err)
		case <-deadline:
			return errors.New("shadenet proxy not ready within 10m (Arti bootstrap, canopy verification or the member-set RPCs keep failing; rerun lunarproxy start)")
		case <-check.C:
			if proxyStatusReady(statusURL, token) {
				return nil
			}
		}
	}
}

// proxyStatusReady queries the proxy's status endpoint (token-authenticated,
// like a CONNECT); false on any error (the endpoint appearing late is fine —
// the caller polls).
func proxyStatusReady(statusURL, token string) bool {
	req, err := http.NewRequest(http.MethodGet, statusURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("shadenet:"+token)))
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var status struct {
		State string `json:"state"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&status) != nil {
		return false
	}
	return status.State == "ready"
}

func rewriteNote(cfg *Config) string {
	if cfg.RewriterURL != "" {
		return " + rewriter"
	}
	return ""
}

// startZKAPIDaemon starts `serve` and waits for readiness. When the profile
// has never been set up and stdin is a terminal, the daemon's interactive
// `config --setup` flow runs once and the readiness wait retries. From a
// non-TTY context the caller gets a pointer to `lunarproxy deposit zkapi`.
func startZKAPIDaemon(bin string, cfg *Config, env []string, zkAddr string) (*supervisedChild, error) {
	argv := []string{bin, "--config-dir", cfg.ZKAPIConfigDir, "serve"}
	if verbose {
		// The operator asked for full child diagnostics; let the daemon
		// forward its companion's logs too (it gates them on --verbose).
		argv = append(argv, "--verbose")
	}
	for attempt := 0; ; attempt++ {
		_ = reapMatchingProcesses(bin, "--config-dir", cfg.ZKAPIConfigDir, "serve")
		child, err := startChildWithPIDFile("zkapi", argv, env, "", zkapiPIDFile(cfg))
		if err != nil {
			return nil, err
		}
		registerChild(child)
		fmt.Printf("zkapi: starting serve; waiting for readiness (a short balance prints the deposit address here)\n")
		info := &DepositInfo{}
		ready := false
		err = waitReadyLines(child, info, &ready, zkAddr)
		if err == nil {
			if info.Balance != "" {
				fmt.Printf("zkapi: daemon ready (private balance %s)\n", info.Balance)
			} else {
				fmt.Println("zkapi: daemon ready")
			}
			return child, nil
		}
		// The daemon process is gone (waitReadyLines saw its exit); give any
		// lingering process-group member (a companion) a moment to notice
		// the group SIGINT, then sweep the group and pidfile.
		child.signal(syscall.SIGINT)
		time.Sleep(500 * time.Millisecond)
		child.cleanup()
		if errors.Is(err, errSetupNeeded) {
			if attempt == 0 && stdinIsTTY() {
				fmt.Println("lunarproxy: the zkapi profile needs interactive setup; running it (answer the prompts)")
				if serr := runInteractive(bin, []string{"--config-dir", cfg.ZKAPIConfigDir, "config", "--setup"}, env); serr != nil {
					return nil, fmt.Errorf("zkapi setup exited: %w", serr)
				}
				continue
			}
			return nil, errors.New("the zkapi profile needs interactive setup; run lunarproxy deposit zkapi in a terminal (resumable)")
		}
		if transientStartupFailure(err) && attempt < 6 {
			delay := time.Duration(1<<attempt) * 5 * time.Second
			if delay > time.Minute {
				delay = time.Minute
			}
			fmt.Printf("zkapi: transient transport failure; retrying in %s (attempt %d/6)\n", delay, attempt+1)
			time.Sleep(delay)
			continue
		}
		return nil, err
	}
}

// transientStartupFailure recognizes the daemon's retryable access-check
// failure. It prints no config-setup marker, so it must not be confused with
// a missing profile. Other startup errors (bad config, funding, wallet
// state) are returned immediately.
func transientStartupFailure(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "could not verify Sepolia access; check the server connection and retry")
}

// waitReadyLines drains child output until the API port accepts (readiness)
// or an exit/deadline. Deposit banners print as they are parsed.
func waitReadyLines(child *supervisedChild, info *DepositInfo, ready *bool, zkAddr string) error {
	portCh := make(chan error, 1)
	go func() { portCh <- waitForPort(zkAddr, 30*time.Minute) }()
	setupNeeded := false
	var tail []string // last lines, shown in the exit error when not verbose
	for {
		select {
		case line, ok := <-child.Lines:
			if !ok {
				child.Lines = nil
				continue
			}
			tail = append(tail, line)
			if len(tail) > 6 {
				tail = tail[1:]
			}
			if strings.Contains(line, setupMarker) {
				setupNeeded = true
			}
			if _, update := scanFundingLine(line, info, ready); update {
				printDepositBanner("zkapi", *info)
			}
		case <-child.doneCh:
			err := child.wait()
			drainLines("zkapi", child, info, ready)
			if err != nil {
				if setupNeeded {
					return fmt.Errorf("%w (zkapi exited: %v)%s", errSetupNeeded, err, tailNote(tail))
				}
				return fmt.Errorf("zkapi exited during startup: %w%s (the funding flow is resumable; rerun lunarproxy start)", err, tailNote(tail))
			}
			if setupNeeded {
				return fmt.Errorf("%w (zkapi exited)", errSetupNeeded)
			}
			return fmt.Errorf("zkapi exited during startup; rerun lunarproxy start%s", tailNote(tail))
		case err := <-portCh:
			if err != nil {
				return err
			}
			return waitInferenceReady(child, zkAddr)
		}
	}
}

// waitInferenceReady waits for the daemon's startup gate to open. A daemon
// that predates the gate has no X-ZKAPI-Ready header and is treated as ready
// for compatibility. A gated daemon reports false until funding/recovery
// has completed, so lunarproxy does not start its API (or print "daemon
// ready") while client requests would only queue behind recovery.
func waitInferenceReady(child *supervisedChild, zkAddr string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	started := time.Now()
	deadline := started.Add(30 * time.Minute)
	notice := started.Add(10 * time.Second)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if child.exited() {
			return fmt.Errorf("zkapi exited during startup%s", tailNote(child.tail.snapshot()))
		}
		req, _ := http.NewRequest(http.MethodGet, "http://"+zkAddr+"/healthz", nil)
		resp, err := client.Do(req)
		if err == nil {
			ready := resp.Header.Get("X-ZKAPI-Ready")
			resp.Body.Close()
			if ready == "" || ready == "true" {
				return nil
			}
		}
		if !notice.IsZero() && time.Now().After(notice) {
			fmt.Println("zkapi: waiting for wallet/RPC recovery to finish before serving inference…")
			notice = time.Time{}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("zkapi did not become ready within 30m%s", tailNote(child.tail.snapshot()))
		}
		select {
		case <-child.doneCh:
			return fmt.Errorf("zkapi exited during startup%s", tailNote(child.tail.snapshot()))
		case <-ticker.C:
		}
	}
}

func stopAll(children ...*supervisedChild) {
	for _, c := range children {
		if c != nil {
			c.signal(syscall.SIGINT)
		}
	}
	deadline := time.Now().Add(12 * time.Second)
	for _, c := range children {
		if c == nil {
			continue
		}
		remaining := time.Until(deadline)
		if remaining < 0 {
			remaining = 0
		}
		select {
		case <-c.doneCh:
		case <-time.After(remaining):
			c.signal(syscall.SIGKILL)
			select {
			case <-c.doneCh:
			case <-time.After(2 * time.Second):
			}
		}
		// Sweep the group even after a clean exit: a grandchild that
		// inherited SIGINT=ignore (or escaped the daemon's own cleanup) must
		// not survive into the next run.
		c.cleanup()
	}
}

var _ = strings.TrimSpace
