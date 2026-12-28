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
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/net/http/httpguts"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/agentcube/pkg/api"
	"github.com/volcano-sh/agentcube/pkg/common/types"
	"github.com/volcano-sh/agentcube/pkg/store"
)

// handleHealthLive handles liveness probe
func (s *Server) handleHealthLive(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status": "alive",
	})
}

// handleHealthReady handles readiness probe
func (s *Server) handleHealthReady(c *gin.Context) {
	if s.sessionManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"status": "not ready",
			"error":  "session manager not available",
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"status": "ready",
	})
}

// sessionIDHeader carries the session ID in invocation requests and responses.
const sessionIDHeader = "x-agentcube-session-id"

// handleInvoke is a private helper function that handles invocation requests for both agents and code interpreters
func (s *Server) handleInvoke(c *gin.Context, namespace, name, path, kind string) {
	klog.V(4).Infof("%s invoke request: namespace=%s, name=%s, path=%s", kind, namespace, name, path)

	// Extract session ID from header
	sessionID := c.GetHeader(sessionIDHeader)

	// Get sandbox info from session manager
	sandbox, err := s.sessionManager.GetSandboxBySession(c.Request.Context(), sessionID, namespace, name, kind)
	if err != nil {
		klog.Errorf("Failed to get or create sandbox info: %v, session id %s", err, sessionID)
		s.handleGetSandboxError(c, err)
		return
	}

	// RLAC: verify the caller owns this sandbox (only for existing sessions)
	if sessionID != "" && !s.checkSandboxOwnership(c, sandbox) {
		return
	}

	// Update session activity in store when receiving request. The store rejects
	// sessions that are missing, not ready, or already expired, so they are not
	// revived while GC may be deleting them. Other store errors are transient and
	// do not block the request.
	if err := s.storeClient.UpdateSessionLastActivity(c.Request.Context(), sandbox.SessionID, time.Now()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			klog.V(2).Infof("Rejecting request for expired or missing session %s", sandbox.SessionID)
			s.handleGetSandboxError(c, api.NewSessionNotFoundError(sandbox.SessionID))
			return
		}
		klog.Warningf("Failed to update sandbox with session-id %s last activity for request: %v", sandbox.SessionID, err)
	}

	// Forward request to sandbox with session ID
	klog.V(2).Infof("Forwarding to sandbox: sessionID=%s namespace=%s name=%s path=%s", sandbox.SessionID, namespace, name, path)
	s.forwardToSandbox(c, sandbox, path)

	if err := s.storeClient.UpdateSessionLastActivity(c.Request.Context(), sandbox.SessionID, time.Now()); err != nil {
		klog.Warningf("Failed to update sandbox with session-id %s last activity for request: %v", sandbox.SessionID, err)
	}
}

// checkSandboxOwnership verifies the caller owns the sandbox or not.
func (s *Server) checkSandboxOwnership(c *gin.Context, sandbox *types.SandboxInfo) bool {
	if s.oidcValidator == nil {
		return true
	}
	claims := extractClaims(c)
	if claims == nil {
		return true
	}

	// Admin role bypasses RLAC ownership checks
	if slices.Contains(claims.Roles, "admin") {
		return true
	}

	// Fail-closed: deny access to sandboxes without an owner record
	if sandbox.OwnerID == "" {
		klog.V(2).Infof("RLAC denied: sandbox %s has no owner record (session: %s, caller: %s)",
			sandbox.Name, sandbox.SessionID, claims.Subject)
		c.JSON(http.StatusForbidden, gin.H{
			"error": "sandbox has no owner record",
			"code":  errorCodeForbidden,
		})
		c.Abort()
		return false
	}
	if sandbox.OwnerID != claims.Subject {
		klog.V(2).Infof("RLAC denied: sandbox %s owned by %s, caller is %s",
			sandbox.Name, sandbox.OwnerID, claims.Subject)
		c.JSON(http.StatusForbidden, gin.H{
			"error": "you do not own this sandbox",
			"code":  errorCodeForbidden,
		})
		c.Abort()
		return false
	}
	return true
}

func (s *Server) handleGetSandboxError(c *gin.Context, err error) {
	// Fallback for other APIStatus errors
	if statusErr, ok := err.(apierrors.APIStatus); ok {
		code := http.StatusInternalServerError
		if statusErr.Status().Code != 0 {
			code = int(statusErr.Status().Code)
		}
		message := statusErr.Status().Message
		if message == "" {
			message = err.Error()
		}
		if code == http.StatusInternalServerError {
			message = "internal server error"
		}
		response := gin.H{"error": message}
		if api.IsSessionNotFound(err) {
			response["code"] = api.SessionNotFoundCode
		}
		c.JSON(code, response)
		return
	}

	// Default internal error
	c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
}

func determineUpstreamURL(sandbox *types.SandboxInfo, path string) (*url.URL, error) {
	// prefer matched entrypoint by path
	var matched types.SandboxEntryPoint
	found := false
	for _, ep := range sandbox.EntryPoints {
		if entryPointPathMatches(path, ep.Path) && (!found || len(ep.Path) > len(matched.Path)) {
			matched = ep
			found = true
		}
	}
	if found {
		return buildURL(matched.Protocol, matched.Endpoint)
	}
	// fallback to first entrypoint
	if len(sandbox.EntryPoints) == 0 {
		return nil, fmt.Errorf("no entry point found for sandbox")
	}
	ep := sandbox.EntryPoints[0]
	return buildURL(ep.Protocol, ep.Endpoint)
}

func entryPointPathMatches(path, prefix string) bool {
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" {
		return true
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func buildURL(protocol, endpoint string) (*url.URL, error) {
	if protocol != "" && !strings.Contains(endpoint, "://") {
		endpoint = (strings.ToLower(protocol) + "://" + endpoint)
	}
	parsedURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream endpoint %q: %w", endpoint, err)
	}
	if parsedURL.Host == "" {
		return nil, fmt.Errorf("invalid upstream endpoint %q: missing host", endpoint)
	}
	return parsedURL, nil
}

func connectionRefusedRetryable(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "connection refused")
}

func preflightTargetAddress(targetURL *url.URL) string {
	if targetURL == nil {
		return ""
	}
	if targetURL.Host == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(targetURL.Host); err == nil {
		return targetURL.Host
	}
	switch strings.ToLower(targetURL.Scheme) {
	case "https":
		return net.JoinHostPort(targetURL.Host, "443")
	default:
		return net.JoinHostPort(targetURL.Host, "80")
	}
}

func (s *Server) waitForUpstreamReachable(ctx context.Context, targetURL *url.URL) error {
	address := preflightTargetAddress(targetURL)
	if address == "" {
		return nil
	}

	retryCount := 0
	retryInterval := 200 * time.Millisecond
	if s != nil && s.config != nil {
		retryCount = s.config.InitialConnectRetryCount
		if s.config.InitialConnectRetryInterval > 0 {
			retryInterval = s.config.InitialConnectRetryInterval
		}
	}

	var lastErr error
	for attempt := 0; attempt <= retryCount; attempt++ {
		dialer := &net.Dialer{Timeout: retryInterval}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err == nil {
			if closeErr := conn.Close(); closeErr != nil {
				klog.V(4).Infof("closing preflight connection to %s failed: %v", address, closeErr)
			}
			return nil
		}
		lastErr = err
		if !connectionRefusedRetryable(err) || attempt == retryCount {
			break
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryInterval):
		}
	}

	if lastErr != nil {
		return fmt.Errorf("sandbox preflight connect failed: %w", lastErr)
	}
	return nil
}

func upstreamUnavailableResponse(err error) (int, gin.H) {
	errText := strings.ToLower(err.Error())
	switch {
	case connectionRefusedRetryable(err):
		return http.StatusBadGateway, gin.H{"error": "sandbox unreachable"}
	case strings.Contains(errText, "deadline exceeded") || strings.Contains(errText, "timeout"):
		return http.StatusGatewayTimeout, gin.H{"error": "sandbox timeout"}
	default:
		return http.StatusServiceUnavailable, gin.H{"error": "sandbox unreachable"}
	}
}

func (s *Server) resolveSandboxTarget(c *gin.Context, sandbox *types.SandboxInfo, path string) (*url.URL, bool) {
	targetURL, err := determineUpstreamURL(sandbox, path)
	if err != nil {
		klog.Errorf("Failed to get sandbox access address %s: %v", sandbox.SandboxID, err)
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return nil, false
	}

	if err := s.waitForUpstreamReachable(c.Request.Context(), targetURL); err != nil {
		klog.Errorf("Sandbox preflight failed (session: %s): %v", sandbox.SessionID, err)
		statusCode, response := upstreamUnavailableResponse(err)
		c.JSON(statusCode, response)
		return nil, false
	}

	return targetURL, true
}

func (s *Server) generateSandboxJWT(c *gin.Context, sandbox *types.SandboxInfo) (string, bool) {
	if sandbox.Kind != types.SandboxClaimsKind && sandbox.Kind != types.SandboxKind {
		return "", true
	}
	if s.jwtManager == nil {
		return "", true
	}

	token, err := s.jwtManager.GenerateSandboxToken(sandbox.SessionID, extractClaims(c))
	if err != nil {
		klog.Errorf("Failed to generate JWT token (session: %s): %v", sandbox.SessionID, err)
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": "failed to sign request",
			"code":  "JWT_SIGNING_FAILED",
		})
		return "", false
	}

	return token, true
}

func normalizedProxyPath(path string) string {
	if path != "" && !strings.HasPrefix(path, "/") {
		return "/" + path
	}
	return path
}

func configureProxyRewrite(proxy *httputil.ReverseProxy, c *gin.Context, targetURL *url.URL, path, jwtToken, sessionID string) {
	proxyPath := normalizedProxyPath(path)
	proxy.Rewrite = func(pr *httputil.ProxyRequest) {
		pr.SetURL(targetURL)
		req := pr.Out

		req.URL.Path = proxyPath
		req.URL.RawPath = ""
		// Only preserve the forwarding chain when it can cross this hop.
		if !httpguts.HeaderValuesContainsToken(pr.In.Header.Values("Connection"), "X-Forwarded-For") {
			if prior, ok := pr.In.Header["X-Forwarded-For"]; ok {
				req.Header["X-Forwarded-For"] = prior
			} else if ip := c.ClientIP(); req.Header.Get("X-Real-IP") != "" && ip != c.RemoteIP() {
				req.Header.Set("X-Forwarded-For", ip)
			}
		}
		pr.SetXForwarded()
		if jwtToken != "" {
			req.Header.Set("Authorization", "Bearer "+jwtToken)
		}

		klog.Infof("Forwarding request to: %s%s (session: %s)", targetURL.String(), proxyPath, sessionID)
	}
}

func configureProxyErrorHandler(proxy *httputil.ReverseProxy, c *gin.Context, sessionID string) {
	proxy.ErrorHandler = func(_ http.ResponseWriter, _ *http.Request, err error) {
		klog.Errorf("Proxy error (session: %s): %v", sessionID, err)
		statusCode, response := upstreamUnavailableResponse(err)
		c.JSON(statusCode, response)
	}
}

func configureProxyResponse(proxy *httputil.ReverseProxy, c *gin.Context, sessionID string) {
	proxy.ModifyResponse = func(resp *http.Response) error {
		// ReverseProxy appends the upstream headers to the ones already set on
		// the writer, so drop ours to return the session ID only once.
		c.Writer.Header().Del(sessionIDHeader)
		resp.Header.Set(sessionIDHeader, sessionID)
		return nil
	}
}

// handleAgentInvoke handles agent invocation requests
func (s *Server) handleAgentInvoke(c *gin.Context) {
	namespace := c.Param("namespace")
	name := c.Param("name")
	path := c.Param("path")
	s.handleInvoke(c, namespace, name, path, types.AgentRuntimeKind)
}

// handleCodeInterpreterInvoke handles code interpreter invocation requests
func (s *Server) handleCodeInterpreterInvoke(c *gin.Context) {
	namespace := c.Param("namespace")
	name := c.Param("name")
	path := c.Param("path")
	s.handleInvoke(c, namespace, name, path, types.CodeInterpreterKind)
}

// forwardToSandbox forwards the request to the specified sandbox endpoint
func (s *Server) forwardToSandbox(c *gin.Context, sandbox *types.SandboxInfo, path string) {
	// Return the session ID even if forwarding fails. The sandbox may have been
	// created for this request, and without its ID a retry creates another one.
	c.Header(sessionIDHeader, sandbox.SessionID)

	targetURL, ok := s.resolveSandboxTarget(c, sandbox, path)
	if !ok {
		return
	}

	// Create reverse proxy with reusable transport
	proxy := &httputil.ReverseProxy{Transport: s.httpTransport}

	// Sign the request with a JWT for sandbox authentication
	jwtToken, ok := s.generateSandboxJWT(c, sandbox)
	if !ok {
		return
	}

	configureProxyRewrite(proxy, c, targetURL, path, jwtToken, sandbox.SessionID)
	configureProxyErrorHandler(proxy, c, sandbox.SessionID)
	configureProxyResponse(proxy, c, sandbox.SessionID)

	// Use the proxy to serve the request
	proxy.ServeHTTP(c.Writer, c.Request)
}
