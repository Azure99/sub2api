//go:build unit

package tlsfingerprint

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProxyDialersRespectContextCancellation(t *testing.T) {
	for _, scheme := range []string{"http", "socks5"} {
		for _, profile := range []*Profile{nil, Codex0170} {
			profileName := "default"
			if profile != nil {
				profileName = profile.Name
			}
			t.Run(scheme+"/"+profileName, func(t *testing.T) {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				defer listener.Close()
				accepted := make(chan net.Conn, 1)
				ready := make(chan error, 1)
				closed := make(chan error, 1)
				go func() {
					conn, err := listener.Accept()
					if err != nil {
						ready <- err
						return
					}
					accepted <- conn
					defer conn.Close()
					reader := bufio.NewReader(conn)
					if scheme == "http" {
						_, err = http.ReadRequest(reader)
					} else {
						greeting := make([]byte, 2)
						_, err = io.ReadFull(reader, greeting)
						if err == nil {
							_, err = io.CopyN(io.Discard, reader, int64(greeting[1]))
						}
					}
					ready <- err
					if err == nil {
						_, err = io.Copy(io.Discard, reader)
					}
					closed <- err
				}()
				t.Cleanup(func() {
					select {
					case conn := <-accepted:
						_ = conn.Close()
					default:
					}
				})
				proxyURL := &url.URL{Scheme: scheme, Host: listener.Addr().String()}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					var conn net.Conn
					var dialErr error
					if scheme == "http" {
						conn, dialErr = NewHTTPProxyDialer(profile, proxyURL).DialTLSContext(ctx, "tcp", "target.test:443")
					} else {
						conn, dialErr = NewSOCKS5ProxyDialer(profile, proxyURL).DialTLSContext(ctx, "tcp", "target.test:443")
					}
					if conn != nil {
						_ = conn.Close()
					}
					done <- dialErr
				}()
				select {
				case err := <-ready:
					require.NoError(t, err)
				case <-time.After(time.Second):
					t.Fatal("proxy did not receive its handshake")
				}
				cancel()
				select {
				case err := <-done:
					require.ErrorIs(t, err, context.Canceled)
				case <-time.After(time.Second):
					t.Fatal("proxy handshake did not return after its dial context was canceled")
				}
				select {
				case err := <-closed:
					require.NoError(t, err)
				case <-time.After(time.Second):
					t.Fatal("proxy connection remained open after cancellation")
				}
			})
		}
	}
}

type proxyWriteNotificationConn struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

func (c *proxyWriteNotificationConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Write(p)
}

func TestHTTPProxyTunnelCancellationInterruptsBlockedWrite(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	conn := &proxyWriteNotificationConn{Conn: client, started: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: "target.test:443"}, Host: "target.test:443"}
	done := make(chan error, 1)
	go func() { done <- establishHTTPProxyTunnel(ctx, conn, req, 0) }()
	select {
	case <-conn.started:
	case <-time.After(time.Second):
		t.Fatal("CONNECT did not start writing")
	}
	// The peer never reads, so net.Pipe cannot complete the CONNECT write.
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("CONNECT write did not return after cancellation")
	}
}

func TestHTTPProxyTunnelHandoffSurvivesDialCancellation(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	require.NoError(t, client.SetDeadline(time.Now().Add(2*time.Second)))
	peerDone := make(chan error, 1)
	go func() {
		_, err := http.ReadRequest(bufio.NewReader(peer))
		if err == nil {
			_, err = io.WriteString(peer, "HTTP/1.1 200 Connection Established\r\n\r\n")
		}
		if err == nil {
			_, err = io.CopyN(peer, peer, 8)
		}
		peerDone <- err
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: "target.test:443"}, Host: "target.test:443"}
	require.NoError(t, establishHTTPProxyTunnel(ctx, client, req, 20*time.Millisecond))
	// The completed CONNECT stage must not close the tunnel at its old deadline.
	time.Sleep(40 * time.Millisecond)
	cancel()
	for range 2 {
		_, err := io.WriteString(client, "ping")
		require.NoError(t, err, "canceling the completed CONNECT context must not close the handed-off tunnel")
		data := make([]byte, 4)
		_, err = io.ReadFull(client, data)
		require.NoError(t, err)
		require.Equal(t, "ping", string(data))
	}
	require.NoError(t, <-peerDone)
}

func TestHTTPProxyDialerPreservesConnectRejection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("expected CONNECT, got %s", r.Method)
		}
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	conn, err := NewHTTPProxyDialer(Codex0170, proxyURL).DialTLSContext(t.Context(), "tcp", "target.test:443")
	require.Nil(t, conn)
	require.ErrorContains(t, err, "proxy CONNECT failed: 407 Proxy Authentication Required")
}
