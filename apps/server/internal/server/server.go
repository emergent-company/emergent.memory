package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/uptrace/bun"
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/proxytrust"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

var Module = fx.Module("server",
	fx.Provide(NewEcho),
	fx.Invoke(StartServer),
)

// EchoParams are the dependencies for creating an Echo instance
type EchoParams struct {
	fx.In

	Config     *config.Config
	Log        *slog.Logger
	HTTPLogger *logger.HTTPLogger
}

// NewEcho creates and configures an Echo instance
func NewEcho(p EchoParams) *echo.Echo {
	cfg := p.Config
	log := p.Log
	httpLogger := p.HTTPLogger

	e := echo.New()

	// Configure Echo. v5 has no Debug/HideBanner/HidePort knobs: the startup
	// banner is gone and error verbosity is decided by our HTTPErrorHandler.
	// Logger is the app's slog logger so echo's own diagnostics (recovered
	// panics, response-write errors) land in the same stream.
	e.Logger = log

	// Client-IP trust is explicit and configured, not left to a framework
	// default. echo v5's RealIP() would report the socket peer with no
	// extractor, but its ExtractIPFromXFFHeader() with no options still trusts
	// loopback/private/link-local peers — the shape of GHSA-246p-cpwv-v3jq /
	// GHSA-99jh-6h7p-pp36. With TRUSTED_PROXY_CIDRS set, X-Forwarded-For is
	// resolved to the right-most untrusted hop; unset fails closed to the
	// socket peer address. NewConfig rejects malformed CIDRs, so the error
	// branch below only guards direct NewEcho callers (tests).
	ipExtractor, ipTrustMode, err := proxytrust.New(cfg.TrustedProxyCIDRs)
	if err != nil {
		log.Error("invalid TRUSTED_PROXY_CIDRS; failing closed to the direct peer IP", logger.Error(err))
		ipExtractor, ipTrustMode = echo.ExtractIPDirect(), proxytrust.DirectMode
	}
	e.IPExtractor = ipExtractor
	log.Info("client IP trust", slog.String("mode", ipTrustMode))

	// Custom error handler matching NestJS format
	e.HTTPErrorHandler = apperror.HTTPErrorHandler(log)

	// Pre-middleware
	e.Pre(middleware.RemoveTrailingSlash())

	// Middleware stack
	e.Use(
		// CORS - AllowOriginFunc returns the requesting origin to support credentials
		middleware.CORSWithConfig(middleware.CORSConfig{
			UnsafeAllowOriginFunc: func(c *echo.Context, origin string) (string, bool, error) {
				// Allow all origins but echo the specific origin (not wildcard)
				// This is required when AllowCredentials is true.
				return origin, true, nil
			},
			AllowCredentials: true,
			AllowMethods:     []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions},
			AllowHeaders:     []string{echo.HeaderOrigin, echo.HeaderContentType, echo.HeaderAccept, echo.HeaderAuthorization, echo.HeaderCacheControl, "X-Project-ID", "X-View-As-User-ID"},
		}),

		// Request ID
		middleware.RequestID(),

		// Request logging (skip health endpoints)
		middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
			Skipper: func(c *echo.Context) bool {
				path := c.Request().URL.Path
				return path == "/health" || path == "/healthz" || path == "/ready"
			},
			LogURI:       true,
			LogStatus:    true,
			LogLatency:   true,
			LogMethod:    true,
			LogRequestID: true,
			LogValuesFunc: func(c *echo.Context, v middleware.RequestLoggerValues) error {
				attrs := []any{
					slog.String("method", v.Method),
					slog.String("uri", v.URI),
					slog.Int("status", v.Status),
					slog.Duration("latency", v.Latency),
					slog.String("request_id", v.RequestID),
				}
				if v.Error != nil {
					attrs = append(attrs, logger.Error(v.Error))
					log.Error("request failed", attrs...)
				} else {
					log.Info("request", attrs...)
				}

				// Also log to HTTP log file
				req := c.Request()
				ip := c.RealIP()
				userAgent := req.UserAgent()
				httpLogger.LogRequest(ip, v.Method, v.URI, v.Status, v.Latency, userAgent, v.RequestID)

				return nil
			},
		}),

		// Recover from panics. v5's RecoverConfig has no LogErrorFunc hook: the
		// middleware logs the panic (with stack) through e.Logger, which is the
		// app's slog logger set above, and hands the error to HTTPErrorHandler.
		middleware.RecoverWithConfig(middleware.RecoverConfig{}),
	)

	return e
}

// StartServer starts the HTTP server with graceful shutdown.
//
// Shutdown ordering (issue #1481): fx runs lifecycle OnStop hooks in REVERSE
// order of registration, and registration order follows dependency construction
// order. The `db *bun.DB` parameter is therefore REQUIRED, not incidental: it
// forces fx to construct the database before this invoke runs, so the server's
// OnStop hook is registered AFTER the database's and consequently runs FIRST.
// That guarantees the HTTP server drains in-flight requests (up to
// cfg.ShutdownTimeout) before bun/the pgx pool are closed. Without the
// dependency the server hook could register first and the pool would close
// underneath live handlers ("database is closed"). Do not remove it.
func StartServer(lc fx.Lifecycle, e *echo.Echo, db *bun.DB, cfg *config.Config, log *slog.Logger) {
	log = log.With(logger.Scope("server"))

	// echo v5 has no Echo.StartServer/Echo.Shutdown: the Echo value is an
	// http.Handler, so the server owns its own listener and graceful shutdown.
	server := &http.Server{
		Addr:         fmt.Sprintf("%s:%d", cfg.ServerAddress, cfg.ServerPort),
		Handler:      e,
		ReadTimeout:  cfg.ReadTimeout,
		WriteTimeout: cfg.WriteTimeout,
		IdleTimeout:  cfg.IdleTimeout,
	}

	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			log.Info("starting HTTP server",
				slog.String("address", server.Addr),
				slog.String("environment", cfg.Environment),
				slog.Int("db_max_open_conns", db.Stats().MaxOpenConnections),
			)

			// Start server in goroutine
			go func() {
				if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
					log.Error("server error", logger.Error(err))
				}
			}()

			return nil
		},
		OnStop: func(ctx context.Context) error {
			log.Info("shutting down HTTP server")

			// Create shutdown context with timeout
			shutdownCtx, cancel := context.WithTimeout(ctx, cfg.ShutdownTimeout)
			defer cancel()

			return server.Shutdown(shutdownCtx)
		},
	})
}
