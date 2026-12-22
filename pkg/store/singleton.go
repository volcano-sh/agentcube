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
	"fmt"
	"sync"

	"k8s.io/klog/v2"
)

var (
	initStoreOnce = &sync.Once{}
	provider      Store
)

// Storage returns the store singleton. It works with Redis and with
// Redis-compatible servers such as Valkey, configured by:
// REDIS_ADDR:              server address, required
// REDIS_PASSWORD:          server password, required unless REDIS_PASSWORD_REQUIRED=false
// REDIS_PASSWORD_REQUIRED: set to false to allow an empty password, optional
func Storage() Store {
	initStoreOnce.Do(func() {
		err := initStore()
		if err != nil {
			klog.Fatalf("init store failed: %v", err)
		}
	})
	return provider
}

func initStore() error {
	redisProvider, err := initRedisStore()
	if err != nil {
		return fmt.Errorf("init redis store failed: %w", err)
	}
	provider = redisProvider
	klog.Info("init redis store successfully")
	return nil
}
