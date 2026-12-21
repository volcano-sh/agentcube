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
	"net/http"
	"net/http/httptest"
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
	byID map[string]*types.SandboxInfo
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
func (f *fakeStore) ListActiveSandboxes(_ context.Context, _, _ string) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) ListExpiredSandboxes(_ context.Context, _ time.Time, _ int64) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) ListInactiveSandboxes(_ context.Context, _ time.Time, _ int64) ([]*types.SandboxInfo, error) {
	return nil, nil
}
func (f *fakeStore) UpdateSessionLastActivity(_ context.Context, _ string, _ time.Time) error {
	return nil
}
func (f *fakeStore) IsSessionExpired(_ context.Context, _ string, _ time.Time) (bool, error) {
	return false, nil
}
func (f *fakeStore) Close() error { return nil }

func newTestEngine(st store.Store) *gin.Engine {
	engine := gin.New()
	NewHandler(st).RegisterRoutes(engine)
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
	engine := newTestEngine(&fakeStore{})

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

	st := &fakeStore{
		byID: map[string]*types.SandboxInfo{
			"sess-1":   sb,
			"creating": creating,
			"expired":  makeE2BSandbox("expired", now.Add(-time.Hour), now.Add(-time.Minute)),
		},
	}
	engine := newTestEngine(st)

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

	for _, id := range []string{"does-not-exist", "expired", "creating"} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sandboxes/"+id, nil))
		assert.Equal(t, http.StatusNotFound, w.Code, id)
	}
}
