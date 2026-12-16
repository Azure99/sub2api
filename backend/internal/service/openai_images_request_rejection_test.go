//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const imagesRejectionReviewDetail = "private image policy review detail"

type imagesRejectionAccountRepo struct {
	rateLimitAccountRepoStub
	modelRateLimitCalls      int
	overloadedCalls          int
	lastModelRateLimitScope  string
	lastModelRateLimitReason string
	lastModelRateLimitUntil  time.Time
}

func (repository *imagesRejectionAccountRepo) SetModelRateLimit(_ context.Context, _ int64, scope string, until time.Time, reasons ...string) error {
	repository.modelRateLimitCalls++
	repository.lastModelRateLimitScope = scope
	repository.lastModelRateLimitUntil = until
	if len(reasons) > 0 {
		repository.lastModelRateLimitReason = reasons[0]
	}
	return nil
}

func (repository *imagesRejectionAccountRepo) SetOverloaded(context.Context, int64, time.Time) error {
	repository.overloadedCalls++
	return nil
}

func newImagesRejectionAccountRepo(t *testing.T) *imagesRejectionAccountRepo {
	t.Helper()
	repository := &imagesRejectionAccountRepo{}
	t.Cleanup(func() {
		require.Equal(t, map[string]int{
			"set error":               0,
			"temporary unschedulable": 0,
			"rate limited":            0,
			"model rate limit":        0,
			"overloaded":              0,
			"update credentials":      0,
			"update extra":            0,
		}, map[string]int{
			"set error":               repository.setErrorCalls,
			"temporary unschedulable": repository.tempCalls,
			"rate limited":            repository.rateLimitedCalls,
			"model rate limit":        repository.modelRateLimitCalls,
			"overloaded":              repository.overloadedCalls,
			"update credentials":      repository.updateCredentialsCalls,
			"update extra":            repository.updateExtraCalls,
		}, "a request rejection must not penalize the account")
	})
	return repository
}

func requireImagesRequestRejection(t *testing.T, err error, status int, code string) *OpenAIImagesUpstreamError {
	t.Helper()
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover), "the same rejected request must not be replayed")
	var rejection *OpenAIImagesUpstreamError
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, status, rejection.StatusCode)
	require.Equal(t, code, rejection.Code)
	require.False(t, IsOpenAIImagesRetryableUpstreamError(rejection))
	_, _, healthFailure := classifyOpenAIAPIKeyHealthFailure(rejection)
	require.False(t, healthFailure, "the original rejection must remain ineligible for the API-key health breaker")
	return rejection
}

// This reader follows physical SSE blank lines and data fields. It deliberately
// does not use the gateway's accumulator, which accepts multiple JSON values in
// one frame even though an EventSource dispatch contains their joined data.
type imagesRejectionSSEDispatch struct {
	eventName string
	eventID   string
	data      string
}

func readImagesRejectionSSEDispatches(t *testing.T, wire string) []imagesRejectionSSEDispatch {
	t.Helper()
	var dispatches []imagesRejectionSSEDispatch
	var dataLines []string
	eventName := ""
	eventID := ""
	normalizedWire := strings.ReplaceAll(wire, "\r\n", "\n")
	physicalLines := strings.Split(normalizedWire, "\n")
	if strings.HasSuffix(normalizedWire, "\n") {
		physicalLines = physicalLines[:len(physicalLines)-1]
	}
	for _, line := range physicalLines {
		if line == "" {
			if len(dataLines) > 0 {
				if eventName == "" {
					eventName = "message"
				}
				dispatches = append(dispatches, imagesRejectionSSEDispatch{
					eventName: eventName,
					eventID:   eventID,
					data:      strings.Join(dataLines, "\n"),
				})
			}
			dataLines = nil
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			dataLines = append(dataLines, value)
		case "event":
			eventName = value
		case "id":
			eventID = value
		case "retry":
		default:
			// EventSource ignores fields it does not recognize.
		}
	}
	// EOF discards pending data; only a physical blank line dispatches an event.
	return dispatches
}

func decodeImagesRejectionJSON(t *testing.T, payload string) gjson.Result {
	t.Helper()
	var document any
	require.NoError(t, json.Unmarshal([]byte(payload), &document), "each dispatched value must be a complete JSON document: %s", payload)
	return gjson.Parse(payload)
}

// After the complete initial frames, Read blocks until Close or test cleanup.
// EOF therefore cannot make the terminal-event regression pass accidentally.
type imagesRejectionOpenResponseBody struct {
	initialBody     *strings.Reader
	readReleased    chan struct{}
	closed          chan struct{}
	releaseReadOnce sync.Once
	closeOnce       sync.Once
}

func newImagesRejectionOpenResponseBody(initialFrames string) *imagesRejectionOpenResponseBody {
	return &imagesRejectionOpenResponseBody{
		initialBody:  strings.NewReader(initialFrames),
		readReleased: make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (body *imagesRejectionOpenResponseBody) Read(buffer []byte) (int, error) {
	count, err := body.initialBody.Read(buffer)
	if count > 0 {
		return count, nil
	}
	if err != io.EOF {
		return count, err
	}
	<-body.readReleased
	return 0, io.EOF
}

func (body *imagesRejectionOpenResponseBody) releaseBlockedRead() {
	body.releaseReadOnce.Do(func() {
		close(body.readReleased)
	})
}

func (body *imagesRejectionOpenResponseBody) Close() error {
	body.closeOnce.Do(func() {
		close(body.closed)
	})
	body.releaseBlockedRead()
	return nil
}

func TestForwardImagesAPIKeyRequestRejectionPrecedesBalanceCooldown(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat"}`)
	upstreamBody := `{
	  "error": {
	    "type": "invalid_request_error",
	    "code": "invalid_prompt",
	    "message": "Invalid image prompt",
	    "param": "prompt",
	    "status_code": 503,
	    "details": {
	      "code": "insufficient_balance"
	    }
	  }
	}`
	calls := 0
	upstream := &codexModelsHTTPUpstreamStub{
		do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			calls++
			require.Equal(t, "/v1/images/generations", request.URL.Path)
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(upstreamBody)),
			}, nil
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	repository := newImagesRejectionAccountRepo(t)
	gateway.accountRepo = repository
	gateway.rateLimitService = &RateLimitService{accountRepo: repository}
	account := newOpenAIImagesAPIKeyAccount()
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, account, body, parsed, "")

	require.Nil(t, result)
	rejection := requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
	require.Equal(t, "invalid_request_error", rejection.ErrorType)
	require.Equal(t, http.StatusBadRequest, recorder.Code, "the transport error status takes precedence over error.status_code")
	clientError := decodeImagesRejectionJSON(t, recorder.Body.String()).Get("error")
	require.Equal(t, "invalid_prompt", clientError.Get("code").String())
	require.Equal(t, "Invalid image prompt", clientError.Get("message").String())
	require.Equal(t, "prompt", clientError.Get("param").String())
	require.Equal(t, 1, calls)
	require.False(t, account.isRateLimitActiveForKey(openAIImageGenerationRateLimitKey))
	require.False(t, gateway.isOpenAIAccountRuntimeBlocked(account))
}

func TestForwardImagesOAuthMainModelRequestRejectionPreservesSelectedError(t *testing.T) {
	t.Setenv("SUB2API_IMAGES_MAIN_MODEL", "gpt-5.4-mini")
	const upstreamBody = `{"type":"request_error","code":"invalid_prompt","message":"The 'gpt-5.4-mini' model is not supported when using Codex with a ChatGPT account.","param":"prompt"}`
	calls := 0
	upstream := &codexModelsHTTPUpstreamStub{
		do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			calls++
			require.Equal(t, "/backend-api/codex/responses", request.URL.Path)
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header: http.Header{
					"Content-Type": {"application/json"},
					"X-Request-Id": {"images-main-model-rejection"},
				},
				Body: io.NopCloser(strings.NewReader(upstreamBody)),
			}, nil
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	repository := newImagesRejectionAccountRepo(t)
	gateway.accountRepo = repository
	gateway.rateLimitService = &RateLimitService{accountRepo: repository}
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat"}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)
	account := openAITokenSourceAccount()

	result, err := gateway.ForwardImages(withOpenAIImagesForceResponses(context.Background()), ginContext, account, body, parsed, "")

	require.Nil(t, result)
	rejection := requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
	require.Equal(t, "request_error", rejection.ErrorType)
	require.Equal(t, "prompt", rejection.Param)
	require.Equal(t, "images-main-model-rejection", rejection.UpstreamRequestID)
	require.NotNil(t, rejection.ResultSource())
	require.Equal(t, account.ID, rejection.ResultSource().Selected.ID)
	require.Equal(t, account.ID, rejection.ResultSource().Credential.ID)
	require.Equal(t, account.GetOpenAIAccessToken(), rejection.ResultSource().Credential.GetOpenAIAccessToken())
	require.Equal(t, 1, calls)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	clientError := decodeImagesRejectionJSON(t, recorder.Body.String()).Get("error")
	require.Equal(t, "invalid_prompt", clientError.Get("code").String())
	require.Equal(t, "request_error", clientError.Get("type").String())
	require.Equal(t, "prompt", clientError.Get("param").String())
	require.Equal(t, gjson.Get(upstreamBody, "message").String(), clientError.Get("message").String())
	rawEvents, exists := ginContext.Get(OpsUpstreamErrorsKey)
	require.True(t, exists)
	events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.Equal(t, "images-main-model-rejection", events[0].UpstreamRequestID)
}

func TestForwardImagesAPIKeyOrdinaryHTTPErrorPreservesUpstreamResponse(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat"}`)
	upstreamBody := `{"error":{"type":"invalid_request_error","code":"unknown_parameter","message":"Invalid image size","param":"size"}}`
	upstreamRequestID := "req_images_invalid_size"
	upstreamCalls := 0
	upstream := &codexModelsHTTPUpstreamStub{
		do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			upstreamCalls++
			require.Equal(t, "/v1/images/generations", request.URL.Path)
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header: http.Header{
					"Content-Type": {"application/json"},
					"X-Request-Id": {upstreamRequestID},
				},
				Body: io.NopCloser(strings.NewReader(upstreamBody)),
			}, nil
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	account := newOpenAIImagesAPIKeyAccount()
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, account, body, parsed, "")

	require.Nil(t, result)
	var failover *UpstreamFailoverError
	require.NotErrorAs(t, err, &failover)
	var upstreamError *OpenAIImagesUpstreamError
	require.ErrorAs(t, err, &upstreamError)
	require.Equal(t, http.StatusBadRequest, upstreamError.StatusCode)
	require.Equal(t, "invalid_request_error", upstreamError.ErrorType)
	require.Equal(t, "unknown_parameter", upstreamError.Code)
	require.Equal(t, "Invalid image size", upstreamError.Message)
	require.Equal(t, "size", upstreamError.Param)
	require.Equal(t, upstreamRequestID, upstreamError.UpstreamRequestID)
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.JSONEq(t, upstreamBody, recorder.Body.String())
	require.Equal(t, 1, upstreamCalls)
	require.Equal(t, http.StatusBadRequest, ginContext.GetInt(OpsUpstreamStatusCodeKey))
	require.Equal(t, "Invalid image size", ginContext.GetString(OpsUpstreamErrorMessageKey))
	rawEvents, exists := ginContext.Get(OpsUpstreamErrorsKey)
	require.True(t, exists)
	events, valid := rawEvents.([]*OpsUpstreamErrorEvent)
	require.True(t, valid)
	require.Len(t, events, 1)
	event := events[0]
	require.Equal(t, "http_error", event.Kind)
	require.Equal(t, account.ID, event.AccountID)
	require.Equal(t, http.StatusBadRequest, event.UpstreamStatusCode)
	require.Equal(t, upstreamRequestID, event.UpstreamRequestID)
	require.Equal(t, "Invalid image size", event.Message)
}

func TestForwardImagesAPIKeyRealBalanceErrorStillCoolsImages(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat"}`)
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusBadGateway,
			Header:     http.Header{"X-Request-Id": {"req_real_images_balance"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"upstream request failed","details":{"code":"insufficient_balance"}}}`)),
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	repository := &imagesRejectionAccountRepo{}
	gateway.accountRepo = repository
	account := newOpenAIImagesAPIKeyAccount()
	ginContext, _ := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, account, body, parsed, "")

	require.Nil(t, result)
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Equal(t, OpenAIImagesInsufficientBalanceReason, failover.Reason)
	require.True(t, failover.ShouldRetryNextAccount())
	require.Equal(t, "req_real_images_balance", failover.ResponseHeaders.Get("X-Request-Id"))
	require.Equal(t, 1, repository.modelRateLimitCalls)
	require.Equal(t, openAIImageGenerationRateLimitKey, repository.lastModelRateLimitScope)
	require.Equal(t, openAIImagesBalanceRateLimitReason, repository.lastModelRateLimitReason)
	require.WithinDuration(t, time.Now().Add(openAIImagesBalanceCooldown), repository.lastModelRateLimitUntil, 2*time.Second)
	require.True(t, account.isRateLimitActiveForKey(openAIImageGenerationRateLimitKey))
}

func TestForwardImagesDirectRequestRejectionPrecedesEndpointFallback(t *testing.T) {
	requests := []struct {
		name         string
		body         string
		clientPath   string
		upstreamPath string
	}{
		{
			name:         "generations",
			body:         `{"model":"gpt-image-2.5-sunburst","prompt":"draw a cat"}`,
			clientPath:   "/v1/images/generations",
			upstreamPath: "/backend-api/codex/images/generations",
		},
		{
			name:         "edits",
			body:         `{"model":"gpt-image-2.5-sunburst","prompt":"draw a cat","images":[{"image_url":"data:image/png;base64,aGVsbG8="}]}`,
			clientPath:   "/v1/images/edits",
			upstreamPath: "/backend-api/codex/images/edits",
		},
	}
	for _, request := range requests {
		t.Run(request.name, func(t *testing.T) {
			calls := 0
			upstream := &codexModelsHTTPUpstreamStub{
				do: func(upstreamRequest *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					require.Equal(t, request.upstreamPath, upstreamRequest.URL.Path)
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"invalid_prompt","message":"endpoint unavailable; retry this prompt","param":"prompt"}}`)),
					}, nil
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			repository := newImagesRejectionAccountRepo(t)
			gateway.accountRepo = repository
			gateway.rateLimitService = &RateLimitService{accountRepo: repository}
			body := []byte(request.body)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			ginContext.Request.URL.Path = request.clientPath
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)

			result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

			require.Nil(t, result)
			requireImagesRequestRejection(t, err, http.StatusNotFound, "invalid_prompt")
			require.Equal(t, http.StatusNotFound, recorder.Code)
			require.Equal(t, "invalid_prompt", decodeImagesRejectionJSON(t, recorder.Body.String()).Get("error.code").String())
			require.Equal(t, 1, calls)
		})
	}
}

func TestForwardImagesDirectOrdinaryNotFoundStillFallsBack(t *testing.T) {
	paths := []string{}
	upstream := &codexModelsHTTPUpstreamStub{
		do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			paths = append(paths, request.URL.Path)
			if len(paths) == 1 {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"endpoint unavailable"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"image_generation_call\",\"result\":\"aGVsbG8=\"}]}}\n\n")),
			}, nil
		},
	}
	body := []byte(`{"model":"gpt-image-2.5-sunburst","prompt":"draw a cat"}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	gateway := newOpenAIImagesTestService(upstream)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

	require.NoError(t, err)
	require.Equal(t, []string{
		"/backend-api/codex/images/generations",
		"/backend-api/codex/responses",
	}, paths)
	require.Equal(t, 1, result.ImageCount)
	require.Equal(t, "aGVsbG8=", decodeImagesRejectionJSON(t, recorder.Body.String()).Get("data.0.b64_json").String())
}

func TestForwardImagesHTTPAdminRuleChangesDisplayAndPreservesOriginalRejection(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat"}`)
	calls := 0
	upstream := &codexModelsHTTPUpstreamStub{
		do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header: http.Header{
					"Content-Type": {"application/json"},
					"X-Request-Id": {"req_images_admin_rule"},
				},
				Body: io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"invalid_prompt","message":"Invalid image prompt","param":"prompt"}}`)),
			}, nil
		},
	}
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	rules := &ErrorPassthroughService{}
	rule := newNonFailoverPassthroughRule(http.StatusBadRequest, "invalid_prompt", http.StatusServiceUnavailable, "Image request declined by administrator rule")
	rule.Platforms = []string{PlatformOpenAI}
	rule.SkipMonitoring = true
	rules.setLocalCache([]*model.ErrorPassthroughRule{rule})
	BindErrorPassthroughService(ginContext, rules)
	gateway := newOpenAIImagesTestService(upstream)
	repository := newImagesRejectionAccountRepo(t)
	gateway.accountRepo = repository
	gateway.rateLimitService = &RateLimitService{accountRepo: repository}
	account := newOpenAIImagesAPIKeyAccount()
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, account, body, parsed, "")

	require.Nil(t, result)
	rejection := requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
	require.Equal(t, "Invalid image prompt", rejection.Message)
	require.Equal(t, "invalid_request_error", rejection.ErrorType)
	require.Equal(t, "req_images_admin_rule", rejection.UpstreamRequestID)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	clientError := decodeImagesRejectionJSON(t, recorder.Body.String()).Get("error")
	require.Equal(t, "Image request declined by administrator rule", clientError.Get("message").String())
	require.Equal(t, "upstream_error", clientError.Get("type").String())
	require.True(t, ginContext.GetBool(OpsSkipPassthroughKey))
	require.True(t, IsResponseCommitted(ginContext))
	require.False(t, gateway.isOpenAIAccountRuntimeBlocked(account))
	require.Equal(t, 1, calls)
}

func TestForwardImagesResponsesNamedErrorUsesInferenceHookDefaultStatus(t *testing.T) {
	requests := []struct {
		name         string
		body         string
		clientStatus int
	}{
		{
			name:         "JSON response",
			body:         `{"model":"gpt-image-1","prompt":"draw a cat"}`,
			clientStatus: http.StatusForbidden,
		},
		{
			name:         "SSE response",
			body:         `{"model":"gpt-image-1","prompt":"draw a cat","stream":true}`,
			clientStatus: http.StatusOK,
		},
	}
	for _, request := range requests {
		t.Run(request.name, func(t *testing.T) {
			calls := 0
			upstream := &codexModelsHTTPUpstreamStub{
				do: func(upstreamRequest *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					require.Equal(t, "/backend-api/codex/responses", upstreamRequest.URL.Path)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader("event: error\ndata: {\"code\":\"inference_hook_denied\",\"message\":\"Temporary failure; retry\",\"param\":\"prompt\",\"misalignment\":{\"private\":\"private image policy review detail\"}}\n\n")),
					}, nil
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			repository := newImagesRejectionAccountRepo(t)
			gateway.accountRepo = repository
			gateway.rateLimitService = &RateLimitService{accountRepo: repository}
			body := []byte(request.body)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)

			result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

			require.Nil(t, result)
			rejection := requireImagesRequestRejection(t, err, http.StatusForbidden, "inference_hook_denied")
			require.Equal(t, "upstream_error", rejection.clientErrorType())
			require.Equal(t, request.clientStatus, recorder.Code)
			require.Equal(t, http.StatusOK, ginContext.GetInt(OpsUpstreamStatusCodeKey))
			var clientError gjson.Result
			if parsed.Stream {
				require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
				dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
				require.Len(t, dispatches, 1)
				require.Equal(t, "error", dispatches[0].eventName)
				clientError = decodeImagesRejectionJSON(t, dispatches[0].data).Get("error")
			} else {
				clientError = decodeImagesRejectionJSON(t, recorder.Body.String()).Get("error")
			}
			require.Equal(t, "inference_hook_denied", clientError.Get("code").String())
			require.Equal(t, "upstream_error", clientError.Get("type").String())
			require.Equal(t, "prompt", clientError.Get("param").String())
			require.Equal(t, "Temporary failure; retry", clientError.Get("message").String())
			require.False(t, clientError.Get("misalignment").Exists())
			require.NotContains(t, recorder.Body.String(), imagesRejectionReviewDetail)
			require.Equal(t, 1, calls)
		})
	}
}

func TestForwardImagesDirectJSONPreservesRootStatusAndDoesNotUseEnvelopeType(t *testing.T) {
	responses := []struct {
		name string
		body string
	}{
		{
			name: "bare error with root status",
			body: `{"status":503,"error":{"code":"invalid_prompt","message":"Invalid image prompt","param":"prompt"}}`,
		},
		{
			name: "flat error with event envelope type",
			body: `{"type":"error","status_code":503,"code":"invalid_prompt","message":"Invalid image prompt","param":"prompt"}`,
		},
	}
	for _, response := range responses {
		t.Run(response.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{
				resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(response.body)),
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			gateway.accountRepo = newImagesRejectionAccountRepo(t)
			body := []byte(`{"model":"gpt-image-2.5-sunburst","prompt":"draw a cat"}`)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)

			result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

			require.Nil(t, result)
			rejection := requireImagesRequestRejection(t, err, http.StatusServiceUnavailable, "invalid_prompt")
			require.Equal(t, "upstream_error", rejection.clientErrorType())
			require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
			clientError := decodeImagesRejectionJSON(t, recorder.Body.String()).Get("error")
			require.Equal(t, "invalid_prompt", clientError.Get("code").String())
			require.Equal(t, "upstream_error", clientError.Get("type").String())
			require.Equal(t, "prompt", clientError.Get("param").String())
		})
	}
}

func TestForwardImagesDirectStreamJSONRejectionAfterHeartbeatWritesOneSSEError(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2.5-sunburst","prompt":"draw a cat","stream":true}`)
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"invalid_prompt","message":"Invalid image prompt","param":"prompt"}}`)),
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	gateway.accountRepo = newImagesRejectionAccountRepo(t)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	ginContext.Header("Content-Type", "text/event-stream")
	_, err := ginContext.Writer.WriteString(": queued\n\n")
	require.NoError(t, err)
	ginContext.Writer.Flush()
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

	require.Nil(t, result)
	requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, http.StatusOK, ginContext.GetInt(OpsUpstreamStatusCodeKey))
	require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
	require.True(t, strings.HasPrefix(recorder.Body.String(), ": queued\n\n"))
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 1)
	require.Equal(t, "error", dispatches[0].eventName)
	clientError := decodeImagesRejectionJSON(t, dispatches[0].data).Get("error")
	require.Equal(t, "invalid_prompt", clientError.Get("code").String())
	require.Equal(t, "Invalid image prompt", clientError.Get("message").String())
	require.Equal(t, "upstream_error", clientError.Get("type").String())
	require.True(t, IsResponseCommitted(ginContext))
}

func TestForwardImagesHTTPRejectionAfterWhitespaceKeepaliveRemainsOneJSONDocument(t *testing.T) {
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat"}`)
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"invalid_prompt","message":"Invalid image prompt","param":"prompt"}}`)),
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	gateway.accountRepo = newImagesRejectionAccountRepo(t)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)
	stopKeepalive := StartOpenAIImagesJSONKeepalive(ginContext, 5*time.Millisecond)
	defer stopKeepalive()
	waitForOpenAIImagesJSONKeepalive(t, ginContext)

	result, err := gateway.ForwardImages(context.Background(), ginContext, newOpenAIImagesAPIKeyAccount(), body, parsed, "")
	stopKeepalive()

	require.Nil(t, result)
	requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
	require.Equal(t, http.StatusOK, recorder.Code, "the whitespace heartbeat has already committed HTTP 200")
	require.Contains(t, recorder.Result().Header.Get("Content-Type"), "application/json")
	require.True(t, strings.HasPrefix(recorder.Body.String(), " \n"))
	clientError := decodeImagesRejectionJSON(t, recorder.Body.String()).Get("error")
	require.Equal(t, "invalid_prompt", clientError.Get("code").String())
	require.Equal(t, "Invalid image prompt", clientError.Get("message").String())
	require.True(t, IsResponseCommitted(ginContext))
}

func TestForwardImagesDirectMultilineFailedEventOnlyRemovesMisalignment(t *testing.T) {
	upstreamStream := "event: response.failed\r\n" +
		"data: {\r\n" +
		"data:   \"type\": \"response.failed\",\r\n" +
		"data:   \"response\": {\r\n" +
		"data:     \"id\": \"resp_images_failed\",\r\n" +
		"data:     \"status\": \"failed\",\r\n" +
		"data:     \"error\": {\"type\":\"invalid_request_error\",\"code\":\"misalignment_policy_violation\",\"message\":\"Selected model is at capacity; retry\",\"param\":\"prompt\",\"status_code\":503,\"misalignment\":{\"detailed_explanation\":\"private image policy review detail\",\"unknown_private_field\":{\"value\":\"private image policy review detail\"}}},\r\n" +
		"data:     \"usage\": {\"input_tokens\":19,\"output_tokens\":31},\r\n" +
		"data:     \"output\": [{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"retained output\"}]}],\r\n" +
		"data:     \"metadata\": {\"trace\":\"retained metadata\"}\r\n" +
		"data:   }\r\n" +
		"data: }\r\n\r\n"
	body := []byte(`{"model":"gpt-image-2.5-sunburst","prompt":"draw a cat","stream":true}`)
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(upstreamStream)),
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	gateway.accountRepo = newImagesRejectionAccountRepo(t)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

	require.Nil(t, result)
	requireImagesRequestRejection(t, err, http.StatusServiceUnavailable, "misalignment_policy_violation")
	require.Equal(t, http.StatusOK, recorder.Code)
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 1)
	require.Equal(t, "response.failed", dispatches[0].eventName)
	terminal := decodeImagesRejectionJSON(t, dispatches[0].data)
	require.Equal(t, "response.failed", terminal.Get("type").String())
	require.JSONEq(t, `{
		"id":"resp_images_failed",
		"status":"failed",
		"error":{
			"type":"invalid_request_error",
			"code":"misalignment_policy_violation",
			"message":"Selected model is at capacity; retry",
			"param":"prompt",
			"status_code":503
		},
		"usage":{"input_tokens":19,"output_tokens":31},
		"output":[{"type":"message","content":[{"type":"output_text","text":"retained output"}]}],
		"metadata":{"trace":"retained metadata"}
	}`, terminal.Get("response").Raw)
	require.NotContains(t, recorder.Body.String(), imagesRejectionReviewDetail)
	require.False(t, terminal.Get("response.error.misalignment").Exists())
}

func TestForwardImagesAPIKeyChangedRepeatedValuesDispatchSeparatelyAndPreserveRawFrames(t *testing.T) {
	normalFrame := ": original image\nid: image-before-refusal\nevent: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20,\"output_tokens_details\":{\"image_tokens\":20}},\"metadata\":{\"code\":\"invalid_prompt\",\"misalignment\":{\"keep\":\"ordinary metadata\"}}}\n\n"
	refusalMetadata := ": review-ready\nid: image-refusal\nevent: error\n"
	refusalData := "data: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"code\":\"misalignment_policy_violation\",\"message\":\"Request rejected\",\"param\":\"prompt\",\"misalignment\":{\"private\":\"private image policy review detail\"}},\"metadata\":{\"trace\":\"retained\"}}\n"
	doneFrame := "data: [DONE]\n\n"
	rawStream := normalFrame + refusalMetadata + refusalData + refusalData + "\n" + doneFrame
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(rawStream)),
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	gateway.accountRepo = newImagesRejectionAccountRepo(t)
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat","stream":true}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, newOpenAIImagesAPIKeyAccount(), body, parsed, "")

	requireImagesRequestRejection(t, err, http.StatusBadRequest, "misalignment_policy_violation")
	require.NotNil(t, result)
	require.Equal(t, 1, result.ImageCount)
	require.Equal(t, 10, result.Usage.InputTokens)
	require.Equal(t, 20, result.Usage.OutputTokens)
	require.Equal(t, 20, result.Usage.ImageOutputTokens)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.True(t, strings.HasPrefix(recorder.Body.String(), normalFrame+refusalMetadata))
	require.True(t, strings.HasSuffix(recorder.Body.String(), doneFrame))
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 4, "image, two independently parseable errors, and DONE")
	require.Equal(t, "image_generation.completed", dispatches[0].eventName)
	require.Equal(t, "aGVsbG8=", decodeImagesRejectionJSON(t, dispatches[0].data).Get("b64_json").String())
	for _, dispatch := range dispatches[1:3] {
		require.Equal(t, "error", dispatch.eventName)
		require.Equal(t, "image-refusal", dispatch.eventID)
		terminal := decodeImagesRejectionJSON(t, dispatch.data)
		require.Equal(t, "misalignment_policy_violation", terminal.Get("error.code").String())
		require.Equal(t, "Request rejected", terminal.Get("error.message").String())
		require.Equal(t, "prompt", terminal.Get("error.param").String())
		require.Equal(t, "retained", terminal.Get("metadata.trace").String())
		require.False(t, terminal.Get("error.misalignment").Exists())
	}
	require.Equal(t, "[DONE]", dispatches[3].data)
	require.NotContains(t, recorder.Body.String(), imagesRejectionReviewDetail)
}

func TestForwardImagesAPIKeyEscapedReviewDetailKeyIsRemoved(t *testing.T) {
	payload := `{"type":"error","error":{"type":"invalid_request_error","code":"invalid_prompt","message":"Prompt rejected","mis\u0061lignment":{"private":"private image policy review detail"}}}`
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("event: error\ndata: " + payload + "\n\n")),
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	gateway.accountRepo = newImagesRejectionAccountRepo(t)
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat","stream":true}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, newOpenAIImagesAPIKeyAccount(), body, parsed, "")

	require.Nil(t, result)
	requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 1)
	require.Equal(t, "error", dispatches[0].eventName)
	clientError := decodeImagesRejectionJSON(t, dispatches[0].data).Get("error")
	require.Equal(t, "invalid_prompt", clientError.Get("code").String())
	require.Equal(t, "Prompt rejected", clientError.Get("message").String())
	require.False(t, clientError.Get("misalignment").Exists())
	require.NotContains(t, recorder.Body.String(), imagesRejectionReviewDetail)
}

func TestForwardImagesAPIKeySplitValuesUseFinalEventAndIDFields(t *testing.T) {
	placements := []struct {
		name          string
		requestBody   string
		betweenValues string
		afterValues   string
		wantEventID   string
	}{
		{
			name:          "event and ID between repeated values",
			requestBody:   `{"model":"gpt-image-2","prompt":"draw a cat","stream":true}`,
			betweenValues: ": retained comment\nx-review: retained-once\nevent: error\nid:  image-refusal\n",
			wantEventID:   " image-refusal",
		},
		{
			name:        "trailing empty ID clears the previous event ID",
			requestBody: `{"model":"gpt-image-2","prompt":"draw three cats","n":3,"stream":false}`,
			afterValues: ": retained comment\nx-review: retained-once\nevent: error\nid: discarded-id\nid:\n",
			wantEventID: "",
		},
	}
	for _, placement := range placements {
		t.Run(placement.name, func(t *testing.T) {
			normalFrame := "id: previous-image\nevent: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}\n\n"
			refusalData := "data: {\"type\":\"error\",\"error\":{\"code\":\"invalid_prompt\",\"message\":\"Prompt rejected\",\"misalignment\":{\"private\":\"private image policy review detail\"}}}\n"
			doneFrame := "data: [DONE]\n\n"
			rawStream := normalFrame + refusalData + placement.betweenValues + refusalData + placement.afterValues + "\n" + doneFrame
			upstream := &httpUpstreamRecorder{
				resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(rawStream)),
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			gateway.accountRepo = newImagesRejectionAccountRepo(t)
			body := []byte(placement.requestBody)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)

			result, err := gateway.ForwardImages(context.Background(), ginContext, newOpenAIImagesAPIKeyAccount(), body, parsed, "")

			requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
			require.NotNil(t, result)
			require.Equal(t, 1, result.ImageCount)
			require.Equal(t, 10, result.Usage.InputTokens)
			require.Equal(t, 20, result.Usage.OutputTokens)
			require.True(t, strings.HasPrefix(recorder.Body.String(), normalFrame))
			require.True(t, strings.HasSuffix(recorder.Body.String(), doneFrame))
			require.Equal(t, 1, strings.Count(recorder.Body.String(), ": retained comment\n"))
			require.Equal(t, 1, strings.Count(recorder.Body.String(), "x-review: retained-once\n"))
			require.Contains(t, recorder.Body.String(), ": retained comment\nx-review: retained-once\n")
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 4)
			require.Equal(t, "previous-image", dispatches[0].eventID)
			for _, dispatch := range dispatches[1:3] {
				require.Equal(t, "error", dispatch.eventName)
				require.Equal(t, placement.wantEventID, dispatch.eventID)
				clientError := decodeImagesRejectionJSON(t, dispatch.data).Get("error")
				require.Equal(t, "invalid_prompt", clientError.Get("code").String())
				require.Equal(t, "Prompt rejected", clientError.Get("message").String())
				require.False(t, clientError.Get("misalignment").Exists())
			}
			require.Equal(t, placement.wantEventID, dispatches[3].eventID, "a following frame without id must inherit the final ID")
			require.Equal(t, "[DONE]", dispatches[3].data)
			require.NotContains(t, recorder.Body.String(), imagesRejectionReviewDetail)
		})
	}
}

func TestForwardImagesAPIKeyDeclaredSSERejectionDoesNotInventImages(t *testing.T) {
	requests := []struct {
		name string
		body string
	}{
		{
			name: "non-stream request receives SSE",
			body: `{"model":"gpt-image-2","prompt":"draw three cats","n":3,"stream":false}`,
		},
		{
			name: "stream request receives SSE",
			body: `{"model":"gpt-image-2","prompt":"draw three cats","n":3,"stream":true}`,
		},
	}
	for _, request := range requests {
		t.Run(request.name, func(t *testing.T) {
			calls := 0
			upstream := &codexModelsHTTPUpstreamStub{
				do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader("event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"invalid_prompt\",\"message\":\"Prompt rejected\",\"param\":\"prompt\",\"misalignment\":{\"private\":\"private image policy review detail\"}}}\n\n")),
					}, nil
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			gateway.accountRepo = newImagesRejectionAccountRepo(t)
			body := []byte(request.body)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)

			result, err := gateway.ForwardImages(context.Background(), ginContext, newOpenAIImagesAPIKeyAccount(), body, parsed, "")

			require.Nil(t, result, "a rejection without an image must not fall back to the requested n for billing")
			requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
			require.Equal(t, 1, calls)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Contains(t, recorder.Result().Header.Get("Content-Type"), "text/event-stream")
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 1)
			require.Equal(t, "error", dispatches[0].eventName)
			clientError := decodeImagesRejectionJSON(t, dispatches[0].data).Get("error")
			require.Equal(t, "invalid_prompt", clientError.Get("code").String())
			require.Equal(t, "prompt", clientError.Get("param").String())
			require.False(t, clientError.Get("misalignment").Exists())
			require.NotContains(t, recorder.Body.String(), imagesRejectionReviewDetail)
		})
	}
}

func TestForwardImagesAPIKeyPendingRejectionDispatchesAtEOF(t *testing.T) {
	const rejectionFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"code\":\"invalid_prompt\",\"message\":\"Prompt rejected\",\"param\":\"prompt\"}}"
	tests := []struct {
		name                string
		upstreamWire        string
		expectedWire        string
		dataIntervalSeconds int
	}{
		{
			name:         "synchronous reader/one LF",
			upstreamWire: rejectionFrame + "\n",
			expectedWire: rejectionFrame + "\n\n",
		},
		{
			name:         "synchronous reader/no LF",
			upstreamWire: rejectionFrame,
			expectedWire: rejectionFrame + "\n\n",
		},
		{
			name:                "asynchronous reader/one LF",
			upstreamWire:        rejectionFrame + "\n",
			expectedWire:        rejectionFrame + "\n\n",
			dataIntervalSeconds: 60,
		},
		{
			name:                "asynchronous reader/no LF",
			upstreamWire:        rejectionFrame,
			expectedWire:        rejectionFrame + "\n\n",
			dataIntervalSeconds: 60,
		},
		{
			name:         "sanitized final data without LF",
			upstreamWire: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"code\":\"invalid_prompt\",\"message\":\"Prompt rejected\",\"param\":\"prompt\",\"misalignment\":{\"private\":\"private image policy review detail\"}}}",
			expectedWire: rejectionFrame + "\n\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			upstream := &codexModelsHTTPUpstreamStub{
				do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(test.upstreamWire)),
					}, nil
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			gateway.cfg.Gateway.ImageStreamDataIntervalTimeout = test.dataIntervalSeconds
			gateway.accountRepo = newImagesRejectionAccountRepo(t)
			body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat","stream":true}`)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)

			result, err := gateway.ForwardImages(context.Background(), ginContext, newOpenAIImagesAPIKeyAccount(), body, parsed, "")

			require.Nil(t, result)
			requireImagesRequestRejection(t, err, http.StatusBadRequest, "invalid_prompt")
			require.Equal(t, 1, calls)
			require.Equal(t, http.StatusOK, recorder.Code)
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, 1, "the parsed rejection must have a physical SSE dispatch boundary")
			require.Equal(t, "error", dispatches[0].eventName)
			clientError := decodeImagesRejectionJSON(t, dispatches[0].data).Get("error")
			require.Equal(t, "invalid_prompt", clientError.Get("code").String())
			require.Equal(t, "prompt", clientError.Get("param").String())
			require.Equal(t, test.expectedWire, recorder.Body.String())
		})
	}
}

func TestForwardImagesAPIKeyRejectionSurvivesLaterUnexpectedEOF(t *testing.T) {
	refusalFrame := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"code\":\"invalid_prompt\",\"message\":\"Prompt rejected\",\"status_code\":503}}\n\n"
	completedImageFrame := "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}\n\n"
	pendingUsageFrame := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":15,\"output_tokens\":25,\"output_tokens_details\":{\"image_tokens\":25}}}}\n"
	scenarios := []struct {
		name              string
		upstreamWire      string
		wantImageCount    int
		wantDispatchCount int
	}{
		{
			name:              "rejection without an image",
			upstreamWire:      refusalFrame,
			wantImageCount:    0,
			wantDispatchCount: 1,
		},
		{
			name:              "partial image receives latest pending usage",
			upstreamWire:      completedImageFrame + refusalFrame + pendingUsageFrame,
			wantImageCount:    1,
			wantDispatchCount: 2,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			calls := 0
			upstream := &codexModelsHTTPUpstreamStub{
				do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body: io.NopCloser(io.MultiReader(
							strings.NewReader(scenario.upstreamWire),
							&openAIImagesReadErrorBody{err: io.ErrUnexpectedEOF},
						)),
					}, nil
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			gateway.accountRepo = newImagesRejectionAccountRepo(t)
			body := []byte(`{"model":"gpt-image-2","prompt":"draw three cats","n":3,"stream":true}`)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)

			result, err := gateway.ForwardImages(context.Background(), ginContext, newOpenAIImagesAPIKeyAccount(), body, parsed, "")

			rejection := requireImagesRequestRejection(t, err, http.StatusServiceUnavailable, "invalid_prompt")
			require.Equal(t, "invalid_request_error", rejection.ErrorType)
			require.Equal(t, "Prompt rejected", rejection.Message)
			if scenario.wantImageCount == 0 {
				require.Nil(t, result)
			} else {
				require.NotNil(t, result)
				require.Equal(t, 1, result.ImageCount)
				require.Equal(t, 15, result.Usage.InputTokens)
				require.Equal(t, 25, result.Usage.OutputTokens)
				require.Equal(t, 25, result.Usage.ImageOutputTokens)
			}
			require.Equal(t, http.StatusOK, ginContext.GetInt(OpsUpstreamStatusCodeKey))
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, 1, calls)
			require.Equal(t, scenario.upstreamWire, recorder.Body.String(), "the read failure must preserve all drained raw bytes without adding an error event")
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, scenario.wantDispatchCount, "the pending usage frame has no blank line and must not dispatch")
			if scenario.wantImageCount > 0 {
				require.Equal(t, "image_generation.completed", dispatches[0].eventName)
				require.Equal(t, "aGVsbG8=", decodeImagesRejectionJSON(t, dispatches[0].data).Get("b64_json").String())
			}
			errorDispatch := dispatches[len(dispatches)-1]
			require.Equal(t, "error", errorDispatch.eventName)
			clientError := decodeImagesRejectionJSON(t, errorDispatch.data).Get("error")
			require.Equal(t, "invalid_prompt", clientError.Get("code").String())
			require.Equal(t, int64(503), clientError.Get("status_code").Int())
		})
	}
}

func TestForwardImagesAPIKeyOrdinaryJSONRemainsUnchanged(t *testing.T) {
	upstreamBody := "{\n  \"data\": [{\"b64_json\":\"aGVsbG8=\"}],\n  \"metadata\": {\"code\":\"invalid_prompt\",\"misalignment\":{\"keep\":true}}\n}\n"
	upstream := &httpUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(upstreamBody)),
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	body := []byte(`{"model":"gpt-image-2","prompt":"draw a cat"}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, newOpenAIImagesAPIKeyAccount(), body, parsed, "")

	require.NoError(t, err)
	require.Equal(t, 1, result.ImageCount)
	require.Equal(t, upstreamBody, recorder.Body.String())
}

func TestForwardImagesDirectRejectionAfterImageKeepsPartialUsageAndDoesNotReplay(t *testing.T) {
	upstreamStream := "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}\n\n" +
		"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_partial_images\",\"status\":\"failed\",\"error\":{\"code\":\"invalid_prompt\",\"type\":\"invalid_request_error\",\"message\":\"Temporary failure; retry\",\"status_code\":503},\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}}\n\n"
	calls := 0
	upstream := &codexModelsHTTPUpstreamStub{
		do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(upstreamStream)),
			}, nil
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	gateway.accountRepo = newImagesRejectionAccountRepo(t)
	body := []byte(`{"model":"gpt-image-2.5-sunburst","prompt":"draw two cats","n":2,"stream":true}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

	requireImagesRequestRejection(t, err, http.StatusServiceUnavailable, "invalid_prompt")
	require.NotNil(t, result, "an already generated image must remain available for partial billing")
	require.Equal(t, 1, result.ImageCount)
	require.Equal(t, 10, result.Usage.InputTokens)
	require.Equal(t, 20, result.Usage.OutputTokens)
	require.Equal(t, 20, result.Usage.ImageOutputTokens)
	require.Equal(t, 1, calls)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, http.StatusOK, ginContext.GetInt(OpsUpstreamStatusCodeKey))
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 2)
	require.Equal(t, "image_generation.completed", dispatches[0].eventName)
	require.Equal(t, "aGVsbG8=", decodeImagesRejectionJSON(t, dispatches[0].data).Get("b64_json").String())
	require.Equal(t, "response.failed", dispatches[1].eventName)
	terminal := decodeImagesRejectionJSON(t, dispatches[1].data)
	require.Equal(t, "invalid_prompt", terminal.Get("response.error.code").String())
	require.JSONEq(t, `{"input_tokens":10,"output_tokens":20}`, terminal.Get("response.usage").Raw)
}

func TestForwardImagesDirectCompleteRejectionReturnsBeforeUpstreamEOF(t *testing.T) {
	const forwardReturnTimeout = 5 * time.Second
	completedImageFrame := "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}\n\n"
	drivers := []struct {
		name                     string
		initialFrames            string
		dataIntervalSeconds      int
		keepaliveIntervalSeconds int
		wantStatus               int
		wantCode                 string
		wantImageCount           int
		wantDispatchCount        int
	}{
		{
			name:                     "synchronous reader returns rejection with reported usage",
			initialFrames:            "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_open_rejection\",\"status\":\"failed\",\"error\":{\"code\":\"cyber_policy\",\"message\":\"Prompt rejected\",\"misalignment\":{\"private\":\"private image policy review detail\"}},\"usage\":{\"input_tokens\":10,\"output_tokens\":20,\"output_tokens_details\":{\"image_tokens\":20}}}}\n\n",
			dataIntervalSeconds:      0,
			keepaliveIntervalSeconds: 0,
			wantStatus:               http.StatusBadRequest,
			wantCode:                 "cyber_policy",
			wantImageCount:           0,
			wantDispatchCount:        1,
		},
		{
			name:                     "asynchronous reader returns partial image and original rejection",
			initialFrames:            completedImageFrame + "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_open_partial_rejection\",\"status\":\"failed\",\"error\":{\"code\":\"invalid_prompt\",\"message\":\"Prompt rejected\",\"status_code\":503,\"misalignment\":{\"private\":\"private image policy review detail\"}},\"usage\":{\"input_tokens\":10,\"output_tokens\":20,\"output_tokens_details\":{\"image_tokens\":20}}}}\n\n",
			dataIntervalSeconds:      60,
			keepaliveIntervalSeconds: 10,
			wantStatus:               http.StatusServiceUnavailable,
			wantCode:                 "invalid_prompt",
			wantImageCount:           1,
			wantDispatchCount:        2,
		},
	}
	for _, driver := range drivers {
		t.Run(driver.name, func(t *testing.T) {
			responseBody := newImagesRejectionOpenResponseBody(driver.initialFrames)
			t.Cleanup(responseBody.releaseBlockedRead)
			calls := 0
			var upstreamPath string
			upstream := &codexModelsHTTPUpstreamStub{
				do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					upstreamPath = request.URL.Path
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       responseBody,
					}, nil
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			gateway.cfg.Gateway.ImageStreamDataIntervalTimeout = driver.dataIntervalSeconds
			gateway.cfg.Gateway.ImageStreamKeepaliveInterval = driver.keepaliveIntervalSeconds
			gateway.accountRepo = newImagesRejectionAccountRepo(t)
			body := []byte(`{"model":"gpt-image-2.5-sunburst","prompt":"draw two cats","n":2,"stream":true}`)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)
			type forwardOutcome struct {
				result *OpenAIForwardResult
				err    error
			}
			forwardFinished := make(chan forwardOutcome, 1)
			go func() {
				result, forwardErr := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")
				forwardFinished <- forwardOutcome{
					result: result,
					err:    forwardErr,
				}
			}()

			var outcome forwardOutcome
			select {
			case outcome = <-forwardFinished:
			case <-time.After(forwardReturnTimeout):
				responseBody.releaseBlockedRead()
				select {
				case <-forwardFinished:
				case <-time.After(forwardReturnTimeout):
					t.Fatal("ForwardImages did not stop after the test released the upstream read")
				}
				t.Fatal("ForwardImages waited for EOF after receiving a complete request rejection")
			}

			select {
			case <-responseBody.closed:
			default:
				t.Fatal("ForwardImages returned without closing the upstream response body")
			}
			requireImagesRequestRejection(t, outcome.err, driver.wantStatus, driver.wantCode)
			if driver.wantImageCount == 0 {
				require.Nil(t, outcome.result)
				mark := GetOpsCyberPolicy(ginContext)
				require.NotNil(t, mark)
				require.Equal(t, http.StatusOK, mark.UpstreamStatus)
				require.Equal(t, 10, mark.UpstreamInTok)
				require.Equal(t, 20, mark.UpstreamOutTok)
			} else {
				require.NotNil(t, outcome.result)
				require.Equal(t, driver.wantImageCount, outcome.result.ImageCount)
				require.Equal(t, 10, outcome.result.Usage.InputTokens)
				require.Equal(t, 20, outcome.result.Usage.OutputTokens)
				require.Equal(t, 20, outcome.result.Usage.ImageOutputTokens)
			}
			require.Equal(t, 1, calls)
			require.Equal(t, "/backend-api/codex/images/generations", upstreamPath)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, http.StatusOK, ginContext.GetInt(OpsUpstreamStatusCodeKey))
			dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
			require.Len(t, dispatches, driver.wantDispatchCount, "a completed rejection must not acquire a second error terminal while waiting for EOF")
			if driver.wantImageCount > 0 {
				require.Equal(t, "image_generation.completed", dispatches[0].eventName)
				require.Equal(t, "aGVsbG8=", decodeImagesRejectionJSON(t, dispatches[0].data).Get("b64_json").String())
			}
			terminalDispatch := dispatches[len(dispatches)-1]
			require.Equal(t, "response.failed", terminalDispatch.eventName)
			terminal := decodeImagesRejectionJSON(t, terminalDispatch.data)
			require.Equal(t, driver.wantCode, terminal.Get("response.error.code").String())
			require.Equal(t, int64(10), terminal.Get("response.usage.input_tokens").Int())
			require.Equal(t, int64(20), terminal.Get("response.usage.output_tokens").Int())
			require.False(t, terminal.Get("response.error.misalignment").Exists())
			require.NotContains(t, recorder.Body.String(), imagesRejectionReviewDetail)
		})
	}
}

func TestForwardImagesDirectReadFailureFlushesLatestUsageIntoPartialResult(t *testing.T) {
	completedImageFrame := "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}\n\n"
	failedFrameWithoutDelimiter := "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_partial_flush_usage\",\"status\":\"failed\",\"error\":{\"code\":\"invalid_prompt\",\"message\":\"Request denied after image output\",\"status_code\":503},\"usage\":{\"input_tokens\":15,\"output_tokens\":25,\"output_tokens_details\":{\"image_tokens\":25}}}}"
	calls := 0
	upstream := &codexModelsHTTPUpstreamStub{
		do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body: io.NopCloser(io.MultiReader(
					strings.NewReader(completedImageFrame),
					strings.NewReader(failedFrameWithoutDelimiter),
					&openAIImagesReadErrorBody{err: io.ErrUnexpectedEOF},
				)),
			}, nil
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	gateway.accountRepo = newImagesRejectionAccountRepo(t)
	body := []byte(`{"model":"gpt-image-2.5-sunburst","prompt":"draw two cats","n":2,"stream":true}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

	requireImagesRequestRejection(t, err, http.StatusServiceUnavailable, "invalid_prompt")
	require.NotNil(t, result)
	require.Equal(t, 1, result.ImageCount)
	require.Equal(t, 15, result.Usage.InputTokens)
	require.Equal(t, 25, result.Usage.OutputTokens)
	require.Equal(t, 25, result.Usage.ImageOutputTokens)
	require.Equal(t, 1, calls)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, http.StatusOK, ginContext.GetInt(OpsUpstreamStatusCodeKey))
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 2)
	require.Equal(t, "image_generation.completed", dispatches[0].eventName)
	require.Equal(t, "aGVsbG8=", decodeImagesRejectionJSON(t, dispatches[0].data).Get("b64_json").String())
	require.Equal(t, "response.failed", dispatches[1].eventName)
	terminal := decodeImagesRejectionJSON(t, dispatches[1].data)
	require.Equal(t, "invalid_prompt", terminal.Get("response.error.code").String())
	require.JSONEq(t, `{
		"input_tokens":15,
		"output_tokens":25,
		"output_tokens_details":{"image_tokens":25}
	}`, terminal.Get("response.usage").Raw)
}

func TestForwardImagesPendingOutputIsNotDeliveredOnFailure(t *testing.T) {
	const pendingImagePayload = `{
		"type": "response.output_item.done",
		"item": {
			"id": "ig_123",
			"type": "image_generation_call",
			"result": "ZmluYWw=",
			"revised_prompt": "draw a cat",
			"output_format": "png"
		}
	}`
	var pendingImageJSON bytes.Buffer
	require.NoError(t, json.Compact(&pendingImageJSON, []byte(pendingImagePayload)))
	pendingImageFrame := "data: " + pendingImageJSON.String() + "\n\n"
	tests := []struct {
		name                string
		failurePayload      string
		dataIntervalSeconds int
		expectedErrorCode   string
		expectFailover      bool
	}{
		{
			name: "explicit rejection returns without the pending image",
			failurePayload: `{
				"type": "response.failed",
				"response": {
					"status": "failed",
					"error": {
						"code": "invalid_prompt",
						"type": "invalid_request_error",
						"message": "Request rejected"
					}
				}
			}`,
			expectedErrorCode: "invalid_prompt",
		},
		{
			name: "recoverable server error retains failover before delivery",
			failurePayload: `{
				"type": "response.failed",
				"response": {
					"status": "failed",
					"error": {
						"code": "server_error",
						"type": "server_error",
						"message": "Image backend unavailable",
						"status_code": 503
					}
				}
			}`,
			dataIntervalSeconds: 60,
			expectedErrorCode:   "server_error",
			expectFailover:      true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var failureJSON bytes.Buffer
			require.NoError(t, json.Compact(&failureJSON, []byte(test.failurePayload)))
			failureFrame := "event: response.failed\ndata: " + failureJSON.String() + "\n\n"
			calls := 0
			upstream := &codexModelsHTTPUpstreamStub{
				do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
					calls++
					require.Equal(t, "/backend-api/codex/responses", request.URL.Path)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header: http.Header{
							"Content-Type": {"text/event-stream"},
							"X-Request-Id": {"pending-image-failure"},
						},
						Body: io.NopCloser(strings.NewReader(pendingImageFrame + failureFrame)),
					}, nil
				},
			}
			gateway := newOpenAIImagesTestService(upstream)
			gateway.cfg.Gateway.ImageStreamDataIntervalTimeout = test.dataIntervalSeconds
			body := []byte(`{"model":"gpt-image-1","prompt":"draw a cat","stream":true}`)
			ginContext, recorder := newOpenAIImagesTestContext(t, body)
			parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
			require.NoError(t, err)
			account := openAITokenSourceAccount()

			result, err := gateway.ForwardImages(context.Background(), ginContext, account, body, parsed, "")

			require.Nil(t, result, "a pending complete image must not create a billable result when the stream fails")
			require.Equal(t, 1, calls)
			require.NotContains(t, recorder.Body.String(), "image_generation.completed")
			require.NotContains(t, recorder.Body.String(), "ZmluYWw=")
			var resultSource *OpenAIResultSource
			if test.expectFailover {
				var failover *UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.Equal(t, http.StatusBadGateway, failover.StatusCode)
				require.Equal(t, test.expectedErrorCode, gjson.GetBytes(failover.ResponseBody, "error.code").String())
				require.Equal(t, "pending-image-failure", failover.ResponseHeaders.Get("X-Request-Id"))
				require.False(t, ginContext.Writer.Written())
				require.Empty(t, recorder.Body.String())
				resultSource = failover.ResultSource
			} else {
				rejection := requireImagesRequestRejection(t, err, http.StatusBadRequest, test.expectedErrorCode)
				resultSource = rejection.ResultSource()
				dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
				require.Len(t, dispatches, 1)
				require.Equal(t, "error", dispatches[0].eventName)
				require.Equal(t, test.expectedErrorCode, decodeImagesRejectionJSON(t, dispatches[0].data).Get("error.code").String())
			}
			require.NotNil(t, resultSource)
			require.Equal(t, account.ID, resultSource.Selected.ID)
			require.Equal(t, account.GetOpenAIAccessToken(), resultSource.Credential.GetOpenAIAccessToken())
		})
	}
}

func TestForwardImagesPendingOutputIsDeliveredAtSuccessfulEOF(t *testing.T) {
	const pendingImagePayload = `{
		"type": "response.output_item.done",
		"item": {
			"id": "ig_123",
			"type": "image_generation_call",
			"result": "ZmluYWw=",
			"revised_prompt": "draw a cat",
			"output_format": "png"
		}
	}`
	var pendingImageJSON bytes.Buffer
	require.NoError(t, json.Compact(&pendingImageJSON, []byte(pendingImagePayload)))
	pendingImageFrame := "data: " + pendingImageJSON.String() + "\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(pendingImageFrame)),
	}}
	gateway := newOpenAIImagesTestService(upstream)
	body := []byte(`{"model":"gpt-image-1","prompt":"draw a cat","stream":true}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, result.ImageCount)
	dispatches := readImagesRejectionSSEDispatches(t, recorder.Body.String())
	require.Len(t, dispatches, 1)
	require.Equal(t, "image_generation.completed", dispatches[0].eventName)
	require.Equal(t, "ZmluYWw=", decodeImagesRejectionJSON(t, dispatches[0].data).Get("b64_json").String())
}

func TestForwardImagesBufferedResponseKeepsImageAndUsageAfterLateFailedEvent(t *testing.T) {
	failedPayload := `{"type":"response.failed","response":{"id":"resp_buffered_image_then_failed","status":"failed","error":{"code":"cyber_policy","message":"Request blocked after image output","misalignment":{"private":"private image policy review detail"}},"usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"image_tokens":20}}}}`
	upstreamStream := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_buffered_image_then_failed\",\"created_at\":1710000000}}\n\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"img_buffered_result\",\"type\":\"image_generation_call\",\"result\":\"aGVsbG8=\"}}\n\n" +
		"event: response.failed\ndata: " + failedPayload + "\n\n"
	calls := 0
	upstream := &codexModelsHTTPUpstreamStub{
		do: func(request *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			calls++
			require.Equal(t, "/backend-api/codex/responses", request.URL.Path)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": {"text/event-stream"},
					"X-Request-Id": {"req_buffered_image_then_failed"},
				},
				Body: io.NopCloser(strings.NewReader(upstreamStream)),
			}, nil
		},
	}
	gateway := newOpenAIImagesTestService(upstream)
	gateway.accountRepo = newImagesRejectionAccountRepo(t)
	body := []byte(`{"model":"gpt-image-1","prompt":"draw a cat"}`)
	ginContext, recorder := newOpenAIImagesTestContext(t, body)
	parsed, err := gateway.ParseOpenAIImagesRequest(ginContext, body)
	require.NoError(t, err)

	result, err := gateway.ForwardImages(context.Background(), ginContext, directImagesTestAccount(), body, parsed, "")

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, result.ImageCount)
	require.Equal(t, 10, result.Usage.InputTokens)
	require.Equal(t, 20, result.Usage.OutputTokens)
	require.Equal(t, 20, result.Usage.ImageOutputTokens)
	require.Equal(t, "req_buffered_image_then_failed", result.RequestID)
	require.Equal(t, 1, calls)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Result().Header.Get("Content-Type"), "application/json")
	clientResponse := decodeImagesRejectionJSON(t, recorder.Body.String())
	require.JSONEq(t, `{
		"created":1710000000,
		"data":[{"b64_json":"aGVsbG8="}],
		"model":"gpt-image-1"
	}`, clientResponse.Raw)
	require.False(t, clientResponse.Get("error").Exists())
	require.NotContains(t, recorder.Body.String(), imagesRejectionReviewDetail)
	mark := GetOpsCyberPolicy(ginContext)
	require.NotNil(t, mark)
	require.Equal(t, "cyber_policy", mark.Code)
	require.Equal(t, "Request blocked after image output", mark.Message)
	require.Equal(t, http.StatusOK, mark.UpstreamStatus)
	require.Equal(t, 10, mark.UpstreamInTok)
	require.Equal(t, 20, mark.UpstreamOutTok)
	require.Equal(t, failedPayload, mark.Body)
}
