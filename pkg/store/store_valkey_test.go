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
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redisv9 "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

	t.Run("password not required", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		t.Setenv("VALKEY_PASSWORD_REQUIRED", "false")
		opts, err := makeValkeyOptions()
		assert.NoError(t, err)
		assert.Empty(t, opts.Password)
	})

	t.Run("single address uses a single-node client", func(t *testing.T) {
		// nolint:gosec
		expectedPwd := "test_valkey_pwd"
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		t.Setenv("VALKEY_PASSWORD", expectedPwd)

		opts, err := makeValkeyOptions()
		require.NoError(t, err)
		assert.Equal(t, []string{"127.0.0.1:6379"}, opts.Addrs)
		assert.Equal(t, expectedPwd, opts.Password)

		cli := redisv9.NewUniversalClient(opts)
		defer cli.Close()
		assert.IsType(t, &redisv9.Client{}, cli)
	})

	t.Run("several addresses use a cluster client", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379,127.0.0.1:6380")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")

		opts, err := makeValkeyOptions()
		require.NoError(t, err)
		assert.Equal(t, []string{"127.0.0.1:6379", "127.0.0.1:6380"}, opts.Addrs)

		cli := redisv9.NewUniversalClient(opts)
		defer cli.Close()
		assert.IsType(t, &redisv9.ClusterClient{}, cli)
	})

	t.Run("VALKEY_FORCE_SINGLE keeps the first address", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379,127.0.0.1:6380")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		t.Setenv("VALKEY_FORCE_SINGLE", "true")

		opts, err := makeValkeyOptions()
		require.NoError(t, err)
		assert.Equal(t, []string{"127.0.0.1:6379"}, opts.Addrs)
	})

	t.Run("VALKEY_FORCE_SINGLE invalid value is ignored", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379,127.0.0.1:6380")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		t.Setenv("VALKEY_FORCE_SINGLE", "invalid")

		opts, err := makeValkeyOptions()
		require.NoError(t, err)
		assert.Len(t, opts.Addrs, 2)
	})

	t.Run("addresses are trimmed", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", " 127.0.0.1:6379 , 127.0.0.1:6380")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")

		opts, err := makeValkeyOptions()
		require.NoError(t, err)
		assert.Equal(t, []string{"127.0.0.1:6379", "127.0.0.1:6380"}, opts.Addrs)
	})

	for _, addr := range []string{",127.0.0.1:6379", "127.0.0.1:6379,", "127.0.0.1:6379, ,127.0.0.1:6380", " "} {
		t.Run("empty address is rejected: "+addr, func(t *testing.T) {
			t.Setenv("VALKEY_ADDR", addr)
			t.Setenv("VALKEY_PASSWORD", "test_pwd")
			t.Setenv("VALKEY_FORCE_SINGLE", "true")

			opts, err := makeValkeyOptions()
			assert.Nil(t, opts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "contains an empty address")
		})
	}

	t.Run("VALKEY_DISABLE_CACHE is accepted", func(t *testing.T) {
		t.Setenv("VALKEY_ADDR", "127.0.0.1:6379")
		t.Setenv("VALKEY_PASSWORD", "test_pwd")
		t.Setenv("VALKEY_DISABLE_CACHE", "true")

		opts, err := makeValkeyOptions()
		require.NoError(t, err)
		assert.Equal(t, []string{"127.0.0.1:6379"}, opts.Addrs)
	})
}

// newValkeyTestClient builds the store the same way STORE_TYPE=valkey does.
func newValkeyTestClient(t *testing.T) (*redisStore, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	t.Setenv("VALKEY_ADDR", mr.Addr())
	t.Setenv("VALKEY_PASSWORD", "")
	t.Setenv("VALKEY_PASSWORD_REQUIRED", "false")

	vs, err := initValkeyStore()
	if err != nil {
		t.Fatalf("initValkeyStore failed: %v", err)
	}
	return vs, mr
}

func TestInitValkeyStore_WithPassword(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	mr.RequireAuth("test_valkey_pwd")
	t.Setenv("VALKEY_ADDR", mr.Addr())
	t.Setenv("VALKEY_PASSWORD", "test_valkey_pwd")

	vs, err := initValkeyStore()
	require.NoError(t, err)
	defer vs.Close()

	require.NoError(t, vs.Ping(ctx))

	sb := newTestSandbox("sb-1", "sess-1", time.Now().Add(time.Hour))
	require.NoError(t, vs.StoreSandbox(ctx, sb))
	got, err := vs.GetSandboxBySessionID(ctx, "sess-1")
	require.NoError(t, err)
	assert.Equal(t, "sb-1", got.SandboxID)
	assert.True(t, mr.Exists("session:sess-1"))
}
