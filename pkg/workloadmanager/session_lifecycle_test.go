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
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

func generateTestRSAKeyPair(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pubBytes, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	require.NoError(t, err)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubBytes}))
	return priv, pubPEM
}

func signTestIdentityToken(t *testing.T, priv *rsa.PrivateKey, sub string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"sub": sub,
		"aud": "workloadmanager",
		"exp": time.Now().Add(5 * time.Minute).Unix(),
		"iat": time.Now().Unix(),
	})
	s, err := tok.SignedString(priv)
	require.NoError(t, err)
	return s
}

type sessionMemStore struct {
	fakeStore
	items map[string]*types.SandboxInfo
}

func (m *sessionMemStore) GetSandboxBySessionID(_ context.Context, sessionID string) (*types.SandboxInfo, error) {
	sb, ok := m.items[sessionID]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *sb
	return &cp, nil
}

func (m *sessionMemStore) UpdateSandboxExpiry(_ context.Context, sessionID string, expiresAt time.Time, extendOnly bool) (*types.SandboxInfo, error) {
	sb, ok := m.items[sessionID]
	if !ok {
		return nil, store.ErrNotFound
	}
	if !extendOnly || expiresAt.After(sb.ExpiresAt) {
		sb.ExpiresAt = expiresAt
	}
	cp := *sb
	return &cp, nil
}

func (m *sessionMemStore) DeleteSandboxBySessionID(_ context.Context, sessionID string) error {
	m.deleteSessionCalls++
	delete(m.items, sessionID)
	return nil
}

func TestUpdateSandboxTTL_Zero(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv, pubPEM := generateTestRSAKeyPair(t)
	setCachedPublicKeyForTest(t, pubPEM)
	token := signTestIdentityToken(t, priv, "owner-a")

	const (
		sandboxPath = "/v1/sandboxes/sess-a/ttl"
		nativePath  = "/v1/code-interpreter/sessions/sess-a/ttl"
	)
	for _, tc := range []struct {
		name, path, body string
		wantCode         int
	}{
		{"sandbox set zero", sandboxPath, `{"ttl":0,"mode":"set"}`, http.StatusOK},
		{"sandbox extend zero", sandboxPath, `{"ttl":0,"mode":"extend"}`, http.StatusBadRequest},
		{"sandbox missing ttl", sandboxPath, `{"mode":"set"}`, http.StatusBadRequest},
		{"native set zero", nativePath, `{"ttl":0,"mode":"set"}`, http.StatusBadRequest},
		{"native missing ttl", nativePath, `{"mode":"set"}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			expiresAt := now.Add(5 * time.Minute)
			sandbox := &types.SandboxInfo{
				WorkloadKind: types.CodeInterpreterKind,
				SessionID:    "sess-a",
				OwnerID:      "owner-a",
				Status:       types.SandboxStatusReady,
				CreatedAt:    now,
				ExpiresAt:    expiresAt,
				MaxExpiresAt: now.Add(30 * time.Minute),
			}
			srv := newFakeServer()
			srv.storeClient = &sessionMemStore{items: map[string]*types.SandboxInfo{"sess-a": sandbox}}
			srv.setupRoutes()

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPatch, tc.path, bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(identityJWTHeader, token)
			srv.router.ServeHTTP(w, req)

			require.Equal(t, tc.wantCode, w.Code, w.Body.String())
			if tc.wantCode == http.StatusOK {
				assert.False(t, sandbox.IsActive(time.Now()))
			} else {
				assert.Equal(t, expiresAt, sandbox.ExpiresAt)
			}
		})
	}
}

func TestSessionLifecycleHandlers_OwnershipWorkloadKindAndTTL(t *testing.T) {
	gin.SetMode(gin.TestMode)
	priv, pubPEM := generateTestRSAKeyPair(t)
	setCachedPublicKeyForTest(t, pubPEM)

	now := time.Now().UTC().Truncate(time.Second)
	mem := &sessionMemStore{
		items: map[string]*types.SandboxInfo{
			"sess-a": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.CodeInterpreterKind,
				SessionID:        "sess-a",
				Name:             "sb-a",
				SandboxNamespace: "ns-a",
				OwnerID:          "owner-a",
				Status:           "ready",
				CreatedAt:        now,
				ExpiresAt:        now.Add(5 * time.Minute),
				MaxExpiresAt:     now.Add(30 * time.Minute),
			},
			"sess-legacy": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.CodeInterpreterKind,
				SessionID:        "sess-legacy",
				Name:             "sb-legacy",
				SandboxNamespace: "ns-a",
				OwnerID:          "owner-a",
				Status:           "ready",
				CreatedAt:        now,
				ExpiresAt:        now.Add(5 * time.Minute),
			},
			"sess-creating": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.CodeInterpreterKind,
				SessionID:        "sess-creating",
				Name:             "sb-creating",
				SandboxNamespace: "ns-a",
				OwnerID:          "owner-a",
				Status:           "creating",
				CreatedAt:        now,
				ExpiresAt:        now.Add(5 * time.Minute),
				MaxExpiresAt:     now.Add(30 * time.Minute),
			},
			"sess-agent": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.AgentRuntimeKind,
				SessionID:        "sess-agent",
				Name:             "sb-agent",
				SandboxNamespace: "ns-a",
				OwnerID:          "owner-a",
				Status:           "ready",
				CreatedAt:        now,
				ExpiresAt:        now.Add(5 * time.Minute),
			},
			"sess-claim": {
				Kind:             types.SandboxClaimsKind,
				WorkloadKind:     types.CodeInterpreterKind,
				SessionID:        "sess-claim",
				Name:             "claim-a",
				SandboxNamespace: "ns-a",
				OwnerID:          "owner-a",
				Status:           "ready",
				CreatedAt:        now,
				ExpiresAt:        now.Add(5 * time.Minute),
				MaxExpiresAt:     now.Add(30 * time.Minute),
			},
			"sess-unknown-kind": {
				Kind:             types.SandboxKind,
				SessionID:        "sess-unknown-kind",
				Name:             "sb-unknown",
				SandboxNamespace: "ns-a",
				OwnerID:          "owner-a",
				Status:           "ready",
				CreatedAt:        now,
				ExpiresAt:        now.Add(5 * time.Minute),
			},
			"sess-ownerless": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.CodeInterpreterKind,
				SessionID:        "sess-ownerless",
				Name:             "sb-ownerless",
				SandboxNamespace: "ns-a",
				Status:           "ready",
				CreatedAt:        now,
				ExpiresAt:        now.Add(5 * time.Minute),
			},
			"sess-e2b": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.CodeInterpreterKind,
				SessionID:        "sess-e2b",
				Name:             "sb-e2b",
				SandboxNamespace: "ns-a",
				OwnerID:          "owner-a",
				EnvdAccessToken:  "envd-secret",
				Status:           "ready",
				CreatedAt:        now,
				ExpiresAt:        now.Add(5 * time.Minute),
			},
		},
	}

	srv := newFakeServer()
	srv.storeClient = mem
	srv.setupRoutes()

	tokA := signTestIdentityToken(t, priv, "owner-a")
	tokB := signTestIdentityToken(t, priv, "owner-b")

	// TTL update without verified owner identity returns 401.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-a/ttl", bytes.NewBufferString(`{"ttl":600,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// Invalid TTL body returns 400.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-a/ttl", bytes.NewBufferString(`{"ttl":0,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)

	// Unknown session returns 404.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/missing/ttl", bytes.NewBufferString(`{"ttl":600,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)

	// AgentRuntime session on CodeInterpreter PATCH/DELETE routes returns 404.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-agent/ttl", bytes.NewBufferString(`{"ttl":600,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/code-interpreter/sessions/sess-agent", nil)
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)

	// E2B session on native CodeInterpreter PATCH/DELETE routes returns 404.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-e2b/ttl", bytes.NewBufferString(`{"ttl":600,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/code-interpreter/sessions/sess-e2b", nil)
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)

	// Cross-owner TTL update returns 403.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-a/ttl", bytes.NewBufferString(`{"ttl":600,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokB)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)

	// TTL update on a non-ready ("creating") session is rejected with 409 Conflict.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-creating/ttl", bytes.NewBufferString(`{"ttl":600,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusConflict, w.Code)

	// TTL extend past MaxExpiresAt is capped to MaxExpiresAt (now + 30m).
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-a/ttl", bytes.NewBufferString(`{"ttl":7200,"mode":"extend"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var ttlResp types.UpdateSandboxTTLResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &ttlResp))
	assert.WithinDuration(t, now.Add(30*time.Minute), ttlResp.ExpiresAt, 2*time.Second)

	// Legacy session without stored MaxExpiresAt cannot be extended past its existing ExpiresAt.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-legacy/ttl", bytes.NewBufferString(`{"ttl":7200,"mode":"extend"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &ttlResp))
	assert.WithinDuration(t, now.Add(5*time.Minute), ttlResp.ExpiresAt, 2*time.Second)

	// TTL set can shorten an active session's expiry.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-a/ttl", bytes.NewBufferString(`{"ttl":120,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &ttlResp))
	assert.WithinDuration(t, time.Now().Add(120*time.Second), ttlResp.ExpiresAt, 3*time.Second)

	// Cross-owner delete and missing identity delete are both rejected with 403.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/code-interpreter/sessions/sess-a", nil)
	req.Header.Set(identityJWTHeader, tokB)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/code-interpreter/sessions/sess-a", nil)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)

	// Unknown WorkloadKind on CodeInterpreter TTL PATCH returns 404.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/v1/code-interpreter/sessions/sess-unknown-kind/ttl", bytes.NewBufferString(`{"ttl":600,"mode":"set"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)

	// Namespace mismatch on delete is rejected with 403 (both owned and ownerless).
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/code-interpreter/sessions/sess-a?namespace=other-ns", nil)
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/code-interpreter/sessions/sess-ownerless?namespace=other-ns", nil)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)

	// AgentRuntime delete route must not delete a CodeInterpreter session (claim or direct).
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/agent-runtime/sessions/sess-claim", nil)
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/agent-runtime/sessions/sess-a", nil)
	req.Header.Set(identityJWTHeader, tokA)
	srv.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)

	assert.Equal(t, 0, mem.deleteSessionCalls)
}

func TestDeleteSandboxRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)

	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "agents.x-k8s.io/v1beta1",
			"kind":       "Sandbox",
			"metadata": map[string]any{
				"name":      "sb-ci",
				"namespace": "tenant-a",
			},
		},
	}
	dc := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), obj)

	mem := &sessionMemStore{
		items: map[string]*types.SandboxInfo{
			"sess-ci": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.CodeInterpreterKind,
				SandboxNamespace: "tenant-a",
				Name:             "sb-ci",
				SessionID:        "sess-ci",
			},
			"sess-agent": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.AgentRuntimeKind,
				SandboxNamespace: "default",
				Name:             "sb-agent",
				SessionID:        "sess-agent",
			},
			"sess-owned": {
				Kind:             types.SandboxKind,
				WorkloadKind:     types.CodeInterpreterKind,
				SandboxNamespace: "default",
				Name:             "sb-owned",
				SessionID:        "sess-owned",
				OwnerID:          "user-a",
			},
		},
	}

	srv := newFakeServer()
	srv.storeClient = mem
	srv.k8sClient.dynamicClient = dc
	srv.setupRoutes()

	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/v1/sandboxes/sess-ci", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, mem.deleteSessionCalls)
	_, err := dc.Resource(SandboxGVR).Namespace("tenant-a").Get(context.Background(), "sb-ci", metav1.GetOptions{})
	require.True(t, apierrors.IsNotFound(err), "expected sandbox resource to be deleted, got err=%v", err)

	w = httptest.NewRecorder()
	srv.router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/v1/sandboxes/sess-agent", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 2, mem.deleteSessionCalls)

	w = httptest.NewRecorder()
	srv.router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/v1/sandboxes/missing", nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, 2, mem.deleteSessionCalls)

	w = httptest.NewRecorder()
	srv.router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/v1/sandboxes/sess-owned", nil))
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, 2, mem.deleteSessionCalls)
}

func TestUpdateAgentRuntimeSandboxTTL(t *testing.T) {
	agents := newCubeFactory().Runtime().V1alpha1().AgentRuntimes()
	agent := &runtimev1alpha1.AgentRuntime{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentRuntimeName, Namespace: testNamespace},
		Spec: runtimev1alpha1.AgentRuntimeSpec{
			Template:           &runtimev1alpha1.SandboxTemplate{},
			MaxSessionDuration: &metav1.Duration{Duration: 2 * time.Hour},
		},
	}
	require.NoError(t, agents.Informer().GetStore().Add(agent))
	ifm := &Informers{AgentRuntimeLister: agents.Lister()}
	cr, entry, err := buildSandboxByAgentRuntime(agent.Namespace, agent.Name, "", time.Minute, 0, ifm)
	require.NoError(t, err)
	cr.Status.Conditions = []metav1.Condition{{Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue}}
	sb := buildSandboxInfo(cr, "127.0.0.1", entry)
	require.NotNil(t, cr.Spec.ShutdownTime)
	require.Equal(t, cr.Spec.ShutdownTime.Time, sb.MaxExpiresAt)
	require.WithinDuration(t, time.Now().Add(time.Minute), sb.ExpiresAt, 2*time.Second)

	srv := newFakeServer()
	srv.storeClient = &sessionMemStore{items: map[string]*types.SandboxInfo{sb.SessionID: sb}}
	srv.setupRoutes()
	patch := func(body string) int {
		w := httptest.NewRecorder()
		srv.router.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/v1/sandboxes/"+sb.SessionID+"/ttl", bytes.NewBufferString(body)))
		return w.Code
	}

	require.Equal(t, http.StatusOK, patch(`{"ttl":300,"mode":"extend"}`))
	assert.WithinDuration(t, time.Now().Add(5*time.Minute), sb.ExpiresAt, 2*time.Second)
	require.Equal(t, http.StatusOK, patch(`{"ttl":10800,"mode":"extend"}`))
	assert.Equal(t, sb.MaxExpiresAt, sb.ExpiresAt)
	require.Equal(t, http.StatusOK, patch(`{"ttl":60,"mode":"extend"}`))
	assert.Equal(t, sb.MaxExpiresAt, sb.ExpiresAt)
	require.Equal(t, http.StatusOK, patch(`{"ttl":120,"mode":"set"}`))
	assert.WithinDuration(t, time.Now().Add(2*time.Minute), sb.ExpiresAt, 2*time.Second)

	before := sb.ExpiresAt
	sb.OwnerID = "user-a"
	require.Equal(t, http.StatusForbidden, patch(`{"ttl":600}`))
	assert.Equal(t, before, sb.ExpiresAt)
}
