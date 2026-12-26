package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Rocket-Rescue-Node/credentials"
	"github.com/Rocket-Rescue-Node/rescue-api/api"
	"github.com/Rocket-Rescue-Node/rescue-api/database"
	"github.com/Rocket-Rescue-Node/rescue-api/models"
	"github.com/Rocket-Rescue-Node/rescue-api/services"
	"github.com/Rocket-Rescue-Node/rescue-api/tasks"
	"github.com/Rocket-Rescue-Node/rescue-proxy/metrics"

	"go.uber.org/zap"
)

func waitForTermination() {
	// Trap termination signals
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)

	// Block until a signal is received.
	<-c

	// Allow subsequent termination signals to quickly shut down by removing the trap.
	signal.Stop(c)
}

var logger *zap.Logger

// Logger initialization.
func initLogger(debug bool) error {
	var cfg zap.Config
	var err error

	if debug {
		cfg = zap.NewDevelopmentConfig()
	} else {
		cfg = zap.NewProductionConfig()
	}

	logger, err = cfg.Build()
	return err
}

func main() {
	var cfg config
	var err error

	// Parse command line arguments.
	if cfg, err = parseArguments(); err != nil {
		fmt.Fprintf(os.Stderr, "Error parsing command-line arguments: %v\n", err)
		os.Exit(1)
	}

	// Initialize the metrics subsystem.
	metricsHandler, err := metrics.Init("rescue_api")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing metrics handler: %v\n", err)
		os.Exit(1)
	}

	// Initialize the logger.
	if err := initLogger(cfg.Debug); err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing logger: %v\n", err)
		os.Exit(1)
	}

	// Connect to the database and initialize the database schema, if necessary.
	var db *sql.DB
	db, err = database.Open(cfg.DBPath)
	if err != nil {
		logger.Fatal("Unable to open the database connection", zap.Error(err))
	}
	defer db.Close()

	// Initialize the Credential Manager. This is used to create and verify credentials.
	cm := credentials.NewCredentialManager(cfg.CredentialSecret)
	logger.Debug("Initialized credential manager", zap.String("primary id", cm.ID().String()))

	// Background task to update the list of current Rocket Pool nodes.
	nodes := models.NewNodeRegistry(services.NodeRegistryMaxAge)
	updateNodes := tasks.NewUpdateNodesTask(
		cfg.RescueProxyAPIAddr,
		nodes,
		cfg.SecureGRPC,
		logger,
	)
	go updateNodes.Run()

	// Background task to update the list of withdrawal addresses.
	withdrawalAddresses := models.NewNodeRegistry(services.NodeRegistryMaxAge)
	updateWithdrawalAddresses := tasks.NewUpdateWithdrawalAddressesTask(
		cfg.RescueProxyAPIAddr,
		withdrawalAddresses,
		cfg.SecureGRPC,
		logger,
	)
	go updateWithdrawalAddresses.Run()

	// Services contain the business logic and are used by the API handlers.
	// Only CreateCredential is implemented for now.
	svcCfg := &services.ServiceConfig{
		DB:                   db,
		CM:                   cm,
		Nodes:                nodes,
		WithdrawalAddresses:  withdrawalAddresses,
		Logger:               logger,
		EnableSoloValidators: cfg.EnableSoloValidators,

		RescueProxyAddr:       cfg.RescueProxyAPIAddr,
		RescueProxySecureGRPC: cfg.SecureGRPC,
	}
	svc := services.NewService(svcCfg)
	if err := svc.Init(); err != nil {
		logger.Fatal("Unable to initialize the service layer", zap.Error(err))
	}

	// Create the API router.
	path := "/rescue/v1/"
	router := api.NewAPIRouter(path, svc, cfg.AllowedOrigins, logger)

	// Listen on the provided address. This listener will be used by the HTTP server.
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Unable to listen on provided address %s\n%v\n", cfg.ListenAddr, err)
		os.Exit(1)
	}

	// Listen on the metrics address.
	metricsListener, err := net.Listen("tcp", cfg.MetricsAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Unable to listen on provided metrics address %s\n%v\n", cfg.MetricsAddr, err)
		os.Exit(1)
	}

	// Spin up the HTTP server on a different goroutine, since it blocks.
	server := http.Server{
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	metricsServer := http.Server{
		Handler:           metricsHandler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	var serverWaitGroup sync.WaitGroup
	serverWaitGroup.Go(func() {
		logger.Info("Starting HTTP server", zap.String("url", cfg.ListenAddr))
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server stopped", zap.Error(err))
		}
	})
	serverWaitGroup.Go(func() {
		logger.Info("Starting metrics HTTP server", zap.String("url", cfg.MetricsAddr))
		if err := metricsServer.Serve(metricsListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics HTTP server stopped", zap.Error(err))
		}
	})

	waitForTermination()

	// Shut down both HTTP servers concurrently within a shared deadline.
	logger.Info("Received termination signal, shutting down...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	var apiShutdownErr, metricsShutdownErr error
	var shutdownWG sync.WaitGroup
	shutdownWG.Go(func() { apiShutdownErr = server.Shutdown(shutdownCtx) })
	shutdownWG.Go(func() { metricsShutdownErr = metricsServer.Shutdown(shutdownCtx) })
	shutdownWG.Wait()

	if apiShutdownErr != nil {
		logger.Error("Error shutting down HTTP server", zap.Error(apiShutdownErr))
		_ = server.Close()
	}
	if metricsShutdownErr != nil {
		logger.Error("Error shutting down metrics HTTP server", zap.Error(metricsShutdownErr))
		_ = metricsServer.Close()
	}

	// Wait for Serve loops to exit.
	serverWaitGroup.Wait()

	// Only tear down shared service/DB state after all active handlers have drained.
	if apiShutdownErr != nil || metricsShutdownErr != nil {
		logger.Error("HTTP shutdown failed; skipping shared state teardown")
		_ = logger.Sync()
		os.Exit(1)
	}

	// Shut down the service layer
	svc.Deinit()

	// Stop the background tasks
	if err = updateNodes.Stop(); err != nil {
		logger.Error("Error stopping node background tasks", zap.Error(err))
	}
	if err = updateWithdrawalAddresses.Stop(); err != nil {
		logger.Error("Error stopping withdrawal addresses background tasks", zap.Error(err))
	}

	metrics.Deinit()
	logger.Info("Shutdown complete")

	_ = logger.Sync()
}
