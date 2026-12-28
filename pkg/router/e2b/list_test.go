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
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

type listStore struct {
	fakeStore
	items []*types.SandboxInfo
	err   error
}

func (s *listStore) ListAllActiveSandboxes(_ context.Context, namespace string) ([]*types.SandboxInfo, error) {
	if namespace != "default" {
		return nil, errors.New("unexpected namespace")
	}
	return slices.Clone(s.items), s.err
}

func requestList(engine http.Handler, query string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v2/sandboxes?"+query, nil))
	return w
}

func TestListSandboxes(t *testing.T) {
	now := time.Now().UTC()
	a := makeE2BSandbox("a", now, now.Add(time.Hour))
	a.Metadata = map[string]string{"project": "a&b", "env": "dev"}
	b := makeE2BSandbox("b", now, now.Add(time.Hour))
	b.Metadata = map[string]string{"project": "a&b"}
	expired := makeE2BSandbox("expired", now, now.Add(-time.Second))
	expired.Metadata = a.Metadata
	native := makeE2BSandbox("native", now, now.Add(time.Hour))
	native.EnvdAccessToken = ""
	native.Metadata = a.Metadata
	st := &listStore{items: []*types.SandboxInfo{expired, native, a, b}}
	engine := newTestEngine(st, nil)

	// The SDK passes an encoded query string as the metadata parameter.
	filter := url.Values{"project": {"a%26b"}, "env": {"dev"}}
	w := requestList(engine, "state=paused,running&metadata="+url.QueryEscape(filter.Encode()))
	require.Equal(t, http.StatusOK, w.Code)
	var page []map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page, 1)
	assert.Equal(t, "a", page[0]["sandboxID"])
	assert.Equal(t, "running", page[0]["state"])
	assert.Contains(t, page[0], "expiresAt")
	assert.Contains(t, page[0], "pausedRetentionSeconds")
	assert.NotContains(t, page[0], "envdAccessToken")
	assert.Empty(t, w.Header().Get("X-Next-Token"))

	for _, query := range []string{"state=paused", "metadata=missing%3D"} {
		w = requestList(engine, query)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.JSONEq(t, "[]", w.Body.String())
	}

	st.err = errors.New("store offline")
	w = requestList(engine, "")
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), st.err.Error())
}

func TestListSandboxesTemplateAndStartedAfter(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	other := makeE2BSandbox("other", now, now.Add(time.Hour))
	other.TemplateID = "other"
	boundary := makeE2BSandbox("boundary", now.Add(-time.Minute), now.Add(time.Hour))
	older := makeE2BSandbox("older", boundary.CreatedAt.Add(-time.Microsecond), now.Add(time.Hour))
	engine := newTestEngine(&listStore{items: []*types.SandboxInfo{other, boundary, older}}, nil)

	query := url.Values{
		"template":     {boundary.TemplateID},
		"startedAfter": {boundary.CreatedAt.Format(time.RFC3339Nano)},
		"limit":        {"1"},
	}
	w := requestList(engine, query.Encode())
	require.Equal(t, http.StatusOK, w.Code)
	var page []SandboxDetail
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page, 1)
	assert.Equal(t, boundary.SessionID, page[0].SandboxID)
	assert.Empty(t, w.Header().Get("X-Next-Token"))

	for _, filter := range []string{"template=unknown", "startedAfter=" + now.Add(time.Hour).Format(time.RFC3339Nano)} {
		w = requestList(engine, filter)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.JSONEq(t, "[]", w.Body.String())
	}
}

func TestListSandboxesPagination(t *testing.T) {
	now := time.Now().UTC()
	a := makeE2BSandbox("a", now, now.Add(time.Hour))
	b := makeE2BSandbox("b", now, now.Add(time.Hour))
	c := makeE2BSandbox("c", now.Add(-time.Minute), now.Add(time.Hour))
	for _, tc := range []struct {
		order               string
		first, second, last *types.SandboxInfo
	}{
		{"desc", a, b, c},
		{"asc", c, b, a},
	} {
		t.Run(tc.order, func(t *testing.T) {
			st := &listStore{items: []*types.SandboxInfo{a, b, c}}
			engine := newTestEngine(st, nil)
			query := "limit=1&order=" + tc.order
			for _, want := range []*types.SandboxInfo{tc.first, tc.second, tc.last} {
				w := requestList(engine, query)
				require.Equal(t, http.StatusOK, w.Code)
				var page []SandboxDetail
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
				require.Len(t, page, 1)
				assert.Equal(t, want.SessionID, page[0].SandboxID)
				token := w.Header().Get("X-Next-Token")
				if want == tc.last {
					assert.Empty(t, token)
					break
				}
				require.NotEmpty(t, token)
				// The previous page's last sandbox can disappear before the next request.
				if want == tc.second {
					st.items = slices.DeleteFunc(st.items, func(sb *types.SandboxInfo) bool { return sb == want })
				}
				query = "limit=1&order=" + tc.order + "&nextToken=" + url.QueryEscape(token)
			}
		})
	}
}

func TestListSandboxesInvalidQuery(t *testing.T) {
	engine := newTestEngine(&listStore{}, nil)
	for _, query := range []string{
		"limit=0", "limit=101", "limit=x", "order=random", "state=unknown", "metadata=bad", "nextToken=invalid",
		"startedAfter=bad", "startedAfter=", "template=",
	} {
		w := requestList(engine, query)
		assert.Equal(t, http.StatusBadRequest, w.Code, query)
	}
}
