package service

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"gorm.io/gorm"
)

const syncImageResultPrefix = "syncimg_"

// StoreSyncImageResults prepares the temporary objects. An interrupted
// request leaves objects for the ordinary cleanup worker to reclaim.
func StoreSyncImageResults(ctx context.Context, userID, tokenID int, urls []string, cfg ImageRuntimeConfig) ([]model.ImageStorageObject, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(cfg.DownloadTimeout, cfg.UploadTimeout))*time.Second)
	defer cancel()
	store, err := GetImageStorage(ctx, "temporary")
	if err != nil {
		return nil, err
	}
	requestID := syncImageResultPrefix + common.GetUUID()
	createdAt := time.Now().Unix()
	expiresAt := createdAt + model.ImagePublicationLeaseSeconds
	objects := make([]model.ImageStorageObject, len(urls))
	for index, sourceURL := range urls {
		image, err := DownloadImageOutput(ctx, sourceURL, cfg)
		if err != nil {
			return nil, err
		}
		intent := model.ImageUploadIntent{
			IntentKey: ImageIdentityHash(requestID, strconv.Itoa(index)), TaskId: requestID,
			UserId: userID, TokenId: tokenID, ImageIndex: index, Class: "temporary",
			ProfileId: store.Profile.ProfileId, ObjectKey: imageResultObjectKey(requestID, createdAt, index, image.ContentType),
			ContentType: image.ContentType, ByteSize: int64(len(image.Data)), Checksum: image.Checksum,
			Status: "pending", CreatedAt: createdAt,
		}
		objects[index], err = StoreImageIntent(ctx, intent, image, expiresAt)
		if err != nil {
			return nil, err
		}
	}
	return objects, nil
}

// PublishSyncImageResults issues all filenames together after billing settles.
func PublishSyncImageResults(ctx context.Context, objects []model.ImageStorageObject, retentionDays int) ([]string, error) {
	base := strings.TrimSuffix(strings.TrimRight(system_setting.ServerAddress, "/"), "/v1")
	links := make([]string, len(objects))
	now := time.Now().Unix()
	err := model.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for index, object := range objects {
			fileID := "img_" + common.GetUUID()
			filename := storedResultFileName(fileID, object.ContentType)
			if filename == "" {
				return model.ErrImageConflict
			}
			updated := tx.Model(&model.ImageStorageObject{}).
				Where("object_id = ? AND status = ? AND expires_at > ? AND result_file_id IS NULL", object.ObjectId, "active", now).
				UpdateColumns(map[string]any{"result_file_id": fileID, "expires_at": now + int64(retentionDays)*86400})
			if updated.Error != nil {
				return updated.Error
			}
			if updated.RowsAffected != 1 {
				return model.ErrImageConflict
			}
			links[index] = base + storedResultFilePath + filename
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return links, nil
}
