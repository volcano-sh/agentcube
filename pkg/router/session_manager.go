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

package router

import (
	"context"
	"errors"
	"fmt"

	"github.com/volcano-sh/agentcube/pkg/api"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/mtls"
	"github.com/volcano-sh/agentcube/pkg/store"
)

// SessionManager defines the session management behavior on top of Store and the workload manager.
type SessionManager interface {
	// GetSandboxBySession returns the sandbox associated with the given sessionID.
	// When sessionID is empty, it creates a new sandbox by calling the external API.
	// When sessionID is not empty, it queries store for the sandbox.
	GetSandboxBySession(ctx context.Context, sessionID string, namespace string, name string, kind string) (*types.SandboxInfo, error)

	// Close cleans up any background resources (like mTLS certificate watchers)
	Close() error
}

// manager is the default implementation of the SessionManager interface.
type manager struct {
	storeClient store.Store
	wmClient    *workloadManagerClient
}

// NewSessionManager returns a SessionManager implementation backed by storeClient and a WorkloadManager HTTP client.
func NewSessionManager(storeClient store.Store, mtlsCfg *mtls.Config, jwtMgr *JWTManager) (SessionManager, error) {
	wmClient, err := newWorkloadManagerClient(mtlsCfg, jwtMgr)
	if err != nil {
		return nil, err
	}
	return newSessionManagerWithClient(storeClient, wmClient), nil
}

func newSessionManagerWithClient(storeClient store.Store, wmClient *workloadManagerClient) *manager {
	return &manager{
		storeClient: storeClient,
		wmClient:    wmClient,
	}
}

// Close cleans up any background resources like mTLS certificate watchers.
func (m *manager) Close() error {
	if m.wmClient != nil {
		return m.wmClient.Close()
	}
	return nil
}

// GetSandboxBySession returns the sandbox associated with the given sessionID.
// When sessionID is empty, it creates a new sandbox by calling the external API.
// When sessionID is not empty, it queries store for the sandbox.
func (m *manager) GetSandboxBySession(ctx context.Context, sessionID string, namespace string, name string, kind string) (*types.SandboxInfo, error) {
	if sessionID == "" {
		return m.wmClient.CreateSandbox(ctx, namespace, name, kind)
	}

	sandbox, err := m.storeClient.GetSandboxBySessionID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, api.NewSessionNotFoundError(sessionID)
		}
		return nil, fmt.Errorf("failed to get sandbox from store: %w", err)
	}
	if sandbox.IsE2B() {
		return nil, api.NewSessionNotFoundError(sessionID)
	}

	return sandbox, nil
}
