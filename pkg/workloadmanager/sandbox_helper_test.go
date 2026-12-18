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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

	runtimev1alpha1 "github.com/volcano-sh/agentcube/pkg/apis/runtime/v1alpha1"
	"github.com/volcano-sh/agentcube/pkg/common/types"
)

const sandboxHelperTestPodIP = "10.0.0.1"

func TestBuildSandboxPlaceHolder_TableDriven(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name         string
		setupSandbox func() *sandboxv1beta1.Sandbox
		entry        *sandboxEntry
		validate     func(t *testing.T, result *types.SandboxInfo)
	}{
		{
			name: "no ShutdownTime falls back to DefaultSandboxTTL",
			setupSandbox: func() *sandboxv1beta1.Sandbox {
				return &sandboxv1beta1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				}
			},
			entry: &sandboxEntry{
				Kind:      types.SandboxKind,
				SessionID: "session-123",
			},
			validate: func(t *testing.T, result *types.SandboxInfo) {
				expected := now.Add(DefaultSandboxTTL)
				assert.WithinDuration(t, expected, result.ExpiresAt, 2*time.Second)
				assert.Equal(t, "creating", result.Status)
				assert.Equal(t, "session-123", result.SessionID)
			},
		},
		{
			name: "ShutdownTime set to 24h is used as ExpiresAt",
			setupSandbox: func() *sandboxv1beta1.Sandbox {
				shutdownTime := now.Add(24 * time.Hour)
				return &sandboxv1beta1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Spec: sandboxv1beta1.SandboxSpec{
						Lifecycle: sandboxv1beta1.Lifecycle{
							ShutdownTime: &metav1.Time{Time: shutdownTime},
						},
					},
				}
			},
			entry: &sandboxEntry{
				Kind:      types.SandboxKind,
				SessionID: "session-456",
			},
			validate: func(t *testing.T, result *types.SandboxInfo) {
				expected := now.Add(24 * time.Hour)
				assert.Equal(t, expected, result.ExpiresAt)
			},
		},
		{
			name: "ShutdownTime set to 30m overrides DefaultSandboxTTL",
			setupSandbox: func() *sandboxv1beta1.Sandbox {
				shutdownTime := now.Add(30 * time.Minute)
				return &sandboxv1beta1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "short-sandbox",
						Namespace: "default",
					},
					Spec: sandboxv1beta1.SandboxSpec{
						Lifecycle: sandboxv1beta1.Lifecycle{
							ShutdownTime: &metav1.Time{Time: shutdownTime},
						},
					},
				}
			},
			entry: &sandboxEntry{
				Kind:      types.SandboxClaimsKind,
				SessionID: "session-789",
			},
			validate: func(t *testing.T, result *types.SandboxInfo) {
				expected := now.Add(30 * time.Minute)
				assert.Equal(t, expected, result.ExpiresAt)
				// Must NOT be 8h (DefaultSandboxTTL)
				assert.True(t, result.ExpiresAt.Before(now.Add(DefaultSandboxTTL)),
					"ExpiresAt should be 30m, not the 8h default")
			},
		},
		{
			name: "warm-pool path: ShutdownTime set on simpleSandbox reflects MaxSessionDuration",
			setupSandbox: func() *sandboxv1beta1.Sandbox {
				// Simulates the simpleSandbox built by the warm-pool CodeInterpreter path
				// after the fix in workload_builder.go sets ShutdownTime from MaxSessionDuration.
				shutdownTime := now.Add(24 * time.Hour)
				return &sandboxv1beta1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "ci-warmpool-abc",
						Labels: map[string]string{
							SessionIdLabelKey: "session-wp-001",
						},
					},
					Spec: sandboxv1beta1.SandboxSpec{
						Lifecycle: sandboxv1beta1.Lifecycle{
							ShutdownTime: &metav1.Time{Time: shutdownTime},
						},
					},
				}
			},
			entry: &sandboxEntry{
				Kind:      types.SandboxClaimsKind,
				SessionID: "session-wp-001",
			},
			validate: func(t *testing.T, result *types.SandboxInfo) {
				expected := now.Add(24 * time.Hour)
				assert.Equal(t, expected, result.ExpiresAt,
					"warm-pool placeholder ExpiresAt must reflect MaxSessionDuration, not the 8h default")
				assert.Equal(t, "creating", result.Status)
				assert.Equal(t, types.SandboxClaimsKind, result.Kind)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := tt.setupSandbox()
			result := buildSandboxPlaceHolder(sandbox, tt.entry)
			tt.validate(t, result)
		})
	}
}

func TestBuildSandboxInfo_TableDriven(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name           string
		setupSandbox   func() *sandboxv1beta1.Sandbox
		podIP          string
		entry          *sandboxEntry
		validateResult func(t *testing.T, result *types.SandboxInfo)
	}{
		{
			name: "basic sandbox with ports",
			setupSandbox: func() *sandboxv1beta1.Sandbox {
				return &sandboxv1beta1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-sandbox",
						Namespace:         "default",
						UID:               "test-uid-123",
						CreationTimestamp: metav1.NewTime(now),
					},
					Status: sandboxv1beta1.SandboxStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(sandboxv1beta1.SandboxConditionReady),
								Status: metav1.ConditionTrue,
							},
						},
					},
				}
			},
			podIP: sandboxHelperTestPodIP,
			entry: &sandboxEntry{
				Kind:      types.AgentRuntimeKind,
				SessionID: "test-session-123",
				Ports: []runtimev1alpha1.TargetPort{
					{
						Port:       8080,
						Protocol:   runtimev1alpha1.ProtocolTypeHTTP,
						PathPrefix: "/api",
					},
					{
						Port:       9090,
						Protocol:   runtimev1alpha1.ProtocolTypeHTTP,
						PathPrefix: "/metrics",
					},
				},
			},
			validateResult: func(t *testing.T, result *types.SandboxInfo) {
				assert.Equal(t, "ready", result.Status)
				assert.Len(t, result.EntryPoints, 2)
				assert.Equal(t, "/api", result.EntryPoints[0].Path)
				assert.Equal(t, sandboxHelperTestPodIP+":8080", result.EntryPoints[0].Endpoint)
				assert.Equal(t, "/metrics", result.EntryPoints[1].Path)
				assert.Equal(t, sandboxHelperTestPodIP+":9090", result.EntryPoints[1].Endpoint)
			},
		},
		{
			name: "sandbox with shutdown time",
			setupSandbox: func() *sandboxv1beta1.Sandbox {
				shutdownTime := now.Add(2 * time.Hour)
				return &sandboxv1beta1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-sandbox",
						Namespace:         "default",
						UID:               "test-uid-123",
						CreationTimestamp: metav1.NewTime(now),
					},
					Spec: sandboxv1beta1.SandboxSpec{
						Lifecycle: sandboxv1beta1.Lifecycle{
							ShutdownTime: &metav1.Time{Time: shutdownTime},
						},
					},
					Status: sandboxv1beta1.SandboxStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(sandboxv1beta1.SandboxConditionReady),
								Status: metav1.ConditionTrue,
							},
						},
					},
				}
			},
			podIP: sandboxHelperTestPodIP,
			entry: &sandboxEntry{
				Kind:      types.AgentRuntimeKind,
				SessionID: "test-session-123",
				Ports:     []runtimev1alpha1.TargetPort{},
			},
			validateResult: func(t *testing.T, result *types.SandboxInfo) {
				// ShutdownTime is now + 2h in setupSandbox
				expectedShutdown := now.Add(2 * time.Hour)
				assert.WithinDuration(t, expectedShutdown, result.ExpiresAt, 1*time.Second)
			},
		},
		{
			name: "sandbox with no ports",
			setupSandbox: func() *sandboxv1beta1.Sandbox {
				return &sandboxv1beta1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-sandbox",
						Namespace:         "default",
						UID:               "test-uid-123",
						CreationTimestamp: metav1.NewTime(now),
					},
					Status: sandboxv1beta1.SandboxStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(sandboxv1beta1.SandboxConditionReady),
								Status: metav1.ConditionTrue,
							},
						},
					},
				}
			},
			podIP: sandboxHelperTestPodIP,
			entry: &sandboxEntry{
				Kind:      types.AgentRuntimeKind,
				SessionID: "test-session-123",
				Ports:     []runtimev1alpha1.TargetPort{},
			},
			validateResult: func(t *testing.T, result *types.SandboxInfo) {
				assert.Empty(t, result.EntryPoints)
			},
		},
		{
			name: "sandbox with empty pod IP",
			setupSandbox: func() *sandboxv1beta1.Sandbox {
				return &sandboxv1beta1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-sandbox",
						Namespace:         "default",
						UID:               "test-uid-123",
						CreationTimestamp: metav1.NewTime(now),
					},
					Status: sandboxv1beta1.SandboxStatus{
						Conditions: []metav1.Condition{
							{
								Type:   string(sandboxv1beta1.SandboxConditionReady),
								Status: metav1.ConditionTrue,
							},
						},
					},
				}
			},
			podIP: "",
			entry: &sandboxEntry{
				Kind:      types.AgentRuntimeKind,
				SessionID: "test-session-123",
				Ports: []runtimev1alpha1.TargetPort{
					{
						Port:       8080,
						Protocol:   runtimev1alpha1.ProtocolTypeHTTP,
						PathPrefix: "/api",
					},
				},
			},
			validateResult: func(t *testing.T, result *types.SandboxInfo) {
				assert.Equal(t, ":8080", result.EntryPoints[0].Endpoint)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := tt.setupSandbox()
			result := buildSandboxInfo(sandbox, tt.podIP, tt.entry)
			tt.validateResult(t, result)
		})
	}
}

func TestGetSandboxStatus_TableDriven(t *testing.T) {
	tests := []struct {
		name     string
		sandbox  *sandboxv1beta1.Sandbox
		expected string
	}{
		{
			name: "ready condition true",
			sandbox: &sandboxv1beta1.Sandbox{
				Status: sandboxv1beta1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(sandboxv1beta1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			expected: "ready",
		},
		{
			name: "ready condition false without reason",
			sandbox: &sandboxv1beta1.Sandbox{
				Status: sandboxv1beta1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(sandboxv1beta1.SandboxConditionReady),
							Status: metav1.ConditionFalse,
						},
					},
				},
			},
			expected: "not-ready",
		},
		{
			name: "ready condition false with reason is not-ready",
			sandbox: &sandboxv1beta1.Sandbox{
				Status: sandboxv1beta1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:    string(sandboxv1beta1.SandboxConditionReady),
							Status:  metav1.ConditionFalse,
							Reason:  "ErrImagePull",
							Message: "Back-off pulling image",
						},
					},
				},
			},
			expected: "not-ready",
		},
		{
			name: "ready condition unknown",
			sandbox: &sandboxv1beta1.Sandbox{
				Status: sandboxv1beta1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:   string(sandboxv1beta1.SandboxConditionReady),
							Status: metav1.ConditionUnknown,
						},
					},
				},
			},
			expected: "not-ready",
		},
		{
			name: "no conditions",
			sandbox: &sandboxv1beta1.Sandbox{
				Status: sandboxv1beta1.SandboxStatus{
					Conditions: []metav1.Condition{},
				},
			},
			expected: "not-ready",
		},
		{
			name: "nil conditions",
			sandbox: &sandboxv1beta1.Sandbox{
				Status: sandboxv1beta1.SandboxStatus{
					Conditions: nil,
				},
			},
			expected: "not-ready",
		},
		{
			name: "other condition type",
			sandbox: &sandboxv1beta1.Sandbox{
				Status: sandboxv1beta1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "OtherCondition",
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			expected: "not-ready",
		},
		{
			name: "multiple conditions with ready true",
			sandbox: &sandboxv1beta1.Sandbox{
				Status: sandboxv1beta1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:   "OtherCondition",
							Status: metav1.ConditionFalse,
						},
						{
							Type:   string(sandboxv1beta1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			expected: "ready",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getSandboxStatus(tt.sandbox)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestBuildSandboxPlaceHolder_OwnerID(t *testing.T) {
	tests := []struct {
		name    string
		ownerID string
	}{
		{"with owner", "user-123"},
		{"without owner", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			}
			entry := &sandboxEntry{
				Kind:        types.SandboxKind,
				SessionID:   "session-123",
				OwnerID:     tt.ownerID,
				IdleTimeout: 15 * time.Minute,
			}

			info := buildSandboxPlaceHolder(sandbox, entry)
			assert.Equal(t, tt.ownerID, info.OwnerID)
		})
	}
}

func TestBuildSandboxInfo_OwnerID(t *testing.T) {
	tests := []struct {
		name    string
		ownerID string
	}{
		{"with owner", "user-456"},
		{"without owner", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-sandbox",
					Namespace:         "default",
					UID:               "uid-123",
					CreationTimestamp: metav1.Now(),
				},
			}
			entry := &sandboxEntry{
				Kind:      types.SandboxKind,
				SessionID: "session-456",
				OwnerID:   tt.ownerID,
				Ports: []runtimev1alpha1.TargetPort{
					{Port: 8080, Protocol: runtimev1alpha1.ProtocolTypeHTTP, PathPrefix: "/"},
				},
				IdleTimeout: 15 * time.Minute,
			}

			info := buildSandboxInfo(sandbox, "10.0.0.1", entry)
			assert.Equal(t, tt.ownerID, info.OwnerID)
		})
	}
}

func TestBuildSandboxMetadata(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-sandbox",
			Namespace:         "default",
			UID:               "uid-123",
			CreationTimestamp: metav1.Now(),
		},
	}

	source := map[string]string{"env": "prod", "team": "core"}
	entry := &sandboxEntry{
		Kind:        types.SandboxKind,
		SessionID:   "session-meta",
		Metadata:    source,
		IdleTimeout: 15 * time.Minute,
	}

	placeholder := buildSandboxPlaceHolder(sandbox, entry)
	info := buildSandboxInfo(sandbox, "10.0.0.1", entry)

	assert.Equal(t, map[string]string{"env": "prod", "team": "core"}, placeholder.Metadata)
	assert.Equal(t, map[string]string{"env": "prod", "team": "core"}, info.Metadata)

	// Mutating the entry map after construction must not affect built SandboxInfo copies.
	source["env"] = "mutated"
	assert.Equal(t, "prod", placeholder.Metadata["env"])
	assert.Equal(t, "prod", info.Metadata["env"])

	// Empty metadata should remain nil so omitempty skips serializing {}.
	emptyEntry := &sandboxEntry{Kind: types.SandboxKind, SessionID: "session-empty", Metadata: map[string]string{}}
	assert.Nil(t, buildSandboxPlaceHolder(sandbox, emptyEntry).Metadata)
	assert.Nil(t, buildSandboxInfo(sandbox, "10.0.0.1", emptyEntry).Metadata)
}
