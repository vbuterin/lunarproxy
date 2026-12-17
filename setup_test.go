package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// answerSetup feeds input to the wizard prompts in ask. A wizard that keeps
// re-prompting on EOF would hang, so it fails after a timeout instead.
func answerSetup(t *testing.T, input string, ask func()) {
	t.Helper()
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	oldInput, oldStdin, oldStdout := setupInput, os.Stdin, os.Stdout
	setupInput, os.Stdin, os.Stdout = bufio.NewReader(strings.NewReader(input)), devNull, devNull
	defer func() { setupInput, os.Stdin, os.Stdout = oldInput, oldStdin, oldStdout }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ask()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("setup still prompting after input %q", input)
	}
}

func TestSetupRejectedAnswerKeepsDefault(t *testing.T) {
	cfg := &Config{}
	answerSetup(t, "t\nN\n\n", func() { askTransport(cfg) })
	if cfg.TorAddr != "127.0.0.1:9050" {
		t.Fatalf("Tor address after a typo and Enter = %q", cfg.TorAddr)
	}

	cfg = &Config{TorAddr: "127.0.0.1:9150"}
	answerSetup(t, "t\nN\n\n", func() { askTransport(cfg) })
	if cfg.TorAddr != "127.0.0.1:9150" {
		t.Fatalf("saved Tor address after a typo and Enter = %q", cfg.TorAddr)
	}

	exe, _ := os.Executable()
	cfg = &Config{ShadenetAddr: "127.0.0.1:8119", ShadenetToken: "k", ShadenetDir: t.TempDir(), ShadenetBin: exe}
	answerSetup(t, "s\nN\n\n\n\n\n", func() { askTransport(cfg) })
	if cfg.ShadenetAddr != "127.0.0.1:8119" {
		t.Fatalf("saved ShadeNet address after a typo and Enter = %q", cfg.ShadenetAddr)
	}

	cfg = &Config{ZKAPIConfigDir: t.TempDir(), ZKAPIBin: exe}
	answerSetup(t, "\n/nonexistent/zkapi-clientd\n\n\n", func() { askZKAPIProfile(cfg) })
	if cfg.ZKAPIBin != exe {
		t.Fatalf("saved zkapi binary after a typo and Enter = %q", cfg.ZKAPIBin)
	}

	cfg = &Config{DirectAPIURL: "https://api.openai.com"}
	answerSetup(t, "n\nhttp://example.com/v1\n\n\n", func() { askZKAPI(cfg) })
	if cfg.DirectAPIURL != "https://api.openai.com" {
		t.Fatalf("saved direct URL after a typo and Enter = %q", cfg.DirectAPIURL)
	}

	cfg = &Config{RewriterURL: "http://127.0.0.1:8013", RewriterModel: "m"}
	answerSetup(t, "y\nhttp://example.com\n\n\n\n\n\n", func() { askRewriter(cfg) })
	if cfg.RewriterURL != "http://127.0.0.1:8013" {
		t.Fatalf("saved rewriter URL after a typo and Enter = %q", cfg.RewriterURL)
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
