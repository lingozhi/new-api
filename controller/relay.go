package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	openaichannel "github.com/QuantumNous/new-api/relay/channel/openai"
	"github.com/QuantumNous/new-api/relay/channel/openai/image_stream"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func relayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits:
		err = relay.ImageHelper(c, info)
	case relayconstant.RelayModeAudioSpeech:
		fallthrough
	case relayconstant.RelayModeAudioTranslation:
		fallthrough
	case relayconstant.RelayModeAudioTranscription:
		err = relay.AudioHelper(c, info)
	case relayconstant.RelayModeRerank:
		err = relay.RerankHelper(c, info)
	case relayconstant.RelayModeEmbeddings:
		err = relay.EmbeddingHelper(c, info)
	case relayconstant.RelayModeResponses, relayconstant.RelayModeResponsesCompact:
		info.InitChannelMeta(c)
		err = relay.ResponsesHelper(c, info)
	case relayconstant.RelayModeAlphaSearch:
		err = relay.AlphaSearchHelper(c, info)
	case relayconstant.RelayModeToolsSearch, relayconstant.RelayModeToolsFetch:
		err = relay.DeepSeekToolsHelper(c, info)
	default:
		err = relay.TextHelper(c, info)
	}
	return err
}

func geminiRelayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if info.IsNativeGeminiEmbedding() {
		return relay.GeminiEmbeddingHandler(c, info)
	}
	return relay.GeminiHelper(c, info)
}

func prepareUncommittedRelayErrorResponse(c *gin.Context, err *types.NewAPIError) {
	if c == nil || c.Writer == nil || c.Writer.Written() || !service.IsImmediateStreamCapacityAPIError(err) {
		return
	}
	for _, name := range []string{
		"Cache-Control",
		"Connection",
		"Transfer-Encoding",
		"X-Accel-Buffering",
		"X-Codex-Turn-State",
		"X-Reasoning-Included",
	} {
		c.Writer.Header().Del(name)
	}
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	helper.ResetEventStreamHeaders(c)
}

// writeCommittedResponsesCapacityTerminal finishes an SSE connection that was
// committed only by keepalives before a capacity fallback. Once HTTP headers
// are on the wire, a Responses terminal must be emitted in-band; appending a
// JSON error body would make Codex report a disconnected stream.
func writeCommittedResponsesCapacityTerminal(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) bool {
	if c == nil || c.Writer == nil || !c.Writer.Written() || info == nil || apiErr == nil {
		return false
	}
	modelName := info.OriginModelName
	if info.ChannelMeta != nil && info.UpstreamModelName != "" {
		modelName = info.UpstreamModelName
	}
	service.SuppressChannelAffinityRecord(c)
	upstreamErr := apiErr.ToOpenAIError()
	writer := openaichannel.NewResponsesStreamWriter(c)
	if err := writer.WriteFailure(helper.GetResponseID(c), modelName, common.GetTimestamp(), nil, &upstreamErr); err != nil {
		_, retried, retryErr := writer.RetryPendingTerminal()
		if retried && retryErr == nil {
			logger.LogWarn(c, "recovered final Responses capacity fallback terminal after one write retry")
			if info.StreamStatus != nil {
				info.StreamStatus.SetProtocolTerminalEndReasonWithSource(relaycommon.StreamEndReasonUpstreamFailed, apiErr, "responses_capacity_fallback_terminal")
			}
			return true
		}
		finalErr := err
		if retryErr != nil {
			finalErr = retryErr
			logger.LogError(c, fmt.Sprintf("failed to write final Responses capacity fallback terminal: initial=%v retry=%v", err, retryErr))
		} else {
			logger.LogError(c, "failed to write final Responses capacity fallback terminal: "+err.Error())
		}
		if info.StreamStatus != nil {
			if contextErr := c.Request.Context().Err(); contextErr != nil {
				info.StreamStatus.OverrideEndReasonIfNoProtocolTerminal(relaycommon.StreamEndReasonClientGone, contextErr, "responses_capacity_fallback_terminal")
			} else {
				info.StreamStatus.OverrideEndReasonIfNoProtocolTerminal(relaycommon.StreamEndReasonInternalError, finalErr, "responses_capacity_fallback_terminal")
			}
			info.StreamStatus.RecordError(err.Error())
			if retryErr != nil {
				info.StreamStatus.RecordError(retryErr.Error())
			}
		}
		return true
	}
	if info.StreamStatus != nil {
		info.StreamStatus.SetProtocolTerminalEndReasonWithSource(relaycommon.StreamEndReasonUpstreamFailed, apiErr, "responses_capacity_fallback_terminal")
	}
	return true
}

func Relay(c *gin.Context, relayFormat types.RelayFormat) {

	requestId := c.GetString(common.RequestIdKey)
	//group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	//originalModel := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)

	var (
		newAPIError                             *types.NewAPIError
		relayInfo                               *relaycommon.RelayInfo
		ws                                      *websocket.Conn
		capacityFallbackOnCommittedResponsesSSE bool
	)

	if relayFormat == types.RelayFormatOpenAIRealtime {
		var err error
		ws, err = upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			helper.WssError(c, ws, types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry()).ToOpenAIError())
			return
		}
		defer ws.Close()
	}

	var ingressRecord []relaycommon.RequestPluginRecord
	// Registered first so that it runs last: the request plugins' report
	// hooks receive the request once the client has the whole response and
	// the request has settled.
	defer func() {
		requestplugin.Report(c, relayFormat, relayInfo, ingressRecord, newAPIError)
	}()

	defer func() {
		if newAPIError != nil {
			service.RecordRequestPolicyTermination(c, newAPIError)
			logger.LogError(c, common.LogText("relay error: %s", common.LocalLogPreview(newAPIError.Error())))
			clientErr := newAPIError.ForClient()
			clientErr.SetMessage(common.MessageWithRequestId(clientErr.Error(), requestId))
			if capacityFallbackOnCommittedResponsesSSE && writeCommittedResponsesCapacityTerminal(c, relayInfo, clientErr) {
				return
			}
			prepareUncommittedRelayErrorResponse(c, clientErr)
			upstreamURLs := common.UpstreamAddresses(c)
			if relayFormat != types.RelayFormatOpenAIRealtime && c.Writer.Written() &&
				strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream") {
				helper.StreamErrorData(c, relayFormat, clientErr)
				return
			}
			if relayFormat != types.RelayFormatOpenAIRealtime {
				c.Header("Content-Type", "application/json; charset=utf-8")
			}
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				helper.WssError(c, ws, clientErr.ToOpenAIError(upstreamURLs...))
			case types.RelayFormatClaude:
				c.JSON(clientErr.StatusCode, gin.H{
					"type":  "error",
					"error": clientErr.ToClaudeError(upstreamURLs...),
				})
			default:
				c.JSON(clientErr.StatusCode, gin.H{
					"error": clientErr.ToOpenAIError(upstreamURLs...),
				})
			}
		}
	}()

	// Ingress takes the request plugin plan and may patch the stored body
	// before it is parsed. A Realtime session runs its instances on its
	// events instead.
	var ingressSteps []relaycommon.RequestPluginStep
	if relayFormat == types.RelayFormatOpenAIRealtime {
		requestplugin.StartRealtime(c)
	} else if ingressSteps, ingressRecord, newAPIError = requestplugin.Ingress(c, relayFormat); newAPIError != nil {
		// The request reached no channel; its error log shows what the
		// plugins did.
		ingress := &relaycommon.RelayInfo{}
		ingress.SetRequestPluginIngress(ingressSteps, ingressRecord)
		service.RecordRelayErrorLog(c, 0, newAPIError, ingress)
		return
	}

	var request dto.Request
	var err error
	if relayFormat == types.RelayFormatOpenAIImage {
		if validated, exists := common.GetContextKeyType[*dto.ImageRequest](c, constant.ContextKeyValidatedImageRequest); exists && validated != nil {
			request = validated
		} else {
			request, err = helper.GetAndValidateRequest(c, relayFormat)
		}
	} else {
		request, err = helper.GetAndValidateRequest(c, relayFormat)
	}
	if err != nil {
		// Map "request body too large" to 413 so clients can handle it correctly
		if common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge) {
			newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
		} else {
			newAPIError = types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithStatusCode(http.StatusBadRequest), types.ErrOptionWithSkipRetry())
		}
		return
	}

	relayInfo, err = relaycommon.GenRelayInfo(c, relayFormat, request, ws)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeGenRelayInfoFailed)
		return
	}
	relayInfo.SetRequestPluginIngress(ingressSteps, ingressRecord)

	var imageRequirement *dto.ImageSelectionRequirement
	if imageRequest, ok := request.(*dto.ImageRequest); ok &&
		(relayInfo.RelayMode == relayconstant.RelayModeImagesGenerations ||
			relayInfo.RelayMode == relayconstant.RelayModeImagesEdits) {
		operation := helper.ResolveImageOperation(relayInfo.RelayMode, relayInfo.OriginModelName, imageRequest)
		selectedRequirement, selected := common.GetContextKeyType[dto.ImageSelectionRequirement](c, constant.ContextKeyImageSelectionRequirement)
		if selected {
			imageRequirement = &selectedRequirement
		} else {
			resolved, resolveErr := dto.ResolveImageSelectionRequirement(imageRequest, relayInfo.OriginModelName, operation)
			if resolveErr != nil {
				newAPIError = types.NewErrorWithStatusCode(resolveErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
				return
			}
			imageRequirement = &resolved
		}
	}
	preflightInfo := *relayInfo
	preflightInfo.Request = nil
	preflightInfo.InitChannelMeta(c)
	if err := helper.ModelMappedHelper(c, &preflightInfo, nil); err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
		return
	}
	if imageRequirement != nil && preflightInfo.ChannelOtherSettings.ImageRouting != nil {
		profile, found := preflightInfo.ChannelOtherSettings.ImageRouting.ProfileForModel(preflightInfo.OriginModelName)
		if !found || profile == nil {
			newAPIError = types.NewErrorWithStatusCode(
				fmt.Errorf("channel image routing does not define model %s", preflightInfo.OriginModelName),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
			return
		}
		resolvedRequirement, resolveErr := profile.ApplyDefaults(*imageRequirement)
		if resolveErr != nil || !preflightInfo.ChannelOtherSettings.ImageRouting.Supports(preflightInfo.OriginModelName, resolvedRequirement) {
			if resolveErr == nil {
				resolveErr = errors.New("selected channel does not support the resolved image defaults")
			}
			newAPIError = types.NewErrorWithStatusCode(resolveErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			return
		}
		*imageRequirement = resolvedRequirement
		protocol, upstreamPath, routeOK := profile.RouteForOperation(resolvedRequirement.Operation)
		if !routeOK {
			newAPIError = types.NewErrorWithStatusCode(
				fmt.Errorf("channel image routing does not define a route for operation %s", resolvedRequirement.Operation),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
			return
		}
		relayInfo.ImageRoutingProtocol = protocol
		relayInfo.ImageRoutingUpstreamPath = upstreamPath
		if imageRequest, ok := request.(*dto.ImageRequest); ok {
			if setErr := imageRequest.SetImageSelectionRequirement(resolvedRequirement); setErr != nil {
				newAPIError = types.NewErrorWithStatusCode(setErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
				return
			}
		}
		common.SetContextKey(c, constant.ContextKeyImageSelectionRequirement, resolvedRequirement)
	} else if imageRequest, ok := request.(*dto.ImageRequest); ok && imageRequirement != nil {
		// Legacy channels have no explicit provider profile. Apply the catalog
		// default only after channel selection so a verified 4K-only profile is
		// not filtered out by an eager global 1K default.
		operation := helper.ResolveImageOperation(relayInfo.RelayMode, relayInfo.OriginModelName, imageRequest)
		resolvedRequirement, resolveErr := dto.ResolveImageSelectionRequirementWithModelDefaults(imageRequest, relayInfo.OriginModelName, operation)
		if resolveErr != nil {
			newAPIError = types.NewErrorWithStatusCode(resolveErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			return
		}
		*imageRequirement = resolvedRequirement
		if setErr := imageRequest.SetImageSelectionRequirement(resolvedRequirement); setErr != nil {
			newAPIError = types.NewErrorWithStatusCode(setErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			return
		}
		common.SetContextKey(c, constant.ContextKeyImageSelectionRequirement, resolvedRequirement)
	}
	if err := helper.ValidateUnifiedImageEntryPoint(&preflightInfo, request); err != nil {
		newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		return
	}
	switch relayFormat {
	case types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses, types.RelayFormatOpenAIResponsesCompaction, types.RelayFormatClaude, types.RelayFormatGemini:
		storage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			return
		}
		if bodyErr := helper.ValidateUnifiedImagePayloadStorage(&preflightInfo, storage); bodyErr != nil {
			newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			return
		}
	}
	if overrideErr := helper.ValidateUnifiedImageParamOverride(&preflightInfo); overrideErr != nil {
		newAPIError = types.NewErrorWithStatusCode(overrideErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		return
	}
	asyncImageRequest := false
	if _, ok := request.(*dto.ImageRequest); ok &&
		(relayInfo.RelayMode == relayconstant.RelayModeImagesGenerations ||
			relayInfo.RelayMode == relayconstant.RelayModeImagesEdits) {
		asyncImageRequest = true
		relayInfo.ForcePreConsume = true
	}

	defer func() {
		recovered := recover()
		resultErr := newAPIError
		if recovered != nil {
			resultErr = types.NewError(fmt.Errorf("relay panic: %v", recovered), types.ErrorCodeBadResponse)
		}
		if relayFormat != types.RelayFormatOpenAIRealtime {
			perfmetrics.RecordRelayResult(c.Request.Context(), relayInfo, resultErr)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()

	generalSettings := operation_setting.GetGeneralSetting()
	if relayFormat == types.RelayFormatClaude && relayInfo.IsStream && generalSettings.PingIntervalEnabled {
		stopKeepAlive := helper.StartStreamKeepAlive(c, time.Duration(generalSettings.PingIntervalSeconds)*time.Second)
		defer stopKeepAlive()
	}

	if asyncImageRequest {
		meta := request.GetTokenCountMeta()
		tokens, tokenErr := service.EstimateRequestToken(c, meta, relayInfo)
		if tokenErr != nil {
			newAPIError = types.NewError(tokenErr, types.ErrorCodeCountTokenFailed)
			return
		}
		relayInfo.SetEstimatePromptTokens(tokens)
		priceData, priceErr := helper.ModelPriceHelper(c, relayInfo, tokens, meta)
		if priceErr != nil {
			newAPIError = types.NewError(priceErr, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
			return
		}
		if priceData.FreeModel {
			logger.LogInfo(c, common.LogText("model %s is free, skipping pre-consume", relayInfo.OriginModelName))
		}
	} else if newAPIError = relay.PrepareRequestBilling(c, relayInfo); newAPIError != nil {
		return
	}
	defer func() {
		newAPIError = relay.RefundFailedRequestBilling(c, relayInfo, newAPIError)
	}()

	retryParam := &service.RetryParam{
		Ctx:              c,
		TokenGroup:       relayInfo.TokenGroup,
		ModelName:        relayInfo.OriginModelName,
		RequestPath:      common.NormalizeRelayPath(c.Request.URL.Path),
		ImageRequirement: imageRequirement,
		Retry:            common.GetPointer(0),
	}
	relayInfo.RetryIndex = 0
	relayInfo.LastError = nil
	capacityFallbackScheduled := 0
	capacityFallbackExecuted := 0
	capacityFallbackPending := false
	capacityFallbackStartedAt := time.Time{}
	capacityFallbackSingleAttempt := false
	lastAttemptElapsed := time.Duration(0)
	var capacityFallbackError *types.NewAPIError

	channelAttempts := make(map[int]int)
	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		usingCapacityFallback := capacityFallbackPending
		capacityFallbackPending = false
		relayInfo.StreamStatus = nil
		relayInfo.PerformanceBusinessRejection = false
		relayInfo.PerformanceOutputTokens = 0
		relayInfo.RetryIndex = retryParam.GetRetry()
		channel, channelErr := getChannel(c, relayInfo, retryParam)
		if channelErr != nil {
			logger.LogError(c, channelErr.Error())
			if usingCapacityFallback {
				if capacityFallbackError != nil && isChannelSelectionExhausted(channelErr) {
					newAPIError = capacityFallbackError
					logger.LogInfo(c, "upstream capacity fallback had no untried channel; preserving the last upstream capacity response")
				} else {
					newAPIError = channelErr
				}
				break
			}

			fallbackNow := time.Now()
			if isChannelSelectionExhausted(channelErr) && !capacityFallbackSingleAttempt && scheduleUpstreamCapacityFallback(c, relayInfo, retryParam, relayInfo.LastError, lastAttemptElapsed, capacityFallbackScheduled, common.RetryTimes, capacityFallbackStartedAt, fallbackNow) {
				if capacityFallbackStartedAt.IsZero() {
					capacityFallbackStartedAt = fallbackNow
				}
				capacityFallbackSingleAttempt = isDelayedStreamCapacityFallback(relayInfo.LastError, lastAttemptElapsed)
				capacityFallbackScheduled++
				capacityFallbackPending = true
				capacityFallbackError = relayInfo.LastError
				markAffinityColdStartForRetry(c, relayInfo, relayInfo.LastError)
				attemptLimit := maxUpstreamCapacityFallbackAttempts
				if capacityFallbackSingleAttempt {
					attemptLimit = 1
				}
				logger.LogWarn(c, fmt.Sprintf("upstream capacity exhausted configured auto-group retries; trying pre-output channel fallback %d/%d", capacityFallbackScheduled, attemptLimit))
				continue
			}
			newAPIError = channelErr
			break
		}
		service.AppendUsedChannel(c, channel.Id)
		if billingErr := service.PrepareTieredBillingForSelectedGroup(c, relayInfo); billingErr != nil {
			newAPIError = billingErr
			break
		}

		relayInfo.CapacityFallbackHeaderDeadline = time.Time{}
		if usingCapacityFallback {
			fallbackNow := time.Now()
			if capacityFallbackStartedAt.IsZero() || !fallbackNow.Before(capacityFallbackStartedAt.Add(upstreamCapacityFallbackWindow)) {
				newAPIError = capacityFallbackError
				logger.LogInfo(c, "upstream capacity fallback window expired before another channel attempt")
				break
			}
			relayInfo.CapacityFallbackHeaderDeadline = capacityFallbackHeaderDeadline(capacityFallbackStartedAt, fallbackNow, capacityFallbackScheduled)
		}

		channelAttempts[channel.Id]++
		maxChannelAttempts := 1
		if channel.ChannelInfo.IsMultiKey && channel.ChannelInfo.MultiKeySize > 1 {
			maxChannelAttempts = channel.ChannelInfo.MultiKeySize
		}
		if channelAttempts[channel.Id] >= maxChannelAttempts {
			if retryParam.ExcludedChannelIDs == nil {
				retryParam.ExcludedChannelIDs = make(map[int]struct{})
			}
			retryParam.ExcludedChannelIDs[channel.Id] = struct{}{}
		}
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			// Ensure consistent 413 for oversized bodies even when error occurs later (e.g., retry path)
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
			} else {
				newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		// Reset per-attempt so an empty-response flag from a prior attempt cannot
		// leak into this attempt's health outcome.
		relayInfo.UpstreamEmptyResponse = false
		relayInfo.AttemptUpstreamHost = ""
		attemptStart := relayInfo.BeginChannelAttempt()
		if usingCapacityFallback {
			capacityFallbackExecuted++
		}
		// The request plugins' reply checks read the answer this attempt
		// writes; without a reply instance nothing changes.
		finishReply := requestplugin.Reply(c, relayFormat, relayInfo)
		switch relayFormat {
		case types.RelayFormatOpenAIRealtime:
			newAPIError = relay.WssHelper(c, relayInfo)
		case types.RelayFormatClaude:
			newAPIError = relay.ClaudeHelper(c, relayInfo)
		case types.RelayFormatGemini:
			newAPIError = geminiRelayHandler(c, relayInfo)
		default:
			newAPIError = relayHandler(c, relayInfo)
		}
		finishReply()
		attemptElapsed := time.Since(attemptStart)
		lastAttemptElapsed = attemptElapsed
		if service.IsImmediateStreamCapacityAPIError(newAPIError) && c.Writer.Written() {
			capacityFallbackOnCommittedResponsesSSE = true
		}

		if usingCapacityFallback && errors.Is(newAPIError, relaychannel.ErrCapacityFallbackHeaderDeadline) && capacityFallbackError != nil {
			fallbackNow := time.Now()
			if !capacityFallbackSingleAttempt && canContinueCapacityFallbackAfterHeaderDeadline(capacityFallbackScheduled, capacityFallbackStartedAt, fallbackNow) {
				preferDifferentRetryHost(c, retryParam, relayInfo, true)
				retryParam.PrepareAvailabilityFallback(common.RetryTimes)
				capacityFallbackScheduled++
				capacityFallbackPending = true
				logger.LogWarn(c, fmt.Sprintf("upstream capacity fallback response-header slice reached; trying uncommitted channel fallback %d/%d", capacityFallbackScheduled, maxUpstreamCapacityFallbackAttempts))
				continue
			}
			newAPIError = capacityFallbackError
			relayInfo.LastError = newAPIError
			logger.LogInfo(c, "upstream capacity fallback response-header deadline reached; preserving the last upstream capacity response")
			break
		}

		asyncImageSubmitted := c.GetBool(image_stream.ContextKeyAsyncImageSubmitted)
		if !asyncImageSubmitted {
			service.RecordChannelHealthOutcome(channel.Id, relayInfo.OriginModelName, c.Request.URL.Path, relayInfo, attemptStart, newAPIError, isSemanticClientError(newAPIError))
		}

		if newAPIError == nil {
			service.MarkRequestPolicySuccess(c, relayInfo.StreamStatus)
			relayInfo.LastError = nil
			fallbackSucceeded := usingCapacityFallback && capacityFallbackSucceeded(relayInfo)
			if fallbackSucceeded {
				service.ResumeChannelAffinityRecordAfterFallback(c)
			}
			if usingCapacityFallback {
				if fallbackSucceeded {
					logger.LogInfo(c, fmt.Sprintf("upstream capacity fallback succeeded on additional channel attempt %d/%d", capacityFallbackScheduled, maxUpstreamCapacityFallbackAttempts))
				} else {
					logger.LogInfo(c, fmt.Sprintf("upstream capacity fallback emitted a non-success terminal on additional channel attempt %d/%d; keeping affinity suppressed", capacityFallbackScheduled, maxUpstreamCapacityFallbackAttempts))
				}
			}
			if !asyncImageSubmitted {
				cooldownSlowChannelIfNeeded(c, relayInfo, channel, attemptStart)
			}
			return
		}

		newAPIError = service.NormalizeViolationFeeError(newAPIError)
		relayInfo.LastError = newAPIError

		// The client aborted: the in-flight upstream call fails on whichever
		// channel was selected, so every remaining attempt fails the same way in
		// milliseconds. Retrying burns healthy channels and cooling them blames
		// them for the client's cancellation. Stop here without penalizing.
		if isClientCanceledError(newAPIError) {
			logger.LogInfo(c, "client canceled the request; skipping retry and channel attribution")
			break
		}
		if common.UpstreamHostCircuitMode != common.UpstreamHostCircuitModeOff {
			service.ObserveUpstreamHostFailure(
				relayRetryHost(relayInfo),
				relayInfo.OriginModelName,
				c.Request.URL.Path,
				channel.Id,
				newAPIError,
			)
		}

		remainingRetries := common.RetryTimes - retryParam.GetRetry()
		decision := service.DecideRelayRetry(c, newAPIError, remainingRetries)
		allowRetry := shouldRetry(c, newAPIError, remainingRetries)
		if decision.Action != "retry" && allowRetry {
			decision = service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"}
		} else if decision.Action == "retry" && !allowRetry {
			decision = service.PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}
		}
		service.RecordPolicyFailure(c, channel.Id, newAPIError, decision)
		processChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError, relayInfo)

		if shouldPreferDifferentRetryHostAcrossPriorities(c, relayInfo, newAPIError) {
			preferDifferentRetryHost(c, retryParam, relayInfo, true)
		}

		// Bound total retry wall-clock so a request cannot spend minutes cycling
		// dead/hung channels (each costing a full response-header timeout). The
		// first attempt always runs; this only gates further retries.
		if common.RelayMaxRetryDuration > 0 && time.Since(relayInfo.StartTime) > time.Duration(common.RelayMaxRetryDuration)*time.Second {
			logger.LogWarn(c, fmt.Sprintf("relay retry budget exhausted after %.1fs (limit %ds), stopping retries", time.Since(relayInfo.StartTime).Seconds(), common.RelayMaxRetryDuration))
			break
		}

		if shouldEvaluateUpstreamCapacityFallback(usingCapacityFallback, retryParam.GetRetry(), common.RetryTimes, newAPIError, attemptElapsed) {
			fallbackNow := time.Now()
			if !capacityFallbackSingleAttempt && scheduleUpstreamCapacityFallback(c, relayInfo, retryParam, newAPIError, attemptElapsed, capacityFallbackScheduled, common.RetryTimes, capacityFallbackStartedAt, fallbackNow) {
				if capacityFallbackStartedAt.IsZero() {
					capacityFallbackStartedAt = fallbackNow
				}
				capacityFallbackSingleAttempt = isDelayedStreamCapacityFallback(newAPIError, attemptElapsed)
				capacityFallbackScheduled++
				capacityFallbackPending = true
				capacityFallbackError = newAPIError
				markAffinityColdStartForRetry(c, relayInfo, newAPIError)
				attemptLimit := maxUpstreamCapacityFallbackAttempts
				if capacityFallbackSingleAttempt {
					attemptLimit = 1
				}
				logger.LogWarn(c, fmt.Sprintf("upstream capacity exhausted configured retries; trying pre-output channel fallback %d/%d", capacityFallbackScheduled, attemptLimit))
				continue
			}
		}

		if usingCapacityFallback {
			break
		}

		if decision.Action != "retry" {
			break
		}
		markAffinityColdStartForRetry(c, relayInfo, newAPIError)
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := common.LogText("retry: %s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}
	if capacityFallbackScheduled > 0 && newAPIError != nil && !isClientCanceledError(newAPIError) {
		if isFastUpstreamCapacityError(newAPIError) {
			logger.LogWarn(c, fmt.Sprintf("upstream capacity fallback exhausted: executed %d of %d scheduled additional channel attempt(s)", capacityFallbackExecuted, capacityFallbackScheduled))
		} else {
			logger.LogInfo(c, fmt.Sprintf("upstream capacity fallback ended early: executed %d of %d scheduled additional channel attempt(s), terminal code=%s status=%d", capacityFallbackExecuted, capacityFallbackScheduled, newAPIError.GetErrorCode(), newAPIError.StatusCode))
		}
	}
}

// CountClaudeTokens implements Anthropic's token-counting utility endpoint.
// It deliberately skips upstream generation and billing; callers use this
// endpoint to size prompts before creating a Message.
func CountClaudeTokens(c *gin.Context) {
	request, err := helper.GetAndValidateClaudeRequest(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"type": "error",
			"error": gin.H{
				"type":    "invalid_request_error",
				"message": common.MessageWithRequestId(common.PublicError(err).Error(), c.GetString(common.RequestIdKey)),
			},
		})
		return
	}

	info := relaycommon.GenRelayInfoClaude(c, request)
	inputTokens, err := service.CountRequestToken(c, request.GetTokenCountMeta(), info)
	if err != nil {
		statusCode := http.StatusInternalServerError
		errType := "api_error"
		if service.IsMediaInputError(err) {
			statusCode = http.StatusBadRequest
			errType = "invalid_request_error"
		}
		c.JSON(statusCode, gin.H{
			"type": "error",
			"error": gin.H{
				"type":    errType,
				"message": common.MessageWithRequestId(common.PublicError(err).Error(), c.GetString(common.RequestIdKey)),
			},
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{"input_tokens": inputTokens})
}

func relayRetryHost(relayInfo *relaycommon.RelayInfo) string {
	if relayInfo == nil {
		return ""
	}
	if relayInfo.AttemptUpstreamHost != "" {
		return model.NormalizeChannelBaseURLHost(relayInfo.AttemptUpstreamHost)
	}
	return model.NormalizeChannelBaseURLHost(relayInfo.ChannelBaseUrl)
}

func preferDifferentRetryHost(c *gin.Context, retryParam *service.RetryParam, relayInfo *relaycommon.RelayInfo, acrossPriorities bool) {
	if retryParam == nil {
		return
	}
	host := relayRetryHost(relayInfo)
	if host == "" {
		return
	}
	if retryParam.AvoidChannelHosts == nil {
		retryParam.AvoidChannelHosts = make(map[string]struct{})
	}
	retryParam.AvoidChannelHosts[host] = struct{}{}
	if acrossPriorities {
		retryParam.PreferDifferentHost = true
	}
	logger.LogInfo(c, fmt.Sprintf("retry will prefer a different upstream host than %s", host))
}

// ReplayAsyncImageGeneration resolves accepted idempotent image requests after
// strict authentication and request rate limiting, but before channel selection
// and task billing. Requests without an idempotency key do not need body parsing.
func ReplayAsyncImageGeneration(c *gin.Context) {
	if strings.TrimSpace(c.GetHeader("Idempotency-Key")) == "" {
		c.Next()
		return
	}

	var request *dto.ImageRequest
	if relayconstant.Path2RelayMode(c.Request.URL.Path) == relayconstant.RelayModeImagesEdits {
		request = &dto.ImageRequest{}
		if strings.Contains(strings.ToLower(c.GetHeader("Content-Type")), gin.MIMEMultipartPOSTForm) {
			form, err := common.ParseMultipartFormReusable(c)
			if err != nil {
				c.Next()
				return
			}
			formData := url.Values(form.Value)
			c.Request.MultipartForm = form
			c.Request.PostForm = formData
			request = asyncImageEditIdentityRequest(formData)
		} else if err := common.UnmarshalBodyReusable(c, request); err != nil {
			c.Next()
			return
		}
	} else {
		request = &dto.ImageRequest{}
		if err := common.UnmarshalBodyReusable(c, request); err != nil {
			c.Next()
			return
		}
	}
	handled, apiErr := image_stream.TryReplayAsyncImageTask(c, c.GetInt("id"), request)
	if !handled {
		c.Next()
		return
	}
	if apiErr != nil {
		c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.ToOpenAIError()})
	}
	c.Abort()
}

const (
	autoDLClientRequestIDContextKey   = "autodl_client_request_id"
	autoDLClientRequestHashContextKey = "autodl_client_request_hash"
)

func taskWebhookFromContext(c *gin.Context, status model.TaskWebhookStatus) *model.TaskWebhook {
	value, exists := c.Get("task_request")
	if !exists {
		return nil
	}
	request, ok := value.(relaycommon.TaskSubmitReq)
	if !ok || request.WebhookURL == "" {
		return nil
	}
	return &model.TaskWebhook{
		URL:    request.WebhookURL,
		Secret: request.WebhookSecret,
		Status: status,
	}
}

func asyncImageEditIdentityRequest(formData url.Values) *dto.ImageRequest {
	request := &dto.ImageRequest{
		Model:          formData.Get("model"),
		Prompt:         formData.Get("prompt"),
		Size:           formData.Get("size"),
		Quality:        formData.Get("quality"),
		ResponseFormat: formData.Get("response_format"),
		WebhookURL:     strings.TrimSpace(formData.Get("webhook_url")),
		WebhookSecret:  formData.Get("webhook_secret"),
	}
	if nValue := strings.TrimSpace(formData.Get("n")); nValue != "" {
		if n, err := strconv.ParseUint(nValue, 10, 32); err == nil {
			request.N = common.GetPointer(uint(n))
		}
	}
	if asyncValue := strings.TrimSpace(formData.Get("async")); asyncValue != "" {
		if async, err := strconv.ParseBool(asyncValue); err == nil {
			request.Async = common.GetPointer(async)
		}
	}
	if streamValue := strings.TrimSpace(formData.Get("stream")); streamValue != "" {
		if stream, err := strconv.ParseBool(streamValue); err == nil {
			request.Stream = common.GetPointer(stream)
		}
	}
	if callbackURL := strings.TrimSpace(formData.Get("callBackUrl")); callbackURL != "" &&
		(request.WebhookURL == "" || request.WebhookURL == callbackURL) {
		request.WebhookURL = callbackURL
	} else if callbackURL != "" {
		// Preserve the conflict in the replay identity. The normal validator will
		// return the client-facing 400 after replay lookup does not match.
		request.Extra = map[string]json.RawMessage{}
		if encoded, err := common.Marshal(callbackURL); err == nil {
			request.Extra["callBackUrl"] = encoded
		}
	}
	for _, field := range []struct {
		name   string
		target *json.RawMessage
	}{
		{name: "style", target: &request.Style},
		{name: "user", target: &request.User},
		{name: "background", target: &request.Background},
		{name: "moderation", target: &request.Moderation},
		{name: "output_format", target: &request.OutputFormat},
		{name: "input_fidelity", target: &request.InputFidelity},
	} {
		if value := formData.Get(field.name); value != "" {
			if encoded, err := common.Marshal(value); err == nil {
				*field.target = encoded
			}
		}
	}
	for _, field := range []struct {
		name   string
		target *json.RawMessage
	}{
		{name: "output_compression", target: &request.OutputCompression},
		{name: "partial_images", target: &request.PartialImages},
	} {
		if value := strings.TrimSpace(formData.Get(field.name)); value != "" {
			*field.target = json.RawMessage(value)
		}
	}
	return request
}

var upgrader = websocket.Upgrader{
	Subprotocols: []string{"realtime", "responses"}, // WS 握手支持的协议，如果有使用 Sec-WebSocket-Protocol，则必须在此声明对应的 Protocol
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许跨域
	},
}

type channelSelectionExhaustedError struct {
	message string
}

func (e *channelSelectionExhaustedError) Error() string {
	return e.message
}

func isChannelSelectionExhausted(err error) bool {
	var exhaustedErr *channelSelectionExhaustedError
	return errors.As(err, &exhaustedErr)
}

func newChannelSelectionExhaustedAPIError(message string) *types.NewAPIError {
	return types.NewErrorWithStatusCode(
		&channelSelectionExhaustedError{
			message: message,
		},
		types.ErrorCodeGetChannelFailed,
		http.StatusServiceUnavailable,
		types.ErrOptionWithSkipRetry(),
	)
}
func getChannel(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam) (*model.Channel, *types.NewAPIError) {
	if info.ChannelMeta == nil {
		autoBan := c.GetBool("auto_ban")
		autoBanInt := 1
		if !autoBan {
			autoBanInt = 0
		}
		isMultiKey := common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey)
		channel := &model.Channel{
			Id:      c.GetInt("channel_id"),
			Type:    c.GetInt("channel_type"),
			Name:    c.GetString("channel_name"),
			AutoBan: &autoBanInt,
			ChannelInfo: model.ChannelInfo{
				IsMultiKey: isMultiKey,
			},
		}
		if isMultiKey && channel.Id > 0 {
			if channelInfo, err := model.CacheGetChannelInfo(channel.Id); err == nil && channelInfo != nil {
				channel.ChannelInfo = *channelInfo
			}
		}
		service.RequestPolicy(c).BeginAttempt(channel, info.UsingGroup)
		return channel, nil
	}
	channel, selectGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam)
	if err != nil {
		return nil, types.NewError(errors.New(i18n.T(c, i18n.MsgRelayRetryGetChannelFailed, map[string]any{"Group": selectGroup, "Model": info.OriginModelName, "Error": err.Error()})), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if channel == nil {
		return nil, newChannelSelectionExhaustedAPIError(i18n.T(c, i18n.MsgRelayRetryNoAvailableChannel, map[string]any{"Group": selectGroup, "Model": info.OriginModelName}))
	}

	info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)

	service.RequestPolicy(c).BeginAttempt(channel, selectGroup)
	newAPIError := middleware.SetupContextForSelectedChannel(c, channel, info.OriginModelName)
	if newAPIError != nil {
		return nil, newAPIError
	}
	return channel, nil
}

func isSemanticClientError(openaiErr *types.NewAPIError) bool {
	if openaiErr == nil {
		return false
	}
	message := strings.ToLower(openaiErr.Error())
	return strings.Contains(message, "exceeds the context window") ||
		strings.Contains(message, "context length exceeded") ||
		strings.Contains(message, "maximum context length")
}

// isClientCanceledError reports whether the attempt failed because the client
// aborted the request rather than because the channel misbehaved. Only
// context.Canceled counts: context.DeadlineExceeded is our own timeout firing,
// which does indicate a slow/dead channel and must still be attributed.
func isClientCanceledError(apiErr *types.NewAPIError) bool {
	return apiErr != nil && errors.Is(apiErr, context.Canceled)
}

func shouldAvoidRetryHost(apiErr *types.NewAPIError) bool {
	return service.ShouldObserveUpstreamHostFailure(apiErr)
}

func shouldPreferDifferentRetryHostAcrossPriorities(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) bool {
	return shouldAvoidRetryHost(apiErr) || shouldUseUpstreamCapacityFallback(c, info, apiErr)
}

func isUpstreamRateLimitError(apiErr *types.NewAPIError) bool {
	return service.IsUpstreamRateLimitError(apiErr)
}

const (
	maxUpstreamCapacityFallbackAttempts        = 2
	upstreamCapacityFallbackWindow             = 5 * time.Second
	upstreamCapacityFallbackFirstAttemptWindow = 2 * time.Second
	upstreamCapacityErrorMaxElapsed            = 2 * time.Second
)

func capacityFallbackHeaderDeadline(fallbackStartedAt, now time.Time, attemptsScheduled int) time.Time {
	overallDeadline := fallbackStartedAt.Add(upstreamCapacityFallbackWindow)
	if attemptsScheduled >= maxUpstreamCapacityFallbackAttempts {
		return overallDeadline
	}
	firstAttemptDeadline := now.Add(upstreamCapacityFallbackFirstAttemptWindow)
	if firstAttemptDeadline.Before(overallDeadline) {
		return firstAttemptDeadline
	}
	return overallDeadline
}

func canContinueCapacityFallbackAfterHeaderDeadline(attemptsScheduled int, fallbackStartedAt, now time.Time) bool {
	return attemptsScheduled < maxUpstreamCapacityFallbackAttempts &&
		!fallbackStartedAt.IsZero() &&
		now.Before(fallbackStartedAt.Add(upstreamCapacityFallbackWindow))
}

func isFastUpstreamCapacityError(apiErr *types.NewAPIError) bool {
	if isUpstreamRateLimitError(apiErr) {
		return !service.ShouldCooldownChannel(apiErr)
	}
	if service.IsImmediateStreamCapacityAPIError(apiErr) {
		return true
	}
	if apiErr == nil ||
		apiErr.UpstreamStatusCode != http.StatusServiceUnavailable {
		return false
	}
	return service.IsUpstreamDistributorCapacityError(apiErr)
}

func relayResponseCommitted(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) bool {
	// The handler only marks this error when no real Responses event, output, or
	// usage reached the client. SSE keepalive comments do not make replay unsafe.
	if service.IsImmediateStreamCapacityAPIError(apiErr) {
		return false
	}
	if c != nil && c.Writer != nil && c.Writer.Written() {
		return true
	}
	if info == nil || info.StreamStatus == nil {
		return false
	}
	return !info.StreamStatus.Snapshot().FirstDataAt.IsZero()
}

func shouldUseUpstreamCapacityFallback(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) bool {
	if c == nil || info == nil || !isFastUpstreamCapacityError(apiErr) || relayResponseCommitted(c, info, apiErr) {
		return false
	}
	if !info.IsStream || info.RelayMode != relayconstant.RelayModeResponses {
		return false
	}
	if types.IsSkipRetryError(apiErr) || isSemanticClientError(apiErr) {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	if service.GetChannelConstraints(c).SuppressesRetry() {
		return false
	}
	streamCapacityError := service.IsImmediateStreamCapacityAPIError(apiErr)
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) && !streamCapacityError {
		return false
	}
	if streamCapacityError {
		return operation_setting.ShouldRetryByStatusCode(http.StatusServiceUnavailable)
	}
	return operation_setting.ShouldRetryByStatusCode(apiErr.UpstreamStatusCode)
}

func isDelayedStreamCapacityFallback(apiErr *types.NewAPIError, elapsed time.Duration) bool {
	return elapsed > upstreamCapacityErrorMaxElapsed && service.IsImmediateStreamCapacityAPIError(apiErr)
}

func shouldEvaluateUpstreamCapacityFallback(usingFallback bool, retryIndex, configuredRetryLimit int, apiErr *types.NewAPIError, elapsed time.Duration) bool {
	return usingFallback || retryIndex >= configuredRetryLimit || isDelayedStreamCapacityFallback(apiErr, elapsed)
}

func capacityFallbackSucceeded(info *relaycommon.RelayInfo) bool {
	if info == nil || info.StreamStatus == nil {
		return false
	}
	snapshot := info.StreamStatus.Snapshot()
	switch snapshot.EndReason {
	case relaycommon.StreamEndReasonDone:
		return true
	case relaycommon.StreamEndReasonEOF:
		return snapshot.ErrorCount == 0 && snapshot.EndError == nil
	default:
		return false
	}
}

func scheduleUpstreamCapacityFallback(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam, apiErr *types.NewAPIError, capacityErrorElapsed time.Duration, attemptsScheduled int, configuredRetryLimit int, fallbackStartedAt time.Time, now time.Time) bool {
	delayedStreamCapacity := isDelayedStreamCapacityFallback(apiErr, capacityErrorElapsed)
	if capacityErrorElapsed <= 0 || (capacityErrorElapsed > upstreamCapacityErrorMaxElapsed && !isUpstreamRateLimitError(apiErr) && !delayedStreamCapacity) {
		return false
	}
	if delayedStreamCapacity && attemptsScheduled > 0 {
		return false
	}
	if attemptsScheduled >= maxUpstreamCapacityFallbackAttempts || retryParam == nil || !shouldUseUpstreamCapacityFallback(c, info, apiErr) {
		return false
	}
	if !fallbackStartedAt.IsZero() && !now.Before(fallbackStartedAt.Add(upstreamCapacityFallbackWindow)) {
		return false
	}
	retryParam.PrepareAvailabilityFallback(configuredRetryLimit)
	return true
}

func shouldRetry(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	if openaiErr == nil || types.IsLocalRelayError(openaiErr) {
		return false
	}
	// Checked before IsChannelError below, which returns true unconditionally and
	// would otherwise send a client-canceled request through every channel.
	if isClientCanceledError(openaiErr) {
		return false
	}
	if service.GetChannelConstraints(c).SuppressesRetry() {
		return false
	}
	if service.IsUpstreamRateLimitError(openaiErr) {
		if retryTimes <= 0 {
			return false
		}
		if _, ok := c.Get("specific_channel_id"); ok {
			return false
		}
		return true
	}
	if service.IsImmediateStreamCapacityAPIError(openaiErr) {
		if retryTimes <= 0 {
			return false
		}
		if _, ok := c.Get("specific_channel_id"); ok {
			return false
		}
		return operation_setting.ShouldRetryByStatusCode(http.StatusServiceUnavailable)
	}
	if types.IsSkipRetryError(openaiErr) || isSemanticClientError(openaiErr) {
		return false
	}
	if service.IsUpstreamRelayServiceTransientError(openaiErr) {
		if retryTimes <= 0 {
			return false
		}
		if _, ok := c.Get("specific_channel_id"); ok {
			return false
		}
		return true
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) && openaiErr.StatusCode < http.StatusInternalServerError {
		return false
	}
	if types.IsChannelError(openaiErr) {
		return true
	}
	if retryTimes <= 0 {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	code := openaiErr.StatusCode
	if code >= 200 && code < 300 {
		return false
	}
	if code < 100 || code > 599 {
		return true
	}
	if operation_setting.IsAlwaysSkipRetryCode(openaiErr.GetErrorCode()) || operation_setting.IsAlwaysSkipRetryStatusCode(code) {
		return false
	}
	return operation_setting.ShouldRetryByStatusCode(code)
}

func markAffinityColdStartForRetry(c *gin.Context, info *relaycommon.RelayInfo, err *types.NewAPIError) {
	if info == nil || !service.WasChannelAffinityUsed(c) {
		return
	}
	if !service.IsUpstreamRateLimitError(err) &&
		!service.IsUpstreamRelayServiceTransientError(err) &&
		!service.IsImmediateStreamCapacityAPIError(err) {
		return
	}
	info.AffinityColdStart = true
	common.SetContextKey(c, constant.ContextKeyAffinityColdStart, true)
}

// cooldownSlowChannelIfNeeded cools a channel after a successful request whose
// meaningful first-response time exceeded SlowChannelFRTThreshold. Non-streaming
// text completion and image completion time are excluded because neither is text
// TTFT; operational routes retain their existing timing. Pinned requests bypass
// selection and are skipped.
func cooldownSlowChannelIfNeeded(c *gin.Context, info *relaycommon.RelayInfo, channel *model.Channel, attemptStart time.Time) {
	if info == nil || channel == nil {
		return
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return
	}
	frt, slow := shouldCooldownSlowChannel(info, attemptStart)
	if !slow {
		return
	}
	channelError := types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan())
	service.CooldownSlowChannel(*channelError, frt)
}

// shouldCooldownSlowChannel decides whether the channel that just served a
// successful response was slow to first token. Latency is measured from
// attemptStart (the start of the SUCCESSFUL attempt), not info.StartTime: on a
// request that failed over across dead channels, info.StartTime includes the
// time wasted on those earlier attempts, which would inflate the measured first
// token latency and wrongly cool the fast channel that actually served. If no
// response was sent, or no first response can be attributed to this attempt,
// the channel is not cooled.
func shouldCooldownSlowChannel(info *relaycommon.RelayInfo, attemptStart time.Time) (time.Duration, bool) {
	if info == nil {
		return 0, false
	}
	healthPath := service.ChannelHealthPath(info.RequestURLPath)
	if healthPath == "/v1/images/generations" || healthPath == "/v1/images/edits" ||
		(!info.IsStream && service.IsTextGenerationHealthRequest(info, info.RequestURLPath)) {
		return 0, false
	}
	firstResponseAt := info.FirstResponseTimeForAttempt(attemptStart)
	if firstResponseAt.IsZero() {
		return 0, false
	}
	frt := firstResponseAt.Sub(attemptStart)
	if info.StreamStatus != nil && !info.StreamStatus.IsNormalEnd() {
		return frt, false
	}
	if info.AffinityColdStart {
		// We released this request's prompt-cache affinity, so this channel is
		// answering from a cold cache and its first token pays a full prefill
		// (23.3s measured on a 240k-token prompt — 78% of the threshold below).
		// That is work we imposed, not the channel being slow. Cooling it here
		// would sideline for 30 minutes the very channel we just picked for
		// being the fastest, which is the opposite of the intent.
		return frt, false
	}
	return frt, frt >= service.SlowChannelFRTThreshold
}

// isRetryableChannelError reports whether the error would cause the relay loop
// to retry on another channel. It mirrors shouldRetry's error classification
// but omits the remaining-retry-count gate, so a channel is still recognized as
// "caused a retry" even on the final attempt. Used to decide cooldown.
func isRetryableChannelError(c *gin.Context, openaiErr *types.NewAPIError) bool {
	if openaiErr == nil || types.IsLocalRelayError(openaiErr) {
		return false
	}
	if service.GetChannelConstraints(c).SuppressesRetry() {
		return false
	}
	if service.IsUpstreamRateLimitError(openaiErr) {
		if _, ok := c.Get("specific_channel_id"); ok {
			return false
		}
		return true
	}
	if service.IsImmediateStreamCapacityAPIError(openaiErr) {
		if _, ok := c.Get("specific_channel_id"); ok {
			return false
		}
		return operation_setting.ShouldRetryByStatusCode(http.StatusServiceUnavailable)
	}
	if types.IsSkipRetryError(openaiErr) || isSemanticClientError(openaiErr) {
		return false
	}
	if service.IsUpstreamRelayServiceTransientError(openaiErr) {
		if _, ok := c.Get("specific_channel_id"); ok {
			return false
		}
		return true
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) && openaiErr.StatusCode < http.StatusInternalServerError {
		return false
	}
	if types.IsChannelError(openaiErr) {
		return true
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	code := openaiErr.StatusCode
	if code >= 200 && code < 300 {
		return false
	}
	if code < 100 || code > 599 {
		return true
	}
	if operation_setting.IsAlwaysSkipRetryCode(openaiErr.GetErrorCode()) || operation_setting.IsAlwaysSkipRetryStatusCode(code) {
		return false
	}
	return operation_setting.ShouldRetryByStatusCode(code)
}

func shouldCooldownForUpstreamError(err *types.NewAPIError) bool {
	return !isSemanticClientError(err) && service.ShouldCooldownChannelForUpstreamError(err)
}

// isModelCapabilityError reports whether the channel failed specifically because
// it cannot serve the requested model — the upstream returned model_not_found
// ("not supported by any configured account"). That is a per-(channel, model)
// gap, not a channel-wide fault, so it must not trigger a channel-wide cooldown.
//
// The model_not_found this matches is the one an upstream returns for a live
// request; the same code is also used at the distribution stage for "no channel
// in this group", but that path aborts before any channel is selected and never
// reaches processChannelError.
func isModelCapabilityError(err *types.NewAPIError) bool {
	return err != nil && err.GetErrorCode() == types.ErrorCodeModelNotFound
}

func processChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError, relayInfos ...*relaycommon.RelayInfo) {
	if err == nil {
		return
	}
	var relayInfo *relaycommon.RelayInfo
	if len(relayInfos) > 0 {
		relayInfo = relayInfos[0]
	}
	if types.IsLocalRelayError(err) {
		logger.LogError(c, "local relay error: "+common.LocalLogPreview(err.Error()))
		service.RecordRelayErrorLog(c, channelError.ChannelId, err, relayInfo)
		return
	}
	if service.IsUpstreamRateLimitError(err) {
		service.CooldownChannelForUpstreamRateLimit(channelError, err)
	} else if isModelCapabilityError(err) {
		// The upstream reported it cannot serve THIS model (model_not_found),
		// which is a fact about (channel, model), not about the channel. The
		// adaptive health circuit already recorded it at that granularity
		// (RecordChannelHealthOutcome ran before this, and ErrorCodeModelNotFound
		// is channel-attributable), so it will steer this one model away on its
		// own. A channel-wide cooldown here would also sideline every other model
		// the channel serves fine — exactly what cooled a healthy claude-sonnet-5
		// on #25 because gpt-5.4-mini 404'd. Skip it.
		logger.LogInfo(c, fmt.Sprintf("channel #%d does not serve model %q; isolating that pair via the health circuit instead of cooling the whole channel", channelError.ChannelId, common.GetContextKeyString(c, constant.ContextKeyOriginalModel)))
	} else if service.IsImmediateStreamCapacityAPIError(err) {
		logger.LogInfo(c, fmt.Sprintf("channel #%d emitted pre-commit stream capacity; stream-quality policy owns cooldown scope", channelError.ChannelId))
	} else if service.IsUpstreamRelayServiceTransientError(err) {
		service.CooldownChannelForRetry(channelError, err)
	} else if service.ShouldCooldownChannel(err) {
		service.CooldownChannel(channelError, err)
	} else if isRetryableChannelError(c, err) {
		// Any error that would send the request to retry another channel means
		// this channel misbehaved; cool it for the full duration so it stops
		// being re-picked. This subsumes upstream 5xx / capability 4xx.
		service.CooldownChannelForRetry(channelError, err)
	} else if shouldCooldownForUpstreamError(err) {
		service.CooldownChannelForUpstreamError(channelError, err)
	}
	service.ProcessChannelError(c, channelError, err, relayInfo)
}

func RelayMidjourney(c *gin.Context) {
	policy := service.RequestPolicy(c)
	defer func() {
		if policy.Attempts > 0 && !policy.Successful {
			service.RecordRequestPolicyTermination(c, types.NewErrorWithStatusCode(errors.New("Midjourney submission failed"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway, types.ErrOptionWithSkipRetry()))
		}
	}()
	var relayInfo *relaycommon.RelayInfo
	var reportErr *types.NewAPIError
	// Registered first so that it runs last: the request plugins' report
	// hooks receive a submission once the client has the response.
	defer func() {
		requestplugin.Report(c, types.RelayFormatMjProxy, relayInfo, nil, reportErr)
	}()
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatMjProxy, nil, nil)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"description": fmt.Sprintf("failed to generate relay info: %s", common.PublicError(err)),
			"type":        "upstream_error",
			"code":        4,
		})
		return
	}

	var mjErr *taskdto.MidjourneyResponse
	switch relayInfo.RelayMode {
	case relayconstant.RelayModeMidjourneyNotify:
		mjErr = relay.RelayMidjourneyNotify(c)
	case relayconstant.RelayModeMidjourneyTaskFetch, relayconstant.RelayModeMidjourneyTaskFetchByCondition:
		mjErr = relay.RelayMidjourneyTask(c, relayInfo.RelayMode)
	case relayconstant.RelayModeMidjourneyTaskImageSeed:
		mjErr = relay.RelayMidjourneyTaskImageSeed(c)
	default:
		if reportErr = midjourneyRequestPlugins(c, relayInfo); reportErr != nil {
			code := constant.MjRequestError
			if reportErr.StatusCode >= http.StatusInternalServerError {
				code = constant.MjErrorUnknown
			}
			c.JSON(reportErr.StatusCode, gin.H{
				"description": common.MessageWithRequestId(reportErr.Error(), c.GetString(common.RequestIdKey)),
				"type":        string(reportErr.GetErrorCode()),
				"code":        code,
			})
			return
		}
		if relayInfo.RelayMode == relayconstant.RelayModeSwapFace {
			mjErr = relay.RelaySwapFace(c, relayInfo)
		} else {
			mjErr = relay.RelayMidjourneySubmit(c, relayInfo)
		}
	}
	//err = relayMidjourneySubmit(c, relayMode)
	log.Println(mjErr)
	if mjErr != nil {
		policy.Successful = false
		statusCode := http.StatusBadRequest
		if mjErr.Code == 30 {
			mjErr.Result = i18n.T(c, i18n.MsgRelayGroupSaturated)
			statusCode = http.StatusTooManyRequests
		}
		reportErr = types.NewErrorWithStatusCode(fmt.Errorf("%s %s", mjErr.Description, mjErr.Result), types.ErrorCodeBadResponseStatusCode, statusCode)
		c.JSON(statusCode, gin.H{
			"description": common.PublicErrorText(fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)),
			"type":        "upstream_error",
			"code":        mjErr.Code,
		})
		channelId := c.GetInt("channel_id")
		logger.LogError(c, common.LogText("relay error (channel #%d, status code %d): %s", channelId, statusCode, fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)))
	}
}

// midjourneyRequestPlugins runs the request plugins of a Midjourney
// submission on its client body before the body is read: the request's
// ingress, then the late ingress of its channel. A Midjourney submission
// has one attempt, so the late record stays with the request's. A stop is
// written to the error log.
func midjourneyRequestPlugins(c *gin.Context, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	_, steps, record, apiErr := requestplugin.SubmitIngress(c, types.RelayFormatMjProxy, common.GetContextKeyString(c, constant.ContextKeyOriginalModel))
	relayInfo.SetRequestPluginIngress(steps, record)
	channelID := 0
	if apiErr == nil {
		relayInfo.InitChannelMeta(c)
		channelID = relayInfo.ChannelId
		_, apiErr = requestplugin.TaskAttempt(c, relayInfo)
		relayInfo.SetRequestPluginIngress(relayInfo.RequestPluginSteps, relayInfo.RequestPluginRecord)
	}
	if apiErr != nil {
		service.RecordRelayErrorLog(c, channelID, apiErr, relayInfo)
	}
	return apiErr
}

func RelayNotImplemented(c *gin.Context) {
	err := types.OpenAIError{
		Message: "API not implemented",
		Type:    "new_api_error",
		Param:   "",
		Code:    "api_not_implemented",
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"error": err,
	})
}

func RelayNotFound(c *gin.Context) {
	// The web fallback may already have applied static-asset cache headers.
	// A missing API or asset can appear after an upgrade; never cache its 404.
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate, private, max-age=0")
	c.Header("Pragma", "no-cache")
	c.Header("Expires", "0")
	message := fmt.Sprintf("Invalid URL (%s %s)", c.Request.Method, c.Request.URL.Path)
	normalizedPath := strings.ToLower(c.Request.URL.Path)
	if strings.HasPrefix(normalizedPath, "/v2/") || normalizedPath == "/v2" {
		c.JSON(http.StatusNotFound, taskdto.NewMiniMaxAPIErrorResponse(
			http.StatusNotFound,
			message,
			c.GetString(common.RequestIdKey),
		))
		return
	}
	err := types.OpenAIError{
		Message: message,
		Type:    "invalid_request_error",
		Param:   "",
		Code:    "",
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error": err,
	})
}

// RelayTaskPluginEndpoint keeps unclaimed shared-endpoint traffic on its
// existing handler while claimed requests enter the generation-pinned
// host-owned protocol bridge.
func RelayTaskPluginEndpoint(c *gin.Context, fallback gin.HandlerFunc) {
	pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint)
	if !exists {
		fallback(c)
		return
	}
	pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint)
	if !ok || pinned.Plugin == nil || pinned.Generation == nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": gin.H{
				"message": "Task protocol request failed",
				"type":    "new_api_error",
				"code":    "task_protocol_error",
			},
		})
		return
	}
	switch pinned.Protocol {
	case "openai_responses":
		serveTaskPluginProtocol(c, pinned, defaultPluginProtocolBridgeDeps())
	case pluginruntime.ProtocolOpenAIImage:
		serveTaskPluginImageProtocol(c, pinned, defaultPluginProtocolBridgeDeps())
	default:
		fallback(c)
	}
}

func RelayTaskFetch(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		respondTaskError(c, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if taskErr := relay.RelayTaskFetch(c, relayInfo.RelayMode); taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

func taskRelayAPIError(taskErr *taskdto.TaskError) *types.NewAPIError {
	if taskErr == nil || taskErr.LocalError {
		return nil
	}
	err := taskErr.Error
	if err == nil {
		err = errors.New(taskErr.Message)
	}
	apiErr := types.NewOpenAIError(err, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode)
	apiErr.UpstreamStatusCode = taskErr.StatusCode
	return apiErr
}

func buildTaskBillingContext(relayInfo *relaycommon.RelayInfo) *model.TaskBillingContext {
	return &model.TaskBillingContext{
		ModelPrice:      relayInfo.PriceData.ModelPrice,
		GroupRatio:      relayInfo.PriceData.GroupRatioInfo.GroupRatio,
		ModelRatio:      relayInfo.PriceData.ModelRatio,
		OtherRatios:     relayInfo.PriceData.OtherRatios(),
		OriginModelName: relayInfo.OriginModelName,
		PerCallBilling: (common.StringsContains(constant.TaskPricePatches, relayInfo.OriginModelName) ||
			relayInfo.PriceData.UsePrice) &&
			!(relayInfo.TaskRelayInfo != nil && relayInfo.TaskRelayInfo.Video != nil && relayInfo.TaskRelayInfo.Video.Provider == "lxmone-seedance") &&
			!common.StringsContains(constant.TaskPricePerSecondModels, relayInfo.OriginModelName),
		TieredSnapshot: relayInfo.TieredBillingSnapshot,
	}
}

type taskSubmissionOutcome struct {
	Result             *relay.TaskSubmitResult
	Task               *model.Task
	RelayInfo          *relaycommon.RelayInfo
	ReplayedAutoDL     bool
	PendingAutoDLAudio bool
	IsIndexTTS2Speech  bool
	IsMiniMaxVideoV2   bool
}

func RelayTask(c *gin.Context) {
	var relayInfo *relaycommon.RelayInfo
	var taskErr *taskdto.TaskError
	// Registered first so that it runs last: the request plugins' report
	// hooks receive the submission once the client has the response.
	defer func() {
		requestplugin.Report(c, types.RelayFormatTask, relayInfo, nil, taskReportError(taskErr))
	}()
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		respondTaskSubmissionError(c, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if action := c.GetString("task_action"); action != "" {
		relayInfo.Action = action
	}

	if taskErr = relay.ResolveOriginTask(c, relayInfo); taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}
	if taskErr = relay.ApplyOriginTaskAffinity(c, relayInfo); taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}

	var outcome *taskSubmissionOutcome
	outcome, taskErr = executeTaskSubmission(c, relayInfo)
	if taskErr != nil {
		respondTaskSubmissionError(c, taskErr)
		return
	}
	presentTaskSubmission(c, outcome)
}

// taskReportError is the error a task submission's client received, as the
// request plugins' report record shows it; nil when it succeeded.
func taskReportError(taskErr *taskdto.TaskError) *types.NewAPIError {
	if taskErr == nil {
		return nil
	}
	err := taskErr.Error
	if err == nil {
		err = errors.New(taskErr.Message)
	}
	return types.NewErrorWithStatusCode(err, types.ErrorCode(taskErr.Code), taskErr.StatusCode)
}

// executeTaskSubmission owns the retry, billing, and persistence lifecycle.
// It deliberately performs no client response writes so JSON and protocol
// presenters share the same durable task barrier. Its cancellation semantics
// come from c.Request.Context: native task endpoints use the client context,
// while the Responses bridge supplies an independently bounded context.
func executeTaskSubmission(c *gin.Context, relayInfo *relaycommon.RelayInfo) (*taskSubmissionOutcome, *taskdto.TaskError) {
	return executeTaskSubmissionWith(c, relayInfo, relay.RelayTaskSubmit)
}

type taskSubmitAttempt func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *taskdto.TaskError)

func executeTaskSubmissionWith(
	c *gin.Context,
	relayInfo *relaycommon.RelayInfo,
	submit taskSubmitAttempt,
) (*taskSubmissionOutcome, *taskdto.TaskError) {
	policy := service.RequestPolicy(c)
	diagnostics := newTaskPluginSubmitDiagnostics(c)
	diagnostics.start(relayInfo)
	inputLog := common.TaskInputLog(c)
	var result *relay.TaskSubmitResult
	var taskErr *taskdto.TaskError
	isMiniMaxVideoV2 := c.Request.URL.Path == "/v2/video_generation"
	isIndexTTS2Speech := c.Request.URL.Path == "/v1/audio/speech" && relayInfo.OriginModelName == constant.AutoDLModelIndexTTS2
	isAutoDLDurableSubmission := common.GetContextKeyInt(c, constant.ContextKeyChannelType) == constant.ChannelTypeAutoDL &&
		isIndexTTS2Speech
	var checkpointTask *model.Task
	var replayedAutoDLTask *model.Task
	durable := false
	stage := "start"
	defer func() {
		if durable {
			return
		}
		if checkpointTask != nil {
			switch checkpointTask.Status {
			case model.TaskStatusReserving:
				if _, err := model.RefundTaskBillingReservation(checkpointTask.TaskID, "generation task submission did not start"); err != nil {
					common.SysError(fmt.Sprintf("refund AutoDL submission reservation: task_id=%s channel_id=%d error=%v", checkpointTask.TaskID, checkpointTask.ChannelId, err))
				}
			}
			return
		}
		// The client of a relayed event stream already holds the vendor's
		// work, so the submission is billed instead of refunded.
		if relayInfo.Billing != nil && !c.Writer.Written() {
			diagnostics.refund(stage)
			relayInfo.Billing.Refund(c)
		}
	}()
	stage = "before_attempt"
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_attempt", 0)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	// The request plugins' ingress runs once, on the client body, before the
	// submission is validated, priced or reserved; a changed body is decoded
	// again.
	stage = "request_plugins"
	var format types.RelayFormat = types.RelayFormatTask
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint); ok && (pinned.Protocol == string(types.RelayFormatOpenAIResponses) || pinned.Protocol == pluginruntime.ProtocolOpenAIImage) {
			format = types.RelayFormat(pinned.Protocol)
		}
	}
	ingressModel := relayInfo.OriginModelName
	if ingressModel == "" {
		ingressModel = common.GetContextKeyString(c, constant.ContextKeyOriginalModel)
	}
	changed, ingressSteps, ingressRecord, ingressErr := requestplugin.SubmitIngress(c, format, ingressModel)
	relayInfo.SetRequestPluginIngress(ingressSteps, ingressRecord)
	if ingressErr != nil {
		// The submission reached no channel and reserved nothing; its error
		// log shows what the plugins did.
		service.RecordRelayErrorLog(c, 0, ingressErr, relayInfo)
		taskErr = requestplugin.TaskError(ingressErr)
		diagnostics.failed(stage, "request_plugin", taskErr, false)
		return nil, taskErr
	}
	if changed {
		if taskErr = middleware.RefreshTaskPluginRequest(c); taskErr != nil {
			diagnostics.failed(stage, "request_decode", taskErr, false)
			return nil, taskErr
		}
	}

	var submissionCheckpoint *relay.TaskSubmissionCheckpoint
	if isAutoDLDurableSubmission {
		submissionCheckpoint = &relay.TaskSubmissionCheckpoint{}
		submissionCheckpoint.Prepare = func(platform constant.TaskPlatform, expectedQuota int) *taskdto.TaskError {
			task := model.InitTask(platform, relayInfo)
			task.SetInputLog(inputLog)
			task.Status = model.TaskStatusReserving
			task.Action = relayInfo.Action
			task.Quota = expectedQuota
			task.PrivateData.TokenId = relayInfo.TokenId
			task.PrivateData.TokenBillingEnabled = expectedQuota > 0 && !relayInfo.IsPlayground && relayInfo.TokenId > 0
			task.PrivateData.NodeName = common.NodeName
			task.PrivateData.BillingContext = buildTaskBillingContext(relayInfo)
			if clientRequestID := c.GetString(autoDLClientRequestIDContextKey); clientRequestID != "" {
				task.ClientRequestID = common.GetPointer(clientRequestID)
				task.PrivateData.ClientRequestHash = c.GetString(autoDLClientRequestHashContextKey)
			}
			reservation := &model.ImageBillingReservation{
				TaskID:        task.TaskID,
				RequestID:     relayInfo.RequestId,
				UserID:        relayInfo.UserId,
				TokenID:       relayInfo.TokenId,
				TokenRequired: task.PrivateData.TokenBillingEnabled,
				ExpectedQuota: expectedQuota,
			}
			webhook := taskWebhookFromContext(c, model.TaskWebhookStatusPrepared)
			if err := model.InsertPreparedTaskBillingReservation(task, webhook, reservation); err != nil {
				if task.ClientRequestID != nil {
					existing, exists, lookupErr := model.GetTaskByClientRequestID(platform, relayInfo.UserId, *task.ClientRequestID)
					if lookupErr != nil {
						return service.TaskErrorWrapperLocal(lookupErr, "idempotency_lookup_failed", http.StatusInternalServerError)
					}
					// A matching row with this same generated task ID can be our own
					// ambiguously committed insert. Verify it below and continue the
					// original submission; only a different task is a concurrent replay.
					if exists && existing.TaskID != task.TaskID {
						if existing.PrivateData.ClientRequestHash != task.PrivateData.ClientRequestHash {
							return service.TaskErrorWrapperLocal(
								errors.New("Idempotency-Key was already used with a different request"),
								"idempotency_conflict",
								http.StatusConflict,
							)
						}
						replayedAutoDLTask = existing
						return service.TaskErrorWrapperLocal(errors.New("replay accepted AutoDL task"), "idempotency_replay", http.StatusOK)
					}
				}
				durableTask, durableReservation, exists, lookupErr := model.GetPreparedTaskBillingReservation(task.TaskID, platform)
				matchesCommittedInsert := lookupErr == nil && exists &&
					durableTask.Status == model.TaskStatusReserving &&
					durableTask.UserId == task.UserId &&
					durableTask.ChannelId == task.ChannelId &&
					durableTask.Action == task.Action &&
					durableTask.Quota == expectedQuota &&
					((task.ClientRequestID == nil && durableTask.ClientRequestID == nil) ||
						(task.ClientRequestID != nil && durableTask.ClientRequestID != nil && *task.ClientRequestID == *durableTask.ClientRequestID)) &&
					durableTask.PrivateData.ClientRequestHash == task.PrivateData.ClientRequestHash &&
					durableReservation.Status == model.ImageBillingReservationPreparing &&
					durableReservation.RequestID == reservation.RequestID &&
					durableReservation.UserID == reservation.UserID &&
					durableReservation.TokenID == reservation.TokenID &&
					durableReservation.TokenRequired == reservation.TokenRequired &&
					durableReservation.ExpectedQuota == reservation.ExpectedQuota
				if !matchesCommittedInsert {
					return service.TaskErrorWrapperLocal(
						fmt.Errorf("persist AutoDL workflow billing reservation: %w", err),
						"persist_task_reservation_failed",
						http.StatusInternalServerError,
					)
				}
				task = durableTask
			}
			checkpointTask = task
			relayInfo.BillingReservationTaskID = task.TaskID
			return nil
		}
		submissionCheckpoint.Activate = func(preConsumedQuota int) *taskdto.TaskError {
			if checkpointTask == nil {
				return service.TaskErrorWrapperLocal(
					errors.New("AutoDL workflow billing reservation is unavailable"),
					"persist_task_checkpoint_failed",
					http.StatusInternalServerError,
				)
			}
			checkpointTask.Quota = preConsumedQuota
			activated, err := model.ActivatePreparedAutoDLTaskCheckpoint(checkpointTask)
			if err != nil {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("activate AutoDL workflow submission checkpoint: %w", err),
					"persist_task_checkpoint_failed",
					http.StatusInternalServerError,
				)
			}
			if !activated && checkpointTask.Status != model.TaskStatusCheckpointPending {
				return service.TaskErrorWrapperLocal(
					errors.New("AutoDL workflow submission checkpoint activation was not durable"),
					"persist_task_checkpoint_failed",
					http.StatusInternalServerError,
				)
			}
			return nil
		}
	}

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: common.NormalizeRelayPath(c.Request.URL.Path),
		Retry:       common.GetPointer(0),
	}

	channelAttempts := make(map[int]int)
	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		relayInfo.RetryIndex = retryParam.GetRetry()
		relayInfo.RuntimeHeadersOverride = nil
		relayInfo.UseRuntimeHeadersOverride = false

		stage = "select_channel"
		if requestErr := c.Request.Context().Err(); requestErr != nil {
			diagnostics.cancelled("before_attempt", retryParam.GetRetry()+1)
			taskErr = service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
			break
		}
		var channel *model.Channel
		channelLocked := false

		if lockedCh, ok := relayInfo.LockedChannel.(*model.Channel); ok && lockedCh != nil {
			channel = lockedCh
			channelLocked = true
			policy.BeginAttempt(channel, relayInfo.UsingGroup)
			if retryParam.GetRetry() > 0 {
				if setupErr := middleware.SetupContextForSelectedChannel(c, channel, relayInfo.OriginModelName); setupErr != nil {
					taskErr = service.TaskErrorWrapperLocal(setupErr.Err, "setup_locked_channel_failed", http.StatusInternalServerError)
					break
				}
			}
		} else {
			var channelErr *types.NewAPIError
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				taskErr = service.TaskErrorWrapperLocal(channelErr.Err, "get_channel_failed", channelErr.StatusCode)
				break
			}
		}
		diagnostics.attempt(retryParam.GetRetry()+1, channel, relayInfo.LockedChannel != nil)

		service.AppendUsedChannel(c, channel.Id)
		channelAttempts[channel.Id]++
		maxChannelAttempts := 1
		if channel.ChannelInfo.IsMultiKey && channel.ChannelInfo.MultiKeySize > 1 {
			maxChannelAttempts = channel.ChannelInfo.MultiKeySize
		}
		if channelAttempts[channel.Id] >= maxChannelAttempts {
			if retryParam.ExcludedChannelIDs == nil {
				retryParam.ExcludedChannelIDs = make(map[int]struct{})
			}
			retryParam.ExcludedChannelIDs[channel.Id] = struct{}{}
		}
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			stage = "read_body"
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusRequestEntityTooLarge)
			} else {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusBadRequest)
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		stage = "submit"
		attemptStart := relayInfo.BeginChannelAttempt()
		if submissionCheckpoint != nil {
			result, taskErr = relay.RelayTaskSubmitWithCheckpoint(c, relayInfo, submissionCheckpoint)
		} else {
			result, taskErr = submit(c, relayInfo)
		}
		service.RecordChannelHealthOutcome(channel.Id, relayInfo.OriginModelName, c.Request.URL.Path, relayInfo, attemptStart, taskRelayAPIError(taskErr), false)
		checkpointActive := checkpointTask != nil && checkpointTask.Status == model.TaskStatusCheckpointPending
		if !checkpointActive && replayedAutoDLTask == nil {
			if requestErr := c.Request.Context().Err(); requestErr != nil {
				diagnostics.cancelled("after_submit", retryParam.GetRetry()+1)
				taskErr = service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
				break
			}
		}
		if taskErr == nil {
			diagnostics.attemptSucceeded(retryParam.GetRetry()+1, result)
			break
		}

		taskAPIError := taskSubmissionAPIError(taskErr)
		relayInfo.LastError = taskAPIError
		decision := decideTaskRetry(c, taskErr, common.RetryTimes-retryParam.GetRetry())
		if channelLocked && !taskErr.LocalError && taskErr.StatusCode == http.StatusTooManyRequests {
			decision = service.PolicyDecision{Action: "stop", Reason: "pinned_channel", Source: "channel_constraint"}
		}
		service.RecordPolicyFailure(c, channel.Id, taskAPIError, decision)
		if !taskErr.LocalError {
			processChannelError(c,
				*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey,
					common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()),
				taskAPIError,
				relayInfo)
		} else if requestplugin.Stopped(taskErr) {
			// A request plugin stopped the attempt; its error log shows what
			// the plugins did.
			service.RecordRelayErrorLog(c, channel.Id, taskReportError(taskErr), relayInfo)
		}

		willRetry := decision.Action == "retry"
		diagnostics.attemptFailed(retryParam.GetRetry()+1, channel, taskErr, willRetry)
		if !willRetry {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := common.LogText("retry: %s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}

	if replayedAutoDLTask != nil {
		durable = true
		return &taskSubmissionOutcome{
			Task:           replayedAutoDLTask,
			RelayInfo:      relayInfo,
			ReplayedAutoDL: true,
		}, nil
	}

	if taskErr == nil && checkpointTask != nil {
		if result == nil {
			taskErr = service.TaskErrorWrapperLocal(errors.New("task submission returned no result"), "task_submit_failed", http.StatusInternalServerError)
			diagnostics.failed("submit", "missing_result", taskErr, false)
			return nil, taskErr
		}
		// AutoDL pricing is fully determined from the validated request before
		// submission. Keep the accepted task at the durable reservation amount
		// so making it pollable never races a post-submit wallet/subscription/
		// token adjustment. The adaptor currently has no submit-time pricing
		// adjustment; this guard also keeps future changes fail-safe.
		if result.Quota != relayInfo.FinalPreConsumedQuota {
			common.SysLog(fmt.Sprintf(
				"normalize AutoDL accepted task quota to reservation: task_id=%s calculated=%d reserved=%d",
				checkpointTask.TaskID,
				result.Quota,
				relayInfo.FinalPreConsumedQuota,
			))
			result.Quota = relayInfo.FinalPreConsumedQuota
			relayInfo.PriceData.Quota = result.Quota
		}
		completed, completeErr := checkpointTask.CompleteSubmissionCheckpoint(result.UpstreamTaskID, result.TaskData, result.Quota)
		if completeErr != nil || !completed {
			common.SysError(fmt.Sprintf(
				"complete accepted task checkpoint failed: public_task_id=%s upstream_task_id=%s channel_id=%d completed=%t error=%v",
				checkpointTask.TaskID,
				result.UpstreamTaskID,
				checkpointTask.ChannelId,
				completed,
				completeErr,
			))
			taskErr = service.TaskErrorWrapperLocal(
				errors.New("failed to persist accepted AutoDL workflow task"),
				"persist_task_failed",
				http.StatusInternalServerError,
			)
			return nil, taskErr
		}
		durable = true
		if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
			common.SysError(common.LogText("settle task billing error: %s", settleErr.Error()))
		}
		service.MarkRequestPolicySuccess(c, nil)
		service.LogTaskConsumption(c, relayInfo, checkpointTask)
		diagnostics.complete(checkpointTask, result.Quota)
		return &taskSubmissionOutcome{
			Result:            result,
			Task:              checkpointTask,
			RelayInfo:         relayInfo,
			IsIndexTTS2Speech: isIndexTTS2Speech,
		}, nil
	}

	submissionExplicitlyRejected := taskErr != nil && checkpointTask != nil &&
		checkpointTask.Status == model.TaskStatusCheckpointPending &&
		autoDLSubmissionWasExplicitlyRejected(taskErr)
	if submissionExplicitlyRejected {
		const rejectionReason = "Generation request was rejected"
		marked, markErr := checkpointTask.MarkSubmissionRejected(rejectionReason)
		if markErr == nil && marked {
			if refundErr := service.FailTaskWithRefund(context.WithoutCancel(c.Request.Context()), checkpointTask, rejectionReason); refundErr != nil {
				// The refund helper mutates its in-memory target before the
				// transaction. The durable marker leaves the sweep responsible for
				// retrying the refund, so restore the durable source state locally.
				checkpointTask.Status = model.TaskStatusCheckpointPending
				common.SysError(fmt.Sprintf("deferred rejected AutoDL submission refund: task_id=%s channel_id=%d error=%v", checkpointTask.TaskID, checkpointTask.ChannelId, refundErr))
			}
		} else {
			// If recording the marker failed, the atomic failure/refund transition
			// can still make the rejection durable. A final marker retry covers a
			// transient or ambiguously committed database write.
			checkpointTask.Status = model.TaskStatusCheckpointPending
			refundErr := service.FailTaskWithRefund(context.WithoutCancel(c.Request.Context()), checkpointTask, rejectionReason)
			if refundErr != nil {
				checkpointTask.Status = model.TaskStatusCheckpointPending
				retryMarked, retryMarkErr := checkpointTask.MarkSubmissionRejected(rejectionReason)
				if retryMarkErr != nil || !retryMarked {
					common.SysError(fmt.Sprintf("refund and mark rejected AutoDL submission failed: task_id=%s channel_id=%d refund_error=%v marked=%t mark_error=%v retry_marked=%t retry_mark_error=%v", checkpointTask.TaskID, checkpointTask.ChannelId, refundErr, marked, markErr, retryMarked, retryMarkErr))
					taskErr = service.TaskErrorWrapperLocal(
						errors.New("failed to persist rejected AutoDL workflow submission refund"),
						"persist_refund_marker_failed",
						http.StatusInternalServerError,
					)
				} else {
					common.SysError(fmt.Sprintf("deferred rejected AutoDL submission refund after marker retry: task_id=%s channel_id=%d refund_error=%v initial_marked=%t initial_mark_error=%v", checkpointTask.TaskID, checkpointTask.ChannelId, refundErr, marked, markErr))
				}
			}
		}
	}

	if taskErr != nil && checkpointTask != nil && checkpointTask.Status == model.TaskStatusCheckpointPending &&
		!submissionExplicitlyRejected {
		logger.LogWarn(c, fmt.Sprintf(
			"AutoDL submission outcome is ambiguous; returning durable task handle without refund: task_id=%s channel_id=%d error_code=%s",
			checkpointTask.TaskID,
			checkpointTask.ChannelId,
			taskErr.Code,
		))
		service.LogTaskConsumption(c, relayInfo, checkpointTask)
		if armErr := model.ArmPreparedTaskWebhook(checkpointTask.TaskID); armErr != nil {
			common.SysError(fmt.Sprintf(
				"arm ambiguous AutoDL task callback failed: task_id=%s channel_id=%d error=%v",
				checkpointTask.TaskID,
				checkpointTask.ChannelId,
				armErr,
			))
			taskErr = service.TaskErrorWrapperLocal(
				errors.New("failed to persist AutoDL callback acceptance"),
				"persist_callback_acceptance_failed",
				http.StatusInternalServerError,
			)
		} else {
			durable = true
			return &taskSubmissionOutcome{
				Task:               checkpointTask,
				RelayInfo:          relayInfo,
				PendingAutoDLAudio: true,
			}, nil
		}
	}
	if taskErr != nil {
		diagnostics.failed(stage, "task_error", taskErr, false)
		return nil, taskErr
	}
	if result == nil {
		taskErr = service.TaskErrorWrapperLocal(errors.New("task submission returned no result"), "task_submit_failed", http.StatusInternalServerError)
		diagnostics.failed("submit", "missing_result", taskErr, false)
		return nil, taskErr
	}
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_reserve", retryParam.GetRetry()+1)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	// Reserve any submit-time upward billing adjustment before persistence.
	// This keeps insertion failures fully refundable while ensuring settlement
	// after the barrier normally has a zero positive delta. A relayed event
	// stream is billed even when this reserve fails: settlement then charges
	// past the available quota, as it does for any usage above its reservation.
	if relayInfo.Billing != nil {
		stage = "reserve"
		diagnostics.reserve("reserve_start", result.Quota)
		if reserveErr := relayInfo.Billing.Reserve(result.Quota); reserveErr != nil {
			common.SysError(common.LogText("reserve adjusted task billing error: %s", reserveErr.Error()))
			if !c.Writer.Written() {
				taskErr = service.TaskErrorWrapperLocal(errors.New("insufficient quota for adjusted task cost"), string(types.ErrorCodeInsufficientUserQuota), http.StatusForbidden)
				diagnostics.failed("reserve", "insufficient_quota", taskErr, false)
				return nil, taskErr
			}
		} else {
			diagnostics.reserve("reserve_complete", result.Quota)
		}
	}
	if requestErr := c.Request.Context().Err(); requestErr != nil {
		diagnostics.cancelled("before_insert", retryParam.GetRetry()+1)
		return nil, service.TaskErrorWrapperLocal(requestErr, "request_cancelled", http.StatusRequestTimeout)
	}

	stage = "insert"
	task := model.InitTask(result.Platform, relayInfo)
	task.SetInputLog(inputLog)
	task.PrivateData.Execution = service.TaskExecutionSnapshotFromContext(c)
	task.PrivateData.UpstreamTaskID = result.UpstreamTaskID
	task.PrivateData.BillingSource = relayInfo.BillingSource
	task.PrivateData.SubscriptionId = relayInfo.SubscriptionId
	task.PrivateData.TokenId = relayInfo.TokenId
	task.PrivateData.NodeName = common.NodeName
	task.PrivateData.BillingContext = buildTaskBillingContext(relayInfo)
	task.Quota = result.Quota
	task.Data = result.TaskData
	if len(result.PluginState) > 0 {
		task.PrivateData.PluginState = result.PluginState
	}
	// A request plugin instance that may report the task gets it once, at
	// its final state.
	task.PrivateData.RequestPlugins = requestplugin.TaskReport(c, relayInfo)
	task.Action = relayInfo.Action
	if immediate := result.Immediate; immediate != nil {
		task.Status = model.TaskStatus(immediate.Status)
		task.Progress = immediate.Progress
		if immediate.Status == model.TaskStatusSuccess || immediate.Status == model.TaskStatusFailure {
			task.FinishTime = time.Now().Unix()
		}
		if immediate.Status == model.TaskStatusFailure {
			task.FailReason = immediate.Reason
		}
		if immediate.Url != "" {
			task.PrivateData.ResultURL = immediate.Url
		} else if immediate.Status == model.TaskStatusSuccess {
			task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
		}
	}
	// The presenter reads the in-memory snapshot. Asynchronous tasks also
	// need it in storage for polling and retrieval.
	var insertOmits []string
	immediateTerminal := result.Immediate != nil && (result.Immediate.Status == model.TaskStatusSuccess || result.Immediate.Status == model.TaskStatusFailure)
	if pluginruntime.DiscardsImmediateResult(c) {
		if immediateTerminal {
			task.PrivateData.ResultDiscarded = true
			insertOmits = append(insertOmits, "data")
		} else if pinned, ok := common.GetContextKeyType[pluginruntime.PinnedRoute](c, pluginruntime.ContextKeyPinnedRoute); ok {
			logger.LogWarn(c, common.LogText("task plugin route %s %s declares retainResult: false but returned an asynchronous result; retaining task %s", pinned.Route.Method, pinned.Route.Path, task.TaskID))
		}
	}
	diagnostics.insertStart(task)
	webhook := taskWebhookFromContext(c, model.TaskWebhookStatusPending)
	var insertErr error
	if webhook != nil && len(insertOmits) == 0 {
		insertErr = model.InsertTaskWithWebhook(task, webhook)
	} else {
		insertErr = task.InsertWithContext(c.Request.Context(), insertOmits...)
	}
	if insertErr != nil {
		common.SysError(common.LogText("insert task error: %s", insertErr.Error()))
		taskErr = service.TaskErrorWrapperLocal(errors.New("failed to persist task"), "task_insert_failed", http.StatusInternalServerError)
		diagnostics.failed("insert", "database_error", taskErr, false)
		// The client of a relayed event stream already holds the vendor's
		// work, so it is settled and logged without a task row.
		if c.Writer.Written() {
			if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
				common.SysError(common.LogText("settle task billing error: %s", settleErr.Error()))
				return nil, taskErr
			}
			service.LogTaskConsumption(c, relayInfo, task)
		}
		return nil, taskErr
	}
	durable = true
	requestplugin.TaskCreated(c)
	if immediateTerminal {
		// Reported once settled, whatever the settlement did.
		defer requestplugin.ReportTask(task)
	}
	stage = "settle"
	diagnostics.durable(task)
	diagnostics.settleStart(task, result.Quota)

	if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
		common.SysError(common.LogText("settle task billing error: %s", settleErr.Error()))
		taskErr = service.TaskErrorWrapperLocal(errors.New("failed to settle task billing"), "task_billing_settlement_failed", http.StatusInternalServerError)
		diagnostics.failed("settle", "billing_error", taskErr, true)
		return nil, taskErr
	}
	perfmetrics.RecordImmediateTaskResult(relayInfo, result.Immediate)
	if task.Status != model.TaskStatusFailure {
		service.MarkRequestPolicySuccess(c, nil)
	} else {
		policy.AddEvent(service.PolicyEvent{Decision: service.PolicyDecision{Action: "stop", Reason: "task_failed", Source: "upstream"}})
	}
	service.LogTaskConsumption(c, relayInfo, task)
	diagnostics.complete(task, result.Quota)

	return &taskSubmissionOutcome{
		Result:           result,
		Task:             task,
		RelayInfo:        relayInfo,
		IsMiniMaxVideoV2: isMiniMaxVideoV2,
	}, nil
}

func presentTaskSubmission(c *gin.Context, outcome *taskSubmissionOutcome) {
	diagnostics := newTaskPluginSubmitDiagnostics(c)
	if outcome.ReplayedAutoDL {
		c.Header("Idempotency-Replayed", "true")
		writeAutoDLAudioSpeechTask(c, outcome.Task)
		return
	}
	if outcome.PendingAutoDLAudio {
		c.Header("Retry-After", "2")
		writeAutoDLAudioPending(c, outcome.Task)
		return
	}
	if outcome.IsIndexTTS2Speech {
		writeAutoDLAudioSpeechTask(c, outcome.Task)
		return
	}
	if outcome.IsMiniMaxVideoV2 {
		c.JSON(http.StatusOK, taskdto.MiniMaxVideoGenerationV2CreateResponse{TaskID: outcome.Task.TaskID})
		return
	}
	// A native route that relayed the vendor's event stream has answered.
	if c.Writer.Written() {
		diagnostics.present(outcome.Task, "native_stream")
		return
	}
	otherRatios := outcome.RelayInfo.PriceData.OtherRatios()
	if otherRatios == nil {
		otherRatios = map[string]float64{}
	}
	if ratiosJSON, err := common.Marshal(otherRatios); err == nil {
		c.Header("X-New-Api-Other-Ratios", string(ratiosJSON))
	}
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedRoute); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedRoute); ok && pinned.Plugin != nil && pinned.Route.Render != "" {
			view, err := service.BuildTaskPluginView(outcome.Task)
			requestValue, _ := c.Get(pluginruntime.ContextKeyRouteRequest)
			requestContext, _ := requestValue.(pluginruntime.RouteRequestContext)
			if err == nil {
				viewValue, valueErr := taskPluginProtocolJSONValue(view)
				if valueErr == nil {
					if body, callErr := pinned.Plugin.Engine.CallPath(c.Request.Context(), "native", []string{pinned.Route.Render}, requestContext.JSValue(), viewValue); callErr == nil {
						if replyErr := middleware.WriteNativeReply(c, http.StatusOK, body); replyErr == nil {
							diagnostics.present(outcome.Task, "native_presenter")
							return
						} else {
							logger.LogError(c, common.LogText("task plugin native submit presenter failed: %s", replyErr.Error()))
						}
					} else {
						logger.LogError(c, common.LogText("task plugin native submit presenter failed: %s", callErr.Error()))
					}
				} else {
					logger.LogError(c, common.LogText("encode task plugin native submit view failed: %s", valueErr.Error()))
				}
			} else {
				logger.LogError(c, common.LogText("build task plugin native submit view failed: %s", err.Error()))
			}
		}
	}
	if pinnedValue, exists := c.Get(pluginruntime.ContextKeyPinnedEndpoint); exists {
		if pinned, ok := pinnedValue.(pluginruntime.PinnedEndpoint); ok && pinned.Protocol == "openai_video" && pinned.Operation.Name == "create" {
			diagnostics.present(outcome.Task, "openai_video_create")
			c.JSON(http.StatusOK, outcome.Task.ToOpenAIVideo())
			return
		}
	}
	if outcome.Result != nil && outcome.Result.ClientResponse != nil {
		statusCode := http.StatusOK
		if c.Request != nil && c.Request.URL != nil {
			switch c.Request.URL.Path {
			case "/v1/videos/generations":
				if body, ok := outcome.Result.ClientResponse.(gin.H); ok {
					if _, hasRequestID := body["request_id"]; hasRequestID && len(body) == 1 {
						statusCode = http.StatusAccepted
					}
				}
			case "/v1/depth/jobs", "/v1/media/jobs":
				statusCode = http.StatusAccepted
			}
		}
		diagnostics.present(outcome.Task, "adaptor_client_response")
		c.JSON(statusCode, outcome.Result.ClientResponse)
		return
	}
	createdAt := outcome.Task.CreatedAt
	if createdAt == 0 {
		createdAt = outcome.Task.SubmitTime
	}
	diagnostics.present(outcome.Task, "host_fallback")
	c.JSON(http.StatusOK, map[string]any{
		"id":         outcome.Task.TaskID,
		"task_id":    outcome.Task.TaskID,
		"status":     "queued",
		"model":      outcome.RelayInfo.OriginModelName,
		"created_at": createdAt,
	})
}

func respondTaskSubmissionError(c *gin.Context, taskErr *taskdto.TaskError) {
	service.RecordRequestPolicyTermination(c, taskSubmissionAPIError(taskErr))
	newTaskPluginSubmitDiagnostics(c).presentError(taskErr)
	// The client of a relayed event stream already has the vendor's events,
	// including any error event; nothing can follow them.
	if c.Writer.Written() {
		return
	}
	if middleware.RespondTaskPluginError(c, taskErr) {
		return
	}
	respondTaskError(c, taskErr)
}

func autoDLSubmissionWasExplicitlyRejected(taskErr *taskdto.TaskError) bool {
	if taskErr == nil || taskErr.LocalError {
		return false
	}
	switch taskErr.Code {
	case "generation_submission_rejected":
		return true
	case "fail_to_fetch_task":
		// AutoDL does not publish a blanket guarantee for custom 4xx statuses.
		// Refund only standard responses that unambiguously reject the request
		// itself. Timeouts, throttling, conflicts, and custom proxy statuses such
		// as 499 remain ambiguous because the provider may have created a task.
		switch taskErr.StatusCode {
		case http.StatusBadRequest,
			http.StatusUnauthorized,
			http.StatusPaymentRequired,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusMethodNotAllowed,
			http.StatusRequestEntityTooLarge,
			http.StatusUnsupportedMediaType,
			http.StatusUnprocessableEntity:
			return true
		}
		return false
	default:
		return false
	}
}

// respondTaskError 统一输出 Task 错误响应（含 429 限流提示改写）
func respondTaskError(c *gin.Context, taskErr *taskdto.TaskError) {
	public := *taskErr
	public.Message = common.PublicErrorText(taskErr.Message)
	if taskErr.StatusCode == http.StatusTooManyRequests {
		public.Message = i18n.T(c, i18n.MsgRelayGroupUpstreamSaturated)
	}
	if c.Request.URL.Path == "/v1/audio/speech" && common.GetContextKeyInt(c, constant.ContextKeyChannelType) == constant.ChannelTypeAutoDL {
		statusCode := taskErr.StatusCode
		if taskErr.Code == string(types.ErrorCodeInsufficientUserQuota) {
			statusCode = http.StatusPaymentRequired
		}
		message := taskErr.Message
		errorType := "invalid_request_error"
		if statusCode >= http.StatusInternalServerError {
			errorType = "server_error"
			logger.LogError(c, fmt.Sprintf(
				"AutoDL audio internal error: status=%d code=%s detail=%s",
				statusCode,
				taskErr.Code,
				common.MaskSensitiveInfo(taskErr.Message),
			))
			message = http.StatusText(statusCode)
			if message == "" {
				message = "Internal server error"
			}
		}
		writeAutoDLAudioError(c, statusCode, errorType, taskErr.Code, message)
		return
	}
	if c.Request.URL.Path == "/v2/video_generation" || strings.HasPrefix(c.Request.URL.Path, "/v2/query/video_generation/") {
		statusCode := taskErr.StatusCode
		if taskErr.Code == string(types.ErrorCodeInsufficientUserQuota) {
			statusCode = http.StatusPaymentRequired
		}
		message := taskErr.Message
		if strings.Contains(strings.ToLower(message), "autodl") {
			message = "Video generation request failed"
		}
		if statusCode == http.StatusTooManyRequests {
			message = "Video generation service is busy; please try again later"
		}
		if statusCode >= http.StatusInternalServerError {
			logger.LogError(c, fmt.Sprintf(
				"MiniMax V2 internal error: status=%d code=%s detail=%s",
				statusCode,
				taskErr.Code,
				common.MaskSensitiveInfo(taskErr.Message),
			))
			message = http.StatusText(statusCode)
			if message == "" {
				message = "Internal server error"
			}
		}
		c.JSON(statusCode, taskdto.NewMiniMaxAPIErrorResponse(
			statusCode,
			message,
			c.GetString(common.RequestIdKey),
		))
		return
	}
	c.JSON(public.StatusCode, &public)
}

func shouldRetryTaskRelay(c *gin.Context, channelLocked bool, taskErr *taskdto.TaskError, retryTimes int) bool {
	if taskErr == nil {
		return false
	}
	// AutoDL does not expose an idempotency key for workflow submissions. Once a
	// POST outcome is uncertain, retrying can create a second paid generation.
	isAutoDLWorkflow := common.GetContextKeyInt(c, constant.ContextKeyChannelType) == constant.ChannelTypeAutoDL &&
		(c.Request.URL.Path == "/v2/video_generation" || c.Request.URL.Path == "/v1/audio/speech")
	if isAutoDLWorkflow && taskErr.Code != "dispatch_preflight_failed" {
		return false
	}
	if retryTimes <= 0 {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	if channelLocked && !taskErr.LocalError && taskErr.StatusCode == http.StatusTooManyRequests {
		return false
	}
	if !taskErr.LocalError && taskErr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) && taskErr.StatusCode/100 != 5 {
		return false
	}
	if taskErr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if taskErr.StatusCode == 307 {
		return true
	}
	if taskErr.StatusCode/100 == 5 {
		// 超时不重试
		if operation_setting.IsAlwaysSkipRetryStatusCode(taskErr.StatusCode) {
			return false
		}
		return true
	}
	if taskErr.StatusCode == http.StatusBadRequest {
		return false
	}
	if taskErr.StatusCode == 408 {
		// azure处理超时不重试
		return false
	}
	return true
}

// taskSubmissionAPIError 将任务提交错误适配为共享 Relay 错误类型。
// 若底层已携带 NewAPIError，直接保留其错误码、来源与重试/日志标记；
// 其余本机拒绝保留为 ErrorTypeNewAPIError，避免被误归因为上游响应；
// 传输层失败保留 ErrorCodeDoRequestFailed，其余上游失败走 ErrorCodeBadResponseStatusCode。
func taskSubmissionAPIError(taskErr *taskdto.TaskError) *types.NewAPIError {
	if taskErr == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*types.NewAPIError](taskErr.Error); ok && apiErr != nil {
		return apiErr
	}
	err := taskErr.Error
	if err == nil {
		err = errors.New(taskErr.Message)
	}
	if taskErr.LocalError {
		code := types.ErrorCode(taskErr.Code)
		if code == "" {
			code = types.ErrorCodeInvalidRequest
		}
		return types.NewErrorWithStatusCode(err, code, taskErr.StatusCode)
	}
	if taskErr.Code == string(types.ErrorCodeDoRequestFailed) {
		return types.NewErrorWithStatusCode(err, types.ErrorCodeDoRequestFailed, taskErr.StatusCode)
	}
	apiErr := types.NewOpenAIError(err, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode)
	apiErr.UpstreamStatusCode = taskErr.StatusCode
	return apiErr
}

// decideTaskRetry is the single retry decision for task submissions. The
// reason is recorded in the request policy decision events of the log details.
func decideTaskRetry(c *gin.Context, taskErr *taskdto.TaskError, retryTimes int) service.PolicyDecision {
	stop := service.PolicyDecision{Action: "stop", Source: "system"}
	retry := service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"}
	skipRetry := false
	if taskErr != nil {
		if apiErr, ok := errors.AsType[*types.NewAPIError](taskErr.Error); ok && !types.IsChannelError(apiErr) && types.IsSkipRetryError(apiErr) {
			skipRetry = true
		}
	}
	isAutoDLWorkflow := common.GetContextKeyInt(c, constant.ContextKeyChannelType) == constant.ChannelTypeAutoDL &&
		(c.Request.URL.Path == "/v2/video_generation" || c.Request.URL.Path == "/v1/audio/speech")
	switch {
	case taskErr == nil:
		stop.Reason = "request_completed"
	case isAutoDLWorkflow && taskErr.Code != "dispatch_preflight_failed":
		stop.Reason = "non_retryable_error"
	case taskErr.NoRetry:
		stop.Reason = "task_accepted"
	case requestplugin.Stopped(taskErr):
		stop.Reason, stop.Source = "local_rejection", "plugin"
	case skipRetry:
		if taskErr.LocalError {
			stop.Reason = "local_rejection"
		} else {
			stop.Reason = "non_retryable_error"
		}
	case service.ShouldSkipRetryAfterChannelAffinityFailure(c):
		stop.Reason, stop.Source = "strict_session", "session_rule"
		if source := service.RequestPolicy(c).SessionModeSource; source != "" {
			stop.Source = source
		}
	case retryTimes <= 0:
		stop.Reason, stop.Source = "attempt_budget_exhausted", "global"
	case service.GetChannelConstraints(c).SuppressesRetry():
		stop.Reason, stop.Source = "pinned_channel", "channel_constraint"
	case taskErr.StatusCode == http.StatusTooManyRequests, taskErr.StatusCode == 307:
		return retry
	case taskErr.StatusCode/100 == 5:
		// 超时不重试
		if operation_setting.IsAlwaysSkipRetryStatusCode(taskErr.StatusCode) {
			stop.Reason = "system_retry_exclusion"
			break
		}
		return retry
	case taskErr.StatusCode == http.StatusBadRequest, taskErr.StatusCode == 408:
		// azure处理超时不重试
		stop.Reason = "status_not_retryable"
	case taskErr.LocalError:
		stop.Reason = "local_rejection"
	case taskErr.StatusCode/100 == 2:
		stop.Reason = "system_retry_exclusion"
	default:
		return retry
	}
	return stop
}
