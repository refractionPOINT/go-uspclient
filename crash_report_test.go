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
	"unicode/utf8"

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
	if cb := r.release(true); cb != nil {
		t.Fatal("a report without a callback returned one")
	}
	if _, ok := r.claim(); ok {
		t.Fatal("a delivered report must not be claimable")
	}
}

// A report is cut between two characters, never inside one.
func TestNewCrashReportCutsOnRuneBoundary(t *testing.T) {
	for _, r := range []string{"é", "€", "😀"} {
		for lead := 0; lead < len(r); lead++ {
			// The character straddles the limit unless lead is 0, where
			// it ends exactly on it.
			prefix := strings.Repeat("x", protocol.MaxCrashReportSize-len(r)+lead)
			text, _ := NewCrashReport(prefix+r+"tail", nil).claim()
			want := prefix
			if lead == 0 {
				want += r
			}
			if !utf8.ValidString(text) || text != want {
				t.Fatalf("%q at +%d: %d bytes kept, valid=%v, want %d", r, lead, len(text), utf8.ValidString(text), len(want))
			}
		}
	}
}

// A claim that ends without a delivery hands the report back, callback
// included, and only the delivery returns the callback, once.
func TestCrashReportReleaseUndelivered(t *testing.T) {
	calls := 0
	r := NewCrashReport("panic: boom", func() { calls++ })
	if _, ok := r.claim(); !ok {
		t.Fatal("a new report must be claimable")
	}
	if cb := r.release(false); cb != nil {
		t.Fatal("an undelivered report returned its callback")
	}
	text, ok := r.claim()
	if !ok || text != "panic: boom" {
		t.Fatalf("claim() after an undelivered release = %q, %v", text, ok)
	}
	cb := r.release(true)
	if cb == nil {
		t.Fatal("a delivered report returned no callback")
	}
	cb()
	if calls != 1 {
		t.Fatalf("callback ran %d times, want 1", calls)
	}
	if _, ok := r.claim(); ok {
		t.Fatal("a delivered report must not be claimable")
	}
}

// Two clients connecting at the same time: both headers are in the cloud's
// hands before either connection is accepted, and only one has the report.
func TestCrashReportConcurrentClients(t *testing.T) {
	headers := make(chan string, 2)
	accept := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		hdr := protocol.ConnectionHeader{}
		if err := conn.ReadJSON(&hdr); err != nil {
			return
		}
		headers <- hdr.CrashReport
		<-accept
		if err := conn.WriteJSON(protocol.ControlMessage{Verb: protocol.ControlMessageREADY}); err != nil {
			return
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	var isAccepting sync.Once
	t.Cleanup(func() { isAccepting.Do(func() { close(accept) }) })

	var delivered atomic.Int32
	report := NewCrashReport("panic: boom", func() { delivered.Add(1) })
	opts := (&crashReportServer{Server: srv}).options(report)

	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			c, err := NewClient(context.Background(), opts)
			if err == nil {
				t.Cleanup(func() { c.Close() })
			}
			errs <- err
		}()
	}

	withReport := 0
	for i := 0; i < 2; i++ {
		select {
		case h := <-headers:
			if h != "" {
				withReport++
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the two clients did not both send their header")
		}
	}
	if withReport != 1 {
		t.Fatalf("%d of 2 concurrent headers carried the report, want 1", withReport)
	}
	if n := delivered.Load(); n != 0 {
		t.Fatalf("onDelivered called %d times before any connection was accepted", n)
	}

	isAccepting.Do(func() { close(accept) })
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("NewClient(): %v", err)
		}
	}
	if n := delivered.Load(); n != 1 {
		t.Fatalf("onDelivered called %d times, want 1", n)
	}
}

// The delivery callback is the application's: it runs with the client's
// connection lock released, so it can use the client.
func TestCrashReportCallbackRunsUnlocked(t *testing.T) {
	srv := newCrashReportServer(t)
	var c *Client
	isUnlocked := make(chan bool, 1)
	clientReady := make(chan struct{})
	report := NewCrashReport("panic: boom", func() {
		<-clientReady
		isUnlocked <- c.connMutex.TryLock()
	})
	// The callback runs inside NewClient(), so the client it inspects is
	// the one a concurrent goroutine is still building: use connect()
	// directly on a client we already hold.
	var err error
	c, err = NewClient(context.Background(), srv.options(nil))
	if err != nil {
		t.Fatalf("NewClient(): %v", err)
	}
	t.Cleanup(func() { c.Close() })
	close(clientReady)
	c.options.CrashReport = report
	c.Reconnect()
	select {
	case ok := <-isUnlocked:
		if !ok {
			t.Fatal("onDelivered ran while the client held its connection lock")
		}
		c.connMutex.Unlock()
	case <-time.After(10 * time.Second):
		t.Fatal("the reconnect did not deliver the report")
	}
}
