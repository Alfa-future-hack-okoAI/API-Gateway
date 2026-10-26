package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"alfa-future-hack/api-gateway/internal/gateway"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := gateway.LoadConfig()
	if err != nil {
		logger.Error("invalid gateway configuration", "error", err.Error())
		os.Exit(2)
	}

	apiGateway, err := gateway.NewGateway(cfg, logger)
	if err != nil {
		logger.Error("invalid gateway configuration", "error", err.Error())
		os.Exit(2)
	}
	defer apiGateway.Close()

	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           apiGateway,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		logger.Error("gateway listener failed", "error", err.Error())
		os.Exit(1)
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	logger.Info("gateway listening", "addr", cfg.ListenAddr)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	select {
	case sig := <-signals:
		logger.Info("gateway shutdown requested", "signal", sig.String())
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("gateway server stopped", "error", err.Error())
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		logger.Error("graceful shutdown timed out", "error", err.Error())
		_ = server.Close()
	}
}
