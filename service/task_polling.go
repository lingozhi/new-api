package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"

	"github.com/MoeForge/moego/ojson"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/samber/lo"
	"golang.org/x/sync/singleflight"
)

// TaskPollingAdaptor 定义轮询所需的最小适配器接口，避免 service -> relay 的循环依赖
type TaskPollingAdaptor interface {
	Init(info *relaycommon.RelayInfo)
	FetchTask(baseURL string, key string, task *model.Task, proxy string) (*http.Response, error)
	ParseTaskResult(task *model.Task, resp *http.Response, body []byte) (*relaycommon.TaskInfo, error)
	// AdjustBillingOnComplete 在任务到达终态（成功/失败）时由轮询循环调用。
	// 返回正数触发差额结算（补扣/退还），返回 0 保持预扣费金额不变。
	AdjustBillingOnComplete(task *model.Task, taskResult *relaycommon.TaskInfo) int
}

type contextTaskPollingAdaptor interface {
	FetchTaskWithContext(ctx context.Context, baseURL, key string, body map[string]any, proxy string) (*http.Response, error)
}

type taskResultSanitizer interface {
	SanitizeTaskResult(body []byte) []byte
}

type actionTaskResultParser interface {
	ParseTaskResultForAction(body []byte, action string) (*relaycommon.TaskInfo, error)
}

type actionTaskResultSanitizer interface {
	SanitizeTaskResultForAction(body []byte, action string) []byte
}

type taskFailureRefundPolicy interface {
	ShouldRefundTaskFailure(task *model.Task, taskResult *relaycommon.TaskInfo) bool
}

type taskSuccessValidator interface {
	ValidateTaskSuccess(ctx context.Context, task *model.Task, taskResult *relaycommon.TaskInfo) error
}

type temporaryTaskError interface {
	Temporary() bool
}

type BatchTaskPollingAdaptor interface {
	TaskPollingAdaptor
	FetchMode() string
	FetchBatchTasks(baseURL, key string, tasks []*model.Task, proxy string) (*http.Response, error)
	ParseBatchResult(tasks []*model.Task, resp *http.Response, body []byte) (map[string]*BatchTaskResult, error)
}

const (
	taskSubmissionReservationTimeout = 3 * time.Minute
	taskSubmissionCheckpointTimeout  = 10 * time.Minute

	pollClassOK           = "ok"
	pollClassOtherClient  = "other_client"
	pollClassNotFound     = "not_found"
	pollClassAuth         = "auth"
	pollClassTransient    = "transient"
	pollClassUnrecognized = "unrecognized"
	pollClassHookError    = "hook_error"
	pollClassTransport    = "transport_error"
)

type BatchTaskResult struct {
	TaskInfo   relaycommon.TaskInfo
	Action     string
	SubmitTime int64
	StartTime  int64
	FinishTime int64
	Data       any
}

// GetTaskAdaptorFunc 由 main 包注入，用于获取指定平台的任务适配器。
// 打破 service -> relay -> relay/channel -> service 的循环依赖。
var GetTaskAdaptorFunc func(platform constant.TaskPlatform) TaskPollingAdaptor

// ReportTaskFunc is injected by main: it hands a task that reached its final
// state to the request plugins' report hooks (requestplugin.ReportTask).
var ReportTaskFunc func(task *model.Task)

var taskPollOnceGroup singleflight.Group

// reportFinalTask reports a task once, after its final state is stored and
// settled. A task no instance may report costs nothing.
func reportFinalTask(task *model.Task) {
	if ReportTaskFunc != nil && task.PrivateData.RequestPlugins != nil {
		ReportTaskFunc(task)
	}
}

// reportFailedTasks reports tasks failed in one bulk update with reason.
func reportFailedTasks(tasks []*model.Task, reason string) {
	now := time.Now().Unix()
	for _, task := range tasks {
		if task == nil || task.PrivateData.RequestPlugins == nil {
			continue
		}
		task.Status, task.Progress, task.FailReason = model.TaskStatusFailure, "100%", reason
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		reportFinalTask(task)
	}
}

func failTasksWithRefund(ctx context.Context, tasks []*model.Task, reason string) error {
	var combinedErr error
	now := time.Now().Unix()
	for _, task := range tasks {
		if task == nil || task.Status == model.TaskStatusFailure || task.Status == model.TaskStatusSuccess {
			continue
		}
		oldStatus := task.Status
		origQuota := task.Quota
		task.Status = model.TaskStatusFailure
		task.Progress = taskcommon.ProgressComplete
		task.FailReason = reason
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		if taskIsSubscription(task) {
			won, err := task.UpdateWithStatus(oldStatus)
			if err != nil {
				combinedErr = errors.Join(combinedErr, fmt.Errorf("fail task %s: %w", task.TaskID, err))
				continue
			}
			if won {
				if origQuota != 0 {
					RefundTaskQuota(ctx, task, reason)
				}
				reportFinalTask(task)
			}
			continue
		}
		phase := ""
		usageDelta := int64(0)
		if origQuota != 0 {
			phase = model.BillingAdjustmentPhaseTaskRefund
			usageDelta = -int64(origQuota)
			task.Quota = 0
		}
		won, err := commitTaskTransitionWithBilling(ctx, task, oldStatus, phase, usageDelta)
		if err != nil {
			task.Quota = origQuota
			combinedErr = errors.Join(combinedErr, fmt.Errorf("fail task %s: %w", task.TaskID, err))
			continue
		}
		if won {
			if origQuota != 0 {
				recordTaskQuotaRefund(task, origQuota, reason)
			}
			reportFinalTask(task)
		}
	}
	return combinedErr
}

// FailTaskWithRefund atomically moves one persisted asynchronous task to a
// terminal failure and records its refund adjustments in the same transaction.
func FailTaskWithRefund(ctx context.Context, task *model.Task, reason string) error {
	return failTasksWithRefund(ctx, []*model.Task{task}, reason)
}

func failTasksWithoutRefund(ctx context.Context, tasks []*model.Task, reason string) error {
	var combinedErr error
	now := time.Now().Unix()
	for _, task := range tasks {
		if task == nil || task.Status == model.TaskStatusFailure || task.Status == model.TaskStatusSuccess {
			continue
		}
		oldStatus := task.Status
		if task.Platform == constant.TaskPlatformAutoDL && oldStatus == model.TaskStatusCheckpointPending {
			if err := model.ArmPreparedTaskWebhook(task.TaskID); err != nil {
				combinedErr = errors.Join(combinedErr, fmt.Errorf("arm callback before failing ambiguous task %s: %w", task.TaskID, err))
				continue
			}
		}
		task.Status = model.TaskStatusFailure
		task.Progress = taskcommon.ProgressComplete
		task.FailReason = reason
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		won, err := task.UpdateWithStatus(oldStatus)
		if err != nil {
			combinedErr = errors.Join(combinedErr, fmt.Errorf("fail task %s without refund: %w", task.TaskID, err))
			continue
		}
		if !won {
			logger.LogWarn(ctx, common.LogText("Task %s already transitioned, skip ambiguous submission terminalization", task.TaskID))
			continue
		}
		reportFinalTask(task)
	}
	return combinedErr
}

// sweepStaleTaskSubmissionReservations refunds AutoDL submissions that never
// reached the provider-call fence. The reservation row owns every debit, so a
// crash before or during pre-consume remains exactly-once recoverable.
func sweepStaleTaskSubmissionReservations(ctx context.Context) {
	cutoff := time.Now().Add(-taskSubmissionReservationTimeout).Unix()
	taskIDs := model.GetStalePreparedTaskBillingReservationIDs(constant.TaskPlatformAutoDL, cutoff, 100)
	if len(taskIDs) == 0 {
		return
	}
	recovered := 0
	for _, taskID := range taskIDs {
		if ctx.Err() != nil {
			return
		}
		applied, err := model.RefundTaskBillingReservation(taskID, "视频生成任务提交未开始，已退款")
		if err != nil {
			logger.LogError(ctx, fmt.Sprintf("sweep stale AutoDL submission reservation %s: %v", taskID, err))
			continue
		}
		if applied {
			recovered++
		}
	}
	if recovered > 0 {
		logger.LogInfo(ctx, fmt.Sprintf("swept %d stale AutoDL submission reservation(s)", recovered))
	}
}

// sweepPendingTaskSubmissionRefunds retries explicit provider rejections whose
// durable refund could not finish in the request that observed the rejection.
func sweepPendingTaskSubmissionRefunds(ctx context.Context) {
	tasks := model.GetPendingTaskSubmissionRefunds(constant.TaskPlatformAutoDL, 100)
	for _, task := range tasks {
		reason := task.ProviderError
		if reason == "" {
			reason = "Generation request was rejected"
		}
		if err := failTasksWithRefund(ctx, []*model.Task{task}, reason); err != nil {
			logger.LogError(ctx, fmt.Sprintf("retry rejected AutoDL submission refund for task %s: %v", task.TaskID, err))
		}
	}
}

// sweepStaleTaskSubmissionCheckpoints resolves the only safe recovery state
// after a crash between an asynchronous provider call and response persistence.
// The upstream outcome is ambiguous and AutoDL has no provider idempotency key,
// so the task is terminalized without an automatic refund. Refunding here would
// let a caller repeatedly disconnect after dispatch while the gateway absorbs
// every accepted provider job.
func sweepStaleTaskSubmissionCheckpoints(ctx context.Context) {
	cutoff := time.Now().Add(-taskSubmissionCheckpointTimeout).Unix()
	tasks := model.GetStaleTaskSubmissionCheckpoints(constant.TaskPlatformAutoDL, cutoff, 100)
	if len(tasks) == 0 {
		return
	}
	reason := "视频生成任务提交结果不确定，已停止重试；为避免重复生成未自动退款"
	if err := failTasksWithoutRefund(ctx, tasks, reason); err != nil {
		logger.LogError(ctx, fmt.Sprintf("sweep stale AutoDL submission checkpoints: %v", err))
		return
	}
	logger.LogInfo(ctx, fmt.Sprintf("swept %d stale AutoDL submission checkpoint(s)", len(tasks)))
}

// sweepTimedOutTasks 在主轮询之前独立清理超时任务。
// 每次最多处理 100 条，剩余的下个周期继续处理。
// 使用 per-task CAS (UpdateWithStatus) 防止覆盖被正常轮询已推进的任务。
func sweepTimedOutTasks(ctx context.Context) {
	if constant.TaskTimeoutMinutes <= 0 {
		return
	}
	cutoff := time.Now().Unix() - int64(constant.TaskTimeoutMinutes)*60
	tasks := model.GetTimedOutUnfinishedTasks(cutoff, 100)
	if len(tasks) == 0 {
		return
	}

	reason := "Task timed out"
	legacyReason := "Task timed out (a task left by the old system is not refunded; contact the administrator)"
	now := time.Now().Unix()
	timedOutCount := 0

	for _, task := range tasks {
		isLegacy := task.SubmitTime > 0 && task.SubmitTime < model.TaskRefundLegacyCutoff
		isAmbiguousAutoDL := task.Platform == constant.TaskPlatformAutoDL

		oldStatus := task.Status
		origQuota := task.Quota
		task.Status = model.TaskStatusFailure
		task.Progress = "100%"
		task.FinishTime = now
		if isLegacy {
			task.FailReason = legacyReason
			// 旧系统任务明确不退款，随终态 CAS 一并清掉 quota，
			// 避免留下可再次退款的计费状态。
			task.Quota = 0
		} else if isAmbiguousAutoDL {
			task.FailReason = fmt.Sprintf("视频生成任务轮询超时（%d分钟）；服务端结果不确定，未自动退款", constant.TaskTimeoutMinutes)
		} else {
			task.FailReason = reason
		}
		if isAmbiguousAutoDL && !isLegacy {
			won, err := task.UpdateWithStatus(oldStatus)
			if err != nil {
				logger.LogError(ctx, common.LogText("sweepTimedOutTasks CAS update error for task %s: %v", task.TaskID, err))
				continue
			}
			if !won {
				logger.LogInfo(ctx, common.LogText("sweepTimedOutTasks: task %s already transitioned, skip", task.TaskID))
				continue
			}
			timedOutCount++
			reportFinalTask(task)
			continue
		}

		if taskIsSubscription(task) {
			won, err := task.UpdateWithStatus(oldStatus)
			if err != nil {
				logger.LogError(ctx, common.LogText("sweepTimedOutTasks CAS update error for task %s: %v", task.TaskID, err))
				continue
			}
			if !won {
				logger.LogInfo(ctx, common.LogText("sweepTimedOutTasks: task %s already transitioned, skip", task.TaskID))
				continue
			}
			timedOutCount++
			if !isLegacy && origQuota != 0 {
				RefundTaskQuota(ctx, task, reason)
			}
			reportFinalTask(task)
			continue
		}

		phase := ""
		usageDelta := int64(0)
		if !isLegacy && origQuota != 0 {
			phase = model.BillingAdjustmentPhaseTaskRefund
			usageDelta = -int64(origQuota)
			task.Quota = 0
		}
		won, err := commitTaskTransitionWithBilling(ctx, task, oldStatus, phase, usageDelta)
		if err != nil {
			task.Quota = origQuota
			logger.LogError(ctx, common.LogText("sweepTimedOutTasks CAS update error for task %s: %v", task.TaskID, err))
			continue
		}
		if !won {
			logger.LogInfo(ctx, common.LogText("sweepTimedOutTasks: task %s already transitioned, skip", task.TaskID))
			continue
		}
		timedOutCount++
		if !isLegacy && origQuota != 0 {
			recordTaskQuotaRefund(task, origQuota, reason)
		}
		reportFinalTask(task)
	}

	if timedOutCount > 0 {
		logger.LogInfo(ctx, common.LogText("sweepTimedOutTasks: timed out %d tasks", timedOutCount))
	}
}

// TaskPollSummary is the result recorded on an async_task_poll system task row,
// summarizing one polling pass.
type TaskPollSummary struct {
	UnfinishedTasks  int `json:"unfinished_tasks"`
	PlatformsScanned int `json:"platforms_scanned"`
	NullTasksFailed  int `json:"null_tasks_failed"`
	PlatformFailures int `json:"platform_failures"`
}

// RunTaskPollingOnce performs one async-task (Suno/video) polling pass
// synchronously. It honors ctx cancellation (the system-task runner cancels it
// when the lease is lost) and, when report is non-nil, reports progress as
// (processedPlatforms, totalPlatforms). It returns immediately if the task
// adaptor factory has not been wired yet, to avoid a nil call during startup.
func RunTaskPollingOnce(ctx context.Context, report func(processed, total int)) (TaskPollSummary, error) {
	summary := TaskPollSummary{}
	if GetTaskAdaptorFunc == nil {
		return summary, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	common.SysLog(common.LogText("task progress polling started"))
	sweepStaleTaskSubmissionReservations(ctx)
	sweepPendingTaskSubmissionRefunds(ctx)
	sweepStaleTaskSubmissionCheckpoints(ctx)
	sweepTimedOutTasks(ctx)
	allTasks := model.GetAllUnFinishSyncTasks(constant.TaskQueryLimit)
	summary.UnfinishedTasks = len(allTasks)
	platformTask := make(map[constant.TaskPlatform][]*model.Task)
	for _, t := range allTasks {
		platformTask[t.Platform] = append(platformTask[t.Platform], t)
	}

	totalPlatforms := len(platformTask)
	processedPlatforms := 0
	var runErr error
	for platform, tasks := range platformTask {
		if ctx.Err() != nil {
			break
		}
		if report != nil {
			report(processedPlatforms, totalPlatforms)
		}
		processedPlatforms++
		if len(tasks) == 0 {
			continue
		}
		summary.PlatformsScanned++
		taskChannelM := make(map[int][]string)
		taskM := make(map[string]*model.Task)
		nullTaskIds := make([]int64, 0)
		var nullTasks []*model.Task
		for _, task := range tasks {
			upstreamID := task.GetUpstreamTaskID()
			if upstreamID == "" {
				// 统计失败的未完成任务
				nullTaskIds = append(nullTaskIds, task.ID)
				nullTasks = append(nullTasks, task)
				continue
			}
			taskM[taskPollingMapKey(task.ChannelId, upstreamID)] = task
			taskChannelM[task.ChannelId] = append(taskChannelM[task.ChannelId], upstreamID)
		}
		if len(nullTasks) > 0 {
			summary.NullTasksFailed += len(nullTasks)
			refundableTasks := make([]*model.Task, 0, len(nullTasks))
			ambiguousAutoDLTasks := make([]*model.Task, 0, len(nullTasks))
			for _, task := range nullTasks {
				if task.Platform == constant.TaskPlatformAutoDL {
					ambiguousAutoDLTasks = append(ambiguousAutoDLTasks, task)
				} else {
					refundableTasks = append(refundableTasks, task)
				}
			}
			err := failTasksWithRefund(ctx, refundableTasks, "upstream task id is missing")
			err = errors.Join(err, failTasksWithoutRefund(ctx, ambiguousAutoDLTasks, "Generation task id is missing; no automatic refund was issued"))
			if err != nil {
				logger.LogError(ctx, common.LogText("Fix null task_id task error: %v", err))
				runErr = errors.Join(runErr, fmt.Errorf("fail tasks without upstream IDs for platform %s: %w", platform, err))
			} else {
				logger.LogInfo(ctx, common.LogText("Fix null task_id task success: %v", nullTaskIds))
			}
		}
		if len(taskChannelM) == 0 {
			continue
		}

		if err := DispatchPlatformUpdate(ctx, platform, taskChannelM, taskM); err != nil {
			summary.PlatformFailures++
			runErr = errors.Join(runErr, fmt.Errorf("poll platform %s: %w", platform, err))
		}
	}
	if report != nil && ctx.Err() == nil {
		report(totalPlatforms, totalPlatforms)
	}
	common.SysLog(common.LogText("task progress polling finished"))
	return summary, errors.Join(runErr, ctx.Err())
}

func taskPollingMapKey(channelID int, upstreamTaskID string) string {
	return fmt.Sprintf("%d\x00%s", channelID, upstreamTaskID)
}

func taskFromPollingMap(taskM map[string]*model.Task, channelID int, upstreamTaskID string) *model.Task {
	if task := taskM[taskPollingMapKey(channelID, upstreamTaskID)]; task != nil {
		return task
	}
	// Keep direct-call compatibility for focused tests and legacy internal
	// callers that pass a channel-local map.
	return taskM[upstreamTaskID]
}

// DispatchPlatformUpdate 按平台分发轮询更新
func DispatchPlatformUpdate(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if platform == constant.TaskPlatformMidjourney {
		// MJ 轮询由其自身处理，这里预留入口
		return nil
	}
	adaptor := GetTaskAdaptorFunc(platform)
	if batchAdaptor, ok := adaptor.(BatchTaskPollingAdaptor); ok && batchAdaptor.FetchMode() == "batch" {
		if err := UpdateBatchTasks(ctx, batchAdaptor, taskChannelM, taskM); err != nil {
			common.SysLog(common.LogText("UpdateBatchTasks fail: %s", err))
			return err
		}
		return nil
	}
	if err := UpdateVideoTasks(ctx, platform, taskChannelM, taskM); err != nil {
		common.SysLog(common.LogText("UpdateVideoTasks fail: %s", err))
		return err
	}
	return nil
}

func UpdateBatchTasks(ctx context.Context, adaptor BatchTaskPollingAdaptor, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	var combinedErr error
	for channelId, taskIds := range taskChannelM {
		if ctx.Err() != nil {
			return errors.Join(combinedErr, ctx.Err())
		}
		err := updateBatchTasks(ctx, adaptor, channelId, taskIds, taskM)
		if err != nil {
			logger.LogError(ctx, common.LogText("channel #%d failed to update async tasks: %s", channelId, err.Error()))
			combinedErr = errors.Join(combinedErr, fmt.Errorf("channel %d: %w", channelId, err))
		}
	}
	return combinedErr
}

func updateBatchTasks(ctx context.Context, adaptor BatchTaskPollingAdaptor, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, common.LogText("channel #%d has %d unfinished tasks", channelId, len(taskIds)))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(taskIds) == 0 {
		return nil
	}
	ch, err := model.CacheGetChannel(channelId)
	if err != nil {
		common.SysLog(common.LogText("CacheGetChannel: %v", err))
		failedTasks := make([]*model.Task, 0, len(taskIds))
		for _, upstreamID := range taskIds {
			if t := taskFromPollingMap(taskM, channelId, upstreamID); t != nil {
				failedTasks = append(failedTasks, t)
			}
		}
		billingErr := failTasksWithRefund(ctx, failedTasks, "Failed to get the channel information. Please contact the administrator")
		if billingErr != nil {
			common.SysLog(common.LogText("UpdateSunoTask error: %v", billingErr))
		}
		return errors.Join(err, billingErr)
	}
	proxy := ch.GetSetting().Proxy
	baseURL := ch.GetBaseURL()
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(ch.Type)
	}
	tasks := make([]*model.Task, 0, len(taskIds))
	for _, upstreamID := range taskIds {
		if task := taskFromPollingMap(taskM, channelId, upstreamID); task != nil {
			tasks = append(tasks, task)
		}
	}
	// The channel type tells plugin adaptors whether the upstream is another
	// New API gateway, the same signal submission derives from the request.
	info := &relaycommon.RelayInfo{}
	info.ChannelMeta = &relaycommon.ChannelMeta{
		ChannelType:          ch.Type,
		ChannelId:            ch.Id,
		ChannelBaseUrl:       baseURL,
		ChannelSetting:       ch.GetSetting(),
		ChannelOtherSettings: ch.GetOtherSettings(),
		HeadersOverride:      ch.GetHeaderOverride(),
	}
	info.ApiKey = ch.Key
	adaptor.Init(info)
	// A batch query carries one credential, so it holds only the tasks one
	// credential account submitted: another account's answer could report a
	// finished task missing and refund it.
	var accounts []string
	batches := make(map[string][]*model.Task)
	for _, task := range tasks {
		account := task.PrivateData.CredentialAccount
		if _, ok := batches[account]; !ok {
			accounts = append(accounts, account)
		}
		batches[account] = append(batches[account], task)
	}
	var errs []error
	for _, account := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := pollTaskBatch(ctx, adaptor, channelId, baseURL, ch.Key, proxy, batches[account]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// pollTaskBatch sends one batch query for tasks and applies the results it
// returns for them.
func pollTaskBatch(ctx context.Context, adaptor BatchTaskPollingAdaptor, channelId int, baseURL, key, proxy string, tasks []*model.Task) error {
	resp, err := adaptor.FetchBatchTasks(baseURL, key, tasks, proxy)
	if err != nil {
		common.SysLog(common.LogText("Get Task Do req error: %v", err))
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassTransport, 0, err.Error())
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		common.SysLog(common.LogText("Get Suno Task parse body error: %v", err))
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassTransport, resp.StatusCode, err.Error())
	}
	switch classifyPollHTTP(resp.StatusCode) {
	case pollClassNotFound:
		for _, task := range tasks {
			if task != nil {
				logger.LogWarn(ctx, common.LogText("task %s poll %s (failures=%d, http=%d): %s", task.TaskID, pollClassNotFound, task.PrivateData.PollFailures, resp.StatusCode, unrecognizedPollDetail("", responseBody)))
			}
		}
		return failTasksFromPoll(ctx, adaptor, tasks, "Upstream task not found")
	case pollClassAuth:
		logger.LogWarn(ctx, common.LogText("task poll auth failure channel_id=%d http=%d", channelId, resp.StatusCode))
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassAuth, resp.StatusCode, "")
	case pollClassTransient:
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassTransient, resp.StatusCode, "")
	}
	responseItems, err := adaptor.ParseBatchResult(tasks, resp, responseBody)
	if err != nil {
		return recordPollFailureForTasks(ctx, adaptor, tasks, pollClassHookError, resp.StatusCode, err.Error())
	}
	batch := make(map[string]*model.Task, len(tasks))
	for _, task := range tasks {
		batch[task.GetUpstreamTaskID()] = task
	}
	for upstreamID, responseItem := range responseItems {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		task := batch[upstreamID]
		if task == nil {
			logger.LogWarn(ctx, common.LogText("Batch task response ignored: unknown task_id=%s", upstreamID))
			continue
		}
		snap := task.Snapshot()
		httpClass := classifyPollHTTP(resp.StatusCode)
		parsedStatus := model.TaskStatus(responseItem.TaskInfo.Status)
		if parsedStatus == model.TaskStatusUnknown || parsedStatus == "" || !knownPollStatus(parsedStatus) {
			if err := recordPollFailure(ctx, adaptor, task, snap.Status, pollClassUnrecognized, resp.StatusCode, responseItem.TaskInfo.Reason); err != nil {
				common.SysLog(common.LogText("UpdateSunoTask task error: %s", err.Error()))
			}
			continue
		}
		if httpClass == pollClassOtherClient && isNonTerminalPollStatus(parsedStatus) {
			if err := recordPollFailure(ctx, adaptor, task, snap.Status, pollClassUnrecognized, resp.StatusCode, responseItem.TaskInfo.Reason); err != nil {
				common.SysLog(common.LogText("UpdateSunoTask task error: %s", err.Error()))
			}
			continue
		}
		if isNonTerminalPollStatus(parsedStatus) {
			task.PrivateData.PollFailures = 0
		}
		if len(responseItem.TaskInfo.PluginState) > 0 {
			task.PrivateData.PluginState = responseItem.TaskInfo.PluginState
		}
		task.Status = lo.If(parsedStatus != "", parsedStatus).Else(task.Status)
		task.FailReason = lo.If(responseItem.TaskInfo.Reason != "", responseItem.TaskInfo.Reason).Else(task.FailReason)
		task.SubmitTime = lo.If(responseItem.SubmitTime != 0, responseItem.SubmitTime).Else(task.SubmitTime)
		task.StartTime = lo.If(responseItem.StartTime != 0, responseItem.StartTime).Else(task.StartTime)
		task.FinishTime = lo.If(responseItem.FinishTime != 0, responseItem.FinishTime).Else(task.FinishTime)
		if responseItem.TaskInfo.Progress != "" {
			task.Progress = responseItem.TaskInfo.Progress
		}
		if responseItem.TaskInfo.Reason != "" || task.Status == model.TaskStatusFailure {
			logger.LogInfo(ctx, common.LogText("%s failed: %s", task.TaskID, task.FailReason))
			task.Status = model.TaskStatusFailure
			task.Progress = "100%"
		}
		if responseItem.TaskInfo.Status == model.TaskStatusSuccess {
			task.Progress = "100%"
		}
		if responseItem.Data != nil {
			task.SetData(responseItem.Data)
		} else if task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure {
			logger.LogWarn(ctx, common.LogText(
				"Batch task %s reached terminal status without data; preserving existing task data",
				task.TaskID,
			))
		}
		if responseItem.TaskInfo.Url != "" {
			task.PrivateData.ResultURL = responseItem.TaskInfo.Url
		}

		isDone := task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure
		terminalTransition := isDone && snap.Status != task.Status
		if terminalTransition && task.Status == model.TaskStatusFailure && task.Quota != 0 && !taskIsSubscription(task) {
			origQuota := task.Quota
			task.Quota = 0
			won, updateErr := commitTaskTransitionWithBilling(ctx, task, snap.Status, model.BillingAdjustmentPhaseTaskRefund, -int64(origQuota))
			if updateErr != nil {
				task.Quota = origQuota
				common.SysLog(common.LogText("UpdateSunoTask task error: %s", updateErr.Error()))
				continue
			}
			if !won {
				logger.LogWarn(ctx, common.LogText("Batch task %s already transitioned by another process, skip billing", task.TaskID))
				continue
			}
			perfmetrics.RecordTaskResult(task, &responseItem.TaskInfo)
			recordTaskQuotaRefund(task, origQuota, task.FailReason)
			reportFinalTask(task)
			continue
		}

		won, updateErr := task.UpdateWithStatus(snap.Status)
		if updateErr != nil {
			common.SysLog(common.LogText("UpdateSunoTask task error: %s", updateErr.Error()))
			continue
		}
		if !won {
			logger.LogWarn(ctx, common.LogText("Batch task %s already transitioned by another process, skip billing", task.TaskID))
			continue
		}
		if terminalTransition {
			finalizeTerminalTask(ctx, adaptor, task, &responseItem.TaskInfo)
		}
	}
	return nil
}

// UpdateVideoTasks 按渠道更新所有视频任务
func UpdateVideoTasks(ctx context.Context, platform constant.TaskPlatform, taskChannelM map[int][]string, taskM map[string]*model.Task) error {
	channelIDs := make([]int, 0, len(taskChannelM))
	for channelID := range taskChannelM {
		channelIDs = append(channelIDs, channelID)
	}
	sort.Ints(channelIDs)

	var wg sync.WaitGroup
	errCh := make(chan error, len(channelIDs))
	for _, channelId := range channelIDs {
		taskIds := taskChannelM[channelId]
		if len(taskIds) == 0 {
			continue
		}
		taskIds = append([]string(nil), taskIds...)

		wg.Add(1)
		gopool.Go(func() {
			defer wg.Done()
			if err := updateVideoTasks(ctx, platform, channelId, taskIds, taskM); err != nil {
				logger.LogError(ctx, common.LogText("Channel #%d failed to update video async tasks: %s", channelId, common.MaskSensitiveInfo(err.Error())))
				errCh <- fmt.Errorf("channel %d: %w", channelId, err)
			}
		})
	}
	wg.Wait()
	close(errCh)
	var combinedErr error
	for err := range errCh {
		combinedErr = errors.Join(combinedErr, err)
	}
	return errors.Join(combinedErr, ctx.Err())
}

// PollTaskOnce refreshes one durable asynchronous task and returns its latest
// persisted state. Synchronous facades use this entry point so they share the
// same status CAS and billing transitions as the background poller.
func PollTaskOnce(ctx context.Context, task *model.Task) (*model.Task, error) {
	if task == nil || task.ID == 0 || task.TaskID == "" || task.Platform == "" {
		return nil, errors.New("persisted task is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	key := fmt.Sprintf("%s:%d:%s", task.Platform, task.ID, task.TaskID)
	value, err, _ := taskPollOnceGroup.Do(key, func() (any, error) {
		current, exists, loadErr := model.GetByOnlyTaskId(task.TaskID)
		if loadErr != nil {
			return nil, loadErr
		}
		if !exists || current == nil || current.ID != task.ID || current.UserId != task.UserId || current.Platform != task.Platform {
			return nil, errors.New("task no longer matches its durable identity")
		}
		if current.Status == model.TaskStatusSuccess || current.Status == model.TaskStatusFailure {
			return current, nil
		}
		if current.GetUpstreamTaskID() == "" {
			return current, nil
		}

		channel, channelErr := model.CacheGetChannel(current.ChannelId)
		if channelErr != nil {
			return nil, fmt.Errorf("get task channel %d: %w", current.ChannelId, channelErr)
		}
		if GetTaskAdaptorFunc == nil {
			return nil, errors.New("task adaptor factory is unavailable")
		}
		adaptor := GetTaskAdaptorFunc(current.Platform)
		if adaptor == nil {
			return nil, fmt.Errorf("task adaptor not found for platform %s", current.Platform)
		}

		upstreamID := current.GetUpstreamTaskID()
		tasks := map[string]*model.Task{
			taskPollingMapKey(current.ChannelId, upstreamID): current,
		}
		if pollErr := updateVideoSingleTask(ctx, adaptor, channel, upstreamID, tasks); pollErr != nil {
			return nil, pollErr
		}

		latest, exists, loadErr := model.GetByOnlyTaskId(task.TaskID)
		if loadErr != nil {
			return nil, loadErr
		}
		if !exists || latest == nil || latest.ID != task.ID || latest.UserId != task.UserId || latest.Platform != task.Platform {
			return nil, errors.New("task no longer matches its durable identity")
		}
		return latest, nil
	})
	if err != nil {
		return nil, err
	}
	latest, ok := value.(*model.Task)
	if !ok || latest == nil {
		return nil, errors.New("task poll returned an invalid result")
	}
	return latest, nil
}

func updateVideoTasks(ctx context.Context, platform constant.TaskPlatform, channelId int, taskIds []string, taskM map[string]*model.Task) error {
	logger.LogInfo(ctx, common.LogText("Channel #%d pending video tasks: %d", channelId, len(taskIds)))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(taskIds) == 0 {
		return nil
	}
	cacheGetChannel, err := model.CacheGetChannel(channelId)
	if err != nil {
		if platform == constant.TaskPlatformAutoDL {
			return fmt.Errorf("CacheGetChannel failed for AutoDL channel %d; provider outcome remains unknown: %w", channelId, err)
		}
		failedTasks := make([]*model.Task, 0, len(taskIds))
		for _, upstreamID := range taskIds {
			if t := taskFromPollingMap(taskM, channelId, upstreamID); t != nil {
				failedTasks = append(failedTasks, t)
			}
		}
		billingErr := failTasksWithRefund(ctx, failedTasks, "Failed to get the channel information. Please contact the administrator")
		if billingErr != nil {
			common.SysLog(common.LogText("UpdateVideoTask error: %v", billingErr))
		}
		return errors.Join(fmt.Errorf("CacheGetChannel failed: %w", err), billingErr)
	}
	adaptor := GetTaskAdaptorFunc(platform)
	if adaptor == nil {
		return fmt.Errorf("video adaptor not found")
	}
	disablePollingSleep := cacheGetChannel.GetOtherSettings().DisableTaskPollingSleep
	var combinedErr error
	for i, taskId := range taskIds {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := updateVideoSingleTask(ctx, adaptor, cacheGetChannel, taskId, taskM); err != nil {
			logger.LogError(ctx, common.LogText("Failed to update video task %s: %s", taskId, common.MaskSensitiveInfo(err.Error())))
			combinedErr = errors.Join(combinedErr, fmt.Errorf("task %s: %w", taskId, err))
		}
		if disablePollingSleep || i == len(taskIds)-1 {
			continue
		}

		// sleep 1 second between tasks for this channel only.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return combinedErr
}

func updateVideoSingleTask(ctx context.Context, adaptor TaskPollingAdaptor, ch *model.Channel, taskId string, taskM map[string]*model.Task) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	task := taskFromPollingMap(taskM, ch.Id, taskId)
	if task == nil {
		logger.LogError(ctx, common.LogText("Task %s not found in taskM", taskId))
		return fmt.Errorf("task %s not found", taskId)
	}
	isAutoDLTask := task.Platform == constant.TaskPlatformAutoDL
	channelType := ch.Type
	if isAutoDLTask {
		channelType = constant.ChannelTypeAutoDL
	}
	baseURL := constant.GetChannelBaseURL(channelType)
	if ch.GetBaseURL() != "" {
		baseURL = ch.GetBaseURL()
	}
	proxy := ch.GetSetting().Proxy

	key, err := ResolveTaskPollingChannelKey(ch, task.PrivateData)
	if err != nil {
		return fmt.Errorf("resolve channel key for task %s: %w", taskId, err)
	}
	adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType:          channelType,
		ChannelId:            ch.Id,
		ChannelIsMultiKey:    ch.ChannelInfo.IsMultiKey,
		ChannelMultiKeyIndex: task.PrivateData.ChannelMultiKeyIndex,
		ChannelBaseUrl:       baseURL,
		ApiKey:               key,
		ChannelSetting:       ch.GetSetting(),
		ChannelOtherSettings: ch.GetOtherSettings(),
		HeadersOverride:      ch.GetHeaderOverride(),
	}})

	snap := task.Snapshot()
	var resp *http.Response
	if contextAdaptor, ok := adaptor.(contextTaskPollingAdaptor); ok {
		fetchBody := map[string]any{
			"task_id": task.GetUpstreamTaskID(),
			"action":  task.Action,
		}
		resp, err = contextAdaptor.FetchTaskWithContext(ctx, baseURL, key, fetchBody, proxy)
	} else {
		resp, err = adaptor.FetchTask(baseURL, key, task, proxy)
	}
	if err != nil {
		if isAutoDLTask {
			return err
		}
		return recordPollFailure(ctx, adaptor, task, snap.Status, pollClassTransport, 0, err.Error())
	}
	if resp == nil {
		return fmt.Errorf("fetchTask returned no response for task %s", taskId)
	}
	defer resp.Body.Close()
	responseReader := io.Reader(resp.Body)
	const maxAutoDLPollResponseBytes = 1 << 20
	if isAutoDLTask {
		responseReader = io.LimitReader(resp.Body, maxAutoDLPollResponseBytes+1)
	}
	responseBody, err := io.ReadAll(responseReader)
	if err != nil {
		if isAutoDLTask {
			return err
		}
		return recordPollFailure(ctx, adaptor, task, snap.Status, pollClassTransport, resp.StatusCode, err.Error())
	}
	if isAutoDLTask && len(responseBody) > maxAutoDLPollResponseBytes {
		return fmt.Errorf("AutoDL poll response exceeded 1 MiB for task %s", taskId)
	}

	if isAutoDLTask {
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			return fmt.Errorf("task %s poll returned HTTP %d", taskId, resp.StatusCode)
		}
		logger.LogDebug(ctx, "updateVideoSingleTask AutoDL response: status=%d bytes=%d", resp.StatusCode, len(responseBody))
	} else {
		logger.LogDebug(ctx, "updateVideoSingleTask response: %s", responseBody)
		switch classifyPollHTTP(resp.StatusCode) {
		case pollClassNotFound:
			logger.LogWarn(ctx, common.LogText("task %s poll %s (failures=%d, http=%d): %s", task.TaskID, pollClassNotFound, task.PrivateData.PollFailures, resp.StatusCode, unrecognizedPollDetail("", responseBody)))
			return failTaskFromPoll(ctx, adaptor, task, snap.Status, "Upstream task not found")
		case pollClassAuth:
			logger.LogWarn(ctx, common.LogText("task poll auth failure channel_id=%d task=%s http=%d", ch.Id, task.TaskID, resp.StatusCode))
			return recordPollFailure(ctx, adaptor, task, snap.Status, pollClassAuth, resp.StatusCode, "")
		case pollClassTransient:
			return recordPollFailure(ctx, adaptor, task, snap.Status, pollClassTransient, resp.StatusCode, "")
		}
	}

	taskResult := &relaycommon.TaskInfo{}
	// try parse as New API response format
	var responseItems taskdto.TaskResponse[model.Task]
	if err = common.Unmarshal(responseBody, &responseItems); !isAutoDLTask && err == nil && responseItems.IsSuccess() {
		logger.LogDebug(ctx, "updateVideoSingleTask parsed as new api response format: %+v", responseItems)
		t := responseItems.Data
		taskResult.TaskID = t.TaskID
		taskResult.Status = string(t.Status)
		taskResult.Url = t.GetResultURL()
		taskResult.Progress = t.Progress
		taskResult.Reason = t.FailReason
		task.Data = t.Data
	} else if parser, ok := adaptor.(actionTaskResultParser); ok {
		taskResult, err = parser.ParseTaskResultForAction(responseBody, task.Action)
		if err != nil {
			if isTemporaryPollingError(err) {
				return fmt.Errorf("parseTaskResult failed for task %s: %w", taskId, err)
			}
			taskResult = relaycommon.FailTaskInfo(common.MaskSensitiveInfo(err.Error()))
			taskResult.TaskID = task.GetUpstreamTaskID()
		}
	} else if taskResult, err = adaptor.ParseTaskResult(task, resp, responseBody); err != nil {
		if isAutoDLTask {
			if isTemporaryPollingError(err) {
				return fmt.Errorf("parseTaskResult failed for task %s: %w", taskId, err)
			}
			taskResult = relaycommon.FailTaskInfo(common.MaskSensitiveInfo(err.Error()))
			taskResult.TaskID = task.GetUpstreamTaskID()
		} else {
			return recordPollFailure(ctx, adaptor, task, snap.Status, pollClassHookError, resp.StatusCode, err.Error())
		}
	}

	if isAutoDLTask && taskResult.TaskID != task.GetUpstreamTaskID() {
		return fmt.Errorf("AutoDL task identity mismatch: expected %q, got %q", task.GetUpstreamTaskID(), taskResult.TaskID)
	}
	gatewayValidationFailed := false
	if taskResult.Status == model.TaskStatusSuccess {
		if validator, ok := adaptor.(taskSuccessValidator); ok {
			if validateErr := validator.ValidateTaskSuccess(ctx, task, taskResult); validateErr != nil {
				if isTemporaryPollingError(validateErr) {
					return fmt.Errorf("validate task result for task %s: %w", taskId, validateErr)
				}
				taskResult = relaycommon.FailTaskInfo(common.MaskSensitiveInfo(validateErr.Error()))
				taskResult.TaskID = task.GetUpstreamTaskID()
				gatewayValidationFailed = true
			}
		}
	}

	if isAutoDLTask {
		logger.LogDebug(ctx, "AutoDL task result parsed: status=%s progress=%s", taskResult.Status, taskResult.Progress)
	} else {
		logger.LogDebug(ctx, "updateVideoSingleTask taskResult: %+v", taskResult)
	}

	parsedStatus := model.TaskStatus(taskResult.Status)
	if parsedStatus == model.TaskStatusUnknown || parsedStatus == "" || !knownPollStatus(parsedStatus) {
		if isAutoDLTask {
			return fmt.Errorf("unknown task status %s for task %s", taskResult.Status, task.TaskID)
		}
		return recordPollFailure(ctx, adaptor, task, snap.Status, pollClassUnrecognized, resp.StatusCode, unrecognizedPollDetail(taskResult.Reason, responseBody))
	}
	if !isAutoDLTask && classifyPollHTTP(resp.StatusCode) == pollClassOtherClient && isNonTerminalPollStatus(parsedStatus) {
		return recordPollFailure(ctx, adaptor, task, snap.Status, pollClassUnrecognized, resp.StatusCode, unrecognizedPollDetail(taskResult.Reason, responseBody))
	}

	task.Data = redactVideoResponseBody(responseBody)
	if sanitizer, ok := adaptor.(actionTaskResultSanitizer); ok {
		task.Data = sanitizer.SanitizeTaskResultForAction(responseBody, task.Action)
	} else if sanitizer, ok := adaptor.(taskResultSanitizer); ok {
		task.Data = sanitizer.SanitizeTaskResult(responseBody)
	}
	if gatewayValidationFailed {
		validationData, marshalErr := common.Marshal(map[string]any{
			"code": "GatewayValidationFailed",
			"data": map[string]any{"status": model.TaskStatusFailure},
		})
		if marshalErr != nil {
			return fmt.Errorf("encode task validation failure for task %s: %w", taskId, marshalErr)
		}
		task.Data = validationData
	}
	if len(taskResult.PluginState) > 0 {
		task.PrivateData.PluginState = taskResult.PluginState
	}
	if isNonTerminalPollStatus(parsedStatus) {
		task.PrivateData.PollFailures = 0
	}

	now := time.Now().Unix()
	preserveChargeOnFailure := false

	task.Status = parsedStatus
	switch parsedStatus {
	case model.TaskStatusSubmitted:
		task.Progress = taskcommon.ProgressSubmitted
	case model.TaskStatusQueued:
		task.Progress = taskcommon.ProgressQueued
	case model.TaskStatusInProgress:
		task.Progress = taskcommon.ProgressInProgress
		if task.StartTime == 0 {
			task.StartTime = now
		}
	case model.TaskStatusSuccess:
		task.Progress = taskcommon.ProgressComplete
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		if strings.HasPrefix(taskResult.Url, "data:") {
			// data: URI (e.g. Vertex base64 encoded video) — keep in Data, not in ResultURL
			task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
		} else if taskResult.Url != "" {
			// Direct upstream URL (e.g. Kling, Ali, Doubao, etc.)
			task.PrivateData.ResultURL = taskResult.Url
		} else {
			// No URL from adaptor — construct proxy URL using public task ID
			task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
		}
	case model.TaskStatusFailure:
		logger.LogJson(ctx, common.LogText("Task %s failed", taskId), task)
		task.Status = model.TaskStatusFailure
		task.Progress = taskcommon.ProgressComplete
		if task.FinishTime == 0 {
			task.FinishTime = now
		}
		task.FailReason = taskResult.Reason
		logger.LogInfo(ctx, common.LogText("Task %s failed: %s", task.TaskID, task.FailReason))
		taskResult.Progress = taskcommon.ProgressComplete
		if policy, ok := adaptor.(taskFailureRefundPolicy); ok && !policy.ShouldRefundTaskFailure(task, taskResult) {
			preserveChargeOnFailure = true
		}
	}
	if taskResult.Progress != "" {
		task.Progress = taskResult.Progress
	}

	isDone := task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure
	if isDone && snap.Status != task.Status {
		if task.Status == model.TaskStatusFailure {
			if preserveChargeOnFailure {
				won, err := task.UpdateWithStatus(snap.Status)
				if err != nil {
					logger.LogError(ctx, common.LogText("UpdateWithStatus failed for task %s: %s", task.TaskID, err.Error()))
					return fmt.Errorf("persist terminal task %s: %w", task.TaskID, err)
				}
				if !won {
					logger.LogWarn(ctx, common.LogText("Task %s CAS lost or no-op update, skip billing", task.TaskID))
					return nil
				}
				perfmetrics.RecordTaskResult(task, taskResult)
				reportFinalTask(task)
				return nil
			}
			if task.Quota != 0 && !taskIsSubscription(task) {
				origQuota := task.Quota
				task.Quota = 0
				won, err := commitTaskTransitionWithBilling(ctx, task, snap.Status, model.BillingAdjustmentPhaseTaskRefund, -int64(origQuota))
				if err != nil {
					task.Quota = origQuota
					logger.LogError(ctx, common.LogText("terminal task billing transaction failed for task %s: %s", task.TaskID, err.Error()))
					return fmt.Errorf("persist terminal task %s: %w", task.TaskID, err)
				}
				if !won {
					logger.LogWarn(ctx, common.LogText("Task %s CAS lost or no-op update, skip billing", task.TaskID))
					return nil
				}
				perfmetrics.RecordTaskResult(task, taskResult)
				recordTaskQuotaRefund(task, origQuota, task.FailReason)
				reportFinalTask(task)
				return nil
			}
			won, err := task.UpdateWithStatus(snap.Status)
			if err != nil {
				logger.LogError(ctx, common.LogText("UpdateWithStatus failed for task %s: %s", task.TaskID, err.Error()))
				return fmt.Errorf("persist terminal task %s: %w", task.TaskID, err)
			}
			if !won {
				logger.LogWarn(ctx, common.LogText("Task %s CAS lost or no-op update, skip billing", task.TaskID))
				return nil
			}
			finalizeTerminalTask(ctx, adaptor, task, taskResult)
			return nil
		}

		// TaskStatusSuccess
		hasTieredSnapshot := task.PrivateData.BillingContext != nil && task.PrivateData.BillingContext.TieredSnapshot != nil
		if !hasTieredSnapshot && !taskIsSubscription(task) {
			origQuota := task.Quota
			actualQuota, billingReason, billingClamp, shouldRecalculate := resolveTaskBillingOnComplete(adaptor, task, taskResult)
			billingPhase := ""
			billingUsageDelta := int64(0)
			if shouldRecalculate && actualQuota != origQuota {
				billingPhase = model.BillingAdjustmentPhaseTaskRecalculate
				billingUsageDelta = int64(actualQuota) - int64(origQuota)
				task.Quota = actualQuota
			}
			won, err := commitTaskTransitionWithBilling(ctx, task, snap.Status, billingPhase, billingUsageDelta)
			if err != nil {
				task.Quota = origQuota
				logger.LogError(ctx, common.LogText("terminal task billing transaction failed for task %s: %s", task.TaskID, err.Error()))
				return fmt.Errorf("persist terminal task %s: %w", task.TaskID, err)
			}
			if !won {
				logger.LogWarn(ctx, common.LogText("Task %s CAS lost or no-op update, skip billing", task.TaskID))
				return nil
			}
			perfmetrics.RecordTaskResult(task, taskResult)
			if shouldRecalculate {
				if billingUsageDelta != 0 {
					recordTaskQuotaRecalculation(ctx, task, origQuota, billingReason, billingClamp)
				} else if billingReason != nil {
					logger.LogInfo(ctx, common.LogText("task %s pre-consumed quota matches the actual quota (%s, %s)",
						task.TaskID, logger.LogQuota(task.Quota), billingReason.Error()))
				}
			}
			reportFinalTask(task)
			return nil
		}

		won, err := task.UpdateWithStatus(snap.Status)
		if err != nil {
			logger.LogError(ctx, common.LogText("UpdateWithStatus failed for task %s: %s", task.TaskID, err.Error()))
			return fmt.Errorf("persist terminal task %s: %w", task.TaskID, err)
		}
		if !won {
			logger.LogWarn(ctx, common.LogText("Task %s CAS lost or no-op update, skip billing", task.TaskID))
			return nil
		}
		finalizeTerminalTask(ctx, adaptor, task, taskResult)
		return nil
	} else if !isDone && !snap.Equal(task.Snapshot()) {
		if _, err := task.UpdateWithStatus(snap.Status); err != nil {
			logger.LogError(ctx, common.LogText("Failed to update task %s: %s", task.TaskID, err.Error()))
			return fmt.Errorf("persist task %s: %w", task.TaskID, err)
		}
	} else if !isDone {
		// No changes, skip update
		logger.LogDebug(ctx, "No update needed for task %s", task.TaskID)
	}

	return nil
}

func isTemporaryPollingError(err error) bool {
	if err == nil {
		return false
	}
	var temporary temporaryTaskError
	if errors.As(err, &temporary) {
		return temporary.Temporary()
	}
	return true
}

// ResolveTaskPollingChannelKey recovers the exact credential selected when an
// asynchronous task was submitted without persisting that credential in cleartext.
func ResolveTaskPollingChannelKey(channel *model.Channel, privateData model.TaskPrivateData) (string, error) {
	if channel == nil {
		return "", errors.New("task channel is required")
	}
	keys := channel.GetKeys()
	if len(keys) == 0 {
		return "", errors.New("task channel has no keys")
	}

	if privateData.ChannelKeyHash != "" {
		if privateData.ChannelMultiKeyIndex >= 0 && privateData.ChannelMultiKeyIndex < len(keys) {
			candidate := keys[privateData.ChannelMultiKeyIndex]
			if common.Sha256([]byte(candidate)) == privateData.ChannelKeyHash {
				return candidate, nil
			}
		}
		for _, candidate := range keys {
			if common.Sha256([]byte(candidate)) == privateData.ChannelKeyHash {
				return candidate, nil
			}
		}
		return "", errors.New("task channel key changed after task submission")
	}

	// Compatibility for Gemini/Vertex rows that still carry provider
	// credentials in Key. Polling selection metadata uses ChannelKeyHash.
	if privateData.Key != "" {
		for _, candidate := range keys {
			if candidate == privateData.Key {
				return candidate, nil
			}
		}
		return "", errors.New("legacy task channel key changed after task submission")
	}
	if len(keys) == 1 {
		return keys[0], nil
	}
	return "", errors.New("task channel key selection is missing")
}

// finalizeTerminalTask 终态统一收尾（状态 CAS 赢家调用，恰好一次）：采样 + 结算 + 失败兜底退款。
func finalizeTerminalTask(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) {
	perfmetrics.RecordTaskResult(task, taskResult)
	billingSettled := settleTaskBillingOnComplete(ctx, adaptor, task, taskResult)
	if task.Status == model.TaskStatusFailure && !billingSettled && task.Quota != 0 {
		RefundTaskQuota(ctx, task, task.FailReason)
	}
	reportFinalTask(task)
}

// bulkFailedTasks are the tasks of upstream ids a bulk update failed.
func bulkFailedTasks(upstreamIDs []string, tasks map[string]*model.Task) []*model.Task {
	failed := make([]*model.Task, 0, len(upstreamIDs))
	for _, upstreamID := range upstreamIDs {
		failed = append(failed, tasks[upstreamID])
	}
	return failed
}

func redactVideoResponseBody(body []byte) []byte {
	// Only the redacted members change; the rest keeps the upstream bytes.
	if !ojson.ValidBytes(body) || !ojson.GetBytesNoCopy(body, "@this").IsObject() {
		return body
	}
	doc := ojson.NewDoc(body)
	if resp := ojson.GetBytesNoCopy(body, "response"); resp.IsObject() {
		_ = doc.Delete("response.bytesBase64Encoded")
		if video := resp.Get("video"); video.Type == ojson.String {
			_ = doc.Set("response.video", truncateBase64(video.Str))
		}
		if videos := resp.Get("videos"); videos.IsArray() {
			for i, video := range videos.Array() {
				if video.IsObject() {
					_ = doc.Delete(fmt.Sprintf("response.videos.%d.bytesBase64Encoded", i))
				}
			}
		}
	}
	if steps := ojson.GetBytesNoCopy(body, "steps"); steps.IsArray() {
		for i, step := range steps.Array() {
			parts := step.Get("content")
			if !parts.IsArray() {
				continue
			}
			for j, part := range parts.Array() {
				if part.Get("type").String() == "video" {
					_ = doc.Delete(fmt.Sprintf("steps.%d.content.%d.data", i, j))
				}
			}
		}
	}
	return doc.Bytes()
}

func truncateBase64(s string) string {
	const maxKeep = 256
	if len(s) <= maxKeep {
		return s
	}
	return s[:maxKeep] + "..."
}

// resolveTaskBillingOnComplete resolves the final quota before the terminal
// task transition so the transition and its outbox rows can commit atomically.
// 优先级：1. adaptor.AdjustBillingOnComplete 返回正数 → 使用 adaptor 计算的额度
//
//  2. taskResult.TotalTokens / CompletionTokens > 0 → 按 token 重算
//  3. 都不满足 → 保持预扣额度不变
func resolveTaskBillingOnComplete(adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) (int, *common.Message, *common.QuotaClamp, bool) {
	// 0. 按次计费的任务不做差额结算
	if bc := task.PrivateData.BillingContext; bc != nil && bc.PerCallBilling {
		return 0, nil, nil, false
	}
	// 1. 优先让 adaptor 决定最终额度。
	if actualQuota := adaptor.AdjustBillingOnComplete(task, taskResult); actualQuota > 0 {
		reason := common.NewMessage("Adjusted by the channel adaptor")
		if actualQuota > common.MaxQuota {
			boundedQuota, clamp := common.QuotaFromFloatChecked(float64(actualQuota))
			return boundedQuota, reason, clamp, true
		}
		return actualQuota, reason, task.PrivateData.FinalQuotaClamp, true
	}
	// 2. 回退到 token 重算
	tokens := taskResult.TotalTokens
	if tokens == 0 && taskResult.CompletionTokens > 0 {
		tokens = taskResult.CompletionTokens
	}
	if tokens > 0 {
		return calculateTaskQuotaByTokens(task, tokens)
	}
	// 3. 无调整，保持预扣额度
	return 0, nil, nil, false
}

// settleTaskBillingOnComplete 任务完成时的统一计费调整。
// 返回 true 表示用量结算路径已接管最终计费；失败任务仅在返回 false 时补做全额退款。
// 优先级：1. tiered snapshot → 2. adaptor 调整 → 3. token 重算。
//
// 表达式求值失败会保留预扣额度，因此也视为已接管，避免错误全退。
func settleTaskBillingOnComplete(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) bool {
	if bc := task.PrivateData.BillingContext; bc != nil && bc.TieredSnapshot != nil {
		// 用量表达式结算只适用于成功任务；失败任务由调用方全额退款。
		if task.Status == model.TaskStatusFailure {
			return false
		}
		result, usageFacts, err := EvaluateTaskCompletionUsage(bc.TieredSnapshot, taskResult.UsageFacts)
		if err != nil {
			logger.LogWarn(ctx, common.LogText("task %s expression settlement failed, keeping the pre-consumed quota: %v", task.TaskID, err))
			return true
		}
		if result.Clamp != nil {
			logger.LogWarn(ctx, common.LogText("task %s expression settlement quota was clamped: %+v", task.TaskID, result.Clamp))
		}
		bc.TieredSnapshot.UsageFacts = usageFacts
		bc.TieredSnapshot.EstimatedTier = result.MatchedTier
		RecalculateTaskQuota(ctx, task, result.ActualQuotaAfterGroup, common.NewMessage("Settled by the task usage expression"), result.Clamp)
		return true
	}
	// 按次计费的成功任务保持预扣；失败任务由调用方全额退款。
	if bc := task.PrivateData.BillingContext; bc != nil && bc.PerCallBilling {
		logger.LogInfo(ctx, common.LogText("task %s is billed per request, skipping difference settlement", task.TaskID))
		return false
	}
	actualQuota, reason, clamp, ok := resolveTaskBillingOnComplete(adaptor, task, taskResult)
	if !ok {
		return false
	}
	RecalculateTaskQuota(ctx, task, actualQuota, reason, clamp)
	return true
}

func classifyPollHTTP(statusCode int) string {
	switch {
	case statusCode >= 200 && statusCode < 300:
		return pollClassOK
	case statusCode == http.StatusNotFound || statusCode == http.StatusGone:
		return pollClassNotFound
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return pollClassAuth
	case statusCode == http.StatusTooManyRequests || statusCode >= 500:
		return pollClassTransient
	case statusCode >= 400 && statusCode < 500:
		return pollClassOtherClient
	default:
		return pollClassTransient
	}
}

func knownPollStatus(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress, model.TaskStatusSuccess, model.TaskStatusFailure:
		return true
	default:
		return false
	}
}

func isNonTerminalPollStatus(status model.TaskStatus) bool {
	switch status {
	case model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued, model.TaskStatusInProgress:
		return true
	default:
		return false
	}
}

// unrecognizedPollDetail pairs the plugin's reason with a bounded copy of the
// upstream body so the WARN line is enough to diagnose a parser gap.
func unrecognizedPollDetail(reason string, body []byte) string {
	const maxBodyChars = 512
	redacted := string(redactVideoResponseBody(body))
	if len(redacted) > maxBodyChars {
		redacted = redacted[:maxBodyChars] + "…"
	}
	if strings.TrimSpace(reason) == "" {
		return "body=" + redacted
	}
	return reason + "; body=" + redacted
}

func recordPollFailure(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, fromStatus model.TaskStatus, class string, statusCode int, detail string) error {
	task.PrivateData.PollFailures++
	// TASK_POLL_MAX_FAILURES <= 0 disables the consecutive-failure cutoff, matching
	// TASK_TIMEOUT_MINUTES semantics; the 72h sweep (TASK_TIMEOUT_MINUTES default
	// 4320) remains the only backstop.
	giveUp := constant.TaskPollMaxFailures > 0 && task.PrivateData.PollFailures >= constant.TaskPollMaxFailures
	if giveUp || class == pollClassUnrecognized || class == pollClassHookError {
		// The redacted body is intentionally not persisted to Task.Data on these
		// paths, and the fail reason of a task that is given up is a fixed
		// sentence, so the WARN line is the only operator-visible copy of the
		// class, the status and what the plugin could not interpret.
		logger.LogWarn(ctx, common.LogText("task %s poll %s (failures=%d, http=%d): %s", task.TaskID, class, task.PrivateData.PollFailures, statusCode, detail))
	}
	if giveUp {
		return failTaskFromPoll(ctx, adaptor, task, fromStatus, "Failed to query the upstream task status")
	}
	if _, err := task.UpdateWithStatus(fromStatus); err != nil {
		return err
	}
	return nil
}

func recordPollFailureForTasks(ctx context.Context, adaptor TaskPollingAdaptor, tasks []*model.Task, class string, statusCode int, detail string) error {
	var firstErr error
	for _, task := range tasks {
		if task == nil {
			continue
		}
		if err := recordPollFailure(ctx, adaptor, task, task.Status, class, statusCode, detail); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func failTaskFromPoll(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, fromStatus model.TaskStatus, reason string) error {
	now := time.Now().Unix()
	origQuota := task.Quota
	task.Status = model.TaskStatusFailure
	task.Progress = taskcommon.ProgressComplete
	if task.FinishTime == 0 {
		task.FinishTime = now
	}
	task.FailReason = reason
	if origQuota != 0 && !taskIsSubscription(task) {
		task.Quota = 0
		won, err := commitTaskTransitionWithBilling(ctx, task, fromStatus, model.BillingAdjustmentPhaseTaskRefund, -int64(origQuota))
		if err != nil {
			task.Quota = origQuota
			return err
		}
		if !won {
			return nil
		}
		perfmetrics.RecordTaskResult(task, relaycommon.FailTaskInfo(reason))
		recordTaskQuotaRefund(task, origQuota, reason)
		reportFinalTask(task)
		return nil
	}
	won, err := task.UpdateWithStatus(fromStatus)
	if err != nil {
		return err
	}
	if !won {
		return nil
	}
	finalizeTerminalTask(ctx, adaptor, task, relaycommon.FailTaskInfo(reason))
	return nil
}

func failTasksFromPoll(ctx context.Context, adaptor TaskPollingAdaptor, tasks []*model.Task, reason string) error {
	var firstErr error
	for _, task := range tasks {
		if task == nil {
			continue
		}
		if err := failTaskFromPoll(ctx, adaptor, task, task.Status, reason); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
