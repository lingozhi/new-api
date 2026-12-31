package openai

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// Only a fully decoded response can establish a terminal status. A response
// may carry both a cancellation status and a typed upstream error.
func decodeResponsesResponse(info *relaycommon.RelayInfo, statusCode int, body []byte) (*dto.OpenAIResponsesResponse, *types.NewAPIError) {
	var response dto.OpenAIResponsesResponse
	if err := common.Unmarshal(body, &response); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if upstream := response.GetOpenAIError(); upstream != nil && upstream.Type != "" {
		return &response, types.WithOpenAIError(*upstream, statusCode)
	}
	service.ObserveResponsesJSON(info, &response, body)
	return &response, nil
}

func OaiResponsesHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	// read response body
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	responsesResponse, apiErr := decodeResponsesResponse(info, resp.StatusCode, responseBody)
	if apiErr != nil {
		return nil, apiErr
	}
	responseBody = rewriteSGLangResponsesCreatedAt(info, responseBody, "created_at", responsesResponse.CreatedAt)

	// 写入新的 response body
	service.IOCopyBytesGracefully(c, resp, responseBody)

	return info.Generation.Usage, nil
}

func OaiResponsesStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid response or response body"))
		return nil, types.NewError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse)
	}

	defer service.CloseResponseBodyGracefully(resp)

	accumulator := service.NewResponsesUsageAccumulator(info)
	streamCtx := newResponsesStreamCtx()
	streamWriter := NewRetryableResponsesStreamWriter(c)
	var preCommitCapacityErr *types.NewAPIError
	var synthUsage *dto.Usage
	responseHeadersBeforeStream := c.Writer.Header().Clone()

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {

		// 检查当前数据是否包含 completed 状态和 usage 信息
		decodedResponse, err := accumulator.Decode(data)
		if err != nil {
			logger.LogError(c, common.LogText("failed to unmarshal stream response: %s", err.Error()))
			info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonUpstreamFailed, err, "responses_parse_error")
			sr.Stop(err)
			return
		}
		streamResponse := *decodedResponse
		if streamResponse.Response != nil {
			data = string(rewriteSGLangResponsesCreatedAt(info, []byte(data), "response.created_at", streamResponse.Response.CreatedAt))
		}
		if streamResponse.Type == "error" {
			hasBillableErrorPayload := responsesStreamEventHasBillablePayload(streamResponse)
			failureErr := fmt.Errorf("upstream responses stream failed")
			rawFailureErr := failureErr
			if streamResponse.Message != "" {
				rawFailureErr = fmt.Errorf("upstream responses stream failed: %s", streamResponse.Message)
			}
			upstreamErr := &types.OpenAIError{
				Code:    streamResponse.Code,
				Message: streamResponse.Message,
				Param:   streamResponse.Param,
			}
			channelFailure := IsResponsesChannelFailure(upstreamErr)
			failureData, buildErr := streamWriter.FailureData(
				streamCtx.resolveResponseID(c),
				streamCtx.resolveModel(info),
				streamCtx.resolveCreatedAt(),
				streamCtx.buildUsage(info),
				upstreamErr,
			)
			if buildErr != nil {
				info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonInternalError, buildErr, "responses_error_marshal")
				sr.Stop(buildErr)
				return
			}
			var failureResponse dto.ResponsesStreamResponse
			if err := common.UnmarshalJsonStr(failureData, &failureResponse); err != nil {
				info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonInternalError, err, "responses_error_reparse")
				sr.Stop(err)
				return
			}
			if channelFailure && !streamWriter.ProtocolStarted() && !hasBillableErrorPayload && service.IsImmediateStreamCapacityError(rawFailureErr.Error()) {
				preCommitCapacityErr = newResponsesPreCommitCapacityError(upstreamErr, rawFailureErr)
				sr.PreCommitUpstreamFailed(failureErr)
				return
			}
			streamCtx.stageTerminal(failureResponse, failureData)
			writeErr := streamWriter.WriteData("response.failed", failureData)
			if writeErr != nil {
				logger.LogError(c, common.LogText("failed to write normalized responses error: %s", writeErr.Error()))
				if contextErr := c.Request.Context().Err(); contextErr != nil {
					info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonClientGone, contextErr, "responses_error_write")
				} else if channelFailure {
					info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonUpstreamFailed, failureErr, "responses_error_write")
				} else {
					info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonTerminalClientError, failureErr, "responses_error_write")
				}
				sr.Stop(writeErr)
				return
			}
			streamCtx.observe(failureResponse)
			if channelFailure {
				sr.UpstreamFailed(failureErr)
			} else {
				sr.TerminalClientError(failureErr)
			}
			return
		}

		hasBillableFailurePayload := streamResponse.Type == "response.failed" && responsesStreamEventHasBillablePayload(streamResponse)
		var normalizeErr error
		streamResponse, data, normalizeErr = normalizeResponsesTerminalEvent(c, info, streamCtx, streamResponse, data)
		if normalizeErr != nil {
			info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonUpstreamFailed, normalizeErr, "responses_terminal_normalize")
			sr.Stop(normalizeErr)
			return
		}
		var failureErr error
		var upstreamErr *types.OpenAIError
		if streamResponse.Type == "response.failed" {
			failureErr = fmt.Errorf("upstream responses stream failed")
			rawFailureErr := failureErr
			upstreamErr = responsesFailedUpstreamError(streamResponse)
			if upstreamErr != nil && upstreamErr.Message != "" {
				rawFailureErr = fmt.Errorf("upstream responses stream failed: %s", upstreamErr.Message)
			}
			if IsResponsesChannelFailure(upstreamErr) && !streamWriter.ProtocolStarted() && !hasBillableFailurePayload && service.IsImmediateStreamCapacityError(rawFailureErr.Error()) {
				preCommitCapacityErr = newResponsesPreCommitCapacityError(upstreamErr, rawFailureErr)
				sr.PreCommitUpstreamFailed(failureErr)
				return
			}
		}
		streamCtx.stageTerminal(streamResponse, data)
		if err := streamWriter.WriteData(streamResponse.Type, data); err != nil {
			if contextErr := c.Request.Context().Err(); contextErr != nil {
				info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonClientGone, contextErr, "responses_stream_write")
				sr.Stop(err)
			} else if streamResponse.Type == "response.failed" {
				if IsResponsesChannelFailure(upstreamErr) {
					info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonUpstreamFailed, failureErr, "responses_terminal_write")
					sr.Stop(err)
				} else {
					info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonTerminalClientError, failureErr, "responses_terminal_write")
					sr.Stop(err)
				}
			} else {
				info.StreamStatus.SetEndReasonWithSource(relaycommon.StreamEndReasonInternalError, err, "responses_stream_write")
				sr.Stop(err)
			}
			return
		}
		streamCtx.observe(streamResponse)

		switch streamResponse.Type {
		case "response.completed", "response.done":
			if streamResponse.Response != nil && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) {
				sr.Done()
			}
		case "response.incomplete":
			sr.Done()
		case "response.failed":
			if IsResponsesChannelFailure(upstreamErr) {
				sr.UpstreamFailed(failureErr)
			} else {
				sr.TerminalClientError(failureErr)
			}
		}
	})
	if preCommitCapacityErr != nil {
		// A first-event capacity failure is safe to retry even when the SSE
		// keepalive already committed the HTTP response. Roll back request-level
		// TTFT in both cases; attempt-local status remains for channel health.
		info.DiscardCurrentAttemptFirstResponse()
		if !streamWriter.Started() {
			headers := c.Writer.Header()
			clear(headers)
			for name, values := range responseHeadersBeforeStream {
				headers[name] = append([]string(nil), values...)
			}
			helper.ResetEventStreamHeaders(c)
		}
		if contextErr := c.Request.Context().Err(); contextErr != nil {
			return nil, types.NewError(contextErr, types.ErrorCodeDoRequestFailed)
		}
		return nil, preCommitCapacityErr
	}
	if contextErr := c.Request.Context().Err(); contextErr != nil && !streamWriter.TerminalWritten() {
		info.StreamStatus.OverrideEndReasonIfNoProtocolTerminal(relaycommon.StreamEndReasonClientGone, contextErr, "responses_post_scanner_context")
	}

	// Synthesize a terminal event if upstream never emitted one. This prevents
	// the Codex CLI (and similar clients) from raising
	// "stream disconnected before completion: stream closed before response.completed"
	// and entering a retry loop. The synthesizer decides between
	// response.completed (graceful EOF with partial output) and
	// response.failed (timeout / scanner error / no output) based on
	// info.StreamStatus.
	if streamCtx.shouldSynthesize(c, info) {
		preTerminalStatus := info.StreamStatus.Snapshot()
		emittedUsage, terminalType, err := streamCtx.emitTerminalWithWriter(c, info, streamWriter)
		if err != nil {
			if retryType, retried, retryErr := streamWriter.RetryPendingTerminal(); retried {
				err = retryErr
				if retryErr == nil {
					terminalType = retryType
					emittedUsage = streamCtx.buildUsage(info)
				}
			}
		}
		if err != nil {
			if contextErr := c.Request.Context().Err(); contextErr != nil {
				info.StreamStatus.OverrideEndReasonIfNoProtocolTerminal(relaycommon.StreamEndReasonClientGone, contextErr, "synthetic_terminal_write")
			} else {
				info.StreamStatus.OverrideEndReasonIfNoProtocolTerminal(relaycommon.StreamEndReasonInternalError, err, "synthetic_terminal_write")
			}
			info.StreamStatus.RecordError(err.Error())
		} else {
			if emittedUsage != nil {
				synthUsage = emittedUsage
			}
			if terminalType == "response.failed" {
				endReason := relaycommon.StreamEndReasonUpstreamFailed
				if preTerminalStatus.EndReason == relaycommon.StreamEndReasonTerminalClientError {
					endReason = relaycommon.StreamEndReasonTerminalClientError
				} else if preTerminalStatus.EndReason == relaycommon.StreamEndReasonInternalError {
					endReason = relaycommon.StreamEndReasonInternalError
				}
				info.StreamStatus.SetProtocolTerminalEndReasonWithSource(endReason, preTerminalStatus.EndError, "synthetic_terminal")
			} else {
				info.StreamStatus.SetProtocolTerminalEndReasonWithSource(relaycommon.StreamEndReasonDone, nil, "synthetic_terminal")
			}
			logger.LogInfo(c, fmt.Sprintf("synthesized responses terminal event (status=%s)", streamStatusSummary(info)))
		}
	}

	common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	info.StreamStatus.RequireTerminal()
	usage := accumulator.Finish()
	if synthUsage != nil && (usage == nil || usage.TotalTokens == 0) {
		usage = synthUsage
	}
	return usage, nil
}

func rewriteSGLangResponsesCreatedAt(info *relaycommon.RelayInfo, payload []byte, path string, createdAt dto.IntValue) []byte {
	if info.GetChannelType() != constant.ChannelTypeSGLang {
		return payload
	}
	if !ojson.GetBytes(payload, path).Exists() {
		return payload
	}
	patched, err := ojson.SetBytes(payload, path, int(createdAt))
	if err != nil {
		return payload
	}
	return patched
}

func responsesStreamEventHasBillablePayload(event dto.ResponsesStreamResponse) bool {
	if event.Usage != nil || len(event.Output) > 0 {
		return true
	}
	return event.Response != nil && (event.Response.Usage != nil || len(event.Response.Output) > 0)
}

func newResponsesPreCommitCapacityError(upstreamErr *types.OpenAIError, fallback error) *types.NewAPIError {
	if upstreamErr == nil {
		return types.NewOpenAIError(fallback, types.ErrorCodeBadResponse, http.StatusServiceUnavailable, types.ErrOptionWithPreCommitStreamCapacity())
	}
	normalized := *upstreamErr
	if normalized.Message == "" {
		normalized.Message = fallback.Error()
	}
	if normalized.Type == "" {
		normalized.Type = "server_error"
	}
	if normalized.Code == nil || strings.TrimSpace(fmt.Sprint(normalized.Code)) == "" {
		normalized.Code = "server_error"
	}
	return types.WithOpenAIError(normalized, http.StatusServiceUnavailable, types.ErrOptionWithPreCommitStreamCapacity())
}

func IsResponsesChannelFailure(upstreamErr *types.OpenAIError) bool {
	if upstreamErr == nil {
		return true
	}
	code := ""
	if value, ok := upstreamErr.Code.(string); ok {
		code = strings.ToLower(strings.TrimSpace(value))
	}
	switch code {
	case "server_error", "rate_limit_exceeded", "invalid_api_key", "authentication_error",
		"permission_denied", "service_unavailable", "overloaded_error":
		return true
	}

	switch code {
	case "invalid_prompt", "bio_policy", "invalid_image", "invalid_image_format", "invalid_base64_image",
		"invalid_image_url", "image_too_large", "image_too_small", "image_parse_error",
		"image_content_policy_violation", "invalid_image_mode", "image_file_too_large",
		"unsupported_image_media_type", "empty_image_file", "failed_to_download_image",
		"image_file_not_found", "context_length_exceeded", "content_policy_violation",
		"invalid_request_error", "bad_request", "validation_error", "unsupported_value":
		return false
	}

	switch strings.ToLower(strings.TrimSpace(upstreamErr.Type)) {
	case "invalid_request_error", "bad_request", "validation_error":
		return false
	default:
		return true
	}
}

func streamStatusSummary(info *relaycommon.RelayInfo) string {
	if info == nil || info.StreamStatus == nil {
		return "unknown"
	}
	return info.StreamStatus.Summary()
}
