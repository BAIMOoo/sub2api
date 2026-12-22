package service

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

type codexHTTPMode struct {
	lite      bool
	source    codexHTTPModeSource
	alignment codexHTTPAlignmentStatus
}

type codexHTTPModeSource string

const (
	codexHTTPModeSourceAccountMetadata     codexHTTPModeSource = "account_metadata"
	codexHTTPModeSourceModelDefault        codexHTTPModeSource = "model_default"
	codexHTTPModeSourceRequestFallback     codexHTTPModeSource = "request_fallback"
	codexHTTPModeSourceStandardDefault     codexHTTPModeSource = "standard_fallback"
	codexHTTPModeSourceForcedImageStandard codexHTTPModeSource = "forced_image_generation_standard_downgrade"
)

type codexHTTPAlignmentStatus string

const (
	codexHTTPAlignmentBaselineSelected codexHTTPAlignmentStatus = "baseline_selected"
	codexHTTPAlignmentUnverified       codexHTTPAlignmentStatus = "unverified"
)

// resolveCodexHTTPMode uses only local capability metadata. Selection is based
// on the final account/model and never triggers model-catalog I/O in a request.
func resolveCodexHTTPMode(c *gin.Context, account *Account, model string, body []byte) codexHTTPMode {
	model = strings.TrimSpace(model)
	if account == nil {
		return codexHTTPMode{
			source:    codexHTTPModeSourceStandardDefault,
			alignment: codexHTTPAlignmentUnverified,
		}
	}

	// SetupToken shares Codex protocol defaults with OAuth for HTTP layout.
	capabilityAccount := *account
	capabilityAccount.Type = AccountTypeOAuth
	capability := bytes.TrimSpace(accountCodexToolCapabilities(&capabilityAccount, model)["use_responses_lite"])
	if bytes.Equal(capability, []byte("true")) || bytes.Equal(capability, []byte("false")) {
		source := codexHTTPModeSourceModelDefault
		if metadata, ok := account.GetUpstreamModelMetadata(model); ok {
			persisted := bytes.TrimSpace(metadata.CodexToolCapabilities["use_responses_lite"])
			if bytes.Equal(persisted, []byte("true")) || bytes.Equal(persisted, []byte("false")) {
				source = codexHTTPModeSourceAccountMetadata
			}
		}
		return codexHTTPMode{
			lite:      bytes.Equal(capability, []byte("true")),
			source:    source,
			alignment: codexHTTPAlignmentBaselineSelected,
		}
	}

	// Pinned 0.179.0 captures establish Standard for gpt-5.5.
	if model == "gpt-5.5" && len(capability) == 0 {
		return codexHTTPMode{
			source:    codexHTTPModeSourceModelDefault,
			alignment: codexHTTPAlignmentBaselineSelected,
		}
	}
	if c != nil {
		if raw, exists := c.Get(codexHTTPDeclaredModeKey); exists {
			if declaration, ok := raw.(codexHTTPDeclaredMode); ok && declaration.declared {
				return codexHTTPMode{
					lite:      declaration.lite,
					source:    codexHTTPModeSourceRequestFallback,
					alignment: codexHTTPAlignmentUnverified,
				}
			}
		}
		if declared := c.GetHeader(responsesLiteHeader); declared != "" {
			return codexHTTPMode{
				lite:      isOpenAIResponsesLiteHeader(declared),
				source:    codexHTTPModeSourceRequestFallback,
				alignment: codexHTTPAlignmentUnverified,
			}
		}
	}
	if isOpenAIResponsesLiteWebSocketPayload(body) {
		return codexHTTPMode{
			lite:      true,
			source:    codexHTTPModeSourceRequestFallback,
			alignment: codexHTTPAlignmentUnverified,
		}
	}
	return codexHTTPMode{
		source:    codexHTTPModeSourceStandardDefault,
		alignment: codexHTTPAlignmentUnverified,
	}
}

// normalizeBody is the final fixed-contract boundary shared by normal
// forwarding and passthrough. It only rewrites a private attempt body.
func (policy codexHTTPPolicy) normalizeBody(
	c *gin.Context,
	account *Account,
	body []byte,
) (normalized []byte, mode codexHTTPMode, err error) {
	if !policy.usesFixedExecContract() {
		return body, codexHTTPMode{}, nil
	}

	defer func() {
		if err == nil {
			return
		}
		setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
		writeCodexHTTPCompatibilityErrorWithDefaultParam(c, err, "tools")
	}()

	var request map[string]any
	if err := decodeOpenAIJSONUseNumber(body, &request); err != nil {
		return nil, mode, fmt.Errorf("decode Codex HTTP body: %w", err)
	}
	model := firstNonEmptyString(request["model"])
	mode = resolveCodexHTTPMode(c, account, model, body)
	compact := isOpenAIResponsesCompactPath(c)
	for _, field := range codexHTTPIgnoredControls {
		delete(request, field)
	}
	if metadata, ok := request["client_metadata"].(map[string]any); ok {
		delete(metadata, responsesLiteWSMetadataKey)
	}
	if err := restoreAndValidateCodexHTTPStreamOptions(c, request); err != nil {
		return nil, mode, err
	}
	if err := validateCodexHTTPFunctionTools(request); err != nil {
		return nil, mode, err
	}
	normalizeOpenAIResponsesStringInput(request)
	normalizeCodexSystemRoleMessagesInInput(request)
	request["store"], request["stream"] = false, true
	if err := normalizeCodexHTTPToolChoice(request); err != nil {
		return nil, mode, err
	}
	if _, exists := request["tool_choice"]; !exists {
		request["tool_choice"] = "auto"
	}
	if _, exists := request["parallel_tool_calls"]; !exists {
		request["parallel_tool_calls"] = true
	}
	if request["reasoning"] == nil {
		request["reasoning"] = map[string]any{}
	}
	if reasoning, ok := request["reasoning"].(map[string]any); ok {
		// Public Persistent already specifies a mode. Adding the model default
		// here would change the effective effort after policy and usage extraction.
		if _, exists := reasoning["effort"]; !exists && responsesReasoningEffortFromMap(request, model) == "" {
			effort := ""
			if metadata, ok := account.GetUpstreamModelMetadata(model); ok {
				effort = metadata.DefaultReasoningLevel
			}
			if effort == "" {
				switch model {
				case "gpt-5.5":
					effort = "medium"
				case "gpt-6-astra", "gpt-6.3-astra":
					effort = "low"
				}
			}
			if effort != "" {
				reasoning["effort"] = effort
			}
		}
	}
	if model == "gpt-5.5" || model == "gpt-6-astra" || model == "gpt-6.3-astra" {
		if request["text"] == nil {
			request["text"] = map[string]any{}
		}
		if text, ok := request["text"].(map[string]any); ok && text["verbosity"] == nil {
			text["verbosity"] = "low"
		}
	}
	ensureCodexHTTPEncryptedContentInclude(request)
	if err := ensureCodexHTTPSession(c, account, request); err != nil {
		return nil, mode, err
	}

	if compact {
		if _, ok := request["input"].([]any); !ok {
			return nil, mode, newOpenAIResponsesLiteValidationError("input", "compact requires a conversation")
		}
	}

	choice, _ := request["tool_choice"].(map[string]any)
	forcedImageChoice := isOpenAIImageGenerationType(firstNonEmptyString(choice["type"]))
	forcedImage := hasCodexForcedImageGenerationTool(request)
	if mode.lite && forcedImage && codexHTTPForcedImageStandardModel(model) {
		// Evidence covers these exact driver models in Standard layout. This is
		// attempt-local and must not rewrite the account's preferred capability.
		mode.lite = false
		mode.source = codexHTTPModeSourceForcedImageStandard
		request["parallel_tool_calls"] = true
		if reasoning, ok := request["reasoning"].(map[string]any); ok {
			delete(reasoning, "context")
		}
	}

	if mode.lite {
		if forcedImageChoice {
			return nil, mode, newOpenAIResponsesLiteValidationError(
				"tool_choice",
				"Responses Lite cannot preserve a forced image_generation selection during tool conversion. Use %s to generate images.",
				openAIImagesGenerationsEndpoint,
			)
		}
		if _, err := canonicalizeCodexExecLiteRequest(request); err != nil {
			return nil, mode, err
		}
		if _, err := normalizeOpenAIResponsesLiteTools(request); err != nil {
			return nil, mode, err
		}
	} else {
		if err := restoreCodexStandardTools(request); err != nil {
			return nil, mode, err
		}
		if _, err := promoteCodexInstructionsToDeveloperInput(request); err != nil {
			return nil, mode, err
		}
		if request["tools"] == nil {
			request["tools"] = []any{}
		}
	}
	if compact {
		if err := setCodexHTTPCompactionTrigger(request); err != nil {
			return nil, mode, err
		}
	}
	toolNameReverse, _, err := aliasOpenAIOAuthReservedToolNames(request)
	if err != nil {
		return nil, mode, err
	}
	mergeCodexToolNameReverse(c, toolNameReverse)

	ensureCodexHTTPEncryptedContentInclude(request)
	normalized, err = marshalOpenAIUpstreamJSON(request)
	if err != nil {
		return nil, mode, fmt.Errorf("encode Codex HTTP body: %w", err)
	}
	logCodexHTTPModeSelection(account, normalized, mode)
	return normalized, mode, nil
}

func codexHTTPForcedImageStandardModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "gpt-5.6-luna", "gpt-6.1-sol", "gpt-6.3-astra":
		return true
	default:
		return false
	}
}

func hasCodexForcedImageGenerationTool(request map[string]any) bool {
	choice, _ := request["tool_choice"].(map[string]any)
	return isOpenAIImageGenerationType(firstNonEmptyString(choice["type"])) &&
		(codexToolsContainType(request["tools"], "image_generation") ||
			codexInputAdditionalToolsContainType(request["input"], "image_generation"))
}

// Native selections may reference tools in replay context. Never widen a
// selection to auto based on the tools declared in this attempt alone.
func normalizeCodexHTTPToolChoice(request map[string]any) error {
	if legacy, exists := request["function_call"]; exists {
		if _, hasChoice := request["tool_choice"]; hasChoice {
			return newOpenAIResponsesLiteValidationError("tool_choice", "tool_choice and legacy function_call cannot both define selection")
		}
		choice := legacy
		if mode, ok := legacy.(string); !ok || (mode != "auto" && mode != "none") {
			name, ok := codexHTTPFunctionChoiceName(legacy)
			if !ok {
				return newOpenAIResponsesLiteValidationError("function_call", "legacy function_call must be auto, none, or a single named function")
			}
			choice = map[string]any{"type": "function", "name": name}
		}
		request["tool_choice"] = choice
		delete(request, "function_call")
		return nil
	}

	choice, _ := request["tool_choice"].(map[string]any)
	nested, hasNested := choice["function"]
	if choice["type"] != "function" || !hasNested {
		return nil
	}
	name, valid := codexHTTPFunctionChoiceName(nested)
	if _, hasFlat := choice["name"]; hasFlat || !valid {
		return newOpenAIResponsesLiteValidationError("tool_choice", "nested function selection cannot be losslessly converted to a single name")
	}
	choice["name"] = name
	delete(choice, "function")
	return nil
}

func codexHTTPFunctionChoiceName(raw any) (string, bool) {
	function, _ := raw.(map[string]any)
	name, _ := function["name"].(string)
	return name, len(function) == 1 && strings.TrimSpace(name) != ""
}

func logCodexHTTPModeSelection(account *Account, body []byte, mode codexHTTPMode) {
	logger.L().Info("codex HTTP egress mode selected",
		zap.Int64("account_id", account.ID),
		zap.String("upstream_model", gjson.GetBytes(body, "model").String()),
		zap.Bool("responses_lite", mode.lite),
		zap.String("mode_source", string(mode.source)),
		zap.String("alignment_status", string(mode.alignment)),
		zap.String("codex_version", codexExecHTTPVersion),
	)
}

func (policy codexHTTPPolicy) applyModeHeaders(c *gin.Context, account *Account, req *http.Request, body []byte, mode codexHTTPMode) error {
	if !policy.usesFixedExecContract() {
		return applyMappedGPT55LiteCompatibility(req, account, body)
	}
	// The pinned auth provider sends this routing header, but the captured
	// HTTP/1.1 order doesn't cover it. Never send the request without it.
	if req.Header.Get(openAIChatGPTFedRAMPHeader) != "" {
		return &CodexHTTPTransportConfigError{reason: "FedRAMP routing is not verified for the fixed header order"}
	}
	order := tlsfingerprint.OpenAIResponsesHeaderOrder().Order
	for name := range req.Header {
		if !slices.Contains(order, strings.ToLower(name)) {
			delete(req.Header, name)
		}
	}
	req.Header.Set("version", codexExecHTTPVersion)
	req.Header.Set("x-codex-exclude-stream-fields", codexExecHTTPExcludeStreamFields)
	req.Header.Set("x-codex-exclude", codexExecHTTPExclude)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Encoding", codexExecHTTPAcceptEncoding)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Del(responsesLiteHeader)
	if mode.lite {
		req.Header.Set(responsesLiteHeader, "true")
	}
	if isOpenAIResponsesCompactPath(c) {
		ensureOpenAIRemoteCompactionV2BetaFeature(req.Header)
	}
	session := gjson.GetBytes(body, "prompt_cache_key").String()
	applyCodexSessionIdentityHeaders(req.Header, session)
	for _, header := range []string{"session-id", "thread-id", "x-client-request-id"} {
		req.Header.Set(header, session)
	}
	if installationID := gjson.GetBytes(body, "client_metadata.x-codex-installation-id").String(); installationID != "" {
		req.Header.Set("x-codex-installation-id", installationID)
	}
	req.Header.Set("x-codex-window-id", gjson.GetBytes(body, "client_metadata.x-codex-window-id").String())
	req.Header.Set("x-codex-turn-metadata", gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String())
	return nil
}

func ensureCodexHTTPEncryptedContentInclude(request map[string]any) bool {
	const encrypted = "reasoning.encrypted_content"
	switch existing := request["include"].(type) {
	case nil:
		request["include"] = []any{encrypted}
		return true
	case []any:
		for _, value := range existing {
			if text, ok := value.(string); ok && text == encrypted {
				return false
			}
		}
		request["include"] = append(existing, encrypted)
		return true
	default:
		return false
	}
}

func ensureCodexHTTPSession(c *gin.Context, account *Account, request map[string]any) error {
	metadata, _ := request["client_metadata"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
		request["client_metadata"] = metadata
	}
	// The fixed 0.179.0 HTTP contract carries originator in both places.
	metadata["originator"] = "codex_exec"
	session := firstNonEmptyString(request["prompt_cache_key"], metadata["session_id"])
	if session == "" {
		incoming := ""
		if c != nil {
			incoming = firstNonEmpty(c.GetHeader("session-id"), c.GetHeader("session_id"))
		}
		if incoming != "" {
			session = scopeCodexAccountIdentityValue(
				codexAccountIdentitySource(c, account),
				getAPIKeyIDFromContext(c),
				"session",
				incoming,
			)
		} else {
			session = uuid.Must(uuid.NewV7()).String()
		}
	}
	session = normalizeCodexHTTPIdentityID(session)
	request["prompt_cache_key"] = session
	metadata["session_id"], metadata["thread_id"] = session, session

	suffix := "0"
	window := firstNonEmptyString(metadata["x-codex-window-id"], metadata["window_id"])
	if window == "" {
		if raw, ok := metadata["x-codex-turn-metadata"].(string); ok {
			window = gjson.Get(raw, "window_id").String()
		}
	}
	if _, value, ok := codexHTTPWindowParts(window); ok {
		suffix = value
	}
	metadata["x-codex-window-id"] = session + ":" + suffix
	if _, present := metadata["window_id"]; present {
		metadata["window_id"] = metadata["x-codex-window-id"]
	}

	turn := map[string]any{}
	if raw, ok := metadata["x-codex-turn-metadata"].(string); ok && raw != "" {
		if err := decodeOpenAIJSONUseNumber([]byte(raw), &turn); err != nil {
			return newOpenAIResponsesLiteValidationError(
				"client_metadata",
				"invalid Codex turn metadata",
			)
		}
	}
	if turn == nil {
		turn = map[string]any{}
	}
	installationID := firstNonEmptyString(metadata["x-codex-installation-id"], turn["installation_id"])
	if installationID == "" && c != nil && c.Request != nil {
		if incoming := strings.TrimSpace(c.GetHeader("x-codex-installation-id")); incoming != "" {
			installationID = scopeCodexAccountIdentityValue(
				codexAccountIdentitySource(c, account),
				getAPIKeyIDFromContext(c),
				codexIdentityKindInstallation,
				incoming,
			)
		}
	}
	if installationID == "" {
		installationID = resolveCodexHTTPInstallationID(codexAccountIdentitySource(c, account), session)
	}
	metadata["x-codex-installation-id"] = installationID
	turn["installation_id"] = installationID
	turn["session_id"], turn["thread_id"] = session, session
	turn["window_id"] = metadata["x-codex-window-id"]
	if isOpenAIResponsesCompactPath(c) {
		turn["request_kind"] = "compaction"
	}

	turnID := firstNonEmptyString(metadata["turn_id"], turn["turn_id"])
	if turnID == "" {
		turnID = uuid.Must(uuid.NewV7()).String()
	}
	turnID = normalizeCodexHTTPIdentityID(turnID)
	metadata["turn_id"], metadata["root_turn_id"] = turnID, turnID
	turn["turn_id"], turn["root_turn_id"] = turnID, turnID
	if turn["sandbox"] == nil {
		turn["sandbox"] = "seccomp"
	}
	if turn["sandbox_mode"] == nil {
		turn["sandbox_mode"] = "read-only"
	}
	for _, field := range codexTurnMetadataClientOnlyFields {
		delete(turn, field)
	}
	encoded, err := marshalCodexTurnMetadata(turn)
	if err != nil {
		return err
	}
	metadata["x-codex-turn-metadata"] = string(encoded)
	return nil
}

func restoreCodexStandardTools(request map[string]any) error {
	input, ok := request["input"].([]any)
	if !ok {
		return nil
	}

	var moved []any
	filtered := make([]any, 0, len(input))
	found := false
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || strings.TrimSpace(firstNonEmptyString(item["type"])) != openAIAdditionalToolsItemType {
			filtered = append(filtered, raw)
			continue
		}
		found = true
		if role, exists := item["role"]; exists && role != openAIAdditionalToolsDefaultRole {
			return newOpenAIResponsesLiteValidationError("input", "additional_tools carrier role cannot be preserved in Standard layout")
		}
		if _, hasID := item["id"]; hasID {
			return newOpenAIResponsesLiteValidationError("input", "additional_tools carrier id cannot be preserved in Standard layout")
		}
		for field := range item {
			switch field {
			case "type", "role", "tools":
			default:
				return newOpenAIResponsesLiteValidationError(
					"input",
					"additional_tools carrier contains fields that cannot be preserved during layout conversion",
				)
			}
		}
		tools, ok := item["tools"].([]any)
		if !ok && item["tools"] != nil {
			return fmt.Errorf("codex additional_tools.tools must be an array")
		}
		moved = append(moved, tools...)
	}
	if !found {
		return nil
	}

	existing, ok := request["tools"].([]any)
	if !ok && request["tools"] != nil {
		return fmt.Errorf("codex tools must be an array")
	}
	merged, err := mergeOpenAIResponsesLiteAdditionalTools(existing, moved)
	if err != nil {
		return err
	}
	request["tools"] = merged
	request["input"] = filtered
	return nil
}

const codexExecHTTPReasoningSummaryDelivery = "sequential_cutoff"

func codexHTTPReasoningSummaryEnabled(request map[string]any) bool {
	if request == nil {
		return false
	}
	reasoning, ok := request["reasoning"].(map[string]any)
	if !ok || reasoning == nil {
		return false
	}
	summary, ok := reasoning["summary"].(string)
	if !ok {
		return false
	}
	trimmed := strings.TrimSpace(summary)
	return trimmed != "" && !strings.EqualFold(trimmed, "none")
}

func validateCodexHTTPStreamOptions(request map[string]any, raw any) error {
	options, ok := raw.(map[string]any)
	if !ok || options == nil {
		return newOpenAIResponsesLiteValidationError(
			"request.stream_options",
			"stream_options must be an object for the fixed Codex HTTP contract",
		)
	}
	if len(options) == 0 {
		return newOpenAIResponsesLiteValidationError(
			"request.stream_options",
			"stream_options must specify reasoning_summary_delivery for the fixed Codex HTTP contract",
		)
	}
	for key, val := range options {
		switch key {
		case "reasoning_summary_delivery":
			text, ok := val.(string)
			if !ok || text != codexExecHTTPReasoningSummaryDelivery {
				return newOpenAIResponsesLiteValidationError(
					"request.stream_options",
					"stream_options.reasoning_summary_delivery only supports sequential_cutoff under the fixed Codex 0.179.0 HTTP contract",
				)
			}
		default:
			return newOpenAIResponsesLiteValidationError(
				"request.stream_options",
				"field cannot be represented by the fixed Codex HTTP contract",
			)
		}
	}
	if !codexHTTPReasoningSummaryEnabled(request) {
		return newOpenAIResponsesLiteValidationError(
			"request.stream_options",
			"stream_options.reasoning_summary_delivery requires reasoning.summary to be enabled under the fixed Codex 0.179.0 HTTP contract",
		)
	}
	return nil
}

func restoreAndValidateCodexHTTPStreamOptions(c *gin.Context, request map[string]any) error {
	if streamOptions, exists := request["stream_options"]; exists {
		return validateCodexHTTPStreamOptions(request, streamOptions)
	}
	if c == nil {
		return nil
	}
	raw, exists := c.Get(codexHTTPPreservedStreamOptionsKey)
	if !exists {
		return nil
	}
	rawJSON, _ := raw.(string)
	if strings.TrimSpace(rawJSON) == "" {
		return nil
	}
	var restored map[string]any
	if err := decodeOpenAIJSONUseNumber([]byte(rawJSON), &restored); err != nil {
		return newOpenAIResponsesLiteValidationError(
			"request.stream_options",
			"stream_options must be an object for the fixed Codex HTTP contract",
		)
	}
	if err := validateCodexHTTPStreamOptions(request, restored); err != nil {
		return err
	}
	request["stream_options"] = restored
	return nil
}

func resolveCodexHTTPInstallationID(account *Account, session string) string {
	if account != nil {
		if deviceID := strings.TrimSpace(account.GetOpenAIDeviceID()); deviceID != "" {
			return deviceID
		}
		if seed, ok := codexFingerprintSeed(account.Extra); ok && seed != "" {
			if id := resolveConvergedInstallationID(account, seed); id != "" {
				return id
			}
		}
		if ns := codexAccountIdentityNamespace(account); ns != "" {
			return deriveStableUUIDv4("sub2api:codex-http-install:v1:" + ns)
		}
	}
	return deriveStableUUIDv4("sub2api:codex-http-install:v1:session:" + session)
}
