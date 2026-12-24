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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/version"
)

const (
	defaultEnvdPort        uint32 = 49983
	envdInitTimeout               = 15 * time.Second
	envdInitRetryDelay            = 300 * time.Millisecond
	envdInitRequestTimeout        = 5 * time.Second
	envdAccessTokenBytes          = 32
)

type envdInitRequest struct {
	EnvVars     map[string]string `json:"envVars,omitempty"`
	AccessToken string            `json:"accessToken,omitempty"`
	Timestamp   string            `json:"timestamp"`
}

type envdClient struct {
	httpClient *http.Client
	port       uint32
	timeout    time.Duration
	retryDelay time.Duration
}

func newEnvdClient() *envdClient {
	return &envdClient{
		httpClient: &http.Client{
			// Send credentials directly to the pod, ignoring HTTP_PROXY.
			Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
			Timeout:   envdInitRequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		port:       defaultEnvdPort,
		timeout:    envdInitTimeout,
		retryDelay: envdInitRetryDelay,
	}
}

func (c *envdClient) init(ctx context.Context, podIP string, envVars map[string]string, accessToken string) (string, error) {
	port := c.port
	if port == 0 {
		port = defaultEnvdPort
	}
	initURL := fmt.Sprintf("http://%s/init", net.JoinHostPort(podIP, strconv.FormatUint(uint64(port), 10)))

	initCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var lastErr error
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(c.retryDelay)
			select {
			case <-initCtx.Done():
				timer.Stop()
				if ctxErr := ctx.Err(); ctxErr != nil {
					return "", ctxErr
				}
				return "", envdInitTimeoutError(lastErr)
			case <-timer.C:
			}
		}

		version, retryable, err := c.postInit(initCtx, initURL, envVars, accessToken)
		if err == nil {
			return version, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		lastErr = err
		if initCtx.Err() != nil {
			return "", envdInitTimeoutError(lastErr)
		}
		if !retryable {
			return "", lastErr
		}
	}
}

func envdInitTimeoutError(lastErr error) error {
	if lastErr == nil {
		return fmt.Errorf("envd /init timed out")
	}
	// Format without %w so an internal init deadline is not misclassified as caller cancellation.
	return fmt.Errorf("envd /init timed out: %v", lastErr)
}

func (c *envdClient) postInit(ctx context.Context, initURL string, envVars map[string]string, accessToken string) (string, bool, error) {
	payload := envdInitRequest{
		EnvVars:     envVars,
		AccessToken: accessToken,
		Timestamp:   time.Now().UTC().Format(time.RFC3339Nano),
	}
	// #nosec G117 -- intentionally forwards per-sandbox envd accessToken to Pod /init.
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", false, fmt.Errorf("marshal envd init request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, initURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", false, fmt.Errorf("create envd init request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", true, fmt.Errorf("envd /init request failed: %w", err)
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		reported := strings.TrimSpace(resp.Header.Get("X-Envd-Version"))
		if _, err := version.ParseSemantic(reported); err != nil {
			return "", false, fmt.Errorf("envd /init returned a missing or invalid X-Envd-Version header")
		}
		return reported, false, nil
	}

	retryable := resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests
	return "", retryable, fmt.Errorf("envd /init returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
}

func generateEnvdAccessToken() (string, error) {
	buf := make([]byte, envdAccessTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate envd access token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
