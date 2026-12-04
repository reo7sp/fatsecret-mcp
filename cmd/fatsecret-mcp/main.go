package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"fatsecret-mcp/internal/clients/fatsecret"
	"fatsecret-mcp/internal/domain/diary/diaryfatsecret"
	"fatsecret-mcp/internal/domain/food/foodfatsecret"
	"fatsecret-mcp/internal/domain/session"
	"fatsecret-mcp/internal/domain/session/sessionpostgres"
	"fatsecret-mcp/internal/domain/session/sessionredis"
	"fatsecret-mcp/internal/handlers"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := run(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "server failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	config, err := loadConfig()
	if err != nil {
		return fmt.Errorf("FatSecret MCP startup: load configuration: %w", err)
	}

	postgresRepo, err := sessionpostgres.OpenRepository(ctx, config.PostgreSQL)
	if err != nil {
		return fmt.Errorf("FatSecret MCP startup: open PostgreSQL session storage: %w", err)
	}
	defer postgresRepo.Close()

	err = postgresRepo.InitializeSchema(ctx)
	if err != nil {
		return fmt.Errorf("FatSecret MCP startup: initialize PostgreSQL session storage: %w", err)
	}

	redisRepo, err := sessionredis.OpenRepository(ctx, config.Redis)
	if err != nil {
		return fmt.Errorf("FatSecret MCP startup: open Redis session locks: %w", err)
	}
	defer redisRepo.Close()

	fatsecretClient := fatsecret.NewClient(config.FatSecret, nil)
	sessionUsecase := session.NewUsecase(postgresRepo, redisRepo, fatsecretClient, config.Handlers.PublicURL)
	foodUsecase := foodfatsecret.NewUsecase(fatsecretClient)
	diaryUsecase := diaryfatsecret.NewUsecase(fatsecretClient, foodUsecase)

	httpHandler := handlers.New(config.Handlers, postgresRepo, diaryUsecase, foodUsecase, sessionUsecase,
		fatsecretClient.InstrumentHTTP(), postgresRepo.Metrics(), redisRepo.Metrics(),
	)

	server := &http.Server{
		Addr:              config.HTTPAddr,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelError),
		Handler:           httpHandler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpReadTimeout + config.Handlers.MCPOperationTimeout,
		IdleTimeout:       60 * time.Second,
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	slog.InfoContext(ctx, "starting HTTP server", "addr", config.HTTPAddr)
	err = server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		return nil
	}

	return fmt.Errorf("FatSecret MCP startup: listen on %s: %w", config.HTTPAddr, err)
}
