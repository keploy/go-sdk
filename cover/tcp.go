package cover

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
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
	BuildID               string `json:"buildId,omitempty"`
	WindowCut             bool   `json:"windowCut"`
	Contaminated          bool   `json:"contaminated"`
	ClassMismatch         bool   `json:"classMismatch"`
	Background            bool   `json:"background"`
	AckID                 bool   `json:"ackId"`
	AsyncExecutors        bool   `json:"asyncExecutors"`
	ListenerContamination bool   `json:"listenerContamination"`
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

// resetForNewTCPConnection discards any half-open test window from a dropped
// connection and re-arms INDEX delivery for the new connection.
func resetForNewTCPConnection() {
	controlMu.Lock()
	currentTestID = ""
	prevTestID = ""
	activeTracking = false
	activeTruncatedStart = false
	startGids = nil
	startIdleStates = nil
	activeContaminated = nil
	tcpIndexSent = false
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
	loggedFail := false

	for !c.isStopped() {
		conn, err := net.DialTimeout("tcp", c.endpoint, tcpDialTimeout)
		if err != nil {
			if !c.isStopped() && !loggedFail {
				loggedFail = true
				log.Printf("[keploy coverage] could not reach collector at %s (%v); retrying in background (tests remain unmeasured until connected)", c.endpoint, err)
			}
			if !c.sleep(backoff) {
				return
			}
			if backoff < tcpReconnectMax {
				backoff *= 2
				if backoff > tcpReconnectMax {
					backoff = tcpReconnectMax
				}
			}
			continue
		}

		// Connected: reset backoff and failure-log latch.
		backoff = tcpReconnectInit
		loggedFail = false
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(tcpKeepAlivePeriod)
		}
		if err := c.serveConn(conn); err != nil && !c.isStopped() {
			log.Printf("[keploy coverage] collector connection to %s ended (%v); reconnecting", c.endpoint, err)
		}
		if !c.sleep(backoff) {
			return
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

func (c *tcpClient) serveConn(conn net.Conn) error {
	c.connMu.Lock()
	if c.isStopped() {
		c.connMu.Unlock()
		_ = conn.Close()
		return nil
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

	hello, err := buildTCPHello()
	if err != nil {
		return fmt.Errorf("encode HELLO: %w", err)
	}
	if err := sink.writeLine(hello); err != nil {
		return fmt.Errorf("write HELLO: %w", err)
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
			return nil
		}
		trimmed := strings.TrimSpace(strings.TrimRight(scanner.Text(), "\r"))
		if trimmed == "" {
			continue
		}
		if trimmed == tableAsk {
			// KTB1 table streaming uses the Unix data socket; on TCP fail closed
			// without touching /tmp/coverage_data.sock and unblock the peer.
			if err := sink.writeLine(tcpAckLine(false)); err != nil {
				return fmt.Errorf("write TABLE ACK: %w", err)
			}
			continue
		}
		reply := runCommand(trimmed)
		if strings.HasPrefix(reply, "IGNORED") {
			action, id, ok := strings.Cut(trimmed, " ")
			if ok && id != "" && (action == "START" || action == "END") {
				if err := sink.writeLine("IGNORED " + id + "\n"); err != nil {
					return fmt.Errorf("write IGNORED: %w", err)
				}
			}
			if err := sink.writeLine(tcpAckLine(false)); err != nil {
				return fmt.Errorf("write ACK after IGNORED: %w", err)
			}
			continue
		}
		if err := sink.writeLine(reply); err != nil {
			return fmt.Errorf("write ACK: %w", err)
		}
	}
	return scanner.Err()
}
