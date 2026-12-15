package main

import (
	"os"
	"path/filepath"
	"testing"
)

func savedConfig(t *testing.T) *Config {
	t.Helper()
	cfg, _, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The README and the flag's own help promise that 'none' clears the token.
// It was stored as the token instead: the literal string "none", which
// `status` then showed as a configured (redacted) token and `start` handed
// to the proxy as a credential.
func TestConfigShadenetTokenNoneClears(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(dir, "config.json"))

	if err := cmdConfig([]string{"--shadenet-token", "s3cret-token-value"}); err != nil {
		t.Fatal(err)
	}
	if got := savedConfig(t).ShadenetToken; got != "s3cret-token-value" {
		t.Fatalf("token = %q, want the value given", got)
	}

	if err := cmdConfig([]string{"--shadenet-token", "none"}); err != nil {
		t.Fatal(err)
	}
	if got := savedConfig(t).ShadenetToken; got != "" {
		t.Fatalf("token = %q after 'none', want it cleared", got)
	}
	if needed, reason := configNeedsSetup(&Config{Transport: "shadenet", ShadenetAddr: "127.0.0.1:8118", ShadenetToken: savedConfig(t).ShadenetToken}, filepath.Join(dir, "config.json")); !needed || reason != "ShadeNet key is not set" {
		t.Errorf("a cleared token should send start back to setup: needed=%v reason=%q", needed, reason)
	}

	// @file still reads the token from a file, including one whose content
	// happens to be the word "none".
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("from-a-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmdConfig([]string{"--shadenet-token", "@" + tokenFile}); err != nil {
		t.Fatal(err)
	}
	if got := savedConfig(t).ShadenetToken; got != "from-a-file" {
		t.Fatalf("token = %q, want the file's content", got)
	}
}

// The other secrets already honoured 'none'; keep them that way.
func TestConfigNoneClearsSecrets(t *testing.T) {
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	if err := cmdConfig([]string{
		"--api-key", "k", "--direct-api-key", "d", "--rewriter-api-key", "r", "--testnet-password", "p",
	}); err != nil {
		t.Fatal(err)
	}
	if err := cmdConfig([]string{
		"--api-key", "none", "--direct-api-key", "none", "--rewriter-api-key", "none", "--testnet-password", "none",
	}); err != nil {
		t.Fatal(err)
	}
	cfg := savedConfig(t)
	if cfg.APIKey != "" || cfg.DirectAPIKey != "" || cfg.RewriterAPIKey != "" || cfg.TestnetPassword != "" {
		t.Errorf("secrets survived 'none': %+v", cfg)
	}
}
