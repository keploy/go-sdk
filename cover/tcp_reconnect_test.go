//go:build linux || darwin

package cover

// Reconnect safety, backoff and goroutine hygiene of the TCP coverage
// transport (KEPLOY_COVERAGE_ENDPOINT).

import (
	"bytes"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// reviewSpawnSource adds a /spawn handler whose goroutine outlives the
// request: it sleeps, then runs tailWork, lines that belong to the test that
// sent /spawn and to no later test.
const reviewSpawnSource = "package main\n\nimport (\n\t\"fmt\"\n\t\"net/http\"\n\t\"time\"\n)\n\nfunc tailWork() int {\n\tx := 0\n\tfor i := 0; i < 5; i++ {\n\t\tx += i * 7\n\t}\n\treturn x\n}\n\nvar tailSink int\n\nfunc init() {\n\thttp.HandleFunc(\"/spawn\", func(w http.ResponseWriter, r *http.Request) {\n\t\tgo func() {\n\t\t\ttime.Sleep(800 * time.Millisecond)\n\t\t\ttailSink = tailWork()\n\t\t}()\n\t\tfmt.Fprint(w, \"spawned\")\n\t})\n}\n"

func reviewSpawnBin(t *testing.T) string {
	t.Helper()
	dir := shortTempDir(t)
	hook := hookCopy(t, filepath.Join(dir, "c.sock"), filepath.Join(dir, "d.sock"))
	mod := appModuleDir(t)
	if err := os.WriteFile(filepath.Join(mod, "spawn.go"), []byte(reviewSpawnSource), 0o644); err != nil {
		t.Fatal(err)
	}
	return buildByHand(t, hook, mod, "-cover", "-covermode=atomic")
}

// startUntilAck sends START id and reads frames up to its ACK (an INDEX may
// precede it).
func startUntilAck(t *testing.T, c *tcpCollectorConn, id string) {
	t.Helper()
	c.sendCmd(t, "START "+id)
	for {
		line := c.readLine(t, 5*time.Second)
		if strings.HasPrefix(line, "INDEX ") {
			continue
		}
		if line == "ACK" || strings.HasPrefix(line, "ACK ") {
			return
		}
		t.Fatalf("START %s: unexpected frame %q", id, line)
	}
}

func endCov(t *testing.T, c *tcpCollectorConn, id string) map[string]any {
	t.Helper()
	c.sendCmd(t, "END "+id)
	cov := parseJSONFrame(t, c.readLine(t, 10*time.Second), "COV ")
	if ack := c.readLine(t, 5*time.Second); ack != "ACK" && !strings.HasPrefix(ack, "ACK ") {
		t.Fatalf("END %s: want ACK after COV, got %q", id, ack)
	}
	return cov
}

func carriesTail(cov map[string]any) bool {
	files, _ := cov["executedLinesByFile"].(map[string]any)
	for f := range files {
		if strings.HasSuffix(f, "/spawn.go") {
			if ls, _ := files[f].([]any); len(ls) > 0 {
				// The handler lines run during /spawn itself; tailWork's
				// loop is lines 10-13. Any line >= 9 is the tail.
				for _, l := range ls {
					if n, _ := l.(float64); n >= 9 && n <= 13 {
						return true
					}
				}
			}
		}
	}
	return false
}

func failClosed(cov map[string]any) bool {
	if wc, _ := cov["windowCut"].(bool); wc {
		return true
	}
	if c, _ := cov["contaminated"].([]any); len(c) > 0 {
		return true
	}
	return false
}

// TestTCPUnclosedWindowTailIsContaminated is the control: on ONE
// connection, START a; /spawn; START b (a's window never closed); the tail of
// a runs inside b's window. The SDK's unclosed-window logic must mark b.
func TestTCPUnclosedWindowTailIsContaminated(t *testing.T) {
	bin := reviewSpawnBin(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	a := startAppWithTCPEnv(t, bin, "KEPLOY_COVERAGE_ENDPOINT="+ln.Addr().String())
	c := acceptTCPCollector(t, ln, 5*time.Second)
	_ = parseJSONFrame(t, c.readLine(t, 5*time.Second), "HELLO ")

	startUntilAck(t, c, "ts/warm")
	get(t, a, "/twin?n=0")
	_ = endCov(t, c, "ts/warm")

	startUntilAck(t, c, "ts/a")
	get(t, a, "/spawn")
	startUntilAck(t, c, "ts/b")
	get(t, a, "/twin?n=1")
	time.Sleep(1500 * time.Millisecond)
	cov := endCov(t, c, "ts/b")
	t.Logf("b over one connection: tail=%v failClosed=%v rec=%v", carriesTail(cov), failClosed(cov), cov)
	if carriesTail(cov) && !failClosed(cov) {
		t.Fatalf("control: b carries a's tail and is not marked: %v", cov)
	}
}

// TestTCPReconnectDoesNotHandTailToNextTest: START a; /spawn; the
// collector connection drops; the SDK reconnects; START b; a's tail runs in
// b's window. b's record must not carry a's lines as b's own (unmarked).
func TestTCPReconnectDoesNotHandTailToNextTest(t *testing.T) {
	bin := reviewSpawnBin(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	a := startAppWithTCPEnv(t, bin, "KEPLOY_COVERAGE_ENDPOINT="+ln.Addr().String())
	c1 := acceptTCPCollector(t, ln, 5*time.Second)
	_ = parseJSONFrame(t, c1.readLine(t, 5*time.Second), "HELLO ")

	startUntilAck(t, c1, "ts/warm")
	get(t, a, "/twin?n=0")
	_ = endCov(t, c1, "ts/warm")

	startUntilAck(t, c1, "ts/a")
	get(t, a, "/spawn")
	_ = c1.conn.Close() // collector restart / network blip mid-test

	c2 := acceptTCPCollector(t, ln, 5*time.Second)
	_ = parseJSONFrame(t, c2.readLine(t, 5*time.Second), "HELLO ")
	// The END of the interrupted test, on the new connection, must not be
	// taken: it was STARTed on another connection.
	c2.sendCmd(t, "END ts/a")
	for {
		line := c2.readLine(t, 5*time.Second)
		if strings.HasPrefix(line, "INDEX ") {
			continue
		}
		if strings.HasPrefix(line, "COV ") {
			t.Fatalf("END ts/a on the new connection was taken (%q): a START/END pair across a reconnect", line)
		}
		if line != "IGNORED ts/a" {
			t.Fatalf("END ts/a after reconnect: got %q, want IGNORED ts/a", line)
		}
		break
	}
	if ack := c2.readLine(t, 5*time.Second); !strings.HasPrefix(ack, "ACK") {
		t.Fatalf("want ACK after IGNORED, got %q", ack)
	}
	startUntilAck(t, c2, "ts/b")
	get(t, a, "/twin?n=1")
	time.Sleep(1500 * time.Millisecond)
	cov := endCov(t, c2, "ts/b")
	t.Logf("b after reconnect: tail=%v failClosed=%v rec=%v", carriesTail(cov), failClosed(cov), cov)
	if carriesTail(cov) && !failClosed(cov) {
		t.Fatalf("after a reconnect, b's record carries the interrupted test a's goroutine tail (spawn.go tailWork lines) as b's own coverage, unmarked (no windowCut, no contaminated): %v", cov)
	}
}

// TestTCPBackoffAgainstAcceptThenClosePeer: a peer that accepts and closes
// at once (a mesh sidecar whose upstream is down, a crash-looping collector)
// must not be re-dialed at the initial backoff forever, nor log every time.
func TestTCPBackoffAgainstAcceptThenClosePeer(t *testing.T) {
	var buf bytes.Buffer
	var bufMu sync.Mutex
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		bufMu.Lock()
		defer bufMu.Unlock()
		return buf.Write(p)
	}))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepts atomic.Int64
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepts.Add(1)
			_ = conn.Close()
		}
	}()
	client := startTCPClient(ln.Addr().String())
	if client == nil {
		t.Fatal("nil client")
	}
	time.Sleep(4 * time.Second)
	client.Close()
	_ = ln.Close()
	bufMu.Lock()
	logs := strings.Count(buf.String(), "[keploy coverage]")
	out := buf.String()
	bufMu.Unlock()
	n := accepts.Load()
	t.Logf("accepts in 4s: %d, log lines: %d", n, logs)
	// 100ms doubling to a 1s cap is 0.1+0.2+0.4+0.8+1+1 ~ 3.5s: about 6 dials.
	if n > 10 {
		t.Errorf("reconnect does not back off against a peer that accepts and closes: %d dials in 4s (backoff resets to %v on every accept)", n, tcpReconnectInit)
	}
	if logs > 3 {
		t.Errorf("reconnect logs on every short-lived connection: %d lines in 4s:\n%s", logs, out)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestTCPNoGoroutineLeakAcrossReconnects: connect, drop, reconnect, close.
func TestTCPNoGoroutineLeakAcrossReconnects(t *testing.T) {
	origInit, origMax := tcpReconnectInit, tcpReconnectMax
	tcpReconnectInit, tcpReconnectMax = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { tcpReconnectInit, tcpReconnectMax = origInit, origMax })
	runtime.GC()
	base := runtime.NumGoroutine()
	for round := 0; round < 3; round++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		client := startTCPClient(ln.Addr().String())
		for i := 0; i < 3; i++ {
			_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
			conn, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 512)
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _ = conn.Read(buf)
			_ = conn.Close()
		}
		client.Close()
		_ = ln.Close()
	}
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > base && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > base {
		buf := make([]byte, 1<<16)
		n := runtime.Stack(buf, true)
		t.Fatalf("goroutines: %d before, %d after Close\n%s", base, got, buf[:n])
	}
	if s := currentTCPSink(); s != nil {
		t.Fatalf("a closed client left its sink active: %v", s)
	}
}

// TestTCPReconnectTrackingOff: as TestTCPReconnectDoesNotHandTailToNextTest,
// with goroutine tracking off (KEPLOY_GO_GOROUTINE_TRACKING=off, a documented
// knob). Then only the unclosed-window mark can keep b honest.
func TestTCPReconnectTrackingOff(t *testing.T) {
	for _, mode := range []string{"one-connection", "reconnect"} {
		t.Run(mode, func(t *testing.T) {
			bin := reviewSpawnBin(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			a := startAppWithTCPEnv(t, bin, "KEPLOY_COVERAGE_ENDPOINT="+ln.Addr().String(), "KEPLOY_GO_GOROUTINE_TRACKING=off")
			c := acceptTCPCollector(t, ln, 5*time.Second)
			_ = parseJSONFrame(t, c.readLine(t, 5*time.Second), "HELLO ")
			startUntilAck(t, c, "ts/warm")
			get(t, a, "/twin?n=0")
			_ = endCov(t, c, "ts/warm")
			startUntilAck(t, c, "ts/a")
			get(t, a, "/spawn")
			if mode == "reconnect" {
				_ = c.conn.Close()
				c = acceptTCPCollector(t, ln, 5*time.Second)
				_ = parseJSONFrame(t, c.readLine(t, 5*time.Second), "HELLO ")
			}
			startUntilAck(t, c, "ts/b")
			get(t, a, "/twin?n=1")
			time.Sleep(1500 * time.Millisecond)
			cov := endCov(t, c, "ts/b")
			t.Logf("%s, tracking off: tail=%v failClosed=%v rec=%v", mode, carriesTail(cov), failClosed(cov), cov)
			if carriesTail(cov) && !failClosed(cov) {
				t.Fatalf("%s, tracking off: b carries the interrupted test a's tail lines as its own, unmarked: %v", mode, cov)
			}
		})
	}
}
