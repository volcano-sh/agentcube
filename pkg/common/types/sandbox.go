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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultSandboxIdleTimeout is used when a session has no configured idle timeout.
const DefaultSandboxIdleTimeout = 15 * time.Minute

const SandboxStatusReady = "ready"

const (
	maxMetadataEntries     = 64
	maxMetadataKeyLength   = 128
	maxMetadataValueLength = 1024
)

type SandboxInfo struct {
	Kind             string              `json:"kind"`
	WorkloadKind     string              `json:"workloadKind,omitempty"`
	SandboxID        string              `json:"sandboxId"`
	SandboxNamespace string              `json:"sandboxNamespace"`
	Name             string              `json:"name"`
	EntryPoints      []SandboxEntryPoint `json:"entryPoints,omitempty"`
	SessionID        string              `json:"sessionId"`
	OwnerID          string              `json:"ownerId,omitempty"`
	CreatedAt        time.Time           `json:"createdAt"`
	ExpiresAt        time.Time           `json:"expiresAt"`
	MaxExpiresAt     time.Time           `json:"maxExpiresAt,omitempty"`
	Metadata         map[string]string   `json:"metadata,omitempty"`
	TemplateID       string              `json:"templateId,omitempty"`
	EnvdVersion      string              `json:"envdVersion,omitempty"`
	EnvdAccessToken  string              `json:"envdAccessToken,omitempty"`
	// IdleTimeout is the per-sandbox idle timeout configured via SessionTimeout on the
	// AgentRuntime or CodeInterpreter spec. It is stored in the JSON blob so activity
	// updates can compute the session's idle expiry deadline.
	// metav1.Duration marshals as a human-readable string (e.g. "15m0s") rather than
	// a raw nanosecond integer, making the persisted JSON unambiguous.
	IdleTimeout metav1.Duration `json:"idleTimeout,omitempty"`
	Status      string          `json:"status"`
}

func (s *SandboxInfo) IsActive(now time.Time) bool {
	return s.Status == SandboxStatusReady && s.ExpiresAt.After(now)
}

// IsE2B reports whether the session was initialized as an E2B sandbox.
func (s *SandboxInfo) IsE2B() bool {
	return s != nil && s.EnvdAccessToken != ""
}

// IdleExpiryTime returns the deadline for activity at the given time.
// A zero activity time uses the sandbox's creation time.
func (s *SandboxInfo) IdleExpiryTime(at time.Time) time.Time {
	timeout := s.IdleTimeout.Duration
	if timeout == 0 {
		timeout = DefaultSandboxIdleTimeout
	}
	if at.IsZero() {
		at = s.CreatedAt
	}
	return at.Add(timeout)
}

type SandboxEntryPoint struct {
	Path     string `json:"path"`
	Protocol string `json:"protocol"`
	Endpoint string `json:"endpoint"`
}

type CreateSandboxRequest struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// TTL is the client-requested maximum session lifetime in seconds. The
	// workload's MaxSessionDuration remains the upper bound.
	TTL *int64 `json:"ttl,omitempty"`
	// IdleTimeout is the client-requested session idle timeout in seconds,
	// overriding the workload's SessionTimeout (capped by MaxSessionDuration).
	IdleTimeout *int64 `json:"idleTimeout,omitempty"`
	// Metadata holds optional opaque key-value pairs stored with the session.
	Metadata map[string]string `json:"metadata,omitempty"`
}

type CreateSandboxResponse struct {
	Kind        string              `json:"kind"`
	SessionID   string              `json:"sessionId"`
	SandboxID   string              `json:"sandboxId"`
	SandboxName string              `json:"sandboxName"`
	EntryPoints []SandboxEntryPoint `json:"entryPoints"`
	OwnerID     string              `json:"ownerId,omitempty"`
	CreatedAt   time.Time           `json:"createdAt,omitempty"`
	ExpiresAt   time.Time           `json:"expiresAt,omitempty"`
	Metadata    map[string]string   `json:"metadata,omitempty"`
}

// CreateE2BSandboxRequest defines the WorkloadManager request payload for
// creating an E2B-compatible sandbox backed by a CodeInterpreter template.
type CreateE2BSandboxRequest struct {
	TemplateID  string            `json:"templateId"`
	Namespace   string            `json:"namespace,omitempty"`
	TTL         *int64            `json:"ttl,omitempty"`
	IdleTimeout *int64            `json:"idleTimeout,omitempty"`
	EnvVars     map[string]string `json:"envVars,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// CreateE2BSandboxResponse defines the WorkloadManager response payload for
// an initialized E2B-compatible sandbox.
type CreateE2BSandboxResponse struct {
	SessionID       string            `json:"sessionId"`
	TemplateID      string            `json:"templateId"`
	EnvdVersion     string            `json:"envdVersion"`
	EnvdAccessToken string            `json:"envdAccessToken,omitempty"`
	CreatedAt       time.Time         `json:"createdAt"`
	ExpiresAt       time.Time         `json:"expiresAt"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// Validate checks CreateE2BSandboxRequest fields.
func (r *CreateE2BSandboxRequest) Validate() error {
	if strings.TrimSpace(r.TemplateID) == "" {
		return fmt.Errorf("templateId is required")
	}
	if r.TTL != nil {
		if err := validateDurationSeconds("ttl", *r.TTL); err != nil {
			return err
		}
	}
	if r.IdleTimeout != nil {
		if err := validateDurationSeconds("idleTimeout", *r.IdleTimeout); err != nil {
			return err
		}
	}
	if err := validateMetadata(r.Metadata); err != nil {
		return err
	}
	for k := range r.EnvVars {
		if k == "" {
			return fmt.Errorf("envVars key cannot be empty")
		}
	}
	return nil
}

// RequestedTTL returns the requested session lifetime, or zero when the
// client left lifetime selection to the workload configuration.
func (r *CreateE2BSandboxRequest) RequestedTTL() time.Duration {
	if r.TTL == nil {
		return 0
	}
	return time.Duration(*r.TTL) * time.Second
}

// RequestedIdleTimeout returns the requested session idle timeout, or zero
// when the client left idle timeout selection to the workload configuration.
func (r *CreateE2BSandboxRequest) RequestedIdleTimeout() time.Duration {
	if r.IdleTimeout == nil {
		return 0
	}
	return time.Duration(*r.IdleTimeout) * time.Second
}

type UpdateSandboxTTLRequest struct {
	// TTL is the requested lifetime in seconds from now. It is required.
	// Zero expires the session immediately and is only valid in "set" mode.
	TTL *int64 `json:"ttl"`
	// Mode controls how the new expiration is applied:
	// - "set" (default): sets ExpiresAt to now + TTL
	// - "extend": sets ExpiresAt to max(currentExpiresAt, now + TTL)
	Mode string `json:"mode,omitempty"`
}

type UpdateSandboxTTLResponse struct {
	SessionID string    `json:"sessionId"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func validateDurationSeconds(field string, seconds int64) error {
	const maxDurationSeconds = (1<<63 - 1) / int64(time.Second)
	if seconds <= 0 {
		return fmt.Errorf("%s must be greater than zero", field)
	}
	if seconds > maxDurationSeconds {
		return fmt.Errorf("%s exceeds the maximum supported duration", field)
	}
	return nil
}

func (r *UpdateSandboxTTLRequest) Validate() error {
	if r.TTL == nil {
		return fmt.Errorf("ttl is required")
	}
	if *r.TTL != 0 || r.Mode == "extend" {
		if err := validateDurationSeconds("ttl", *r.TTL); err != nil {
			return err
		}
	}
	switch r.Mode {
	case "", "set", "extend":
	default:
		return fmt.Errorf("invalid ttl mode %q", r.Mode)
	}
	return nil
}

func (r *UpdateSandboxTTLRequest) RequestedTTL() time.Duration {
	if r.TTL == nil {
		return 0
	}
	return time.Duration(*r.TTL) * time.Second
}

func (car *CreateSandboxRequest) Validate() error {
	switch car.Kind {
	case AgentRuntimeKind:
	case CodeInterpreterKind:
	default:
		return fmt.Errorf("invalid kind %s", car.Kind)
	}
	if car.Namespace == "" {
		return fmt.Errorf("namespace is required")
	}
	if car.Name == "" {
		return fmt.Errorf("name is required")
	}
	if car.TTL != nil {
		if err := validateDurationSeconds("ttl", *car.TTL); err != nil {
			return err
		}
	}
	if car.IdleTimeout != nil {
		if err := validateDurationSeconds("idleTimeout", *car.IdleTimeout); err != nil {
			return err
		}
	}
	if err := validateMetadata(car.Metadata); err != nil {
		return err
	}
	return nil
}

func validateMetadata(metadata map[string]string) error {
	if len(metadata) > maxMetadataEntries {
		return fmt.Errorf("metadata exceeds maximum of %d entries", maxMetadataEntries)
	}
	for k, v := range metadata {
		if k == "" {
			return fmt.Errorf("metadata key cannot be empty")
		}
		if len(k) > maxMetadataKeyLength {
			return fmt.Errorf("metadata key length %d exceeds maximum length of %d", len(k), maxMetadataKeyLength)
		}
		if len(v) > maxMetadataValueLength {
			return fmt.Errorf("metadata value for key %q exceeds maximum length of %d", k, maxMetadataValueLength)
		}
	}
	return nil
}

// RequestedTTL returns the requested session lifetime, or zero when the
// client left lifetime selection to the workload configuration.
func (car *CreateSandboxRequest) RequestedTTL() time.Duration {
	if car.TTL == nil {
		return 0
	}
	return time.Duration(*car.TTL) * time.Second
}

// RequestedIdleTimeout returns the requested session idle timeout, or zero
// when the client left idle timeout selection to the workload configuration.
func (car *CreateSandboxRequest) RequestedIdleTimeout() time.Duration {
	if car.IdleTimeout == nil {
		return 0
	}
	return time.Duration(*car.IdleTimeout) * time.Second
}
