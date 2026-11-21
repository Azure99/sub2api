//go:build unit

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

type deviceHeaderWireRequest struct {
	method  string
	host    string
	path    string
	headers http.Header
	body    []byte
	readErr error
}

// Only the URL's network destination changes. The real HTTP client sends the
// original Host, headers and encoded body to the local TLS receiver.
type deviceHeaderSocketUpstream struct {
	client      *http.Client
	target      *url.URL
	lastProfile *tlsfingerprint.Profile
}

func (u *deviceHeaderSocketUpstream) Do(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.lastProfile = nil
	return u.send(request)
}

func (u *deviceHeaderSocketUpstream) DoWithTLS(request *http.Request, _ string, _ int64, _ int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	u.lastProfile = profile
	return u.send(request)
}

func (u *deviceHeaderSocketUpstream) send(request *http.Request) (*http.Response, error) {
	forwarded := request.Clone(request.Context())
	if forwarded.Host == "" {
		forwarded.Host = request.URL.Host
	}
	forwarded.URL.Scheme = u.target.Scheme
	forwarded.URL.Host = u.target.Host
	return u.client.Do(forwarded)
}

func newDeviceHeaderSocketGateway(t *testing.T, response *http.Response) (*OpenAIGatewayService, *deviceHeaderSocketUpstream, <-chan deviceHeaderWireRequest) {
	t.Helper()
	responseBody, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	received := make(chan deviceHeaderWireRequest, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, readErr := io.ReadAll(request.Body)
		received <- deviceHeaderWireRequest{request.Method, request.Host, request.URL.Path, request.Header.Clone(), body, readErr}
		for key, values := range response.Header {
			w.Header()[key] = append([]string(nil), values...)
		}
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(responseBody)
	}))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	require.NoError(t, err)
	client := server.Client()
	client.Timeout = 5 * time.Second
	upstream := &deviceHeaderSocketUpstream{client: client, target: target}
	gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	t.Cleanup(gateway.CloseOpenAIWSPool)
	return gateway, upstream, received
}

func receiveDeviceHeaderRequest(t *testing.T, received <-chan deviceHeaderWireRequest) deviceHeaderWireRequest {
	t.Helper()
	var request deviceHeaderWireRequest
	select {
	case request = <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the public HTTP entry did not reach the local socket receiver")
	}
	require.NoError(t, request.readErr)
	if request.headers.Get("Content-Encoding") == "zstd" {
		decoder, err := zstd.NewReader(nil)
		require.NoError(t, err)
		request.body, err = decoder.DecodeAll(request.body, nil)
		decoder.Close()
		require.NoError(t, err)
	}
	headers, err := json.Marshal(request.headers)
	require.NoError(t, err)
	t.Logf("socket method=%s host=%s path=%s headers=%s decoded_body=%s", request.method, request.host, request.path, headers, request.body)
	return request
}

func deviceHeaderAccount(id int64, seed string) *Account {
	account := newCodexModelsTestAccount()
	account.ID = id
	account.Extra = map[string]any{codexFingerprintModeExtraKey: "device", codexFingerprintSeedExtraKey: seed}
	return account
}

func deviceHeaderContext(previous *gin.Context, path, body string, headers http.Header) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	fresh, _ := gin.CreateTestContext(recorder)
	fresh.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	fresh.Request.Header = headers.Clone()
	fresh.Request.Header.Set("Content-Type", "application/json")
	if previous == nil {
		previous = fresh
	} else {
		// A handler retains gin keys when it selects another account. Keep those
		// keys while giving each public entry call a fresh request and recorder.
		previous.Request = fresh.Request
		previous.Writer = fresh.Writer
	}
	SetOpenAIClientTransport(previous, OpenAIClientTransportHTTP)
	return previous, recorder
}

func forwardDeviceHeaderEntry(t *testing.T, gateway *OpenAIGatewayService, c *gin.Context, account *Account, entry, body string) {
	t.Helper()
	var result *OpenAIForwardResult
	var err error
	switch entry {
	case "chat":
		result, err = gateway.ForwardAsChatCompletions(context.Background(), c, account, []byte(body), "", "")
	case "messages":
		result, err = gateway.ForwardAsAnthropic(context.Background(), c, account, []byte(body), "", "")
	case "images":
		parsed, parseErr := gateway.ParseOpenAIImagesRequest(c, []byte(body))
		require.NoError(t, parseErr)
		result, err = gateway.ForwardImages(context.Background(), c, account, []byte(body), parsed, "")
	default:
		t.Fatalf("unknown HTTP bridge %q", entry)
	}
	require.NoError(t, err)
	require.NotNil(t, result)
}
