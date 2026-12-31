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
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/volcano-sh/agentcube/pkg/api"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

func init() {
	// Set Gin to test mode
	gin.SetMode(gin.TestMode)
}

// Mock SessionManager for testing
type mockSessionManager struct {
	sandbox *types.SandboxInfo
	err     error
}

func (m *mockSessionManager) GetSandboxBySession(_ context.Context, _ string, _ string, _ string, _ string) (*types.SandboxInfo, error) {
	return m.sandbox, m.err
}

func (m *mockSessionManager) Close() error {
	return nil
}

func setupEnv() {
	os.Setenv("REDIS_ADDR", "localhost:6379")
	os.Setenv("REDIS_PASSWORD", "test-password")
	os.Setenv("WORKLOAD_MANAGER_URL", "http://localhost:8080")
}

func teardownEnv() {
	os.Unsetenv("REDIS_ADDR")
	os.Unsetenv("REDIS_PASSWORD")
	os.Unsetenv("WORKLOAD_MANAGER_URL")
}

func TestHandleHealthLive(t *testing.T) {
	// Set required environment variables
	setupEnv()
	defer func() {
		teardownEnv()
	}()

	config := &Config{
		Port: "8080",
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/health/live", nil)
	server.engine.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status code %d, got %d", http.StatusOK, w.Code)
	}

	expectedBody := `{"status":"alive"}`
	if w.Body.String() != expectedBody {
		t.Errorf("Expected body %s, got %s", expectedBody, w.Body.String())
	}
}

func TestHandleHealthReady(t *testing.T) {
	// Set required environment variables
	setupEnv()
	defer func() {
		teardownEnv()
	}()

	tests := []struct {
		name               string
		sessionManager     SessionManager
		expectedStatusCode int
		expectedBody       string
	}{
		{
			name:               "ready with session manager",
			sessionManager:     &mockSessionManager{},
			expectedStatusCode: http.StatusOK,
			expectedBody:       `{"status":"ready"}`,
		},
		{
			name:               "not ready without session manager",
			sessionManager:     nil,
			expectedStatusCode: http.StatusServiceUnavailable,
			expectedBody:       `{"error":"session manager not available","status":"not ready"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &Config{
				Port: "8080",
			}

			server, err := NewServer(config)
			if err != nil {
				t.Fatalf("Failed to create server: %v", err)
			}

			// Override session manager for testing
			server.sessionManager = tt.sessionManager

			w := httptest.NewRecorder()
			req, _ := http.NewRequest("GET", "/health/ready", nil)
			server.engine.ServeHTTP(w, req)

			if w.Code != tt.expectedStatusCode {
				t.Errorf("Expected status code %d, got %d", tt.expectedStatusCode, w.Code)
			}

			if w.Body.String() != tt.expectedBody {
				t.Errorf("Expected body %s, got %s", tt.expectedBody, w.Body.String())
			}
		})
	}
}

func TestHandleInvoke_ErrorPaths(t *testing.T) {
	setupEnv()
	defer teardownEnv()

	tests := []struct {
		name              string
		err               error
		expectedCode      int
		expectedErrorCode string
	}{
		{
			name:         "session manager generic error",
			err:          errors.New("session manager error"),
			expectedCode: http.StatusInternalServerError,
		},
		{
			name:              "session not found",
			err:               api.NewSessionNotFoundError("missing-session"),
			expectedCode:      http.StatusNotFound,
			expectedErrorCode: api.SessionNotFoundCode,
		},
		{
			name:         "agent runtime not found",
			err:          api.NewSandboxTemplateNotFoundError("default", "test-agent", types.AgentRuntimeKind),
			expectedCode: http.StatusNotFound,
		},
		{
			name:         "upstream unavailable",
			err:          api.NewUpstreamUnavailableError(errors.New("upstream unavailable")),
			expectedCode: http.StatusServiceUnavailable,
		},
		{
			name:         "internal error",
			err:          api.NewInternalError(fmt.Errorf("unexpected")),
			expectedCode: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &Config{Port: "8080"}
			server, err := NewServer(config)
			if err != nil {
				t.Fatalf("Failed to create server: %v", err)
			}

			server.sessionManager = &mockSessionManager{err: tt.err}

			w := httptest.NewRecorder()
			req, _ := http.NewRequest("POST", "/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", nil)
			server.engine.ServeHTTP(w, req)

			if w.Code != tt.expectedCode {
				t.Fatalf("expected status %d, got %d", tt.expectedCode, w.Code)
			}
			var response map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if response["code"] != tt.expectedErrorCode {
				t.Fatalf("expected error code %q, got %q", tt.expectedErrorCode, response["code"])
			}
			t.Logf("Response body: %s", w.Body.String())
		})
	}
}

func TestHandleInvoke_SessionActivity(t *testing.T) {
	setupEnv()
	defer teardownEnv()

	rejected := fmt.Errorf("UpdateSessionLastActivity: %w", store.ErrNotFound)
	tests := []struct {
		name              string
		activityErrs      []error
		expectedCode      int
		expectedErrorCode string
		expectForwarded   bool
	}{
		{
			name:            "live session is forwarded",
			expectedCode:    http.StatusOK,
			expectForwarded: true,
		},
		{
			name:              "expired or missing session is rejected before forwarding",
			activityErrs:      []error{rejected},
			expectedCode:      http.StatusNotFound,
			expectedErrorCode: api.SessionNotFoundCode,
		},
		{
			name:            "transient store error does not block the request",
			activityErrs:    []error{errors.New("connection refused")},
			expectedCode:    http.StatusOK,
			expectForwarded: true,
		},
		{
			name:            "post-forward update stays best-effort",
			activityErrs:    []error{nil, rejected},
			expectedCode:    http.StatusOK,
			expectForwarded: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var forwarded atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				forwarded.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer upstream.Close()

			server, err := NewServer(&Config{Port: "8080"})
			if err != nil {
				t.Fatalf("Failed to create server: %v", err)
			}
			server.sessionManager = &mockSessionManager{sandbox: &types.SandboxInfo{
				SessionID:   "test-session",
				EntryPoints: []types.SandboxEntryPoint{{Endpoint: upstream.URL, Path: "/test"}},
			}}
			storeClient := &fakeStoreClient{activityErrs: tt.activityErrs}
			server.storeClient = storeClient

			routerServer := httptest.NewServer(server.engine)
			defer routerServer.Close()
			req, err := http.NewRequest(http.MethodPost, routerServer.URL+"/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.Header.Set("x-agentcube-session-id", "test-session")
			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			if err != nil {
				t.Fatalf("send request: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tt.expectedCode {
				t.Fatalf("expected status %d, got %d", tt.expectedCode, resp.StatusCode)
			}
			if tt.expectedErrorCode != "" {
				var response map[string]string
				if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
					t.Fatalf("decode response: %v", err)
				}
				if response["code"] != tt.expectedErrorCode {
					t.Fatalf("expected error code %q, got %q", tt.expectedErrorCode, response["code"])
				}
			}
			// Close waits for the handler to return, so the post-forward
			// update has run before the counters are read.
			routerServer.Close()
			if got := forwarded.Load() == 1; got != tt.expectForwarded {
				t.Fatalf("expected forwarded=%v, upstream got %d requests", tt.expectForwarded, forwarded.Load())
			}
			wantCalls := 1
			if tt.expectForwarded {
				wantCalls = 2
			}
			if storeClient.activityCalls != wantCalls {
				t.Fatalf("expected %d activity updates, got %d", wantCalls, storeClient.activityCalls)
			}
		})
	}
}

func TestHandleInvoke_NoEntryPoints(t *testing.T) {
	// Set required environment variables
	setupEnv()
	defer func() {
		teardownEnv()
	}()

	config := &Config{
		Port: "8080",
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	// Mock session manager that returns sandbox with no entry points
	server.sessionManager = &mockSessionManager{
		sandbox: &types.SandboxInfo{
			SandboxID:   "test-sandbox",
			SessionID:   "test-session",
			EntryPoints: []types.SandboxEntryPoint{},
		},
	}

	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", nil)
	server.engine.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("Expected status code %d, got %d", http.StatusNotFound, w.Code)
	}
}

func TestDetermineUpstreamURL_PathPrefix(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		entryPoints []types.SandboxEntryPoint
		wantHost    string
	}{
		{
			name: "longest prefix wins",
			path: "/api/run",
			entryPoints: []types.SandboxEntryPoint{
				{Endpoint: "10.0.0.1:8080", Protocol: "HTTP", Path: "/"},
				{Endpoint: "10.0.0.2:8080", Protocol: "HTTP", Path: "/api"},
			},
			wantHost: "10.0.0.2:8080",
		},
		{
			name: "prefix must end on boundary",
			path: "/api2/run",
			entryPoints: []types.SandboxEntryPoint{
				{Endpoint: "10.0.0.1:8080", Protocol: "HTTP", Path: "/api"},
				{Endpoint: "10.0.0.2:8080", Protocol: "HTTP", Path: "/"},
			},
			wantHost: "10.0.0.2:8080",
		},
		{
			name: "normalizes slashes",
			path: "api/run",
			entryPoints: []types.SandboxEntryPoint{
				{Endpoint: "10.0.0.1:8080", Protocol: "HTTP", Path: "/api/"},
			},
			wantHost: "10.0.0.1:8080",
		},
		{
			name: "falls back when no prefix matches",
			path: "/api2/run",
			entryPoints: []types.SandboxEntryPoint{
				{Endpoint: "10.0.0.1:8080", Protocol: "HTTP", Path: "/api"},
			},
			wantHost: "10.0.0.1:8080",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &types.SandboxInfo{EntryPoints: tt.entryPoints}
			upstreamURL, err := determineUpstreamURL(sandbox, tt.path)
			if err != nil {
				t.Fatalf("determineUpstreamURL returned error: %v", err)
			}
			if upstreamURL.Host != tt.wantHost {
				t.Fatalf("expected host %s, got %s", tt.wantHost, upstreamURL.Host)
			}
		})
	}
}

func TestHandleAgentInvoke(t *testing.T) {
	// Set required environment variables
	setupEnv()
	defer func() {
		teardownEnv()
	}()

	// Create a test HTTP server to act as the sandbox
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"result":"success"}`))
	}))
	defer testServer.Close()

	config := &Config{
		Port: "8080",
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	// Mock session manager that returns sandbox with test server endpoint
	server.sessionManager = &mockSessionManager{
		sandbox: &types.SandboxInfo{
			SandboxID: "test-sandbox",
			SessionID: "test-session",
			Name:      "test-sandbox",
			EntryPoints: []types.SandboxEntryPoint{
				{
					Endpoint: testServer.URL,
					Path:     "/test",
				},
			},
		},
	}

	// Use real HTTP client instead of httptest.ResponseRecorder to avoid CloseNotifier panic
	req, _ := http.NewRequest("POST", "/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", nil)
	req.Header.Set("x-agentcube-session-id", "test-session")

	// Start a real test server
	testRouterServer := httptest.NewServer(server.engine)
	defer testRouterServer.Close()

	// Make real HTTP request
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(testRouterServer.URL+"/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", "application/json", nil)
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status code %d, got %d", http.StatusOK, resp.StatusCode)
	}

	// Check if session ID is set in response header
	sessionID := resp.Header.Get("x-agentcube-session-id")
	if sessionID != "test-session" {
		t.Errorf("Expected session ID 'test-session', got '%s'", sessionID)
	}
}

func TestHandleCodeInterpreterInvoke(t *testing.T) {
	// Set required environment variables
	setupEnv()
	defer func() {
		teardownEnv()
	}()

	// Create a test HTTP server to act as the sandbox
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"result":"success"}`))
	}))
	defer testServer.Close()

	config := &Config{
		Port: "8080",
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	// Mock session manager that returns sandbox with test server endpoint
	server.sessionManager = &mockSessionManager{
		sandbox: &types.SandboxInfo{
			SandboxID: "test-sandbox",
			SessionID: "test-session",
			Name:      "test-sandbox",
			EntryPoints: []types.SandboxEntryPoint{
				{
					Endpoint: testServer.URL,
					Path:     "/execute",
				},
			},
		},
	}

	// Use real HTTP client instead of httptest.ResponseRecorder to avoid CloseNotifier panic
	testRouterServer := httptest.NewServer(server.engine)
	defer testRouterServer.Close()

	// Make real HTTP request
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(testRouterServer.URL+"/v1/namespaces/default/code-interpreters/test-ci/invocations/execute", "application/json", nil)
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status code %d, got %d", http.StatusOK, resp.StatusCode)
	}

	// Check if session ID is set in response header
	sessionID := resp.Header.Get("x-agentcube-session-id")
	if sessionID != "test-session" {
		t.Errorf("Expected session ID 'test-session', got '%s'", sessionID)
	}
}

func TestForwardToSandbox_InvalidEndpoint(t *testing.T) {
	setupEnv()
	defer teardownEnv()

	config := &Config{Port: "8080"}
	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	server.sessionManager = &mockSessionManager{
		sandbox: &types.SandboxInfo{
			SandboxID: "test-sandbox",
			SessionID: "test-session",
			Name:      "test-sandbox",
			EntryPoints: []types.SandboxEntryPoint{
				{Endpoint: "://invalid-url", Path: "/test"},
			},
		},
	}

	// run via real server to avoid CloseNotifier panic
	routerServer := httptest.NewServer(server.engine)
	defer routerServer.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(routerServer.URL+"/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", "application/json", nil)
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("Expected status code %d, got %d", http.StatusNotFound, resp.StatusCode)
	}
}

func TestWaitForUpstreamReachable_RetriesUntilReady(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to allocate listener: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("failed to close listener: %v", err)
	}

	startServer := make(chan struct{})
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		<-startServer
		ln, listenErr := net.Listen("tcp", address)
		if listenErr != nil {
			return
		}
		defer ln.Close()

		conn, acceptErr := ln.Accept()
		if acceptErr == nil {
			_ = conn.Close()
		}
	}()

	server := &Server{config: &Config{InitialConnectRetryCount: 5, InitialConnectRetryInterval: 100 * time.Millisecond}}

	go func() {
		time.Sleep(150 * time.Millisecond)
		close(startServer)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	targetURL, err := buildURL("HTTP", address)
	if err != nil {
		t.Fatalf("failed to build upstream URL: %v", err)
	}

	err = server.waitForUpstreamReachable(ctx, targetURL)
	if err != nil {
		t.Fatalf("expected upstream to become reachable, got error: %v", err)
	}

	<-serveDone
}

func TestConcurrencyLimitMiddleware_Overload(t *testing.T) {
	// Set required environment variables
	setupEnv()
	defer func() {
		teardownEnv()
	}()

	config := &Config{
		Port:                  "8080",
		MaxConcurrentRequests: 1, // Set to 1 to easily trigger overload
	}

	server, err := NewServer(config)
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}

	// Create a slow test server
	slowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slowServer.Close()

	// Mock session manager with slow response
	server.sessionManager = &mockSessionManager{
		sandbox: &types.SandboxInfo{
			SandboxID: "test-sandbox",
			SessionID: "test-session",
			Name:      "test-sandbox",
			EntryPoints: []types.SandboxEntryPoint{
				{
					Endpoint: slowServer.URL,
					Path:     "/test",
				},
			},
		},
	}

	// Start a real test server
	testRouterServer := httptest.NewServer(server.engine)
	defer testRouterServer.Close()

	// Start first request (will occupy the semaphore)
	done := make(chan bool)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		_, _ = client.Post(testRouterServer.URL+"/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", "application/json", nil)
		done <- true
	}()

	// Give first request time to acquire semaphore
	time.Sleep(50 * time.Millisecond)

	// Try second request (should be rejected due to overload)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Post(testRouterServer.URL+"/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", "application/json", nil)
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("Expected status code %d, got %d", http.StatusTooManyRequests, resp.StatusCode)
	}

	// Wait for first request to complete
	<-done
}

func TestCheckSandboxOwnership(t *testing.T) {
	setupEnv()
	defer teardownEnv()

	// Minimal mock OIDC validator (non-nil means auth is enabled)
	mockValidator := &OIDCValidator{}

	tests := []struct {
		name           string
		oidcValidator  *OIDCValidator
		claims         *Claims
		sandboxOwnerID string
		expectAllowed  bool
		expectCode     int
	}{
		{
			name:           "auth disabled",
			oidcValidator:  nil,
			sandboxOwnerID: "",
			expectAllowed:  true,
		},
		{
			name:           "no claims in context",
			oidcValidator:  mockValidator,
			claims:         nil,
			sandboxOwnerID: "user-123",
			expectAllowed:  true,
		},
		{
			name:           "matching owner",
			oidcValidator:  mockValidator,
			claims:         &Claims{Subject: "user-123", Roles: []string{"sandbox:invoke"}},
			sandboxOwnerID: "user-123",
			expectAllowed:  true,
		},
		{
			name:           "mismatched owner",
			oidcValidator:  mockValidator,
			claims:         &Claims{Subject: "user-456", Roles: []string{"sandbox:invoke"}},
			sandboxOwnerID: "user-123",
			expectAllowed:  false,
			expectCode:     http.StatusForbidden,
		},
		{
			name:           "empty owner fail-closed",
			oidcValidator:  mockValidator,
			claims:         &Claims{Subject: "user-123", Roles: []string{"sandbox:invoke"}},
			sandboxOwnerID: "",
			expectAllowed:  false,
			expectCode:     http.StatusForbidden,
		},
		{
			name:           "admin bypasses RLAC",
			oidcValidator:  mockValidator,
			claims:         &Claims{Subject: "admin-user", Roles: []string{"admin", "sandbox:invoke"}},
			sandboxOwnerID: "user-123",
			expectAllowed:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := &Server{
				config:        &Config{Port: "8080"},
				oidcValidator: tt.oidcValidator,
			}

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request, _ = http.NewRequest("POST", "/test", nil)

			// Set claims in context if provided
			if tt.claims != nil {
				c.Set(string(contextKeyOIDCClaims), tt.claims)
			}

			sandbox := &types.SandboxInfo{
				Name:      "test-sandbox",
				SessionID: "test-session",
				OwnerID:   tt.sandboxOwnerID,
			}

			allowed := server.checkSandboxOwnership(c, sandbox)

			if allowed != tt.expectAllowed {
				t.Errorf("expected allowed=%v, got %v", tt.expectAllowed, allowed)
			}
			if !tt.expectAllowed && w.Code != tt.expectCode {
				t.Errorf("expected status %d, got %d", tt.expectCode, w.Code)
			}
		})
	}
}

func TestForwardToSandbox_XForwardedFor(t *testing.T) {
	setupEnv()
	defer teardownEnv()

	received := make(chan string, 1)
	sandboxServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("X-Forwarded-For")
		w.WriteHeader(http.StatusOK)
	}))
	defer sandboxServer.Close()

	server, err := NewServer(&Config{Port: "8080"})
	if err != nil {
		t.Fatalf("Failed to create server: %v", err)
	}
	server.storeClient = &fakeStoreClient{}
	server.sessionManager = &mockSessionManager{
		sandbox: &types.SandboxInfo{
			SandboxID: "test-sandbox",
			SessionID: "test-session",
			Name:      "test-sandbox",
			EntryPoints: []types.SandboxEntryPoint{
				{Endpoint: sandboxServer.URL, Path: "/test"},
			},
		},
	}

	routerServer := httptest.NewServer(server.engine)
	defer routerServer.Close()

	peer, _, err := net.SplitHostPort(routerServer.Listener.Addr().String())
	if err != nil {
		t.Fatalf("Failed to parse router address: %v", err)
	}

	tests := []struct {
		name       string
		prior      []string
		connection []string
		realIP     string
		want       string
	}{
		{name: "no prior header", want: peer},
		{name: "single prior entry", prior: []string{"198.51.100.9"}, want: "198.51.100.9, " + peer},
		{name: "multiple prior entries", prior: []string{"198.51.100.9, 192.0.2.1"}, want: "198.51.100.9, 192.0.2.1, " + peer},
		{name: "repeated prior headers", prior: []string{"198.51.100.9", "192.0.2.1"}, want: "198.51.100.9, 192.0.2.1, " + peer},
		{name: "hop-by-hop forwarding chain", connection: []string{"keep-alive", "other, x-FoRwArDeD-fOr"}, prior: []string{"198.51.100.9"}, want: peer},
		{name: "X-Real-IP only", realIP: "203.0.113.50", want: "203.0.113.50, " + peer},
		{name: "hop-by-hop X-Real-IP", connection: []string{"X-Real-IP"}, realIP: "203.0.113.50", want: peer},
		{name: "invalid X-Real-IP only", realIP: "not-an-ip", want: peer},
		{name: "X-Forwarded-For wins over X-Real-IP", prior: []string{"198.51.100.9"}, realIP: "203.0.113.50", want: "198.51.100.9, " + peer},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, routerServer.URL+"/v1/namespaces/default/agent-runtimes/test-agent/invocations/test", nil)
			if err != nil {
				t.Fatalf("Failed to create request: %v", err)
			}
			for _, v := range tt.connection {
				req.Header.Add("Connection", v)
			}
			for _, v := range tt.prior {
				req.Header.Add("X-Forwarded-For", v)
			}
			if tt.realIP != "" {
				req.Header.Set("X-Real-IP", tt.realIP)
			}

			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			if err != nil {
				t.Fatalf("Failed to make request: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Expected status code %d, got %d", http.StatusOK, resp.StatusCode)
			}
			if got := <-received; got != tt.want {
				t.Errorf("X-Forwarded-For received by sandbox = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProxyRewrite_Request(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			received := make(chan *http.Request, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received <- r.Clone(context.Background())
				w.WriteHeader(http.StatusOK)
			}))
			defer upstream.Close()
			target, err := url.Parse(upstream.URL + "/ignored?target=1")
			if err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodGet, scheme+"://router.example/invoke?x=a%2Fb&x=2", nil)
			req.RemoteAddr = "192.0.2.10:1234"
			if scheme == "https" {
				req.TLS = &tls.ConnectionState{}
			}
			req.Header.Set("Connection", "Authorization, X-Forwarded-Host")
			req.Header.Set("Authorization", "Bearer caller-token")
			req.Header.Set("Forwarded", "for=spoofed")
			req.Header.Set("X-Forwarded-Host", "spoofed.example")
			req.Header.Add("X-Forwarded-For", "198.51.100.1")
			req.Header.Add("X-Forwarded-For", "198.51.100.2")
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = req
			proxy := &httputil.ReverseProxy{}
			configureProxyRewrite(proxy, c, target, "api/run", "signed-token", "session-1")

			proxy.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("proxy returned %d: %s", w.Code, w.Body.String())
			}
			got := <-received
			if got.Host != target.Host || got.URL.Path != "/api/run" || got.URL.RawQuery != "target=1&x=a%2Fb&x=2" {
				t.Errorf("unexpected upstream request: host=%q URL=%s", got.Host, got.URL)
			}
			for header, want := range map[string]string{
				"Authorization":     "Bearer signed-token",
				"X-Forwarded-Host":  "router.example",
				"X-Forwarded-Proto": scheme,
				"X-Forwarded-For":   "198.51.100.1, 198.51.100.2, 192.0.2.10",
				"Forwarded":         "",
				"Connection":        "",
			} {
				if value := got.Header.Get(header); value != want {
					t.Errorf("%s = %q, want %q", header, value, want)
				}
			}
		})
	}
}

// activityStore records the context error seen by each activity update.
type activityStore struct {
	fakeStoreClient
	updates chan error
}

func (s *activityStore) UpdateSessionLastActivity(ctx context.Context, _ string, _ time.Time) error {
	s.updates <- ctx.Err()
	return nil
}

func TestHandleInvoke_ActivityUpdatedAfterClientDisconnect(t *testing.T) {
	setupEnv()
	defer teardownEnv()

	tests := []struct {
		name   string
		stream bool
	}{
		{name: "client closes a streamed response", stream: true},
		{name: "client gives up before the response starts"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{})
			sandboxServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.stream {
					_, _ = w.Write([]byte("out\n"))
					_ = http.NewResponseController(w).Flush()
				}
				close(started)
				<-r.Context().Done()
			}))
			defer sandboxServer.Close()

			server, err := NewServer(&Config{Port: "8080"})
			if err != nil {
				t.Fatalf("Failed to create server: %v", err)
			}
			st := &activityStore{updates: make(chan error, 4)}
			server.storeClient = st
			server.sessionManager = &mockSessionManager{
				sandbox: &types.SandboxInfo{
					SandboxID:   "test-sandbox",
					SessionID:   "test-session",
					Name:        "test-sandbox",
					EntryPoints: []types.SandboxEntryPoint{{Endpoint: sandboxServer.URL, Path: "/execute"}},
				},
			}
			routerServer := httptest.NewServer(server.engine)
			defer routerServer.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, routerServer.URL+"/v1/namespaces/default/code-interpreters/test-ci/invocations/execute", nil)
			if err != nil {
				t.Fatalf("Failed to create request: %v", err)
			}
			received := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return
				}
				defer resp.Body.Close()
				if _, err := resp.Body.Read(make([]byte, 4)); err == nil {
					close(received)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
			}()

			if err := <-st.updates; err != nil {
				t.Fatalf("activity update before forwarding saw context error: %v", err)
			}
			<-started
			if tt.stream {
				// Cancel only after the response has reached the client.
				<-received
			}
			cancel()
			<-done

			select {
			case err := <-st.updates:
				if err != nil {
					t.Errorf("activity update after the request saw context error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("activity was not updated after the client ended the request")
			}
		})
	}
}
