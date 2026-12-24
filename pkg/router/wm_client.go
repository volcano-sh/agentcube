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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/volcano-sh/agentcube/pkg/api"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/mtls"
	"golang.org/x/net/http2"
	"k8s.io/klog/v2"
)

// #nosec G101 -- well-known Kubernetes service account token path, not a credential.
var serviceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

type workloadManagerClient struct {
	baseURL    string
	httpClient *http.Client
	closeMTLS  func()
	jwtManager *JWTManager
}

// newWorkloadManagerClient creates a WorkloadManager HTTP client from WORKLOAD_MANAGER_URL.
// When mtlsCfg includes cert, key, and CA paths, the client uses mTLS to connect to WorkloadManager.
// jwtMgr signs identity JWTs forwarded to WorkloadManager (may be nil when auth is disabled).
func newWorkloadManagerClient(mtlsCfg *mtls.Config, jwtMgr *JWTManager) (*workloadManagerClient, error) {
	workloadMgrAddr := os.Getenv("WORKLOAD_MANAGER_URL")
	if workloadMgrAddr == "" {
		return nil, fmt.Errorf("WORKLOAD_MANAGER_URL environment variable is not set")
	}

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
	t2.ReadIdleTimeout = 30 * time.Second //nolint:staticcheck // Preserve existing idle health checks until the transport is migrated.
	t2.PingTimeout = 15 * time.Second     //nolint:staticcheck // Preserve existing ping timeout behavior.

	return &workloadManagerClient{
		baseURL: strings.TrimRight(workloadMgrAddr, "/"),
		httpClient: &http.Client{
			Timeout:   2 * time.Minute,
			Transport: transport,
		},
		closeMTLS:  closeMTLS,
		jwtManager: jwtMgr,
	}, nil
}

// Close releases background resources (like mTLS certificate watchers).
func (c *workloadManagerClient) Close() error {
	if c.closeMTLS != nil {
		c.closeMTLS()
	}
	return nil
}

func (c *workloadManagerClient) CreateE2BSandbox(ctx context.Context, req types.CreateE2BSandboxRequest) (*types.CreateE2BSandboxResponse, int, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, 0, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/v1/e2b/sandboxes", body)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, resp.StatusCode, nil
	}

	var result types.CreateE2BSandboxResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, resp.StatusCode, err
	}
	return &result, resp.StatusCode, nil
}

// DeleteSandbox deletes a sandbox session in WorkloadManager and returns its HTTP status code.
func (c *workloadManagerClient) DeleteSandbox(ctx context.Context, sessionID string) (int, error) {
	return c.doStatus(ctx, http.MethodDelete, "/v1/sandboxes/"+url.PathEscape(sessionID), nil)
}

func (c *workloadManagerClient) UpdateSandboxTTL(ctx context.Context, sessionID string, req types.UpdateSandboxTTLRequest) (int, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	return c.doStatus(ctx, http.MethodPatch, "/v1/sandboxes/"+url.PathEscape(sessionID)+"/ttl", body)
}

func (c *workloadManagerClient) doStatus(ctx context.Context, method, path string, body []byte) (int, error) {
	resp, err := c.do(ctx, method, path, body)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func (c *workloadManagerClient) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.baseURL, "/")+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token := loadWorkloadManagerAuthToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	c.setIdentityHeader(ctx, req)
	return c.httpClient.Do(req)
}

// CreateSandbox creates a new sandbox by calling the workload manager API.
func (c *workloadManagerClient) CreateSandbox(ctx context.Context, namespace string, name string, kind string) (*types.SandboxInfo, error) {
	var path string
	switch kind {
	case types.AgentRuntimeKind:
		path = "/v1/agent-runtime"
	case types.CodeInterpreterKind:
		path = "/v1/code-interpreter"
	default:
		return nil, fmt.Errorf("unsupported kind: %s", kind)
	}

	reqBody := &types.CreateSandboxRequest{
		Kind:      kind,
		Name:      name,
		Namespace: namespace,
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	resp, err := c.do(ctx, http.MethodPost, path, bodyBytes)
	if err != nil {
		return nil, api.NewInternalError(fmt.Errorf("failed calling workload manager: %w", err))
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound {
			return nil, api.NewSandboxTemplateNotFoundError(namespace, name, kind)
		}
		// Also check for BadRequest with "not found" message (for backward compatibility)
		if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(respBody), "not found") {
			return nil, api.NewSandboxTemplateNotFoundError(namespace, name, kind)
		}
		return nil, api.NewInternalError(fmt.Errorf("workload manager returned status %d", resp.StatusCode))
	}

	var res types.CreateSandboxResponse
	if err := json.Unmarshal(respBody, &res); err != nil {
		return nil, api.NewInternalError(fmt.Errorf("failed to unmarshal response: %w", err))
	}

	if res.SessionID == "" {
		return nil, api.NewInternalError(fmt.Errorf("response with empty session id from workload manager"))
	}

	return &types.SandboxInfo{
		Kind:             res.Kind,
		SandboxNamespace: namespace,
		SandboxID:        res.SandboxID,
		Name:             res.SandboxName,
		SessionID:        res.SessionID,
		OwnerID:          res.OwnerID,
		EntryPoints:      res.EntryPoints,
	}, nil
}

// setIdentityHeader signs and attaches the caller's identity as a JWT.
func (c *workloadManagerClient) setIdentityHeader(ctx context.Context, req *http.Request) {
	if c.jwtManager == nil {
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
	identityToken, err := c.jwtManager.GenerateToken(identityClaims)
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
