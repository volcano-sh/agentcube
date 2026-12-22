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
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

const (
	// defaultClientID is a placeholder for the deprecated ClientID field.
	// E2B SDK still checks this field; empty value causes SDK error.
	defaultClientID     = "agentcube-client"
	sandboxStateRunning = "running"
)

// ErrorResponse matches the E2B OpenAPI Error schema.
type ErrorResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// SandboxDetail matches the E2B OpenAPI SandboxDetail schema.
type SandboxDetail struct {
	TemplateID             string     `json:"templateID"`
	SandboxID              string     `json:"sandboxID"`
	ClientID               string     `json:"clientID"`
	StartedAt              time.Time  `json:"startedAt"`
	EndAt                  time.Time  `json:"endAt"`
	CPUCount               int        `json:"cpuCount"`
	MemoryMB               int        `json:"memoryMB"`
	DiskSizeMB             int        `json:"diskSizeMB"`
	State                  string     `json:"state"`
	EnvdVersion            string     `json:"envdVersion"`
	EnvdAccessToken        string     `json:"envdAccessToken,omitempty"`
	PausedRetentionSeconds *int       `json:"pausedRetentionSeconds"`
	ExpiresAt              *time.Time `json:"expiresAt"`

	Metadata map[string]string `json:"metadata,omitempty"`
}

// SandboxDeleter deletes a sandbox in WorkloadManager and returns its HTTP status code.
type SandboxDeleter interface {
	DeleteSandbox(ctx context.Context, sandboxID string) (int, error)
}

// Handler serves the E2B control-plane HTTP API.
type Handler struct {
	storeClient store.Store
	deleter     SandboxDeleter
}

// NewHandler creates a new E2B control-plane handler.
func NewHandler(storeClient store.Store, deleter SandboxDeleter) *Handler {
	return &Handler{
		storeClient: storeClient,
		deleter:     deleter,
	}
}

// RegisterRoutes attaches E2B control-plane routes onto the Router Gin engine.
func (h *Handler) RegisterRoutes(engine *gin.Engine) {
	engine.GET("/health", h.handleHealth)

	sandboxes := engine.Group("/sandboxes")
	sandboxes.Use(gin.Logger(), gin.Recovery())
	sandboxes.GET("/:sandboxID", h.handleGetSandbox)
	sandboxes.DELETE("/:sandboxID", h.handleDeleteSandbox)
}

func (h *Handler) handleDeleteSandbox(c *gin.Context) {
	status, err := h.deleter.DeleteSandbox(c.Request.Context(), c.Param("sandboxID"))
	if err != nil {
		klog.Errorf("E2B delete sandbox %s failed: %v", c.Param("sandboxID"), err)
		respondError(c, http.StatusBadGateway, "workload manager unavailable")
		return
	}
	switch status {
	case http.StatusOK, http.StatusNoContent:
		c.Status(http.StatusNoContent)
	case http.StatusNotFound:
		respondError(c, http.StatusNotFound, "sandbox not found")
	default:
		respondError(c, status, http.StatusText(status))
	}
}

func (h *Handler) handleHealth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *Handler) handleGetSandbox(c *gin.Context) {
	sandboxID := c.Param("sandboxID")
	sb, err := h.storeClient.GetSandboxBySessionID(c.Request.Context(), sandboxID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			respondError(c, http.StatusNotFound, "sandbox not found")
			return
		}
		klog.Errorf("E2B get sandbox %s failed: %v", sandboxID, err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}

	if sb == nil || !sb.IsActive(time.Now()) {
		respondError(c, http.StatusNotFound, "sandbox not found")
		return
	}

	c.JSON(http.StatusOK, toSandboxDetail(sb))
}

func toSandboxDetail(sb *types.SandboxInfo) SandboxDetail {
	return SandboxDetail{
		TemplateID:      sb.TemplateID,
		Metadata:        sb.Metadata,
		SandboxID:       sb.SessionID,
		ClientID:        defaultClientID,
		StartedAt:       sb.CreatedAt.UTC(),
		EndAt:           sb.ExpiresAt.UTC(),
		State:           sandboxStateRunning,
		EnvdVersion:     sb.EnvdVersion,
		EnvdAccessToken: sb.EnvdAccessToken,
	}
}

func respondError(c *gin.Context, code int, message string) {
	c.JSON(code, ErrorResponse{Code: code, Message: message})
}
