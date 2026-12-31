package dto

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveReasoningTokensAcrossSchemas covers both usage schemas: Chat
// Completions carries reasoning under completion_tokens_details, the Responses
// API under output_tokens_details. Both must resolve; neither present is 0.
func TestResolveReasoningTokensAcrossSchemas(t *testing.T) {
	tests := []struct {
		name  string
		usage *Usage
		want  int
	}{
		{name: "nil usage", usage: nil, want: 0},
		{name: "neither present", usage: &Usage{}, want: 0},
		{
			name:  "chat completions schema",
			usage: &Usage{CompletionTokenDetails: OutputTokenDetails{ReasoningTokens: 41}},
			want:  41,
		},
		{
			name:  "responses schema",
			usage: &Usage{OutputTokensDetails: &OutputTokenDetails{ReasoningTokens: 64}},
			want:  64,
		},
		{
			name: "chat schema wins when both present",
			usage: &Usage{
				CompletionTokenDetails: OutputTokenDetails{ReasoningTokens: 41},
				OutputTokensDetails:    &OutputTokenDetails{ReasoningTokens: 64},
			},
			want: 41,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.usage.ResolveReasoningTokens())
		})
	}
}

// TestResponsesUsageUnmarshalRecoversReasoningTokens is the regression guard for
// the actual bug: a Responses API usage payload puts reasoning tokens under
// output_tokens_details, which the struct previously had no field for, so the
// value was dropped. Parsing the real shape must now recover it.
func TestResponsesUsageUnmarshalRecoversReasoningTokens(t *testing.T) {
	raw := `{
		"input_tokens": 129725,
		"input_tokens_details": {"cached_tokens": 126720},
		"output_tokens": 520,
		"output_tokens_details": {"reasoning_tokens": 448},
		"total_tokens": 130245
	}`
	var u Usage
	require.NoError(t, json.Unmarshal([]byte(raw), &u))
	assert.Equal(t, 520, u.OutputTokens)
	assert.Equal(t, 448, u.ResolveReasoningTokens())
}
