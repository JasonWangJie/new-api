package controller

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	gatewaydto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

func GetImageWorkbenchCapabilities(c *gin.Context) {
	ctx := c.Request.Context()
	tokenId, err := strconv.Atoi(c.Param("token_id"))
	if err != nil {
		imageManagementError(c, 400, errors.New("Invalid Token ID"))
		return
	}
	var token model.Token
	if err := model.DB.WithContext(ctx).Where("id = ? AND user_id = ?", tokenId, c.GetInt("id")).Take(&token).Error; err != nil {
		imageManagementError(c, 404, errors.New("Token was not found"))
		return
	}
	cfg, err := service.GetImageRuntimeConfig(ctx)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	platforms := make([]gin.H, 0, 2)
	models := make([]gin.H, 0)
	versionFacts := make([]any, 0)
	valid := token.Status == common.TokenStatusEnabled && (token.ExpiredTime == -1 || token.ExpiredTime > time.Now().Unix())
	var owner model.User
	if err := model.DB.WithContext(ctx).Where("id = ? AND status = ?", token.UserId, common.UserStatusEnabled).Take(&owner).Error; err != nil {
		imageManagementError(c, 403, errors.New("Image owner is unavailable"))
		return
	}
	usableGroups := service.GetUserUsableGroups(owner.Group)
	var candidateCatalog service.ImageCandidateCatalog
	groupAbilities := make(map[string][]model.Ability)
	channelCache := make(map[int]*model.Channel)
	var temporaryStorage *service.ImageStorage
	var temporaryStorageErr error
	storageChecked := false
	for _, platform := range append(service.RegisteredImageProviders(), "mixed") {
		type scopedCapability struct {
			policy     model.ImageGroupPolicy
			capability service.ImageModelCapability
		}
		families := []string{"openai"}
		if platform == "gemini" || platform == "vertex" {
			families = append(families, "gemini")
		}
		scoped := make([]scopedCapability, 0)
		for _, family := range families {
			var policy model.ImageGroupPolicy
			var catalog []service.ImageModelCapability
			var err error
			if platform == "mixed" {
				policy, catalog, err = service.ResolveImagePolicy(ctx, token, "mixed")
			} else {
				policy, catalog, err = service.ResolveAsyncImagePolicy(ctx, token, service.AsyncImageRequest{Provider: platform, Platform: family})
			}
			if err != nil {
				imageManagementError(c, 503, err)
				return
			}
			if platform == "mixed" && (policy.Id == 0 || !policy.Enabled || !policy.AsyncEnabled) {
				continue
			}
			// Missing provider policies retain the executable synchronous catalog.
			// The adaptor declaration and configured abilities determine membership.
			if policy.Id == 0 {
				policy.Enabled = true
				abilities, loaded := groupAbilities[policy.Group]
				if !loaded {
					if err := model.DB.WithContext(ctx).Where(map[string]any{"group": policy.Group, "enabled": true}).Find(&abilities).Error; err != nil {
						imageManagementError(c, 503, err)
						return
					}
					groupAbilities[policy.Group] = abilities
				}
				seen := make(map[string]bool)
				for _, ability := range abilities {
					if seen[ability.Model] {
						continue
					}
					channel, loaded := channelCache[ability.ChannelId]
					if !loaded {
						channel, _ = model.CacheGetChannel(ability.ChannelId)
						channelCache[ability.ChannelId] = channel
					}
					if channel == nil {
						continue
					}
					declared := service.ImageChannelCapability(*channel, ability.Model)
					expectedProtocol := "openai_images"
					if family == "gemini" {
						expectedProtocol = "gemini_native"
					}
					if declared.Provider != platform || !declared.Generate || declared.Protocol != expectedProtocol {
						continue
					}
					seen[ability.Model] = true
					catalog = append(catalog, service.ImageModelCapability{Id: ability.Model, Label: ability.Model, MaxOutputImages: dto.MaxImageN, MaxReferenceImages: cfg.MaxReferences, Resolutions: []string{"1K", "2K", "4K"}})
				}
			}
			for _, capability := range catalog {
				if capability.MediaType == "video" {
					continue
				}
				scoped = append(scoped, scopedCapability{policy: policy, capability: capability})
			}
			versionFacts = append(versionFacts, policy)
		}
		if platform == "mixed" && len(scoped) == 0 {
			continue
		}

		eligibleCount := 0
		providerAvailable := false
		providerMode, providerProtocol, providerGroup := "unavailable", "", ""
		providerReason := "Token or image platform is unavailable"
		seenModels := make(map[string]bool)
		for _, entry := range scoped {
			capability, policy := entry.capability, entry.policy
			if service.IsImageUpscaleModel(capability.Id) || seenModels[capability.Id] || token.ModelLimitsEnabled && !token.GetModelLimitsMap()[capability.Id] {
				continue
			}
			mode := "realtime"
			if policy.AsyncEnabled || platform == "tabtab" {
				mode = "async"
			}
			available := valid && policy.Enabled
			if platform == "tabtab" && !policy.AsyncEnabled {
				available = false
				providerReason = "Async image service is disabled"
			}
			if platform == "mixed" && !helper.HasPriceOrRatioEntry(capability.Id) {
				available = false
				providerReason = "Image model price is not configured"
			}
			if _, allowed := usableGroups[policy.Group]; !allowed {
				available = false
			}
			if mode == "async" {
				if !cfg.AsyncEnabled || !common.RedisEnabled || common.RDB == nil || !service.ImageEncryptionAvailable() {
					available = false
					providerReason = "Async image service is disabled"
				} else {
					if !storageChecked {
						temporaryStorage, temporaryStorageErr = service.GetImageStorage(ctx, "temporary")
						storageChecked = true
					}
					if temporaryStorageErr != nil {
						available = false
						providerReason = "Temporary image storage is unavailable"
					} else {
						versionFacts = append(versionFacts, temporaryStorage.Profile.ProfileId)
					}
				}
			}
			resolutions := make([]string, 0, len(capability.Resolutions))
			editResolutions := make([]string, 0, len(capability.Resolutions))
			hasExtendedResolution := false
			var channels []model.Channel
			var extendedEditChannels []model.Channel
			mixedMaxOutput := min(capability.MaxOutputImages, dto.MaxImageN)
			candidateResolutions := slices.Clone(capability.Resolutions)
			if (platform == "tabtab" || platform == "mixed") && !slices.Contains(candidateResolutions, "AUTO") {
				candidateResolutions = append(candidateResolutions, "AUTO")
			}
			for _, resolution := range candidateResolutions {
				candidates, err := candidateCatalog.Channels(ctx, policy, capability.Id, resolution)
				if err != nil {
					imageManagementError(c, 503, err)
					return
				}
				extended := dto.IsExtendedImageResolution(resolution)
				if extended {
					hasExtendedResolution = true
					matched := false
					for _, channel := range candidates {
						member := service.ImageChannelCapability(channel, capability.Id)
						if (platform == "mixed" || member.Provider == platform) && (member.Edit || member.ReferenceField != "") &&
							service.ImageChannelSupportsResolution(channel, capability.Id, resolution, "image_to_image") {
							matched = true
							extendedEditChannels = append(extendedEditChannels, channel)
						}
					}
					if matched {
						editResolutions = append(editResolutions, resolution)
					}
				}
				candidates = slices.DeleteFunc(candidates, func(channel model.Channel) bool {
					if !service.ImageChannelSupportsResolution(channel, capability.Id, resolution, "text_to_image") {
						return true
					}
					if platform == "mixed" {
						size, err := service.MapOpenAIImageDimensions(resolution, "")
						if err != nil {
							return true
						}
						probe := service.AsyncImageRequest{Platform: "openai", Dialect: "async", SourcePath: "/v1/images/generations_async", Model: capability.Id, Kind: "text_to_image", Count: 1, Resolution: resolution, Size: size, ExplicitTier: true}
						if !service.MixedImageChannelRequestSupported(channel, probe) {
							return true
						}
						// The workbench exposes a continuous count range starting
						// at one. Overrides can make admissible counts non-monotonic,
						// so only extend the range while every count remains valid.
						// API requests still select from the full pool for their n.
						for count := 2; !extended && count <= mixedMaxOutput; count++ {
							probe.Count = count
							if !service.MixedImageChannelRequestSupported(channel, probe) {
								mixedMaxOutput = count - 1
								break
							}
						}
						return false
					}
					if platform == "tabtab" {
						declared := service.ImageChannelCapability(channel, capability.Id)
						if declared.Provider != platform {
							return true
						}
						fixedSize := !slices.Contains(declared.Parameters, "size")
						if fixedSize != (resolution == "AUTO") {
							return true
						}
						probe := service.AsyncImageRequest{Platform: "openai", Provider: platform, Dialect: "async", Model: capability.Id, Kind: "text_to_image", Count: 1}
						if slices.Contains(declared.Parameters, "size") {
							probe.Resolution = resolution
						}
						return !service.MixedImageChannelRequestSupported(channel, probe)
					}
					return service.ImageChannelCapability(channel, capability.Id).Provider != platform
				})
				if len(candidates) > 0 {
					resolutions = append(resolutions, resolution)
					if !extended {
						editResolutions = append(editResolutions, resolution)
					}
					channels = append(channels, candidates...)
				}
			}
			capability.Resolutions = resolutions
			if len(resolutions) == 0 && len(extendedEditChannels) == 0 {
				continue
			}
			if !policy.AsyncEnabled {
				channels, err = candidateCatalog.Channels(ctx, policy, capability.Id, "")
				if err != nil {
					imageManagementError(c, 503, err)
					return
				}
				channels = slices.DeleteFunc(channels, func(channel model.Channel) bool {
					return service.ImageChannelCapability(channel, capability.Id).Provider != platform
				})
			}
			if len(channels) == 0 {
				channels = extendedEditChannels
			}
			if len(channels) == 0 {
				continue
			}
			capability.MaxReferenceImages = min(capability.MaxReferenceImages, cfg.MaxReferences)
			declared := service.ImageChannelCapability(channels[0], capability.Id)
			if platform == "tabtab" {
				mappedModel, mappingErr := service.ResolveImageChannelUpstreamModel(channels[0], capability.Id)
				if mappingErr != nil {
					continue
				}
				var supported bool
				capability, supported = service.TabtabWorkbenchImageCapability(mappedModel, capability, channels[0].GetOtherSettings().TabtabImageModelProfiles)
				if !supported {
					continue
				}
			}
			if platform == "mixed" {
				// Only executable members contribute to the common request surface.
				// Execution checks concrete inputs again before weighted selection.
				capability.MaxOutputImages = mixedMaxOutput
				declared.Edit = true
				declared.ReferenceField = ""
				for _, channel := range channels {
					member := service.ImageChannelCapability(channel, capability.Id)
					declared.Edit = declared.Edit && (member.Edit || member.ReferenceField != "")
					declared.Parameters = slices.DeleteFunc(slices.Clone(declared.Parameters), func(parameter string) bool {
						return !slices.Contains(member.Parameters, parameter)
					})
					capability.MaxReferenceImages = min(capability.MaxReferenceImages, channel.GetImageMaxReferenceImages())
				}
				if capability.MaxOutputImages == 0 {
					continue
				}
			}
			if hasExtendedResolution {
				declared.Generate = len(resolutions) > 0
				if len(extendedEditChannels) > 0 && capability.MaxReferenceImages > 0 && len(resolutions) == 0 {
					declared.Edit = true
				}
			}
			if !declared.Edit && declared.ReferenceField == "" {
				capability.MaxReferenceImages = 0
			}
			if declared.Protocol == "gemini_native" {
				capability.MaxOutputImages = 1
			}
			seenModels[capability.Id] = true
			eligibleCount++
			entry := gin.H{"media_type": "image", "supports_generation": declared.Generate, "supports_edit": declared.Edit, "supports_reference_generation": declared.ReferenceField != "", "supported_parameters": declared.Parameters, "id": capability.Id, "label": capability.Label, "platform": platform, "mode": mode, "protocol": declared.Protocol, "capability": capability, "available": available}
			if hasExtendedResolution {
				entry["image_edit_resolutions"] = editResolutions
			}
			if platform != "mixed" {
				entry["provider"] = platform
			}
			models = append(models, entry)
			for _, channel := range channels {
				versionFacts = append(versionFacts, []any{channel.Id, channel.Status, channel.Models, channel.GetPriority(), channel.GetWeight(), channel.ModelMapping, channel.Setting, channel.ParamOverride})
			}
			if providerGroup == "" {
				providerGroup = policy.Group
			} else if providerGroup != policy.Group {
				providerGroup = "auto"
			}
			if providerProtocol == "" {
				providerProtocol = declared.Protocol
			} else if providerProtocol != declared.Protocol {
				providerProtocol = "mixed"
			}
			if mode == "async" || providerMode == "unavailable" {
				providerMode = mode
			}
			if available {
				providerAvailable, providerReason = true, ""
			}
		}
		if eligibleCount == 0 {
			providerReason = "No executable image model is available"
		}
		if !providerAvailable {
			providerMode = "unavailable"
		}
		platforms = append(platforms, gin.H{"provider": platform, "media_type": "image", "platform": platform, "mode": providerMode, "protocol": providerProtocol, "available": providerAvailable, "reason": providerReason, "group": providerGroup})
	}
	videoReadiness, err := service.GetVideoReadiness(ctx)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	videoModels := make([]gin.H, 0)
	generation := pluginruntime.DefaultRegistry.Generation()
	if generation != nil {
		var abilities []model.Ability
		if err := model.DB.WithContext(ctx).Where(map[string]any{"enabled": true}).Find(&abilities).Error; err != nil {
			imageManagementError(c, 503, err)
			return
		}
		seen := make(map[string]bool)
		type videoPolicyCatalog struct {
			policy  model.ImageGroupPolicy
			catalog []service.ImageModelCapability
		}
		providerPolicies := make(map[string]videoPolicyCatalog)
		for _, ability := range abilities {
			if token.ModelLimitsEnabled && !token.GetModelLimitsMap()[ability.Model] {
				continue
			}
			channel, loaded := channelCache[ability.ChannelId]
			if !loaded {
				channel, _ = model.CacheGetChannel(ability.ChannelId)
				channelCache[ability.ChannelId] = channel
			}
			if channel == nil || channel.Status != common.ChannelStatusEnabled {
				continue
			}
			candidates := generation.LookupEndpointCandidates("POST", "/v1/videos", ability.Model)
			if len(candidates) == 0 {
				if alias, ok := model.ResolveTaskModelAlias(generation, ability.Model); ok {
					candidates = generation.LookupEndpointCandidates("POST", "/v1/videos", alias.Declared)
				}
			}
			for _, candidate := range candidates {
				if candidate.Plugin == nil || candidate.Protocol != "openai_video" {
					continue
				}
				provider := candidate.Plugin.Meta.Key
				key := provider + ":" + ability.Model
				if seen[key] {
					continue
				}
				resolved, loaded := providerPolicies[provider]
				if !loaded {
					policy, catalog, err := service.ResolveImagePolicy(ctx, token, provider)
					if err != nil {
						imageManagementError(c, 503, err)
						return
					}
					resolved = videoPolicyCatalog{policy: policy, catalog: catalog}
					providerPolicies[provider] = resolved
				}
				policy, catalog := resolved.policy, resolved.catalog
				allowedGroup := policy.Group == ability.Group || policy.Group == "auto" && slices.Contains(service.GetUserAutoGroup(owner.Group), ability.Group)
				if !allowedGroup || !service.GroupInUserUsableGroups(owner.Group, ability.Group) {
					continue
				}
				matches, _ := model.ChannelSatisfiesFilters(channel, ability.Model, []gatewaydto.ChannelFilter{{Kind: gatewaydto.FilterTaskPluginIdentity, TaskPluginKey: provider, TaskPluginChannelTypes: candidate.Plugin.Meta.ChannelTypes}})
				if !matches {
					continue
				}
				seen[key] = true
				capability, selected := service.VideoPolicyCapability(catalog, ability.Model)
				profile, profileErr := service.EffectiveVideoProfile(candidate, ability.Model, capability.VideoOverrides)
				available := valid && videoReadiness.Ready
				availabilityReason := ""
				switch {
				case !valid:
					availabilityReason = "Token is unavailable"
				case policy.Id != 0 && !policy.Enabled:
					available, availabilityReason = false, "Video provider policy is disabled"
				case policy.Id != 0 && !policy.AsyncEnabled:
					available, availabilityReason = false, "Asynchronous video is disabled by the provider policy"
				case policy.Id != 0 && !selected:
					available, availabilityReason = false, "Video model is not selected by the provider policy"
				case profileErr != nil:
					available, availabilityReason = false, "Video policy capability is invalid"
				case !videoReadiness.Ready:
					availabilityReason = "Asynchronous video service is unavailable"
				}
				if profileErr != nil {
					profile = service.GenericVideoProfile(ability.Model)
				}
				label := capability.Label
				if label == "" {
					label = ability.Model
				}
				videoModels = append(videoModels, gin.H{
					"id":                   ability.Model,
					"label":                label,
					"provider":             provider,
					"media_type":           "video",
					"protocol":             "openai_video",
					"mode":                 "async",
					"available":            available,
					"availability_reason":  availabilityReason,
					"pricing_status":       videoPricingStatus(provider, ability.Model, candidate.Model, candidate.Plugin, channel),
					"capability":           profile,
					"supported_parameters": []string{"model", "prompt", "seconds", "duration", "size", "resolution", "aspect_ratio", "generate_audio", "image", "input_reference", "last_frame", "reference_images", "reference_videos", "reference_audios", "provider_extensions"},
					"max_duration_seconds": videoProfileMaxDuration(profile),
				})
			}
		}
	}
	mixedPolicy, mixedCatalog, err := service.ResolveImagePolicy(ctx, token, "mixed")
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	mixedGroups := []string{mixedPolicy.Group}
	if mixedPolicy.Group == "auto" {
		groups, parseErr := token.GetAutoGroups()
		if parseErr != nil {
			mixedGroups = nil
		} else if len(groups) > 0 {
			mixedGroups = service.FilterUserTokenAutoGroups(owner.Group, groups)
		} else {
			mixedGroups = service.GetUserAutoGroup(owner.Group)
		}
	}
	mixedVideoPrices := make(map[string]string)
	if mixedPolicy.Id > 0 {
		for _, capability := range mixedCatalog {
			if capability.MediaType != "video" || token.ModelLimitsEnabled && !token.GetModelLimitsMap()[capability.Id] {
				continue
			}
			variants := make([]pluginruntime.VideoProfile, 0)
			for _, group := range mixedGroups {
				if !service.GroupInUserUsableGroups(owner.Group, group) {
					continue
				}
				poolPolicy := mixedPolicy
				poolPolicy.Group = group
				profiles, profileErr := service.MixedVideoModelProfiles(ctx, poolPolicy, capability.Id, capability.VideoOverrides, true)
				if profileErr == nil {
					variants = append(variants, profiles...)
				}
			}
			reason := ""
			switch {
			case !valid:
				reason = "Token is unavailable"
			case !mixedPolicy.Enabled || !mixedPolicy.AsyncEnabled:
				reason = "Mixed video policy is disabled"
			case !videoReadiness.Ready:
				reason = "Asynchronous video service is unavailable"
			case len(variants) == 0:
				reason = "No executable mixed video channel is available"
			}
			profile := service.GenericVideoProfile(capability.Id)
			maximumDuration := videoProfileMaxDuration(profile)
			if len(variants) > 0 {
				profile = variants[0]
				maximumDuration = 0
				for _, variant := range variants {
					maximumDuration = max(maximumDuration, videoProfileMaxDuration(variant))
				}
			}
			pricingStatus := "needs_configuration"
			if expression, configured := billing_setting.GetMixedVideoBillingExpr(capability.Id); configured {
				mixedVideoPrices[capability.Id] = expression
				pricingStatus = "invalid_configuration"
				if len(variants) > 0 && billing_setting.ValidateMixedVideoBillingExpr(expression) == nil && service.ValidateMixedVideoProfilePricing(expression, variants) == nil {
					pricingStatus = "configured"
				}
			}
			if pricingStatus == "invalid_configuration" && reason == "" {
				reason = "Pricing configuration is invalid"
			}
			label := capability.Label
			if label == "" {
				label = capability.Id
			}
			videoModels = append(videoModels, gin.H{
				"id": capability.Id, "label": label, "provider": "", "routing_platform": "mixed",
				"media_type": "video", "protocol": "openai_video", "mode": "async", "available": reason == "", "availability_reason": reason,
				"pricing_status": pricingStatus, "capability": profile, "capability_variants": variants, "max_duration_seconds": maximumDuration,
				"supported_parameters": []string{"model", "prompt", "seconds", "duration", "size", "resolution", "aspect_ratio", "generate_audio", "image", "input_reference", "last_frame", "reference_images", "reference_videos", "reference_audios", "provider_extensions"},
			})
		}
	}
	upscaleModels := make([]string, 0, 3)
	if valid {
		for _, name := range service.ImageUpscaleModels() {
			if !service.ImageUpscalePricingConfigured(name) {
				continue
			}
			probe := service.AsyncImageRequest{Platform: "openai", Dialect: "async", Model: name, Kind: service.AsyncImageKindUpscale, Count: 1, UpscaleScaleTenths: 10}
			if err := service.PrepareMixedImageAdmission(ctx, token, &probe); err != nil {
				continue
			}
			policy, _, err := service.ValidateAsyncImageEligibility(ctx, token, probe, cfg)
			if err != nil {
				continue
			}
			if _, _, err := service.PickImageChannel(ctx, policy, probe, service.ImageAccountRouting{}); err == nil {
				upscaleModels = append(upscaleModels, name)
			}
		}
	}
	versionFacts = append(versionFacts, upscaleModels)
	versionFacts = append(versionFacts, videoReadiness, videoModels, mixedPolicy, mixedVideoPrices)
	var pools []model.ImageChannelPool
	if err := model.DB.WithContext(ctx).Find(&pools).Error; err != nil {
		imageManagementError(c, 503, err)
		return
	}
	versionFacts = append(versionFacts, []any{token.Id, token.Status, token.ExpiredTime, token.Group, token.ModelLimitsEnabled, token.ModelLimits}, pools, cfg)
	encoded, err := common.Marshal(versionFacts)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	slices.SortFunc(models, func(a, b gin.H) int { return strings.Compare(a["id"].(string), b["id"].(string)) })
	slices.SortFunc(videoModels, func(a, b gin.H) int {
		providerOrder := strings.Compare(a["provider"].(string), b["provider"].(string))
		if providerOrder != 0 {
			return providerOrder
		}
		return strings.Compare(a["id"].(string), b["id"].(string))
	})
	imageManagementData(c, gin.H{"api_key_id": token.Id, "platforms": platforms, "models": models, "video_models": videoModels, "upscale_models": upscaleModels, "image_providers": service.RegisteredImageProviders(), "capability_version": service.ImageIdentityHash(string(encoded)), "gateway_base_url": AsyncImageGatewayBase(), "local_library_defaults": gin.H{"retention_days": 30, "max_items": 100, "max_bytes": 200 << 20}, "poll_interval_seconds": 3})
}

func videoProfileMaxDuration(profile pluginruntime.VideoProfile) int {
	maximum := 0
	for _, mode := range profile.Modes {
		if mode.Duration == nil {
			continue
		}
		if len(mode.Duration.Values) > 0 {
			for _, value := range mode.Duration.Values {
				maximum = max(maximum, value)
			}
			continue
		}
		maximum = max(maximum, mode.Duration.Max)
	}
	if maximum == 0 {
		return relaycommon.MaxTaskDurationSeconds
	}
	return maximum
}

func videoPricingStatus(provider, modelName, mappedModel string, plugin *pluginruntime.LoadedPlugin, channel *model.Channel) string {
	configuredPricing := provider == constant.TaskPlatformHuahuoVideo || provider == "wolong" ||
		dto.PresetTaskVideoPlugin(provider) && pluginruntime.IsCustomTaskVideoModel(plugin, mappedModel)
	requiresSeconds := false
	if configuredPricing {
		upstream, config, err := channel.TaskVideoModelConfig(modelName)
		if err != nil {
			return "invalid_configuration"
		}
		mappedModel = upstream
		requiresSeconds = config.BillingMode == "per_second"
		plugin = pluginruntime.WithTaskVideoModels(plugin, map[string]dto.TaskVideoModelConfig{upstream: config})
	}
	expression, exists := billing_setting.ResolveTaskBillingExpr(provider, modelName, mappedModel)
	if exists {
		schema, _ := plugin.Meta.UsageForModel(mappedModel)
		if !billing_setting.TaskExprCompatible(expression, schema) || configuredPricing && (billingexpr.UsesFixedPricing(expression) || requiresSeconds && !billingexpr.UsedUsageKeys(expression)["seconds"]) {
			return "invalid_configuration"
		}
		return "configured"
	}
	if configuredPricing {
		if !requiresSeconds && billing_setting.GetBillingMode(modelName) != billing_setting.BillingModeTieredExpr {
			_, configured := ratio_setting.GetModelPrice(modelName, false)
			_, builtIn := ratio_setting.GetDefaultModelPriceMap()[modelName]
			if configured || builtIn {
				return "configured"
			}
		}
		return "needs_configuration"
	}
	for _, name := range []string{modelName, mappedModel} {
		if name == "" {
			continue
		}
		if ratio_setting.HasConfiguredModelRatio(name) {
			return "configured"
		}
		if _, configured := ratio_setting.GetModelPrice(name, false); configured {
			return "configured"
		}
	}
	return "needs_configuration"
}
