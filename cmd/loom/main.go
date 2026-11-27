package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"loom"
)

func main() {
	if err := loom.LoadDotEnv(".env"); err != nil {
		fmt.Fprintf(os.Stderr, "dotenv error: %v\n", err)
		os.Exit(2)
	}
	configPath := flag.String("config", "./hosts.yaml", "path to structured hosts YAML (example: --config ./hosts.yaml)")
	listen := flag.String("listen", "0.0.0.0:4567", "HTTP listen address")
	flag.Parse()
	cfg, err := loom.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(2)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	manager, err := loom.NewManager(cfg, loom.ManagerOptions{})
	if err != nil {
		logger.Error("manager initialization failed", "error", err)
		os.Exit(2)
	}
	server, err := loom.NewServer(manager, logger)
	if err != nil {
		logger.Error("server initialization failed", "error", err)
		os.Exit(2)
	}
	logger.Info("loom login token generated", "token", server.Token, "login", "http://"+*listen+"/login", "listen", *listen)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	manager.Start(ctx)
	httpServer := &http.Server{Addr: *listen, Handler: server.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		manager.Stop()
	}()
	logger.Info("loom head listening", "address", *listen)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("http server stopped", "error", err)
		os.Exit(1)
	}
}
