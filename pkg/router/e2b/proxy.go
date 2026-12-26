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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/agentcube/pkg/store"
)

const (
	envdPort              = 49983
	activityUpdateTimeout = 5 * time.Second
)

// WithDataPlane dispatches sandbox hosts before Gin can match or redirect their paths.
func (h *Handler) WithDataPlane(next http.Handler, transport http.RoundTripper) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		port, id, ok := parseDataPlaneHost(r.Host)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if port == envdPort && internalEnvdPath(r.URL.Path) {
			proxyError(w, http.StatusForbidden, "forbidden envd path")
			return
		}
		h.proxySandbox(w, r, transport, id, port)
	})
}

// Sandbox hosts are <port>-<session UUID>.<domain>[:<router port>].
func parseDataPlaneHost(host string) (uint16, string, bool) {
	label, domain, ok := strings.Cut(host, ".")
	if !ok || domain == "" {
		return 0, "", false
	}
	rawPort, id, ok := strings.Cut(label, "-")
	if !ok || len(id) != 36 || uuid.Validate(id) != nil {
		return 0, "", false
	}
	port, err := strconv.ParseUint(rawPort, 10, 16)
	if err != nil || port == 0 {
		return 0, "", false
	}
	return uint16(port), strings.ToLower(id), true
}

func internalEnvdPath(p string) bool {
	switch path.Clean(p) {
	case "/init", "/freeze", "/unfreeze", "/fsfreeze", "/fsthaw", "/collapse", "/memory/reclaim":
		return true
	}
	return false
}

func (h *Handler) proxySandbox(w http.ResponseWriter, r *http.Request, transport http.RoundTripper, id string, port uint16) {
	ctx := r.Context()
	sb, err := h.storeClient.GetSandboxBySessionID(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		klog.Errorf("E2B data-plane lookup %s failed: %v", id, err)
		proxyError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	now := time.Now()
	// Only sessions initialized by WorkloadManager for envd may expose arbitrary Pod ports.
	if err != nil || sb == nil || !sb.IsActive(now) || sb.EnvdAccessToken == "" || len(sb.EntryPoints) == 0 {
		proxyError(w, http.StatusNotFound, "sandbox not found")
		return
	}
	endpoint, err := netip.ParseAddrPort(sb.EntryPoints[0].Endpoint)
	if err != nil {
		proxyError(w, http.StatusBadGateway, "invalid sandbox endpoint")
		return
	}
	if err := h.storeClient.UpdateSessionLastActivity(ctx, id, now); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			proxyError(w, http.StatusNotFound, "sandbox not found")
			return
		}
		klog.V(2).Infof("E2B activity refresh for %s failed: %v", id, err)
	}

	target := netip.AddrPortFrom(endpoint.Addr(), port).String()
	proxy := httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = target
			pr.Out.Host = target
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			klog.V(2).Infof("E2B proxy for %s failed: %v", id, err)
			proxyError(w, http.StatusBadGateway, "bad gateway")
		},
	}
	// Deferred because ReverseProxy panics with http.ErrAbortHandler when the client closes a
	// stream, and the request context is already canceled by then.
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), activityUpdateTimeout)
		defer cancel()
		if err := h.storeClient.UpdateSessionLastActivity(ctx, id, time.Now()); err != nil {
			klog.V(2).Infof("E2B activity refresh after proxying %s failed: %v", id, err)
		}
	}()
	proxy.ServeHTTP(w, r)
}

func proxyError(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(ErrorResponse{Code: code, Message: message})
}
