package uspclient

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestReconnectJitter(t *testing.T) {
	for _, name := range []string{"direct", "forward proxy"} {
		t.Run(name, func(t *testing.T) {
			const base = 160 * time.Millisecond
			oldDelay := reconnectRetryDelay.Swap(int64(base))
			t.Cleanup(func() { reconnectRetryDelay.Store(oldDelay) })

			var remainingRefusals atomic.Int32
			attempts := make(chan time.Time, 32)
			warnings := make(chan struct{}, 32)
			backend := newAckDrivenServerWithAdmission(t, func() bool {
				attempts <- time.Now()
				return remainingRefusals.Add(-1) < 0
			})

			options := ClientOptions{
				Identity: Identity{Oid: uuid.NewString(), InstallationKey: "test"},
				DestURL:  backend.url(),
				Hostname: "reconnect-test",
				Platform: "text",
				OnWarning: func(message string) {
					if strings.HasPrefix(message, "Dial attempt ") || strings.HasPrefix(message, "error reconnecting:") {
						warnings <- struct{}{}
					}
				},
			}
			if name == "forward proxy" {
				options.Proxy.URL = newReconnectTestProxy(t, backend.srv.Listener.Addr().String())
			}
			client, err := NewClient(t.Context(), options)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { client.Close() })

			nextAttempt := func() time.Time {
				t.Helper()
				select {
				case at := <-attempts:
					return at
				case <-time.After(800 * time.Millisecond):
					t.Fatal("timed out waiting for a dial")
					return time.Time{}
				}
			}
			receive := func() uint64 {
				t.Helper()
				select {
				case seq := <-backend.received:
					return seq
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for a frame")
					return 0
				}
			}
			checkWait := func(wait, ceiling time.Duration) {
				t.Helper()
				// Allow for socket scheduling overhead when measuring between
				// requests, rather than directly observing the retry timer.
				if wait < ceiling/2-15*time.Millisecond || wait > ceiling+100*time.Millisecond {
					t.Fatalf("retry waited %v, want a jittered wait with ceiling %v", wait, ceiling)
				}
			}
			drop := func(refusals int32) time.Time {
				t.Helper()
				remainingRefusals.Store(refusals)
				droppedAt := time.Now()
				backend.dropConnection()
				first := nextAttempt()
				// The old sender can take up to 500 ms to stop.
				if elapsed := first.Sub(droppedAt); elapsed > 500*time.Millisecond+base/2 {
					t.Fatalf("first reconnect waited %v", elapsed)
				}
				return first
			}

			nextAttempt() // Initial connection.
			if err := client.Ship(textMsg(testMsgPayload), time.Second); err != nil {
				t.Fatal(err)
			}
			seq := receive()

			// Exercise both inner proxy retries and outer cycles past the cap.
			last := drop(9)
			shortest, longest := 3*base, time.Duration(0)
			for i := 0; i < 9; i++ {
				at := nextAttempt()
				wait := at.Sub(last)
				last = at
				if i == 0 {
					checkWait(wait, base)
				} else {
					checkWait(wait, 2*base)
					shortest = min(shortest, wait)
					longest = max(longest, wait)
				}
			}
			if longest-shortest < 20*time.Millisecond {
				t.Fatalf("capped retry waits clustered between %v and %v", shortest, longest)
			}
			if got := receive(); got != seq {
				t.Fatalf("replayed sequence %d, want %d", got, seq)
			}

			first := drop(1)
			checkWait(nextAttempt().Sub(first), base)
			if got := receive(); got != seq {
				t.Fatalf("second replay sequence %d, want %d", got, seq)
			}

			// Observe a failure in the next cycle, then close during backoff.
			for len(warnings) > 0 {
				<-warnings
			}
			drop(100)
			select {
			case <-warnings:
			case <-time.After(time.Second):
				t.Fatal("refusal did not reach the retry path")
			}
			if _, err := client.Close(); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "reconnect loop cancellation", func() bool {
				return atomic.LoadUint32(&client.isReconnecting) == 0
			})
			select {
			case <-attempts:
				t.Fatal("client dialed again after the refusal and close")
			default:
			}
		})
	}
}

// The forward proxy tunnels only to the local test backend.
func newReconnectTestProxy(t *testing.T, backend string) string {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.DialTimeout("tcp", backend, time.Second)
		if err != nil {
			http.Error(w, "backend unavailable", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\nContent-Length: 0\r\n\r\n"); err != nil {
			return
		}
		if err := buffered.Flush(); err != nil {
			return
		}
		go func() {
			_, _ = io.Copy(upstream, buffered)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(conn, upstream)
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL
}
