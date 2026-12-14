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

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

func newTestSandboxClaimReconciler(objects ...runtime.Object) *SandboxClaimReconciler {
	scheme := runtime.NewScheme()
	_ = extensionsv1beta1.AddToScheme(scheme)

	client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build()

	return &SandboxClaimReconciler{
		Client: client,
		Scheme: scheme,
	}
}

func readySandboxClaim(name, namespace string, podIPs ...string) *extensionsv1beta1.SandboxClaim {
	return &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "claim-uid"},
		Status: extensionsv1beta1.SandboxClaimStatus{
			Conditions: []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}},
			SandboxStatus: extensionsv1beta1.SandboxStatus{Name: "warm-pool-sandbox-abc", PodIPs: podIPs},
		},
	}
}

func TestSandboxClaimReconcilerNotifiesWhenClaimReady(t *testing.T) {
	tests := []struct {
		name         string
		claim        *extensionsv1beta1.SandboxClaim
		expectNotify bool
	}{
		{
			name:         "ready claim with pod IPs",
			claim:        readySandboxClaim("ci-claim", "ns-1", "10.0.0.10"),
			expectNotify: true,
		},
		{
			name:  "ready condition without pod IPs",
			claim: readySandboxClaim("ci-claim", "ns-1"),
		},
		{
			name: "pod IPs without bound sandbox name",
			claim: func() *extensionsv1beta1.SandboxClaim {
				claim := readySandboxClaim("ci-claim", "ns-1", "10.0.0.10")
				claim.Status.SandboxStatus.Name = ""
				return claim
			}(),
		},
		{
			name: "ready condition false",
			claim: func() *extensionsv1beta1.SandboxClaim {
				claim := readySandboxClaim("ci-claim", "ns-1", "10.0.0.10")
				claim.Status.Conditions[0].Status = metav1.ConditionFalse
				return claim
			}(),
		},
		{
			name: "no conditions",
			claim: func() *extensionsv1beta1.SandboxClaim {
				claim := readySandboxClaim("ci-claim", "ns-1", "10.0.0.10")
				claim.Status.Conditions = nil
				return claim
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestSandboxClaimReconciler(tt.claim)
			resultChan := r.WatchSandboxClaimOnce(context.Background(), "ns-1", "ci-claim")

			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns-1", Name: "ci-claim"}})
			require.NoError(t, err)

			select {
			case result := <-resultChan:
				require.True(t, tt.expectNotify, "unexpected notification")
				require.NotNil(t, result.SandboxClaim)
				require.Equal(t, []string{"10.0.0.10"}, result.SandboxClaim.Status.SandboxStatus.PodIPs)
				require.Equal(t, types.UID("claim-uid"), result.SandboxClaim.UID)
				r.mu.RLock()
				require.Empty(t, r.watchers, "watcher should be removed after notification")
				r.mu.RUnlock()
			default:
				require.False(t, tt.expectNotify, "expected notification")
				r.mu.RLock()
				require.Len(t, r.watchers, 1, "watcher should stay registered until the claim is ready")
				r.mu.RUnlock()
			}
		})
	}
}

func TestSandboxClaimReconcilerIgnoresMissingClaimAndUnwatchedClaim(t *testing.T) {
	r := newTestSandboxClaimReconciler(readySandboxClaim("other-claim", "ns-1", "10.0.0.10"))

	resultChan := r.WatchSandboxClaimOnce(context.Background(), "ns-1", "ci-claim")
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns-1", Name: "ci-claim"}})
	require.NoError(t, err)
	select {
	case <-resultChan:
		t.Fatal("missing claim must not notify")
	default:
	}

	// A ready claim nobody is waiting for is a no-op.
	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns-1", Name: "other-claim"}})
	require.NoError(t, err)

	r.UnWatchSandboxClaim("ns-1", "ci-claim")
	r.mu.RLock()
	defer r.mu.RUnlock()
	require.Empty(t, r.watchers)
}

func TestIsSandboxClaimReadyIgnoresOtherConditions(t *testing.T) {
	claim := readySandboxClaim("ci-claim", "ns-1", "10.0.0.10")
	claim.Status.Conditions = []metav1.Condition{{
		Type:   string(sandboxv1beta1.SandboxConditionFinished),
		Status: metav1.ConditionTrue,
	}}
	require.False(t, isSandboxClaimReady(claim))
}
