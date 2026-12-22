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
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
)

// TestInitStore covers a successful init and an initRedisStore failure.
func TestInitStore(t *testing.T) {
	t.Run("init redis store", func(t *testing.T) {
		provider = nil
		redisProvider := &redisStore{}
		patches := gomonkey.ApplyFunc(initRedisStore, func() (*redisStore, error) {
			return redisProvider, nil
		})
		defer patches.Reset()

		err := initStore()

		assert.NoError(t, err)
		assert.Same(t, redisProvider, provider, "provider should come from initRedisStore")
	})

	t.Run("return error when initRedisStore fails", func(t *testing.T) {
		provider = nil
		expectedErr := assert.AnError
		patches := gomonkey.ApplyFunc(initRedisStore, func() (*redisStore, error) {
			return nil, expectedErr
		})
		defer patches.Reset()

		err := initStore()

		assert.Error(t, err, "initStore should return error when initRedisStore fails")
		assert.Contains(t, err.Error(), "init redis store failed", "error message should contain redis init failure")
		assert.ErrorIs(t, err, expectedErr, "error should wrap the original initRedisStore error")
		assert.Nil(t, provider, "provider should be nil when init fails")
	})
}
