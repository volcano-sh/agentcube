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
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

const maxListLimit = 100

type listQuery struct {
	limit        int
	ascending    bool
	running      bool
	template     string
	startedAfter time.Time
	metadata     map[string]string
	cursorTime   time.Time
	cursorID     string
}

func (h *Handler) handleListSandboxes(c *gin.Context) {
	q, err := parseListQuery(c)
	if err != nil {
		respondError(c, http.StatusBadRequest, err.Error())
		return
	}
	page := make([]SandboxDetail, 0, q.limit)
	if !q.running {
		c.JSON(http.StatusOK, page)
		return
	}

	sandboxes, err := h.storeClient.ListAllActiveSandboxes(c.Request.Context(), "default")
	if err != nil {
		klog.Errorf("E2B list sandboxes failed: %v", err)
		respondError(c, http.StatusInternalServerError, "internal server error")
		return
	}
	// Store order is createdAt DESC, sessionID ASC. Ascending reverses both keys.
	if q.ascending {
		slices.Reverse(sandboxes)
	}
	now := time.Now()
	for _, sb := range sandboxes {
		if !sb.IsE2B() || !sb.IsActive(now) || !q.matches(sb) {
			continue
		}
		if len(page) == q.limit {
			c.Header("X-Next-Token", listToken(page[len(page)-1], q.ascending))
			break
		}
		page = append(page, toListedSandbox(sb))
	}
	c.JSON(http.StatusOK, page)
}

func parseListQuery(c *gin.Context) (listQuery, error) {
	q := listQuery{limit: maxListLimit}
	if raw, ok := c.GetQuery("limit"); ok {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > maxListLimit {
			return q, errors.New("limit must be between 1 and 100")
		}
		q.limit = limit
	}
	switch c.DefaultQuery("order", "desc") {
	case "asc":
		q.ascending = true
	case "desc":
	default:
		return q, errors.New("invalid order")
	}
	if err := q.parseFilters(c); err != nil {
		return q, err
	}
	if token, ok := c.GetQuery("nextToken"); ok {
		return q.withCursor(token)
	}
	return q, nil
}

func (q *listQuery) parseFilters(c *gin.Context) error {
	if template, ok := c.GetQuery("template"); ok {
		if strings.TrimSpace(template) == "" {
			return errors.New("invalid template")
		}
		q.template = template
	}
	if raw, ok := c.GetQuery("startedAfter"); ok {
		start, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return errors.New("invalid startedAfter")
		}
		q.startedAfter = start
	}
	states := c.QueryArray("state")
	if len(states) == 0 {
		states = []string{sandboxStateRunning}
	}
	for state := range strings.SplitSeq(strings.Join(states, ","), ",") {
		switch state {
		case sandboxStateRunning:
			q.running = true
		case "paused":
		default:
			return errors.New("invalid state")
		}
	}
	if raw, ok := c.GetQuery("metadata"); ok {
		metadata, err := parseMetadata(raw)
		if err != nil {
			return err
		}
		q.metadata = metadata
	}
	return nil
}

// The SDK escapes individual keys and values before encoding the filter as a query string.
func parseMetadata(raw string) (map[string]string, error) {
	query, err := url.QueryUnescape(raw)
	if err != nil {
		return nil, errors.New("invalid metadata")
	}
	metadata := make(map[string]string)
	for pair := range strings.SplitSeq(query, "&") {
		key, value, ok := strings.Cut(pair, "=")
		k, keyErr := url.QueryUnescape(key)
		v, valueErr := url.QueryUnescape(value)
		if !ok || keyErr != nil || valueErr != nil {
			return nil, errors.New("invalid metadata")
		}
		metadata[k] = v
	}
	return metadata, nil
}

func listToken(last SandboxDetail, ascending bool) string {
	raw := last.StartedAt.Format(time.RFC3339Nano) + "__" + last.SandboxID
	if ascending {
		raw += "__asc"
	}
	return base64.URLEncoding.EncodeToString([]byte(raw))
}

func (q listQuery) withCursor(token string) (listQuery, error) {
	raw, err := base64.URLEncoding.DecodeString(token)
	timestamp, rest, _ := strings.Cut(string(raw), "__")
	id, direction, hasDirection := strings.Cut(rest, "__")
	at, parseErr := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil || parseErr != nil || id == "" || hasDirection != q.ascending || (hasDirection && direction != "asc") {
		return q, errors.New("invalid nextToken")
	}
	q.cursorTime, q.cursorID = at, id
	return q, nil
}

func (q listQuery) matches(sb *types.SandboxInfo) bool {
	if q.template != "" && sb.TemplateID != q.template {
		return false
	}
	// E2B treats startedAfter as an inclusive lower bound.
	if sb.CreatedAt.Before(q.startedAfter) {
		return false
	}
	for key, want := range q.metadata {
		if value, ok := sb.Metadata[key]; !ok || value != want {
			return false
		}
	}
	if q.cursorID == "" {
		return true
	}
	if sb.CreatedAt.Equal(q.cursorTime) {
		if q.ascending {
			return sb.SessionID < q.cursorID
		}
		return sb.SessionID > q.cursorID
	}
	return sb.CreatedAt.After(q.cursorTime) == q.ascending
}
