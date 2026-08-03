package cmd

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/plate-platform/cost-api/api"
	"github.com/plate-platform/cost-api/config"
	"github.com/plate-platform/cost-api/drivers"
	"github.com/spf13/cobra"
)

var (
	configFile string
	port       int
)

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the cost-api server",
	Run: func(cmd *cobra.Command, args []string) {
		runServer(cmd)
	},
}

func init() {
	serveCmd.Flags().StringVarP(&configFile, "config", "c", "config.yaml", "Config file path")
	serveCmd.Flags().IntVarP(&port, "port", "p", 0, "Server port (overrides config.yaml)")
}

func runServer(cmd *cobra.Command) {
	cfg, err := config.LoadConfig(configFile)
	if err != nil {
		fmt.Printf("Warning: Could not load config file %s: %v\n", configFile, err)
		cfg = config.DefaultConfig()
	}

	if cmd.Flags().Changed("port") {
		cfg.Server.Port = port
	}

	if cfg.Database.PostgresDSN == "" {
		fmt.Fprintln(os.Stderr, "FATAL: POSTGRES_DSN (or DATABASE_URL) must be set; cost-api is the canonical ledger and has no in-memory fallback")
		os.Exit(1)
	}

	if err := drivers.RunMigrations(cfg.Database.PostgresDSN); err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: migrations failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Migrations applied")

	db, err := drivers.OpenDB(cfg.Database.PostgresDSN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: open db: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	server := api.NewServer(cfg, db)

	addr := fmt.Sprintf(":%d", cfg.Server.Port)
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           server.Router(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		<-sigChan

		fmt.Println("\nShutting down server...")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	}()

	fmt.Printf("cost-api started on port %d\n", cfg.Server.Port)
	fmt.Printf("Docs: http://localhost:%d/docs\n", cfg.Server.Port)

	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "Server error: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("Server exited")
}
