package dmdata

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

type Stats struct {
	Connected   bool      `json:"connected"`
	LastFrameAt time.Time `json:"last_frame_at"`
	LastDataAt  time.Time `json:"last_data_at"`
	Reconnects  uint64    `json:"reconnects"`
	// Sessions counts WebSocket connections established by this process.
	Sessions  uint64 `json:"sessions"`
	Rejected  uint64 `json:"rejected"`
	LastError string `json:"last_error,omitempty"`
}
type Client struct {
	parameterMu          sync.Mutex
	parameterCatalog     *StationCatalog
	parameterNextAttempt time.Time
	token, authMode      string
	subscription         socketRequest
	http                 *http.Client
	baseURL              string
	allowTestEndpoint    bool
	mu                   sync.Mutex
	stats                Stats
	// boot distinguishes connection generations across process restarts.
	boot string
	// Logger receives connections and failed attempts. Nil discards them.
	Logger *slog.Logger
	// Record keeps the open socket's ID across process restarts, so a socket
	// left open by a process that died with its host is closed on the next
	// start. Nil disables it.
	Record SocketRecord
}

// ErrConnectionLimit reports Socket Start HTTP 409: every simultaneous
// connection the account allows is taken. A socket whose client vanished
// without Socket Close keeps its slot until DMDATA's ping timeout.
var ErrConnectionLimit = errors.New("DMDATA socket start refused: simultaneous connection limit reached (HTTP 409)")

type socketRequest struct {
	Classifications []string `json:"classifications"`
	Types           []string `json:"types,omitempty"`
	Test            string   `json:"test"`
	AppName         string   `json:"appName"`
	FormatMode      string   `json:"formatMode,omitempty"`
	Formats         []string `json:"formats,omitempty"`
}

func New(token, authMode string) (*Client, error) {
	return NewWithClassifications(token, authMode, nil)
}
func NewWithClassifications(token, authMode string, classifications []string) (*Client, error) {
	return NewWithFormat(token, authMode, classifications, "raw")
}

// NewWithFormat selects raw reception or the exact previous JSON subscription.
// Socket Start formatMode and formats are mutually exclusive.
func NewWithFormat(token, authMode string, classifications []string, mode string) (*Client, error) {
	if mode == "" {
		mode = "raw"
	}
	if mode != "raw" && mode != "json" {
		return nil, errors.New("DMDATA_FORMAT_MODE must be raw or json")
	}
	if classifications == nil {
		classifications = []string{"eew.forecast", "eew.warning", "telegram.earthquake"}
	}
	request := socketRequest{Test: "no", AppName: "Quick Relay"}
	if mode == "raw" {
		request.FormatMode = "raw"
	} else {
		// Retain both non-XML document types on rollback, using the previous request.
		request.Formats = []string{"json", "a/n", "binary"}
	}
	supported := map[string]bool{"eew.forecast": true, "eew.warning": true, "telegram.earthquake": true}
	seen := make(map[string]bool)
	for _, value := range classifications {
		name := strings.TrimSpace(value)
		_, ok := supported[name]
		if !ok || seen[name] {
			return nil, errors.New("DMDATA_CLASSIFICATIONS contains an unsupported or duplicate classification")
		}
		seen[name] = true
		request.Classifications = append(request.Classifications, name)
	}
	if len(request.Classifications) == 0 {
		return nil, errors.New("DMDATA_CLASSIFICATIONS must not be empty")
	}

	if token == "" {
		return nil, errors.New("DMDATA_TOKEN is required")
	}
	if authMode != "api_key" && authMode != "oauth" {
		return nil, errors.New("DMDATA_AUTH_MODE must be api_key or oauth")
	}
	return &Client{token: token, authMode: authMode, subscription: request, baseURL: "https://api.dmdata.jp/v2", boot: uuid.NewString(), http: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (c *Client) Snapshot() Stats { c.mu.Lock(); defer c.mu.Unlock(); return c.stats }

// Generation names the current upstream connection: frames from different
// generations may have a reception gap between them. Handlers run inside the
// session that delivered the frame, so a handler reads its own generation.
func (c *Client) Generation() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("%s:%d", c.boot, c.stats.Sessions)
}
func (c *Client) Rejected() { c.mu.Lock(); c.stats.Rejected++; c.mu.Unlock() }
func (c *Client) authorize(req *http.Request) {
	if c.authMode == "api_key" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.token+":")))
	} else {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}

type ticket struct {
	Status    string `json:"status"`
	WebSocket struct {
		ID  json.RawMessage `json:"id"`
		URL string          `json:"url"`
	} `json:"websocket"`
}

func (c *Client) start(ctx context.Context) (ticket, error) {
	var t ticket
	body, _ := json.Marshal(c.subscription)
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/socket", bytes.NewReader(body))
	if err != nil {
		return t, errors.New("invalid socket start URL")
	}
	c.authorize(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return t, errors.New("DMDATA socket start transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return t, ErrConnectionLimit
	}
	if resp.StatusCode != 200 {
		return t, fmt.Errorf("DMDATA socket start HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(b) > 65536 {
		return t, errors.New("invalid socket start response")
	}
	if err = json.Unmarshal(b, &t); err != nil || t.Status != "ok" {
		return t, errors.New("DMDATA socket start failed")
	}
	u, err := url.Parse(t.WebSocket.URL)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return t, errors.New("invalid WebSocket URL")
	}
	if !c.allowTestEndpoint && (u.Scheme != "wss" || !strings.HasSuffix(u.Hostname(), ".api.dmdata.jp") || (u.Port() != "" && u.Port() != "443")) {
		return t, errors.New("untrusted DMDATA WebSocket endpoint")
	}
	if _, err = socketID(t); err != nil {
		return t, err
	}
	return t, nil
}
func socketID(t ticket) (string, error) {
	raw := strings.Trim(string(t.WebSocket.ID), "\"")
	if _, err := strconv.ParseUint(raw, 10, 64); err != nil {
		return "", errors.New("invalid DMDATA socket id")
	}
	return raw, nil
}

// closeSocket sends Socket Close for id. It reports whether DMDATA no longer
// holds that socket: closed now, or unknown to it (404, 400). Any other answer
// leaves the socket possibly open.
func (c *Client) closeSocket(ctx context.Context, id string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, "DELETE", c.baseURL+"/socket/"+id, nil)
	if err != nil {
		return false, errors.New("invalid socket close URL")
	}
	c.authorize(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, errors.New("DMDATA socket close transport failed")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	switch {
	case resp.StatusCode/100 == 2, resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusBadRequest:
		return true, nil
	default:
		return false, fmt.Errorf("DMDATA socket close HTTP %d", resp.StatusCode)
	}
}

// release closes this session's socket when the session ends. It runs after
// the session's context is done, so it has its own deadline.
func (c *Client) release(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	closed, err := c.closeSocket(ctx, id)
	if !closed {
		c.logger().Warn("DMDATA socket close failed", "socket_id", id, "recorded", c.Record != nil, "error", err.Error())
		return
	}
	c.forget()
}

// releaseRecorded closes a socket that an earlier session recorded and never
// closed, typically in a process killed with its host. DMDATA keeps such a
// socket open until its ping timeout, refusing Socket Start with 409 meanwhile.
func (c *Client) releaseRecorded(ctx context.Context) {
	if c.Record == nil {
		return
	}
	id, err := c.Record.Load()
	if err != nil {
		c.logger().Warn("DMDATA socket record unreadable; discarding it", "error", err.Error())
		c.forget()
		return
	}
	if id == "" {
		return
	}
	closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	closed, err := c.closeSocket(closeCtx, id)
	if !closed {
		c.logger().Warn("DMDATA socket left open by an earlier session could not be closed", "socket_id", id, "error", err.Error())
		return
	}
	c.forget()
	c.logger().Info("DMDATA socket left open by an earlier session closed", "socket_id", id)
}

func (c *Client) remember(id string) {
	if c.Record == nil {
		return
	}
	if err := c.Record.Save(id); err != nil {
		c.logger().Warn("DMDATA socket not recorded; after a crash it holds a connection until DMDATA's ping timeout", "socket_id", id, "error", err.Error())
	}
}

func (c *Client) forget() {
	if c.Record == nil {
		return
	}
	if err := c.Record.Clear(); err != nil {
		c.logger().Warn("DMDATA socket record not cleared", "error", err.Error())
	}
}

func (c *Client) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.New(slog.DiscardHandler)
}

func (c *Client) session(parent context.Context, handle func(context.Context, []byte) error) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	c.releaseRecorded(ctx)
	t, err := c.start(ctx)
	if err != nil {
		return err
	}
	id, _ := socketID(t) // start validated it.
	c.remember(id)
	defer c.release(id)
	conn, _, err := websocket.Dial(ctx, t.WebSocket.URL, &websocket.DialOptions{Subprotocols: []string{"dmdata.v2"}, HTTPClient: c.http})
	if err != nil {
		return errors.New("DMDATA WebSocket connection failed")
	} // ticket is secret.
	defer conn.CloseNow()
	if conn.Subprotocol() != "dmdata.v2" {
		return errors.New("DMDATA subprotocol mismatch")
	}
	conn.SetReadLimit(MaxMessageBytes)
	c.mu.Lock()
	c.stats.Connected = true
	c.stats.Sessions++
	c.stats.LastError = ""
	c.stats.LastFrameAt = time.Now()
	generation := fmt.Sprintf("%s:%d", c.boot, c.stats.Sessions)
	c.mu.Unlock()
	c.logger().Info("DMDATA connected", "socket_id", id, "generation", generation)
	defer func() { c.mu.Lock(); c.stats.Connected = false; c.mu.Unlock() }()
	frames := make(chan []byte, 256)
	errs := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := c.read(ctx, conn, frames)
		errs <- err
	}()
	defer func() { cancel(); conn.CloseNow(); <-done }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case readErr := <-errs:
			// The reader has stopped. Persist frames already received before reconnecting.
			for {
				select {
				case frame := <-frames:
					if err := handle(ctx, frame); err != nil {
						return err
					}
					c.mu.Lock()
					c.stats.LastDataAt = time.Now()
					c.mu.Unlock()
				default:
					return readErr
				}
			}
		case frame := <-frames:
			if err := handle(ctx, frame); err != nil {
				return err
			}
			c.mu.Lock()
			c.stats.LastDataAt = time.Now()
			c.mu.Unlock()
		}
	}
}
func (c *Client) read(ctx context.Context, conn *websocket.Conn, frames chan<- []byte) error {
	for {
		readCtx, cancel := context.WithTimeout(ctx, 100*time.Second)
		_, data, err := conn.Read(readCtx)
		cancel()
		if err != nil {
			return errors.New("DMDATA WebSocket disconnected or heartbeat timed out")
		}
		c.mu.Lock()
		c.stats.LastFrameAt = time.Now()
		c.mu.Unlock()
		var msg struct {
			Type   string          `json:"type"`
			PingID json.RawMessage `json:"pingId"`
			Close  bool            `json:"close"`
		}
		if err = json.Unmarshal(data, &msg); err != nil {
			select {
			case frames <- data:
			case <-ctx.Done():
				return ctx.Err()
			default:
				return errors.New("DMDATA ingestion queue overflow; reception gap")
			}
			return errors.New("invalid DMDATA frame")
		}
		switch msg.Type {
		case "ping":
			if len(msg.PingID) > 1024 {
				return errors.New("invalid ping id")
			}
			pong := map[string]any{"type": "pong"}
			if len(msg.PingID) > 0 {
				pong["pingId"] = msg.PingID
			}
			out, _ := json.Marshal(pong)
			writeCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			err = conn.Write(writeCtx, websocket.MessageText, out)
			stop()
			if err != nil {
				return errors.New("DMDATA pong failed")
			}
		case "data":
			select {
			case frames <- data:
			case <-ctx.Done():
				return ctx.Err()
			default:
				return errors.New("DMDATA ingestion queue overflow; reception gap")
			}
		case "error":
			return errors.New("DMDATA server reported an error")
		case "start", "pong":
		default:
			c.Rejected()
		}
	}
}

// Run always obtains a fresh ticket. It does not claim to backfill a disconnected interval.
func (c *Client) Run(ctx context.Context, handle func(context.Context, []byte) error) {
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		before := c.Snapshot().Sessions
		err := c.session(ctx, handle)
		if ctx.Err() != nil {
			return
		}
		reason := "session ended"
		if err != nil {
			reason = err.Error()
		}
		c.mu.Lock()
		c.stats.Reconnects++
		c.stats.LastError = reason
		connected := c.stats.Sessions != before
		c.mu.Unlock()
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		wait := delay + time.Duration(rand.Int64N(int64(delay/2)+1))
		if connected {
			c.logger().Warn("DMDATA disconnected; reconnecting", "error", reason, "retry_in", wait.Round(time.Millisecond).String())
		} else {
			c.logger().Warn("DMDATA connection attempt failed", "error", reason, "retry_in", wait.Round(time.Millisecond).String())
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, 60*time.Second)
	}
}
