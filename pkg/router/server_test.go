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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/volcano-sh/agentcube/pkg/router/e2b"
)

func setupTestEnv(t *testing.T) {
	t.Helper()
	os.Setenv("REDIS_ADDR", "localhost:6379")
	os.Setenv("REDIS_PASSWORD", "test-password")
	os.Setenv("WORKLOAD_MANAGER_URL", "http://localhost:8080")
	t.Cleanup(func() {
		os.Unsetenv("REDIS_ADDR")
		os.Unsetenv("REDIS_PASSWORD")
		os.Unsetenv("WORKLOAD_MANAGER_URL")
	})
}
func TestNewServer(t *testing.T) {
	// Set required environment variables for tests
	setupTestEnv(t)
	tests := []struct {
		name    string
		config  *Config
		wantErr bool
	}{
		{
			name:    "nil config",
			config:  nil,
			wantErr: true,
		},
		{
			name: "valid config with defaults",
			config: &Config{
				Port: "8080",
			},
			wantErr: false,
		},
		{
			name: "valid config with custom values",
			config: &Config{
				Port:                  "9090",
				MaxConcurrentRequests: 500,
				Debug:                 true,
			},
			wantErr: false,
		},
		{
			name: "config with TLS enabled",
			config: &Config{
				Port:      "8443",
				EnableTLS: true,
				TLSCert:   "/path/to/cert.pem",
				TLSKey:    "/path/to/key.pem",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, err := NewServer(tt.config)

			if (err != nil) != tt.wantErr {
				t.Errorf("NewServer() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr {
				// Verify server was created
				if server == nil {
					t.Error("Expected non-nil server")
					return
				}

				// Verify config was set
				if server.config != tt.config {
					t.Error("Server config was not set correctly")
				}

				// Verify session manager was created
				if server.sessionManager == nil {
					t.Error("Session manager was not created")
				}

				// Verify store client was created
				if server.storeClient == nil {
					t.Error("Store client was not created")
				}

				// Verify default values were set
				if server.config.MaxConcurrentRequests <= 0 {
					t.Error("MaxConcurrentRequests should have been set to default")
				}
			}
		})
	}
}

func TestServer_DefaultValues(t *testing.T) {
	// Set required environment variables for tests
	setupTestEnv(t)

	config := &Config{
		Port: "8080",
		// Leave other values as zero to test defaults
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	// Test default values
	if server.config.MaxConcurrentRequests != 1000 {
		t.Errorf("Expected default MaxConcurrentRequests 1000, got %d", server.config.MaxConcurrentRequests)
	}
}

func TestServer_ConcurrencyLimitMiddleware(t *testing.T) {
	// Set required environment variables for tests
	setupTestEnv(t)

	config := &Config{
		Port:                  "8080",
		MaxConcurrentRequests: 2, // Small limit for testing
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	middleware := server.concurrencyLimitMiddleware()

	// Test that middleware function was created
	if middleware == nil {
		t.Error("Expected non-nil middleware function")
	}

	// Note: Testing the actual middleware behavior would require setting up
	// a full HTTP test environment, which is beyond the scope of unit tests.
	// Integration tests would be more appropriate for testing middleware behavior.
}

func TestServer_SetupRoutes(t *testing.T) {
	// Set required environment variables for tests
	setupTestEnv(t)

	config := &Config{
		Port: "8080",
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	// Verify that engine was created during setupRoutes
	if server.engine == nil {
		t.Error("Expected non-nil Gin engine after setupRoutes")
	}

	// Note: Testing specific routes would require HTTP testing,
	// which is more appropriate for integration tests.
}

func TestServer_StartContext(t *testing.T) {
	// Set required environment variables for tests
	setupTestEnv(t)

	config := &Config{
		Port: "0", // Use port 0 to let the OS assign a free port
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	// Test context cancellation
	ctx, cancel := context.WithCancel(context.Background())

	// Start server in goroutine
	errChan := make(chan error, 1)
	go func() {
		err := server.Start(ctx)
		errChan <- err
	}()

	// Give server a moment to start
	time.Sleep(100 * time.Millisecond)

	// Cancel context to trigger shutdown
	cancel()

	// Wait for server to shutdown
	select {
	case err := <-errChan:
		// Server should shutdown gracefully, error might be http.ErrServerClosed
		if err != nil && err.Error() != "http: Server closed" {
			t.Errorf("Unexpected error during shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Server did not shutdown within timeout")
	}
}

func allocateFreePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to find free port: %v", err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()
	if err != nil {
		t.Fatalf("Failed to parse listener address: %v", err)
	}
	return port
}

func waitForServerReady(t *testing.T, client *http.Client, port string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err := client.Get("http://127.0.0.1:" + port + "/health/live")
		if err == nil {
			_ = resp.Body.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Server did not become ready before deadline: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestServer_StartWaitsForInFlightRequests(t *testing.T) {
	setupTestEnv(t)

	port := allocateFreePort(t)
	server, err := NewServer(&Config{Port: port})
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	requestStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	server.engine.GET("/inflight", func(c *gin.Context) {
		close(requestStarted)
		<-releaseHandler
		c.Status(http.StatusOK)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	startDone := make(chan error, 1)
	go func() {
		startDone <- server.Start(ctx)
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	waitForServerReady(t, client, port)

	reqStatusCh := make(chan int, 1)
	go func() {
		resp, reqErr := client.Get("http://127.0.0.1:" + port + "/inflight")
		if reqErr != nil {
			reqStatusCh <- -1
			return
		}
		_ = resp.Body.Close()
		reqStatusCh <- resp.StatusCode
	}()

	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Timed out waiting for in-flight request to start")
	}

	// Cancel context while the request is still in-flight.
	cancel()

	// Start must not return while the in-flight handler is still running.
	select {
	case err := <-startDone:
		t.Fatalf("Start returned before in-flight request finished (err=%v)", err)
	case <-time.After(100 * time.Millisecond):
	}

	// Release the in-flight handler and verify both the request and Start complete cleanly.
	close(releaseHandler)

	select {
	case status := <-reqStatusCh:
		if status != http.StatusOK {
			t.Fatalf("Expected status %d, got %d", http.StatusOK, status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Timed out waiting for in-flight request response")
	}

	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("Expected Start to return nil after graceful shutdown, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Timed out waiting for Start to return after in-flight request completed")
	}
}

func TestServer_TLSConfiguration(t *testing.T) {
	// Set required environment variables for tests
	setupTestEnv(t)

	tests := []struct {
		name      string
		config    *Config
		wantErr   bool
		errString string
	}{
		{
			name: "TLS enabled with cert and key",
			config: &Config{
				Port:      "8443",
				EnableTLS: true,
				TLSCert:   "/path/to/cert.pem",
				TLSKey:    "/path/to/key.pem",
			},
			wantErr: false,
		},
		{
			name: "TLS enabled without cert",
			config: &Config{
				Port:      "8443",
				EnableTLS: true,
				TLSKey:    "/path/to/key.pem",
			},
			wantErr:   true,
			errString: "TLS enabled but cert/key not provided",
		},
		{
			name: "TLS enabled without key",
			config: &Config{
				Port:      "8443",
				EnableTLS: true,
				TLSCert:   "/path/to/cert.pem",
			},
			wantErr:   true,
			errString: "TLS enabled but cert/key not provided",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, err := NewServer(tt.config)
			if err != nil {
				t.Fatalf("Failed to create server: %v", err)
			}

			// Test Start method with a context that will be canceled immediately
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // Cancel immediately to avoid actually starting the server

			err = server.Start(ctx)

			if tt.wantErr {
				if err == nil {
					t.Error("Expected error but got none")
				} else if tt.errString != "" && err.Error() != tt.errString {
					t.Errorf("Expected error '%s', got '%s'", tt.errString, err.Error())
				}
			} else {
				// For TLS tests, we expect the server to fail to start due to invalid cert/key paths
				// but the configuration validation should pass
				if err != nil && err.Error() == tt.errString {
					t.Errorf("Unexpected configuration error: %v", err)
				}
			}
		})
	}
}

func TestServer_RedisIntegration(t *testing.T) {
	// Set required environment variables for tests
	setupTestEnv(t)

	config := &Config{
		Port: "8080",
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	// Verify store client was created
	if server.storeClient == nil {
		t.Error("Store client was not created")
	}
}

func TestServer_ReadHeaderTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.POST("/upload", func(c *gin.Context) {
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.String(http.StatusInternalServerError, err.Error())
			return
		}
		c.String(http.StatusOK, string(body))
	})

	s := &Server{engine: engine}
	srv := s.newHTTPServer("127.0.0.1:0")
	if srv.ReadTimeout != 0 {
		t.Fatalf("expected ReadTimeout to be 0, got %v", srv.ReadTimeout)
	}
	if srv.ReadHeaderTimeout != 30*time.Second {
		t.Fatalf("expected ReadHeaderTimeout to be 30s, got %v", srv.ReadHeaderTimeout)
	}

	// Scale down ReadHeaderTimeout for fast deterministic tests.
	srv.ReadHeaderTimeout = 100 * time.Millisecond

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	go func() {
		_ = srv.Serve(ln)
	}()

	t.Run("progressing body finishes past ReadHeaderTimeout", func(t *testing.T) {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = pw.Write([]byte("part1-"))
			time.Sleep(150 * time.Millisecond)
			_, _ = pw.Write([]byte("part2"))
		}()

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+ln.Addr().String()+"/upload", pr)
		if err != nil {
			t.Fatalf("failed to build request: %v", err)
		}
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("upload failed: %v", err)
		}
		defer resp.Body.Close()

		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("failed to read response: %v", err)
		}
		if resp.StatusCode != http.StatusOK || string(got) != "part1-part2" {
			t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, string(got))
		}
	})

	t.Run("slow headers time out", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if err != nil {
			t.Fatalf("failed to dial: %v", err)
		}
		defer conn.Close()

		// Send incomplete headers and stall past ReadHeaderTimeout.
		if _, err := conn.Write([]byte("POST /upload HTTP/1.1\r\nHost: localhost\r\n")); err != nil {
			t.Fatalf("failed to write partial headers: %v", err)
		}

		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 1)
		_, err = conn.Read(buf)
		if err == nil {
			t.Fatal("expected connection to be closed on slow headers, got data")
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatalf("server did not close slow-header connection in time: %v", err)
		}
	})
}

func TestServer_E2BDisabledWhenOIDCEnabled(t *testing.T) {
	s := &Server{
		config:        &Config{MaxConcurrentRequests: 10},
		oidcValidator: &OIDCValidator{},
		e2bHandler:    e2b.NewHandler(nil),
	}
	s.setupRoutes()

	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sandboxes/sess-1", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when OIDC is enabled, got %d", w.Code)
	}
}
