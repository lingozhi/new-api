package common_test

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/assert"
)

func TestIsImageGenerationModelCoversProviderCatalogFamilies(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "gpt-image-2", want: true},
		{model: "chatgpt-image-latest", want: true},
		{model: "imagen-4.0-generate-001", want: true},
		{model: "gemini-3-pro-image-preview", want: true},
		{model: "gemini-3.1-flash-image", want: true},
		{model: "models/gemini-3.1-flash-image-preview", want: true},
		{model: "gemini-2.0-flash-exp", want: true},
		{model: "gemini-2.0-flash-exp-high", want: true},
		{model: "gemini-2.5-flash-image-preview", want: true},
		{model: "gemini-3.1-flash-lite-image", want: true},
		{model: "nano-banana-2", want: true},
		{model: "black-forest-labs/flux", want: true},
		{model: "black-forest-labs/flux-1.1-pro", want: true},
		{model: "black-forest-labs/FLUX.1-schnell", want: true},
		{model: "grok-imagine-image-pro", want: true},
		{model: "grok-2-image-1212", want: true},
		{model: "image-01-live", want: true},
		{model: "seedream-4-0-250828", want: true},
		{model: "doubao-seedream-4-0-250828", want: true},
		{model: "wan2.7-t2i-turbo", want: true},
		{model: "qwen-image-edit-plus", want: true},
		{model: "z-image", want: true},
		{model: "wanx-v1", want: true},
		{model: "wan2.6-t2i", want: true},
		{model: "jimeng_high_aes_general_v21_L", want: true},
		{model: "InstantX/InstantID", want: true},
		{model: "ByteDance/SDXL-Lightning", want: true},
		{model: "gemini-2.0-flash", want: false},
		{model: "gemini-3.1-flash", want: false},
		{model: "gpt-5", want: false},
		{model: "wan2.7-t2v", want: false},
		{model: "wan2.7-i2v", want: false},
	}

	for _, test := range tests {
		t.Run(test.model, func(t *testing.T) {
			assert.Equal(t, test.want, common.IsImageGenerationModel(test.model))
		})
	}
}

func TestWanEndpointsDistinguishImagesFromVideos(t *testing.T) {
	for _, name := range []string{
		"wan2.7-image-pro", "wan2.7-image", "wan2.6-image", "wan2.6-t2i",
		"wan2.5-t2i-preview", "wan2.2-t2i-flash", "wan2.2-t2i-plus",
		"wanx2.1-t2i-turbo", "wanx2.1-t2i-plus", "wanx2.0-t2i-turbo",
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, common.GetEndpointTypesByChannelType(constant.ChannelTypeAli, name), constant.EndpointTypeImageGeneration)
		})
	}
	for _, name := range []string{
		"wanx2.1-t2v-plus", "wanx2.1-t2v-turbo", "wanx2.1-i2v-plus", "wanx2.1-i2v-turbo",
	} {
		t.Run(name, func(t *testing.T) {
			assert.NotContains(t, common.GetEndpointTypesByChannelType(constant.ChannelTypeAli, name), constant.EndpointTypeImageGeneration)
		})
	}
}

// /v1/models reports the DeepSeek Search and Fetch routing names with their
// own endpoint on the channels that relay them; chat models report every
// protocol DeepSeek serves.
func TestDeepSeekToolRoutingNamesReportTheirEndpoint(t *testing.T) {
	for _, channelType := range []int{constant.ChannelTypeDeepSeek, constant.ChannelTypeNewAPI} {
		assert.Equal(t, []constant.EndpointType{constant.EndpointTypeDeepSeekToolsSearch}, common.GetEndpointTypesByChannelType(channelType, constant.DeepSeekSearchModel))
		assert.Equal(t, []constant.EndpointType{constant.EndpointTypeDeepSeekToolsFetch}, common.GetEndpointTypesByChannelType(channelType, constant.DeepSeekFetchModel))
	}
	assert.Equal(t, []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
		constant.EndpointTypeAnthropic,
	}, common.GetEndpointTypesByChannelType(constant.ChannelTypeDeepSeek, "deepseek-flash"))
}
