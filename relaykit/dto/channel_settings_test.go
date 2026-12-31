package dto

import (
	"encoding/json"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdvancedCustomValidateResponsesToChatConverterPath(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
			},
		},
	}
	require.NoError(t, valid.Validate())

	validGemini := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
			},
		},
	}
	require.NoError(t, validGemini.Validate())

	validClaude := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/messages",
				Converter:    advancedCustomConverterOpenAIResponsesToClaudeMessages,
			},
		},
	}
	require.NoError(t, validClaude.Validate())
	assert.Equal(t, []types.EndpointType{types.EndpointTypeOpenAIResponse}, validClaude.SupportedEndpointTypesForModel("claude-test"))

	tests := []struct {
		name         string
		incomingPath string
	}{
		{name: "chat completions", incomingPath: "/v1/chat/completions"},
		{name: "responses compact", incomingPath: "/v1/responses/compact"},
		{name: "messages", incomingPath: "/v1/messages"},
	}

	for _, converter := range []string{advancedCustomConverterOpenAIResponsesToOpenAIChat, advancedCustomConverterOpenAIResponsesToClaudeMessages} {
		for _, tt := range tests {
			t.Run(converter+"/"+tt.name, func(t *testing.T) {
				config := &AdvancedCustomConfig{
					Routes: []AdvancedCustomRoute{
						{
							IncomingPath: tt.incomingPath,
							UpstreamPath: "/v1/chat/completions",
							Converter:    converter,
						},
					},
				}
				err := config.Validate()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "converter does not match incoming_path")
			})
		}
	}
}

func TestAdvancedCustomValidateModelListRouteConstraints(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: AdvancedCustomModelListPath,
				UpstreamPath: "https://upstream.example/custom/models",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, valid.Validate())

	tests := []struct {
		name   string
		routes []AdvancedCustomRoute
		want   string
	}{
		{
			name: "model matching rules",
			routes: []AdvancedCustomRoute{
				{
					IncomingPath: AdvancedCustomModelListPath,
					UpstreamPath: "/v1/models",
					Models:       []string{"gpt-4o"},
				},
			},
			want: "models must be empty",
		},
		{
			name: "converter",
			routes: []AdvancedCustomRoute{
				{
					IncomingPath: AdvancedCustomModelListPath,
					UpstreamPath: "/v1/models",
					Converter:    advancedCustomConverterOpenAIChatToOpenAIResponses,
				},
			},
			want: "converter must be none",
		},
		{
			name: "model placeholder",
			routes: []AdvancedCustomRoute{
				{
					IncomingPath: AdvancedCustomModelListPath,
					UpstreamPath: "/v1/models/{model}",
				},
			},
			want: "upstream_path must not contain {model}",
		},
		{
			name: "duplicate routes",
			routes: []AdvancedCustomRoute{
				{IncomingPath: AdvancedCustomModelListPath, UpstreamPath: "/v1/models"},
				{IncomingPath: AdvancedCustomModelListPath, UpstreamPath: "/provider/models"},
			},
			want: "duplicates the /v1/models route",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&AdvancedCustomConfig{Routes: tt.routes}).Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestAdvancedCustomModelListRouteRequiresExactIncomingPath(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/{model}",
				UpstreamPath: "/generic/{model}",
			},
			{
				IncomingPath: AdvancedCustomModelListPath,
				UpstreamPath: "/provider/models",
			},
		},
	}
	require.NoError(t, config.Validate())

	route, ok := config.ModelListRoute()
	require.True(t, ok)
	assert.Equal(t, "/provider/models", route.UpstreamPath)
}

func TestAdvancedCustomValidateBalanceRouteConstraints(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{{
			IncomingPath: AdvancedCustomBalancePath,
			UpstreamPath: "/provider/balance",
			Converter:    advancedCustomConverterNone,
		}},
	}
	require.NoError(t, valid.Validate())

	route, ok := valid.BalanceRoute()
	require.True(t, ok)
	assert.Equal(t, "/provider/balance", route.UpstreamPath)

	tests := []struct {
		name   string
		routes []AdvancedCustomRoute
		want   string
	}{
		{
			name: "model matching rules",
			routes: []AdvancedCustomRoute{{
				IncomingPath: AdvancedCustomBalancePath,
				UpstreamPath: "/provider/balance",
				Models:       []string{"gpt-4o"},
			}},
			want: "models must be empty",
		},
		{
			name: "converter",
			routes: []AdvancedCustomRoute{{
				IncomingPath: AdvancedCustomBalancePath,
				UpstreamPath: "/provider/balance",
				Converter:    advancedCustomConverterOpenAIChatToOpenAIResponses,
			}},
			want: "converter must be none",
		},
		{
			name: "model placeholder",
			routes: []AdvancedCustomRoute{{
				IncomingPath: AdvancedCustomBalancePath,
				UpstreamPath: "/provider/{model}/balance",
			}},
			want: "upstream_path must not contain {model}",
		},
		{
			name: "duplicate routes",
			routes: []AdvancedCustomRoute{
				{IncomingPath: AdvancedCustomBalancePath, UpstreamPath: "/provider/balance"},
				{IncomingPath: AdvancedCustomBalancePath, UpstreamPath: "/provider/credits"},
			},
			want: "duplicates the /v1/dashboard/billing/credit_grants route",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&AdvancedCustomConfig{Routes: tt.routes}).Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestAdvancedCustomValidateDuplicateIncomingPathWithDisjointModels(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"gpt-4o"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"gemini-2.5-flash"},
			},
		},
	}

	require.NoError(t, config.Validate())
}

func TestAdvancedCustomValidateDuplicateIncomingPathRejectsOverlappingModels(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"shared-model"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"shared-model"},
			},
		},
	}

	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "models overlaps")
}

func TestAdvancedCustomValidateDuplicateIncomingPathRejectsMultipleCatchAllRoutes(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
			},
		},
	}

	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catch-all already exists")
}

func TestAdvancedCustomValidateDuplicateIncomingPathRequiresCatchAllLast(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"gemini-2.5-flash"},
			},
		},
	}

	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catch-all route must be last")
}

func TestAdvancedCustomMatchPathForModel(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"gemini-2.5-flash"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"gpt-4o"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/responses",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, config.Validate())

	geminiRoute, ok := config.MatchPathForModel("/v1/responses", "gemini-2.5-flash")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToGemini, geminiRoute.Converter)

	chatRoute, ok := config.MatchPathForModel("/v1/responses", "gpt-4o")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToOpenAIChat, chatRoute.Converter)

	fallbackRoute, ok := config.MatchPathForModel("/v1/responses", "unknown-model")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterNone, fallbackRoute.Converter)
}

func TestAdvancedCustomMatchPathForModelRegexRules(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"re:(?i)^OAI-"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/responses",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, config.Validate())

	geminiRoute, ok := config.MatchPathForModel("/v1/responses", "gemini-2.5-flash")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToGemini, geminiRoute.Converter)

	chatRoute, ok := config.MatchPathForModel("/v1/responses", "oai-test")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToOpenAIChat, chatRoute.Converter)

	fallbackRoute, ok := config.MatchPathForModel("/v1/responses", "gpt-4o")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterNone, fallbackRoute.Converter)
}

func TestAdvancedCustomRouteAcceptsUnnormalizedModelRules(t *testing.T) {
	route := AdvancedCustomRoute{Models: []string{" ", "re:(", " re:^gpt- ", " exact "}}
	assert.True(t, route.AcceptsModel(" gpt-4o "))
	assert.True(t, route.AcceptsModel("exact"))
	assert.False(t, route.AcceptsModel("other-model"))
	assert.False(t, route.AcceptsModel("re:("))
	assert.True(t, (AdvancedCustomRoute{Models: []string{" "}}).AcceptsModel("other-model"))
}

func TestAdvancedCustomMatchPathForModelExactRuleDoesNotMatchPrefix(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"gemini"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/responses",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, config.Validate())

	fallbackRoute, ok := config.MatchPathForModel("/v1/responses", "gemini-2.5-flash")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterNone, fallbackRoute.Converter)
}

func TestAdvancedCustomValidateDuplicateIncomingPathRejectsInvalidRegexModels(t *testing.T) {
	tests := []struct {
		name   string
		models []string
		want   string
	}{
		{name: "empty regex", models: []string{"re:"}, want: "regex is empty"},
		{name: "invalid regex", models: []string{"re:["}, want: "regex is invalid"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &AdvancedCustomConfig{
				Routes: []AdvancedCustomRoute{
					{
						IncomingPath: "/v1/responses",
						UpstreamPath: "/v1beta/models/{model}:generateContent",
						Converter:    advancedCustomConverterOpenAIResponsesToGemini,
						Models:       tt.models,
					},
				},
			}

			err := config.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestAdvancedCustomValidateDuplicateIncomingPathRejectsDuplicateRegexModels(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"re:^gemini-"},
			},
		},
	}

	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "models overlaps")
}

func TestAdvancedCustomMatchPathForModelUsesFirstMatchingRegexRoute(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"gemini-2.5-flash"},
			},
		},
	}
	require.NoError(t, config.Validate())

	route, ok := config.MatchPathForModel("/v1/responses", "gemini-2.5-flash")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToGemini, route.Converter)
}

func TestAdvancedCustomSupportedEndpointTypesForModel(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1beta/models/{model}:generateContent",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1beta/models/{model}:streamGenerateContent",
				UpstreamPath: "/v1beta/models/{model}:streamGenerateContent",
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1/chat/completions",
				UpstreamPath: "/v1/chat/completions",
				Models:       []string{"gpt-4o"},
			},
			{
				IncomingPath: "/v1/messages",
				UpstreamPath: "/v1/messages",
			},
			{
				IncomingPath: "/custom/endpoint",
				UpstreamPath: "/custom/endpoint",
			},
		},
	}
	require.NoError(t, config.Validate())

	assert.Equal(t, []types.EndpointType{
		types.EndpointTypeOpenAIResponse,
		types.EndpointTypeGemini,
		types.EndpointTypeAnthropic,
	}, config.SupportedEndpointTypesForModel("gemini-2.5-flash"))
	assert.Equal(t, []types.EndpointType{
		types.EndpointTypeOpenAI,
		types.EndpointTypeAnthropic,
	}, config.SupportedEndpointTypesForModel("gpt-4o"))
	assert.Equal(t, []types.EndpointType{
		types.EndpointTypeAnthropic,
	}, config.SupportedEndpointTypesForModel("other-model"))
}

func TestAdvancedCustomValidateAlphaSearchConverterPath(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/alpha/search",
				UpstreamPath: "/v1/alpha/search",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, valid.Validate())
	assert.Equal(t, []types.EndpointType{
		types.EndpointTypeOpenAIAlphaSearch,
	}, valid.SupportedEndpointTypesForModel("gpt-5.1"))

	nonNoneConverters := []string{
		advancedCustomConverterClaudeMessagesToOpenAIChat,
		advancedCustomConverterOpenAIChatToClaudeMessages,
		advancedCustomConverterOpenAIChatToOpenAIResponses,
		advancedCustomConverterOpenAIResponsesToOpenAIChat,
		advancedCustomConverterOpenAIResponsesToGemini,
		advancedCustomConverterOpenAIResponsesToClaudeMessages,
		advancedCustomConverterGeminiContentToOpenAIChat,
		advancedCustomConverterOpenAIChatToGeminiContent,
	}
	for _, converter := range nonNoneConverters {
		t.Run(converter, func(t *testing.T) {
			config := &AdvancedCustomConfig{
				Routes: []AdvancedCustomRoute{
					{
						IncomingPath: "/v1/alpha/search",
						UpstreamPath: "/v1/alpha/search",
						Converter:    converter,
					},
				},
			}
			err := config.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "converter does not match incoming_path")
		})
	}
}

func TestAdvancedCustomValidateRoutePassThroughBody(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath:           "/v1/chat/completions",
				UpstreamPath:           "/v1/chat/completions",
				PassThroughBodyEnabled: true,
			},
			{
				IncomingPath:           "/v1/rerank",
				UpstreamPath:           "/v1/rerank",
				Converter:              AdvancedCustomConverterSGLangRerank,
				PassThroughBodyEnabled: true,
			},
			{
				IncomingPath: "/v1/messages",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterClaudeMessagesToOpenAIChat,
			},
		},
	}
	require.NoError(t, valid.Validate())

	route, ok := valid.MatchPathForModel("/v1/chat/completions", "gpt-4o")
	require.True(t, ok)
	assert.True(t, route.PassThroughBodyEnabled)
	route, ok = valid.MatchPathForModel("/v1/messages", "gpt-4o")
	require.True(t, ok)
	assert.False(t, route.PassThroughBodyEnabled)

	encoded, err := json.Marshal(valid.Routes[2])
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "pass_through_body_enabled")

	tests := []struct {
		name  string
		route AdvancedCustomRoute
		want  string
	}{
		{
			name: "converter route",
			route: AdvancedCustomRoute{
				IncomingPath:           "/v1/messages",
				UpstreamPath:           "/v1/chat/completions",
				Converter:              advancedCustomConverterClaudeMessagesToOpenAIChat,
				PassThroughBodyEnabled: true,
			},
			want: "pass_through_body_enabled requires converter none",
		},
		{
			name: "model list route",
			route: AdvancedCustomRoute{
				IncomingPath:           AdvancedCustomModelListPath,
				UpstreamPath:           "/v1/models",
				PassThroughBodyEnabled: true,
			},
			want: "pass_through_body_enabled must be false for /v1/models",
		},
		{
			name: "balance route",
			route: AdvancedCustomRoute{
				IncomingPath:           AdvancedCustomBalancePath,
				UpstreamPath:           "/provider/balance",
				PassThroughBodyEnabled: true,
			},
			want: "pass_through_body_enabled must be false for /v1/dashboard/billing/credit_grants",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&AdvancedCustomConfig{Routes: []AdvancedCustomRoute{tt.route}}).Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestChannelSettingsHTTPTransportJSONRoundTrip(t *testing.T) {
	legacy := `{"proxy":"http://127.0.0.1:8080","force_format":true}`
	var settings ChannelSettings
	require.NoError(t, json.Unmarshal([]byte(legacy), &settings))
	assert.Equal(t, "http://127.0.0.1:8080", settings.Proxy)
	assert.True(t, settings.ForceFormat)
	assert.Empty(t, settings.HTTPProtocol)
	assert.Zero(t, settings.HTTP2ConnectionShards)

	encoded, err := json.Marshal(settings)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "http_protocol")
	assert.NotContains(t, string(encoded), "http2_connection_shards")
	assert.NotContains(t, string(encoded), "tls_insecure_skip_verify")

	explicit := ChannelSettings{
		Proxy:                 "socks5://127.0.0.1:1080",
		HTTPProtocol:          HTTPProtocolHTTP1,
		HTTP2ConnectionShards: 1,
		TLSInsecureSkipVerify: true,
	}
	encoded, err = json.Marshal(explicit)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"http_protocol":"http1"`)
	assert.Contains(t, string(encoded), `"tls_insecure_skip_verify":true`)

	var decoded ChannelSettings
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, explicit.HTTPProtocol, decoded.HTTPProtocol)
	assert.Equal(t, 1, decoded.HTTP2ConnectionShards)
	assert.True(t, decoded.TLSInsecureSkipVerify)

	sharded := ChannelSettings{HTTP2ConnectionShards: 4}
	encoded, err = json.Marshal(sharded)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"http2_connection_shards":4`)
	assert.NotContains(t, string(encoded), "http_protocol")
}

func TestChannelSettingsValidateHTTPTransport(t *testing.T) {
	require.NoError(t, (&ChannelSettings{}).ValidateHTTPTransport())
	require.NoError(t, (&ChannelSettings{HTTPProtocol: "AUTO"}).ValidateHTTPTransport())
	require.NoError(t, (&ChannelSettings{HTTPProtocol: "http1"}).ValidateHTTPTransport())
	require.NoError(t, (&ChannelSettings{HTTP2ConnectionShards: 8}).ValidateHTTPTransport())

	err := (&ChannelSettings{HTTPProtocol: "http2"}).ValidateHTTPTransport()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http_protocol")

	err = (&ChannelSettings{HTTP2ConnectionShards: -1}).ValidateHTTPTransport()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http2_connection_shards")

	err = (&ChannelSettings{HTTP2ConnectionShards: 9}).ValidateHTTPTransport()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http2_connection_shards")

	err = (&ChannelSettings{HTTPProtocol: "http1", HTTP2ConnectionShards: 2}).ValidateHTTPTransport()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http2_connection_shards")
}

func TestChannelOtherSettingsValidateToolLossPolicy(t *testing.T) {
	require.NoError(t, (*ChannelOtherSettings)(nil).ValidateToolLossPolicy())
	require.NoError(t, (&ChannelOtherSettings{}).ValidateToolLossPolicy())
	require.NoError(t, (&ChannelOtherSettings{ToolLossPolicy: "allow"}).ValidateToolLossPolicy())
	require.NoError(t, (&ChannelOtherSettings{ToolLossPolicy: "safe"}).ValidateToolLossPolicy())
	require.NoError(t, (&ChannelOtherSettings{ToolLossPolicy: "strict"}).ValidateToolLossPolicy())

	err := (&ChannelOtherSettings{ToolLossPolicy: "drop"}).ValidateToolLossPolicy()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tool_loss_policy")
}

func TestAdvancedCustomVideoRouteReportsOpenAIVideoEndpoint(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/videos",
				UpstreamPath: "/v1/videos",
			},
		},
	}
	require.NoError(t, config.Validate())
	assert.Equal(t, []types.EndpointType{types.EndpointTypeOpenAIVideo}, config.SupportedEndpointTypesForModel("seedance-1-pro"))
}

func TestValidateAdvancedCustomUpstreamTargetRejectsEmbeddedCredentials(t *testing.T) {
	tests := []struct {
		name   string
		target string
	}{
		{name: "userinfo", target: "https://user:password@example.com/v1/images"},
		{name: "api key query", target: "https://example.com/v1/images?api_key=secret"},
		{name: "signed query", target: "https://example.com/v1/images?X-Amz-Signature=secret"},
		{name: "fragment", target: "https://example.com/v1/images#secret"},
		{name: "relative api key query", target: "/v1/images?api_key=secret"},
		{name: "relative signed query", target: "/v1/images?X-Amz-Signature=secret"},
		{name: "relative fragment", target: "/v1/images#secret"},
		{name: "malformed credential query", target: "https://example.com/v1/images?api_key=secret;foo=bar"},
		{name: "malformed relative credential query", target: "/v1/images?api_key=secret;foo=bar"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Error(t, validateAdvancedCustomUpstreamTarget(0, test.target))
		})
	}

	require.NoError(t, validateAdvancedCustomUpstreamTarget(0, "https://example.com/v1/images?api-version=2026-01-01"))
	require.NoError(t, validateAdvancedCustomUpstreamTarget(0, "/v1/images?api-version=2026-01-01"))
}

func TestAdvancedCustomImageRouteAcceptsPublicJobPath(t *testing.T) {
	config := &AdvancedCustomConfig{Routes: []AdvancedCustomRoute{{
		IncomingPath: "/v1/images/generations",
		UpstreamPath: "/v1/images/generations",
		Models:       []string{"gpt-image-2"},
	}}}

	route, ok := config.MatchPathForModel("/v1/jobs", "gpt-image-2")
	require.True(t, ok)
	assert.Equal(t, "/v1/images/generations", route.UpstreamPath)

	config.Routes[0].IncomingPath = "/v1/jobs"
	_, ok = config.MatchPathForModel("/v1/jobs", "gpt-image-2")
	assert.True(t, ok)
}

func TestImageRoutingConfigValidatesAndMatchesVerifiedModelProfile(t *testing.T) {
	config := &ImageRoutingConfig{
		Version: ImageRoutingVersion1,
		Profiles: []ImageRoutingProfile{
			{
				Model:              "gpt-image-2",
				Protocol:           ImageRoutingProtocolImagesGenerations,
				UpstreamPath:       "/v1/images/generations",
				Operations:         []ImageOperation{ImageOperationGeneration, ImageOperationEdit},
				Resolutions:        []string{"1K", "4K"},
				AspectRatios:       []string{"1:1", "16:9"},
				Sizes:              []string{"1024x1024", "2880x2880", "3840x2160"},
				Qualities:          []string{"low", "high"},
				DefaultResolution:  "1K",
				DefaultAspectRatio: "1:1",
				DefaultSize:        "1024x1024",
				DefaultQuality:     "low",
				MaxReferenceImages: 3,
				OptionalParameters: []string{"background", "moderation", "output_compression", "watermark"},
				SupportsMask:       true,
				OperationRoutes: []ImageRoutingOperationRoute{{
					Operation: ImageOperationEdit, Protocol: ImageRoutingProtocolImagesEdits, UpstreamPath: "/v1/images/edits",
				}},
				VerificationStatus: ImageRoutingVerificationProductionVerified,
				AllowedCombinations: []ImageRoutingCombination{
					{Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
					{Resolution: "4K", AspectRatio: "1:1", Size: "2880x2880"},
					{Resolution: "4K", AspectRatio: "16:9", Size: "3840x2160"},
				},
			},
		},
	}

	require.NoError(t, config.Validate())

	profile, ok := config.ProfileForModel("gpt-image-2")
	require.True(t, ok)
	assert.Equal(t, ImageRoutingProtocolImagesGenerations, profile.Protocol)
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation:   ImageOperationGeneration,
		Resolution:  "4k",
		AspectRatio: "16:9",
		Size:        "3840X2160",
		Quality:     "LOW",
	}))
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation:   ImageOperationGeneration,
		Resolution:  "1K",
		AspectRatio: "16:9",
		Size:        "1024x1024",
		Quality:     "low",
	}))
	assert.False(t, config.Supports("other-model", ImageSelectionRequirement{
		Operation:  ImageOperationGeneration,
		Resolution: "4K",
	}))
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation:           ImageOperationEdit,
		Resolution:          "1K",
		AspectRatio:         "1:1",
		Size:                "1024x1024",
		Quality:             "low",
		ReferenceImageCount: 3,
		OptionalParameters:  []string{"watermark", "background"},
		HasMask:             true,
	}))
	assert.False(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation:           ImageOperationEdit,
		ReferenceImageCount: 4,
	}))
	assert.False(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation:          ImageOperationEdit,
		OptionalParameters: []string{"style"},
	}))
}

func TestImageRoutingProfileResolvesOperationSpecificRoutes(t *testing.T) {
	profile := ImageRoutingProfile{
		Model:        "gpt-image-2",
		Protocol:     ImageRoutingProtocolResponsesSSE,
		UpstreamPath: "/v1/responses",
		Operations:   []ImageOperation{ImageOperationGeneration, ImageOperationEdit},
		OperationRoutes: []ImageRoutingOperationRoute{
			{Operation: ImageOperationEdit, Protocol: ImageRoutingProtocolImagesEdits, UpstreamPath: "/v1/images/edits"},
		},
		SupportsMask: true,
		AllowedCombinations: []ImageRoutingCombination{
			{Operation: ImageOperationGeneration},
			{Operation: ImageOperationEdit},
		},
		VerificationStatus: ImageRoutingVerificationProductionVerified,
	}
	config := &ImageRoutingConfig{Version: ImageRoutingVersion1, Profiles: []ImageRoutingProfile{profile}}
	require.NoError(t, config.Validate())

	protocol, path, ok := profile.RouteForOperation(ImageOperationGeneration)
	require.True(t, ok)
	assert.Equal(t, ImageRoutingProtocolResponsesSSE, protocol)
	assert.Equal(t, "/v1/responses", path)

	protocol, path, ok = profile.RouteForOperation(ImageOperationEdit)
	require.True(t, ok)
	assert.Equal(t, ImageRoutingProtocolImagesEdits, protocol)
	assert.Equal(t, "/v1/images/edits", path)

	_, _, ok = profile.RouteForOperation("unknown")
	assert.False(t, ok)
}

func TestImageRoutingProfileSupportsOperationRoutesWithoutDefaultEndpoint(t *testing.T) {
	profile := ImageRoutingProfile{
		Model:      "gpt-image-2",
		Operations: []ImageOperation{ImageOperationGeneration, ImageOperationEdit},
		OperationRoutes: []ImageRoutingOperationRoute{
			{Operation: ImageOperationGeneration, Protocol: ImageRoutingProtocolImagesGenerations, UpstreamPath: "/v1/images/generations"},
			{Operation: ImageOperationEdit, Protocol: ImageRoutingProtocolImagesEdits, UpstreamPath: "/v1/images/edits"},
		},
		SupportsMask: true,
		AllowedCombinations: []ImageRoutingCombination{
			{Operation: ImageOperationGeneration},
			{Operation: ImageOperationEdit},
		},
		VerificationStatus: ImageRoutingVerificationProductionVerified,
	}
	config := &ImageRoutingConfig{Version: ImageRoutingVersion1, Profiles: []ImageRoutingProfile{profile}}
	require.NoError(t, config.Validate())

	protocol, path, ok := profile.RouteForOperation(ImageOperationEdit)
	require.True(t, ok)
	assert.Equal(t, ImageRoutingProtocolImagesEdits, protocol)
	assert.Equal(t, "/v1/images/edits", path)
}

func TestImageRoutingProfileValidatesTypedProviderParameters(t *testing.T) {
	minimumSteps := 1
	maximumSteps := 50
	profile := ImageRoutingProfile{
		Model:        "provider-image-model",
		Protocol:     ImageRoutingProtocolImagesGenerations,
		UpstreamPath: "/v1/images/generations",
		Operations:   []ImageOperation{ImageOperationGeneration},
		Parameters: []ImageRoutingParameter{
			{
				Name: "style", Type: "enum", Default: json.RawMessage(`"vivid"`),
				EnumValues: []string{"natural", "vivid"}, Description: "Provider style preset.",
			},
			{
				Name: "steps", Type: "integer", Required: true, Min: &minimumSteps, Max: &maximumSteps,
				Description: "Provider sampling step count.",
			},
		},
		AllowedCombinations: []ImageRoutingCombination{{Operation: ImageOperationGeneration}},
		VerificationStatus:  ImageRoutingVerificationProductionVerified,
	}
	config := &ImageRoutingConfig{Version: ImageRoutingVersion1, Profiles: []ImageRoutingProfile{profile}}
	require.NoError(t, config.Validate())

	assert.True(t, config.Supports(profile.Model, ImageSelectionRequirement{
		Operation: ImageOperationGeneration,
		OptionalValues: map[string]json.RawMessage{
			"style": json.RawMessage(`"natural"`),
			"steps": json.RawMessage(`20`),
		},
	}))
	assert.False(t, config.Supports(profile.Model, ImageSelectionRequirement{
		Operation: ImageOperationGeneration,
		OptionalValues: map[string]json.RawMessage{
			"style": json.RawMessage(`"cinematic"`),
			"steps": json.RawMessage(`20`),
		},
	}))
	assert.False(t, config.Supports(profile.Model, ImageSelectionRequirement{Operation: ImageOperationGeneration}))
}

func TestImageRoutingConfigWildcardProfileAndVerificationGate(t *testing.T) {
	config := &ImageRoutingConfig{
		Version: ImageRoutingVersion1,
		Profiles: []ImageRoutingProfile{
			{
				Model:              "*",
				Protocol:           ImageRoutingProtocolAdapter,
				UpstreamPath:       "/v1/custom/images",
				Operations:         []ImageOperation{ImageOperationGeneration},
				VerificationStatus: ImageRoutingVerificationDocsClaimed,
			},
		},
	}

	require.NoError(t, config.Validate())
	profile, ok := config.ProfileForModel("vendor-image-model")
	require.True(t, ok)
	assert.Equal(t, "*", profile.Model)
	assert.False(t, config.Supports("vendor-image-model", ImageSelectionRequirement{
		Operation: ImageOperationGeneration,
	}))

	config.Profiles[0].VerificationStatus = ImageRoutingVerificationProductionVerified
	config.Profiles[0].AllowedCombinations = []ImageRoutingCombination{{Operation: ImageOperationGeneration}}
	require.NoError(t, config.Validate())
	assert.True(t, config.Supports("vendor-image-model", ImageSelectionRequirement{
		Operation: ImageOperationGeneration,
	}))
	assert.True(t, config.Supports("vendor-image-model", ImageSelectionRequirement{
		Operation:  ImageOperationGeneration,
		Resolution: "4K",
	}), "geometry is forwarded even when it is absent from the channel catalog")
	assert.False(t, config.Supports("vendor-image-model", ImageSelectionRequirement{
		Operation:    ImageOperationGeneration,
		OutputFormat: "webp",
	}), "unverified output formats must not be routed")
}

func TestImageRoutingConfigPreservesOperationSpecificCombinations(t *testing.T) {
	config := &ImageRoutingConfig{Version: ImageRoutingVersion1, Profiles: []ImageRoutingProfile{{
		Model: "gpt-image-2", Protocol: ImageRoutingProtocolImagesGenerations, UpstreamPath: "/v1/images/generations",
		Operations:  []ImageOperation{ImageOperationGeneration, ImageOperationEdit},
		Resolutions: []string{"1K", "4K"}, DefaultResolution: "1K",
		AspectRatios: []string{"1:1"}, DefaultAspectRatio: "1:1",
		Sizes: []string{"1024x1024", "2880x2880"}, DefaultSize: "1024x1024",
		AllowedCombinations: []ImageRoutingCombination{
			{Operation: ImageOperationGeneration, Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
			{Operation: ImageOperationEdit, Resolution: "4K", AspectRatio: "1:1", Size: "2880x2880"},
		},
		VerificationStatus: ImageRoutingVerificationProductionVerified,
	}}}
	require.NoError(t, config.Validate())
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation: ImageOperationGeneration, Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024",
	}))
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation: ImageOperationGeneration, Resolution: "4K", AspectRatio: "1:1", Size: "2880x2880",
	}))
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation: ImageOperationEdit, Resolution: "4K", AspectRatio: "1:1", Size: "2880x2880",
	}))
	resolved, err := config.Profiles[0].ApplyDefaults(ImageSelectionRequirement{
		Operation: ImageOperationEdit, Resolution: "4K", AspectRatio: "1:1",
	})
	require.NoError(t, err)
	assert.Equal(t, "2880x2880", resolved.Size)
	assert.True(t, config.Supports("gpt-image-2", ImageSelectionRequirement{
		Operation: ImageOperationEdit, Resolution: "4K", AspectRatio: "1:1",
	}))
}

func TestImageRoutingConfigRejectsUnmaterializableVerifiedOutputFormat(t *testing.T) {
	config := &ImageRoutingConfig{Version: ImageRoutingVersion1, Profiles: []ImageRoutingProfile{{
		Model:               "custom-image",
		Protocol:            ImageRoutingProtocolImagesGenerations,
		UpstreamPath:        "/v1/images/generations",
		Operations:          []ImageOperation{ImageOperationGeneration},
		OutputFormats:       []string{"avif"},
		DefaultOutputFormat: "avif",
		AllowedCombinations: []ImageRoutingCombination{{
			Operation: ImageOperationGeneration, OutputFormat: "avif",
		}},
		VerificationStatus: ImageRoutingVerificationProductionVerified,
	}}}

	require.ErrorContains(t, config.Validate(), "image result decoder does not support")
}

func TestImageRoutingConfigRejectsAutoVerifiedResolutionTier(t *testing.T) {
	config := &ImageRoutingConfig{Version: ImageRoutingVersion1, Profiles: []ImageRoutingProfile{{
		Model:             "custom-image",
		Protocol:          ImageRoutingProtocolImagesGenerations,
		UpstreamPath:      "/v1/images/generations",
		Operations:        []ImageOperation{ImageOperationGeneration},
		Resolutions:       []string{"auto"},
		DefaultResolution: "auto",
		AllowedCombinations: []ImageRoutingCombination{{
			Operation: ImageOperationGeneration, Resolution: "auto", Size: "1024x1024",
		}},
		VerificationStatus: ImageRoutingVerificationProductionVerified,
	}}}

	require.ErrorContains(t, config.Validate(), "verified resolution tiers require explicit pricing")
}

func TestImageSelectionRequirementNormalizeAndValidate(t *testing.T) {
	normalized, err := (ImageSelectionRequirement{
		Operation:          " EDIT ",
		Resolution:         "4k",
		AspectRatio:        " 1:1 ",
		Size:               "2880X2880",
		Quality:            " HIGH ",
		OptionalParameters: []string{"Watermark", " background ", "watermark"},
	}).Normalize()
	require.NoError(t, err)
	assert.Equal(t, ImageSelectionRequirement{
		Operation:          ImageOperationEdit,
		Resolution:         "4K",
		AspectRatio:        "1:1",
		Size:               "2880x2880",
		Quality:            "high",
		N:                  1,
		OptionalParameters: []string{"background", "watermark"},
	}, normalized)

	_, err = (ImageSelectionRequirement{Operation: ImageOperationGeneration, Size: "2880-by-2880"}).Normalize()
	require.NoError(t, err)

	_, err = (ImageSelectionRequirement{
		Operation:           ImageOperationEdit,
		ReferenceImageCount: MaxUnifiedImageInputURLs + 1,
	}).Normalize()
	require.ErrorContains(t, err, "reference_image_count")
}

func TestImageRoutingConfigRejectsInvalidProfiles(t *testing.T) {
	validProfile := ImageRoutingProfile{
		Model:              "gpt-image-2",
		Protocol:           ImageRoutingProtocolImagesGenerations,
		UpstreamPath:       "/v1/images/generations",
		Operations:         []ImageOperation{ImageOperationGeneration},
		Resolutions:        []string{"1K", "4K"},
		AspectRatios:       []string{"1:1"},
		Sizes:              []string{"1024x1024", "2880x2880"},
		DefaultResolution:  "1K",
		DefaultAspectRatio: "1:1",
		DefaultSize:        "1024x1024",
		VerificationStatus: ImageRoutingVerificationProductionVerified,
		AllowedCombinations: []ImageRoutingCombination{
			{Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
			{Resolution: "4K", AspectRatio: "1:1", Size: "2880x2880"},
		},
	}

	tests := []struct {
		name   string
		mutate func(*ImageRoutingConfig)
		want   string
	}{
		{name: "unsupported version", mutate: func(c *ImageRoutingConfig) { c.Version = 2 }, want: "version"},
		{name: "profiles required", mutate: func(c *ImageRoutingConfig) { c.Profiles = nil }, want: "at least one profile"},
		{name: "duplicate model", mutate: func(c *ImageRoutingConfig) { c.Profiles = append(c.Profiles, validProfile) }, want: "duplicate model"},
		{name: "invalid protocol", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].Protocol = "magic" }, want: "protocol"},
		{name: "responses route rejects typed provider parameters", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Protocol = ImageRoutingProtocolResponsesSSE
			c.Profiles[0].UpstreamPath = "/v1/responses"
			c.Profiles[0].Parameters = []ImageRoutingParameter{{Name: "seed", Type: "integer", Description: "Provider seed."}}
		}, want: "not supported by responses_sse"},
		{name: "multipart edit route rejects object provider parameter", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Operations = append(c.Profiles[0].Operations, ImageOperationEdit)
			c.Profiles[0].OperationRoutes = []ImageRoutingOperationRoute{{
				Operation: ImageOperationEdit, Protocol: ImageRoutingProtocolImagesEdits, UpstreamPath: "/v1/images/edits",
			}}
			c.Profiles[0].Parameters = []ImageRoutingParameter{{Name: "generationConfig", Type: "object", Description: "Provider generation configuration."}}
		}, want: "must be scalar"},
		{name: "protocol path mismatch", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].UpstreamPath = "/v1/responses" }, want: "upstream_path"},
		{name: "operations required", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].Operations = nil }, want: "operations"},
		{name: "invalid verification status", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].VerificationStatus = "maybe" }, want: "verification_status"},
		{name: "too many reference images", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].MaxReferenceImages = MaxUnifiedImageInputURLs + 1 }, want: "max_reference_images"},
		{name: "reference images require edit", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].MaxReferenceImages = 1 }, want: "requires the edit operation"},
		{name: "duplicate optional parameter", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].OptionalParameters = []string{"watermark", "watermark"} }, want: "duplicate"},
		{name: "non canonical optional parameter", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].OptionalParameters = []string{"Output_Compression"} }, want: "canonical"},
		{name: "unknown verified optional parameter", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].OptionalParameters = []string{"style"} }, want: "unsupported verified parameter"},
		{name: "provider parameter cannot override model", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Parameters = []ImageRoutingParameter{{Name: "model", Type: "string", Description: "Upstream model override."}}
		}, want: "core image parameter"},
		{name: "Gemini route rejects unsupported optional parameter", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Protocol = ImageRoutingProtocolGeminiGenerate
			c.Profiles[0].UpstreamPath = "/v1beta/models/{model}:generateContent"
			c.Profiles[0].OptionalParameters = []string{"background"}
		}, want: "not supported by gemini_generate_content"},
		{name: "adapter route rejects untyped optional parameter", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Protocol = ImageRoutingProtocolAdapter
			c.Profiles[0].UpstreamPath = "/v1/custom/images"
			c.Profiles[0].OptionalParameters = []string{"watermark"}
		}, want: "not supported by adapter"},
		{name: "mask requires edit", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].SupportsMask = true }, want: "edit operation"},
		{name: "mask rejects responses route", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Operations = append(c.Profiles[0].Operations, ImageOperationEdit)
			c.Profiles[0].SupportsMask = true
			c.Profiles[0].Protocol = ImageRoutingProtocolResponsesSSE
			c.Profiles[0].UpstreamPath = "/v1/responses"
		}, want: "images_edits"},
		{name: "mask rejects Gemini edit route", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Operations = append(c.Profiles[0].Operations, ImageOperationEdit)
			c.Profiles[0].SupportsMask = true
			c.Profiles[0].OperationRoutes = []ImageRoutingOperationRoute{{
				Operation: ImageOperationEdit, Protocol: ImageRoutingProtocolGeminiGenerate, UpstreamPath: "/v1beta/models/{model}:generateContent",
			}}
		}, want: "images_edits"},
		{name: "operation route not declared", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].OperationRoutes = []ImageRoutingOperationRoute{{Operation: ImageOperationEdit, Protocol: ImageRoutingProtocolImagesGenerations, UpstreamPath: "/v1/images/generations"}}
		}, want: "not declared"},
		{name: "duplicate operation route", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].OperationRoutes = []ImageRoutingOperationRoute{
				{Operation: ImageOperationGeneration, Protocol: ImageRoutingProtocolImagesGenerations, UpstreamPath: "/v1/images/generations"},
				{Operation: ImageOperationGeneration, Protocol: ImageRoutingProtocolImagesGenerations, UpstreamPath: "/v1/images/generations"},
			}
		}, want: "duplicates"},
		{name: "invalid operation route endpoint", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].OperationRoutes = []ImageRoutingOperationRoute{{Operation: ImageOperationGeneration, Protocol: ImageRoutingProtocolResponsesSSE, UpstreamPath: "/v1/images/generations"}}
		}, want: "responses endpoint"},
		{name: "edit protocol cannot serve generation", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Protocol = ImageRoutingProtocolImagesEdits
			c.Profiles[0].UpstreamPath = "/v1/images/edits"
		}, want: "only for the edit operation"},
		{name: "non canonical resolution", mutate: func(c *ImageRoutingConfig) { c.Profiles[0].Resolutions = []string{"4k"} }, want: "canonical"},
		{name: "combination outside declared values", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].AllowedCombinations[1].AspectRatio = "16:9"
		}, want: "aspect_ratio"},
		{name: "combination size conflicts with aspect ratio", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].AspectRatios = append(c.Profiles[0].AspectRatios, "16:9")
			c.Profiles[0].AllowedCombinations[1].AspectRatio = "16:9"
		}, want: "conflicts with aspect_ratio"},
		{name: "verified resolution missing size", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].AllowedCombinations[1].Size = ""
		}, want: "bind resolution to a size"},
		{name: "declared pixel size still requires combination coverage", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Sizes = append(c.Profiles[0].Sizes, "auto")
			c.Profiles[0].AllowedCombinations[1].Size = "auto"
		}, want: "not covered by a resolution combination"},
		{name: "verified defaults must match an allowed combination", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Resolutions = []string{"1K"}
			c.Profiles[0].Sizes = []string{"1024x1024"}
			c.Profiles[0].DefaultResolution = "1K"
			c.Profiles[0].DefaultSize = "1024x1024"
			c.Profiles[0].OutputFormats = []string{"png", "jpeg", "webp"}
			c.Profiles[0].DefaultOutputFormat = "webp"
			c.Profiles[0].AllowedCombinations = []ImageRoutingCombination{
				{Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024", OutputFormat: "png"},
				{Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024", OutputFormat: "jpeg"},
			}
		}, want: "default image tuple"},
		{name: "declared aspect ratio must be covered", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].AspectRatios = []string{"1:1", "16:9"}
			c.Profiles[0].DefaultAspectRatio = "1:1"
		}, want: "aspect_ratio \"16:9\" is not covered"},
		{name: "declared quality must be covered", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].Qualities = []string{"low", "high"}
			c.Profiles[0].DefaultQuality = "low"
			for i := range c.Profiles[0].AllowedCombinations {
				c.Profiles[0].AllowedCombinations[i].Quality = "low"
			}
		}, want: "quality \"high\" is not covered"},
		{name: "declared output format must be covered", mutate: func(c *ImageRoutingConfig) {
			c.Profiles[0].OutputFormats = []string{"png", "webp"}
			c.Profiles[0].DefaultOutputFormat = "png"
			for i := range c.Profiles[0].AllowedCombinations {
				c.Profiles[0].AllowedCombinations[i].OutputFormat = "png"
			}
		}, want: "output_format \"webp\" is not covered"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &ImageRoutingConfig{Version: ImageRoutingVersion1, Profiles: []ImageRoutingProfile{validProfile}}
			config.Profiles[0].Operations = append([]ImageOperation(nil), validProfile.Operations...)
			config.Profiles[0].Resolutions = append([]string(nil), validProfile.Resolutions...)
			config.Profiles[0].AspectRatios = append([]string(nil), validProfile.AspectRatios...)
			config.Profiles[0].Sizes = append([]string(nil), validProfile.Sizes...)
			config.Profiles[0].AllowedCombinations = append([]ImageRoutingCombination(nil), validProfile.AllowedCombinations...)
			tt.mutate(config)

			err := config.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestVerifiedProfileAllowsProviderSelectedGeometryWithBillingTier(t *testing.T) {
	profile := ImageRoutingProfile{
		Model:              "gpt-image-2",
		Protocol:           ImageRoutingProtocolImagesGenerations,
		UpstreamPath:       "/v1/images/generations",
		Operations:         []ImageOperation{ImageOperationGeneration},
		Resolutions:        []string{"1K", "2K"},
		AspectRatios:       []string{"auto", "1:1"},
		Sizes:              []string{"auto", "1024x1024", "1440x1440"},
		DefaultResolution:  "1K",
		DefaultAspectRatio: "auto",
		DefaultSize:        "auto",
		VerificationStatus: ImageRoutingVerificationProductionVerified,
		AllowedCombinations: []ImageRoutingCombination{
			{Operation: ImageOperationGeneration, Resolution: "1K", AspectRatio: "auto", Size: "auto"},
			{Operation: ImageOperationGeneration, Resolution: "1K", AspectRatio: "1:1", Size: "1024x1024"},
			{Operation: ImageOperationGeneration, Resolution: "2K", AspectRatio: "1:1", Size: "1440x1440"},
		},
	}

	require.NoError(t, (&ImageRoutingConfig{
		Version:  ImageRoutingVersion1,
		Profiles: []ImageRoutingProfile{profile},
	}).Validate())

	tests := []struct {
		name   string
		mutate func(*ImageRoutingProfile)
	}{
		{
			name: "allows auto geometry outside 1K",
			mutate: func(candidate *ImageRoutingProfile) {
				candidate.DefaultResolution = "2K"
				candidate.AllowedCombinations[0].Resolution = "2K"
			},
		},
		{
			name: "allows auto size for a declared aspect ratio",
			mutate: func(candidate *ImageRoutingProfile) {
				candidate.AspectRatios = []string{"1:1"}
				candidate.DefaultAspectRatio = "1:1"
				candidate.AllowedCombinations[0].AspectRatio = "1:1"
			},
		},
		{
			name: "allows provider selected geometry for another model",
			mutate: func(candidate *ImageRoutingProfile) {
				candidate.Model = "future-image-model"
			},
		},
		{
			name: "allows provider selected geometry for image editing",
			mutate: func(candidate *ImageRoutingProfile) {
				candidate.Protocol = ImageRoutingProtocolImagesEdits
				candidate.UpstreamPath = "/v1/images/edits"
				candidate.Operations = []ImageOperation{ImageOperationEdit}
				for i := range candidate.AllowedCombinations {
					candidate.AllowedCombinations[i].Operation = ImageOperationEdit
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := profile
			candidate.AllowedCombinations = append(
				[]ImageRoutingCombination(nil),
				profile.AllowedCombinations...,
			)
			tt.mutate(&candidate)

			err := (&ImageRoutingConfig{
				Version:  ImageRoutingVersion1,
				Profiles: []ImageRoutingProfile{candidate},
			}).Validate()
			require.NoError(t, err)
		})
	}
}
