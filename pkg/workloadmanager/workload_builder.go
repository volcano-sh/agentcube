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
	"fmt"
	"maps"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/volcano-sh/agentcube/pkg/api"
	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// Constants for Router's identity resources
// WorkloadManager uses these to inject the public key into PicoD containers
const (
	// IdentitySecretName is the name of the Secret storing Router's keys
	IdentitySecretName = "picod-router-identity" //nolint:gosec // This is a name reference, not a credential
	// PublicKeyDataKey is the key in the Secret data map for the public key
	PublicKeyDataKey = "public.pem"
)

// IdentitySecretNamespace is the namespace where the identity secret is stored
// This is read from AGENTCUBE_NAMESPACE env var
var IdentitySecretNamespace = "default"

func init() {
	if ns := os.Getenv("AGENTCUBE_NAMESPACE"); ns != "" {
		IdentitySecretNamespace = ns
	}
}

// cachedPublicKey stores the public key loaded from Router's Secret
// This allows PicoD pods to be created in any namespace without cross-namespace Secret references
var (
	cachedPublicKey     string
	publicKeyCacheMutex sync.RWMutex
)

// GetCachedPublicKey returns the cached public key, or empty string if not loaded
func GetCachedPublicKey() string {
	publicKeyCacheMutex.RLock()
	defer publicKeyCacheMutex.RUnlock()
	return cachedPublicKey
}

// IsPublicKeyCached returns true if the public key has been successfully loaded
func IsPublicKeyCached() bool {
	publicKeyCacheMutex.RLock()
	defer publicKeyCacheMutex.RUnlock()
	return cachedPublicKey != ""
}

// InitPublicKeyCache starts a background goroutine that continuously tries to load
// the public key from Router's Secret until successful. This handles the case where
// Router hasn't started yet when WorkloadManager starts.
func InitPublicKeyCache(clientset kubernetes.Interface) {
	go func() {
		retryInterval := 100 * time.Millisecond
		maxRetryInterval := 10 * time.Second

		for {
			err := loadPublicKeyFromSecret(clientset)
			if err == nil {
				klog.Infof("loaded public key from secret %s/%s", IdentitySecretNamespace, IdentitySecretName)
				return
			}

			klog.V(2).Infof("Failed to load public key from secret %s/%s: %v. Retrying in %v...", IdentitySecretNamespace, IdentitySecretName, err, retryInterval)
			time.Sleep(retryInterval)

			// Exponential backoff with max limit
			retryInterval = retryInterval * 2
			if retryInterval > maxRetryInterval {
				retryInterval = maxRetryInterval
			}
		}
	}()
}

// loadPublicKeyFromSecret reads the public key from Router's Secret
func loadPublicKeyFromSecret(clientset kubernetes.Interface) error {
	secret, err := clientset.CoreV1().Secrets(IdentitySecretNamespace).Get(
		context.Background(),
		IdentitySecretName,
		metav1.GetOptions{},
	)
	if err != nil {
		return err
	}

	publicKeyData, ok := secret.Data[PublicKeyDataKey]
	if !ok {
		return fmt.Errorf("public key not found in secret %s/%s (key: %s)",
			IdentitySecretNamespace, IdentitySecretName, PublicKeyDataKey)
	}

	publicKeyCacheMutex.Lock()
	cachedPublicKey = string(publicKeyData)
	publicKeyCacheMutex.Unlock()
	return nil
}

type buildSandboxParams struct {
	namespace      string
	workloadName   string
	sandboxName    string
	sessionID      string
	ownerID        string
	ttl            time.Duration
	idleTimeout    time.Duration
	podSpec        corev1.PodSpec
	podLabels      map[string]string
	podAnnotations map[string]string
}

type buildSandboxClaimParams struct {
	namespace    string
	name         string
	warmPoolName string
	sessionID    string
	ownerID      string
	idleTimeout  time.Duration
	// ownerReference is the reference to the CodeInterpreter that creates this SandboxClaim
	ownerReference *metav1.OwnerReference
}

// configuredMaxSessionDuration returns the workload's configured maximum session lifetime
// or DefaultSandboxTTL when none is configured.
func configuredMaxSessionDuration(maxSessionDuration *metav1.Duration) time.Duration {
	if maxSessionDuration != nil && maxSessionDuration.Duration > 0 {
		return maxSessionDuration.Duration
	}
	return DefaultSandboxTTL
}

// effectiveSessionTTL applies the workload configuration as the hard upper
// bound for a client-requested session lifetime.
func effectiveSessionTTL(requestedTTL time.Duration, maxSessionDuration *metav1.Duration) time.Duration {
	configuredTTL := configuredMaxSessionDuration(maxSessionDuration)
	if requestedTTL > 0 && requestedTTL < configuredTTL {
		return requestedTTL
	}
	return configuredTTL
}

// effectiveSessionIdleTimeout resolves the effective idle timeout for a session.
// A client-requested idle timeout overrides the workload's SessionTimeout,
// capped by the workload's configured maximum session duration.
func effectiveSessionIdleTimeout(requestedIdleTimeout time.Duration, sessionTimeout, maxSessionDuration *metav1.Duration) time.Duration {
	if requestedIdleTimeout > 0 {
		maxDuration := configuredMaxSessionDuration(maxSessionDuration)
		if requestedIdleTimeout < maxDuration {
			return requestedIdleTimeout
		}
		return maxDuration
	}
	if sessionTimeout != nil && sessionTimeout.Duration > 0 {
		return sessionTimeout.Duration
	}
	return DefaultSandboxIdleTimeout
}

// buildSandboxObject builds a Sandbox object from parameters
func buildSandboxObject(params *buildSandboxParams) *sandboxv1beta1.Sandbox {
	if params.ttl == 0 {
		params.ttl = DefaultSandboxTTL
	}
	if params.idleTimeout == 0 {
		params.idleTimeout = DefaultSandboxIdleTimeout
	}

	shutdownTime := metav1.NewTime(time.Now().Add(params.ttl))

	// Allocate fresh maps for copied metadata so we never mutate informer-cached input.
	// Annotations are only copied when params.podAnnotations is non-nil.
	podLabels := make(map[string]string, len(params.podLabels)+1)
	maps.Copy(podLabels, params.podLabels)
	podLabels[SessionIdLabelKey] = params.sessionID

	podAnnotations := make(map[string]string, len(params.podAnnotations))
	maps.Copy(podAnnotations, params.podAnnotations)

	// Create Sandbox object using agent-sandbox types
	sandbox := &sandboxv1beta1.Sandbox{
		TypeMeta: metav1.TypeMeta{
			APIVersion: sandboxv1beta1.GroupVersion.String(),
			Kind:       types.SandboxKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      params.sandboxName,
			Namespace: params.namespace,
			Labels: map[string]string{
				SessionIdLabelKey:    params.sessionID,
				WorkloadNameLabelKey: params.workloadName,
				"managed-by":         "agentcube-workload-manager",
			},
			Annotations: map[string]string{
				IdleTimeoutAnnotationKey: params.idleTimeout.String(),
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: params.podSpec,
					ObjectMeta: sandboxv1beta1.PodMetadata{
						Labels:      podLabels,
						Annotations: podAnnotations,
					},
				},
			},
			Lifecycle: sandboxv1beta1.Lifecycle{
				ShutdownTime: &shutdownTime,
			},
		},
	}

	// Ownership metadata for RLAC
	if params.ownerID != "" {
		sandbox.Annotations["agentcube.io/owner"] = params.ownerID
		sandbox.Labels["agentcube.io/owner-hash"] = sha256Short(params.ownerID)
	}

	return sandbox
}

func buildSandboxClaimObject(params *buildSandboxClaimParams) *extensionsv1beta1.SandboxClaim {
	idleTimeout := params.idleTimeout
	if idleTimeout == 0 {
		idleTimeout = DefaultSandboxIdleTimeout
	}
	sandboxClaim := &extensionsv1beta1.SandboxClaim{
		TypeMeta: metav1.TypeMeta{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       types.SandboxClaimsKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      params.name,
			Namespace: params.namespace,
			Labels: map[string]string{
				SessionIdLabelKey: params.sessionID,
			},
			Annotations: map[string]string{
				IdleTimeoutAnnotationKey: idleTimeout.String(),
			},
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{
				Name: params.warmPoolName,
			},
		},
	}
	// Set owner reference to the CodeInterpreter that creates this SandboxClaim
	if params.ownerReference != nil {
		sandboxClaim.OwnerReferences = []metav1.OwnerReference{*params.ownerReference}
	}

	// Ownership metadata for RLAC
	if params.ownerID != "" {
		sandboxClaim.Annotations["agentcube.io/owner"] = params.ownerID
		sandboxClaim.Labels["agentcube.io/owner-hash"] = sha256Short(params.ownerID)
	}

	return sandboxClaim
}

func buildSandboxByAgentRuntime(namespace string, name string, ownerID string, requestedTTL, requestedIdleTimeout time.Duration, ifm *Informers) (*sandboxv1beta1.Sandbox, *sandboxEntry, error) {
	agentRuntimeObj, err := ifm.AgentRuntimeLister.AgentRuntimes(namespace).Get(name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, api.ErrAgentRuntimeNotFound
		}
		return nil, nil, fmt.Errorf("failed to get agent runtime %s/%s: %w", namespace, name, err)
	}

	sessionID := uuid.New().String()
	sandboxName := fmt.Sprintf("%s-%s", name, RandString(8))

	// Normalize RuntimeClassName: if it's an empty string, set it to nil
	podSpec := agentRuntimeObj.Spec.Template.Spec.DeepCopy()
	if podSpec.RuntimeClassName != nil && *podSpec.RuntimeClassName == "" {
		podSpec.RuntimeClassName = nil
	}

	buildParams := &buildSandboxParams{
		namespace:    namespace,
		workloadName: name,
		sandboxName:  sandboxName,
		sessionID:    sessionID,
		ownerID:      ownerID,
		ttl:          effectiveSessionTTL(requestedTTL, agentRuntimeObj.Spec.MaxSessionDuration),
		podSpec:      *podSpec,
	}
	// Apply labels and annotations from AgentRuntime template
	if agentRuntimeObj.Spec.Template.Labels != nil {
		buildParams.podLabels = agentRuntimeObj.Spec.Template.Labels
	}
	if agentRuntimeObj.Spec.Template.Annotations != nil {
		buildParams.podAnnotations = agentRuntimeObj.Spec.Template.Annotations
	}
	idleTimeout := effectiveSessionIdleTimeout(requestedIdleTimeout, agentRuntimeObj.Spec.SessionTimeout, agentRuntimeObj.Spec.MaxSessionDuration)
	buildParams.idleTimeout = idleTimeout

	sandbox := buildSandboxObject(buildParams)
	entry := &sandboxEntry{
		Kind:         types.SandboxKind,
		WorkloadKind: types.AgentRuntimeKind,
		Ports:        agentRuntimeObj.Spec.Ports,
		SessionID:    sessionID,
		IdleTimeout:  idleTimeout,
	}
	return sandbox, entry, nil
}

// buildCodeInterpreterEnvVars copies the template env vars and injects the
// public key unless authMode is none.
func buildCodeInterpreterEnvVars(templateEnv []corev1.EnvVar, authMode runtimev1alpha1.AuthModeType) []corev1.EnvVar {
	envVars := make([]corev1.EnvVar, len(templateEnv))
	copy(envVars, templateEnv)
	if authMode != runtimev1alpha1.AuthModeNone {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "PICOD_AUTH_PUBLIC_KEY",
			Value: GetCachedPublicKey(),
		})
	}
	return envVars
}

func buildSandboxByCodeInterpreter(namespace string, codeInterpreterName string, ownerID string, requestedTTL, requestedIdleTimeout time.Duration, informer *Informers) (*sandboxv1beta1.Sandbox, *extensionsv1beta1.SandboxClaim, *sandboxEntry, error) {
	codeInterpreterObj, err := informer.CodeInterpreterLister.CodeInterpreters(namespace).Get(codeInterpreterName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil, api.ErrCodeInterpreterNotFound
		}
		return nil, nil, nil, fmt.Errorf("failed to get code interpreter %s/%s: %w", namespace, codeInterpreterName, err)
	}

	// Check public key available unless authMode is none
	if codeInterpreterObj.Spec.AuthMode != runtimev1alpha1.AuthModeNone && !IsPublicKeyCached() {
		return nil, nil, nil, api.ErrPublicKeyMissing
	}

	sessionID := uuid.New().String()
	sandboxName := fmt.Sprintf("%s-%s", codeInterpreterName, RandString(8))
	effectiveTTL := effectiveSessionTTL(requestedTTL, codeInterpreterObj.Spec.MaxSessionDuration)
	idleTimeout := effectiveSessionIdleTimeout(requestedIdleTimeout, codeInterpreterObj.Spec.SessionTimeout, codeInterpreterObj.Spec.MaxSessionDuration)

	now := time.Now()
	maxDuration := configuredMaxSessionDuration(codeInterpreterObj.Spec.MaxSessionDuration)
	sandboxEntry := &sandboxEntry{
		Kind:               types.SandboxKind,
		WorkloadKind:       types.CodeInterpreterKind,
		Ports:              codeInterpreterObj.Spec.Ports,
		SessionID:          sessionID,
		IdleTimeout:        idleTimeout,
		MaxSessionDuration: maxDuration,
		ExpiresAt:          now.Add(effectiveTTL),
		MaxExpiresAt:       now.Add(maxDuration),
	}

	// Set default port for code interpreter if not configured
	if len(sandboxEntry.Ports) == 0 {
		sandboxEntry.Ports = []runtimev1alpha1.TargetPort{
			{
				Port:       8080,
				Protocol:   runtimev1alpha1.ProtocolTypeHTTP,
				PathPrefix: "/",
			},
		}
	}

	if codeInterpreterObj.Spec.WarmPoolSize != nil && *codeInterpreterObj.Spec.WarmPoolSize > 0 {
		sandboxClaim := buildSandboxClaimObject(&buildSandboxClaimParams{
			namespace:    namespace,
			name:         sandboxName,
			warmPoolName: codeInterpreterName,
			sessionID:    sessionID,
			ownerID:      ownerID,
			idleTimeout:  idleTimeout,
			ownerReference: &metav1.OwnerReference{
				APIVersion: runtimev1alpha1.CodeInterpreterGroupVersionKind.GroupVersion().String(),
				Kind:       runtimev1alpha1.CodeInterpreterKind,
				Name:       codeInterpreterObj.Name,
				UID:        codeInterpreterObj.UID,
			},
		})
		simpleSandbox := &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      sandboxName,
				Labels: map[string]string{
					SessionIdLabelKey: sessionID,
				},
			},
		}
		shutdownTime := metav1.NewTime(time.Now().Add(effectiveTTL))
		simpleSandbox.Spec.ShutdownTime = &shutdownTime
		sandboxEntry.Kind = types.SandboxClaimsKind
		return simpleSandbox, sandboxClaim, sandboxEntry, nil
	}

	// Normalize RuntimeClassName: if it's an empty string, set it to nil
	runtimeClassName := codeInterpreterObj.Spec.Template.RuntimeClassName
	if runtimeClassName != nil && *runtimeClassName == "" {
		runtimeClassName = nil
	}

	envVars := buildCodeInterpreterEnvVars(codeInterpreterObj.Spec.Template.Environment, codeInterpreterObj.Spec.AuthMode)

	podSpec := corev1.PodSpec{
		ImagePullSecrets: codeInterpreterObj.Spec.Template.ImagePullSecrets,
		RuntimeClassName: runtimeClassName,
		Containers: []corev1.Container{
			{
				Name:            "code-interpreter",
				Image:           codeInterpreterObj.Spec.Template.Image,
				ImagePullPolicy: codeInterpreterObj.Spec.Template.ImagePullPolicy,
				Env:             envVars,
				Command:         codeInterpreterObj.Spec.Template.Command,
				Args:            codeInterpreterObj.Spec.Template.Args,
				Resources:       codeInterpreterObj.Spec.Template.Resources,
			},
		},
	}

	buildParams := &buildSandboxParams{
		sandboxName:    sandboxName,
		namespace:      namespace,
		workloadName:   codeInterpreterName,
		sessionID:      sessionID,
		ownerID:        ownerID,
		podSpec:        podSpec,
		podLabels:      codeInterpreterObj.Spec.Template.Labels,
		podAnnotations: codeInterpreterObj.Spec.Template.Annotations,
		idleTimeout:    idleTimeout,
		ttl:            effectiveTTL,
	}
	sandbox := buildSandboxObject(buildParams)
	return sandbox, nil, sandboxEntry, nil
}

func applyCodeInterpreterRequestOptions(sandbox *sandboxv1beta1.Sandbox, sandboxClaim *extensionsv1beta1.SandboxClaim, entry *sandboxEntry, req *types.CreateSandboxRequest) {
	if entry == nil || req == nil {
		return
	}

	// For directly created CodeInterpreter sessions where TTL can be extended up to MaxSessionDuration,
	// set the Kubernetes Sandbox ShutdownTime to MaxSessionDuration as a cluster safety cap
	// while keeping the active deadline in the session store.
	if sandbox != nil && sandboxClaim == nil {
		maxDuration := entry.MaxSessionDuration
		if maxDuration <= 0 {
			maxDuration = DefaultSandboxTTL
		}
		capTime := metav1.NewTime(time.Now().Add(maxDuration))
		sandbox.Spec.ShutdownTime = &capTime
	}
}
