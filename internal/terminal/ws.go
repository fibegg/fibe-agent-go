package terminal

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"math"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/security"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	// DefaultFlushInterval matches attach-websocket-server.ts 16ms output batching window.
	DefaultFlushInterval = 16 * time.Millisecond

	// maxBufferedBeforeImmediateFlush flushes large bursts early so RAM stays bounded.
	maxBufferedBeforeImmediateFlush = 64 * 1024
	// maxReusableBufferCap shrinks the reusable output buffer back down after spikes.
	maxReusableBufferCap = 128 * 1024
	// wsWriteTimeout prevents a stalled client from pinning a PTY writer goroutine forever.
	wsWriteTimeout = 10 * time.Second
	// wsReadLimitBytes bounds one input frame; a pasted script or log arrives whole.
	wsReadLimitBytes = 8 * 1024 * 1024
)

type resizeMessage struct {
	Type string   `json:"type"`
	Cols *float64 `json:"cols"`
	Rows *float64 `json:"rows"`
}

// ParseResizeMessage checks whether frame is a JSON resize control message
// `{"type":"resize","cols":N,"rows":M}` with finite numeric cols and rows.
func ParseResizeMessage(frame []byte) (cols, rows int, ok bool) {
	if len(frame) == 0 || frame[0] != '{' {
		return 0, 0, false
	}
	var msg resizeMessage
	if err := json.Unmarshal(frame, &msg); err != nil {
		return 0, 0, false
	}
	if msg.Type != "resize" || msg.Cols == nil || msg.Rows == nil {
		return 0, 0, false
	}
	c, r := *msg.Cols, *msg.Rows
	if math.IsNaN(c) || math.IsInf(c, 0) || math.IsNaN(r) || math.IsInf(r, 0) {
		return 0, 0, false
	}
	return int(c), int(r), true
}

// ServeHTTP handles WebSocket upgrades for /ws-terminal.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.HandleWebSocket(w, r)
}

// HandleWebSocket upgrades /ws-terminal, checks ?token= auth (closing with 4001 on mismatch),
// spawns a PTY in playgroundsDir, batches PTY output in 16ms UTF-8-safe text frames,
// handles text input + JSON resize control frames, and cleans up the PTY on disconnect or exit.
func (m *Manager) HandleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: security.WebSocketOrigins(),
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(wsReadLimitBytes)

	if !m.verifyWSAuth(r) {
		logger.LogWs(logger.WsLogParams{
			Event:     "disconnect",
			CloseCode: types.WSCloseUnauthorized,
			Error:     "Unauthorized",
		})
		_ = conn.Close(websocket.StatusCode(types.WSCloseUnauthorized), "Unauthorized")
		return
	}

	sessionID := uuid.NewString()
	var cwd string
	if m.opts.GetPlaygroundsDir != nil {
		cwd = m.opts.GetPlaygroundsDir()
	}

	sess, err := m.Create(sessionID, DefaultCols, DefaultRows, cwd)
	if err != nil {
		errFrame := "\r\n\x1b[31mFailed to start terminal: " + err.Error() + "\x1b[0m\r\n"
		writeCtx, cancel := context.WithTimeout(context.Background(), wsWriteTimeout)
		_ = conn.Write(writeCtx, websocket.MessageText, []byte(errFrame))
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return
	}

	// Ensure PTY session is always cleaned up when HandleWebSocket returns.
	defer m.Kill(sessionID)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Reusable byte accumulator guarded by bufMu for zero-churn 16ms batching.
	var (
		bufMu       sync.Mutex
		pendingBuf  = make([]byte, 0, 4096)
		notifyCh    = make(chan struct{}, 1)
		spaceCh     = make(chan struct{}, 1)
		ptyReadDone = make(chan struct{})
	)

	var wg sync.WaitGroup

	// Goroutine 1: Read from PTY master FD into reusable 4 KiB buffer.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(ptyReadDone)
		readBuf := make([]byte, 4096)
		for {
			// A stalled peer applies backpressure to the shell after one
			// bounded pending frame. Cancellation must also wake the reader.
			bufMu.Lock()
			space := maxBufferedBeforeImmediateFlush - len(pendingBuf)
			bufMu.Unlock()
			if space == 0 {
				select {
				case <-ctx.Done():
					return
				case <-spaceCh:
					continue
				}
			}
			n, readErr := sess.Read(readBuf[:min(space, len(readBuf))])
			if n > 0 {
				bufMu.Lock()
				pendingBuf = append(pendingBuf, readBuf[:n]...)
				bufMu.Unlock()
				select {
				case notifyCh <- struct{}{}:
				default:
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	// Goroutine 2: Single WebSocket writer performing 16ms leading-timer UTF-8-safe batching.
	wg.Add(1)
	go func() {
		defer wg.Done()

		flushInterval := m.opts.FlushInterval
		if flushInterval <= 0 {
			flushInterval = DefaultFlushInterval
		}

		// Reusable scratch buffer so flush copies out under lock without holding lock across I/O.
		scratch := make([]byte, 0, 4096)
		var timer *time.Timer
		var timerC <-chan time.Time

		stopTimer := func() {
			if timer != nil {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timerC = nil
			}
		}
		defer stopTimer()

		flush := func(eof bool) bool {
			bufMu.Lock()
			if len(pendingBuf) == 0 {
				bufMu.Unlock()
				return true
			}
			// Move bytes to scratch and retain any incomplete trailing UTF-8 bytes in pendingBuf.
			chunk, carry := SplitValidUTF8(pendingBuf, eof)
			scratch = append(scratch[:0], chunk...)
			if len(carry) > 0 {
				copy(pendingBuf, carry)
				pendingBuf = pendingBuf[:len(carry)]
			} else {
				if cap(pendingBuf) > maxReusableBufferCap {
					pendingBuf = make([]byte, 0, 4096)
				} else {
					pendingBuf = pendingBuf[:0]
				}
			}
			bufMu.Unlock()

			select {
			case spaceCh <- struct{}{}:
			default:
			}

			// Replacing invalid bytes can increase the output size.
			for len(scratch) > 0 {
				n := min(len(scratch), maxBufferedBeforeImmediateFlush)
				for n < len(scratch) && !utf8.RuneStart(scratch[n]) {
					n--
				}
				writeCtx, wCancel := context.WithTimeout(ctx, wsWriteTimeout)
				writeErr := conn.Write(writeCtx, websocket.MessageText, scratch[:n])
				wCancel()
				if writeErr != nil {
					return false
				}
				if n == len(scratch) {
					break
				}
				scratch = scratch[n:]
			}
			if cap(scratch) > maxReusableBufferCap {
				scratch = make([]byte, 0, 4096)
			}
			return true
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-ptyReadDone:
				stopTimer()
				_ = flush(true)
				_ = conn.Close(websocket.StatusNormalClosure, "")
				cancel()
				return
			case <-notifyCh:
				bufMu.Lock()
				bufLen := len(pendingBuf)
				bufMu.Unlock()

				if bufLen >= maxBufferedBeforeImmediateFlush {
					stopTimer()
					if !flush(false) {
						cancel()
						return
					}
					continue
				}
				if timerC == nil {
					if timer == nil {
						timer = time.NewTimer(flushInterval)
					} else {
						timer.Reset(flushInterval)
					}
					timerC = timer.C
				}
			case <-timerC:
				timerC = nil
				if !flush(false) {
					cancel()
					return
				}
			}
		}
	}()

	// Main goroutine: Read WS frames -> resize control or PTY stdin.
	for {
		frameType, data, readErr := conn.Read(ctx)
		if readErr != nil {
			cancel()
			break
		}
		// Binary frames are always literal PTY input, including a paste
		// that happens to contain a valid JSON resize command.
		if frameType == websocket.MessageText {
			if cols, rows, ok := ParseResizeMessage(data); ok {
				m.Resize(sessionID, cols, rows)
				continue
			}
		}
		_ = m.Write(sessionID, data)
	}

	// Kill PTY immediately so PTY read goroutine unblocks and exits promptly.
	m.Kill(sessionID)
	wg.Wait()
	_ = conn.CloseNow()
}

func (m *Manager) verifyWSAuth(r *http.Request) bool {
	if m.opts.GetAgentPassword == nil {
		return true
	}
	required := m.opts.GetAgentPassword()
	if required == "" {
		return true
	}
	token := ""
	if r != nil && r.URL != nil {
		token = r.URL.Query().Get("token")
	}
	if len(token) != len(required) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(required)) == 1
}
