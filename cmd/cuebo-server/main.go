package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cuebo/cuebo-server/internal/agents"
	"github.com/cuebo/cuebo-server/internal/agents/store"
	"github.com/cuebo/cuebo-server/internal/apptools"
	"github.com/cuebo/cuebo-server/internal/config"
	"github.com/cuebo/cuebo-server/internal/host"
	"github.com/cuebo/cuebo-server/internal/service"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) > 1 && os.Args[1] == "service" {
		return service.Run(os.Args[2:], os.Stdout)
	}
	path := flag.String("config", "config.local.json", "server configuration file")
	version := flag.Bool("version", false, "print server version")
	flag.Parse()
	if *version {
		fmt.Println(host.Version)
		return nil
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	// Respect the configured address family even for wildcard listeners.
	network := "tcp4"
	if strings.HasPrefix(cfg.Listen, "[") {
		network = "tcp6"
	}
	listener, err := net.Listen(network, cfg.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	unlock, err := host.Lock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer unlock()
	db, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer db.Close()
	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	tools, err := apptools.New(cfg.DataDir, "http://"+config.LocalAddress(listener.Addr().String()))
	if err != nil {
		return err
	}
	module, err := agents.NewModule(lifetime, cfg.Agents, db, tools)
	if err != nil {
		return err
	}
	handler, err := host.New(cfg.DataDir, module, tools)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	slog.Info("server listening", "address", listener.Addr(), "token_file", cfg.DataDir+"/token")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	select {
	case err = <-done:
	case <-sig:
	}
	shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	// Cancel native work explicitly on server shutdown, independently of HTTP observers.
	moduleErr := module.Close(shutdown)
	cancel()
	_ = server.Shutdown(shutdown)
	if moduleErr != nil {
		return moduleErr
	}
	if err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
