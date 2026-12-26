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

	"github.com/gin-gonic/gin"
)

// Register only known E2B operations so unknown paths still return 404.
// Checked against the Python and JS SDKs at e2b-dev/E2B@3b5bddd7d9c4.
func registerUnsupportedRoutes(api *gin.RouterGroup) {
	const (
		templatePath      = "/templates/:templateID"
		secretPath        = "/secrets/:secretID"
		volumeContentPath = "/volumecontent/:volumeID/path"
	)

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/sandboxes"},
		{http.MethodPost, "/sandboxes"},
		{http.MethodGet, "/sandboxes/metrics"},
		{http.MethodPost, "/sandboxes/:sandboxID/connect"},
		{http.MethodPost, "/sandboxes/:sandboxID/fork"},
		{http.MethodGet, "/sandboxes/:sandboxID/logs"},
		{http.MethodGet, "/sandboxes/:sandboxID/metrics"},
		{http.MethodPut, "/sandboxes/:sandboxID/network"},
		{http.MethodPost, "/sandboxes/:sandboxID/pause"},
		{http.MethodPut, "/sandboxes/:sandboxID/paused-retention"},
		{http.MethodPost, "/sandboxes/:sandboxID/refreshes"},
		{http.MethodPost, "/sandboxes/:sandboxID/resume"},
		{http.MethodPost, "/sandboxes/:sandboxID/snapshots"},
		{http.MethodGet, "/snapshots"},
		{http.MethodGet, "/unstable/sandboxes/:sandboxID/record"},
		{http.MethodGet, "/v2/sandboxes/:sandboxID/logs"},

		{http.MethodGet, "/default-templates"},
		{http.MethodGet, "/templates"},
		{http.MethodGet, "/templates/aliases/:alias"},
		{http.MethodDelete, "/templates/tags"},
		{http.MethodPost, "/templates/tags"},
		{http.MethodDelete, templatePath},
		{http.MethodGet, templatePath},
		{http.MethodPatch, templatePath},
		{http.MethodGet, "/templates/:templateID/builds"},
		{http.MethodGet, "/templates/:templateID/builds/:buildID/logs"},
		{http.MethodGet, "/templates/:templateID/builds/:buildID/status"},
		{http.MethodGet, "/templates/:templateID/files/:hash"},
		{http.MethodGet, "/templates/:templateID/tags"},
		{http.MethodGet, "/templates/:templateID/tags/count"},
		{http.MethodGet, "/templates/:templateID/tags/exists"},
		{http.MethodGet, "/templates/:templateID/tags/groups"},
		{http.MethodGet, "/templates/:templateID/tags/:tag/assignments"},
		{http.MethodGet, "/v2/templates"},
		{http.MethodGet, "/v2/templates/:templateID"},
		{http.MethodPatch, "/v2/templates/:templateID"},
		{http.MethodPost, "/v2/templates/:templateID/builds/:buildID"},
		{http.MethodPost, "/v3/templates"},

		{http.MethodGet, "/secrets"},
		{http.MethodPost, "/secrets"},
		{http.MethodDelete, secretPath},
		{http.MethodGet, secretPath},
		{http.MethodPost, secretPath},

		{http.MethodGet, "/volumes"},
		{http.MethodPost, "/volumes"},
		{http.MethodDelete, "/volumes/:volumeID"},
		{http.MethodGet, "/volumes/:volumeID"},

		{http.MethodGet, "/volumecontent/:volumeID/dir"},
		{http.MethodPost, "/volumecontent/:volumeID/dir"},
		{http.MethodGet, "/volumecontent/:volumeID/file"},
		{http.MethodPut, "/volumecontent/:volumeID/file"},
		{http.MethodDelete, volumeContentPath},
		{http.MethodGet, volumeContentPath},
		{http.MethodPatch, volumeContentPath},
	} {
		api.Handle(route.method, route.path, notImplemented)
	}
}

func notImplemented(c *gin.Context) {
	respondError(c, http.StatusNotImplemented, c.Request.Method+" "+c.FullPath()+" is not supported")
}
