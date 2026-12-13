package model

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/mediaretry"
	commonRelay "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type TaskStatus string

func (t TaskStatus) ToVideoStatus() string {
	var status string
	switch t {
	case TaskStatusNotStart, TaskStatusQueued, TaskStatusSubmitted:
		status = dto.VideoStatusQueued
	case TaskStatusInProgress:
		status = dto.VideoStatusInProgress
	case TaskStatusSuccess:
		status = dto.VideoStatusCompleted
	case TaskStatusFailure:
		status = dto.VideoStatusFailed
	default:
		status = dto.VideoStatusUnknown // Default fallback
	}
	return status
}

const (
	TaskStatusNotStart   TaskStatus = "NOT_START"
	TaskStatusSubmitted             = "SUBMITTED"
	TaskStatusQueued                = "QUEUED"
	TaskStatusInProgress            = "IN_PROGRESS"
	TaskStatusFailure               = "FAILURE"
	TaskStatusSuccess               = "SUCCESS"
	TaskStatusUnknown               = "UNKNOWN"
)

// TaskRefundLegacyCutoff separates tasks created before timeout refunds were
// introduced. Those legacy tasks are failed without an automatic refund.
const TaskRefundLegacyCutoff int64 = 1771718400 // 2026-02-22 00:00:00 UTC

type Task struct {
	ID                int64                 `json:"id" gorm:"primary_key;AUTO_INCREMENT"`
	CreatedAt         int64                 `json:"created_at" gorm:"index"`
	UpdatedAt         int64                 `json:"updated_at"`
	TaskID            string                `json:"task_id" gorm:"type:varchar(191);index"` // 第三方id，不一定有/ song id\ Task id
	Platform          constant.TaskPlatform `json:"platform" gorm:"type:varchar(30);index"` // 平台
	UserId            int                   `json:"user_id" gorm:"index"`
	Group             string                `json:"group" gorm:"type:varchar(50)"` // 修正计费用
	ChannelId         int                   `json:"channel_id" gorm:"index"`
	Quota             int                   `json:"quota"`
	Action            string                `json:"action" gorm:"type:varchar(40);index"` // 任务类型, song, lyrics, description-mode
	Status            TaskStatus            `json:"status" gorm:"type:varchar(20);index"` // 任务状态
	FailReason        string                `json:"fail_reason"`
	SubmitTime        int64                 `json:"submit_time" gorm:"index"`
	StartTime         int64                 `json:"start_time" gorm:"index"`
	FinishTime        int64                 `json:"finish_time" gorm:"index"`
	Progress          string                `json:"progress" gorm:"type:varchar(20);index"`
	AttemptGeneration int64                 `json:"-" gorm:"not null;default:0"`
	Properties        Properties            `json:"properties" gorm:"type:json"`
	Username          string                `json:"username,omitempty" gorm:"-"`
	// 禁止返回给用户，内部可能包含key等隐私信息
	PrivateData TaskPrivateData `json:"-" gorm:"column:private_data;type:json"`
	Data        json.RawMessage `json:"data" gorm:"type:json"`
}

func (t *Task) SetData(data any) {
	b, _ := common.Marshal(data)
	t.Data = json.RawMessage(b)
}

func (t *Task) GetData(v any) error {
	return common.Unmarshal(t.Data, &v)
}

type Properties struct {
	Input             string `json:"input"`
	UpstreamModelName string `json:"upstream_model_name,omitempty"`
	OriginModelName   string `json:"origin_model_name,omitempty"`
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
	AsyncMedia     bool   `json:"async_media,omitempty"`
	Key            string `json:"key,omitempty"`
	UpstreamTaskID string `json:"upstream_task_id,omitempty"` // 上游真实 task ID
	ResultURL      string `json:"result_url,omitempty"`       // 任务成功后的结果 URL（视频地址等）
	// UpstreamAsync freezes the credential-free channel parser used when this
	// task was accepted, so later channel edits cannot change an in-flight job.
	UpstreamAsync *dto.UpstreamAsyncProfile `json:"upstream_async,omitempty"`
	// UpstreamAsyncResponse keeps the latest raw submit or poll snapshot away
	// from public task JSON. It may contain the provider's private result URL.
	UpstreamAsyncResponse  json.RawMessage         `json:"upstream_async_response,omitempty"`
	UpstreamVideoArtifacts []UpstreamVideoArtifact `json:"upstream_video_artifacts,omitempty"`
	ResultDeliveryFallback string                  `json:"result_delivery_fallback,omitempty"`
	// Execution records safe, immutable request provenance. It lives next to
	// other private task state so public task DTOs cannot expose it by accident.
	Execution *TaskExecutionSnapshot `json:"execution,omitempty"`
	// CurrentAttempt is mutable execution identity; Execution retains the original provenance.
	CurrentAttempt *VideoTaskAttempt          `json:"current_attempt,omitempty"`
	VideoRouting   *hostdto.VideoRoutingAudit `json:"video_routing,omitempty"`
	// 计费上下文：用于异步退款/差额结算（轮询阶段读取）
	BillingSource  string              `json:"billing_source,omitempty"`  // "wallet" 或 "subscription"
	SubscriptionId int                 `json:"subscription_id,omitempty"` // 订阅 ID，用于订阅退款
	TokenId        int                 `json:"token_id,omitempty"`        // 令牌 ID，用于令牌额度退款
	NodeName       string              `json:"node_name,omitempty"`       // 发起任务的节点名，轮询结算阶段据此归属日志而非最后查询节点
	BillingContext *TaskBillingContext `json:"billing_context,omitempty"` // 计费参数快照（用于轮询阶段重新计算）
	// RefundedQuota retains the confirmed full refund after the live hold is cleared.
	// Nil identifies historical tasks whose original amount is unknown.
	RefundedQuota *int `json:"refunded_quota,omitempty"`
	// BillingChannelID remains the channel credited by submission accounting,
	// even when a later attempt executes on another compatible channel.
	BillingChannelID   int                  `json:"billing_channel_id,omitempty"`
	MediaRetryFact     *mediaretry.Fact     `json:"media_retry_fact,omitempty"`
	MediaRetryFailedAt int64                `json:"media_retry_failed_at,omitempty"`
	MediaRetryState    *mediaretry.State    `json:"media_retry_state,omitempty"`
	MediaRetryDecision *mediaretry.Decision `json:"media_retry_decision,omitempty"`
	// SubmitAccountingRecorded fences measured video settlement until the
	// submission's usage counters have been persisted in the main database.
	SubmitAccountingRecorded bool `json:"submit_accounting_recorded,omitempty"`
	// DurableBilling distinguishes persisted reservations from legacy batched
	// tasks, whose submit accounting must not be applied a second time.
	DurableBilling bool `json:"durable_billing,omitempty"`
	// A zero value is a valid never-reset period; nil identifies legacy tasks.
	SubscriptionPeriodStart *int64 `json:"subscription_period_start,omitempty"`
	// ResponsesBackground records that the openai_responses create request
	// asked for background:true. Every task is durable and survives client
	// disconnect regardless; this only echoes the protocol-level request
	// attribute back on retrieval snapshots.
	ResponsesBackground bool `json:"responses_background,omitempty"`
	// PluginState is plugin-owned cross-round data. Unlike Task.Data it is
	// only replaced when a hook explicitly returns state.
	PluginState json.RawMessage `json:"plugin_state,omitempty"`
	// PollFailures counts consecutive unrecognized or transient poll outcomes.
	PollFailures           int                      `json:"poll_failures,omitempty"`
	VideoAttempts          []VideoTaskAttempt       `json:"video_attempts,omitempty"`
	VideoTerminalConfirmed bool                     `json:"video_terminal_confirmed,omitempty"`
	VideoReconciliation    *VideoTaskReconciliation `json:"video_reconciliation,omitempty"`
}

func (p TaskPrivateData) HasUpstreamVideoDeliveryDecision() bool {
	return len(p.UpstreamVideoArtifacts) > 0 || p.ResultDeliveryFallback != ""
}

// VideoTaskReconciliation preserves an uncertain upstream operation and its
// reservation. The deadline is frozen until an operator explicitly resumes
// queries; resuming never creates another upstream operation.
type VideoTaskReconciliation struct {
	StartedAt      int64  `json:"started_at"`
	DeadlineAt     int64  `json:"deadline_at"`
	NextPollAt     int64  `json:"next_poll_at"`
	ManualRequired bool   `json:"manual_required"`
	ObserveOnly    bool   `json:"observe_only,omitempty"`
	Reason         string `json:"reason"`
	Revision       int64  `json:"revision"`
}

// VideoTaskAttempt keeps the failed native operation separate from a later
// submission. Diagnostics are sanitized by the caller before persistence.
type VideoTaskAttempt struct {
	PluginKey       string               `json:"plugin_key,omitempty"`
	PluginVersion   string               `json:"plugin_version,omitempty"`
	PluginHash      string               `json:"plugin_hash,omitempty"`
	UpstreamModel   string               `json:"upstream_model,omitempty"`
	MixedVideo      bool                 `json:"mixed_video,omitempty"`
	Generation      int64                `json:"generation"`
	ChannelID       int                  `json:"channel_id,omitempty"`
	Decision        *mediaretry.Decision `json:"retry_decision,omitempty"`
	UpstreamTaskID  string               `json:"upstream_task_id"`
	RefundOnFailure bool                 `json:"refund_on_failure,omitempty"`
	Status          string               `json:"status"`
	Reason          string               `json:"reason"`
	StartedAt       int64                `json:"started_at"`
	FinishedAt      int64                `json:"finished_at"`
}

// BillingChannelID identifies the immutable submission accounting owner.
// Legacy tasks that never switched channels need no backfill.
func (t *Task) BillingChannelID() int {
	if t.PrivateData.BillingChannelID > 0 {
		return t.PrivateData.BillingChannelID
	}
	return t.ChannelId
}

// VideoRecoveryQuotaValid retains legacy nonzero holds and permits a frozen
// mixed retail contract whose explicit price is zero. Durable markers are still
// checked separately by every recovery transaction.
func (t *Task) VideoRecoveryQuotaValid() bool {
	return t.Quota > 0 || t.Quota == 0 && t.PrivateData.CurrentAttempt != nil && t.PrivateData.CurrentAttempt.MixedVideo
}

type TaskExecutionSnapshot struct {
	VideoModelConfig *dto.TaskVideoModelConfig `json:"video_model_config,omitempty"`
	RequestID        string                    `json:"request_id,omitempty"`
	RequestPath      string                    `json:"request_path,omitempty"`
	TaskPlugin       *TaskPluginSnapshot       `json:"task_plugin,omitempty"`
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
	ModelPrice      float64                      `json:"model_price,omitempty"`       // 模型单价
	GroupRatio      float64                      `json:"group_ratio,omitempty"`       // 分组倍率
	ModelRatio      float64                      `json:"model_ratio,omitempty"`       // 模型倍率
	OtherRatios     map[string]float64           `json:"other_ratios,omitempty"`      // 附加倍率（时长、分辨率等）
	OriginModelName string                       `json:"origin_model_name,omitempty"` // 模型名称，必须为OriginModelName
	PerCallBilling  bool                         `json:"per_call_billing,omitempty"`  // 按次计费：跳过轮询阶段的差额结算
	TieredSnapshot  *billingexpr.BillingSnapshot `json:"tiered_snapshot,omitempty"`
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
		return t.PrivateData.ResultURL
	}
	return t.FailReason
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
	if !p.AsyncMedia && p.Key == "" && p.UpstreamTaskID == "" && p.ResultURL == "" &&
		p.Execution == nil && p.UpstreamAsync == nil && len(p.UpstreamAsyncResponse) == 0 && len(p.UpstreamVideoArtifacts) == 0 && p.ResultDeliveryFallback == "" && p.BillingSource == "" && p.SubscriptionId == 0 &&
		p.TokenId == 0 && p.NodeName == "" && p.BillingContext == nil && p.RefundedQuota == nil && p.BillingChannelID == 0 && p.MediaRetryFact == nil && p.MediaRetryFailedAt == 0 && p.MediaRetryState == nil && p.MediaRetryDecision == nil && !p.SubmitAccountingRecorded && !p.DurableBilling && p.SubscriptionPeriodStart == nil &&
		!p.ResponsesBackground && len(p.PluginState) == 0 && p.PollFailures == 0 && len(p.VideoAttempts) == 0 && !p.VideoTerminalConfirmed && p.VideoReconciliation == nil {
		return nil, nil
	}
	// 同 Properties.Value:string 避免 PG simple protocol 的 bytea 编码。
	b, err := common.Marshal(p)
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
		privateData.Key = relayInfo.ChannelMeta.ApiKey
		if relayInfo.UpstreamModelName != "" {
			properties.UpstreamModelName = relayInfo.UpstreamModelName
		}
		if relayInfo.OriginModelName != "" {
			properties.OriginModelName = relayInfo.OriginModelName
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

func (t *Task) IsDramaSeedAudio() bool {
	return t != nil && t.Platform == "drama" && t.Action == constant.DramaSeedAudioAction &&
		t.Properties.OriginModelName == constant.DramaSeedAudioModel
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
	err = query.Omit("channel_id").Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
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
	err = query.Order("id desc").Limit(num).Offset(startIdx).Find(&tasks).Error
	if err != nil {
		return nil
	}

	return tasks
}

func GetTimedOutUnfinishedTasks(cutoffUnix int64, limit int) []*Task {
	var tasks []*Task
	err := DB.Where("status NOT IN ?", []string{TaskStatusFailure, TaskStatusSuccess}).
		Scopes(excludeLocallyTerminatedMediaTasks).
		Where("submit_time < ?", cutoffUnix).
		Order("submit_time").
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
	// Only a settled terminal status completes a task; provider progress is advisory.
	err = DB.Where("status NOT IN ?", []string{TaskStatusFailure, TaskStatusSuccess}).Scopes(excludeLocallyTerminatedMediaTasks).Limit(limit).Order("id").Find(&tasks).Error
	if err != nil {
		return nil
	}
	return tasks
}

// GetUnfinishedSyncTaskPage walks unfinished tasks by primary key. A positive
// cutoff restricts the page to timed-out tasks; zero includes every pending task.
func GetUnfinishedSyncTaskPage(ctx context.Context, afterID, cutoffUnix int64, limit int) ([]*Task, error) {
	var tasks []*Task
	query := DB.WithContext(ctx).
		Where("status NOT IN ?", []string{TaskStatusFailure, TaskStatusSuccess}).
		Scopes(excludeLocallyTerminatedMediaTasks).
		Where("id > ?", afterID)
	if cutoffUnix > 0 {
		query = query.Where("submit_time < ?", cutoffUnix)
	}
	err := query.Order("id").Limit(max(limit, 1)).Find(&tasks).Error
	return tasks, err
}

// HasUnfinishedSyncTasks reports whether at least one async (Suno/video) task is
// still in progress. It is a cheap existence check (LIMIT 1) used to decide
// whether the async_task_poll system task needs to run; when no task is pending
// the scheduler skips creating a row entirely.
func HasUnfinishedSyncTasks() bool {
	var id int64
	err := DB.Model(&Task{}).
		Where("status != ?", TaskStatusFailure).
		Where("status != ?", TaskStatusSuccess).
		Scopes(excludeLocallyTerminatedMediaTasks).
		Limit(1).
		Pluck("id", &id).Error
	return err == nil && id != 0
}

func excludeLocallyTerminatedMediaTasks(query *gorm.DB) *gorm.DB {
	tasksTable := query.NamingStrategy.TableName("Task")
	jobsTable := query.NamingStrategy.TableName("AsyncMediaJob")
	stopped := query.Session(&gorm.Session{NewDB: true}).Model(&AsyncMediaJob{}).Select("1")
	for _, field := range []string{"task_id", "user_id", "attempt_generation"} {
		stopped = stopped.Where(clause.Eq{Column: clause.Column{Table: jobsTable, Name: field}, Value: clause.Column{Table: tasksTable, Name: field}})
	}
	stopped = stopped.Where("status = ? AND reference_recovery_stage IN ?", "failed", []string{"age_limit_refund", "age_limit_unknown", "age_limit_complete"})
	return query.Where("NOT EXISTS (?)", stopped)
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

func (Task *Task) InsertWithContext(ctx context.Context) error {
	if Task.PrivateData.AsyncMedia {
		return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(Task).Error; err != nil {
				return err
			}
			return recordAsyncMediaNativeTaskTx(tx, *Task, true)
		})
	}
	return DB.WithContext(ctx).Create(Task).Error
}

type taskSnapshot struct {
	AttemptGeneration      int64
	UpstreamTaskID         string
	VideoTerminalConfirmed bool
	Status                 TaskStatus
	Progress               string
	StartTime              int64
	FinishTime             int64
	FailReason             string
	ResultURL              string
	Data                   json.RawMessage
	PluginState            json.RawMessage
	PollFailures           int
	HasVideoReconciliation bool
	VideoReconciliation    VideoTaskReconciliation
}

// TaskPollingSnapshot is the expected persisted state for a poll update.
type TaskPollingSnapshot = taskSnapshot

func (s taskSnapshot) Equal(other taskSnapshot) bool {
	return s.AttemptGeneration == other.AttemptGeneration && s.UpstreamTaskID == other.UpstreamTaskID && s.VideoTerminalConfirmed == other.VideoTerminalConfirmed && s.Status == other.Status &&
		s.HasVideoReconciliation == other.HasVideoReconciliation && s.VideoReconciliation == other.VideoReconciliation &&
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
	snapshot := taskSnapshot{
		AttemptGeneration:      t.AttemptGeneration,
		UpstreamTaskID:         t.PrivateData.UpstreamTaskID,
		VideoTerminalConfirmed: t.PrivateData.VideoTerminalConfirmed,
		Status:                 t.Status,
		Progress:               t.Progress,
		StartTime:              t.StartTime,
		FinishTime:             t.FinishTime,
		FailReason:             t.FailReason,
		ResultURL:              t.PrivateData.ResultURL,
		Data:                   t.Data,
		PluginState:            t.PrivateData.PluginState,
		PollFailures:           t.PrivateData.PollFailures,
	}
	if t.PrivateData.VideoReconciliation != nil {
		snapshot.HasVideoReconciliation = true
		snapshot.VideoReconciliation = *t.PrivateData.VideoReconciliation
	}
	return snapshot
}

// UpdatePollingState rejects stale same-status responses as well as terminal
// transitions. The row lock also serializes an operator's reconciliation resume.
func (t *Task) UpdatePollingState(ctx context.Context, before TaskPollingSnapshot) (bool, error) {
	if !t.PrivateData.AsyncMedia {
		return t.UpdateWithStatus(before.Status)
	}
	if t.Status == TaskStatusSuccess || t.Status == TaskStatusFailure {
		return false, errors.New("terminal polling updates require task settlement")
	}
	won := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current Task
		if err := lockForUpdate(tx).Where("id = ?", t.ID).Take(&current).Error; err != nil {
			return err
		}
		if !current.Snapshot().Equal(before) {
			return nil
		}
		// Submission accounting may have been confirmed since the query began.
		// Merge only poll-owned fields; never overwrite quota or billing state.
		privateData := current.PrivateData
		privateData.ResultURL = t.PrivateData.ResultURL
		privateData.UpstreamAsyncResponse = t.PrivateData.UpstreamAsyncResponse
		privateData.PluginState = t.PrivateData.PluginState
		privateData.PollFailures = t.PrivateData.PollFailures
		privateData.VideoTerminalConfirmed = t.PrivateData.VideoTerminalConfirmed
		privateData.VideoReconciliation = t.PrivateData.VideoReconciliation
		result := tx.Model(t).Where("id = ? AND status = ? AND attempt_generation = ?", t.ID, before.Status, before.AttemptGeneration).Updates(map[string]any{
			"status": t.Status, "progress": t.Progress, "submit_time": t.SubmitTime,
			"start_time": t.StartTime, "finish_time": t.FinishTime, "fail_reason": t.FailReason,
			"data": t.Data, "private_data": privateData,
		})
		won = result.RowsAffected > 0
		if won {
			t.PrivateData, t.Quota = privateData, current.Quota
		}
		if result.Error != nil || !won || privateData.VideoReconciliation == nil {
			return result.Error
		}
		projection := tx.Model(&AsyncMediaJob{}).Where("task_id = ? AND user_id = ? AND attempt_generation = ? AND status IN ?", t.TaskID, t.UserId, t.AttemptGeneration, []string{"queued", "submitting", "submitted", "reconciling", "expired"}).Updates(map[string]any{"status": "reconciling", "next_attempt_at": 0})
		if projection.Error != nil || projection.RowsAffected == 0 {
			return projection.Error
		}
		return tx.Where("kind = ? AND task_id = ? AND outcome <> ?", "video", t.TaskID, "success").Delete(&TaskPerfSample{}).Error
	})
	return won, err
}

// ResumeAsyncVideoReconciliation opens another bounded query window for an
// existing operation. False means the task is no longer awaiting manual review.
func ResumeAsyncVideoReconciliation(ctx context.Context, taskID string, userID int, windowSeconds int64) (*Task, bool, error) {
	if windowSeconds < 60 || windowSeconds > 10080*60 {
		return nil, false, errors.New("invalid video reconciliation window")
	}
	var task Task
	won := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).Where("task_id = ? AND user_id = ?", taskID, userID).Take(&task).Error; err != nil {
			return err
		}
		state := task.PrivateData.VideoReconciliation
		if !task.PrivateData.AsyncMedia || task.Status == TaskStatusSuccess || task.Status == TaskStatusFailure || task.PrivateData.UpstreamTaskID == "" || state == nil || !state.ManualRequired {
			return nil
		}
		now := time.Now().Unix()
		task.PrivateData.VideoReconciliation = &VideoTaskReconciliation{StartedAt: now, DeadlineAt: now + windowSeconds, Revision: state.Revision + 1, Reason: state.Reason, ObserveOnly: true}
		task.PrivateData.PollFailures = 0
		result := tx.Model(&task).Where("id = ? AND status = ? AND attempt_generation = ?", task.ID, task.Status, task.AttemptGeneration).Update("private_data", task.PrivateData)
		won = result.RowsAffected > 0
		if result.Error != nil || !won {
			return result.Error
		}
		projection := tx.Model(&AsyncMediaJob{}).Where("task_id = ? AND user_id = ? AND attempt_generation = ? AND status IN ?", task.TaskID, task.UserId, task.AttemptGeneration, []string{"submitted", "reconciling", "expired"}).Updates(map[string]any{"status": "reconciling", "storage_status": "pending", "next_attempt_at": 0})
		if projection.Error != nil || projection.RowsAffected == 0 {
			return projection.Error
		}
		return tx.Where("kind = ? AND task_id = ? AND outcome <> ?", "video", task.TaskID, "success").Delete(&TaskPerfSample{}).Error
	})
	return &task, won, err
}

func (Task *Task) Update() error {
	return DB.Model(Task).Where("id = ? AND attempt_generation = ?", Task.ID, Task.AttemptGeneration).Select("*").Updates(Task).Error
}

func (t *Task) UpdateQuota() error {
	return DB.Model(t).Where("id = ? AND attempt_generation = ?", t.ID, t.AttemptGeneration).Update("quota", t.Quota).Error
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
	result := DB.Model(t).Where("id = ? AND status = ? AND attempt_generation = ?", t.ID, fromStatus, t.AttemptGeneration).Select("*").Updates(t)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// TaskBulkUpdateByID updates only legacy generation-zero tasks by primary key.
// Recovery attempts require individual generation-aware compare-and-set writes.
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
		Where("attempt_generation = ?", 0).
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
func (t *Task) ToOpenAIVideo() *dto.OpenAIVideo {
	openAIVideo := dto.NewOpenAIVideo()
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
