// Package app boots the goacos HTTP server.
package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/halfking/goacos/internal/api"
	"github.com/halfking/goacos/internal/config"
	"github.com/halfking/goacos/internal/core"
	"github.com/halfking/goacos/internal/gateway"
	"github.com/halfking/goacos/internal/storage"
)

// RunServer opens the database (auto-create + schema + seed + migrations), then
// serves two surfaces until interrupted: the Nacos-compatible API and, when
// enabled, the gateway data plane.
func RunServer(cfg *config.Config) error {
	if err := cfg.ValidateAuth(); err != nil {
		return err
	}
	var casdoor api.ScopedAuthorizer
	if cfg.AuthProvider == "casdoor" {
		authorizer, err := core.NewCasdoorAuthorizer(cfg.Casdoor)
		if err != nil {
			return err
		}
		casdoor = authorizer
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	openCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	st, err := storage.Open(openCtx, cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	slog.Info("attached to database", "dialect", st.Dialect(), "addr", cfg.MySQLAddr(), "db", cfg.MySQLDB)

	hub, err := core.NewConfigHub(openCtx, st)
	if err != nil {
		if !errors.Is(err, storage.ErrConfigHeldByPeer) {
			return err
		}
		// Another live instance owns the database-level config lock. This
		// process stays up as a standby: the config plane answers 503 until
		// it takes the lock over, and the supervisor below takes it over as
		// soon as the peer releases it. Any other reason for an inactive
		// config instance is a deployment fault and must fail fast.
		hub = core.NewStandbyConfigHub(st)
		slog.Warn("config lock held by another instance; serving as standby")
	}
	// The config lock lives on one database session. A database restart or a
	// session reset destroys it, and without this supervisor the only
	// recovery would be restarting the process.
	core.StartConfigOwnershipSupervisor(ctx, st, hub)
	auth := core.NewAuthService(cfg, st)

	// The gateway is built before the API server so a routing or certificate
	// problem is reported at startup rather than discovered by the first
	// visitor. It is a separate surface on separate ports: the Nacos API keeps
	// answering on its own port for stock clients either way.
	var gw *gateway.Gateway
	if cfg.GatewayEnabled {
		gw, err = gateway.New(openCtx, cfg, st)
		if err != nil {
			return err
		}
	}

	srv := &api.Server{Cfg: cfg, ST: st, Hub: hub, Auth: auth, Casdoor: casdoor, Started: time.Now()}
	if gw != nil {
		srv.Gateway = gw
	}
	core.StartNamingSweeper(ctx, st, cfg)

	if gw != nil {
		go func() {
			if err := gw.Run(ctx); err != nil {
				slog.Error("gateway stopped", "error", err)
			}
		}()
	}

	httpSrv := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()
	slog.Info("listening", "addr", cfg.Addr(), "auth_enabled", cfg.AuthEnabled,
		"console", "/nacos/index.html")
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	slog.Info("shutdown complete")
	return nil
}
