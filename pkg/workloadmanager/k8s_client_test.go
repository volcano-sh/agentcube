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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

func TestWaitForSandboxReadyUnstructuredConditions(t *testing.T) {
	tests := []struct {
		name      string
		status    map[string]interface{}
		wantReady bool
	}{
		{
			name: "Ready true",
			status: map[string]interface{}{
				"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}},
			},
			wantReady: true,
		},
		{
			name: "Ready false",
			status: map[string]interface{}{
				"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "False"}},
			},
		},
		{
			name: "unknown Ready condition",
			status: map[string]interface{}{
				"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "Unknown"}},
			},
		},
		{
			name: "conditions without Ready",
			status: map[string]interface{}{
				"conditions": []interface{}{map[string]interface{}{"type": "Finished", "status": "True"}},
			},
		},
		{
			name:   "missing status",
			status: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dynamicClient := fake.NewSimpleDynamicClient(runtime.NewScheme())
				gets := 0
				dynamicClient.PrependReactor("get", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
					gets++
					get, ok := action.(ktesting.GetAction)
					require.True(t, ok, "expected a sandbox get action")
					assert.Equal(t, SandboxGVR, get.GetResource())
					assert.Equal(t, "test-ns", get.GetNamespace())
					assert.Equal(t, "sandbox-1", get.GetName())
					obj := &unstructured.Unstructured{Object: map[string]interface{}{
						"apiVersion": "agents.x-k8s.io/v1beta1",
						"kind":       "Sandbox",
						"metadata": map[string]interface{}{
							"name": "sandbox-1", "namespace": "test-ns",
						},
					}}
					if tt.status != nil {
						obj.Object["status"] = tt.status
					}
					return true, obj, nil
				})

				client := &K8sClient{dynamicClient: dynamicClient}
				timeout := 3 * time.Second // At least one two-second polling tick.
				err := client.WaitForSandboxReady(context.Background(), "test-ns", "sandbox-1", timeout)
				if tt.wantReady {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "timeout waiting for sandbox to be ready")
				}
				require.Positive(t, gets, "the test must exercise the unstructured polling path")
			})
		})
	}
}

func TestGetOrCreateUserK8sClient_CacheByToken(t *testing.T) {
	client := &K8sClient{
		baseConfig:  &rest.Config{Host: "https://example.com"},
		clientCache: NewClientCache(10),
	}

	firstClient, err := client.GetOrCreateUserK8sClient("first-token", "default", "runner")
	assert.NoError(t, err)

	sameTokenClient, err := client.GetOrCreateUserK8sClient("first-token", "default", "runner")
	assert.NoError(t, err)
	if firstClient != sameTokenClient {
		t.Errorf("expected same token to reuse cached client")
	}

	secondClient, err := client.GetOrCreateUserK8sClient("second-token", "default", "runner")
	assert.NoError(t, err)
	if firstClient == secondClient {
		t.Errorf("expected changed token to create a new client")
	}

	otherServiceAccountClient, err := client.GetOrCreateUserK8sClient("first-token", "default", "worker")
	assert.NoError(t, err)
	if secondClient == otherServiceAccountClient {
		t.Errorf("expected different service account to create a new client")
	}
}
