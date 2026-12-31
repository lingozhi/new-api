package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
)

func applyClaudeResponsesEffort(claudeRequest *dto.ClaudeRequest, openAIRequest *dto.GeneralOpenAIRequest) {
	if claudeRequest == nil || openAIRequest == nil {
		return
	}
	if effort := claudeRequest.GetEfforts(); effort != "" {
		openAIRequest.ReasoningEffort = effort
	}
}

func getClaudeResponsesPromptCacheKey(c *gin.Context, request *dto.ClaudeRequest, info *relaycommon.RelayInfo) (string, bool) {
	if info != nil {
		info.PromptCacheKeySource = relaycommon.PromptCacheKeySourceNone
	}
	if promptCacheKey, ok := service.GetChannelAffinityPromptCacheKey(c); ok {
		if info != nil {
			info.PromptCacheKeySource = relaycommon.PromptCacheKeySourceAffinity
		}
		return promptCacheKey, true
	}
	if request == nil {
		return "", false
	}

	model := strings.TrimSpace(request.Model)
	if info != nil {
		if originModel := strings.TrimSpace(info.OriginModelName); originModel != "" {
			model = originModel
		}
	}
	if model == "" {
		return "", false
	}

	identitySource := ""
	identity := ""
	if len(request.Metadata) > 0 {
		var metadata dto.ClaudeMetadata
		if err := common.Unmarshal(request.Metadata, &metadata); err == nil {
			if userID := strings.TrimSpace(metadata.UserId); userID != "" {
				identitySource = "metadata.user_id"
				identity = userID
				if info != nil {
					info.PromptCacheKeySource = relaycommon.PromptCacheKeySourceMetadataUserID
				}
			}
		}
	}
	if identity == "" && info != nil && info.TokenId > 0 {
		identitySource = "token_id"
		identity = strconv.Itoa(info.TokenId)
		info.PromptCacheKeySource = relaycommon.PromptCacheKeySourceTokenID
	}
	if identity == "" {
		return "", false
	}

	hashInput := identitySource + "\x00" + identity + "\x00" + model
	return "claude:" + common.Sha1([]byte(hashInput)), true
}

func requiresClaudeResponsesCompatibility(info *relaycommon.RelayInfo, request *dto.ClaudeRequest) bool {
	if info == nil || request == nil {
		return false
	}

	model := strings.TrimSpace(info.OriginModelName)
	if model == "" {
		model = strings.TrimSpace(request.Model)
	}
	effort := strings.ToLower(strings.TrimSpace(request.GetEfforts()))
	// Match the public request model, which survives provider model mapping in
	// OriginModelName. The only repository alias is -openai-compact, and that is
	// reserved for /v1/responses/compact rather than Claude Messages traffic.
	return strings.EqualFold(model, "gpt-5.6-luna") &&
		len(request.GetTools()) > 0 &&
		((effort != "" && effort != "none") || hasClaudeResponsesNativeTool(request.Tools))
}

func hasClaudeResponsesNativeTool(tools any) bool {
	encoded, err := common.Marshal(tools)
	if err != nil {
		return false
	}
	var rawTools []json.RawMessage
	if err := common.Unmarshal(encoded, &rawTools); err != nil {
		return false
	}
	for _, rawTool := range rawTools {
		var identity struct {
			Type string `json:"type"`
		}
		if common.Unmarshal(rawTool, &identity) == nil && identity.Type == "web_search_20250305" {
			return true
		}
	}
	return false
}

func shouldClaudeRequestUseResponses(info *relaycommon.RelayInfo, request *dto.ClaudeRequest) bool {
	if info == nil || request == nil {
		return false
	}
	if requiresClaudeResponsesCompatibility(info, request) {
		return true
	}

	model := strings.TrimSpace(info.OriginModelName)
	if model == "" {
		model = strings.TrimSpace(request.Model)
	}

	channelID, channelType := 0, 0
	if info.ChannelMeta != nil {
		channelID = info.ChannelId
		channelType = info.ChannelType
	}
	return service.ShouldChatCompletionsUseResponsesGlobal(channelID, channelType, model)
}

func shouldRouteClaudeRequestViaResponses(
	info *relaycommon.RelayInfo,
	request *dto.ClaudeRequest,
	globalPassThrough bool,
	channelPassThrough bool,
) bool {
	// This exact request shape is rejected by Luna's Chat Completions endpoint.
	// Compatibility therefore outranks pass-through configuration; all other
	// models preserve the existing operator-controlled routing behavior.
	if requiresClaudeResponsesCompatibility(info, request) {
		return true
	}
	if globalPassThrough || channelPassThrough {
		return false
	}
	return shouldClaudeRequestUseResponses(info, request)
}

func ClaudeHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {

	info.InitChannelMeta(c)
	info.PromptCacheKeySource = ""
	info.PromptCacheBreakpointCount = 0

	claudeReq, ok := info.Request.(*dto.ClaudeRequest)

	if !ok {
		return types.NewErrorWithStatusCode(fmt.Errorf("invalid request type, expected *dto.ClaudeRequest, got %T", info.Request), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}

	request, err := common.DeepCopy(claudeReq)
	if err != nil {
		return types.NewError(fmt.Errorf("failed to copy request to ClaudeRequest: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}

	err = helper.ModelMappedHelper(c, info, request)
	if err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return newConvertRequestFailedError(c, info, err)
	}
	if err := helper.ValidateUnifiedImageEntryPoint(info, request); err != nil {
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ValidateUnifiedImageParamOverride(info); err != nil {
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)

	if info.ChannelSetting.SystemPrompt != "" {
		if request.System == nil {
			request.SetStringSystem(info.ChannelSetting.SystemPrompt)
		} else if info.ChannelSetting.SystemPromptOverride {
			common.SetContextKey(c, constant.ContextKeySystemPromptOverride, true)
			if request.IsStringSystem() {
				existing := strings.TrimSpace(request.GetStringSystem())
				if existing == "" {
					request.SetStringSystem(info.ChannelSetting.SystemPrompt)
				} else {
					request.SetStringSystem(info.ChannelSetting.SystemPrompt + "\n" + existing)
				}
			} else {
				systemContents := request.ParseSystem()
				newSystem := dto.ClaudeMediaMessage{Type: dto.ContentTypeText}
				newSystem.SetText(info.ChannelSetting.SystemPrompt)
				if len(systemContents) == 0 {
					request.System = []dto.ClaudeMediaMessage{newSystem}
				} else {
					request.System = append([]dto.ClaudeMediaMessage{newSystem}, systemContents...)
				}
			}
		}
	}

	if shouldRouteClaudeRequestViaResponses(
		info,
		request,
		model_setting.GetGlobalSettings().PassThroughRequestEnabled,
		info.ChannelSetting.PassThroughBodyEnabled,
	) {
		openAIRequest, convErr := service.ClaudeToOpenAIResponsesRequest(*request, info)
		if convErr != nil {
			return types.NewError(convErr, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		if promptCacheKey, ok := getClaudeResponsesPromptCacheKey(c, request, info); ok {
			openAIRequest.PromptCacheKey = promptCacheKey
		}
		applyClaudeResponsesEffort(request, openAIRequest)

		usage, newApiErr := chatCompletionsViaResponses(c, info, adaptor, openAIRequest)
		if newApiErr != nil {
			return newApiErr
		}
		service.PostTextConsumeQuota(c, info, usage, nil)
		return nil
	}

	var requestBody io.Reader
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		if newAPIError = requestplugin.PassThrough(c, info, storage); newAPIError != nil {
			return newAPIError
		}
		if err := helper.ValidateUnifiedImagePayloadStorage(info, storage); err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		requestBody = common.NewReplayableBodyReader(storage)
	} else {
		convertedRequest, err := adaptor.ConvertClaudeRequest(c, info, request)
		if err != nil {
			return newConvertRequestFailedError(c, info, err)
		}
		relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)
		jsonData, err := common.Marshal(convertedRequest)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}

		// remove disabled fields for Claude API
		jsonData, err = relaycommon.RemoveDisabledFields(jsonData, info.ChannelOtherSettings, info.ChannelSetting.PassThroughBodyEnabled)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}

		if jsonData, newAPIError = requestplugin.Outbound(c, info, jsonData); newAPIError != nil {
			return newAPIError
		}
		// apply param override
		if len(info.ParamOverride) > 0 {
			jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
			if err != nil {
				return newAPIErrorFromParamOverride(err)
			}
		}
		if jsonData, newAPIError = finalizeTextRequest(c, info, adaptor, jsonData); newAPIError != nil {
			return newAPIError
		}
		if err := helper.ValidateUnifiedImagePayload(info, jsonData); err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		logger.LogDebug(c, "requestBody: %s", jsonData)
		body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		defer closer.Close()
		jsonData = nil
		requestBody = body
	}

	usage, apiErr := doTextRequest(c, info, adaptor, requestBody)
	if apiErr != nil {
		return apiErr
	}
	service.PostTextConsumeQuota(c, info, usage, nil)
	return nil
}
