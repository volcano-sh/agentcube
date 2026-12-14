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
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// SandboxClaimReconciler notifies waiters when a SandboxClaim is bound to a
// ready Sandbox. agent-sandbox mirrors the bound Sandbox's Ready condition and
// pod IPs into the claim status, so the claim alone is enough to proceed.
type SandboxClaimReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// Map of watchers waiting for sandbox claim to become ready
	watchers map[types.NamespacedName]chan SandboxClaimStatusUpdate
	mu       sync.RWMutex // Protect watchers map
}

type SandboxClaimStatusUpdate struct {
	SandboxClaim *extensionsv1beta1.SandboxClaim
}

func (r *SandboxClaimReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	sandboxClaim := &extensionsv1beta1.SandboxClaim{}
	if err := r.Get(ctx, req.NamespacedName, sandboxClaim); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !isSandboxClaimReady(sandboxClaim) {
		return ctrl.Result{}, nil
	}

	klog.V(2).Infof("Sandbox claim %s/%s is ready, notifying waiter", sandboxClaim.Namespace, sandboxClaim.Name)

	r.mu.Lock()
	resultChan, exists := r.watchers[req.NamespacedName]
	if exists {
		delete(r.watchers, req.NamespacedName)
	}
	r.mu.Unlock()

	if exists {
		// WatchSandboxClaimOnce always creates a buffered channel of size 1 and
		// the map entry is deleted above, so this send never blocks. The default
		// branch guards against the receiver having already gone away.
		select {
		case resultChan <- SandboxClaimStatusUpdate{SandboxClaim: sandboxClaim}:
			klog.V(2).Infof("Notified waiter about sandbox claim %s/%s", sandboxClaim.Namespace, sandboxClaim.Name)
		default:
			klog.V(2).Infof("No receiver for sandbox claim %s/%s notification, skipping", sandboxClaim.Namespace, sandboxClaim.Name)
		}
	}

	return ctrl.Result{}, nil
}

func (r *SandboxClaimReconciler) WatchSandboxClaimOnce(_ context.Context, namespace, name string) <-chan SandboxClaimStatusUpdate {
	resultChan := make(chan SandboxClaimStatusUpdate, 1)
	key := types.NamespacedName{Namespace: namespace, Name: name}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.watchers == nil {
		r.watchers = make(map[types.NamespacedName]chan SandboxClaimStatusUpdate)
	}
	r.watchers[key] = resultChan
	klog.V(2).Infof("Registered for future notification for sandbox claim %s/%s", key.Namespace, key.Name)

	return resultChan
}

func (r *SandboxClaimReconciler) UnWatchSandboxClaim(namespace, name string) {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.watchers, key)
}

// isSandboxClaimReady reports whether the claim is bound to a Sandbox whose
// Ready condition is true and whose pod IPs have been mirrored into the claim.
func isSandboxClaimReady(sandboxClaim *extensionsv1beta1.SandboxClaim) bool {
	if sandboxClaim.Status.SandboxStatus.Name == "" || len(sandboxClaim.Status.SandboxStatus.PodIPs) == 0 {
		return false
	}
	for _, condition := range sandboxClaim.Status.Conditions {
		if condition.Type == string(sandboxv1beta1.SandboxConditionReady) && condition.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}
