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
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/volcano-sh/agentcube/pkg/common/types"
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
	server.storeClient = &fakeStoreClient{}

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

func TestServer_StartFailsWhenStorePingFails(t *testing.T) {
	setupTestEnv(t)

	server, err := NewServer(&Config{Port: "0"})
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}
	server.storeClient = &fakeStoreClient{pingErr: errors.New("WRONGPASS invalid password")}

	err = server.Start(context.Background())
	if err == nil {
		t.Fatal("Expected Start to fail when the store ping fails")
	}
	if !strings.Contains(err.Error(), "failed to ping store") {
		t.Errorf("Unexpected error: %v", err)
	}
	if server.httpServer != nil {
		t.Error("Expected Start to return before creating the HTTP server")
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
			server.storeClient = &fakeStoreClient{}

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
		e2bHandler:    e2b.NewHandler(nil, nil),
	}
	s.setupRoutes()

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v2/sandboxes", nil),
		httptest.NewRequest(http.MethodPost, "/v2/sandboxes", nil),
		httptest.NewRequest(http.MethodGet, "/sandboxes/sess-1", nil),
		httptest.NewRequest(http.MethodDelete, "/sandboxes/sess-1", nil),
		httptest.NewRequest(http.MethodPost, "/sandboxes/sess-1/timeout", nil),
		httptest.NewRequest(http.MethodPost, "/v2/sandboxes/sess-1/connect", nil),
		httptest.NewRequest(http.MethodPost, "/sandboxes/sess-1/pause", nil),
		httptest.NewRequest(http.MethodGet, "/templates", nil),
	} {
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		require.Equal(t, http.StatusNotFound, w.Code, "%s %s", req.Method, req.URL.Path)
	}
}

func TestServer_E2BDeleteSandbox(t *testing.T) {
	wm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.RequestURI() != "/v1/sandboxes/sess-1" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.RequestURI())
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer wm.Close()

	now := time.Now().UTC()
	st := &fakeStoreClient{sandbox: &types.SandboxInfo{
		SessionID:       "sess-1",
		Status:          types.SandboxStatusReady,
		CreatedAt:       now,
		ExpiresAt:       now.Add(time.Hour),
		EnvdAccessToken: "envd-token",
	}}
	wmClient := &workloadManagerClient{baseURL: wm.URL + "/", httpClient: wm.Client()}
	s := &Server{
		config:     &Config{},
		e2bHandler: e2b.NewHandler(st, wmClient),
	}
	s.setupRoutes()

	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/sandboxes/sess-1?namespace=other", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d (body: %s)", w.Code, w.Body.String())
	}
}

func TestServer_E2BDataPlane(t *testing.T) {
	s := &Server{config: &Config{}, e2bHandler: e2b.NewHandler(nil, nil)}
	for _, tt := range []struct {
		validator *OIDCValidator
		want      int
	}{
		{nil, http.StatusForbidden},
		{&OIDCValidator{}, http.StatusNotFound},
	} {
		s.oidcValidator = tt.validator
		s.setupRoutes()
		req := httptest.NewRequest(http.MethodPost, "/init", nil)
		req.Host = "49983-03df556e-b335-4bfa-94e6-3d53adb81df9.example.org"
		w := httptest.NewRecorder()
		s.newHTTPServer("").Handler.ServeHTTP(w, req)
		if w.Code != tt.want {
			t.Errorf("OIDC enabled=%t: got %d, want %d", tt.validator != nil, w.Code, tt.want)
		}
	}
}

func TestServer_E2BSetTimeout(t *testing.T) {
	wm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPatch, r.Method)
		assert.Equal(t, "/v1/sandboxes/sess-1/ttl", r.URL.RequestURI())
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"ttl":60,"mode":"set"}`, string(body))
		w.WriteHeader(http.StatusOK)
	}))
	defer wm.Close()

	now := time.Now().UTC()
	st := &fakeStoreClient{sandbox: &types.SandboxInfo{
		SessionID:       "sess-1",
		Status:          types.SandboxStatusReady,
		CreatedAt:       now,
		ExpiresAt:       now.Add(time.Hour),
		EnvdAccessToken: "envd-token",
	}}
	client := &workloadManagerClient{baseURL: wm.URL, httpClient: wm.Client()}
	s := &Server{config: &Config{}, e2bHandler: e2b.NewHandler(st, client)}
	s.setupRoutes()

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/sess-1/timeout?namespace=other", strings.NewReader(`{"timeout":60}`))
	s.engine.ServeHTTP(w, req)
	require.Equal(t, http.StatusNoContent, w.Code)
}

func TestServer_E2BCreateSandbox(t *testing.T) {
	for _, tc := range []struct {
		name, input, wantBody string
	}{
		{"defaults", `{"templateID":"base"}`, `{"templateId":"base"}`},
		{"template resources", `{"templateID":"base","cpuCount":2,"memoryMB":2048}`, `{"templateId":"base"}`},
		{"options", `{"templateID":"base","timeout":120,"envVars":{"FOO":"bar"},
			"metadata":{"agentcube.io/idle-timeout":"42","job":"abc"},"namespace":"other","autoPause":false,
			"volumeMounts":[],"allow_internet_access":true,"network":{},"futureOption":"ignored"}`,
			`{"templateId":"base","ttl":120,"idleTimeout":42,"envVars":{"FOO":"bar"},
			"metadata":{"agentcube.io/idle-timeout":"42","job":"abc"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/v1/e2b/sandboxes", r.URL.RequestURI())
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, tc.wantBody, string(body))
				_, _ = io.WriteString(w, `{"sessionId":"sess-1","templateId":"base","envdVersion":"0.4.2","envdAccessToken":"secret"}`)
			}))
			defer wm.Close()
			client := &workloadManagerClient{baseURL: wm.URL, httpClient: wm.Client()}
			s := &Server{config: &Config{}, e2bHandler: e2b.NewHandler(nil, client)}
			s.setupRoutes()

			w := httptest.NewRecorder()
			s.engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v2/sandboxes?namespace=other", strings.NewReader(tc.input)))
			require.Equal(t, http.StatusCreated, w.Code)
			assert.JSONEq(t, `{"sandboxID":"sess-1","templateID":"base","clientID":"agentcube-client",
				"envdVersion":"0.4.2","envdAccessToken":"secret"}`, w.Body.String())
		})
	}
}
