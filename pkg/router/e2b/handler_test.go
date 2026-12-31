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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type fakeStore struct {
	byID         map[string]*types.SandboxInfo
	mu           sync.Mutex
	idleDeadline time.Time
}

func (f *fakeStore) Ping(_ context.Context) error { return nil }
func (f *fakeStore) GetSandboxBySessionID(_ context.Context, sessionID string) (*types.SandboxInfo, error) {
	sb, ok := f.byID[sessionID]
	if !ok {
		return nil, store.ErrNotFound
	}
	return sb, nil
}
func (f *fakeStore) StoreSandbox(_ context.Context, _ *types.SandboxInfo) error  { return nil }
func (f *fakeStore) UpdateSandbox(_ context.Context, _ *types.SandboxInfo) error { return nil }
func (f *fakeStore) UpdateSandboxExpiry(_ context.Context, _ string, _ time.Time, _ bool) (*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) DeleteSandboxBySessionID(_ context.Context, _ string) error { return nil }
func (f *fakeStore) ListAllActiveSandboxes(_ context.Context, _ string) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) ListActiveSandboxes(_ context.Context, _, _ string) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) ListExpiredSandboxes(_ context.Context, _ time.Time, _ int64) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) ListInactiveSandboxes(_ context.Context, _ time.Time, _ int64) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) UpdateSessionLastActivity(_ context.Context, id string, at time.Time) error {
	sb, ok := f.byID[id]
	if !ok {
		return store.ErrNotFound
	}
	f.mu.Lock()
	f.idleDeadline = sb.IdleExpiryTime(at)
	f.mu.Unlock()
	return nil
}
func (f *fakeStore) IsSessionExpired(_ context.Context, _ string, _ time.Time) (bool, error) {
	return false, nil
}
func (f *fakeStore) Close() error { return nil }

func newTestEngine(st store.Store, wm WorkloadManager) *gin.Engine {
	engine := gin.New()
	NewHandler(st, wm).RegisterRoutes(engine)
	return engine
}

func makeE2BSandbox(id string, createdAt, expiresAt time.Time) *types.SandboxInfo {
	return &types.SandboxInfo{
		Kind:             types.SandboxKind,
		WorkloadKind:     types.CodeInterpreterKind,
		SessionID:        id,
		SandboxNamespace: "default",
		Status:           "ready",
		CreatedAt:        createdAt,
		ExpiresAt:        expiresAt,
		TemplateID:       "e2b-ci",
		EnvdVersion:      "0.4.2",
		EnvdAccessToken:  "envd-secret-" + id,
	}
}

func TestHandler_Health(t *testing.T) {
	engine := newTestEngine(nil, nil)

	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandler_GetSandbox(t *testing.T) {
	now := time.Now()
	sb := makeE2BSandbox("sess-1", now.Add(-1*time.Minute), now.Add(5*time.Minute))
	sb.Metadata = map[string]string{"project": "demo"}

	creating := makeE2BSandbox("creating", now, now.Add(5*time.Minute))
	creating.Status = "creating"

	native := makeE2BSandbox("native", now.Add(-1*time.Minute), now.Add(5*time.Minute))
	native.EnvdAccessToken = ""

	st := &fakeStore{
		byID: map[string]*types.SandboxInfo{
			"sess-1":   sb,
			"creating": creating,
			"expired":  makeE2BSandbox("expired", now.Add(-time.Hour), now.Add(-time.Minute)),
			"native":   native,
		},
	}
	engine := newTestEngine(st, nil)

	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sandboxes/sess-1", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var detail SandboxDetail
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
	assert.Equal(t, "sess-1", detail.SandboxID)
	assert.Equal(t, "e2b-ci", detail.TemplateID)
	assert.Equal(t, "agentcube-client", detail.ClientID)
	assert.Equal(t, "0.4.2", detail.EnvdVersion)
	assert.Equal(t, "envd-secret-sess-1", detail.EnvdAccessToken)

	// Verify raw JSON contract required by E2B SDK (nullable fields must be present).
	var raw map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	assert.Equal(t, map[string]any{"project": "demo"}, raw["metadata"])
	for _, key := range []string{"pausedRetentionSeconds", "expiresAt"} {
		val, exists := raw[key]
		assert.True(t, exists, "missing required JSON key %q", key)
		assert.Nil(t, val, "expected %q to be null for running sandbox", key)
	}

	for _, id := range []string{"does-not-exist", "expired", "creating", "native"} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sandboxes/"+id, nil))
		assert.Equal(t, http.StatusNotFound, w.Code, id)
	}
}

type fakeWorkloadManager struct {
	status int
	err    error

	deletedID string
	updatedID string
	update    types.UpdateSandboxTTLRequest
}

func (wm *fakeWorkloadManager) CreateE2BSandbox(context.Context, types.CreateE2BSandboxRequest) (*types.CreateE2BSandboxResponse, int, error) {
	return nil, wm.status, wm.err
}

func (wm *fakeWorkloadManager) DeleteSandbox(_ context.Context, id string) (int, error) {
	wm.deletedID = id
	return wm.status, wm.err
}

func (wm *fakeWorkloadManager) UpdateSandboxTTL(_ context.Context, id string, req types.UpdateSandboxTTLRequest) (int, error) {
	wm.updatedID, wm.update = id, req
	return wm.status, wm.err
}

func TestHandler_DeleteSandbox(t *testing.T) {
	cases := []struct {
		name     string
		wmStatus int
		wmErr    error
		wantCode int
		wantMsg  string
	}{
		{name: "deleted", wmStatus: http.StatusOK, wantCode: http.StatusNoContent},
		{name: "no content", wmStatus: http.StatusNoContent, wantCode: http.StatusNoContent},
		{name: "missing", wmStatus: http.StatusNotFound, wantCode: http.StatusNotFound, wantMsg: "sandbox not found"},
		{name: "forbidden", wmStatus: http.StatusForbidden, wantCode: http.StatusForbidden, wantMsg: "Forbidden"},
		{name: "internal error", wmStatus: http.StatusInternalServerError, wantCode: http.StatusInternalServerError, wantMsg: "Internal Server Error"},
		{name: "transport error", wmErr: errors.New("connection refused"), wantCode: http.StatusBadGateway, wantMsg: "workload manager unavailable"},
	}
	now := time.Now().UTC()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeStore{byID: map[string]*types.SandboxInfo{
				"sess-1": makeE2BSandbox("sess-1", now, now.Add(time.Hour)),
			}}
			wm := &fakeWorkloadManager{status: tc.wmStatus, err: tc.wmErr}
			engine := newTestEngine(st, wm)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/sandboxes/sess-1", nil))
			require.Equal(t, "sess-1", wm.deletedID)
			require.Equal(t, tc.wantCode, w.Code)
			if tc.wantCode == http.StatusNoContent {
				assert.Empty(t, w.Body.String())
				return
			}
			var errResp ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
			assert.Equal(t, tc.wantCode, errResp.Code)
			assert.Equal(t, tc.wantMsg, errResp.Message)
		})
	}

	t.Run("rejects native session without calling wm", func(t *testing.T) {
		native := makeE2BSandbox("native", now, now.Add(time.Hour))
		native.EnvdAccessToken = ""
		st := &fakeStore{byID: map[string]*types.SandboxInfo{"native": native}}
		wm := &fakeWorkloadManager{status: http.StatusOK}
		w := httptest.NewRecorder()
		newTestEngine(st, wm).ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/sandboxes/native", nil))
		require.Equal(t, http.StatusNotFound, w.Code)
		assert.Empty(t, wm.deletedID)
	})

	t.Run("deletes expired e2b session", func(t *testing.T) {
		expired := makeE2BSandbox("expired", now.Add(-time.Hour), now.Add(-time.Minute))
		st := &fakeStore{byID: map[string]*types.SandboxInfo{"expired": expired}}
		wm := &fakeWorkloadManager{status: http.StatusOK}
		w := httptest.NewRecorder()
		newTestEngine(st, wm).ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/sandboxes/expired", nil))
		require.Equal(t, http.StatusNoContent, w.Code)
		assert.Equal(t, "expired", wm.deletedID)
	})
}

func TestHandler_SetTimeoutRejectsNativeSession(t *testing.T) {
	now := time.Now().UTC()
	native := makeE2BSandbox("native", now, now.Add(time.Hour))
	native.EnvdAccessToken = ""
	st := &fakeStore{byID: map[string]*types.SandboxInfo{"native": native}}
	wm := &fakeWorkloadManager{status: http.StatusOK}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/sandboxes/native/timeout", strings.NewReader(`{"timeout":60}`))
	newTestEngine(st, wm).ServeHTTP(w, req)
	require.Equal(t, http.StatusNotFound, w.Code)
	assert.Empty(t, wm.updatedID)
}

func TestHandler_Connect(t *testing.T) {
	now := time.Now().UTC()
	sb := makeE2BSandbox("sess-1", now, now.Add(time.Hour))
	st := &fakeStore{byID: map[string]*types.SandboxInfo{sb.SessionID: sb}}
	for _, tc := range []struct {
		name    string
		body    string
		wantTTL int64
	}{
		{name: "explicit timeout", body: `{"timeout":900}`, wantTTL: 900},
		{name: "omitted timeout", body: "{}", wantTTL: 300},
		{name: "empty body", wantTTL: 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wm := &fakeWorkloadManager{status: http.StatusOK}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v2/sandboxes/sess-1/connect", strings.NewReader(tc.body))
			newTestEngine(st, wm).ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, sb.SessionID, wm.updatedID)
			assert.Equal(t, types.UpdateSandboxTTLRequest{Mode: "extend", TTL: &tc.wantTTL}, wm.update)
			var detail SandboxDetail
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
			assert.Equal(t, sb.SessionID, detail.SandboxID)
			assert.Equal(t, sb.ExpiresAt, detail.EndAt)
			assert.Equal(t, sb.EnvdAccessToken, detail.EnvdAccessToken)
		})
	}
}

func TestHandler_ConnectWithoutEnvd(t *testing.T) {
	sb := makeE2BSandbox("native", time.Now(), time.Now().Add(time.Minute))
	sb.EnvdVersion = ""
	sb.EnvdAccessToken = ""
	st := &fakeStore{byID: map[string]*types.SandboxInfo{sb.SessionID: sb}}
	wm := &fakeWorkloadManager{status: http.StatusOK}
	w := httptest.NewRecorder()
	newTestEngine(st, wm).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v2/sandboxes/native/connect", nil))
	require.Equal(t, http.StatusNotFound, w.Code)
	assert.Empty(t, wm.updatedID)
	assert.True(t, st.idleDeadline.IsZero())
}

func TestHandler_ConnectRefreshesIdleDeadline(t *testing.T) {
	now := time.Now().UTC()
	sb := makeE2BSandbox("sess-1", now.Add(-590*time.Second), now.Add(time.Hour))
	sb.IdleTimeout.Duration = 10 * time.Minute
	sb.MaxExpiresAt = now.Add(2 * time.Hour)
	st := &fakeStore{
		byID:         map[string]*types.SandboxInfo{sb.SessionID: sb},
		idleDeadline: sb.IdleExpiryTime(sb.CreatedAt),
	}
	wm := &fakeWorkloadManager{status: http.StatusOK}
	w := httptest.NewRecorder()
	newTestEngine(st, wm).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v2/sandboxes/sess-1/connect", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.WithinDuration(t, now.Add(10*time.Minute), st.idleDeadline, time.Second)
	assert.Equal(t, now.Add(time.Hour), sb.ExpiresAt)
	assert.Equal(t, now.Add(2*time.Hour), sb.MaxExpiresAt)
}

func TestHandler_ConnectSandboxDeletedDuringUpdate(t *testing.T) {
	wm := &fakeWorkloadManager{status: http.StatusNotFound}
	w := httptest.NewRecorder()
	sb := makeE2BSandbox("missing", time.Now(), time.Now().Add(time.Hour))
	st := &fakeStore{byID: map[string]*types.SandboxInfo{sb.SessionID: sb}}
	newTestEngine(st, wm).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v2/sandboxes/missing/connect", nil))
	assert.True(t, st.idleDeadline.IsZero())
	require.Equal(t, http.StatusNotFound, w.Code)
	assert.JSONEq(t, `{"code":404,"message":"sandbox not found"}`, w.Body.String())
}

func TestHandler_SetTimeout(t *testing.T) {
	sb := makeE2BSandbox("sess-1", time.Now(), time.Now().Add(time.Hour))
	st := &fakeStore{byID: map[string]*types.SandboxInfo{sb.SessionID: sb}}
	for _, timeout := range []int64{0, 1, 900} {
		t.Run(fmt.Sprint(timeout), func(t *testing.T) {
			wm := &fakeWorkloadManager{status: http.StatusOK}
			w := httptest.NewRecorder()
			body := fmt.Sprintf(`{"timeout":%d}`, timeout)
			req := httptest.NewRequest(http.MethodPost, "/sandboxes/sess-1/timeout", strings.NewReader(body))
			newTestEngine(st, wm).ServeHTTP(w, req)

			require.Equal(t, http.StatusNoContent, w.Code)
			assert.Equal(t, "sess-1", wm.updatedID)
			assert.Equal(t, types.UpdateSandboxTTLRequest{Mode: "set", TTL: &timeout}, wm.update)
		})
	}
}

func TestHandler_InvalidTimeout(t *testing.T) {
	const (
		timeout = "/sandboxes/sess-1/timeout"
		connect = "/v2/sandboxes/sess-1/connect"
	)
	for _, tc := range []struct{ name, path, body string }{
		{"missing", timeout, "{}"},
		{"null", timeout, `{"timeout":null}`},
		{"empty body", timeout, ""},
		{"zero", connect, `{"timeout":0}`},
		{"negative", timeout, `{"timeout":-1}`},
		{"overflow", timeout, `{"timeout":9223372037}`},
		{"malformed", connect, "{"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wm := &fakeWorkloadManager{status: http.StatusOK}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			newTestEngine(nil, wm).ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
			assert.Empty(t, wm.updatedID)
		})
	}
}

func TestHandler_CreateSandboxErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wm         *fakeWorkloadManager
		want       int
	}{
		{"malformed", `{`, nil, 400},
		{"missing template", `{}`, nil, 400},
		{"zero timeout", `{"templateID":"base","timeout":0}`, nil, 400},
		{"invalid idle timeout", `{"templateID":"base","metadata":{"agentcube.io/idle-timeout":"1m"}}`, nil, 400},
		{"negative idle timeout", `{"templateID":"base","metadata":{"agentcube.io/idle-timeout":"-1"}}`, nil, 400},
		{"autoPause", `{"templateID":"base","autoPause":true}`, nil, 501},
		{"volumeMounts", `{"templateID":"base","volumeMounts":[{"name":"data","path":"/data"}]}`, nil, 501},
		{"allow_internet_access", `{"templateID":"base","allow_internet_access":false}`, nil, 501},
		{"allowInternetAccess", `{"templateID":"base","allowInternetAccess":false}`, nil, 501},
		{"network", `{"templateID":"base","network":{"denyOut":["0.0.0.0/0"]}}`, nil, 501},
		{"unknown template", `{"templateID":"base"}`, &fakeWorkloadManager{status: 404}, 404},
		{"WM error", `{"templateID":"base"}`, &fakeWorkloadManager{err: errors.New("unavailable")}, 502},
		{"unexpected status", `{"templateID":"base"}`, &fakeWorkloadManager{status: 201}, 502},
		{"empty response", `{"templateID":"base"}`, &fakeWorkloadManager{status: 200}, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			newTestEngine(nil, tc.wm).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v2/sandboxes", strings.NewReader(tc.body)))
			require.Equal(t, tc.want, w.Code)
			var response ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			assert.Equal(t, tc.want, response.Code)
			assert.NotEmpty(t, response.Message)
		})
	}
}

func TestUnsupportedRoutes(t *testing.T) {
	engine := newTestEngine(nil, nil)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/sandboxes/sess-1/pause"},
		{http.MethodPost, "/sandboxes/sess-1/resume"},
		{http.MethodPost, "/sandboxes/sess-1/fork"},
		{http.MethodPost, "/sandboxes/sess-1/snapshots"},
		{http.MethodGet, "/snapshots"},
		{http.MethodGet, "/sandboxes/metrics"},
		{http.MethodPut, "/sandboxes/sess-1/network"},
		{http.MethodGet, "/templates/base/builds/build-1/status"},
		{http.MethodPost, "/v3/templates"},
		{http.MethodDelete, "/secrets/key"},
		{http.MethodGet, "/volumes"},
		{http.MethodPut, "/volumecontent/vol/file"},
		{http.MethodPatch, "/volumecontent/vol/path"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			require.Equal(t, http.StatusNotImplemented, w.Code)
			var response ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			assert.Equal(t, w.Code, response.Code)
			assert.NotEmpty(t, response.Message)
		})
	}
}

func TestUnknownRoutes(t *testing.T) {
	engine := newTestEngine(nil, nil)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/sandboxes/id/pause"},
		{http.MethodGet, "/templates/base/unknown"},
		{http.MethodGet, "/v1/unknown"},
		{http.MethodGet, "/v2/sandboxes/id/unknown"},
	} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		assert.Equal(t, http.StatusNotFound, w.Code, "%s %s", tc.method, tc.path)
	}
}
