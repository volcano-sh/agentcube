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
	"os"
	"strconv"
	"strings"

	redisv9 "github.com/redis/go-redis/v9"
	"k8s.io/klog/v2"
)

// initValkeyStore creates the store from the VALKEY_* environment variables.
// Valkey speaks RESP, so it shares the redis store implementation.
func initValkeyStore() (*redisStore, error) {
	opts, err := makeValkeyOptions()
	if err != nil {
		return nil, fmt.Errorf("make valkey client options failed: %w", err)
	}
	return newRedisStore(redisv9.NewUniversalClient(opts)), nil
}

// makeValkeyOptions creates client options from the VALKEY_* environment variables.
// VALKEY_ADDR may hold a comma-separated list. As before, a single address
// gives a single-node client and several addresses give a cluster client.
// VALKEY_FORCE_SINGLE=true keeps only the first address.
func makeValkeyOptions() (*redisv9.UniversalOptions, error) {
	valkeyAddr := os.Getenv("VALKEY_ADDR")
	if valkeyAddr == "" {
		return nil, fmt.Errorf("missing env var VALKEY_ADDR")
	}

	valkeyPassword := os.Getenv("VALKEY_PASSWORD")
	// Secure-by-default: require non-empty password unless explicitly disabled via VALKEY_PASSWORD_REQUIRED=false.
	if strings.ToLower(os.Getenv("VALKEY_PASSWORD_REQUIRED")) != "false" && valkeyPassword == "" {
		return nil, fmt.Errorf("VALKEY_PASSWORD is required but not set")
	}

	// go-redis falls back to localhost:6379 for an empty address, so reject
	// empty entries instead of connecting somewhere unexpected.
	addrs := strings.Split(valkeyAddr, ",")
	for i, addr := range addrs {
		addrs[i] = strings.TrimSpace(addr)
		if addrs[i] == "" {
			return nil, fmt.Errorf("VALKEY_ADDR %q contains an empty address", valkeyAddr)
		}
	}

	opts := &redisv9.UniversalOptions{
		Addrs:    addrs,
		Password: valkeyPassword,
	}
	if envBool("VALKEY_FORCE_SINGLE") {
		opts.Addrs = opts.Addrs[:1]
		klog.Info("VALKEY_FORCE_SINGLE is set, using a single-node client")
	}
	if os.Getenv("VALKEY_DISABLE_CACHE") != "" {
		klog.Info("VALKEY_DISABLE_CACHE is ignored, the store does not use client-side caching")
	}
	return opts, nil
}

// envBool reports whether the environment variable key parses as true.
func envBool(key string) bool {
	v, err := strconv.ParseBool(os.Getenv(key))
	return err == nil && v
}
