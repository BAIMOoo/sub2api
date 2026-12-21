package service

import (
	"context"
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexprobe"
	"github.com/google/uuid"
)

func checkAlignmentProbeAccount(ctx context.Context, account *Account) error {
	if codexprobe.FromContext(ctx) == nil {
		return nil
	}
	if account == nil || account.IsShadow() {
		return codexprobe.ErrProbe
	}
	var proxyID int64
	if account.ProxyID != nil {
		proxyID = *account.ProxyID
	}
	return codexprobe.CheckSelection(ctx, account.ID, proxyID, account.IsOpenAIOAuthLike())
}

func (s *OpenAIGatewayService) SetPluginManager(manager *PluginManager) {
	s.pluginManager = manager
}

type openAIWSHTTPBridgeUpstreamKey struct{}

// OpenAIOutboundHeaderError is a local rejection before any upstream dispatch.
// Its message deliberately contains neither header names nor header values.
type OpenAIOutboundHeaderError struct {
	reason string
}

func (e *OpenAIOutboundHeaderError) Error() string {
	if e != nil && e.reason != "" {
		return e.reason
	}
	return "invalid or unsafe outbound HTTP headers"
}

// All forwarding modes already treat this configuration error as local rather
// than a transport failure eligible for account failover or cooldown.
func (*OpenAIOutboundHeaderError) Unwrap() error {
	return &CodexHTTPTransportConfigError{reason: "invalid or unsafe outbound HTTP headers"}
}

func usesOpenAICodexHTTPIdentity(account *Account) bool {
	return account != nil && (account.IsOpenAIOAuthLike() || (account.Platform == "" && account.Type == AccountTypeOAuth))
}

func validateOpenAIOutboundHeaders(request *http.Request, account *Account) error {
	if request == nil || request.URL == nil {
		return &OpenAIOutboundHeaderError{}
	}
	if err := ValidateCodexHTTPHeaderBlock(request); err != nil {
		return &OpenAIOutboundHeaderError{reason: err.Error()}
	}
	if !usesOpenAICodexHTTPIdentity(account) || IsOpenAIWSHTTPBridgeUpstream(request.Context()) {
		return nil
	}
	for _, name := range []string{"session-id", "thread-id", "x-client-request-id", "x-codex-window-id"} {
		for _, value := range request.Header.Values(name) {
			id := value
			if name == "x-codex-window-id" {
				var suffix string
				var ok bool
				id, suffix, ok = codexHTTPWindowParts(value)
				if !ok || value != id+":"+suffix {
					return &OpenAIOutboundHeaderError{}
				}
			}
			parsed, err := uuid.Parse(id)
			if err != nil || parsed.String() != id {
				return &OpenAIOutboundHeaderError{}
			}
		}
	}
	return nil
}

// IsOpenAIWSHTTPBridgeUpstream identifies the bridge's last hop, independently of
// the provider's HTTP profile. Only the bridge marks it, never a client header.
func IsOpenAIWSHTTPBridgeUpstream(ctx context.Context) bool {
	return ctx != nil && ctx.Value(openAIWSHTTPBridgeUpstreamKey{}) == true
}

func (s *OpenAIGatewayService) doOpenAIWSHTTPBridgeUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	// Scope the marker to this attempt; credential lookups and subsequent HTTP requests do not inherit it.
	ctx := context.WithValue(request.Context(), openAIWSHTTPBridgeUpstreamKey{}, true)
	return s.doOpenAIUpstream(request.WithContext(ctx), proxyURL, account)
}

// doOpenAIUpstream 只在 OpenAI OAuth 能力绑定已启用时把真实请求交给插件。
// 插件返回标准 http.Response，响应解析、错误映射、SSE 和计费仍由现有核心链处理。
func (s *OpenAIGatewayService) doOpenAIUpstream(request *http.Request, proxyURL string, account *Account) (*http.Response, error) {
	if err := validateOpenAIOutboundHeaders(request, account); err != nil {
		return nil, err
	}
	if p := codexprobe.FromContext(request.Context()); p != nil {
		if err := checkAlignmentProbeAccount(request.Context(), account); err != nil {
			return nil, err
		}
		if err := p.CheckTransport(request, account.ID, proxyURL); err != nil {
			return nil, err
		}
		if s.pluginManager != nil && s.pluginManager.ShouldRouteOpenAIOAuth(account) {
			_ = p.Emit("incomplete", map[string]any{"reason": "plugin_transport_not_observable"})
			return nil, codexprobe.ErrProbe
		}
	}
	if _, fixed := codexHTTPAttemptBody(request); fixed && !IsOpenAIWSHTTPBridgeUpstream(request.Context()) {
		return s.doCodexHTTPUpstream(request, proxyURL, account)
	}
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	// Only ordinary HTTP uses the fork's account TLS override. A bridged WS turn
	// keeps upstream's plugin-first, plain Do fallback, even on the same account.
	if s.tlsFPProfileService != nil && !IsOpenAIWSHTTPBridgeUpstream(request.Context()) {
		if profile := s.tlsFPProfileService.ResolveTLSProfile(account); profile != nil {
			return s.httpUpstream.DoWithTLS(request, proxyURL, account.ID, account.Concurrency, profile)
		}
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}

// doOpenAIAccountTestUpstream 让 OpenAI OAuth 账号测试与真实转发使用同一插件路径。
// API Key 和未命中插件的账号保持各自原有的 HTTPUpstream 行为。
func (s *AccountTestService) doOpenAIAccountTestUpstream(
	request *http.Request,
	proxyURL string,
	account *Account,
	useTLSFallback bool,
) (*http.Response, error) {
	if s.pluginManager != nil {
		response, handled, err := s.pluginManager.RoundTripOpenAIOAuth(request.Context(), request, proxyURL, account)
		if handled {
			return response, err
		}
	}
	if useTLSFallback {
		return s.httpUpstream.DoWithTLS(
			request,
			proxyURL,
			account.ID,
			account.Concurrency,
			s.tlsFPProfileService.ResolveTLSProfile(account),
		)
	}
	return s.httpUpstream.Do(request, proxyURL, account.ID, account.Concurrency)
}
