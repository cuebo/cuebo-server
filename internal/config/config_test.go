package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestListenAndLocalAddress(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	for _, tt := range []struct{ listen, local string }{
		{"", "127.0.0.1:7340"},
		{"127.0.0.1:0", "127.0.0.1:0"},
		{"0.0.0.0:7340", "127.0.0.1:7340"},
		{"[::]:7340", "[::1]:7340"},
		{"192.168.1.8:9000", "192.168.1.8:9000"},
		{"[fd00::8]:9000", "[fd00::8]:9000"},
		{"0.0.0.0", ""}, {"0.0.0.0:65536", ""}, {"0.0.0.0:http", ""}, {":7340", ""},
	} {
		t.Run(tt.listen, func(t *testing.T) {
			data, err := json.Marshal(Config{Listen: tt.listen, Agents: []Agent{{ID: "codex", Backend: "codex", Workspace: dir}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tt.local == "" {
				if err == nil {
					t.Fatalf("accepted invalid address %q", tt.listen)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.listen != "" && cfg.Listen != tt.listen {
				t.Fatalf("listen changed to %q", cfg.Listen)
			}
			if got := LocalAddress(cfg.Listen); got != tt.local {
				t.Fatalf("local address = %q, want %q", got, tt.local)
			}
		})
	}
}
