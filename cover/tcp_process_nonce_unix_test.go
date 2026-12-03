//go:build linux || darwin

package cover

import (
	"encoding/hex"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealGoApp_TwoProcessesDistinctProcessNonce proves that two real -cover
// processes running with identical pod identity environment variables announce
// distinct, non-empty 128-bit lowercase hex processNonce values in TCP HELLO.
// k8s-proxy relies on this property to distinguish two live peers of one pod
// from a same-process reconnect.
func TestRealGoApp_TwoProcessesDistinctProcessNonce(t *testing.T) {
	dir := shortTempDir(t)
	hook := hookCopy(t, filepath.Join(dir, "c.sock"), filepath.Join(dir, "d.sock"))
	mod := appModuleDir(t)
	bin := buildByHand(t, hook, mod, "-cover", "-covermode=atomic")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	env := []string{
		"KEPLOY_COVERAGE_ENDPOINT=" + ln.Addr().String(),
		"KEPLOY_DEDUP_SESSION_ID=sess-two-proc-nonce",
		"KEPLOY_DEDUP_POD_UID=uid-two-proc-nonce",
	}
	readNonce := func() (string, []byte) {
		t.Helper()
		_ = startAppWithTCPEnv(t, bin, env...)
		c := acceptTCPCollector(t, ln, 15*time.Second)
		h := parseJSONFrame(t, c.readLine(t, 15*time.Second), "HELLO ")
		n, _ := h["processNonce"].(string)
		if len(n) != 32 || n != strings.ToLower(n) {
			t.Fatalf("expected 32-char lowercase hex processNonce, got %q", n)
		}
		raw, err := hex.DecodeString(n)
		if err != nil || len(raw) != 16 {
			t.Fatalf("processNonce %q is not valid 16-byte hex: err=%v len=%d", n, err, len(raw))
		}
		return n, raw
	}

	n1, b1 := readNonce()
	n2, b2 := readNonce()
	if n1 == n2 {
		t.Fatalf("two independent processes in the same pod announced identical processNonce %q", n1)
	}
	diffBytes := 0
	for i := range b1 {
		if b1[i] != b2[i] {
			diffBytes++
		}
	}
	if diffBytes < 12 {
		t.Fatalf("two process nonces differed in only %d/16 byte positions (%q vs %q); expected cryptographic randomness (>=12 differing bytes)", diffBytes, n1, n2)
	}
}
