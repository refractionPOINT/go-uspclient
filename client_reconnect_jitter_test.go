package uspclient

import (
	"context"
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

// A negative duration marks an actual HTTP dial. Nonnegative durations
// come from the client when it schedules the retry, before the next dial.
const reconnectTestDial = -1 * time.Second

func nextReconnectEvent(t *testing.T, events <-chan time.Duration) time.Duration {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a dial or retry")
		return 0
	}
}

func expectReconnectDial(t *testing.T, events <-chan time.Duration) {
	t.Helper()
	if event := nextReconnectEvent(t, events); event != reconnectTestDial {
		t.Fatalf("expected a dial, got a retry in %v", event)
	}
}

func expectReconnectWait(t *testing.T, events <-chan time.Duration, ceiling time.Duration) time.Duration {
	t.Helper()
	delay := nextReconnectEvent(t, events)
	if delay < ceiling/2 || delay > ceiling {
		t.Fatalf("retry wait %v outside [%v, %v]", delay, ceiling/2, ceiling)
	}
	return delay
}

func reconnectDebugDelay(t *testing.T, message string) (time.Duration, bool) {
	raw, ok := strings.CutPrefix(message, "usp-client retry in ")
	if !ok {
		return 0, false
	}
	delay, err := time.ParseDuration(raw)
	if err != nil {
		t.Errorf("invalid retry debug event: %v", err)
	}
	return delay, true
}

func TestReconnectJitter(t *testing.T) {
	for _, useProxy := range []bool{false, true} {
		name := "direct"
		if useProxy {
			name = "forward proxy"
		}
		t.Run(name, func(t *testing.T) {
			const base = 20 * time.Millisecond
			oldDelay := reconnectRetryDelay.Swap(int64(base))
			t.Cleanup(func() { reconnectRetryDelay.Store(oldDelay) })

			var remainingRefusals atomic.Int32
			var cancelNextWait atomic.Bool
			events := make(chan time.Duration, 32)
			releaseWait, release := context.WithCancel(t.Context())
			defer release()
			backend := newAckDrivenServerWithAdmission(t, func() bool {
				admitted := remainingRefusals.Add(-1) < 0
				events <- reconnectTestDial
				return admitted
			})
			options := ClientOptions{
				Identity: Identity{Oid: uuid.NewString(), InstallationKey: "test"},
				DestURL:  backend.url(),
				Hostname: "reconnect-test",
				Platform: "text",
				DebugLog: func(message string) {
					if delay, ok := reconnectDebugDelay(t, message); ok {
						events <- delay
						if cancelNextWait.Load() {
							<-releaseWait.Done()
						}
					}
				},
			}
			if useProxy {
				options.Proxy.URL = newReconnectTestProxy(t, backend.srv.Listener.Addr().String())
			}
			client, err := NewClient(t.Context(), options)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { client.Close() })

			nextFrame := func() uint64 {
				t.Helper()
				select {
				case seq := <-backend.received:
					return seq
				case <-time.After(10 * time.Second):
					t.Fatal("timed out waiting for a frame")
					return 0
				}
			}
			drop := func(refusals int32) {
				t.Helper()
				remainingRefusals.Store(refusals)
				backend.dropConnection()
				expectReconnectDial(t, events)
			}

			expectReconnectDial(t, events) // Initial connection.
			if err := client.Ship(textMsg(testMsgPayload), time.Second); err != nil {
				t.Fatal(err)
			}
			seq := nextFrame()

			// Cross from inner proxy retries into outer cycles past the cap.
			drop(9)
			delays := make(map[time.Duration]bool)
			for i := 0; i < 9; i++ {
				ceiling := 2 * base
				if i == 0 {
					ceiling = base
				}
				delay := expectReconnectWait(t, events, ceiling)
				expectReconnectDial(t, events)
				if i > 0 {
					delays[delay] = true
				}
			}
			if len(delays) < 2 {
				t.Fatalf("all capped retry waits were the same: %v", delays)
			}
			if got := nextFrame(); got != seq {
				t.Fatalf("replayed sequence %d, want %d", got, seq)
			}

			drop(1)
			expectReconnectWait(t, events, base)
			expectReconnectDial(t, events)
			if got := nextFrame(); got != seq {
				t.Fatalf("replayed sequence %d, want %d", got, seq)
			}

			// Hold the retry after timer setup until Close has cancelled it.
			const longWait = time.Hour
			reconnectRetryDelay.Store(int64(longWait))
			cancelNextWait.Store(true)
			drop(100)
			expectReconnectWait(t, events, longWait)
			closed := make(chan error, 1)
			go func() {
				_, err := client.Close()
				closed <- err
			}()
			select {
			case <-client.closeCtx.Done():
				release()
			case <-time.After(10 * time.Second):
				t.Fatal("Close did not cancel the reconnect")
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Close did not return")
			}
			waitFor(t, "reconnect loop cancellation", func() bool {
				return atomic.LoadUint32(&client.isReconnecting) == 0
			})
			select {
			case event := <-events:
				t.Fatalf("unexpected event after close: %v", event)
			default:
			}
		})
	}
}

func TestInitialProxyDialJitter(t *testing.T) {
	events := make(chan time.Duration, 8)
	backend := newAckDrivenServerWithAdmission(t, func() bool {
		events <- reconnectTestDial
		return false
	})
	client, err := NewClient(t.Context(), ClientOptions{
		Identity: Identity{Oid: uuid.NewString(), InstallationKey: "test"},
		DestURL:  backend.url(),
		Hostname: "initial-proxy-test",
		Platform: "text",
		Proxy:    ProxyOptions{URL: newReconnectTestProxy(t, backend.srv.Listener.Addr().String())},
		DebugLog: func(message string) {
			if delay, ok := reconnectDebugDelay(t, message); ok {
				events <- delay
			}
		},
	})
	if err == nil {
		client.Close()
		t.Fatal("NewClient succeeded despite persistent refusals")
	}
	expectReconnectDial(t, events)
	first := expectReconnectWait(t, events, time.Second)
	expectReconnectDial(t, events)
	second := expectReconnectWait(t, events, 2*time.Second)
	expectReconnectDial(t, events)
	if first+second >= 3*time.Second {
		t.Fatalf("initial proxy waits hit the fixed delay of %v", first+second)
	}
	select {
	case event := <-events:
		t.Fatalf("unexpected event after three failed dials: %v", event)
	default:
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
