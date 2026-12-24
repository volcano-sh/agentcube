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
	"maps"
	"net/http"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/agentcube/pkg/api"
	"github.com/volcano-sh/agentcube/pkg/common/types"
)

const defaultE2BNamespace = "default"

// handleE2BSandboxCreate handles POST /v1/e2b/sandboxes by resolving the
// CodeInterpreter template, provisioning the sandbox, initializing envd on
// port 49983, and persisting the completed session record.
func (s *Server) handleE2BSandboxCreate(c *gin.Context) {
	var req types.CreateE2BSandboxRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		klog.Errorf("parse E2B sandbox create request body failed: %v", err)
		respondError(c, http.StatusBadRequest, "Invalid request body")
		return
	}
	if err := req.Validate(); err != nil {
		klog.Errorf("E2B sandbox create request validation failed: %v", err)
		respondError(c, http.StatusBadRequest, err.Error())
		return
	}

	namespace := req.Namespace
	if namespace == "" {
		namespace = defaultE2BNamespace
	}

	ownerID, statusCode, errMsg := resolveSandboxOwnerID(c.Request)
	if statusCode != 0 {
		respondError(c, statusCode, errMsg)
		return
	}

	sandbox, sandboxClaim, sandboxEntry, err := buildCodeInterpreterSandbox(
		namespace,
		req.TemplateID,
		ownerID,
		req.RequestedTTL(),
		req.RequestedIdleTimeout(),
		defaultEnvdPort,
		s.informers,
	)
	if err != nil {
		klog.Errorf("build E2B sandbox failed %s/%s: %v", namespace, req.TemplateID, err)
		if errors.Is(err, api.ErrCodeInterpreterNotFound) {
			respondError(c, http.StatusNotFound, err.Error())
		} else {
			respondError(c, http.StatusInternalServerError, "internal server error")
		}
		return
	}

	sandboxEntry.TemplateID = req.TemplateID
	if ownerID != "" {
		sandboxEntry.OwnerID = ownerID
	}
	if len(req.Metadata) > 0 {
		sandboxEntry.Metadata = maps.Clone(req.Metadata)
	}

	dynamicClient, ok := s.resolveDynamicClient(c)
	if !ok {
		return
	}

	var resultChan <-chan SandboxStatusUpdate
	if sandboxClaim == nil {
		resultChan = s.sandboxController.WatchSandboxOnce(c.Request.Context(), sandbox.Namespace, sandbox.Name)
		defer s.sandboxController.UnWatchSandbox(sandbox.Namespace, sandbox.Name)
	}

	info, err := s.provisionSandbox(c.Request.Context(), dynamicClient, sandbox, sandboxClaim, sandboxEntry, resultChan, s.envdInitHook(req.EnvVars))
	if err != nil {
		s.respondSandboxCreateError(c, sandbox, err)
		return
	}

	respondJSON(c, http.StatusOK, types.CreateE2BSandboxResponse{
		SessionID:       info.SessionID,
		TemplateID:      info.TemplateID,
		EnvdVersion:     info.EnvdVersion,
		EnvdAccessToken: info.EnvdAccessToken,
		CreatedAt:       info.CreatedAt,
		ExpiresAt:       info.ExpiresAt,
		Metadata:        info.Metadata,
	})
}

func (s *Server) envdInitHook(envVars map[string]string) func(context.Context, string, *types.SandboxInfo) error {
	return func(ctx context.Context, podIP string, info *types.SandboxInfo) error {
		token, err := generateEnvdAccessToken()
		if err != nil {
			return api.NewInternalError(err)
		}
		envdVersion, err := s.envdInit(ctx, podIP, envVars, token)
		if err != nil {
			if isContextError(err) {
				return err
			}
			return api.NewInternalError(fmt.Errorf("envd init failed for sandbox %s/%s: %w", info.SandboxNamespace, info.Name, err))
		}
		info.EnvdVersion = envdVersion
		info.EnvdAccessToken = token
		return nil
	}
}
