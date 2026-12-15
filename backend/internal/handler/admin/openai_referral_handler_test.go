//go:build unit

package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type referralHandlerStub struct {
	query              func(context.Context) (*service.OpenAIReferralEligibility, error)
	cache              func(context.Context, *service.OpenAIReferralEligibility) error
	eligibility        *service.OpenAIReferralEligibility
	queryErr, cacheErr error
	input              service.OpenAIReferralSendRequest
	cached             *service.OpenAIReferralEligibility
	sends              int
}

func (s *referralHandlerStub) QueryReferralEligibility(ctx context.Context, _ int64) (*service.OpenAIReferralEligibility, error) {
	if s.query != nil {
		return s.query(ctx)
	}
	return s.eligibility, s.queryErr
}
func (s *referralHandlerStub) CacheReferralSnapshot(ctx context.Context, _ int64, e *service.OpenAIReferralEligibility) error {
	if s.cache != nil {
		return s.cache(ctx, e)
	}
	s.cached = e
	return s.cacheErr
}
func (s *referralHandlerStub) SendReferralInvite(_ context.Context, _ int64, input service.OpenAIReferralSendRequest) (*service.OpenAIReferralSendResult, error) {
	s.sends++
	s.input = input
	return &service.OpenAIReferralSendResult{Email: input.Email, Sent: true}, nil
}

func referralHandlerRequest(t *testing.T, stub *referralHandlerStub, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &OpenAIOAuthHandler{referralService: stub}
	router := gin.New()
	router.POST("/:id/referrals/refresh", h.RefreshReferrals)
	router.POST("/:id/referrals/invite", h.SendReferralInvite)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec
}

func TestOpenAIReferralHandlerRefresh(t *testing.T) {
	count := 2
	stub := &referralHandlerStub{eligibility: &service.OpenAIReferralEligibility{ShouldShow: true, AvailableInvites: &count}, cacheErr: errors.New("cache failed")}
	rec := referralHandlerRequest(t, stub, "/100/referrals/refresh", "")
	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		Data openAIReferralRefreshResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, 2, *body.Data.Eligibility.AvailableInvites)
	require.False(t, body.Data.CachePersisted)
	require.Zero(t, stub.sends)
}

func TestOpenAIReferralHandlerSentSurvivesRefreshFailure(t *testing.T) {
	stub := &referralHandlerStub{queryErr: errors.New("upstream timed out")}
	rec := referralHandlerRequest(t, stub, "/100/referrals/invite", `{"email":"friend@example.com","program_id":"codex_referral_consumer","confirmed":true}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		Data openAIReferralSendResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.True(t, body.Data.Sent)
	require.Equal(t, "friend@example.com", body.Data.Email)
	require.True(t, body.Data.RefreshFailed)
	require.True(t, body.Data.CachePersisted)
	require.NotNil(t, stub.cached, "the completed send must provide its source for stale snapshot invalidation")
	require.True(t, stub.input.Confirmed)
	require.Equal(t, 1, stub.sends)
}

func TestOpenAIReferralHandlerCachesFailedAttemptWithoutReturningIt(t *testing.T) {
	failedAttempt := &service.OpenAIReferralEligibility{
		ProgramID: "codex_referral_consumer",
	}
	stub := &referralHandlerStub{
		eligibility: failedAttempt,
		queryErr:    errors.New("upstream unavailable"),
	}
	rec := referralHandlerRequest(t, stub, "/100/referrals/invite", `{
		"email": "friend@example.com",
		"program_id": "codex_referral_consumer",
		"confirmed": true
	}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		Data openAIReferralSendResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.True(t, body.Data.Sent)
	require.True(t, body.Data.RefreshFailed)
	require.True(t, body.Data.CachePersisted)
	require.Nil(t, body.Data.Eligibility)
	require.Equal(t, failedAttempt, stub.cached, "the failed attempt contents must reach conditional cache invalidation")
}

func TestScopedAdminReferralSnapshotProjection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	capacity := 3
	eligibility := &service.OpenAIReferralEligibility{
		ShouldShow:            true,
		RemainingSendCapacity: &capacity,
		AvailableInvites:      &capacity,
		Title:                 "PRIVATE_TEXT",
		Description:           "PRIVATE_TEXT",
		Rules:                 []string{"PRIVATE_TEXT"},
		Grants:                []service.OpenAIReferralGrant{{Recipient: "PRIVATE_RECIPIENT"}},
	}
	stub := &referralHandlerStub{eligibility: eligibility}
	accounts := &scopedStatisticsAccounts{accounts: map[int64]*service.Account{
		1: {
			ID:       1,
			Platform: "openai",
			Type:     "oauth",
			GroupIDs: []int64{1},
		},
	}}
	h := &OpenAIOAuthHandler{
		adminService:    accounts,
		referralService: stub,
	}
	router := gin.New()
	router.Use(func(c *gin.Context) { statisticsContext(c, "openai.referrals.read") })
	router.POST("/:id/referrals/refresh", h.RefreshReferrals)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/1/referrals/refresh", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), "PRIVATE")
	require.Contains(t, rec.Body.String(), `"available_invites":3`)
	require.NotNil(t, stub.cached)
	require.Empty(t, stub.cached.Title)
	require.Empty(t, stub.cached.Description)
	require.Nil(t, stub.cached.Rules)
	require.Nil(t, stub.cached.Grants)
	require.Equal(t, "PRIVATE_TEXT", eligibility.Title, "restricting the DTO must not mutate the query result")
}

func TestOpenAIReferralHandlerRejectsInvalidInput(t *testing.T) {
	stub := &referralHandlerStub{}
	for _, path := range []string{"/invalid/referrals/invite", "/0/referrals/invite", "/100/referrals/invite"} {
		rec := referralHandlerRequest(t, stub, path, "not-json")
		require.Equal(t, http.StatusBadRequest, rec.Code)
	}
	require.Zero(t, stub.sends)
}

func TestOpenAIReferralHandlerInvalidatesCacheAfterRefreshDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cached := false
		stub := &referralHandlerStub{
			query: func(ctx context.Context) (*service.OpenAIReferralEligibility, error) {
				<-ctx.Done()
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				return nil, ctx.Err()
			},
			cache: func(ctx context.Context, e *service.OpenAIReferralEligibility) error {
				require.NoError(t, ctx.Err(), "cache invalidation needs a fresh deadline")
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.Equal(t, 3*time.Second, time.Until(deadline))
				require.NotNil(t, e, "the completed send must provide its source after the refresh deadline")
				cached = true
				return nil
			},
		}
		rec := referralHandlerRequest(t, stub, "/100/referrals/invite", `{"email":"friend@example.com","program_id":"codex_referral_consumer","confirmed":true}`)
		require.Equal(t, http.StatusOK, rec.Code)
		var body struct {
			Data openAIReferralSendResponse `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.True(t, cached)
		require.True(t, body.Data.Sent)
		require.True(t, body.Data.RefreshFailed)
		require.True(t, body.Data.CachePersisted)
		require.Equal(t, 1, stub.sends)
	})
}
