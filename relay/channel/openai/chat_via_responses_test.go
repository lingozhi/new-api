package openai

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newResponsesChatTestContext(t *testing.T, body string, isStream bool) (*gin.Context, *httptest.ResponseRecorder, *http.Response, *relaycommon.RelayInfo) {
	t.Helper()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set(common.RequestIdKey, "responses-test")

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}
	info := relaycommon.GenRelayInfoResponses(c, &dto.OpenAIResponsesRequest{Stream: common.GetPointer(isStream)})
	info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"}
	info.RelayFormat = types.RelayFormatOpenAI
	info.ShouldIncludeUsage = true
	info.DisablePing = true
	return c, recorder, resp, info
}

func TestOaiResponsesToChatStreamHandlerConvertsSSEOrderAndUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup"}}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"q\":\"x\"}"}`,
		`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

	usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	require.Equal(t, 2, usage.PromptTokens)
	require.Equal(t, 3, usage.CompletionTokens)
	require.Equal(t, 5, usage.TotalTokens)

	got := recorder.Body.String()
	require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
	require.Contains(t, got, `"role":"assistant"`)
	require.Contains(t, got, `"content":"hello"`)
	require.Contains(t, got, `"name":"lookup"`)
	require.Contains(t, got, `"arguments":"{\"q\":\"x\"}"`)
	require.Contains(t, got, `"finish_reason":"tool_calls"`)
	require.Contains(t, got, `"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5`)
	require.Contains(t, got, `data: [DONE]`)
	requireOrderedSubstrings(t, got,
		`"role":"assistant"`,
		`"content":"hello"`,
		`"name":"lookup"`,
		`"arguments":"{\"q\":\"x\"}"`,
		`"finish_reason":"tool_calls"`,
		`"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5`,
		`data: [DONE]`,
	)
}

func TestOaiResponsesToChatStreamHandlerPreservesTerminalCacheUsageForClaude(t *testing.T) {
	tests := []struct {
		name              string
		inputDetails      string
		wantCacheRead     int
		wantCacheCreation int
	}{
		{
			name:          "cache read",
			inputDetails:  `"cached_tokens":1354`,
			wantCacheRead: 1354,
		},
		{
			name:              "cache creation",
			inputDetails:      `"cache_write_tokens":1354`,
			wantCacheCreation: 1354,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := strings.Join([]string{
				`data: {"type":"response.created","response":{"id":"resp_cache","model":"gpt-5.6-luna","created_at":1710000000}}`,
				`data: {"type":"response.output_text.delta","delta":"ok"}`,
				fmt.Sprintf(`data: {"type":"response.completed","response":{"id":"resp_cache","model":"gpt-5.6-luna","status":"completed"},"usage":{"input_tokens":1367,"output_tokens":5,"total_tokens":1372,"input_tokens_details":{%s}}}`, tt.inputDetails),
				`data: [DONE]`,
				``,
			}, "\n")
			c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
			info.RelayFormat = types.RelayFormatClaude
			info.OriginModelName = "gpt-5.6-luna"
			info.SetEstimatePromptTokens(905)

			usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			require.Equal(t, 1367, usage.PromptTokens)
			require.Equal(t, tt.wantCacheRead, usage.PromptTokensDetails.CachedTokens)
			require.Equal(t, tt.wantCacheCreation, usage.PromptTokensDetails.CacheCreationTokensTotal())
			require.NotNil(t, usage.BillingUsage)
			require.Equal(t, dto.BillingUsageSourceOAIResponses, usage.BillingUsage.Source)
			require.NotNil(t, usage.BillingUsage.OpenAIUsage)
			require.NotNil(t, usage.BillingUsage.OpenAIUsage.InputTokensDetails)
			require.Equal(t, tt.wantCacheRead, usage.BillingUsage.OpenAIUsage.InputTokensDetails.CachedTokens)
			require.Equal(t, tt.wantCacheCreation, usage.BillingUsage.OpenAIUsage.InputTokensDetails.CacheCreationTokensTotal())

			var terminalUsage *dto.ClaudeUsage
			for _, line := range strings.Split(recorder.Body.String(), "\n") {
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if data == "" || data == line {
					continue
				}
				var response dto.ClaudeResponse
				if err := common.UnmarshalJsonStr(data, &response); err != nil {
					continue
				}
				if response.Type == "message_delta" && response.Usage != nil {
					terminalUsage = response.Usage
				}
			}
			require.NotNil(t, terminalUsage)
			require.Equal(t, 13, terminalUsage.InputTokens)
			require.Equal(t, 5, terminalUsage.OutputTokens)
			require.Equal(t, tt.wantCacheRead, terminalUsage.CacheReadInputTokens)
			require.Equal(t, tt.wantCacheCreation, terminalUsage.CacheCreationInputTokens)
		})
	}
}

func TestOaiResponsesToChatBufferedStreamHandlerPreservesTerminalCacheUsageForClaude(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"buffered"}`,
		`data: {"type":"response.completed","usage":{"input_tokens":1367,"output_tokens":5,"total_tokens":1372,"input_tokens_details":{"cached_tokens":1354}}}`,
		`data: [DONE]`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)
	info.RelayFormat = types.RelayFormatClaude
	info.OriginModelName = "gpt-5.6-luna"
	info.SetEstimatePromptTokens(905)

	usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 1367, usage.PromptTokens)
	require.Equal(t, 1354, usage.PromptTokensDetails.CachedTokens)
	require.NotNil(t, usage.BillingUsage)
	require.Equal(t, dto.BillingUsageSourceOAIResponses, usage.BillingUsage.Source)

	var response dto.ClaudeResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.Usage)
	require.Equal(t, 13, response.Usage.InputTokens)
	require.Equal(t, 5, response.Usage.OutputTokens)
	require.Equal(t, 1354, response.Usage.CacheReadInputTokens)
}

func TestOaiResponsesToChatStreamHandlerCarriesObservedUsageOnInterruption(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_cache","model":"gpt-5.6-luna","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"partial"}`,
		`data: {"type":"response.in_progress","usage":{"input_tokens":1367,"output_tokens":5,"total_tokens":1372,"input_tokens_details":{"cached_tokens":1354}}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude
	info.OriginModelName = "gpt-5.6-luna"
	info.SetEstimatePromptTokens(905)

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 1367, usage.PromptTokens)
	require.Equal(t, 1354, usage.PromptTokensDetails.CachedTokens)
	require.NotNil(t, usage.BillingUsage)
	require.Equal(t, dto.BillingUsageSourceOAIResponses, usage.BillingUsage.Source)
	require.Contains(t, recorder.Body.String(), "event: error")
}

func TestOaiResponsesToChatHandlerKeepsNonStreamCacheUsageForClaude(t *testing.T) {
	body := `{"id":"resp_cache","model":"gpt-5.6-luna","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1367,"output_tokens":5,"total_tokens":1372,"input_tokens_details":{"cached_tokens":1354}}}`
	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)
	info.RelayFormat = types.RelayFormatClaude
	info.OriginModelName = "gpt-5.6-luna"

	usage, apiErr := OaiResponsesToChatHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 1367, usage.PromptTokens)
	require.Equal(t, 1354, usage.PromptTokensDetails.CachedTokens)
	require.NotNil(t, usage.BillingUsage)
	require.Equal(t, dto.BillingUsageSourceOAIResponses, usage.BillingUsage.Source)

	var response dto.ClaudeResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.NotNil(t, response.Usage)
	require.Equal(t, 13, response.Usage.InputTokens)
	require.Equal(t, 5, response.Usage.OutputTokens)
	require.Equal(t, 1354, response.Usage.CacheReadInputTokens)
}

func TestOaiResponsesToChatStreamHandlerOmitsEmptyReadPagesForLunaClaude(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"provider-luna","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"I will inspect the image."}`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"Read"}}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"file_path\":\"/tmp/sentinel.png\",\"limit\":2000,"}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"\"pages\":\"\"}"}`,
		`data: {"type":"response.function_call_arguments.done","output_index":1,"item_id":"fc_1"}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"provider-luna","status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude
	info.OriginModelName = "gpt-5.6-luna"

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 5, usage.TotalTokens)
	got := recorder.Body.String()
	require.Contains(t, got, `"type":"text_delta","text":"I will inspect the image."`)
	require.Contains(t, got, `"name":"Read"`)
	require.JSONEq(t, `{"file_path":"/tmp/sentinel.png","limit":2000}`, claudePartialJSON(t, got))
	require.Contains(t, got, "event: message_stop")
}

func TestOaiResponsesToChatStreamHandlerPreservesReadPagesOutsideLuna(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"Read"}}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"file_path\":\"/tmp/doc.pdf\",\"pages\":\"1-5\"}"}`,
		`data: {"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1"}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude
	info.OriginModelName = "gpt-test"

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.JSONEq(t, `{"file_path":"/tmp/doc.pdf","pages":"1-5"}`, claudePartialJSON(t, recorder.Body.String()))
}

func TestOaiResponsesToChatHandlerOmitsEmptyReadPagesForLunaClaude(t *testing.T) {
	body := `{"id":"resp_1","model":"provider-luna","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"Read","arguments":{"file_path":"/tmp/sentinel.png","limit":9007199254740991,"pages":""}}],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`
	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)
	info.RelayFormat = types.RelayFormatClaude
	info.OriginModelName = "gpt-5.6-luna"

	usage, apiErr := OaiResponsesToChatHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 5, usage.TotalTokens)
	require.Contains(t, recorder.Body.String(), "9007199254740991")
	input := claudeToolInput(t, recorder.Body.String())
	require.Equal(t, "/tmp/sentinel.png", input["file_path"])
	require.Equal(t, float64(9007199254740991), input["limit"])
	require.NotContains(t, input, "pages")
}

func TestOaiResponsesToChatBufferedStreamHandlerOmitsEmptyReadPagesForLunaClaude(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"Read"}}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"file_path\":\"/tmp/sentinel.png\",\"pages\":\"\"}"}`,
		`data: {"type":"response.function_call_arguments.done","output_index":0,"item_id":"fc_1"}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"provider-luna","status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude
	info.OriginModelName = "gpt-5.6-luna"

	usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 5, usage.TotalTokens)
	require.Equal(t, map[string]any{"file_path": "/tmp/sentinel.png"}, claudeToolInput(t, recorder.Body.String()))
}

func TestNormalizeLunaReadToolArguments(t *testing.T) {
	tests := []struct {
		name        string
		toolName    string
		arguments   string
		want        string
		wantMatched bool
	}{
		{
			name:        "empty pages is removed without remarshal",
			toolName:    "Read",
			arguments:   `{"file_path":"/tmp/a.png","limit":9007199254740991,"pages":""}`,
			want:        `{"file_path":"/tmp/a.png","limit":9007199254740991}`,
			wantMatched: true,
		},
		{name: "legal pages", toolName: "Read", arguments: `{"pages":"1-5"}`, want: `{"pages":"1-5"}`, wantMatched: true},
		{name: "whitespace pages", toolName: "Read", arguments: `{"pages":" "}`, want: `{"pages":" "}`, wantMatched: true},
		{name: "null pages", toolName: "Read", arguments: `{"pages":null}`, want: `{"pages":null}`, wantMatched: true},
		{name: "numeric pages", toolName: "Read", arguments: `{"pages":1}`, want: `{"pages":1}`, wantMatched: true},
		{name: "nested pages", toolName: "Read", arguments: `{"options":{"pages":""}}`, want: `{"options":{"pages":""}}`, wantMatched: true},
		{name: "malformed json", toolName: "Read", arguments: `{"pages":""`, want: `{"pages":""`, wantMatched: true},
		{name: "other tool", toolName: "canvas_read", arguments: `{"pages":""}`, want: `{"pages":""}`, wantMatched: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, matched := normalizeLunaReadToolArguments(tt.toolName, tt.arguments)
			require.Equal(t, tt.wantMatched, matched)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestLunaReadToolArgumentsTransformScope(t *testing.T) {
	tests := []struct {
		name string
		info *relaycommon.RelayInfo
		want bool
	}{
		{name: "nil info"},
		{name: "OpenAI target", info: &relaycommon.RelayInfo{OriginModelName: "gpt-5.6-luna", RelayFormat: types.RelayFormatOpenAI}},
		{name: "other model", info: &relaycommon.RelayInfo{OriginModelName: "gpt-5.6-luna-preview", RelayFormat: types.RelayFormatClaude}},
		{name: "exact Luna Claude", info: &relaycommon.RelayInfo{OriginModelName: "gpt-5.6-luna", RelayFormat: types.RelayFormatClaude}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, lunaReadToolArgumentsTransform(tt.info) != nil)
		})
	}
}

func TestNormalizeResponsesToolArgumentsLeavesUnchangedArgumentsBytesAlone(t *testing.T) {
	response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{
		{Name: "Read", Arguments: []byte(`"{\"pages\":\"1-5\"}"`)},
		{Name: "canvas_read", Arguments: []byte(`{"pages":""}`)},
	}}
	wantRead := string(response.Output[0].Arguments)
	wantOther := string(response.Output[1].Arguments)

	normalizeResponsesToolArguments(response, normalizeLunaReadToolArguments)

	require.Equal(t, wantRead, string(response.Output[0].Arguments))
	require.Equal(t, wantOther, string(response.Output[1].Arguments))
}

func TestOaiResponsesToChatHandlerRejectsCompletedResponseWithoutVisibleOutput(t *testing.T) {
	body := `{"id":"resp_1","model":"gpt-test","status":"completed","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`
	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)

	usage, apiErr := OaiResponsesToChatHandler(c, info, resp)

	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
	require.Empty(t, recorder.Body.String())
}

func TestOaiResponsesToChatHandlerRejectsWhitespaceOnlyOutput(t *testing.T) {
	body := `{"id":"resp_1","model":"gpt-test","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":" \n\t "}]}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`
	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)

	usage, apiErr := OaiResponsesToChatHandler(c, info, resp)

	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
	require.Empty(t, recorder.Body.String())
}

func TestOaiResponsesToChatHandlerPreservesRefusalOutput(t *testing.T) {
	body := `{"id":"resp_1","model":"gpt-test","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I cannot help with that request."}]}],"usage":{"input_tokens":2,"output_tokens":6,"total_tokens":8}}`
	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)

	usage, apiErr := OaiResponsesToChatHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 8, usage.TotalTokens)
	require.Contains(t, recorder.Body.String(), "I cannot help with that request.")
}

func TestOaiResponsesToChatBufferedStreamHandlerRejectsMissingTerminal(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"partial text"}`,
		`data: [DONE]`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

	usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)

	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.Equal(t, types.ErrorCodeBadResponse, apiErr.GetErrorCode())
	require.Empty(t, recorder.Body.String())
}

func TestOaiResponsesToChatBufferedStreamHandlerRejectsCompletedResponseWithoutVisibleOutput(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

	usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)

	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
	require.Empty(t, recorder.Body.String())
}

func TestOaiResponsesToChatBufferedStreamHandlerRejectsWhitespaceOnlyOutput(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":" \n\t "}]}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

	usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)

	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
	require.Empty(t, recorder.Body.String())
}

func TestOaiResponsesToChatBufferedStreamHandlerPreservesRefusalOutput(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I cannot help with that request."}]}],"usage":{"input_tokens":2,"output_tokens":6,"total_tokens":8}}}`,
		``,
	}, "\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

	usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 8, usage.TotalTokens)
	require.Contains(t, recorder.Body.String(), "I cannot help with that request.")
}

func TestOaiResponsesToChatStreamHandlerRejectsMissingTerminalBeforeStreaming(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "EOF"},
		{name: "bare done", body: "data: [DONE]\n\n"},
		{name: "malformed event", body: "data: {not-json}\n\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder, resp, info := newResponsesChatTestContext(t, tt.body, true)
			info.RelayFormat = types.RelayFormatClaude

			usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

			require.Nil(t, usage)
			require.NotNil(t, apiErr)
			require.Equal(t, types.ErrorCodeBadResponse, apiErr.GetErrorCode())
			require.Empty(t, recorder.Body.String())
		})
	}
}

func TestOaiResponsesToChatStreamHandlerEmitsClaudeErrorWhenTerminalIsMissingAfterStart(t *testing.T) {
	body := `data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}` + "\n\n"
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Zero(t, usage.TotalTokens)
	require.True(t, info.UpstreamEmptyResponse)
	got := recorder.Body.String()
	require.Contains(t, got, "event: message_start")
	require.Contains(t, got, "event: error")
	require.Contains(t, got, `"type":"error"`)
	require.NotContains(t, got, "event: message_stop")
}

func TestOaiResponsesToChatStreamHandlerRejectsWhitespaceOnlyCompletedForOpenAI(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":" \n\t "}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed","usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Zero(t, usage.TotalTokens)
	require.True(t, info.UpstreamEmptyResponse)
	got := recorder.Body.String()
	require.Contains(t, got, `"error"`)
	require.NotContains(t, got, `"finish_reason":"stop"`)
}

func TestOaiResponsesToChatStreamHandlerPreservesRefusalDeltaForClaude(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.refusal.delta","delta":"I cannot help with that request."}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed","usage":{"input_tokens":2,"output_tokens":6,"total_tokens":8}}}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, 8, usage.TotalTokens)
	got := recorder.Body.String()
	require.Contains(t, got, `"type":"text_delta","text":"I cannot help with that request."`)
	require.Contains(t, got, "event: message_stop")
	require.NotContains(t, got, "event: error")
}

func TestOaiResponsesToChatStreamHandlerEmitsClaudeErrorOnParseInterruptionAfterStart(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {not-json}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.True(t, info.UpstreamEmptyResponse)
	got := recorder.Body.String()
	require.Contains(t, got, "event: message_start")
	require.Contains(t, got, "event: error")
	require.NotContains(t, got, "event: message_stop")
}

func TestOaiResponsesToChatStreamHandlerKeepsVisiblePartialOutputBillableOnInterruption(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"partial answer"}`,
		`data: {not-json}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.False(t, info.UpstreamEmptyResponse)
	got := recorder.Body.String()
	require.Contains(t, got, `"type":"text_delta","text":"partial answer"`)
	require.Contains(t, got, "event: error")
	require.NotContains(t, got, "event: message_stop")
}

func TestOaiResponsesToChatStreamHandlerRejectsEmptyIncompleteAsClaudeStreamError(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.incomplete","response":{"id":"resp_1","model":"gpt-test","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	got := recorder.Body.String()
	require.Contains(t, got, "event: message_start")
	require.Contains(t, got, "event: error")
	require.NotContains(t, got, "event: message_stop")
}

func TestOaiResponsesToChatStreamHandlerRejectsReasoningOnlyCompletedAsClaudeStreamError(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.reasoning_summary_text.delta","delta":"internal reasoning only"}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	got := recorder.Body.String()
	require.Contains(t, got, "event: content_block_start")
	require.Contains(t, got, `"type":"thinking"`)
	require.Contains(t, got, "event: error")
	require.NotContains(t, got, "event: message_stop")
}

func TestOaiResponsesToChatStreamHandlerRejectsMalformedToolOnlyCompletedAsClaudeStreamError(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed","output":[{"type":"function_call","arguments":"{}"}]}}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	got := recorder.Body.String()
	require.Contains(t, got, "event: error")
	require.NotContains(t, got, "event: message_stop")
}

func TestOaiResponsesToChatStreamHandlerAllowsIncompleteWithToolCall(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.incomplete","response":{"id":"resp_1","model":"gpt-test","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"canvas_read","arguments":"{}"}],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	got := recorder.Body.String()
	require.Contains(t, got, "event: content_block_start")
	require.Contains(t, got, `"name":"canvas_read"`)
	require.Contains(t, got, "event: message_stop")
	require.NotContains(t, got, "event: error")
}

func TestOaiResponsesToChatStreamHandlerCompletesClaudeStreamWithoutUpstreamUsage(t *testing.T) {
	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-test","status":"completed"}}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	got := recorder.Body.String()
	require.Contains(t, got, `"type":"text_delta","text":"hello"`)
	require.Contains(t, got, "event: message_delta")
	require.Contains(t, got, "event: message_stop")
	require.NotContains(t, got, "event: error")
	messageDelta := got[strings.Index(got, "event: message_delta"):]
	require.Regexp(t, `"output_tokens":[1-9][0-9]*`, messageDelta)
}

func TestOaiResponsesToChatStreamHandlerEmitsClaudeErrorOnTimeoutWithoutTerminal(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 1
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	c, recorder, resp, info := newResponsesChatTestContext(t, "", true)
	resp.Body = reader
	info.RelayFormat = types.RelayFormatClaude
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(writer, `data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`+"\n\n")
		written <- err
	}()

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)

	require.NoError(t, <-written)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	got := recorder.Body.String()
	require.Contains(t, got, "event: message_start")
	require.Contains(t, got, "event: error")
	require.NotContains(t, got, "event: message_stop")
}

func TestOaiResponsesToChatStreamHandlerConvertsClaudeSSETerminalsAndUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-test","created_at":1710000000}}`,
		`data: {"type":"response.output_text.delta","delta":"hello"}`,
		`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayFormat = types.RelayFormatClaude

	usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 2, usage.PromptTokens)
	assert.Equal(t, 3, usage.CompletionTokens)
	assert.Equal(t, 5, usage.TotalTokens)

	got := recorder.Body.String()
	assert.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
	assert.Equal(t, 1, strings.Count(got, "event: message_start\n"))
	assert.Equal(t, 1, strings.Count(got, "event: content_block_stop\n"))
	assert.Equal(t, 1, strings.Count(got, "event: message_delta\n"))
	assert.Equal(t, 1, strings.Count(got, "event: message_stop\n"))

	messageDeltaFrame := ""
	for frame := range strings.SplitSeq(got, "\n\n") {
		if strings.HasPrefix(frame, "event: message_delta\n") {
			messageDeltaFrame = frame
			break
		}
	}
	require.NotEmpty(t, messageDeltaFrame)
	assert.Contains(t, messageDeltaFrame, `"type":"message_delta"`)
	assert.Contains(t, messageDeltaFrame, `"stop_reason":"end_turn"`)
	assert.Contains(t, messageDeltaFrame, `"input_tokens":2`)
	assert.Contains(t, messageDeltaFrame, `"output_tokens":3`)
	requireOrderedSubstrings(t, got,
		"event: message_start\n",
		"event: content_block_stop\n",
		"event: message_delta\n",
		"event: message_stop\n",
	)
}

func TestResponsesReasoningOnlyPreservesEstimatedUsage(t *testing.T) {
	const response = `{"model":"gpt-test","status":"incomplete","output":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"plan only"}]}]}`
	const summary = `{"model":"gpt-test","status":"incomplete","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"plan only"}]}]}`
	const delta = "data: " + `{"type":"response.reasoning_text.delta","item_id":"rs","output_index":0,"delta":"plan only"}` + "\n\n"
	const empty = "data: " + `{"type":"response.incomplete","response":{"output":[]}}` + "\n\n"
	for _, tc := range []struct {
		name, body string
		wantOutput int
	}{
		{"json", response, 2},
		{"json summary", summary, 2},
		{"buffered summary", "data: " + `{"type":"response.incomplete","response":` + summary + "}\n\n", 2},
		{"recovered delta", delta + empty, 2},
		{"upstream usage", delta + strings.Replace(empty, `"output":[]`, `"output":[],"usage":{"input_tokens":7,"output_tokens":12,"total_tokens":19}`, 1), 12},
		{"buffered", "data: " + `{"type":"response.incomplete","response":` + response + "}\n\n", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, tc.body, false)
			info.SetEstimatePromptTokens(7)
			handle := OaiResponsesToChatBufferedStreamHandler
			if strings.HasPrefix(tc.name, "json") {
				resp.Header.Set("Content-Type", "application/json")
				handle = OaiResponsesToChatHandler
			}
			usage, err := handle(c, info, resp)
			require.Nil(t, err)
			require.NotNil(t, usage)
			var chat dto.OpenAITextResponse
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &chat))
			require.Len(t, chat.Choices, 1)
			choice := chat.Choices[0]
			assert.Empty(t, choice.Message.StringContent())
			assert.Equal(t, "plan only", choice.Message.GetReasoningContent())
			assert.Equal(t, "length", choice.FinishReason)
			assert.Equal(t, 7, usage.PromptTokens)
			assert.Equal(t, tc.wantOutput, usage.CompletionTokens)
			assert.Equal(t, tc.wantOutput, chat.Usage.CompletionTokens)
			assert.Equal(t, 7+tc.wantOutput, usage.TotalTokens)
			assert.Equal(t, usage.TotalTokens, chat.Usage.TotalTokens)
		})
	}
}

func TestBufferedResponsesReuseStreamUsage(t *testing.T) {
	const (
		reason  = `{"type":"reasoning","id":"rs","content":[{"type":"reasoning_text","text":"plan only"}],"summary":[{"type":"summary_text","text":"same thought"}]}`
		message = `{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":"ANSWER"}]}`
		body    = "data: " + `{"type":"response.output_item.done","output_index":0,"item":` + reason + "}\n\n" +
			"data: " + `{"type":"response.output_item.done","output_index":1,"item":` + message + "}\n\n" +
			"data: " + `{"type":"response.completed","response":{"status":"completed","output":[` + reason + "]}}\n\n"
	)
	for _, tc := range []struct {
		name, prefix string
		want         int
		estimated    bool
	}{
		{"recovered answer takes priority over reasoning", "", tokenkit.Count("gpt-test", "ANSWER"), true},
		{"earlier usage", "data: " + `{"type":"response.in_progress","response":{"usage":{"input_tokens":7,"output_tokens":12,"total_tokens":19}}}` + "\n\n", 12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, tc.prefix+body, false)
			info.SetEstimatePromptTokens(7)
			usage, err := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
			require.Nil(t, err)
			var result dto.OpenAITextResponse
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
			require.Len(t, result.Choices, 1)
			assert.Equal(t, "ANSWER", result.Choices[0].Message.StringContent())
			assert.Equal(t, "plan only", result.Choices[0].Message.GetReasoningContent())
			require.NotNil(t, info.Generation.Usage)
			assert.Equal(t, tc.want, info.Generation.Usage.CompletionTokens)
			assert.Equal(t, tc.want, usage.CompletionTokens)
			assert.Equal(t, tc.want, result.Usage.CompletionTokens)
			assert.Equal(t, tc.estimated, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
		})
	}
}

func TestBufferedResponsesMergePromptOnlyTerminal(t *testing.T) {
	const (
		early  = `data: {"type":"response.in_progress","response":{"usage":{"input_tokens":7,"input_tokens_details":{"cached_tokens":4},"output_tokens":12,"total_tokens":19}}}` + "\n"
		prefix = `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":9,"total_tokens":9`
		end    = `},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}}` + "\n"
	)
	for _, tc := range []struct {
		name, previous, details string
		cached, output          int
		estimated               bool
	}{
		{"terminal updates cache", early, `,"input_tokens_details":{"cached_tokens":3}`, 3, 12, false},
		{"omitted cache preserves snapshot", early, "", 4, 12, false},
		{"explicit zero clears cache", early, `,"input_tokens_details":{"cached_tokens":0}`, 0, 12, false},
		{"estimated output", "", "", 0, tokenkit.Count("gpt-test", "OK"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, tc.previous+prefix+tc.details+end, false)
			usage, err := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
			require.Nil(t, err)
			var result dto.OpenAITextResponse
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
			for _, u := range []*dto.Usage{info.Generation.Usage, usage, &result.Usage} {
				require.NotNil(t, u)
				assert.Equal(t, 9, u.PromptTokens)
				assert.Equal(t, tc.cached, u.PromptTokensDetails.CachedTokens)
				assert.Equal(t, tc.output, u.CompletionTokens)
				assert.Equal(t, 9+tc.output, u.TotalTokens)
			}
			assert.Equal(t, tc.estimated, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
		})
	}
}

func TestBufferedResponsesEstimateIncludesRecoveredMessage(t *testing.T) {
	const body = `data: {"type":"response.output_text.delta","output_index":0,"item_id":"m1","delta":"Hello"}
data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}}
data: {"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m2","role":"assistant","content":[{"type":"output_text","text":"Here is the rest of the answer."}]}}
data: {"type":"response.completed","response":{"status":"completed","output":[]}}
`
	c, w, resp, info := newResponsesChatTestContext(t, body, false)
	usage, err := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
	require.Nil(t, err)
	var result dto.OpenAITextResponse
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
	require.Len(t, result.Choices, 1)
	answer := result.Choices[0].Message.StringContent()
	assert.Equal(t, "Hello\n\nHere is the rest of the answer.", answer)
	want := tokenkit.Count(info.UpstreamModelName, answer)
	require.NotNil(t, info.Generation.Usage)
	assert.Equal(t, want, info.Generation.Usage.CompletionTokens)
	assert.Equal(t, want, usage.CompletionTokens)
	assert.Equal(t, want, result.Usage.CompletionTokens)
	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
}

func TestBufferedResponsesPreserveNonAnswerDeltas(t *testing.T) {
	const (
		thought = `data: {"type":"response.reasoning_text.delta","output_index":0,"delta":"plan only"}` + "\n"
		answer  = `data: {"type":"response.output_text.delta","output_index":1,"delta":"Hello"}` + "\n"
		tool    = `data: {"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc","call_id":"call","name":"read"}}
data: {"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"q\":\"example query\"}"}
`
		end  = `data: {"type":"response.completed","response":{"status":"completed","output":[]}}` + "\n"
		args = `{"q":"example query"}`
	)
	for _, tc := range []struct{ name, body, output string }{
		{"answer and tool", answer + tool, "Hello" + args},
		{"reasoning and tool", thought + tool, "plan only" + args},
		{"reasoning and answer", thought + answer, "plan onlyHello"},
		{"all three", thought + answer + tool, "plan onlyHello" + args},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, tc.body+end, false)
			usage, err := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
			require.Nil(t, err)
			var result dto.OpenAITextResponse
			require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
			want := tokenkit.Count(info.UpstreamModelName, tc.output)
			require.NotNil(t, info.Generation.Usage)
			assert.Equal(t, want, info.Generation.Usage.CompletionTokens)
			assert.Equal(t, want, usage.CompletionTokens)
			assert.Equal(t, want, result.Usage.CompletionTokens)
		})
	}
}

func TestOaiResponsesToChatBufferedStreamHandlerReturnsJSONFromSSE(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	body := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"buffered text"}`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup"}}`,
		`data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"q\":\"x\"}"}`,
		`data: {"type":"response.done","response":{"model":"gpt-test","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)

	usage, err := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	require.Equal(t, 3, usage.TotalTokens)

	got := recorder.Body.String()
	require.NotContains(t, got, `data:`)
	require.Contains(t, got, `"object":"chat.completion"`)
	require.Contains(t, got, `"content":"buffered text"`)
	require.Contains(t, got, `"name":"lookup"`)
	require.Contains(t, got, `"arguments":"{\"q\":\"x\"}"`)
	require.Contains(t, got, `"finish_reason":"tool_calls"`)
}

func TestResponsesBufferedToolRecoveryByFormat(t *testing.T) {
	const text = `{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`
	const pre = "data: " + `{"type":"response.output_item.done","output_index":0,"item":` + text + "}\n\n" +
		"data: " + `{"type":"response.output_item.done","output_index":1,"item":{"type":"custom_tool_call","id":"fc","call_id":"call","name":"read","input":"raw input"}}` + "\n\n"
	for _, tc := range []struct {
		name                  string
		format                types.RelayFormat
		event, status, finish string
	}{
		{"Chat preserves custom input", types.RelayFormatOpenAI, "response.completed", `"completed"`, `"finish_reason":"tool_calls"`},
		{"Claude cannot return custom results", types.RelayFormatClaude, "response.completed", `"completed"`, `"stop_reason":"end_turn"`},
		{"incomplete with null status", types.RelayFormatOpenAI, "response.incomplete", "null", `"finish_reason":"length"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := pre + "data: " + `{"type":"` + tc.event + `","response":{"status":` + tc.status + `,"output":[` + text + "]}}\n\n"
			c, w, resp, info := newResponsesChatTestContext(t, body, false)
			info.RelayFormat = tc.format
			_, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			got := w.Body.String()
			assert.Contains(t, got, tc.finish)
			assert.Contains(t, got, "answer")
			if tc.event == "response.completed" && tc.format == types.RelayFormatOpenAI {
				assert.Contains(t, got, "raw input")
			} else {
				assert.NotContains(t, got, `"name":"read"`)
			}
		})
	}
}

func TestOaiResponsesToChatBufferedStreamHandlerPreservesInterleavedClaudeContent(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	body := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"item_id":"rs_1","delta":"**Planning file inspection**"}`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
		`data: {"type":"response.output_text.delta","output_index":1,"item_id":"msg_1","delta":"I’ll inspect the starter repository."}`,
		`data: {"type":"response.output_item.added","output_index":2,"item":{"type":"reasoning","id":"rs_2","summary":[]}}`,
		`data: {"type":"response.reasoning_summary_text.delta","output_index":2,"item_id":"rs_2","delta":"**Clarifying environment task requirements**"}`,
		`data: {"type":"response.output_item.added","output_index":3,"item":{"type":"message","id":"msg_2","role":"assistant","content":[]}}`,
		`data: {"type":"response.output_text.delta","output_index":3,"item_id":"msg_2","delta":"What would you like me to build?"}`,
		`data: {"type":"response.done","response":{"id":"resp_1","model":"gpt-test","status":"completed","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, false)
	info.RelayFormat = types.RelayFormatClaude

	usage, apiErr := OaiResponsesToChatBufferedStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 3, usage.TotalTokens)

	var claudeResponse dto.ClaudeResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &claudeResponse))
	require.Len(t, claudeResponse.Content, 4)
	assert.Equal(t, []string{"thinking", "text", "thinking", "text"}, []string{
		claudeResponse.Content[0].Type,
		claudeResponse.Content[1].Type,
		claudeResponse.Content[2].Type,
		claudeResponse.Content[3].Type,
	})
	require.NotNil(t, claudeResponse.Content[0].Thinking)
	require.NotNil(t, claudeResponse.Content[2].Thinking)
	assert.Equal(t, "**Planning file inspection**", *claudeResponse.Content[0].Thinking)
	assert.Equal(t, "I’ll inspect the starter repository.", claudeResponse.Content[1].GetText())
	assert.Equal(t, "**Clarifying environment task requirements**", *claudeResponse.Content[2].Thinking)
	assert.Equal(t, "What would you like me to build?", claudeResponse.Content[3].GetText())
}

func TestOaiResponsesToChatHandlersRejectErrorEvents(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	cases := []struct {
		name    string
		event   string
		code    types.ErrorCode
		message string
		param   string
	}{
		{"standard", `{"type":"error","code":"server_error","message":"upstream overloaded","param":"model","sequence_number":1}`, "server_error", "upstream overloaded", "model"},
		{"nullable code", `{"type":"error","code":null,"message":"upstream overloaded","sequence_number":1}`, types.ErrorCodeBadResponse, "upstream overloaded", ""},
		{"legacy error", `{"type":"response.error"}`, types.ErrorCodeBadResponse, "responses stream error: response.error", ""},
		{"failed status", `{"type":"response.done","response":{"status":"failed","error":{"code":"failed","message":"not completed"}}}`, "failed", "not completed", ""},
		{"legacy failed", `{"type":"response.failed"}`, types.ErrorCodeBadResponse, "responses stream error: response.failed", ""},
		{"empty standard", `{"type":"error"}`, types.ErrorCodeBadResponse, "responses stream error: error", ""},
		{"nested error takes precedence", `{"type":"error","code":"server_error","message":"outer message","response":{"error":{"type":"invalid_request_error","code":"nested_error","message":"nested message"}}}`, "nested_error", "nested message", ""},
		{"nested failed", `{"type":"response.failed","response":{"error":{"type":"server_error","code":"nested_error","message":"nested message"}}}`, "nested_error", "nested message", ""},
	}
	for _, isStream := range []bool{false, true} {
		for _, tc := range cases {
			name := "buffered/"
			if isStream {
				name = "stream/"
			}
			t.Run(name+tc.name, func(t *testing.T) {
				body := "data: " + tc.event + "\n\n"
				c, recorder, resp, info := newResponsesChatTestContext(t, body, isStream)
				var usage *dto.Usage
				var apiErr *types.NewAPIError
				if isStream {
					usage, apiErr = OaiResponsesToChatStreamHandler(c, info, resp)
				} else {
					usage, apiErr = OaiResponsesToChatBufferedStreamHandler(c, info, resp)
				}
				require.NotNil(t, apiErr, "an upstream error must fail before any output is sent")
				assert.Nil(t, usage)
				assert.Empty(t, recorder.Body.String(), "do not synthesize a successful response after an error")
				clientErr := apiErr.ForClient()
				assert.Equal(t, tc.code, clientErr.GetErrorCode())
				assert.Equal(t, tc.message, clientErr.Error())
				assert.Equal(t, tc.param, clientErr.ToOpenAIError().Param)
				assert.Equal(t, string(tc.code), clientErr.ToClaudeError().Type)
				assert.False(t, types.IsSkipRetryError(apiErr), "errors before output may retry")
			})
		}
	}
}

func TestResponsesDiagnosticsDoNotDriveFailurePolicy(t *testing.T) {
	const upstream = "private-upstream.example"
	event := &dto.ResponsesStreamResponse{Type: "error", Code: string(types.ErrorCodeViolationFeeGrokCSAM), Message: service.CSAMViolationMarker, Param: upstream}
	apiErr := service.NormalizeViolationFeeError(responsesStreamAPIError(event))
	require.NotNil(t, apiErr)
	assert.Equal(t, types.ErrorCodeBadResponse, apiErr.GetErrorCode())
	assert.False(t, service.HasCSAMViolationMarker(apiErr))
	assert.False(t, types.IsSkipRetryError(apiErr))
	client := apiErr.ForClient()
	assert.Equal(t, event.Code, client.ToOpenAIError(upstream).Code)
	assert.Equal(t, event.Message, client.ToClaudeError(upstream).Message)
	assert.Empty(t, client.ToOpenAIError(upstream).Param)
	event.Code = upstream
	client = responsesStreamAPIError(event).ForClient()
	assert.NotEqual(t, upstream, client.ToOpenAIError(upstream).Code)
	assert.NotEqual(t, upstream, client.ToClaudeError(upstream).Type)
}

func TestOaiResponsesToChatStreamHandlerStopsOnErrorAfterOutput(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	const start = "data: " + `{"type":"response.created","response":{"id":"resp_1","model":"gpt-test"}}` + "\n\ndata: " + `{"type":"response.output_text.delta","delta":"hello"}` + "\n\n"
	for _, tc := range []struct {
		name, event string
		format      types.RelayFormat
	}{
		{"standard", `{"type":"error","code":"server_error","message":"upstream overloaded at https://private-upstream.example/v1/responses","sequence_number":3}`, types.RelayFormatOpenAI},
		{"failed with usage", `{"type":"response.failed","response":{"status":"failed","error":{"type":"server_error","code":"server_error","message":"upstream overloaded"},"usage":{"input_tokens":2,"output_tokens":8,"total_tokens":10}}}`, types.RelayFormatOpenAI},
		{"Claude", `{"type":"error","code":"server_error","message":"upstream overloaded"}`, types.RelayFormatClaude},
		{"Gemini", `{"type":"error","code":"server_error","message":"upstream overloaded"}`, types.RelayFormatGemini},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := tc.format
			c, recorder, resp, info := newResponsesChatTestContext(t, start+"data: "+tc.event+"\n\n", true)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://private-upstream.example")
			info.RelayFormat = format
			info.SetEstimatePromptTokens(2)
			usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 2, usage.PromptTokens)
			assert.Positive(t, usage.CompletionTokens)
			if tc.name == "failed with usage" {
				assert.Equal(t, 8, usage.CompletionTokens)
			}
			got := recorder.Body.String()
			assert.Contains(t, got, "hello")
			assert.NotContains(t, got, "private-upstream.example")
			assert.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
			assert.True(t, strings.HasSuffix(got, "\n\n"), "the final SSE event must end with a blank line")
			errorEvents := 0
			for frame := range strings.SplitSeq(got, "\n\n") {
				if frame == "" {
					continue
				}
				eventName, data := "", ""
				for line := range strings.SplitSeq(frame, "\n") {
					if value, ok := strings.CutPrefix(line, "event: "); ok {
						eventName = value
					} else if value, ok := strings.CutPrefix(line, "data: "); ok {
						data = value
					} else {
						assert.Failf(t, "invalid SSE line", "%q", line)
					}
				}
				require.NotEmpty(t, data, "every event must have an SSE data field")
				var event struct {
					Type  string             `json:"type"`
					Error *types.OpenAIError `json:"error"`
				}
				require.NoError(t, common.UnmarshalJsonStr(data, &event))
				if event.Error != nil {
					if format == types.RelayFormatClaude {
						assert.Equal(t, "error", eventName)
						assert.Equal(t, "error", event.Type)
					} else if format == types.RelayFormatGemini {
						assert.Equal(t, float64(http.StatusInternalServerError), event.Error.Code)
					} else {
						assert.Equal(t, "server_error", event.Error.Code)
					}
					assert.Contains(t, event.Error.Message, "upstream overloaded")
					errorEvents++
				}
			}
			assert.Equal(t, 1, errorEvents)
			assert.Equal(t, "failed", info.StreamStatus.ResponseOutcome())
			for _, marker := range []string{`"finish_reason":"stop"`, `"stop_reason":"end_turn"`, `"finishReason":"STOP"`, `message_stop`, `data: [DONE]`} {
				assert.NotContains(t, got, marker)
			}
		})
	}
}

func TestResponsesFailureBeforeGeminiOutput(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const (
		created = `data: {"type":"response.created","response":{"id":"r","model":"gpt-test"}}` + "\n\n"
		call    = `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"read"}}` + "\n\n"
		args    = `data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{}"}` + "\n\n"
		think   = `data: {"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"plan"}` + "\n\n"
	)
	for _, tc := range []struct{ name, pending, failure string }{
		{"pending tool", call + args, `{"type":"response.failed","response":{"status":"failed","usage":{"input_tokens":8,"output_tokens":3,"total_tokens":11}}}`},
		{"hidden reasoning", think, `{"type":"error","code":"server_error","message":"unavailable"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, created+tc.pending+"data: "+tc.failure+"\n\n", true)
			info.RelayFormat = types.RelayFormatGemini
			usage, err := OaiResponsesToChatStreamHandler(c, info, resp)
			require.NotNil(t, err)
			assert.False(t, types.IsSkipRetryError(err))
			assert.Nil(t, usage)
			assert.False(t, c.Writer.Written())
			assert.Empty(t, w.Body.String())
			assert.Equal(t, "failed", info.StreamStatus.ResponseOutcome())
			if tc.pending == call+args {
				require.NotNil(t, info.Generation.Usage)
				assert.Equal(t, 11, info.Generation.Usage.TotalTokens)
			}
		})
	}
}

func TestResponsesCancellationNeverReplaysTools(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const item = `{"type":"function_call","status":"completed","id":"fc","call_id":"c","name":"read","arguments":"{}"}`
	const call = `data: {"type":"response.output_item.done","output_index":0,"item":` + item + "}\n\n"
	for _, tc := range []struct {
		name, body string
		cancelled  bool
	}{
		{"JSON", `{"status":"cancelled","output":[` + item + `]}`, true},
		{"typed error", `{"status":"canceled","error":{"type":"server_error","message":"cancelled"}}`, true},
		{"invalid payload", `{"status":"cancelled","output":true}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, tc.body, false)
			resp.Header.Set("Content-Type", "application/json")
			usage, err := OaiResponsesToChatHandler(c, info, resp)
			require.NotNil(t, err)
			assert.Equal(t, tc.cancelled, types.IsSkipRetryError(err))
			assert.Nil(t, usage)
			assert.Empty(t, w.Body.String())
		})
	}
	for _, tc := range []struct{ name, terminal string }{
		{"cancelled", `{"type":"response.cancelled","response":{"status":"cancelled","output":[]}}`},
		{"canceled", `{"type":"response.canceled"}`},
		{"nested", `{"type":"response.done","response":{"status":"canceled","output":[]}}`},
	} {
		for _, stream := range []bool{false, true} {
			name := "buffered"
			handle := OaiResponsesToChatBufferedStreamHandler
			if stream {
				name = "gemini"
				handle = OaiResponsesToChatStreamHandler
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				c, w, resp, info := newResponsesChatTestContext(t, call+"data: "+tc.terminal+"\n\n", stream)
				if stream {
					info.RelayFormat = types.RelayFormatGemini
				}
				usage, err := handle(c, info, resp)
				require.NotNil(t, err)
				assert.True(t, types.IsSkipRetryError(err))
				assert.Nil(t, usage)
				assert.Empty(t, w.Body.String())
				assert.Equal(t, "cancelled", info.StreamStatus.ResponseOutcome())
			})
		}
	}
}

func TestOaiResponsesToChatStreamHandlerRejectsRetryAfterStart(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatClaude} {
		for _, started := range []bool{false, true} {
			for _, code := range []string{"server_error", "channel:no_available_key"} {
				name := string(format) + "/heartbeat"
				body := ""
				if started {
					name = string(format) + "/role only"
					body = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-test\"}}\n\n"
				}
				t.Run(name+"/"+code, func(t *testing.T) {
					body += "data: {\"type\":\"error\",\"code\":\"" + code + "\",\"message\":\"upstream overloaded\"}\n\n"
					c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
					info.RelayFormat = format
					info.SetEstimatePromptTokens(100)
					if !started {
						helper.SetEventStreamHeaders(c)
						require.NoError(t, helper.PingData(c))
					}
					usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
					require.NotNil(t, apiErr, "no generated content must remain a failed request so billing can refund")
					assert.Nil(t, usage, "a role-only event must not produce billable usage")
					assert.NotEmpty(t, recorder.Body.String())
					assert.Equal(t, started, types.IsSkipRetryError(apiErr), "only business output prevents retry")
					if started {
						assert.Equal(t, "stop", service.DecideRelayRetry(c, apiErr, 1).Action)
					}
				})
			}
		}
	}
}

func TestOaiChatToResponsesStreamHandlerConvertsSSEOrderAndUsage(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":\"x\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	usage, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, err)
	require.NotNil(t, usage)
	require.Equal(t, 2, usage.PromptTokens)
	require.Equal(t, 3, usage.CompletionTokens)
	require.Equal(t, 5, usage.TotalTokens)

	got := recorder.Body.String()
	require.Equal(t, "text/event-stream", recorder.Header().Get("Content-Type"))
	require.Contains(t, got, `event: response.created`)
	require.Contains(t, got, `event: response.output_text.delta`)
	require.Contains(t, got, `"delta":"hello"`)
	require.Contains(t, got, `event: response.function_call_arguments.delta`)
	require.Contains(t, got, `"delta":"{\"q\":\"x\"}"`)
	require.Contains(t, got, `event: response.completed`)
	require.Contains(t, got, `"input_tokens":2`)
	require.Contains(t, got, `"output_tokens":3`)
	require.Equal(t, []string{"response.completed"}, responsesTerminalEvents(t, got))
	requireOrderedSubstrings(t, got,
		`event: response.created`,
		`event: response.output_item.added`,
		`event: response.output_text.delta`,
		`event: response.output_item.added`,
		`event: response.function_call_arguments.delta`,
		`event: response.output_text.done`,
		`event: response.function_call_arguments.done`,
		`event: response.completed`,
	)
}

func TestOaiChatToResponsesStreamHandlerRetriesExactCompletedTerminalAfterWriteFailure(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"chatcmpl_upstream","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_upstream","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		`data: {"id":"chatcmpl_upstream","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	writer := &failOnceOnBridgeTerminalWriter{ResponseWriter: c.Writer, needle: `"type":"response.completed"`}
	c.Writer = writer

	usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.True(t, writer.failed, "fixture must fail the first response.completed data write")
	require.Equal(t, 2, usage.PromptTokens)
	require.Equal(t, 3, usage.CompletionTokens)
	require.Equal(t, 5, usage.TotalTokens)

	got := recorder.Body.String()
	require.Equal(t, []string{"response.completed"}, responsesTerminalEvents(t, got))

	var payload map[string]any
	require.NoError(t, common.UnmarshalJsonStr(responsesEventData(t, got, "response.completed"), &payload))
	response, ok := payload["response"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "chatcmpl-responses-test", response["id"])
	require.Equal(t, "completed", response["status"])
	usagePayload, ok := response["usage"].(map[string]any)
	require.True(t, ok)
	require.EqualValues(t, 2, usagePayload["input_tokens"])
	require.EqualValues(t, 3, usagePayload["output_tokens"])
	require.EqualValues(t, 5, usagePayload["total_tokens"])
}

func TestOaiChatToResponsesStreamHandlerTerminatesEarlyErrors(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	validChunk := `data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":null}]}`
	tests := []struct {
		name     string
		failure  string
		wantCode string
	}{
		{
			name:     "upstream error envelope",
			failure:  `data: {"error":{"message":"provider failed","type":"server_error","code":"server_error"}}`,
			wantCode: "server_error",
		},
		{
			name:     "upstream error envelope without type",
			failure:  `data: {"error":{"message":"provider failed","code":"server_error"}}`,
			wantCode: "server_error",
		},
		{
			name:     "capacity error after protocol output",
			failure:  `data: {"error":{"message":"We're currently experiencing high demand, which may cause temporary errors.","type":"server_error","code":"server_error"}}`,
			wantCode: "server_error",
		},
		{
			name:     "malformed chat chunk",
			failure:  `data: {not-json}`,
			wantCode: "bad_response_body",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := strings.Join([]string{validChunk, "", tt.failure, ""}, "\n")
			c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

			usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			got := recorder.Body.String()
			require.Equal(t, []string{"response.failed"}, responsesTerminalEvents(t, got))
			require.NotContains(t, got, "event: error")

			var payload map[string]any
			require.NoError(t, common.UnmarshalJsonStr(responsesEventData(t, got, "response.failed"), &payload))
			response, ok := payload["response"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "failed", response["status"])
			errorPayload, ok := response["error"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, tt.wantCode, errorPayload["code"])
		})
	}
}

func TestOaiChatToResponsesStreamHandlerMapsPreStreamServerErrorTo5xx(t *testing.T) {
	body := `data: {"error":{"message":"provider failed","type":"server_error","code":"server_error"}}` + "\n\n"
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
	require.NotNil(t, usage)
	require.NotNil(t, apiErr)
	require.GreaterOrEqual(t, apiErr.StatusCode, http.StatusInternalServerError)
	require.False(t, types.IsPreCommitStreamCapacityError(apiErr))
	require.Zero(t, recorder.Body.Len())
}

func TestOaiChatToResponsesStreamHandlerReturnsPreCommitCapacityFailureForRetry(t *testing.T) {
	body := `data: {"error":{"message":"We're currently experiencing high demand, which may cause temporary errors.","type":"server_error","code":"server_error"}}` + "\n\n"
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Writer.Header().Set("X-Before-Stream", "keep")
	resp.Header.Set("X-Codex-Turn-State", "failed-channel-state")
	info.BeginChannelAttempt()

	usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)

	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
	require.True(t, types.IsPreCommitStreamCapacityError(apiErr))
	require.False(t, c.Writer.Written())
	require.Empty(t, recorder.Body.String())
	require.Equal(t, "keep", c.Writer.Header().Get("X-Before-Stream"))
	require.Empty(t, c.Writer.Header().Get("X-Codex-Turn-State"))
	require.Empty(t, c.Writer.Header().Get("Content-Type"))
	require.Empty(t, c.Writer.Header().Get("Transfer-Encoding"))
	require.False(t, info.HasSendResponse())
	require.Equal(t, relaycommon.StreamEndReasonUpstreamFailed, info.StreamStatus.Snapshot().EndReason)
}

func TestOaiChatToResponsesStreamHandlerRetriesCapacityFailureAfterMetadataOnlyPrelude(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"error":{"message":"We're currently experiencing high demand, which may cause temporary errors.","type":"server_error","code":"server_error"}}`,
		``,
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info.BeginChannelAttempt()

	usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)

	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
	require.True(t, types.IsPreCommitStreamCapacityError(apiErr))
	require.False(t, c.Writer.Written())
	require.Empty(t, recorder.Body.String())
	require.False(t, info.HasSendResponse())
	require.Equal(t, relaycommon.StreamEndReasonUpstreamFailed, info.StreamStatus.Snapshot().EndReason)
}

func TestOaiChatToResponsesStreamHandlerDoesNotRetryErrorsAfterMetadataOnlyPrelude(t *testing.T) {
	tests := []struct {
		name    string
		failure string
	}{
		{
			name:    "ordinary upstream error",
			failure: `data: {"error":{"message":"provider failed","type":"server_error","code":"server_error"}}`,
		},
		{
			name:    "capacity error with usage",
			failure: `data: {"error":{"message":"We're currently experiencing high demand, which may cause temporary errors.","type":"server_error","code":"server_error"},"usage":{"prompt_tokens":1,"completion_tokens":0,"total_tokens":1}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := strings.Join([]string{
				`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
				tt.failure,
				``,
			}, "\n\n")
			c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

			usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)

			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			require.True(t, c.Writer.Written())
			require.Contains(t, recorder.Body.String(), `event: response.created`)
			require.Equal(t, []string{"response.failed"}, responsesTerminalEvents(t, recorder.Body.String()))
			require.Equal(t, relaycommon.StreamEndReasonUpstreamFailed, info.StreamStatus.Snapshot().EndReason)
		})
	}
}

func TestOaiChatToResponsesStreamHandlerTreatsPingAsPreCommitForCapacityRetry(t *testing.T) {
	body := `data: {"error":{"message":"We're currently experiencing high demand, which may cause temporary errors.","type":"server_error","code":"server_error"}}` + "\n\n"
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp.Header.Set("X-Codex-Turn-State", "failed-channel-state")
	info.BeginChannelAttempt()
	require.NoError(t, helper.PingData(c))

	usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)

	require.Nil(t, usage)
	require.NotNil(t, apiErr)
	require.True(t, types.IsPreCommitStreamCapacityError(apiErr))
	require.True(t, c.Writer.Written())
	require.Equal(t, ": PING\n\n", recorder.Body.String())
	require.NotContains(t, recorder.Body.String(), "response.failed")
	require.Equal(t, "failed-channel-state", c.Writer.Header().Get("X-Codex-Turn-State"))
	require.False(t, info.HasSendResponse())
	require.Equal(t, relaycommon.StreamEndReasonUpstreamFailed, info.StreamStatus.Snapshot().EndReason)
}

func TestOaiChatToResponsesStreamHandlerDoesNotRetryCapacityErrorWithUsageOrOutput(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "usage",
			body: `data: {"error":{"message":"We're currently experiencing high demand, which may cause temporary errors.","type":"server_error","code":"server_error"},"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}` + "\n\n",
		},
		{
			name: "output",
			body: `data: {"error":{"message":"We're currently experiencing high demand, which may cause temporary errors.","type":"server_error","code":"server_error"},"choices":[{"index":0,"message":{"role":"assistant","content":"partial"},"finish_reason":"stop"}]}` + "\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder, resp, info := newResponsesChatTestContext(t, tt.body, true)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

			usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)

			require.NotNil(t, usage)
			require.NotNil(t, apiErr)
			require.False(t, types.IsPreCommitStreamCapacityError(apiErr))
			require.False(t, c.Writer.Written())
			require.Empty(t, recorder.Body.String())
		})
	}
}

func TestOaiChatToResponsesStreamHandlerScannerErrorAfterPartialWritesFailed(t *testing.T) {
	validChunk := `data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":null}]}` + "\n\n"
	c, recorder, resp, info := newResponsesChatTestContext(t, "", true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(validChunk), readError{err: errors.New("upstream read failed")}))

	usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Equal(t, []string{"response.failed"}, responsesTerminalEvents(t, recorder.Body.String()))
	require.Equal(t, relaycommon.StreamEndReasonUpstreamFailed, info.StreamStatus.Snapshot().EndReason)
}

func TestOaiChatToResponsesStreamHandlerRejectsEmptyUpstream(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "empty body"},
		{name: "bare done", body: "data: [DONE]\n\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder, resp, info := newResponsesChatTestContext(t, tt.body, true)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

			usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
			require.NotNil(t, usage)
			require.NotNil(t, apiErr)
			require.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
			require.Empty(t, responsesTerminalEvents(t, recorder.Body.String()))
		})
	}
}

func TestOaiChatToResponsesStreamHandlerTreatsPingOnlyStreamAsEmpty(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "EOF"},
		{name: "done", body: "data: [DONE]\n\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder, resp, info := newResponsesChatTestContext(t, tt.body, true)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			require.NoError(t, helper.PingData(c))

			usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)

			got := recorder.Body.String()
			require.Contains(t, got, ": PING")
			require.Equal(t, []string{"response.failed"}, responsesTerminalEvents(t, got))

			var payload map[string]any
			require.NoError(t, common.UnmarshalJsonStr(responsesEventData(t, got, "response.failed"), &payload))
			response, ok := payload["response"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "failed", response["status"])
			errorPayload, ok := response["error"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, string(types.ErrorCodeEmptyResponse), errorPayload["code"])
			require.Equal(t, relaycommon.StreamEndReasonUpstreamFailed, info.StreamStatus.Snapshot().EndReason)
		})
	}
}

func TestOaiChatToResponsesStreamHandlerRejectsSemanticallyEmptyChunks(t *testing.T) {
	tests := []struct {
		name       string
		chunk      string
		terminator string
	}{
		{
			name:  "empty choices then EOF",
			chunk: `{"id":"chatcmpl_upstream","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[]}`,
		},
		{
			name:       "empty choices then done",
			chunk:      `{"id":"chatcmpl_upstream","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[]}`,
			terminator: "data: [DONE]\n\n",
		},
		{
			name:  "role only then EOF",
			chunk: `{"id":"chatcmpl_upstream","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		},
		{
			name:       "role only then done",
			chunk:      `{"id":"chatcmpl_upstream","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
			terminator: "data: [DONE]\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := "data: " + tt.chunk + "\n\n" + tt.terminator
			c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

			usage, apiErr := OaiChatToResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)

			got := recorder.Body.String()
			require.Contains(t, got, "event: response.created")
			require.Equal(t, []string{"response.failed"}, responsesTerminalEvents(t, got))

			var payload map[string]any
			require.NoError(t, common.UnmarshalJsonStr(responsesEventData(t, got, "response.failed"), &payload))
			response, ok := payload["response"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, "failed", response["status"])
			errorPayload, ok := response["error"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, string(types.ErrorCodeEmptyResponse), errorPayload["code"])
			require.Equal(t, relaycommon.StreamEndReasonUpstreamFailed, info.StreamStatus.Snapshot().EndReason)
		})
	}
}

func TestOaiChatToResponsesStreamHandlerRestoresCodexCustomToolCall(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_exec","type":"function","function":{"name":"exec","arguments":"{\"input\":"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls -la\"}"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl_1","object":"chat.completion.chunk","created":1710000000,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		``,
	}, "\n")

	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	tools, marshalErr := common.Marshal([]map[string]any{
		{"type": "custom", "name": "exec", "description": "Run a shell command", "format": map[string]any{"type": "text"}},
	})
	require.NoError(t, marshalErr)
	converted, convertErr := service.ConvertRequestByID(c, info, relayconvert.ConverterOpenAIResponsesToOpenAIChat, &dto.OpenAIResponsesRequest{
		Model: "gpt-test",
		Input: []byte(`"list files"`),
		Tools: tools,
	})
	require.NoError(t, convertErr)
	chatRequest, ok := converted.Value.(*dto.GeneralOpenAIRequest)
	require.True(t, ok)
	require.Len(t, chatRequest.Tools, 1)
	assert.Equal(t, "function", chatRequest.Tools[0].Type)
	assert.Equal(t, "exec", chatRequest.Tools[0].Function.Name)

	_, err := OaiChatToResponsesStreamHandler(c, info, resp)
	require.Nil(t, err)

	got := recorder.Body.String()
	assert.NotContains(t, got, `event: response.function_call_arguments`)
	assert.Contains(t, got, `"delta":"ls -la"`)
	assert.Contains(t, got, `"input":"ls -la"`)
	requireOrderedSubstrings(t, got,
		`event: response.output_item.added`,
		`"type":"custom_tool_call"`,
		`event: response.custom_tool_call_input.delta`,
		`event: response.custom_tool_call_input.done`,
		`event: response.output_item.done`,
		`event: response.completed`,
		`"type":"custom_tool_call"`,
	)
}

func requireOrderedSubstrings(t *testing.T, s string, parts ...string) {
	t.Helper()

	offset := 0
	for _, part := range parts {
		idx := strings.Index(s[offset:], part)
		require.NotEqualf(t, -1, idx, "missing %q after byte offset %d", part, offset)
		offset += idx + len(part)
	}
}

func claudePartialJSON(t *testing.T, stream string) string {
	t.Helper()
	var partial strings.Builder
	for _, line := range strings.Split(stream, "\n") {
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == line {
			continue
		}
		var response dto.ClaudeResponse
		if err := common.UnmarshalJsonStr(data, &response); err != nil {
			continue
		}
		if response.Delta != nil && response.Delta.PartialJson != nil {
			partial.WriteString(*response.Delta.PartialJson)
		}
	}
	return partial.String()
}

func claudeToolInput(t *testing.T, body string) map[string]any {
	t.Helper()
	var response dto.ClaudeResponse
	require.NoError(t, common.UnmarshalJsonStr(body, &response))
	for _, content := range response.Content {
		if content.Type != "tool_use" {
			continue
		}
		input, ok := content.Input.(map[string]any)
		require.True(t, ok)
		return input
	}
	require.FailNow(t, "Claude response did not contain a tool_use block")
	return nil
}

type readError struct {
	err error
}

type failOnceOnBridgeTerminalWriter struct {
	gin.ResponseWriter
	needle string
	failed bool
}

func (w *failOnceOnBridgeTerminalWriter) Write(data []byte) (int, error) {
	if !w.failed && strings.Contains(string(data), w.needle) {
		w.failed = true
		return 0, io.ErrClosedPipe
	}
	return w.ResponseWriter.Write(data)
}

func (r readError) Read([]byte) (int, error) {
	return 0, r.err
}
