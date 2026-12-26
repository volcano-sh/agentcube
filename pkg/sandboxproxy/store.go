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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
)

// StatusRunning marks a sandbox as eligible for proxy routing.
const StatusRunning = "running"

var (
	// ErrSandboxNotFound indicates that no state record exists for a sandbox ID.
	ErrSandboxNotFound = errors.New("sandbox not found")
	// ErrSandboxNotReady indicates that the sandbox state is not running.
	ErrSandboxNotReady = errors.New("sandbox is not running")
)

// SandboxRecord is a node-local route entry in sandbox-net-state.json.
type SandboxRecord struct {
	Slot          int     `json:"slot"`
	NetNS         string  `json:"netns"`
	VethName      string  `json:"veth_name"`
	VethIP        string  `json:"veth_ip"`
	VMPort        string  `json:"vm_port"`
	SandboxID     *string `json:"sandbox_id"`
	VMIP          *string `json:"vm_ip"`
	MAC           *string `json:"mac"`
	Status        string  `json:"status"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
	LastHeartbeat string  `json:"last_heartbeat"`
}

// FileStore keeps the most recently loaded state file in memory. Failed reloads
// do not replace the last known-good snapshot.
type FileStore struct {
	path string

	mu      sync.RWMutex
	records map[string]SandboxRecord
}

// NewFileStore creates a store backed by a node-local JSON state file.
func NewFileStore(path string) (*FileStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("state file path cannot be empty")
	}
	return &FileStore{path: path}, nil
}

// Reload atomically replaces the route snapshot after validating the file.
func (s *FileStore) Reload() error {
	file, err := os.Open(s.path)
	if err != nil {
		return fmt.Errorf("open state file: %w", err)
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	var document json.RawMessage
	if err := decoder.Decode(&document); err != nil {
		return fmt.Errorf("decode state file: %w", err)
	}
	var trailing interface{}
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("decode state file: unexpected trailing JSON value")
		}
		return fmt.Errorf("decode state file: %w", err)
	}

	records, err := decodeRecords(document)
	if err != nil {
		return fmt.Errorf("decode state file: %w", err)
	}

	byID := make(map[string]SandboxRecord, len(records))
	for _, record := range records {
		if record.Status == "ready" {
			record.Status = StatusRunning
		}
		if record.Status == StatusRunning && (record.SandboxID == nil || *record.SandboxID == "") {
			return fmt.Errorf("running sandbox in slot %d has no sandbox_id", record.Slot)
		}
		if record.SandboxID == nil || *record.SandboxID == "" {
			continue
		}
		sandboxID := *record.SandboxID
		if _, exists := byID[sandboxID]; exists {
			return fmt.Errorf("duplicate sandbox_id %q", sandboxID)
		}
		if record.Status == StatusRunning {
			ip := net.ParseIP(record.VethIP)
			if ip == nil || ip.To4() == nil {
				return fmt.Errorf("running sandbox %q has an invalid veth_ip", sandboxID)
			}
		}
		byID[sandboxID] = record
	}

	s.mu.Lock()
	s.records = byID
	s.mu.Unlock()
	return nil
}

func decodeRecords(document json.RawMessage) ([]SandboxRecord, error) {
	document = bytes.TrimSpace(document)
	if len(document) == 0 {
		return nil, fmt.Errorf("state file is empty")
	}

	switch document[0] {
	case '[':
		var records []SandboxRecord
		if err := json.Unmarshal(document, &records); err != nil {
			return nil, err
		}
		return records, nil
	case '{':
		var state struct {
			Slots []SandboxRecord `json:"slots"`
		}
		if err := json.Unmarshal(document, &state); err != nil {
			return nil, err
		}
		if state.Slots == nil {
			return nil, fmt.Errorf("state file has no slots array")
		}

		return state.Slots, nil
	default:
		return nil, fmt.Errorf("state file must be a JSON array or object")
	}
}

// Lookup returns the route only when the sandbox is running.
func (s *FileStore) Lookup(sandboxID string) (SandboxRecord, error) {
	s.mu.RLock()
	record, exists := s.records[sandboxID]
	s.mu.RUnlock()
	if !exists {
		return SandboxRecord{}, ErrSandboxNotFound
	}
	if record.Status != StatusRunning {
		return SandboxRecord{}, ErrSandboxNotReady
	}
	return record, nil
}

func parsePort(value string) (uint16, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("port %q must be between 1 and 65535", value)
	}
	return uint16(port), nil
}
