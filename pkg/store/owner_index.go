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

package store

import (
	"cmp"
	"slices"
	"time"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

// updateSandboxExpiryLua atomically verifies that an active session has not
// expired yet, then updates both its JSON expiresAt and expiry index.
// In cluster mode its keys must share a hash slot, so it assumes the currently
// supported non-cluster Redis and Valkey deployments.
const updateSandboxExpiryLua = `
local raw = redis.call("GET", KEYS[1])
if not raw then
	return false
end
local curScore = redis.call("ZSCORE", KEYS[2], ARGV[1])
local nowScore = tonumber(ARGV[2])
if not curScore or tonumber(curScore) <= nowScore then
	return false
end
local newScore = tonumber(ARGV[3])
if ARGV[5] == "1" and tonumber(curScore) >= newScore then
	return raw
end
local obj = cjson.decode(raw)
obj["expiresAt"] = ARGV[4]
local updated = cjson.encode(obj)
redis.call("SET", KEYS[1], updated)
redis.call("ZADD", KEYS[2], newScore, ARGV[1])
return updated
`

func ownerSessionsKey(ownerID string) string {
	return "owner:" + ownerID + ":sessions"
}

func filterAndSortActiveSandboxes(sandboxes []*types.SandboxInfo, namespace string, now time.Time) []*types.SandboxInfo {
	active := make([]*types.SandboxInfo, 0, len(sandboxes))
	for _, s := range sandboxes {
		if s == nil || !s.ExpiresAt.After(now) {
			continue
		}
		if namespace != "" && s.SandboxNamespace != namespace {
			continue
		}
		active = append(active, s)
	}
	slices.SortFunc(active, func(a, b *types.SandboxInfo) int {
		if !a.CreatedAt.Equal(b.CreatedAt) {
			if a.CreatedAt.After(b.CreatedAt) {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.SessionID, b.SessionID)
	})
	return active
}
