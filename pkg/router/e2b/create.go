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

package e2b

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"k8s.io/utils/ptr"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

const idleTimeoutMetadataKey = "agentcube.io/idle-timeout"

// The CodeInterpreter template sets CPU and memory. The Router ignores
// per-request cpuCount and memoryMB overrides.
type createRequest struct {
	TemplateID string            `json:"templateID"`
	Timeout    *int64            `json:"timeout"`
	EnvVars    map[string]string `json:"envVars"`
	Metadata   map[string]string `json:"metadata"`

	AutoPause                bool           `json:"autoPause"`
	VolumeMounts             []any          `json:"volumeMounts"`
	AllowInternetAccess      *bool          `json:"allow_internet_access"`
	AllowInternetAccessCamel *bool          `json:"allowInternetAccess"`
	Network                  map[string]any `json:"network"`
}

func (h *Handler) handleCreateSandbox(c *gin.Context) {
	var body createRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		respondError(c, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.AutoPause || len(body.VolumeMounts) > 0 {
		respondError(c, http.StatusNotImplemented, "autoPause and volumeMounts are not supported")
		return
	}
	// Never create an unrestricted sandbox when the caller requested network isolation.
	if !ptr.Deref(body.AllowInternetAccess, true) || !ptr.Deref(body.AllowInternetAccessCamel, true) || len(body.Network) > 0 {
		respondError(c, http.StatusNotImplemented, "sandbox network restrictions are not supported")
		return
	}
	if c.GetHeader("Idempotency-Key") != "" {
		respondError(c, http.StatusNotImplemented, "Idempotency-Key is not supported")
		return
	}

	req := types.CreateE2BSandboxRequest{
		TemplateID: body.TemplateID,
		TTL:        body.Timeout,
		EnvVars:    body.EnvVars,
		Metadata:   body.Metadata,
	}
	if raw, ok := body.Metadata[idleTimeoutMetadataKey]; ok {
		seconds, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			respondError(c, http.StatusBadRequest, "invalid "+idleTimeoutMetadataKey)
			return
		}
		req.IdleTimeout = &seconds
	}
	if err := req.Validate(); err != nil {
		respondError(c, http.StatusBadRequest, err.Error())
		return
	}

	sb, status, err := h.wmClient.CreateE2BSandbox(c.Request.Context(), req)
	respondCreateSandbox(c, sb, status, err)
}

func respondCreateSandbox(c *gin.Context, sb *types.CreateE2BSandboxResponse, status int, err error) {
	if err == nil && status == http.StatusNotFound {
		respondError(c, status, "template not found")
		return
	}
	if err != nil || status >= http.StatusBadRequest {
		checkWMResponse(c, status, err)
		return
	}
	if status != http.StatusOK || sb == nil || sb.SessionID == "" || sb.TemplateID == "" || sb.EnvdVersion == "" || sb.EnvdAccessToken == "" {
		respondError(c, http.StatusBadGateway, "invalid workload manager response")
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"sandboxID":       sb.SessionID,
		"templateID":      sb.TemplateID,
		"clientID":        defaultClientID,
		"envdVersion":     sb.EnvdVersion,
		"envdAccessToken": sb.EnvdAccessToken,
	})
}
