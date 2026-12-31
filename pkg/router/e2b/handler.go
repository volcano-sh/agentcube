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
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

const (
	// defaultClientID is a placeholder for the deprecated ClientID field.
	// E2B SDK still checks this field; empty value causes SDK error.
	defaultClientID              = "agentcube-client"
	sandboxStateRunning          = "running"
	defaultConnectTimeoutSeconds = 300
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

// WorkloadManager handles sandbox mutations and returns their HTTP status codes.
type WorkloadManager interface {
	CreateE2BSandbox(ctx context.Context, req types.CreateE2BSandboxRequest) (*types.CreateE2BSandboxResponse, int, error)
	DeleteSandbox(ctx context.Context, sandboxID string) (int, error)
	UpdateSandboxTTL(ctx context.Context, sandboxID string, req types.UpdateSandboxTTLRequest) (int, error)
}

// Handler serves the E2B control-plane HTTP API.
type Handler struct {
	storeClient store.Store
	wmClient    WorkloadManager
}

// NewHandler creates a new E2B control-plane handler.
func NewHandler(storeClient store.Store, wmClient WorkloadManager) *Handler {
	return &Handler{
		storeClient: storeClient,
		wmClient:    wmClient,
	}
}

// RegisterRoutes attaches E2B control-plane routes onto the Router Gin engine.
func (h *Handler) RegisterRoutes(engine *gin.Engine) {
	engine.GET("/health", h.handleHealth)

	api := engine.Group("", gin.Logger(), gin.Recovery())
	api.GET("/v2/sandboxes", h.handleListSandboxes)
	api.POST("/v2/sandboxes", h.handleCreateSandbox)
	api.GET("/sandboxes/:sandboxID", h.respondSandboxDetail)
	api.DELETE("/sandboxes/:sandboxID", h.handleDeleteSandbox)
	api.POST("/sandboxes/:sandboxID/timeout", h.handleSetTimeout)
	api.POST("/v2/sandboxes/:sandboxID/connect", h.handleConnect)
	registerUnsupportedRoutes(api)
}

func (h *Handler) handleSetTimeout(c *gin.Context) {
	req := bindTTL(c, types.UpdateSandboxTTLRequest{Mode: "set"})
	if req == nil {
		return
	}
	sb := h.activeSandbox(c)
	if sb == nil {
		return
	}
	status, err := h.wmClient.UpdateSandboxTTL(c.Request.Context(), sb.SessionID, *req)
	if checkWMResponse(c, status, err) {
		c.Status(http.StatusNoContent)
	}
}

func (h *Handler) handleConnect(c *gin.Context) {
	req := bindTTL(c, types.UpdateSandboxTTLRequest{Mode: "extend", TTL: ptr.To[int64](defaultConnectTimeoutSeconds)})
	if req == nil {
		return
	}
	sb := h.activeSandbox(c)
	if sb == nil {
		return
	}

	ctx := c.Request.Context()
	status, err := h.wmClient.UpdateSandboxTTL(ctx, sb.SessionID, *req)
	if !checkWMResponse(c, status, err) {
		return
	}
	if err := h.storeClient.UpdateSessionLastActivity(ctx, sb.SessionID, time.Now()); err != nil {
		respondStoreError(c, sb.SessionID, err)
		return
	}
	h.respondSandboxDetail(c)
}

func bindTTL(c *gin.Context, req types.UpdateSandboxTTLRequest) *types.UpdateSandboxTTLRequest {
	var body struct {
		Timeout *int64 `json:"timeout"`
	}
	if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
		respondError(c, http.StatusBadRequest, "invalid request body")
		return nil
	}
	if body.Timeout != nil {
		req.TTL = body.Timeout
	}
	if err := req.Validate(); err != nil {
		respondError(c, http.StatusBadRequest, "invalid timeout")
		return nil
	}
	return &req
}

func (h *Handler) handleDeleteSandbox(c *gin.Context) {
	sb := h.e2bSandbox(c)
	if sb == nil {
		return
	}
	status, err := h.wmClient.DeleteSandbox(c.Request.Context(), sb.SessionID)
	if checkWMResponse(c, status, err) {
		c.Status(http.StatusNoContent)
	}
}

func checkWMResponse(c *gin.Context, status int, err error) bool {
	if err != nil {
		klog.Errorf("E2B %s %s failed: %v", c.Request.Method, c.Request.URL.Path, err)
		respondError(c, http.StatusBadGateway, "workload manager unavailable")
		return false
	}
	switch status {
	case http.StatusOK, http.StatusNoContent:
		return true
	case http.StatusNotFound:
		respondError(c, http.StatusNotFound, "sandbox not found")
	default:
		respondError(c, status, http.StatusText(status))
	}
	return false
}

func (h *Handler) handleHealth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *Handler) respondSandboxDetail(c *gin.Context) {
	if sb := h.activeSandbox(c); sb != nil {
		c.JSON(http.StatusOK, toSandboxDetail(sb))
	}
}

func (h *Handler) e2bSandbox(c *gin.Context) *types.SandboxInfo {
	sandboxID := c.Param("sandboxID")
	sb, err := h.storeClient.GetSandboxBySessionID(c.Request.Context(), sandboxID)
	if err != nil {
		respondStoreError(c, sandboxID, err)
		return nil
	}
	if !sb.IsE2B() {
		respondError(c, http.StatusNotFound, "sandbox not found")
		return nil
	}
	return sb
}

func (h *Handler) activeSandbox(c *gin.Context) *types.SandboxInfo {
	sb := h.e2bSandbox(c)
	if sb == nil {
		return nil
	}
	if !sb.IsActive(time.Now()) {
		respondError(c, http.StatusNotFound, "sandbox not found")
		return nil
	}
	return sb
}

func respondStoreError(c *gin.Context, id string, err error) {
	if errors.Is(err, store.ErrNotFound) {
		respondError(c, http.StatusNotFound, "sandbox not found")
		return
	}
	klog.Errorf("E2B %s %s: store error for sandbox %s: %v", c.Request.Method, c.Request.URL.Path, id, err)
	respondError(c, http.StatusInternalServerError, "internal server error")
}

func toSandboxDetail(sb *types.SandboxInfo) SandboxDetail {
	detail := toListedSandbox(sb)
	detail.EnvdAccessToken = sb.EnvdAccessToken
	return detail
}

// Only the detail endpoint includes the sandbox access token.
func toListedSandbox(sb *types.SandboxInfo) SandboxDetail {
	return SandboxDetail{
		TemplateID:  sb.TemplateID,
		Metadata:    sb.Metadata,
		SandboxID:   sb.SessionID,
		ClientID:    defaultClientID,
		StartedAt:   sb.CreatedAt.UTC(),
		EndAt:       sb.ExpiresAt.UTC(),
		State:       sandboxStateRunning,
		EnvdVersion: sb.EnvdVersion,
	}
}

func respondError(c *gin.Context, code int, message string) {
	c.JSON(code, ErrorResponse{Code: code, Message: message})
}
