package main

import (
	"context"
	_ "embed"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"xpost/internal/app"
	"xpost/internal/logging"
)

var version = ""

//go:embed artifact-build.txt
var artifact string

func main() {
	os.Exit(run())
}

func withRuntimeIdentity(logger *slog.Logger, cfg app.Config, instanceID int, runtimeVersion string) *slog.Logger {
	return logger.With("build", cfg.Build, "source_commit", cfg.SourceCommit, "run_id", cfg.DeployRunID,
		"instance_id", instanceID, "runtime", runtimeVersion)
}

func run() int {
	logger := logging.Init(os.Stdout)
	cfg := app.ConfigFromEnv()
	if version != "" {
		cfg.Version = version
	}
	identity := strings.Fields(artifact)
	if len(identity) == 3 && identity[0] != "dev" {
		cfg.Build, cfg.ArtifactDigest = identity[0], identity[2]
		cfg.SourceCommit = identity[1]
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger = withRuntimeIdentity(logger, cfg, os.Getpid(), runtime.Version())
	logging.SetDefault(logger)
	slog.SetDefault(logger)
	address := ":" + cfg.Port
	if bind := strings.TrimSpace(os.Getenv("LISTEN_HOST")); bind != "" {
		address = net.JoinHostPort(bind, cfg.Port)
	}
	logger.Info("HTTP binding", "event", "process.bind.start", "outcome", "started")
	listener, err := net.Listen("tcp", address)
	if err != nil {
		logger.Error("HTTP bind failed", "event", "process.bind.finish", "outcome", "failed",
			"error_class", "PROCESS_BIND_FAILED", "addr", address, "error", err.Error())
		return 1
	}
	defer listener.Close()
	handler := app.New(cfg)
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Bound slow/stalled responses and streaming writes. Individual video
		// streams also set their own 5-minute deadline; cold parses finish well
		// inside this window.
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  90 * time.Second,
	}

	ready := make(chan error, 1)
	go func() { ready <- server.Serve(listener) }()
	logger.Info("HTTP listening", "event", "process.bind.finish", "outcome", "listening", "addr", listener.Addr().String())
	select {
	case err := <-ready:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server stopped unexpectedly", "event", "process.exit", "outcome", "failed",
				"error_class", "PROCESS_SERVE_FAILED", "error", err.Error())
			// A failed listener cannot serve new work. Cancel application I/O
			// before returning to main.
			exitCtx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = handler.Shutdown(exitCtx)
			return 1
		}
	case <-ctx.Done():
	}
	logger.Info("Shutdown requested", "event", "process.shutdown.start", "outcome", "started")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	handler.StopAdmission()
	httpDone := make(chan error, 1)
	go func() { httpDone <- server.Shutdown(shutdownCtx) }()
	appErr := handler.Shutdown(shutdownCtx)
	if err := errors.Join(appErr, <-httpDone); err != nil {
		logger.Error("Shutdown incomplete", "event", "process.shutdown.finish", "outcome", "failed",
			"error_class", "PROCESS_SHUTDOWN_FAILED", "error", err.Error())
		return 1
	}
	logger.Info("Shutdown completed", "event", "process.shutdown.finish", "outcome", "complete")
	return 0
}
