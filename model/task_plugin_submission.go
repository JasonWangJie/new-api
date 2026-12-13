package model

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm/clause"
)

// TaskPluginSubmission serializes paid sends for one native idempotency key.
// A retry after a lost receipt must use the same public ID and upstream account.
type TaskPluginSubmission struct {
	IdentityHash string `gorm:"size:64;primaryKey"`
	RequestHash  string `gorm:"size:64;not null"`
	TaskID       string `gorm:"size:64;not null"`
	ChannelID    int
	TargetHash   string `gorm:"size:64"`
	Lease        string `gorm:"size:64"`
	LeaseUntil   int64
}

var (
	ErrTaskPluginSubmissionConflict = errors.New("Idempotency-Key was already used for a different request")
	ErrTaskPluginSubmissionBusy     = errors.New("The original submission is still being processed")
	ErrTaskPluginSubmissionMoved    = errors.New("The original upstream account is unavailable")
)

func ClaimTaskPluginSubmission(ctx context.Context, identity, requestHash, lease string) (TaskPluginSubmission, error) {
	now := time.Now().Unix()
	leaseUntil := now + 180
	record := TaskPluginSubmission{IdentityHash: identity, RequestHash: requestHash, TaskID: GenerateTaskID(), Lease: lease, LeaseUntil: leaseUntil}
	db := DB.WithContext(ctx)
	insert := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&record)
	if insert.Error != nil {
		return record, insert.Error
	}
	if err := db.Where("identity_hash = ?", identity).Take(&record).Error; err != nil {
		return record, err
	}
	if record.Lease == lease {
		return record, nil
	}
	if record.RequestHash != requestHash {
		return record, ErrTaskPluginSubmissionConflict
	}
	update := db.Model(&TaskPluginSubmission{}).Where("identity_hash = ? AND lease_until <= ?", identity, now).
		Updates(map[string]any{"lease": lease, "lease_until": leaseUntil})
	if update.Error != nil {
		return record, update.Error
	}
	if update.RowsAffected != 1 {
		return record, ErrTaskPluginSubmissionBusy
	}
	err := db.Where("identity_hash = ? AND lease = ?", identity, lease).Take(&record).Error
	return record, err
}

func (record TaskPluginSubmission) BindTarget(ctx context.Context, channelID int, targetHash string) error {
	if record.ChannelID != 0 {
		if record.ChannelID != channelID || record.TargetHash != targetHash {
			return ErrTaskPluginSubmissionMoved
		}
		return nil
	}
	update := DB.WithContext(ctx).Model(&TaskPluginSubmission{}).
		Where("identity_hash = ? AND lease = ?", record.IdentityHash, record.Lease).
		Updates(map[string]any{"channel_id": channelID, "target_hash": targetHash})
	if update.Error != nil {
		return update.Error
	}
	if update.RowsAffected != 1 {
		return ErrTaskPluginSubmissionBusy
	}
	return nil
}

func (record TaskPluginSubmission) Release(ctx context.Context) error {
	return DB.WithContext(ctx).Model(&TaskPluginSubmission{}).
		Where("identity_hash = ? AND lease = ?", record.IdentityHash, record.Lease).
		Updates(map[string]any{"lease": "", "lease_until": 0}).Error
}
