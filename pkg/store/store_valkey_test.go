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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/valkey-io/valkey-go"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

func TestMakeValkeyOptions(t *testing.T) {
	t.Run("missing VALKEY_ADDR", func(t *testing.T) {
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		opts, err := makeValkeyOptions()
		assert.Nil(t, opts)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing env var VALKEY_ADDR")
	})

	t.Run("missing VALKEY_PASSWORD", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		opts, err := makeValkeyOptions()
		assert.Nil(t, opts)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "VALKEY_PASSWORD is required but not set")
	})

	t.Run("all basic env vars exist", func(t *testing.T) {
		expectedAddr := "127.0.0.1:6379,127.0.0.1:6380"
		// nolint:gosec
		expectedPwd := "test_valkey_pwd"
		t.Setenv("VALKEY_ADDR", expectedAddr)
		t.Setenv("VALKEY_PASSWORD", expectedPwd)

		opts, err := makeValkeyOptions()
		assert.NoError(t, err)
		assert.NotNil(t, opts)
		assert.Equal(t, strings.Split(expectedAddr, ","), opts.InitAddress)
		assert.Equal(t, expectedPwd, opts.Password)
		assert.False(t, opts.DisableCache)
		assert.False(t, opts.ForceSingleClient)
	})

	t.Run("with VALKEY_DISABLE_CACHE true", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		t.Setenv("VALKEY_DISABLE_CACHE", "true")

		opts, err := makeValkeyOptions()
		assert.NoError(t, err)
		assert.True(t, opts.DisableCache)
	})

	t.Run("with VALKEY_DISABLE_CACHE invalid value", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		t.Setenv("VALKEY_DISABLE_CACHE", "invalid")

		opts, err := makeValkeyOptions()
		assert.NoError(t, err)
		assert.False(t, opts.DisableCache)
	})

	t.Run("with VALKEY_FORCE_SINGLE true", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		t.Setenv("VALKEY_FORCE_SINGLE", "true")

		opts, err := makeValkeyOptions()
		assert.NoError(t, err)
		assert.True(t, opts.ForceSingleClient)
	})

	t.Run("with VALKEY_FORCE_SINGLE invalid value", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		t.Setenv("VALKEY_FORCE_SINGLE", "invalid")

		opts, err := makeValkeyOptions()
		assert.NoError(t, err)
		assert.False(t, opts.ForceSingleClient)
	})

	t.Run("with both disable cache and force single true", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		t.Setenv("VALKEY_DISABLE_CACHE", "true")
		t.Setenv("VALKEY_FORCE_SINGLE", "true")

		opts, err := makeValkeyOptions()
		assert.NoError(t, err)
		assert.True(t, opts.DisableCache)
		assert.True(t, opts.ForceSingleClient)
	})
}

func newValkeyTestClient(t *testing.T) (*valkeyStore, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)

	valkeyClientOptions := &valkey.ClientOption{
		InitAddress:       []string{mr.Addr()},
		DisableCache:      true,
		ForceSingleClient: true,
	}

	client, err := valkey.NewClient(*valkeyClientOptions)
	if err != nil {
		t.Fatalf("valkey NewClient failed: %v", err)
	}

	rs := &valkeyStore{
		cli:                client,
		sessionPrefix:      "session:",
		expiryIndexKey:     "sandbox:expiry",
		idleExpiryIndexKey: "session:idle_expiry",
	}
	return rs, mr
}

func TestValkeyStore_Ping(t *testing.T) {
	ctx := context.Background()
	c, _ := newValkeyTestClient(t)

	err := c.Ping(ctx)
	assert.Nil(t, err)
}

func TestValkeyStore_GetSandboxBySessionID(t *testing.T) {
	ctx := context.Background()
	c, mr := newValkeyTestClient(t)

	_, err := c.GetSandboxBySessionID(ctx, "non-existent")
	if err == nil {
		t.Fatalf("expected error for non-existent session")
	}
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	sandboxStoreStruct := &types.SandboxInfo{
		SessionID:        "TestValkeyStore_GetSandboxBySessionID-SID-01",
		SandboxNamespace: "agent-cube",
		Name:             "TestValkeyStore_GetSandboxBySessionID-NAME-01",
		CreatedAt:        time.Now(),
		ExpiresAt:        time.Now(),
	}
	err = c.StoreSandbox(ctx, sandboxStoreStruct)
	assert.Nil(t, err)

	sandboxGot, err := c.GetSandboxBySessionID(ctx, "TestValkeyStore_GetSandboxBySessionID-SID-01")
	if err != nil {
		t.Fatalf("expected error for non-existent session")
	}
	assert.NotNil(t, sandboxGot)
	assert.Equal(t, sandboxStoreStruct.SessionID, sandboxGot.SessionID)
	assert.Equal(t, sandboxStoreStruct.Name, sandboxGot.Name)

	sandboxStoreStruct = &types.SandboxInfo{
		SessionID:        "TestValkeyStore_GetSandboxBySessionID-SID-01",
		SandboxNamespace: "agent-cube",
		Name:             "TestValkeyStore_GetSandboxBySessionID-NAME-02",
		ExpiresAt:        time.Now(),
	}
	err = c.UpdateSandbox(ctx, sandboxStoreStruct)
	assert.Nil(t, err)

	_, err = mr.ZScore(c.expiryIndexKey, sandboxStoreStruct.SessionID)
	assert.NoError(t, err, "ZScore expiry should not be error")

	_, err = mr.ZScore(c.idleExpiryIndexKey, sandboxStoreStruct.SessionID)
	assert.True(t, errors.Is(err, miniredis.ErrKeyNotFound), "StoreSandbox should not index idle expiry before ready")

	err = c.UpdateSessionLastActivity(ctx, sandboxStoreStruct.SessionID, time.Now())
	assert.NoError(t, err)

	_, err = mr.ZScore(c.idleExpiryIndexKey, sandboxStoreStruct.SessionID)
	assert.NoError(t, err, "ZScore idle expiry should not be error")

	err = c.DeleteSandboxBySessionID(ctx, "TestValkeyStore_GetSandboxBySessionID-SID-01")
	assert.Nil(t, err)

	_, err = c.GetSandboxBySessionID(ctx, "TestValkeyStore_GetSandboxBySessionID-SID-01")
	assert.True(t, errors.Is(err, ErrNotFound))

	_, err = mr.ZScore(c.expiryIndexKey, sandboxStoreStruct.SessionID)
	assert.True(t, errors.Is(err, miniredis.ErrKeyNotFound))

	_, err = mr.ZScore(c.idleExpiryIndexKey, sandboxStoreStruct.SessionID)
	assert.True(t, errors.Is(err, miniredis.ErrKeyNotFound))

	err = c.DeleteSandboxBySessionID(ctx, "TestValkeyStore_GetSandboxBySessionID-SID-01-NotExists")
	assert.Nil(t, err)
}

func TestValkeyStore_UpdateSandbox(t *testing.T) {
	ctx := context.Background()
	c, _ := newValkeyTestClient(t)

	sandboxStoreStruct := &types.SandboxInfo{
		SessionID:        "TestValkeyStore_UpdateSandbox-SID-02",
		SandboxNamespace: "agent-cube",
		Name:             "TestValkeyStore_UpdateSandbox-Name",
		ExpiresAt:        time.Now(),
	}
	err := c.UpdateSandbox(ctx, sandboxStoreStruct)
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "key not exists")
}

func TestValkeyStore_ListExpiredSandboxes(t *testing.T) {
	ctx := context.Background()
	c, _ := newValkeyTestClient(t)

	now := time.Now().UTC().Truncate(time.Second)

	sb1 := newTestSandbox("sb-1", "sess-1", now.Add(-5*time.Hour))
	sb2 := newTestSandbox("sb-2", "sess-2", now.Add(-3*time.Hour))
	sb3 := newTestSandbox("sb-3", "sess-3", now.Add(-1*time.Hour))

	if err := c.StoreSandbox(ctx, sb1); err != nil {
		t.Fatalf("TestValkeyStore_ListExpiredSandboxes StoreSandbox sb1 error: %v", err)
	}
	if err := c.StoreSandbox(ctx, sb2); err != nil {
		t.Fatalf("TestValkeyStore_ListExpiredSandboxes StoreSandbox sb2 error: %v", err)
	}
	if err := c.StoreSandbox(ctx, sb3); err != nil {
		t.Fatalf("TestValkeyStore_ListExpiredSandboxes StoreSandbox sb3 error: %v", err)
	}

	sandboxes, err := c.ListExpiredSandboxes(ctx, now.Add(-2*time.Hour), 10)
	if err != nil {
		t.Fatalf("TestValkeyStore_ListExpiredSandboxes error: %v", err)
	}
	assert.Len(t, sandboxes, 2)
	assert.Equal(t, "sess-1", sandboxes[0].SessionID)
	assert.Equal(t, "sess-2", sandboxes[1].SessionID)

	// Limit should be respected.
	sandboxes, err = c.ListExpiredSandboxes(ctx, now, 1)
	if err != nil {
		t.Fatalf("ListExpiredSandboxes with limit error: %v", err)
	}
	if len(sandboxes) != 1 {
		t.Fatalf("expected 1 expired sandbox with limit=1, got %d", len(sandboxes))
	}
	assert.Equal(t, "sess-1", sandboxes[0].SessionID)

	sandboxes, err = c.ListExpiredSandboxes(ctx, now, 100)
	assert.Nil(t, err)
	assert.Len(t, sandboxes, 3)

	sessionIDs := []string{
		"sess-1",
		"sess-2",
		"sb-3",
		"sb-4",
		"sess-3",
	}
	sandboxes, _, err = c.loadSandboxesBySessionIDs(context.Background(), sessionIDs)
	assert.Nil(t, err)
	assert.Len(t, sandboxes, 3)

	sessionIDs = []string{
		"sb-1",
		"sb-2",
		"sb-3",
		"sb-4",
	}
	sandboxes, _, err = c.loadSandboxesBySessionIDs(context.Background(), sessionIDs)
	assert.Nil(t, err)
	assert.Len(t, sandboxes, 0)
}

func TestValkeyStore_ListSandboxes_OrphanedEntriesDoNotStarveGC(t *testing.T) {
	ctx := context.Background()
	c, mr := newValkeyTestClient(t)

	now := time.Now().UTC().Truncate(time.Second)
	const limit = 100
	for i := 0; i < limit; i++ {
		sessionID := fmt.Sprintf("sess-orphan-%03d", i)
		assert.NoError(t, c.StoreSandbox(ctx, newTestSandbox("sb-orphan", sessionID, now.Add(-3*time.Hour))))
		assert.NoError(t, c.UpdateSessionLastActivity(ctx, sessionID, now.Add(-3*time.Hour)))
		mr.Del(c.sessionKey(sessionID))
	}
	assert.NoError(t, c.StoreSandbox(ctx, newTestSandbox("sb-real", "sess-real", now.Add(-2*time.Hour))))
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-real", now.Add(-2*time.Hour)))

	expired, err := c.ListExpiredSandboxes(ctx, now, limit)
	assert.NoError(t, err)
	assert.Empty(t, expired)
	for _, key := range []string{c.expiryIndexKey, c.idleExpiryIndexKey} {
		members, err := mr.ZMembers(key)
		assert.NoError(t, err)
		assert.Equal(t, []string{"sess-real"}, members, "index %s", key)
	}

	expired, err = c.ListExpiredSandboxes(ctx, now, limit)
	assert.NoError(t, err)
	if assert.Len(t, expired, 1) {
		assert.Equal(t, "sess-real", expired[0].SessionID)
	}
	inactive, err := c.ListInactiveSandboxes(ctx, now, limit)
	assert.NoError(t, err)
	if assert.Len(t, inactive, 1) {
		assert.Equal(t, "sess-real", inactive[0].SessionID)
	}
}

func TestValkeyStore_ListActiveSandboxes_LeavesOrphanedIndexEntries(t *testing.T) {
	ctx := context.Background()
	c, mr := newValkeyTestClient(t)

	sb := newTestSandbox("sb-orphan", "sess-orphan", time.Now().Add(time.Hour))
	sb.OwnerID = "owner-a"
	assert.NoError(t, c.StoreSandbox(ctx, sb))
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-orphan", time.Now()))
	mr.Del(c.sessionKey("sess-orphan"))

	active, err := c.ListActiveSandboxes(ctx, "owner-a", "")
	assert.NoError(t, err)
	assert.Empty(t, active)

	for _, key := range []string{c.expiryIndexKey, c.idleExpiryIndexKey} {
		members, err := mr.ZMembers(key)
		assert.NoError(t, err)
		assert.Equal(t, []string{"sess-orphan"}, members, "index %s", key)
	}
}

func TestValkeyStore_ListInactiveSandboxes(t *testing.T) {
	ctx := context.Background()
	c, _ := newValkeyTestClient(t)

	now := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)

	sb1 := newTestSandbox("sb-1", "sess-1", now.Add(15*time.Minute))
	sb2 := newTestSandbox("sb-2", "sess-2", now.Add(14*time.Minute))
	sb3 := newTestSandbox("sb-3", "sess-3", now.Add(13*time.Minute))
	sb4 := newTestSandbox("sb-4", "sess-4", now.Add(12*time.Minute))
	sb5 := newTestSandbox("sb-5", "sess-5", now.Add(11*time.Minute))

	assert.NoError(t, c.StoreSandbox(ctx, sb1))
	assert.NoError(t, c.StoreSandbox(ctx, sb2))
	assert.NoError(t, c.StoreSandbox(ctx, sb3))
	assert.NoError(t, c.StoreSandbox(ctx, sb4))
	assert.NoError(t, c.StoreSandbox(ctx, sb5))

	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-1", now.Add(-10*time.Hour)))
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-2", now.Add(-8*time.Hour)))
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-3", now.Add(-6*time.Hour)))
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-4", now.Add(-4*time.Hour)))
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-5", now.Add(-2*time.Hour)))

	expiredSandboxes, err := c.ListInactiveSandboxes(ctx, now.Add(-5*time.Hour), 10)
	assert.Nil(t, err)
	assert.Len(t, expiredSandboxes, 3)
	assert.Equal(t, "sess-1", expiredSandboxes[0].SessionID)
	assert.Equal(t, "sess-2", expiredSandboxes[1].SessionID)
	assert.Equal(t, "sess-3", expiredSandboxes[2].SessionID)

	expiredSandboxes, err = c.ListInactiveSandboxes(ctx, now, 1)
	assert.Nil(t, err)
	assert.Len(t, expiredSandboxes, 1)

	expiredSandboxes, err = c.ListInactiveSandboxes(ctx, now, 100)
	assert.Nil(t, err)
	assert.Len(t, expiredSandboxes, 5)
}

func TestValkeyStore_UpdateSessionLastActivity(t *testing.T) {
	ctx := context.Background()
	c, mr := newValkeyTestClient(t)

	now := time.Now().UTC().Truncate(time.Second)

	sb := newTestSandbox("sb-1", "sess-1", now.Add(30*time.Minute))

	assert.NoError(t, c.StoreSandbox(ctx, sb))

	sandboxStore, err := c.GetSandboxBySessionID(ctx, "sess-1")
	assert.Nil(t, err)
	assert.Equal(t, "sess-1", sandboxStore.SessionID)

	activity := time.Now().Add(time.Hour)
	assert.NoError(t, c.UpdateSessionLastActivity(ctx, "sess-1", activity))

	// session:idle_expiry index should be updated.
	score, err := mr.ZScore(c.idleExpiryIndexKey, "sess-1")
	assert.Nil(t, err)
	sandboxStore, err = c.GetSandboxBySessionID(ctx, "sess-1")
	assert.NoError(t, err)
	assert.True(t, sb.ExpiresAt.Equal(sandboxStore.ExpiresAt))
	assert.Equal(t, activity.Add(types.DefaultSandboxIdleTimeout).Unix(), int64(score))

	// session not exists
	err = c.UpdateSessionLastActivity(ctx, "sess-1-not-exist", activity)
	assert.Error(t, err)
	assert.True(t, errors.Is(err, ErrNotFound))
}

func TestValkeyStore_UpdateSandboxExpiryAndListActive(t *testing.T) {
	ctx := context.Background()
	c, mr := newValkeyTestClient(t)

	now := time.Now().UTC().Truncate(time.Second)
	initial := now.Add(10 * time.Minute)
	sb1 := newTestSandbox("sb-1", "sess-1", initial)
	sb1.OwnerID = "owner-a"
	sb1.SandboxNamespace = "ns-1"
	sb1.Metadata = map[string]string{"env": "staging"}
	sb1.CreatedAt = now.Add(-2 * time.Minute)

	sb2 := newTestSandbox("sb-2", "sess-2", initial)
	sb2.OwnerID = "owner-a"
	sb2.SandboxNamespace = "ns-1"
	sb2.CreatedAt = now.Add(-1 * time.Minute)

	assert.NoError(t, c.StoreSandbox(ctx, sb1))
	assert.NoError(t, c.StoreSandbox(ctx, sb2))

	// extendOnly ignores earlier deadline.
	shorter := now.Add(3 * time.Minute)
	got, err := c.UpdateSandboxExpiry(ctx, "sess-1", shorter, true)
	assert.NoError(t, err)
	assert.Equal(t, initial.Unix(), got.ExpiresAt.Unix())

	// extendOnly applies later deadline.
	longer := now.Add(25 * time.Minute)
	got, err = c.UpdateSandboxExpiry(ctx, "sess-1", longer, true)
	assert.NoError(t, err)
	assert.Equal(t, longer.Unix(), got.ExpiresAt.Unix())
	assert.Equal(t, map[string]string{"env": "staging"}, got.Metadata)
	score, err := mr.ZScore(c.expiryIndexKey, "sess-1")
	assert.NoError(t, err)
	assert.Equal(t, longer.Unix(), int64(score))

	// List active for owner-a sorted descending by CreatedAt.
	active, err := c.ListActiveSandboxes(ctx, "owner-a", "ns-1")
	assert.NoError(t, err)
	assert.Len(t, active, 2)
	assert.Equal(t, "sess-2", active[0].SessionID)
	assert.Equal(t, "sess-1", active[1].SessionID)

	// Delete removes from owner index as well.
	assert.NoError(t, c.DeleteSandboxBySessionID(ctx, "sess-2"))
	active, err = c.ListActiveSandboxes(ctx, "owner-a", "ns-1")
	assert.NoError(t, err)
	assert.Len(t, active, 1)
	assert.Equal(t, "sess-1", active[0].SessionID)

	_, err = c.UpdateSandboxExpiry(ctx, "missing", longer, false)
	assert.ErrorIs(t, err, ErrNotFound)

	expired := newTestSandbox("sb-expired", "sess-expired", now.Add(-1*time.Minute))
	assert.NoError(t, c.StoreSandbox(ctx, expired))
	_, err = c.UpdateSandboxExpiry(ctx, "sess-expired", longer, true)
	assert.ErrorIs(t, err, ErrNotFound)

	_, err = c.ListActiveSandboxes(ctx, "", "")
	assert.Error(t, err)
}
