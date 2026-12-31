package oaichat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatCompletionsRequestToResponsesRequestInstructionsAndTools(t *testing.T) {
	req := &dto.GeneralOpenAIRequest{
		Model: "gpt-test",
		N:     lo.ToPtr(1),
		Messages: []dto.Message{
			{Role: "system", Content: "system rules"},
			{Role: "developer", Content: "developer rules"},
			{Role: "user", Content: []any{
				map[string]any{"type": "text", "text": "look"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.test/a.png"}},
			}},
			assistantMessageWithTool("partial text", "call_1", "lookup", `{"q":"x"}`),
			{Role: "tool", ToolCallId: "call_1", Content: "tool result"},
		},
	}

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, req)
	require.NoError(t, err)

	assert.Equal(t, "gpt-test", got.Model)
	assert.Equal(t, `"system rules\n\ndeveloper rules"`, string(got.Instructions))
	assert.Equal(t, "input_image", ojson.GetBytes(got.Input, "0.content.1.type").String())
	assert.Equal(t, "function_call", ojson.GetBytes(got.Input, "2.type").String())
	assert.Equal(t, "call_1", ojson.GetBytes(got.Input, "2.call_id").String())
	assert.Equal(t, "function_call_output", ojson.GetBytes(got.Input, "3.type").String())
}

func TestChatCompletionsRequestToResponsesRequestImageDetail(t *testing.T) {
	tests := []struct {
		name     string
		imageURL any
		want     string
	}{
		{name: "object without detail defaults to auto", imageURL: map[string]any{"url": "https://example.test/a.png"}, want: "auto"},
		{name: "low detail is preserved", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "low"}, want: "low"},
		{name: "high detail is preserved", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "high"}, want: "high"},
		{name: "auto detail is preserved", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "auto"}, want: "auto"},
		{name: "original detail is preserved", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "original"}, want: "original"},
		{name: "unknown detail falls back to auto", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "bogus"}, want: "auto"},
		{name: "plain string url defaults to auto", imageURL: "https://example.test/a.png", want: "auto"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
				Model: "gpt-test",
				Messages: []dto.Message{{Role: "user", Content: []any{
					map[string]any{"type": "image_url", "image_url": tt.imageURL},
				}}},
			})
			require.NoError(t, err)

			assert.Equal(t, "input_image", ojson.GetBytes(got.Input, "0.content.0.type").String())
			assert.Equal(t, tt.want, ojson.GetBytes(got.Input, "0.content.0.detail").String())
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestPreservesPromptCacheKey(t *testing.T) {
	t.Run("present", func(t *testing.T) {
		key := "session-\"quoted\"\\path\n世界"
		got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
			Model:          "gpt-test",
			Messages:       []dto.Message{{Role: "user", Content: "hello"}},
			PromptCacheKey: key,
		})
		require.NoError(t, err)

		keyRaw, err := kitutil.Marshal(key)
		require.NoError(t, err)
		assert.Equal(t, keyRaw, []byte(got.PromptCacheKey))

		encoded, err := kitutil.Marshal(got)
		require.NoError(t, err)
		assert.Equal(t, key, ojson.GetBytes(encoded, "prompt_cache_key").String())
	})

	t.Run("absent", func(t *testing.T) {
		got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
			Model:    "gpt-test",
			Messages: []dto.Message{{Role: "user", Content: "hello"}},
		})
		require.NoError(t, err)

		encoded, err := kitutil.Marshal(got)
		require.NoError(t, err)
		assert.False(t, ojson.GetBytes(encoded, "prompt_cache_key").Exists())
	})
}

func TestChatCompletionsRequestToResponsesRequestCacheControls(t *testing.T) {
	for _, tc := range []struct {
		name, options, retention, wantOptions, wantError string
	}{
		{name: "shared options", options: `{"mode":"implicit","ttl":"30m"}`, wantOptions: `{"mode":"implicit","ttl":"30m"}`},
		{name: "legacy retention stays independent", retention: `"24h"`},
		{name: "absent"},
		{name: "null", options: `null`},
		{name: "empty", options: `{}`},
		{name: "explicit without breakpoints", options: `{"mode":"explicit"}`, wantOptions: `{"mode":"explicit"}`},
		{name: "long TTL accepted by Responses", options: `{"ttl":"12h"}`, wantOptions: `{"ttl":"12h"}`},
		{name: "diagnostics supported by Responses", options: `{"comparison_response_id":"resp_1","prewarm":false}`, wantOptions: `{"comparison_response_id":"resp_1"}`},
		{name: "invalid lifetime", options: `{"ttl":"24h"}`, wantError: "prompt_cache_options.ttl"},
		{name: "Responses-only prewarm", options: `{"prewarm":true}`, wantError: "prompt_cache_options.prewarm"},
		{name: "malformed mode", options: `{"mode":true}`, wantError: "prompt_cache_options.mode"},
		{name: "unknown option", options: `{"extra":true}`, wantError: "unsupported field \"extra\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &dto.GeneralOpenAIRequest{
				Model:                "gpt-test",
				Messages:             []dto.Message{{Role: "user", Content: "stable prompt"}},
				PromptCacheOptions:   json.RawMessage(tc.options),
				PromptCacheRetention: json.RawMessage(tc.retention),
			}
			converted, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, request)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Nil(t, converted)
				return
			}
			require.NoError(t, err)
			encoded, err := kitutil.Marshal(converted)
			require.NoError(t, err)
			for name, expected := range map[string]string{"prompt_cache_options": tc.wantOptions, "prompt_cache_retention": tc.retention} {
				if expected == "" {
					assert.False(t, ojson.GetBytes(encoded, name).Exists(), name)
				} else {
					assert.JSONEq(t, expected, ojson.GetBytes(encoded, name).Raw, name)
				}
			}
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestCacheBreakpoints(t *testing.T) {
	for _, tc := range []struct {
		name, request, wantPath string
	}{
		{
			name:     "cannot drop malformed marked content",
			request:  `{"messages":[{"role":"user","content":[{"type":"other","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"text","text":"rest"}]}]}`,
			wantPath: "messages[0].content with prompt_cache_breakpoint",
		},
		{
			name:     "implicit mode by omission",
			request:  `{"messages":[{"role":"user","content":[{"type":"text","text":"prefix","prompt_cache_breakpoint":{}}]}]}`,
			wantPath: "messages[0].content[0].prompt_cache_breakpoint",
		},
		{
			name:     "assistant breakpoint must still be valid",
			request:  `{"messages":[{"role":"assistant","content":[{"type":"text","text":"prefix","prompt_cache_breakpoint":{"mode":"invalid"}}]}]}`,
			wantPath: "messages[0].content[0].prompt_cache_breakpoint",
		},
		{
			name:     "explicit mode with a tool message",
			request:  `{"prompt_cache_options":{"mode":"explicit"},"messages":[{"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"prefix","prompt_cache_breakpoint":{"ttl":"30m"}}]}]}`,
			wantPath: "messages[0].content[0].prompt_cache_breakpoint",
		},
		{
			name:    "text and function parameter names",
			request: `{"messages":[{"role":"user","content":[{"type":"text","text":"{\"prompt_cache_breakpoint\":{}}"}]}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"prompt_cache_breakpoint":{"type":"string"}}}}}]}`,
		},
		{
			name:     "prediction content array",
			request:  `{"messages":[{"role":"user","content":"hello"}],"prediction":{"type":"content","content":[{"type":"text","text":"prefix","prompt_cache_breakpoint":{}}]}}`,
			wantPath: "prediction.content[0].prompt_cache_breakpoint",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req dto.GeneralOpenAIRequest
			require.NoError(t, kitutil.Unmarshal([]byte(tc.request), &req))
			req.Model = "gpt-test"
			converted, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &req)
			if tc.wantPath != "" {
				require.ErrorContains(t, err, tc.wantPath)
				assert.Nil(t, converted)
				return
			}
			require.NoError(t, err)
			assert.Contains(t, string(converted.Input), "prompt_cache_breakpoint")
			assert.Contains(t, string(converted.Tools), "prompt_cache_breakpoint")
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestPreservesQwenThinkingBudget(t *testing.T) {
	tests := []struct {
		name   string
		budget json.RawMessage
		want   int64
	}{
		{name: "positive budget", budget: json.RawMessage(`128`), want: 128},
		{name: "zero budget", budget: json.RawMessage(`0`), want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &dto.GeneralOpenAIRequest{
				Model:          "qwen-plus",
				EnableThinking: json.RawMessage(`true`),
				ThinkingBudget: tt.budget,
				Messages: []dto.Message{
					{Role: "user", Content: "hello"},
				},
			}

			got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, req)
			require.NoError(t, err)
			assert.Equal(t, tt.budget, got.ThinkingBudget)

			encoded, err := kitutil.Marshal(got)
			require.NoError(t, err)

			assert.True(t, ojson.GetBytes(encoded, "enable_thinking").Bool())
			value := ojson.GetBytes(encoded, "thinking_budget")
			assert.True(t, value.Exists())
			assert.Equal(t, tt.want, value.Int())
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestRejectsMultipleChoices(t *testing.T) {
	_, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-test",
		N:     lo.ToPtr(2),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "n>1")
}

func TestChatCompletionsRequestToResponsesRequestPreservesPenalties(t *testing.T) {
	tests := []struct {
		name          string
		frequency     *float64
		frequencyWant json.RawMessage
		presence      *float64
		presenceWant  json.RawMessage
	}{
		{
			name:          "positive values",
			frequency:     lo.ToPtr(0.5),
			frequencyWant: json.RawMessage(`0.5`),
			presence:      lo.ToPtr(1.5),
			presenceWant:  json.RawMessage(`1.5`),
		},
		{
			name:          "explicit zero values",
			frequency:     lo.ToPtr(0.0),
			frequencyWant: json.RawMessage(`0`),
			presence:      lo.ToPtr(0.0),
			presenceWant:  json.RawMessage(`0`),
		},
		{
			name:      "unset stays nil",
			frequency: nil,
			presence:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
				Model:            "gpt-test",
				Messages:         []dto.Message{{Role: "user", Content: "hello"}},
				FrequencyPenalty: tt.frequency,
				PresencePenalty:  tt.presence,
			})
			require.NoError(t, err)

			assert.Equal(t, tt.frequencyWant, got.FrequencyPenalty)
			assert.Equal(t, tt.presenceWant, got.PresencePenalty)
		})
	}
}

func assistantMessageWithTool(content string, id string, name string, args string) dto.Message {
	msg := dto.Message{Role: "assistant", Content: content}
	msg.SetToolCalls([]dto.ToolCallRequest{
		{
			ID:   id,
			Type: "function",
			Function: dto.FunctionRequest{
				Name:      name,
				Arguments: args,
			},
		},
	})
	return msg
}

func TestChatCompletionsRequestToResponsesRequestMapsCacheBreakpointsStably(t *testing.T) {
	for _, model := range []string{"gpt-5.6-luna", "openai/gpt-5.6-luna"} {
		t.Run(model, func(t *testing.T) {
			system := dto.Message{Role: "system"}
			system.SetMediaContent([]dto.MediaContent{{
				Type:         dto.ContentTypeText,
				Text:         "stable system prompt",
				CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
			}})
			request := &dto.GeneralOpenAIRequest{
				Model:          model,
				PromptCacheKey: "claude-affinity-key",
				Messages: []dto.Message{
					system,
					{Role: "user", Content: "variable question"},
				},
			}

			first, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, request)
			require.NoError(t, err)
			second, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, request)
			require.NoError(t, err)

			firstJSON, err := kitutil.Marshal(first)
			require.NoError(t, err)
			secondJSON, err := kitutil.Marshal(second)
			require.NoError(t, err)
			assert.True(t, bytes.Equal(firstJSON, secondJSON), "identical requests must serialize byte-for-byte identically")
			assert.Equal(t, model, ojson.GetBytes(firstJSON, "model").String())
			assert.Equal(t, "claude-affinity-key", ojson.GetBytes(firstJSON, "prompt_cache_key").String())
			assert.Equal(t, "explicit", ojson.GetBytes(firstJSON, "prompt_cache_options.mode").String())
			assert.Equal(t, "developer", ojson.GetBytes(firstJSON, "input.0.role").String())
			assert.Equal(t, "explicit", ojson.GetBytes(firstJSON, "input.0.content.0.prompt_cache_breakpoint.mode").String())
			assert.False(t, ojson.GetBytes(firstJSON, "instructions").Exists())
			assert.Equal(t, "variable question", ojson.GetBytes(firstJSON, "input.1.content").String())
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestDoesNotSendExplicitCachingToOlderModels(t *testing.T) {
	message := dto.Message{Role: "user"}
	message.SetMediaContent([]dto.MediaContent{{
		Type:         dto.ContentTypeText,
		Text:         "stable prefix",
		CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
	}})

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model:    "openai/gpt-5.2",
		Messages: []dto.Message{message},
	})
	require.NoError(t, err)

	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.False(t, ojson.GetBytes(encoded, "prompt_cache_options").Exists())
	assert.False(t, ojson.GetBytes(encoded, "input.0.content.0.prompt_cache_breakpoint").Exists())
}

func TestChatCompletionsRequestToResponsesRequestKeepsSystemInstructionsForOlderModels(t *testing.T) {
	system := dto.Message{Role: "system"}
	system.SetMediaContent([]dto.MediaContent{{
		Type:         dto.ContentTypeText,
		Text:         "stable system prompt",
		CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
	}})

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model:    "gpt-5.5",
		Messages: []dto.Message{system, {Role: "user", Content: "hello"}},
	})
	require.NoError(t, err)

	assert.JSONEq(t, `"stable system prompt"`, string(got.Instructions))
	assert.Equal(t, "hello", ojson.GetBytes(got.Input, "0.content").String())
	assert.Equal(t, "user", ojson.GetBytes(got.Input, "0.role").String())
	assert.Empty(t, got.PromptCacheOptions)
}

func TestChatCompletionsRequestToResponsesRequestTransfersAssistantAndRollingCacheBreakpoints(t *testing.T) {
	messages := []dto.Message{
		cachedTextMessage("system", "stable system prompt"),
		cachedTextMessage("user", "historical user 1"),
		cachedTextMessage("assistant", "historical assistant 1"),
		mediaTextMessage("user", "historical user 2", "historical user 2 tail"),
		cachedTextMessage("assistant", "historical assistant 2"),
		mediaTextMessage("user", "latest user message", "latest user tail"),
	}

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model:    "openai/gpt-5.6-luna",
		Messages: messages,
	})
	require.NoError(t, err)

	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "prompt_cache_options.mode").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.0.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "output_text", ojson.GetBytes(encoded, "input.2.content.0.type").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.3.content.0.prompt_cache_breakpoint.mode").String())
	assert.False(t, ojson.GetBytes(encoded, "input.3.content.1.prompt_cache_breakpoint").Exists())
	assert.Equal(t, "output_text", ojson.GetBytes(encoded, "input.4.content.0.type").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.5.content.0.prompt_cache_breakpoint.mode").String())
	assert.False(t, ojson.GetBytes(encoded, "input.5.content.1.prompt_cache_breakpoint").Exists())
	assert.Equal(t, 4, CountResponsesPromptCacheBreakpoints(got.Input))
	assertNoOutputTextPromptCacheBreakpoints(t, got.Input)
}

func TestChatCompletionsRequestToResponsesRequestAddsRollingBreakpointsBeforeLastTwoAssistants(t *testing.T) {
	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-5.6-terra",
		Messages: []dto.Message{
			{Role: "user", Content: "historical user 1"},
			mediaTextMessage("assistant", "historical assistant 1"),
			mediaTextMessage("user", "historical user 2", "historical user 2 tail"),
			mediaTextMessage("assistant", "historical assistant 2"),
			cachedTextMessage("user", "latest user"),
		},
	})
	require.NoError(t, err)

	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.0.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "output_text", ojson.GetBytes(encoded, "input.1.content.0.type").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.2.content.0.prompt_cache_breakpoint.mode").String())
	assert.False(t, ojson.GetBytes(encoded, "input.2.content.1.prompt_cache_breakpoint").Exists())
	assert.Equal(t, "output_text", ojson.GetBytes(encoded, "input.3.content.0.type").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.4.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, 3, CountResponsesPromptCacheBreakpoints(got.Input))
	assertNoOutputTextPromptCacheBreakpoints(t, got.Input)
}

func TestChatCompletionsRequestToResponsesRequestKeepsPreviousRollingBreakpointAcrossTurnBoundary(t *testing.T) {
	previousRequest, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-5.6-luna",
		Messages: []dto.Message{
			cachedTextMessage("system", "stable system prompt"),
			mediaTextMessage("user", "previous rolling host"),
			assistantMessageWithTool("tool-use assistant", "call_1", "canvas_read", `{}`),
			{Role: "tool", ToolCallId: "call_1", Content: "tool output"},
			mediaTextMessage("user", "tool-result companion text"),
		},
	})
	require.NoError(t, err)

	boundaryRequest, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-5.6-luna",
		Messages: []dto.Message{
			cachedTextMessage("system", "stable system prompt"),
			mediaTextMessage("user", "previous rolling host"),
			assistantMessageWithTool("tool-use assistant", "call_1", "canvas_read", `{}`),
			{Role: "tool", ToolCallId: "call_1", Content: "tool output"},
			mediaTextMessage("user", "tool-result companion text"),
			mediaTextMessage("assistant", "terminal assistant"),
			cachedTextMessage("user", "next turn user"),
		},
	})
	require.NoError(t, err)

	previousJSON, err := kitutil.Marshal(previousRequest)
	require.NoError(t, err)
	boundaryJSON, err := kitutil.Marshal(boundaryRequest)
	require.NoError(t, err)
	assert.Equal(t, "explicit", ojson.GetBytes(previousJSON, "input.1.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "explicit", ojson.GetBytes(boundaryJSON, "input.1.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "function_call_output", ojson.GetBytes(boundaryJSON, "input.4.type").String())
	assert.Equal(t, "explicit", ojson.GetBytes(boundaryJSON, "input.5.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "explicit", ojson.GetBytes(boundaryJSON, "input.7.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, 4, CountResponsesPromptCacheBreakpoints(boundaryRequest.Input))
	assertNoOutputTextPromptCacheBreakpoints(t, boundaryRequest.Input)
}

func TestChatCompletionsRequestToResponsesRequestTransfersAssistantCacheBreakpointBackward(t *testing.T) {
	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-5.6-luna",
		Messages: []dto.Message{
			mediaTextMessage("user", "preceding user"),
			cachedTextMessage("assistant", "terminal assistant"),
		},
	})
	require.NoError(t, err)

	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.0.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "output_text", ojson.GetBytes(encoded, "input.1.content.0.type").String())
	assert.Equal(t, 1, CountResponsesPromptCacheBreakpoints(got.Input))
	assertNoOutputTextPromptCacheBreakpoints(t, got.Input)
}

func TestChatCompletionsRequestToResponsesRequestTransfersAssistantNonTextCacheControl(t *testing.T) {
	assistant := dto.Message{Role: "assistant"}
	assistant.SetMediaContent([]dto.MediaContent{
		{
			Type:         dto.ContentTypeImageURL,
			ImageUrl:     "https://example.test/image.png",
			CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
		},
		{
			Type: dto.ContentTypeText,
			Text: "assistant text",
		},
	})

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-5.6-luna",
		Messages: []dto.Message{
			{Role: "user", Content: "preceding user"},
			assistant,
		},
	})
	require.NoError(t, err)

	assert.Equal(t, 1, CountResponsesPromptCacheBreakpoints(got.Input))
	assertNoOutputTextPromptCacheBreakpoints(t, got.Input)

	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.False(t, ojson.GetBytes(encoded, "input.1.content.0.prompt_cache_breakpoint").Exists())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.0.content.0.prompt_cache_breakpoint.mode").String())
}

func TestChatCompletionsRequestToResponsesRequestTransfersAssistantCacheBreakpointToDeveloper(t *testing.T) {
	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-5.6-luna",
		Messages: []dto.Message{
			{Role: "user", Content: "first user"},
			cachedTextMessage("assistant", "assistant history"),
			{Role: "developer", Content: "following developer"},
			{Role: "developer", Content: "later developer"},
		},
	})
	require.NoError(t, err)

	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, "developer", ojson.GetBytes(encoded, "input.2.role").String())
	assert.Equal(t, "input_text", ojson.GetBytes(encoded, "input.2.content.0.type").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.2.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "developer", ojson.GetBytes(encoded, "input.3.role").String())
	assert.Equal(t, "later developer", ojson.GetBytes(encoded, "input.3.content.0.text").String())
	assert.Empty(t, got.Instructions)
	assertNoOutputTextPromptCacheBreakpoints(t, got.Input)
}

func TestChatCompletionsRequestToResponsesRequestDeduplicatesTransferredBreakpoints(t *testing.T) {
	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-5.6-sol",
		Messages: []dto.Message{
			{Role: "user", Content: "first user"},
			cachedTextMessage("assistant", "first assistant"),
			cachedTextMessage("assistant", "second assistant"),
			mediaTextMessage("user", "following user"),
		},
	})
	require.NoError(t, err)

	assert.Equal(t, 2, CountResponsesPromptCacheBreakpoints(got.Input))
	assertNoOutputTextPromptCacheBreakpoints(t, got.Input)

	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.0.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.3.content.0.prompt_cache_breakpoint.mode").String())
}

func TestChatCompletionsRequestToResponsesRequestKeepsExplicitBreakpointsForReads(t *testing.T) {
	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model: "gpt-5.6-sol",
		Messages: []dto.Message{
			cachedTextMessage("system", "system prompt"),
			cachedTextMessage("user", "old user 1"),
			cachedTextMessage("user", "old user 2"),
			cachedTextMessage("user", "old user 3"),
			cachedTextMessage("user", "latest user"),
			{Role: "assistant", Content: "latest assistant"},
		},
	})
	require.NoError(t, err)

	assert.Equal(t, 5, CountResponsesPromptCacheBreakpoints(got.Input))

	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.0.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.4.content.0.prompt_cache_breakpoint.mode").String())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.1.content.0.prompt_cache_breakpoint.mode").String())
	assertNoOutputTextPromptCacheBreakpoints(t, got.Input)
}

func TestChatCompletionsRequestToResponsesRequestKeepsHistoricalReadWindow(t *testing.T) {
	messages := []dto.Message{cachedTextMessage("system", "system prompt")}
	for index := range 52 {
		messages = append(messages, cachedTextMessage("user", fmt.Sprintf("user turn %d", index)))
	}
	messages = append(messages, dto.Message{Role: "assistant", Content: "latest assistant"})

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model:    "gpt-5.6-sol",
		Messages: messages,
	})
	require.NoError(t, err)

	assert.Equal(t, 50, CountResponsesPromptCacheBreakpoints(got.Input))
	encoded, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.0.content.0.prompt_cache_breakpoint.mode").String())
	assert.False(t, ojson.GetBytes(encoded, "input.1.content.0.prompt_cache_breakpoint").Exists())
	assert.Equal(t, "explicit", ojson.GetBytes(encoded, "input.52.content.0.prompt_cache_breakpoint.mode").String())
}

func TestChatCompletionsRequestToResponsesRequestRollingCacheBreakpointEligibility(t *testing.T) {
	tests := []struct {
		name     string
		model    string
		messages []dto.Message
	}{
		{
			name:  "older model",
			model: "gpt-5.5",
			messages: []dto.Message{
				{Role: "user", Content: "first user"},
				cachedTextMessage("assistant", "assistant history"),
				{Role: "user", Content: "latest user"},
			},
		},
		{
			name:  "short request",
			model: "gpt-5.6-luna",
			messages: []dto.Message{
				mediaTextMessage("assistant", "assistant history"),
				{Role: "user", Content: "latest user"},
			},
		},
		{
			name:  "no stable user before last assistant",
			model: "gpt-5.6-luna",
			messages: []dto.Message{
				{Role: "assistant", Content: "first assistant"},
				{Role: "assistant", Content: "terminal assistant"},
				{Role: "user", Content: "latest user"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
				Model:    tt.model,
				Messages: tt.messages,
			})
			require.NoError(t, err)

			assert.Zero(t, CountResponsesPromptCacheBreakpoints(got.Input))
			assert.Empty(t, got.PromptCacheOptions)
			assertNoOutputTextPromptCacheBreakpoints(t, got.Input)
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestPreservesMultimodalToolOutput(t *testing.T) {
	toolResult := dto.Message{Role: "tool", ToolCallId: "call_1"}
	toolResult.SetMediaContent([]dto.MediaContent{
		{Type: dto.ContentTypeText, Text: "Rendered preview"},
		{
			Type: dto.ContentTypeImageURL,
			ImageUrl: &dto.MessageImageUrl{
				Url: "data:image/jpeg;base64,cGl4ZWxz",
			},
		},
	})

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), nil, &dto.GeneralOpenAIRequest{
		Model:    "gpt-test",
		Messages: []dto.Message{toolResult},
	})

	require.NoError(t, err)
	assert.Equal(t, "function_call_output", ojson.GetBytes(got.Input, "0.type").String())
	assert.Equal(t, "call_1", ojson.GetBytes(got.Input, "0.call_id").String())
	assert.Equal(t, "input_text", ojson.GetBytes(got.Input, "0.output.0.type").String())
	assert.Equal(t, "Rendered preview", ojson.GetBytes(got.Input, "0.output.0.text").String())
	assert.Equal(t, "input_image", ojson.GetBytes(got.Input, "0.output.1.type").String())
	assert.Equal(t, "data:image/jpeg;base64,cGl4ZWxz", ojson.GetBytes(got.Input, "0.output.1.image_url").String())
}

func cachedTextMessage(role string, text string) dto.Message {
	message := dto.Message{Role: role}
	message.SetMediaContent([]dto.MediaContent{{
		Type:         dto.ContentTypeText,
		Text:         text,
		CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
	}})
	return message
}

func mediaTextMessage(role string, texts ...string) dto.Message {
	parts := make([]dto.MediaContent, 0, len(texts))
	for _, text := range texts {
		parts = append(parts, dto.MediaContent{Type: dto.ContentTypeText, Text: text})
	}
	message := dto.Message{Role: role}
	message.SetMediaContent(parts)
	return message
}

func assertNoOutputTextPromptCacheBreakpoints(t *testing.T, input json.RawMessage) {
	t.Helper()
	var items []struct {
		Content json.RawMessage `json:"content"`
		Output  json.RawMessage `json:"output"`
	}
	require.NoError(t, kitutil.Unmarshal(input, &items))
	for _, item := range items {
		for _, rawParts := range []json.RawMessage{item.Content, item.Output} {
			var parts []struct {
				Type                  string          `json:"type"`
				PromptCacheBreakpoint json.RawMessage `json:"prompt_cache_breakpoint"`
			}
			if kitutil.Unmarshal(rawParts, &parts) != nil {
				continue
			}
			for _, part := range parts {
				if part.Type == "output_text" {
					assert.Empty(t, part.PromptCacheBreakpoint)
				}
			}
		}
	}
}
