//go:build unit

package tlsfingerprint

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTLSHandshakeBudgetStartsAfterTCP(t *testing.T) {
	for _, shorterDialContext := range []bool{false, true} {
		name := "independent TLS budget"
		if shorterDialContext {
			name = "shorter dial context"
		}
		t.Run(name, func(t *testing.T) {
			client, peer := net.Pipe()
			defer client.Close()
			defer peer.Close()
			peerClosed := make(chan error, 1)
			go func() {
				// Consume the real ClientHello but never send a ServerHello.
				_, err := io.Copy(io.Discard, peer)
				peerClosed <- err
			}()
			const tcpDelay = 80 * time.Millisecond
			const tlsBudget = 100 * time.Millisecond
			dialBudget := time.Second
			if shorterDialContext {
				dialBudget = tcpDelay + 40*time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), dialBudget)
			defer cancel()
			dialer := NewDialer(Codex0170, func(ctx context.Context, _, _ string) (net.Conn, error) {
				select {
				case <-time.After(tcpDelay):
					return client, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			dialer.TLSHandshakeTimeout = tlsBudget
			started := time.Now()
			conn, err := dialer.DialTLSContext(ctx, "tcp", "target.test:443")
			elapsed := time.Since(started)
			require.Nil(t, conn)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			if shorterDialContext {
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			} else {
				require.GreaterOrEqual(t, elapsed, tcpDelay+tlsBudget,
					"TLS must receive a fresh budget after TCP establishment")
			}
			select {
			case err := <-peerClosed:
				require.NoError(t, err)
			case <-time.After(time.Second):
				t.Fatal("TLS timeout left the connection open")
			}
		})
	}
}

func TestHTTPProxyTunnelBudget(t *testing.T) {
	for _, blockedPhase := range []string{"write", "read"} {
		for _, shorterDialContext := range []bool{false, true} {
			name := blockedPhase + "/stage budget"
			if shorterDialContext {
				name = blockedPhase + "/shorter dial context"
			}
			t.Run(name, func(t *testing.T) {
				client, peer := net.Pipe()
				defer client.Close()
				defer peer.Close()
				peerClosed := make(chan error, 1)
				if blockedPhase == "read" {
					go func() {
						reader := bufio.NewReader(peer)
						_, err := http.ReadRequest(reader)
						if err == nil {
							_, err = io.Copy(io.Discard, reader)
						}
						peerClosed <- err
					}()
				}
				const stageBudget = 80 * time.Millisecond
				dialBudget := time.Second
				if shorterDialContext {
					dialBudget = 30 * time.Millisecond
				}
				ctx, cancel := context.WithTimeout(t.Context(), dialBudget)
				defer cancel()
				req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: "target.test:443"}, Host: "target.test:443"}
				err := establishHTTPProxyTunnel(ctx, client, req, stageBudget)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				if shorterDialContext {
					require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				} else {
					require.NoError(t, ctx.Err(), "CONNECT timeout must not cancel its parent dial context")
				}
				if blockedPhase == "read" {
					select {
					case err := <-peerClosed:
						require.NoError(t, err)
					case <-time.After(time.Second):
						t.Fatal("CONNECT timeout left the proxy connection open")
					}
				}
			})
		}
	}
}
