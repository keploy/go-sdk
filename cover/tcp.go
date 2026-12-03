package cover

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// coverageEndpointEnv enables the persistent TCP coverage transport used
	// in Kubernetes (injected by k8s-proxy's dedupinject.ApplyGoEnvInjection).
	// When unset or empty, this package keeps its Unix-socket transport
	// unchanged.
	coverageEndpointEnv = "KEPLOY_COVERAGE_ENDPOINT"

	// dedupSessionIDEnv and dedupPodUIDEnv are injected by k8s-proxy on replay
	// pods so the TCP collector can bind this connection to its exact replay
	// session in HA deployments (matching java-sdk's HELLO identity fields).
	dedupSessionIDEnv = "KEPLOY_DEDUP_SESSION_ID"
	dedupPodUIDEnv    = "KEPLOY_DEDUP_POD_UID"
	dedupPodNameEnv   = "POD_NAME"

	// goSDKVersion is reported in TCP HELLO frames.
	goSDKVersion = "3.4.1"

	// maxTCPCommandBytes caps the length of a single incoming command line from
	// the collector so a misbehaving peer cannot exhaust app memory.
	maxTCPCommandBytes = 64 * 1024
)

// TCP transport bounds. Variables (not constants) only so tests can exercise
// timeouts and fast reconnects deterministically.
var (
	tcpDialTimeout     = 5 * time.Second
	tcpWriteTimeout    = 30 * time.Second
	tcpKeepAlivePeriod = 30 * time.Second
	tcpReconnectInit   = 100 * time.Millisecond
	tcpReconnectMax    = 1 * time.Second
)

// tcpHelloPayload is the JSON body of the "HELLO <json>" line sent immediately
// upon connecting to k8s-proxy's TCP coverage collector. Field names match
// k8s-proxy's JavaSDKHello / recordPeerHello contract so Go pods are bound by
// SessionID/PodUID in HA and classified as language="go".
type tcpHelloPayload struct {
	Proto                 int    `json:"proto"`
	Language              string `json:"language"`
	SDKVersion            string `json:"sdkVersion"`
	PodUID                string `json:"podUid,omitempty"`
	PodName               string `json:"podName,omitempty"`
	SessionID             string `json:"sessionId,omitempty"`
	ProcessNonce          string `json:"processNonce,omitempty"`
	BuildID               string `json:"buildId,omitempty"`
	WindowCut             bool   `json:"windowCut"`
	Contaminated          bool   `json:"contaminated"`
	ClassMismatch         bool   `json:"classMismatch"`
	Background            bool   `json:"background"`
	AckID                 bool   `json:"ackId"`
	AsyncExecutors        bool   `json:"asyncExecutors"`
	ListenerContamination bool   `json:"listenerContamination"`
}

var (
	tcpProcessNonceOnce sync.Once
	tcpProcessNonceVal  string
)

// newProcessNonceWithErr generates a 128-bit lowercase hex per-process nonce
// from r. Returns ("", err) if r is nil or returns an error/short read so two
// processes can never collide on a deterministic fallback; the empty field is
// omitted from HELLO (omitempty) and k8s-proxy fails closed. Note: on Go
// 1.24+, crypto/rand.Reader never returns an error (OS entropy failure is fatal
// in the runtime); the "" fallback applies to Go 1.21-1.23 builds and custom
// readers.
func newProcessNonceWithErr(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("nil entropy reader")
	}
	var b [16]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// newProcessNonce generates a 128-bit lowercase hex per-process nonce from r,
// returning "" if r cannot supply 16 random bytes.
func newProcessNonce(r io.Reader) string {
	nonce, err := newProcessNonceWithErr(r)
	if err != nil {
		return ""
	}
	return nonce
}

// currentProcessNonce returns this process's stable random nonce, generated
// once per process on first use.
func currentProcessNonce() string {
	tcpProcessNonceOnce.Do(func() {
		nonce, err := newProcessNonceWithErr(rand.Reader)
		if err != nil {
			log.Printf("[keploy coverage] could not generate processNonce (%v); the collector cannot tell this process's reconnects from another process's", err)
		}
		tcpProcessNonceVal = nonce
	})
	return tcpProcessNonceVal
}

// tcpSink writes line-oriented frames onto one active TCP collector connection
// with a bounded write deadline per line.
type tcpSink struct {
	conn    net.Conn
	writeMu sync.Mutex
}

func (s *tcpSink) writeLine(line string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.conn.SetWriteDeadline(time.Now().Add(tcpWriteTimeout)); err != nil {
		return err
	}
	_, err := s.conn.Write([]byte(line))
	return err
}

var (
	// tcpSinkMu guards tcpActiveSink. Lock ordering: always acquire controlMu
	// BEFORE tcpSinkMu (never acquire controlMu while holding tcpSinkMu).
	tcpSinkMu     sync.Mutex
	tcpActiveSink *tcpSink
	// tcpIndexSent tracks whether INDEX has been written on the current TCP
	// connection; guarded by controlMu and reset on every new connection.
	tcpIndexSent bool
	// tcpInterruptedTestID is the test whose START was taken on a collector
	// connection that ended before its END came; guarded by controlMu. Its
	// window stays open, as on the unix path when an END never comes, so the
	// next START runs the unclosed-window logic: that test is marked
	// "unclosed:<id>" and the interrupted test's goroutines are tracked as
	// lingering tails, never counted as the next test's own coverage. Its END
	// on a later connection is not taken (no START/END pair across a
	// reconnect). Cleared by the next START.
	tcpInterruptedTestID string
)

func setTCPSink(s *tcpSink) {
	tcpSinkMu.Lock()
	tcpActiveSink = s
	tcpSinkMu.Unlock()
}

func clearTCPSink(s *tcpSink) {
	tcpSinkMu.Lock()
	if tcpActiveSink == s {
		tcpActiveSink = nil
	}
	tcpSinkMu.Unlock()
}

func currentTCPSink() *tcpSink {
	tcpSinkMu.Lock()
	s := tcpActiveSink
	tcpSinkMu.Unlock()
	return s
}

// deliverRecord sends one JSON coverage/index/background record over the active
// TCP collector connection when TCP mode is connected, or falls back to
// sendRecord (Unix data socket) in Unix mode.
func deliverRecord(data []byte) error {
	if sink := currentTCPSink(); sink != nil {
		return sink.writeLine(frameTCPRecord(data))
	}
	return sendRecord(data)
}

// frameTCPRecord wraps a single-line JSON record with the prefix k8s-proxy's
// TCP readConn expects ("INDEX ", "BACKGROUND ", or "COV ").
func frameTCPRecord(data []byte) string {
	var head struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(data, &head)
	prefix := "COV "
	switch head.Kind {
	case "index":
		prefix = "INDEX "
	case "background":
		prefix = "BACKGROUND "
	}
	body := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r", " "), "\n", " ")
	return prefix + body + "\n"
}

// validateTCPEndpoint validates a host:port address (IPv4, DNS, or bracketed
// IPv6) before starting the TCP client loop.
func validateTCPEndpoint(endpoint string) error {
	host, portStr, err := net.SplitHostPort(endpoint)
	if err != nil {
		return fmt.Errorf("expected host:port: %w", err)
	}
	if strings.TrimSpace(host) == "" {
		return errors.New("empty host")
	}
	port, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid port %q", portStr)
	}
	return nil
}

// buildTCPHello constructs the "HELLO <json>\n" frame for this process.
// buildId is included only when coverage metadata has already been loaded so
// calling this during init (before package main's init initializes coverage)
// never triggers premature metadata reads.
func buildTCPHello() (string, error) {
	controlMu.Lock()
	var bid string
	if meta != nil {
		if id, err := buildID(); err == nil {
			bid = id
		}
	}
	tracking := goroutineTrackingActive()
	controlMu.Unlock()

	windowCut := tracking && supportsGoroutineChildAdoption(runtimeGoVersion())
	h := tcpHelloPayload{
		Proto:                 3,
		Language:              "go",
		SDKVersion:            goSDKVersion,
		PodUID:                strings.TrimSpace(os.Getenv(dedupPodUIDEnv)),
		PodName:               strings.TrimSpace(os.Getenv(dedupPodNameEnv)),
		SessionID:             strings.TrimSpace(os.Getenv(dedupSessionIDEnv)),
		ProcessNonce:          currentProcessNonce(),
		BuildID:               bid,
		WindowCut:             windowCut,
		Contaminated:          true,
		ClassMismatch:         false,
		Background:            true,
		AckID:                 true,
		AsyncExecutors:        false,
		ListenerContamination: false,
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return "", err
	}
	return "HELLO " + string(raw) + "\n", nil
}

// tcpAckLine formats a v3 ACK line while holding controlMu (capsString reads
// meta via goroutineTrackingActive).
func tcpAckLine(coverageActive bool) string {
	controlMu.Lock()
	caps := capsString(coverageActive)
	controlMu.Unlock()
	return "ACK proto=3 caps=" + caps + "\n"
}

// resetForNewTCPConnection runs when a collector connection starts or ends.
// A test window still open (its START taken, its END not yet) is NOT
// discarded: it stays open and is noted as interrupted, so the next START
// handles it exactly as an unclosed window (contamination marks and
// lingering-tail tracking) and its END on a later connection is refused
// (tcpEndOfInterrupted). INDEX is re-armed for the new connection.
func resetForNewTCPConnection() {
	controlMu.Lock()
	if currentTestID != "" {
		tcpInterruptedTestID = currentTestID
	}
	tcpIndexSent = false
	controlMu.Unlock()
}

// tcpEndOfInterrupted reports whether command is the END of the test whose
// START was taken on a collector connection that has since ended.
func tcpEndOfInterrupted(command string) (string, bool) {
	action, id, ok := strings.Cut(command, " ")
	if !ok || action != "END" || id == "" {
		return "", false
	}
	controlMu.Lock()
	defer controlMu.Unlock()
	return id, tcpInterruptedTestID != "" && tcpInterruptedTestID == id && currentTestID == id
}

// tcpNoteCommandRun clears the interrupted mark once a START has run: that
// START handled (or discarded) the interrupted window.
func tcpNoteCommandRun(command string) {
	if action, _, _ := strings.Cut(command, " "); action != "START" {
		return
	}
	controlMu.Lock()
	tcpInterruptedTestID = ""
	controlMu.Unlock()
}

// tcpClient maintains a persistent outbound TCP connection to k8s-proxy's
// dedup coverage collector, reconnecting with bounded backoff on failure.
type tcpClient struct {
	endpoint string
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once

	connMu     sync.Mutex
	activeConn net.Conn
}

// startTCPClient validates endpoint and starts a background reconnect loop.
// Returns nil without crashing the app if endpoint is invalid.
func startTCPClient(endpoint string) *tcpClient {
	endpoint = strings.TrimSpace(endpoint)
	if err := validateTCPEndpoint(endpoint); err != nil {
		log.Printf("[keploy coverage] invalid %s %q (%v); TCP coverage disabled", coverageEndpointEnv, endpoint, err)
		return nil
	}
	c := &tcpClient{
		endpoint: endpoint,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	go c.run()
	return c
}

// Close stops the reconnect loop, closes any active connection, and waits for
// the worker goroutine to exit.
func (c *tcpClient) Close() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		close(c.stopCh)
		c.connMu.Lock()
		conn := c.activeConn
		c.connMu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
	})
	<-c.doneCh
}

func (c *tcpClient) isStopped() bool {
	select {
	case <-c.stopCh:
		return true
	default:
		return false
	}
}

func (c *tcpClient) run() {
	defer close(c.doneCh)
	backoff := tcpReconnectInit
	// quiet is set once a failure was logged, and cleared only by a
	// connection that served a command: a peer that accepts and closes at
	// once (a mesh sidecar whose upstream is down, a crash-looping collector)
	// is logged once, not on every redial.
	quiet := false

	for !c.isStopped() {
		conn, err := net.DialTimeout("tcp", c.endpoint, tcpDialTimeout)
		if err != nil {
			if !c.isStopped() && !quiet {
				quiet = true
				log.Printf("[keploy coverage] could not reach collector at %s (%v); retrying in background (tests remain unmeasured until connected)", c.endpoint, err)
			}
		} else {
			if tc, ok := conn.(*net.TCPConn); ok {
				_ = tc.SetKeepAlive(true)
				_ = tc.SetKeepAlivePeriod(tcpKeepAlivePeriod)
			}
			served, err := c.serveConn(conn)
			if c.isStopped() {
				return
			}
			// Only a connection that carried a command proves the collector
			// is up: only then does the backoff start again from its floor.
			if served {
				backoff, quiet = tcpReconnectInit, false
			}
			if !quiet {
				quiet = true
				if err == nil {
					err = errors.New("closed by the collector")
				}
				log.Printf("[keploy coverage] collector connection to %s ended (%v); reconnecting", c.endpoint, err)
			}
		}
		if !c.sleep(backoff) {
			return
		}
		if backoff *= 2; backoff > tcpReconnectMax {
			backoff = tcpReconnectMax
		}
	}
}

func (c *tcpClient) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-c.stopCh:
		return false
	case <-timer.C:
		return true
	}
}

// serveConn runs one collector connection until it ends. served reports
// whether the collector sent at least one command on it.
func (c *tcpClient) serveConn(conn net.Conn) (served bool, err error) {
	c.connMu.Lock()
	if c.isStopped() {
		c.connMu.Unlock()
		_ = conn.Close()
		return false, nil
	}
	c.activeConn = conn
	c.connMu.Unlock()

	sink := &tcpSink{conn: conn}
	setTCPSink(sink)
	resetForNewTCPConnection()
	defer func() {
		clearTCPSink(sink)
		resetForNewTCPConnection()
		c.connMu.Lock()
		if c.activeConn == conn {
			c.activeConn = nil
		}
		c.connMu.Unlock()
		_ = conn.Close()
	}()

	hello, herr := buildTCPHello()
	if herr != nil {
		return false, fmt.Errorf("encode HELLO: %w", herr)
	}
	if err := sink.writeLine(hello); err != nil {
		return false, fmt.Errorf("write HELLO: %w", err)
	}

	// On a reconnect (once coverage metadata is already loaded), re-send INDEX
	// immediately so the collector classifies this peer as Go even before the
	// next START arrives. On initial startup before main.init, meta is still
	// nil and maybeSendIndexLocked sends INDEX on the first START.
	controlMu.Lock()
	if meta != nil {
		maybeSendIndexLocked()
	}
	controlMu.Unlock()

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 4*1024), maxTCPCommandBytes)
	for scanner.Scan() {
		if c.isStopped() {
			return served, nil
		}
		trimmed := strings.TrimSpace(strings.TrimRight(scanner.Text(), "\r"))
		if trimmed == "" {
			continue
		}
		served = true
		if id, ok := tcpEndOfInterrupted(trimmed); ok {
			// STARTed on a connection that has ended: not this one's to take.
			log.Printf("[keploy coverage] END for %q came on a new collector connection, after the one its START came on ended: its coverage is not sent", id)
			if err := sink.writeLine("IGNORED " + id + "\n"); err != nil {
				return served, fmt.Errorf("write IGNORED: %w", err)
			}
			if err := sink.writeLine(tcpAckLine(false)); err != nil {
				return served, fmt.Errorf("write ACK after IGNORED: %w", err)
			}
			continue
		}
		if trimmed == tableAsk {
			// KTB1 table streaming uses the Unix data socket; on TCP fail closed
			// without touching /tmp/coverage_data.sock and unblock the peer.
			if err := sink.writeLine(tcpAckLine(false)); err != nil {
				return served, fmt.Errorf("write TABLE ACK: %w", err)
			}
			continue
		}
		reply := runCommand(trimmed)
		tcpNoteCommandRun(trimmed)
		if strings.HasPrefix(reply, "IGNORED") {
			action, id, ok := strings.Cut(trimmed, " ")
			if ok && id != "" && (action == "START" || action == "END") {
				if err := sink.writeLine("IGNORED " + id + "\n"); err != nil {
					return served, fmt.Errorf("write IGNORED: %w", err)
				}
			}
			if err := sink.writeLine(tcpAckLine(false)); err != nil {
				return served, fmt.Errorf("write ACK after IGNORED: %w", err)
			}
			continue
		}
		if err := sink.writeLine(reply); err != nil {
			return served, fmt.Errorf("write ACK: %w", err)
		}
	}
	return served, scanner.Err()
}
