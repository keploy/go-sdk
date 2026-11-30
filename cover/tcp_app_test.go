//go:build linux || darwin

package cover

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// startAppWithTCPEnv runs bin with extra env vars (in a process group of its
// own, cleaned up on t.Cleanup) and returns the running app once it prints its
// HTTP listen address.
func startAppWithTCPEnv(t *testing.T, bin string, extraEnv ...string) app {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Strip any inherited coverage env vars before applying extraEnv so tests
	// stay isolated from the parent environment.
	var env []string
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "KEPLOY_COVERAGE_ENDPOINT=") ||
			strings.HasPrefix(e, "KEPLOY_DEDUP_SESSION_ID=") ||
			strings.HasPrefix(e, "KEPLOY_DEDUP_POD_UID=") ||
			strings.HasPrefix(e, "POD_NAME=") {
			continue
		}
		env = append(env, e)
	}
	cmd.Env = append(env, extraEnv...)
	a := app{stderr: &bytes.Buffer{}, mu: &sync.Mutex{}}
	cmd.Stderr = lockedWriter{a.mu, a.stderr}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	a.stop = func() {
		once.Do(func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		})
	}
	t.Cleanup(a.stop)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("the app did not start: %v\n%s", err, a.log())
	}
	a.addr = strings.TrimSpace(line)
	return a
}

// tcpCollectorConn reads line-oriented frames from one SDK TCP connection using
// the exact k8s-proxy DedupCoverage.readConn framing (HELLO, INDEX, COV,
// IGNORED, ACK) while recording frame order.
type tcpCollectorConn struct {
	conn    net.Conn
	scanner *bufio.Scanner
}

func acceptTCPCollector(t *testing.T, ln net.Listener, timeout time.Duration) *tcpCollectorConn {
	t.Helper()
	if tln, ok := ln.(*net.TCPListener); ok {
		_ = tln.SetDeadline(time.Now().Add(timeout))
	}
	conn, err := ln.Accept()
	if err != nil {
		t.Fatalf("collector did not receive TCP connection from go-sdk within %v: %v", timeout, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	return &tcpCollectorConn{conn: conn, scanner: sc}
}

func (c *tcpCollectorConn) readLine(t *testing.T, timeout time.Duration) string {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	if !c.scanner.Scan() {
		t.Fatalf("readLine failed before timeout %v: err=%v", timeout, c.scanner.Err())
	}
	return strings.TrimRight(c.scanner.Text(), "\r")
}

func (c *tcpCollectorConn) sendCmd(t *testing.T, cmd string) {
	t.Helper()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintln(c.conn, cmd); err != nil {
		t.Fatalf("sendCmd %q: %v", cmd, err)
	}
}

func parseJSONFrame(t *testing.T, line, prefix string) map[string]any {
	t.Helper()
	if !strings.HasPrefix(line, prefix) {
		t.Fatalf("frame %q does not start with %q", line, prefix)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(line[len(prefix):]), &out); err != nil {
		t.Fatalf("unmarshal %s JSON (%q): %v", prefix, line, err)
	}
	return out
}

// TestTCPRealAppEndToEndConformance builds a real -cover -covermode=atomic Go
// HTTP binary, points it at a TCP collector via KEPLOY_COVERAGE_ENDPOINT, and
// verifies the exact k8s-proxy wire protocol (HELLO with Go + identity fields,
// INDEX naming language=go, START/END/COV/ACK ordering, duplicate vs unique
// line sets, and safe reconnect with fresh HELLO+INDEX).
func TestTCPRealAppEndToEndConformance(t *testing.T) {
	dir := shortTempDir(t)
	unusedSock := filepath.Join(dir, "unused_c.sock")
	unusedData := filepath.Join(dir, "unused_d.sock")
	hook := hookCopy(t, unusedSock, unusedData)
	mod := appModuleDir(t)
	bin := buildByHand(t, hook, mod, "-cover", "-covermode=atomic")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	a := startAppWithTCPEnv(t, bin,
		"KEPLOY_COVERAGE_ENDPOINT="+ln.Addr().String(),
		"KEPLOY_DEDUP_SESSION_ID=sess-go-k8s-1",
		"KEPLOY_DEDUP_POD_UID=pod-uid-go-1",
		"POD_NAME=orders-replay-0",
	)

	// 1. SDK dials collector immediately and sends HELLO with language="go" + identity.
	c1 := acceptTCPCollector(t, ln, 5*time.Second)
	helloLine := c1.readLine(t, 5*time.Second)
	hello := parseJSONFrame(t, helloLine, "HELLO ")
	if got, _ := hello["language"].(string); got != "go" {
		t.Fatalf("HELLO language = %q, want %q (frame: %s)", got, "go", helloLine)
	}
	if got, _ := hello["proto"].(float64); int(got) != 3 {
		t.Fatalf("HELLO proto = %v, want 3 (frame: %s)", hello["proto"], helloLine)
	}
	if got, _ := hello["sessionId"].(string); got != "sess-go-k8s-1" {
		t.Fatalf("HELLO sessionId = %q, want %q", got, "sess-go-k8s-1")
	}
	if got, _ := hello["podUid"].(string); got != "pod-uid-go-1" {
		t.Fatalf("HELLO podUid = %q, want %q", got, "pod-uid-go-1")
	}
	if got, _ := hello["podName"].(string); got != "orders-replay-0" {
		t.Fatalf("HELLO podName = %q, want %q", got, "orders-replay-0")
	}
	if got, _ := hello["sdkVersion"].(string); got == "" {
		t.Fatalf("HELLO sdkVersion must be non-empty (frame: %s)", helloLine)
	}
	if got, _ := hello["ackId"].(bool); !got {
		t.Fatalf("HELLO ackId = %v, want true", hello["ackId"])
	}
	if got, _ := hello["asyncExecutors"].(bool); got {
		t.Fatalf("HELLO asyncExecutors = %v, want false (honest Go capability)", hello["asyncExecutors"])
	}

	// Unix control socket must NOT be bound when KEPLOY_COVERAGE_ENDPOINT is set.
	if _, err := os.Stat(unusedSock); err == nil {
		t.Fatalf("unix control socket %s must not be bound in TCP mode", unusedSock)
	}

	// 2. First START triggers INDEX (language=go) followed by ACK.
	runTCPTest := func(c *tcpCollectorConn, id, path string, wantIndex bool) map[string]any {
		t.Helper()
		c.sendCmd(t, "START "+id)
		gotIndex := false
		for {
			line := c.readLine(t, 5*time.Second)
			if strings.HasPrefix(line, "INDEX ") {
				idx := parseJSONFrame(t, line, "INDEX ")
				if idx["kind"] != "index" || idx["language"] != "go" || idx["producer"] != "go" {
					t.Fatalf("unexpected INDEX frame: %v", idx)
				}
				gotIndex = true
				continue
			}
			if strings.HasPrefix(line, "ACK ") || line == "ACK" {
				break
			}
			t.Fatalf("unexpected frame during START %s: %q", id, line)
		}
		if wantIndex && !gotIndex {
			t.Fatalf("expected INDEX frame on START %s", id)
		}
		get(t, a, path)
		c.sendCmd(t, "END "+id)
		covLine := c.readLine(t, 5*time.Second)
		cov := parseJSONFrame(t, covLine, "COV ")
		if cov["id"] != id {
			t.Fatalf("COV id = %v, want %q", cov["id"], id)
		}
		ackLine := c.readLine(t, 5*time.Second)
		if ackLine != "ACK" && !strings.HasPrefix(ackLine, "ACK ") {
			t.Fatalf("expected ACK after COV on END %s, got %q", id, ackLine)
		}
		return cov
	}

	cov1 := runTCPTest(c1, "ts-1/case-1", "/twin?n=1", true)
	cov2 := runTCPTest(c1, "ts-1/case-2", "/twin?n=2", false)
	cov3 := runTCPTest(c1, "ts-1/case-3", "/unique?deep=1", false)

	if !reflect.DeepEqual(cov1["executedLinesByFile"], cov2["executedLinesByFile"]) {
		t.Fatalf("twin requests produced different line sets:\ncase-1=%v\ncase-2=%v",
			cov1["executedLinesByFile"], cov2["executedLinesByFile"])
	}
	if reflect.DeepEqual(cov1["executedLinesByFile"], cov3["executedLinesByFile"]) {
		t.Fatalf("unique request matched twin line set: %v", cov3["executedLinesByFile"])
	}

	// 3. Drop connection mid-test (after START without END) -> SDK must
	// reconnect, re-send HELLO + INDEX, keep the unclosed-window mark on the
	// first post-reconnect test (fail-closed) without leaking interrupted lines,
	// and measure the following test cleanly.
	c1.sendCmd(t, "START ts-1/interrupted")
	if line := c1.readLine(t, 5*time.Second); line != "ACK" && !strings.HasPrefix(line, "ACK ") {
		t.Fatalf("expected ACK for START ts-1/interrupted, got %q", line)
	}
	get(t, a, "/unique?deep=1")
	_ = c1.conn.Close()

	c2 := acceptTCPCollector(t, ln, 5*time.Second)
	hello2 := parseJSONFrame(t, c2.readLine(t, 5*time.Second), "HELLO ")
	if hello2["language"] != "go" || hello2["sessionId"] != "sess-go-k8s-1" || hello2["podUid"] != "pod-uid-go-1" {
		t.Fatalf("reconnected HELLO lost identity: %v", hello2)
	}
	// If INDEX was sent immediately on reconnect (because meta is already loaded),
	// consume it before START; otherwise runTCPTest consumes it on START.
	c2.sendCmd(t, "START ts-1/case-4")
	gotIndex2 := false
	for {
		line := c2.readLine(t, 5*time.Second)
		if strings.HasPrefix(line, "INDEX ") {
			idx := parseJSONFrame(t, line, "INDEX ")
			if idx["language"] != "go" {
				t.Fatalf("reconnected INDEX language = %v, want go", idx["language"])
			}
			gotIndex2 = true
			continue
		}
		if line == "ACK" || strings.HasPrefix(line, "ACK ") {
			break
		}
		t.Fatalf("unexpected frame after reconnect START: %q", line)
	}
	if !gotIndex2 {
		t.Fatalf("reconnected SDK did not re-send INDEX")
	}
	get(t, a, "/twin?n=4")
	c2.sendCmd(t, "END ts-1/case-4")
	cov4 := parseJSONFrame(t, c2.readLine(t, 5*time.Second), "COV ")
	if ack := c2.readLine(t, 5*time.Second); ack != "ACK" && !strings.HasPrefix(ack, "ACK ") {
		t.Fatalf("expected ACK after COV on reconnected END, got %q", ack)
	}
	if !reflect.DeepEqual(cov4["executedLinesByFile"], cov1["executedLinesByFile"]) {
		t.Fatalf("reconnected case-4 leaked interrupted window lines:\ncase-4=%v\nwant=%v",
			cov4["executedLinesByFile"], cov1["executedLinesByFile"])
	}
	wantContam := []any{"unclosed:ts-1/interrupted"}
	if !reflect.DeepEqual(cov4["contaminated"], wantContam) {
		t.Fatalf("reconnected case-4 contaminated = %v, want %v", cov4["contaminated"], wantContam)
	}
	cov5 := runTCPTest(c2, "ts-1/case-5", "/twin?n=5", false)
	if !reflect.DeepEqual(cov5["executedLinesByFile"], cov1["executedLinesByFile"]) {
		t.Fatalf("post-recovery case-5 lines mismatch:\ncase-5=%v\nwant=%v",
			cov5["executedLinesByFile"], cov1["executedLinesByFile"])
	}
	if _, contaminated := cov5["contaminated"]; contaminated {
		t.Fatalf("post-recovery case-5 unexpectedly contaminated: %v", cov5["contaminated"])
	}
	if wc, _ := cov5["windowCut"].(bool); wc {
		t.Fatalf("post-recovery case-5 unexpectedly windowCut: %v", cov5)
	}
}

// TestTCPRealAppUninstrumentedSendsIgnoredAndAck verifies that when a Go binary
// is built WITHOUT -cover, TCP START/END commands are answered immediately with
// "IGNORED <id>" followed by "ACK ..." so k8s-proxy marks the test unmeasured
// without waiting for its 30s ACK timeout.
func TestTCPRealAppUninstrumentedSendsIgnoredAndAck(t *testing.T) {
	dir := shortTempDir(t)
	hook := hookCopy(t, filepath.Join(dir, "c.sock"), filepath.Join(dir, "d.sock"))
	mod := appModuleDir(t)
	bin := buildByHand(t, hook, mod) // deliberately NO -cover

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	a := startAppWithTCPEnv(t, bin, "KEPLOY_COVERAGE_ENDPOINT="+ln.Addr().String())
	c := acceptTCPCollector(t, ln, 5*time.Second)
	_ = parseJSONFrame(t, c.readLine(t, 5*time.Second), "HELLO ")

	c.sendCmd(t, "START ts-uninst/case-1")
	ign := c.readLine(t, 5*time.Second)
	if ign != "IGNORED ts-uninst/case-1" {
		t.Fatalf("uninstrumented START got %q, want %q", ign, "IGNORED ts-uninst/case-1")
	}
	ack := c.readLine(t, 5*time.Second)
	if ack != "ACK" && !strings.HasPrefix(ack, "ACK ") {
		t.Fatalf("expected ACK after IGNORED to unblock collector, got %q", ack)
	}
	// App still serves HTTP traffic normally.
	get(t, a, "/twin?n=1")
}

// TestTCPRealAppUnreachableEndpointDoesNotHangOrCrash verifies fail-closed
// behavior when KEPLOY_COVERAGE_ENDPOINT cannot be reached: the app starts and
// serves requests normally without crashing or hanging.
func TestTCPRealAppUnreachableEndpointDoesNotHangOrCrash(t *testing.T) {
	dir := shortTempDir(t)
	hook := hookCopy(t, filepath.Join(dir, "c.sock"), filepath.Join(dir, "d.sock"))
	mod := appModuleDir(t)
	bin := buildByHand(t, hook, mod, "-cover", "-covermode=atomic")

	// Reserve and immediately close a loopback port so dialing fails fast (ECONNREFUSED).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	a := startAppWithTCPEnv(t, bin, "KEPLOY_COVERAGE_ENDPOINT="+closedAddr)
	for i := 0; i < 3; i++ {
		get(t, a, fmt.Sprintf("/twin?n=%d", i))
	}
}
