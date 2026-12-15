package main

import (
	"path/filepath"
	"testing"
)

// A persisted snapshot belongs to the upstream it was fetched from.
func TestModelsCachePathIsPerUpstream(t *testing.T) {
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	paths := map[string]string{}
	for _, upstream := range []string{
		"direct https://api.one.example",
		"direct https://api.two.example",
		"zkapi mainnet 127.0.0.1:8791",
		"zkapi testnet 127.0.0.1:8791",
	} {
		path := modelsCachePath(upstream)
		if path != modelsCachePath(upstream) {
			t.Fatalf("path for %q is not stable", upstream)
		}
		if filepath.Dir(path) != filepath.Dir(defaultConfigPath()) {
			t.Errorf("snapshot for %q is not next to the config: %s", upstream, path)
		}
		if other, taken := paths[path]; taken {
			t.Errorf("%q and %q share the snapshot %s", upstream, other, path)
		}
		paths[path] = upstream
	}
}
