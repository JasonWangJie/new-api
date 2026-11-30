package model

import (
	"context"
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrImageUploadRateLimited = errors.New("async_image_upload_rate_limited")
	ErrImageUploadByteQuota   = errors.New("async_image_upload_byte_quota")
	ErrImageUploadInProgress  = errors.New("async_image_upload_in_progress")
	ErrImageUploadUnavailable = errors.New("async_image_upload_result_unavailable")
	ErrImageUploadAliasLimit  = errors.New("async_image_upload_alias_limit")
)

// SaveAsyncImageLocalReferences checkpoints validated inputs before dispatch.
// The same user lock as admission protects pending-byte quotas as an existing
// request grows. A stale worker cannot replace a newer slot or sent request.
func SaveAsyncImageLocalReferences(ctx context.Context, task *AsyncImageTask, cipher []byte) error {
	if task == nil || len(cipher) == 0 || int64(len(cipher)) > 64<<20-65536 {
		return ErrAsyncQueueFull
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := checkAsyncImageRequestGrowth(tx, *task, int64(len(cipher))); err != nil {
			return err
		}
		now := time.Now().Unix()
		result := tx.Model(&AsyncImageTask{}).Where("task_id = ? AND user_id = ? AND token_id = ? AND version = ? AND lease_token = ? AND lease_expires_at > ? AND status = ? AND dispatched_at = 0 AND upstream_task_id = ? AND upstream_succeeded_at = 0 AND image_count = 0 AND result_count = 0", task.TaskId, task.UserId, task.TokenId, task.Version, task.LeaseToken, now, ImageTaskInvoking, "").
			Updates(map[string]any{"request_cipher": cipher, "version": task.Version + 1, "updated_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrImageConflict
		}
		return nil
	})
	if err == nil {
		task.RequestCipher = cipher
		task.Version++
	}
	return err
}

// SaveAsyncImageUpscaleFallback atomically replaces a definitively rejected URL
// submission with the encrypted file and its separate upstream recovery handle.
func SaveAsyncImageUpscaleFallback(ctx context.Context, task *AsyncImageTask, cipher []byte) error {
	if task == nil || task.RequestType != "upscale" || task.LeaseToken == "" || task.UpstreamTaskId == "" || task.UpstreamTaskId == task.UpscaleFallbackSubmissionHandle() {
		return ErrImageConflict
	}
	if len(cipher) == 0 || int64(len(cipher)) > 64<<20-65536 {
		return ErrAsyncQueueFull
	}
	var current AsyncImageTask
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := checkAsyncImageRequestGrowth(tx, *task, int64(len(cipher))); err != nil {
			return err
		}
		if err := tx.Where("task_id = ? AND status = ? AND lease_token = ? AND upstream_task_id = ? AND dispatched_at > 0 AND upstream_succeeded_at = 0",
			task.TaskId, ImageTaskInvoking, task.LeaseToken, task.UpstreamTaskId).Take(&current).Error; err != nil {
			return err
		}
		updates := map[string]any{"request_cipher": cipher, "upstream_task_id": task.UpscaleFallbackSubmissionHandle()}
		if task.Attempts != "" && task.Attempts != current.Attempts {
			if current.Version != task.Version {
				return ErrImageConflict
			}
			updates["attempts"] = task.Attempts
			current.Attempts = task.Attempts
		}
		return transitionImageTaskTx(tx, current, updates, "upscale_file_fallback", "Upstream could not use the original image URL. File fallback prepared.", "")
	})
	if err != nil {
		return err
	}
	current.RequestCipher = cipher
	current.UpstreamTaskId = task.UpscaleFallbackSubmissionHandle()
	current.Version++
	*task = current
	return nil
}

func checkAsyncImageRequestGrowth(tx *gorm.DB, task AsyncImageTask, bytes int64) error {
	var user User
	if err := lockForUpdate(tx).Select("id").Where("id = ?", task.UserId).Take(&user).Error; err != nil {
		return err
	}
	if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		var packet int64
		if err := tx.Raw("SELECT @@max_allowed_packet").Scan(&packet).Error; err != nil {
			return err
		}
		if packet <= 65536 || bytes > packet-65536 {
			return ErrAsyncQueueFull
		}
	}
	tokenLimit := int64(max(1, common.GetEnvOrDefault("ASYNC_MEDIA_TOKEN_PENDING_BYTES", 128<<20)))
	userLimit := int64(max(1, common.GetEnvOrDefault("ASYNC_MEDIA_USER_PENDING_BYTES", 512<<20)))
	remaining := userLimit - bytes
	if remaining < 0 || bytes > tokenLimit {
		return ErrAsyncQueueFull
	}
	var usage []struct {
		TokenID int
		Bytes   int64
	}
	if err := tx.Model(&AsyncImageTask{}).Select("token_id, COALESCE(SUM(LENGTH(request_cipher)), 0) AS bytes").
		Where("user_id = ? AND task_id <> ? AND status NOT IN ?", task.UserId, task.TaskId, []string{ImageTaskSucceeded, ImageTaskFailed, ImageTaskExpired, ImageTaskExecutionUnknown}).Group("token_id").Scan(&usage).Error; err != nil {
		return err
	}
	for _, row := range usage {
		remaining -= row.Bytes
		if row.Bytes < 0 || remaining < 0 || row.TokenID == task.TokenId && row.Bytes > tokenLimit-bytes {
			return ErrAsyncQueueFull
		}
	}
	return nil
}

func RecordImageUploadAttempt(ctx context.Context, tokenId, limit int) (string, error) {
	ticket := ImageUploadAdmissionTicket{TicketId: common.GetUUID(), TokenId: tokenId, CreatedAt: time.Now().Unix()}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var token Token
		if err := lockForUpdate(tx).Where("id = ?", tokenId).Take(&token).Error; err != nil {
			return err
		}
		var admission ImageInputAdmission
		err := tx.Where("token_id = ?", tokenId).Take(&admission).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			admission = ImageInputAdmission{TokenId: tokenId, AttemptTimes: "[]"}
			if err := tx.Create(&admission).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		var timestamps []int64
		if err := common.UnmarshalJsonStr(admission.AttemptTimes, &timestamps); err != nil {
			return err
		}
		retained := make([]int64, 0, len(timestamps)+1)
		for _, timestamp := range timestamps {
			if timestamp > ticket.CreatedAt-60 {
				retained = append(retained, timestamp)
			}
		}
		if len(retained) >= limit {
			return ErrImageUploadRateLimited
		}
		retained = append(retained, ticket.CreatedAt)
		encoded, err := common.Marshal(retained)
		if err != nil {
			return err
		}
		if err := tx.Model(&admission).Updates(map[string]any{"attempt_times": string(encoded), "version": admission.Version + 1}).Error; err != nil {
			return err
		}
		return tx.Create(&ticket).Error
	})
	return ticket.TicketId, err
}

func ReserveImageInput(ctx context.Context, ticketId string, input ImageInputObject, quota int64) (ImageInputObject, bool, error) {
	reused := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var token Token
		if err := lockForUpdate(tx).Where("id = ?", input.TokenId).Take(&token).Error; err != nil {
			return err
		}
		now := time.Now().Unix()
		var ticket ImageUploadAdmissionTicket
		if err := tx.Where("ticket_id = ? AND token_id = ? AND consumed_at = 0 AND created_at >= ?", ticketId, input.TokenId, now-600).Take(&ticket).Error; err != nil {
			return err
		}
		if err := tx.Model(&ticket).Update("consumed_at", now).Error; err != nil {
			return err
		}
		var existing ImageInputObject
		err := tx.Where("token_id = ? AND key_hash = ?", input.TokenId, input.KeyHash).Take(&existing).Error
		if err == nil {
			if existing.Fingerprint != input.Fingerprint {
				return ErrImageConflict
			}
			if existing.Status == "reserved" || existing.Status == "uploading" {
				return ErrImageUploadInProgress
			}
			if existing.Status != "active" || existing.ExpiresAt <= now {
				return ErrImageUploadUnavailable
			}
			input = existing
			reused = true
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var held int64
		if err := tx.Model(&ImageInputObject{}).Select("COALESCE(SUM(byte_size),0)").Where("token_id = ? AND status IN ?", input.TokenId, []string{"reserved", "uploading", "active", "failed", "deleting"}).Scan(&held).Error; err != nil {
			return err
		}
		if held < 0 || input.ByteSize <= 0 || held > quota || input.ByteSize > quota-held {
			return ErrImageUploadByteQuota
		}
		return tx.Create(&input).Error
	})
	return input, reused, err
}

func ConfirmImageInput(ctx context.Context, input ImageInputObject, object ImageStorageObject, urlHash string) error {
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current ImageInputObject
		if err := lockForUpdate(tx).Where("input_id = ? AND token_id = ?", input.InputId, input.TokenId).Take(&current).Error; err != nil {
			return err
		}
		if current.Fingerprint != input.Fingerprint || current.Status != "reserved" && current.Status != "active" || current.Status == "reserved" && current.LeaseExpiresAt <= time.Now().Unix() {
			return ErrImageConflict
		}
		if current.Status == "active" && current.ObjectId != object.ObjectId {
			return ErrImageConflict
		}
		var stored ImageStorageObject
		if err := lockForUpdate(tx).Where("object_id = ? AND status = ?", object.ObjectId, "active").Take(&stored).Error; err != nil {
			return err
		}
		if stored.Checksum != object.Checksum || stored.ByteSize != current.ByteSize {
			return ErrImageConflict
		}
		var alias ImageInputAlias
		err := tx.Where("url_hash = ?", urlHash).Take(&alias).Error
		if err == nil {
			if alias.InputId != input.InputId || alias.TokenId != input.TokenId {
				return ErrImageConflict
			}
		} else {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			var count int64
			if err := tx.Model(&ImageInputAlias{}).Where("input_id = ?", input.InputId).Count(&count).Error; err != nil {
				return err
			}
			if count >= 128 {
				return ErrImageUploadAliasLimit
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ImageInputAlias{UrlHash: urlHash, InputId: input.InputId, TokenId: input.TokenId}).Error; err != nil {
				return err
			}
		}
		return tx.Model(&current).Updates(map[string]any{"status": "active", "object_id": object.ObjectId, "lease_token": "", "lease_expires_at": 0}).Error
	})
}

// bindImageInputReferences locks each owned input before admitting a task that
// needs it, using the same row lock as physical input cleanup.
func bindImageInputReferences(tx *gorm.DB, taskID string, tokenID int, inputIDs []string, now int64) error {
	for _, id := range inputIDs {
		var input ImageInputObject
		if err := lockForUpdate(tx).Where("input_id = ? AND token_id = ? AND status = ? AND expires_at > ?", id, tokenID, "active", now).Take(&input).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ImageInputTaskReference{TaskId: taskID, InputId: id}).Error; err != nil {
			return err
		}
	}
	return nil
}

// ProtectedImageInputReferences keeps source bytes available to live image
// tasks and retained media replay snapshots without extending public aliases.
func ProtectedImageInputReferences(tx *gorm.DB, now int64) *gorm.DB {
	replay := tx.Session(&gorm.Session{NewDB: true}).Model(&MediaReplaySnapshot{}).Select("1").
		Where("media_replay_snapshots.task_id = image_input_task_references.task_id AND media_type IN ? AND (failed_at = 0 OR retain_until > ?)", []string{MediaReplayImage, MediaReplayVideo}, now)
	return tx.Session(&gorm.Session{NewDB: true}).Model(&ImageInputTaskReference{}).
		Joins("LEFT JOIN async_image_tasks ON async_image_tasks.task_id = image_input_task_references.task_id").
		Where("(async_image_tasks.status NOT IN ? OR EXISTS (?))", []string{ImageTaskSucceeded, ImageTaskFailed, ImageTaskExpired, ImageTaskExecutionUnknown}, replay)
}

// ClaimImageInputDeletion shares the input row lock with task admission, so
// no new task can bind an input after cleanup starts.
func ClaimImageInputDeletion(ctx context.Context, input ImageInputObject, lease string, seconds int) (ImageUploadIntent, error) {
	var intent ImageUploadIntent
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().Unix()
		var current ImageInputObject
		if err := lockForUpdate(tx).Where("id = ? AND status IN ? AND lease_expires_at <= ?", input.Id, []string{"reserved", "failed", "active", "deleting"}, now).Take(&current).Error; err != nil {
			return err
		}
		if current.Status == "active" && current.ExpiresAt > now {
			return ErrImageConflict
		}
		var references int64
		if err := ProtectedImageInputReferences(tx, now).Where("image_input_task_references.input_id = ?", current.InputId).Count(&references).Error; err != nil {
			return err
		}
		if references > 0 {
			return ErrImageConflict
		}
		if err := lockForUpdate(tx).Where("intent_key = ? AND lease_expires_at <= ?", current.IntentKey, now).Take(&intent).Error; err != nil {
			return err
		}
		if intent.FirstDeleteAt > 0 && now-intent.FirstDeleteAt < 600 {
			return ErrImageConflict
		}
		if err := tx.Model(&current).Update("status", "deleting").Error; err != nil {
			return err
		}
		return tx.Model(&intent).Updates(map[string]any{"status": "deleting", "lease_token": lease, "lease_expires_at": now + int64(seconds)}).Error
	})
	return intent, err
}
