package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Config is the saved lunarproxy settings. The file lives 0600; the token is
// redacted by status.
type Config struct {
	Listen string `json:"listen"` // lunarproxy's own OpenAI-compatible API

	Transport string `json:"transport"` // "tor" | "shadenet" | "direct"

	TorAddr string `json:"tor_addr,omitempty"` // system Tor SOCKS, e.g. 127.0.0.1:9050

	ShadenetAddr      string `json:"shadenet_addr,omitempty"` // local CONNECT proxy, e.g. 127.0.0.1:8118
	ShadenetToken     string `json:"shadenet_token,omitempty"`
	ShadenetTokenFile string `json:"shadenet_token_file,omitempty"` // alternative to inline token
	ShadenetDir       string `json:"shadenet_dir,omitempty"`        // state dir with config.toml/identity.json
	ShadenetBin       string `json:"shadenet_bin,omitempty"`        // shadenet binary

	ZKAPIBin       string `json:"zkapi_bin,omitempty"`
	ZKAPIConfigDir string `json:"zkapi_config_dir,omitempty"`
	ZKAPIPort      int    `json:"zkapi_port,omitempty"`
	ZKAPIMode      string `json:"zkapi_mode,omitempty"` // "mainnet", "testnet", or "none" (direct API)
	DirectAPIURL   string `json:"direct_api_url,omitempty"`
	DirectAPIKey   string `json:"direct_api_key,omitempty"`

	RewriterURL         string `json:"rewriter_url,omitempty"`
	RewriterModel       string `json:"rewriter_model,omitempty"`
	RewriterAPIKey      string `json:"rewriter_api_key,omitempty"`
	RewriterNotice      string `json:"rewriter_notice,omitempty"`
	RewriterInstruction string `json:"rewriter_instruction,omitempty"`
	RewriterStrategy    string `json:"rewriter_strategy,omitempty"` // simple, chain, or semantic

	APIKey          string `json:"api_key,omitempty"`          // optional auth for lunarproxy's own API
	TestnetPassword string `json:"testnet_password,omitempty"` // zkapi sepolia testnet password, passed to the daemon via env
	EnvFile         string `json:"env_file,omitempty"`
}

func defaultConfigPath() string {
	if p := os.Getenv("LUNARPROXY_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "lunarproxy.json"
	}
	return filepath.Join(home, ".config", "lunarproxy", "config.json")
}

func loadConfig() (*Config, string, error) {
	path := defaultConfigPath()
	cfg := &Config{}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, path, nil
	}
	if err != nil {
		return nil, path, err
	}
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, path, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, path, nil
}

func (c *Config) save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

// resolveToken returns the shadenet token from the inline value, a @file
// reference, or the token file setting. It never returns the token in errors.
func (c *Config) resolveToken(explicit string) (string, error) {
	value := explicit
	if value == "" {
		value = c.ShadenetToken
	}
	if value == "" && c.ShadenetTokenFile != "" {
		raw, err := os.ReadFile(c.ShadenetTokenFile)
		if err != nil {
			return "", fmt.Errorf("read shadenet token file: %w", err)
		}
		value = strings.TrimSpace(string(raw))
	}
	if strings.HasPrefix(value, "@") {
		raw, err := os.ReadFile(strings.TrimPrefix(value, "@"))
		if err != nil {
			return "", fmt.Errorf("read shadenet token file: %w", err)
		}
		value = strings.TrimSpace(string(raw))
	}
	return value, nil
}

// zkapiBinary finds the zkapi-clientd executable: the configured path, or
// whatever `zkapi-clientd` resolves to on PATH. Nothing else — where the
// daemon lives is the operator's knowledge, kept in the config.
func (c *Config) zkapiBinary() (string, error) {
	if c.ZKAPIBin != "" {
		return c.ZKAPIBin, nil
	}
	if p, err := exec.LookPath("zkapi-clientd"); err == nil {
		return p, nil
	}
	return "", errors.New("zkapi-clientd not found; save where it lives with lunarproxy config --zkapi-bin PATH (or put it on PATH)")
}

// shadenetBinary finds the shadenet executable: the configured path, or
// whatever `shadenet` resolves to on PATH. Nothing else — where the node
// lives is the operator's knowledge, kept in the config.
func (c *Config) shadenetBinary() (string, error) {
	if c.ShadenetBin != "" {
		return c.ShadenetBin, nil
	}
	if p, err := exec.LookPath("shadenet"); err == nil {
		return p, nil
	}
	return "", errors.New("shadenet not found; save where it lives with lunarproxy config --shadenet-bin PATH (or put it on PATH)")
}

// listenAddr is lunarproxy's own API address, defaulting to 127.0.0.1:8790.
// Config and the setup wizard save the default; status uses it for configs
// that never went through either.
func (c *Config) listenAddr() string {
	if c.Listen != "" {
		return c.Listen
	}
	return "127.0.0.1:8790"
}

func (c *Config) zkapiPort() int {
	if c.ZKAPIPort != 0 {
		return c.ZKAPIPort
	}
	return 8791
}

func cmdConfig(args []string) error {
	cfg, path, err := loadConfig()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	transport := fs.String("transport", "", "transport: tor, shadenet or direct")
	listen := fs.String("listen", "", "lunarproxy listen address (default 127.0.0.1:8790)")
	torAddr := fs.String("tor-addr", "", "system Tor SOCKS address for --transport tor")
	snAddr := fs.String("shadenet-addr", "", "shadenet proxy address for --transport shadenet")
	snToken := fs.String("shadenet-token", "", "shadenet proxy token; @file reads it from a file; 'none' clears")
	snTokenFile := fs.String("shadenet-token-file", "", "path the shadenet token is read from at start")
	snDir := fs.String("shadenet-dir", "", "shadenet state dir (config.toml, identity.json)")
	snBin := fs.String("shadenet-bin", "", "path to the shadenet binary")
	zkBin := fs.String("zkapi-bin", "", "path to zkapi-clientd")
	zkDir := fs.String("zkapi-config-dir", "", "zkapi-clientd profile directory")
	zkPort := fs.Int("zkapi-port", 0, "zkapi daemon port (default 8787)")
	zkMode := fs.String("zkapi-mode", "", "zkapi mode: mainnet, testnet, or none (direct API)")
	directURL := fs.String("direct-api-url", "", "direct OpenAI-compatible base URL; 'none' clears")
	directKey := fs.String("direct-api-key", "", "direct API bearer key; 'none' clears")
	rewriterURL := fs.String("rewriter-url", "", "local LLM rewriter endpoint (OpenAI-compatible); 'none' clears")
	rewriterModel := fs.String("rewriter-model", "", "rewriter model name")
	rewriterAPIKey := fs.String("rewriter-api-key", "", "rewriter API key; 'none' clears")
	rewriterNotice := fs.String("rewriter-notice", "", "rewriter preview: reasoning, metadata, or off")
	rewriterInstruction := fs.String("rewriter-instruction-file", "", "custom rewriter instruction file; 'none' clears")
	rewriterStrategy := fs.String("rewriter-strategy", "", "rewrite strategy: simple, chain, or semantic; 'none' clears")
	apiKey := fs.String("api-key", "", "require this Bearer key on lunarproxy's API; 'none' clears")
	testnetPW := fs.String("testnet-password", "", "zkapi sepolia testnet password, set once; @file reads it from a file; 'none' clears")
	envFile := fs.String("env-file", "", "optional env file sourced for the child daemons")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	if *transport != "" {
		switch *transport {
		case "tor", "shadenet", "direct":
			cfg.Transport = *transport
		default:
			return errors.New("--transport must be tor, shadenet or direct")
		}
	}
	set := func(target *string, value, name string) {
		if value == "" {
			return
		}
		if value == "none" {
			*target = ""
			return
		}
		*target = value
	}
	set(&cfg.Listen, *listen, "listen")
	set(&cfg.TorAddr, *torAddr, "tor-addr")
	set(&cfg.ShadenetAddr, *snAddr, "shadenet-addr")
	set(&cfg.ShadenetDir, *snDir, "shadenet-dir")
	set(&cfg.ShadenetBin, *snBin, "shadenet-bin")
	set(&cfg.ZKAPIBin, *zkBin, "zkapi-bin")
	set(&cfg.ZKAPIConfigDir, *zkDir, "zkapi-config-dir")
	set(&cfg.RewriterURL, *rewriterURL, "rewriter-url")
	set(&cfg.RewriterModel, *rewriterModel, "rewriter-model")
	set(&cfg.RewriterAPIKey, *rewriterAPIKey, "rewriter-api-key")
	if *zkMode != "" {
		switch *zkMode {
		case "mainnet", "testnet", "none":
			cfg.ZKAPIMode = *zkMode
		default:
			return errors.New("--zkapi-mode must be mainnet, testnet, or none")
		}
	}
	if *directURL != "" {
		if *directURL == "none" {
			cfg.DirectAPIURL = ""
		} else {
			normalized, err := normalizeDirectURL(*directURL)
			if err != nil {
				return err
			}
			cfg.DirectAPIURL = normalized
		}
	}
	set(&cfg.DirectAPIKey, *directKey, "direct-api-key")
	if *rewriterNotice != "" {
		switch *rewriterNotice {
		case "reasoning", "metadata", "off":
			cfg.RewriterNotice = *rewriterNotice
		default:
			return errors.New("--rewriter-notice must be reasoning, metadata, or off")
		}
	}
	if *rewriterInstruction != "" {
		if *rewriterInstruction == "none" {
			cfg.RewriterInstruction = ""
		} else {
			raw, err := os.ReadFile(*rewriterInstruction)
			if err != nil {
				return fmt.Errorf("read rewriter instruction: %w", err)
			}
			cfg.RewriterInstruction = string(raw)
		}
	}
	if *rewriterStrategy != "" {
		switch *rewriterStrategy {
		case "none":
			cfg.RewriterStrategy = ""
		case strategySimple, strategyChain, strategySemantic, strategyChainStyleA, strategyChainStyleB, strategyChainDouble:
			cfg.RewriterStrategy = *rewriterStrategy
		default:
			return errors.New("--rewriter-strategy must be simple, chain, semantic, chain-style-a, chain-style-b, chain-double, or none")
		}
	}
	set(&cfg.APIKey, *apiKey, "api-key")
	set(&cfg.EnvFile, *envFile, "env-file")
	set(&cfg.ShadenetTokenFile, *snTokenFile, "shadenet-token-file")
	if *zkPort != 0 {
		cfg.ZKAPIPort = *zkPort
	}
	if *snToken != "" {
		token, err := cfg.resolveToken(*snToken)
		if err != nil {
			return err
		}
		cfg.ShadenetToken = token
	}
	if *testnetPW != "" {
		switch {
		case *testnetPW == "none":
			cfg.TestnetPassword = ""
		case strings.HasPrefix(*testnetPW, "@"):
			raw, err := os.ReadFile(strings.TrimPrefix(*testnetPW, "@"))
			if err != nil {
				return fmt.Errorf("read testnet password file: %w", err)
			}
			cfg.TestnetPassword = strings.TrimSpace(string(raw))
		default:
			cfg.TestnetPassword = *testnetPW
		}
	}
	cfg.Listen = cfg.listenAddr()
	if cfg.TorAddr == "" {
		cfg.TorAddr = "127.0.0.1:9050"
	}
	if cfg.ShadenetAddr == "" {
		cfg.ShadenetAddr = "127.0.0.1:8118"
	}

	if err := cfg.save(path); err != nil {
		return err
	}
	fmt.Printf("saved %s\n", path)
	return printStatus(cfg)
}

func cmdStatus(args []string) error {
	cfg, path, err := loadConfig()
	if err != nil {
		return err
	}
	if len(args) > 0 {
		return errors.New("status takes no arguments")
	}
	fmt.Printf("config: %s\n", path)
	// Same check start uses, so status names what start would ask for
	// instead of printing blank fields.
	if needed, reason := configNeedsSetup(cfg, path); needed {
		fmt.Printf("%s; run lunarproxy start in a terminal to set it up\n", reason)
	}
	return printStatus(cfg)
}

func printStatus(cfg *Config) error {
	fmt.Printf("transport: %s", orNotSet(cfg.Transport))
	switch cfg.Transport {
	case "tor":
		fmt.Printf(" %s reachable=%v", cfg.TorAddr, tcpReachable(cfg.TorAddr))
	case "shadenet":
		fmt.Printf(" %s reachable=%v", cfg.ShadenetAddr, tcpReachable(cfg.ShadenetAddr))
	}
	fmt.Println()
	if cfg.ZKAPIMode == "none" {
		fmt.Printf("direct API: %s\n", orNotSet(cfg.DirectAPIURL))
	} else {
		zkAddr := fmt.Sprintf("127.0.0.1:%d", cfg.zkapiPort())
		mode := cfg.ZKAPIMode
		if mode == "" {
			mode = "zkapi"
		}
		fmt.Printf("zkapi:     %s reachable=%v (profile %s, %s)\n", zkAddr, tcpReachable(zkAddr), orNotSet(cfg.ZKAPIConfigDir), mode)
	}
	fmt.Printf("lunarproxy: %s reachable=%v\n", cfg.listenAddr(), tcpReachable(cfg.listenAddr()))
	if cfg.RewriterURL != "" {
		notice := cfg.RewriterNotice
		if notice == "" {
			notice = "reasoning"
		}
		strategy := cfg.RewriterStrategy
		if strategy == "" {
			strategy = strategyChain
		}
		fmt.Printf("rewriter:  %s (%s, %s, %s)\n", cfg.RewriterURL, orNotSet(cfg.RewriterModel), notice, strategy)
		if cfg.RewriterAPIKey != "" {
			fmt.Println("rewriter API key: [redacted]")
		}
	} else {
		fmt.Println("rewriter:  not configured")
	}
	fmt.Printf("shadenet token: %s\n", redactToken(cfg.ShadenetToken))
	fmt.Printf("testnet password: %s\n", redactToken(cfg.TestnetPassword))
	return nil
}

func orNotSet(value string) string {
	if value == "" {
		return "(not set)"
	}
	return value
}

func redactToken(token string) string {
	if token == "" {
		return "(none)"
	}
	if len(token) <= 6 {
		return "[redacted]"
	}
	return "[redacted:" + token[:3] + "...]"
}
