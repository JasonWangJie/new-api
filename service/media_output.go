package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"gorm.io/gorm"
)

// MediaPollOutput lives in a private spool file, never in a database blob.
// It preserves inline vendor results until the ordinary artifact store commits.
type MediaPollOutput struct {
	Data        json.RawMessage
	PluginState json.RawMessage
	ResultURL   string
}

func CaptureAsyncMediaOutput(ctx context.Context, task *model.Task) (bool, error) {
	if !task.PrivateData.AsyncMedia {
		return false, nil
	}
	var job model.AsyncMediaJob
	err := model.DB.WithContext(ctx).Where("task_id = ? AND user_id = ?", task.TaskID, task.UserId).Take(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if job.AttemptGeneration != task.AttemptGeneration {
		return false, model.ErrImageConflict
	}
	if task.PrivateData.UpstreamTaskID != "" && task.Status == model.TaskStatusSuccess {
		channel, err := decryptAsyncMediaChannel(job)
		if err == nil && channel.GetOtherSettings().PreferUpstreamAsyncResult {
			if channel.Id != task.ChannelId || job.ChannelId != task.ChannelId || job.TokenId != task.PrivateData.TokenId {
				return false, model.ErrImageConflict
			}
			artifacts, err := resolveUpstreamVideoArtifacts(ctx, task, channel)
			if err == nil {
				task.PrivateData.UpstreamVideoArtifacts = artifacts
				task.PrivateData.ResultDeliveryFallback = ""
				return true, nil // Result metadata will be committed with terminal billing.
			}
			task.PrivateData.ResultDeliveryFallback = err.Error()
		}
	}
	return true, SpoolAsyncMediaOutput(ctx, job, task)
}

func SpoolAsyncMediaOutput(ctx context.Context, job model.AsyncMediaJob, task *model.Task) error {
	if job.AttemptGeneration != task.AttemptGeneration {
		return model.ErrImageConflict
	}
	cfg, err := GetMediaRuntimeConfig(ctx)
	if err != nil {
		return err
	}
	data, err := common.Marshal(MediaPollOutput{Data: task.Data, PluginState: task.PrivateData.PluginState, ResultURL: task.PrivateData.ResultURL})
	if err != nil {
		return err
	}
	if int64(len(data)) > cfg.MaxFileBytes*4+(1<<20) {
		return errors.New("video result metadata byte limit exceeded")
	}
	rootPath, err := filepath.Abs(cfg.LocalPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(rootPath, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	key := "media-output-" + common.GetUUID() + ".json"
	file, err := root.OpenFile(key+".part", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(key + ".part")
	_, writeErr := file.Write(data)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := root.Rename(key+".part", key); err != nil {
		return err
	}
	result := model.DB.WithContext(ctx).Model(&model.AsyncMediaJob{}).
		Where("id = ? AND attempt_generation = ? AND COALESCE(output_object_key, '') = ?", job.ID, task.AttemptGeneration, job.OutputObjectKey).
		Updates(map[string]any{"output_root_path": rootPath, "output_object_key": key})
	if result.Error != nil || result.RowsAffected != 1 {
		_ = root.Remove(key)
		if result.Error != nil {
			return result.Error
		}
		return model.ErrImageConflict
	}
	if job.OutputObjectKey != "" {
		oldRoot, err := os.OpenRoot(job.OutputRootPath)
		if err == nil {
			_ = oldRoot.Remove(job.OutputObjectKey)
			_ = oldRoot.Close()
		}
	}
	return nil
}

// resolveUpstreamVideoArtifacts uses the same artifact keys and descriptors as
// local video persistence. Resolve every video before publishing the manifest.
func resolveUpstreamVideoArtifacts(ctx context.Context, task *model.Task, channel *model.Channel) ([]model.UpstreamVideoArtifact, error) {
	ctx, cancel := context.WithTimeout(ctx, AsyncResultLinkTimeout)
	defer cancel()
	if GetTaskAdaptorFunc == nil {
		return nil, errors.New("Upstream video artifact provider is unavailable")
	}
	adaptor := GetTaskAdaptorFunc(task.Platform)
	provider, ok := adaptor.(interface {
		ListArtifactsContext(context.Context, *model.Task) ([]types.TaskArtifact, error)
		BuildContentRequestContext(context.Context, *model.Task, string, types.TaskArtifactClientRequest) (*types.TaskContentRequest, error)
	})
	if !ok {
		return nil, errors.New("Upstream video artifact provider is unavailable")
	}
	key, err := taskPollingCredential(task, channel)
	if err != nil {
		return nil, errors.New("Upstream video artifact credential is unavailable")
	}
	settings := channel.GetSetting()
	baseURL := channel.GetBaseURL()
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(channel.Type)
	}
	adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType: channel.Type, ChannelBaseUrl: baseURL, ApiKey: key,
		ChannelSetting: settings, ChannelOtherSettings: channel.GetOtherSettings(),
	}})
	items, err := provider.ListArtifactsContext(ctx, task)
	if err != nil {
		return nil, errors.New("Upstream video artifact list could not be read")
	}
	var artifacts []model.UpstreamVideoArtifact
	for _, item := range items {
		if item.Type != "video" {
			continue // The managed video store also delivers only video artifacts.
		}
		request, err := provider.BuildContentRequestContext(ctx, task, item.Key, types.TaskArtifactClientRequest{Method: http.MethodGet})
		if err != nil {
			return nil, errors.New("Upstream video artifact request could not be prepared")
		}
		link, err := ResolveUpstreamAsyncResultURL(ctx, request, baseURL, settings.Proxy, key)
		if err != nil {
			return nil, err
		}
		mediaType, _, err := mime.ParseMediaType(item.MimeType)
		if err != nil || !strings.HasPrefix(mediaType, "video/") {
			mediaType = ""
		}
		artifacts = append(artifacts, model.UpstreamVideoArtifact{Key: item.Key, URL: link, MimeType: mediaType})
	}
	if len(artifacts) == 0 {
		return nil, errors.New("Upstream video result does not contain a deliverable video")
	}
	return artifacts, nil
}

func RestoreAsyncMediaOutput(ctx context.Context, job model.AsyncMediaJob, task *model.Task) error {
	if job.AttemptGeneration != task.AttemptGeneration {
		return model.ErrImageConflict
	}
	if job.OutputObjectKey == "" {
		return os.ErrNotExist
	}
	root, err := os.OpenRoot(job.OutputRootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	file, err := root.Open(job.OutputObjectKey)
	if err != nil {
		return err
	}
	defer file.Close()
	cfg, err := GetMediaRuntimeConfig(ctx)
	if err != nil {
		return err
	}
	// Multi-result responses share a bounded spool budget; every decoded file
	// additionally passes the artifact store's own byte limit.
	limit := cfg.MaxFileBytes*4 + 1<<20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > limit {
		return errors.New("video result metadata byte limit exceeded")
	}
	var output MediaPollOutput
	if err := common.Unmarshal(data, &output); err != nil {
		return err
	}
	task.Data, task.PrivateData.PluginState, task.PrivateData.ResultURL = output.Data, output.PluginState, output.ResultURL
	return nil
}

func RemoveAsyncMediaOutput(job model.AsyncMediaJob) error {
	if job.OutputObjectKey == "" {
		return nil
	}
	root, err := os.OpenRoot(job.OutputRootPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	err = root.Remove(job.OutputObjectKey)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func FrozenAsyncMediaChannel(ctx context.Context, task *model.Task) (*model.Channel, error) {
	if !task.PrivateData.AsyncMedia {
		return nil, nil
	}
	var job model.AsyncMediaJob
	err := model.DB.WithContext(ctx).Where("task_id = ? AND user_id = ?", task.TaskID, task.UserId).Take(&job).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decryptAsyncMediaChannel(job)
}

func decryptAsyncMediaChannel(job model.AsyncMediaJob) (*model.Channel, error) {
	data, err := DecryptImagePayload(job.ChannelCipher, "media-channel:"+job.TaskId)
	if err != nil {
		return nil, err
	}
	var channel model.Channel
	if err := common.Unmarshal(data, &channel); err != nil {
		return nil, err
	}
	return &channel, nil
}

func RedactAsyncMediaData(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	var value any
	if common.Unmarshal(data, &value) != nil {
		return nil
	}
	redactInlineMedia(value)
	encoded, err := common.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}

func redactInlineMedia(value any) {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			if key == "bytesBase64Encoded" || key == "b64_json" {
				delete(value, key)
				continue
			}
			if text, ok := child.(string); ok && (len(text) > 64<<10 || len(text) > 5 && text[:5] == "data:") {
				value[key] = ""
				continue
			}
			redactInlineMedia(child)
		}
	case []any:
		for index, child := range value {
			if text, ok := child.(string); ok && (len(text) > 64<<10 || len(text) > 5 && text[:5] == "data:") {
				value[index] = ""
				continue
			}
			redactInlineMedia(child)
		}
	}
}
