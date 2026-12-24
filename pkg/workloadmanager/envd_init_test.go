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

package workloadmanager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestEnvdClient(t *testing.T, serverURL string) *envdClient {
	t.Helper()
	u, err := url.Parse(serverURL)
	require.NoError(t, err)
	port, err := strconv.ParseUint(u.Port(), 10, 32)
	require.NoError(t, err)

	client := newEnvdClient()
	client.port = uint32(port)
	client.timeout = 200 * time.Millisecond
	client.retryDelay = 5 * time.Millisecond
	return client
}

func serverHost(t *testing.T, serverURL string) string {
	t.Helper()
	u, err := url.Parse(serverURL)
	require.NoError(t, err)
	return u.Hostname()
}

func TestEnvdClient_DisablesProxy(t *testing.T) {
	transport, ok := newEnvdClient().httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy)
}

func TestEnvdClient_InitSuccessAndVersionHeader(t *testing.T) {
	var received envdInitRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/init", r.URL.Path)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&received))
		w.Header().Set("X-Envd-Version", "0.5.3")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := newTestEnvdClient(t, srv.URL)
	version, err := client.init(context.Background(), serverHost(t, srv.URL), map[string]string{"FOO": "bar"}, "tok-123")
	require.NoError(t, err)
	assert.Equal(t, "0.5.3", version)
	assert.Equal(t, map[string]string{"FOO": "bar"}, received.EnvVars)
	assert.Equal(t, "tok-123", received.AccessToken)
	_, parseErr := time.Parse(time.RFC3339Nano, received.Timestamp)
	assert.NoError(t, parseErr)
}

func TestEnvdClient_InitRejectsMissingOrInvalidVersion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
	}{
		{"missing", ""},
		{"blank", " "},
		{"malformed", "unknown"},
		{"incomplete", "0.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				if tc.version != "" {
					w.Header().Set("X-Envd-Version", tc.version)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			client := newTestEnvdClient(t, srv.URL)
			_, err := client.init(t.Context(), serverHost(t, srv.URL), nil, "tok")
			require.ErrorContains(t, err, "X-Envd-Version")
			assert.Equal(t, int32(1), attempts.Load())
		})
	}
}

func TestEnvdClient_InitRetriesTransientErrors(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch attempts.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.Header().Set("X-Envd-Version", "0.5.3-rc.1+build.2")
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	client := newTestEnvdClient(t, srv.URL)
	version, err := client.init(context.Background(), serverHost(t, srv.URL), nil, "tok")
	require.NoError(t, err)
	assert.Equal(t, "0.5.3-rc.1+build.2", version)
	assert.Equal(t, int32(3), attempts.Load())
}

func TestEnvdClient_InitFailsImmediatelyOnNonRetryableStatus(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.WriteHeader(status)
				_, _ = w.Write([]byte("bad init"))
			}))
			defer srv.Close()

			client := newTestEnvdClient(t, srv.URL)
			_, err := client.init(context.Background(), serverHost(t, srv.URL), nil, "tok")
			require.Error(t, err)
			assert.Contains(t, err.Error(), strconv.Itoa(status))
			assert.Equal(t, int32(1), attempts.Load())
		})
	}
}

func TestEnvdClient_InitDisablesRedirects(t *testing.T) {
	var redirectHit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHit.Store(true)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()

	client := newTestEnvdClient(t, srv.URL)
	_, err := client.init(context.Background(), serverHost(t, srv.URL), nil, "tok")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 302")
	assert.False(t, redirectHit.Load())
	assert.Equal(t, int32(1), attempts.Load())
}

func TestEnvdClient_InitTimeoutIsNotContextError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := newTestEnvdClient(t, srv.URL)
	client.timeout = 25 * time.Millisecond
	client.retryDelay = 10 * time.Millisecond
	_, err := client.init(context.Background(), serverHost(t, srv.URL), nil, "tok")
	require.Error(t, err)
	assert.False(t, isContextError(err))
}

func TestEnvdClient_InitRespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			cancel()
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := newTestEnvdClient(t, srv.URL)
	client.retryDelay = time.Second
	_, err := client.init(ctx, serverHost(t, srv.URL), nil, "tok")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), attempts.Load())
}

func TestGenerateEnvdAccessToken(t *testing.T) {
	t1, err := generateEnvdAccessToken()
	require.NoError(t, err)
	t2, err := generateEnvdAccessToken()
	require.NoError(t, err)
	assert.Len(t, t1, envdAccessTokenBytes*2)
	assert.Len(t, t2, envdAccessTokenBytes*2)
	assert.NotEqual(t, t1, t2)
}
