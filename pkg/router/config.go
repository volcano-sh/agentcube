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
	"time"

	"github.com/volcano-sh/agentcube/pkg/mtls"
)

// LastActivityAnnotationKey is the annotation key for tracking last activity
const LastActivityAnnotationKey = "agentcube.volcano.sh/last-activity"

// Config contains configuration parameters for Router apiserver
type Config struct {
	// Port is the port the API server listens on
	Port string

	// Debug enables debug mode
	Debug bool

	// EnableTLS enables HTTPS
	EnableTLS bool

	// TLSCert is the path to the TLS certificate file
	TLSCert string

	// TLSKey is the path to the TLS private key file
	TLSKey string

	// MaxConcurrentRequests limits the number of concurrent requests (0 = unlimited)
	MaxConcurrentRequests int

	// InitialConnectRetryCount is the number of times to retry connecting to a
	// sandbox that is not yet accepting connections, after the first attempt.
	// With 0 there is nothing to retry, so no preflight dial is made and the
	// proxy's own connect is the single attempt.
	InitialConnectRetryCount int

	// InitialConnectRetryInterval is the delay between preflight retries.
	InitialConnectRetryInterval time.Duration

	// MTLSConfig holds the mTLS certificate paths (cert, key, CA bundle).
	// When all paths are present, mutual TLS is used for
	// Router-to-WorkloadManager connections.
	MTLSConfig mtls.Config

	// JWTIssuerURL is the OIDC provider issuer URL.
	JWTIssuerURL string

	// JWTAudience is the expected audience claim in the JWT.
	JWTAudience string

	// JWTRoleClaim is the dot-separated JSON path to the roles array in the JWT
	JWTRoleClaim string

	// JWTRequiredRole is the role required to access the API.
	JWTRequiredRole string
}
