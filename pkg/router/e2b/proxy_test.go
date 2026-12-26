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

package e2b

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/websocket"

	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

const testID = "03df556e-b335-4bfa-94e6-3d53adb81df9"
const envdHost = "49983-" + testID + ".example.org:8080"

type proxyStore struct {
	*fakeStore
	refreshed  []string
	lookupErr  error
	refreshErr error
}

func (s *proxyStore) GetSandboxBySessionID(ctx context.Context, id string) (*types.SandboxInfo, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	return s.fakeStore.GetSandboxBySessionID(ctx, id)
}

func (s *proxyStore) UpdateSessionLastActivity(_ context.Context, id string, _ time.Time) error {
	s.refreshed = append(s.refreshed, id)
	return s.refreshErr
}

func newProxyStore() *proxyStore {
	now := time.Now()
	sb := makeE2BSandbox(testID, now, now.Add(time.Hour))
	sb.EntryPoints = []types.SandboxEntryPoint{{Endpoint: "[fd00::1]:49983"}}
	return &proxyStore{fakeStore: &fakeStore{byID: map[string]*types.SandboxInfo{testID: sb}}}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDataPlaneRouting(t *testing.T) {
	for _, tt := range []struct{ host, target, path string }{
		{envdHost, "[fd00::1]:49983", "/files?path=%2Ftmp%2Fa+b"},
		{"49999-" + testID + ".example.org", "[fd00::1]:49999", "/execute"},
		{"8080-" + strings.ToUpper(testID) + ".example.org", "[fd00::1]:8080", "/init"},
		{"8080-" + testID + ".example.org", "[fd00::1]:8080", "/sandboxes/" + testID + "/pause"},
	} {
		t.Run(tt.host, func(t *testing.T) {
			st := newProxyStore()
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, tt.target, r.Host)
				assert.Equal(t, []string{testID}, st.refreshed)
				assert.Equal(t, tt.host, r.Header.Get("X-Forwarded-Host"))
				assert.Equal(t, "http", r.Header.Get("X-Forwarded-Proto"))
				assert.Equal(t, "192.0.2.1", r.Header.Get("X-Forwarded-For"))
				assert.Equal(t, "http://"+tt.target+tt.path, r.URL.String())
				assert.Equal(t, "client-token", r.Header.Get("X-Access-Token"))
				assert.Empty(t, r.Header.Get("Authorization"))
				assert.Equal(t, http.MethodPost, r.Method)
				b, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				assert.Equal(t, "payload", string(b))
				return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"X-Result": {"ok"}}, Body: io.NopCloser(strings.NewReader("reply"))}, nil
			})
			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader("payload"))
			req.Host = tt.host
			req.RemoteAddr = "192.0.2.1:1234"
			req.Header.Set("X-Forwarded-For", "untrusted")
			req.Header.Set("X-Access-Token", "client-token")
			w := httptest.NewRecorder()
			NewHandler(st, nil).WithDataPlane(newTestEngine(st, nil), transport).ServeHTTP(w, req)
			assert.Equal(t, []string{testID, testID}, st.refreshed)
			assert.Equal(t, http.StatusCreated, w.Code)
			assert.Equal(t, "ok", w.Header().Get("X-Result"))
			assert.Equal(t, "reply", w.Body.String())
		})
	}
}

func TestDataPlaneFallback(t *testing.T) {
	handler := NewHandler(nil, nil).WithDataPlane(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), nil)
	for _, host := range []string{"api.example.org", "8080-service.example.org", "0-" + testID + ".org", "65536-" + testID + ".org", "80-" + testID, "[::1]:8080"} {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Host = host
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusNoContent, w.Code, host)
	}
}

func TestDataPlaneBlocksEnvdControls(t *testing.T) {
	handler := NewHandler(nil, nil).WithDataPlane(http.NotFoundHandler(), nil)
	for _, p := range []string{"/init", "/freeze", "/%69nit", "/files/../init/", "//freeze", "/fsfreeze", "/fsthaw", "/unfreeze", "/collapse", "/memory/reclaim"} {
		req := httptest.NewRequest(http.MethodPost, p, nil)
		req.Host = envdHost
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, p)
	}
}

func TestDataPlaneErrors(t *testing.T) {
	for _, tt := range []struct {
		name       string
		change     func(*types.SandboxInfo)
		refreshErr error
		message    string
	}{
		{"missing", nil, nil, "The sandbox was not found"},
		{"expired", func(sb *types.SandboxInfo) { sb.ExpiresAt = time.Now().Add(-time.Minute) }, nil, "The sandbox was not found"},
		{"creating", func(sb *types.SandboxInfo) { sb.Status = "creating" }, nil, "The sandbox was not found"},
		{"native", func(sb *types.SandboxInfo) { sb.EnvdAccessToken = "" }, nil, "The sandbox was not found"},
		{"no endpoint", func(sb *types.SandboxInfo) { sb.EntryPoints = nil }, nil, "The sandbox was not found"},
		{"invalid endpoint", func(sb *types.SandboxInfo) { sb.EntryPoints[0].Endpoint = "example.org:80" }, nil, "invalid sandbox endpoint"},
		{"deleted during refresh", func(*types.SandboxInfo) {}, store.ErrNotFound, "The sandbox was not found"},
		{"backend unavailable", func(*types.SandboxInfo) {}, nil, "bad gateway"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := newProxyStore()
			if tt.change == nil {
				delete(st.byID, testID)
			} else {
				tt.change(st.byID[testID])
			}
			st.refreshErr = tt.refreshErr
			transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
				assert.Equal(t, "backend unavailable", tt.name)
				return nil, errors.New("private backend detail")
			})
			req := httptest.NewRequest(http.MethodGet, "/files", nil)
			req.Host = envdHost
			w := httptest.NewRecorder()
			NewHandler(st, nil).WithDataPlane(http.NotFoundHandler(), transport).ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadGateway, w.Code)
			// The E2B SDKs match on the message, so check the whole body.
			assert.JSONEq(t, fmt.Sprintf(`{"code":502,"message":%q}`, tt.message), w.Body.String())
		})
	}
}

func TestDataPlaneStoreFailures(t *testing.T) {
	unavailable := errors.New("store unavailable")
	for _, tt := range []struct {
		name                  string
		lookupErr, refreshErr error
		want                  int
	}{
		{"lookup failed", unavailable, nil, http.StatusInternalServerError},
		{"refresh failed", nil, unavailable, http.StatusNoContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st := newProxyStore()
			st.lookupErr, st.refreshErr = tt.lookupErr, tt.refreshErr
			transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			})
			req := httptest.NewRequest(http.MethodGet, "/files", nil)
			req.Host = envdHost
			w := httptest.NewRecorder()
			NewHandler(st, nil).WithDataPlane(http.NotFoundHandler(), transport).ServeHTTP(w, req)
			assert.Equal(t, tt.want, w.Code)
		})
	}
}

func TestDataPlaneStreaming(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			websocket.Handler(func(ws *websocket.Conn) {
				_, _ = io.Copy(ws, ws)
			}).ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Content-Length", "6")
		_, _ = io.WriteString(w, "{}\n")
		assert.NoError(t, http.NewResponseController(w).Flush())
		select {
		case <-release:
			_, _ = io.WriteString(w, "{}\n")
		case <-r.Context().Done():
		}
	}))
	defer backend.Close()
	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	require.NoError(t, err)
	st := newProxyStore()
	st.byID[testID].EntryPoints[0].Endpoint = "127.0.0.1:49983"
	proxy := httptest.NewServer(NewHandler(st.fakeStore, nil).WithDataPlane(http.NotFoundHandler(), &http.Transport{}))
	defer proxy.Close()
	defer close(release)
	host := port + "-" + testID + ".example.org"
	client := proxy.Client()
	client.Timeout = 5 * time.Second
	req, err := http.NewRequest(http.MethodGet, proxy.URL+"/health", nil)
	require.NoError(t, err)
	req.Host = host
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "{}\n", line)

	conn, err := net.DialTimeout("tcp", proxy.Listener.Addr().String(), 5*time.Second)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	cfg, err := websocket.NewConfig("ws://"+host+"/ws", "http://example.org/")
	require.NoError(t, err)
	ws, err := websocket.NewClient(cfg, conn)
	require.NoError(t, err)
	defer ws.Close()
	require.NoError(t, websocket.Message.Send(ws, "hello"))
	var reply string
	require.NoError(t, websocket.Message.Receive(ws, &reply))
	assert.Equal(t, "hello", reply)
}
