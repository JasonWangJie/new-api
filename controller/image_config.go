package controller

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"image"
	"image/png"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func imageManagementError(c *gin.Context, status int, err error) {
	c.JSON(status, gin.H{"success": false, "message": err.Error()})
}
func imageManagementData(c *gin.Context, data any) {
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": data})
}

func GetImageConfiguration(c *gin.Context) {
	ctx := c.Request.Context()
	cfg, err := service.GetImageRuntimeConfig(ctx)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	var policies []model.ImageGroupPolicy
	var pools []model.ImageChannelPool
	profiles, storageRevision, err := model.GetImageStorageChannelSnapshot(ctx)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	for i := range profiles {
		profiles[i].CredentialConfigured = len(profiles[i].CredentialCipher) > 0
	}
	if err := model.DB.WithContext(ctx).Find(&policies).Error; err != nil {
		imageManagementError(c, 503, err)
		return
	}
	if err := model.DB.WithContext(ctx).Where("channel_id >= ?", 0).Find(&pools).Error; err != nil {
		imageManagementError(c, 503, err)
		return
	}
	for i := range pools {
		pools[i].MediaType = service.PoolMediaType(pools[i])
	}
	readiness, err := service.GetVideoReadiness(ctx)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	templates := make([]gin.H, 0)
	seenPlugins := make(map[string]bool)
	snapshot := pluginruntime.DefaultRegistry.Snapshot()
	for _, meta := range slices.Concat(snapshot.Override, snapshot.Factory) {
		if seenPlugins[meta.Key] || !slices.ContainsFunc(meta.Protocols, func(claim pluginruntime.ProtocolClaim) bool { return claim.Name == "openai_video" }) {
			continue
		}
		plugin, found := pluginruntime.DefaultRegistry.Get(meta.Key)
		if !found {
			continue
		}
		seenPlugins[meta.Key] = true
		videoModels := make([]string, 0)
		generation := pluginruntime.DefaultRegistry.Generation()
		for _, modelName := range meta.Models {
			for _, binding := range generation.LookupEndpointCandidates(http.MethodPost, "/v1/videos", modelName) {
				if binding.Plugin != nil && binding.Plugin.Meta.Key == meta.Key && binding.Protocol == "openai_video" {
					videoModels = append(videoModels, modelName)
					break
				}
			}
		}
		templates = append(templates, gin.H{"provider": meta.Key, "name": meta.Name, "models": videoModels, "video_profiles": plugin.Meta.VideoProfiles})
	}
	sort.Slice(templates, func(i, j int) bool { return templates[i]["provider"].(string) < templates[j]["provider"].(string) })
	mixedOverrides := billing_setting.GetMixedVideoBillingExprCopy()
	mixedModels := make(map[string]bool, len(mixedOverrides))
	for name := range mixedOverrides {
		mixedModels[name] = true
	}
	for _, policy := range policies {
		if policy.Platform != "mixed" {
			continue
		}
		var catalog []service.ImageModelCapability
		if common.UnmarshalJsonStr(policy.Models, &catalog) != nil {
			continue
		}
		for _, capability := range catalog {
			if capability.MediaType == "video" {
				mixedModels[capability.Id] = true
			}
		}
	}
	modelExpressions := make(map[string]string, len(mixedModels))
	for name := range mixedModels {
		if billing_setting.GetBillingMode(name) != billing_setting.BillingModeTieredExpr {
			continue
		}
		if expression, configured := billing_setting.GetBillingExpr(name); configured {
			modelExpressions[name] = expression
		}
	}
	imageManagementData(c, gin.H{"image_providers": service.RegisteredImageProviders(), "media_providers": service.RegisteredMediaProviders(), "routing_platforms": append(service.RegisteredMediaProviders(), "mixed"), "runtime": cfg, "storage_profiles": profiles, "storage_revision": storageRevision, "storage_upload_status": service.GetImageStorageUploadStatus(), "policies": policies, "pools": pools, "storage_providers": []string{"local", "aws", "aliyun", "tencent", "qiniu", "r2", "custom_s3"}, "video_readiness": readiness, "video_plugin_templates": templates, "mixed_video_billing_expr": mixedOverrides, "mixed_video_model_billing_expr": modelExpressions, "mixed_video_usage_schema": billing_setting.MixedVideoUsageSchema()})
}

func GetImageChannelPoolOptions(c *gin.Context) {
	group := c.Query("group")
	platform := c.Query("platform")
	mediaType := c.Query("media_type")
	if mediaType != "" && mediaType != "image" && mediaType != "video" && !(mediaType == "audio" && platform == "mixed") {
		imageManagementError(c, 400, errors.New("Invalid pool media type"))
		return
	}
	if platform == "mixed" && mediaType == "" {
		mediaType = "image"
	}
	if strings.TrimSpace(group) == "" || len(group) > 64 || !service.ImageRoutingPlatform(platform) {
		imageManagementError(c, 400, errors.New("Invalid image channel pool selection"))
		return
	}
	options, err := service.GetMediaPoolSelectionOptions(c.Request.Context(), group, platform, mediaType)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	imageManagementData(c, options)
}

func PreviewMediaRouting(c *gin.Context) {
	var input service.MediaRoutingPreviewRequest
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &input); err != nil {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid routing preview request"))
		return
	}
	if input.VideoRoutingConfig != nil {
		// A draft must have a valid structure even if routing is disabled or
		// its source pool is unavailable. Live target failures belong in the
		// preview's exclusions, so do not validate external dependencies here.
		draft := *input.VideoRoutingConfig
		draft.Enabled = false
		if err := service.ValidateVideoRoutingConfig(c.Request.Context(), draft); err != nil {
			imageManagementError(c, http.StatusBadRequest, err)
			return
		}
	}
	if input.Mode != "" && !slices.Contains([]string{"text_to_video", "image_to_video", "reference_to_video", "first_last_frame", "edit_video", "extend_video"}, input.Mode) {
		imageManagementError(c, 400, errors.New("Invalid video generation mode"))
		return
	}
	if input.VideoInput != "" && input.VideoInput != "none" && input.VideoInput != "video" {
		imageManagementError(c, 400, errors.New("Invalid reference video condition"))
		return
	}
	if input.ImageInput != "" && input.ImageInput != "none" && input.ImageInput != "image" {
		imageManagementError(c, 400, errors.New("Invalid reference image condition"))
		return
	}
	input.Group, input.Model = strings.TrimSpace(input.Group), strings.TrimSpace(input.Model)
	if input.ExecutionMode == "" {
		input.ExecutionMode = "async"
	}
	if input.ExecutionMode != "async" && input.ExecutionMode != "sync" || input.ExecutionMode == "sync" && (input.MediaType != "image" || input.Platform == "mixed") {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid routing preview execution mode"))
		return
	}
	if input.TokenID < 0 || input.TokenID == 0 && input.Group == "" || len(input.Group) > 64 || !service.ImageRoutingPlatform(input.Platform) || service.ValidateImageModelName(input.Model) != nil || input.MediaType != "image" && input.MediaType != "video" {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid routing preview request"))
		return
	}
	if input.Seconds != nil && (*input.Seconds < 1 || *input.Seconds > relaycommon.MaxTaskDurationSeconds) {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid video duration"))
		return
	}
	if input.MediaType == "image" {
		input.Resolution = strings.ToUpper(strings.TrimSpace(input.Resolution))
		if input.Resolution == "" {
			input.Resolution = "1K"
		}
		if input.Operation == "" {
			input.Operation = "text_to_image"
		}
		if (input.Resolution != "0.5K" && input.Resolution != "AUTO" && dto.ImageResolutionTierK(input.Resolution) == 0) || !slices.Contains([]string{"text_to_image", "image_to_image"}, input.Operation) {
			imageManagementError(c, http.StatusBadRequest, errors.New("Invalid image routing dimensions"))
			return
		}
	} else {
		input.Resolution = strings.ToLower(strings.TrimSpace(input.Resolution))
		if input.Operation == "" {
			input.Operation = "text_to_video"
		}
		if len(input.Resolution) > 32 || !slices.Contains([]string{"text_to_video", "image_to_video", "reference_to_video", "first_last_frame", "edit_video", "extend_video"}, input.Operation) {
			imageManagementError(c, http.StatusBadRequest, errors.New("Invalid video routing dimensions"))
			return
		}
	}
	preview, err := service.PreviewMediaRouting(c.Request.Context(), input)
	if err != nil {
		imageManagementError(c, http.StatusServiceUnavailable, errors.New("Routing configuration is unavailable"))
		return
	}
	imageManagementData(c, preview)
}

func GetImageRuntimeStatus(c *gin.Context) {
	cfg, err := service.GetImageRuntimeConfig(c.Request.Context())
	if err != nil {
		imageManagementError(c, http.StatusServiceUnavailable, errors.New("Image runtime status is unavailable"))
		return
	}
	imageManagementData(c, gin.H{
		"node":                  common.NodeName,
		"configured":            gin.H{"worker_concurrency": cfg.Workers, "recovery_interval_seconds": cfg.RecoveryInterval},
		"effective":             service.GetAsyncImageWorkerStatus(),
		"storage_upload_status": service.GetImageStorageUploadStatus(),
	})
}

func UpdateImageRuntime(c *gin.Context) {
	defaults := service.DefaultImageRuntimeConfig()
	input := struct {
		service.ImageRuntimeConfig
		Revision              *int64 `json:"revision"`
		PollInterval          *int   `json:"poll_interval_seconds"`
		ConvertAsyncPNGToJPEG *bool  `json:"convert_async_png_to_jpeg"`
	}{ImageRuntimeConfig: service.ImageRuntimeConfig{StorageUploadConcurrency: defaults.StorageUploadConcurrency, FailedRequestRetentionHours: defaults.FailedRequestRetentionHours, AccountCooldownSeconds: defaults.AccountCooldownSeconds, SupplierRetryCapacity: defaults.SupplierRetryCapacity, SupplierRetryWindowSeconds: defaults.SupplierRetryWindowSeconds, TimeoutRetries: defaults.TimeoutRetries, TimeoutRetryBase: defaults.TimeoutRetryBase, TimeoutRetryMax: defaults.TimeoutRetryMax}}
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &input); err != nil {
		imageManagementError(c, 400, err)
		return
	}
	if input.Revision == nil {
		imageManagementError(c, http.StatusPreconditionRequired, errors.New("Configuration revision is required. Reload it before saving"))
		return
	}
	cfg := input.ImageRuntimeConfig
	cfg.FailedRequestRetentionHours = defaults.FailedRequestRetentionHours
	if input.PollInterval == nil || input.ConvertAsyncPNGToJPEG == nil {
		current, err := service.GetImageRuntimeConfig(c.Request.Context())
		if err != nil {
			imageManagementError(c, http.StatusServiceUnavailable, errors.New("Image runtime configuration is unavailable"))
			return
		}
		cfg.PollInterval = current.PollInterval
		cfg.ConvertAsyncPNGToJPEG = current.ConvertAsyncPNGToJPEG
	}
	if input.PollInterval != nil {
		cfg.PollInterval = *input.PollInterval
	}
	if input.ConvertAsyncPNGToJPEG != nil {
		cfg.ConvertAsyncPNGToJPEG = *input.ConvertAsyncPNGToJPEG
	}
	if err := service.SaveImageRuntimeConfig(c.Request.Context(), cfg, *input.Revision); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, model.ErrOptionRevisionConflict) {
			status = http.StatusConflict
		}
		imageManagementError(c, status, err)
		return
	}
	cfg.Revision = *input.Revision + 1
	imageManagementData(c, cfg)
}

func SaveImagePolicy(c *gin.Context) {
	var policy model.ImageGroupPolicy
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &policy); err != nil {
		imageManagementError(c, 400, err)
		return
	}
	if policy.Group == "" || len(policy.Group) > 64 || !service.ImageRoutingPlatform(policy.Platform) || policy.PoolMode != "resolution" && policy.PoolMode != "model" && policy.PoolMode != "model_resolution" {
		imageManagementError(c, 400, errors.New("Invalid image platform group or pool mode"))
		return
	}
	if policy.Platform == "mixed" {
		mixedVideoConfigurationMu.Lock()
		defer mixedVideoConfigurationMu.Unlock()
	}
	var catalog []service.ImageModelCapability
	if err := common.UnmarshalJsonStr(policy.Models, &catalog); err != nil {
		imageManagementError(c, 400, err)
		return
	}
	seen := make(map[string]bool)
	seenMedia := make(map[string]map[string]bool)
	for i := range catalog {
		catalog[i].Id = strings.TrimSpace(catalog[i].Id)
		catalog[i].Label = strings.TrimSpace(catalog[i].Label)
		catalog[i].MediaType = strings.ToLower(strings.TrimSpace(catalog[i].MediaType))
		if err := service.ValidateImageModelName(catalog[i].Id); err != nil {
			imageManagementError(c, 400, err)
			return
		}
		if catalog[i].MediaType != "" && catalog[i].MediaType != "image" && catalog[i].MediaType != "video" {
			imageManagementError(c, 400, errors.New("Invalid media type in model capability"))
			return
		}
		if catalog[i].Label == "" {
			catalog[i].Label = catalog[i].Id
		}
		media := catalog[i].MediaType
		if seenMedia[catalog[i].Id] == nil {
			seenMedia[catalog[i].Id] = make(map[string]bool)
		}
		if seen[catalog[i].Id] && (media == "" || seenMedia[catalog[i].Id][""] || seenMedia[catalog[i].Id][media]) {
			imageManagementError(c, 400, errors.New("Invalid or duplicate image model capability"))
			return
		}
		seen[catalog[i].Id] = true
		seenMedia[catalog[i].Id][media] = true

		legacyVideo := media == "" && service.MediaPlatformSupportsVideoModel(catalog[i].Id, policy.Platform) && catalog[i].MaxOutputImages == 0 && catalog[i].MaxReferenceImages == 0 && len(catalog[i].Qualities) == 0 && len(catalog[i].Resolutions) == 0 && len(catalog[i].Formats) == 0 && len(catalog[i].Backgrounds) == 0
		if media == "video" || legacyVideo {
			var validationErr error
			if policy.Platform == "mixed" {
				validationErr = service.ValidateMixedVideoOverridesStatic(catalog[i].VideoOverrides)
				if validationErr == nil && policy.Enabled && policy.AsyncEnabled {
					var profiles []pluginruntime.VideoProfile
					profiles, validationErr = service.MixedVideoModelProfiles(c.Request.Context(), policy, catalog[i].Id, catalog[i].VideoOverrides, false)
					if validationErr == nil {
						if expression, configured := billing_setting.GetMixedVideoBillingExpr(catalog[i].Id); configured {
							validationErr = service.ValidateMixedVideoProfilePricing(expression, profiles)
						}
					}
				}
			} else {
				validationErr = service.ValidateVideoModelOverrides(policy.Platform, catalog[i].Id, catalog[i].VideoOverrides)
			}
			if validationErr != nil {
				imageManagementError(c, 400, validationErr)
				return
			}
			continue
		}
		if catalog[i].MaxOutputImages == 0 {
			catalog[i].MaxOutputImages = dto.MaxImageN
		}
		if catalog[i].MaxOutputImages < 1 || catalog[i].MaxOutputImages > dto.MaxImageN || catalog[i].MaxReferenceImages < 0 || catalog[i].MaxReferenceImages > dto.MaxImageN {
			imageManagementError(c, 400, errors.New("Invalid image model capability"))
			return
		}
	}
	encoded, err := common.Marshal(catalog)
	if err != nil {
		imageManagementError(c, 400, err)
		return
	}
	expectedID := policy.Id
	policy.Id = 0
	policy.Models = string(encoded)
	policy.PolicyKey = service.ImageIdentityHash(policy.Group, policy.Platform)
	err = model.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if expectedID != 0 && policy.Version == 0 {
			return model.ErrImageConflict
		}
		var existing model.ImageGroupPolicy
		err := tx.Where("policy_key = ?", policy.PolicyKey).Take(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if policy.Version != 0 || expectedID != 0 {
				return model.ErrImageConflict
			}
			policy.Version = 1
			return tx.Create(&policy).Error
		}
		if err != nil {
			return err
		}
		if existing.Version != policy.Version || expectedID != 0 && existing.Id != expectedID {
			return model.ErrImageConflict
		}
		policy.Version++
		result := tx.Model(&model.ImageGroupPolicy{}).Where("id = ? AND version = ?", existing.Id, existing.Version).Updates(map[string]any{"enabled": policy.Enabled, "async_enabled": policy.AsyncEnabled, "pool_mode": policy.PoolMode, "models": policy.Models, "version": policy.Version})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return model.ErrImageConflict
		}
		policy.Id = existing.Id
		return nil
	})
	if err != nil {
		status := 400
		if errors.Is(err, model.ErrImageConflict) {
			status = 409
		}
		imageManagementError(c, status, err)
		return
	}
	imageManagementData(c, policy)
}

func DeleteImagePolicy(c *gin.Context) {
	var input struct {
		Id       int    `json:"id"`
		Group    string `json:"group"`
		Platform string `json:"platform"`
		Version  *int64 `json:"version"`
	}
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<16), &input); err != nil {
		imageManagementError(c, http.StatusBadRequest, err)
		return
	}
	if input.Id < 0 || input.Group == "" || len(input.Group) > 64 || input.Platform == "" || len(input.Platform) > 32 || input.Version == nil || *input.Version < 0 {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid image policy deletion"))
		return
	}
	ctx := c.Request.Context()
	var policy model.ImageGroupPolicy
	err := model.DB.WithContext(ctx).Where("policy_key = ?", service.ImageIdentityHash(input.Group, input.Platform)).Take(&policy).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		imageManagementError(c, http.StatusNotFound, errors.New("Image policy was not found"))
		return
	}
	if err != nil {
		imageManagementError(c, http.StatusServiceUnavailable, errors.New("Image configuration is unavailable"))
		return
	}
	if policy.Version != *input.Version || input.Id != 0 && policy.Id != input.Id {
		imageManagementError(c, http.StatusConflict, model.ErrImageConflict)
		return
	}
	result := model.DB.WithContext(ctx).Where("id = ? AND version = ?", policy.Id, *input.Version).Delete(&model.ImageGroupPolicy{})
	if result.Error != nil {
		imageManagementError(c, http.StatusServiceUnavailable, errors.New("Image policy could not be deleted"))
		return
	}
	if result.RowsAffected != 1 {
		imageManagementError(c, http.StatusConflict, model.ErrImageConflict)
		return
	}
	imageManagementData(c, nil)
}

func SaveImageChannelPool(c *gin.Context) {
	var input struct {
		Group             string `json:"group"`
		Platform          string `json:"platform"`
		Mode              string `json:"mode"`
		Model             string `json:"model"`
		Resolution        string `json:"resolution"`
		MediaType         string `json:"media_type"`
		ExpectedIDs       []int  `json:"expected_ids"`
		FallbackChannelID *int   `json:"fallback_channel_id"`
		Channels          []struct {
			Id       int  `json:"id"`
			Weight   *int `json:"weight"`
			Priority *int `json:"priority"`
		} `json:"channels"`
	}
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &input); err != nil {
		imageManagementError(c, 400, err)
		return
	}
	if input.Group == "" || len(input.Group) > 64 || !service.ImageRoutingPlatform(input.Platform) || input.Mode != "resolution" && input.Mode != "model" && input.Mode != "model_resolution" {
		imageManagementError(c, 400, errors.New("Invalid image channel pool"))
		return
	}
	input.Model = strings.TrimSpace(input.Model)
	if input.MediaType != "" && input.MediaType != "image" && input.MediaType != "video" && input.MediaType != "audio" {
		imageManagementError(c, 400, errors.New("Invalid pool media type"))
		return
	}
	if input.MediaType == "audio" &&
		(input.Platform != "mixed" || input.Mode != "model" || input.Model != constant.DramaSeedAudioModel || input.Resolution != "") {
		imageManagementError(c, http.StatusBadRequest, errors.New("Seed Audio requires a model-only audio pool"))
		return
	}
	if input.MediaType == "audio" && input.FallbackChannelID != nil && *input.FallbackChannelID != 0 {
		imageManagementError(c, http.StatusBadRequest, errors.New("Seed Audio retries reuse the original channel"))
		return
	}
	if input.Platform == "mixed" && input.MediaType == "" {
		input.MediaType = "image"
	}
	if input.Mode != "resolution" {
		if err := service.ValidateImageModelName(input.Model); err != nil {
			imageManagementError(c, 400, err)
			return
		}
	}
	if input.Mode == "model_resolution" && input.MediaType != "video" && service.IsImageUpscaleModel(input.Model) {
		imageManagementError(c, http.StatusBadRequest, errors.New("Image upscale requires a model-only channel pool"))
		return
	}
	if input.Mode != "model" && dto.ImageResolutionTierK(input.Resolution) == 0 {
		imageManagementError(c, 400, errors.New("Invalid pool resolution"))
		return
	}
	if input.Mode == "resolution" {
		input.Model = ""
	}
	if input.Mode == "model" {
		input.Resolution = ""
	}
	slices.Sort(input.ExpectedIDs)
	for i, id := range input.ExpectedIDs {
		if id < 1 || i > 0 && id == input.ExpectedIDs[i-1] {
			imageManagementError(c, http.StatusBadRequest, errors.New("Invalid image pool revision"))
			return
		}
	}
	policy := model.ImageGroupPolicy{Group: input.Group, Platform: input.Platform, PoolMode: input.Mode}
	key := service.MediaPoolBindingKey(policy, input.Model, input.Resolution, input.MediaType)
	seen := make(map[int]bool)
	rows := make([]model.ImageChannelPool, 0, len(input.Channels))
	for _, channel := range input.Channels {
		if channel.Weight != nil && channel.Priority != nil && *channel.Weight != *channel.Priority {
			imageManagementError(c, 400, errors.New("Pool weight and legacy priority must match when both are provided"))
			return
		}
		weight := 0
		if channel.Weight != nil {
			weight = *channel.Weight
		} else if channel.Priority != nil {
			weight = *channel.Priority
		}
		if channel.Id < 1 || seen[channel.Id] || weight < 0 || weight > 1000000 {
			imageManagementError(c, 400, errors.New("Invalid or duplicate pool channel"))
			return
		}
		seen[channel.Id] = true
		rows = append(rows, model.ImageChannelPool{BindingKey: key, Group: input.Group, Platform: input.Platform, Mode: input.Mode, Model: input.Model, Resolution: input.Resolution, ChannelId: channel.Id, Priority: weight})
	}
	if input.FallbackChannelID != nil && (*input.FallbackChannelID < 0 || *input.FallbackChannelID > 0 && !seen[*input.FallbackChannelID]) {
		imageManagementError(c, http.StatusBadRequest, errors.New("Fallback channel must belong to the channel pool"))
		return
	}
	if input.Platform == "mixed" {
		ids := make([]int, 0, len(input.Channels))
		for _, channel := range input.Channels {
			ids = append(ids, channel.Id)
		}
		if err := service.ValidateMixedImagePoolMembers(c.Request.Context(), ids); err != nil {
			imageManagementError(c, 400, err)
			return
		}
	}
	if input.Mode != "resolution" || len(input.Channels) > 0 {
		options, err := service.GetMediaPoolSelectionOptions(c.Request.Context(), input.Group, input.Platform, input.MediaType)
		if err != nil {
			imageManagementError(c, 503, err)
			return
		}
		eligible := make(map[int]bool)
		if input.Mode == "resolution" {
			for _, channel := range options.Channels {
				eligible[channel.Id] = true
			}
		} else {
			modelAvailable := false
			for _, modelOption := range options.Models {
				if modelOption.Id != input.Model {
					continue
				}
				modelAvailable = true
				for _, channelId := range modelOption.ChannelIds {
					eligible[channelId] = true
				}
				break
			}
			if !modelAvailable {
				imageManagementError(c, 400, errors.New("Pool model is not enabled for the selected group and platform"))
				return
			}
		}
		for _, channel := range input.Channels {
			if !eligible[channel.Id] {
				imageManagementError(c, 400, errors.New("Pool channel is not enabled for the selected group, platform, and model"))
				return
			}
		}
	}
	// An explicit empty binding remains closed rather than losing its identity.
	if len(rows) == 0 {
		rows = append(rows, model.ImageChannelPool{BindingKey: key, Group: input.Group, Platform: input.Platform, Mode: input.Mode, Model: input.Model, Resolution: input.Resolution})
	}
	err := model.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		// Reserve the binding's unique key before reading its revision, including
		// first creation without a parent policy. This temporary row is removed
		// before commit and its negative channel ID can never be a real member.
		guard := model.ImageChannelPool{BindingKey: key, ChannelId: -1}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "binding_key"}, {Name: "channel_id"}},
			DoUpdates: clause.Assignments(map[string]any{"priority": 0}),
		}).Create(&guard).Error; err != nil {
			return err
		}
		var currentRows []model.ImageChannelPool
		if err := tx.Where("binding_key = ? AND channel_id >= ?", key, 0).Order("id").Find(&currentRows).Error; err != nil {
			return err
		}
		currentIDs := make([]int, len(currentRows))
		fallbackChannelID := 0
		for i, row := range currentRows {
			currentIDs[i] = row.Id
			if fallbackChannelID == 0 && row.IsFallback && seen[row.ChannelId] {
				fallbackChannelID = row.ChannelId
			}
		}
		if !slices.Equal(currentIDs, input.ExpectedIDs) {
			return model.ErrImageConflict
		}
		// Older clients preserve the fallback while its member remains in the pool.
		// An explicit zero clears it; removing the member also clears it.
		if input.FallbackChannelID != nil {
			fallbackChannelID = *input.FallbackChannelID
		}
		for i := range rows {
			rows[i].IsFallback = fallbackChannelID > 0 && rows[i].ChannelId == fallbackChannelID
		}
		if len(currentIDs) > 0 {
			deleted := tx.Where("binding_key = ? AND id IN ?", key, currentIDs).Delete(&model.ImageChannelPool{})
			if deleted.Error != nil {
				return deleted.Error
			}
			if deleted.RowsAffected != int64(len(currentIDs)) {
				return model.ErrImageConflict
			}
		}
		if err := tx.Create(&rows).Error; err != nil {
			return err
		}
		return tx.Where("binding_key = ? AND channel_id = ?", key, -1).Delete(&model.ImageChannelPool{}).Error
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, model.ErrImageConflict) {
			status = http.StatusConflict
		}
		imageManagementError(c, status, err)
		return
	}
	for i := range rows {
		rows[i].MediaType = service.PoolMediaType(rows[i])
	}
	imageManagementData(c, rows)
}

func DeleteImageChannelPool(c *gin.Context) {
	key := c.Param("binding_key")
	if len(key) != 64 {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid image channel pool binding"))
		return
	}
	if _, err := hex.DecodeString(key); err != nil {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid image channel pool binding"))
		return
	}
	var input struct {
		ExpectedIDs []int `json:"expected_ids"`
	}
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<16), &input); err != nil {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid image pool revision"))
		return
	}
	if input.ExpectedIDs == nil {
		imageManagementError(c, http.StatusPreconditionRequired, errors.New("Pool revision is required. Reload it before deleting"))
		return
	}
	if len(input.ExpectedIDs) == 0 {
		imageManagementError(c, http.StatusBadRequest, errors.New("Invalid image pool revision"))
		return
	}
	slices.Sort(input.ExpectedIDs)
	for i, id := range input.ExpectedIDs {
		if id < 1 || i > 0 && id == input.ExpectedIDs[i-1] {
			imageManagementError(c, http.StatusBadRequest, errors.New("Invalid image pool revision"))
			return
		}
	}
	err := model.DB.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		// Serialize deletion with SaveImageChannelPool, including a concurrent
		// replacement of a previously closed binding.
		guard := model.ImageChannelPool{BindingKey: key, ChannelId: -1}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "binding_key"}, {Name: "channel_id"}},
			DoUpdates: clause.Assignments(map[string]any{"priority": 0}),
		}).Create(&guard).Error; err != nil {
			return err
		}
		var currentIDs []int
		if err := tx.Model(&model.ImageChannelPool{}).Where("binding_key = ? AND channel_id >= ?", key, 0).Order("id").Pluck("id", &currentIDs).Error; err != nil {
			return err
		}
		if !slices.Equal(currentIDs, input.ExpectedIDs) {
			return model.ErrImageConflict
		}
		result := tx.Where("binding_key = ? AND id IN ?", key, currentIDs).Delete(&model.ImageChannelPool{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(currentIDs)) {
			return model.ErrImageConflict
		}
		return tx.Where("binding_key = ? AND channel_id = ?", key, -1).Delete(&model.ImageChannelPool{}).Error
	})
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, model.ErrImageConflict) {
			status = http.StatusConflict
		}
		imageManagementError(c, status, err)
		return
	}
	imageManagementData(c, nil)
}

func SaveImageStorage(c *gin.Context) {
	var input struct {
		Profile     model.ImageStorageProfile        `json:"profile"`
		Credentials *service.ImageStorageCredentials `json:"credentials"`
		Revision    *int64                           `json:"revision"`
	}
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &input); err != nil {
		imageManagementError(c, 400, err)
		return
	}
	profile, revision, err := service.SaveImageStorageChannel(c.Request.Context(), input.Profile, input.Credentials, "", input.Revision)
	if err != nil {
		imageStorageWriteError(c, err)
		return
	}
	// Preserve the legacy endpoint response when no revision was supplied.
	if input.Revision == nil {
		imageManagementData(c, profile)
		return
	}
	imageManagementData(c, gin.H{"profile": profile, "storage_revision": revision})
}

func TestImageStorage(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	cfg, err := service.GetImageRuntimeConfig(ctx)
	if err != nil {
		imageManagementError(c, 503, errors.New("Image storage is unavailable"))
		return
	}
	ctx, release, err := service.AcquireImageStorageUpload(ctx, cfg)
	if err != nil {
		imageManagementError(c, 503, errors.New("Image storage is busy"))
		return
	}
	defer release()
	var profile model.ImageStorageProfile
	if err := model.DB.WithContext(ctx).Where("profile_id = ?", c.Param("profile_id")).Take(&profile).Error; err != nil {
		imageManagementError(c, 404, errors.New("Image storage profile was not found"))
		return
	}
	store, err := service.OpenImageStorage(ctx, profile)
	if err != nil {
		imageManagementError(c, 400, errors.New("Image storage is unavailable"))
		return
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		imageManagementError(c, 500, err)
		return
	}
	bitmap, err := service.ValidateImageBytes(encoded.Bytes(), "image/png", 1<<20, 100)
	if err != nil {
		imageManagementError(c, 500, err)
		return
	}
	intent := model.ImageUploadIntent{IntentKey: common.GetUUID(), ProfileId: profile.ProfileId, Class: profile.Class, UserId: c.GetInt("id"), ObjectKey: "connection-tests/" + common.GetUUID() + ".png", ContentType: bitmap.ContentType, ByteSize: int64(len(bitmap.Data)), Checksum: bitmap.Checksum, Status: "pending", CreatedAt: time.Now().Unix()}
	object, writeErr := service.StoreImageIntent(ctx, intent, bitmap, time.Now().Unix()+60)
	deleteErr := store.Delete(ctx, intent.ObjectKey)
	if deleteErr == nil && object.Id > 0 {
		deleteErr = model.DB.WithContext(ctx).Model(&model.ImageStorageObject{}).Where("object_id = ?", object.ObjectId).Update("status", "deleted").Error
	}
	if writeErr != nil || deleteErr != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Image storage read/write/delete test failed; its cleanup intent is retained", "data": gin.H{"write": writeErr == nil, "read": writeErr == nil, "delete": deleteErr == nil}})
		return
	}
	imageManagementData(c, gin.H{"write": true, "read": true, "delete": true, "physical_cleanup_supported": store.PhysicalDeletionSupported(ctx) == nil})
}

func GetTokenImageMappings(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		imageManagementError(c, 400, errors.New("Invalid Token ID"))
		return
	}
	var token model.Token
	ctx := c.Request.Context()
	if err := model.DB.WithContext(ctx).Where("id = ? AND user_id = ?", id, c.GetInt("id")).Take(&token).Error; err != nil {
		imageManagementError(c, 404, errors.New("Token was not found"))
		return
	}
	var mappings []model.TokenImagePlatformMapping
	if err := model.DB.WithContext(ctx).Where("token_id = ?", id).Find(&mappings).Error; err != nil {
		imageManagementError(c, 503, errors.New("Image group settings are unavailable"))
		return
	}
	groups := map[string]*string{"openai": nil, "gemini": nil, "mixed": nil}
	for _, mapping := range mappings {
		group := mapping.Group
		groups[mapping.Platform] = &group
	}
	imageManagementData(c, groups)
}

func UpdateTokenImageMappings(c *gin.Context) {
	ctx := c.Request.Context()
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		imageManagementError(c, 400, err)
		return
	}
	var token model.Token
	if err := model.DB.WithContext(ctx).Where("id = ? AND user_id = ?", id, c.GetInt("id")).Take(&token).Error; err != nil {
		imageManagementError(c, 404, errors.New("Token was not found"))
		return
	}
	if model.IsCanvasTokenKey(token.Key) {
		imageManagementError(c, 403, errors.New("Managed Infinite Canvas credentials cannot change image groups"))
		return
	}
	var input map[string]*string
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<16), &input); err != nil {
		imageManagementError(c, 400, err)
		return
	}
	var user model.User
	if err := model.DB.WithContext(ctx).Where("id = ?", token.UserId).Take(&user).Error; err != nil {
		imageManagementError(c, 503, err)
		return
	}
	allowed := service.GetUserUsableGroups(user.Group)
	for platform, group := range input {
		if !service.ImageRoutingPlatform(platform) {
			imageManagementError(c, 400, errors.New("Invalid image platform"))
			return
		}
		if group != nil {
			if _, ok := allowed[*group]; !ok {
				imageManagementError(c, 403, errors.New("Image group is outside user permissions"))
				return
			}
		}
	}
	err = model.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for platform, group := range input {
			if group == nil {
				if err := tx.Where("token_id = ? AND platform = ?", token.Id, platform).Delete(&model.TokenImagePlatformMapping{}).Error; err != nil {
					return err
				}
				continue
			}
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "token_id"}, {Name: "platform"}}, DoUpdates: clause.AssignmentColumns([]string{"group"})}).Create(&model.TokenImagePlatformMapping{TokenId: token.Id, Platform: platform, Group: *group}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		imageManagementError(c, 400, err)
		return
	}
	imageManagementData(c, input)
}
