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
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/valkey-io/valkey-go"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

type valkeyStore struct {
	cli                valkey.Client
	sessionPrefix      string
	expiryIndexKey     string
	idleExpiryIndexKey string
}

// initValkeyStore init valkey store client
func initValkeyStore() (*valkeyStore, error) {
	clientOpts, err := makeValkeyOptions()
	if err != nil {
		return nil, fmt.Errorf("make valkey client options failed: %w", err)
	}

	client, err := valkey.NewClient(*clientOpts)
	if err != nil {
		return nil, fmt.Errorf("create valkey client failed: %w", err)
	}
	return &valkeyStore{
		cli:                client,
		sessionPrefix:      "session:",
		expiryIndexKey:     "session:expiry",
		idleExpiryIndexKey: "session:idle_expiry",
	}, nil
}

// makeValkeyOptions creates valkey ClientOption from environment variables
func makeValkeyOptions() (*valkey.ClientOption, error) {
	valkeyAddr := os.Getenv("VALKEY_ADDR")
	if valkeyAddr == "" {
		return nil, fmt.Errorf("missing env var VALKEY_ADDR")
	}

	valkeyPassword := os.Getenv("VALKEY_PASSWORD")
	// Secure-by-default: require non-empty password unless explicitly disabled via VALKEY_PASSWORD_REQUIRED=false.
	if strings.ToLower(os.Getenv("VALKEY_PASSWORD_REQUIRED")) != "false" && valkeyPassword == "" {
		return nil, fmt.Errorf("VALKEY_PASSWORD is required but not set")
	}

	valkeyClientOptions := &valkey.ClientOption{
		InitAddress: strings.Split(valkeyAddr, ","),
		Password:    valkeyPassword,
	}
	valkeyDisableCache := os.Getenv("VALKEY_DISABLE_CACHE")
	if valkeyDisableCache != "" {
		disableCache, err := strconv.ParseBool(valkeyDisableCache)
		if err == nil && disableCache {
			valkeyClientOptions.DisableCache = true
			klog.Info("valkeyClientOptions DisableCache is set to true")
		}
	}
	valkeyForceSingle := os.Getenv("VALKEY_FORCE_SINGLE")
	if valkeyForceSingle != "" {
		forceSingleCache, err := strconv.ParseBool(valkeyForceSingle)
		if err == nil && forceSingleCache {
			valkeyClientOptions.ForceSingleClient = true
			klog.Info("valkeyClientOptions ForceSingleClient is set to true")
		}
	}
	return valkeyClientOptions, nil
}

// sessionKey make sessionKey by sessionID
func (vs *valkeyStore) sessionKey(sessionID string) string {
	return vs.sessionPrefix + sessionID
}

// loadSandboxesBySessionIDs loads sandbox objects for the given session IDs.
func (vs *valkeyStore) loadSandboxesBySessionIDs(ctx context.Context, sessionIDs []string) ([]*types.SandboxInfo, []string, error) {
	if len(sessionIDs) == 0 {
		return nil, nil, nil
	}

	commands := make(valkey.Commands, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		commands = append(commands, vs.cli.B().Get().Key(vs.sessionKey(sessionID)).Build())
	}

	responses := vs.cli.DoMulti(ctx, commands...)
	sandboxResults := make([]*types.SandboxInfo, 0, len(responses))
	var orphanedIDs []string
	for i, resp := range responses {
		b, err := resp.AsBytes()
		if err != nil {
			if valkey.IsValkeyNil(err) {
				orphanedIDs = append(orphanedIDs, sessionIDs[i])
				continue
			}
			return nil, nil, fmt.Errorf("loadSandboxesBySessionIDs: Valkey GET failed for sessionID %s: %w", sessionIDs[i], err)
		}
		if len(b) == 0 {
			continue
		}
		var sandboxRedis types.SandboxInfo
		if err = json.Unmarshal(b, &sandboxRedis); err != nil {
			return nil, nil, fmt.Errorf("unmarshal sandbox failed: %w, index: %v, sessionID: %v", err, i, sessionIDs[i])
		}
		sandboxResults = append(sandboxResults, &sandboxRedis)
	}

	return sandboxResults, orphanedIDs, nil
}

func (vs *valkeyStore) loadGCCandidates(ctx context.Context, sessionIDs []string) ([]*types.SandboxInfo, error) {
	sandboxes, orphanedIDs, err := vs.loadSandboxesBySessionIDs(ctx, sessionIDs)
	if err != nil {
		return nil, err
	}
	vs.removeOrphanedIndexEntries(ctx, orphanedIDs)
	return sandboxes, nil
}

func (vs *valkeyStore) removeOrphanedIndexEntries(ctx context.Context, sessionIDs []string) {
	if len(sessionIDs) == 0 {
		return
	}

	commands := valkey.Commands{
		vs.cli.B().Zrem().Key(vs.expiryIndexKey).Member(sessionIDs...).Build(),
		vs.cli.B().Zrem().Key(vs.idleExpiryIndexKey).Member(sessionIDs...).Build(),
	}
	for _, resp := range vs.cli.DoMulti(ctx, commands...) {
		if err := resp.Error(); err != nil {
			klog.Warningf("failed to remove %d orphaned session index entries: %v", len(sessionIDs), err)
			return
		}
	}
	klog.Infof("removed %d orphaned session index entries", len(sessionIDs))
}

// Ping check valkey store available or not
func (vs *valkeyStore) Ping(ctx context.Context) error {
	resp, err := vs.cli.Do(ctx, vs.cli.B().Ping().Build()).ToString()
	if err != nil {
		return fmt.Errorf("ping error: %w", err)
	}
	if resp != "PONG" {
		return fmt.Errorf("unexpected ping response: %s", resp)
	}
	return nil
}

// GetSandboxBySessionID get the sandbox by session ID
func (vs *valkeyStore) GetSandboxBySessionID(ctx context.Context, sessionID string) (*types.SandboxInfo, error) {
	key := vs.sessionKey(sessionID)

	b, err := vs.cli.Do(ctx, vs.cli.B().Get().Key(key).Build()).AsBytes()
	if err != nil {
		if valkey.IsValkeyNil(err) {
			// sandbox not found by session id
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("GetSandboxBySessionID: valkey GET %s: %w", key, err)
	}

	var sandboxRedis types.SandboxInfo
	if err := json.Unmarshal(b, &sandboxRedis); err != nil {
		return nil, fmt.Errorf("GetSandboxBySessionID: unmarshal sandbox failed: %w", err)
	}
	return &sandboxRedis, nil
}

// StoreSandbox store sandbox into storage
func (vs *valkeyStore) StoreSandbox(ctx context.Context, sandboxStore *types.SandboxInfo) error {
	if sandboxStore == nil {
		return errors.New("StoreSandbox: sandbox is nil")
	}

	if sandboxStore.ExpiresAt.IsZero() {
		return fmt.Errorf("StoreSandbox: sandbox expires time is zero")
	}
	if sandboxStore.CreatedAt.IsZero() {
		return errors.New("StoreSandbox: sandbox created time is zero")
	}

	sessionKey := vs.sessionKey(sandboxStore.SessionID)
	b, err := json.Marshal(sandboxStore)
	if err != nil {
		return fmt.Errorf("StoreSandbox: marshal sandbox: %w", err)
	}

	commands := make(valkey.Commands, 0, 4)
	commands = append(commands, vs.cli.B().Setnx().Key(sessionKey).Value(string(b)).Build())
	commands = append(commands, vs.cli.B().Zadd().Key(vs.expiryIndexKey).ScoreMember().
		ScoreMember(float64(sandboxStore.ExpiresAt.Unix()), sandboxStore.SessionID).Build())
	if sandboxStore.OwnerID != "" {
		commands = append(commands, vs.cli.B().Sadd().Key(ownerSessionsKey(sandboxStore.OwnerID)).Member(sandboxStore.SessionID).Build())
	}

	for i, resp := range vs.cli.DoMulti(ctx, commands...) {
		if err = resp.Error(); err != nil {
			return fmt.Errorf("StoreSandbox: DoMulti failed: %w, command index: %v", err, i)
		}
	}

	return nil
}

// UpdateSandbox update sandbox obj in valkey
// update sandbox object only, do not update expiry and idleExpiry ZSet
func (vs *valkeyStore) UpdateSandbox(ctx context.Context, sandboxStore *types.SandboxInfo) error {
	if sandboxStore == nil {
		return errors.New("UpdateSandbox: sandbox is nil")
	}

	sessionKey := vs.sessionKey(sandboxStore.SessionID)

	b, err := json.Marshal(sandboxStore)
	if err != nil {
		return fmt.Errorf("UpdateSandbox: marshal sandbox failed: %w", err)
	}

	msg, err := vs.cli.Do(ctx, vs.cli.B().Set().Key(sessionKey).Value(string(b)).Xx().Build()).ToString()
	if err != nil && !valkey.IsValkeyNil(err) {
		return fmt.Errorf("UpdateSandbox: valkey SETXX %s failed: %w", sessionKey, err)
	}
	if msg != "OK" {
		return fmt.Errorf("UpdateSandbox: valkey SETXX %s, key not exists", sessionKey)
	}
	return nil
}

// DeleteSandboxBySessionID delete sandbox by session ID
func (vs *valkeyStore) DeleteSandboxBySessionID(ctx context.Context, sessionID string) error {
	sessionKey := vs.sessionKey(sessionID)

	var ownerID string
	existing, err := vs.GetSandboxBySessionID(ctx, sessionID)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("DeleteSandboxBySessionID: lookup session %s: %w", sessionID, err)
		}
	} else if existing != nil {
		ownerID = existing.OwnerID
	}

	commands := make(valkey.Commands, 0, 4)
	commands = append(commands, vs.cli.B().Del().Key(sessionKey).Build())
	commands = append(commands, vs.cli.B().Zrem().Key(vs.expiryIndexKey).Member(sessionID).Build())
	commands = append(commands, vs.cli.B().Zrem().Key(vs.idleExpiryIndexKey).Member(sessionID).Build())
	if ownerID != "" {
		commands = append(commands, vs.cli.B().Srem().Key(ownerSessionsKey(ownerID)).Member(sessionID).Build())
	}

	for i, resp := range vs.cli.DoMulti(ctx, commands...) {
		if err := resp.Error(); err != nil {
			return fmt.Errorf("DeleteSandboxBySessionID: DoMulti failed: %w, command index: %v", err, i)
		}
	}
	return nil
}

var updateValkeySandboxExpiryScript = valkey.NewLuaScript(updateSandboxExpiryLua)

// UpdateSandboxExpiry atomically verifies that the session has not expired
// and updates ExpiresAt on the stored sandbox and its expiry index.
func (vs *valkeyStore) UpdateSandboxExpiry(ctx context.Context, sessionID string, expiresAt time.Time, extendOnly bool) (*types.SandboxInfo, error) {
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
	updatedJSON, err := updateValkeySandboxExpiryScript.Exec(
		ctx,
		vs.cli,
		[]string{vs.sessionKey(sessionID), vs.expiryIndexKey},
		[]string{
			sessionID,
			strconv.FormatInt(nowUTC.Unix(), 10),
			strconv.FormatInt(expiresUTC.Unix(), 10),
			expiresUTC.Format(time.RFC3339Nano),
			extendFlag,
		},
	).ToString()
	if err != nil {
		if valkey.IsValkeyNil(err) {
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
func (vs *valkeyStore) ListActiveSandboxes(ctx context.Context, ownerID string, namespace string) ([]*types.SandboxInfo, error) {
	if ownerID == "" {
		return nil, errors.New("ListActiveSandboxes: ownerID is empty")
	}
	ids, err := vs.cli.Do(ctx, vs.cli.B().Smembers().Key(ownerSessionsKey(ownerID)).Build()).AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("ListActiveSandboxes: SMembers failed: %w", err)
	}

	sandboxes, _, err := vs.loadSandboxesBySessionIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	return filterAndSortActiveSandboxes(sandboxes, namespace, time.Now()), nil
}

// ListExpiredSandboxes returns up to limit sandboxes with ExpiresAt before the given time
func (vs *valkeyStore) ListExpiredSandboxes(ctx context.Context, before time.Time, limit int64) ([]*types.SandboxInfo, error) {
	if limit <= 0 {
		return nil, nil
	}

	maxScore := before.Unix()
	ids, err := vs.cli.Do(ctx, vs.cli.B().Zrangebyscore().Key(vs.expiryIndexKey).Min("-inf").Max(fmt.Sprintf("%d", maxScore)).Limit(0, limit).Build()).AsStrSlice()

	if err != nil {
		return nil, fmt.Errorf("ListExpiredSandboxes: ZRangeByScore failed: %w", err)
	}

	return vs.loadGCCandidates(ctx, ids)
}

// ListInactiveSandboxes returns up to limit sandboxes whose idle deadline is at
// or before the given time, ordered by deadline.
func (vs *valkeyStore) ListInactiveSandboxes(ctx context.Context, before time.Time, limit int64) ([]*types.SandboxInfo, error) {
	if limit <= 0 {
		return nil, nil
	}

	maxScore := before.Unix()
	ids, err := vs.cli.Do(ctx,
		vs.cli.B().Zrangebyscore().Key(vs.idleExpiryIndexKey).
			Min("-inf").Max(fmt.Sprintf("%d", maxScore)).
			Limit(0, limit).Build(),
	).AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("ListInactiveSandboxes: ZRangeByScore failed: %w", err)
	}

	return vs.loadGCCandidates(ctx, ids)
}

// Close releases all resources held by the valkey store.
func (vs *valkeyStore) Close() error {
	vs.cli.Close()
	return nil
}

var updateValkeySessionIdleExpiryScript = valkey.NewLuaScript(updateSessionIdleExpiryLua)

// UpdateSessionLastActivity advances the idle expiry score for an existing session.
func (vs *valkeyStore) UpdateSessionLastActivity(ctx context.Context, sessionID string, at time.Time) error {
	if err := validateSessionActivity(sessionID, at); err != nil {
		return fmt.Errorf("UpdateSessionLastActivity: %w", err)
	}
	sandbox, err := vs.GetSandboxBySessionID(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("UpdateSessionLastActivity: session %s: %w", sessionID, err)
	}
	result, err := updateValkeySessionIdleExpiryScript.Exec(ctx, vs.cli,
		[]string{vs.sessionKey(sessionID), vs.idleExpiryIndexKey},
		[]string{sessionID, strconv.FormatInt(sandbox.IdleExpiryTime(at).Unix(), 10)}).AsInt64()
	if err != nil {
		return fmt.Errorf("UpdateSessionLastActivity: update deadline for session %s: %w", sessionID, err)
	}
	if result == 0 {
		return ErrNotFound
	}
	return nil
}
