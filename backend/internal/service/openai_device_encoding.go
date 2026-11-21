package service

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/klauspost/compress/zstd"
)

func doOpenAIEncodedDeviceRequest(upstream HTTPUpstream, request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/responses") &&
		request.Body != nil && request.Header.Get("Content-Encoding") == "" {
		body, err := io.ReadAll(request.Body)
		_ = request.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read Codex request for compression: %w", err)
		}
		encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)), zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		encoded := encoder.EncodeAll(body, nil)
		_ = encoder.Close()
		request.Body = io.NopCloser(bytes.NewReader(encoded))
		request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(encoded)), nil }
		request.ContentLength = int64(len(encoded))
		request.Header.Del("Content-Length")
		request.Header.Set("Content-Encoding", "zstd")
	}
	request = request.WithContext(WithHTTPUpstreamProfile(request.Context(), HTTPUpstreamProfileOpenAI))
	return upstream.DoWithTLS(request, proxyURL, account.ID, account.Concurrency, tlsfingerprint.Codex0170)
}
