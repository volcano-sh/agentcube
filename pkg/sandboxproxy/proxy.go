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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/klog/v2"
)

const routeReloadDebounce = 100 * time.Millisecond

// Config contains listener and connection settings.
type Config struct {
	ListenAddress         string
	MaxConnections        int
	DialTimeout           time.Duration
	FirstPacketTimeout    time.Duration
	MaxRoutingHeaderBytes int
}

// Proxy accepts routed TCP connections and relays them to sandbox VMs.
type Proxy struct {
	config Config
	store  *FileStore

	mu          sync.Mutex
	connections map[net.Conn]struct{}
}

// New creates a sandbox proxy with validated defaults.
func New(config Config, store *FileStore) (*Proxy, error) {
	if store == nil {
		return nil, fmt.Errorf("route store cannot be nil")
	}
	if config.ListenAddress == "" {
		config.ListenAddress = ":443"
	}
	if config.MaxConnections <= 0 {
		config.MaxConnections = 10000
	}
	if config.DialTimeout <= 0 {
		config.DialTimeout = 5 * time.Second
	}
	if config.FirstPacketTimeout <= 0 {
		config.FirstPacketTimeout = 10 * time.Second
	}
	if config.MaxRoutingHeaderBytes <= 0 {
		config.MaxRoutingHeaderBytes = 32 * 1024
	}
	if config.MaxRoutingHeaderBytes < 1024 {
		return nil, fmt.Errorf("max routing header bytes must be at least 1024")
	}
	return &Proxy{config: config, store: store, connections: make(map[net.Conn]struct{})}, nil
}

// Run watches the state directory, loads routes, and listens for connections.
func (p *Proxy) Run(ctx context.Context) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create sandbox state watcher: %w", err)
	}
	defer watcher.Close()

	stateDir := filepath.Dir(p.store.path)
	if err := watcher.Add(stateDir); err != nil {
		return fmt.Errorf("watch sandbox state directory %q: %w", stateDir, err)
	}
	if err := p.store.Reload(); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("load sandbox routes: %w", err)
		}
		klog.Infof("Sandbox state file %q does not exist yet; waiting for it to be created", p.store.path)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	listener, err := net.Listen("tcp", p.config.ListenAddress)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", p.config.ListenAddress, err)
	}
	defer listener.Close()

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		p.watchRoutes(runCtx, watcher)
	}()
	klog.Infof("Sandbox proxy listening on %s", listener.Addr())
	err = p.Serve(runCtx, listener)
	cancel()
	<-watchDone
	return err
}

func (p *Proxy) watchRoutes(ctx context.Context, watcher *fsnotify.Watcher) {
	stateFile := filepath.Base(p.store.path)
	var reloadTimer *time.Timer
	var reloadTimerC <-chan time.Time
	defer func() {
		if reloadTimer != nil {
			reloadTimer.Stop()
		}
	}()

	scheduleReload := func() {
		if reloadTimer == nil {
			reloadTimer = time.NewTimer(routeReloadDebounce)
		} else {
			if !reloadTimer.Stop() {
				select {
				case <-reloadTimer.C:
				default:
				}
			}
			reloadTimer.Reset(routeReloadDebounce)
		}
		reloadTimerC = reloadTimer.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if filepath.Base(event.Name) != stateFile {
				continue
			}
			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) != 0 {
				scheduleReload()
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			klog.Errorf("Sandbox state file watcher error: %v", err)
		case <-reloadTimerC:
			reloadTimerC = nil
			if err := p.store.Reload(); err != nil {
				klog.Errorf("Failed to reload sandbox routes after %s change: %v", stateFile, err)
			}
		}
	}
}

// Serve accepts connections on listener until the context is cancelled.
func (p *Proxy) Serve(ctx context.Context, listener net.Listener) error {
	stopListener := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
		case <-stopListener:
		}
	}()
	defer close(stopListener)

	var workers sync.WaitGroup
	defer func() {
		p.mu.Lock()
		for conn := range p.connections {
			_ = conn.Close()
		}
		p.mu.Unlock()
		workers.Wait()
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept connection: %w", err)
		}
		p.mu.Lock()
		if len(p.connections) >= p.config.MaxConnections {
			p.mu.Unlock()
			_ = conn.Close()
			continue
		}
		p.connections[conn] = struct{}{}
		p.mu.Unlock()

		workers.Add(1)
		go func(client net.Conn) {
			defer workers.Done()
			defer func() {
				p.mu.Lock()
				delete(p.connections, client)
				p.mu.Unlock()
				_ = client.Close()
			}()
			p.handleConnection(ctx, client)
		}(conn)
	}
}

func (p *Proxy) handleConnection(ctx context.Context, client net.Conn) {
	_ = client.SetReadDeadline(time.Now().Add(p.config.FirstPacketTimeout))
	reader := bufio.NewReaderSize(client, 4096)
	target, err := identifyRoute(reader, p.config.MaxRoutingHeaderBytes)
	if err != nil {
		klog.V(4).Infof("Rejected sandbox proxy connection from %s: %v", client.RemoteAddr(), err)
		return
	}
	_ = client.SetReadDeadline(time.Time{})

	record, err := p.store.Lookup(target.sandboxID)
	if err != nil {
		klog.V(4).Infof("No route for sandbox %q port %s: %v", target.sandboxID, portAsString(target.port), err)
		return
	}

	dialCtx, cancel := context.WithTimeout(ctx, p.config.DialTimeout)
	defer cancel()
	backend, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", net.JoinHostPort(record.VethIP, strconv.Itoa(int(target.port))))
	if err != nil {
		klog.Warningf("Failed to connect to sandbox %q at %s:%d: %v", target.sandboxID, record.VethIP, target.port, err)
		return
	}
	defer backend.Close()

	if err := relay(backend, client, target.stream); err != nil {
		klog.V(4).Infof("Sandbox proxy connection to %q ended: %v", target.sandboxID, err)
	}
}

func relay(backend, client net.Conn, clientStream io.Reader) error {
	errs := make(chan error, 2)
	copyStream := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if tcp, ok := dst.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		errs <- err
	}
	go func() {
		_, err := io.Copy(backend, clientStream)
		if tcp, ok := backend.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		errs <- err
	}()
	go copyStream(client, backend)
	firstErr := <-errs
	secondErr := <-errs
	if firstErr != nil {
		return firstErr
	}
	return secondErr
}
