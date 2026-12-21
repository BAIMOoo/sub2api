//go:build unit

package handler

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type imagesBillingCaptureUpstream struct {
	sessions []string
}

func (u *imagesBillingCaptureUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.sessions = append(u.sessions, req.Header.Get("Session-Id"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"image-billing-test"}},
		Body:       io.NopCloser(strings.NewReader(`{"created":1710000000,"data":[{"b64_json":"aGVsbG8="}],"usage":{"input_tokens":10,"output_tokens":20}}`)),
	}, nil
}

func (u *imagesBillingCaptureUpstream) DoWithTLS(req *http.Request, proxy string, id int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, id, concurrency)
}

func TestOpenAIGatewayHandlerImages_MultipartBillingHashPreserved(t *testing.T) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("model", "gpt-image-2"))
	require.NoError(t, w.WriteField("prompt", "风格: 写实\n细节: 清晰"))
	require.NoError(t, w.WriteField("size", "1024x1024"))
	part, err := w.CreateFormFile("image", "source.png")
	require.NoError(t, err)
	_, err = part.Write([]byte("image data"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(body.Bytes()))
	c.Request.Header.Set("Content-Type", w.FormDataContentType())
	parsed, err := (&service.OpenAIGatewayService{}).ParseOpenAIImagesRequest(c, body.Bytes())
	require.NoError(t, err)
	require.True(t, parsed.Multipart)
	require.Equal(t, "openai-images|/v1/images/edits|gpt-image-2|1024x1024|风格: 写实\n细节: 清晰", parsed.StickySessionSeed())
	wantHash := "be0a03a5a104238b51f11f72447ec8bac0c3eaf44e49671084e97b457a53a443"
	require.Equal(t, wantHash, openAIImagesRequestPayloadHash(body.Bytes(), parsed))

	upstream := &imagesBillingCaptureUpstream{}
	billingRepo := &compatStreamUsageBillingRepo{}
	usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 2)}
	account := newOpenAIImagesSizeRoutingAccount(1, "1K")
	accountRepo := openAIImagesSizeRoutingAccountRepo{openAIImagesFailoverAccountRepo{accounts: []service.Account{account}}}
	eligibilityConfig := &config.Config{RunMode: config.RunModeSimple}
	billingConfig := &config.Config{}
	billingCache := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, eligibilityConfig, nil)
	t.Cleanup(billingCache.Stop)
	gateway := service.NewOpenAIGatewayService(
		accountRepo, usageRepo, billingRepo, nil, nil, nil, nil, billingConfig,
		nil, nil, service.NewBillingService(billingConfig, nil), nil, nil, upstream,
		&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
	)
	handler := NewOpenAIGatewayHandler(
		gateway, service.NewConcurrencyService(nil), billingCache,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, eligibilityConfig),
		nil, nil, nil, nil, eligibilityConfig,
	)
	groupID, zeroPrice := int64(3142), 0.0
	apiKey := &service.APIKey{
		ID: 99, UserID: 100, GroupID: &groupID,
		Group: &service.Group{ID: groupID, AllowImageGeneration: true, RateMultiplier: 1, ImagePrice1K: &zeroPrice},
		User:  &service.User{ID: 100},
	}
	for range 2 {
		rec := httptest.NewRecorder()
		requestContext, _ := gin.CreateTestContext(rec)
		requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", bytes.NewReader(body.Bytes()))
		requestContext.Request.Header.Set("Content-Type", w.FormDataContentType())
		requestContext.Set(string(middleware2.ContextKeyAPIKey), apiKey)
		requestContext.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: 100})
		handler.Images(requestContext)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	require.Len(t, upstream.sessions, 2)
	require.NotEmpty(t, upstream.sessions[0])
	require.NotEqual(t, upstream.sessions[0], upstream.sessions[1])
	billingRepo.mu.Lock()
	defer billingRepo.mu.Unlock()
	require.Len(t, billingRepo.commands, 2)
	for _, command := range billingRepo.commands {
		require.Equal(t, wantHash, command.RequestPayloadHash)
	}
}
