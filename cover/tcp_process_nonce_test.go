package cover

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestBuildTCPHello_EmitsStablePerProcessNonce proves that HELLO frames carry
// a non-empty, 128-bit hex "processNonce" JSON field (matching k8s-proxy's
// JavaSDKHello.ProcessNonce contract) that stays identical across reconnects
// within the same process.
func TestBuildTCPHello_EmitsStablePerProcessNonce(t *testing.T) {
	line1, err := buildTCPHello()
	if err != nil {
		t.Fatalf("buildTCPHello #1: %v", err)
	}
	line2, err := buildTCPHello()
	if err != nil {
		t.Fatalf("buildTCPHello #2: %v", err)
	}

	parseNonce := func(line string) string {
		t.Helper()
		if !strings.HasPrefix(line, "HELLO ") {
			t.Fatalf("expected HELLO prefix, got %q", line)
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(line[len("HELLO "):])), &raw); err != nil {
			t.Fatalf("unmarshal HELLO JSON: %v", err)
		}
		v, ok := raw["processNonce"]
		if !ok {
			t.Fatalf("HELLO JSON missing required \"processNonce\" key: %s", line)
		}
		s, ok := v.(string)
		if !ok || s == "" {
			t.Fatalf("HELLO \"processNonce\" must be a non-empty string, got %#v", v)
		}
		return s
	}

	n1 := parseNonce(line1)
	n2 := parseNonce(line2)
	if n1 != n2 {
		t.Fatalf("processNonce drifted within same process: %q vs %q", n1, n2)
	}
	if len(n1) != 32 {
		t.Fatalf("processNonce len = %d (%q), want 32 lowercase hex chars (128 bits)", len(n1), n1)
	}
	if _, err := hex.DecodeString(n1); err != nil || n1 != strings.ToLower(n1) {
		t.Fatalf("processNonce %q is not valid lowercase hex: %v", n1, err)
	}
}

// TestTCPClientReconnect_ReusesSameProcessNonce verifies over a real loopback
// TCP collector that when a connection drops and the Go SDK redials, both
// connections announce the exact same non-empty processNonce.
func TestTCPClientReconnect_ReusesSameProcessNonce(t *testing.T) {
	origInit, origMax := tcpReconnectInit, tcpReconnectMax
	tcpReconnectInit = 15 * time.Millisecond
	tcpReconnectMax = 40 * time.Millisecond
	t.Cleanup(func() {
		tcpReconnectInit, tcpReconnectMax = origInit, origMax
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	client := startTCPClient(ln.Addr().String())
	if client == nil {
		t.Fatal("startTCPClient returned nil")
	}
	defer client.Close()

	acceptHelloNonce := func() (net.Conn, string) {
		t.Helper()
		_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
		conn, err := ln.Accept()
		if err != nil {
			t.Fatalf("accept: %v", err)
		}
		sc := bufio.NewScanner(conn)
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if !sc.Scan() {
			_ = conn.Close()
			t.Fatalf("read HELLO: %v", sc.Err())
		}
		line := strings.TrimRight(sc.Text(), "\r")
		if !strings.HasPrefix(line, "HELLO ") {
			_ = conn.Close()
			t.Fatalf("first line = %q, want HELLO ...", line)
		}
		var raw map[string]any
		if err := json.Unmarshal([]byte(line[len("HELLO "):]), &raw); err != nil {
			_ = conn.Close()
			t.Fatalf("unmarshal HELLO: %v", err)
		}
		nonce, _ := raw["processNonce"].(string)
		if nonce == "" {
			_ = conn.Close()
			t.Fatalf("HELLO missing non-empty processNonce: %q", line)
		}
		return conn, nonce
	}

	c1, nonce1 := acceptHelloNonce()
	_ = c1.Close()

	c2, nonce2 := acceptHelloNonce()
	defer func() { _ = c2.Close() }()

	if nonce1 != nonce2 {
		t.Fatalf("reconnect changed processNonce: first=%q second=%q", nonce1, nonce2)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("entropy unavailable") }

func TestNewProcessNonce_DistinctAndFailClosedOnEntropyError(t *testing.T) {
	a := newProcessNonce(rand.Reader)
	b := newProcessNonce(rand.Reader)
	if len(a) != 32 || len(b) != 32 {
		t.Fatalf("expected 32-char hex nonces, got %q and %q", a, b)
	}
	if a == b {
		t.Fatalf("two independent process nonces collided: %q", a)
	}
	if got := newProcessNonce(nil); got != "" {
		t.Fatalf("nil reader must fail closed to empty, got %q", got)
	}
	if got := newProcessNonce(errReader{}); got != "" {
		t.Fatalf("failing reader must fail closed to empty, got %q", got)
	}
	if got := newProcessNonce(bytes.NewReader([]byte{1, 2, 3})); got != "" {
		t.Fatalf("short reader (<16 bytes) must fail closed to empty, got %q", got)
	}
	// Verify all 16 bytes (128 bits) from the reader are encoded, not truncated/zero-padded.
	wantAll16 := strings.Repeat("ab", 16)
	if got := newProcessNonce(bytes.NewReader(bytes.Repeat([]byte{0xab}, 16))); got != wantAll16 {
		t.Fatalf("newProcessNonce(16x0xab) = %q, want %q (full 128-bit encoding)", got, wantAll16)
	}
	// Verify omitempty removes "processNonce" completely when empty.
	raw, err := json.Marshal(tcpHelloPayload{Proto: 3, Language: "go"})
	if err != nil {
		t.Fatalf("marshal empty nonce payload: %v", err)
	}
	if strings.Contains(string(raw), "processNonce") {
		t.Fatalf("empty ProcessNonce must be omitted from JSON, got %s", raw)
	}
}

type lockedLogBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *lockedLogBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *lockedLogBuf) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// TestCurrentProcessNonce_FallbackLogsOnceAndOmitsField verifies that when
// entropy reads fail (Go 1.21-1.23 or a replaced rand.Reader), HELLO omits
// processNonce and the warning is logged exactly once without leaking env vars.
func TestCurrentProcessNonce_FallbackLogsOnceAndOmitsField(t *testing.T) {
	t.Setenv("KEPLOY_DEDUP_POD_UID", "uid-non-public-value")
	t.Setenv("KEPLOY_DEDUP_SESSION_ID", "sess-non-public-value")
	origR := rand.Reader
	origOut, origFlags := log.Writer(), log.Flags()
	var buf lockedLogBuf
	log.SetOutput(&buf)
	log.SetFlags(0)
	rand.Reader = errReader{}
	tcpProcessNonceOnce = sync.Once{}
	tcpProcessNonceVal = ""
	t.Cleanup(func() {
		rand.Reader = origR
		log.SetOutput(origOut)
		log.SetFlags(origFlags)
		tcpProcessNonceOnce = sync.Once{}
		tcpProcessNonceVal = ""
	})

	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			line, err := buildTCPHello()
			if err != nil {
				errs <- err.Error()
				return
			}
			if strings.Contains(line, "processNonce") {
				errs <- "HELLO carried processNonce on entropy failure: " + line
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if v := currentProcessNonce(); v != "" {
		t.Fatalf("currentProcessNonce on failing reader = %q, want empty", v)
	}
	got := buf.String()
	const wantLine = "[keploy coverage] could not generate processNonce (entropy unavailable); the collector cannot tell this process's reconnects from another process's"
	if n := strings.Count(got, wantLine); n != 1 {
		t.Fatalf("fallback log printed %d times, want exactly 1; got:\n%s", n, got)
	}
	if strings.Contains(got, "non-public") {
		t.Fatalf("fallback log leaked identity env: %q", got)
	}
}
