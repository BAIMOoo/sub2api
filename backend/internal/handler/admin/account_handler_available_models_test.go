package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type availableModelsAdminService struct {
	*stubAdminService
	account service.Account
}

func (s *availableModelsAdminService) GetAccount(_ context.Context, id int64) (*service.Account, error) {
	if s.account.ID == id {
		acc := s.account
		return &acc, nil
	}
	return s.stubAdminService.GetAccount(context.Background(), id)
}

func setupAvailableModelsRouter(adminSvc service.AdminService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	handler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router.GET("/api/v1/admin/accounts/:id/models", handler.GetAvailableModels)
	return router
}

type syncUpstreamHTTPUpstream struct {
	resp      *http.Response
	responses []*http.Response
	err       error
}

func (u *syncUpstreamHTTPUpstream) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	if u.err != nil {
		return nil, u.err
	}
	if len(u.responses) > 0 {
		resp := u.responses[0]
		u.responses = u.responses[1:]
		return resp, nil
	}
	return u.resp, nil
}

func (u *syncUpstreamHTTPUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func setupSyncUpstreamModelsRouter(adminSvc service.AdminService, upstream service.HTTPUpstream) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	accountTestSvc := service.NewAccountTestService(
		nil,
		nil,
		nil,
		nil,
		nil,
		upstream,
		&config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
		nil,
	)
	handler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, accountTestSvc, nil, nil, nil, nil, nil)
	router.POST("/api/v1/admin/accounts/:id/models/sync-upstream", handler.SyncUpstreamModels)
	router.POST("/api/v1/admin/accounts/models/sync-upstream-preview", handler.SyncUpstreamModelsPreview)
	return router
}

func TestAccountHandlerGetAvailableModels_GrokUsesXAIModels(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       44,
			Name:     "grok-oauth",
			Platform: service.PlatformGrok,
			Type:     service.AccountTypeOAuth,
			Status:   service.StatusActive,
			Credentials: map[string]any{
				"model_mapping": map[string]any{
					"grok-4.3": "grok-4.3",
				},
			},
		},
	}
	router := setupAvailableModelsRouter(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/44/models", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Data, 1)
	require.Equal(t, "grok-4.3", resp.Data[0].ID)
}

func TestAccountHandlerGetAvailableModels_GrokDefaultsToXAIModelsWithoutMapping(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       45,
			Name:     "grok-oauth-defaults",
			Platform: service.PlatformGrok,
			Type:     service.AccountTypeOAuth,
			Status:   service.StatusActive,
		},
	}
	router := setupAvailableModelsRouter(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/45/models", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Data)

	var ids []string
	for _, model := range resp.Data {
		id := model.ID
		ids = append(ids, id)
		require.NotContains(t, strings.ToLower(id), "claude")
	}
	require.Contains(t, ids, "grok-4.3")
	require.Contains(t, ids, "grok-build-0.1")
}

func TestAccountHandlerGetAvailableModels_OpenAIOAuthUsesExplicitModelMapping(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       42,
			Name:     "openai-oauth",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeOAuth,
			Status:   service.StatusActive,
			Credentials: map[string]any{
				"model_mapping": map[string]any{
					"gpt-5": "gpt-5.1",
				},
			},
		},
	}
	router := setupAvailableModelsRouter(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/42/models", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Len(t, resp.Data, 1)
	require.Equal(t, "gpt-5", resp.Data[0].ID)
}

func TestAccountHandlerGetAvailableModels_OpenAIOAuthPassthroughFallsBackToDefaults(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       43,
			Name:     "openai-oauth-passthrough",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeOAuth,
			Status:   service.StatusActive,
			Credentials: map[string]any{
				"model_mapping": map[string]any{
					"gpt-5": "gpt-5.1",
				},
			},
			Extra: map[string]any{
				"openai_passthrough": true,
			},
		},
	}
	router := setupAvailableModelsRouter(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/43/models", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Data)
	require.NotEqual(t, "gpt-5", resp.Data[0].ID)
}

func TestAccountHandlerGetAvailableModels_OpenAIAPIKeyDefaultsToConcreteGPT56Sol(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       46,
			Name:     "openai-apikey",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeAPIKey,
			Status:   service.StatusActive,
			Credentials: map[string]any{
				"api_key": "test-key",
			},
		},
	}
	router := setupAvailableModelsRouter(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/46/models", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Data)
	require.Equal(t, "gpt-5.6-sol", resp.Data[0].ID)
}

func TestAccountHandlerGetAvailableModels_OpenAISparkShadowReturnsMappingModels(t *testing.T) {
	parentID := int64(100)
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:              44,
			Name:            "openai-spark-shadow",
			Platform:        service.PlatformOpenAI,
			Type:            service.AccountTypeOAuth,
			Status:          service.StatusActive,
			ParentAccountID: &parentID,
			QuotaDimension:  service.QuotaDimensionSpark,
			Credentials: map[string]any{
				"model_mapping": map[string]any{
					"gpt-5.3-codex-spark": "gpt-5.3-codex-spark",
				},
			},
		},
	}
	router := setupAvailableModelsRouter(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/44/models", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	ids := make([]string, 0, len(resp.Data))
	for _, m := range resp.Data {
		ids = append(ids, m.ID)
	}
	require.ElementsMatch(t, []string{
		"gpt-5.3-codex-spark",
	}, ids, "影子可用模型由 model_mapping 派生（非写死）")
}

func TestAccountHandlerGetAvailableModels_GeminiGoogleOneUsesConservativeCatalog(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       45,
			Name:     "google-one",
			Platform: service.PlatformGemini,
			Type:     service.AccountTypeOAuth,
			Status:   service.StatusActive,
			Credentials: map[string]any{
				"oauth_type": "google_one",
			},
		},
	}
	router := setupAvailableModelsRouter(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/45/models", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	ids := make([]string, 0, len(resp.Data))
	for _, model := range resp.Data {
		ids = append(ids, model.ID)
	}
	require.ElementsMatch(t, []string{"gemini-2.0-flash", "gemini-2.5-flash", "gemini-2.5-pro"}, ids)
	require.NotContains(t, ids, "gemini-3.5-flash")
	require.NotContains(t, ids, "gemini-2.5-flash-image")
}

func TestAccountHandlerGetAvailableModels_Antigravity(t *testing.T) {
	defaults := antigravity.DefaultModels()
	known := defaults[0]
	custom := antigravity.ClaudeModel{ID: "claude-custom-alias", Type: "model", DisplayName: "claude-custom-alias"}
	cases := []struct {
		name        string
		credentials map[string]any
		want        []antigravity.ClaudeModel
	}{
		{name: "nil credentials", want: defaults},
		{name: "missing mapping", credentials: map[string]any{}, want: defaults},
		{name: "empty JSON mapping", credentials: map[string]any{"model_mapping": map[string]any{}}, want: defaults},
		{name: "empty string mapping", credentials: map[string]any{"model_mapping": map[string]string{}}, want: defaults},
		{name: "blank key", credentials: map[string]any{"model_mapping": map[string]any{" ": "upstream-model"}}, want: defaults},
		{name: "wildcard only falls back to defaults", credentials: map[string]any{"model_mapping": map[string]any{"claude-*": "claude-sonnet-4-6", "gemini-3*": "gemini-3-flash"}}, want: defaults},
		{name: "JSON mapping keys and metadata skips wildcards", credentials: map[string]any{"model_mapping": map[string]any{
			known.ID: known.ID, custom.ID: "upstream-model", "claude-*": "claude-sonnet-4-6",
		}}, want: []antigravity.ClaudeModel{custom, known}},
		{name: "string mapping keys and metadata skips wildcards", credentials: map[string]any{"model_mapping": map[string]string{
			known.ID: known.ID, custom.ID: "upstream-model", "gemini-*": "gemini-3-flash",
		}}, want: []antigravity.ClaudeModel{custom, known}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, accountType := range []string{service.AccountTypeOAuth, service.AccountTypeAPIKey} {
				t.Run(accountType, func(t *testing.T) {
					svc := &availableModelsAdminService{
						stubAdminService: newStubAdminService(),
						account:          service.Account{ID: 51, Platform: service.PlatformAntigravity, Type: accountType, Credentials: tc.credentials},
					}
					rec := httptest.NewRecorder()
					setupAvailableModelsRouter(svc).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/51/models", nil))
					require.Equal(t, http.StatusOK, rec.Code)
					var resp struct {
						Data []antigravity.ClaudeModel `json:"data"`
					}
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					require.Equal(t, tc.want, resp.Data)
				})
			}
		})
	}
}

func TestAccountHandlerSyncUpstreamModels_ConfigErrorReturnsBadRequest(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       44,
			Name:     "openai-apikey-missing-key",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeAPIKey,
			Status:   service.StatusActive,
			Credentials: map[string]any{
				"base_url": "https://openai.example.com/v1",
			},
		},
	}
	router := setupSyncUpstreamModelsRouter(svc, &syncUpstreamHTTPUpstream{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/44/models/sync-upstream", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "No OpenAI API key is available")
}

func TestAccountHandlerSyncUpstreamModelsReturnsCapabilityMetadata(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID: 48, Name: "custom-openai", Platform: service.PlatformOpenAI,
			Type: service.AccountTypeAPIKey, Status: service.StatusActive,
			Credentials: map[string]any{"api_key": "key", "base_url": "https://provider.example/v1"},
		},
	}
	upstream := &syncUpstreamHTTPUpstream{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"models":[{
			"id":"custom-thinking-model",
			"reasoning":true,
			"default_reasoning_level":"high",
			"supported_reasoning_levels":["low","high"],
			"input_modalities":["text","image"],
			"context_window":256000
		}]}`)),
	}}
	router := setupSyncUpstreamModelsRouter(svc, upstream)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/48/models/sync-upstream", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp struct {
		Data service.UpstreamModelCatalog `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, []string{"custom-thinking-model"}, resp.Data.Models)
	metadata := resp.Data.Metadata["custom-thinking-model"]
	require.NotNil(t, metadata.Reasoning)
	require.True(t, *metadata.Reasoning)
	require.Equal(t, []string{"low", "high"}, metadata.SupportedReasoningLevels)
	require.Equal(t, []string{"text", "image"}, metadata.InputModalities)
}

// Scenario: 创建账号 preview 将具体 mapping 传给 404/405 配置回退。
func TestAccountHandlerSyncUpstreamModelsPreviewUsesProvidedModelMapping(t *testing.T) {
	upstream := &syncUpstreamHTTPUpstream{responses: []*http.Response{
		{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"not found"}`)),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{
				"configured-provider": {
					"api": "https://provider.example/v1",
					"models": {
						"glm-5.3": {
							"id": "glm-5.3",
							"reasoning": true,
							"reasoning_options": [{"type":"effort","values":["low","high"]}],
							"modalities": {"input":["text"],"output":["text"]},
							"limit": {"context":1000000,"output":131072}
						}
					}
				}
			}`)),
		},
	}}
	router := setupSyncUpstreamModelsRouter(newStubAdminService(), upstream)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/admin/accounts/models/sync-upstream-preview",
		strings.NewReader(`{
			"platform":"openai",
			"type":"apikey",
			"base_url":"https://provider.example/v1",
			"api_key":"key",
			"model_mapping":{"public-glm":"glm-5.3"}
		}`),
	)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp struct {
		Data service.UpstreamModelCatalog `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, []string{"glm-5.3"}, resp.Data.Models)
	require.Equal(t, []string{"low", "high"}, resp.Data.Metadata["glm-5.3"].SupportedReasoningLevels)
}

func TestAccountHandlerSyncUpstreamModels_UpstreamErrorDoesNotExposeBody(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       45,
			Name:     "openai-apikey-upstream-error",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeAPIKey,
			Status:   service.StatusActive,
			Credentials: map[string]any{
				"api_key":  "openai-key",
				"base_url": "https://openai.example.com/v1",
			},
		},
	}
	upstream := &syncUpstreamHTTPUpstream{resp: &http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":"SECRET_TOKEN should not be exposed"}`)),
	}}
	router := setupSyncUpstreamModelsRouter(svc, upstream)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/45/models/sync-upstream", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Contains(t, rec.Body.String(), "Upstream model list request failed with HTTP 502")
	require.NotContains(t, rec.Body.String(), "SECRET_TOKEN")
}

// Scenario: 能力补全失败显示部分成功。
func TestAccountHandlerSyncUpstreamModels_MetadataEnrichmentFailureReturnsWarning(t *testing.T) {
	svc := &availableModelsAdminService{
		stubAdminService: newStubAdminService(),
		account: service.Account{
			ID:       46,
			Name:     "opencode-id-only-model-list",
			Platform: service.PlatformOpenAI,
			Type:     service.AccountTypeAPIKey,
			Status:   service.StatusActive,
			Credentials: map[string]any{
				"api_key":  "opencode-key",
				"base_url": "https://opencode.ai/zen/v1",
			},
		},
	}
	upstream := &syncUpstreamHTTPUpstream{responses: []*http.Response{
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"x-preview-f-free"}]}`)),
		},
		{
			StatusCode: http.StatusBadGateway,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"registry unavailable"}`)),
		},
	}}
	router := setupSyncUpstreamModelsRouter(svc, upstream)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/46/models/sync-upstream", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp struct {
		Data struct {
			Models   []string `json:"models"`
			Warnings []struct {
				Code string `json:"code"`
			} `json:"warnings"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, []string{"x-preview-f-free"}, resp.Data.Models)
	require.Len(t, resp.Data.Warnings, 1)
	require.Equal(t, "upstream_model_metadata_incomplete", resp.Data.Warnings[0].Code)
}

func TestAccountHandlerGetAvailableModels_TypeSafeOnlyReturnsJev(t *testing.T) {
	for _, credentials := range []map[string]any{
		{"api_key": "ts-secret"},
		{"api_key": "ts-secret", "model_mapping": map[string]any{"jev-latest": "jev-latest"}},
	} {
		svc := &availableModelsAdminService{
			stubAdminService: newStubAdminService(),
			account: service.Account{
				ID:          46,
				Name:        "typesafe",
				Platform:    service.PlatformTypeSafe,
				Type:        service.AccountTypeAPIKey,
				Status:      service.StatusActive,
				Credentials: credentials,
			},
		}
		router := setupAvailableModelsRouter(svc)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/46/models", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Data, 1)
		require.Equal(t, "jev-latest", resp.Data[0].ID)
	}
}

type routedSyncUpstream struct {
	registryPayload string
	modelResponses  []*http.Response
}

func (u *routedSyncUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if strings.Contains(req.URL.Host, "models.dev") {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(u.registryPayload)),
		}, nil
	}
	if len(u.modelResponses) == 0 {
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"unexpected extra call"}`)),
		}, nil
	}
	resp := u.modelResponses[0]
	u.modelResponses = u.modelResponses[1:]
	return resp, nil
}

func (u *routedSyncUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

type sharedStateAccountRepo struct {
	service.AdminAccountRepository
	mu       sync.Mutex
	accounts map[int64]*service.Account
}

func newSharedStateAccountRepo(accs ...*service.Account) *sharedStateAccountRepo {
	r := &sharedStateAccountRepo{
		accounts: make(map[int64]*service.Account, len(accs)),
	}
	for _, acc := range accs {
		r.accounts[acc.ID] = deepCloneHandlerAccount(acc)
	}
	return r
}

func deepCloneHandlerAccount(acc *service.Account) *service.Account {
	if acc == nil {
		return nil
	}
	raw, err := json.Marshal(acc)
	if err != nil {
		panic(err)
	}
	var out service.Account
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}
	return &out
}

func (r *sharedStateAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	acc, ok := r.accounts[id]
	if !ok {
		return nil, service.ErrAccountNotFound
	}
	return deepCloneHandlerAccount(acc), nil
}

func (r *sharedStateAccountRepo) Update(ctx context.Context, account *service.Account) error {
	return r.UpdateWithAccountBillingSettings(ctx, account, nil, nil, account.RateMultiplier)
}

func (r *sharedStateAccountRepo) UpdateWithAccountBillingSettings(
	_ context.Context,
	account *service.Account,
	_ *bool,
	_ *bool,
	_ *float64,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.accounts[account.ID]
	if !ok {
		return service.ErrAccountNotFound
	}
	next := deepCloneHandlerAccount(account)
	if next.Extra == nil {
		next.Extra = map[string]any{}
	}
	delete(next.Extra, service.UpstreamModelMetadataExtraKey)
	if meta, exists := current.Extra[service.UpstreamModelMetadataExtraKey]; exists {
		raw, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		var clonedMeta any
		if err := json.Unmarshal(raw, &clonedMeta); err != nil {
			return err
		}
		next.Extra[service.UpstreamModelMetadataExtraKey] = clonedMeta
	}
	r.accounts[account.ID] = deepCloneHandlerAccount(next)
	return nil
}

func (r *sharedStateAccountRepo) UpdateExtra(_ context.Context, id int64, updates map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.accounts[id]
	if !ok {
		return service.ErrAccountNotFound
	}
	if current.Extra == nil {
		current.Extra = map[string]any{}
	}
	raw, err := json.Marshal(updates)
	if err != nil {
		return err
	}
	var cloned map[string]any
	if err := json.Unmarshal(raw, &cloned); err != nil {
		return err
	}
	for k, v := range cloned {
		current.Extra[k] = v
	}
	return nil
}

func (r *sharedStateAccountRepo) ClearError(_ context.Context, _ int64) error     { return nil }
func (r *sharedStateAccountRepo) ClearRateLimit(_ context.Context, _ int64) error { return nil }
func (r *sharedStateAccountRepo) ClearAntigravityQuotaScopes(_ context.Context, _ int64) error {
	return nil
}
func (r *sharedStateAccountRepo) ClearModelRateLimits(_ context.Context, _ int64) error { return nil }
func (r *sharedStateAccountRepo) ClearTempUnschedulable(_ context.Context, _ int64) error {
	return nil
}
func (r *sharedStateAccountRepo) ListShadowsByParent(_ context.Context, _ int64) ([]*service.Account, error) {
	return nil, nil
}

func (r *sharedStateAccountRepo) snapshot(id int64) *service.Account {
	r.mu.Lock()
	defer r.mu.Unlock()
	return deepCloneHandlerAccount(r.accounts[id])
}

func TestAccountHandlerSyncUpstreamAndUpdatePreservesGPTImageMappings(t *testing.T) {
	makeExpectedSevenMappings := func() map[string]any {
		return map[string]any{
			"gpt-5.4":                "gpt-5.4",
			"img-custom":             "gpt-image-2",
			"gpt-image-1":            "gpt-image-1",
			"gpt-image-1.5":          "gpt-image-1.5",
			"gpt-image-2":            "gpt-image-2",
			"gpt-image-2.5-flare":    "gpt-image-2.5-flare",
			"gpt-image-2.5-sunburst": "gpt-image-2.5-sunburst",
			"gpt-image-2.6-flare":    "gpt-image-2.6-flare",
			"gpt-image-2.6-sunburst": "gpt-image-2.6-sunburst",
		}
	}
	initialCompact := map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}
	initialMeta := map[string]any{
		"source": "upstream",
		"models": map[string]any{
			"gpt-5.4": map[string]any{
				"id":                     "gpt-5.4",
				"display_name":           "GPT-5.4 Seed",
				"context_window":         float64(200000),
				"minimal_client_version": "0.177.0",
				"codex_tool_capabilities": map[string]any{
					"apply_patch_tool_type": "freeform",
				},
			},
			"gpt-stale-dropped": map[string]any{
				"id":             "gpt-stale-dropped",
				"context_window": float64(64000),
			},
		},
	}

	assertExpectedMetadata := func(t *testing.T, acc *service.Account) {
		t.Helper()
		snap := acc.GetUpstreamModelMetadataSnapshot()
		require.NotNil(t, snap)
		require.NotContains(t, snap.Models, "gpt-stale-dropped")
		gpt54, ok := snap.Models["gpt-5.4"]
		require.True(t, ok, "gpt-5.4 metadata must remain intact")
		require.Equal(t, int64(200000), gpt54.ContextWindow)
		require.Equal(t, "0.177.0", gpt54.MinimalClientVersion)
		require.Equal(t, json.RawMessage(`"freeform"`), gpt54.CodexToolCapabilities["apply_patch_tool_type"])

		astra, ok := snap.Models["gpt-6-astra"]
		require.True(t, ok, "gpt-6-astra metadata must remain intact")
		require.Equal(t, int64(200000), astra.ContextWindow)
		require.Equal(t, int64(32768), astra.MaxOutputTokens)
		require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, astra.SupportedReasoningLevels)
	}

	sharedRepo := newSharedStateAccountRepo(&service.Account{
		ID:       77,
		Name:     "openai-oauth",
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
		Credentials: map[string]any{
			"access_token":          "tok-initial",
			"refresh_token":         "rt-initial",
			"plan_type":             "plus",
			"model_mapping":         makeExpectedSevenMappings(),
			"compact_model_mapping": map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"},
		},
		Extra: map[string]any{
			service.UpstreamModelMetadataExtraKey: initialMeta,
		},
	})

	registryPayload := `{"openai":{"id":"openai","api":"https://chatgpt.com/backend-api/codex","models":{"gpt-6-astra":{"id":"gpt-6-astra","name":"GPT-6 Astra","reasoning":true,"reasoning_options":[{"type":"effort","values":["low","medium","high","xhigh","max"]}],"modalities":{"input":["text"],"output":["text"]},"limit":{"context":200000,"output":32768}},"gpt-5.4":{"id":"gpt-5.4","name":"GPT-5.4","reasoning":true,"reasoning_options":[{"type":"effort","values":["low","medium","high"]}],"modalities":{"input":["text","image"],"output":["text"]},"limit":{"context":200000,"output":32768}}}}}`
	upstream := &routedSyncUpstream{
		registryPayload: registryPayload,
		modelResponses: []*http.Response{
			// 1. Text-only sync #1
			{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-6-astra"}]}`))},
			// 2. Repeated text-only sync #2 (idempotency)
			{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-6-astra"}]}`))},
			// 3. Partial metadata sync
			{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-6-astra"},{"slug":"gpt-unlisted-text"}]}`))},
			// 4. Empty catalog sync
			{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"models":[]}`))},
			// 5. Upstream 502 failure
			{StatusCode: http.StatusBadGateway, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"bad gateway"}`))},
		},
	}

	realAdminSvc := service.NewAdminService(
		nil, nil, nil, sharedRepo,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	realAccountTestSvc := service.NewAccountTestService(
		sharedRepo,
		nil, nil, nil, nil,
		upstream,
		&config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}},
		nil,
	)
	handler := NewAccountHandler(realAdminSvc, nil, nil, nil, nil, nil, nil, nil, realAccountTestSvc, nil, nil, nil, nil, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/admin/accounts/:id/models/sync-upstream", handler.SyncUpstreamModels)
	router.GET("/api/v1/admin/accounts/:id", handler.GetByID)
	router.PUT("/api/v1/admin/accounts/:id", handler.Update)

	// 1 & 2. Text-only sync twice: mappings, plan_type, and existing server capabilities remain intact.
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/77/models/sync-upstream", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		stored := sharedRepo.snapshot(77)
		require.Equal(t, "plus", stored.Credentials["plan_type"])
		require.Equal(t, makeExpectedSevenMappings(), stored.Credentials["model_mapping"])
		require.Equal(t, initialCompact, stored.Credentials["compact_model_mapping"])
		assertExpectedMetadata(t, stored)
	}

	// 3. Partial metadata sync preserves mappings and existing valid metadata capabilities.
	partialRec := httptest.NewRecorder()
	router.ServeHTTP(partialRec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/77/models/sync-upstream", nil))
	require.Equal(t, http.StatusOK, partialRec.Code)
	storedAfterPartial := sharedRepo.snapshot(77)
	require.Equal(t, makeExpectedSevenMappings(), storedAfterPartial.Credentials["model_mapping"])
	assertExpectedMetadata(t, storedAfterPartial)

	// 4 & 5. Empty catalog and upstream 502 failure preserve mappings and existing metadata.
	emptyRec := httptest.NewRecorder()
	router.ServeHTTP(emptyRec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/77/models/sync-upstream", nil))
	require.NotEqual(t, http.StatusOK, emptyRec.Code)
	failRec := httptest.NewRecorder()
	router.ServeHTTP(failRec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/77/models/sync-upstream", nil))
	require.NotEqual(t, http.StatusOK, failRec.Code)
	storedAfterFailures := sharedRepo.snapshot(77)
	require.Equal(t, "plus", storedAfterFailures.Credentials["plan_type"])
	require.Equal(t, makeExpectedSevenMappings(), storedAfterFailures.Credentials["model_mapping"])
	assertExpectedMetadata(t, storedAfterFailures)

	// 6. Normal full-object PUT after sync (matching EditAccountModal payload with plan_type,
	// 7 gpt-image-* mappings, non-identity alias, synced gpt-6-astra, compact mapping, and stale extra).
	syncedMappings := makeExpectedSevenMappings()
	syncedMappings["gpt-6-astra"] = "gpt-6-astra"
	fullPutBody, err := json.Marshal(map[string]any{
		"name": "synced-and-saved",
		"credentials": map[string]any{
			"plan_type":             "plus",
			"model_mapping":         syncedMappings,
			"compact_model_mapping": initialCompact,
		},
		"extra": map[string]any{
			"openai_passthrough": false,
			"upstream_model_metadata": map[string]any{
				"source": "stale",
				"models": map[string]any{},
			},
		},
	})
	require.NoError(t, err)
	putFull := httptest.NewRecorder()
	reqFull := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/77", strings.NewReader(string(fullPutBody)))
	reqFull.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(putFull, reqFull)
	require.Equal(t, http.StatusOK, putFull.Code)
	storedAfterFullPut := sharedRepo.snapshot(77)
	require.Equal(t, "synced-and-saved", storedAfterFullPut.Name)
	require.Equal(t, "tok-initial", storedAfterFullPut.Credentials["access_token"])
	require.Equal(t, "rt-initial", storedAfterFullPut.Credentials["refresh_token"])
	require.Equal(t, "plus", storedAfterFullPut.Credentials["plan_type"])
	require.Equal(t, syncedMappings, storedAfterFullPut.Credentials["model_mapping"])
	require.Equal(t, initialCompact, storedAfterFullPut.Credentials["compact_model_mapping"])
	assertExpectedMetadata(t, storedAfterFullPut)

	// 7. Unrelated form PUT omitting credentials with stale extra preserves mappings & server-managed metadata.
	putUnrelated := httptest.NewRecorder()
	reqUnrelated := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/77", strings.NewReader(`{"name":"renamed-after-sync","extra":{"openai_passthrough":true,"upstream_model_metadata":{"source":"stale","models":{}}}}`))
	reqUnrelated.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(putUnrelated, reqUnrelated)
	require.Equal(t, http.StatusOK, putUnrelated.Code)
	storedAfterUnrelated := sharedRepo.snapshot(77)
	require.Equal(t, "renamed-after-sync", storedAfterUnrelated.Name)
	require.Equal(t, "plus", storedAfterUnrelated.Credentials["plan_type"])
	require.Equal(t, syncedMappings, storedAfterUnrelated.Credentials["model_mapping"])
	require.Equal(t, initialCompact, storedAfterUnrelated.Credentials["compact_model_mapping"])
	assertExpectedMetadata(t, storedAfterUnrelated)

	// 8. Explicit deletion of one gpt-image-* model via normal full-object PUT removes only that model, verified on HTTP readback.
	reduced := makeExpectedSevenMappings()
	reduced["gpt-6-astra"] = "gpt-6-astra"
	delete(reduced, "gpt-image-1")
	reducedBody, err := json.Marshal(map[string]any{
		"credentials": map[string]any{
			"plan_type":             "plus",
			"model_mapping":         reduced,
			"compact_model_mapping": initialCompact,
		},
	})
	require.NoError(t, err)
	putExplicitDelete := httptest.NewRecorder()
	reqExplicitDelete := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/77", strings.NewReader(string(reducedBody)))
	reqExplicitDelete.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(putExplicitDelete, reqExplicitDelete)
	require.Equal(t, http.StatusOK, putExplicitDelete.Code)

	getAfterDelete := httptest.NewRecorder()
	router.ServeHTTP(getAfterDelete, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/77", nil))
	require.Equal(t, http.StatusOK, getAfterDelete.Code)
	var getResp struct {
		Data struct {
			Credentials map[string]any `json:"credentials"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(getAfterDelete.Body.Bytes(), &getResp))
	require.Equal(t, reduced, getResp.Data.Credentials["model_mapping"])
	require.NotContains(t, getResp.Data.Credentials["model_mapping"], "gpt-image-1")
	require.Equal(t, "plus", getResp.Data.Credentials["plan_type"])
	require.Equal(t, initialCompact, getResp.Data.Credentials["compact_model_mapping"])
	storedAfterExplicitDelete := sharedRepo.snapshot(77)
	require.Equal(t, "tok-initial", storedAfterExplicitDelete.Credentials["access_token"])
	assertExpectedMetadata(t, storedAfterExplicitDelete)

	// 9. Legacy full-object PUT clearing model_mapping deletes model_mapping while keeping tokens, plan_type, and compact_model_mapping.
	putLegacy := httptest.NewRecorder()
	reqLegacy := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/77", strings.NewReader(`{"credentials":{"plan_type":"pro","compact_model_mapping":{"gpt-5.4":"gpt-5.4-openai-compact"}}}`))
	reqLegacy.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(putLegacy, reqLegacy)
	require.Equal(t, http.StatusOK, putLegacy.Code)
	storedAfterLegacy := sharedRepo.snapshot(77)
	require.Equal(t, "pro", storedAfterLegacy.Credentials["plan_type"])
	require.Equal(t, "tok-initial", storedAfterLegacy.Credentials["access_token"])
	require.NotContains(t, storedAfterLegacy.Credentials, "model_mapping")
	require.Equal(t, initialCompact, storedAfterLegacy.Credentials["compact_model_mapping"])
}
