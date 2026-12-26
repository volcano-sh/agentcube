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
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

type routeTarget struct {
	sandboxID string
	port      uint16
	stream    io.Reader
}

func identifyRoute(reader *bufio.Reader, maxHeaderBytes int) (routeTarget, error) {
	first, err := reader.Peek(1)
	if err != nil {
		return routeTarget{}, fmt.Errorf("read initial data: %w", err)
	}
	if first[0] == 0x16 {
		raw, serverName, err := readClientHello(reader, maxHeaderBytes)
		if err != nil {
			return routeTarget{}, err
		}
		port, sandboxID, err := parsePortAndSandboxID(serverName)
		if err != nil {
			return routeTarget{}, fmt.Errorf("invalid TLS SNI route: %w", err)
		}
		return routeTarget{sandboxID: sandboxID, port: port, stream: io.MultiReader(bytes.NewReader(raw), reader)}, nil
	}

	firstLine, err := readLineLimited(reader, maxHeaderBytes)
	if err != nil {
		return routeTarget{}, fmt.Errorf("read routing preface: %w", err)
	}
	if strings.Contains(firstLine, " HTTP/") {
		header := []byte(firstLine)
		for {
			line, err := readLineLimited(reader, maxHeaderBytes-len(header))
			if err != nil {
				return routeTarget{}, fmt.Errorf("read HTTP routing headers: %w", err)
			}
			header = append(header, line...)
			if len(line) == 2 && line == "\r\n" {
				break
			}
			if len(header) >= maxHeaderBytes {
				return routeTarget{}, fmt.Errorf("http routing headers exceed %d bytes", maxHeaderBytes)
			}
		}

		request, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(header)))
		if err != nil {
			return routeTarget{}, fmt.Errorf("parse HTTP routing headers: %w", err)
		}
		sandboxIDs := request.Header.Values("X-Sandbox-Id")
		ports := request.Header.Values("X-Sandbox-Port")
		if len(sandboxIDs) != 1 || len(ports) != 1 {
			return routeTarget{}, fmt.Errorf("http request must contain one sandbox ID and sandbox port header")
		}
		port, err := parsePort(strings.TrimSpace(ports[0]))
		if err != nil {
			return routeTarget{}, err
		}
		sandboxID := strings.TrimSpace(sandboxIDs[0])
		if !validSandboxID(sandboxID) {
			return routeTarget{}, fmt.Errorf("invalid sandbox id")
		}
		return routeTarget{sandboxID: sandboxID, port: port, stream: io.MultiReader(bytes.NewReader(header), reader)}, nil
	}

	preface := strings.TrimSuffix(strings.TrimSuffix(firstLine, "\n"), "\r")
	port, sandboxID, err := parsePortAndSandboxID(preface)
	if err != nil {
		return routeTarget{}, fmt.Errorf("invalid custom TCP preface: %w", err)
	}
	return routeTarget{sandboxID: sandboxID, port: port, stream: reader}, nil
}

func readLineLimited(reader *bufio.Reader, limit int) (string, error) {
	if limit <= 0 {
		return "", fmt.Errorf("routing preface exceeds configured limit")
	}
	var line []byte
	for {
		part, err := reader.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > limit {
			return "", fmt.Errorf("routing preface exceeds configured limit")
		}
		if err == nil {
			return string(line), nil
		}
		if err != bufio.ErrBufferFull {
			return "", err
		}
	}
}

func parsePortAndSandboxID(value string) (uint16, string, error) {
	separator := strings.IndexByte(value, '-')
	if separator <= 0 || separator == len(value)-1 {
		return 0, "", fmt.Errorf("expected <port>-<sandbox-id>")
	}
	port, err := parsePort(value[:separator])
	if err != nil {
		return 0, "", err
	}
	sandboxID := value[separator+1:]
	if !validSandboxID(sandboxID) {
		return 0, "", fmt.Errorf("invalid sandbox id")
	}
	return port, sandboxID, nil
}

func validSandboxID(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '-' || char == '_' || char == '.' {
			continue
		}
		return false
	}
	return true
}

func readClientHello(reader *bufio.Reader, maxBytes int) ([]byte, string, error) {
	var raw, handshake []byte
	for len(raw) < maxBytes {
		var recordHeader [5]byte
		if _, err := io.ReadFull(reader, recordHeader[:]); err != nil {
			return nil, "", fmt.Errorf("read tls record header: %w", err)
		}
		if recordHeader[0] != 0x16 {
			return nil, "", fmt.Errorf("expected tls handshake record")
		}
		recordLength := int(binary.BigEndian.Uint16(recordHeader[3:]))
		if recordLength == 0 || recordLength > 18432 || len(raw)+len(recordHeader)+recordLength > maxBytes {
			return nil, "", fmt.Errorf("tls client hello exceeds configured limit")
		}
		record := make([]byte, recordLength)
		if _, err := io.ReadFull(reader, record); err != nil {
			return nil, "", fmt.Errorf("read tls handshake record: %w", err)
		}
		raw = append(raw, recordHeader[:]...)
		raw = append(raw, record...)
		handshake = append(handshake, record...)
		if len(handshake) < 4 {
			continue
		}
		if handshake[0] != 0x01 {
			return nil, "", fmt.Errorf("first tls handshake message is not client hello")
		}
		messageLength := int(handshake[1])<<16 | int(handshake[2])<<8 | int(handshake[3])
		if messageLength+4 > maxBytes {
			return nil, "", fmt.Errorf("tls client hello exceeds configured limit")
		}
		if len(handshake) >= messageLength+4 {
			serverName, err := clientHelloServerName(handshake[4 : messageLength+4])
			if err != nil {
				return nil, "", err
			}
			return raw, serverName, nil
		}
	}
	return nil, "", fmt.Errorf("tls client hello exceeds configured limit")
}

func clientHelloServerName(body []byte) (string, error) {
	offset := 34 // legacy_version and random
	if len(body) < offset+1 {
		return "", fmt.Errorf("malformed tls client hello")
	}
	sessionIDLength := int(body[offset])
	offset += 1 + sessionIDLength
	if len(body) < offset+2 {
		return "", fmt.Errorf("malformed tls client hello session id")
	}
	cipherSuitesLength := int(binary.BigEndian.Uint16(body[offset:]))
	offset += 2 + cipherSuitesLength
	if len(body) < offset+1 {
		return "", fmt.Errorf("malformed tls client hello cipher suites")
	}
	compressionLength := int(body[offset])
	offset += 1 + compressionLength
	if len(body) < offset {
		return "", fmt.Errorf("malformed tls client hello compression methods")
	}
	if len(body) == offset {
		return "", fmt.Errorf("tls client hello has no sni extension")
	}
	if len(body) < offset+2 {
		return "", fmt.Errorf("malformed tls client hello extensions")
	}
	extensionsLength := int(binary.BigEndian.Uint16(body[offset:]))
	offset += 2
	if len(body) < offset+extensionsLength {
		return "", fmt.Errorf("malformed tls client hello extensions")
	}
	end := offset + extensionsLength
	for offset+4 <= end {
		extensionType := binary.BigEndian.Uint16(body[offset:])
		extensionLength := int(binary.BigEndian.Uint16(body[offset+2:]))
		offset += 4
		if offset+extensionLength > end {
			return "", fmt.Errorf("malformed tls client hello extension")
		}
		if extensionType == 0 {
			return parseServerNameExtension(body[offset : offset+extensionLength])
		}
		offset += extensionLength
	}
	return "", fmt.Errorf("tls client hello has no sni extension")
}

func parseServerNameExtension(extension []byte) (string, error) {
	if len(extension) < 2 {
		return "", fmt.Errorf("malformed tls sni extension")
	}
	listLength := int(binary.BigEndian.Uint16(extension))
	if listLength != len(extension)-2 {
		return "", fmt.Errorf("malformed tls sni name list")
	}
	offset := 2
	for offset+3 <= len(extension) {
		nameType := extension[offset]
		nameLength := int(binary.BigEndian.Uint16(extension[offset+1:]))
		offset += 3
		if offset+nameLength > len(extension) {
			return "", fmt.Errorf("malformed tls sni name")
		}
		if nameType == 0 {
			return string(extension[offset : offset+nameLength]), nil
		}
		offset += nameLength
	}
	return "", fmt.Errorf("tls sni extension has no host name")
}

func portAsString(port uint16) string {
	return strconv.Itoa(int(port))
}
