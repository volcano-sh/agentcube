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
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redisv9 "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

func TestMakeRedisOptions(t *testing.T) {
	t.Run("missing REDIS_ADDR", func(t *testing.T) {
		t.Setenv("REDIS_PASSWORD", "test_pwd")
		opts, err := makeRedisOptions()
		assert.Nil(t, opts)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing env var REDIS_ADDR")
	})

	t.Run("missing REDIS_PASSWORD", func(t *testing.T) {
		t.Setenv("REDIS_ADDR", "127.0.0.1:6379")
		opts, err := makeRedisOptions()
		assert.Nil(t, opts)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "REDIS_PASSWORD is required but not set")
	})

	t.Run("all env vars exist", func(t *testing.T) {
		expectedAddr := "127.0.0.1:6379"
		// nolint:gosec
		expectedPwd := "test_redis_pwd"
		t.Setenv("REDIS_ADDR", expectedAddr)
		t.Setenv("REDIS_PASSWORD", expectedPwd)
		opts, err := makeRedisOptions()
		assert.NoError(t, err)
		assert.NotNil(t, opts)
		assert.Equal(t, expectedAddr, opts.Addr)
		assert.Equal(t, expectedPwd, opts.Password)
	})
}

func newTestRedisClient(t *testing.T) (*redisStore, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	return newRedisStore(redisv9.NewClient(&redisv9.Options{Addr: mr.Addr()})), mr
}

func newTestSandbox(id string, sessionID string, expiresAt time.Time) *types.SandboxInfo {
	return &types.SandboxInfo{
		SandboxID:   id,
		Name:        "test-sandbox-" + id,
		EntryPoints: nil,
		SessionID:   sessionID,
		CreatedAt:   time.Now().UTC(),
		ExpiresAt:   expiresAt,
		Status:      types.SandboxStatusReady,
	}
}

func TestRedisStore_Ping(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	err := c.Ping(ctx)
	assert.Nil(t, err)
}

func TestRedisStore_StoreSandbox(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	sandboxStoreStruct := &types.SandboxInfo{
		SessionID:        "session-id-TestClient_StoreSandbox-01",
		SandboxNamespace: "agent-cube",
		Name:             "fake-sandbox-01",
		CreatedAt:        time.Now(),
		ExpiresAt:        time.Now(),
	}
	err := c.StoreSandbox(ctx, sandboxStoreStruct)
	assert.Nil(t, err)

	err = c.UpdateSandbox(ctx, sandboxStoreStruct)
	assert.Nil(t, err)
}

func TestRedisStore_UpdateSandbox(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	sandboxStoreStruct := &types.SandboxInfo{
		SessionID:        "session-id-TestClient_StoreSandbox-02",
		SandboxNamespace: "agent-cube",
		Name:             "fake-sandbox-01",
		ExpiresAt:        time.Now(),
	}
	err := c.UpdateSandbox(ctx, sandboxStoreStruct)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "key does not exist")
}

func TestGetSandboxBySessionIDNotFound(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	_, err := c.GetSandboxBySessionID(ctx, "non-existent")
	if err == nil {
		t.Fatalf("expected error for non-existent session")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestListExpiredSandboxes(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	sb1 := newTestSandbox("sb-1", "sess-1", now.Add(-2*time.Hour))
	sb2 := newTestSandbox("sb-2", "sess-2", now.Add(-1*time.Hour))
	sb3 := newTestSandbox("sb-3", "sess-3", now.Add(1*time.Hour))

	if err := c.StoreSandbox(ctx, sb1); err != nil {
		t.Fatalf("TestListExpiredSandboxes StoreSandbox sb1 error: %v", err)
	}
	if err := c.StoreSandbox(ctx, sb2); err != nil {
		t.Fatalf("TestListExpiredSandboxes StoreSandbox sb2 error: %v", err)
	}
	if err := c.StoreSandbox(ctx, sb3); err != nil {
		t.Fatalf("TestListExpiredSandboxes StoreSandbox sb3 error: %v", err)
	}

	// All expired before "now" should be sb-1 and sb-2.
	list, err := c.ListExpiredSandboxes(ctx, now, 10)
	if err != nil {
		t.Fatalf("ListExpiredSandboxes error: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 expired sandboxes, got %d", len(list))
	}
	ids := map[string]bool{}
	for _, sb := range list {
		ids[sb.SandboxID] = true
	}
	if !ids["sb-1"] || !ids["sb-2"] {
		t.Fatalf("unexpected sandbox IDs in result: %+v", ids)
	}

	// Limit should be respected.
	list, err = c.ListExpiredSandboxes(ctx, now, 1)
	if err != nil {
		t.Fatalf("ListExpiredSandboxes with limit error: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 expired sandbox with limit=1, got %d", len(list))
	}
}

func TestListExpiredSandboxes_ExactDeadline(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)
	cutoff := time.Now().UTC().Truncate(time.Second).Add(100 * time.Millisecond)

	// Redis breaks whole-second ties by session ID. Put the live sandbox first
	// to catch a lookup that stops at the first future deadline.
	due := newTestSandbox("sb-1", "sess-2", cutoff)
	live := newTestSandbox("sb-2", "sess-1", cutoff.Add(800*time.Millisecond))
	assert.NoError(t, c.StoreSandbox(ctx, due))
	assert.NoError(t, c.StoreSandbox(ctx, live))

	for _, tc := range []struct {
		before time.Time
		limit  int64
		want   []*types.SandboxInfo
	}{
		{due.ExpiresAt.Add(-time.Millisecond), 1, nil},
		{due.ExpiresAt, 1, []*types.SandboxInfo{due}},
		{cutoff.Add(400 * time.Millisecond), 1, []*types.SandboxInfo{due}},
		{live.ExpiresAt.Add(-time.Millisecond), 10, []*types.SandboxInfo{due}},
		{live.ExpiresAt, 10, []*types.SandboxInfo{due, live}},
	} {
		expired, err := c.ListExpiredSandboxes(ctx, tc.before, tc.limit)
		assert.NoError(t, err)
		assert.ElementsMatch(t, tc.want, expired, "cutoff %v", tc.before)
	}
}

func TestListExpiredSandboxes_LimitAcrossBatches(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)
	before := time.Now().UTC().Truncate(time.Second).Add(500 * time.Millisecond)
	first := newTestSandbox("sb-1", "sess-1", before.Add(-time.Second))
	live := newTestSandbox("sb-2", "sess-2", before.Add(time.Millisecond))
	due := newTestSandbox("sb-3", "sess-3", before)
	another := newTestSandbox("sb-4", "sess-4", before)
	for _, sb := range []*types.SandboxInfo{first, live, due, another} {
		assert.NoError(t, c.StoreSandbox(ctx, sb))
	}

	expired, err := c.ListExpiredSandboxes(ctx, before, 2)
	assert.NoError(t, err)
	assert.Equal(t, []*types.SandboxInfo{first, due}, expired)
}

func TestListInactiveSandboxes(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	now := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)

	sb1 := newTestSandbox("sb-1", "sess-1", now.Add(10*time.Minute))
	sb2 := newTestSandbox("sb-2", "sess-2", now.Add(10*time.Minute))
	sb3 := newTestSandbox("sb-3", "sess-3", now.Add(10*time.Minute))

	if err := c.StoreSandbox(ctx, sb1); err != nil {
		t.Fatalf("TestListInactiveSandboxes StoreSandbox sb1 error: %v", err)
	}
	if err := c.StoreSandbox(ctx, sb2); err != nil {
		t.Fatalf("TestListInactiveSandboxes StoreSandbox sb2 error: %v", err)
	}
	if err := c.StoreSandbox(ctx, sb3); err != nil {
		t.Fatalf("TestListInactiveSandboxes StoreSandbox sb3 error: %v", err)
	}

	// Activity plus the default timeout falls on either side of the cutoff.
	if err := c.UpdateSessionLastActivity(ctx, "sess-1", now.Add(-3*time.Hour)); err != nil {
		t.Fatalf("UpdateSessionLastActivity sess-1 error: %v", err)
	}
	if err := c.UpdateSessionLastActivity(ctx, "sess-2", now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("UpdateSessionLastActivity sess-2 error: %v", err)
	}
	if err := c.UpdateSessionLastActivity(ctx, "sess-3", now.Add(1*time.Hour)); err != nil {
		t.Fatalf("UpdateSessionLastActivity sess-3 error: %v", err)
	}

	// Inactive before "now" should be sb-1 and sb-2.
	list, err := c.ListInactiveSandboxes(ctx, now, 10)
	if err != nil {
		t.Fatalf("ListInactiveSandboxes error: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 inactive sandboxes, got %d", len(list))
	}
	ids := map[string]bool{}
	for _, sb := range list {
		ids[sb.SandboxID] = true
	}
	if !ids["sb-1"] || !ids["sb-2"] {
		t.Fatalf("unexpected sandbox IDs in result: %+v", ids)
	}

	// Limit should be respected.
	list, err = c.ListInactiveSandboxes(ctx, now, 1)
	if err != nil {
		t.Fatalf("ListInactiveSandboxes with limit error: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 inactive sandbox with limit=1, got %d", len(list))
	}
}

// TestLoadSandboxesBySessionIDs_OrphanedZSetEntry verifies that
// loadSandboxesBySessionIDs skips session IDs whose hash key has been evicted
// from Redis (orphaned sorted-set entry) instead of aborting the entire batch.
//
// This scenario occurs in production when Redis evicts hash keys under memory
// pressure (allkeys-lru policy) while leaving sorted-set index entries intact,
// causing garbage collection to fail for the whole batch.
func TestLoadSandboxesBySessionIDs_OrphanedZSetEntry(t *testing.T) {
	ctx := context.Background()
	c, mr := newTestRedisClient(t)

	now := time.Now().UTC().Truncate(time.Second)

	sb1 := newTestSandbox("sb-orphan", "sess-orphan", now.Add(-1*time.Hour))
	sb2 := newTestSandbox("sb-alive", "sess-alive", now.Add(-2*time.Hour))

	if err := c.StoreSandbox(ctx, sb1); err != nil {
		t.Fatalf("StoreSandbox sb1 error: %v", err)
	}
	if err := c.StoreSandbox(ctx, sb2); err != nil {
		t.Fatalf("StoreSandbox sb2 error: %v", err)
	}

	// Simulate Redis evicting the hash key for sb1 while leaving its zset entry.
	mr.Del(c.sessionKey("sess-orphan"))

	result, err := c.loadSandboxesBySessionIDs(ctx, []string{"sess-orphan", "sess-alive"})
	if err != nil {
		t.Fatalf("expected no error with orphaned zset entry, got: %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 sandbox (the non-evicted one), got %d", len(result))
	}
	if result[0].SandboxID != "sb-alive" {
		t.Fatalf("expected sb-alive, got %s", result[0].SandboxID)
	}
}

func TestListInactiveSandboxes_OrdersByIdleDeadline(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	now := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)

	assert.NoError(t, c.StoreSandbox(ctx, newTestSandbox("sb-1", "sess-1", now.Add(10*time.Minute))))
	assert.NoError(t, c.StoreSandbox(ctx, newTestSandbox("sb-2", "sess-2", now.Add(10*time.Minute))))
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-1", now.Add(-time.Hour)))
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-2", now.Add(-2*time.Hour)))

	list, err := c.ListInactiveSandboxes(ctx, now, 10)
	assert.NoError(t, err)
	assert.Len(t, list, 2)

	assert.Equal(t, "sess-2", list[0].SessionID)
	assert.Equal(t, "sess-1", list[1].SessionID)
}

func TestUpdateSessionLastActivity(t *testing.T) {
	ctx := context.Background()
	c, mr := newTestRedisClient(t)

	now := time.Now().UTC().Truncate(time.Second)
	activity := now.Add(5 * time.Minute)

	sb := newTestSandbox("sb-1", "sess-1", now.Add(30*time.Minute))

	if err := c.StoreSandbox(ctx, sb); err != nil {
		t.Fatalf("StoreSandbox error: %v", err)
	}

	// Check initial TTL and value using the underlying redis client / miniredis.
	key := c.sessionKey("sess-1")
	dataBefore, err := mr.Get(key)
	if err != nil {
		t.Fatalf("get session key before update error: %v", err)
	}

	if err := c.UpdateSessionLastActivity(ctx, "sess-1", activity); err != nil {
		t.Fatalf("UpdateSessionLastActivity sess-1 error: %v", err)
	}

	// Activity only changes the idle index, not the session JSON.
	dataAfter, err := mr.Get(key)
	if err != nil {
		t.Fatalf("get session key after update error: %v", err)
	}
	assert.Equal(t, dataBefore, dataAfter)

	// session:idle_expiry index should be updated.
	score, err := mr.ZScore(c.idleExpiryIndexKey, "sess-1")
	if err != nil {
		t.Fatalf("expected session:idle_expiry index entry after update: %v", err)
	}
	want := activity.Add(types.DefaultSandboxIdleTimeout).Unix()
	if int64(score) != want {
		t.Fatalf("unexpected idle expiry score after update: got %v, want %v", score, want)
	}

	// session not exists
	err = c.UpdateSessionLastActivity(ctx, "sess-1-not-exist", activity)
	if err == nil {
		t.Fatalf("expected error for non-existent session")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestRedisStore_UpdateSandboxExpiry(t *testing.T) {
	ctx := context.Background()
	c, mr := newTestRedisClient(t)

	now := time.Now().UTC().Truncate(time.Second)
	initial := now.Add(10 * time.Minute)
	sb := newTestSandbox("sb-1", "sess-1", initial)
	sb.OwnerID = "owner-a"
	sb.Metadata = map[string]string{"env": "prod", "owner": "alice"}
	sb.EntryPoints = []types.SandboxEntryPoint{{Path: "/", Protocol: "HTTP", Endpoint: "10.0.0.1:49983"}}

	assert.NoError(t, c.StoreSandbox(ctx, sb))

	// extendOnly with earlier timestamp should preserve initial expiry.
	shorter := now.Add(5 * time.Minute)
	got, err := c.UpdateSandboxExpiry(ctx, "sess-1", shorter, true)
	assert.NoError(t, err)
	assert.Equal(t, initial.Unix(), got.ExpiresAt.Unix())

	// extendOnly with later timestamp should extend expiry and update ZSet.
	longer := now.Add(20 * time.Minute)
	got, err = c.UpdateSandboxExpiry(ctx, "sess-1", longer, true)
	assert.NoError(t, err)
	assert.Equal(t, longer.Unix(), got.ExpiresAt.Unix())
	assert.Len(t, got.EntryPoints, 1)
	assert.Equal(t, map[string]string{"env": "prod", "owner": "alice"}, got.Metadata)

	score, err := mr.ZScore(c.expiryIndexKey, "sess-1")
	assert.NoError(t, err)
	assert.Equal(t, longer.Unix(), int64(score))

	// set mode (extendOnly=false) can shorten expiry.
	got, err = c.UpdateSandboxExpiry(ctx, "sess-1", shorter, false)
	assert.NoError(t, err)
	assert.Equal(t, shorter.Unix(), got.ExpiresAt.Unix())
	score, err = mr.ZScore(c.expiryIndexKey, "sess-1")
	assert.NoError(t, err)
	assert.Equal(t, shorter.Unix(), int64(score))

	// missing session returns ErrNotFound.
	_, err = c.UpdateSandboxExpiry(ctx, "missing", longer, false)
	assert.ErrorIs(t, err, ErrNotFound)

	expired := newTestSandbox("sb-expired", "sess-expired", now.Add(-1*time.Minute))
	assert.NoError(t, c.StoreSandbox(ctx, expired))
	_, err = c.UpdateSandboxExpiry(ctx, "sess-expired", longer, true)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestRedisStore_ListActiveSandboxes(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	now := time.Now().UTC().Truncate(time.Second)

	sb1 := newTestSandbox("sb-1", "sess-1", now.Add(10*time.Minute))
	sb1.OwnerID = "owner-a"
	sb1.SandboxNamespace = "ns-1"
	sb1.CreatedAt = now.Add(-2 * time.Minute)

	sb2 := newTestSandbox("sb-2", "sess-2", now.Add(10*time.Minute))
	sb2.OwnerID = "owner-a"
	sb2.SandboxNamespace = "ns-2"
	sb2.CreatedAt = now.Add(-1 * time.Minute)

	sb3 := newTestSandbox("sb-3", "sess-3", now.Add(-1*time.Minute)) // expired
	sb3.OwnerID = "owner-a"
	sb3.SandboxNamespace = "ns-1"

	sb4 := newTestSandbox("sb-4", "sess-4", now.Add(10*time.Minute))
	sb4.OwnerID = "owner-b"
	sb4.SandboxNamespace = "ns-1"

	for _, sb := range []*types.SandboxInfo{sb1, sb2, sb3, sb4} {
		assert.NoError(t, c.StoreSandbox(ctx, sb))
	}

	activeOwnerA, err := c.ListActiveSandboxes(ctx, "owner-a", "")
	assert.NoError(t, err)
	assert.Len(t, activeOwnerA, 2)
	assert.Equal(t, "sess-2", activeOwnerA[0].SessionID)
	assert.Equal(t, "sess-1", activeOwnerA[1].SessionID)

	activeOwnerANS1, err := c.ListActiveSandboxes(ctx, "owner-a", "ns-1")
	assert.NoError(t, err)
	assert.Len(t, activeOwnerANS1, 1)
	assert.Equal(t, "sess-1", activeOwnerANS1[0].SessionID)

	assert.NoError(t, c.DeleteSandboxBySessionID(ctx, "sess-1"))
	activeOwnerAAfterDelete, err := c.ListActiveSandboxes(ctx, "owner-a", "ns-1")
	assert.NoError(t, err)
	assert.Empty(t, activeOwnerAAfterDelete)

	_, err = c.ListActiveSandboxes(ctx, "", "")
	assert.Error(t, err)
}

func TestRedisStore_ListAllActiveSandboxes(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)
	now := time.Now().UTC()
	owned := newTestSandbox("sb-1", "owned", now.Add(time.Minute))
	owned.OwnerID = "owner-a"
	owned.SandboxNamespace = "ns-1"
	owned.CreatedAt = now.Add(-time.Minute)
	unowned := newTestSandbox("sb-2", "unowned", now.Add(2*time.Minute))
	unowned.SandboxNamespace = "ns-2"
	expired := newTestSandbox("sb-3", "expired", now.Add(-time.Minute))
	for _, sb := range []*types.SandboxInfo{owned, unowned, expired} {
		sb.Status = types.SandboxStatusReady
		assert.NoError(t, c.StoreSandbox(ctx, sb))
	}
	creating := newTestSandbox("sb-4", "creating", now.Add(time.Minute))
	creating.Status = "creating"
	assert.NoError(t, c.StoreSandbox(ctx, creating))

	all, err := c.ListAllActiveSandboxes(ctx, "")
	assert.NoError(t, err)
	assert.Equal(t, []*types.SandboxInfo{unowned, owned}, all)

	scoped, err := c.ListAllActiveSandboxes(ctx, "ns-2")
	assert.NoError(t, err)
	assert.Equal(t, []*types.SandboxInfo{unowned}, scoped)
}

func TestListExpiredSandboxes_OrdersByExpiry(t *testing.T) {
	ctx := context.Background()
	c, _ := newTestRedisClient(t)

	now := time.Now().UTC().Truncate(time.Second)

	assert.NoError(t, c.StoreSandbox(ctx, newTestSandbox("sb-1", "sess-1", now.Add(-1*time.Hour))))
	assert.NoError(t, c.StoreSandbox(ctx, newTestSandbox("sb-2", "sess-2", now.Add(-3*time.Hour))))
	assert.NoError(t, c.StoreSandbox(ctx, newTestSandbox("sb-3", "sess-3", now.Add(-2*time.Hour))))

	list, err := c.ListExpiredSandboxes(ctx, now, 10)
	assert.NoError(t, err)
	assert.Len(t, list, 3)
	assert.Equal(t, "sess-2", list[0].SessionID)
	assert.Equal(t, "sess-3", list[1].SessionID)
	assert.Equal(t, "sess-1", list[2].SessionID)

	list, err = c.ListExpiredSandboxes(ctx, now, 1)
	assert.NoError(t, err)
	assert.Len(t, list, 1)
	assert.Equal(t, "sess-2", list[0].SessionID)
}

func TestRedisStore_DeleteSandboxRemovesIndexEntries(t *testing.T) {
	ctx := context.Background()
	c, mr := newTestRedisClient(t)

	sb := newTestSandbox("sb-1", "sess-1", time.Now().Add(time.Hour))
	sb.OwnerID = "owner-a"
	assert.NoError(t, c.StoreSandbox(ctx, sb))

	// StoreSandbox leaves the session out of the idle index until it is ready.
	_, err := mr.ZScore(c.expiryIndexKey, "sess-1")
	assert.NoError(t, err)
	_, err = mr.ZScore(c.idleExpiryIndexKey, "sess-1")
	assert.ErrorIs(t, err, miniredis.ErrKeyNotFound)

	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-1", time.Now()))
	_, err = mr.ZScore(c.idleExpiryIndexKey, "sess-1")
	assert.NoError(t, err)

	assert.NoError(t, c.DeleteSandboxBySessionID(ctx, "sess-1"))

	_, err = c.GetSandboxBySessionID(ctx, "sess-1")
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = mr.ZScore(c.expiryIndexKey, "sess-1")
	assert.ErrorIs(t, err, miniredis.ErrKeyNotFound)
	_, err = mr.ZScore(c.idleExpiryIndexKey, "sess-1")
	assert.ErrorIs(t, err, miniredis.ErrKeyNotFound)
	assert.False(t, mr.Exists(ownerSessionsKey("owner-a")))

	// Deleting a missing session is not an error.
	assert.NoError(t, c.DeleteSandboxBySessionID(ctx, "sess-missing"))
}
