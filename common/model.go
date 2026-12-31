package common

import (
	"strings"

	"github.com/QuantumNous/new-api/relaykit/match"
)

var (
	// OpenAIResponseOnlyModels is a list of models that are only available for OpenAI responses.
	OpenAIResponseOnlyModels = []string{
		"o3-pro",
		"o3-deep-research",
		"o4-mini-deep-research",
	}
	ImageGenerationModels = []string{
		"dall-e-3",
		"dall-e-2",
		"prefix:dall-e", // Deprecated upstream models; retained for compatible routes.
		"gpt-image-",
		"prefix:chatgpt-image",
		"qwen-image",
		"z-image",
		"wan2.7-image-pro",
		"wan2.7-image",
		"prefix:wan2.7-t2i",
		"wan2.6-image",
		"wan2.6-t2i",
		"wan2.5-t2i-preview",
		"wan2.2-t2i-flash",
		"wan2.2-t2i-plus",
		"wanx2.1-t2i-turbo",
		"wanx2.1-t2i-plus",
		"wanx2.0-t2i-turbo",
		"prefix:wanx-v1",
		"prefix:imagen-",
		"prefix:gemini-2.0-flash-exp",
		"prefix:gemini-2.5-flash-image",
		"prefix:gemini-3-pro-image",
		"prefix:gemini-3.1-pro-image",
		"prefix:gemini-3.1-flash-image",
		"prefix:gemini-3.1-flash-lite-image",
		"nano-banana",
		"black-forest-labs/flux",
		"flux-",
		"flux.1-",
		"prefix:grok-imagine-image",
		"prefix:grok-2-image-",
		"prefix:image-01",
		"prefix:seedream-",
		"prefix:doubao-seedream-",
		"prefix:jimeng_",
		"instantx/instantid",
		"bytedance/sdxl-lightning",
	}
)

func IsOpenAIResponseOnlyModel(modelName string) bool {
	return match.Contains.Any(modelName, OpenAIResponseOnlyModels)
}

func IsImageGenerationModel(modelName string) bool {
	modelName = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(modelName)), "models/")
	for _, m := range ImageGenerationModels {
		if prefix, ok := strings.CutPrefix(m, "prefix:"); ok {
			if match.Prefix.Match(modelName, prefix) {
				return true
			}
			continue
		}
		if match.Contains.Match(modelName, m) {
			return true
		}
	}
	return false
}
