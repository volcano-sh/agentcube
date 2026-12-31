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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"

	cubefake "github.com/volcano-sh/agentcube/client-go/clientset/versioned/fake"
	cubeinformers "github.com/volcano-sh/agentcube/client-go/informers/externalversions"
	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

func newE2BTestServer(t *testing.T, objects ...runtime.Object) (*Server, *recordingStore, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	cubeClient := cubefake.NewSimpleClientset(objects...)
	cubeFactory := cubeinformers.NewSharedInformerFactory(cubeClient, 0)
	ciInformer := cubeFactory.Runtime().V1alpha1().CodeInterpreters()
	arInformer := cubeFactory.Runtime().V1alpha1().AgentRuntimes()
	for _, obj := range objects {
		require.NoError(t, ciInformer.Informer().GetStore().Add(obj))
	}

	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	st := &recordingStore{}
	srv := &Server{
		config: &Config{
			SandboxReadyProbeTimeout:  50 * time.Millisecond,
			SandboxReadyProbeInterval: 5 * time.Millisecond,
		},
		k8sClient:         &K8sClient{dynamicClient: dynamicClient},
		sandboxController: &SandboxReconciler{},
		storeClient:       st,
		informers: &Informers{
			AgentRuntimeLister:    arInformer.Lister(),
			CodeInterpreterLister: ciInformer.Lister(),
		},
	}
	srv.setupRoutes()
	return srv, st, dynamicClient
}

func e2bCodeInterpreter(name string, warmPoolSize *int32) *runtimev1alpha1.CodeInterpreter {
	return &runtimev1alpha1.CodeInterpreter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: defaultE2BNamespace,
			UID:       "ci-uid-1",
		},
		Spec: runtimev1alpha1.CodeInterpreterSpec{
			AuthMode:           runtimev1alpha1.AuthModeNone,
			MaxSessionDuration: &metav1.Duration{Duration: 2 * time.Hour},
			SessionTimeout:     &metav1.Duration{Duration: 15 * time.Minute},
			WarmPoolSize:       warmPoolSize,
			Template: &runtimev1alpha1.CodeInterpreterSandboxTemplate{
				Image: "example.com/e2b-ci:latest",
			},
		},
	}
}

func postE2BSandbox(srv *Server, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/e2b/sandboxes", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)
	return w
}

func notifyDirectSandboxReady(t *testing.T, srv *Server, dynamicClient *dynamicfake.FakeDynamicClient, podIP string) *sandboxv1beta1.Sandbox {
	t.Helper()
	var created sandboxv1beta1.Sandbox
	dynamicClient.PrependReactor("create", "sandboxes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateAction)
		require.True(t, ok)
		obj, ok := createAction.GetObject().(*unstructured.Unstructured)
		require.True(t, ok)
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &created))

		ready := created.DeepCopy()
		ready.UID = "sb-uid-123"
		ready.CreationTimestamp = metav1.Now()
		ready.Status = sandboxv1beta1.SandboxStatus{
			Conditions: []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}},
			PodIPs: []string{podIP},
		}

		go func() {
			srv.sandboxController.mu.Lock()
			var ch chan SandboxStatusUpdate
			for _, c := range srv.sandboxController.watchers {
				ch = c
				break
			}
			srv.sandboxController.mu.Unlock()
			if ch != nil {
				ch <- SandboxStatusUpdate{Sandbox: ready}
			}
		}()
		return false, nil, nil
	})
	return &created
}

func TestHandleE2BSandboxCreate_DirectSuccess(t *testing.T) {
	var (
		initPodIP   string
		initEnvVars map[string]string
		initToken   string
	)
	calls := stubEntrypointDial(t, func(int, string) error {
		return nil
	})

	srv, st, dc := newE2BTestServer(t, e2bCodeInterpreter("e2b-py", nil))
	created := notifyDirectSandboxReady(t, srv, dc, "10.0.0.42")
	srv.envdInit = func(_ context.Context, podIP string, envVars map[string]string, accessToken string) (string, error) {
		initPodIP = podIP
		initEnvVars = envVars
		initToken = accessToken
		return "0.5.3", nil
	}

	start := time.Now()
	w := postE2BSandbox(srv, `{"templateId":"e2b-py","ttl":600,"idleTimeout":120,"envVars":{"A":"1"},"metadata":{"user":"alice"}}`, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp types.CreateE2BSandboxResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.NotEmpty(t, resp.SessionID)
	assert.Equal(t, "e2b-py", resp.TemplateID)
	assert.Equal(t, "0.5.3", resp.EnvdVersion)
	assert.Equal(t, initToken, resp.EnvdAccessToken)
	assert.Len(t, resp.EnvdAccessToken, envdAccessTokenBytes*2)
	assert.Equal(t, map[string]string{"user": "alice"}, resp.Metadata)
	assert.WithinDuration(t, start.Add(10*time.Minute), resp.ExpiresAt, 5*time.Second)

	require.NotEmpty(t, *calls)
	assert.Equal(t, "10.0.0.42:49983", (*calls)[0].endpoint)
	assert.Equal(t, "10.0.0.42", initPodIP)
	assert.Equal(t, map[string]string{"A": "1"}, initEnvVars)

	require.NotNil(t, created.Spec.ShutdownTime)
	assert.WithinDuration(t, start.Add(2*time.Hour), created.Spec.ShutdownTime.Time, 5*time.Second)

	require.NotNil(t, st.lastUpdated)
	assert.Equal(t, resp.SessionID, st.lastUpdated.SessionID)
	assert.Equal(t, "e2b-py", st.lastUpdated.TemplateID)
	assert.Equal(t, "0.5.3", st.lastUpdated.EnvdVersion)
	assert.Equal(t, initToken, st.lastUpdated.EnvdAccessToken)
	assert.Equal(t, types.SandboxStatusReady, st.lastUpdated.Status)
	assert.Equal(t, "", st.lastUpdated.OwnerID)
	assert.Equal(t, 120*time.Second, st.lastUpdated.IdleTimeout.Duration)
	assert.Equal(t, map[string]string{"user": "alice"}, st.lastUpdated.Metadata)
	require.Len(t, st.lastUpdated.EntryPoints, 1)
	assert.Equal(t, "10.0.0.42:49983", st.lastUpdated.EntryPoints[0].Endpoint)
}

func TestHandleE2BSandboxCreate_WarmPoolSuccess(t *testing.T) {
	stubEntrypointDial(t, func(_ int, endpoint string) error {
		assert.Equal(t, "10.0.0.88:49983", endpoint)
		return nil
	})

	poolSize := int32(2)
	srv, st, dc := newE2BTestServer(t, e2bCodeInterpreter("e2b-warm", &poolSize))
	srv.envdInit = func(_ context.Context, podIP string, _ map[string]string, _ string) (string, error) {
		assert.Equal(t, "10.0.0.88", podIP)
		return "0.5.4", nil
	}

	var claimName string
	dc.PrependReactor("get", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		getAction, ok := action.(k8stesting.GetAction)
		require.True(t, ok)
		switch {
		case action.GetResource() == SandboxClaimGVR:
			claimName = getAction.GetName()
			claim := &extensionsv1beta1.SandboxClaim{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "extensions.agents.x-k8s.io/v1beta1",
					Kind:       types.SandboxClaimsKind,
				},
				ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: defaultE2BNamespace},
				Status: extensionsv1beta1.SandboxClaimStatus{
					SandboxStatus: extensionsv1beta1.SandboxStatus{Name: "warm-sb-1"},
				},
			}
			claimObj, convErr := runtime.DefaultUnstructuredConverter.ToUnstructured(claim)
			require.NoError(t, convErr)
			return true, &unstructured.Unstructured{Object: claimObj}, nil
		case action.GetResource() == SandboxGVR && getAction.GetName() == "warm-sb-1":
			return true, &unstructured.Unstructured{
				Object: map[string]any{
					"apiVersion": "agents.x-k8s.io/v1beta1",
					"kind":       types.SandboxKind,
					"metadata": map[string]any{
						"name":              "warm-sb-1",
						"namespace":         defaultE2BNamespace,
						"uid":               "adopted-uid-1",
						"creationTimestamp": metav1.Now().Format(time.RFC3339),
					},
					"status": map[string]any{
						"conditions": []any{map[string]any{
							"type":   string(sandboxv1beta1.SandboxConditionReady),
							"status": string(metav1.ConditionTrue),
						}},
						"podIPs": []any{"10.0.0.88"},
					},
				},
			}, nil
		default:
			return false, nil, nil
		}
	})

	w := postE2BSandbox(srv, `{"templateId":"e2b-warm"}`, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp types.CreateE2BSandboxResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "e2b-warm", resp.TemplateID)
	assert.Equal(t, "0.5.4", resp.EnvdVersion)
	require.NotNil(t, st.lastUpdated)
	assert.Equal(t, claimName, st.lastUpdated.Name)
	assert.Equal(t, defaultE2BNamespace, st.lastUpdated.SandboxNamespace)
	assert.Equal(t, types.SandboxClaimsKind, st.lastUpdated.Kind)
	assert.Equal(t, "adopted-uid-1", st.lastUpdated.SandboxID)
}

func TestHandleE2BSandboxCreate_ExpiresDuringCreation(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		initDelay, storeDelay time.Duration
		updateActivityErr     error
	}{
		{"during init", 5 * time.Second, 0, store.ErrNotFound},
		{"during store write", 4900 * time.Millisecond, 200 * time.Millisecond, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stubEntrypointDial(t, func(int, string) error { return nil })
				srv, st, dc := newE2BTestServer(t, e2bCodeInterpreter("e2b-expire", nil))
				st.updateActivityDelay = tc.storeDelay
				st.updateActivityErr = tc.updateActivityErr
				created := notifyDirectSandboxReady(t, srv, dc, "10.0.0.9")
				srv.envdInit = func(context.Context, string, map[string]string, string) (string, error) {
					time.Sleep(tc.initDelay)
					return "0.5.3", nil
				}

				w := postE2BSandbox(srv, `{"templateId":"e2b-expire","ttl":5}`, nil)
				require.Equal(t, http.StatusGatewayTimeout, w.Code, w.Body.String())
				assert.Equal(t, 1, st.deleteSessionCalls)
				assert.Equal(t, 1, st.updateActivityCalls)
				_, err := dc.Resource(SandboxGVR).Namespace(created.Namespace).Get(t.Context(), created.Name, metav1.GetOptions{})
				assert.True(t, apierrors.IsNotFound(err))
			})
		})
	}
}

func TestHandleE2BSandboxCreate_RollbackOnEnvdInitFailure(t *testing.T) {
	t.Run("direct sandbox missing envd version", func(t *testing.T) {
		stubEntrypointDial(t, func(int, string) error { return nil })
		srv, st, dc := newE2BTestServer(t, e2bCodeInterpreter("e2b-fail", nil))
		envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		defer envd.Close()
		notifyDirectSandboxReady(t, srv, dc, serverHost(t, envd.URL))

		var deleted bool
		dc.PrependReactor("delete", "sandboxes", func(k8stesting.Action) (bool, runtime.Object, error) {
			deleted = true
			return false, nil, nil
		})
		srv.envdInit = newTestEnvdClient(t, envd.URL).init

		w := postE2BSandbox(srv, `{"templateId":"e2b-fail"}`, nil)
		require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
		assert.True(t, deleted)
		assert.Equal(t, 1, st.deleteSessionCalls)
		assert.Equal(t, 0, st.updateCalls)
	})

	t.Run("sandbox claim", func(t *testing.T) {
		stubEntrypointDial(t, func(int, string) error { return nil })
		poolSize := int32(1)
		srv, st, dc := newE2BTestServer(t, e2bCodeInterpreter("e2b-warm-fail", &poolSize))

		var deletedClaim bool
		dc.PrependReactor("get", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetResource() == SandboxClaimGVR {
				claim := &extensionsv1beta1.SandboxClaim{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "extensions.agents.x-k8s.io/v1beta1",
						Kind:       types.SandboxClaimsKind,
					},
					ObjectMeta: metav1.ObjectMeta{Name: "claim-x", Namespace: defaultE2BNamespace},
					Status: extensionsv1beta1.SandboxClaimStatus{
						SandboxStatus: extensionsv1beta1.SandboxStatus{Name: "warm-sb-x"},
					},
				}
				claimObj, convErr := runtime.DefaultUnstructuredConverter.ToUnstructured(claim)
				require.NoError(t, convErr)
				return true, &unstructured.Unstructured{Object: claimObj}, nil
			}
			if action.GetResource() == SandboxGVR {
				return true, &unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "agents.x-k8s.io/v1beta1",
						"kind":       types.SandboxKind,
						"metadata": map[string]any{
							"name":              "warm-sb-x",
							"namespace":         defaultE2BNamespace,
							"uid":               "uid-x",
							"creationTimestamp": metav1.Now().Format(time.RFC3339),
						},
						"status": map[string]any{
							"conditions": []any{map[string]any{
								"type":   string(sandboxv1beta1.SandboxConditionReady),
								"status": string(metav1.ConditionTrue),
							}},
							"podIPs": []any{"10.0.0.10"},
						},
					},
				}, nil
			}
			return false, nil, nil
		})
		dc.PrependReactor("delete", "sandboxclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
			deletedClaim = true
			return false, nil, nil
		})
		srv.envdInit = func(context.Context, string, map[string]string, string) (string, error) {
			return "", errors.New("init failed")
		}

		w := postE2BSandbox(srv, `{"templateId":"e2b-warm-fail"}`, nil)
		require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
		assert.True(t, deletedClaim)
		assert.Equal(t, 1, st.deleteSessionCalls)
		assert.Equal(t, 0, st.updateCalls)
	})

	t.Run("context canceled", func(t *testing.T) {
		stubEntrypointDial(t, func(int, string) error { return nil })
		srv, st, dc := newE2BTestServer(t, e2bCodeInterpreter("e2b-cancel", nil))
		notifyDirectSandboxReady(t, srv, dc, "10.0.0.11")

		var deleted bool
		dc.PrependReactor("delete", "sandboxes", func(k8stesting.Action) (bool, runtime.Object, error) {
			deleted = true
			return false, nil, nil
		})
		srv.envdInit = func(context.Context, string, map[string]string, string) (string, error) {
			return "", context.Canceled
		}

		w := postE2BSandbox(srv, `{"templateId":"e2b-cancel"}`, nil)
		require.Equal(t, 499, w.Code, w.Body.String())
		assert.True(t, deleted)
		assert.Equal(t, 1, st.deleteSessionCalls)
		assert.Equal(t, 0, st.updateCalls)
	})
}

func TestHandleE2BSandboxCreate_Errors(t *testing.T) {
	_, pubPEM := generateTestRSAKeyPair(t)
	setCachedPublicKeyForTest(t, pubPEM)

	srv, _, _ := newE2BTestServer(t, &runtimev1alpha1.CodeInterpreter{
		ObjectMeta: metav1.ObjectMeta{Name: "other-ns-ci", Namespace: "other"},
		Spec: runtimev1alpha1.CodeInterpreterSpec{
			AuthMode: runtimev1alpha1.AuthModeNone,
			Template: &runtimev1alpha1.CodeInterpreterSandboxTemplate{
				Image: "example.com/ci:latest",
				Environment: []corev1.EnvVar{
					{Name: "K", Value: "V"},
				},
			},
		},
	})

	tests := []struct {
		name     string
		body     string
		headers  map[string]string
		wantCode int
		wantSub  string
	}{
		{name: "invalid json", body: `{`, wantCode: http.StatusBadRequest, wantSub: "Invalid request body"},
		{name: "missing templateId", body: `{}`, wantCode: http.StatusBadRequest, wantSub: "templateId is required"},
		{name: "invalid envVars", body: `{"templateId":"e2b-py","envVars":{"":"v"}}`, wantCode: http.StatusBadRequest, wantSub: "envVars key cannot be empty"},
		{name: "missing template", body: `{"templateId":"does-not-exist"}`, wantCode: http.StatusNotFound},
		{
			name:     "invalid identity token",
			body:     `{"templateId":"e2b-py"}`,
			headers:  map[string]string{identityJWTHeader: "not-a-valid-jwt"},
			wantCode: http.StatusUnauthorized,
			wantSub:  "invalid identity token",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := postE2BSandbox(srv, tc.body, tc.headers)
			assert.Equal(t, tc.wantCode, w.Code, w.Body.String())
			if tc.wantSub != "" {
				assert.True(t, strings.Contains(w.Body.String(), tc.wantSub), w.Body.String())
			}
		})
	}
}
