package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// sharedStateAccountRepo is a deep-copying, mutex-backed AdminAccountRepository
// shared between real AccountTestService and real adminServiceImpl in handler tests.
type sharedStateAccountRepo struct {
	service.AdminAccountRepository
	mu         sync.Mutex
	accounts   map[int64]*service.Account
	onAfterGet func(id int64, callNum int)
	getCalls   map[int64]int
}

func newSharedStateAccountRepo(accs ...*service.Account) *sharedStateAccountRepo {
	r := &sharedStateAccountRepo{
		accounts: make(map[int64]*service.Account, len(accs)),
		getCalls: make(map[int64]int),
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
	acc, ok := r.accounts[id]
	var cloned *service.Account
	var callNum int
	if ok {
		cloned = deepCloneHandlerAccount(acc)
		r.getCalls[id]++
		callNum = r.getCalls[id]
	}
	hook := r.onAfterGet
	r.mu.Unlock()
	if !ok {
		return nil, service.ErrAccountNotFound
	}
	if hook != nil {
		hook(id, callNum)
	}
	return cloned, nil
}

func (r *sharedStateAccountRepo) Update(ctx context.Context, account *service.Account) error {
	return r.UpdateWithAccountBillingSettings(ctx, account, nil, nil, account.RateMultiplier)
}

func (r *sharedStateAccountRepo) UpdateWithAccountBillingSettings(
	ctx context.Context,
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
	if policy, hasPolicy := service.AccountCredentialsUpdatePolicyFromContext(ctx); hasPolicy && policy.NeedsRowLockMerge() {
		merged, err := service.ApplyAccountCredentialsUpdatePolicyForAccount(next, next.Credentials, current.Credentials, policy)
		if err != nil {
			return err
		}
		next.Credentials = merged
		account.Credentials = deepCloneHandlerAccount(next).Credentials
	}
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

func (r *sharedStateAccountRepo) ClearError(_ context.Context, _ int64) error {
	return nil
}

func (r *sharedStateAccountRepo) ClearRateLimit(_ context.Context, _ int64) error {
	return nil
}

func (r *sharedStateAccountRepo) ClearAntigravityQuotaScopes(_ context.Context, _ int64) error {
	return nil
}

func (r *sharedStateAccountRepo) ClearModelRateLimits(_ context.Context, _ int64) error {
	return nil
}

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

func (r *sharedStateAccountRepo) mutate(id int64, fn func(acc *service.Account)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if acc, ok := r.accounts[id]; ok {
		fn(acc)
	}
}

type hookOpenAIOAuthClient struct {
	onRefresh func()
	resp      *openai.TokenResponse
}

func (c *hookOpenAIOAuthClient) ExchangeCode(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
	return c.resp, nil
}

func (c *hookOpenAIOAuthClient) RefreshToken(context.Context, string, string) (*openai.TokenResponse, error) {
	if c.onRefresh != nil {
		c.onRefresh()
	}
	return c.resp, nil
}

func (c *hookOpenAIOAuthClient) RefreshTokenWithClientID(context.Context, string, string, string) (*openai.TokenResponse, error) {
	if c.onRefresh != nil {
		c.onRefresh()
	}
	return c.resp, nil
}

type hookGrokOAuthClient struct {
	onRefresh func()
	resp      *xai.TokenResponse
}

func (c *hookGrokOAuthClient) ExchangeCode(context.Context, string, string, string, string, string) (*xai.TokenResponse, error) {
	return c.resp, nil
}

func (c *hookGrokOAuthClient) RefreshToken(context.Context, string, string, string) (*xai.TokenResponse, error) {
	if c.onRefresh != nil {
		c.onRefresh()
	}
	return c.resp, nil
}

func (c *hookGrokOAuthClient) LoginWithPassword(context.Context, string, string, string) (*service.GrokPasswordLoginResult, error) {
	return nil, nil
}

func (c *hookGrokOAuthClient) ConvertSSOToBuild(context.Context, string, string) (*xai.TokenResponse, error) {
	return c.resp, nil
}

func concurrentImageMappingsM1() map[string]any {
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

func TestAccountHandlerRefresh_PreservesConcurrentModelMappings(t *testing.T) {
	repo := newSharedStateAccountRepo(&service.Account{
		ID:       801,
		Name:     "oa-refresh",
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
		Credentials: map[string]any{
			"access_token":  "old-at",
			"refresh_token": "old-rt",
			"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
		},
	})
	realAdminSvc := service.NewAdminService(
		nil, nil, nil, repo,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	oauthClient := &hookOpenAIOAuthClient{
		onRefresh: func() {
			// Concurrent admin commits M1 + compact mapping while upstream refresh is in flight.
			repo.mutate(801, func(acc *service.Account) {
				acc.Credentials["model_mapping"] = concurrentImageMappingsM1()
				acc.Credentials["compact_model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}
			})
		},
		resp: &openai.TokenResponse{
			AccessToken:  "fresh-at",
			RefreshToken: "fresh-rt",
			ExpiresIn:    3600,
		},
	}
	openaiOAuthSvc := service.NewOpenAIOAuthService(nil, oauthClient)
	handler := NewAccountHandler(realAdminSvc, nil, openaiOAuthSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/admin/accounts/:id/refresh", handler.Refresh)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/801/refresh", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	persisted := repo.snapshot(801)
	require.Equal(t, "fresh-at", persisted.Credentials["access_token"])
	require.Equal(t, "fresh-rt", persisted.Credentials["refresh_token"])
	require.Equal(t, concurrentImageMappingsM1(), persisted.Credentials["model_mapping"])
	require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, persisted.Credentials["compact_model_mapping"])
}

func TestAccountHandlerBatchUpdateCredentials_PreservesConcurrentModelMappings(t *testing.T) {
	repo := newSharedStateAccountRepo(&service.Account{
		ID:       802,
		Name:     "batch-creds",
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
		Credentials: map[string]any{
			"access_token":  "tok",
			"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
		},
	})
	repo.onAfterGet = func(id int64, callNum int) {
		// Right after Phase 1 GetAccount reads M0, another admin saves M1 before Phase 2 UpdateAccount.
		if id == 802 && callNum == 1 {
			repo.mutate(802, func(acc *service.Account) {
				acc.Credentials["model_mapping"] = concurrentImageMappingsM1()
				acc.Credentials["compact_model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}
			})
		}
	}
	realAdminSvc := service.NewAdminService(
		nil, nil, nil, repo,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	handler := NewAccountHandler(realAdminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/admin/accounts/batch-update-credentials", handler.BatchUpdateCredentials)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/admin/accounts/batch-update-credentials",
		strings.NewReader(`{"account_ids":[802],"field":"intercept_warmup_requests","value":true}`),
	)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	persisted := repo.snapshot(802)
	require.Equal(t, true, persisted.Credentials["intercept_warmup_requests"])
	require.Equal(t, concurrentImageMappingsM1(), persisted.Credentials["model_mapping"])
	require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, persisted.Credentials["compact_model_mapping"])
}

func TestAccountHandlerApplyOAuthCredentials_PreservesConcurrentModelMappings(t *testing.T) {
	repo := newSharedStateAccountRepo(&service.Account{
		ID:       803,
		Name:     "reauth-oauth",
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
		Credentials: map[string]any{
			"access_token":  "old-at",
			"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
		},
	})
	repo.onAfterGet = func(id int64, callNum int) {
		if id == 803 && callNum == 1 {
			repo.mutate(803, func(acc *service.Account) {
				acc.Credentials["model_mapping"] = concurrentImageMappingsM1()
			})
		}
	}
	realAdminSvc := service.NewAdminService(
		nil, nil, nil, repo,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	handler := NewAccountHandler(realAdminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/admin/accounts/:id/apply-oauth", handler.ApplyOAuthCredentials)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/v1/admin/accounts/803/apply-oauth",
		strings.NewReader(`{"type":"oauth","credentials":{"access_token":"reauth-at","refresh_token":"reauth-rt"}}`),
	)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	persisted := repo.snapshot(803)
	require.Equal(t, "reauth-at", persisted.Credentials["access_token"])
	require.Equal(t, concurrentImageMappingsM1(), persisted.Credentials["model_mapping"])
}

func TestOpenAIOAuthHandlerRefreshAccountToken_PreservesConcurrentModelMappings(t *testing.T) {
	repo := newSharedStateAccountRepo(&service.Account{
		ID:       804,
		Name:     "openai-dedicated-refresh",
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
		Credentials: map[string]any{
			"access_token":  "old-at",
			"refresh_token": "old-rt",
			"model_mapping": map[string]any{"gpt-5.4": "gpt-5.4"},
		},
	})
	realAdminSvc := service.NewAdminService(
		nil, nil, nil, repo,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	oauthClient := &hookOpenAIOAuthClient{
		onRefresh: func() {
			repo.mutate(804, func(acc *service.Account) {
				acc.Credentials["model_mapping"] = concurrentImageMappingsM1()
				acc.Credentials["compact_model_mapping"] = map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}
			})
		},
		resp: &openai.TokenResponse{
			AccessToken:  "dedicated-fresh-at",
			RefreshToken: "dedicated-fresh-rt",
			ExpiresIn:    3600,
		},
	}
	handler := NewOpenAIOAuthHandler(service.NewOpenAIOAuthService(nil, oauthClient), realAdminSvc, nil, nil)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/admin/openai/accounts/:id/refresh", handler.RefreshAccountToken)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/openai/accounts/804/refresh", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	persisted := repo.snapshot(804)
	require.Equal(t, "dedicated-fresh-at", persisted.Credentials["access_token"])
	require.Equal(t, concurrentImageMappingsM1(), persisted.Credentials["model_mapping"])
	require.Equal(t, map[string]any{"gpt-5.4": "gpt-5.4-openai-compact"}, persisted.Credentials["compact_model_mapping"])
}

func TestGrokOAuthHandlerRefreshAccountToken_PreservesConcurrentModelMappings(t *testing.T) {
	repo := newSharedStateAccountRepo(&service.Account{
		ID:       805,
		Name:     "grok-dedicated-refresh",
		Platform: service.PlatformGrok,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
		Credentials: map[string]any{
			"access_token":  "old-grok-at",
			"refresh_token": "old-grok-rt",
			"base_url":      "https://custom-grok.example.com/v1",
			"model_mapping": map[string]any{"grok-4": "grok-4"},
		},
	})
	realAdminSvc := service.NewAdminService(
		nil, nil, nil, repo,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	grokClient := &hookGrokOAuthClient{
		onRefresh: func() {
			repo.mutate(805, func(acc *service.Account) {
				acc.Credentials["model_mapping"] = map[string]any{
					"grok-4":         "grok-4",
					"grok-alias-new": "grok-4.7",
				}
			})
		},
		resp: &xai.TokenResponse{
			AccessToken:  "fresh-grok-at",
			RefreshToken: "fresh-grok-rt",
			ExpiresIn:    3600,
		},
	}
	handler := NewGrokOAuthHandler(service.NewGrokOAuthService(nil, grokClient), realAdminSvc, nil, nil)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/admin/grok/accounts/:id/refresh", handler.RefreshAccountToken)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/grok/accounts/805/refresh", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	persisted := repo.snapshot(805)
	require.Equal(t, "fresh-grok-at", persisted.Credentials["access_token"])
	require.Equal(t, "https://custom-grok.example.com/v1", persisted.Credentials["base_url"])
	require.Equal(t, map[string]any{
		"grok-4":         "grok-4",
		"grok-alias-new": "grok-4.7",
	}, persisted.Credentials["model_mapping"])
}
