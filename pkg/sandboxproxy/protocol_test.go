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
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

func TestIdentifyRouteCustomTCP(t *testing.T) {
	payload := []byte("8080-sandbox-123\napplication-data")
	target, err := identifyRoute(bufio.NewReader(bytes.NewReader(payload)), 32*1024)
	if err != nil {
		t.Fatal(err)
	}
	if target.sandboxID != "sandbox-123" || target.port != 8080 {
		t.Fatalf("unexpected route: %#v", target)
	}
	forwarded, err := io.ReadAll(target.stream)
	if err != nil {
		t.Fatal(err)
	}
	if string(forwarded) != "application-data" {
		t.Fatalf("custom preface was not removed: %q", forwarded)
	}
}

func TestIdentifyRouteHTTPPreservesRequest(t *testing.T) {
	request := []byte("POST /invoke HTTP/1.1\r\nX-Sandbox-Id: sandbox-123\r\nX-Sandbox-Port: 8080\r\n\r\nbody")
	target, err := identifyRoute(bufio.NewReader(bytes.NewReader(request)), 32*1024)
	if err != nil {
		t.Fatal(err)
	}
	if target.sandboxID != "sandbox-123" || target.port != 8080 {
		t.Fatalf("unexpected route: %#v", target)
	}
	forwarded, err := io.ReadAll(target.stream)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(forwarded, request) {
		t.Fatalf("HTTP stream changed: got %q", forwarded)
	}
}

func TestIdentifyRouteTLSClientHello(t *testing.T) {
	hello := makeClientHello("8080-sandbox-123")
	target, err := identifyRoute(bufio.NewReader(bytes.NewReader(hello)), 32*1024)
	if err != nil {
		t.Fatal(err)
	}
	if target.sandboxID != "sandbox-123" || target.port != 8080 {
		t.Fatalf("unexpected route: %#v", target)
	}
	forwarded, err := io.ReadAll(target.stream)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(forwarded, hello) {
		t.Fatal("TLS ClientHello was not preserved")
	}
}

func makeClientHello(serverName string) []byte {
	name := []byte(serverName)
	listLength := len(name) + 3
	serverNameList := append([]byte{byte(listLength >> 8), byte(listLength), 0, byte(len(name) >> 8), byte(len(name))}, name...)
	extensions := append([]byte{0, 0, byte(len(serverNameList) >> 8), byte(len(serverNameList))}, serverNameList...)
	body := make([]byte, 34)
	body[0], body[1] = 3, 3
	body = append(body, 0) // session ID
	body = append(body, 0, 2, 0x13, 0x01)
	body = append(body, 1, 0) // compression methods
	body = append(body, byte(len(extensions)>>8), byte(len(extensions)))
	body = append(body, extensions...)

	handshake := []byte{1, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	handshake = append(handshake, body...)
	record := []byte{0x16, 3, 1, 0, 0}
	binary.BigEndian.PutUint16(record[3:], uint16(len(handshake)))
	return append(record, handshake...)
}
