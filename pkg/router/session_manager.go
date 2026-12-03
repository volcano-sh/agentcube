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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/volcano-sh/agentcube/pkg/api"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/mtls"
	"github.com/volcano-sh/agentcube/pkg/store"
	"golang.org/x/net/http2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
)

// #nosec G101 -- well-known Kubernetes service account token path, not a credential.
var serviceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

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
	storeClient     store.Store
	workloadMgrAddr string
	httpClient      *http.Client
	closeMTLS       func()
	jwtManager      *JWTManager
}

// NewSessionManager returns a SessionManager implementation.
// storeClient is used to query sandbox information from store
// workloadMgrAddr is read from the environment variable WORKLOAD_MANAGER_URL.
// When mtlsCfg includes cert, key, and CA paths, the HTTP client uses mTLS to connect to WorkloadManager.
// jwtMgr is used to sign identity JWTs forwarded to WorkloadManager (may be nil when auth is disabled).
func NewSessionManager(storeClient store.Store, mtlsCfg *mtls.Config, jwtMgr *JWTManager) (SessionManager, error) {
	workloadMgrAddr := os.Getenv("WORKLOAD_MANAGER_URL")
	if workloadMgrAddr == "" {
		return nil, fmt.Errorf("WORKLOAD_MANAGER_URL environment variable is not set")
	}

	// Create HTTP transport with HTTP/2 support
	transport := &http.Transport{
		MaxIdleConnsPerHost: 100,
		DisableCompression:  false,
	}

	var closeMTLS func()

	mtlsConfigured := mtlsCfg != nil && mtlsCfg.CertFile != "" && mtlsCfg.KeyFile != "" && mtlsCfg.CAFile != ""
	if mtlsConfigured {
		// Ensure the URL uses https:// to prevent plaintext bypass of mTLS
		if !strings.HasPrefix(workloadMgrAddr, "https://") {
			workloadMgrAddr = "https://" + strings.TrimPrefix(workloadMgrAddr, "http://")
			klog.Infof("Using https:// for WORKLOAD_MANAGER_URL because mTLS is configured")
		}

		clientTLS, watcher, err := mtls.LoadClientConfig(mtlsCfg, mtls.WorkloadManagerSPIFFEID)
		if err != nil {
			return nil, fmt.Errorf("failed to load mTLS client config for WorkloadManager: %w", err)
		}
		transport.TLSClientConfig = clientTLS
		closeMTLS = watcher.Stop
		klog.Infof("Router→WorkloadManager mTLS enabled: expecting server SPIFFE ID %s", mtls.WorkloadManagerSPIFFEID)
	}

	// Configure transport for HTTP/2 support (including h2c for cleartext)
	// ConfigureTransports returns the HTTP/2 transport for further configuration
	t2, err := http2.ConfigureTransports(transport) //nolint:staticcheck // Keep the existing transport's HTTP/2 negotiation and ping behavior.
	if err != nil {
		if closeMTLS != nil {
			closeMTLS()
		}
		return nil, fmt.Errorf("failed to configure HTTP/2 transport: %w", err)
	}

	// Configure HTTP/2 ping settings for connection health checks
	// ReadIdleTimeout: time to wait before sending a ping if no data is received
	// PingTimeout: time to wait for a ping response before considering connection dead
	t2.ReadIdleTimeout = 30 * time.Second //nolint:staticcheck // Preserve existing idle health checks until the transport is migrated.
	t2.PingTimeout = 15 * time.Second     //nolint:staticcheck // Preserve existing ping timeout behavior.

	return &manager{
		storeClient:     storeClient,
		workloadMgrAddr: workloadMgrAddr,
		closeMTLS:       closeMTLS,
		jwtManager:      jwtMgr,
		httpClient: &http.Client{
			Timeout:   2 * time.Minute, // consistent with manager setting
			Transport: transport,
		},
	}, nil
}

// Close cleans up any background resources like mTLS certificate watchers.
func (m *manager) Close() error {
	if m.closeMTLS != nil {
		m.closeMTLS()
	}
	return nil
}

// GetSandboxBySession returns the sandbox associated with the given sessionID.
// When sessionID is empty, it creates a new sandbox by calling the external API.
// When sessionID is not empty, it queries store for the sandbox.
func (m *manager) GetSandboxBySession(ctx context.Context, sessionID string, namespace string, name string, kind string) (*types.SandboxInfo, error) {
	// When sessionID is empty, create a new sandbox
	if sessionID == "" {
		return m.createSandbox(ctx, namespace, name, kind)
	}

	// When sessionID is not empty, query store
	sandbox, err := m.storeClient.GetSandboxBySessionID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, api.NewSessionNotFoundError(sessionID)
		}
		return nil, fmt.Errorf("failed to get sandbox from store: %w", err)
	}

	return sandbox, nil
}

// createSandbox creates a new sandbox by calling the external workload manager API.
func (m *manager) createSandbox(ctx context.Context, namespace string, name string, kind string) (*types.SandboxInfo, error) {
	// Determine the API endpoint based on kind
	var endpoint string
	switch kind {
	case types.AgentRuntimeKind:
		endpoint = m.workloadMgrAddr + "/v1/agent-runtime"
	case types.CodeInterpreterKind:
		endpoint = m.workloadMgrAddr + "/v1/code-interpreter"
	default:
		return nil, fmt.Errorf("unsupported kind: %s", kind)
	}

	// Prepare the request body
	reqBody := &types.CreateSandboxRequest{
		Kind:      kind,
		Name:      name,
		Namespace: namespace,
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	// Create HTTP request
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token := loadWorkloadManagerAuthToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// Forward external user identity for downstream tracking.
	m.setIdentityHeader(ctx, req)

	// Send the request
	resp, err := m.httpClient.Do(req)
	if err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			klog.Warningf("Calling workload manager to create %s %s/%s timed out: %v", kind, namespace, name, err)
			return nil, apierrors.NewTimeoutError("workload manager did not respond in time", 0)
		}
		return nil, api.NewInternalError(fmt.Errorf("failed calling workload manager: %w", err))
	}
	defer resp.Body.Close()

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	// Check response status
	if resp.StatusCode != http.StatusOK {
		return nil, workloadManagerCreateError(resp.StatusCode, respBody, namespace, name, kind)
	}

	// Parse response
	var res types.CreateSandboxResponse
	if err := json.Unmarshal(respBody, &res); err != nil {
		return nil, api.NewInternalError(fmt.Errorf("failed to unmarshal response: %w", err))
	}

	// Validate response
	if res.SessionID == "" {
		return nil, api.NewInternalError(fmt.Errorf("response with empty session id from workload manager"))
	}

	// Construct Sandbox Info from response
	sandbox := &types.SandboxInfo{
		Kind:             res.Kind,
		SandboxNamespace: namespace,
		SandboxID:        res.SandboxID,
		Name:             res.SandboxName,
		SessionID:        res.SessionID,
		OwnerID:          res.OwnerID,
		EntryPoints:      res.EntryPoints,
	}

	return sandbox, nil
}

// workloadManagerCreateError maps a failed create response from the workload
// manager to the error returned to the client. 429, 503 and 504 keep their
// status and message so the client can retry later. Other statuses stay an
// internal error; a 401 or 403 here is about the Router's own credentials,
// not the client's.
func workloadManagerCreateError(statusCode int, body []byte, namespace, name, kind string) error {
	switch statusCode {
	case http.StatusNotFound:
		return api.NewSandboxTemplateNotFoundError(namespace, name, kind)
	case http.StatusBadRequest:
		// Also check for BadRequest with "not found" message (for backward compatibility)
		if strings.Contains(string(body), "not found") {
			return api.NewSandboxTemplateNotFoundError(namespace, name, kind)
		}
	case http.StatusTooManyRequests:
		return apierrors.NewTooManyRequests(workloadManagerErrorMessage(body, "too many requests"), 0)
	case http.StatusServiceUnavailable:
		return apierrors.NewServiceUnavailable(workloadManagerErrorMessage(body, "workload manager unavailable"))
	case http.StatusGatewayTimeout:
		return apierrors.NewTimeoutError(workloadManagerErrorMessage(body, "sandbox creation timed out"), 0)
	}
	return api.NewInternalError(fmt.Errorf("workload manager returned status %d", statusCode))
}

// workloadManagerErrorMessage returns the message from a workload manager
// error response, or fallback if the body has none.
func workloadManagerErrorMessage(body []byte, fallback string) string {
	var errResp struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &errResp); err != nil || errResp.Message == "" {
		return fallback
	}
	return errResp.Message
}

// setIdentityHeader signs and attaches the caller's identity as a JWT.
func (m *manager) setIdentityHeader(ctx context.Context, req *http.Request) {
	if m.jwtManager == nil {
		return
	}
	claims, ok := ctx.Value(contextKeyOIDCClaims).(*Claims)
	if !ok || claims == nil {
		return
	}
	identityClaims := map[string]interface{}{
		"sub": claims.Subject,
		"aud": "workloadmanager",
	}
	if claims.Email != "" {
		identityClaims["email"] = claims.Email
	}
	identityToken, err := m.jwtManager.GenerateToken(identityClaims)
	if err != nil {
		klog.Warningf("Failed to sign identity JWT for WM: %v", err)
		return
	}
	req.Header.Set("X-AgentCube-User-Identity", identityToken)
}

func loadWorkloadManagerAuthToken() string {
	b, err := os.ReadFile(serviceAccountTokenPath)
	if err != nil {
		if !os.IsNotExist(err) {
			klog.Warningf("failed to read service account token: %v", err)
		}
		return ""
	}
	return strings.TrimSpace(string(b))
}
