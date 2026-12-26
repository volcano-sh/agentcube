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

package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/volcano-sh/agentcube/pkg/sandboxproxy"
	"k8s.io/klog/v2"
)

func main() {
	var (
		listenAddress      = flag.String("listen-address", ":443", "TCP address for the sandbox proxy listener")
		stateFile          = flag.String("state-file", "/var/lib/sandbox-pool/sandbox-net-state.json", "Path to the node-local sandbox state JSON file")
		maxConnections     = flag.Int("max-connections", 10000, "Maximum number of active TCP connections")
		dialTimeout        = flag.Duration("dial-timeout", 5*time.Second, "Timeout for connecting to a sandbox VM")
		firstPacketTimeout = flag.Duration("first-packet-timeout", 10*time.Second, "Timeout for receiving routing data")
		maxRoutingHeader   = flag.Int("max-routing-header-bytes", 32*1024, "Maximum size of the HTTP routing headers or TLS ClientHello")
	)
	klog.InitFlags(nil)
	flag.Parse()

	store, err := sandboxproxy.NewFileStore(*stateFile)
	if err != nil {
		klog.Fatalf("Invalid state file configuration: %v", err)
	}
	proxy, err := sandboxproxy.New(sandboxproxy.Config{
		ListenAddress:         *listenAddress,
		MaxConnections:        *maxConnections,
		DialTimeout:           *dialTimeout,
		FirstPacketTimeout:    *firstPacketTimeout,
		MaxRoutingHeaderBytes: *maxRoutingHeader,
	}, store)
	if err != nil {
		klog.Fatalf("Invalid sandbox proxy configuration: %v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := proxy.Run(ctx); err != nil {
		klog.Fatalf("Sandbox proxy stopped with an error: %v", err)
	}
}
