package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ghostlou1043/oracle-keep-free/internal/keepalive"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	c, err := keepalive.LoadConfig()
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || (os.Args[1] != "healthcheck" && os.Args[1] != "status") {
			logger.Error("usage: keepalive [healthcheck|status]")
			os.Exit(2)
		}
		if os.Args[1] == "status" {
			budget, err := keepalive.LoadBudget(c)
			if err != nil {
				logger.Error("read daily budget", "error", err)
				os.Exit(1)
			}
			encoder := json.NewEncoder(os.Stdout)
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(budget.Summary(time.Now())); err != nil {
				logger.Error("write status", "error", err)
				os.Exit(1)
			}
			return
		}
		if err := keepalive.Healthcheck(c, time.Now()); err != nil {
			logger.Error("unhealthy", "error", err)
			os.Exit(1)
		}
		return
	}
	if runtimeUnsupported() {
		logger.Error("host CPU monitoring requires Linux")
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := keepalive.Run(ctx, c, logger); err != nil {
		logger.Error("fatal", "error", err)
		os.Exit(1)
	}
}
