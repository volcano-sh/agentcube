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

package sandboxproxy

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func TestProxyForwardsTCPAndStripsCustomPreface(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	backendPort := backend.Addr().(*net.TCPAddr).Port

	backendDone := make(chan error, 1)
	go func() {
		conn, err := backend.Accept()
		if err != nil {
			backendDone <- err
			return
		}
		defer conn.Close()
		data, err := io.ReadAll(conn)
		if err != nil {
			backendDone <- err
			return
		}
		_, err = conn.Write(append([]byte("reply:"), data...))
		backendDone <- err
	}()

	stateFile := filepath.Join(t.TempDir(), "routes.json")
	state := `[{"vm_ip":"192.0.2.10","veth_ip":"127.0.0.1","vm_port":"49983","sandbox_id":"sandbox-1","status":"running"}]`
	if err := os.WriteFile(stateFile, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileStore(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	proxy, err := New(Config{MaxConnections: 4, FirstPacketTimeout: time.Second}, store)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- proxy.Serve(ctx, listener)
	}()

	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	tcpClient := client.(*net.TCPConn)
	if _, err := tcpClient.Write([]byte(strconv.Itoa(backendPort) + "-sandbox-1\npayload")); err != nil {
		t.Fatal(err)
	}
	if err := tcpClient.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	response, err := io.ReadAll(client)
	_ = client.Close()
	if err != nil {
		t.Fatalf("read proxy response: %v", err)
	}
	if string(response) != "reply:payload" {
		t.Fatalf("unexpected response: %q", response)
	}
	if err := <-backendDone; err != nil {
		t.Fatalf("backend failed: %v", err)
	}

	cancel()
	if err := <-serveDone; err != nil {
		t.Fatalf("proxy serve failed: %v", err)
	}
}

func TestWatchRoutesReloadsStateFileChanges(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "sandbox-net-state.json")
	initial := `[{"veth_ip":"127.0.0.1","sandbox_id":"sandbox-1","status":"running"}]`
	if err := os.WriteFile(stateFile, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := NewFileStore(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	proxy, err := New(Config{}, store)
	if err != nil {
		t.Fatal(err)
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	if err := watcher.Add(filepath.Dir(stateFile)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		proxy.watchRoutes(ctx, watcher)
	}()
	defer func() {
		cancel()
		<-watchDone
	}()

	updated := `[{"veth_ip":"127.0.0.2","sandbox_id":"sandbox-1","status":"running"}]`
	if err := os.WriteFile(stateFile, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}

	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			record, _ := store.Lookup("sandbox-1")
			t.Fatalf("state change was not loaded, current veth_ip is %q", record.VethIP)
		case <-ticker.C:
			record, err := store.Lookup("sandbox-1")
			if err == nil && record.VethIP == "127.0.0.2" {
				return
			}
		}
	}
}
