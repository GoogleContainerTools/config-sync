// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"net"
	"testing"
)

func TestListenAddressIsLoopback(t *testing.T) {
	addr := listenAddress(9102)
	if addr != "127.0.0.1:9102" {
		t.Errorf("listenAddress(9102) = %q, want %q", addr, "127.0.0.1:9102")
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("failed to split %q: %v", addr, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Errorf("listen host %q is not a loopback IP address", host)
	}
}

func TestListenAddressBindsLoopback(t *testing.T) {
	// Port 0 picks a free port, so the test doesn't conflict with anything.
	l, err := net.Listen("tcp", listenAddress(0))
	if err != nil {
		t.Fatalf("failed to listen on %q: %v", listenAddress(0), err)
	}
	defer func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	}()
	tcpAddr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address type %T", l.Addr())
	}
	if !tcpAddr.IP.IsLoopback() || tcpAddr.IP.IsUnspecified() {
		t.Errorf("listener bound to %v, want a loopback address", tcpAddr)
	}
}
