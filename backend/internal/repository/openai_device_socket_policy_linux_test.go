//go:build linux && !integration

package repository

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIDeviceRetainsRouteSocketPolicy(t *testing.T) {
	// x509 caches system roots for the process. A fresh test process can trust
	// the local TLS receiver without changing roots used by other tests.
	const childEnv = "SUB2API_SOCKET_POLICY_TEST_CHILD"
	if os.Getenv(childEnv) != "1" {
		executable, err := os.Executable()
		require.NoError(t, err)
		command := exec.Command(executable, "-test.run=^TestOpenAIDeviceRetainsRouteSocketPolicy$", "-test.v")
		command.Env = append(os.Environ(), childEnv+"=1")
		output, err := command.CombinedOutput()
		t.Logf("%s", output)
		require.NoError(t, err)
		return
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("status") == "503" {
			http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(server.Close)
	certFile := filepath.Join(t.TempDir(), "root.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	t.Setenv("SSL_CERT_FILE", certFile)

	httpProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT required", http.StatusBadRequest)
			return
		}
		remote, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer remote.Close()
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() { _, _ = io.Copy(remote, client); _ = remote.Close() }()
		_, _ = io.Copy(client, remote)
	}))
	t.Cleanup(httpProxy.Close)
	socksProxy, _ := startTestSOCKS5Proxy(t)

	for _, route := range []struct{ name, proxy string }{
		{"direct", ""}, {"http-connect", httpProxy.URL},
		{"socks5", strings.Replace(socksProxy, "socks5h://", "socks5://", 1)}, {"socks5h", socksProxy},
	} {
		for _, device := range []bool{false, true} {
			name := route.name + "/ordinary"
			if device {
				name = route.name + "/device"
			}
			t.Run(name, func(t *testing.T) {
				upstream := NewHTTPUpstream(nil).(*httpUpstreamService)
				t.Cleanup(func() {
					for _, entry := range upstream.clients {
						entry.client.CloseIdleConnections()
					}
				})
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				var got map[string]int
				var socketErr error
				var reused bool
				ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
					reused = info.Reused
					got, socketErr = readUpstreamSocketOptions(info.Conn)
				}})
				ctx = service.WithHTTPUpstreamProfile(ctx, service.HTTPUpstreamProfileOpenAI)
				expected := map[string]int{"SO_KEEPALIVE": 1, "TCP_KEEPIDLE": 15, "TCP_KEEPINTVL": 5, "TCP_KEEPCNT": 3, "TCP_USER_TIMEOUT": 30000}
				if strings.HasPrefix(route.name, "socks5") {
					expected = map[string]int{"SO_KEEPALIVE": 1, "TCP_KEEPIDLE": 30, "TCP_KEEPINTVL": 15, "TCP_KEEPCNT": 9, "TCP_USER_TIMEOUT": 0}
				}
				for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
					requestURL := server.URL
					if status == http.StatusServiceUnavailable {
						requestURL += "?status=503"
					}
					request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
					require.NoError(t, err)
					var response *http.Response
					if device {
						response, err = upstream.DoWithTLS(request, route.proxy, 1, 1, tlsfingerprint.Codex0170)
					} else {
						response, err = upstream.Do(request, route.proxy, 1, 1)
					}
					require.NoError(t, err)
					body, err := io.ReadAll(response.Body)
					require.NoError(t, err)
					require.NoError(t, response.Body.Close())
					require.Equal(t, status, response.StatusCode)
					if status == http.StatusOK {
						require.Equal(t, "ok", string(body))
					} else {
						require.Equal(t, "fixture unavailable\n", string(body))
						require.True(t, reused, "an HTTP error must retain the established connection")
					}
					require.NoError(t, socketErr)
					require.Equal(t, expected, got)
				}
				t.Logf("socket_options=%v", got)
			})
		}
	}
}

func readUpstreamSocketOptions(conn net.Conn) (map[string]int, error) {
	if wrapper, ok := conn.(interface{ NetConn() net.Conn }); ok {
		conn = wrapper.NetConn()
	}
	// x/net's internal SOCKS type exposes its embedded network connection.
	if reflect.TypeOf(conn).String() == "*socks.Conn" {
		conn = reflect.ValueOf(conn).Elem().FieldByName("Conn").Interface().(net.Conn)
	}
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		return nil, err
	}
	values := make(map[string]int)
	var readErr error
	controlErr := raw.Control(func(fd uintptr) {
		for _, option := range []struct {
			name          string
			level, option int
		}{
			{"SO_KEEPALIVE", syscall.SOL_SOCKET, syscall.SO_KEEPALIVE},
			{"TCP_KEEPIDLE", syscall.IPPROTO_TCP, syscall.TCP_KEEPIDLE},
			{"TCP_KEEPINTVL", syscall.IPPROTO_TCP, syscall.TCP_KEEPINTVL},
			{"TCP_KEEPCNT", syscall.IPPROTO_TCP, syscall.TCP_KEEPCNT},
			{"TCP_USER_TIMEOUT", syscall.IPPROTO_TCP, 18},
		} {
			values[option.name], readErr = syscall.GetsockoptInt(int(fd), option.level, option.option)
			if readErr != nil {
				return
			}
		}
	})
	if controlErr != nil {
		return nil, controlErr
	}
	return values, readErr
}
