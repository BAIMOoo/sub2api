package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const astraUsageModel = "gpt-6.3-astra"
const astraPersistentBody = `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled","experimental":{"persistent":{}}},"input":[]}`

func assertAstraUsage(t *testing.T, body []byte, requested, forwarded string) {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(body, &decoded))
	require.Equal(t, &requested, CanonicalRequestedReasoningEffort(body, astraUsageModel))
	require.Equal(t, &requested, CanonicalRequestedReasoningEffortFromReqBody(decoded, astraUsageModel))
	require.Equal(t, &forwarded, extractOpenAIReasoningEffortFromBody(body, astraUsageModel))
	require.Equal(t, &forwarded, extractOpenAIReasoningEffort(decoded, astraUsageModel))
}

func TestAstraPersistentAllowed(t *testing.T) {
	body, changed, err := ApplyOpenAIReasoningEffortPolicy([]byte(astraPersistentBody), "", nil, "")
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, astraPersistentBody, string(body))
	assertAstraUsage(t, body, "persistent", "persistent")
}

func TestAstraPersistentCapped(t *testing.T) {
	body, changed, err := ApplyOpenAIReasoningEffortPolicy([]byte(astraPersistentBody), "xhigh", nil, "downgrade")
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(body, "reasoning.experimental.persistent").Exists())
	require.Equal(t, "xhigh", gjson.GetBytes(body, "reasoning.effort").String())
	assertAstraUsage(t, body, "xhigh", "xhigh")
	want := "persistent"
	require.Equal(t, &want, CanonicalRequestedReasoningEffort([]byte(astraPersistentBody)))
}

func TestAstraActiveUpdateUsage(t *testing.T) {
	body := []byte(`{"model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"max"}},{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","reasoning":{}}]}`)
	assertAstraUsage(t, body, "persistent", "persistent")
	capped, err := applyOpenAIWSReasoningEffortPolicy(body, &OpenAIWSIngressHooks{MaxReasoningEffort: "xhigh"})
	require.NoError(t, err)
	require.Equal(t, "low", gjson.GetBytes(capped, "reasoning.effort").String())
	require.Equal(t, "max", gjson.GetBytes(capped, "input.0.reasoning.effort").String())
	require.Equal(t, "xhigh", gjson.GetBytes(capped, "input.1.reasoning.effort").String())
	assertAstraUsage(t, capped, "xhigh", "xhigh")
}

func TestAstraWSTurnUsage(t *testing.T) {
	meta := newOpenAIWSPassthroughUsageMeta(astraUsageModel, nil)
	meta.captureRequestedReasoningEffort([]byte(astraPersistentBody))
	meta.initFromFirstFrame([]byte(astraPersistentBody), astraUsageModel)
	require.Equal(t, "persistent", *meta.reasoningEffort.Load())
	next := []byte(`{"type":"response.create","model":"gpt-6.3-astra","reasoning":{"effort":"low"},"input":[{"type":"configuration\u005fupdate","reasoning":{"effort":"max"}},{"type":"configuration_update","reasoning":{"effort":42}}]}`)
	meta.captureRequestedReasoningEffort(next)
	capped, err := applyOpenAIWSReasoningEffortPolicy(next, &OpenAIWSIngressHooks{MaxReasoningEffort: "xhigh"})
	require.NoError(t, err)
	meta.updateFromResponseCreate(capped, astraUsageModel, astraUsageModel)
	require.Equal(t, "max", *meta.requestedReasoningEffort.Load())
	require.Equal(t, "xhigh", *meta.reasoningEffort.Load())
	reset := []byte(`{"type":"response.create","input":[]}`)
	meta.captureRequestedReasoningEffort(reset)
	meta.updateFromResponseCreate(reset, astraUsageModel, astraUsageModel)
	require.Nil(t, meta.requestedReasoningEffort.Load())
	require.Nil(t, meta.reasoningEffort.Load())
}

func TestAstraWSMappedTurnUsage(t *testing.T) {
	meta := newOpenAIWSPassthroughUsageMeta("alias", nil)
	request := []byte(`{"type":"response.create","reasoning":{"effort":"disabled"}}`)
	capped, err := enforceOpenAIWSGPT63PersistentCeiling(request, astraUsageModel, &OpenAIWSIngressHooks{MaxReasoningEffort: "xhigh"})
	require.NoError(t, err)
	meta.captureRequestedReasoningEffort(request, astraUsageModel)
	meta.updateFromResponseCreate(capped, astraUsageModel, "alias")
	require.Equal(t, "persistent", optionalStringValue(meta.requestedReasoningEffort.Load()))
	require.Equal(t, "xhigh", optionalStringValue(meta.reasoningEffort.Load()))
	meta.captureRequestedReasoningEffort([]byte(`{"model":"gpt-6.2-astra","reasoning":{"effort":"disabled"}}`), "gpt-6.2-astra")
	require.Nil(t, meta.requestedReasoningEffort.Load())
}
