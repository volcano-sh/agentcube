/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package router

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/agentcube/pkg/router/e2b"
	"github.com/volcano-sh/agentcube/pkg/store"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c" //nolint:staticcheck // Preserve HTTP/1.1 Upgrade support; net/http.Protocols only supports prior-knowledge h2c.
)

// Server is the main structure for Router apiserver
type Server struct {
	config         *Config
	engine         *gin.Engine
	httpServer     *http.Server
	sessionManager SessionManager
	storeClient    store.Store
	httpTransport  *http.Transport // Reusable HTTP transport for connection pooling
	jwtManager     *JWTManager     // JWT manager for signing requests to sandboxes
	oidcValidator  *OIDCValidator  // nil when external auth is disabled
	e2bHandler     *e2b.Handler    // built-in E2B handler
}

// NewServer creates a new Router API server instance
func NewServer(config *Config) (*Server, error) {
	if config == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}

	// Set default values for concurrency settings
	if config.MaxConcurrentRequests <= 0 {
		config.MaxConcurrentRequests = 1000 // Default limit
	}
	if config.InitialConnectRetryCount < 0 {
		config.InitialConnectRetryCount = 0
	}
	if config.InitialConnectRetryInterval <= 0 {
		config.InitialConnectRetryInterval = 200 * time.Millisecond
	}

	// Initialize JWT manager for signing requests to sandboxes.
	jwtManager, err := NewJWTManager()
	if err != nil {
		return nil, fmt.Errorf("failed to create JWT manager: %w", err)
	}

	// Try to load existing keys from secret or store new ones
	if err := jwtManager.TryStoreOrLoadJWTKeySecret(context.Background()); err != nil {
		return nil, fmt.Errorf("failed to store/load JWT key secret: %w", err)
	}
	klog.Info("JWT manager initialized successfully")

	wmClient, err := newWorkloadManagerClient(&config.MTLSConfig, jwtManager)
	if err != nil {
		return nil, fmt.Errorf("failed to create session manager: %w", err)
	}
	sessionManager := newSessionManagerWithClient(store.Storage(), wmClient)

	// Set Gin mode based on environment
	if config.Debug {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}

	// Create a reusable HTTP transport for connection pooling
	httpTransport := &http.Transport{
		// Fail fast on an unreachable sandbox instead of waiting for the OS
		// connect timeout. The same bound applies to the preflight dial.
		DialContext:        (&net.Dialer{Timeout: config.InitialConnectRetryInterval}).DialContext,
		IdleConnTimeout:    0,
		DisableCompression: false,
	}

	server := &Server{
		config:         config,
		sessionManager: sessionManager,
		storeClient:    store.Storage(),
		httpTransport:  httpTransport,
		jwtManager:     jwtManager,
		e2bHandler:     e2b.NewHandler(store.Storage(), wmClient),
	}

	// Initialize OIDC validator when issuer URL is configured.
	if config.JWTIssuerURL != "" {
		if config.JWTRoleClaim == "" {
			return nil, fmt.Errorf("--jwt-role-claim is required when --jwt-issuer-url is set")
		}
		if config.JWTRequiredRole == "" {
			return nil, fmt.Errorf("--jwt-required-role is required when --jwt-issuer-url is set")
		}
		oidcCfg := OIDCConfig{
			IssuerURL:  config.JWTIssuerURL,
			Audience:   config.JWTAudience,
			RolesClaim: config.JWTRoleClaim,
		}
		validator, err := NewOIDCValidator(context.Background(), oidcCfg)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize OIDC validator: %w", err)
		}
		server.oidcValidator = validator
		klog.Infof("External authentication enabled: issuer=%s, audience=%s, roleClaim=%s, requiredRole=%s",
			config.JWTIssuerURL, config.JWTAudience, config.JWTRoleClaim, config.JWTRequiredRole)
	}

	// Setup routes
	server.setupRoutes()

	return server, nil
}

// concurrencyLimitMiddleware limits the number of concurrent requests
func (s *Server) concurrencyLimitMiddleware() gin.HandlerFunc {
	concurrency := make(chan struct{}, s.config.MaxConcurrentRequests)
	return func(c *gin.Context) {
		// Try to acquire a slot in the semaphore
		select {
		case concurrency <- struct{}{}:
			// Successfully acquired a slot, continue processing
			defer func() {
				// Release the slot when done
				<-concurrency
			}()
			c.Next()
		default:
			// No slots available, return 429 Too Many Requests
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error": "server overloaded, please try again later",
				"code":  "SERVER_OVERLOADED",
			})
			c.Abort()
		}
	}
}

// setupRoutes configures HTTP routes using Gin
func (s *Server) setupRoutes() {
	s.engine = gin.New()

	// Health check endpoints (no authentication required, no concurrency limit)
	s.engine.GET("/health/live", s.handleHealthLive)
	s.engine.GET("/health/ready", s.handleHealthReady)

	// API v1 routes with concurrency limiting
	v1 := s.engine.Group("/v1")
	// Add middleware
	v1.Use(gin.Logger())
	v1.Use(gin.Recovery())
	// External auth: validate OIDC JWT (no-op when oidcValidator is nil)
	v1.Use(s.oidcAuthMiddleware())
	// RBAC: require the configured role (only when auth is enabled)
	if s.oidcValidator != nil {
		v1.Use(requireRole(s.config.JWTRequiredRole))
	}
	v1.Use(s.concurrencyLimitMiddleware()) // Apply concurrency limit to API routes

	// Agent invoke requests (support GET/POST, since downstream uses these methods)
	v1.GET("/namespaces/:namespace/agent-runtimes/:name/invocations/*path", s.handleAgentInvoke)
	v1.POST("/namespaces/:namespace/agent-runtimes/:name/invocations/*path", s.handleAgentInvoke)

	// Code interpreter invoke requests (support GET/POST, since downstream uses GET for file download)
	v1.GET("/namespaces/:namespace/code-interpreters/:name/invocations/*path", s.handleCodeInterpreterInvoke)
	v1.POST("/namespaces/:namespace/code-interpreters/:name/invocations/*path", s.handleCodeInterpreterInvoke)

	// Built-in E2B control-plane routes (disabled when OIDC auth is enabled until E2B API key auth lands)
	if s.e2bEnabled() {
		s.e2bHandler.RegisterRoutes(s.engine)
	}
}

func (s *Server) e2bEnabled() bool {
	return s.e2bHandler != nil && s.oidcValidator == nil
}

func (s *Server) newHTTPServer(addr string) *http.Server {
	// Create HTTP/2 server for better performance
	h2s := &http2.Server{} //nolint:staticcheck // h2c.NewHandler needs x/net/http2.Server to support HTTP/1.1 Upgrade.

	// Wrap handler with h2c for HTTP/2 cleartext support
	var handler http.Handler = s.engine
	if s.e2bEnabled() {
		handler = s.e2bHandler.WithDataPlane(handler, s.httpTransport)
	}
	h2cHandler := h2c.NewHandler(handler, h2s) //nolint:staticcheck // Preserve HTTP/1.1 Upgrade support.

	return &http.Server{
		Addr:              addr,
		Handler:           h2cHandler,
		ReadHeaderTimeout: 30 * time.Second, // Guard against slow headers without cutting off streaming or large bodies
		IdleTimeout:       90 * time.Second, // golang http default transport's idletimeout is 90s
	}
}

// Start starts the Router API server
func (s *Server) Start(ctx context.Context) error {
	// The store client connects lazily, so check it before serving traffic.
	if err := s.storeClient.Ping(ctx); err != nil {
		return fmt.Errorf("failed to ping store: %w", err)
	}
	klog.Info("kv store Ping check successfully")

	addr := ":" + s.config.Port
	s.httpServer = s.newHTTPServer(addr)

	// Listen for shutdown signal in goroutine
	go func() {
		<-ctx.Done()
		klog.Info("Shutting down Router server...")
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := s.httpServer.Shutdown(shutdownCtx); err != nil {
			klog.Errorf("Server shutdown error: %v", err)
		}
		if s.sessionManager != nil {
			_ = s.sessionManager.Close()
		}
	}()

	klog.Infof("Router server listening on %s", addr)

	// Start HTTP or HTTPS server
	var err error
	if s.config.EnableTLS {
		if s.config.TLSCert == "" || s.config.TLSKey == "" {
			return fmt.Errorf("TLS enabled but cert/key not provided")
		}
		err = s.httpServer.ListenAndServeTLS(s.config.TLSCert, s.config.TLSKey)
	} else {
		err = s.httpServer.ListenAndServe()
	}

	if err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
