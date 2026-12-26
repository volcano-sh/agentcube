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
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/volcano-sh/agentcube/pkg/common/types"
)

// Exercise the idle deadline contract on the redis store.
func TestIdleExpiry(t *testing.T) {
	setup := func(t *testing.T) (Store, *miniredis.Miniredis) {
		return newTestRedisClient(t)
	}
	t.Run("initial deadline uses configured or default timeout", func(t *testing.T) {
		for _, timeout := range []time.Duration{0, 30 * time.Second, 24 * time.Hour} {
			t.Run(timeout.String(), func(t *testing.T) {
				client, mr := setup(t)
				t.Cleanup(func() { _ = client.Close() })
				ctx := context.Background()
				sandbox := newTestSandbox("sandbox", "session", time.Now().Add(48*time.Hour))
				sandbox.IdleTimeout = metav1.Duration{Duration: timeout}
				sandbox.CreatedAt = time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
				require.NoError(t, client.StoreSandbox(ctx, sandbox))
				// StoreSandbox leaves the session out of session:idle_expiry until ready.
				_, err := mr.ZScore("session:idle_expiry", sandbox.SessionID)
				require.Error(t, err)

				readyAt := sandbox.CreatedAt.Add(50 * time.Second)
				require.NoError(t, client.UpdateSessionLastActivity(ctx, sandbox.SessionID, readyAt))
				score, err := mr.ZScore("session:idle_expiry", sandbox.SessionID)
				require.NoError(t, err)
				effectiveTimeout := timeout
				if effectiveTimeout == 0 {
					effectiveTimeout = types.DefaultSandboxIdleTimeout
				}
				require.Equal(t, readyAt.Add(effectiveTimeout).Unix(), int64(score))
				data, err := mr.Get("session:" + sandbox.SessionID)
				require.NoError(t, err)
				require.NotContains(t, data, `"lastActivityAt"`)
			})
		}
	})

	t.Run("reconnect advances idle expiry even when no TTL extension is needed", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		sb := newTestSandbox("sandbox", "session", now.Add(time.Hour))
		sb.CreatedAt = now.Add(-590 * time.Second)
		sb.MaxExpiresAt = now.Add(2 * time.Hour)
		sb.IdleTimeout.Duration = 10 * time.Minute
		require.NoError(t, client.StoreSandbox(ctx, sb))
		require.NoError(t, client.UpdateSessionLastActivity(ctx, sb.SessionID, sb.CreatedAt))
		before, err := mr.ZScore("session:idle_expiry", sb.SessionID)
		require.NoError(t, err)
		require.Equal(t, now.Add(10*time.Second).Unix(), int64(before))

		_, err = client.UpdateSandboxExpiry(ctx, sb.SessionID, now.Add(5*time.Minute), true)
		require.NoError(t, err)
		require.NoError(t, client.UpdateSessionLastActivity(ctx, sb.SessionID, now))
		after, err := mr.ZScore("session:idle_expiry", sb.SessionID)
		require.NoError(t, err)
		require.Equal(t, now.Add(10*time.Minute).Unix(), int64(after))
		got, err := client.GetSandboxBySessionID(ctx, sb.SessionID)
		require.NoError(t, err)
		require.Equal(t, sb.ExpiresAt, got.ExpiresAt)
		require.Equal(t, sb.MaxExpiresAt, got.MaxExpiresAt)
	})

	t.Run("long timeouts cannot starve eligible sessions", func(t *testing.T) {
		client, _ := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		for i := 0; i < 100; i++ {
			id := fmt.Sprintf("long-timeout-%03d", i)
			sandbox := newTestSandbox(id, id, now.Add(48*time.Hour))
			sandbox.IdleTimeout = metav1.Duration{Duration: 24 * time.Hour}
			sandbox.CreatedAt = now.Add(-3 * time.Hour)
			require.NoError(t, client.StoreSandbox(ctx, sandbox))
			require.NoError(t, client.UpdateSessionLastActivity(ctx, id, now.Add(-2*time.Hour)))
		}
		eligible := newTestSandbox("eligible", "eligible", now.Add(time.Hour))
		eligible.IdleTimeout = metav1.Duration{Duration: 5 * time.Minute}
		eligible.CreatedAt = now.Add(-2 * time.Hour)
		require.NoError(t, client.StoreSandbox(ctx, eligible))
		require.NoError(t, client.UpdateSessionLastActivity(ctx, eligible.SessionID, now.Add(-time.Hour)))
		for i := 0; i < 3; i++ {
			results, err := client.ListInactiveSandboxes(ctx, now, 100)
			require.NoError(t, err)
			require.Len(t, results, 1)
			require.Equal(t, eligible.SessionID, results[0].SessionID)
		}
	})

	t.Run("inclusive cutoff, no revival and cleanup", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		sandbox := newTestSandbox("sandbox", "session", now.Add(time.Hour))
		sandbox.CreatedAt = now.Add(-types.DefaultSandboxIdleTimeout)
		require.NoError(t, client.StoreSandbox(ctx, sandbox))
		original, err := mr.Get("session:" + sandbox.SessionID)
		require.NoError(t, err)
		require.NoError(t, client.UpdateSessionLastActivity(ctx, sandbox.SessionID, now.Add(-types.DefaultSandboxIdleTimeout)))
		results, err := client.ListInactiveSandboxes(ctx, now, 1)
		require.NoError(t, err)
		require.Len(t, results, 1)
		// Once the idle deadline is reached, activity must not revive the session.
		require.ErrorIs(t, client.UpdateSessionLastActivity(ctx, sandbox.SessionID, now), ErrNotFound)
		score, err := mr.ZScore("session:idle_expiry", sandbox.SessionID)
		require.NoError(t, err)
		require.Equal(t, now.Unix(), int64(score))
		results, err = client.ListInactiveSandboxes(ctx, now, 1)
		require.NoError(t, err)
		require.Len(t, results, 1)
		updated, err := mr.Get("session:" + sandbox.SessionID)
		require.NoError(t, err)
		require.Equal(t, original, updated)
		results, err = client.ListExpiredSandboxes(ctx, now, 1)
		require.NoError(t, err)
		require.Empty(t, results)
		for _, limit := range []int64{0, -1} {
			results, err = client.ListInactiveSandboxes(ctx, now.Add(time.Hour), limit)
			require.NoError(t, err)
			require.Empty(t, results)
		}
		require.NoError(t, client.DeleteSandboxBySessionID(ctx, sandbox.SessionID))
		_, err = mr.ZScore("session:idle_expiry", sandbox.SessionID)
		require.Error(t, err)
		require.ErrorIs(t, client.UpdateSessionLastActivity(ctx, sandbox.SessionID, now), ErrNotFound)
		_, err = mr.ZScore("session:idle_expiry", sandbox.SessionID)
		require.Error(t, err, "updating a deleted session must not recreate its index entry")
		require.Error(t, client.UpdateSessionLastActivity(ctx, "", now))
		require.Error(t, client.UpdateSessionLastActivity(ctx, "session", time.Time{}))
	})

	t.Run("concurrent activity and metadata updates preserve latest deadline", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		sandbox := newTestSandbox("sandbox", "session", time.Now().Add(48*time.Hour))
		sandbox.IdleTimeout = metav1.Duration{Duration: 5 * time.Minute}
		require.NoError(t, client.StoreSandbox(ctx, sandbox))
		base := time.Now().UTC().Add(time.Hour)
		const requests = 16
		errs := make(chan error, requests+1)
		var wg sync.WaitGroup
		for i := 0; i < requests; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs <- client.UpdateSessionLastActivity(ctx, sandbox.SessionID, base.Add(time.Duration(i)*time.Second))
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			stale := *sandbox
			stale.Name = "updated"
			errs <- client.UpdateSandbox(ctx, &stale)
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		// An older request arriving last must not move the deadline backward.
		require.NoError(t, client.UpdateSessionLastActivity(ctx, sandbox.SessionID, base))
		stored, err := client.GetSandboxBySessionID(ctx, sandbox.SessionID)
		require.NoError(t, err)
		require.Equal(t, "updated", stored.Name)
		require.True(t, sandbox.ExpiresAt.Equal(stored.ExpiresAt))
		score, err := mr.ZScore("session:idle_expiry", sandbox.SessionID)
		require.NoError(t, err)
		want := base.Add((requests - 1) * time.Second).Add(sandbox.IdleTimeout.Duration)
		require.Equal(t, want.Unix(), int64(score))
	})

	t.Run("rejects zero CreatedAt", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		sandbox := newTestSandbox("sandbox", "session", time.Now().Add(time.Hour))
		sandbox.CreatedAt = time.Time{}
		require.Error(t, client.StoreSandbox(context.Background(), sandbox))
		require.False(t, mr.Exists("session:"+sandbox.SessionID))
		_, err := mr.ZScore("session:idle_expiry", sandbox.SessionID)
		require.Error(t, err)
	})

	t.Run("idle timeout starts when initialized after provisioning", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		createdAt := time.Now().UTC().Add(-50 * time.Second).Truncate(time.Second)
		sandbox := newTestSandbox("sandbox", "creating-session", createdAt.Add(time.Hour))
		sandbox.CreatedAt = createdAt
		sandbox.Status = "creating"
		sandbox.IdleTimeout = metav1.Duration{Duration: 30 * time.Second}
		require.NoError(t, client.StoreSandbox(ctx, sandbox))

		// Hard expiry is indexed, but idle expiry is not while creating.
		_, err := mr.ZScore("session:idle_expiry", sandbox.SessionID)
		require.Error(t, err)
		results, err := client.ListInactiveSandboxes(ctx, time.Now().UTC(), 10)
		require.NoError(t, err)
		require.Empty(t, results)

		// Once ready, idle timeout starts from the ready timestamp.
		readyAt := createdAt.Add(50 * time.Second)
		sandbox.Status = "ready"
		require.NoError(t, client.UpdateSandbox(ctx, sandbox))
		require.NoError(t, client.UpdateSessionLastActivity(ctx, sandbox.SessionID, readyAt))
		score, err := mr.ZScore("session:idle_expiry", sandbox.SessionID)
		require.NoError(t, err)
		require.Equal(t, readyAt.Add(30*time.Second).Unix(), int64(score))
		results, err = client.ListInactiveSandboxes(ctx, readyAt.Add(29*time.Second), 10)
		require.NoError(t, err)
		require.Empty(t, results)
		results, err = client.ListInactiveSandboxes(ctx, readyAt.Add(30*time.Second), 10)
		require.NoError(t, err)
		require.Len(t, results, 1)
		require.Equal(t, sandbox.SessionID, results[0].SessionID)
	})
}

// Expired sessions must stay expired: activity and TTL updates cannot move
// their deadlines once the session is past its hard or idle deadline.
func TestExpiredSessionsCannotBeRevived(t *testing.T) {
	setup := func(t *testing.T) (Store, *miniredis.Miniredis) {
		return newTestRedisClient(t)
	}
	// storeReady stores a ready session with the given hard deadline and,
	// when idleDeadline is not zero, the given idle deadline.
	storeReady := func(t *testing.T, client Store, mr *miniredis.Miniredis, id string, expiresAt, idleDeadline time.Time) *types.SandboxInfo {
		t.Helper()
		sandbox := newTestSandbox(id, id, expiresAt)
		sandbox.CreatedAt = time.Now().UTC().Add(-time.Hour)
		require.NoError(t, client.StoreSandbox(context.Background(), sandbox))
		if !idleDeadline.IsZero() {
			_, err := mr.ZAdd("session:idle_expiry", float64(idleDeadline.Unix()), id)
			require.NoError(t, err)
		}
		return sandbox
	}
	requireScore := func(t *testing.T, mr *miniredis.Miniredis, key, id string, want time.Time) {
		t.Helper()
		score, err := mr.ZScore(key, id)
		require.NoError(t, err)
		require.Equal(t, want.Unix(), int64(score))
	}

	t.Run("activity after the idle deadline is rejected", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC()
		idleDeadline := now.Add(-time.Second)
		storeReady(t, client, mr, "idle", now.Add(time.Hour), idleDeadline)

		require.ErrorIs(t, client.UpdateSessionLastActivity(ctx, "idle", now), ErrNotFound)
		requireScore(t, mr, "session:idle_expiry", "idle", idleDeadline)
	})

	t.Run("activity after the hard deadline is rejected", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC()
		storeReady(t, client, mr, "hard", now.Add(-time.Second), time.Time{})

		require.ErrorIs(t, client.UpdateSessionLastActivity(ctx, "hard", now), ErrNotFound)
		_, err := mr.ZScore("session:idle_expiry", "hard")
		require.Error(t, err, "an expired session must not get an idle deadline")
	})

	t.Run("activity for a session that is not ready is rejected", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		sandbox := newTestSandbox("creating", "creating", time.Now().Add(time.Hour))
		sandbox.Status = "creating"
		require.NoError(t, client.StoreSandbox(ctx, sandbox))

		require.ErrorIs(t, client.UpdateSessionLastActivity(ctx, "creating", time.Now()), ErrNotFound)
		_, err := mr.ZScore("session:idle_expiry", "creating")
		require.Error(t, err)
	})

	t.Run("activity before the idle deadline advances it", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC()
		storeReady(t, client, mr, "live", now.Add(time.Hour), now.Add(time.Minute))

		require.NoError(t, client.UpdateSessionLastActivity(ctx, "live", now))
		requireScore(t, mr, "session:idle_expiry", "live", now.Add(types.DefaultSandboxIdleTimeout))
	})

	t.Run("TTL update after the idle deadline is rejected", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC()
		sandbox := storeReady(t, client, mr, "idle-ttl", now.Add(time.Hour), now.Add(-time.Second))

		for _, extendOnly := range []bool{false, true} {
			_, err := client.UpdateSandboxExpiry(ctx, "idle-ttl", now.Add(2*time.Hour), extendOnly)
			require.ErrorIs(t, err, ErrNotFound)
		}
		requireScore(t, mr, "session:expiry", "idle-ttl", sandbox.ExpiresAt)
		stored, err := client.GetSandboxBySessionID(ctx, "idle-ttl")
		require.NoError(t, err)
		require.True(t, sandbox.ExpiresAt.Equal(stored.ExpiresAt))
	})

	t.Run("TTL update after the hard deadline is rejected", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC()
		sandbox := storeReady(t, client, mr, "hard-ttl", now.Add(-time.Second), time.Time{})

		_, err := client.UpdateSandboxExpiry(ctx, "hard-ttl", now.Add(time.Hour), false)
		require.ErrorIs(t, err, ErrNotFound)
		requireScore(t, mr, "session:expiry", "hard-ttl", sandbox.ExpiresAt)
	})

	t.Run("TTL update for a session that is not ready is rejected", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		expiresAt := time.Now().UTC().Add(time.Hour)
		sandbox := newTestSandbox("creating-ttl", "creating-ttl", expiresAt)
		sandbox.Status = "creating"
		require.NoError(t, client.StoreSandbox(ctx, sandbox))

		_, err := client.UpdateSandboxExpiry(ctx, "creating-ttl", expiresAt.Add(time.Hour), false)
		require.ErrorIs(t, err, ErrNotFound)
		requireScore(t, mr, "session:expiry", "creating-ttl", expiresAt)
	})

	t.Run("TTL update before both deadlines succeeds", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC()
		storeReady(t, client, mr, "live-ttl", now.Add(time.Hour), now.Add(time.Minute))

		newExpiresAt := now.Add(2 * time.Hour)
		updated, err := client.UpdateSandboxExpiry(ctx, "live-ttl", newExpiresAt, false)
		require.NoError(t, err)
		require.Equal(t, newExpiresAt.Unix(), updated.ExpiresAt.Unix())
		requireScore(t, mr, "session:expiry", "live-ttl", newExpiresAt)
	})

	t.Run("IsSessionExpired", func(t *testing.T) {
		client, mr := setup(t)
		t.Cleanup(func() { _ = client.Close() })
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		storeReady(t, client, mr, "live", now.Add(time.Hour), now.Add(time.Minute))
		storeReady(t, client, mr, "no-idle", now.Add(time.Hour), time.Time{})
		storeReady(t, client, mr, "idle-at-now", now.Add(time.Hour), now)
		storeReady(t, client, mr, "hard-at-now", now, now.Add(time.Minute))

		for id, want := range map[string]bool{
			"live":        false,
			"no-idle":     false,
			"idle-at-now": true,
			"hard-at-now": true,
			"missing":     true,
		} {
			expired, err := client.IsSessionExpired(ctx, id, now)
			require.NoError(t, err, id)
			require.Equal(t, want, expired, id)
		}
	})
}
