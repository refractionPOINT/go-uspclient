package uspclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/refractionPOINT/go-uspclient/protocol"
)

// crashReportServer records the crash report of every connection header it
// receives. The first `refuse` connections are answered with an ERROR instead
// of READY, like a cloud that does not accept the client.
type crashReportServer struct {
	*httptest.Server
	mu      sync.Mutex
	reports []string
	refuse  atomic.Int32
}

func newCrashReportServer(t *testing.T) *crashReportServer {
	s := &crashReportServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		hdr := protocol.ConnectionHeader{}
		if err := conn.ReadJSON(&hdr); err != nil {
			return
		}
		s.mu.Lock()
		s.reports = append(s.reports, hdr.CrashReport)
		s.mu.Unlock()
		if s.refuse.Add(-1) >= 0 {
			conn.WriteJSON(protocol.ControlMessage{Verb: protocol.ControlMessageERROR, Error: "refused"})
			return
		}
		if err := conn.WriteJSON(protocol.ControlMessage{Verb: protocol.ControlMessageREADY}); err != nil {
			return
		}
		for {
			conn.SetReadDeadline(time.Now().Add(time.Minute))
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *crashReportServer) options(report *CrashReport) ClientOptions {
	return ClientOptions{
		Identity:     Identity{Oid: uuid.NewString(), InstallationKey: "iid"},
		DestURL:      "ws" + strings.TrimPrefix(s.URL, "http") + "/usp",
		Hostname:     "host",
		Platform:     "text",
		Architecture: "usp_adapter",
		CrashReport:  report,
	}
}

func (s *crashReportServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reports...)
}

// Two clients of one process share a report: exactly one connection carries
// it, and the stored copy is released once.
func TestCrashReportDeliveredOnce(t *testing.T) {
	srv := newCrashReportServer(t)
	var delivered atomic.Int32
	report := NewCrashReport("panic: boom\n\ngoroutine 1 [running]:\n", func() { delivered.Add(1) })

	for i := 0; i < 2; i++ {
		c, err := NewClient(context.Background(), srv.options(report))
		if err != nil {
			t.Fatalf("NewClient(): %v", err)
		}
		t.Cleanup(func() { c.Close() })
	}

	seen := srv.seen()
	if len(seen) != 2 || seen[0] != "panic: boom\n\ngoroutine 1 [running]:\n" || seen[1] != "" {
		t.Fatalf("unexpected crash reports in headers: %q", seen)
	}
	if n := delivered.Load(); n != 1 {
		t.Fatalf("onDelivered called %d times, want 1", n)
	}
}

// A connection the cloud refuses does not consume the report: the next
// accepted connection carries it again.
func TestCrashReportKeptUntilAccepted(t *testing.T) {
	srv := newCrashReportServer(t)
	srv.refuse.Store(1)
	var delivered atomic.Int32
	report := NewCrashReport("panic: boom", func() { delivered.Add(1) })

	if c, err := NewClient(context.Background(), srv.options(report)); err == nil {
		c.Close()
		t.Fatal("NewClient() succeeded against a refusing server")
	}
	if n := delivered.Load(); n != 0 {
		t.Fatalf("onDelivered called %d times after a refused connection, want 0", n)
	}

	c, err := NewClient(context.Background(), srv.options(report))
	if err != nil {
		t.Fatalf("NewClient(): %v", err)
	}
	t.Cleanup(func() { c.Close() })

	if seen := srv.seen(); len(seen) != 2 || seen[0] != "panic: boom" || seen[1] != "panic: boom" {
		t.Fatalf("unexpected crash reports in headers: %q", seen)
	}
	if n := delivered.Load(); n != 1 {
		t.Fatalf("onDelivered called %d times, want 1", n)
	}
}

func TestNewCrashReportBounds(t *testing.T) {
	if r := NewCrashReport("", nil); r != nil {
		t.Fatal("an empty report must yield nil")
	}
	// A nil report is what ClientOptions holds when there was no crash.
	if _, ok := (*CrashReport)(nil).claim(); ok {
		t.Fatal("a nil report must not be claimable")
	}
	r := NewCrashReport(strings.Repeat("x", protocol.MaxCrashReportSize+10), nil)
	text, ok := r.claim()
	if !ok || len(text) != protocol.MaxCrashReportSize {
		t.Fatalf("claim() = %d bytes, %v; want %d, true", len(text), ok, protocol.MaxCrashReportSize)
	}
	if _, ok := r.claim(); ok {
		t.Fatal("a claimed report must not be claimable again")
	}
	r.release(true)
	if _, ok := r.claim(); ok {
		t.Fatal("a delivered report must not be claimable")
	}
}
