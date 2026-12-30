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
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"

	"github.com/volcano-sh/agentcube/pkg/api"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

var (
	// errSandboxCreationTimeout is returned when creation exceeds the readiness deadline or session TTL.
	errSandboxCreationTimeout = errors.New("sandbox creation timed out")

	// errSandboxReadyWatcherNotRegistered is returned when direct sandbox creation starts without a readiness watcher.
	errSandboxReadyWatcherNotRegistered = errors.New("sandbox ready watcher not registered")

	// errSandboxReadyWatcherClosed is returned when the readiness watcher closes before a sandbox becomes ready.
	errSandboxReadyWatcherClosed = errors.New("sandbox ready watcher closed before sandbox was ready")

	// errSandboxReadyWatcherMissingSandbox is returned when the readiness watcher reports readiness without a sandbox object.
	errSandboxReadyWatcherMissingSandbox = errors.New("sandbox ready watcher returned empty sandbox")
)

const (
	// sandboxCreationTimeout matches the router's sandbox creation timeout.
	sandboxCreationTimeout = 2 * time.Minute
	// storeCleanupTimeout is the maximum duration allowed to clean up a store placeholder.
	storeCleanupTimeout = 30 * time.Second
	// claimReadyPollInitialInterval is the initial polling interval while waiting for a SandboxClaim
	// to bind to a Ready Sandbox. A claim served from a warm pool is usually bound within
	// a few hundred milliseconds, so the first retries come quickly.
	claimReadyPollInitialInterval = 100 * time.Millisecond
	// claimReadyPollMaxInterval caps the delay between reads; the interval
	// doubles from claimReadyPollInitialInterval until it reaches this value.
	claimReadyPollMaxInterval = 1 * time.Second
)

// isContextError reports whether err is a context cancellation or deadline error.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func sandboxReadyWaitContextError(parentCtx, waitCtx context.Context) error {
	if waitCtx.Err() == nil {
		return nil
	}
	if context.Cause(waitCtx) == errSandboxCreationTimeout {
		return errSandboxCreationTimeout
	}
	if err := parentCtx.Err(); err != nil {
		return err
	}
	return waitCtx.Err()
}

func sandboxReadyWaitEnded(parentCtx, waitCtx context.Context, readErr error) (bool, error) {
	if waitErr := sandboxReadyWaitContextError(parentCtx, waitCtx); waitErr != nil {
		return true, waitErr
	}
	if isContextError(readErr) {
		return true, readErr
	}
	return false, nil
}

func isRetryableSandboxReadError(err error) bool {
	if isContextError(err) {
		return false
	}
	return apierrors.IsNotFound(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsInternalError(err) ||
		apierrors.IsUnexpectedServerError(err) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		utilnet.IsTimeout(err) ||
		utilnet.IsProbableEOF(err) ||
		utilnet.IsConnectionReset(err) ||
		utilnet.IsHTTP2ConnectionLost(err) ||
		utilnet.IsConnectionRefused(err)
}

// handleHealth handles health check requests
func (s *Server) handleHealth(c *gin.Context) {
	respondJSON(c, http.StatusOK, map[string]string{
		"status": "healthy",
	})
}

// handleAgentRuntimeCreate handles AgentRuntime sandbox creation requests.
func (s *Server) handleAgentRuntimeCreate(c *gin.Context) {
	s.handleSandboxCreate(c, types.AgentRuntimeKind)
}

// handleCodeInterpreterCreate handles CodeInterpreter sandbox creation requests.
func (s *Server) handleCodeInterpreterCreate(c *gin.Context) {
	s.handleSandboxCreate(c, types.CodeInterpreterKind)
}

// extractUserK8sClient extracts user information from the context and creates a user-specific Kubernetes client.
// It returns the dynamic client for the user and an error if authentication fails or client creation fails.
func (s *Server) extractUserK8sClient(c *gin.Context) (dynamic.Interface, error) {
	// Extract user information from context
	userToken, userNamespace, _, serviceAccountName := extractUserInfo(c)
	if userToken == "" || userNamespace == "" || serviceAccountName == "" {
		return nil, errors.New("unable to extract user credentials")
	}

	// Create sandbox using user's K8s client
	userClient, err := s.k8sClient.GetOrCreateUserK8sClient(userToken, userNamespace, serviceAccountName)
	if err != nil {
		klog.Infof("create user client failed: %v", err)
		return nil, fmt.Errorf("create user client failed: %w", err)
	}
	return userClient.dynamicClient, nil
}

// handleSandboxCreate handles sandbox creation given a specific kind.
func (s *Server) handleSandboxCreate(c *gin.Context, kind string) {
	sandboxReq := &types.CreateSandboxRequest{}
	if err := c.ShouldBindJSON(sandboxReq); err != nil {
		klog.Errorf("parse request body failed: %v", err)
		respondError(c, http.StatusBadRequest, "Invalid request body")
		return
	}

	sandboxReq.Kind = kind

	if err := sandboxReq.Validate(); err != nil {
		klog.Errorf("request body validation failed: %v", err)
		respondError(c, http.StatusBadRequest, err.Error())
		return
	}

	ownerID, statusCode, errMsg := resolveSandboxOwnerID(c.Request)
	if statusCode != 0 {
		respondError(c, statusCode, errMsg)
		return
	}

	sandbox, sandboxClaim, sandboxEntry, err := s.buildSandboxResources(sandboxReq, ownerID)
	if err != nil {
		klog.Errorf("build sandbox failed %s/%s: %v", sandboxReq.Namespace, sandboxReq.Name, err)
		if errors.Is(err, api.ErrAgentRuntimeNotFound) || errors.Is(err, api.ErrCodeInterpreterNotFound) {
			respondError(c, http.StatusNotFound, err.Error())
		} else {
			respondError(c, http.StatusInternalServerError, "internal server error")
		}
		return
	}

	// Set ownership and metadata on the store entry as well
	if ownerID != "" {
		sandboxEntry.OwnerID = ownerID
	}
	if len(sandboxReq.Metadata) > 0 {
		sandboxEntry.Metadata = maps.Clone(sandboxReq.Metadata)
	}

	// Calculate sandbox name and namespace before creating.
	sandboxName := sandbox.Name
	namespace := sandbox.Namespace

	dynamicClient, ok := s.resolveDynamicClient(c)
	if !ok {
		return
	}

	var resultChan <-chan SandboxStatusUpdate
	if sandboxClaim == nil {
		// CRITICAL: Register watcher BEFORE creating sandbox.
		// This ensures we don't miss the Ready state notification for directly created sandboxes.
		resultChan = s.sandboxController.WatchSandboxOnce(c.Request.Context(), namespace, sandboxName)
		// Ensure cleanup is called when function returns to prevent memory leak.
		defer s.sandboxController.UnWatchSandbox(namespace, sandboxName)
	}

	response, err := s.createSandbox(c.Request.Context(), dynamicClient, sandbox, sandboxClaim, sandboxEntry, resultChan)
	if err != nil {
		s.respondSandboxCreateError(c, sandbox, err)
		return
	}

	respondJSON(c, http.StatusOK, response)
}

func (s *Server) buildSandboxResources(sandboxReq *types.CreateSandboxRequest, ownerID string) (*sandboxv1beta1.Sandbox, *extensionsv1beta1.SandboxClaim, *sandboxEntry, error) {
	switch sandboxReq.Kind {
	case types.AgentRuntimeKind:
		sandbox, entry, err := buildSandboxByAgentRuntime(sandboxReq.Namespace, sandboxReq.Name, ownerID, sandboxReq.RequestedTTL(), sandboxReq.RequestedIdleTimeout(), s.informers)
		return sandbox, nil, entry, err
	case types.CodeInterpreterKind:
		return buildSandboxByCodeInterpreter(sandboxReq.Namespace, sandboxReq.Name, ownerID, sandboxReq.RequestedTTL(), sandboxReq.RequestedIdleTimeout(), s.informers)
	default:
		return nil, nil, nil, fmt.Errorf("unsupported kind %s", sandboxReq.Kind)
	}
}

func (s *Server) resolveDynamicClient(c *gin.Context) (dynamic.Interface, bool) {
	if !s.config.EnableAuth {
		return s.k8sClient.dynamicClient, true
	}
	userDynamicClient, err := s.extractUserK8sClient(c)
	if err != nil {
		klog.Infof("extract user k8s client failed: %v", err)
		respondError(c, http.StatusUnauthorized, err.Error())
		return nil, false
	}
	return userDynamicClient, true
}

func resolveSandboxOwnerID(r *http.Request) (string, int, string) {
	ownerID, err := extractOwnerID(r)
	if err == nil {
		return ownerID, 0, ""
	}
	if errors.Is(err, ErrNoIdentityHeader) {
		return "", 0, ""
	}

	klog.Errorf("Failed to extract owner ID: %v", err)
	if errors.Is(err, ErrPublicKeyNotCached) {
		return "", http.StatusServiceUnavailable, "identity verifier not ready"
	}
	return "", http.StatusUnauthorized, "invalid identity token"
}

func (s *Server) respondSandboxCreateError(c *gin.Context, sandbox *sandboxv1beta1.Sandbox, err error) {
	if errors.Is(err, context.Canceled) {
		klog.Warningf("create sandbox aborted %s/%s: client disconnected", sandbox.Namespace, sandbox.Name)
		c.AbortWithStatus(499)
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		klog.Warningf("create sandbox timed out %s/%s: request deadline exceeded", sandbox.Namespace, sandbox.Name)
		respondError(c, http.StatusGatewayTimeout, "request timed out")
		return
	}
	if errors.Is(err, errSandboxCreationTimeout) {
		klog.Warningf("create sandbox timed out %s/%s: sandbox did not become ready within deadline", sandbox.Namespace, sandbox.Name)
		respondError(c, http.StatusGatewayTimeout, err.Error())
		return
	}

	klog.Errorf("create sandbox failed %s/%s: %v", sandbox.Namespace, sandbox.Name, err)
	msg := err.Error()
	if isInternalSandboxCreateError(err) {
		msg = "internal server error"
	}
	respondError(c, http.StatusInternalServerError, msg)
}

func isInternalSandboxCreateError(err error) bool {
	return apierrors.IsInternalError(err) ||
		errors.Is(err, errSandboxReadyWatcherNotRegistered) ||
		errors.Is(err, errSandboxReadyWatcherClosed) ||
		errors.Is(err, errSandboxReadyWatcherMissingSandbox)
}

// createK8sResources creates the K8s sandbox or sandbox claim resource.
func (s *Server) createK8sResources(ctx context.Context, dynamicClient dynamic.Interface, sandbox *sandboxv1beta1.Sandbox, sandboxClaim *extensionsv1beta1.SandboxClaim) error {
	if sandboxClaim != nil {
		if err := createSandboxClaim(ctx, dynamicClient, sandboxClaim); err != nil {
			if isContextError(err) {
				return err
			}
			return api.NewInternalError(fmt.Errorf("create sandbox claim %s/%s failed: %w", sandboxClaim.Namespace, sandboxClaim.Name, err))
		}
	} else {
		if _, err := createSandbox(ctx, dynamicClient, sandbox); err != nil {
			if isContextError(err) {
				return err
			}
			return api.NewInternalError(fmt.Errorf("failed to create sandbox: %w", err))
		}
	}
	return nil
}

func (s *Server) waitForDirectSandboxReady(ctx context.Context, sandbox *sandboxv1beta1.Sandbox, resultChan <-chan SandboxStatusUpdate) (*sandboxv1beta1.Sandbox, error) {
	if resultChan == nil {
		return nil, errSandboxReadyWatcherNotRegistered
	}

	// Use NewTimer so we can stop it explicitly when another branch wins,
	// preventing the runtime from retaining the timer until it fires.
	timer := time.NewTimer(sandboxCreationTimeout)
	defer timer.Stop()

	select {
	case result, ok := <-resultChan:
		if !ok {
			klog.Warningf("sandbox %s/%s ready watcher closed before ready", sandbox.Namespace, sandbox.Name)
			return nil, errSandboxReadyWatcherClosed
		}
		createdSandbox := result.Sandbox
		if createdSandbox == nil {
			klog.Warningf("sandbox %s/%s ready watcher returned empty sandbox", sandbox.Namespace, sandbox.Name)
			return nil, errSandboxReadyWatcherMissingSandbox
		}
		klog.V(2).Infof("sandbox %s/%s reported ready, verifying entrypoints", createdSandbox.Namespace, createdSandbox.Name)
		return createdSandbox, nil
	case <-ctx.Done():
		klog.Warningf("sandbox %s/%s wait canceled: %v", sandbox.Namespace, sandbox.Name, ctx.Err())
		return nil, ctx.Err()
	case <-timer.C:
		klog.Warningf("sandbox %s/%s create timed out", sandbox.Namespace, sandbox.Name)
		return nil, errSandboxCreationTimeout
	}
}

func (s *Server) waitForClaimSandboxReady(ctx context.Context, dynamicClient dynamic.Interface, sandboxClaim *extensionsv1beta1.SandboxClaim) (*sandboxv1beta1.Sandbox, error) {
	return s.waitForClaimSandboxReadyWithTimeout(ctx, dynamicClient, sandboxClaim, sandboxCreationTimeout)
}

func (s *Server) waitForClaimSandboxReadyWithTimeout(ctx context.Context, dynamicClient dynamic.Interface, sandboxClaim *extensionsv1beta1.SandboxClaim, timeout time.Duration) (*sandboxv1beta1.Sandbox, error) {
	waitCtx, cancel := context.WithTimeoutCause(ctx, timeout, errSandboxCreationTimeout)
	defer cancel()
	interval := claimReadyPollInitialInterval
	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		claim, err := getSandboxClaim(waitCtx, dynamicClient, sandboxClaim.Namespace, sandboxClaim.Name)
		if ended, waitErr := sandboxReadyWaitEnded(ctx, waitCtx, err); ended {
			return nil, waitErr
		}
		if err != nil {
			if !isRetryableSandboxReadError(err) {
				return nil, api.NewInternalError(err)
			}
			klog.V(2).Infof("waiting for sandbox claim %s/%s status: %v", sandboxClaim.Namespace, sandboxClaim.Name, err)
		}
		if err == nil {
			if sandboxName := claim.Status.SandboxStatus.Name; sandboxName != "" {
				createdSandbox, err := getSandbox(waitCtx, dynamicClient, sandboxClaim.Namespace, sandboxName)
				if ended, waitErr := sandboxReadyWaitEnded(ctx, waitCtx, err); ended {
					return nil, waitErr
				}
				if err != nil {
					if !isRetryableSandboxReadError(err) {
						return nil, api.NewInternalError(err)
					}
					klog.V(2).Infof("waiting for adopted sandbox %s/%s: %v", sandboxClaim.Namespace, sandboxName, err)
				} else if getSandboxStatus(createdSandbox) == sandboxStatusReady {
					if waitErr := sandboxReadyWaitContextError(ctx, waitCtx); waitErr != nil {
						return nil, waitErr
					}
					klog.V(2).Infof("sandbox claim %s/%s adopted ready sandbox %s/%s", sandboxClaim.Namespace, sandboxClaim.Name, createdSandbox.Namespace, createdSandbox.Name)
					return createdSandbox, nil
				}
			}
		}

		select {
		case <-waitCtx.Done():
			waitErr := sandboxReadyWaitContextError(ctx, waitCtx)
			if errors.Is(waitErr, errSandboxCreationTimeout) {
				klog.Warningf("sandbox claim %s/%s create timed out", sandboxClaim.Namespace, sandboxClaim.Name)
			} else {
				klog.Warningf("sandbox claim %s/%s wait canceled: %v", sandboxClaim.Namespace, sandboxClaim.Name, waitErr)
			}
			return nil, waitErr
		case <-timer.C:
			interval = min(interval*2, claimReadyPollMaxInterval)
			timer.Reset(interval)
		}
	}
}

func (s *Server) waitForCreatedSandbox(ctx context.Context, dynamicClient dynamic.Interface, sandbox *sandboxv1beta1.Sandbox, sandboxClaim *extensionsv1beta1.SandboxClaim, resultChan <-chan SandboxStatusUpdate) (*sandboxv1beta1.Sandbox, error) {
	if sandboxClaim != nil {
		return s.waitForClaimSandboxReady(ctx, dynamicClient, sandboxClaim)
	}
	return s.waitForDirectSandboxReady(ctx, sandbox, resultChan)
}

// createSandbox performs sandbox creation and returns the response payload or an error with an HTTP status code.
func (s *Server) createSandbox(ctx context.Context, dynamicClient dynamic.Interface, sandbox *sandboxv1beta1.Sandbox, sandboxClaim *extensionsv1beta1.SandboxClaim, sandboxEntry *sandboxEntry, resultChan <-chan SandboxStatusUpdate) (*types.CreateSandboxResponse, error) {
	storeCacheInfo, err := s.provisionSandbox(ctx, dynamicClient, sandbox, sandboxClaim, sandboxEntry, resultChan, nil)
	if err != nil {
		return nil, err
	}
	return &types.CreateSandboxResponse{
		Kind:        storeCacheInfo.Kind,
		SessionID:   storeCacheInfo.SessionID,
		SandboxID:   storeCacheInfo.SandboxID,
		SandboxName: storeCacheInfo.Name,
		EntryPoints: storeCacheInfo.EntryPoints,
		OwnerID:     storeCacheInfo.OwnerID,
		CreatedAt:   storeCacheInfo.CreatedAt,
		ExpiresAt:   storeCacheInfo.ExpiresAt,
		Metadata:    storeCacheInfo.Metadata,
	}, nil
}

// provisionSandbox creates the K8s resource, waits for readiness, runs an optional
// postReady hook (rolling back on any error), and marks the session ready in store.
func (s *Server) provisionSandbox(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	sandbox *sandboxv1beta1.Sandbox,
	sandboxClaim *extensionsv1beta1.SandboxClaim,
	sandboxEntry *sandboxEntry,
	resultChan <-chan SandboxStatusUpdate,
	postReady func(ctx context.Context, podIP string, info *types.SandboxInfo) error,
) (*types.SandboxInfo, error) {
	placeholder := buildSandboxPlaceHolder(sandbox, sandboxEntry)
	if err := s.storeClient.StoreSandbox(ctx, placeholder); err != nil {
		if isContextError(err) {
			return nil, err
		}
		return nil, api.NewInternalError(fmt.Errorf("store sandbox placeholder failed: %w", err))
	}

	// Register rollback right after the placeholder is stored so that a K8s
	// creation or initialization failure does not leave an orphaned store entry.
	needRollbackSandbox := true
	defer func() {
		if !needRollbackSandbox {
			return
		}
		s.rollbackSandboxCreation(dynamicClient, sandbox, sandboxClaim, sandboxEntry.SessionID)
	}()

	if err := s.createK8sResources(ctx, dynamicClient, sandbox, sandboxClaim); err != nil {
		return nil, err
	}

	createdSandbox, err := s.waitForCreatedSandbox(ctx, dynamicClient, sandbox, sandboxClaim, resultChan)
	if err != nil {
		return nil, err
	}

	if len(createdSandbox.Status.PodIPs) == 0 {
		return nil, api.NewInternalError(fmt.Errorf("sandbox %s/%s has no pod IP", createdSandbox.Namespace, createdSandbox.Name))
	}
	podIP := createdSandbox.Status.PodIPs[0]
	if err := s.waitForSandboxEntryPointsReady(ctx, podIP, sandboxEntry); err != nil {
		if isContextError(err) {
			return nil, err
		}
		return nil, api.NewInternalError(fmt.Errorf("failed to verify sandbox %s/%s entrypoints: %w", createdSandbox.Namespace, createdSandbox.Name, err))
	}

	storeCacheInfo := buildSandboxInfo(createdSandbox, podIP, sandboxEntry)
	if sandboxClaim != nil {
		storeCacheInfo.Name = sandboxClaim.Name
		storeCacheInfo.SandboxNamespace = sandboxClaim.Namespace
		storeCacheInfo.ExpiresAt = placeholder.ExpiresAt
		storeCacheInfo.CreatedAt = placeholder.CreatedAt
	}

	if postReady != nil {
		if err := postReady(ctx, podIP, storeCacheInfo); err != nil {
			return nil, err
		}
	}

	if err := s.markSandboxAsReady(ctx, storeCacheInfo); err != nil {
		return nil, err
	}

	if !storeCacheInfo.ExpiresAt.After(time.Now()) {
		return nil, errSandboxCreationTimeout
	}

	needRollbackSandbox = false
	klog.V(2).Infof("init sandbox %s/%s successfully, kind: %s, sessionID: %s", createdSandbox.Namespace,
		createdSandbox.Name, createdSandbox.Kind, sandboxEntry.SessionID)
	return storeCacheInfo, nil
}

func (s *Server) markSandboxAsReady(ctx context.Context, storeCacheInfo *types.SandboxInfo) error {
	if err := s.storeClient.UpdateSandbox(ctx, storeCacheInfo); err != nil {
		if isContextError(err) {
			return err
		}
		return api.NewInternalError(fmt.Errorf("update store cache failed: %w", err))
	}
	// Start the idle timeout countdown now that the sandbox is ready.
	// If workload-manager crashes before this runs, hard expiry (session:expiry)
	// still bounds cleanup of the orphaned sandbox.
	if err := s.storeClient.UpdateSessionLastActivity(ctx, storeCacheInfo.SessionID, time.Now()); err != nil {
		if isContextError(err) {
			return err
		}
		return api.NewInternalError(fmt.Errorf("initialize sandbox idle expiry failed: %w", err))
	}
	return nil
}

// rollbackSandboxCreation deletes the sandbox (or sandbox claim) and its store
// placeholder when creation fails. It runs in a fresh context so that a
// canceled request context does not prevent cleanup. If Kubernetes deletion
// fails, keep the session so GC can retry when it expires.
func (s *Server) rollbackSandboxCreation(dynamicClient dynamic.Interface, sandbox *sandboxv1beta1.Sandbox, sandboxClaim *extensionsv1beta1.SandboxClaim, sessionID string) {
	ctxTimeout, cancel := context.WithTimeout(context.Background(), storeCleanupTimeout)
	defer cancel()
	if sandboxClaim != nil {
		if err := deleteSandboxClaim(ctxTimeout, dynamicClient, sandboxClaim.Namespace, sandboxClaim.Name); err != nil {
			klog.Infof("sandbox claim %s/%s rollback failed: %v", sandboxClaim.Namespace, sandboxClaim.Name, err)
			return
		}
		klog.Infof("sandbox claim %s/%s rollback succeeded", sandboxClaim.Namespace, sandboxClaim.Name)
	} else {
		if err := deleteSandbox(ctxTimeout, dynamicClient, sandbox.Namespace, sandbox.Name); err != nil {
			klog.Infof("sandbox %s/%s rollback failed: %v", sandbox.Namespace, sandbox.Name, err)
			return
		}
		klog.Infof("sandbox %s/%s rollback succeeded", sandbox.Namespace, sandbox.Name)
	}
	if delErr := s.storeClient.DeleteSandboxBySessionID(ctxTimeout, sessionID); delErr != nil {
		klog.Infof("sandbox %s/%s store placeholder cleanup failed: %v", sandbox.Namespace, sandbox.Name, delErr)
	}
}

func authorizeSessionAccess(c *gin.Context, sandbox *types.SandboxInfo, callerOwnerID string) bool {
	if sandbox == nil {
		return false
	}
	if callerOwnerID != "" && sandbox.OwnerID != callerOwnerID {
		respondError(c, http.StatusForbidden, "forbidden: sandbox does not belong to caller")
		return false
	}
	if sandbox.OwnerID != "" && callerOwnerID == "" {
		respondError(c, http.StatusForbidden, "forbidden: caller identity required")
		return false
	}
	if ns := c.Query("namespace"); ns != "" && sandbox.SandboxNamespace != ns {
		respondError(c, http.StatusForbidden, "forbidden: sandbox namespace mismatch")
		return false
	}
	return true
}

func sandboxOwnerID(c *gin.Context) (string, bool) {
	ownerID, statusCode, errMsg := resolveSandboxOwnerID(c.Request)
	if statusCode != 0 {
		respondError(c, statusCode, errMsg)
		return "", false
	}
	return ownerID, true
}

func (s *Server) handleUpdateCodeInterpreterSessionTTL(c *gin.Context) {
	ownerID, ok := sandboxOwnerID(c)
	if !ok {
		return
	}
	if ownerID == "" {
		respondError(c, http.StatusUnauthorized, "verified owner identity is required")
		return
	}

	sandbox, req := s.loadTTLUpdate(c)
	if sandbox == nil {
		return
	}
	if sandbox.WorkloadKind != types.CodeInterpreterKind || sandbox.IsE2B() {
		respondError(c, http.StatusNotFound, fmt.Sprintf("Session ID %s not found", c.Param("sessionId")))
		return
	}
	s.updateSandboxTTL(c, sandbox, ownerID, req)
}

func (s *Server) handleUpdateSandboxTTL(c *gin.Context) {
	ownerID, ok := sandboxOwnerID(c)
	if !ok {
		return
	}
	sandbox, req := s.loadTTLUpdate(c)
	if sandbox == nil {
		return
	}
	s.updateSandboxTTL(c, sandbox, ownerID, req)
}

func (s *Server) loadTTLUpdate(c *gin.Context) (*types.SandboxInfo, *types.UpdateSandboxTTLRequest) {
	var req types.UpdateSandboxTTLRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "Invalid request body")
		return nil, nil
	}
	if err := req.Validate(); err != nil {
		respondError(c, http.StatusBadRequest, err.Error())
		return nil, nil
	}

	sessionID := c.Param("sessionId")
	sandbox, err := s.storeClient.GetSandboxBySessionID(c.Request.Context(), sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			respondError(c, http.StatusNotFound, fmt.Sprintf("Session ID %s not found", sessionID))
			return nil, nil
		}
		klog.Errorf("get sandbox from store by sessionID %s failed: %v", sessionID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return nil, nil
	}

	return sandbox, &req
}

func (s *Server) updateSandboxTTL(c *gin.Context, sandbox *types.SandboxInfo, ownerID string, req *types.UpdateSandboxTTLRequest) {
	sessionID := c.Param("sessionId")
	if !authorizeSessionAccess(c, sandbox, ownerID) {
		return
	}
	now := time.Now()
	if !sandbox.ExpiresAt.After(now) {
		respondError(c, http.StatusNotFound, fmt.Sprintf("Session ID %s has expired", sessionID))
		return
	}
	if sandbox.Status != types.SandboxStatusReady {
		respondError(c, http.StatusConflict, fmt.Sprintf("Session ID %s is not ready", sessionID))
		return
	}

	newExpiresAt := now.Add(req.RequestedTTL())
	maxExpiresAt := sandbox.MaxExpiresAt
	if maxExpiresAt.IsZero() {
		// Pre-upgrade sessions lack a stored hard cap; do not extend beyond their current expiry.
		maxExpiresAt = sandbox.ExpiresAt
	}
	if newExpiresAt.After(maxExpiresAt) {
		newExpiresAt = maxExpiresAt
	}

	updated, err := s.storeClient.UpdateSandboxExpiry(c.Request.Context(), sessionID, newExpiresAt, req.Mode == "extend")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			respondError(c, http.StatusNotFound, fmt.Sprintf("Session ID %s not found", sessionID))
			return
		}
		klog.Errorf("update sandbox expiry for sessionID %s failed: %v", sessionID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	respondJSON(c, http.StatusOK, types.UpdateSandboxTTLResponse{
		SessionID: updated.SessionID,
		ExpiresAt: updated.ExpiresAt,
	})
}

// handleDeleteAgentRuntimeSession deletes an AgentRuntime session.
func (s *Server) handleDeleteAgentRuntimeSession(c *gin.Context) {
	s.handleDeleteSandboxByKind(c, types.AgentRuntimeKind)
}

// handleDeleteCodeInterpreterSession deletes a CodeInterpreter session.
func (s *Server) handleDeleteCodeInterpreterSession(c *gin.Context) {
	s.handleDeleteSandboxByKind(c, types.CodeInterpreterKind)
}

// handleDeleteSandbox handles sandbox deletion requests.
func (s *Server) handleDeleteSandbox(c *gin.Context) {
	s.handleDeleteSandboxByKind(c, "")
}

func (s *Server) handleDeleteSandboxByKind(c *gin.Context, expectedKind string) {
	sessionID := c.Param("sessionId")
	ownerID, statusCode, errMsg := resolveSandboxOwnerID(c.Request)
	if statusCode != 0 {
		respondError(c, statusCode, errMsg)
		return
	}

	// Query sandbox from store
	sandbox, err := s.storeClient.GetSandboxBySessionID(c.Request.Context(), sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			respondError(c, http.StatusNotFound, fmt.Sprintf("Session ID %s not found, maybe already deleted", sessionID))
			return
		}
		klog.Errorf("get sandbox from store by sessionID %s failed: %v", sessionID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	if expectedKind != "" && (sandbox.IsE2B() || (sandbox.WorkloadKind != "" && sandbox.WorkloadKind != expectedKind)) {
		respondError(c, http.StatusNotFound, fmt.Sprintf("Session ID %s not found", sessionID))
		return
	}
	if expectedKind == types.AgentRuntimeKind && sandbox.Kind == types.SandboxClaimsKind {
		respondError(c, http.StatusNotFound, fmt.Sprintf("Session ID %s not found", sessionID))
		return
	}

	if !authorizeSessionAccess(c, sandbox, ownerID) {
		return
	}

	dynamicClient, ok := s.resolveDynamicClient(c)
	if !ok {
		return
	}

	if err := deleteSandboxResource(c.Request.Context(), dynamicClient, sandbox); err != nil {
		klog.Errorf("failed to delete %s %s/%s: %v", sandbox.Kind, sandbox.SandboxNamespace, sandbox.Name, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	// Use a detached context for the store delete so a client disconnect
	// after K8s deletion doesn't orphan the store entry.
	deleteCtx, cancel := context.WithTimeout(context.Background(), storeCleanupTimeout)
	defer cancel()

	// Delete sandbox from store
	err = s.storeClient.DeleteSandboxBySessionID(deleteCtx, sessionID)
	if err != nil {
		klog.Errorf("delete %s %s/%s from store by sessionID %s failed: %v", sandbox.Kind, sandbox.SandboxNamespace, sandbox.Name, sessionID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	klog.Infof("delete %s %s/%s successfully, sessionID: %v ", sandbox.Kind, sandbox.SandboxNamespace, sandbox.Name, sandbox.SessionID)
	respondJSON(c, http.StatusOK, map[string]string{
		"message": "Sandbox deleted successfully",
	})
}

func deleteSandboxResource(ctx context.Context, dynamicClient dynamic.Interface, sandbox *types.SandboxInfo) error {
	if sandbox.Kind == types.SandboxClaimsKind {
		return deleteSandboxClaim(ctx, dynamicClient, sandbox.SandboxNamespace, sandbox.Name)
	}
	return deleteSandbox(ctx, dynamicClient, sandbox.SandboxNamespace, sandbox.Name)
}
