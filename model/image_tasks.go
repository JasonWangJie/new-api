package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/mediaretry"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	upstreamImageResultEvent         = "upstream_result_received"
	ImageResultDeliveryFallbackEvent = "result_delivery_fallback"
)

// EraseExpiredAsyncImageTaskContent preserves accounting and idempotency
// tombstones while removing expired prompt, payload and reference content.
func EraseExpiredAsyncImageTaskContent(ctx context.Context) error {
	now := time.Now().Unix()
	policies := []struct {
		condition string
		statuses  []string
		bounds    []any
		updates   map[string]any
	}{
		{"status IN ? AND expires_at > 0 AND expires_at <= ? AND (prompt_summary <> '' OR request_cipher IS NOT NULL OR reference_urls <> '')", []string{ImageTaskSucceeded, ImageTaskFailed, ImageTaskExpired, ImageTaskExecutionUnknown}, []any{now}, map[string]any{"prompt_summary": "", "request_cipher": nil, "reference_urls": ""}},
		{"status IN ? AND ((request_retain_until > 0 AND request_retain_until <= ?) OR (finished_at > 0 AND finished_at <= ?)) AND request_cipher IS NOT NULL", []string{ImageTaskFailed, ImageTaskExpired, ImageTaskExecutionUnknown}, []any{now, now - MediaReplayRetentionSeconds}, map[string]any{"request_cipher": nil}},
	}
	var failures []error
	for _, policy := range policies {
		var ids []int
		args := append([]any{policy.statuses}, policy.bounds...)
		if err := DB.WithContext(ctx).Model(&AsyncImageTask{}).Where(policy.condition, args...).Order("id").Limit(200).Pluck("id", &ids).Error; err != nil {
			failures = append(failures, err)
			continue
		}
		if len(ids) == 0 {
			continue
		}
		// Recheck retention and terminal state after selection so active recovery
		// remains protected even when it races this bounded maintenance batch.
		if err := DB.WithContext(ctx).Model(&AsyncImageTask{}).Where("id IN ?", ids).Where(policy.condition, args...).Updates(policy.updates).Error; err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// AcceptAsyncImageTask serializes admission on its user and Token and commits the task,
// idempotency binding, input references, event and queue command together.
func AcceptAsyncImageTask(ctx context.Context, task AsyncImageTask, keyHash string, inputIds []string, replay ...*MediaReplaySnapshot) (AsyncImageTask, bool, error) {
	if len(replay) > 1 {
		return task, false, ErrImageConflict
	}
	if keyHash != "" {
		var prior AsyncImageIdempotency
		err := DB.WithContext(ctx).Where("token_id = ? AND key_hash = ?", task.TokenId, keyHash).Take(&prior).Error
		if err == nil {
			if prior.RequestHash != task.RequestHash {
				return task, false, ErrImageConflict
			}
			err = DB.WithContext(ctx).Where("task_id = ?", prior.TaskId).Take(&task).Error
			return task, true, err
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return task, false, err
		}
	}
	now := time.Now().Unix()
	task.Status = ImageTaskQueued
	task.BillingStatus = "pending"
	task.Version = 1
	task.CreatedAt = now
	task.UpdatedAt = now
	task.NextAttemptAt = now
	task.HasReplaySnapshot = len(replay) == 1 && replay[0] != nil
	reused := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id").Where("id = ?", task.UserId).Take(&user).Error; err != nil {
			return err
		}
		var token Token
		if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", task.TokenId, task.UserId).Take(&token).Error; err != nil {
			return err
		}
		if keyHash != "" {
			var prior AsyncImageIdempotency
			err := tx.Where("token_id = ? AND key_hash = ?", task.TokenId, keyHash).Take(&prior).Error
			if err == nil {
				if prior.RequestHash != task.RequestHash {
					return ErrImageConflict
				}
				reused = true
				return tx.Where("task_id = ?", prior.TaskId).Take(&task).Error
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		if err := enforceAsyncAdmission(tx, &AsyncImageTask{}, task.UserId, task.TokenId, len(task.RequestCipher)); err != nil {
			return err
		}
		if keyHash != "" {
			if err := tx.Create(&AsyncImageIdempotency{TokenId: task.TokenId, KeyHash: keyHash, RequestHash: task.RequestHash, TaskId: task.TaskId}).Error; err != nil {
				return err
			}
		}
		if err := tx.Create(&task).Error; err != nil {
			return err
		}
		if task.HasReplaySnapshot {
			if err := createMediaReplaySnapshot(tx, MediaReplayImage, task.TaskId, replay[0]); err != nil {
				return err
			}
		}
		if err := bindImageInputReferences(tx, task.TaskId, task.TokenId, inputIds, now); err != nil {
			return err
		}
		event := AsyncImageEvent{TaskId: task.TaskId, EventKey: common.GetUUID(), EventType: "accepted", Status: task.Status, CreatedAt: now}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		return tx.Create(&ImageOutbox{EventKey: event.EventKey, Kind: "execute", AggregateId: task.TaskId, Status: "pending", CreatedAt: now, NextAttemptAt: now}).Error
	})
	if err != nil && keyHash != "" {
		var prior AsyncImageIdempotency
		if lookupErr := DB.WithContext(ctx).Where("token_id = ? AND key_hash = ?", task.TokenId, keyHash).Take(&prior).Error; lookupErr == nil {
			if prior.RequestHash != task.RequestHash {
				return task, false, ErrImageConflict
			}
			lookupErr = DB.WithContext(ctx).Where("task_id = ?", prior.TaskId).Take(&task).Error
			return task, true, lookupErr
		}
	}
	return task, reused, err
}

func ClaimAsyncImageTask(ctx context.Context, id, lease string, seconds int) (AsyncImageTask, error) {
	var task AsyncImageTask
	if err := DB.WithContext(ctx).Where("task_id = ?", id).Take(&task).Error; err != nil {
		return task, err
	}
	now := time.Now().Unix()
	if task.Status != ImageTaskSucceeded && task.Status != ImageTaskFailed && task.CreatedAt <= now-AsyncMediaMaxTaskAgeSeconds {
		if err := FailOverdueAsyncImageTask(ctx, task); err != nil {
			return task, err
		}
		return task, ErrImageConflict
	}
	if task.Terminal() || (task.Status == ImageTaskInvoking && task.UpstreamTaskId == "" && task.UpstreamSucceededAt == 0) || task.NextAttemptAt <= 0 || task.NextAttemptAt > now || task.LeaseExpiresAt > now {
		return task, ErrImageConflict
	}
	updates := map[string]any{"lease_token": lease, "lease_expires_at": now + int64(seconds), "heartbeat_at": now}
	if task.Status == ImageTaskQueued {
		updates["status"] = ImageTaskInvoking
		if task.UpstreamTaskId == "" && task.UpstreamSucceededAt == 0 {
			updates["channel_id"] = 0
			updates["dispatched_at"] = 0
		}
		if task.StartedAt == 0 {
			updates["started_at"] = now
		}
	}
	if err := TransitionImageTask(ctx, task, updates, "claimed", "", ""); err != nil {
		return task, err
	}
	return task, DB.WithContext(ctx).Where("task_id = ? AND lease_token = ?", id, lease).Take(&task).Error
}

// ScheduleAsyncImagePoll releases the current execution lease after an
// upstream asynchronous job has been accepted and durably schedules its next
// status poll. The upstream channel and dispatch marker stay pinned so the
// task cannot be mistaken for a fresh generation request.
func ScheduleAsyncImagePoll(ctx context.Context, task AsyncImageTask, nextAttemptAt int64, eventType, message string) error {
	if task.UpstreamTaskId == "" || nextAttemptAt <= 0 {
		return ErrImageConflict
	}
	updates := map[string]any{
		"status":           ImageTaskInvoking,
		"lease_token":      "",
		"lease_expires_at": 0,
		"next_attempt_at":  nextAttemptAt,
	}
	var decision ImageRetryDecision
	_ = common.UnmarshalJsonStr(task.RetryDecision, &decision)
	decision.Version, decision.Stage, decision.Action, decision.Reason, decision.Rule = 1, "poll", "poll_same_job", "accepted_job", eventType
	decision.Budget, decision.Used, decision.Limit = "poll", task.TransientRetryCount, 0
	decision.NextAttemptAt, decision.RecordedAt = nextAttemptAt, time.Now().Unix()
	encoded, err := common.Marshal(decision)
	if err != nil {
		return err
	}
	updates["retry_decision"] = string(encoded)
	if eventType == "upstream_pending" {
		// Only a valid provider response resets consecutive polling failures.
		updates["transient_retry_count"] = 0
		updates["error_code"], updates["error_message"], updates["public_error_code"] = "", "", 0
	}
	return TransitionImageTask(ctx, task, updates, eventType, message, "execute")
}

// RecordAsyncImageUpstreamResult keeps one result milestone and refreshes its
// public fallback URLs without adding a timeline row on every poll.
func RecordAsyncImageUpstreamResult(ctx context.Context, task AsyncImageTask, urls []string) error {
	encoded, err := common.Marshal(urls)
	if err != nil {
		return err
	}
	return recordAsyncImageUpstreamMilestone(ctx, task, upstreamImageResultEvent, string(encoded))
}

func RecordAsyncImageResultDeliveryFallback(ctx context.Context, task AsyncImageTask, reason string) error {
	return recordAsyncImageUpstreamMilestone(ctx, task, ImageResultDeliveryFallbackEvent, reason)
}

func recordAsyncImageUpstreamMilestone(ctx context.Context, task AsyncImageTask, eventType, message string) error {
	if task.LeaseToken == "" {
		return ErrImageConflict
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current AsyncImageTask
		if err := lockForUpdate(tx).Where("task_id = ? AND lease_token = ? AND lease_expires_at > ? AND status = ?", task.TaskId, task.LeaseToken, time.Now().Unix(), ImageTaskInvoking).Take(&current).Error; err != nil {
			return err
		}
		if current.UpstreamTaskId == "" && current.UpstreamSucceededAt == 0 {
			return ErrImageConflict
		}
		var event AsyncImageEvent
		err := lockForUpdate(tx).Where("task_id = ? AND event_type = ?", task.TaskId, eventType).Take(&event).Error
		if err == nil {
			if event.Message == message {
				return nil
			}
			return tx.Model(&event).Update("message", message).Error
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return tx.Create(&AsyncImageEvent{TaskId: task.TaskId, EventKey: common.GetUUID(), EventType: eventType, Status: ImageTaskUpstreamSucceeded, Message: message, CreatedAt: time.Now().Unix()}).Error
	})
}

func GetAsyncImageUpstreamResultURLs(ctx context.Context, taskID string) ([]string, error) {
	return getAsyncImageUpstreamResultURLs(DB.WithContext(ctx), taskID)
}

func getAsyncImageUpstreamResultURLs(db *gorm.DB, taskID string) ([]string, error) {
	var event AsyncImageEvent
	err := db.Where("task_id = ? AND event_type = ?", taskID, upstreamImageResultEvent).Take(&event).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var urls []string
	if err := common.UnmarshalJsonStr(event.Message, &urls); err != nil {
		return nil, err
	}
	return urls, nil
}

func HeartbeatAsyncImageTask(ctx context.Context, id, lease string, seconds int) error {
	now := time.Now().Unix()
	result := DB.WithContext(ctx).Model(&AsyncImageTask{}).Where("task_id = ? AND lease_token = ? AND lease_expires_at > ?", id, lease, now).Updates(map[string]any{"heartbeat_at": now, "lease_expires_at": now + int64(seconds)})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrImageConflict
	}
	return nil
}

func MarkAsyncImageDispatched(ctx context.Context, task AsyncImageTask, channelId int) error {
	now := time.Now().Unix()
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{"channel_id": channelId, "dispatched_at": now, "progress": 20, "version": task.Version + 1, "updated_at": now}
		query := tx.Model(&AsyncImageTask{}).Where("task_id = ? AND status = ? AND version = ? AND lease_token = ? AND lease_expires_at > ?", task.TaskId, ImageTaskInvoking, task.Version, task.LeaseToken, now)
		if task.Provider == constant.HuahuoImagePluginKey {
			updates["upstream_task_id"] = task.HuahuoImageRequestKey()
			query = query.Where("dispatched_at = ? AND upstream_task_id = ?", 0, "")
		} else if task.RequestType == "upscale" {
			updates["upstream_task_id"] = task.UpscaleSubmissionHandle()
			query = query.Where("dispatched_at = ? AND upstream_task_id = ?", 0, "")
		}
		var checkpoint ImageRetryPolicyState
		recordExecution := false
		if task.RetryPolicyState != "" {
			if err := common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint); err != nil {
				return err
			}
			recordExecution = checkpoint.BuiltinPending || checkpoint.Pending && mediaretry.IsResubmission(checkpoint.Decision.Action)
			if recordExecution {
				if checkpoint.Pending {
					checkpoint.State = mediaretry.Consume(checkpoint.State, checkpoint.Decision)
				}
				checkpoint.Pending = false
				checkpoint.BuiltinPending = false
				checkpoint.ReservedRetry = false
				encoded, err := common.Marshal(checkpoint)
				if err != nil {
					return err
				}
				updates["retry_policy_state"] = string(encoded)
			}
		}
		if task.Attempts != "" {
			updates["attempts"] = task.Attempts
		}
		result := query.Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrImageConflict
		}
		if recordExecution {
			if err := MarkMediaRetryEventExecutedTx(tx, task.TaskId, checkpoint.Decision); err != nil {
				return err
			}
		}
		return tx.Create(&AsyncImageEvent{TaskId: task.TaskId, EventKey: common.GetUUID(), EventType: "upstream_dispatched", Status: ImageTaskInvoking, CreatedAt: now}).Error
	})
}

// HuahuoImageRequestKey is the recovery handle for one generation attempt.
// Persist it with the dispatch barrier before handing the request to HTTP.
func (task AsyncImageTask) HuahuoImageRequestKey() string {
	sum := sha256.Sum256([]byte("huahuo-image-request\x00" + task.TaskId + "\x00" + strconv.Itoa(task.RetryCount)))
	return hex.EncodeToString(sum[:])
}

// UpscaleSubmissionHandle is persisted with dispatch before the POST. An
// upstream receipt replaces it as soon as the actual task ID is known.
func (task AsyncImageTask) UpscaleSubmissionHandle() string {
	sum := sha256.Sum256([]byte("yali-image-upscale\x00" + task.TaskId))
	return "yali:" + hex.EncodeToString(sum[:])
}

// UpscaleFallbackSubmissionHandle identifies the multipart replacement for a
// definitively failed URL submission. The two bodies cannot share a key.
func (task AsyncImageTask) UpscaleFallbackSubmissionHandle() string {
	sum := sha256.Sum256([]byte("yali-image-upscale-file\x00" + task.TaskId))
	return "yali:" + hex.EncodeToString(sum[:])
}

// StartImageRetryPolicyAction records a poll/download/billing attempt at its
// execution boundary without consuming a generation resubmission allowance.
func StartImageRetryPolicyAction(ctx context.Context, task AsyncImageTask) error {
	var checkpoint ImageRetryPolicyState
	if task.RetryPolicyState == "" {
		return nil
	}
	if err := common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint); err != nil {
		return err
	}
	if !checkpoint.Pending && !checkpoint.BuiltinPending || mediaretry.IsResubmission(checkpoint.Decision.Action) {
		return nil
	}
	checkpoint.State = mediaretry.Consume(checkpoint.State, checkpoint.Decision)
	checkpoint.Pending = false
	checkpoint.BuiltinPending = false
	encoded, err := common.Marshal(checkpoint)
	if err != nil {
		return err
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := transitionImageTaskTx(tx, task, map[string]any{"retry_policy_state": string(encoded)}, "retry_policy_action_started", "", ""); err != nil {
			return err
		}
		return MarkMediaRetryEventExecutedTx(tx, task.TaskId, checkpoint.Decision)
	})
}

func RegisterAsyncImageResults(ctx context.Context, task AsyncImageTask, results []AsyncImageResult) error {
	if task.Status != ImageTaskUploading || len(results) != task.ImageCount || len(results) == 0 {
		return ErrImageConflict
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		query := tx.Model(&AsyncImageTask{}).Where("task_id = ? AND version = ? AND status = ? AND lease_token = ? AND lease_expires_at > ?", task.TaskId, task.Version, ImageTaskUploading, task.LeaseToken, time.Now().Unix())
		updated := query.Updates(map[string]any{"status": ImageTaskBillingPending, "result_count": len(results), "version": task.Version + 1, "progress": 85, "updated_at": time.Now().Unix()})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrImageConflict
		}
		for i, result := range results {
			if result.TaskId != task.TaskId || result.ImageIndex != i {
				return ErrImageConflict
			}
			var object ImageStorageObject
			if err := lockForUpdate(tx).Where("object_id = ? AND status = ?", result.ObjectId, "active").Take(&object).Error; err != nil {
				return err
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&result).Error; err != nil {
				return err
			}
			var existing AsyncImageResult
			if err := tx.Where("task_id = ? AND image_index = ?", task.TaskId, i).Take(&existing).Error; err != nil {
				return err
			}
			if existing.ObjectId != result.ObjectId {
				return ErrImageConflict
			}
		}
		return tx.Create(&AsyncImageEvent{TaskId: task.TaskId, EventKey: common.GetUUID(), EventType: "storage_confirmed", Status: ImageTaskBillingPending, CreatedAt: time.Now().Unix()}).Error
	})
}

func CompleteAsyncImageTask(ctx context.Context, task AsyncImageTask, autoArchive bool) error {
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var bill AsyncImageBill
		if err := tx.Where("task_id = ? AND status = ?", task.TaskId, "applied").Take(&bill).Error; err != nil {
			return err
		}
		if bill.LogStatus != "done" && bill.LogStatus != "disabled" {
			return ErrImageConflict
		}
		billingStatus := "succeeded"
		if bill.Quota == 0 {
			billingStatus = "not_billable"
		}
		now := time.Now().Unix()
		updated := tx.Model(&AsyncImageTask{}).Where("task_id = ? AND version = ? AND status = ? AND lease_token = ? AND lease_expires_at > ? AND result_count = image_count AND result_count > 0", task.TaskId, task.Version, ImageTaskBillingPending, task.LeaseToken, now).Updates(map[string]any{"status": ImageTaskSucceeded, "billing_status": billingStatus, "request_cipher": nil, "lease_token": "", "lease_expires_at": 0, "version": task.Version + 1, "progress": 100, "finished_at": now, "updated_at": now, "next_attempt_at": 0, "error_code": "", "error_message": "", "public_error_code": 0})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrImageConflict
		}
		if task.HasReplaySnapshot {
			if err := updateMediaReplaySnapshot(tx, MediaReplayImage, task.TaskId, ImageTaskSucceeded, now); err != nil {
				return err
			}
		}
		if err := recordImageTaskPerfSampleTx(tx, task.TaskId, task.Status); err != nil {
			return err
		}
		if err := tx.Where("task_id = ?", task.TaskId).Delete(&AsyncImageStagingObject{}).Error; err != nil {
			return err
		}
		event := AsyncImageEvent{TaskId: task.TaskId, EventKey: common.GetUUID(), EventType: "completed", Status: ImageTaskSucceeded, CreatedAt: now}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		if task.RetryPolicyState != "" {
			if err := MarkMediaRetryTaskOutcomeTx(tx, task.TaskId, "succeeded"); err != nil {
				return err
			}
		}
		if autoArchive && task.ResultSource != ImageResultSourceUpstream {
			return tx.Create(&ImageOutbox{EventKey: event.EventKey, Kind: "library_archive", AggregateId: task.TaskId, Status: "pending", CreatedAt: now, NextAttemptAt: now}).Error
		}
		return nil
	})
}

func ResumeAsyncImageTask(ctx context.Context, task AsyncImageTask) error {
	return resumeAsyncImageTask(ctx, task, false)
}

// The caller must require administrator authorization and explicit confirmation
// that both the quota cache and durable settlement have been reconciled.
func ResumeAsyncImageTaskAfterQuotaReconciliation(ctx context.Context, task AsyncImageTask) error {
	if task.Status != ImageTaskBillingFailed || task.ErrorCode != "billing_quota_uncertain" {
		return ErrImageConflict
	}
	return resumeAsyncImageTask(ctx, task, true)
}

func resumeAsyncImageTask(ctx context.Context, task AsyncImageTask, quotaReconciled bool) error {
	if task.Status != ImageTaskStorageFailed && task.Status != ImageTaskBillingFailed {
		return ErrImageConflict
	}
	if task.CreatedAt <= time.Now().Unix()-AsyncMediaMaxTaskAgeSeconds {
		return FailOverdueAsyncImageTask(ctx, task)
	}
	if task.ErrorCode == "billing_quota_uncertain" && !quotaReconciled {
		return ErrImageConflict
	}
	var bill AsyncImageBill
	if err := DB.WithContext(ctx).Where("task_id = ?", task.TaskId).Take(&bill).Error; err != nil {
		return err
	}
	status := ImageTaskUpstreamSucceeded
	kind := "postprocess"
	if task.UpstreamSucceededAt > 0 && len(task.RequestCipher) > 0 && task.ImageCount == 0 {
		if bill.Status != "reserved" {
			return ErrImageConflict
		}
		status, kind = ImageTaskInvoking, "execute"
	}
	if task.ResultCount == task.ImageCount && task.ResultCount > 0 {
		status = ImageTaskBillingPending
	}
	decision := ImageRetryDecision{Version: 1, Stage: "recovery", Action: "resume_output", Reason: "manual_recovery", Rule: "postprocess_resume", RecordedAt: time.Now().Unix(), NextAttemptAt: time.Now().Unix(), TotalUsed: task.RetryCount}
	if quotaReconciled {
		decision.Rule = "quota_reconciled_resume"
	}
	encoded, err := common.Marshal(decision)
	if err != nil {
		return err
	}
	updates := map[string]any{"status": status, "error_code": "", "error_message": "", "public_error_code": 0, "retry_decision": string(encoded), "storage_retry_count": 0, "billing_retry_count": 0, "next_attempt_at": time.Now().Unix(), "lease_token": "", "lease_expires_at": 0}
	if quotaReconciled {
		updates["reconciliation_status"] = "quota_confirmed"
	}
	return TransitionImageTask(ctx, task, updates, "resumed", "Post-processing recovery; upstream generation is not repeated", kind)
}

func TerminateAsyncImageTask(ctx context.Context, task AsyncImageTask) error {
	return terminateAsyncImageTask(ctx, task, "admin_terminated")
}

// FailOverdueAsyncImageTask enforces the maximum age without claiming that an
// administrator reconciled an uncertain upstream execution.
func FailOverdueAsyncImageTask(ctx context.Context, task AsyncImageTask) error {
	return terminateAsyncImageTask(ctx, task, "task_age_exceeded")
}

func (task AsyncImageTask) TerminationRequiresReconciliation() bool {
	return task.Status == ImageTaskExecutionUnknown ||
		(task.Status == ImageTaskFailed || task.Status == ImageTaskExpired) && task.ReconciliationStatus == ImagePolicyUnconfirmed ||
		task.Status == ImageTaskFailed && task.ErrorCode == "task_age_exceeded" &&
			(task.ReconciliationStatus == "upstream_unconfirmed" || task.ReconciliationStatus == "quota_unconfirmed")
}

// The caller must require administrator authorization and explicit confirmation
// that uncertain upstream execution and, when needed, quota mutations have been
// checked before releasing funds.
func TerminateAsyncImageTaskAfterReconciliation(ctx context.Context, task AsyncImageTask) error {
	if !task.TerminationRequiresReconciliation() {
		return ErrImageConflict
	}
	return terminateAsyncImageTask(ctx, task, "admin_reconciled")
}

func terminateAsyncImageTask(ctx context.Context, task AsyncImageTask, reason string) error {
	reconciled, ageExceeded := reason == "admin_reconciled", reason == "task_age_exceeded"
	if task.Status == ImageTaskSucceeded || task.Status == ImageTaskFailed && !(reconciled && task.TerminationRequiresReconciliation()) || task.Status == ImageTaskExecutionUnknown && !reconciled && !ageExceeded {
		return ErrImageConflict
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Settlement locks the task before the bill. Keep the same lock order so
		// the terminal state reflects whether the financial transaction committed.
		var current AsyncImageTask
		if err := lockForUpdate(tx).Where("task_id = ?", task.TaskId).Take(&current).Error; err != nil {
			return err
		}
		if current.Status == ImageTaskSucceeded || current.Status == ImageTaskFailed && !(reconciled && current.TerminationRequiresReconciliation()) || current.Status == ImageTaskExecutionUnknown && !reconciled && !ageExceeded || current.Version != task.Version || current.Status != task.Status {
			return ErrImageConflict
		}
		now := time.Now().Unix()
		if ageExceeded && current.CreatedAt > now-AsyncMediaMaxTaskAgeSeconds {
			return ErrImageConflict
		}
		decision := ImageRetryDecision{Version: 1, Stage: "recovery", Action: "stop", Reason: "admin_terminated", Rule: "administrator_termination", RecordedAt: now, TotalUsed: task.RetryCount}
		event, message := "terminated", "Administrator terminated task"
		if ageExceeded {
			decision.Reason, decision.Rule = "task_age_exceeded", "maximum_task_age"
			event, message = "age_limit_failed", "Task exceeded the maximum age of 4 hours"
		} else if reconciled {
			event, message = "admin_reconciled", "Administrator checked upstream execution and approved reservation release"
		}
		encoded, err := common.Marshal(decision)
		if err != nil {
			return err
		}
		updates := map[string]any{"status": ImageTaskFailed, "request_cipher": nil, "request_retain_until": 0, "retry_decision": string(encoded), "lease_token": "", "lease_expires_at": 0, "next_attempt_at": 0, "error_code": "admin_terminated", "public_error_code": 608, "error_message": "Task terminated by administrator", "reconciliation_status": "not_charged", "finished_at": now}
		if ageExceeded {
			updates["error_code"], updates["error_message"] = decision.Reason, message
			// Retry scheduling clears the current dispatch and upstream task ID.
			// Historical attempts do not prove that another operation is active.
			if current.Status == ImageTaskExecutionUnknown || current.ReconciliationStatus == "upstream_unconfirmed" || current.ReconciliationStatus == ImagePolicyUnconfirmed ||
				current.UpstreamSucceededAt == 0 && (current.DispatchedAt > 0 || current.UpstreamTaskId != "") {
				updates["reconciliation_status"] = "upstream_unconfirmed"
			}
			if current.ErrorCode == "billing_quota_uncertain" || current.ErrorCode == "quota_cache_uncertain" || current.ReconciliationStatus == "quota_unconfirmed" {
				updates["reconciliation_status"] = "quota_unconfirmed"
			}
		}
		var bill AsyncImageBill
		if err := lockForUpdate(tx).Where("task_id = ?", task.TaskId).Take(&bill).Error; err == nil {
			switch {
			case bill.Status == "applied":
				updates["reconciliation_status"], updates["billing_status"] = "settled", "succeeded"
				if bill.Quota == 0 {
					updates["billing_status"] = "not_billable"
				}
			case bill.Status == "refunded":
				updates["reconciliation_status"], updates["billing_status"] = "refunded", "refunded"
			case bill.ReservedAt > 0 && (bill.Status == "reserved" || bill.Status == "fixed") && updates["reconciliation_status"] != "upstream_unconfirmed" && updates["reconciliation_status"] != "quota_unconfirmed":
				updates["reconciliation_status"] = "refund_pending"
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if ageExceeded {
			// The age policy revokes even an expired worker lease. The locked
			// row's version and status still fence every late worker mutation.
			current.LeaseToken = ""
		}
		return transitionImageTaskTx(tx, current, updates, event, message, "")
	})
	if err != nil {
		return err
	}
	return RefundAsyncImageReservation(context.WithoutCancel(ctx), task.TaskId)
}

// AsyncImageExecutionDeadline preserves the original task clock and honors at
// most one persisted, bounded opportunity to replace a timed-out accepted job.
func AsyncImageExecutionDeadline(task AsyncImageTask, timeout int) int64 {
	if task.StartedAt <= 0 || timeout <= 0 {
		return 0
	}
	base := task.StartedAt + int64(timeout)
	if task.RequestType == "upscale" && task.DispatchedAt > 0 {
		// YALI can queue for 15 minutes and process for 10 more. Allow room
		// for status polling after that window while keeping the original job.
		return max(base, task.DispatchedAt+int64(30*time.Minute/time.Second))
	}
	deadline := int64(0)
	var attempts []struct {
		Dispatched         bool   `json:"dispatched"`
		RetryOnTimeout     bool   `json:"retry_on_timeout"`
		FinishedAt         int64  `json:"finished_at"`
		UpstreamTaskID     string `json:"upstream_task_id"`
		DeadlineRetryUntil int64  `json:"deadline_retry_until"`
	}
	if common.UnmarshalJsonStr(task.Attempts, &attempts) != nil {
		return base
	}
	for _, attempt := range attempts {
		candidate := attempt.DeadlineRetryUntil
		if !attempt.Dispatched || !attempt.RetryOnTimeout || attempt.FinishedAt <= 0 || attempt.UpstreamTaskID == "" || candidate <= task.StartedAt || attempt.FinishedAt < task.StartedAt || candidate > attempt.FinishedAt+86400 {
			continue
		}
		if task.ExpiresAt > 0 {
			candidate = min(candidate, task.ExpiresAt)
		}
		if deadline == 0 || candidate < deadline {
			deadline = candidate
		}
	}
	if deadline > 0 {
		return deadline
	}
	return base
}

// FailOverdueAsyncImageTasks applies the acceptance-age policy independently of
// whether new asynchronous submissions are enabled or workers are dispatched.
func FailOverdueAsyncImageTasks(ctx context.Context, limit int) error {
	if limit <= 0 {
		return nil
	}
	var tasks []AsyncImageTask
	if err := DB.WithContext(ctx).Where("created_at <= ? AND status NOT IN ?", time.Now().Unix()-AsyncMediaMaxTaskAgeSeconds, []string{ImageTaskSucceeded, ImageTaskFailed}).Order("updated_at, id").Limit(limit).Find(&tasks).Error; err != nil {
		return err
	}
	var failures []error
	for _, task := range tasks {
		err := FailOverdueAsyncImageTask(ctx, task)
		if err == nil || errors.Is(err, ErrImageConflict) {
			continue
		}
		failures = append(failures, err)
		// Rotate damaged rows behind unattempted tasks across bounded scans.
		// A failed refund already has a terminal task and is retried separately.
		if updateErr := DB.WithContext(ctx).Model(&AsyncImageTask{}).Where("task_id = ? AND version = ? AND status = ?", task.TaskId, task.Version, task.Status).Update("updated_at", time.Now().Unix()).Error; updateErr != nil {
			failures = append(failures, updateErr)
		}
	}
	return errors.Join(failures...)
}

func RecoverAsyncImageTasks(ctx context.Context, limit, timeout int, requestRetentionHours int) error {
	now := time.Now().Unix()
	// Grace deadlines live in the existing attempt history. Scan candidates in
	// pages so a live grace window cannot hide older expired tasks behind LIMIT.
	processed, cursor := 0, int64(0)
	for processed < limit {
		var tasks []AsyncImageTask
		if err := DB.WithContext(ctx).Where("id > ? AND ((status = ? AND lease_token <> '' AND lease_expires_at <= ?) OR (status IN ? AND started_at > 0 AND (started_at <= ? OR attempts LIKE ?) AND COALESCE(upstream_succeeded_at, 0) = 0 AND (lease_token = '' OR lease_expires_at <= ?)))", cursor, ImageTaskInvoking, now, []string{ImageTaskInvoking, ImageTaskQueued}, now-int64(timeout), `%"deadline_retry_until":%`, now).Order("id").Limit(limit).Find(&tasks).Error; err != nil {
			return err
		}
		if len(tasks) == 0 {
			break
		}
		for _, task := range tasks {
			cursor = int64(task.Id)
			deadline := AsyncImageExecutionDeadline(task, timeout)
			deadlineExpired := task.UpstreamSucceededAt == 0 && deadline > 0 && now >= deadline
			leaseExpired := task.LeaseToken != "" && task.LeaseExpiresAt <= now
			if !deadlineExpired && !leaseExpired {
				continue
			}
			processed++
			updates := map[string]any{"status": ImageTaskQueued, "lease_token": "", "lease_expires_at": 0, "next_attempt_at": now}
			event, kind := "recovered", "execute"
			var attempts []struct {
				RetryOnTimeout     bool  `json:"retry_on_timeout"`
				DeadlineRetryUntil int64 `json:"deadline_retry_until"`
			}
			_ = common.UnmarshalJsonStr(task.Attempts, &attempts)
			graceUsed, retryPolicy := false, false
			for _, attempt := range attempts {
				graceUsed = graceUsed || attempt.DeadlineRetryUntil > 0
			}
			if len(attempts) > 0 {
				retryPolicy = attempts[len(attempts)-1].RetryOnTimeout
			}
			delegateDeadline := deadlineExpired && task.UpstreamTaskId != "" && retryPolicy && !graceUsed
			unknown := task.UpstreamSucceededAt == 0 && (task.DispatchedAt > 0 && task.UpstreamTaskId == "" || deadlineExpired && (task.UpstreamTaskId != "" || graceUsed))
			timeoutPolicyExpired := deadlineExpired && task.UpstreamTaskId == "" && task.DispatchedAt > 0 && retryPolicy && !graceUsed
			if delegateDeadline {
				// The worker checks the retained request, output and quota before
				// granting a single replacement. Recovery never grants it by itself.
				unknown = false
				updates["status"] = ImageTaskInvoking
				event = "deadline_recovery"
			} else if timeoutPolicyExpired {
				unknown = false
				updates["status"] = ImageTaskFailed
				updates["public_error_code"] = 606
				updates["error_code"] = "timeout_deadline_exhausted"
				updates["error_message"] = "Image execution deadline expired after request timeouts"
				updates["reconciliation_status"] = "upstream_unconfirmed"
				updates["finished_at"], updates["next_attempt_at"] = now, 0
				event, kind = "execution_expired", ""
			} else if deadlineExpired && !unknown {
				updates["status"] = ImageTaskExpired
				updates["public_error_code"] = 608
				updates["error_code"] = "execution_deadline"
				updates["error_message"] = "Image execution deadline expired before submission"
				updates["finished_at"], updates["next_attempt_at"] = now, 0
				event, kind = "execution_expired", ""
			} else if task.UpstreamTaskId != "" && !unknown || task.UpstreamSucceededAt > 0 {
				updates["status"] = ImageTaskInvoking
			} else if unknown {
				updates["status"] = ImageTaskExecutionUnknown
				updates["public_error_code"] = 608
				updates["error_code"] = "execution_unknown"
				updates["error_message"] = "Upstream execution may have completed; manual reconciliation is required"
				updates["finished_at"], updates["next_attempt_at"] = now, 0
				event, kind = "execution_unknown", ""
			}
			if kind == "" {
				updates["request_cipher"] = nil
				if !task.HasReplaySnapshot && requestRetentionHours > 0 && len(task.RequestCipher) > 0 {
					updates["request_cipher"] = task.RequestCipher
					updates["request_retain_until"] = now + min(int64(requestRetentionHours)*3600, MediaReplayRetentionSeconds)
				}
			}
			var decision ImageRetryDecision
			_ = common.UnmarshalJsonStr(task.RetryDecision, &decision)
			decision.Version, decision.Stage, decision.RecordedAt, decision.Rule = 1, "recovery", now, "lease_recovery"
			decision.Action, decision.Reason = "retry_submission", "not_dispatched"
			decision.NextAttemptAt = now
			decision.Deadline = deadline
			if delegateDeadline {
				decision.Action, decision.Reason = "poll_same_job", "deadline_policy_check"
			} else if unknown {
				decision.Action, decision.Reason, decision.NextAttemptAt = "reconcile_unknown", "execution_unknown", 0
			} else if deadlineExpired {
				decision.Action, decision.Reason, decision.NextAttemptAt = "stop", "execution_deadline", 0
			} else if task.UpstreamTaskId != "" || task.UpstreamSucceededAt > 0 {
				decision.Action, decision.Reason = "resume_output", "accepted_output"
				if task.UpstreamSucceededAt == 0 {
					decision.Action, decision.Reason = "poll_same_job", "accepted_job"
				}
			}
			encoded, err := common.Marshal(decision)
			if err != nil {
				return err
			}
			updates["retry_decision"] = string(encoded)
			err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				updates["version"] = task.Version + 1
				updates["updated_at"] = now
				changed := tx.Model(&AsyncImageTask{}).Where("task_id = ? AND version = ? AND status = ? AND lease_token = ? AND ((status = ? AND lease_token <> '' AND lease_expires_at <= ?) OR (started_at > 0 AND (started_at <= ? OR attempts LIKE ?) AND COALESCE(upstream_succeeded_at, 0) = 0 AND (lease_token = '' OR lease_expires_at <= ?)))", task.TaskId, task.Version, task.Status, task.LeaseToken, ImageTaskInvoking, now, now-int64(timeout), `%"deadline_retry_until":%`, now).Updates(updates)
				if changed.Error != nil {
					return changed.Error
				}
				if changed.RowsAffected != 1 {
					return ErrImageConflict
				}
				if task.HasReplaySnapshot {
					if err := updateMediaReplaySnapshot(tx, MediaReplayImage, task.TaskId, updates["status"].(string), now); err != nil {
						return err
					}
				}
				if err := recordImageTaskPerfSampleTx(tx, task.TaskId, task.Status); err != nil {
					return err
				}
				eventKey := common.GetUUID()
				if task.UpstreamTaskId == "" || updates["status"] != task.Status {
					record := AsyncImageEvent{TaskId: task.TaskId, EventKey: eventKey, EventType: event, Status: updates["status"].(string), CreatedAt: now}
					if err := tx.Create(&record).Error; err != nil {
						return err
					}
				}
				if kind == "" {
					return nil
				}
				if task.UpstreamTaskId != "" {
					if err := tx.Where("aggregate_id = ? AND kind = ? AND status = ?", task.TaskId, "execute", "delivered").Delete(&ImageOutbox{}).Error; err != nil {
						return err
					}
				}
				return tx.Create(&ImageOutbox{EventKey: eventKey, Kind: kind, AggregateId: task.TaskId, Status: "pending", CreatedAt: now, NextAttemptAt: now}).Error
			})
			if err != nil && !errors.Is(err, ErrImageConflict) {
				return err
			}
			if err == nil && (updates["status"] == ImageTaskExpired || updates["status"] == ImageTaskFailed) {
				if err := RefundAsyncImageReservation(ctx, task.TaskId); err != nil {
					return err
				}
			}
			if processed >= limit {
				break
			}
		}
	}
	// A crash after the terminal state commit but before the separate refund
	// transaction is recoverable without ever repeating the financial effect.
	var refundable []AsyncImageBill
	if err := DB.WithContext(ctx).Joins("JOIN async_image_tasks ON async_image_tasks.task_id = async_image_bills.task_id").Where("async_image_bills.reserved_at > 0 AND async_image_bills.status IN ? AND async_image_tasks.status IN ?", []string{"reserved", "fixed"}, []string{ImageTaskFailed, ImageTaskExpired}).Where("NOT (COALESCE(async_image_tasks.error_code, '') = ? AND COALESCE(async_image_tasks.reconciliation_status, '') IN ?)", "task_age_exceeded", []string{"upstream_unconfirmed", "quota_unconfirmed"}).Where("COALESCE(async_image_tasks.reconciliation_status, '') <> ?", ImagePolicyUnconfirmed).Order("COALESCE(async_image_bills.refund_attempt_at, 0), async_image_bills.id").Limit(limit).Find(&refundable).Error; err != nil {
		return err
	}
	var refundErrors []error
	for _, bill := range refundable {
		if err := RefundAsyncImageReservation(ctx, bill.TaskId); err != nil {
			refundErrors = append(refundErrors, err)
			// Rotate persistent failures behind unattempted refunds, even when
			// more than one full recovery batch contains damaged records.
			if updateErr := DB.WithContext(ctx).Model(&AsyncImageBill{}).Where("id = ? AND status IN ?", bill.Id, []string{"reserved", "fixed"}).Update("refund_attempt_at", time.Now().UnixMilli()).Error; updateErr != nil {
				refundErrors = append(refundErrors, updateErr)
			}
		}
	}
	return errors.Join(refundErrors...)
}
