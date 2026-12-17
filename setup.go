package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

var setupInput = bufio.NewReader(os.Stdin)

func readLine() string {
	line, _ := setupInput.ReadString('\n')
	return strings.TrimSpace(line)
}

// readSecret reads a line with terminal echo disabled when possible.
func readSecret() string {
	if !stdinIsTTY() {
		return readLine()
	}
	var old syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TCGETS,
		uintptr(unsafe.Pointer(&old)), 0, 0, 0)
	if errno != 0 {
		return readLine()
	}
	hidden := old
	hidden.Lflag &^= syscall.ECHO | syscall.ECHONL
	_, _, errno = syscall.Syscall6(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TCSETS,
		uintptr(unsafe.Pointer(&hidden)), 0, 0, 0)
	if errno != 0 {
		return readLine()
	}
	defer func() {
		_, _, _ = syscall.Syscall6(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TCSETS,
			uintptr(unsafe.Pointer(&old)), 0, 0, 0)
		fmt.Println()
	}()
	return readLine()
}

func askLine(prompt, fallback string) string {
	if fallback != "" {
		fmt.Printf("%s [%s]: ", prompt, fallback)
	} else {
		fmt.Printf("%s: ", prompt)
	}
	answer := readLine()
	if answer == "" {
		return fallback
	}
	return answer
}

func askYesNo(prompt string, defaultYes bool) bool {
	suffix := "[y/N]"
	if defaultYes {
		suffix = "[Y/n]"
	}
	for {
		fmt.Printf("%s %s ", prompt, suffix)
		switch strings.ToLower(readLine()) {
		case "":
			return defaultYes
		case "y", "yes":
			return true
		case "n", "no":
			return false
		}
	}
}

func askChoice(prompt, choices, fallback string) string {
	for {
		fmt.Printf("%s (%s): ", prompt, choices)
		answer := strings.ToLower(readLine())
		if answer == "" {
			return fallback
		}
		return answer
	}
}

func validHostPort(value string) bool {
	host, port, err := net.SplitHostPort(value)
	if err != nil || host == "" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n < 65536
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validHTTPURL(raw string, loopbackHTTPOnly bool) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && (!loopbackHTTPOnly || loopbackHost(u.Hostname()))
}

func normalizeDirectURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("enter an http(s) URL without credentials, query or fragment")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())) {
		return "", errors.New("remote API endpoints must use HTTPS; plain HTTP is only for loopback")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.Path = strings.TrimSuffix(u.Path, "/v1")
	u.RawPath = ""
	return u.String(), nil
}

func parseDirectAPIURL(raw string) (*url.URL, error) {
	normalized, err := normalizeDirectURL(raw)
	if err != nil {
		return nil, err
	}
	return url.Parse(normalized)
}

// directTransport routes a direct API endpoint through the selected privacy
// transport. A nil transport means the platform default (direct HTTPS).
func directTransport(cfg *Config) (http.RoundTripper, error) {
	switch cfg.Transport {
	case "", "direct":
		return nil, nil
	case "tor":
		if !validHostPort(cfg.TorAddr) {
			return nil, errors.New("invalid Tor address")
		}
		return &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: cfg.TorAddr})}, nil
	case "shadenet":
		token, err := cfg.resolveToken("")
		if err != nil {
			return nil, err
		}
		if token == "" {
			return nil, errors.New("shadenet transport needs a token")
		}
		if u, err := url.Parse(cfg.DirectAPIURL); err == nil && u.Scheme != "https" {
			return nil, errors.New("a direct API endpoint through ShadeNet must use HTTPS (the proxy only supports CONNECT)")
		}
		proxy := &url.URL{Scheme: "http", Host: cfg.ShadenetAddr, User: url.UserPassword("shadenet", token)}
		return &http.Transport{Proxy: http.ProxyURL(proxy)}, nil
	}
	return nil, errors.New("unknown transport " + cfg.Transport)
}

func directBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimRight(raw, "/")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.Path = strings.TrimSuffix(u.Path, "/v1")
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/")
}

// inferZKAPIMode preserves existing profiles: an old config without the new
// zkapi_mode field is treated as zkapi, using the network saved in the daemon
// profile when available.
func inferZKAPIMode(cfg *Config) string {
	if cfg.ZKAPIMode != "" {
		return cfg.ZKAPIMode
	}
	if cfg.ZKAPIConfigDir == "" && cfg.ZKAPIBin == "" {
		return ""
	}
	mode := "mainnet"
	if cfg.TestnetPassword != "" {
		mode = "testnet"
	}
	if cfg.ZKAPIConfigDir != "" {
		if raw, err := os.ReadFile(filepath.Join(cfg.ZKAPIConfigDir, "config.json")); err == nil {
			var saved struct {
				ZKAPI struct {
					Network string `json:"network"`
				} `json:"zkapi"`
			}
			if jsonUnmarshal(raw, &saved) && saved.ZKAPI.Network == "sepolia" {
				mode = "testnet"
			}
		}
	}
	return mode
}

func jsonUnmarshal(raw []byte, v any) bool {
	return json.Unmarshal(raw, v) == nil
}

func configNeedsSetup(cfg *Config, path string) (bool, string) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return true, "no active configuration"
	}
	if cfg.Transport == "" {
		return true, "transport is not set"
	}
	switch cfg.Transport {
	case "tor":
		if !validHostPort(cfg.TorAddr) {
			return true, "Tor address is invalid"
		}
	case "shadenet":
		if !validHostPort(cfg.ShadenetAddr) {
			return true, "ShadeNet address is invalid"
		}
		if cfg.ShadenetToken == "" && cfg.ShadenetTokenFile == "" {
			return true, "ShadeNet proxy token is not set"
		}
		if cfg.ShadenetToken == "" && cfg.ShadenetTokenFile != "" {
			if _, err := os.Stat(cfg.ShadenetTokenFile); err != nil {
				return true, "ShadeNet proxy token file is not readable"
			}
		}
		shadenetBin := cfg.ShadenetBin
		if shadenetBin == "" {
			shadenetBin = "shadenet"
		}
		if !validExecutable(shadenetBin) {
			return true, "ShadeNet binary is not set"
		}
	case "direct":
	default:
		return true, "transport is invalid"
	}
	mode := inferZKAPIMode(cfg)
	if mode == "" {
		return true, "zkapi mode is not set"
	}
	switch mode {
	case "none":
		if _, err := normalizeDirectURL(cfg.DirectAPIURL); err != nil {
			return true, "direct API endpoint is invalid"
		}
	case "mainnet", "testnet":
		if cfg.ZKAPIConfigDir == "" {
			return true, "zkapi profile directory is not set"
		}
		zkBin := cfg.ZKAPIBin
		if zkBin == "" {
			zkBin = "zkapi-clientd"
		}
		if !validExecutable(zkBin) {
			return true, "zkapi-clientd binary is not set"
		}
	default:
		return true, "zkapi mode is invalid"
	}
	if cfg.RewriterURL != "" {
		if cfg.RewriterModel == "" {
			return true, "rewriter model is not set"
		}
		if !validHTTPURL(cfg.RewriterURL, true) {
			return true, "rewriter URL is invalid"
		}
		switch cfg.RewriterNotice {
		case "", "reasoning", "metadata", "off":
		default:
			return true, "rewriter notice mode is invalid"
		}
	}
	return false, ""
}

func askTransport(cfg *Config) {
	for {
		fallback := "n"
		switch cfg.Transport {
		case "tor":
			fallback = "t"
		case "shadenet":
			fallback = "s"
		}
		choice := askChoice("Would you like to use Tor [T], Shadenet [S], or no network privacy [N]?", "t/s/n", fallback)
		switch choice {
		case "t", "tor":
			cfg.Transport = "tor"
			for {
				cfg.TorAddr = askLine("Tor SOCKS address", firstNonEmpty(cfg.TorAddr, "127.0.0.1:9050"))
				if validHostPort(cfg.TorAddr) {
					return
				}
				fmt.Println("Please enter host:port, for example 127.0.0.1:9050.")
			}
		case "s", "shadenet":
			cfg.Transport = "shadenet"
			for {
				cfg.ShadenetAddr = askLine("ShadeNet proxy address", firstNonEmpty(cfg.ShadenetAddr, "127.0.0.1:8118"))
				if !validHostPort(cfg.ShadenetAddr) {
					fmt.Println("Please enter host:port, for example 127.0.0.1:8118.")
					continue
				}
				if !askShadenetToken(cfg) {
					break // back to transport choice
				}
				cfg.ShadenetDir = askLine("ShadeNet state directory", firstNonEmpty(cfg.ShadenetDir, defaultShadenetDir()))
				if _, err := os.Stat(filepath.Join(cfg.ShadenetDir, "config.toml")); err != nil {
					fmt.Println("No config.toml there yet; run `lunarproxy deposit shadenet` after setup if this is a new identity.")
				}
				for {
					cfg.ShadenetBin = askLine("ShadeNet binary", firstNonEmpty(cfg.ShadenetBin, "shadenet"))
					if validExecutable(cfg.ShadenetBin) {
						break
					}
					fmt.Println("Binary not found or not executable; enter a path or a name on PATH.")
				}
				return
			}
		case "n", "none", "direct":
			cfg.Transport = "direct"
			return
		}
	}
}

// askShadenetToken asks for the ShadeNet proxy token and returns false when
// the user wants to go back to the transport choice. With no token saved, a
// proxy-token file in the state dir (where `shadenet init` writes it) is
// offered as the default and saved as the token file, so a token regenerated
// by shadenet is picked up without running setup again.
func askShadenetToken(cfg *Config) bool {
	saved := cfg.ShadenetToken != "" || cfg.ShadenetTokenFile != ""
	found := ""
	if !saved {
		path := filepath.Join(firstNonEmpty(cfg.ShadenetDir, defaultShadenetDir()), "proxy-token")
		if _, err := os.Stat(path); err == nil {
			found = path
		}
	}
	switch {
	case saved:
		fmt.Print("ShadeNet proxy token is saved. Press Enter to keep it, enter a new token, or type 'back': ")
	case found != "":
		fmt.Printf("Found a ShadeNet proxy token at %s. Press Enter to use it, enter a different token, or type 'back': ", found)
	default:
		fmt.Print("Enter ShadeNet proxy token (or press Enter to choose another transport): ")
	}
	token := readSecret()
	switch {
	case token == "back":
		return false
	case token != "":
		cfg.ShadenetToken = token
		cfg.ShadenetTokenFile = ""
	case found != "":
		cfg.ShadenetTokenFile = found
	case !saved:
		return false
	}
	return true
}

func defaultShadenetDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".shadenet"
	}
	return filepath.Join(home, ".config", "shadenet")
}

func askZKAPI(cfg *Config) {
	for {
		fallback := "m"
		switch inferZKAPIMode(cfg) {
		case "testnet":
			fallback = "t"
		case "none":
			fallback = "n"
		}
		choice := askChoice("Use zkapi? [M]ainnet, [T]estnet, or [N]one (direct API endpoint)?", "m/t/n", fallback)
		switch choice {
		case "m", "mainnet":
			cfg.ZKAPIMode = "mainnet"
			askZKAPIProfile(cfg)
			return
		case "t", "testnet":
			cfg.ZKAPIMode = "testnet"
			askZKAPIProfile(cfg)
			fmt.Print("Testnet password (leave empty if already saved): ")
			if password := readSecret(); password != "" {
				cfg.TestnetPassword = password
			}
			return
		case "n", "none", "direct":
			cfg.ZKAPIMode = "none"
			for {
				cfg.DirectAPIURL = askLine("Direct OpenAI-compatible API base URL (for example https://api.openai.com/v1)", cfg.DirectAPIURL)
				if normalized, err := normalizeDirectURL(cfg.DirectAPIURL); err == nil {
					cfg.DirectAPIURL = normalized
					break
				} else {
					fmt.Println(err)
				}
			}
			fmt.Print("API key for that endpoint (optional, Enter to use the client's key): ")
			cfg.DirectAPIKey = readSecret()
			return
		}
	}
}

func askZKAPIProfile(cfg *Config) {
	cfg.ZKAPIConfigDir = askLine("zkapi profile directory", firstNonEmpty(cfg.ZKAPIConfigDir, defaultZKAPIDir()))
	for {
		cfg.ZKAPIBin = askLine("zkapi-clientd binary", firstNonEmpty(cfg.ZKAPIBin, "zkapi-clientd"))
		if validExecutable(cfg.ZKAPIBin) {
			break
		}
		fmt.Println("Binary not found or not executable; enter a path or a name on PATH.")
	}
	for {
		port := askLine("zkapi daemon port", fmt.Sprintf("%d", firstNonZero(cfg.ZKAPIPort, 8787)))
		n, err := strconv.Atoi(port)
		if err == nil && n > 0 && n < 65536 {
			cfg.ZKAPIPort = n
			break
		}
		fmt.Println("Please enter a port between 1 and 65535.")
	}
}

func validExecutable(value string) bool {
	if value == "" {
		return false
	}
	if strings.ContainsRune(value, '/') {
		info, err := os.Stat(value)
		return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
	}
	_, err := exec.LookPath(value)
	return err == nil
}

func defaultZKAPIDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".zkapi-clientd"
	}
	return filepath.Join(home, ".config", "zkapi-clientd")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstNonZero(values ...int) int {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

// setRewriterMode applies the setup wizard's two-way choice. Advanced
// strategies selected with --rewriter-strategy are preserved when the user
// keeps two-way translation.
func setRewriterMode(cfg *Config, mode string) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "s", "simple", "paraphrase":
		cfg.RewriterStrategy = strategySimple
	case "t", "translate", "two-way", "chain":
		if cfg.RewriterStrategy == "" || cfg.RewriterStrategy == strategySimple {
			cfg.RewriterStrategy = strategyChain
		}
	}
}

func askRewriter(cfg *Config) {
	if !askYesNo("Would you like to use a prompt rewriter?", cfg.RewriterURL != "") {
		cfg.RewriterURL = ""
		cfg.RewriterModel = ""
		cfg.RewriterAPIKey = ""
		cfg.RewriterInstruction = ""
		cfg.RewriterNotice = ""
		return
	}
	for {
		cfg.RewriterURL = askLine("Rewriter base URL", firstNonEmpty(cfg.RewriterURL, "http://127.0.0.1:8012"))
		if validHTTPURL(cfg.RewriterURL, true) {
			break
		}
		fmt.Println("Use HTTPS, or HTTP on loopback.")
	}
	for cfg.RewriterModel == "" {
		cfg.RewriterModel = askLine("Rewriter model", cfg.RewriterModel)
	}
	modeFallback := "t"
	if cfg.RewriterStrategy == strategySimple {
		modeFallback = "s"
	}
	for {
		mode := askChoice("Rewriter mode: [T]wo-way translation (English to Chinese and back) or [S]imple paraphrase?", "t/s", modeFallback)
		if mode == "t" || mode == "s" {
			setRewriterMode(cfg, mode)
			break
		}
	}
	fmt.Print("Rewriter API key (optional, 'none' clears): ")
	if key := readSecret(); key == "none" {
		cfg.RewriterAPIKey = ""
	} else if key != "" {
		cfg.RewriterAPIKey = key
	}
	noticeFallback := "r"
	switch cfg.RewriterNotice {
	case "metadata":
		noticeFallback = "m"
	case "off":
		noticeFallback = "o"
	}
	for {
		mode := askChoice("Rewriter preview [R]easoning, [M]etadata, or [O]ff?", "r/m/o", noticeFallback)
		switch mode {
		case "r", "reasoning":
			cfg.RewriterNotice = "reasoning"
		case "m", "metadata":
			cfg.RewriterNotice = "metadata"
		case "o", "off":
			cfg.RewriterNotice = "off"
		default:
			continue
		}
		break
	}
	instruction := askLine("Custom rewriter instruction file (optional, 'none' clears)", "")
	if instruction == "none" {
		cfg.RewriterInstruction = ""
	} else if instruction != "" {
		data, err := os.ReadFile(instruction)
		if err != nil {
			fmt.Println("Could not read that file; keeping the previous instruction.")
		} else {
			cfg.RewriterInstruction = string(data)
		}
	}
}

func runSetupWizard(cfg *Config, path string) error {
	fmt.Println("Welcome to lunarproxy setup.")
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8790"
	}
	askTransport(cfg)
	askZKAPI(cfg)
	askRewriter(cfg)
	if err := cfg.save(path); err != nil {
		return err
	}
	fmt.Printf("Saved %s\n", path)
	return nil
}

// ensureConfigured runs the first-time/repair wizard when needed. It returns
// the possibly updated config.
func ensureConfigured(cfg *Config, path string) (*Config, error) {
	needed, reason := configNeedsSetup(cfg, path)
	if !needed {
		if cfg.ZKAPIMode == "" {
			cfg.ZKAPIMode = inferZKAPIMode(cfg)
		}
		return cfg, nil
	}
	if !stdinIsTTY() {
		return nil, fmt.Errorf("%s; run lunarproxy config in a terminal to set it up", reason)
	}
	prompt := "Some settings are missing or invalid. Would you like to fix them now?"
	if reason == "no active configuration" {
		prompt = "There is no active configuration. Would you like to configure now?"
	}
	if !askYesNo(prompt, true) {
		return nil, errors.New("setup cancelled")
	}
	if err := runSetupWizard(cfg, path); err != nil {
		return nil, err
	}
	return cfg, nil
}
