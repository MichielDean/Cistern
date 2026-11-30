package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"

	// goprof: net/http/pprof only for its Handler() symbols — its init()
	// registers on DefaultServeMux, which this server does not use.
	goprof "net/http/pprof"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/MichielDean/cistern/internal/aqueduct"
	"github.com/MichielDean/cistern/internal/castellarius"
	"github.com/MichielDean/cistern/internal/cistern"
	"github.com/MichielDean/cistern/internal/skills"
	"github.com/MichielDean/cistern/internal/tracker"
	"github.com/creack/pty"
)

//go:embed assets/static
var staticAssets embed.FS

// wsWriteTimeout is the per-frame write deadline set on the hijacked net.Conn
// before each wsSendText call. Without this, a client that disappears via a
// network partition (no TCP FIN) causes the goroutine to block indefinitely
// inside bufio.Writer.Flush.
const wsWriteTimeout = 10 * time.Second

// wsTuiReadTimeout is the read deadline applied in the /ws/tui WS handler's
// frame-reader goroutine (B). It is reset after each received frame to keep
// active sessions alive. Without a deadline, a network partition + idle PTY
// leaks goroutines A (ptmx.Read) and B (io.ReadFull) — neither gets an error,
// and cancel() is never called. Five minutes allows long idle-but-connected
// sessions while still reaping silently-partitioned ones.
const wsTuiReadTimeout = 5 * time.Minute

// wsMaxClientPayload is the maximum payload size accepted from a client frame.
// Client→server frames carry only resize JSON (~40 bytes) or close frames,
// so 4 KiB is generous. This prevents a malicious client from triggering
// unbounded memory allocation via a forged frame length header.
const wsMaxClientPayload = 4096

// ptyReadBufSize is the read buffer for forwarding PTY output to WebSocket.
const ptyReadBufSize = 4096

// Field length limits for input validation.
const (
	maxTitleLen       = 256
	maxRepoLen        = 128
	maxDescriptionLen = 4096
	maxContentLen     = 65536
	maxDependsOnLen   = 128
	maxNotesLen       = 65536
	maxReasonLen      = 65536
	maxPerPage        = 500
	maxImportKeyLen   = 128
)

// apiMaxBodyBytes is the maximum request body size accepted by API endpoints.
// Prevents unbounded memory consumption from large payloads.
const apiMaxBodyBytes = 1 << 20 // 1 MiB

// maxDropletSSEConnections limits the number of simultaneous SSE connections
// for droplet detail streams, preventing resource exhaustion independent of
// log viewer connections.
const maxDropletSSEConnections = 64

// maxLogSSEConnections limits the number of simultaneous SSE connections
// for log viewer streams. Separate from droplet connections so log viewers
// cannot starve dashboard detail views.
const maxLogSSEConnections = 32

// maxDashboardSSEConnections limits the number of simultaneous SSE connections
// for the aggregate dashboard-events stream. Each open connection runs a
// fetch loop forever, so an unhinted reconnect loop (browser retry, LB probe)
// would otherwise stack connections without bound — the primary suspect in
// the 2.6G OOM incident (ci-5n337).
const maxDashboardSSEConnections = 32

// maxPendingFrameBytes caps the DashboardTUI pending-frame buffer. Terminal
// output normally arrives between repaint markers (\033[2J\033[H), but a
// child that stops emitting markers (partial-line updates, a different TUI,
// terminal noise) would otherwise grow this single long-lived buffer forever
// in the 24/7 broadcast loop. 1 MiB is ~30× a full 80×24 ANSI frame.
const maxPendingFrameBytes = 1 << 20

// dashboardDiagInterval is how often RunDashboardWeb logs a one-line memory
// sample (RSS, heap, goroutines). One line ≈ 100 bytes → <12 KB/day in
// web.log, which is acceptable given that log's existing growth.
const dashboardDiagInterval = 15 * time.Minute

// defaultDiagRSSThreshold is the process-RSS level (256 MiB) at which the
// web-diag sampler records a WARN + mem_warn events row. It is half of the
// 512M memory cap in cistern-web.service (MemoryMax=512M) — a visibility
// margin before systemd kills the process. Kept consistent with that file by
// TestDefaultDiagRSSThresholdMatchesMemoryMax (drift guard); overridable at
// runtime via diagRSSThresholdEnv.
const defaultDiagRSSThreshold int64 = 256 << 20

// diagRSSThresholdEnv is the environment variable that overrides
// defaultDiagRSSThreshold for the web-diag sampler. Read once at ticker
// start; an unparseable value falls back to the default with a Warn.
const diagRSSThresholdEnv = "CISTERN_WEB_DIAG_RSS_THRESHOLD"

// diagEventDropletID is the sentinel droplet id used for process-level mem_warn
// events rows (events.droplet_id is NOT NULL but has no foreign key, so a
// nonexistent sentinel id is valid and lists fine).
const diagEventDropletID = "web-process"

// sseConnectionLimiter is a reusable per-endpoint cap on concurrent SSE
// connections. Instances are constructed in newDashboardMuxInternalWith and
// closed over by handlers — no package-level mutable state.
type sseConnectionLimiter struct {
	max     int64
	current int64
}

// newSSEConnectionLimiter creates a limiter capped at max (must be ≥ 1).
func newSSEConnectionLimiter(max int64) *sseConnectionLimiter {
	if max < 1 {
		max = 1
	}
	return &sseConnectionLimiter{max: max}
}

// acquire reserves a slot. It returns false when the limiter is at capacity;
// in that case no slot is consumed.
func (l *sseConnectionLimiter) acquire() bool {
	for {
		cur := atomic.LoadInt64(&l.current)
		if cur >= l.max {
			return false
		}
		if atomic.CompareAndSwapInt64(&l.current, cur, cur+1) {
			return true
		}
	}
}

// release frees a previously acquired slot. Never call it beyond acquire count.
func (l *sseConnectionLimiter) release() {
	if atomic.AddInt64(&l.current, -1) < 0 {
		atomic.StoreInt64(&l.current, 0)
	}
}

// currentCount reports the number of currently held slots (for tests/metrics).
func (l *sseConnectionLimiter) currentCount() int64 {
	return atomic.LoadInt64(&l.current)
}

// dashboardDefaultFontFamily is the CSS font-family fallback used when
// dashboard_font_family is not set in cistern.yaml.
const dashboardDefaultFontFamily = "'Cascadia Code','JetBrains Mono','DejaVu Sans Mono','Fira Code','Menlo','Consolas','Liberation Mono',monospace"

// WebSocket opcodes (RFC 6455 §5.2).
const (
	wsOpcodeText   = 0x1
	wsOpcodeBinary = 0x2
	wsOpcodeClose  = 0x8
)

// aqueductSessionInfo holds the tmux session name and droplet context for an
// active aqueduct worker.
type aqueductSessionInfo struct {
	sessionID string
	dropletID string
	title     string
	elapsed   time.Duration
}

// lookupAqueductSession returns session info for every in_progress droplet
// assigned to the named worker, in List order. Worker names are only unique
// per repo, so multiple repos can match the same name — the entries are
// returned with repo-qualified session IDs and the caller picks the one whose
// tmux session is alive. Returns an empty (non-nil) slice when none.
func lookupAqueductSession(dbPath, name string) []aqueductSessionInfo {
	sessions := []aqueductSessionInfo{}
	c, err := cistern.New(dbPath, "")
	if err != nil {
		return sessions
	}
	defer c.Close()

	items, err := c.List("", "in_progress")
	if err != nil {
		return sessions
	}
	for _, item := range items {
		if item.Assignee != name {
			continue
		}
		sessions = append(sessions, aqueductSessionInfo{
			sessionID: item.Repo + "-" + name,
			dropletID: item.ID,
			title:     item.Title,
			elapsed:   time.Since(item.UpdatedAt),
		})
	}
	return sessions
}

// pickAliveSession returns the first session the capturer confirms alive,
// falling back to the first entry when none are alive (this preserves the
// single-worker behavior). Returns false when sessions is empty.
func pickAliveSession(sessions []aqueductSessionInfo, capturer Capturer) (aqueductSessionInfo, bool) {
	if len(sessions) == 0 {
		return aqueductSessionInfo{}, false
	}
	for _, s := range sessions {
		if capturer.HasSession(s.sessionID) {
			return s, true
		}
	}
	return sessions[0], true
}

// parsePeekLines reads the optional ?lines= query parameter, falling back to
// defaultPeekLines.
func parsePeekLines(r *http.Request) int {
	if v := r.URL.Query().Get("lines"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultPeekLines
}

// isValidAqueductName validates that an aqueduct name contains only
// alphanumeric characters, hyphens, and underscores — characters safe for
// use in tmux session names. Rejects names containing tmux metacharacters
// (colon, dot, shell operators) that could enable tmux injection.
func isValidAqueductName(name string) bool {
	if name == "" {
		return false
	}
	for _, ch := range name {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

// isValidTrackerKey validates that a tracker issue key contains only
// alphanumeric characters, hyphens, and underscores — the format expected
// by issue trackers (e.g., "PROJ-123"). Rejects keys containing slashes,
// dots, or other characters that could enable path traversal when the key
// is concatenated into a URL path segment.
func isValidTrackerKey(key string) bool {
	if key == "" {
		return false
	}
	for _, ch := range key {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

// wsAcceptKey computes Sec-WebSocket-Accept per RFC 6455 §4.2.2.
func wsAcceptKey(clientKey string) string {
	const magic = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	h := sha1.New()
	h.Write([]byte(clientKey + magic))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// wsSendText writes a WebSocket text frame to the buffered writer and flushes.
// The server never masks frames (RFC 6455 §5.1).
func wsSendText(w *bufio.Writer, data string) error {
	return wsSendFrame(w, wsOpcodeText, []byte(data))
}

// wsSendBinary writes a WebSocket binary frame.
// Use for raw PTY output which may contain non-UTF-8 bytes — text frames
// with invalid UTF-8 cause browsers to close the connection immediately.
func wsSendBinary(w *bufio.Writer, data []byte) error {
	return wsSendFrame(w, wsOpcodeBinary, data)
}

// wsClosePayload builds a WebSocket close frame payload (status code + reason).
func wsClosePayload(code int, reason string) []byte {
	buf := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(buf[:2], uint16(code))
	copy(buf[2:], reason)
	return buf
}

// wsSendFrame writes a single unfragmented WebSocket frame (FIN=1) and flushes.
func wsSendFrame(w *bufio.Writer, opcode byte, payload []byte) error {
	n := len(payload)
	var header [10]byte
	header[0] = 0x80 | opcode // FIN + opcode
	var hLen int
	switch {
	case n < 126:
		header[1] = byte(n)
		hLen = 2
	case n < 65536:
		header[1] = 0x7E
		binary.BigEndian.PutUint16(header[2:4], uint16(n))
		hLen = 4
	default:
		header[1] = 0x7F
		binary.BigEndian.PutUint64(header[2:10], uint64(n))
		hLen = 10
	}
	if _, err := w.Write(header[:hLen]); err != nil {
		return err
	}
	if _, err := w.Write(payload); err != nil {
		return err
	}
	return w.Flush()
}

// handleTuiTextFrame processes a WebSocket text frame received by the /ws/tui
// handler. If payload decodes to a resize JSON message the resize callback is
// invoked with the requested dimensions. For any other payload (non-JSON, JSON
// without a "resize" key, etc.) the raw bytes are forwarded verbatim to ptmx as
// keystroke input — this is how xterm.js onData sequences (e.g. "\x1b[A" for
// up arrow) reach the running TUI subprocess.
func handleTuiTextFrame(payload []byte, ptmx io.Writer, resize func(cols, rows uint16)) {
	var msg struct {
		Resize *struct {
			Cols uint16 `json:"cols"`
			Rows uint16 `json:"rows"`
		} `json:"resize"`
	}
	if json.Unmarshal(payload, &msg) == nil && msg.Resize != nil {
		resize(msg.Resize.Cols, msg.Resize.Rows)
		return
	}
	_, _ = ptmx.Write(payload)
}

// wsReadClientFrame reads one WebSocket frame from a client (potentially masked).
// It returns the opcode, payload, and any read error. buf is reused across calls
// to avoid per-frame allocation; if the payload exceeds len(buf), a new slice is
// allocated and returned as the buf going forward.
func wsReadClientFrame(br *bufio.Reader, buf []byte) (opcode byte, payload []byte, newBuf []byte, err error) {
	var header [2]byte
	if _, err = io.ReadFull(br, header[:]); err != nil {
		return 0, nil, buf, err
	}
	opcode = header[0] & 0x0F
	masked := header[1]&0x80 != 0
	rawLen := int(header[1] & 0x7F)

	// RFC 6455 §5.1: clients MUST mask all frames to the server.
	if !masked {
		return 0, nil, buf, fmt.Errorf("unmasked client frame (RFC 6455 §5.1)")
	}

	var payloadLen int
	switch rawLen {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, buf, err
		}
		payloadLen = int(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, buf, err
		}
		extLen := binary.BigEndian.Uint64(ext[:])
		// Guard before int conversion: a value > wsMaxClientPayload but < math.MaxInt
		// would pass the int-typed check below, so reject it here first.
		if extLen > uint64(wsMaxClientPayload) {
			return 0, nil, buf, fmt.Errorf("client frame payload %d exceeds max %d", extLen, wsMaxClientPayload)
		}
		payloadLen = int(extLen)
	default:
		payloadLen = rawLen
	}

	if payloadLen > wsMaxClientPayload {
		return 0, nil, buf, fmt.Errorf("client frame payload %d exceeds max %d", payloadLen, wsMaxClientPayload)
	}

	var mask [4]byte
	if _, err = io.ReadFull(br, mask[:]); err != nil {
		return 0, nil, buf, err
	}

	if payloadLen > len(buf) {
		buf = make([]byte, payloadLen)
	}
	if _, err = io.ReadFull(br, buf[:payloadLen]); err != nil {
		return 0, nil, buf, err
	}
	for i := range buf[:payloadLen] {
		buf[i] ^= mask[i%4]
	}
	return opcode, buf[:payloadLen], buf, nil
}

// isAllowedWSOrigin returns true for localhost and private-network (RFC 1918)
// addresses. The dashboard is a local tool — LAN access is expected.
func isAllowedWSOrigin(host string) bool {
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "lobsterdog.local" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		_, network, _ := net.ParseCIDR(cidr)
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// wsUpgrade performs the RFC 6455 handshake. On success it returns the hijacked
// connection and its buffered read-writer. On failure it writes an HTTP error
// and returns a non-nil error.
func wsUpgrade(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter, error) {
	// Validate Origin header to prevent cross-origin WebSocket hijacking.
	// Browsers allow JS on any origin to connect to localhost WS endpoints, so
	// the localhost binding alone is not sufficient protection.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil {
			http.Error(w, "invalid Origin header", http.StatusForbidden)
			return nil, nil, fmt.Errorf("invalid Origin header: %w", err)
		}
		h := u.Hostname()
		if !isAllowedWSOrigin(h) {
			http.Error(w, "cross-origin WebSocket request rejected", http.StatusForbidden)
			return nil, nil, fmt.Errorf("cross-origin WebSocket rejected: %s", origin)
		}
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return nil, nil, fmt.Errorf("not a websocket request")
	}
	key := r.Header.Get("Sec-Websocket-Key")
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, nil, fmt.Errorf("missing Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return nil, nil, fmt.Errorf("hijacking not supported")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + wsAcceptKey(key) + "\r\n" +
		"\r\n"
	if _, err := brw.WriteString(resp); err != nil {
		conn.Close()
		return nil, nil, err
	}
	if err := brw.Flush(); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, brw, nil
}

// repaintMarker is the escape sequence Bubble Tea emits at the start of every
// full-screen repaint when running with WithAltScreen: erase display (\033[2J)
// followed by cursor home (\033[H). broadcast() uses it to detect frame boundaries.
var repaintMarker = []byte("\033[2J\033[H")

// tuiFrameFlushDelay is how long broadcast() waits after the most recent PTY
// chunk before committing the pending frame as lastFrame. This ensures that an
// idle TUI still exposes a fresh snapshot to new connections even when no second
// repaint marker arrives to trigger the normal commit path.
const tuiFrameFlushDelay = 200 * time.Millisecond

// tuiClientChanSize is the per-client send-channel depth. Excess frames are
// dropped for slow clients so one lagging consumer cannot stall the broadcast loop.
const tuiClientChanSize = 64

// tuiRestartDelay is the pause between child process exit and automatic restart.
const tuiRestartDelay = 500 * time.Millisecond

// tuiMaxBackoff is the maximum delay between retries when spawn fails repeatedly.
// Spawn failures (missing binary, PTY allocation error) use exponential backoff
// starting at tuiRestartDelay and capping here, preventing a busy-wait loop.
const tuiMaxBackoff = 30 * time.Second

// tuiClient is one active WebSocket consumer of DashboardTUI's broadcast.
type tuiClient struct {
	ch chan []byte
}

// DashboardTUI manages a singleton ct-dashboard child process, tracks the last
// complete repaint frame, and fans out to all connected WebSocket clients.
// The child process survives WebSocket disconnects; only explicit Stop shuts it down.
type DashboardTUI struct {
	exe     string
	cfgPath string
	dbPath  string

	// spawnFn creates a new PTY session. If nil, defaultSpawn is used.
	// Override in tests to inject a controllable in-process connection.
	spawnFn func() (rwc io.ReadWriteCloser, resizeFn func(cols, rows uint16), waitFn func(), err error)

	mu         sync.Mutex
	rwc        io.ReadWriteCloser      // current PTY/pipe master (protected by mu)
	resizeFn   func(cols, rows uint16) // current resize callback (protected by mu)
	clients    map[*tuiClient]struct{} // active WS consumers (protected by mu)
	lastFrame  []byte                  // last committed complete repaint frame (protected by mu)
	pending    []byte                  // frame being accumulated since last repaint marker (protected by mu)
	inFrame    bool                    // true once the first repaint marker has been seen (protected by mu)
	flushTimer *time.Timer             // commits pending to lastFrame after idle period (protected by mu)
	flushGen   uint64                  // generation counter; stale timer callbacks compare and abort (protected by mu)

	stopCh chan struct{} // closed by Stop to terminate run loop
	doneCh chan struct{} // closed when run loop has fully exited
}

// newDashboardTUI creates a DashboardTUI. Call Start to begin the child process lifecycle.
func newDashboardTUI(exe, cfgPath, dbPath string) *DashboardTUI {
	return &DashboardTUI{
		exe:     exe,
		cfgPath: cfgPath,
		dbPath:  dbPath,
		clients: make(map[*tuiClient]struct{}),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
	}
}

// Start begins the child process lifecycle goroutine.
func (d *DashboardTUI) Start() {
	go d.run()
}

// Stop terminates the run loop and the current child process, blocking until done.
func (d *DashboardTUI) Stop() {
	close(d.stopCh)
	<-d.doneCh
}

// run is the main lifecycle loop: spawn → read → restart.
// Successful spawns restart with tuiRestartDelay. Spawn failures use exponential
// backoff (starting at tuiRestartDelay, doubling each failure, capped at tuiMaxBackoff)
// to avoid a busy-wait goroutine when the binary is missing or PTY allocation fails.
func (d *DashboardTUI) run() {
	defer close(d.doneCh)
	backoff := tuiRestartDelay
	for {
		select {
		case <-d.stopCh:
			return
		default:
		}
		var delay time.Duration
		if d.runOnce() {
			// Child spawned and ran (exited naturally or was stopped). Restart quickly.
			delay = tuiRestartDelay
			backoff = tuiRestartDelay // reset exponential backoff
		} else {
			// Spawn failed. Apply exponential backoff.
			delay = backoff
			backoff *= 2
			if backoff > tuiMaxBackoff {
				backoff = tuiMaxBackoff
			}
		}
		// Pause before restart, or exit immediately if stopped.
		select {
		case <-d.stopCh:
			return
		case <-time.After(delay):
		}
	}
}

// runOnce spawns the child process once and reads its PTY output until it exits.
// It returns true if the spawn succeeded (child ran until exit), or false if
// spawn itself failed, so the caller can apply appropriate retry backoff.
func (d *DashboardTUI) runOnce() bool {
	spawn := d.spawnFn
	if spawn == nil {
		spawn = d.defaultSpawn
	}
	rwc, resizeFn, waitFn, err := spawn()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ct dashboard: spawn error: %v\n", err)
		return false
	}

	d.mu.Lock()
	d.rwc = rwc
	d.resizeFn = resizeFn
	d.mu.Unlock()

	// onceDone is closed when runOnce returns; the watchdog goroutine uses it to
	// distinguish natural process exit from an explicit Stop call.
	onceDone := make(chan struct{})
	defer close(onceDone)

	defer func() {
		rwc.Close() //nolint:errcheck
		if waitFn != nil {
			waitFn()
		}
		d.mu.Lock()
		if d.rwc == rwc {
			d.rwc = nil
			d.resizeFn = nil
		}
		d.mu.Unlock()
	}()

	// Watchdog: when Stop is called, close rwc to unblock the Read below.
	go func() {
		select {
		case <-d.stopCh:
			rwc.Close() //nolint:errcheck
		case <-onceDone:
		}
	}()

	buf := make([]byte, ptyReadBufSize)
	for {
		n, err := rwc.Read(buf)
		if n > 0 {
			d.broadcast(bytes.Clone(buf[:n]))
		}
		if err != nil {
			return true
		}
	}
}

// defaultSpawn starts a ct-dashboard child process in a PTY and returns the PTY
// master, a resize callback, a cleanup function, and any error.
func (d *DashboardTUI) defaultSpawn() (io.ReadWriteCloser, func(cols, rows uint16), func(), error) {
	if d.exe == "" {
		return nil, nil, nil, fmt.Errorf("no executable")
	}
	cmd := exec.Command(d.exe, "dashboard", "--db", d.dbPath)
	// Force true-color environment so Bubble Tea renders with full ANSI colors.
	// The web server inherits TERM=dumb from systemd; without these overrides
	// lipgloss strips all colors and the TUI renders black and white.
	cmd.Env = append(os.Environ(),
		"CT_CISTERN_CONFIG="+d.cfgPath,
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
	)
	ptmx, err := pty.Start(cmd)
	if err != nil {
		return nil, nil, nil, err
	}
	_ = pty.Setsize(ptmx, &pty.Winsize{Rows: 24, Cols: 80})
	resizeFn := func(cols, rows uint16) {
		_ = pty.Setsize(ptmx, &pty.Winsize{Rows: rows, Cols: cols})
	}
	waitFn := func() {
		cmd.Process.Kill() //nolint:errcheck
		cmd.Wait()         //nolint:errcheck
	}
	return ptmx, resizeFn, waitFn, nil
}

// broadcast updates the lastFrame state and sends chunk to all registered clients.
// Slow clients have frames dropped rather than blocking the broadcast loop.
func (d *DashboardTUI) broadcast(chunk []byte) {
	d.mu.Lock()
	d.frameAccumulate(chunk)
	// Snapshot client list under lock to avoid holding the lock during sends.
	clients := make([]*tuiClient, 0, len(d.clients))
	for c := range d.clients {
		clients = append(clients, c)
	}
	d.mu.Unlock()

	for _, c := range clients {
		select {
		case c.ch <- chunk:
		default:
			// Slow client: drop frame.
		}
	}
}

// frameAccumulate detects repaint boundaries in chunk and updates lastFrame.
// A repaint boundary is marked by repaintMarker (\033[2J\033[H). When a marker
// is found, the accumulated pending frame is committed as lastFrame and a new
// pending frame begins at the marker. An idle-flush timer commits the current
// pending frame if no second marker arrives within tuiFrameFlushDelay.
// Must be called with d.mu held.
func (d *DashboardTUI) frameAccumulate(chunk []byte) {
	rest := chunk
	for len(rest) > 0 {
		idx := bytes.Index(rest, repaintMarker)
		if idx < 0 {
			if d.inFrame {
				if len(d.pending) > maxPendingFrameBytes {
					// The child emitted more than maxPendingFrameBytes of
					// output between repaint markers. Discard the overgrown
					// frame rather than letting this long-lived buffer grow
					// forever in the broadcast loop.
					slog.Warn("tui-bridge: pending frame exceeded cap; discarding",
						"bytes", len(d.pending), "cap", maxPendingFrameBytes)
					d.inFrame = false
					d.pending = nil
				} else {
					d.pending = append(d.pending, rest...)
					d.scheduleFlush()
				}
			}
			return
		}
		if d.inFrame {
			d.lastFrame = append(bytes.Clone(d.pending), rest[:idx]...)
			d.pending = d.pending[:0]
		}
		d.pending = bytes.Clone(repaintMarker)
		d.inFrame = true
		rest = rest[idx+len(repaintMarker):]
	}
	// Chunk ended at a repaint marker; arm the flush timer so an idle TUI
	// still exposes a snapshot to new connections.
	if d.inFrame {
		d.scheduleFlush()
	}
}

// scheduleFlush arms (or resets) the idle-flush timer. Must be called with d.mu held.
func (d *DashboardTUI) scheduleFlush() {
	if d.flushTimer != nil {
		d.flushTimer.Stop()
	}
	d.flushGen++
	gen := d.flushGen
	d.flushTimer = time.AfterFunc(tuiFrameFlushDelay, func() { d.flushPendingFrame(gen) })
}

// flushPendingFrame commits the current pending frame as lastFrame. It is called
// by the flush timer when no second repaint marker has arrived within tuiFrameFlushDelay.
// gen is the generation at the time the timer was armed; if d.flushGen has advanced
// the callback is stale and must not overwrite a properly committed lastFrame.
func (d *DashboardTUI) flushPendingFrame(gen uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.flushGen != gen {
		return
	}
	if d.inFrame && len(d.pending) > 0 {
		// Clone instead of aliasing: lastFrame must survive subsequent
		// appends to pending, and pending must reset so the buffer does not
		// grow without bound between markers.
		d.lastFrame = bytes.Clone(d.pending)
		d.pending = d.pending[:0]
	}
	d.flushTimer = nil
}

// attach registers a new WebSocket client. It returns the client handle and the
// initial snapshot to send on connect or reconnect. The snapshot is repaintMarker
// prepended to lastFrame (nil if no frame has been committed yet). The leading
// marker is injected unconditionally — even when lastFrame already starts with one
// — so xterm.js always begins from a clean erase+cursor-home state regardless of
// prior render history.
// The caller must call detach when the WebSocket closes.
func (d *DashboardTUI) attach() (*tuiClient, []byte) {
	c := &tuiClient{ch: make(chan []byte, tuiClientChanSize)}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clients[c] = struct{}{}
	var snapshot []byte
	if len(d.lastFrame) > 0 {
		snapshot = append(bytes.Clone(repaintMarker), d.lastFrame...)
	}
	return c, snapshot
}

// detach unregisters the client. The child process continues running.
func (d *DashboardTUI) detach(c *tuiClient) {
	d.mu.Lock()
	delete(d.clients, c)
	d.mu.Unlock()
}

// resize updates the PTY dimensions if the child process is running.
// It injects a repaintMarker into frameAccumulate before calling the PTY resize
// callback so the current pending frame is committed as lastFrame. This ensures
// the Bubble Tea redraw triggered by SIGWINCH starts from a fresh frame boundary,
// preventing stale compound frames from being delivered to new clients.
func (d *DashboardTUI) resize(cols, rows uint16) {
	d.mu.Lock()
	fn := d.resizeFn
	if fn != nil {
		d.frameAccumulate(repaintMarker)
	}
	d.mu.Unlock()
	if fn != nil {
		fn(cols, rows)
	}
}

// Write forwards keystroke bytes to the PTY. Implements io.Writer for
// handleTuiTextFrame. Drops silently if no child process is running.
func (d *DashboardTUI) Write(p []byte) (int, error) {
	d.mu.Lock()
	rwc := d.rwc
	d.mu.Unlock()
	if rwc == nil {
		return len(p), nil
	}
	return rwc.Write(p)
}

// newDashboardMux returns an http.Handler for the web dashboard.
// Exposed for testing. The /ws/tui endpoint is disabled (tui=nil).
func newDashboardMux(cfgPath, dbPath string) http.Handler {
	return newDashboardMuxInternal(cfgPath, dbPath, nil)
}

// newDashboardMuxWith returns an http.Handler for the web dashboard with custom
// fetcher and refresh intervals. Exposed for testing. The optional trailing
// argument is the shared SSE feed's lifetime context; omitting it means
// context.Background (feed runs until process exit).
func newDashboardMuxWith(cfgPath, dbPath string, fetcher func(cfg, db string) (*DashboardData, error), fastInterval, slowInterval time.Duration, feedCtx ...context.Context) http.Handler {
	return newDashboardMuxInternalWith(pickFeedCtx(feedCtx), cfgPath, dbPath, nil, fetcher, fastInterval, slowInterval)
}

// pickFeedCtx resolves a trailing optional context parameter: the first
// non-nil element, else context.Background.
func pickFeedCtx(feedCtx []context.Context) context.Context {
	if len(feedCtx) > 0 && feedCtx[0] != nil {
		return feedCtx[0]
	}
	return context.Background()
}

// setSSEHeaders writes the standard headers every SSE stream on this server
// uses. Callers must still Flush the response themselves if they need the
// headers on the wire before the first event.
func setSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
}

// makeDashboardEventsHandler returns an http.HandlerFunc for the SSE dashboard events
// endpoint. Parameterised so tests can inject a custom fetcher and intervals.
// Concurrent connections are capped at maxDashboardSSEConnections; when the
// fetcher fails, the last valid DashboardData remains the hash baseline and an
// `event: error` frame is sent instead of a null-data frame.
func makeDashboardEventsHandler(feedCtx context.Context, cfgPath, dbPath string, fetcher func(string, string) (*DashboardData, error), fastInterval, slowInterval time.Duration) http.HandlerFunc {
	limiter := newSSEConnectionLimiter(maxDashboardSSEConnections)
	// One shared feed serves every connected SSE client (ci-y7pvo): the
	// per-connection fetch loop this replaced ran fetchDashboardData — each
	// call a fresh cgo SQLite open/read/close — once per client per tick, so
	// work scaled with connected clients instead of data. Now it scales once
	// per tick. The feed lives for the lifetime of feedCtx: server shutdown
	// in production, test teardown in tests.
	feed := newSharedDashboardFeed(func() (*DashboardData, error) {
		return fetcher(cfgPath, dbPath)
	}, fastInterval, slowInterval)
	feed.Start(feedCtx)
	return func(w http.ResponseWriter, r *http.Request) {
		if !limiter.acquire() {
			writeAPIError(w, http.StatusServiceUnavailable, "too many dashboard SSE connections")
			return
		}
		defer limiter.release()

		setSSEHeaders(w)

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}

		sendEvent := func(d *DashboardData) {
			if b, err := json.Marshal(d); err == nil {
				fmt.Fprintf(w, "data: %s\n\n", b)
				flusher.Flush()
			}
		}
		sendError := func(err error) {
			fmt.Fprintf(w, "event: error\ndata: %s\n\n", sanitizeSSEData(err.Error()))
			flusher.Flush()
		}

		frames, cancel := feed.subscribe(r.Context())
		defer cancel()
		// Keep the wire contract's synchronous baseline: the feed's newest
		// cached snapshot, else a single-flight fetch (never per tick, so
		// the per-tick DB churn ci-y7pvo targets stays gone). One-flight via
		// baseline() — never a duplicate direct fetch racing the awakened
		// run loop on the same database.
		data, fetchErr := feed.baseline()
		if fetchErr != nil {
			slog.Warn("dashboard-events: initial fetch failed; sending error frame",
				"error", fetchErr)
			sendError(fetchErr)
			return
		}
		sendEvent(data)

		for {
			select {
			case <-r.Context().Done():
				return
			case msg, ok := <-frames:
				if !ok {
					return
				}
				if msg.err != nil {
					// The fetcher failure stays inside the feed's hash
					// baseline, so adaptive backoff is not corrupted;
					// clients get the `event: error` frame.
					slog.Warn("dashboard-events: fetch failed; sending error frame",
						"error", msg.err)
					sendError(msg.err)
					continue
				}
				sendEvent(msg.data)
			}
		}
	}
}

// ── shared dashboard feed (ci-y7pvo) ──

// feedSubscriberChanSize is each subscriber's send-channel depth. Excess
// frames are dropped for slow subscribers so one lagging SSE client cannot
// stall the shared feed loop (mirrors tuiClientChanSize/broadcast semantics).
const feedSubscriberChanSize = 8

// feedMessage is one broadcast unit on a subscriber channel: exactly one of
// data/err is set. An err frame keeps the receiver's last valid hash baseline
// intact — it maps to the SSE `event: error` frame.
type feedMessage struct {
	data *DashboardData
	err  error
}

// feedSubscriber is one consumer of the shared feed. cancel owns the single
// close of ch (unregister → close) so a broadcast (which runs under the feed
// mutex) can never race a close.
type feedSubscriber struct {
	id     int64
	ch     chan feedMessage
	cancel func()
}

// sharedDashboardFeed fans one fetch cycle per interval out to every
// subscriber. It replaces the per-connection fetch loops that ran
// fetchDashboardData (a fresh cgo SQLite open/read/close) once per client per
// tick — work that scaled with connected clients instead of data, and the OOM
// mechanism that survived the ci-5n337 SSE caps.
//
// Construction injects everything: the wire site closes cfgPath/dbPath into
// the fetcher closure (newDashboardMuxWith adapters in tests, RunDashboardWeb
// in production) and supplies the feed's lifetime context, so the run loop
// terminates when that context is cancelled. The feed never touches
// os.Getenv, cistern.New, or the filesystem. No package-level mutable state:
// subscribers, ticker state, and the cached snapshot live in struct fields.
type sharedDashboardFeed struct {
	// fetcher takes no arguments: it is fully constructed (the wire site
	// closes cfgPath/dbPath into its closure), so run never invents
	// placeholder parameters.
	fetcher func() (*DashboardData, error)
	fast    time.Duration
	slow    time.Duration

	mu        sync.Mutex
	subs      map[int64]*feedSubscriber
	nextSubID int64
	cache     *DashboardData

	// fetchMu serializes fetches so a cache-miss baseline (the SSE
	// handler's first data frame) and the run loop's tick fetch never open
	// the database concurrently — concurrent cistern.New on the same path
	// races migrations and fails with "database is locked".
	fetchMu sync.Mutex

	// wake nudges the idle run loop the moment the subscriber count goes
	// 0 → 1, so a late subscriber sees frames on the next receive instead
	// of waiting out a slow adaptive tick. Buffered (size 1): the signal is
	// coalesced, never lost, and never blocks subscribe.
	wake chan struct{}

	started bool
}

// newSharedDashboardFeed creates a fully usable feed (panics never, no lazy
// init). A nil fetcher yields a feed whose every tick reports a fetch error.
// Zero intervals fall back to the shipped refreshInterval/idleRefreshInterval
// defaults.
func newSharedDashboardFeed(fetcher func() (*DashboardData, error), fast, slow time.Duration) *sharedDashboardFeed {
	if fetcher == nil {
		fetcher = func() (*DashboardData, error) {
			return nil, fmt.Errorf("ct: dashboard: shared feed: no fetcher configured")
		}
	}
	if fast <= 0 {
		fast = refreshInterval
	}
	if slow <= 0 {
		slow = idleRefreshInterval
	}
	return &sharedDashboardFeed{
		fetcher: fetcher,
		fast:    fast,
		slow:    slow,
		subs:    map[int64]*feedSubscriber{},
		wake:    make(chan struct{}, 1),
	}
}

// cachedData returns the feed's newest successful snapshot, or nil before
// the first tick completes.
func (f *sharedDashboardFeed) cachedData() *DashboardData {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cache
}

// baseline returns the newest cached snapshot, fetching exactly once (under
// the feed's single-flight lock) on cache miss so a late subscriber always
// gets a synchronous first frame even while the just-woken run loop is
// between ticks. Successful results populate the cache; run-loop ticks keep
// refreshing it afterwards.
func (f *sharedDashboardFeed) baseline() (*DashboardData, error) {
	if d := f.cachedData(); d != nil {
		return d, nil
	}
	f.fetchMu.Lock()
	defer f.fetchMu.Unlock()
	if d := f.cachedData(); d != nil {
		return d, nil
	}
	data, err := f.fetcher()
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.cache = data
	f.mu.Unlock()
	return data, nil
}

// Start launches the single run loop under ctx. Idempotent: later Starts are
// no-ops. The caller owns ctx's lifetime — cancelling it (server shutdown in
// production, explicit cancel in tests) stops the run loop and closes every
// subscriber channel. There is one feed per dashboard-events endpoint.
func (f *sharedDashboardFeed) Start(ctx context.Context) {
	f.mu.Lock()
	if f.started {
		f.mu.Unlock()
		return
	}
	f.started = true
	f.mu.Unlock()
	go f.run(ctx)
}

// dashboardTickInterval returns the fast tick unless the data is idle
// (unchanged hash and no flowing droplets), in which case the slow tick
// applies. Shared by the web SSE feed and the TUI polling loop so the
// adaptive-backoff logic has exactly one implementation.
func dashboardTickInterval(lastHash, newHash string, flowingCount int, fast, slow time.Duration) time.Duration {
	if newHash == lastHash && flowingCount == 0 {
		return slow
	}
	return fast
}

// subscribe registers a new subscriber. The channel receives no initial
// frame from the feed — the SSE handler owns the wire contract's one initial
// data frame (its cached-or-fetch baseline), and every subsequent tick
// broadcasts one frame to the channel. Registering twice never duplicates the
// baseline. cancel unregisters, stops the ctx watchdog, and closes the
// channel exactly once (idempotent); the feed also closes the channel when
// its own context ends.
func (f *sharedDashboardFeed) subscribe(ctx context.Context) (<-chan feedMessage, func()) {
	s := &feedSubscriber{ch: make(chan feedMessage, feedSubscriberChanSize)}
	var once sync.Once
	watchDone := make(chan struct{})
	s.cancel = func() {
		once.Do(func() {
			// Remove under the feed lock BEFORE closing: broadcasts send
			// under the same lock, so this ordering makes send-on-closed
			// impossible.
			f.mu.Lock()
			delete(f.subs, s.id)
			f.mu.Unlock()
			close(watchDone)
			close(s.ch)
		})
	}

	f.mu.Lock()
	// A request whose context is already done must not register, wake the
	// run loop, or trigger any tick fetch: hand back a closed channel so the
	// handler's frame loop exits immediately and the feed stays idle.
	if err := ctx.Err(); err != nil {
		f.mu.Unlock()
		s.cancel = func() {}
		close(s.ch)
		return s.ch, s.cancel
	}
	wasEmpty := len(f.subs) == 0
	s.id = f.nextSubID
	f.nextSubID++
	f.subs[s.id] = s
	f.mu.Unlock()

	// 0 → 1 transition: wake the gated run loop so fetches resume
	// immediately rather than after the next (possibly slow) tick.
	if wasEmpty {
		select {
		case f.wake <- struct{}{}:
		default: // a wake is already pending: coalesce
		}
	}

	// A subscriber whose request ends without cancel() must still be
	// unregistered: watch its ctx and self-cancel.
	go func() {
		select {
		case <-ctx.Done():
			s.cancel()
		case <-watchDone:
		}
	}()
	return s.ch, s.cancel
}

// run is the single fetch loop: one fetch per tick, broadcast to all
// subscribers, adaptive backoff on idle. Fetch failures broadcast an error
// frame and keep the last hash baseline (wire contract: `event: error`, no
// data:null, adaptive rate uncorrupted).
func (f *sharedDashboardFeed) run(ctx context.Context) {
	// Shutdown closes every subscriber channel exactly once, via each
	// subscriber's own cancel (register-removal then close).
	defer func() {
		f.mu.Lock()
		cancels := make([]func(), 0, len(f.subs))
		for _, s := range f.subs {
			cancels = append(cancels, s.cancel)
		}
		f.mu.Unlock()
		for _, c := range cancels {
			c()
		}
	}()

	ticker := time.NewTicker(f.fast)
	defer ticker.Stop()
	prevHash := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-f.wake:
		}
		// Idle gate (-dvjfb): fetching dashboard data with zero subscribers
		// re-parses the aqueduct config and reopens the DB every tick for
		// nobody — the churn this loop exists to avoid. Ticks with no
		// subscriber are free; the fetch only runs for real listeners. A
		// 0 → 1 subscribe wakes this select so fetches resume immediately
		// instead of waiting out a slow adaptive tick.
		f.mu.Lock()
		hasSubs := len(f.subs) > 0
		f.mu.Unlock()
		if !hasSubs {
			continue
		}
		{
			// Serialize with baseline()'s cache-miss fetch: concurrent
			// cistern.New opens on the same path race the schema migrations.
			f.fetchMu.Lock()
			f.mu.Lock()
			hasSubsNow := len(f.subs) > 0
			f.mu.Unlock()
			if !hasSubsNow {
				f.fetchMu.Unlock()
				continue
			}
			data, err := f.fetcher()
			f.fetchMu.Unlock()
			if err != nil {
				f.broadcast(feedMessage{err: err})
				continue // keep prevData's hash baseline and the current interval
			}
			f.mu.Lock()
			f.cache = data
			f.mu.Unlock()
			f.broadcast(feedMessage{data: data})
			newHash := dashboardStateHash(data)
			// Adaptive backoff: slow down when Castellarius is idle.
			ticker.Reset(dashboardTickInterval(prevHash, newHash, data.FlowingCount, f.fast, f.slow))
			prevHash = newHash
		}
	}
}

// broadcast sends msg to every registered subscriber with drop semantics —
// non-blocking sends under the feed lock, so a slow subscriber loses frames
// instead of stalling the feed.
func (f *sharedDashboardFeed) broadcast(msg feedMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.subs {
		select {
		case s.ch <- msg:
		default: // slow subscriber: drop the frame
		}
	}
}

// ── Dashboard data fetch ──

// newDashboardMuxInternal returns an http.Handler for the web dashboard.
// tui may be nil; if so the /ws/tui endpoint closes connections immediately.
// The optional trailing argument is the shared SSE feed's lifetime context.
func newDashboardMuxInternal(cfgPath, dbPath string, tui *DashboardTUI, feedCtx ...context.Context) http.Handler {
	// One config cache for the whole mux; the cached fetcher closure binds
	// it, so feed ticks and per-request dashboard data reads re-parse
	// cistern.yaml only when the file's (mtime, size) changes on disk. This
	// is the constructor-injection rule: the cache value lives with the mux,
	// nothing package-level.
	cfgCache := aqueduct.NewConfigCache()
	cachedFetcher := func(path, db string) (*DashboardData, error) {
		cfg, err := cfgCache.Parse(path)
		if err != nil {
			return nil, fmt.Errorf("ct: dashboard: config: %w", err)
		}
		return fetchDashboardDataWithConfig(cfg, db)
	}
	return newDashboardMuxInternalWith(pickFeedCtx(feedCtx), cfgPath, dbPath, tui, cachedFetcher, refreshInterval, idleRefreshInterval)
}

// newDashboardMuxInternalWith returns an http.Handler for the web dashboard with custom
// fetcher and refresh intervals. Exposed for testing. feedCtx bounds the
// shared SSE feed's lifetime (server shutdown in production; per-test cancel
// in tests, so no fetch loop is leaked after the test).
func newDashboardMuxInternalWith(feedCtx context.Context, cfgPath, dbPath string, tui *DashboardTUI, fetcher func(cfg, db string) (*DashboardData, error), fastInterval, slowInterval time.Duration) http.Handler {
	// Read dashboard config fresh at server start (through the mux's cache so
	// later per-request reads share the same staleness rule) — a cistern.yaml
	// edit followed by restarting ct dashboard --web takes effect without
	// recompiling. This is the supported update path: edit cistern.yaml,
	// restart the server.
	cfgCache := aqueduct.NewConfigCache()
	resolveCfg := cfgCache.Parse
	var cfg *aqueduct.AqueductConfig
	if parsedCfg, err := resolveCfg(cfgPath); err == nil {
		cfg = parsedCfg
	}

	fontFamily := dashboardDefaultFontFamily
	if cfg != nil && cfg.DashboardFontFamily != "" {
		// Use json.Marshal to produce a fully JS-safe escaped string (handles
		// backslash, double-quote, newlines, </script> sequences, and Unicode
		// line/paragraph separators). Trim the surrounding JSON quotes since the
		// template already wraps the value in double-quotes.
		b, _ := json.Marshal(cfg.DashboardFontFamily)
		fontFamily = string(b[1 : len(b)-1])
	}

	// Resolve API key: env var takes precedence over config file.
	apiKey := os.Getenv("CISTERN_DASHBOARD_API_KEY")
	if apiKey == "" && cfg != nil {
		apiKey = cfg.DashboardAPIKey
	}
	if apiKey == "" {
		log.Println("warning: no dashboard_api_key configured; all endpoints are unauthenticated")
	}

	// Build allowed origins list for CORS.
	var allowedOrigins []string
	if cfg != nil {
		allowedOrigins = cfg.DashboardAllowedOrigins
	}
	if len(allowedOrigins) == 0 {
		allowedOrigins = defaultAllowedOrigins()
	}

	html := strings.Replace(dashboardHTML, "__DASHBOARD_FONT_FAMILY__", fontFamily, 1)

	mux := http.NewServeMux()

	// Serve bundled xterm.js assets so the dashboard works in airgapped environments.
	staticSub, err := fs.Sub(staticAssets, "assets/static")
	if err != nil {
		panic("embedded static assets not found: " + err.Error())
	}
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticSub))))

	spa := newSPAHandler(apiKey)
	mux.Handle("/app/", spa)
	mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/app/", http.StatusMovedPermanently)
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, html)
	})

	mux.HandleFunc("/api/dashboard", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		data, _ := fetcher(cfgPath, dbPath)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(data) //nolint:errcheck
	})

	mux.HandleFunc("/api/dashboard/events", makeDashboardEventsHandler(feedCtx, cfgPath, dbPath, fetcher, fastInterval, slowInterval))

	// GET /api/droplets/export — export droplets as CSV (default) or JSON.
	// Accepts the same filters as `ct droplet export`: q, status, priority.
	mux.HandleFunc("/api/droplets/export", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		format := r.URL.Query().Get("format")
		if format == "" {
			format = "csv" // csv is the default encoding for the export endpoint
		}
		if format != "json" && format != "csv" {
			http.Error(w, "format must be json or csv", http.StatusBadRequest)
			return
		}
		q := r.URL.Query().Get("q")
		status := r.URL.Query().Get("status")
		priority := 0
		if p := r.URL.Query().Get("priority"); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil {
				http.Error(w, "priority must be an integer", http.StatusBadRequest)
				return
			}
			priority = n
		}
		repo := r.URL.Query().Get("repo")

		c, err := cistern.New(dbPath, "")
		if err != nil {
			http.Error(w, fmt.Sprintf("database error: %v", err), http.StatusInternalServerError)
			return
		}
		defer c.Close()
		items, err := c.Search(q, status, priority)
		if err != nil {
			http.Error(w, fmt.Sprintf("search error: %v", err), http.StatusInternalServerError)
			return
		}
		if repo != "" {
			filtered := make([]*cistern.Droplet, 0, len(items))
			for _, item := range items {
				if item.Repo == repo {
					filtered = append(filtered, item)
				}
			}
			items = filtered
		}

		switch format {
		case "json":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(items) //nolint:errcheck
		default:
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="droplets.csv"`)
			if err := writeDropletsCSV(w, items); err != nil {
				http.Error(w, fmt.Sprintf("csv error: %v", err), http.StatusInternalServerError)
				return
			}
		}
	})

	// GET /api/aqueducts/{name}/peek — snapshot of current tmux pane output.
	mux.HandleFunc("/api/aqueducts/{name}/peek", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		name := r.PathValue("name")
		if !isValidAqueductName(name) {
			http.Error(w, "invalid aqueduct name", http.StatusBadRequest)
			return
		}
		lines := parsePeekLines(r)
		capturer := defaultCapturer
		sess, ok := pickAliveSession(lookupAqueductSession(dbPath, name), capturer)
		if !ok || !capturer.HasSession(sess.sessionID) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			fmt.Fprint(w, "session not active")
			return
		}
		content, err := capturer.Capture(sess.sessionID, lines)
		if err != nil {
			http.Error(w, fmt.Sprintf("capture error: %v", err), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, stripANSI(content))
	})

	// WS /ws/aqueducts/{name}/peek — live streaming peek (poll every 500ms, send diffs).
	// Auth is handled in-band: the client sends {"type":"auth","token":"..."} as
	// the first WebSocket message after upgrade. The server validates before
	// starting the stream. When no API key is configured, auth is skipped.
	mux.HandleFunc("/ws/aqueducts/{name}/peek", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !isValidAqueductName(name) {
			http.Error(w, "invalid aqueduct name", http.StatusBadRequest)
			return
		}
		lines := parsePeekLines(r)

		conn, brw, err := wsUpgrade(w, r)
		if err != nil {
			return // wsUpgrade already wrote the HTTP error
		}
		defer conn.Close()

		// In-band WebSocket auth: if an API key is configured, read the first
		// text frame and expect {"type":"auth","token":"<key>"}. Close with
		// 4001 if auth fails; proceed immediately if no key is configured.
		if apiKey != "" {
			conn.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck
			opcode, payload, _, readErr := wsReadClientFrame(brw.Reader, make([]byte, wsMaxClientPayload))
			if readErr != nil {
				closePayload := wsClosePayload(4001, "auth required")
				wsSendFrame(brw.Writer, wsOpcodeClose, closePayload) //nolint:errcheck
				return
			}
			if opcode != wsOpcodeText {
				closePayload := wsClosePayload(4001, "auth required")
				wsSendFrame(brw.Writer, wsOpcodeClose, closePayload) //nolint:errcheck
				return
			}
			var msg struct {
				Type  string `json:"type"`
				Token string `json:"token"`
			}
			if json.Unmarshal(payload, &msg) != nil || msg.Type != "auth" ||
				subtle.ConstantTimeCompare([]byte(msg.Token), []byte(apiKey)) != 1 {
				closePayload := wsClosePayload(4001, "invalid credentials")
				wsSendFrame(brw.Writer, wsOpcodeClose, closePayload) //nolint:errcheck
				return
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Reader goroutine: detects client close frames and network partitions.
		// Sets wsTuiReadTimeout on the connection so a silently-partitioned client
		// (no TCP FIN, no frames) is reaped after 5 minutes. Without this, when
		// tmux output is stable (no diffs) the ticker loop never writes and never
		// sets a write deadline — the goroutine and TCP connection leak indefinitely.
		go func() {
			defer cancel()
			buf := make([]byte, wsMaxClientPayload)
			conn.SetReadDeadline(time.Now().Add(wsTuiReadTimeout)) //nolint:errcheck
			for {
				opcode, _, nb, err := wsReadClientFrame(brw.Reader, buf)
				buf = nb
				if err != nil {
					return
				}
				conn.SetReadDeadline(time.Now().Add(wsTuiReadTimeout)) //nolint:errcheck
				if opcode == wsOpcodeClose {
					return
				}
			}
		}()

		var prev string
		capturer := defaultCapturer
		ticker := time.NewTicker(peekInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				next := "session not active"
				if sess, ok := pickAliveSession(lookupAqueductSession(dbPath, name), capturer); ok && capturer.HasSession(sess.sessionID) {
					content, err := capturer.Capture(sess.sessionID, lines)
					if err != nil {
						continue
					}
					next = stripANSI(content)
				}
				if diff := computeDiff(prev, next); diff != "" {
					conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)) //nolint:errcheck
					if wsSendText(brw.Writer, diff) != nil {
						return
					}
					prev = next
				}
			}
		}
	})

	// WS /ws/tui — attaches to the singleton DashboardTUI and streams raw ANSI
	// to xterm.js. The child process is NOT per-connection; it is owned by tui
	// and survives WebSocket disconnects.
	//
	// Protocol (client → server): JSON text frames for control messages.
	//   {"resize":{"cols":N,"rows":N}}  — resize PTY to match xterm.js viewport
	//
	// Protocol (server → client): binary frames containing raw PTY output bytes.
	// Binary frames are required because PTY output may contain non-UTF-8 byte
	// sequences; text frames with invalid UTF-8 cause browsers to close the WS.
	mux.HandleFunc("/ws/tui", func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := wsUpgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()

		if tui == nil {
			return
		}

		// Attach to the singleton; receive the last complete repaint frame.
		client, lastFrame := tui.attach()
		defer tui.detach(client) // child process continues running on detach

		// Send the last complete frame so a connecting client sees a clean, current
		// TUI state before any new live frames arrive — no replay flicker.
		if len(lastFrame) > 0 {
			conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)) //nolint:errcheck
			if wsSendBinary(brw.Writer, lastFrame) != nil {
				return
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Goroutine B: read incoming WebSocket frames from the client.
		// Exits on read error, read deadline, or close frame; calls cancel().
		go func() {
			defer cancel()
			buf := make([]byte, wsMaxClientPayload)
			conn.SetReadDeadline(time.Now().Add(wsTuiReadTimeout)) //nolint:errcheck
			for {
				opcode, payload, nb, err := wsReadClientFrame(brw.Reader, buf)
				buf = nb
				if err != nil {
					return
				}
				conn.SetReadDeadline(time.Now().Add(wsTuiReadTimeout)) //nolint:errcheck
				switch opcode {
				case wsOpcodeText:
					handleTuiTextFrame(payload, tui, tui.resize)
				case wsOpcodeClose:
					return
				}
			}
		}()

		// Goroutine A (this goroutine): forward broadcast chunks to WebSocket.
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-client.ch:
				if !ok {
					return
				}
				conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout)) //nolint:errcheck
				if wsSendBinary(brw.Writer, chunk) != nil {
					return
				}
			}
		}
	})

	// ── REST API endpoints ──

	// apiMux is a sub-mux for the /api/ tree with CORS headers on every response.
	apiMux := http.NewServeMux()

	// Droplet CRUD
	apiMux.HandleFunc("GET /api/droplets", handleGetDroplets(dbPath))
	apiMux.HandleFunc("GET /api/droplets/search", handleSearchDroplets(dbPath))
	apiMux.HandleFunc("POST /api/droplets", handleCreateDroplet(dbPath))
	apiMux.HandleFunc("GET /api/droplets/{id}", handleGetDroplet(dbPath))
	apiMux.HandleFunc("PATCH /api/droplets/{id}", handleEditDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/rename", handleRenameDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/purge", handlePurgeDroplets(dbPath))

	// Droplet state transitions
	apiMux.HandleFunc("POST /api/droplets/{id}/pass", handlePassDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/recirculate", handleRecirculateDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/pool", handlePoolDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/close", handleCloseDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/reopen", handleReopenDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/cancel", handleCancelDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/restart", handleRestartDroplet(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/approve", handleApproveDroplet(dbPath))

	// Notes
	apiMux.HandleFunc("GET /api/droplets/{id}/notes", handleGetNotes(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/notes", handleAddNote(dbPath))

	// Issues
	apiMux.HandleFunc("GET /api/droplets/{id}/issues", handleListIssues(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/issues", handleAddIssue(dbPath))
	apiMux.HandleFunc("POST /api/issues/{id}/resolve", handleResolveIssue(dbPath))
	apiMux.HandleFunc("POST /api/issues/{id}/reject", handleRejectIssue(dbPath))

	// Dependencies
	apiMux.HandleFunc("GET /api/droplets/{id}/dependencies", handleGetDependencies(dbPath))
	apiMux.HandleFunc("POST /api/droplets/{id}/dependencies", handleAddDependency(dbPath))
	apiMux.HandleFunc("DELETE /api/droplets/{id}/dependencies/{dep_id}", handleRemoveDependency(dbPath))

	// History/Log
	apiMux.HandleFunc("GET /api/droplets/{id}/log", handleDropletLog(dbPath))
	apiMux.HandleFunc("GET /api/droplets/{id}/changes", handleDropletChanges(dbPath))

	// Stats
	apiMux.HandleFunc("GET /api/stats", handleGetStats(dbPath))

	// Castellarius
	apiMux.HandleFunc("GET /api/castellarius/status", handleCastellariusStatus(fetcher, cfgPath, dbPath))
	apiMux.HandleFunc("POST /api/castellarius/start", handleCastellariusStart())
	apiMux.HandleFunc("POST /api/castellarius/stop", handleCastellariusStop())
	apiMux.HandleFunc("POST /api/castellarius/restart", handleCastellariusRestart())

	// Doctor
	apiMux.HandleFunc("GET /api/doctor", handleDoctor(cfgPath))

	// Debug diagnostics (ci-5n337): memory/goroutine evidence endpoints.
	// NOTE: pprof heap exposes object contents to anyone holding the
	// dashboard API key. The server binds 127.0.0.1 by default, which is the
	// existing threat model. Registered on the outer mux (these paths do not
	// start with /api/) but apiAuthMiddleware below wraps the whole handler,
	// so they still require the bearer token when an API key is configured.
	mux.HandleFunc("GET /debug/memstats", handleDebugMemstats())
	mux.Handle("GET /debug/pprof/heap", goprof.Handler("heap"))
	mux.Handle("GET /debug/pprof/goroutine", goprof.Handler("goroutine"))

	// Aqueducts
	apiMux.HandleFunc("GET /api/aqueducts/{name}", handleGetAqueduct(fetcher, resolveCfg, cfgPath, dbPath))

	// Repos & Skills
	apiMux.HandleFunc("GET /api/repos", handleGetRepos(cfgPath))
	apiMux.HandleFunc("GET /api/repos/{name}/steps", handleGetRepoSteps(cfgPath))
	apiMux.HandleFunc("GET /api/skills", handleGetSkills())

	// Logs
	apiMux.HandleFunc("GET /api/logs", handleGetLogs(cfgPath))
	apiMux.HandleFunc("GET /api/logs/events", handleLogEvents(cfgPath))
	apiMux.HandleFunc("GET /api/logs/sources", handleGetLogSources(cfgPath))

	// Filter/refine sessions — rate-limited (expensive outbound LLM calls)
	outboundLimiter := newOutboundRateLimiter()
	apiMux.HandleFunc("POST /api/filter/new", outboundLimiter.wrap(handleFilterNew(cfgPath, dbPath)))
	apiMux.HandleFunc("POST /api/filter/{session_id}/resume", outboundLimiter.wrap(handleFilterResume(cfgPath, dbPath)))
	apiMux.HandleFunc("GET /api/filter/sessions", handleFilterSessions(dbPath))
	apiMux.HandleFunc("GET /api/filter/{session_id}", handleFilterSession(dbPath))

	// Import — rate-limited (expensive outbound tracker HTTP calls)
	apiMux.HandleFunc("POST /api/import", outboundLimiter.wrap(handleImport(cfgPath, dbPath)))
	apiMux.HandleFunc("GET /api/import/preview", outboundLimiter.wrap(handleImportPreview(cfgPath)))

	// SSE for droplet detail
	apiMux.HandleFunc("GET /api/droplets/{id}/events", handleDropletEvents(cfgPath, dbPath))

	// Wrap the API mux with CORS and body-size middleware.
	// Auth is applied to the entire mux below so that pre-existing endpoints
	// (/api/dashboard, /ws/tui, etc.) are also protected.
	var apiHandler http.Handler = apiMux
	apiHandler = corsMiddleware(apiHandler, allowedOrigins)
	apiHandler = apiBodyLimitMiddleware(apiHandler)
	mux.Handle("/api/", apiHandler)

	var handler http.Handler = mux
	if apiKey != "" {
		handler = apiAuthMiddleware(handler, apiKey)
	}

	return handler
}

// ── API handler helpers ──

// apiClient opens a cistern.Client for the given dbPath and calls f.
// It writes the error response if the client cannot be opened or f returns an error.
// "Not found" errors from cistern.Client are mapped to 404; all others to 500.
// Internal error details are sanitized before being sent to the client.
func apiClient(dbPath string, w http.ResponseWriter, f func(*cistern.Client) error) {
	c, err := cistern.New(dbPath, "")
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer c.Close()
	if err := f(c); err != nil {
		if isNotFoundError(err) {
			writeAPIError(w, http.StatusNotFound, err.Error())
		} else {
			writeAPIError(w, http.StatusInternalServerError, "internal error")
		}
	}
}

// isNotFoundError returns true if the error is a "not found" error from cistern.Client.
func isNotFoundError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, " not found")
}

// writeAPIJSON marshals v to JSON and writes it with the given status code.
func writeAPIJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

// writeAPIError writes a JSON error response.
// For 500 Internal Server Error responses, the message is sanitized to
// "internal error" to avoid leaking database paths, SQL statements, or
// other internal details. Other status codes pass the message through verbatim.
func writeAPIError(w http.ResponseWriter, code int, msg string) {
	if code == http.StatusInternalServerError {
		msg = "internal error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg}) //nolint:errcheck
}

// defaultAllowedOrigins returns the default CORS origin list used when
// dashboard_allowed_origins is not configured. Accepts localhost variants
// and the loopback address on the default dashboard port (5737).
func defaultAllowedOrigins() []string {
	return []string{
		"http://localhost:5737",
		"http://127.0.0.1:5737",
		"http://[::1]:5737",
		"http://lobsterdog.local:5737",
	}
}

// apiAuthMiddleware rejects requests that lack a valid Bearer token when
// an API key is configured. When no key is configured, all requests pass through.
// Uses constant-time comparison to prevent timing side-channel attacks.
// CORS preflight (OPTIONS) requests are always allowed through, since browsers
// send them without Authorization headers and the CORS middleware must respond.
// SPA static assets (/app/) are exempted so the login page can render without auth.
// SSE and WebSocket connections cannot set custom headers, so they may pass the
// token as a "token" query parameter instead of the Authorization header.
func apiAuthMiddleware(next http.Handler, apiKey string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Exempt SPA static routes so the login page can load without auth.
		// Include exact "/app" path (no trailing slash) so the redirect to /app/ works without auth.
		if r.URL.Path == "/app" || strings.HasPrefix(r.URL.Path, "/app/") {
			next.ServeHTTP(w, r)
			return
		}
		// Exempt WS peek endpoints — authentication is handled in-band via the
		// first WebSocket message after upgrade, not via URL query parameters.
		// This prevents auth tokens from leaking into server access logs and
		// browser history. Only exempt /ws/aqueducts/{name}/peek, not all
		// /ws/aqueducts/ paths (defense-in-depth: other WS routes may need auth).
		if strings.HasPrefix(r.URL.Path, "/ws/aqueducts/") && strings.HasSuffix(r.URL.Path, "/peek") {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		token := ""
		auth := r.Header.Get("Authorization")
		if strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimPrefix(auth, "Bearer ")
		} else {
			token = r.URL.Query().Get("token")
		}
		if token == "" {
			writeAPIError(w, http.StatusUnauthorized, "authorization required")
			return
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(apiKey)) != 1 {
			writeAPIError(w, http.StatusUnauthorized, "invalid API key")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// apiBodyLimitMiddleware wraps requests with an http.MaxBytesReader to prevent
// unbounded memory consumption from large request bodies.
func apiBodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, apiMaxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

type outboundRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*outboundBucket
	limit   int
	window  time.Duration
}

type outboundBucket struct {
	count   int
	resetAt time.Time
}

func newOutboundRateLimiter() *outboundRateLimiter {
	return &outboundRateLimiter{
		buckets: make(map[string]*outboundBucket),
		limit:   10,
		window:  time.Minute,
	}
}

func (l *outboundRateLimiter) wrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := r.RemoteAddr
		if !l.allow(ip) {
			w.Header().Set("Retry-After", strconv.Itoa(int(l.window.Seconds())))
			writeAPIError(w, http.StatusTooManyRequests, "too many requests")
			return
		}
		next.ServeHTTP(w, r)
	}
}

func (l *outboundRateLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	for k, b := range l.buckets {
		if now.After(b.resetAt) {
			delete(l.buckets, k)
		}
	}
	b, ok := l.buckets[ip]
	if !ok {
		b = &outboundBucket{count: 0, resetAt: now.Add(l.window)}
		l.buckets[ip] = b
	}
	if b.count >= l.limit {
		return false
	}
	b.count++
	return true
}

// corsMiddleware wraps an http.Handler with CORS headers.
// Only origins in allowedOrigins are permitted; others receive no
// Access-Control-Allow-Origin header, which browsers interpret as a rejection.
// Preflight OPTIONS requests are handled directly.
func corsMiddleware(next http.Handler, allowedOrigins []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		matched := ""
		for _, ao := range allowedOrigins {
			if strings.EqualFold(origin, ao) {
				matched = ao
				break
			}
		}
		if matched != "" {
			w.Header().Set("Access-Control-Allow-Origin", matched)
			w.Header().Set("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// decodeJSON decodes a JSON request body into dst. Returns true on success.
// Writes 400 and returns false on failure. Error messages are sanitized to
// avoid leaking Go internal type information.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		msg := "invalid JSON"
		if err == io.EOF {
			msg = "request body is empty"
		} else if !strings.HasPrefix(err.Error(), "invalid character") && !strings.HasPrefix(err.Error(), "json:") {
			msg = "invalid JSON: " + err.Error()
		}
		writeAPIError(w, http.StatusBadRequest, msg)
		return false
	}
	return true
}

// decodeJSONOptional decodes a JSON request body into dst. Returns true on success
// or if the body is empty (EOF). Writes 400 and returns false on malformed JSON.
func decodeJSONOptional(w http.ResponseWriter, r *http.Request, dst any) bool {
	err := json.NewDecoder(r.Body).Decode(dst)
	if err != nil {
		if err == io.EOF {
			return true
		}
		msg := "invalid JSON"
		if !strings.HasPrefix(err.Error(), "invalid character") && !strings.HasPrefix(err.Error(), "json:") {
			msg = "invalid JSON: " + err.Error()
		}
		writeAPIError(w, http.StatusBadRequest, msg)
		return false
	}
	return true
}

// ── Droplet CRUD handlers ──

func sortDroplets(items []*cistern.Droplet, sort string) {
	switch sort {
	case "created_at":
		slices.SortFunc(items, func(a, b *cistern.Droplet) int { return a.CreatedAt.Compare(b.CreatedAt) })
	case "updated_at":
		slices.SortFunc(items, func(a, b *cistern.Droplet) int { return a.UpdatedAt.Compare(b.UpdatedAt) })
	case "title":
		slices.SortFunc(items, func(a, b *cistern.Droplet) int { return cmp.Compare(a.Title, b.Title) })
	default:
		slices.SortFunc(items, func(a, b *cistern.Droplet) int {
			if c := cmp.Compare(a.Priority, b.Priority); c != 0 {
				return c
			}
			return a.CreatedAt.Compare(b.CreatedAt)
		})
	}
}

func handleGetDroplets(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repo := r.URL.Query().Get("repo")
		status := r.URL.Query().Get("status")
		sort := r.URL.Query().Get("sort")
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if page < 1 {
			page = 1
		}
		if perPage < 1 {
			perPage = 50
		}
		if perPage > maxPerPage {
			perPage = maxPerPage
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			items, err := c.List(repo, status)
			if err != nil {
				return err
			}
			if items == nil {
				items = []*cistern.Droplet{}
			}
			sortDroplets(items, sort)
			total := len(items)
			start := (page - 1) * perPage
			if start > total {
				start = total
			}
			end := start + perPage
			if end > total {
				end = total
			}
			writeAPIJSON(w, http.StatusOK, map[string]any{
				"droplets": items[start:end],
				"total":    total,
				"page":     page,
				"per_page": perPage,
			})
			return nil
		})
	}
}

func handleSearchDroplets(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		status := r.URL.Query().Get("status")
		priority, _ := strconv.Atoi(r.URL.Query().Get("priority"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if page < 1 {
			page = 1
		}
		if perPage < 1 {
			perPage = 50
		}
		if perPage > maxPerPage {
			perPage = maxPerPage
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			items, err := c.Search(query, status, priority)
			if err != nil {
				return err
			}
			if items == nil {
				items = []*cistern.Droplet{}
			}
			total := len(items)
			start := (page - 1) * perPage
			if start > total {
				start = total
			}
			end := start + perPage
			if end > total {
				end = total
			}
			writeAPIJSON(w, http.StatusOK, map[string]any{
				"droplets": items[start:end],
				"total":    total,
				"page":     page,
				"per_page": perPage,
			})
			return nil
		})
	}
}

func handleGetDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			d, err := c.Get(id)
			if err != nil {
				return err
			}
			if d.Status == "pooled" {
				reason, rErr := c.GetPoolReason(id)
				if rErr == nil && reason != "" {
					b, mErr := json.Marshal(d)
					if mErr != nil {
						writeAPIError(w, http.StatusInternalServerError, "internal error")
						return nil
					}
					var obj map[string]any
					if jErr := json.Unmarshal(b, &obj); jErr != nil {
						writeAPIError(w, http.StatusInternalServerError, "internal error")
						return nil
					}
					obj["pool_reason"] = reason
					writeAPIJSON(w, http.StatusOK, obj)
					return nil
				}
			}
			writeAPIJSON(w, http.StatusOK, d)
			return nil
		})
	}
}

type createDropletRequest struct {
	Repo        string   `json:"repo"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Priority    int      `json:"priority"`
	DependsOn   []string `json:"depends_on"`
}

func handleCreateDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req createDropletRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Title == "" {
			writeAPIError(w, http.StatusBadRequest, "title is required")
			return
		}
		if len(req.Title) > maxTitleLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("title exceeds maximum length (%d)", maxTitleLen))
			return
		}
		if req.Repo == "" {
			writeAPIError(w, http.StatusBadRequest, "repo is required")
			return
		}
		if len(req.Repo) > maxRepoLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("repo exceeds maximum length (%d)", maxRepoLen))
			return
		}
		if len(req.Description) > maxDescriptionLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("description exceeds maximum length (%d)", maxDescriptionLen))
			return
		}
		if req.Priority < 1 {
			req.Priority = 2
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			d, err := c.Add(req.Repo, req.Title, req.Description, req.Priority, req.DependsOn...)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusCreated, d)
			return nil
		})
	}
}

type editDropletRequest struct {
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
	Priority    *int    `json:"priority,omitempty"`
}

func handleEditDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req editDropletRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Title != nil && len(*req.Title) > maxTitleLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("title exceeds maximum length (%d)", maxTitleLen))
			return
		}
		if req.Description != nil && len(*req.Description) > maxDescriptionLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("description exceeds maximum length (%d)", maxDescriptionLen))
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.EditDroplet(id, cistern.EditDropletFields{
				Title:       req.Title,
				Description: req.Description,
				Priority:    req.Priority,
			}); err != nil {
				return err
			}
			d, err := c.Get(id)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, d)
			return nil
		})
	}
}

type renameDropletRequest struct {
	Title string `json:"title"`
}

func handleRenameDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req renameDropletRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Title == "" {
			writeAPIError(w, http.StatusBadRequest, "title is required")
			return
		}
		if len(req.Title) > maxTitleLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("title exceeds maximum length (%d)", maxTitleLen))
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.EditDroplet(id, cistern.EditDropletFields{Title: &req.Title}); err != nil {
				return err
			}
			d, err := c.Get(id)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, d)
			return nil
		})
	}
}

type purgeRequest struct {
	OlderThan string `json:"older_than"`
	DryRun    bool   `json:"dry_run"`
}

func handlePurgeDroplets(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req purgeRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		d, err := parseDuration(req.OlderThan)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid older_than: "+err.Error())
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			n, err := c.Purge(d, req.DryRun)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, map[string]any{"purged": n, "dry_run": req.DryRun})
			return nil
		})
	}
}

// ── Droplet state transition handlers ──

type signalRequest struct {
	Notes string `json:"notes"`
	To    string `json:"to"`
}

func handlePassDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req signalRequest
		if !decodeJSONOptional(w, r, &req) {
			return
		}
		if len(req.Notes) > maxNotesLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("notes exceeds maximum length (%d)", maxNotesLen))
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if req.Notes != "" {
				if err := c.AddNote(id, "manual", req.Notes); err != nil {
					return err
				}
			}
			if err := c.Pass(id, "manual", req.Notes); err != nil {
				return err
			}
			notifyCastellarius()
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "outcome": "pass"})
			return nil
		})
	}
}

func handleRecirculateDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req signalRequest
		if !decodeJSONOptional(w, r, &req) {
			return
		}
		if len(req.Notes) > maxNotesLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("notes exceeds maximum length (%d)", maxNotesLen))
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if req.Notes != "" {
				if err := c.AddNote(id, "manual", "♻ "+req.Notes); err != nil {
					return err
				}
			}
			if err := c.Recirculate(id, "manual", req.To, req.Notes); err != nil {
				return err
			}
			outcome := "recirculate"
			if req.To != "" {
				outcome = "recirculate:" + req.To
			}
			notifyCastellarius()
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "outcome": outcome})
			return nil
		})
	}
}

func handlePoolDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req signalRequest
		if !decodeJSONOptional(w, r, &req) {
			return
		}
		if len(req.Notes) > maxNotesLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("notes exceeds maximum length (%d)", maxNotesLen))
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if req.Notes != "" {
				if err := c.AddNote(id, "manual", req.Notes); err != nil {
					return err
				}
			}
			if err := c.Pool(id, req.Notes); err != nil {
				return err
			}
			notifyCastellarius()
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "pooled"})
			return nil
		})
	}
}

func handleCloseDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.CloseItem(id); err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "delivered"})
			return nil
		})
	}
}

func handleReopenDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.UpdateStatus(id, "open"); err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "open"})
			return nil
		})
	}
}

type cancelRequest struct {
	Reason string `json:"reason"`
}

func handleCancelDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req cancelRequest
		if !decodeJSONOptional(w, r, &req) {
			return
		}
		if len(req.Reason) > maxReasonLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("reason exceeds maximum length (%d)", maxReasonLen))
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.Cancel(id, req.Reason); err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "cancelled"})
			return nil
		})
	}
}

type restartRequest struct {
	Cataractae string `json:"cataractae"`
}

func handleRestartDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req restartRequest
		if !decodeJSONOptional(w, r, &req) {
			return
		}
		if req.Cataractae == "" {
			req.Cataractae = "implement"
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			d, err := c.Restart(id, req.Cataractae)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, d)
			return nil
		})
	}
}

func handleApproveDroplet(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.Approve(id, "manual"); err != nil {
				if strings.Contains(err.Error(), "not awaiting human approval") {
					writeAPIError(w, http.StatusBadRequest, "droplet is not awaiting human approval")
					return nil
				}
				return err
			}
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "approved"})
			return nil
		})
	}
}

// ── Notes handlers ──

func handleGetNotes(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			notes, err := c.GetNotes(id)
			if err != nil {
				return err
			}
			if notes == nil {
				notes = []cistern.CataractaeNote{}
			}
			writeAPIJSON(w, http.StatusOK, notes)
			return nil
		})
	}
}

type addNoteRequest struct {
	Cataractae string `json:"cataractae"`
	Content    string `json:"content"`
}

func handleAddNote(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req addNoteRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Content == "" {
			writeAPIError(w, http.StatusBadRequest, "content is required")
			return
		}
		if len(req.Content) > maxContentLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("content exceeds maximum length (%d)", maxContentLen))
			return
		}
		name := req.Cataractae
		if name == "" {
			name = "manual"
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if _, err := c.Get(id); err != nil {
				return err
			}
			if err := c.AddNote(id, name, req.Content); err != nil {
				return err
			}
			notes, err := c.GetNotes(id)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusCreated, notes)
			return nil
		})
	}
}

// ── Issues handlers ──

func handleListIssues(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		openOnly := r.URL.Query().Get("open") == "true"
		flaggedBy := r.URL.Query().Get("flagged_by")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			issues, err := c.ListIssues(id, openOnly, flaggedBy)
			if err != nil {
				return err
			}
			if issues == nil {
				issues = []cistern.DropletIssue{}
			}
			writeAPIJSON(w, http.StatusOK, issues)
			return nil
		})
	}
}

type addIssueRequest struct {
	FlaggedBy   string `json:"flagged_by"`
	Description string `json:"description"`
}

func handleAddIssue(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req addIssueRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Description == "" {
			writeAPIError(w, http.StatusBadRequest, "description is required")
			return
		}
		if len(req.Description) > maxContentLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("description exceeds maximum length (%d)", maxContentLen))
			return
		}
		flaggedBy := req.FlaggedBy
		if flaggedBy == "" {
			flaggedBy = "manual"
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if _, err := c.Get(id); err != nil {
				return err
			}
			iss, err := c.AddIssue(id, flaggedBy, req.Description)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusCreated, iss)
			return nil
		})
	}
}

type evidenceRequest struct {
	Evidence string `json:"evidence"`
}

func handleResolveIssue(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req evidenceRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.ResolveIssue(id, req.Evidence); err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "resolved"})
			return nil
		})
	}
}

func handleRejectIssue(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req evidenceRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.RejectIssue(id, req.Evidence); err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, map[string]string{"id": id, "status": "unresolved"})
			return nil
		})
	}
}

// ── Dependencies handlers ──

func handleGetDependencies(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			deps, err := c.GetDependencies(id)
			if err != nil {
				return err
			}
			undelivered, err := c.GetBlockedBy(id)
			if err != nil {
				return err
			}
			dependents, err := c.GetDependents(id)
			if err != nil {
				return err
			}
			result := make([]map[string]string, 0, len(deps)+len(dependents))
			for _, d := range deps {
				ty := "resolves"
				for _, u := range undelivered {
					if u == d {
						ty = "blocked_by"
						break
					}
				}
				result = append(result, map[string]string{"depends_on": d, "type": ty})
			}
			for _, d := range dependents {
				result = append(result, map[string]string{"depends_on": d, "type": "blocks"})
			}
			writeAPIJSON(w, http.StatusOK, result)
			return nil
		})
	}
}

type addDepRequest struct {
	DependsOn string `json:"depends_on"`
}

func handleAddDependency(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req addDepRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.DependsOn == "" {
			writeAPIError(w, http.StatusBadRequest, "depends_on is required")
			return
		}
		if len(req.DependsOn) > maxDependsOnLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("depends_on exceeds maximum length (%d)", maxDependsOnLen))
			return
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.AddDependency(id, req.DependsOn); err != nil {
				return err
			}
			deps, err := c.GetDependencies(id)
			if err != nil {
				return err
			}
			undelivered, err := c.GetBlockedBy(id)
			if err != nil {
				return err
			}
			dependents, err := c.GetDependents(id)
			if err != nil {
				return err
			}
			result := make([]map[string]string, 0, len(deps)+len(dependents))
			for _, d := range deps {
				ty := "resolves"
				for _, u := range undelivered {
					if u == d {
						ty = "blocked_by"
						break
					}
				}
				result = append(result, map[string]string{"depends_on": d, "type": ty})
			}
			for _, d := range dependents {
				result = append(result, map[string]string{"depends_on": d, "type": "blocks"})
			}
			writeAPIJSON(w, http.StatusCreated, result)
			return nil
		})
	}
}

func handleRemoveDependency(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		depID := r.PathValue("dep_id")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			if err := c.RemoveDependency(id, depID); err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, map[string]string{"removed": depID})
			return nil
		})
	}
}

// ── History/Log handlers ──

func handleDropletLog(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		limit := 100
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
				if limit > 1000 {
					limit = 1000
				}
			}
		}
		format := r.URL.Query().Get("format")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			switch format {
			case "notes":
				notes, err := c.GetNotes(id)
				if err != nil {
					return err
				}
				if notes == nil {
					notes = []cistern.CataractaeNote{}
				}
				writeAPIJSON(w, http.StatusOK, notes)
				return nil
			default:
				changes, err := c.GetDropletChanges(id, limit)
				if err != nil {
					return err
				}
				if changes == nil {
					changes = []cistern.DropletChange{}
				}
				writeAPIJSON(w, http.StatusOK, changes)
				return nil
			}
		})
	}
}

func handleDropletChanges(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		limit := 20
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
				if limit > 1000 {
					limit = 1000
				}
			}
		}
		apiClient(dbPath, w, func(c *cistern.Client) error {
			changes, err := c.GetDropletChanges(id, limit)
			if err != nil {
				return err
			}
			if changes == nil {
				changes = []cistern.DropletChange{}
			}
			writeAPIJSON(w, http.StatusOK, changes)
			return nil
		})
	}
}

// ── Stats handler ──

func handleGetStats(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiClient(dbPath, w, func(c *cistern.Client) error {
			stats, err := c.Stats()
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, stats)
			return nil
		})
	}
}

// ── Castellarius handlers ──

// handleCastellariusStatus serves GET /api/castellarius/status. fetchData is
// the mux's dashboard-data fetcher (mtime-cached config in production tests
// the seam as injected); cfgPath/dbPath satisfy handlers that close over them
// for the health-file path.
func handleCastellariusStatus(fetchData func(string, string) (*DashboardData, error), cfgPath, dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		type aqueductStatus struct {
			Name         string  `json:"name"`
			Status       string  `json:"status"`
			DropletID    *string `json:"droplet_id"`
			DropletTitle *string `json:"droplet_title"`
			CurrentStep  *string `json:"current_step"`
			Elapsed      int64   `json:"elapsed"`
		}
		type castellariusStatusResp struct {
			Running             bool             `json:"running"`
			PID                 *int             `json:"pid"`
			UptimeSeconds       *float64         `json:"uptime_seconds"`
			Aqueducts           []aqueductStatus `json:"aqueducts"`
			CastellariusRunning bool             `json:"castellarius_running"`
		}

		data, _ := fetchData(cfgPath, dbPath)

		hf, _ := castellarius.ReadHealthFile(filepath.Dir(dbPath))
		running := hf != nil && hf.PID > 0
		var pid *int
		var uptime *float64
		if running {
			pid = &hf.PID
			if !hf.LastTickAt.IsZero() {
				elapsed := time.Since(hf.LastTickAt).Seconds()
				uptime = &elapsed
			}
		}

		aqueducts := make([]aqueductStatus, len(data.Cataractae))
		for i, cat := range data.Cataractae {
			aq := aqueductStatus{
				Name:    cat.Name,
				Elapsed: int64(cat.Elapsed),
			}
			if cat.DropletID != "" {
				aq.Status = "flowing"
				aq.DropletID = &cat.DropletID
				aq.DropletTitle = &cat.Title
				aq.CurrentStep = &cat.Step
			} else {
				aq.Status = "idle"
			}
			aqueducts[i] = aq
		}

		resp := castellariusStatusResp{
			Running:             running,
			PID:                 pid,
			UptimeSeconds:       uptime,
			Aqueducts:           aqueducts,
			CastellariusRunning: data.CastellariusRunning,
		}
		writeAPIJSON(w, http.StatusOK, resp)
	}
}

func handleCastellariusStart() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotImplemented, "castellarius start via API is not yet supported; use 'ct castellarius start'")
	}
}

func handleCastellariusStop() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotImplemented, "castellarius stop via API is not yet supported; use 'ct castellarius stop'")
	}
}

func handleCastellariusRestart() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotImplemented, "castellarius restart via API is not yet supported; use 'ct castellarius restart'")
	}
}

// ── Aqueduct detail handler ──

// handleGetAqueduct serves GET /api/aqueducts/{name}: the cataractae chain
// for one aqueduct. fetchData and resolveCfg come from the mux constructor
// (fetchDashboardData + ConfigCache.Parse in production, the injected seam in
// tests) so per-request reads stop re-parsing cistern.yaml.
func handleGetAqueduct(fetchData func(string, string) (*DashboardData, error), resolveCfg func(string) (*aqueduct.AqueductConfig, error), cfgPath, dbPath string) http.HandlerFunc {
	type workflowStep struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Identity string `json:"identity,omitempty"`
	}
	type aqueductDetail struct {
		Name            string                   `json:"name"`
		RepoName        string                   `json:"repo_name"`
		Status          string                   `json:"status"`
		DropletID       string                   `json:"droplet_id,omitempty"`
		DropletTitle    string                   `json:"droplet_title,omitempty"`
		CurrentStep     string                   `json:"current_step,omitempty"`
		Steps           []workflowStep           `json:"steps"`
		Elapsed         int64                    `json:"elapsed"`
		StageElapsed    int64                    `json:"stage_elapsed"`
		CataractaeIndex int                      `json:"cataractae_index"`
		TotalCataractae int                      `json:"total_cataractae"`
		Notes           []cistern.CataractaeNote `json:"notes"`
	}

	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")

		data, _ := fetchData(cfgPath, dbPath)

		var catInfo *CataractaeInfo
		for i := range data.Cataractae {
			if data.Cataractae[i].Name == name {
				catInfo = &data.Cataractae[i]
				break
			}
		}
		if catInfo == nil {
			writeAPIError(w, http.StatusNotFound, "aqueduct not found")
			return
		}

		cfg, cfgErr := resolveCfg(cfgPath)
		var wfSteps []workflowStep
		if cfgErr == nil {
			for _, repo := range cfg.Repos {
				if repo.Name == catInfo.RepoName {
					if wf, wfErr := cfg.ResolveAqueductForRepo(repo); wfErr == nil {
						wfSteps = make([]workflowStep, len(wf.Cataractae))
						for i, s := range wf.Cataractae {
							wfSteps[i] = workflowStep{
								Name:     s.Name,
								Type:     string(s.Type),
								Identity: s.Identity,
							}
						}
					}
					break
				}
			}
		}
		if wfSteps == nil {
			wfSteps = []workflowStep{}
		}

		var notes []cistern.CataractaeNote
		if catInfo.DropletID != "" {
			c, err := cistern.New(dbPath, "")
			if err == nil {
				notes, _ = c.GetNotes(catInfo.DropletID)
				c.Close()
			}
		}
		if notes == nil {
			notes = []cistern.CataractaeNote{}
		}

		status := "idle"
		if catInfo.DropletID != "" {
			status = "flowing"
		}

		detail := aqueductDetail{
			Name:            catInfo.Name,
			RepoName:        catInfo.RepoName,
			Status:          status,
			DropletID:       catInfo.DropletID,
			DropletTitle:    catInfo.Title,
			CurrentStep:     catInfo.Step,
			Steps:           wfSteps,
			Elapsed:         int64(catInfo.Elapsed),
			StageElapsed:    int64(catInfo.StageElapsed),
			CataractaeIndex: catInfo.CataractaeIndex,
			TotalCataractae: catInfo.TotalCataractae,
			Notes:           notes,
		}
		writeAPIJSON(w, http.StatusOK, detail)
	}
}

// ── Doctor handler ──

func handleDoctor(cfgPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.URL.Query().Get("fix") // fix param accepted but not applied via API
		cfg, err := aqueduct.ParseAqueductConfig(cfgPath)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal error")
			return
		}
		type repoInfo struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		}
		var repos []repoInfo
		for _, r := range cfg.Repos {
			repos = append(repos, repoInfo{Name: r.Name, URL: r.URL})
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"config_ok": true,
			"repos":     repos,
		})
	}
}

// ── Repos handler ──

func handleGetRepos(cfgPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg, err := aqueduct.ParseAqueductConfig(cfgPath)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal error")
			return
		}
		type repoInfo struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		}
		var repos []repoInfo
		for _, r := range cfg.Repos {
			repos = append(repos, repoInfo{Name: r.Name, URL: r.URL})
		}
		writeAPIJSON(w, http.StatusOK, repos)
	}
}

func handleGetRepoSteps(cfgPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repoName := r.PathValue("name")
		cfg, err := aqueduct.ParseAqueductConfig(cfgPath)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal error")
			return
		}
		for _, repo := range cfg.Repos {
			if repo.Name == repoName {
				wf, wfErr := cfg.ResolveAqueductForRepo(repo)
				if wfErr != nil || wf == nil {
					writeAPIJSON(w, http.StatusOK, []string{})
					return
				}
				steps := make([]string, len(wf.Cataractae))
				for i, step := range wf.Cataractae {
					steps[i] = step.Name
				}
				writeAPIJSON(w, http.StatusOK, steps)
				return
			}
		}
		writeAPIError(w, http.StatusNotFound, "repo not found")
	}
}

// ── Skills handler ──

func handleGetSkills() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		entries, err := skills.ListInstalled()
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal error")
			return
		}
		writeAPIJSON(w, http.StatusOK, entries)
	}
}

// ── Log handlers ──

const maxLogLines = 5000

const sseInitialTail int64 = 32 * 1024 // Send last ~32KB of existing log on connect

const maxScanTokenSize = 1024 * 1024 // 1MB — accommodate long log lines

// isValidLogSource checks that source is a safe, non-traversal log file name.
// Only alphanumeric, hyphens, and underscores are allowed. No dots, slashes,
// or other characters that could enable path traversal.
func isValidLogSource(source string) bool {
	if source == "" || source == "castellarius" {
		return true
	}
	if len(source) > 64 {
		return false
	}
	for _, ch := range source {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

func logFilePath(cfgPath, source string) (string, error) {
	if !isValidLogSource(source) {
		return "", fmt.Errorf("invalid log source name")
	}
	home, _ := os.UserHomeDir()
	if source == "" || source == "castellarius" {
		return filepath.Join(home, ".cistern", "castellarius.log"), nil
	}
	return filepath.Join(home, ".cistern", source+".log"), nil
}

// sanitizeSSEData escapes newlines in data for safe SSE transmission.
// Per the SSE spec, data fields must not contain raw newlines.
func sanitizeSSEData(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.ReplaceAll(s, "\n", "\\n")
}

// ── Debug diagnostics (ci-5n337) ──

// dashboardMemStats is the JSON payload served by GET /debug/memstats. It gives
// operators (and soak-test scripts) a one-call view of the process memory
// state without pulling a full pprof profile.
type dashboardMemStats struct {
	RSS          int64  `json:"rss_bytes"`
	HeapAlloc    uint64 `json:"heap_alloc_bytes"`
	HeapSys      uint64 `json:"heap_sys_bytes"`
	Sys          uint64 `json:"sys_bytes"`
	NumGC        uint32 `json:"num_gc"`
	NumGoroutine int    `json:"num_goroutine"`
	FetchedAt    string `json:"fetched_at"`
	CgroupRSS    int64  `json:"cgroup_rss_bytes"` // whole cgroup: self + children (ci-y7pvo)
	ChildRSS     int64  `json:"child_rss_bytes"`  // cgroup processes other than this one (ci-y7pvo)
}

// handleDebugMemstats serves a JSON memory snapshot. RSS comes from
// /proc/self/statm (resident pages × page size); if that is unavailable
// (non-Linux), it falls back to runtime.MemStats.Sys as an approximation.
func handleDebugMemstats() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ms := collectDashboardMemStats()
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(ms); err != nil {
			slog.Debug("cistern: dashboard: memstats encode failed", "error", err)
		}
	}
}

// collectDashboardMemStats gathers the memstats snapshot in one call. Exposed
// for the periodic diagnostic logger to share the exact same fields.
func collectDashboardMemStats() dashboardMemStats {
	return collectDashboardMemStatsProcs(cgroupProcSamples)
}

// collectDashboardMemStatsProcs is collectDashboardMemStats with an injected
// cgroup proc reader. The reader failure degrades to self-only RSS: cgroup
// and child fields stay zero and the rest of the sample is untouched (no
// error spam — the fields are advisory).
func collectDashboardMemStatsProcs(procs func() ([]procSample, error)) dashboardMemStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	rss := int64(m.Sys) // fallback approximation
	if pages, err := statmRSS(int64(os.Getpid())); err == nil {
		rss = pages
	}
	ms := dashboardMemStats{
		RSS:          rss,
		HeapAlloc:    m.HeapAlloc,
		HeapSys:      m.HeapSys,
		Sys:          m.Sys,
		NumGC:        m.NumGC,
		NumGoroutine: runtime.NumGoroutine(),
		FetchedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	samples, err := procs()
	if err != nil {
		slog.Debug("web-diag: cgroup proc list unavailable; self-only RSS",
			"error", err)
		return ms
	}
	for _, s := range samples {
		ms.CgroupRSS += s.rss
		if !s.self {
			ms.ChildRSS += s.rss
		}
	}
	return ms
}

// procSample is one process's resident-set size as seen by the diag sampler.
// self marks this process; child RSS is the sum of the non-self samples.
type procSample struct {
	pid  int64
	rss  int64
	self bool
}

// cgroupProcSamples reads RSS for every process in this unit's cgroup
// (ci-y7pvo): /proc/self/cgroup locates the cgroup v2 path, cgroup.procs
// lists the pids, and each /proc/<pid>/statm gives the resident bytes.
// Children of cistern-web.service (e.g. the Bubble Tea dashboard TUI child)
// count toward MemoryMax but are invisible to self-RSS sampling — they are
// captured here. Returns an error where the cgroup cannot be determined
// (non-Linux, cgroup v1 without a matching path, or sandboxed reads).
func cgroupProcSamples() ([]procSample, error) {
	cgPath, err := selfCgroupPath()
	if err != nil {
		return nil, err
	}
	procsFile := filepath.Join("/sys/fs/cgroup", cgPath, "cgroup.procs")
	data, err := os.ReadFile(procsFile)
	if err != nil {
		return nil, fmt.Errorf("ct: read %s: %w", procsFile, err)
	}
	selfPID := int64(os.Getpid())
	var samples []procSample
	for _, field := range strings.Fields(string(data)) {
		pid, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("ct: %s: parse pid %q: %w", procsFile, field, err)
		}
		rss, err := statmRSS(pid)
		if err != nil {
			continue // process exited between listing and read; skip it
		}
		samples = append(samples, procSample{pid: pid, rss: rss, self: pid == selfPID})
	}
	return samples, nil
}

// selfCgroupPath returns this process's cgroup v2 relative path from
// /proc/self/cgroup (the "0::<path>" line).
func selfCgroupPath() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("ct: read /proc/self/cgroup: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		// cgroup v2 unified hierarchy lines are exactly "0::<path>".
		if rest, ok := strings.CutPrefix(line, "0::"); ok && strings.TrimSpace(rest) != "" {
			return strings.TrimSpace(rest), nil
		}
	}
	return "", fmt.Errorf("ct: /proc/self/cgroup: no v2 unified-hierarchy entry in %q", strings.TrimSpace(string(data)))
}

// statmRSS reads the resident-set size in bytes from /proc/<pid>/statm
// (field 1, "resident", scaled by the page size). Returns an error outside
// Linux or if the process is unreadable.
func statmRSS(pid int64) (int64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0, fmt.Errorf("ct: read /proc/%d/statm: %w", pid, err)
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, fmt.Errorf("ct: /proc/%d/statm: unexpected format %q", pid, strings.TrimSpace(string(data)))
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ct: /proc/%d/statm: parse resident field: %w", pid, err)
	}
	return pages * int64(os.Getpagesize()), nil
}

// defaultDiagPprofDir names where mem_warn threshold crossings leave pprof
// evidence (ci-y7pvo). Empty string means the home directory could not be
// resolved; the crossing still alerts, snapshot capture just fails.
func defaultDiagPprofDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cistern", "web-pprof")
}

// captureDiagPprofSnapshot writes post-mortem evidence under dir: a binary
// heap profile (heap-<timestamp>.pb) and a debug=1 goroutine dump
// (goroutine-<timestamp>.txt), the same views as the live /debug/pprof/*
// endpoints. Filenames carry a UTC timestamp so successive threshold
// crossings each keep their own snapshot — the before/after pprof diffs the
// root-cause analysis relies on would be destroyed by overwriting a fixed
// name (ci-y7pvo). The snapshot dir survives the MemoryMax restart that
// typically follows a threshold crossing, which live curl captures do not.
// Best-effort: the caller logs failures.
func captureDiagPprofSnapshot(dir string) error {
	if dir == "" {
		return fmt.Errorf("ct: dashboard: pprof snapshot: no snapshot directory configured")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ct: dashboard: pprof snapshot: mkdir %s: %w", dir, err)
	}
	// Nanosecond precision: two crossings within one second keep both sets.
	stamp := time.Now().UTC().Format("20060102T150405.000000000")
	heapFile, err := os.Create(filepath.Join(dir, "heap-"+stamp+".pb"))
	if err != nil {
		return fmt.Errorf("ct: dashboard: pprof snapshot: create heap-%s.pb: %w", stamp, err)
	}
	defer heapFile.Close()
	if err := pprof.Lookup("heap").WriteTo(heapFile, 0); err != nil {
		return fmt.Errorf("ct: dashboard: pprof snapshot: write heap profile: %w", err)
	}
	goroutineFile, err := os.Create(filepath.Join(dir, "goroutine-"+stamp+".txt"))
	if err != nil {
		return fmt.Errorf("ct: dashboard: pprof snapshot: create goroutine-%s.txt: %w", stamp, err)
	}
	defer goroutineFile.Close()
	if err := pprof.Lookup("goroutine").WriteTo(goroutineFile, 1); err != nil {
		return fmt.Errorf("ct: dashboard: pprof snapshot: write goroutine dump: %w", err)
	}
	return nil
}

// parseByteSize converts a human byte-size string to an exact byte count.
// Accepted forms: a plain decimal byte count ("536870912") or a decimal value
// with an M/G suffix, case-insensitive, treated as powers of 1024
// ("512M" → 512 MiB, matching MemoryMax notation in cistern-web.service).
// Empty, zero, negative, non-numeric, or unknown-suffix values are errors.
// Generic on purpose: the env-var name lives only in resolveDiagRSSThreshold.
func parseByteSize(s string) (int64, error) {
	v := strings.TrimSpace(s)
	if v == "" {
		return 0, fmt.Errorf("ct: parseByteSize: empty value")
	}
	var factor int64
	switch last := v[len(v)-1]; last {
	case 'm', 'M':
		factor = 1 << 20
		v = v[:len(v)-1]
	case 'g', 'G':
		factor = 1 << 30
		v = v[:len(v)-1]
	default:
		if last < '0' || last > '9' {
			return 0, fmt.Errorf("ct: parseByteSize: unknown suffix in %q", s)
		}
		factor = 1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ct: parseByteSize: parse %q: %w", s, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("ct: parseByteSize: %q must be a positive size", s)
	}
	return n * factor, nil
}

// resolveDiagRSSThreshold determines the effective web-diag RSS threshold.
// An absent or whitespace-only env var returns the default (268435456, nil).
// A present, parseable value returns the parsed bytes. A present but
// unparseable value returns the default together with the parse error so the
// caller can Warn while still constructing a working tracker.
func resolveDiagRSSThreshold(getenv func(string) string) (int64, error) {
	if raw := getenv(diagRSSThresholdEnv); strings.TrimSpace(raw) != "" {
		parsed, err := parseByteSize(raw)
		if err != nil {
			return defaultDiagRSSThreshold, fmt.Errorf("ct: dashboard: resolve %s: %w", diagRSSThresholdEnv, err)
		}
		return parsed, nil
	}
	return defaultDiagRSSThreshold, nil
}

// rssAlertTracker is the web-diag sampler's edge-triggered RSS-threshold
// alerting state. Entity-specific to the dashboard web process (not reused
// elsewhere); all state lives in this instance — no package-level mutable
// state.
type rssAlertTracker struct {
	threshold int64
	above     bool
	record    func(payload string) error
	// pprof snapshot capture (ci-y7pvo). When snapshotDir is non-empty, a
	// threshold crossing writes heap-<timestamp>.pb + goroutine-<timestamp>.txt
	// there via snapshot (timestamped, so crossings never overwrite each
	// other's evidence).
	// and names the dir in the event payload; a capture failure logs a Warn
	// and leaves alerting unaffected. snapshot is nil when unset.
	snapshotDir string
	snapshot    func(dir string) error
}

// newRSSAlertTracker creates a tracker alerting at threshold with record as
// its event-write seam. A non-positive threshold is normalized to
// defaultDiagRSSThreshold (256 MiB) so a bad resolution cannot silently
// disable alerting. Usable immediately.
func newRSSAlertTracker(threshold int64, record func(payload string) error) *rssAlertTracker {
	return newRSSAlertTrackerWithSnapshot(threshold, record, "", nil)
}

// newRSSAlertTrackerWithSnapshot is newRSSAlertTracker plus pprof snapshot
// capture on crossing: heap-<timestamp>.pb + goroutine-<timestamp>.txt under
// snapshotDir, a fresh set per crossing (ci-y7pvo).
func newRSSAlertTrackerWithSnapshot(threshold int64, record func(payload string) error, snapshotDir string, snapshot func(dir string) error) *rssAlertTracker {
	if threshold <= 0 {
		threshold = defaultDiagRSSThreshold
	}
	return &rssAlertTracker{threshold: threshold, record: record, snapshotDir: snapshotDir, snapshot: snapshot}
}

// evaluate reports whether rss crosses the threshold for this sample. It is
// pure with respect to external state: `alert` is true only when rss is at or
// above threshold and the previous evaluate reported below (first-ever
// crossing included), so one crossing yields exactly one alert. It updates
// the tracker's above-state; it never touches the DB or log.
func (t *rssAlertTracker) evaluate(rss int64) (alert bool, aboveNow bool) {
	aboveNow = rss >= t.threshold
	alert = aboveNow && !t.above
	t.above = aboveNow
	return alert, aboveNow
}

// recordAlert builds the mem_warn events payload from the sample and writes
// it via the tracker's record seam. On error it logs a Warn (advisory path:
// a failed insert must never kill the ticker) and reverts the tracker's
// above-state so the next successful crossing still records an event — a
// transient write failure must not permanently mute alerting.
func (t *rssAlertTracker) recordAlert(ms dashboardMemStats) {
	payload := map[string]interface{}{
		"rss_bytes":       ms.RSS,
		"threshold_bytes": t.threshold,
	}
	// Snapshot dir goes in the payload so post-mortem artifacts are
	// discoverable straight from the events row (ci-y7pvo).
	if t.snapshotDir != "" {
		payload["pprof_dir"] = t.snapshotDir
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		slog.Warn("web-diag: rss threshold alert payload build failed", "error", err)
		t.above = false // keep alerting alive even if serialization is somehow broken
		return
	}
	if err := t.record(string(raw)); err != nil {
		err = fmt.Errorf("ct: dashboard: rss alert record: %w", err)
		slog.Warn("web-diag: rss threshold alert event record failed", "error", err)
		t.above = false // revert the crossing: the next tick may still alert and record
	}
}

// runDiagTick performs one diagnostic tick: sample, log the one-line memory
// sample exactly as before, and evaluate the RSS threshold — on crossing, a
// WARN is logged and the alert event is recorded via the tracker. Split into
// a pure function (injected collector) so tests exercise it without a wall
// clock and without touching /proc.
func runDiagTick(tracker *rssAlertTracker, collect func() dashboardMemStats) {
	ms := collect()
	slog.Default().Info("web-diag: memory sample",
		"rss_bytes", ms.RSS,
		"cgroup_rss_bytes", ms.CgroupRSS,
		"child_rss_bytes", ms.ChildRSS,
		"heap_alloc_bytes", ms.HeapAlloc,
		"sys_bytes", ms.Sys,
		"num_gc", ms.NumGC,
		"num_goroutine", ms.NumGoroutine,
	)
	if alert, _ := tracker.evaluate(ms.RSS); alert {
		slog.Warn("web-diag: rss threshold crossed",
			"rss_bytes", ms.RSS,
			"threshold_bytes", tracker.threshold,
		)
		// Leave pprof evidence before recording the event: the crossing
		// typically precedes a MemoryMax restart that wipes live state
		// (ci-y7pvo). Capture failure is advisory — alerting continues.
		if tracker.snapshot != nil {
			if err := tracker.snapshot(tracker.snapshotDir); err != nil {
				slog.Warn("web-diag: pprof snapshot capture failed", "dir", tracker.snapshotDir, "error", err)
			} else {
				slog.Warn("web-diag: pprof snapshots written", "dir", tracker.snapshotDir)
			}
		}
		tracker.recordAlert(ms)
	}
}

// startDashboardDiagTicker logs one memory-sample line every
// dashboardDiagInterval until ctx is cancelled, alerting when RSS crosses the
// configured threshold (WARN + a mem_warn events row). Started only by
// RunDashboardWeb so tests (which build the mux directly) never run it. The
// threshold is resolved once from getenv at start; the events client is
// opened eagerly at start and closed on ctx cancellation.
func startDashboardDiagTicker(ctx context.Context, dbPath string, getenv func(string) string) {
	threshold, err := resolveDiagRSSThreshold(getenv)
	if err != nil {
		slog.Warn("web-diag: rss threshold override unparseable, using default",
			"env", diagRSSThresholdEnv,
			"error", err,
		)
	}

	client, err := cistern.New(dbPath, "")
	if err != nil {
		slog.Warn("web-diag: rss alerting disabled, opening events db failed", "error", err)
		client = nil
	}

	tracker := newRSSAlertTrackerWithSnapshot(threshold, func(payload string) error {
		if client == nil {
			return fmt.Errorf("ct: dashboard: rss alert record: events db unavailable")
		}
		return client.RecordEvent(diagEventDropletID, cistern.EventMemWarn, payload)
	}, defaultDiagPprofDir(), captureDiagPprofSnapshot)

	go func() {
		ticker := time.NewTicker(dashboardDiagInterval)
		defer ticker.Stop()
		defer func() {
			if client != nil {
				client.Close()
			}
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runDiagTick(tracker, collectDashboardMemStats)
			}
		}
	}()
}

// countLinesUpTo counts newlines in the file up to (but not including) the
// given byte offset. Used by the SSE handler to compute line numbers when
// starting mid-file.
func countLinesUpTo(path string, offset int64) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	var count int64
	buf := make([]byte, 32*1024)
	remaining := offset
	for remaining > 0 {
		chunk := int64(len(buf))
		if remaining < chunk {
			chunk = remaining
		}
		n, err := f.Read(buf[:chunk])
		if err != nil || n == 0 {
			break
		}
		for i := 0; i < n; i++ {
			if buf[i] == '\n' {
				count++
			}
		}
		remaining -= int64(n)
	}
	return count
}

// handleGetLogs returns the last N lines of the log file with absolute line numbers.
// Query params: ?lines=500&source=castellarius
// Returns: [{line: <int>, text: "<string>"}] with line numbers matching the file position.
func handleGetLogs(cfgPath string) http.HandlerFunc {
	type logLine struct {
		Line int64  `json:"line"`
		Text string `json:"text"`
	}

	return func(w http.ResponseWriter, r *http.Request) {
		linesStr := r.URL.Query().Get("lines")
		lines := 500
		if n, err := strconv.Atoi(linesStr); err == nil && n > 0 {
			lines = n
		}
		if lines > maxLogLines {
			lines = maxLogLines
		}

		source := r.URL.Query().Get("source")
		if source == "" {
			source = "castellarius"
		}

		path, err := logFilePath(cfgPath, source)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}

		f, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				writeAPIJSON(w, http.StatusOK, []logLine{})
				return
			}
			writeAPIError(w, http.StatusInternalServerError, "internal error")
			return
		}
		defer f.Close()

		// Ring buffer approach: only keep the last `lines` entries in memory,
		// tracking absolute line numbers.
		type ringEntry struct {
			Line int64
			Text string
		}
		ring := make([]ringEntry, 0, lines)
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, maxScanTokenSize), maxScanTokenSize)
		lineNum := int64(0)
		for scanner.Scan() {
			lineNum++
			entry := ringEntry{Line: lineNum, Text: scanner.Text()}
			if len(ring) < lines {
				ring = append(ring, entry)
			} else {
				ring[int((lineNum-1)%int64(lines))] = entry
			}
		}
		if err := scanner.Err(); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal error")
			return
		}

		var result []logLine
		if lineNum <= int64(lines) {
			result = make([]logLine, lineNum)
			for i, e := range ring {
				result[i] = logLine{Line: e.Line, Text: e.Text}
			}
		} else {
			// Ring buffer: elements need to be reordered from oldest to newest.
			start := int(lineNum % int64(lines))
			result = make([]logLine, lines)
			for i := 0; i < lines; i++ {
				e := ring[(start+i)%lines]
				result[i] = logLine{Line: e.Line, Text: e.Text}
			}
		}
		writeAPIJSON(w, http.StatusOK, result)
	}
}

// maxLogSSERetries is the maximum number of consecutive poll cycles where the
// log file is missing before the SSE handler terminates the connection.
const maxLogSSERetries = 20 // 20 × 500ms = 10 seconds

// handleLogEvents streams new log lines via SSE.
func handleLogEvents(cfgPath string) http.HandlerFunc {
	limiter := newSSEConnectionLimiter(maxLogSSEConnections)
	return func(w http.ResponseWriter, r *http.Request) {
		if !limiter.acquire() {
			writeAPIError(w, http.StatusServiceUnavailable, "too many log SSE connections")
			return
		}
		defer limiter.release()

		flusher, ok := w.(http.Flusher)
		if !ok {
			writeAPIError(w, http.StatusInternalServerError, "streaming unsupported")
			return
		}

		source := r.URL.Query().Get("source")
		if source == "" {
			source = "castellarius"
		}
		path, err := logFilePath(cfgPath, source)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}

		setSSEHeaders(w)
		flusher.Flush()

		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()

		var offset int64
		lineNum := int64(1)
		if info, err := os.Stat(path); err == nil {
			if info.Size() > sseInitialTail {
				offset = info.Size() - sseInitialTail
				lineNum = countLinesUpTo(path, offset) + 1
			}
		}

		missCount := 0
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				info, err := os.Stat(path)
				if err != nil {
					missCount++
					if missCount >= maxLogSSERetries {
						return
					}
					continue
				}
				missCount = 0
				if info.Size() < offset {
					offset = 0
					lineNum = 1
				} else if info.Size() == offset {
					continue
				}

				f, err := os.Open(path)
				if err != nil {
					continue
				}
				func() {
					defer f.Close()
					seekOffset, seekErr := f.Seek(offset, io.SeekStart)
					if seekErr != nil {
						return
					}
					_ = seekOffset
					scanner := bufio.NewScanner(f)
					scanner.Buffer(make([]byte, 0, maxScanTokenSize), maxScanTokenSize)
					var newOffset int64
					for scanner.Scan() {
						line := scanner.Text()
						type sseLine struct {
							Line int64  `json:"line"`
							Text string `json:"text"`
						}
						payload, _ := json.Marshal(sseLine{Line: lineNum, Text: line})
						_, err := fmt.Fprintf(w, "data: %s\n\n", payload)
						if err != nil {
							return
						}
						lineNum++
						newOffset, _ = f.Seek(0, io.SeekCurrent)
					}
					if err := scanner.Err(); err != nil {
						if newOffset > offset {
							offset = newOffset
						}
						flusher.Flush()
						return
					}
					if newOffset > offset {
						offset = newOffset
					} else {
						offset, _ = f.Seek(0, io.SeekCurrent)
					}
					flusher.Flush()
				}()
			}
		}
	}
}

// handleGetLogSources returns metadata about available log files.
func handleGetLogSources(cfgPath string) http.HandlerFunc {
	type logSourceInfo struct {
		Name         string `json:"name"`
		SizeBytes    int64  `json:"size_bytes"`
		LastModified string `json:"last_modified"`
	}

	return func(w http.ResponseWriter, r *http.Request) {
		home, _ := os.UserHomeDir()
		logDir := filepath.Join(home, ".cistern")
		var sources []logSourceInfo

		entries, err := os.ReadDir(logDir)
		if err != nil {
			writeAPIJSON(w, http.StatusOK, sources)
			return
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".log") {
				continue
			}
			name := strings.TrimSuffix(entry.Name(), ".log")
			if !isValidLogSource(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			sources = append(sources, logSourceInfo{
				Name:         name,
				SizeBytes:    info.Size(),
				LastModified: info.ModTime().UTC().Format(time.RFC3339),
			})
		}
		writeAPIJSON(w, http.StatusOK, sources)
	}
}

// ── Droplet events SSE handler ──

func handleDropletEvents(cfgPath, dbPath string) http.HandlerFunc {
	limiter := newSSEConnectionLimiter(maxDropletSSEConnections)
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")

		// Limit concurrent SSE connections to prevent resource exhaustion.
		if !limiter.acquire() {
			writeAPIError(w, http.StatusServiceUnavailable, "too many SSE connections")
			return
		}
		defer limiter.release()

		// Validate droplet existence and flusher support before setting SSE headers,
		// so error responses use clean Content-Type instead of text/event-stream.
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeAPIError(w, http.StatusInternalServerError, "streaming unsupported")
			return
		}

		c, err := cistern.New(dbPath, "")
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "internal error")
			return
		}
		defer c.Close()

		d, err := c.Get(id)
		if err != nil {
			if isNotFoundError(err) {
				writeAPIError(w, http.StatusNotFound, err.Error())
			} else {
				writeAPIError(w, http.StatusInternalServerError, "internal error")
			}
			return
		}

		// All validation passed — now set SSE headers and begin streaming.
		setSSEHeaders(w)

		b, _ := json.Marshal(d)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()

		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				d, _ := c.Get(id)
				if d != nil {
					b, _ := json.Marshal(d)
					fmt.Fprintf(w, "data: %s\n\n", b)
					flusher.Flush()
				}
			}
		}
	}
}

// RunDashboardWeb starts the HTTP web dashboard on addr and blocks until
// SIGINT/SIGTERM is received or the server fails.
func RunDashboardWeb(cfgPath, dbPath, addr string) error {
	exe, _ := os.Executable()
	tui := newDashboardTUI(exe, cfgPath, dbPath)
	tui.Start()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The shared SSE feed's lifetime is bounded by this signal context: when
	// Shutdown begins, the feed's run loop stops and its goroutine exits.
	srv := &http.Server{
		Addr:              addr,
		Handler:           newDashboardMuxInternal(cfgPath, dbPath, tui, ctx),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      0, // SSE streams are long-lived
	}

	// Periodic memory diagnostics (ci-5n337): one slog line per 15 min so the
	// 2.6G OOM incident leaves an RSS trail in web.log, plus a WARN + mem_warn
	// events row when RSS crosses the threshold (ci-ii5cz).
	startDashboardDiagTicker(ctx, dbPath, os.Getenv)

	fmt.Fprintf(os.Stderr, "Cistern web dashboard listening on http://localhost%s\n", addr)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := srv.Shutdown(shutCtx)
		tui.Stop()
		return err
	case err := <-errCh:
		tui.Stop()
		return err
	}
}

// dashboardHTML is the single-page web dashboard. The aqueduct arch section
// uses CSS-based rendering (flexbox, CSS animations) for responsive mobile
// support. The remaining sections (current flow, cistern, recent flow) use
// pre-formatted HTML identical to the TUI colour palette.
const dashboardHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Cistern</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
html,body{width:100%;height:100%;background:#0d1117;overflow:hidden}
/* Outer scroll container — pans the scaled terminal */
#scroll{
  width:100%;height:100%;
  overflow:auto;
  -webkit-overflow-scrolling:touch;
}
/* Terminal wrapper — transform-origin top-left so scale grows right/down */
#wrap{
  display:inline-block;
  transform-origin:top left;
  /* width/height set by JS to match scaled canvas size */
}
/* xterm.js scrollbar styling */
.xterm-viewport::-webkit-scrollbar{width:6px}
.xterm-viewport::-webkit-scrollbar-track{background:#0d1117}
.xterm-viewport::-webkit-scrollbar-thumb{background:#30363d;border-radius:3px}
.xterm-viewport{scrollbar-color:#30363d #0d1117;scrollbar-width:thin}
/* ESC = back hint — fixed corner overlay, always visible, subtle */
#esc-hint{position:fixed;bottom:10px;right:14px;z-index:9999;background:rgba(13,17,23,0.82);border:1px solid #30363d;border-radius:4px;padding:3px 8px;font-family:monospace;font-size:11px;color:#8b949e;cursor:pointer;user-select:none;-webkit-user-select:none;outline:none}
#esc-hint:hover{color:#e6edf3;border-color:#58a6ff}
/* New UI link — sits left of ESC hint */
#new-ui-hint{position:fixed;bottom:10px;right:110px;z-index:9999;background:rgba(13,17,23,0.82);border:1px solid #30363d;border-radius:4px;padding:3px 8px;font-family:monospace;font-size:11px;color:#58a6ff;text-decoration:none;user-select:none;-webkit-user-select:none}
#new-ui-hint:hover{color:#e6edf3;border-color:#58a6ff}
</style>
<link rel="stylesheet" href="/static/xterm.min.css"/>
</head>
<body>
<div id="scroll"><div id="wrap"><div id="terminal"></div></div></div>
<a id="new-ui-hint" href="/app/" title="Open the new web UI">New UI</a>
<button id="esc-hint" onclick="sendEsc()" title="Send Esc to terminal (back / close overlay)">ESC = back</button>
<script src="/static/xterm.min.js"></script>
<script src="/static/addon-fit.min.js"></script>
<script>
var term = new Terminal({
  theme: {
    background:          '#0d1117',
    foreground:          '#e6edf3',
    cursor:              '#58a6ff',
    cursorAccent:        '#0d1117',
    selectionBackground: '#264f78',
    black:   '#484f58', red:     '#ff7b72', green:   '#3fb950', yellow:  '#d29922',
    blue:    '#58a6ff', magenta: '#bc8cff', cyan:    '#39c5cf', white:   '#b1bac4',
    brightBlack:   '#6e7681', brightRed:     '#ffa198', brightGreen:   '#56d364',
    brightYellow:  '#e3b341', brightBlue:    '#79c0ff', brightMagenta: '#d2a8ff',
    brightCyan:    '#56d4dd', brightWhite:   '#f0f6fc'
  },
  /* Font stack injected from dashboard_font_family in cistern.yaml at server
     start. Falls back to dashboardDefaultFontFamily when the field is unset. */
  fontFamily: "__DASHBOARD_FONT_FAMILY__",
  fontSize: 13,
  lineHeight: 1.2,
  letterSpacing: 0,
  cursorBlink: false,
  scrollback: 1000,
  scrollOnUserInput: false,
  /* Allow Bubble Tea to use the full palette */
  allowProposedApi: true
});

var fitAddon = new FitAddon.FitAddon();
term.loadAddon(fitAddon);
term.open(document.getElementById('terminal'));

/* Forward all keystrokes to the PTY via WebSocket. xterm.js fires onData
   for every keypress with the raw terminal escape sequence (e.g. "\x1b[A"
   for up arrow). The server writes these bytes directly to the PTY stdin. */
term.onData(function(data) {
  if (ws && ws.readyState === WebSocket.OPEN) {
    ws.send(data);
  }
});

/* sendEsc forwards the Escape byte (\x1b) to the PTY. Called by the ESC hint
   button (onclick) and by the keydown capture listener below. */
function sendEsc() {
  if (ws && ws.readyState === WebSocket.OPEN) {
    ws.send('\x1b');
  }
}

/* Intercept Esc at the capture phase so the PTY receives it reliably even
   when xterm.js does not have keyboard focus or the browser would otherwise
   swallow it (e.g. to close a dialog or auto-complete dropdown).
   stopPropagation() prevents xterm.js from also firing term.onData for the
   same event, which would cause a double-send of \x1b to the PTY. */
document.addEventListener('keydown', function(e) {
  if (e.key === 'Escape') {
    e.preventDefault();
    e.stopPropagation();
    sendEsc();
  }
}, {capture:true});

var ws = null;
var scale = 0.75; /* default: render ~133% more content, scaled down to fit */
var minScale = 0.3;
var maxScale = 3.0;
var wrap = document.getElementById('wrap');
var scroll = document.getElementById('scroll');

/* Send resize to server when PTY dimensions change */
term.onResize(function(e) {
  if (ws && ws.readyState === WebSocket.OPEN) {
    ws.send(JSON.stringify({resize: {cols: e.cols, rows: e.rows}}));
  }
});

/* Fit terminal to the virtual (unscaled) area.
   By sizing the terminal element to viewport/scale before fitting, FitAddon
   calculates cols/rows for a larger area than the screen. Bubble Tea renders
   more content at higher detail; CSS scale then shrinks it to fit physically.
   At scale=0.6 (60%): terminal sees 167% of viewport → ~1.7x more content. */
function fitTerminal() {
  var termEl = document.getElementById('terminal');
  termEl.style.width  = Math.round(scroll.clientWidth  / scale) + 'px';
  termEl.style.height = Math.round(scroll.clientHeight / scale) + 'px';
  fitAddon.fit();
}

/* Apply CSS scale transform and update wrap dimensions so scroll container
   knows the actual (scaled) size of the content */
function applyScale() {
  var termEl = document.getElementById('terminal');
  var w = termEl.offsetWidth;
  var h = termEl.offsetHeight;
  wrap.style.transform = 'scale(' + scale + ')';
  /* Wrap must report scaled dimensions to outer scroll container */
  wrap.style.width  = Math.round(w * scale) + 'px';
  wrap.style.height = Math.round(h * scale) + 'px';
}

function initView() {
  fitTerminal();
  applyScale();
}

window.addEventListener('resize', function() {
  fitTerminal();
  applyScale();
});

requestAnimationFrame(initView);

/* ── Zoom controls ─────────────────────────────────────────────────────── */
var pinchStartDist = 0;
var pinchStartScale = 1;

function setScale(s) {
  scale = Math.max(minScale, Math.min(maxScale, s));
  fitTerminal();  /* recalculate cols/rows for new virtual area */
  applyScale();   /* update CSS transform and wrap dimensions */
}

/* Pinch-to-zoom (mobile touch) */
scroll.addEventListener('touchstart', function(e) {
  if (e.touches.length === 2) {
    var dx = e.touches[0].clientX - e.touches[1].clientX;
    var dy = e.touches[0].clientY - e.touches[1].clientY;
    pinchStartDist  = Math.sqrt(dx*dx + dy*dy);
    pinchStartScale = scale;
    e.preventDefault();
  }
}, {passive: false});

scroll.addEventListener('touchmove', function(e) {
  if (e.touches.length === 2) {
    var dx = e.touches[0].clientX - e.touches[1].clientX;
    var dy = e.touches[0].clientY - e.touches[1].clientY;
    var dist = Math.sqrt(dx*dx + dy*dy);
    if (pinchStartDist > 0) {
      setScale(pinchStartScale * (dist / pinchStartDist));
    }
    e.preventDefault();
  }
}, {passive: false});

scroll.addEventListener('touchend', function(e) {
  if (e.touches.length < 2) pinchStartDist = 0;
}, {passive: false});

/* Safari gesture events (trackpad pinch on Mac/iPad) */
scroll.addEventListener('gesturestart', function(e) {
  pinchStartScale = scale;
  e.preventDefault();
}, {passive: false});

scroll.addEventListener('gesturechange', function(e) {
  setScale(pinchStartScale * e.scale);
  e.preventDefault();
}, {passive: false});

/* Ctrl/Cmd + scroll wheel zoom (desktop) */
scroll.addEventListener('wheel', function(e) {
  if (e.ctrlKey || e.metaKey) {
    e.preventDefault();
    var factor = e.deltaY > 0 ? 0.9 : 1.1;
    setScale(scale * factor);
  }
}, {passive: false});

function connect() {
  var proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
  ws = new WebSocket(proto + '//' + location.host + '/ws/tui');
  ws.binaryType = 'arraybuffer';

  ws.onopen = function() {
    term.clear();
    /* Send current size immediately on connect */
    ws.send(JSON.stringify({resize: {cols: term.cols, rows: term.rows}}));
  };

  ws.onmessage = function(e) {
    if (e.data instanceof ArrayBuffer) {
      term.write(new Uint8Array(e.data));
    } else {
      term.write(e.data);
    }
  };

  ws.onclose = function() {
    term.write('\r\n\x1b[2m\u2500\u2500\u2500 disconnected \u2014 reconnecting in 3s \u2500\u2500\u2500\x1b[0m\r\n');
    setTimeout(connect, 3000);
  };

  ws.onerror = function() { ws.close(); };
}

connect();
</script>
</body>
</html>`

// ── Filter session handlers ──

type filterNewRequest struct {
	Title       string `json:"title"`
	Description string `json:"description"`
}

type filterResumeRequest struct {
	Message string `json:"message"`
}

func handleFilterNew(cfgPath, dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req filterNewRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Title == "" {
			writeAPIError(w, http.StatusBadRequest, "title is required")
			return
		}
		if len(req.Title) > maxTitleLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("title exceeds maximum length (%d)", maxTitleLen))
			return
		}
		if len(req.Description) > maxDescriptionLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("description exceeds maximum length (%d)", maxDescriptionLen))
			return
		}

		apiClient(dbPath, w, func(c *cistern.Client) error {
			preset := resolveFilterPreset("")
			contextBlock := gatherFilterContext(filterContextConfig{
				DBPath: dbPath,
				Title:  req.Title,
				Desc:   req.Description,
			})

			// invokeFilterNew persists the round to filter_sessions
			// (agent = 'filter') and returns the cistern session ID.
			result, err := invokeFilterNew(preset, req.Title, req.Description, contextBlock)
			if err != nil {
				return err
			}

			session, err := c.GetFilterSession(result.CisternID)
			if err != nil {
				return err
			}

			w.Header().Set("Content-Type", "application/json")
			writeAPIJSON(w, http.StatusCreated, map[string]any{
				"session_id":        session.ID,
				"llm_session_id":    result.SessionID,
				"session":           session,
				"assistant_message": result.Text,
			})
			return nil
		})
	}
}

func handleFilterResume(cfgPath, dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("session_id")
		var req filterResumeRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Message == "" {
			writeAPIError(w, http.StatusBadRequest, "message is required")
			return
		}
		if len(req.Message) > maxNotesLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("message exceeds maximum length (%d)", maxNotesLen))
			return
		}

		apiClient(dbPath, w, func(c *cistern.Client) error {
			// Resume is transcript-based: the persisted filter_sessions
			// transcript is replayed into a FRESH opencode session via
			// buildResumePrompt (inside runAuxAgentRound). The llm_session_id
			// stored on the row is per-turn provenance and is never used as a
			// resume key — opencode server-side resume (-s) fails with
			// "Agent not found" across restarts. `-s` is never emitted.
			preset := resolveFilterPreset("")

			result, err := runAuxAgentRound(preset, "filter", filterAgentsMD(), "", "", "", req.Message, sessionID)
			if err != nil {
				return err
			}

			w.Header().Set("Content-Type", "application/json")
			writeAPIJSON(w, http.StatusOK, map[string]any{
				"session_id":        sessionID,
				"llm_session_id":    result.SessionID,
				"assistant_message": result.Text,
				"spec_snapshot":     result.Text,
			})
			return nil
		})
	}
}

func handleFilterSessions(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiClient(dbPath, w, func(c *cistern.Client) error {
			sessions, err := c.ListFilterSessions()
			if err != nil {
				return err
			}
			if sessions == nil {
				sessions = []cistern.FilterSession{}
			}
			writeAPIJSON(w, http.StatusOK, sessions)
			return nil
		})
	}
}

func handleFilterSession(dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("session_id")
		apiClient(dbPath, w, func(c *cistern.Client) error {
			session, err := c.GetFilterSession(sessionID)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusOK, session)
			return nil
		})
	}
}

// ── Import handler ──

type importRequest struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	Repo     string `json:"repo"`
	Priority int    `json:"priority"`
}

func handleImport(cfgPath, dbPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req importRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Provider == "" {
			writeAPIError(w, http.StatusBadRequest, "provider is required")
			return
		}
		if req.Key == "" {
			writeAPIError(w, http.StatusBadRequest, "key is required")
			return
		}
		if len(req.Key) > maxImportKeyLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("key exceeds maximum length (%d)", maxImportKeyLen))
			return
		}
		if !isValidTrackerKey(req.Key) {
			writeAPIError(w, http.StatusBadRequest, "key contains invalid characters")
			return
		}
		if req.Repo == "" {
			writeAPIError(w, http.StatusBadRequest, "repo is required")
			return
		}

		repo, err := resolveCanonicalRepo(req.Repo)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "unknown repo")
			return
		}

		trackerCfg, err := loadTrackerConfig(req.Provider)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "tracker configuration error")
			return
		}

		constructor, ok := tracker.Resolve(req.Provider)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("unknown tracker provider %q", req.Provider))
			return
		}
		tp, err := constructor(trackerCfg)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "tracker initialization error")
			return
		}

		issue, err := tp.FetchIssue(req.Key)
		if err != nil {
			writeAPIError(w, http.StatusBadGateway, "failed to fetch issue")
			return
		}

		priority := issue.Priority
		if req.Priority > 0 {
			priority = req.Priority
		}

		externalRef := req.Provider + ":" + req.Key

		apiClient(dbPath, w, func(c *cistern.Client) error {
			d, err := c.AddDroplet(repo, issue.Title, issue.Description, externalRef, priority)
			if err != nil {
				return err
			}
			writeAPIJSON(w, http.StatusCreated, d)
			return nil
		})
	}
}

func handleImportPreview(cfgPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		providerName := r.URL.Query().Get("provider")
		key := r.URL.Query().Get("key")
		if providerName == "" {
			writeAPIError(w, http.StatusBadRequest, "provider is required")
			return
		}
		if key == "" {
			writeAPIError(w, http.StatusBadRequest, "key is required")
			return
		}
		if len(key) > maxImportKeyLen {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("key exceeds maximum length (%d)", maxImportKeyLen))
			return
		}
		if !isValidTrackerKey(key) {
			writeAPIError(w, http.StatusBadRequest, "key contains invalid characters")
			return
		}

		trackerCfg, err := loadTrackerConfig(providerName)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "tracker configuration error")
			return
		}

		constructor, ok := tracker.Resolve(providerName)
		if !ok {
			writeAPIError(w, http.StatusBadRequest, fmt.Sprintf("unknown tracker provider %q", providerName))
			return
		}
		tp, err := constructor(trackerCfg)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "tracker initialization error")
			return
		}

		issue, err := tp.FetchIssue(key)
		if err != nil {
			writeAPIError(w, http.StatusBadGateway, "failed to fetch issue")
			return
		}

		writeAPIJSON(w, http.StatusOK, map[string]any{
			"key":         issue.Key,
			"title":       issue.Title,
			"description": issue.Description,
			"priority":    issue.Priority,
			"labels":      issue.Labels,
			"source_url":  issue.SourceURL,
		})
	}
}

// end of dashboard_web.go
