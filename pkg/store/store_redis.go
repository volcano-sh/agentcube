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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	redisv9 "github.com/redis/go-redis/v9"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

// redisStore implements Store on top of a single Redis-compatible server,
// such as Redis or Valkey.
type redisStore struct {
	cli                *redisv9.Client
	sessionPrefix      string
	expiryIndexKey     string
	idleExpiryIndexKey string
}

// initRedisStore init redis store client
func initRedisStore() (*redisStore, error) {
	redisOptions, err := makeRedisOptions()
	if err != nil {
		return nil, fmt.Errorf("make redis options failed: %w", err)
	}

	return newRedisStore(redisv9.NewClient(redisOptions)), nil
}

// newRedisStore wraps cli with the store's key layout.
func newRedisStore(cli *redisv9.Client) *redisStore {
	return &redisStore{
		cli:                cli,
		sessionPrefix:      "session:",
		expiryIndexKey:     "session:expiry",
		idleExpiryIndexKey: "session:idle_expiry",
	}
}

// makeRedisOptions creates redis options from environment variables
func makeRedisOptions() (*redisv9.Options, error) {
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		return nil, fmt.Errorf("missing env var REDIS_ADDR")
	}

	redisPassword := os.Getenv("REDIS_PASSWORD")
	// Secure-by-default: require non-empty password unless explicitly disabled via REDIS_PASSWORD_REQUIRED=false.
	if strings.ToLower(os.Getenv("REDIS_PASSWORD_REQUIRED")) != "false" && redisPassword == "" {
		return nil, fmt.Errorf("REDIS_PASSWORD is required but not set")
	}

	return &redisv9.Options{
		Addr:     redisAddr,
		Password: redisPassword,
	}, nil
}

// sessionKey make sessionKey by sessionID
func (rs *redisStore) sessionKey(sessionID string) string {
	return rs.sessionPrefix + sessionID
}

// loadSandboxesBySessionIDs loads sandbox objects for the given session IDs.
func (rs *redisStore) loadSandboxesBySessionIDs(ctx context.Context, sessionIDs []string) ([]*types.SandboxInfo, error) {
	if len(sessionIDs) == 0 {
		return nil, nil
	}

	sandboxCommands := make([]*redisv9.StringCmd, len(sessionIDs))
	pipe := rs.cli.Pipeline()
	for i, sessionID := range sessionIDs {
		sessionKey := rs.sessionKey(sessionID)
		sandboxCommands[i] = pipe.Get(ctx, sessionKey)
	}
	_, pipeErr := pipe.Exec(ctx)
	if pipeErr != nil && !errors.Is(pipeErr, redisv9.Nil) {
		return nil, fmt.Errorf("redis pipeline exec failed: %w", pipeErr)
	}

	result := make([]*types.SandboxInfo, 0, len(sessionIDs))
	for i, cmd := range sandboxCommands {
		data, err := cmd.Bytes()
		if errors.Is(err, redisv9.Nil) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("loadSandboxesBySessionIDs: get sandbox JSON for session %s: %w", sessionIDs[i], err)
		}
		var sandboxRedis types.SandboxInfo
		if err := json.Unmarshal(data, &sandboxRedis); err != nil {
			return nil, fmt.Errorf("loadSandboxesBySessionIDs: unmarshal sandbox for session %s: %w", sessionIDs[i], err)
		}
		result = append(result, &sandboxRedis)
	}

	return result, nil
}

func (rs *redisStore) Ping(ctx context.Context) error {
	resp, err := rs.cli.Ping(ctx).Result()
	if err != nil {
		return fmt.Errorf("ping error: %w", err)
	}
	if resp != "PONG" {
		return fmt.Errorf("unexpected ping response: %s", resp)
	}
	return nil
}

// GetSandboxBySessionID looks up the sandbox bound to the given session ID.
// Underlying Redis: GET session:{sessionID} -> Sandbox Info(JSON).
func (rs *redisStore) GetSandboxBySessionID(ctx context.Context, sessionID string) (*types.SandboxInfo, error) {
	key := rs.sessionKey(sessionID)

	b, err := rs.cli.Get(ctx, key).Bytes()
	if errors.Is(err, redisv9.Nil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("GetSandboxBySessionID: redis GET %s failed: %w", key, err)
	}

	var sandboxRedis types.SandboxInfo
	if err := json.Unmarshal(b, &sandboxRedis); err != nil {
		return nil, fmt.Errorf("GetSandboxBySessionID: unmarshal sandbox failed: %w", err)
	}
	return &sandboxRedis, nil
}

func (rs *redisStore) StoreSandbox(ctx context.Context, sandboxRedis *types.SandboxInfo) error {
	if sandboxRedis == nil {
		return errors.New("StoreSandbox: sandbox is nil")
	}
	if sandboxRedis.ExpiresAt.IsZero() {
		return fmt.Errorf("StoreSandbox: sandbox expired at is zero")
	}
	if sandboxRedis.CreatedAt.IsZero() {
		return errors.New("StoreSandbox: sandbox created at is zero")
	}

	sessionKey := rs.sessionKey(sandboxRedis.SessionID)

	b, err := json.Marshal(sandboxRedis)
	if err != nil {
		return fmt.Errorf("StoreSandbox: marshal sandbox failed: %w", err)
	}

	pipe := rs.cli.Pipeline()
	pipe.SetNX(ctx, sessionKey, b, 0)
	pipe.ZAdd(ctx, rs.expiryIndexKey, redisv9.Z{
		Score:  float64(sandboxRedis.ExpiresAt.Unix()),
		Member: sandboxRedis.SessionID,
	})
	if sandboxRedis.OwnerID != "" {
		pipe.SAdd(ctx, ownerSessionsKey(sandboxRedis.OwnerID), sandboxRedis.SessionID)
	}

	cmder, err := pipe.Exec(ctx)
	if err != nil {
		return fmt.Errorf("StoreSandbox: redis Pipeline EXEC: %w", err)
	}

	if len(cmder) == 0 {
		return errors.New("StoreSandbox: unexpected empty cmder")
	}

	for i, cmd := range cmder {
		if err = cmd.Err(); err != nil {
			return fmt.Errorf("StoreSandbox: EXEC pipeline failed: %w, cmder index: %v", err, i)
		}
	}

	return nil
}

// UpdateSandbox update sandbox obj in redis
// update sandbox object only, do not update expiry and idleExpiry ZSet
func (rs *redisStore) UpdateSandbox(ctx context.Context, sandboxRedis *types.SandboxInfo) error {
	if sandboxRedis == nil {
		return errors.New("UpdateSandbox: sandbox is nil")
	}

	sessionKey := rs.sessionKey(sandboxRedis.SessionID)

	b, err := json.Marshal(sandboxRedis)
	if err != nil {
		return fmt.Errorf("UpdateSandbox: marshal sandbox: %w", err)
	}

	ok, err := rs.cli.SetXX(ctx, sessionKey, b, 0).Result()
	if err != nil {
		return fmt.Errorf("UpdateSandbox: redis SETXX %s: %w", sessionKey, err)
	}

	if !ok {
		return fmt.Errorf("UpdateSandbox: redis SETXX %s, key does not exist", sessionKey)
	}
	return nil
}

func (rs *redisStore) DeleteSandboxBySessionID(ctx context.Context, sessionID string) error {
	sessionKey := rs.sessionKey(sessionID)

	var ownerID string
	existing, err := rs.GetSandboxBySessionID(ctx, sessionID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("DeleteSandboxBySessionID: lookup session %s: %w", sessionID, err)
		}
	} else if existing != nil {
		ownerID = existing.OwnerID
	}

	pipe := rs.cli.Pipeline()
	pipe.Del(ctx, sessionKey)
	pipe.ZRem(ctx, rs.expiryIndexKey, sessionID)
	pipe.ZRem(ctx, rs.idleExpiryIndexKey, sessionID)
	if ownerID != "" {
		pipe.SRem(ctx, ownerSessionsKey(ownerID), sessionID)
	}

	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("DeleteSandboxBySessionID: pipeline EXEC: %w", err)
	}
	return nil
}

var updateSandboxExpiryScript = redisv9.NewScript(updateSandboxExpiryLua)

// UpdateSandboxExpiry atomically verifies that the session is ready and has not
// passed its hard or idle deadline, then updates ExpiresAt on the stored sandbox
// and its expiry index. It returns ErrNotFound when the session is missing, not
// ready, or expired.
func (rs *redisStore) UpdateSandboxExpiry(ctx context.Context, sessionID string, expiresAt time.Time, extendOnly bool) (*types.SandboxInfo, error) {
	if sessionID == "" {
		return nil, errors.New("UpdateSandboxExpiry: sessionID is empty")
	}
	if expiresAt.IsZero() {
		return nil, errors.New("UpdateSandboxExpiry: expiresAt is zero")
	}

	extendFlag := "0"
	if extendOnly {
		extendFlag = "1"
	}
	nowUTC := time.Now().UTC()
	expiresUTC := expiresAt.UTC()
	updatedJSON, err := updateSandboxExpiryScript.Run(
		ctx,
		rs.cli,
		[]string{rs.sessionKey(sessionID), rs.expiryIndexKey, rs.idleExpiryIndexKey},
		sessionID,
		nowUTC.Unix(),
		expiresUTC.Unix(),
		expiresUTC.Format(time.RFC3339Nano),
		extendFlag,
	).Text()
	if err != nil {
		if errors.Is(err, redisv9.Nil) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("UpdateSandboxExpiry: script execution failed for sessionID %s: %w", sessionID, err)
	}

	var sandbox types.SandboxInfo
	if err := json.Unmarshal([]byte(updatedJSON), &sandbox); err != nil {
		return nil, fmt.Errorf("UpdateSandboxExpiry: unmarshal sandbox failed: %w", err)
	}
	return &sandbox, nil
}

// ListActiveSandboxes returns non-expired sandboxes for ownerID, optionally filtered by namespace.
func (rs *redisStore) ListActiveSandboxes(ctx context.Context, ownerID string, namespace string) ([]*types.SandboxInfo, error) {
	if ownerID == "" {
		return nil, errors.New("ListActiveSandboxes: ownerID is empty")
	}
	ids, err := rs.cli.SMembers(ctx, ownerSessionsKey(ownerID)).Result()
	if err != nil {
		return nil, fmt.Errorf("ListActiveSandboxes: SMembers failed: %w", err)
	}

	sandboxes, err := rs.loadSandboxesBySessionIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	return filterAndSortActiveSandboxes(sandboxes, namespace, time.Now()), nil
}

func (rs *redisStore) ListAllActiveSandboxes(ctx context.Context, namespace string) ([]*types.SandboxInfo, error) {
	now := time.Now()
	// Scores have second precision. Include the current second and check the exact expiry below.
	ids, err := rs.cli.ZRangeByScore(ctx, rs.expiryIndexKey, &redisv9.ZRangeBy{
		Min: fmt.Sprintf("%d", now.Unix()),
		Max: "+inf",
	}).Result()
	if err != nil {
		return nil, fmt.Errorf("ListAllActiveSandboxes: ZRangeByScore failed: %w", err)
	}
	sandboxes, err := rs.loadSandboxesBySessionIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	ready := sandboxes[:0]
	for _, sb := range sandboxes {
		if sb.Status == types.SandboxStatusReady {
			ready = append(ready, sb)
		}
	}
	return filterAndSortActiveSandboxes(ready, namespace, now), nil
}

// ListExpiredSandboxes returns up to limit sandboxes expiring at or before the cutoff.
func (rs *redisStore) ListExpiredSandboxes(ctx context.Context, before time.Time, limit int64) ([]*types.SandboxInfo, error) {
	if limit <= 0 {
		return nil, nil
	}

	query := &redisv9.ZRangeBy{
		Min:   "-inf",
		Max:   fmt.Sprintf("%d", before.Unix()),
		Count: limit,
	}
	// Redis orders deadlines within a second by session ID. A live sandbox
	// can precede an expired one, so apply the limit after checking ExpiresAt.
	var expired []*types.SandboxInfo
	for {
		ids, err := rs.cli.ZRangeByScore(ctx, rs.expiryIndexKey, query).Result()
		if err != nil {
			return nil, fmt.Errorf("ListExpiredSandboxes: ZRangeByScore failed: %w", err)
		}
		sandboxes, err := rs.loadSandboxesBySessionIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, sb := range sandboxes {
			if sb.ExpiresAt.After(before) {
				continue
			}
			expired = append(expired, sb)
			if int64(len(expired)) == limit {
				return expired, nil
			}
		}
		if int64(len(ids)) < query.Count {
			return expired, nil
		}
		query.Offset += int64(len(ids))
	}
}

// ListInactiveSandboxes returns up to limit sandboxes whose idle deadline is at
// or before the given time, ordered by deadline.
func (rs *redisStore) ListInactiveSandboxes(ctx context.Context, before time.Time, limit int64) ([]*types.SandboxInfo, error) {
	if limit <= 0 {
		return nil, nil
	}

	maxScore := before.Unix()
	ids, err := rs.cli.ZRangeByScore(ctx, rs.idleExpiryIndexKey, &redisv9.ZRangeBy{
		Min:    "-inf",
		Max:    fmt.Sprintf("%d", maxScore),
		Offset: 0,
		Count:  limit,
	}).Result()
	if err != nil {
		return nil, fmt.Errorf("ListInactiveSandboxes: ZRangeByScore failed: %w", err)
	}

	return rs.loadSandboxesBySessionIDs(ctx, ids)
}

// IsSessionExpired reports whether the session has passed its hard or idle
// deadline at the given time. A session without a hard deadline in the index
// is treated as expired, since it has already been removed.
func (rs *redisStore) IsSessionExpired(ctx context.Context, sessionID string, now time.Time) (bool, error) {
	pipe := rs.cli.Pipeline()
	expiryCmd := pipe.ZScore(ctx, rs.expiryIndexKey, sessionID)
	idleCmd := pipe.ZScore(ctx, rs.idleExpiryIndexKey, sessionID)
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redisv9.Nil) {
		return false, fmt.Errorf("IsSessionExpired: read deadlines for session %s: %w", sessionID, err)
	}

	nowScore := float64(now.Unix())
	expiry, err := expiryCmd.Result()
	if errors.Is(err, redisv9.Nil) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("IsSessionExpired: read expiry for session %s: %w", sessionID, err)
	}
	if expiry <= nowScore {
		return true, nil
	}

	idle, err := idleCmd.Result()
	if errors.Is(err, redisv9.Nil) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("IsSessionExpired: read idle expiry for session %s: %w", sessionID, err)
	}
	return idle <= nowScore, nil
}

// Close releases all resources held by the redis store.
func (rs *redisStore) Close() error {
	return rs.cli.Close()
}

var updateSessionIdleExpiryScript = redisv9.NewScript(updateSessionIdleExpiryLua)

// UpdateSessionLastActivity advances the idle expiry score for a live session.
// It returns ErrNotFound when the session is missing, not ready, or already past
// its hard or idle deadline.
func (rs *redisStore) UpdateSessionLastActivity(ctx context.Context, sessionID string, at time.Time) error {
	if err := validateSessionActivity(sessionID, at); err != nil {
		return fmt.Errorf("UpdateSessionLastActivity: %w", err)
	}
	sandbox, err := rs.GetSandboxBySessionID(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("UpdateSessionLastActivity: session %s: %w", sessionID, err)
	}
	result, err := updateSessionIdleExpiryScript.Run(ctx, rs.cli,
		[]string{rs.sessionKey(sessionID), rs.idleExpiryIndexKey, rs.expiryIndexKey},
		sessionID, sandbox.IdleExpiryTime(at).Unix(), time.Now().Unix()).Int64()
	if err != nil {
		return fmt.Errorf("UpdateSessionLastActivity: update deadline for session %s: %w", sessionID, err)
	}
	if result == 0 {
		return ErrNotFound
	}
	return nil
}
