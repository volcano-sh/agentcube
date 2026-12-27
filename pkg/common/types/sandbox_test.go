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

package types

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestSandboxInfo_IsActive(t *testing.T) {
	now := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		status    string
		expiresAt time.Time
		want      bool
	}{
		{name: "ready and unexpired", status: SandboxStatusReady, expiresAt: now.Add(time.Second), want: true},
		{name: "ready at expiry", status: SandboxStatusReady, expiresAt: now, want: false},
		{name: "ready and expired", status: SandboxStatusReady, expiresAt: now.Add(-time.Second), want: false},
		{name: "creating", status: "creating", expiresAt: now.Add(time.Hour), want: false},
		{name: "not ready", status: "not-ready", expiresAt: now.Add(time.Hour), want: false},
		{name: "empty status", expiresAt: now.Add(time.Hour), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := SandboxInfo{Status: tt.status, ExpiresAt: tt.expiresAt}
			assert.Equal(t, tt.want, sandbox.IsActive(now))
		})
	}
}

func TestSandboxInfo_IdleExpiryTime(t *testing.T) {
	createdAt := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	activityAt := createdAt.Add(time.Hour)
	for _, timeout := range []time.Duration{0, 30 * time.Second, 24 * time.Hour} {
		for _, hasActivity := range []bool{false, true} {
			name := "creation fallback/" + timeout.String()
			if hasActivity {
				name = "last activity/" + timeout.String()
			}
			t.Run(name, func(t *testing.T) {
				sandbox := SandboxInfo{
					CreatedAt:   createdAt,
					IdleTimeout: metav1.Duration{Duration: timeout},
				}
				base := createdAt
				var at time.Time
				if hasActivity {
					at = activityAt
					base = activityAt
				}
				effectiveTimeout := timeout
				if effectiveTimeout == 0 {
					effectiveTimeout = DefaultSandboxIdleTimeout
				}
				assert.Equal(t, base.Add(effectiveTimeout), sandbox.IdleExpiryTime(at))
			})
		}
	}
}

func TestCreateSandboxRequest_Validate(t *testing.T) {
	tests := []struct {
		name      string
		req       CreateSandboxRequest
		wantError bool
		errorMsg  string
	}{
		{
			name: "valid AgentRuntime request",
			req: CreateSandboxRequest{
				Kind:      AgentRuntimeKind,
				Namespace: "default",
				Name:      "test-agent",
			},
			wantError: false,
		},
		{
			name: "valid CodeInterpreter request",
			req: CreateSandboxRequest{
				Kind:      CodeInterpreterKind,
				Namespace: "default",
				Name:      "test-ci",
				TTL:       ptr.To[int64](60),
			},
			wantError: false,
		},
		{
			name: "zero ttl",
			req: CreateSandboxRequest{
				Kind:      CodeInterpreterKind,
				Namespace: "default",
				Name:      "test-ci",
				TTL:       ptr.To[int64](0),
			},
			wantError: true,
			errorMsg:  "ttl must be greater than zero",
		},
		{
			name: "ttl overflows time.Duration",
			req: CreateSandboxRequest{
				Kind:      CodeInterpreterKind,
				Namespace: "default",
				Name:      "test-ci",
				TTL:       ptr.To[int64](1 << 62),
			},
			wantError: true,
			errorMsg:  "ttl exceeds the maximum supported duration",
		},
		{
			name: "invalid kind",
			req: CreateSandboxRequest{
				Kind:      "InvalidKind",
				Namespace: "default",
				Name:      "test",
			},
			wantError: true,
			errorMsg:  "invalid kind",
		},
		{
			name: "missing namespace",
			req: CreateSandboxRequest{
				Kind:      AgentRuntimeKind,
				Namespace: "",
				Name:      "test-agent",
			},
			wantError: true,
			errorMsg:  "namespace is required",
		},
		{
			name: "missing name",
			req: CreateSandboxRequest{
				Kind:      AgentRuntimeKind,
				Namespace: "default",
				Name:      "",
			},
			wantError: true,
			errorMsg:  "name is required",
		},
		{
			name: "empty string namespace",
			req: CreateSandboxRequest{
				Kind:      AgentRuntimeKind,
				Namespace: "",
				Name:      "test",
			},
			wantError: true,
			errorMsg:  "namespace is required",
		},
		{
			name: "empty string name",
			req: CreateSandboxRequest{
				Kind:      CodeInterpreterKind,
				Namespace: "default",
				Name:      "",
			},
			wantError: true,
			errorMsg:  "name is required",
		},
		{
			name: "whitespace namespace",
			req: CreateSandboxRequest{
				Kind:      AgentRuntimeKind,
				Namespace: "   ",
				Name:      "test",
			},
			wantError: false, // Whitespace is not trimmed, so it's considered non-empty
		},
		{
			name: "whitespace name",
			req: CreateSandboxRequest{
				Kind:      AgentRuntimeKind,
				Namespace: "default",
				Name:      "   ",
			},
			wantError: false, // Whitespace is not trimmed, so it's considered non-empty
		},
		{
			name: "both missing namespace and name",
			req: CreateSandboxRequest{
				Kind:      AgentRuntimeKind,
				Namespace: "",
				Name:      "",
			},
			wantError: true,
			errorMsg:  "namespace is required", // First validation error
		},
		{
			name: "invalid kind with valid namespace and name",
			req: CreateSandboxRequest{
				Kind:      "UnknownKind",
				Namespace: "default",
				Name:      "test",
			},
			wantError: true,
			errorMsg:  "invalid kind",
		},
		{
			name: "case sensitive kind check",
			req: CreateSandboxRequest{
				Kind:      "agentruntime", // lowercase
				Namespace: "default",
				Name:      "test",
			},
			wantError: true,
			errorMsg:  "invalid kind",
		},
		{
			name: "case sensitive kind check for CodeInterpreter",
			req: CreateSandboxRequest{
				Kind:      "codeinterpreter", // lowercase
				Namespace: "default",
				Name:      "test",
			},
			wantError: true,
			errorMsg:  "invalid kind",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.req.Validate()
			if tt.wantError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCreateSandboxRequest_RequestedTTL(t *testing.T) {
	assert.Zero(t, (&CreateSandboxRequest{}).RequestedTTL())
	assert.Equal(t, 90*time.Second, (&CreateSandboxRequest{TTL: ptr.To[int64](90)}).RequestedTTL())
}

func TestCreateSandboxRequest_IdleTimeout(t *testing.T) {
	assert.Zero(t, (&CreateSandboxRequest{}).RequestedIdleTimeout())
	assert.Equal(t, 120*time.Second, (&CreateSandboxRequest{IdleTimeout: ptr.To[int64](120)}).RequestedIdleTimeout())

	req := &CreateSandboxRequest{
		Kind:        CodeInterpreterKind,
		Namespace:   "default",
		Name:        "ci",
		IdleTimeout: ptr.To[int64](300),
	}
	assert.NoError(t, req.Validate())

	for _, bad := range []int64{0, -10, 1 << 62} {
		req.IdleTimeout = ptr.To(bad)
		assert.Error(t, req.Validate())
	}
}

func TestUpdateSandboxTTLRequest_Validate(t *testing.T) {
	for _, mode := range []string{"", "set", "extend"} {
		assert.NoError(t, (&UpdateSandboxTTLRequest{TTL: ptr.To[int64](120), Mode: mode}).Validate())
		assert.Error(t, (&UpdateSandboxTTLRequest{Mode: mode}).Validate())
		assert.Error(t, (&UpdateSandboxTTLRequest{TTL: ptr.To[int64](-5), Mode: mode}).Validate())
		assert.Error(t, (&UpdateSandboxTTLRequest{TTL: ptr.To[int64](1 << 62), Mode: mode}).Validate())
	}
	assert.Equal(t, 120*time.Second, (&UpdateSandboxTTLRequest{TTL: ptr.To[int64](120)}).RequestedTTL())
	assert.Zero(t, (&UpdateSandboxTTLRequest{}).RequestedTTL())

	// Zero expires the session, so it is valid for "set" but not for "extend".
	assert.NoError(t, (&UpdateSandboxTTLRequest{TTL: ptr.To[int64](0)}).Validate())
	assert.NoError(t, (&UpdateSandboxTTLRequest{TTL: ptr.To[int64](0), Mode: "set"}).Validate())
	assert.Error(t, (&UpdateSandboxTTLRequest{TTL: ptr.To[int64](0), Mode: "extend"}).Validate())

	assert.Error(t, (&UpdateSandboxTTLRequest{TTL: ptr.To[int64](120), Mode: "invalid"}).Validate())
}

func TestCreateSandboxRequest_ValidateMetadata(t *testing.T) {
	base := func(md map[string]string) *CreateSandboxRequest {
		return &CreateSandboxRequest{
			Kind:      CodeInterpreterKind,
			Namespace: "default",
			Name:      "test-ci",
			Metadata:  md,
		}
	}

	assert.NoError(t, base(map[string]string{"env": "prod", "user": "alice"}).Validate())
	assert.ErrorContains(t, base(map[string]string{"": "val"}).Validate(), "metadata key cannot be empty")
	longKey := strings.Repeat("k", maxMetadataKeyLength+1)
	err := base(map[string]string{longKey: "v"}).Validate()
	assert.ErrorContains(t, err, fmt.Sprintf("length %d exceeds maximum length of %d", len(longKey), maxMetadataKeyLength))
	assert.NotContains(t, err.Error(), longKey)
	assert.ErrorContains(t, base(map[string]string{"k": strings.Repeat("v", maxMetadataValueLength+1)}).Validate(), "exceeds maximum length")

	tooMany := make(map[string]string, maxMetadataEntries+1)
	for i := range maxMetadataEntries + 1 {
		tooMany[fmt.Sprintf("k-%d", i)] = "v"
	}
	assert.ErrorContains(t, base(tooMany).Validate(), "exceeds maximum")
}

func TestCreateE2BSandboxRequest_ValidateAndDurations(t *testing.T) {
	assert.Zero(t, (&CreateE2BSandboxRequest{}).RequestedTTL())
	assert.Zero(t, (&CreateE2BSandboxRequest{}).RequestedIdleTimeout())

	req := &CreateE2BSandboxRequest{
		TemplateID:  "e2b-ci",
		TTL:         ptr.To[int64](300),
		IdleTimeout: ptr.To[int64](120),
		EnvVars:     map[string]string{"FOO": "bar"},
		Metadata:    map[string]string{"env": "test"},
	}
	assert.NoError(t, req.Validate())
	assert.Equal(t, 300*time.Second, req.RequestedTTL())
	assert.Equal(t, 120*time.Second, req.RequestedIdleTimeout())

	tests := []struct {
		name     string
		mutate   func(*CreateE2BSandboxRequest)
		errorMsg string
	}{
		{name: "empty templateId", mutate: func(r *CreateE2BSandboxRequest) { r.TemplateID = "" }, errorMsg: "templateId is required"},
		{name: "whitespace templateId", mutate: func(r *CreateE2BSandboxRequest) { r.TemplateID = "   " }, errorMsg: "templateId is required"},
		{name: "zero ttl", mutate: func(r *CreateE2BSandboxRequest) { r.TTL = ptr.To[int64](0) }, errorMsg: "ttl must be greater than zero"},
		{name: "overflow ttl", mutate: func(r *CreateE2BSandboxRequest) { r.TTL = ptr.To[int64](1 << 62) }, errorMsg: "ttl exceeds the maximum supported duration"},
		{name: "zero idleTimeout", mutate: func(r *CreateE2BSandboxRequest) { r.IdleTimeout = ptr.To[int64](0) }, errorMsg: "idleTimeout must be greater than zero"},
		{name: "overflow idleTimeout", mutate: func(r *CreateE2BSandboxRequest) { r.IdleTimeout = ptr.To[int64](1 << 62) }, errorMsg: "idleTimeout exceeds the maximum supported duration"},
		{name: "empty envVars key", mutate: func(r *CreateE2BSandboxRequest) { r.EnvVars = map[string]string{"": "val"} }, errorMsg: "envVars key cannot be empty"},
		{name: "empty metadata key", mutate: func(r *CreateE2BSandboxRequest) { r.Metadata = map[string]string{"": "val"} }, errorMsg: "metadata key cannot be empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &CreateE2BSandboxRequest{TemplateID: "e2b-ci"}
			tt.mutate(r)
			assert.ErrorContains(t, r.Validate(), tt.errorMsg)
		})
	}
}
