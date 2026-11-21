package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

type encodingContractUpstream struct {
	t     *testing.T
	raw   [][]byte
	ce    []string
	reply func(int) (*http.Response, error)
}

func (u *encodingContractUpstream) Do(req *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	u.t.Fatal("device request bypassed DoWithTLS")
	return nil, nil
}

func (u *encodingContractUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	require.Equal(u.t, tlsfingerprint.Codex0170, profile)
	require.Equal(u.t, HTTPUpstreamProfileOpenAI, HTTPUpstreamProfileFromContext(req.Context()))
	body, err := io.ReadAll(req.Body)
	require.NoError(u.t, err)
	require.NoError(u.t, req.Body.Close())
	require.Equal(u.t, int64(len(body)), req.ContentLength)
	replay, err := req.GetBody()
	require.NoError(u.t, err)
	replayed, err := io.ReadAll(replay)
	require.NoError(u.t, err)
	require.NoError(u.t, replay.Close())
	require.Equal(u.t, body, replayed)
	u.ce = append(u.ce, req.Header.Get("Content-Encoding"))
	decoded := body
	if req.Header.Get("Content-Encoding") == "zstd" {
		decoder, err := zstd.NewReader(nil)
		require.NoError(u.t, err)
		decoded, err = decoder.DecodeAll(body, nil)
		require.NoError(u.t, err)
		decoder.Close()
	}
	u.raw = append(u.raw, decoded)
	return u.reply(len(u.raw))
}

func encodingHTTP(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func encodingRequest(t *testing.T, ctx context.Context, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, "POST", "https://chatgpt.com/backend-api/codex/responses", bytes.NewReader(body))
	require.NoError(t, err)
	return req
}

func TestOpenAIDeviceZstdPreservesBodyWithoutGeneric400Retry(t *testing.T) {
	input := []byte(`{"model":"gpt-6.1-sol","input":[{"type":"function_call","call_id":"done","name":"read_file","arguments":"{}","status":"completed"},{"type":"function_call_output","call_id":"done","output":"already executed"}]}`)
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			upstream := &encodingContractUpstream{t: t, reply: func(int) (*http.Response, error) {
				return encodingHTTP(status, `{"detail":"Bad Request"}`), nil
			}}
			resp, err := doOpenAIDeviceUpstream(upstream, encodingRequest(t, context.Background(), input), "", &Account{ID: 1})
			require.NoError(t, err)
			require.Equal(t, status, resp.StatusCode)
			response, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, `{"detail":"Bad Request"}`, string(response))
			require.Equal(t, [][]byte{input}, upstream.raw)
			require.Equal(t, []string{"zstd"}, upstream.ce)
		})
	}
}
