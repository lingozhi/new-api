package depthmedia

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRelayInfo(baseURL, apiKey, action string) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelBaseUrl: baseURL,
			ApiKey:         apiKey,
		},
		TaskRelayInfo: &relaycommon.TaskRelayInfo{
			Action:       action,
			PublicTaskID: "task_public",
		},
	}
}

func testMP4DurationBytes(timescale, duration uint32) []byte {
	box := func(boxType string, payload []byte) []byte {
		data := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(data, uint32(len(data)))
		copy(data[4:8], boxType)
		copy(data[8:], payload)
		return data
	}
	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:16], timescale)
	binary.BigEndian.PutUint32(mvhd[16:20], duration)
	binary.BigEndian.PutUint32(mvhd[20:24], 0x00010000)
	binary.BigEndian.PutUint16(mvhd[24:26], 0x0100)
	binary.BigEndian.PutUint32(mvhd[96:100], 1)
	ftyp := append([]byte("isom\x00\x00\x02\x00isomiso2"), make([]byte, 0)...)
	return append(box("ftyp", ftyp), box("moov", box("mvhd", mvhd))...)
}

func TestResolveModel(t *testing.T) {
	tests := []struct {
		name      string
		operation string
		quality   string
		scale     int
		want      string
	}{
		{name: "background fast", operation: "remove_background", quality: "fast", want: ModelBackgroundFast},
		{name: "background quality", operation: "remove_background", quality: "quality", want: ModelBackgroundQuality},
		{name: "background matting", operation: "remove_background", quality: "matting", want: ModelBackgroundMatting},
		{name: "upscale fast 2x", operation: "upscale", quality: "fast", scale: 2, want: ModelUpscaleFast2X},
		{name: "upscale fast 4x", operation: "upscale", quality: "fast", scale: 4, want: ModelUpscaleFast4X},
		{name: "upscale fidelity", operation: "upscale", quality: "fidelity", scale: 4, want: ModelUpscaleFidelity4X},
		{name: "upscale sharp", operation: "upscale", quality: "sharp", scale: 4, want: ModelUpscaleSharp4X},
		{name: "subtitle removal", operation: "remove_subtitles", quality: "quality", want: ModelSubtitleRemove},
		{name: "video upscale 2x", operation: "video_upscale", quality: "quality", scale: 2, want: ModelVideoUpscaleQuality2X},
		{name: "video upscale 4x", operation: "video_upscale", quality: "quality", scale: 4, want: ModelVideoUpscaleQuality4X},
		{name: "video background fast", operation: "remove_video_background", quality: "fast", want: ModelVideoBackgroundFast},
		{name: "video background quality", operation: "remove_video_background", quality: "quality", want: ModelVideoBackgroundQuality},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			modelName, err := ResolveModel(tt.operation, tt.quality, tt.scale)
			require.NoError(t, err)
			assert.Equal(t, tt.want, modelName)
		})
	}

	_, err := ResolveModel("upscale", "fidelity", 2)
	require.Error(t, err)
	_, err = ResolveModel("remove_subtitles", "quality", 2)
	require.Error(t, err)
	_, err = ResolveModel("video_upscale", "fast", 2)
	require.Error(t, err)
	_, err = ResolveModel("remove_video_background", "quality", 2)
	require.Error(t, err)
}

func TestTaskAdaptorBuildsMediaRequestWithoutGatewayWebhookFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	c.Set("task_request", relaycommon.TaskSubmitReq{
		Model: ModelUpscaleFidelity4X,
		Image: "https://cdn.example.com/input.png",
		Metadata: map[string]any{
			"source_url":     "https://cdn.example.com/input.png",
			"operation":      "upscale",
			"quality":        "fidelity",
			"scale":          4,
			"format":         "webp",
			"webhook_url":    "https://client.example.com/hook",
			"webhook_secret": "do-not-forward",
		},
		WebhookURL:    "https://client.example.com/hook",
		WebhookSecret: "do-not-forward",
	})
	info := newTestRelayInfo("https://modal.example.com", "upstream-secret", ActionMedia)
	adaptor := &TaskAdaptor{}
	adaptor.Init(info)

	body, err := adaptor.BuildRequestBody(c, info)
	require.NoError(t, err)
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, common.Unmarshal(data, &payload))
	assert.Equal(t, "https://cdn.example.com/input.png", payload["source_url"])
	assert.Equal(t, "upscale", payload["operation"])
	assert.Equal(t, "fidelity", payload["quality"])
	assert.Equal(t, float64(4), payload["scale"])
	assert.Equal(t, "webp", payload["format"])
	assert.NotContains(t, payload, "webhook_url")
	assert.NotContains(t, payload, "webhook_secret")

	request, err := http.NewRequest(http.MethodPost, "https://modal.example.com/v1/media/jobs", strings.NewReader("{}"))
	require.NoError(t, err)
	require.NoError(t, adaptor.BuildRequestHeader(c, request, info))
	assert.Equal(t, "Bearer upstream-secret", request.Header.Get("Authorization"))
	assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
}

func TestTaskAdaptorBuildsDepthRequestWithUnifiedOperation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	c.Set("task_request", relaycommon.TaskSubmitReq{
		Model: ModelDepthVideo,
		Image: "https://cdn.example.com/input.mp4",
	})
	info := newTestRelayInfo("https://modal.example.com", "upstream-secret", ActionDepth)
	adaptor := &TaskAdaptor{}
	adaptor.Init(info)

	body, err := adaptor.BuildRequestBody(c, info)
	require.NoError(t, err)
	data, err := io.ReadAll(body)
	require.NoError(t, err)

	var payload map[string]any
	require.NoError(t, common.Unmarshal(data, &payload))
	assert.Equal(t, "https://cdn.example.com/input.mp4", payload["source_url"])
	assert.Equal(t, "depth", payload["operation"])
}

func TestTaskAdaptorBuildsSubtitleRemovalRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/video/generations",
		strings.NewReader(`{
			"model":"subtitle-remove",
			"image":"https://cdn.example.com/captioned.mp4",
			"metadata":{
				"operation":" Remove_Subtitles ",
				"quality":" Quality ",
				"format":"MP4",
				"subtitle_area":"Bottom"
			}
		}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	info := newTestRelayInfo("https://modal.example.com", "upstream-secret", "")
	adaptor := &TaskAdaptor{}
	adaptor.Init(info)
	require.Nil(t, adaptor.ValidateRequestAndSetAction(c, info))

	body, err := adaptor.BuildRequestBody(c, info)
	require.NoError(t, err)
	data, err := io.ReadAll(body)
	require.NoError(t, err)

	var payload map[string]any
	require.NoError(t, common.Unmarshal(data, &payload))
	assert.Equal(t, "https://cdn.example.com/captioned.mp4", payload["source_url"])
	assert.Equal(t, "remove_subtitles", payload["operation"])
	assert.Equal(t, "quality", payload["quality"])
	assert.Equal(t, "mp4", payload["format"])
	assert.Equal(t, "bottom", payload["subtitle_area"])
}

func TestTaskAdaptorValidatesDepthAndMediaRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name       string
		body       string
		wantAction string
		wantError  bool
	}{
		{
			name:       "depth",
			body:       `{"model":"depth-anything-v2-small-video","image":"https://cdn.example.com/input.mp4"}`,
			wantAction: ActionDepth,
		},
		{
			name:       "media",
			body:       `{"model":"background-remove-fast","image":"https://cdn.example.com/input.png","metadata":{"operation":"remove_background","quality":"fast"}}`,
			wantAction: ActionMedia,
		},
		{
			name:       "subtitle removal",
			body:       `{"model":"subtitle-remove","image":"https://cdn.example.com/input.mp4","metadata":{"operation":"remove_subtitles","quality":"quality","format":"mp4","subtitle_area":"full"}}`,
			wantAction: ActionMedia,
		},
		{
			name:      "subtitle removal rejects scale",
			body:      `{"model":"subtitle-remove","image":"https://cdn.example.com/input.mp4","metadata":{"operation":"remove_subtitles","quality":"quality","format":"mp4","subtitle_area":"bottom","scale":2}}`,
			wantError: true,
		},
		{
			name:      "missing source",
			body:      `{"model":"depth-anything-v2-small-video"}`,
			wantError: true,
		},
		{
			name:      "invalid source",
			body:      `{"model":"depth-anything-v2-small-video","image":"file:///tmp/input.mp4"}`,
			wantError: true,
		},
		{
			name:      "mismatched profile",
			body:      `{"model":"background-remove-quality","image":"https://cdn.example.com/input.png","metadata":{"operation":"remove_background","quality":"fast"}}`,
			wantError: true,
		},
		{
			name:       "video upscale",
			body:       `{"model":"video-upscale-quality-2x","image":"https://cdn.example.com/input.mp4","metadata":{"operation":"video_upscale","quality":"quality","scale":2,"format":"mp4"}}`,
			wantAction: ActionMedia,
		},
		{
			name:       "video background removal",
			body:       `{"model":"video-background-remove-quality","image":"https://cdn.example.com/input.mp4","metadata":{"operation":"remove_video_background","quality":"quality","format":"webm"}}`,
			wantAction: ActionMedia,
		},
		{
			name:      "video upscale rejects image format",
			body:      `{"model":"video-upscale-quality-2x","image":"https://cdn.example.com/input.mp4","metadata":{"operation":"video_upscale","quality":"quality","scale":2,"format":"webm"}}`,
			wantError: true,
		},
		{
			name:      "video background rejects unsupported format",
			body:      `{"model":"video-background-remove-quality","image":"https://cdn.example.com/input.mp4","metadata":{"operation":"remove_video_background","quality":"quality","format":"png"}}`,
			wantError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/video/generations", strings.NewReader(tt.body))
			c.Request.Header.Set("Content-Type", "application/json")
			info := newTestRelayInfo("https://modal.example.com", "key", "")
			adaptor := &TaskAdaptor{
				videoDurationResolver: func(context.Context, string) (float64, error) {
					return 10, nil
				},
			}
			adaptor.Init(info)

			taskErr := adaptor.ValidateRequestAndSetAction(c, info)
			if tt.wantError {
				require.NotNil(t, taskErr)
				return
			}
			require.Nil(t, taskErr)
			assert.Equal(t, tt.wantAction, info.Action)
			_, exists := c.Get("task_request")
			assert.True(t, exists)
		})
	}
}

func TestTaskAdaptorBuildsUnifiedJobURL(t *testing.T) {
	adaptor := &TaskAdaptor{}
	info := newTestRelayInfo("https://modal.example.com/", "key", ActionDepth)
	adaptor.Init(info)

	requestURL, err := adaptor.BuildRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, "https://modal.example.com/v1/jobs", requestURL)

	info.Action = ActionMedia
	requestURL, err = adaptor.BuildRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, "https://modal.example.com/v1/jobs", requestURL)

	info.Action = "unknown"
	_, err = adaptor.BuildRequestURL(info)
	require.Error(t, err)
}

func TestTaskAdaptorReturnsPublicTaskIDForAcceptedSubmission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	info := newTestRelayInfo("https://modal.example.com", "key", ActionDepth)
	adaptor := &TaskAdaptor{}
	adaptor.Init(info)
	response := &http.Response{
		StatusCode: http.StatusAccepted,
		Body:       io.NopCloser(strings.NewReader(`{"id":"job_upstream","status":"queued","progress":0}`)),
	}

	submitted, taskErr := adaptor.ParseResponse(c, response, info)
	require.Nil(t, taskErr)
	require.NotNil(t, submitted)
	assert.Equal(t, "job_upstream", submitted.UpstreamTaskID)
	assert.JSONEq(t, `{"id":"job_upstream","status":"queued","progress":0}`, string(submitted.TaskData))
	assert.Empty(t, recorder.Body.String())
	clientBody, err := common.Marshal(submitted.ClientResponse)
	require.NoError(t, err)
	assert.Contains(t, string(clientBody), `"id":"task_public"`)
}

func TestTaskAdaptorFetchesUnifiedJobs(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		paths = append(paths, request.URL.Path)
		assert.Equal(t, "Bearer upstream-key", request.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"job_1","status":"queued","progress":0}`))
	}))
	defer server.Close()

	adaptor := &TaskAdaptor{}
	for _, action := range []string{ActionDepth, ActionMedia} {
		response, err := adaptor.FetchTask(server.URL, "upstream-key", &model.Task{
			Action:      action,
			PrivateData: model.TaskPrivateData{UpstreamTaskID: "job_1"},
		}, "")
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
	}
	assert.Equal(t, []string{"/v1/jobs/job_1", "/v1/jobs/job_1"}, paths)

	_, err := adaptor.FetchTask(server.URL, "upstream-key", &model.Task{Action: ActionDepth}, "")
	require.Error(t, err)
	_, err = adaptor.FetchTask(server.URL, "upstream-key", &model.Task{
		Action:      "unknown",
		PrivateData: model.TaskPrivateData{UpstreamTaskID: "job_1"},
	}, "")
	require.Error(t, err)
}

func TestTaskAdaptorMetadataAndIdentity(t *testing.T) {
	adaptor := &TaskAdaptor{}
	assert.Equal(t, "depthmedia", adaptor.GetChannelName())
	assert.ElementsMatch(t, supportedModels, adaptor.GetModelList())

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := newTestRelayInfo("https://modal.example.com", "key", ActionDepth)
	adaptor.Init(info)
	_, err := adaptor.BuildRequestBody(c, info)
	require.Error(t, err)

	c.Set("task_request", "wrong type")
	_, err = adaptor.BuildRequestBody(c, info)
	require.Error(t, err)

	response := &http.Response{Body: io.NopCloser(bytes.NewBufferString(`{"status":"queued"}`))}
	_, taskErr := adaptor.ParseResponse(c, response, info)
	require.NotNil(t, taskErr)
}

func TestTaskAdaptorParsesLifecycle(t *testing.T) {
	adaptor := &TaskAdaptor{}

	queued, err := adaptor.ParseTaskResult(nil, nil, []byte(`{"id":"job_1","status":"queued","progress":0}`))
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusQueued, queued.Status)
	assert.Equal(t, "0%", queued.Progress)

	completed, err := adaptor.ParseTaskResult(nil, nil, []byte(`{"id":"job_1","status":"completed","progress":100,"result_url":"https://cdn.example.com/result.webp"}`))
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSuccess, completed.Status)
	assert.Equal(t, "https://cdn.example.com/result.webp", completed.Url)

	failed, err := adaptor.ParseTaskResult(nil, nil, []byte(`{"id":"job_1","status":"failed","error":"worker failed"}`))
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusFailure, failed.Status)
	assert.Equal(t, "worker failed", failed.Reason)

	_, err = adaptor.ParseTaskResult(nil, nil, []byte(`{"id":"job_1","status":"mystery"}`))
	require.Error(t, err)
	_, err = adaptor.ParseTaskResult(nil, nil, []byte(`not-json`))
	require.Error(t, err)
}

func TestTaskAdaptorEstimatesMaximumDepthVideoDuration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	adaptor := &TaskAdaptor{}

	depthInfo := newTestRelayInfo("https://modal.example.com", "key", ActionDepth)
	depthInfo.OriginModelName = ModelDepthVideo
	assert.Equal(t, map[string]float64{"seconds": 600}, adaptor.EstimateBilling(c, depthInfo))

	imageInfo := newTestRelayInfo("https://modal.example.com", "key", ActionMedia)
	imageInfo.OriginModelName = ModelUpscaleFast2X
	assert.Nil(t, adaptor.EstimateBilling(c, imageInfo))

	subtitleInfo := newTestRelayInfo("https://modal.example.com", "key", ActionMedia)
	subtitleInfo.OriginModelName = ModelSubtitleRemove
	assert.Equal(t, map[string]float64{"seconds": 600}, adaptor.EstimateBilling(c, subtitleInfo))

	videoUpscaleInfo := newTestRelayInfo("https://modal.example.com", "key", ActionMedia)
	videoUpscaleInfo.OriginModelName = ModelVideoUpscaleQuality2X
	assert.Equal(t, map[string]float64{"seconds": 600}, adaptor.EstimateBilling(c, videoUpscaleInfo))

	videoBackgroundInfo := newTestRelayInfo("https://modal.example.com", "key", ActionMedia)
	videoBackgroundInfo.OriginModelName = ModelVideoBackgroundQuality
	assert.Equal(t, map[string]float64{"seconds": 60}, adaptor.EstimateBilling(c, videoBackgroundInfo))
}

func TestTaskAdaptorBillsVideoUpscaleByVerifiedSourceDuration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/video/generations",
		strings.NewReader(`{"model":"video-upscale-quality-4x","image":"https://cdn.example.com/input.mp4","metadata":{"operation":"video_upscale","quality":"quality","scale":4,"format":"mp4"}}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")
	info := newTestRelayInfo("https://modal.example.com", "key", "")
	info.OriginModelName = ModelVideoUpscaleQuality4X
	adaptor := &TaskAdaptor{
		videoDurationResolver: func(_ context.Context, sourceURL string) (float64, error) {
			assert.Equal(t, "https://cdn.example.com/input.mp4", sourceURL)
			return 9.2, nil
		},
	}
	adaptor.Init(info)

	require.Nil(t, adaptor.ValidateRequestAndSetAction(c, info))
	request, err := relaycommon.GetTaskRequest(c)
	require.NoError(t, err)
	assert.Equal(t, 10, request.Duration)
	assert.Equal(t, map[string]float64{"seconds": 10}, adaptor.EstimateBilling(c, info))
}

func TestProbeRemoteMP4Duration(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       []byte
		want       float64
		wantError  string
	}{
		{name: "reads movie header", statusCode: http.StatusOK, body: testMP4DurationBytes(1000, 9200), want: 9.2},
		{name: "rejects upstream error", statusCode: http.StatusNotFound, wantError: "HTTP 404"},
		{name: "rejects malformed mp4", statusCode: http.StatusOK, body: []byte("not-an-mp4"), wantError: "duration is invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write(tt.body)
			}))
			defer server.Close()

			duration, err := probeRemoteMP4Duration(context.Background(), server.URL+"/input.mp4", server.Client())
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			assert.InDelta(t, tt.want, duration, 0.0001)
		})
	}
}

func TestProbeRemoteMP4DurationRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "134217729")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	_, err := probeRemoteMP4Duration(context.Background(), server.URL+"/input.mp4", server.Client())
	require.ErrorContains(t, err, "duration probe limit")
}

func TestTaskAdaptorRejectsVideoUpscaleWhenSourceDurationCannotBeVerified(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name     string
		duration float64
		err      error
	}{
		{name: "probe failed", err: assert.AnError},
		{name: "duration exceeds upstream limit", duration: 600.1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(
				http.MethodPost,
				"/v1/video/generations",
				strings.NewReader(`{"model":"video-upscale-quality-2x","image":"https://cdn.example.com/input.mp4","metadata":{"operation":"video_upscale","quality":"quality","scale":2,"format":"mp4"}}`),
			)
			c.Request.Header.Set("Content-Type", "application/json")
			info := newTestRelayInfo("https://modal.example.com", "key", "")
			adaptor := &TaskAdaptor{
				videoDurationResolver: func(context.Context, string) (float64, error) {
					return tt.duration, tt.err
				},
			}
			adaptor.Init(info)

			taskErr := adaptor.ValidateRequestAndSetAction(c, info)
			require.NotNil(t, taskErr)
			assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
		})
	}
}

func TestTaskAdaptorReconcilesDepthVideoToActualDuration(t *testing.T) {
	adaptor := &TaskAdaptor{}
	task := &model.Task{
		Action: ActionDepth,
		Data: []byte(
			`{"id":"job_1","status":"completed","progress":100,"fps":30,"frames":299}`,
		),
		PrivateData: model.TaskPrivateData{
			BillingContext: &model.TaskBillingContext{
				ModelPrice:      0.002,
				GroupRatio:      0.5,
				OriginModelName: ModelDepthVideo,
			},
		},
	}

	quota := adaptor.AdjustBillingOnComplete(task, &relaycommon.TaskInfo{
		Status: model.TaskStatusSuccess,
	})

	assert.Equal(t, 5000, quota)
}

func TestTaskAdaptorKeepsPrechargeWhenActualDurationIsUnavailable(t *testing.T) {
	adaptor := &TaskAdaptor{}
	task := &model.Task{
		Action: ActionDepth,
		Data:   []byte(`{"id":"job_1","status":"completed","progress":100}`),
		PrivateData: model.TaskPrivateData{
			BillingContext: &model.TaskBillingContext{
				ModelPrice:      0.002,
				GroupRatio:      1,
				OriginModelName: ModelDepthVideo,
			},
		},
	}

	assert.Zero(t, adaptor.AdjustBillingOnComplete(task, &relaycommon.TaskInfo{
		Status: model.TaskStatusSuccess,
	}))
}

func TestTaskAdaptorCapsReportedDurationAtMaximum(t *testing.T) {
	adaptor := &TaskAdaptor{}
	task := &model.Task{
		Action: ActionDepth,
		Data: []byte(
			`{"id":"job_1","status":"completed","progress":100,"fps":1,"frames":1000}`,
		),
		PrivateData: model.TaskPrivateData{
			BillingContext: &model.TaskBillingContext{
				ModelPrice:      0.002,
				GroupRatio:      1,
				OriginModelName: ModelDepthVideo,
			},
		},
	}

	quota := adaptor.AdjustBillingOnComplete(task, &relaycommon.TaskInfo{
		Status: model.TaskStatusSuccess,
	})

	assert.Equal(t, 600000, quota)
}

func TestTaskAdaptorReconcilesSubtitleRemovalToActualDuration(t *testing.T) {
	adaptor := &TaskAdaptor{}
	task := &model.Task{
		Action: ActionMedia,
		Data: []byte(
			`{"id":"job_1","status":"completed","progress":100,"fps":24,"frames":73}`,
		),
		PrivateData: model.TaskPrivateData{
			BillingContext: &model.TaskBillingContext{
				ModelPrice:      0.02,
				GroupRatio:      1,
				OriginModelName: ModelSubtitleRemove,
			},
		},
	}

	quota := adaptor.AdjustBillingOnComplete(task, &relaycommon.TaskInfo{
		Status: model.TaskStatusSuccess,
	})

	assert.Equal(t, 40000, quota)
}

func TestTaskAdaptorReconcilesVideoUpscaleToActualDuration(t *testing.T) {
	adaptor := &TaskAdaptor{}
	task := &model.Task{
		Action: ActionMedia,
		Data:   []byte(`{"id":"job_1","status":"completed","progress":100,"fps":24,"frames":73}`),
		PrivateData: model.TaskPrivateData{
			BillingContext: &model.TaskBillingContext{
				ModelPrice:      0.03,
				GroupRatio:      1,
				OriginModelName: ModelVideoUpscaleQuality2X,
			},
		},
	}

	quota := adaptor.AdjustBillingOnComplete(task, &relaycommon.TaskInfo{
		Status: model.TaskStatusSuccess,
	})

	assert.Equal(t, 60000, quota)
}

func TestTaskAdaptorCapsVideoBackgroundDurationAtUpstreamLimit(t *testing.T) {
	adaptor := &TaskAdaptor{}
	task := &model.Task{
		Action: ActionMedia,
		Data:   []byte(`{"id":"job_1","status":"completed","progress":100,"fps":1,"frames":1000}`),
		PrivateData: model.TaskPrivateData{
			BillingContext: &model.TaskBillingContext{
				ModelPrice:      0.02,
				GroupRatio:      1,
				OriginModelName: ModelVideoBackgroundQuality,
			},
		},
	}

	quota := adaptor.AdjustBillingOnComplete(task, &relaycommon.TaskInfo{
		Status: model.TaskStatusSuccess,
	})

	assert.Equal(t, 600000, quota)
}
