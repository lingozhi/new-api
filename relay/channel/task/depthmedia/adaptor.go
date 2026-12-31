package depthmedia

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	ActionDepth = "depth"
	ActionMedia = "media"

	maxVideoBillingSeconds           = 10 * 60
	maxVideoBackgroundBillingSeconds = 60
	maxVideoDurationProbeBytes       = 128 << 20
	videoDurationProbeTimeout        = 30 * time.Second

	ModelDepthVideo             = "depth-anything-v2-small-video"
	ModelSubtitleRemove         = "subtitle-remove"
	ModelBackgroundFast         = "background-remove-fast"
	ModelBackgroundQuality      = "background-remove-quality"
	ModelBackgroundMatting      = "background-remove-matting"
	ModelUpscaleFast2X          = "image-upscale-fast-2x"
	ModelUpscaleFast4X          = "image-upscale-fast-4x"
	ModelUpscaleFidelity4X      = "image-upscale-fidelity-4x"
	ModelUpscaleSharp4X         = "image-upscale-sharp-4x"
	ModelVideoUpscaleQuality2X  = "video-upscale-quality-2x"
	ModelVideoUpscaleQuality4X  = "video-upscale-quality-4x"
	ModelVideoBackgroundFast    = "video-background-remove-fast"
	ModelVideoBackgroundQuality = "video-background-remove-quality"

	PublicModelDepthVideo       = "depth-video"
	PublicModelSubtitleRemove   = ModelSubtitleRemove
	PublicModelBackgroundRemove = "background-remove"
	PublicModelImageUpscale     = "image-upscale"
	PublicModelVideoUpscale     = "video-upscale"
	PublicModelVideoBackground  = "video-background-remove"
)

var supportedModels = []string{
	ModelDepthVideo,
	ModelSubtitleRemove,
	ModelBackgroundFast,
	ModelBackgroundQuality,
	ModelBackgroundMatting,
	ModelUpscaleFast2X,
	ModelUpscaleFast4X,
	ModelUpscaleFidelity4X,
	ModelUpscaleSharp4X,
	ModelVideoUpscaleQuality2X,
	ModelVideoUpscaleQuality4X,
	ModelVideoBackgroundFast,
	ModelVideoBackgroundQuality,
}

type requestPayload struct {
	SourceURL    string `json:"source_url"`
	Operation    string `json:"operation,omitempty"`
	Quality      string `json:"quality,omitempty"`
	Scale        int    `json:"scale,omitempty"`
	Format       string `json:"format,omitempty"`
	SubtitleArea string `json:"subtitle_area,omitempty"`
}

type responsePayload struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"`
	Progress  int     `json:"progress"`
	ResultURL string  `json:"result_url,omitempty"`
	Error     string  `json:"error,omitempty"`
	FPS       float64 `json:"fps,omitempty"`
	Frames    int     `json:"frames,omitempty"`
}

type TaskAdaptor struct {
	taskcommon.BaseBilling
	baseURL               string
	apiKey                string
	videoDurationResolver func(context.Context, string) (float64, error)
}

func ResolveModel(operation, quality string, scale int) (string, error) {
	switch strings.ToLower(strings.TrimSpace(operation)) {
	case "remove_background":
		switch strings.ToLower(strings.TrimSpace(quality)) {
		case "fast":
			return ModelBackgroundFast, nil
		case "quality":
			return ModelBackgroundQuality, nil
		case "matting":
			return ModelBackgroundMatting, nil
		}
	case "upscale":
		switch strings.ToLower(strings.TrimSpace(quality)) {
		case "fast":
			if scale == 2 {
				return ModelUpscaleFast2X, nil
			}
			if scale == 4 {
				return ModelUpscaleFast4X, nil
			}
		case "fidelity":
			if scale == 4 {
				return ModelUpscaleFidelity4X, nil
			}
		case "sharp":
			if scale == 4 {
				return ModelUpscaleSharp4X, nil
			}
		}
	case "remove_subtitles":
		normalizedQuality := strings.ToLower(strings.TrimSpace(quality))
		if scale == 0 && (normalizedQuality == "" || normalizedQuality == "quality") {
			return ModelSubtitleRemove, nil
		}
	case "video_upscale":
		if strings.EqualFold(strings.TrimSpace(quality), "quality") {
			switch scale {
			case 2:
				return ModelVideoUpscaleQuality2X, nil
			case 4:
				return ModelVideoUpscaleQuality4X, nil
			}
		}
	case "remove_video_background":
		switch strings.ToLower(strings.TrimSpace(quality)) {
		case "fast":
			if scale == 0 {
				return ModelVideoBackgroundFast, nil
			}
		case "quality":
			if scale == 0 {
				return ModelVideoBackgroundQuality, nil
			}
		}
	}
	return "", fmt.Errorf("unsupported media profile: operation=%q quality=%q scale=%d", operation, quality, scale)
}

func (a *TaskAdaptor) Init(info *relaycommon.RelayInfo) {
	a.baseURL = strings.TrimRight(info.ChannelBaseUrl, "/")
	a.apiKey = info.ApiKey
	if a.videoDurationResolver == nil {
		a.videoDurationResolver = resolveRemoteMP4Duration
	}
}

func resolveRemoteMP4Duration(ctx context.Context, sourceURL string) (float64, error) {
	if err := service.ValidateSSRFProtectedFetchURL(sourceURL); err != nil {
		return 0, fmt.Errorf("source video URL is not allowed: %w", err)
	}
	return probeRemoteMP4Duration(ctx, sourceURL, service.GetDirectSSRFProtectedHTTPClient())
}

func probeRemoteMP4Duration(ctx context.Context, sourceURL string, client *http.Client) (float64, error) {
	probeCtx, cancel := context.WithTimeout(ctx, videoDurationProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return 0, fmt.Errorf("build source video request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("fetch source video: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return 0, fmt.Errorf("fetch source video: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxVideoDurationProbeBytes {
		return 0, fmt.Errorf("source video exceeds %d-byte duration probe limit", maxVideoDurationProbeBytes)
	}

	tempFile, err := os.CreateTemp("", "new-api-video-duration-*.mp4")
	if err != nil {
		return 0, fmt.Errorf("create source video probe file: %w", err)
	}
	tempName := tempFile.Name()
	defer os.Remove(tempName)
	defer tempFile.Close()

	written, err := io.Copy(tempFile, io.LimitReader(resp.Body, maxVideoDurationProbeBytes+1))
	if err != nil {
		return 0, fmt.Errorf("read source video: %w", err)
	}
	if written > maxVideoDurationProbeBytes {
		return 0, fmt.Errorf("source video exceeds %d-byte duration probe limit", maxVideoDurationProbeBytes)
	}
	if _, err := tempFile.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("seek source video probe file: %w", err)
	}
	duration, err := common.GetAudioDuration(probeCtx, tempFile, ".mp4")
	if err != nil {
		return 0, fmt.Errorf("parse source video duration: %w", err)
	}
	if math.IsNaN(duration) || math.IsInf(duration, 0) || duration <= 0 {
		return 0, fmt.Errorf("source video duration is invalid")
	}
	return duration, nil
}

func (a *TaskAdaptor) ValidateRequestAndSetAction(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	var request relaycommon.TaskSubmitReq
	if err := common.UnmarshalBodyReusable(c, &request); err != nil {
		return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
	}
	if strings.TrimSpace(request.Image) == "" {
		return service.TaskErrorWrapperLocal(fmt.Errorf("source_url is required"), "invalid_request", http.StatusBadRequest)
	}
	sourceURL, err := url.ParseRequestURI(request.Image)
	if err != nil || (sourceURL.Scheme != "http" && sourceURL.Scheme != "https") || sourceURL.Host == "" {
		return service.TaskErrorWrapperLocal(fmt.Errorf("source_url must be an http or https URL"), "invalid_request", http.StatusBadRequest)
	}
	if request.WebhookURL != "" {
		if err := service.ValidateJSONWebhookURL(request.WebhookURL); err != nil {
			return service.TaskErrorWrapperLocal(err, "invalid_webhook_url", http.StatusBadRequest)
		}
	}
	action := ActionMedia
	if request.Model == ModelDepthVideo {
		action = ActionDepth
	} else {
		var metadata requestPayload
		if err := request.UnmarshalMetadata(&metadata); err != nil {
			return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
		metadata.Operation = strings.ToLower(strings.TrimSpace(metadata.Operation))
		metadata.Quality = strings.ToLower(strings.TrimSpace(metadata.Quality))
		metadata.Format = strings.ToLower(strings.TrimSpace(metadata.Format))
		metadata.SubtitleArea = strings.ToLower(strings.TrimSpace(metadata.SubtitleArea))
		if metadata.Operation == "remove_subtitles" {
			if metadata.Quality == "" {
				metadata.Quality = "quality"
			}
			if metadata.Format == "" {
				metadata.Format = "mp4"
			}
			if metadata.SubtitleArea == "" {
				metadata.SubtitleArea = "bottom"
			}
		}
		if metadata.Operation == "video_upscale" {
			if metadata.Quality == "" {
				metadata.Quality = "quality"
			}
			if metadata.Scale == 0 {
				metadata.Scale = 2
			}
			if metadata.Format == "" {
				metadata.Format = "mp4"
			}
		}
		if metadata.Operation == "remove_video_background" {
			if metadata.Quality == "" {
				metadata.Quality = "quality"
			}
			if metadata.Format == "" {
				metadata.Format = "webm"
			}
		}
		resolved, err := ResolveModel(metadata.Operation, metadata.Quality, metadata.Scale)
		if err != nil || resolved != request.Model {
			if err == nil {
				err = fmt.Errorf("model does not match media profile")
			}
			return service.TaskErrorWrapperLocal(err, "invalid_request", http.StatusBadRequest)
		}
		if resolved == ModelSubtitleRemove {
			format := strings.ToLower(strings.TrimSpace(metadata.Format))
			if format != "" && format != "mp4" {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("subtitle removal format must be mp4"),
					"invalid_request",
					http.StatusBadRequest,
				)
			}
			subtitleArea := strings.ToLower(strings.TrimSpace(metadata.SubtitleArea))
			if subtitleArea != "" && subtitleArea != "bottom" && subtitleArea != "full" {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("subtitle_area must be bottom or full"),
					"invalid_request",
					http.StatusBadRequest,
				)
			}
		}
		if resolved == ModelVideoUpscaleQuality2X || resolved == ModelVideoUpscaleQuality4X {
			if metadata.Format != "" && metadata.Format != "mp4" {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("video upscale format must be mp4"),
					"invalid_request",
					http.StatusBadRequest,
				)
			}
			duration, err := a.videoDurationResolver(c.Request.Context(), request.Image)
			if err != nil {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("could not verify source video duration: %w", err),
					"invalid_source_video",
					http.StatusBadRequest,
				)
			}
			billingSeconds := math.Ceil(duration)
			if billingSeconds > maxVideoBillingSeconds {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("source video duration must not exceed %d seconds", maxVideoBillingSeconds),
					"invalid_source_video",
					http.StatusBadRequest,
				)
			}
			request.Duration = int(billingSeconds)
		}
		if resolved == ModelVideoBackgroundFast || resolved == ModelVideoBackgroundQuality {
			if metadata.Format != "" && metadata.Format != "webm" && metadata.Format != "mp4" {
				return service.TaskErrorWrapperLocal(
					fmt.Errorf("video background removal format must be webm or mp4"),
					"invalid_request",
					http.StatusBadRequest,
				)
			}
		}
		request.Metadata = map[string]interface{}{
			"source_url":    metadata.SourceURL,
			"operation":     metadata.Operation,
			"quality":       metadata.Quality,
			"scale":         metadata.Scale,
			"format":        metadata.Format,
			"subtitle_area": metadata.SubtitleArea,
		}
	}
	info.Action = action
	c.Set("action", action)
	c.Set("task_request", request)
	return nil
}

func (a *TaskAdaptor) BuildRequestURL(info *relaycommon.RelayInfo) (string, error) {
	switch info.Action {
	case ActionDepth, ActionMedia:
		return a.baseURL + "/v1/jobs", nil
	default:
		return "", fmt.Errorf("unsupported depth media action: %s", info.Action)
	}
}

func (a *TaskAdaptor) BuildRequestHeader(_ *gin.Context, request *http.Request, _ *relaycommon.RelayInfo) error {
	request.Header.Set("Authorization", "Bearer "+a.apiKey)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	return nil
}

func (a *TaskAdaptor) BuildRequestBody(c *gin.Context, info *relaycommon.RelayInfo) (io.Reader, error) {
	value, exists := c.Get("task_request")
	if !exists {
		return nil, fmt.Errorf("task request not found")
	}
	request, ok := value.(relaycommon.TaskSubmitReq)
	if !ok {
		return nil, fmt.Errorf("invalid task request")
	}
	payload := requestPayload{
		SourceURL: request.Image,
		Operation: ActionDepth,
	}
	if info.Action == ActionMedia {
		if err := request.UnmarshalMetadata(&payload); err != nil {
			return nil, err
		}
		payload.SourceURL = request.Image
	}
	data, err := common.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(data), nil
}

func (a *TaskAdaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, body io.Reader) (*http.Response, error) {
	return channel.DoTaskApiRequest(a, c, info, body)
}

func (a *TaskAdaptor) EstimateBilling(c *gin.Context, info *relaycommon.RelayInfo) map[string]float64 {
	modelName := info.OriginModelName
	if modelName != ModelDepthVideo &&
		modelName != ModelSubtitleRemove &&
		modelName != ModelVideoUpscaleQuality2X &&
		modelName != ModelVideoUpscaleQuality4X &&
		modelName != ModelVideoBackgroundFast &&
		modelName != ModelVideoBackgroundQuality {
		return nil
	}
	maxSeconds := maxVideoBillingSeconds
	if modelName == ModelVideoBackgroundFast || modelName == ModelVideoBackgroundQuality {
		maxSeconds = maxVideoBackgroundBillingSeconds
	} else if modelName == ModelVideoUpscaleQuality2X || modelName == ModelVideoUpscaleQuality4X {
		request, err := relaycommon.GetTaskRequest(c)
		if err == nil && request.Duration > 0 && request.Duration <= maxVideoBillingSeconds {
			maxSeconds = request.Duration
		}
	}
	return map[string]float64{"seconds": float64(maxSeconds)}
}

func (a *TaskAdaptor) AdjustBillingOnComplete(task *model.Task, taskResult *relaycommon.TaskInfo) int {
	if task == nil || taskResult == nil || taskResult.Status != model.TaskStatusSuccess {
		return 0
	}
	billing := task.PrivateData.BillingContext
	if billing == nil || billing.ModelPrice <= 0 || billing.GroupRatio <= 0 {
		return 0
	}
	isDepthVideo := task.Action == ActionDepth && billing.OriginModelName == ModelDepthVideo
	isSubtitleRemoval := task.Action == ActionMedia && billing.OriginModelName == ModelSubtitleRemove
	isVideoUpscale := task.Action == ActionMedia &&
		(billing.OriginModelName == ModelVideoUpscaleQuality2X ||
			billing.OriginModelName == ModelVideoUpscaleQuality4X)
	isVideoBackgroundRemoval := task.Action == ActionMedia &&
		(billing.OriginModelName == ModelVideoBackgroundFast ||
			billing.OriginModelName == ModelVideoBackgroundQuality)
	if !isDepthVideo && !isSubtitleRemoval && !isVideoUpscale && !isVideoBackgroundRemoval {
		return 0
	}
	var response responsePayload
	if err := common.Unmarshal(task.Data, &response); err != nil ||
		response.FPS <= 0 || response.Frames <= 0 {
		return 0
	}
	seconds := math.Ceil(float64(response.Frames) / response.FPS)
	maxSeconds := float64(maxVideoBillingSeconds)
	if isVideoBackgroundRemoval {
		maxSeconds = maxVideoBackgroundBillingSeconds
	}
	seconds = min(seconds, maxSeconds)
	quota, clamp := common.QuotaFromFloatChecked(
		billing.ModelPrice * common.QuotaPerUnit * billing.GroupRatio * seconds,
	)
	task.PrivateData.FinalQuotaClamp = clamp
	if quota <= 0 {
		return 0
	}
	return quota
}

func (a *TaskAdaptor) ParseResponse(_ *gin.Context, response *http.Response, info *relaycommon.RelayInfo) (*channel.TaskSubmitResponse, *dto.TaskError) {
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError)
	}
	var upstream responsePayload
	if err := common.Unmarshal(body, &upstream); err != nil {
		return nil, service.TaskErrorWrapper(err, "unmarshal_response_failed", http.StatusBadGateway)
	}
	if upstream.ID == "" {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("upstream task id is missing"), "invalid_upstream_response", http.StatusBadGateway)
	}
	return &channel.TaskSubmitResponse{
		UpstreamTaskID: upstream.ID,
		TaskData:       body,
		ClientResponse: gin.H{
			"id":         info.PublicTaskID,
			"task_id":    info.PublicTaskID,
			"status":     upstream.Status,
			"progress":   upstream.Progress,
			"created_at": time.Now().Unix(),
		},
	}, nil
}

func (a *TaskAdaptor) FetchTask(baseURL, key string, task *model.Task, proxy string) (*http.Response, error) {
	if task == nil {
		return nil, fmt.Errorf("invalid task")
	}
	taskID := task.GetUpstreamTaskID()
	if taskID == "" {
		return nil, fmt.Errorf("invalid task_id")
	}
	action := task.Action
	if action != ActionDepth && action != ActionMedia {
		return nil, fmt.Errorf("unsupported depth media action: %s", action)
	}
	request, err := http.NewRequest(
		http.MethodGet,
		strings.TrimRight(baseURL, "/")+"/v1/jobs/"+url.PathEscape(taskID),
		nil,
	)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Accept", "application/json")
	client, err := service.GetHttpClientWithProxy(proxy)
	if err != nil {
		return nil, err
	}
	return client.Do(request)
}

func (a *TaskAdaptor) ParseTaskResult(_ *model.Task, _ *http.Response, body []byte) (*relaycommon.TaskInfo, error) {
	var response responsePayload
	if err := common.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	info := &relaycommon.TaskInfo{
		TaskID:   response.ID,
		Progress: strconv.Itoa(response.Progress) + "%",
		Reason:   response.Error,
		Url:      response.ResultURL,
	}
	switch strings.ToLower(response.Status) {
	case "queued":
		info.Status = model.TaskStatusQueued
	case "processing":
		info.Status = model.TaskStatusInProgress
	case "completed":
		info.Status = model.TaskStatusSuccess
		info.Progress = "100%"
	case "failed":
		info.Status = model.TaskStatusFailure
	default:
		return nil, fmt.Errorf("unknown task status: %s", response.Status)
	}
	return info, nil
}

func (a *TaskAdaptor) GetModelList() []string {
	return append([]string(nil), supportedModels...)
}

func (a *TaskAdaptor) GetChannelName() string {
	return "depthmedia"
}
