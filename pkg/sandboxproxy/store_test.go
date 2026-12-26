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
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileStoreLookupRequiresRunningStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	state := `[
		{"slot":1,"netns":"netns-1","veth_name":"veth-1","veth_ip":"172.20.0.11","vm_port":"8080,8443","sandbox_id":"running","status":"running"},
		{"slot":2,"netns":"netns-2","veth_name":"veth-2","veth_ip":"172.20.0.12","vm_port":"8080","sandbox_id":"starting","status":"allocated"}
	]`
	if err := os.WriteFile(path, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("running"); err != nil {
		t.Fatalf("expected running sandbox to route: %v", err)
	}
	if _, err := store.Lookup("starting"); !errors.Is(err, ErrSandboxNotReady) {
		t.Fatalf("expected non-running sandbox to be unavailable, got %v", err)
	}
}

func TestFileStoreLoadsPoolStateFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	state := `{
		"bridge":"sandbox-bridge",
		"gateway":"10.200.0.1",
		"firewall":"iptables",
		"slots":[
			{"slot":1,"netns":"netns-1","veth_name":"veth-1","veth_ip":"172.20.0.11","vm_port":"49983","sandbox_id":"sb-api-1","vm_ip":"10.0.0.2","mac":"02:42:ac:14:00:0a","status":"running","created_at":"2026-12-23T16:00:00Z","updated_at":"2026-12-23T16:01:00Z","last_heartbeat":"2026-12-23T16:02:00Z"},
			{"slot":2,"netns":"netns-2","veth_name":"veth-2","veth_ip":"172.20.0.12","vm_port":"","sandbox_id":null,"vm_ip":null,"mac":"02:42:ac:14:00:0a","status":"free","created_at":"","updated_at":"","last_heartbeat":""}
		]
	}`
	if err := os.WriteFile(path, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}

	record, err := store.Lookup("sb-api-1")
	if err != nil {
		t.Fatalf("expected running sandbox to be routable: %v", err)
	}
	if record.VethIP != "172.20.0.11" || record.NetNS != "netns-1" || record.VethName != "veth-1" ||
		record.SandboxID == nil || *record.SandboxID != "sb-api-1" ||
		record.VMIP == nil || *record.VMIP != "10.0.0.2" ||
		record.MAC == nil || *record.MAC != "02:42:ac:14:00:0a" ||
		record.CreatedAt != "2026-12-23T16:00:00Z" ||
		record.UpdatedAt != "2026-12-23T16:01:00Z" ||
		record.LastHeartbeat != "2026-12-23T16:02:00Z" {
		t.Fatalf("unexpected mapped pool slot: %#v", record)
	}
	if record.Status != StatusRunning {
		t.Fatalf("expected running status to remain %q, got %q", StatusRunning, record.Status)
	}
	if _, err := store.Lookup(""); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("expected empty slot to be ignored, got %v", err)
	}
	records, err := decodeRecords([]byte(state))
	if err != nil {
		t.Fatal(err)
	}
	if records[1].SandboxID != nil || records[1].VMIP != nil {
		t.Fatalf("expected free slot IDs to remain null, got %#v", records[1])
	}
}

func TestFileStoreDoesNotValidateVMPort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	state := `[{"slot":1,"veth_ip":"172.20.0.11","vm_port":"not-a-port","sandbox_id":"sandbox-1","status":"running"}]`
	if err := os.WriteFile(path, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Lookup("sandbox-1"); err != nil {
		t.Fatalf("expected route without validating vm_port: %v", err)
	}
}

func TestFileStoreRejectsRunningSlotWithoutVethIP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	state := `[{"slot":1,"vm_ip":"172.20.0.10","sandbox_id":"sandbox-1","status":"running"}]`
	if err := os.WriteFile(path, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err == nil {
		t.Fatal("expected running slot without veth_ip to be rejected")
	}
}

func TestFileStoreRejectsIPv6VethIP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	state := `[{"slot":1,"veth_ip":"2001:db8::1","sandbox_id":"sandbox-1","status":"running"}]`
	if err := os.WriteFile(path, []byte(state), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err == nil {
		t.Fatal("expected IPv6 veth_ip to be rejected")
	}
}

func TestFileStoreKeepsSnapshotWhenReloadFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	valid := `[{"veth_ip":"172.20.0.10","vm_port":"8080","sandbox_id":"sandbox-1","status":"running"}]`
	if err := os.WriteFile(path, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{invalid`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Reload(); err == nil {
		t.Fatal("expected invalid state file to fail reload")
	}
	if _, err := store.Lookup("sandbox-1"); err != nil {
		t.Fatalf("expected last known-good route to remain available, got %v", err)
	}
}
