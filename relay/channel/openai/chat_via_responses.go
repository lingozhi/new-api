package openai

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func OaiResponsesToChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	responsesResp, apiErr := decodeResponsesResponse(info, resp.StatusCode, body)
	if responsesResp.FailureType() == dto.ResponsesEventCancelled {
		return nil, cancelledResponsesError()
	}
	if apiErr != nil {
		return nil, apiErr
	}
	normalizeResponsesToolArguments(responsesResp, lunaReadToolArgumentsTransform(info))
	noChargeEmptyFailure := info.HasChannelMeta() && info.ChannelSetting.NoChargeEmptyFailure
	if !noChargeEmptyFailure && !responsesBridgeResponseHasVisibleOutput(responsesResp) && !(responsesResp.StatusString() == "incomplete" && responsesBridgeResponseHasReasoningOutput(responsesResp)) {
		return nil, types.NewOpenAIError(
			fmt.Errorf("responses completed without output text or a tool call"),
			types.ErrorCodeEmptyResponse,
			http.StatusBadGateway,
		)
	}
	responseValue, usage, err := convertResponsesResponseForClient(c, info, responsesResp)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	responseBody, err := common.Marshal(responseValue)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)
	return usage, nil
}

func OaiResponsesToChatBufferedStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	defer service.CloseResponseBodyGracefully(resp)

	info.StreamStatus = relaycommon.NewStreamStatus()
	info.StreamStatus.RequireTerminal()
	accumulator := relayconvert.NewResponsesBufferedAccumulator()
	// Only Chat can return a custom invocation and its result as custom.
	accumulator.SkipCustomToolRecovery = info.RelayFormat != types.RelayFormatOpenAI
	billing := service.NewBufferedResponsesUsageAccumulator(info)
	defer billing.Finish()
	usageAccumulator := newResponsesStreamCtx()
	var finalResponse *dto.OpenAIResponsesResponse
	seenTerminal := false

	scanner := helper.NewStreamScanner(resp.Body)
	scanner.Split(bufio.ScanLines)
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 6 || line[:5] != "data:" {
			continue
		}
		data := line[5:]
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			if data == "[DONE]" {
				break
			}
			continue
		}

		streamResp, err := billing.Decode(data)
		if err != nil {
			logger.LogError(c, common.LogText("failed to unmarshal buffered responses stream event: %s", err.Error()))
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		usageAccumulator.captureResponseMetadata(*streamResp)
		if streamResp.IsFailure() {
			return nil, responsesStreamAPIError(streamResp)
		}
		accumulator.ProcessEvent(streamResp)
		switch streamResp.Type {
		case "response.completed", "response.done", "response.incomplete":
			seenTerminal = true
			finalResponse = streamResp.Response
			if finalResponse == nil && (usageAccumulator.usage != nil || len(accumulator.BuildOutput()) > 0) {
				finalResponse = &dto.OpenAIResponsesResponse{
					ID:        usageAccumulator.responseID,
					Model:     usageAccumulator.model,
					CreatedAt: dto.IntValue(usageAccumulator.createdAt),
					Status:    []byte(`"completed"`),
				}
			}
			if streamResp.Type == "response.incomplete" {
				if finalResponse == nil {
					finalResponse = &dto.OpenAIResponsesResponse{}
				}
				finalResponse.MarkIncomplete()
			}
		}
		if seenTerminal {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	noChargeEmptyFailure := info.HasChannelMeta() && info.ChannelSetting.NoChargeEmptyFailure
	if !seenTerminal {
		if !noChargeEmptyFailure {
			return nil, types.NewOpenAIError(
				fmt.Errorf("responses stream ended without a terminal event"),
				types.ErrorCodeBadResponse,
				http.StatusBadGateway,
			)
		}
		if finalResponse == nil {
			finalResponse = &dto.OpenAIResponsesResponse{
				ID:        helper.GetResponseID(c),
				CreatedAt: dto.IntValue(time.Now().Unix()),
				Model:     info.UpstreamModelName,
				Status:    []byte(`"completed"`),
			}
		}
	}
	if finalResponse == nil {
		return nil, types.NewOpenAIError(
			fmt.Errorf("responses terminal event omitted its response payload"),
			types.ErrorCodeBadResponse,
			http.StatusBadGateway,
		)
	}
	info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	accumulator.SupplementResponseOutput(finalResponse)
	normalizeResponsesToolArguments(finalResponse, lunaReadToolArgumentsTransform(info))
	if !noChargeEmptyFailure && !responsesBridgeResponseHasVisibleOutput(finalResponse) && !(finalResponse.StatusString() == "incomplete" && responsesBridgeResponseHasReasoningOutput(finalResponse)) {
		return nil, types.NewOpenAIError(
			fmt.Errorf("responses completed without output text or a tool call"),
			types.ErrorCodeEmptyResponse,
			http.StatusBadGateway,
		)
	}
	if finalResponse.Usage == nil && usageAccumulator.usage != nil {
		finalResponse.Usage = usageAccumulator.usage
	}
	observed := billing.FinishBuffered(finalResponse)
	terminal := finalResponse.Usage
	if observed.CompletionTokens > 0 && (terminal == nil || terminal.OutputTokens == 0 && terminal.CompletionTokens == 0) {
		// The accumulator has already applied the terminal snapshot, including
		// explicit cache resets. Keep its details and project the final counters
		// into the Responses fields even when they were estimated locally.
		terminal = dto.MergeUsageNonZero(terminal, observed)
		terminal.InputTokens = observed.PromptTokens
		terminal.OutputTokens = observed.CompletionTokens
		finalResponse.Usage = terminal
		if billing.OutputEstimated {
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
	}

	responseValue, usage, err := convertResponsesResponseForClient(c, info, finalResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	responseBody, err := common.Marshal(responseValue)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)
	return usage, nil
}

// A cancelled generation must not be restarted on another channel.
func cancelledResponsesError() *types.NewAPIError {
	return types.NewOpenAIError(fmt.Errorf("upstream response cancelled"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

func responsesStreamAPIError(event *dto.ResponsesStreamResponse) *types.NewAPIError {
	kind := event.FailureType()
	if kind == dto.ResponsesEventCancelled {
		return cancelledResponsesError()
	}
	detail := types.OpenAIError{Code: event.Code, Message: event.Message, Param: event.Param}
	if event.Response != nil {
		if nested := event.Response.GetOpenAIError(); nested != nil && (nested.Type != "" || nested.Message != "") {
			// Keep the existing policy for recognized legacy failure payloads.
			if nested.Type != "" && kind != "error" {
				return types.WithOpenAIError(*nested, http.StatusInternalServerError)
			}
			detail = *nested
		}
	}
	// New provider diagnostics are for the client. Never use their arbitrary
	// code or text as evidence for a fee, channel disable or retry exclusion.
	failure := fmt.Errorf("responses stream error: %s", kind)
	if detail.Code == nil || detail.Code == "" {
		detail.Code = string(types.ErrorCodeBadResponse)
	}
	if detail.Message == "" {
		detail.Message = failure.Error()
	}
	return types.NewOpenAIError(failure, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithClientDetail(detail))
}

func convertResponsesResponseForClient(c *gin.Context, info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse) (any, *dto.Usage, error) {
	if responseID := helper.GetResponseID(c); responseID != "" {
		response.ID = responseID
	}

	usage := relayconvert.UsageFromResponsesUsage(response.Usage)
	if usage == nil || usage.TotalTokens == 0 {
		text := service.ExtractOutputTextFromResponses(response)
		usage = service.ResponseText2Usage(c, text, info.UpstreamModelName, info.GetEstimatePromptTokens())
		response.Usage = relayconvert.UsageFromChatUsage(usage)
	}

	result, err := service.ConvertResponse(c, info, info.RelayFormat, response)
	if err != nil {
		return nil, nil, err
	}
	if result.Usage != nil && result.Usage.TotalTokens != 0 {
		usage = result.Usage
	}
	return result.Value, usage, nil
}

func OaiResponsesToChatStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	responseId := helper.GetResponseID(c)
	createAt := time.Now().Unix()
	toolArgsTransform := lunaReadToolArgumentsTransform(info)
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatOpenAIResponses, info.RelayFormat, relayconvert.ResponseStreamOptions{
		ID:                     responseId,
		Model:                  info.UpstreamModelName,
		Created:                createAt,
		IncludeUsage:           info.RelayFormat == types.RelayFormatClaude,
		ToolArgumentsTransform: toolArgsTransform,
	})
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	type bufferedToolArgs struct {
		name      string
		outputIdx *int
		itemID    string
		buf       strings.Builder
		flushed   bool
	}
	var (
		bufferedToolsByIdx    map[int]*bufferedToolArgs
		bufferedToolsByItemID map[string]*bufferedToolArgs
		bufferedTools         []*bufferedToolArgs
	)
	if info.RelayFormat == types.RelayFormatClaude && toolArgsTransform != nil {
		bufferedToolsByIdx = make(map[int]*bufferedToolArgs)
		bufferedToolsByItemID = make(map[string]*bufferedToolArgs)
	}
	findBufferedTool := func(ev *dto.ResponsesStreamResponse) *bufferedToolArgs {
		if len(bufferedTools) == 0 || ev == nil {
			return nil
		}
		if ev.OutputIndex != nil {
			if tool := bufferedToolsByIdx[*ev.OutputIndex]; tool != nil {
				return tool
			}
		}
		itemID := strings.TrimSpace(ev.ItemID)
		if itemID == "" && ev.Item != nil {
			itemID = strings.TrimSpace(ev.Item.ID)
		}
		if itemID != "" {
			return bufferedToolsByItemID[itemID]
		}
		return nil
	}
	streamErr := (*types.NewAPIError)(nil)
	seenTerminal := false
	seenVisibleOutput := false
	usageAccumulator := newResponsesStreamCtx()
	// upstreamFailed records an error / response.failed / response.error event and
	// failedUsage the usage it reported, if any.
	upstreamFailed := false
	var failedUsage *dto.Usage
	sentClientOutput := false
	billing := service.NewResponsesUsageAccumulator(info)
	defer billing.Finish()

	if info.RelayFormat == types.RelayFormatClaude && info.ClaudeConvertInfo == nil {
		info.ClaudeConvertInfo = &relaycommon.ClaudeConvertInfo{LastMessagesType: relaycommon.LastMessageTypeNone}
	}

	// writeFailed stops the stream after a failed client write. When the client
	// went away the upstream already produced output, so the request settles
	// normally instead of failing; any other write error stays a server error.
	writeFailed := func(err error) bool {
		if c.Request.Context().Err() != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
			return false
		}
		streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
		return false
	}

	sendStreamResult := func(result relayconvert.ResponseResult) bool {
		var writeErr error
		switch value := result.Value.(type) {
		case dto.ChatCompletionsStreamResponse:
			if len(value.Choices) == 0 && value.Usage == nil {
				return true
			}
			writeErr = helper.ObjectData(c, &value)
		case *dto.ChatCompletionsStreamResponse:
			if value == nil || (len(value.Choices) == 0 && value.Usage == nil) {
				return true
			}
			writeErr = helper.ObjectData(c, value)
		case dto.ClaudeResponse:
			writeErr = helper.ClaudeData(c, value)
		case *dto.ClaudeResponse:
			if value == nil {
				return true
			}
			writeErr = helper.ClaudeData(c, *value)
		case dto.GeminiChatResponse:
			writeErr = helper.ObjectData(c, &value)
		case *dto.GeminiChatResponse:
			if value == nil {
				return true
			}
			writeErr = helper.ObjectData(c, value)
		default:
			streamErr = types.NewOpenAIError(fmt.Errorf("unsupported converted stream response type %T", result.Value), types.ErrorCodeBadResponse, http.StatusInternalServerError)
			return false
		}
		if writeErr != nil {
			return writeFailed(writeErr)
		}
		sentClientOutput = true
		return true
	}

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		if streamErr != nil {
			stopStream(sr, streamErr)
			return
		}

		streamResp, err := billing.Decode(data)
		if err != nil {
			logger.LogError(c, common.LogText("failed to unmarshal responses stream event: %s", err.Error()))
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			stopStream(sr, streamErr)
			return
		}
		usageAccumulator.captureResponseMetadata(*streamResp)
		if usageAccumulator.usage != nil {
			state.SetUsage(relayconvert.UsageFromResponsesUsage(usageAccumulator.usage))
		}

		if streamResp.IsFailure() {
			upstreamFailed = true
			if streamResp.Response != nil {
				failedUsage = streamResp.Response.Usage
			}
			streamErr = responsesStreamAPIError(streamResp)
			// The accumulator already recorded this terminal. Stop(err) would
			// overwrite cancellation with a transport failure.
			if info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCancelled) {
				sr.Done()
				return
			}
			stopStream(sr, streamErr)
			return
		}

		if responsesBridgeEventHasVisibleOutput(streamResp) {
			seenVisibleOutput = true
		}
		isTerminal := streamResp.Type == "response.completed" ||
			streamResp.Type == "response.done" ||
			streamResp.Type == "response.incomplete"
		var terminalUsage *dto.Usage
		if isTerminal {
			seenTerminal = true
			if usageAccumulator.usage != nil {
				if streamResp.Response == nil {
					streamResp.Response = &dto.OpenAIResponsesResponse{}
				}
				if streamResp.Response.Usage == nil {
					streamResp.Response.Usage = usageAccumulator.usage
				}
				terminalUsage = relayconvert.UsageFromResponsesUsage(usageAccumulator.usage)
			}
		}
		noChargeEmptyFailure := info.HasChannelMeta() && info.ChannelSetting.NoChargeEmptyFailure
		if isTerminal && !seenVisibleOutput && !noChargeEmptyFailure {
			streamErr = types.NewOpenAIError(
				fmt.Errorf("responses stream terminal event contained no output text or tool call"),
				types.ErrorCodeBadResponse,
				http.StatusInternalServerError,
			)
			stopStream(sr, streamErr)
			return
		}
		if isTerminal && (state.Usage() == nil || state.Usage().TotalTokens == 0) {
			state.SetUsage(service.ResponseText2Usage(c, state.UsageText(), info.UpstreamModelName, info.GetEstimatePromptTokens()))
		}

		var eventsToConvert []*dto.ResponsesStreamResponse
		if info.RelayFormat == types.RelayFormatClaude {
			switch streamResp.Type {
			case "response.refusal.delta":
				copied := *streamResp
				copied.Type = "response.output_text.delta"
				streamResp = &copied
			case "response.refusal.done":
				copied := *streamResp
				copied.Type = "response.output_text.done"
				streamResp = &copied
			}
		}
		if info.RelayFormat == types.RelayFormatClaude && toolArgsTransform != nil {
			switch streamResp.Type {
			case "response.output_item.added":
				if streamResp.Item != nil && streamResp.Item.Type == "function_call" {
					if _, matched := toolArgsTransform(streamResp.Item.Name, ""); matched {
						tool := &bufferedToolArgs{
							name:      streamResp.Item.Name,
							outputIdx: streamResp.OutputIndex,
							itemID:    strings.TrimSpace(streamResp.Item.ID),
						}
						if tool.outputIdx != nil {
							bufferedToolsByIdx[*tool.outputIdx] = tool
						}
						if tool.itemID != "" {
							bufferedToolsByItemID[tool.itemID] = tool
						}
						bufferedTools = append(bufferedTools, tool)
						if args := streamResp.Item.ArgumentsString(); args != "" {
							tool.buf.WriteString(args)
							copied := *streamResp
							itemCopy := *streamResp.Item
							itemCopy.Arguments = nil
							copied.Item = &itemCopy
							streamResp = &copied
						}
					}
				}
			case "response.function_call_arguments.delta":
				if tool := findBufferedTool(streamResp); tool != nil && !tool.flushed {
					tool.buf.WriteString(streamResp.Delta)
					return
				}
			case "response.function_call_arguments.done":
				if tool := findBufferedTool(streamResp); tool != nil && !tool.flushed {
					raw := tool.buf.String()
					if streamResp.Arguments != nil && *streamResp.Arguments != "" {
						raw = *streamResp.Arguments
					}
					normalized, _ := toolArgsTransform(tool.name, raw)
					tool.flushed = true
					copied := *streamResp
					copied.Arguments = &normalized
					streamResp = &copied
				}
			case "response.output_item.done":
				if tool := findBufferedTool(streamResp); tool != nil && !tool.flushed {
					raw := tool.buf.String()
					if streamResp.Item != nil {
						if args := streamResp.Item.ArgumentsString(); args != "" {
							raw = args
						}
					}
					normalized, _ := toolArgsTransform(tool.name, raw)
					tool.flushed = true
					eventsToConvert = append(eventsToConvert, &dto.ResponsesStreamResponse{
						Type:        "response.function_call_arguments.done",
						OutputIndex: tool.outputIdx,
						ItemID:      tool.itemID,
						Arguments:   &normalized,
					})
					if streamResp.Item != nil {
						copied := *streamResp
						itemCopy := *streamResp.Item
						itemCopy.Arguments = nil
						copied.Item = &itemCopy
						streamResp = &copied
					}
				}
			}
			if isTerminal {
				for _, tool := range bufferedTools {
					if tool.flushed {
						continue
					}
					normalized, _ := toolArgsTransform(tool.name, tool.buf.String())
					tool.flushed = true
					eventsToConvert = append(eventsToConvert, &dto.ResponsesStreamResponse{
						Type:        "response.function_call_arguments.done",
						OutputIndex: tool.outputIdx,
						ItemID:      tool.itemID,
						Arguments:   &normalized,
					})
				}
				if streamResp.Response != nil && len(streamResp.Response.Output) > 0 {
					copied := *streamResp
					respCopy := *streamResp.Response
					respCopy.Output = append([]dto.ResponsesOutput(nil), streamResp.Response.Output...)
					normalizeResponsesToolArguments(&respCopy, toolArgsTransform)
					copied.Response = &respCopy
					streamResp = &copied
				}
			}
		}
		eventsToConvert = append(eventsToConvert, streamResp)

		for _, ev := range eventsToConvert {
			results, err := service.ConvertStreamResponseChunk(c, info, state, ev)
			if err != nil {
				streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
				stopStream(sr, streamErr)
				return
			}
			for _, result := range results {
				if !sendStreamResult(result) {
					stopStream(sr, streamErr)
					return
				}
			}
		}
		if terminalUsage != nil {
			// The Chat-to-Claude hop canonicalizes usage as Chat usage; restore the
			// Responses source/details used by settlement and cache observability.
			state.SetUsage(terminalUsage)
		}
		if isTerminal {
			sr.Done()
		}
	})
	info.StreamStatus.RequireTerminal()

	noChargeEmptyFailure := info.HasChannelMeta() && info.ChannelSetting.NoChargeEmptyFailure
	if streamErr == nil && !seenTerminal && !noChargeEmptyFailure && info.StreamStatus.EndReason != relaycommon.StreamEndReasonClientGone {
		streamErr = types.NewOpenAIError(
			fmt.Errorf("responses stream ended without a terminal event"),
			types.ErrorCodeBadResponse,
			http.StatusInternalServerError,
		)
		if info.StreamStatus != nil {
			info.StreamStatus.OverrideEndReasonIfNoProtocolTerminal(
				relaycommon.StreamEndReasonUpstreamFailed,
				streamErr,
				"responses_bridge_missing_terminal",
			)
			info.StreamStatus.RecordError(streamErr.Error())
		}
	}
	if streamErr != nil {
		if upstreamFailed {
			// UsageText may be populated by an intermediate Chat step while the
			// final protocol (e.g. Gemini) has not emitted a single candidate.
			if !sentClientOutput || state.UsageText() == "" {
				if sentClientOutput {
					// A role-only event commits the stream but is not billable output.
					// Keep the failure/refund path without retrying a started response.
					streamErr = types.NewError(streamErr, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
				}
				return nil, streamErr
			}
			// The upstream failed after output reached the client: bill the
			// delivered output (upstream usage when reported, otherwise the
			// estimate) and send the client the same error the failed request
			// path writes. stream_status already records the failure.
			usage := relayconvert.UsageFromResponsesUsage(failedUsage)
			if usage.TotalTokens == 0 {
				usage = state.Usage()
			}
			if usage == nil || usage.TotalTokens == 0 {
				usage = service.ResponseText2Usage(c, state.UsageText(), info.UpstreamModelName, info.GetEstimatePromptTokens())
			} else if usage.CompletionTokens == 0 || usage.PromptTokens == 0 {
				// As in the native Responses accumulator, reported usage that
				// omits the output or the prompt is completed from the estimate of
				// the delivered output and the prompt.
				estimate := service.ResponseText2Usage(c, state.UsageText(), info.UpstreamModelName, info.GetEstimatePromptTokens())
				if usage.CompletionTokens == 0 {
					usage.CompletionTokens = estimate.CompletionTokens
				}
				if usage.PromptTokens == 0 {
					usage.PromptTokens = estimate.PromptTokens
				}
				usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
				if usage.BillingUsage != nil {
					usage.BillingUsage = dto.CloneBillingUsageWithEstimatedCompletion(usage.BillingUsage, usage.CompletionTokens)
				}
			}
			logger.LogError(c, common.LogText("responses stream failed after output was delivered, billing the delivered output: %s", streamErr.Error()))
			streamErr = streamErr.ForClient()
			streamErr.SetMessage(common.MessageWithRequestId(streamErr.Error(), c.GetString(common.RequestIdKey)))
			helper.StreamErrorEvent(c, info.RelayFormat, streamErr)
			return usage, nil
		}

		if c.Writer.Written() {
			if !seenVisibleOutput {
				// The HTTP stream was already committed, so return a zero usage to
				// finish the handler while carrying the existing explicit empty-
				// response contract into settlement and channel-health accounting.
				info.UpstreamEmptyResponse = true
			}
			usage := responsesBridgeNonBillableUsage(info)
			if seenVisibleOutput {
				usage = responsesBridgeStreamUsage(c, info, state)
			}
			if err := writeResponsesBridgeStreamError(c, info, streamErr); err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
			}
			if info.StreamStatus != nil {
				info.StreamStatus.SetProtocolTerminalEndReasonWithSource(
					relaycommon.StreamEndReasonUpstreamFailed,
					streamErr,
					"responses_bridge_error",
				)
			}
			return usage, nil
		}
		return nil, streamErr
	}

	usage := responsesBridgeStreamUsage(c, info, state)
	if info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone {
		return usage, nil
	}
	finalResults, err := service.FinalizeStreamResponse(c, info, state)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	for _, result := range finalResults {
		if !sendStreamResult(result) {
			if streamErr != nil {
				return nil, streamErr
			}
			return usage, nil
		}
	}
	if info.RelayFormat == types.RelayFormatOpenAI && info.ShouldIncludeUsage && usage != nil {
		if err := helper.ObjectData(c, helper.GenerateFinalUsageResponse(responseId, createAt, info.UpstreamModelName, *usage)); err != nil {
			writeFailed(err)
			if streamErr != nil {
				return nil, streamErr
			}
			return usage, nil
		}
	}

	if info.RelayFormat == types.RelayFormatOpenAI {
		helper.Done(c)
	}
	return usage, nil
}

func lunaReadToolArgumentsTransform(info *relaycommon.RelayInfo) relayconvert.ToolArgumentsTransform {
	if info == nil || info.RelayFormat != types.RelayFormatClaude || info.OriginModelName != "gpt-5.6-luna" {
		return nil
	}
	return normalizeLunaReadToolArguments
}

func normalizeLunaReadToolArguments(toolName, arguments string) (string, bool) {
	if toolName != "Read" {
		return arguments, false
	}
	if !gjson.Valid(arguments) {
		return arguments, true
	}
	pages := gjson.Get(arguments, "pages")
	if !pages.Exists() || pages.Type != gjson.String || pages.String() != "" {
		return arguments, true
	}
	normalized, err := sjson.Delete(arguments, "pages")
	if err != nil {
		return arguments, true
	}
	return normalized, true
}

func normalizeResponsesToolArguments(response *dto.OpenAIResponsesResponse, transform relayconvert.ToolArgumentsTransform) {
	if response == nil || transform == nil {
		return
	}
	for i := range response.Output {
		output := &response.Output[i]
		arguments := output.ArgumentsString()
		normalized, matched := transform(output.Name, arguments)
		if !matched || normalized == arguments {
			continue
		}
		output.Arguments = []byte(normalized)
	}
}

func responsesBridgeEventHasVisibleOutput(event *dto.ResponsesStreamResponse) bool {
	if event == nil {
		return false
	}
	if (event.Type == "response.output_text.delta" || event.Type == "response.refusal.delta") &&
		strings.TrimSpace(event.Delta) != "" {
		return true
	}
	if responsesBridgeOutputIsVisible(event.Item, event.OutputIndex != nil) {
		return true
	}
	for i := range event.Output {
		if responsesBridgeOutputIsVisible(&event.Output[i], false) {
			return true
		}
	}
	return responsesBridgeResponseHasVisibleOutput(event.Response)
}

func responsesBridgeResponseHasVisibleOutput(response *dto.OpenAIResponsesResponse) bool {
	if response == nil {
		return false
	}
	for i := range response.Output {
		if responsesBridgeOutputIsVisible(&response.Output[i], false) {
			return true
		}
	}
	return false
}

func responsesBridgeResponseHasReasoningOutput(response *dto.OpenAIResponsesResponse) bool {
	if response == nil {
		return false
	}
	for i := range response.Output {
		output := &response.Output[i]
		if output.Type != "reasoning" {
			continue
		}
		for _, content := range output.Content {
			if strings.TrimSpace(content.Text) != "" {
				return true
			}
		}
		for _, summary := range output.Summary {
			if strings.TrimSpace(summary.Text) != "" {
				return true
			}
		}
	}
	return false
}

func responsesBridgeOutputIsVisible(output *dto.ResponsesOutput, hasOutputIndex bool) bool {
	if output == nil {
		return false
	}
	switch output.Type {
	case "function_call", "custom_tool_call":
		return strings.TrimSpace(output.Name) != "" &&
			(hasOutputIndex || strings.TrimSpace(output.ID) != "" || strings.TrimSpace(output.CallId) != "")
	case "message":
		for _, content := range output.Content {
			if content.Type == "output_text" && strings.TrimSpace(content.Text) != "" {
				return true
			}
			if content.Type == "refusal" && strings.TrimSpace(content.Refusal) != "" {
				return true
			}
		}
	}
	return false
}

func responsesBridgeNonBillableUsage(info *relaycommon.RelayInfo) *dto.Usage {
	semantic := dto.BillingUsageSemanticOpenAI
	if info != nil && info.RelayFormat == types.RelayFormatClaude {
		semantic = dto.BillingUsageSemanticAnthropic
	}
	return &dto.Usage{UsageSemantic: semantic}
}

func responsesBridgeStreamUsage(c *gin.Context, info *relaycommon.RelayInfo, state *relayconvert.ResponseStreamState) *dto.Usage {
	usage := state.Usage()
	if usage == nil || usage.TotalTokens == 0 {
		usage = service.ResponseText2Usage(c, state.UsageText(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		state.SetUsage(usage)
	}
	if info.RelayFormat == types.RelayFormatClaude && info.ClaudeConvertInfo != nil {
		info.ClaudeConvertInfo.Usage = usage
	}
	return usage
}

func writeResponsesBridgeStreamError(c *gin.Context, info *relaycommon.RelayInfo, streamErr *types.NewAPIError) error {
	if info.RelayFormat == types.RelayFormatClaude {
		claudeErr := streamErr.ToClaudeError()
		claudeErr.Type = "api_error"
		response := dto.ClaudeResponse{
			Type:  "error",
			Error: claudeErr,
		}
		data, err := common.Marshal(response)
		if err != nil {
			return err
		}
		return helper.ClaudeChunkData(c, response, string(data))
	}

	if err := helper.ObjectData(c, map[string]any{"error": streamErr.ToOpenAIError()}); err != nil {
		return err
	}
	if info.RelayFormat == types.RelayFormatOpenAI {
		helper.Done(c)
	}
	return nil
}
