package main

import (
	"bufio"
	"os"
	"path/filepath"
	"testing"
)

func TestConfigNeedsSetup(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "config.json")
	if needed, _ := configNeedsSetup(&Config{}, missing); !needed {
		t.Fatal("missing config was considered complete")
	}

	complete := &Config{
		Transport:    "direct",
		ZKAPIMode:    "none",
		DirectAPIURL: "http://127.0.0.1:9999/v1",
	}
	path := filepath.Join(dir, "complete.json")
	if err := complete.save(path); err != nil {
		t.Fatal(err)
	}
	if needed, reason := configNeedsSetup(complete, path); needed {
		t.Fatalf("complete config needs setup: %s", reason)
	}

	badRewriter := *complete
	badRewriter.RewriterURL = "http://127.0.0.1:8012"
	if needed, _ := configNeedsSetup(&badRewriter, path); !needed {
		t.Fatal("rewriter without a model was accepted")
	}

	exe, _ := os.Executable()
	legacy := &Config{Transport: "direct", ZKAPIConfigDir: filepath.Join(dir, "profile"), ZKAPIBin: exe}
	if needed, _ := configNeedsSetup(legacy, path); needed {
		t.Fatal("legacy zkapi profile should be inferred as configured")
	}
	if mode := inferZKAPIMode(legacy); mode != "mainnet" {
		t.Fatalf("inferred mode = %q", mode)
	}
}

func TestNormalizeDirectURL(t *testing.T) {
	for _, test := range []struct{ in, want string }{
		{"https://api.openai.com/v1", "https://api.openai.com"},
		{"https://api.openai.com/v1/", "https://api.openai.com"},
		{"http://127.0.0.1:8012/v1", "http://127.0.0.1:8012"},
		{"https://example.com/openai/v1", "https://example.com/openai"},
	} {
		got, err := normalizeDirectURL(test.in)
		if err != nil || got != test.want {
			t.Errorf("normalizeDirectURL(%q) = %q, %v; want %q", test.in, got, err, test.want)
		}
	}
	if _, err := normalizeDirectURL("http://example.com/v1"); err == nil {
		t.Fatal("remote plain HTTP accepted")
	}
	if _, err := normalizeDirectURL("https://user:pass@example.com/v1"); err == nil {
		t.Fatal("URL with credentials accepted")
	}
}

func TestEnsureConfiguredNonInteractive(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{}
	_, err := ensureConfigured(cfg, filepath.Join(dir, "config.json"))
	if err == nil {
		t.Fatal("expected a non-interactive setup error")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "config.json")); !os.IsNotExist(statErr) {
		t.Fatal("non-interactive setup wrote a config")
	}
}

func TestSetRewriterMode(t *testing.T) {
	cfg := &Config{}
	setRewriterMode(cfg, "t")
	if cfg.RewriterStrategy != strategyChain {
		t.Fatalf("two-way strategy = %q, want %q", cfg.RewriterStrategy, strategyChain)
	}
	cfg.RewriterStrategy = strategyChainDouble
	setRewriterMode(cfg, "t")
	if cfg.RewriterStrategy != strategyChainDouble {
		t.Fatalf("advanced chain strategy was not preserved: %q", cfg.RewriterStrategy)
	}
	setRewriterMode(cfg, "s")
	if cfg.RewriterStrategy != strategySimple {
		t.Fatalf("simple strategy = %q, want %q", cfg.RewriterStrategy, strategySimple)
	}
}

func TestReadSecretFromPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := w.WriteString("fixture\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin, oldInput := os.Stdin, setupInput
	os.Stdin, setupInput = r, bufio.NewReader(r)
	defer func() { os.Stdin, setupInput = oldStdin, oldInput }()
	if stdinIsTTY() {
		t.Fatal("pipe detected as a terminal")
	}
	if got := readSecret(); got != "fixture" {
		t.Errorf("readSecret() = %q", got)
	}
}
