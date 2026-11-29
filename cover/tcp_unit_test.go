package cover

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestValidateTCPEndpoint(t *testing.T) {
	valid := []string{
		"127.0.0.1:36340",
		"10.0.0.5:36340",
		"[fd00::10]:36340",
		"keploy-k8s-proxy-dedup.keploy.svc.cluster.local.:36340",
		"localhost:1",
		"collector:65535",
	}
	for _, ep := range valid {
		if err := validateTCPEndpoint(ep); err != nil {
			t.Errorf("validateTCPEndpoint(%q) unexpected error: %v", ep, err)
		}
	}

	invalid := []string{
		"",
		":36340",
		"127.0.0.1",
		"127.0.0.1:",
		"127.0.0.1:0",
		"127.0.0.1:65536",
		"127.0.0.1:abc",
		"fd00::10:36340",
	}
	for _, ep := range invalid {
		if err := validateTCPEndpoint(ep); err == nil {
			t.Errorf("validateTCPEndpoint(%q) expected error, got nil", ep)
		}
	}
}

func TestStartTCPClientInvalidEndpointFailsClosed(t *testing.T) {
	if c := startTCPClient("not-a-host-port"); c != nil {
		c.Close()
		t.Fatal("startTCPClient accepted invalid endpoint")
	}
}

func TestFrameTCPRecord(t *testing.T) {
	tests := []struct {
		name       string
		in         string
		wantPrefix string
	}{
		{"index", `{"kind":"index","language":"go","v":1}`, "INDEX "},
		{"background", `{"kind":"background","before":"ts/c1","after":"ts/c0"}`, "BACKGROUND "},
		{"cov", `{"id":"ts/c1","executedLinesByFile":{"main.go":[1,2]}}`, "COV "},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := frameTCPRecord([]byte(tc.in))
			if !strings.HasPrefix(got, tc.wantPrefix) {
				t.Fatalf("frameTCPRecord(%s) = %q, want prefix %q", tc.in, got, tc.wantPrefix)
			}
			if !strings.HasSuffix(got, "\n") {
				t.Fatalf("frameTCPRecord must terminate with newline: %q", got)
			}
			if strings.Count(got, "\n") != 1 {
				t.Fatalf("frameTCPRecord must be single-line: %q", got)
			}
		})
	}
}

func TestTCPClientMismatchedEndAndTableOverTCP(t *testing.T) {
	origInit, origMax := tcpReconnectInit, tcpReconnectMax
	tcpReconnectInit = 20 * time.Millisecond
	tcpReconnectMax = 50 * time.Millisecond
	t.Cleanup(func() {
		tcpReconnectInit, tcpReconnectMax = origInit, origMax
	})

	t.Setenv(dedupSessionIDEnv, "unit-sess-1")
	t.Setenv(dedupPodUIDEnv, "unit-pod-1")
	t.Setenv(dedupPodNameEnv, "unit-app-0")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	client := startTCPClient(ln.Addr().String())
	if client == nil {
		t.Fatal("startTCPClient returned nil for valid endpoint")
	}
	defer client.Close()

	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	defer func() { _ = conn.Close() }()

	sc := bufio.NewScanner(conn)
	readLine := func() string {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if !sc.Scan() {
			t.Fatalf("readLine failed: %v", sc.Err())
		}
		return strings.TrimRight(sc.Text(), "\r")
	}

	// HELLO arrives immediately with language=go + identity fields.
	helloLine := readLine()
	if !strings.HasPrefix(helloLine, "HELLO ") {
		t.Fatalf("first line = %q, want HELLO ...", helloLine)
	}
	var h tcpHelloPayload
	if err := json.Unmarshal([]byte(helloLine[len("HELLO "):]), &h); err != nil {
		t.Fatalf("unmarshal HELLO: %v", err)
	}
	if h.Language != "go" || h.Proto != 3 || h.SessionID != "unit-sess-1" || h.PodUID != "unit-pod-1" || h.PodName != "unit-app-0" {
		t.Fatalf("unexpected HELLO payload: %+v", h)
	}

	// Mismatched END without a prior START must send IGNORED <id> + ACK promptly.
	if _, err := fmt.Fprintln(conn, "END ts-unit/missing-start"); err != nil {
		t.Fatal(err)
	}
	if got := readLine(); got != "IGNORED ts-unit/missing-start" {
		t.Fatalf("mismatched END got %q, want %q", got, "IGNORED ts-unit/missing-start")
	}
	if got := readLine(); !strings.HasPrefix(got, "ACK proto=3 ") {
		t.Fatalf("expected ACK after IGNORED, got %q", got)
	}

	// TABLE over TCP must fail closed with ACK without touching Unix sockets.
	if _, err := fmt.Fprintln(conn, "TABLE"); err != nil {
		t.Fatal(err)
	}
	if got := readLine(); !strings.HasPrefix(got, "ACK proto=3 ") {
		t.Fatalf("expected ACK for TABLE over TCP, got %q", got)
	}
}

func TestTCPWriteDeadlineBoundsWedgedPeer(t *testing.T) {
	origWriteTimeout := tcpWriteTimeout
	tcpWriteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { tcpWriteTimeout = origWriteTimeout })

	c1, c2 := net.Pipe()
	defer func() {
		_ = c1.Close()
		_ = c2.Close()
	}()

	// Nobody reads from c2, so sink.writeLine on c1 must fail at tcpWriteTimeout
	// rather than blocking forever.
	sink := &tcpSink{conn: c1}
	start := time.Now()
	err := sink.writeLine("HELLO {\"proto\":3,\"language\":\"go\"}\n")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected write timeout error on wedged peer, got nil")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("writeLine took %v, want bounded near %v", elapsed, tcpWriteTimeout)
	}
}

func TestTCPClientCleanCloseWhileUnreachable(t *testing.T) {
	origDial, origInit, origMax := tcpDialTimeout, tcpReconnectInit, tcpReconnectMax
	tcpDialTimeout = 200 * time.Millisecond
	tcpReconnectInit = 20 * time.Millisecond
	tcpReconnectMax = 50 * time.Millisecond
	t.Cleanup(func() {
		tcpDialTimeout, tcpReconnectInit, tcpReconnectMax = origDial, origInit, origMax
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	client := startTCPClient(addr)
	if client == nil {
		t.Fatal("startTCPClient returned nil")
	}
	time.Sleep(80 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		client.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("tcpClient.Close() hung while endpoint was unreachable")
	}
}
