package model

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	commonRelay "github.com/QuantumNous/new-api/relay/common"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"gorm.io/gorm"
)

type TaskStatus string

func (t TaskStatus) ToVideoStatus() string {
	var status string
	switch t {
	case TaskStatusNotStart, TaskStatusQueued, TaskStatusSubmitted:
		status = kitdto.VideoStatusQueued
	case TaskStatusInProgress:
		status = kitdto.VideoStatusInProgress
	case TaskStatusSuccess:
		status = kitdto.VideoStatusCompleted
	case TaskStatusFailure:
		status = kitdto.VideoStatusFailed
	default:
		status = kitdto.VideoStatusUnknown // Default fallback
	}
	return status
}

const (
	TaskStatusNotStart   TaskStatus = "NOT_START"
	TaskStatusSubmitted             = "SUBMITTED"
	TaskStatusQueued                = "QUEUED"
	TaskStatusReserving             = "RESERVING"
	TaskStatusInProgress            = "IN_PROGRESS"
	// CHECKPOINT_PENDING fences a provider call whose response is not durable
	// yet. Workers must never requeue this state back to provider submission: a
	// process exit here leaves the upstream outcome ambiguous.
	TaskStatusCheckpointPending TaskStatus = "CHECKPOINT_PENDING"
	TaskStatusFinalizing                   = "FINALIZING"
	TaskStatusFailure                      = "FAILURE"
	TaskStatusSuccess                      = "SUCCESS"
	TaskStatusUnknown                      = "UNKNOWN"
)

// TaskRefundLegacyCutoff separates tasks created before timeout refunds were
// introduced. Those legacy tasks are failed without an automatic refund.
const TaskRefundLegacyCutoff int64 = 1771718400 // 2026-02-22 00:00:00 UTC

type Task struct {
	ID                  int64                 `json:"id" gorm:"primary_key;AUTO_INCREMENT"`
	CreatedAt           int64                 `json:"created_at" gorm:"index"`
	UpdatedAt           int64                 `json:"updated_at"`
	TaskID              string                `json:"task_id" gorm:"type:varchar(191);index"`                                                // 第三方id，不一定有/ song id\ Task id
	Platform            constant.TaskPlatform `json:"platform" gorm:"type:varchar(30);index;uniqueIndex:idx_task_client_request,priority:1"` // 平台
	UserId              int                   `json:"user_id" gorm:"index;uniqueIndex:idx_task_client_request,priority:2"`
	ClientRequestID     *string               `json:"-" gorm:"type:varchar(64);uniqueIndex:idx_task_client_request,priority:3"`
	Group               string                `json:"group" gorm:"type:varchar(50)"` // 修正计费用
	ChannelId           int                   `json:"channel_id" gorm:"index"`
	Quota               int                   `json:"quota"`
	Action              string                `json:"action" gorm:"type:varchar(40);index"` // 任务类型, song, lyrics, description-mode
	Status              TaskStatus            `json:"status" gorm:"type:varchar(20);index"` // 任务状态
	Attempt             int                   `json:"-"`                                    // worker claim generation; prevents stale workers from committing
	WorkerAttempts      int                   `json:"-"`
	WorkerNextRetryAt   int64                 `json:"-" gorm:"index"`
	WorkerError         string                `json:"-" gorm:"type:text"`
	FinalizeAttempts    int                   `json:"-"`
	FinalizeNextRetryAt int64                 `json:"-" gorm:"index"`
	FinalizeError       string                `json:"-" gorm:"type:text"`
	ProviderAttempts    int                   `json:"-"`
	ProviderNextRetryAt int64                 `json:"-" gorm:"index"`
	ProviderError       string                `json:"-" gorm:"type:text"`
	DownloadAttempts    int                   `json:"-"`
	DownloadNextRetryAt int64                 `json:"-" gorm:"index"`
	DownloadError       string                `json:"-" gorm:"type:text"`
	UploadAttempts      int                   `json:"-"`
	UploadNextRetryAt   int64                 `json:"-" gorm:"index"`
	UploadError         string                `json:"-" gorm:"type:text"`
	FailReason          string                `json:"fail_reason"`
	SubmitTime          int64                 `json:"submit_time" gorm:"index"`
	StartTime           int64                 `json:"start_time" gorm:"index"`
	FinishTime          int64                 `json:"finish_time" gorm:"index"`
	Progress            string                `json:"progress" gorm:"type:varchar(20);index"`
	Properties          Properties            `json:"properties" gorm:"type:json"`
	Username            string                `json:"username,omitempty" gorm:"-"`
	// 禁止返回给用户，内部可能包含key等隐私信息
	PrivateData    TaskPrivateData `json:"-" gorm:"column:private_data;type:json"`
	Data           json.RawMessage `json:"data" gorm:"type:json"`
	CheckpointData json.RawMessage `json:"-" gorm:"column:checkpoint_data;type:json"`
}

func (t *Task) SetData(data any) {
	b, _ := common.Marshal(data)
	t.Data = json.RawMessage(b)
}

func (t *Task) SetCheckpointData(data any) {
	b, _ := common.Marshal(data)
	t.CheckpointData = json.RawMessage(b)
}

func (t *Task) GetData(v any) error {
	return common.Unmarshal(t.Data, &v)
}

type Properties struct {
	Input             string                           `json:"input"`
	UpstreamModelName string                           `json:"upstream_model_name,omitempty"`
	OriginModelName   string                           `json:"origin_model_name,omitempty"`
	Video             *commonRelay.TaskVideoProperties `json:"video,omitempty"`
}

func (m *Properties) Scan(val any) error {
	bytesValue := jsonScanBytes(val)
	if len(bytesValue) == 0 {
		*m = Properties{}
		return nil
	}
	return common.Unmarshal(bytesValue, m)
}

func (m Properties) Value() (driver.Value, error) {
	if m == (Properties{}) {
		return nil, nil
	}
	// 必须返回 string 而非 []byte:PG simple protocol 下 []byte 按 bytea 编码,
	// 写 json 列会触发 SQLSTATE 22P02。
	b, err := common.Marshal(m)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

type TaskPrivateData struct {
	InputLog       string `json:"input_log,omitempty"`
	Key            string `json:"key,omitempty"`
	UpstreamTaskID string `json:"upstream_task_id,omitempty"` // 上游真实 task ID
	ResultURL      string `json:"result_url,omitempty"`       // 任务成功后的结果 URL（视频地址等）
	// Execution records safe, immutable request provenance. It lives next to
	// other private task state so public task DTOs cannot expose it by accident.
	Execution *TaskExecutionSnapshot `json:"execution,omitempty"`
	// 计费上下文：用于异步退款/差额结算（轮询阶段读取）
	BillingSource        string              `json:"billing_source,omitempty"`  // "wallet" 或 "subscription"
	SubscriptionId       int                 `json:"subscription_id,omitempty"` // 订阅 ID，用于订阅退款
	TokenId              int                 `json:"token_id,omitempty"`        // 令牌 ID，用于令牌额度退款
	NodeName             string              `json:"node_name,omitempty"`       // 发起任务的节点名，轮询结算阶段据此归属日志而非最后查询节点
	BillingContext       *TaskBillingContext `json:"billing_context,omitempty"` // 计费参数快照（用于轮询阶段重新计算）
	BillingFinalStatus   TaskStatus          `json:"billing_final_status,omitempty"`
	BillingActualQuota   int                 `json:"billing_actual_quota,omitempty"`
	BillingDBApplied     bool                `json:"billing_db_applied,omitempty"`
	TokenPreConsumed     int                 `json:"token_pre_consumed,omitempty"`
	TokenBillingEnabled  bool                `json:"token_billing_enabled,omitempty"`
	WalletLegacyDebit    bool                `json:"wallet_legacy_debit,omitempty"`
	TokenLegacyDebit     bool                `json:"token_legacy_debit,omitempty"`
	FinalQuotaClamp      *common.QuotaClamp  `json:"final_quota_clamp,omitempty"`
	ClientRequestHash    string              `json:"client_request_hash,omitempty"`
	ChannelMultiKeyIndex int                 `json:"channel_multi_key_index,omitempty"`
	ChannelKeyHash       string              `json:"channel_key_hash,omitempty"`
	ResultRefreshedAt    int64               `json:"result_refreshed_at,omitempty"`
	// ResponsesBackground records that the openai_responses create request
	// asked for background:true. Every task is durable and survives client
	// disconnect regardless; this only echoes the protocol-level request
	// attribute back on retrieval snapshots.
	ResponsesBackground bool `json:"responses_background,omitempty"`
	// PluginState is plugin-owned cross-round data. Unlike Task.Data it is
	// only replaced when a hook explicitly returns state.
	PluginState json.RawMessage `json:"plugin_state,omitempty"`
	// PollFailures counts consecutive unrecognized or transient poll outcomes.
	PollFailures int `json:"poll_failures,omitempty"`
	// ResultDiscarded marks an immediate result delivered inline by openai_image
	// or a route with retainResult: false. Retrieval treats the task as missing.
	ResultDiscarded bool `json:"result_discarded,omitempty"`
	// CredentialAccount is the account of the plugin credential that
	// submitted the task, which polls the task and fetches its content.
	CredentialAccount string `json:"credential_account,omitempty"`
	// RequestPlugins is set when a request plugin instance may report the
	// task: the task reports once, at its final state.
	RequestPlugins *TaskRequestPlugins `json:"request_plugins,omitempty"`
}

// TaskRequestPlugins is what the report of a task needs from its
// submission. The request id and path are in Execution; the model, group,
// user, channel and token are on the task.
type TaskRequestPlugins struct {
	// Instances are the ids of the report instances that matched.
	Instances   []string `json:"instances"`
	Format      string   `json:"format"`
	ChannelType int      `json:"channel_type,omitempty"`
	Attempt     int      `json:"attempt,omitempty"`
	Username    string   `json:"username,omitempty"`
	TokenName   string   `json:"token_name,omitempty"`
	// StartedAt is when the submission started, in Unix milliseconds.
	StartedAt int64 `json:"started_at"`
	// Request is the client body as a report shows it, inline media
	// replaced by references; null when it is not JSON or too large.
	Request json.RawMessage           `json:"request,omitempty"`
	Media   []jsplugin.TransformMedia `json:"media,omitempty"`
	// Record is the submission's public record.
	Record []commonRelay.RequestPluginRecord `json:"record,omitempty"`
}

type TaskExecutionSnapshot struct {
	RequestID   string              `json:"request_id,omitempty"`
	RequestPath string              `json:"request_path,omitempty"`
	TaskPlugin  *TaskPluginSnapshot `json:"task_plugin,omitempty"`
}

// TaskPluginSnapshot contains credential-free identity only. Plugin source,
// request/response payloads, and channel secrets must never be added here.
type TaskPluginSnapshot struct {
	Key        string                    `json:"key"`
	Name       string                    `json:"name"`
	Version    string                    `json:"version"`
	Author     *TaskPluginAuthorSnapshot `json:"author,omitempty"`
	APIVersion int                       `json:"api_version"`
	Generation uint64                    `json:"generation"`
}

type TaskPluginAuthorSnapshot struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

// TaskBillingContext 记录任务提交时的计费参数，以便轮询阶段可以重新计算额度。
type TaskBillingContext struct {
	ModelPrice            float64                      `json:"model_price,omitempty"`             // 模型单价
	GroupRatio            float64                      `json:"group_ratio,omitempty"`             // 分组倍率
	ModelRatio            float64                      `json:"model_ratio,omitempty"`             // 模型倍率
	CompletionRatio       float64                      `json:"completion_ratio,omitempty"`        // 输出倍率
	CacheRatio            float64                      `json:"cache_ratio,omitempty"`             // 缓存读取倍率
	CacheCreationRatio    float64                      `json:"cache_creation_ratio,omitempty"`    // 缓存创建倍率
	CacheCreation5mRatio  float64                      `json:"cache_creation_5m_ratio,omitempty"` // 5 分钟缓存创建倍率
	CacheCreation1hRatio  float64                      `json:"cache_creation_1h_ratio,omitempty"` // 1 小时缓存创建倍率
	ImageRatio            float64                      `json:"image_ratio,omitempty"`             // 图片 token 倍率
	UsePrice              bool                         `json:"use_price,omitempty"`               // 固定价格模式
	OtherRatios           map[string]float64           `json:"other_ratios,omitempty"`            // 附加倍率（时长、分辨率等）
	OriginModelName       string                       `json:"origin_model_name,omitempty"`       // 模型名称，必须为OriginModelName
	PerCallBilling        bool                         `json:"per_call_billing,omitempty"`        // 按次计费：跳过轮询阶段的差额结算
	ImageRequest          *TaskImageBillingContext     `json:"image_request,omitempty"`           // 生图路由和计费合同快照
	TieredSnapshot        *billingexpr.BillingSnapshot `json:"tiered_snapshot,omitempty"`
	TieredBillingSnapshot *billingexpr.BillingSnapshot `json:"tiered_billing_snapshot,omitempty"`
	// BillingRequestInput remains readable for legacy rows and in-memory task
	// construction. TaskPrivateData.Value always encrypts it before persistence.
	BillingRequestInput          *billingexpr.RequestInput `json:"billing_request_input,omitempty"`
	EncryptedBillingRequestInput string                    `json:"billing_request_input_encrypted,omitempty"`
}

type TaskImageBillingContext struct {
	Operation    kitdto.ImageOperation       `json:"operation,omitempty"`
	Resolution   string                      `json:"resolution,omitempty"`
	AspectRatio  string                      `json:"aspect_ratio,omitempty"`
	Size         string                      `json:"size,omitempty"`
	Quality      string                      `json:"quality,omitempty"`
	OutputFormat string                      `json:"output_format,omitempty"`
	Count        uint                        `json:"count,omitempty"`
	Protocol     kitdto.ImageRoutingProtocol `json:"protocol,omitempty"`
	UpstreamPath string                      `json:"upstream_path,omitempty"`
}

// ResolveBillingRequestInput decrypts the request snapshot into a temporary
// value without placing plaintext back onto the persisted task model.
func (b *TaskBillingContext) ResolveBillingRequestInput() (*billingexpr.RequestInput, error) {
	if b == nil {
		return nil, nil
	}
	if b.BillingRequestInput != nil {
		input := *b.BillingRequestInput
		input.Body = append([]byte(nil), b.BillingRequestInput.Body...)
		if b.BillingRequestInput.Headers != nil {
			input.Headers = make(map[string]string, len(b.BillingRequestInput.Headers))
			for key, value := range b.BillingRequestInput.Headers {
				input.Headers[key] = value
			}
		}
		return &input, nil
	}
	if b.EncryptedBillingRequestInput == "" {
		return nil, nil
	}
	plaintext, err := common.DecryptString(b.EncryptedBillingRequestInput)
	if err != nil {
		return nil, err
	}
	var input billingexpr.RequestInput
	if err := common.Unmarshal([]byte(plaintext), &input); err != nil {
		return nil, err
	}
	return &input, nil
}

func (b *TaskBillingContext) ClearBillingRequestInput() {
	if b == nil {
		return
	}
	b.BillingRequestInput = nil
	b.EncryptedBillingRequestInput = ""
}

// ResultRetrievable reports whether retrieval surfaces (native query routes,
// protocol retrieve endpoints, artifact projection) may serve this task.
func (t *Task) ResultRetrievable() bool {
	return !t.PrivateData.ResultDiscarded
}

// GetUpstreamTaskID 获取上游真实 task ID（用于与 provider 通信）
// 旧数据没有 UpstreamTaskID 时，TaskID 本身就是上游 ID
func (t *Task) GetUpstreamTaskID() string {
	if t.PrivateData.UpstreamTaskID != "" {
		return t.PrivateData.UpstreamTaskID
	}
	return t.TaskID
}

// GetResultURL 获取任务结果 URL（视频地址等）
// 新数据存在 PrivateData.ResultURL 中；旧数据回退到 FailReason（历史兼容）
func (t *Task) GetResultURL() string {
	if t.PrivateData.ResultURL != "" {
		if t.Status == TaskStatusFailure && common.PublicErrorText(t.PrivateData.ResultURL) != t.PrivateData.ResultURL {
			return ""
		}
		return t.PrivateData.ResultURL
	}
	if t.HasLegacyResultURL() {
		return t.FailReason
	}
	return ""
}

func (t *Task) HasLegacyResultURL() bool {
	if t.Status == TaskStatusFailure {
		return false
	}
	scheme, rest, ok := strings.Cut(strings.TrimSpace(t.FailReason), ":")
	return ok && (strings.EqualFold(scheme, "data") || strings.HasPrefix(rest, "//") &&
		(strings.EqualFold(scheme, "https") || strings.EqualFold(scheme, "http")))
}

// Older successful tasks use FailReason for their result URL.
func (t *Task) PublicFailReason() string {
	if t.Status == TaskStatusSuccess && t.HasLegacyResultURL() {
		return t.FailReason
	}
	return common.PublicErrorText(t.FailReason)
}

func (t *Task) PublicData() json.RawMessage {
	if t.Status == TaskStatusFailure && len(t.Data) > 0 {
		return json.RawMessage(common.PublicErrorFieldsJSON(string(t.Data)))
	}
	return t.Data
}

// GenerateTaskID 生成对外暴露的 task_xxxx 格式 ID
func GenerateTaskID() string {
	key, _ := common.GenerateRandomCharsKey(32)
	return "task_" + key
}

func (p *TaskPrivateData) Scan(val any) error {
	bytesValue := jsonScanBytes(val)
	if len(bytesValue) == 0 {
		return nil
	}
	return common.Unmarshal(bytesValue, p)
}

func (p TaskPrivateData) Value() (driver.Value, error) {
	if p.ResultDiscarded {
		// A plugin can return the inline image itself as the result URL.
		// The submit presenter and report still have the in-memory result.
		p.ResultURL = ""
	}
	if p.InputLog == "" && p.Key == "" && p.UpstreamTaskID == "" && p.ResultURL == "" &&
		p.Execution == nil && p.BillingSource == "" && p.SubscriptionId == 0 &&
		p.TokenId == 0 && p.NodeName == "" && p.BillingContext == nil &&
		p.BillingFinalStatus == "" && p.BillingActualQuota == 0 && !p.BillingDBApplied &&
		p.TokenPreConsumed == 0 && !p.TokenBillingEnabled &&
		!p.WalletLegacyDebit && !p.TokenLegacyDebit && p.FinalQuotaClamp == nil &&
		p.ClientRequestHash == "" && p.ChannelMultiKeyIndex == 0 &&
		p.ChannelKeyHash == "" && p.ResultRefreshedAt == 0 &&
		!p.ResponsesBackground && len(p.PluginState) == 0 && p.PollFailures == 0 &&
		!p.ResultDiscarded && p.CredentialAccount == "" && p.RequestPlugins == nil {
		return nil, nil
	}
	stored := p
	if p.BillingContext != nil {
		billing := *p.BillingContext
		if billing.BillingRequestInput != nil && common.AsyncImageEncryptedWritesEnabled() {
			encoded, err := common.Marshal(billing.BillingRequestInput)
			if err != nil {
				return nil, err
			}
			encrypted, err := common.EncryptString(string(encoded))
			if err != nil {
				return nil, err
			}
			billing.BillingRequestInput = nil
			billing.EncryptedBillingRequestInput = encrypted
		}
		stored.BillingContext = &billing
	}
	// 同 Properties.Value:string 避免 PG simple protocol 的 bytea 编码。
	b, err := common.Marshal(stored)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// SyncTaskQueryParams 用于包含所有搜索条件的结构体，可以根据需求添加更多字段
type SyncTaskQueryParams struct {
	Platform       constant.TaskPlatform
	ChannelID      string
	TaskID         string
	UserID         string
	Action         string
	Status         string
	StartTimestamp int64
	EndTimestamp   int64
	UserIDs        []int
}

func InitTask(platform constant.TaskPlatform, relayInfo *commonRelay.RelayInfo) *Task {
	properties := Properties{}
	privateData := TaskPrivateData{}
	if relayInfo != nil && relayInfo.ChannelMeta != nil {
		if relayInfo.ChannelMeta.ChannelIsMultiKey {
			privateData.ChannelMultiKeyIndex = relayInfo.ChannelMeta.ChannelMultiKeyIndex
		}
		if relayInfo.ChannelMeta.ApiKey != "" {
			// Provider API keys are high-entropy credentials. A plain SHA-256
			// fingerprint is stable across restarts and replicas while keeping the
			// credential itself out of the task row.
			privateData.ChannelKeyHash = common.Sha256([]byte(relayInfo.ChannelMeta.ApiKey))
		}
		// A New API channel may rotate between several gateway tokens, so the
		// task keeps the key that submitted it and polls with the same identity.
		if relayInfo.ChannelMeta.ChannelType == constant.ChannelTypeGemini ||
			relayInfo.ChannelMeta.ChannelType == constant.ChannelTypeVertexAi ||
			relayInfo.ChannelMeta.ChannelType == constant.ChannelTypeNewAPI {
			privateData.Key = relayInfo.ChannelMeta.ApiKey
		}
		if relayInfo.ChannelMeta.ChannelType == constant.ChannelTypeTaskPlugin {
			if credential, ok := jsplugin.ParseCredential(relayInfo.ChannelMeta.ApiKey); ok {
				privateData.CredentialAccount = credential.AccountID
			}
		}
		if relayInfo.UpstreamModelName != "" {
			properties.UpstreamModelName = relayInfo.UpstreamModelName
		}
		if relayInfo.OriginModelName != "" {
			properties.OriginModelName = relayInfo.OriginModelName
		}
		if relayInfo.TaskRelayInfo != nil && relayInfo.TaskRelayInfo.Video != nil {
			video := *relayInfo.TaskRelayInfo.Video
			properties.Video = &video
		}
	}

	// 使用预生成的公开 ID（如果有），否则新生成
	taskID := ""
	if relayInfo.TaskRelayInfo != nil && relayInfo.TaskRelayInfo.PublicTaskID != "" {
		taskID = relayInfo.TaskRelayInfo.PublicTaskID
	} else {
		taskID = GenerateTaskID()
	}

	t := &Task{
		TaskID:      taskID,
		UserId:      relayInfo.UserId,
		Group:       relayInfo.UsingGroup,
		SubmitTime:  time.Now().Unix(),
		Status:      TaskStatusNotStart,
		Progress:    "0%",
		ChannelId:   relayInfo.ChannelId,
		Platform:    platform,
		Properties:  properties,
		PrivateData: privateData,
	}
	return t
}

func TaskGetAllUserTask(userId int, startIdx int, num int, queryParams SyncTaskQueryParams) []*Task {
	var tasks []*Task
	var err error

	// 初始化查询构建器
	query := DB.Where("user_id = ?", userId)

	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	if queryParams.Status != "" {
		query = query.Where("status = ?", queryParams.Status)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.StartTimestamp != 0 {
		// 假设您已将前端传来的时间戳转换为数据库所需的时间格式，并处理了时间戳的验证和解析
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}

	// 获取数据
	// Task lists never render the persisted upstream snapshot; the dashboard
	// loads media through the artifacts endpoint instead.
	err = query.Omit("channel_id", "data").Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}

	return tasks
}

func TaskGetAllTasks(startIdx int, num int, queryParams SyncTaskQueryParams) []*Task {
	var tasks []*Task
	var err error

	// 初始化查询构建器
	query := DB

	// 添加过滤条件
	if queryParams.ChannelID != "" {
		query = query.Where("channel_id = ?", queryParams.ChannelID)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.UserID != "" {
		query = query.Where("user_id = ?", queryParams.UserID)
	}
	if len(queryParams.UserIDs) != 0 {
		query = query.Where("user_id in (?)", queryParams.UserIDs)
	}
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	if queryParams.Status != "" {
		query = query.Where("status = ?", queryParams.Status)
	}
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}

	// 获取数据
	err = query.Omit("data").Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}

	return tasks
}

// unfinishedTasks keeps tasks whose status is neither FAILURE nor SUCCESS.
// It writes the condition as the ranges around the two terminal statuses
// (FAILURE sorts before SUCCESS), so the database reads only unfinished rows
// from the status index instead of scanning every finished task.
func unfinishedTasks(tx *gorm.DB) *gorm.DB {
	return tx.Where("status < ? OR (status > ? AND status < ?) OR status > ?",
		TaskStatusFailure, TaskStatusFailure, TaskStatusSuccess, TaskStatusSuccess)
}

func GetTimedOutUnfinishedTasks(cutoffUnix int64, limit int) []*Task {
	var tasks []*Task
	err := DB.Scopes(unfinishedTasks).
		Where("platform != ?", constant.TaskPlatformOpenAIImage).
		Where("status NOT IN ?", []TaskStatus{TaskStatusReserving, TaskStatusCheckpointPending}).
		Where("submit_time < ?", cutoffUnix).
		Order("submit_time").
		Limit(limit).
		Find(&tasks).Error
	if err != nil {
		return nil
	}
	return tasks
}

// GetStaleTaskSubmissionCheckpoints returns ambiguous provider-call fences whose
// result was never made durable. They must never be resubmitted or automatically
// refunded because the provider may already have accepted the original request.
func GetStaleTaskSubmissionCheckpoints(platform constant.TaskPlatform, cutoffUnix int64, limit int) []*Task {
	var tasks []*Task
	err := DB.Where("platform = ?", platform).
		Where("status = ?", TaskStatusCheckpointPending).
		Where("provider_error = ? OR provider_error IS NULL", "").
		Where("updated_at < ?", cutoffUnix).
		Order("updated_at").
		Limit(limit).
		Find(&tasks).Error
	if err != nil {
		return nil
	}
	return tasks
}

// GetPendingTaskSubmissionRefunds returns explicitly rejected provider calls
// whose durable billing refund still needs to complete.
func GetPendingTaskSubmissionRefunds(platform constant.TaskPlatform, limit int) []*Task {
	var tasks []*Task
	err := DB.Where("platform = ?", platform).
		Where("status = ?", TaskStatusCheckpointPending).
		Where("provider_error <> ?", "").
		Order("updated_at").
		Limit(limit).
		Find(&tasks).Error
	if err != nil {
		return nil
	}
	return tasks
}

func GetAllUnFinishSyncTasks(limit int) []*Task {
	var tasks []*Task
	var err error
	// Upstream progress can reach 100% before the task enters a terminal state.
	err = DB.Scopes(unfinishedTasks).
		Where("platform != ?", constant.TaskPlatformOpenAIImage).
		Where("status NOT IN ?", []TaskStatus{TaskStatusReserving, TaskStatusCheckpointPending}).
		Limit(limit).
		Order("id").
		Find(&tasks).Error
	if err != nil {
		return nil
	}
	return tasks
}

// HasUnfinishedSyncTasks reports whether at least one async (Suno/video) task is
// still in progress. It is a cheap existence check (LIMIT 1) used to decide
// whether the async_task_poll system task needs to run; when no task is pending
// the scheduler skips creating a row entirely.
func HasUnfinishedSyncTasks() bool {
	var id int64
	err := DB.Model(&Task{}).
		Scopes(unfinishedTasks).
		Where("platform != ?", constant.TaskPlatformOpenAIImage).
		Where("status NOT IN ?", []TaskStatus{TaskStatusReserving, TaskStatusCheckpointPending}).
		Limit(1).
		Pluck("id", &id).Error
	return err == nil && id != 0
}

func GetByOnlyTaskId(taskId string) (*Task, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var task *Task
	var err error
	err = DB.Where("task_id = ?", taskId).First(&task).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return task, exist, err
}

// GetUniqueByOnlyTaskId resolves a public task identifier only when exactly one
// row owns it. Historical task identifiers were not globally unique, so
// capability-based reads must fail closed instead of selecting an arbitrary
// tenant's row.
func GetUniqueByOnlyTaskId(taskId string) (*Task, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var tasks []*Task
	if err := DB.Where("task_id = ?", taskId).Order("id").Limit(2).Find(&tasks).Error; err != nil {
		return nil, false, err
	}
	if len(tasks) != 1 {
		return nil, false, nil
	}
	return tasks[0], true, nil
}

func GetByTaskId(userId int, taskId string) (*Task, bool, error) {
	if taskId == "" {
		return nil, false, nil
	}
	var task *Task
	var err error
	err = DB.Where("user_id = ? and task_id = ?", userId, taskId).
		First(&task).Error
	exist, err := RecordExist(err)
	if err != nil {
		return nil, false, err
	}
	return task, exist, err
}

func GetImageTaskByTaskID(taskID string) (*Task, bool, error) {
	if taskID == "" {
		return nil, false, nil
	}
	var task Task
	err := DB.Where("task_id = ? AND platform = ?", taskID, constant.TaskPlatformOpenAIImage).First(&task).Error
	exists, err := RecordExist(err)
	if err != nil || !exists {
		return nil, exists, err
	}
	return &task, true, nil
}

func GetImageTaskByClientRequestID(userID int, clientRequestID string) (*Task, bool, error) {
	return GetTaskByClientRequestID(constant.TaskPlatformOpenAIImage, userID, clientRequestID)
}

func GetTaskByClientRequestID(platform constant.TaskPlatform, userID int, clientRequestID string) (*Task, bool, error) {
	if platform == "" || userID <= 0 || clientRequestID == "" {
		return nil, false, nil
	}
	var task Task
	err := DB.Where(
		"platform = ? AND user_id = ? AND client_request_id = ?",
		platform,
		userID,
		clientRequestID,
	).First(&task).Error
	exists, err := RecordExist(err)
	if err != nil || !exists {
		return nil, exists, err
	}
	return &task, true, nil
}

func GetByTaskIds(userId int, taskIds []any) ([]*Task, error) {
	if len(taskIds) == 0 {
		return nil, nil
	}
	var tasks []*Task
	err := DB.
		Where("user_id = ? and task_id in (?)", userId, taskIds).
		Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

func GetByTaskIdsForPlatforms(userID int, platforms []constant.TaskPlatform, taskIDs []string) ([]*Task, error) {
	if len(platforms) == 0 || len(taskIDs) == 0 {
		return nil, nil
	}
	var tasks []*Task
	err := DB.
		Where("user_id = ? AND platform IN ? AND task_id IN ?", userID, platforms, taskIDs).
		Find(&tasks).Error
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

// GetTaskForProtocolObservation reloads one public task through the ownership
// boundary used by long-lived plugin protocol observers. A missing task,
// foreign user, and wrong plugin platform are deliberately indistinguishable.
func GetTaskForProtocolObservation(ctx context.Context, userID int, platform constant.TaskPlatform, taskID string) (*Task, bool, error) {
	if taskID == "" {
		return nil, false, nil
	}
	var task Task
	err := DB.WithContext(ctx).
		Where("user_id = ? AND platform = ? AND task_id = ?", userID, platform, taskID).
		First(&task).Error
	exists, err := RecordExist(err)
	if err != nil || !exists {
		return nil, exists, err
	}
	return &task, true, nil
}

func (Task *Task) Insert() error {
	return Task.InsertWithContext(context.Background())
}

// InsertWithContext creates the row. omitColumns are left out of the INSERT
// (for example "data" when the submit route discards the upstream snapshot)
// while the in-memory task keeps its values for presentation.
func (Task *Task) InsertWithContext(ctx context.Context, omitColumns ...string) error {
	tx := DB.WithContext(ctx)
	if len(omitColumns) > 0 {
		tx = tx.Omit(omitColumns...)
	}
	return tx.Create(Task).Error
}

type taskSnapshot struct {
	Status       TaskStatus
	Progress     string
	StartTime    int64
	FinishTime   int64
	FailReason   string
	ResultURL    string
	Data         json.RawMessage
	PluginState  json.RawMessage
	PollFailures int
}

func (s taskSnapshot) Equal(other taskSnapshot) bool {
	return s.Status == other.Status &&
		s.Progress == other.Progress &&
		s.StartTime == other.StartTime &&
		s.FinishTime == other.FinishTime &&
		s.FailReason == other.FailReason &&
		s.ResultURL == other.ResultURL &&
		bytes.Equal(s.Data, other.Data) &&
		bytes.Equal(s.PluginState, other.PluginState) &&
		s.PollFailures == other.PollFailures
}

func (t *Task) Snapshot() taskSnapshot {
	return taskSnapshot{
		Status:       t.Status,
		Progress:     t.Progress,
		StartTime:    t.StartTime,
		FinishTime:   t.FinishTime,
		FailReason:   t.FailReason,
		ResultURL:    t.PrivateData.ResultURL,
		Data:         t.Data,
		PluginState:  t.PrivateData.PluginState,
		PollFailures: t.PrivateData.PollFailures,
	}
}

func (Task *Task) Update() error {
	var err error
	err = DB.Save(Task).Error
	return err
}

func (t *Task) UpdateQuota() error {
	return DB.Model(t).Update("quota", t.Quota).Error
}

// UpdateWithStatus performs a conditional UPDATE guarded by fromStatus (CAS).
// Returns (true, nil) if this caller won the update, (false, nil) if
// another process already moved the task out of fromStatus. MySQL commonly
// reports changed rows rather than matched rows, so a same-value no-op update
// can also return false even when the status predicate still matched.
//
// Uses Model().Select("*").Updates() instead of Save() because GORM's Save
// falls back to INSERT ON CONFLICT when the WHERE-guarded UPDATE matches
// zero rows, which silently bypasses the CAS guard.
func (t *Task) UpdateWithStatus(fromStatus TaskStatus) (bool, error) {
	result := DB.Model(t).Where("status = ?", fromStatus).Select("*").Updates(t)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// CompleteSubmissionCheckpoint makes an accepted asynchronous provider task
// pollable only after its upstream identity and sanitized response are durable.
func (t *Task) CompleteSubmissionCheckpoint(upstreamTaskID string, data json.RawMessage, quota int) (bool, error) {
	if t == nil || t.ID == 0 || t.TaskID == "" {
		return false, errors.New("persisted task submission checkpoint is required")
	}
	if upstreamTaskID == "" {
		return false, errors.New("upstream task ID is required")
	}
	if quota < 0 || quota > common.MaxQuota {
		return false, errors.New("task quota is out of range")
	}

	privateData := t.PrivateData
	privateData.UpstreamTaskID = upstreamTaskID
	updatedAt := common.GetTimestamp()
	completed := false
	var durable Task
	err := DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&Task{}).
			Where("id = ? AND task_id = ? AND status = ?", t.ID, t.TaskID, TaskStatusCheckpointPending).
			Updates(map[string]any{
				"status":       TaskStatusNotStart,
				"progress":     "0%",
				"quota":        quota,
				"private_data": privateData,
				"data":         data,
				"updated_at":   updatedAt,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			if err := armPreparedTaskWebhookTx(tx, t.TaskID, updatedAt); err != nil {
				return err
			}
			completed = true
			return nil
		}

		if err := tx.Where("id = ? AND task_id = ?", t.ID, t.TaskID).First(&durable).Error; err != nil {
			return err
		}
		if durable.Status != TaskStatusNotStart ||
			durable.Progress != "0%" ||
			durable.Quota != quota ||
			durable.PrivateData.UpstreamTaskID != upstreamTaskID ||
			!bytes.Equal(durable.Data, data) {
			return nil
		}
		if err := armPreparedTaskWebhookTx(tx, t.TaskID, updatedAt); err != nil {
			return err
		}
		completed = true
		return nil
	})
	if err != nil {
		var recovered Task
		reloadErr := DB.Where("id = ? AND task_id = ?", t.ID, t.TaskID).First(&recovered).Error
		if reloadErr == nil &&
			recovered.Status == TaskStatusNotStart &&
			recovered.Progress == "0%" &&
			recovered.Quota == quota &&
			recovered.PrivateData.UpstreamTaskID == upstreamTaskID &&
			bytes.Equal(recovered.Data, data) {
			if armErr := ArmPreparedTaskWebhook(t.TaskID); armErr != nil {
				return false, errors.Join(err, armErr)
			}
			*t = recovered
			return true, nil
		}
		return false, err
	}
	if !completed {
		return false, nil
	}
	if durable.ID != 0 {
		*t = durable
		return true, nil
	}

	t.Status = TaskStatusNotStart
	t.Progress = "0%"
	t.Quota = quota
	t.PrivateData = privateData
	t.Data = append(t.Data[:0], data...)
	t.UpdatedAt = updatedAt
	return true, nil
}

// MarkSubmissionRejected records the provider's definitive rejection before
// attempting the multi-row billing refund. If that refund is interrupted, the
// polling sweep can distinguish it from an ambiguous provider outcome and retry.
func (t *Task) MarkSubmissionRejected(reason string) (bool, error) {
	if t == nil || t.ID == 0 || t.TaskID == "" || t.Platform != constant.TaskPlatformAutoDL || reason == "" {
		return false, errors.New("persisted rejected AutoDL task and reason are required")
	}
	updatedAt := common.GetTimestamp()
	result := DB.Model(&Task{}).
		Where("id = ? AND task_id = ? AND platform = ? AND status = ?", t.ID, t.TaskID, constant.TaskPlatformAutoDL, TaskStatusCheckpointPending).
		Updates(map[string]any{
			"provider_error": reason,
			"updated_at":     updatedAt,
		})
	if result.Error == nil && result.RowsAffected == 1 {
		t.ProviderError = reason
		t.UpdatedAt = updatedAt
		return true, nil
	}

	var durable Task
	reloadErr := DB.Where("id = ? AND task_id = ? AND platform = ?", t.ID, t.TaskID, constant.TaskPlatformAutoDL).First(&durable).Error
	if reloadErr == nil && durable.Status == TaskStatusCheckpointPending && durable.ProviderError != "" {
		*t = durable
		return true, nil
	}
	if result.Error != nil {
		if reloadErr != nil {
			return false, errors.Join(result.Error, reloadErr)
		}
		return false, result.Error
	}
	if reloadErr != nil {
		return false, reloadErr
	}
	return false, nil
}

// RefreshSuccessResult merges a newly issued result URL into the latest task
// private data under a row lock. Refreshing signed URLs must not overwrite
// status-preserving billing or credential metadata written by another worker.
func (t *Task) RefreshSuccessResult(resultURL string, data json.RawMessage, refreshedAt int64) (bool, error) {
	if t == nil || t.ID == 0 || t.TaskID == "" || resultURL == "" || refreshedAt <= 0 {
		return false, errors.New("persisted successful task and result URL are required")
	}

	updated := false
	var mergedPrivateData TaskPrivateData
	var currentData json.RawMessage
	var currentUpdatedAt int64
	err := DB.Transaction(func(tx *gorm.DB) error {
		var current Task
		query := lockForUpdate(tx).
			Select("id", "task_id", "status", "private_data", "data", "updated_at").
			Where("id = ? AND task_id = ? AND status = ?", t.ID, t.TaskID, TaskStatusSuccess).
			Limit(1).
			Find(&current)
		if query.Error != nil {
			return query.Error
		}
		if query.RowsAffected == 0 {
			return nil
		}

		mergedPrivateData = current.PrivateData
		mergedPrivateData.ResultURL = resultURL
		mergedPrivateData.ResultRefreshedAt = refreshedAt
		currentData = current.Data
		currentUpdatedAt = current.UpdatedAt
		if current.PrivateData.ResultURL == resultURL &&
			current.PrivateData.ResultRefreshedAt == refreshedAt &&
			bytes.Equal(current.Data, data) {
			return nil
		}

		// A signed-URL refresh is not a task status transition. UpdateColumns
		// skips GORM's timestamp callback so terminal UpdatedAt stays stable.
		result := tx.Model(&Task{}).
			Where("id = ? AND task_id = ? AND status = ?", t.ID, t.TaskID, TaskStatusSuccess).
			UpdateColumns(map[string]any{
				"private_data": mergedPrivateData,
				"data":         data,
			})
		if result.Error != nil {
			return result.Error
		}
		updated = result.RowsAffected == 1
		return nil
	})
	if err != nil {
		return updated, err
	}
	if !updated {
		if mergedPrivateData.ResultURL != "" {
			t.PrivateData = mergedPrivateData
			t.Data = append(t.Data[:0], currentData...)
			t.UpdatedAt = currentUpdatedAt
		}
		return false, nil
	}

	t.PrivateData = mergedPrivateData
	t.Data = append(t.Data[:0], data...)
	t.UpdatedAt = currentUpdatedAt
	return true, nil
}

// ClaimSuccessResultRefresh is the cross-node fence for refreshing an expired
// signed result URL. It records the attempt timestamp before any upstream I/O;
// only one gateway can move a stale timestamp into the current refresh window.
// A failed owner deliberately leaves the short claim in place so another node
// does not immediately amplify the same upstream failure.
func (t *Task) ClaimSuccessResultRefresh(staleBefore int64, claimedAt int64) (bool, error) {
	if t == nil || t.ID == 0 || t.TaskID == "" || staleBefore < 0 || claimedAt <= staleBefore {
		return false, errors.New("persisted successful task and refresh window are required")
	}

	claimed := false
	var current Task
	err := DB.Transaction(func(tx *gorm.DB) error {
		query := lockForUpdate(tx).
			Where("id = ? AND task_id = ? AND status = ?", t.ID, t.TaskID, TaskStatusSuccess).
			Limit(1).
			Find(&current)
		if query.Error != nil {
			return query.Error
		}
		if query.RowsAffected == 0 {
			return nil
		}
		if current.PrivateData.ResultRefreshedAt > staleBefore {
			return nil
		}

		current.PrivateData.ResultRefreshedAt = claimedAt
		result := tx.Model(&Task{}).
			Where("id = ? AND task_id = ? AND status = ?", current.ID, current.TaskID, TaskStatusSuccess).
			UpdateColumn("private_data", current.PrivateData)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("successful task refresh claim lost")
		}
		claimed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if current.ID != 0 {
		*t = current
	}
	return claimed, nil
}

// TaskBulkUpdate performs an unconditional bulk UPDATE by upstream task_id strings.
// Same caveats as TaskBulkUpdateByID — no CAS guard.
func TaskBulkUpdate(taskIds []string, params map[string]any) error {
	if len(taskIds) == 0 {
		return nil
	}
	return DB.Model(&Task{}).
		Where("task_id in (?)", taskIds).
		Updates(params).Error
}

// TaskBulkUpdateByID performs an unconditional bulk UPDATE by primary key IDs.
// WARNING: This function has NO CAS (Compare-And-Swap) guard — it will overwrite
// any concurrent status changes. DO NOT use in billing/quota lifecycle flows
// (e.g., timeout, success, failure transitions that trigger refunds or settlements).
// For status transitions that involve billing, use Task.UpdateWithStatus() instead.
func TaskBulkUpdateByID(ids []int64, params map[string]any) error {
	if len(ids) == 0 {
		return nil
	}
	return DB.Model(&Task{}).
		Where("id in (?)", ids).
		Updates(params).Error
}

type TaskQuotaUsage struct {
	Mode  string  `json:"mode"`
	Count float64 `json:"count"`
}

// TaskCountAllTasks returns total tasks that match the given query params (admin usage)
func TaskCountAllTasks(queryParams SyncTaskQueryParams) int64 {
	var total int64
	query := DB.Model(&Task{})
	if queryParams.ChannelID != "" {
		query = query.Where("channel_id = ?", queryParams.ChannelID)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.UserID != "" {
		query = query.Where("user_id = ?", queryParams.UserID)
	}
	if len(queryParams.UserIDs) != 0 {
		query = query.Where("user_id in (?)", queryParams.UserIDs)
	}
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	if queryParams.Status != "" {
		query = query.Where("status = ?", queryParams.Status)
	}
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}
	_ = query.Count(&total).Error
	return total
}

// TaskCountAllUserTask returns total tasks for given user
func TaskCountAllUserTask(userId int, queryParams SyncTaskQueryParams) int64 {
	var total int64
	query := DB.Model(&Task{}).Where("user_id = ?", userId)
	if queryParams.TaskID != "" {
		query = query.Where("task_id = ?", queryParams.TaskID)
	}
	if queryParams.Action != "" {
		query = query.Where("action = ?", queryParams.Action)
	}
	if queryParams.Status != "" {
		query = query.Where("status = ?", queryParams.Status)
	}
	if queryParams.Platform != "" {
		query = query.Where("platform = ?", queryParams.Platform)
	}
	if queryParams.StartTimestamp != 0 {
		query = query.Where("submit_time >= ?", queryParams.StartTimestamp)
	}
	if queryParams.EndTimestamp != 0 {
		query = query.Where("submit_time <= ?", queryParams.EndTimestamp)
	}
	_ = query.Count(&total).Error
	return total
}
func (t *Task) ToOpenAIVideo() *kitdto.OpenAIVideo {
	openAIVideo := kitdto.NewOpenAIVideo()
	openAIVideo.ID = t.TaskID
	openAIVideo.Status = t.Status.ToVideoStatus()
	openAIVideo.Model = t.Properties.OriginModelName
	openAIVideo.SetProgressStr(t.Progress)
	openAIVideo.CreatedAt = t.CreatedAt
	if t.Status == TaskStatusSuccess {
		if t.FinishTime != 0 {
			openAIVideo.CompletedAt = t.FinishTime
		} else {
			openAIVideo.CompletedAt = t.UpdatedAt
		}
	}
	return openAIVideo
}
