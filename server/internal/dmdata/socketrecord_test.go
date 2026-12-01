package dmdata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type memoryRecord struct {
	mu sync.Mutex
	id string
}

func (m *memoryRecord) Load() (string, error) { m.mu.Lock(); defer m.mu.Unlock(); return m.id, nil }
func (m *memoryRecord) Save(id string) error  { m.mu.Lock(); defer m.mu.Unlock(); m.id = id; return nil }
func (m *memoryRecord) Clear() error          { m.mu.Lock(); defer m.mu.Unlock(); m.id = ""; return nil }
func (m *memoryRecord) get() string           { m.mu.Lock(); defer m.mu.Unlock(); return m.id }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestFileSocketRecordRoundTrip(t *testing.T) {
	path := FileSocketRecord(filepath.Join(t.TempDir(), "dmdata-socket-id"))
	if id, err := path.Load(); err != nil || id != "" {
		t.Fatal("missing record should load as empty", id, err)
	}
	for _, id := range []string{"7", "12345678901"} {
		if err := path.Save(id); err != nil {
			t.Fatal(err)
		}
		if got, err := path.Load(); err != nil || got != id {
			t.Fatal("round trip", got, err)
		}
	}
	if err := path.Save("../7"); err == nil {
		t.Fatal("invalid id saved")
	}
	if err := path.Clear(); err != nil {
		t.Fatal(err)
	}
	if err := path.Clear(); err != nil {
		t.Fatal("clearing twice", err)
	}
	if id, _ := path.Load(); id != "" {
		t.Fatal("record not cleared", id)
	}
	if err := os.WriteFile(string(path), []byte("not-a-number\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := path.Load(); err == nil {
		t.Fatal("invalid record loaded")
	}
	entries, _ := os.ReadDir(filepath.Dir(string(path)))
	if len(entries) != 1 {
		t.Fatal("temporary files left behind", entries)
	}
}

// A socket left open by a process that died keeps the account's only slot, so
// Socket Start returns 409 until it is closed. The next session closes it first.
func TestRecordedSocketClosedBeforeStart(t *testing.T) {
	var mu sync.Mutex
	open := map[string]bool{"7": true}
	var order []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/socket/"):
			id := strings.TrimPrefix(r.URL.Path, "/socket/")
			mu.Lock()
			order = append(order, "close "+id)
			known := open[id]
			delete(open, id)
			mu.Unlock()
			if !known {
				w.WriteHeader(404)
				return
			}
			w.WriteHeader(204)
		case r.Method == "POST" && r.URL.Path == "/socket":
			mu.Lock()
			order = append(order, "start")
			full := len(open) > 0
			if !full {
				open["8"] = true
			}
			mu.Unlock()
			if full {
				w.WriteHeader(409)
				_, _ = w.Write([]byte(`{"status":"error","error":{"message":"The maximum number of simultaneous connections is full.","code":409}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "websocket": map[string]any{"id": 8, "url": "ws" + strings.TrimPrefix(server.URL, "http") + "/ws?ticket=secret"}})
		case r.URL.Path == "/ws":
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"dmdata.v2"}})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"data","id":"after-crash"}`))
			_, _, _ = conn.Read(r.Context())
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	record := &memoryRecord{id: "7"}
	c, _ := New("test-key", "api_key")
	c.baseURL = server.URL
	c.allowTestEndpoint = true
	c.Record = record
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	recordedDuringSession := ""
	_ = c.session(ctx, func(context.Context, []byte) error {
		recordedDuringSession = record.get()
		cancel()
		return nil
	})
	if recordedDuringSession != "8" {
		t.Fatal("open socket not recorded", recordedDuringSession)
	}
	if record.get() != "" {
		t.Fatal("record not cleared after Socket Close", record.get())
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(order, ",") != "close 7,start,close 8" || len(open) != 0 {
		t.Fatal("stale socket not closed before start", order, open)
	}
}

func TestRecordKeptUntilDMDATAReleasesSocket(t *testing.T) {
	for status, kept := range map[int]bool{204: false, 200: false, 404: false, 400: false, 401: true, 403: true, 429: true, 500: true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "DELETE" || r.URL.Path != "/socket/7" {
				t.Error("unexpected request", r.Method, r.URL.Path)
			}
			w.WriteHeader(status)
		}))
		record := &memoryRecord{id: "7"}
		c, _ := New("test-key", "api_key")
		c.baseURL = server.URL
		c.Record = record
		c.releaseRecorded(context.Background())
		server.Close()
		if (record.get() == "7") != kept {
			t.Fatalf("HTTP %d: record kept=%v, want %v", status, record.get() == "7", kept)
		}
	}
	// With nothing recorded, nothing is sent.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request without a recorded socket", r.Method, r.URL.Path)
	}))
	defer server.Close()
	c, _ := New("test-key", "api_key")
	c.baseURL = server.URL
	c.Record = &memoryRecord{}
	c.releaseRecorded(context.Background())
}

func TestConnectionLimitIsNamed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
	}))
	defer server.Close()
	c, _ := New("test-key", "api_key")
	c.baseURL = server.URL
	if _, err := c.start(context.Background()); !errors.Is(err, ErrConnectionLimit) {
		t.Fatal("409 not reported as the connection limit", err)
	}
}

func TestRunLogsFailedAttemptsAndConnections(t *testing.T) {
	var starts atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			if starts.Add(1) == 1 {
				w.WriteHeader(409)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "websocket": map[string]any{"id": 2, "url": "ws" + strings.TrimPrefix(server.URL, "http") + "/ws?ticket=secret-ticket"}})
		case "DELETE":
			w.WriteHeader(204)
		default:
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"dmdata.v2"}})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"data"}`))
			_, _, _ = conn.Read(r.Context())
		}
	}))
	defer server.Close()
	logs := &syncBuffer{}
	c, _ := New("test-key", "api_key")
	c.baseURL = server.URL
	c.allowTestEndpoint = true
	c.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Run(ctx, func(context.Context, []byte) error { cancel(); return nil })
	out := logs.String()
	for _, want := range []string{`"msg":"DMDATA connection attempt failed"`, "simultaneous connection limit reached (HTTP 409)", `"retry_in"`, `"msg":"DMDATA connected"`, `"socket_id":"2"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("log lacks %s:\n%s", want, out)
		}
	}
	if strings.Contains(out, "secret-ticket") {
		t.Fatal("ticket logged")
	}
}
