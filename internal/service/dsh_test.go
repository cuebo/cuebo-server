package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cuebo/cuebo-server/internal/config"
)

func TestConfigureDSHNodeForManagedService(t *testing.T) {
	root, workspace, bin := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	dsh := filepath.Join(bin, "dsh")
	node := filepath.Join(bin, "node")
	if err := os.WriteFile(dsh, []byte("#!/usr/bin/env node\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := Configure(root, "deepseek", workspace, 7340); err == nil {
		t.Fatal("npm dsh was configured without Node.js")
	}
	if err := os.WriteFile(node, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		if err := Configure(root, "deepseek", workspace, 7340); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(filepath.Join(root, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Agents) != 1 || cfg.Agents[0].Command != dsh || cfg.Agents[0].DSHNode != want {
			t.Fatalf("unexpected managed agent configuration: %+v", cfg.Agents)
		}
	}
	check(node)
	// Switching to a standalone launcher must clear the previous interpreter.
	if err := os.WriteFile(dsh, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	check("")
}
