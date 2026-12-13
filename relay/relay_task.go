package relay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

type TaskSubmitResult struct {
	UpstreamTaskID        string
	TaskData              []byte
	ClientResponse        any
	Platform              constant.TaskPlatform
	Quota                 int
	Immediate             *relaycommon.TaskInfo
	PluginState           []byte
	UpstreamAsync         *kitdto.UpstreamAsyncProfile
	UpstreamAsyncResponse []byte
	//PerCallPrice   types.PriceData
}

// ResolveOriginTask 处理基于已有任务的提交（remix / continuation）：
// 查找原始任务、从中提取模型名称、将渠道锁定到原始任务的渠道
// （通过 info.LockedChannel，重试时复用同一渠道并轮换 key），
// 以及提取 OtherRatios（时长、分辨率）。
// 该函数在控制器的重试循环之前调用一次，其结果通过 info 字段和上下文持久化。
func ResolveOriginTask(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	// 检测 remix action
	path := c.Request.URL.Path
	if strings.Contains(path, "/v1/videos/") && strings.HasSuffix(path, "/remix") {
		info.Action = constant.TaskActionRemix
	}

	// 提取 remix 任务的 video_id
	if info.Action == constant.TaskActionRemix {
		videoID := c.Param("video_id")
		if strings.TrimSpace(videoID) == "" {
			return service.TaskErrorWrapperLocal(fmt.Errorf("video_id is required"), "invalid_request", http.StatusBadRequest)
		}
		info.OriginTaskID = videoID
	}

	if info.OriginTaskID == "" {
		return nil
	}

	// 查找原始任务
	originTask, exist, err := model.GetByTaskId(info.UserId, info.OriginTaskID)
	if err != nil {
		return service.TaskErrorWrapper(err, "get_origin_task_failed", http.StatusInternalServerError)
	}
	if !exist || !service.CanvasTaskAccess(c, originTask) {
		return service.TaskErrorWrapperLocal(errors.New("task_origin_not_exist"), "task_not_exist", http.StatusBadRequest)
	}
	if info.Action == constant.TaskActionRemix && originTask.Status != model.TaskStatusSuccess {
		return service.TaskErrorWrapperLocal(errors.New("the origin video is not completed"), "task_origin_not_ready", http.StatusBadRequest)
	}

	// 从原始任务推导模型名称
	if info.OriginModelName == "" {
		if originTask.Properties.OriginModelName != "" {
			info.OriginModelName = originTask.Properties.OriginModelName
		} else if originTask.Properties.UpstreamModelName != "" {
			info.OriginModelName = originTask.Properties.UpstreamModelName
		} else {
			var taskData map[string]any
			_ = common.Unmarshal(originTask.Data, &taskData)
			if m, ok := taskData["model"].(string); ok && m != "" {
				info.OriginModelName = m
			}
		}
	}

	// 锁定到原始任务的渠道（重试时复用同一渠道，轮换 key）
	ch, err := model.GetChannelById(originTask.ChannelId, true)
	if err != nil {
		return service.TaskErrorWrapperLocal(err, "channel_not_found", http.StatusBadRequest)
	}
	if ch.Status != common.ChannelStatusEnabled {
		return service.TaskErrorWrapperLocal(errors.New("the channel of the origin task is disabled"), "task_channel_disable", http.StatusBadRequest)
	}
	info.LockedChannel = ch
	if originTask.PrivateData.Key == "" && ch.ChannelInfo.IsMultiKey && len(ch.GetKeys()) != 1 {
		return service.TaskErrorWrapperLocal(errors.New("the origin video account requires credential reconciliation"), "origin_task_key_unavailable", http.StatusBadRequest)
	}
	if setupErr := middleware.SetupContextForSelectedChannel(c, ch, info.OriginModelName); setupErr != nil {
		return service.TaskErrorWrapperLocal(setupErr.Err, "setup_origin_channel_failed", http.StatusBadRequest)
	}
	if originTask.PrivateData.Key != "" {
		keys := []string{ch.Key}
		if ch.ChannelInfo.IsMultiKey {
			keys = ch.GetKeys()
		}
		index := slices.Index(keys, originTask.PrivateData.Key)
		status, hasStatus := ch.ChannelInfo.MultiKeyStatusList[index]
		if index < 0 || hasStatus && status != common.ChannelStatusEnabled {
			return service.TaskErrorWrapperLocal(errors.New("the origin video account is unavailable"), "origin_task_key_unavailable", http.StatusBadRequest)
		}
		common.SetContextKey(c, constant.ContextKeyChannelKey, originTask.PrivateData.Key)
		common.SetContextKey(c, constant.ContextKeyChannelMultiKeyIndex, index)
	}
	common.SetContextKey(c, constant.ContextKeyOriginalModel, info.OriginModelName)
	info.InitChannelMeta(c)
	service.GetChannelConstraints(c).AddPin(dto.ChannelPin{ChannelId: ch.Id, Source: "origin_task", Rank: 30, RetryMode: dto.PinRetrySingleAttempt})

	// 提取 remix 参数（时长、分辨率 → OtherRatios）
	if info.Action == constant.TaskActionRemix {
		var originData map[string]any
		_ = common.Unmarshal(originTask.Data, &originData)
		if originData == nil {
			originData = make(map[string]any)
		}
		if billing := originTask.PrivateData.BillingContext; billing != nil {
			if billing.TieredSnapshot != nil {
				for _, field := range []string{"seconds", "size"} {
					if value, exists := billing.TieredSnapshot.UsageFacts[field]; exists {
						originData[field] = value
					}
				}
			} else if seconds := billing.OtherRatios["seconds"]; seconds > 0 {
				originData["seconds"] = seconds
			}
		}
		encodedOrigin, err := common.Marshal(originData)
		if err != nil {
			return service.TaskErrorWrapperLocal(err, "origin_task_invalid", http.StatusBadRequest)
		}
		info.OriginTasks = []relaycommon.OriginTaskRef{{
			TaskID: originTask.TaskID, UpstreamTaskID: originTask.GetUpstreamTaskID(),
			Action: originTask.Action, Status: string(originTask.Status), Data: encodedOrigin,
		}}
		if originTask.PrivateData.BillingContext != nil {
			// 新的 remix 逻辑：直接从原始任务的 BillingContext 中提取 OtherRatios（如果存在）
			for s, f := range originTask.PrivateData.BillingContext.OtherRatios {
				info.PriceData.AddOtherRatio(s, f)
			}
		} else {
			// 旧的 remix 逻辑：直接从 task data 解析 seconds 和 size（如果存在）
			var taskData map[string]any
			_ = common.Unmarshal(originTask.Data, &taskData)
			secondsStr, _ := taskData["seconds"].(string)
			seconds, _ := strconv.Atoi(secondsStr)
			if seconds <= 0 {
				seconds = 4
			}
			// 历史任务数据可能包含未经校验的时长，作为计费乘数前必须钳制
			if seconds > relaycommon.MaxTaskDurationSeconds {
				seconds = relaycommon.MaxTaskDurationSeconds
			}
			sizeStr, _ := taskData["size"].(string)
			info.PriceData.AddOtherRatio("seconds", float64(seconds))
			info.PriceData.AddOtherRatio("size", 1)
			if sizeStr == "1792x1024" || sizeStr == "1024x1792" {
				info.PriceData.AddOtherRatio("size", 1.666667)
			}
		}
		c.Set("origin_task_billing_ratios", info.PriceData.OtherRatios())
	}

	return nil
}

// ApplyChannelPin copies plugin-declared origin-task facts from the prepare
// context onto RelayInfo and, when the resolved pin retries on the same
// channel, writes LockedChannel. ResolveOriginTask is unchanged.
func ApplyChannelPin(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	if info == nil {
		return nil
	}
	if info.TaskRelayInfo == nil {
		info.TaskRelayInfo = &relaycommon.TaskRelayInfo{}
	}
	if tasks, ok := common.GetContextKeyType[[]*model.Task](c, constant.ContextKeyOriginTasks); ok {
		refs := make([]relaycommon.OriginTaskRef, 0, len(tasks))
		for _, task := range tasks {
			if task == nil {
				continue
			}
			refs = append(refs, relaycommon.OriginTaskRef{
				TaskID:         task.TaskID,
				UpstreamTaskID: task.GetUpstreamTaskID(),
				Action:         task.Action,
				Status:         string(task.Status),
				Data:           append([]byte(nil), task.Data...),
			})
		}
		info.OriginTasks = refs
	}
	pin, found, _ := service.GetChannelConstraints(c).ResolvedPin()
	if !found || pin.RetryMode != dto.PinRetrySameChannel {
		return nil
	}
	ch, err := model.CacheGetChannel(pin.ChannelId)
	if err != nil {
		return service.TaskErrorWrapperLocal(err, "origin_task_channel_disabled", http.StatusBadRequest)
	}
	if ch.Status != common.ChannelStatusEnabled {
		return service.TaskErrorWrapperLocal(errors.New("the channel of the origin task is disabled"), "origin_task_channel_disabled", http.StatusBadRequest)
	}
	info.LockedChannel = ch
	return nil
}

// ApplyOriginTaskAffinity is the compatibility name for ApplyChannelPin.
func ApplyOriginTaskAffinity(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	return ApplyChannelPin(c, info)
}

// RelayTaskSubmit 完成 task 提交的全部流程（每次尝试调用一次）：
// 刷新渠道元数据 → 确定 platform/adaptor → 验证请求 →
// 估算计费(EstimateBilling) → 计算价格 → 预扣费（仅首次）→
// 构建/发送/解析上游请求 → 提交后计费调整(AdjustBillingOnSubmit)。
// 共享控制器编排负责未落库退款、最终额度预留、落库和结算。
func RelayTaskSubmit(c *gin.Context, info *relaycommon.RelayInfo) (*TaskSubmitResult, *dto.TaskError) {
	c.Set("async_media_retryable_submission_rejection", false)
	c.Set("async_media_submission_rejected", false)
	c.Set("async_media_submission_refundable", false)
	c.Set("async_media_submission_retry_reason", "")
	info.InitChannelMeta(c)

	// 1. 确定 platform → 创建适配器 → 验证请求
	platform := constant.TaskPlatform(c.GetString("platform"))
	if platform == "" {
		platform = GetTaskPlatform(c)
	}
	platform, adaptor := getTaskAdaptorForRequest(c, platform)
	if adaptor == nil {
		code, message := TaskPlatformUnavailableError(platform)
		return nil, service.TaskErrorWrapperLocal(errors.New(message), code, http.StatusBadRequest)
	}
	// These providers can retain a charge while submission is uncertain. Only durable
	// media jobs reconcile polling failures and timeouts without refunding.
	if service.VideoSubmissionRequiresReconciliation(string(platform)) && !c.GetBool("async_media_prepare") && !c.GetBool("async_media_execution") {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("%s video requires /v1/videos/generations_async; use the video workbench or submit with provider %s", platform, platform), "async_video_required", http.StatusBadRequest)
	}
	// buildSubmitRequest runs during validation and the unreleased plugin
	// contract exposes this host-generated id to that hook.
	if info.PublicTaskID == "" {
		info.PublicTaskID = model.GenerateTaskID()
	}
	adaptor.Init(info)
	// Plugin submit hooks run during ValidateRequestAndSetAction and cache the
	// upstream body. OriginModelName is already seeded on that line (protocol
	// resolved_task_model, legacy submit, or GenRelayInfo original_model), so
	// map before validation. The empty-name CoverTaskActionToModelName
	// synthesis happens after validate and cannot move; skip the late block
	// when early mapping ran so a chain is never applied twice.
	mappedBeforeValidate := info.OriginModelName != ""
	if mappedBeforeValidate {
		info.UpstreamModelName = info.OriginModelName
		value, _ := c.Get(service.VideoRoutingContextKey)
		routing, _ := value.(*service.VideoRoutingSnapshot)
		if target := routing.ActiveTarget(); target != nil {
			if routing.SourceModel != info.OriginModelName {
				return nil, service.TaskErrorWrapperLocal(errors.New("conditional video public model changed"), "model_mapping_failed", http.StatusBadRequest)
			}
			info.UpstreamModelName, info.IsModelMapped = target.UpstreamModel, target.UpstreamModel != info.OriginModelName
		} else if mapping := service.PinnedMixedVideoResolutionMapping(c); mapping != nil {
			if mapping.ChannelID != info.ChannelId {
				return nil, service.TaskErrorWrapperLocal(errors.New("video resolution mapping channel changed"), "model_mapping_failed", http.StatusBadRequest)
			}
			info.UpstreamModelName, info.IsModelMapped = mapping.UpstreamModel, mapping.UpstreamModel != info.OriginModelName
		} else if err := helper.ModelMappedHelper(c, info, nil); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "model_mapping_failed", http.StatusBadRequest)
		}
	}
	if taskErr := adaptor.ValidateRequestAndSetAction(c, info); taskErr != nil {
		return nil, taskErr
	}

	// 2. 确定模型名称
	modelName := info.OriginModelName
	if modelName == "" {
		modelName = service.CoverTaskActionToModelName(platform, info.Action)
	}

	if !mappedBeforeValidate {
		info.OriginModelName = modelName
		info.UpstreamModelName = modelName
		if err := helper.ModelMappedHelper(c, info, nil); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "model_mapping_failed", http.StatusBadRequest)
		}
	}

	mixedVideoBilling := c.GetBool("mixed_video_billing") || c.GetBool("async_media_mixed_video")
	if value, ok := c.Get("async_media_billing"); ok {
		frozen, valid := value.(service.MediaBillingSnapshot)
		if !valid {
			return nil, service.TaskErrorWrapperLocal(errors.New("invalid frozen media billing"), "model_price_error", http.StatusInternalServerError)
		}
		if mixedVideoBilling || frozen.Tiered != nil && frozen.Tiered.MixedVideoBilling {
			if err := service.ValidateFrozenMixedVideoBilling(frozen.Tiered); err != nil || frozen.Tiered.ModelName != modelName || frozen.Price.Quota != frozen.Tiered.EstimatedQuotaAfterGroup {
				return nil, service.TaskErrorWrapperLocal(errors.New("mixed video billing snapshot is invalid"), "model_price_error", http.StatusBadRequest)
			}
			mixedVideoBilling = true
		}
		info.PriceData, info.TieredBillingSnapshot, info.QuotaClamp = frozen.Price, frozen.Tiered, frozen.Clamp
		for key, ratio := range frozen.Ratios {
			info.PriceData.AddOtherRatio(key, ratio)
		}
	} else if mixedVideoBilling {
		value, _ := c.Get("mixed_video_billing_facts")
		facts, valid := value.(map[string]any)
		if !valid {
			return nil, service.TaskErrorWrapperLocal(errors.New("mixed video billing request facts are unavailable"), "model_price_error", http.StatusBadRequest)
		}
		frozen, err := service.FreezeMixedVideoBilling(modelName, facts, helper.HandleGroupRatio(c, info))
		if err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "model_price_error", http.StatusBadRequest)
		}
		info.PriceData, info.TieredBillingSnapshot = frozen.Price, frozen.Tiered
		noteTaskQuotaClamp(info, frozen.Clamp)
	} else {
		// A retry may select another plugin with legacy pricing. Only a frozen
		// media job may carry the previous attempt's expression into this one.
		info.TieredBillingSnapshot = nil
		// 4. 价格计算：基础模型价格
		info.OriginModelName = modelName
		var priceData types.PriceData
		var err error
		pluginKey := c.GetString("task_plugin_key")
		pinnedValue, _ := c.Get(jsplugin.ContextKeyPinnedPlugin)
		pinnedPlugin, _ := pinnedValue.(jsplugin.PinnedPlugin)
		if pinnedPlugin.Plugin != nil {
			pluginKey = pinnedPlugin.Plugin.Meta.Key
		}
		exprStr, exists := billing_setting.ResolveTaskBillingExpr(pluginKey, modelName, info.UpstreamModelName)
		useTiered := exists || billing_setting.GetBillingMode(modelName) == billing_setting.BillingModeTieredExpr
		seedAudio := pluginKey == "drama" && modelName == constant.DramaSeedAudioModel
		configuredVideoPricing := platform == constant.TaskPlatformHuahuoVideo || platform == "wolong" ||
			kitdto.PresetTaskVideoPlugin(string(platform)) && jsplugin.IsCustomTaskVideoModel(pinnedPlugin.Plugin, info.UpstreamModelName)
		if configuredVideoPricing && pinnedPlugin.Plugin != nil {
			schema, _ := pinnedPlugin.Plugin.Meta.UsageForModel(info.UpstreamModelName)
			if _, perSecond := schema["seconds"]; perSecond && (!exists || !billingexpr.UsedUsageKeys(exprStr)["seconds"]) {
				return nil, service.TaskErrorWrapperLocal(fmt.Errorf("%s per-second video pricing requires an expression using seconds", platform), "model_price_error", http.StatusBadRequest)
			}
		}
		if useTiered {
			provider, supported := adaptor.(channel.TaskUsageFactsProvider)
			if billingexpr.UsesFixedPricing(exprStr) {
				return nil, service.TaskErrorWrapper(fmt.Errorf("fixed pricing is not supported for task usage expressions"), "model_price_error", http.StatusBadRequest)
			}
			if !exists || !supported {
				return nil, service.TaskErrorWrapper(fmt.Errorf("task model %s has no usage expression or meter", modelName), "model_price_error", http.StatusBadRequest)
			}
			sharedModel := pinnedPlugin.Generation.SharedModel(modelName) || pinnedPlugin.Generation.SharedModel(info.UpstreamModelName)
			if (sharedModel || configuredVideoPricing || seedAudio) && pinnedPlugin.Plugin != nil {
				schema, _ := pinnedPlugin.Plugin.Meta.UsageForModel(info.UpstreamModelName)
				if !billing_setting.TaskExprCompatible(exprStr, schema) {
					return nil, service.TaskErrorWrapper(fmt.Errorf("task model %s pricing is not configured for plugin %s", modelName, pluginKey), "model_price_error", http.StatusBadRequest)
				}
			}
			var facts map[string]any
			if validatedProvider, ok := adaptor.(channel.TaskValidatedUsageFactsProvider); ok {
				facts, err = validatedProvider.ExtractUsageFactsValidated(c, info)
				if err != nil {
					return nil, service.TaskErrorWrapperLocal(err, "plugin_usage_invalid", http.StatusBadRequest)
				}
			} else {
				facts = provider.ExtractUsageFacts(c, info)
			}
			requestInput, requestErr := helper.ResolveIncomingBillingExprRequestInput(c, info)
			if requestErr != nil {
				return nil, service.TaskErrorWrapperLocal(requestErr, "model_price_error", http.StatusBadRequest)
			}
			// Multipart requests have no JSON body. Their canonical task request
			// preserves parsed scalar parameters without serializing file bytes.
			if len(requestInput.Body) == 0 {
				if request, exists := c.Get("task_request"); exists {
					requestInput.Body, requestErr = common.Marshal(request)
					if requestErr != nil {
						return nil, service.TaskErrorWrapperLocal(requestErr, "model_price_error", http.StatusBadRequest)
					}
				}
			}
			frozenRequest, requestErr := billingexpr.FreezeTaskRequestInput(exprStr, requestInput, info.StartTime)
			if requestErr != nil {
				return nil, service.TaskErrorWrapperLocal(requestErr, "model_price_error", http.StatusBadRequest)
			}
			cost, trace, runErr := billingexpr.RunExprWithRequest(exprStr, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: facts, Frozen: frozenRequest})
			if runErr != nil || cost < 0 {
				if runErr == nil {
					runErr = fmt.Errorf("negative task expression result")
				}
				return nil, service.TaskErrorWrapper(runErr, "model_price_error", http.StatusBadRequest)
			}
			groupRatioInfo := helper.HandleGroupRatio(c, info)
			quota, clamp := common.QuotaRoundChecked(cost * common.QuotaPerUnit * groupRatioInfo.GroupRatio)
			noteTaskQuotaClamp(info, clamp)
			priceData = types.PriceData{Quota: quota, QuotaToPreConsume: quota, GroupRatioInfo: groupRatioInfo}
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: billing_setting.BillingModeTieredExpr, ModelName: modelName, ExprString: exprStr, ExprHash: billingexpr.ExprHashString(exprStr), GroupRatio: groupRatioInfo.GroupRatio, EstimatedQuotaBeforeGroup: cost * common.QuotaPerUnit, EstimatedQuotaAfterGroup: quota, EstimatedTier: trace.MatchedTier, QuotaPerUnit: common.QuotaPerUnit, ExprVersion: billingexpr.ExprVersion(exprStr), TaskUsageBilling: true, UsageFacts: facts, TaskRequest: frozenRequest}
		} else {
			priceData, err = helper.ModelPriceHelperPerCall(c, info)
			if err != nil {
				return nil, service.TaskErrorWrapper(err, "model_price_error", http.StatusBadRequest)
			}
			if configuredVideoPricing && !priceData.UsePrice {
				return nil, service.TaskErrorWrapperLocal(fmt.Errorf("%s per-request video pricing requires a configured price", platform), "model_price_error", http.StatusBadRequest)
			}
			if seedAudio && !priceData.UsePrice {
				return nil, service.TaskErrorWrapperLocal(errors.New("Seed Audio requires a configured per-request price"), "model_price_error", http.StatusBadRequest)
			}
		}
		info.PriceData = priceData

		// 5. 计费估算：让适配器根据用户请求提供 OtherRatios（时长、分辨率等）
		//    必须在 ModelPriceHelperPerCall 之后调用（它会重建 PriceData）。
		//    ResolveOriginTask 可能已在 remix 路径中预设了 OtherRatios，此处合并。
		if info.TieredBillingSnapshot == nil {
			if originRatios, ok := common.GetContextKeyType[map[string]float64](c, "origin_task_billing_ratios"); ok {
				for key, ratio := range originRatios {
					info.PriceData.AddOtherRatio(key, ratio)
				}
			}
			var estimatedRatios map[string]float64
			if validatedProvider, ok := adaptor.(channel.TaskValidatedBillingProvider); ok {
				estimatedRatios, err = validatedProvider.EstimateBillingValidated(c, info)
				if err != nil {
					return nil, service.TaskErrorWrapperLocal(err, "plugin_usage_invalid", http.StatusBadRequest)
				}
			} else {
				estimatedRatios = adaptor.EstimateBilling(c, info)
			}
			if len(estimatedRatios) > 0 {
				for k, v := range estimatedRatios {
					info.PriceData.AddOtherRatio(k, v)
				}
			}
		}

		// 6. 将 OtherRatios 应用到基础额度（饱和转换，防止溢出成负数）
		if info.TieredBillingSnapshot == nil && !common.StringsContains(constant.TaskPricePatches, modelName) {
			quotaWithRatios := info.PriceData.ApplyOtherRatiosToFloat(float64(info.PriceData.Quota))
			quota, clamp := common.QuotaFromFloatChecked(quotaWithRatios)
			info.PriceData.Quota = quota
			noteTaskQuotaClamp(info, clamp)
		}

	}
	asyncProfile, hasAsyncProfile := info.ChannelOtherSettings.UpstreamAsync.Match(
		kitdto.UpstreamAsyncMediaVideo,
		info.UpstreamModelName,
		service.UpstreamAsyncOperation(info.Action),
	)
	if (platform == constant.TaskPlatformHuahuoVideo || platform == "wolong") && hasAsyncProfile {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("%s video requires its native submission and polling protocol", platform), "upstream_async_profile_conflict", http.StatusBadRequest)
	}
	measuredVideo := hasAsyncProfile && asyncProfile.Poll.Response.ActualSecondsPath != "" && !mixedVideoBilling
	if measuredVideo {
		pinnedValue, _ := c.Get(jsplugin.ContextKeyPinnedPlugin)
		pinnedPlugin, _ := pinnedValue.(jsplugin.PinnedPlugin)
		var schema map[string]jsplugin.UsageFieldSchema
		if pinnedPlugin.Plugin != nil {
			schema, _ = pinnedPlugin.Plugin.Meta.UsageForModel(info.UpstreamModelName)
		}
		if err := validateMeasuredVideoPrecharge(schema, info.TieredBillingSnapshot, info.PriceData.Quota); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "model_price_error", http.StatusBadRequest)
		}
		if info.PriceData.FreeModel {
			return nil, service.TaskErrorWrapperLocal(errors.New("measured video billing requires a reserved charge"), "model_price_error", http.StatusBadRequest)
		}
	}
	if c.GetBool("async_media_prepare") {
		return &TaskSubmitResult{Quota: info.PriceData.Quota}, nil
	}
	referenceRetry := false
	if value, exists := c.Get("async_media_reference_retry_task"); exists {
		task, valid := value.(model.Task)
		validRecoveryCharge := task.Quota > 0 || task.Quota == 0 && mixedVideoBilling && task.VideoRecoveryQuotaValid()
		if !valid || !c.GetBool("async_media_execution") || !task.PrivateData.AsyncMedia || !task.PrivateData.DurableBilling || !task.PrivateData.SubmitAccountingRecorded || task.AttemptGeneration < 1 || task.Status != model.TaskStatusQueued || task.PrivateData.UpstreamTaskID != "" || !validRecoveryCharge || task.Quota != info.PriceData.Quota || task.UserId != info.UserId || task.ChannelId != info.ChannelId || info.TaskRelayInfo == nil || task.TaskID != info.TaskRelayInfo.PublicTaskID {
			return nil, service.TaskErrorWrapperLocal(errors.New("video recovery requires its original durable reservation"), "task_billing_reservation_invalid", http.StatusConflict)
		}
		referenceRetry = true
	}

	// 7. 预扣费（仅首次 — 重试时 info.Billing 已存在，跳过）
	if hook, exists := c.Get("async_media_before_billing"); exists && !referenceRetry {
		record, ok := hook.(func() error)
		if !ok {
			return nil, service.TaskErrorWrapperLocal(errors.New("invalid media billing hook"), "media_billing_failed", http.StatusInternalServerError)
		}
		if err := record(); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "media_billing_failed", http.StatusInternalServerError)
		}
	}
	if info.Billing != nil && !referenceRetry {
		if !service.HasDurableTaskReservation(info, 0) {
			return nil, service.TaskErrorWrapperLocal(errors.New("measured video retry requires a durable reservation"), "task_billing_reservation_invalid", http.StatusConflict)
		}
		if err := info.Billing.Reserve(info.PriceData.Quota); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "insufficient_quota", http.StatusForbidden)
		}
		if !service.HasDurableTaskReservation(info, info.PriceData.Quota) {
			return nil, service.TaskErrorWrapperLocal(errors.New("measured video reservation does not cover estimated cost"), "task_billing_reservation_invalid", http.StatusConflict)
		}
	}
	if info.Billing == nil && (!info.PriceData.FreeModel || mixedVideoBilling) && !referenceRetry {
		info.ForcePreConsume = true
		if apiErr := service.PreConsumeDurableTaskBilling(c, info.PriceData.Quota, info); apiErr != nil {
			return nil, service.TaskErrorFromAPIError(apiErr)
		}
	}

	// 8. 构建请求体
	// A channel-managed body template is applied after the driver's JSON. In
	// that case prepare media on the final body, sharing the upload byte budget.
	deferInline := hasAsyncProfile && asyncProfile.Submit.Request != nil && asyncProfile.Submit.Request.Body != nil && string(platform) == "xai" && c.GetBool("async_media_execution")
	c.Set("async_media_inline_after_override", deferInline)
	requestBody, err := adaptor.BuildRequestBody(c, info)
	if err != nil {
		var preparation *service.MediaReferencePreparationError
		if errors.As(err, &preparation) {
			return nil, service.TaskErrorWrapperLocal(err, preparation.Code, preparation.Status)
		}
		return nil, service.TaskErrorWrapperLocal(err, "build_request_failed", http.StatusInternalServerError)
	}

	var submitRequest *http.Request
	if hasAsyncProfile && asyncProfile.Submit.Request != nil {
		source, _ := c.Get("task_request")
		submitRequest, err = service.BuildUpstreamAsyncSubmitRequest(c.Request.Context(), info.ChannelBaseUrl, asyncProfile, service.UpstreamAsyncTemplateContext{
			Model: info.OriginModelName, UpstreamModel: info.UpstreamModelName, APIKey: info.ApiKey,
		}, source, requestBody, c.Request.Header.Get("Content-Type"))
		if err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "upstream_async_submit_invalid", http.StatusBadRequest)
		}
		if asyncProfile.Submit.Request.Body != nil {
			if err := service.ValidateUpstreamAsyncVideoSubmitDuration(submitRequest, source, relaycommon.MaxTaskDurationSeconds); err != nil {
				return nil, service.TaskErrorWrapperLocal(err, "upstream_async_submit_invalid", http.StatusBadRequest)
			}
			if deferInline {
				value, exists := c.Get("async_media_inline_references")
				prepare, ok := value.(func(any, int64, *int64) (any, error))
				if !exists || !ok {
					return nil, service.TaskErrorWrapperLocal(errors.New("video reference transport is unavailable"), "build_request_failed", http.StatusInternalServerError)
				}
				var body any
				if err := common.DecodeJson(submitRequest.Body, &body); err != nil {
					return nil, service.TaskErrorWrapperLocal(err, "upstream_async_submit_invalid", http.StatusBadRequest)
				}
				submitRequest.Body.Close()
				total := c.GetInt64("async_media_inlined_file_bytes")
				prepared, err := prepare(body, c.GetInt64("async_media_inline_byte_limit"), &total)
				if err != nil {
					var failure *service.MediaReferencePreparationError
					if errors.As(err, &failure) {
						return nil, service.TaskErrorWrapperLocal(err, failure.Code, failure.Status)
					}
					return nil, service.TaskErrorWrapperLocal(err, "build_request_failed", http.StatusInternalServerError)
				}
				encoded, err := common.Marshal(prepared)
				if err != nil {
					return nil, service.TaskErrorWrapperLocal(err, "build_request_failed", http.StatusInternalServerError)
				}
				submitRequest.Body = io.NopCloser(bytes.NewReader(encoded))
				submitRequest.ContentLength = int64(len(encoded))
				submitRequest.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(encoded)), nil }
			}
		}
	}

	// 9. Persist the dispatch barrier after all local request validation.
	if hook, exists := c.Get("async_media_before_dispatch"); exists {
		record, ok := hook.(func(*relaycommon.RelayInfo) error)
		if !ok {
			return nil, service.TaskErrorWrapperLocal(errors.New("invalid media dispatch hook"), "media_dispatch_failed", http.StatusInternalServerError)
		}
		if err := record(info); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "media_dispatch_failed", http.StatusInternalServerError)
		}
	}
	var resp *http.Response
	if submitRequest != nil {
		wasStream := info.IsStream
		info.IsStream = false
		resp, err = channel.DoRequest(c, submitRequest, info)
		info.IsStream = wasStream
	} else {
		if value, _ := c.Get(constant.DramaSeedAudioSubmissionContextKey); value != nil {
			submission, ok := value.(model.TaskPluginSubmission)
			targetHash := service.ImageIdentityHash(info.ChannelBaseUrl, info.ApiKey)
			if !ok || info.ChannelId <= 0 || submission.BindTarget(c.Request.Context(), info.ChannelId, targetHash) != nil {
				return nil, service.TaskErrorWrapperLocal(errors.New("the upstream audio account is unavailable"), "audio_account_unavailable", http.StatusServiceUnavailable)
			}
		}
		resp, err = adaptor.DoRequest(c, info, requestBody)
	}
	if err != nil {
		if c.GetBool("async_media_execution") && resp == nil && platform == "yuxibox" {
			c.Set("async_media_submission_refundable", true)
		}
		return nil, service.TaskErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}
	if resp == nil {
		return nil, service.TaskErrorWrapperLocal(errors.New("upstream returned an empty response"), "fail_to_fetch_task", http.StatusBadGateway)
	}
	defer resp.Body.Close()
	_, seedAudio := c.Get(constant.DramaSeedAudioSubmissionContextKey)
	acceptAsyncReceipt := hasAsyncProfile || seedAudio
	unexpectedHTTPStatus := resp.StatusCode != http.StatusOK
	if acceptAsyncReceipt {
		unexpectedHTTPStatus = resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices
	}
	var httpErrorBody []byte
	if unexpectedHTTPStatus {
		var readErr error
		httpErrorBody, readErr = io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		if readErr != nil || len(httpErrorBody) > 1<<20 {
			failure := service.TaskErrorWrapper(errors.New("upstream task error response could not be read safely"), "fail_to_fetch_task", resp.StatusCode)
			failure.NoRetry = true
			return nil, failure
		}
		// The existing driver owns receipt extraction even when its upstream
		// sends an error status with an accepted operation identifier.
		resp.Body = io.NopCloser(bytes.NewReader(httpErrorBody))
	}

	// 10. Parse only. The controller presents the response after the durable
	// task barrier and billing settlement.
	var parsed *channel.TaskSubmitResponse
	var taskErr *dto.TaskError
	if hasAsyncProfile {
		responseBody, readErr := service.ReadUpstreamAsyncResponse(resp, 1<<20)
		if readErr != nil {
			taskErr = service.TaskErrorWrapper(readErr, "upstream_async_submit_invalid", http.StatusBadGateway)
		} else {
			upstreamTaskID, parseErr := service.ParseUpstreamAsyncTaskID(asyncProfile, responseBody)
			if parseErr != nil {
				taskErr = service.TaskErrorWrapper(parseErr, "upstream_async_submit_invalid", http.StatusBadGateway)
			} else {
				parsed = &channel.TaskSubmitResponse{UpstreamTaskID: upstreamTaskID, TaskData: responseBody}
			}
		}
		if taskErr != nil {
			taskErr.NoRetry = true
		}
	} else {
		parsed, taskErr = adaptor.ParseResponse(c, resp, info)
	}
	if unexpectedHTTPStatus {
		if taskErr != nil || parsed == nil || strings.TrimSpace(parsed.UpstreamTaskID) == "" {
			diagnostic := string(httpErrorBody)
			if info.ApiKey != "" {
				diagnostic = strings.ReplaceAll(diagnostic, info.ApiKey, "[redacted]")
			}
			message := service.SanitizeAsyncImageDiagnostic(diagnostic, common.LocalLogContentLimit)
			if message == "" {
				message = "upstream task submission failed"
			}
			code := "fail_to_fetch_task"
			confirmed := isConfirmedAsyncVideoSubmissionRejection(resp.StatusCode, httpErrorBody)
			if platform == constant.TaskPlatformHuahuoVideo {
				if explicitCode := huahuoVideoSubmissionRejection(resp.StatusCode, httpErrorBody); explicitCode != "" {
					code, confirmed = explicitCode, true
				} else if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
					confirmed = false
				}
			}
			if platform == "wolong" {
				explicitCode := wolongVideoSubmissionRejection(resp.StatusCode, httpErrorBody)
				confirmed = explicitCode != ""
				if confirmed {
					code = explicitCode
				}
			}
			failure := service.TaskErrorWrapper(fmt.Errorf("upstream task submission returned HTTP %d: %s", resp.StatusCode, message), code, resp.StatusCode)
			failure.NoRetry = platform == constant.TaskPlatformHuahuoVideo || platform == "wolong"
			if platform != "wolong" && c.GetBool("async_media_execution") && (parsed == nil || strings.TrimSpace(parsed.UpstreamTaskID) == "" && parsed.Immediate == nil) &&
				(resp.StatusCode == http.StatusBadGateway && isRetryableAsyncVideoSubmissionRejection(resp.StatusCode, httpErrorBody) ||
					resp.StatusCode == http.StatusServiceUnavailable && classifyAsyncVideoSubmissionRejection(resp.StatusCode, httpErrorBody, false)) {
				// Refund eligibility does not change what the retry policy knows
				// about upstream acceptance, or permit an extra submission.
				c.Set("async_media_submission_refundable", true)
			}
			if c.GetBool("async_media_execution") && confirmed {
				c.Set("async_media_submission_rejected", true)
				c.Set("async_media_submission_retry_reason", message)
			}
			if c.GetBool("async_media_execution") && !mixedVideoBilling && platform == "drama" && !hasAsyncProfile && isRetryableAsyncVideoSubmissionRejection(resp.StatusCode, httpErrorBody) {
				c.Set("async_media_retryable_submission_rejection", true)
				reason := "explicit_rejection"
				if resp.StatusCode == http.StatusBadGateway {
					reason = "submission_unknown_duplicate_risk_accepted"
					c.Set("async_media_submission_retry_reason", reason)
				}
				c.Set("async_media_legacy_submission_retry_reason", reason)
			}
			return nil, failure
		}
		// Preserve the reservation and poll the known operation. Neither an
		// error envelope nor its immediate result proves a final charge/refund.
		parsed.Immediate = nil
	}
	if taskErr != nil {
		return nil, taskErr
	}
	if parsed == nil {
		return nil, service.TaskErrorWrapperLocal(errors.New("task adaptor returned an empty response"), "plugin_submit_response_invalid", http.StatusBadGateway)
	}

	// 11. 提交后计费调整：让适配器根据上游实际返回调整 OtherRatios
	finalQuota := info.PriceData.Quota
	if referenceRetry || unexpectedHTTPStatus {
		// Replacement generation shares the persisted task reservation. Neither
		// pre-consume nor submit-time billing adjustments run a second time.
		finalQuota = info.PriceData.Quota
	} else if parsed.Immediate != nil && parsed.Immediate.Status == model.TaskStatusFailure {
		finalQuota = 0
	} else if snap := info.TieredBillingSnapshot; snap != nil {
		if parsed.Immediate != nil && parsed.Immediate.Status == model.TaskStatusSuccess && len(parsed.Immediate.UsageFacts) > 0 {
			settlement, facts, err := service.EvaluateTaskCompletionUsage(snap, parsed.Immediate.UsageFacts)
			if err != nil {
				logger.LogWarn(c, fmt.Sprintf("task immediate usage settlement failed; retaining reserved quota: %v", err))
			} else {
				finalQuota = settlement.ActualQuotaAfterGroup
				snap.UsageFacts = facts
				snap.EstimatedTier = settlement.MatchedTier
				noteTaskQuotaClamp(info, settlement.Clamp)
			}
		}
	} else {
		if adjustedRatios := adaptor.AdjustBillingOnSubmit(info, parsed.TaskData); len(adjustedRatios) > 0 {
			if adjustedQuota, ok := recalcQuotaFromRatios(info, adjustedRatios); ok {
				// 基于调整后的 ratios 重新计算 quota
				finalQuota = adjustedQuota
				info.PriceData.ReplaceOtherRatios(adjustedRatios)
				info.PriceData.Quota = finalQuota
			}
		}
	}

	info.PriceData.Quota = finalQuota

	taskData := parsed.TaskData
	var upstreamAsyncResponse []byte
	if hasAsyncProfile {
		upstreamAsyncResponse = append([]byte(nil), parsed.TaskData...)
		taskData = nil
	}
	return &TaskSubmitResult{
		UpstreamTaskID:        parsed.UpstreamTaskID,
		TaskData:              taskData,
		ClientResponse:        parsed.ClientResponse,
		Platform:              platform,
		Quota:                 finalQuota,
		Immediate:             parsed.Immediate,
		PluginState:           parsed.PluginState,
		UpstreamAsync:         asyncProfile,
		UpstreamAsyncResponse: upstreamAsyncResponse,
	}, nil
}

// Huahuo documents only these rejection codes as proof of an unsubmitted job
// in capacity and service failures. A receipt or other state evidence wins.
func huahuoVideoSubmissionRejection(status int, body []byte) string {
	if status < http.StatusBadRequest {
		return ""
	}
	var envelope map[string]any
	if common.Unmarshal(body, &envelope) != nil {
		return ""
	}
	for key, value := range envelope {
		if key == "error" {
			continue
		}
		if key != "request_id" && key != "trace_id" {
			return ""
		}
		if _, ok := value.(string); !ok {
			return ""
		}
	}
	upstream, _ := envelope["error"].(map[string]any)
	for key, value := range upstream {
		switch key {
		case "code", "type", "message":
			if _, ok := value.(string); !ok {
				return ""
			}
		case "param":
			if _, ok := value.(string); value != nil && !ok {
				return ""
			}
		case "limit":
			if limit, ok := value.(float64); !ok || limit < 1 || limit != math.Trunc(limit) {
				return ""
			}
		default:
			return ""
		}
	}
	code, _ := upstream["code"].(string)
	switch code {
	case "video_concurrency_limit":
		if status == http.StatusTooManyRequests && upstream["type"] == "rate_limit_error" {
			return code
		}
	case "storage_capacity_exceeded", "storage_check_unavailable":
		return code
	}
	return ""
}

// Only documented pre-admission errors prove that Wolong did not create a paid
// task. Receipts, additional state, conflicts and server failures stay uncertain.
func wolongVideoSubmissionRejection(status int, body []byte) string {
	var envelope map[string]any
	if common.Unmarshal(body, &envelope) != nil || envelope["ok"] != false {
		return ""
	}
	hasMessage := false
	parameterRejection := false
	for key, value := range envelope {
		switch key {
		case "ok":
		case "code", "request_id", "error", "message":
			text, ok := value.(string)
			if !ok {
				return ""
			}
			if key == "error" || key == "message" {
				diagnostic := strings.ToLower(text)
				uncertain := slices.ContainsFunc([]string{"unknown", "unconfirmed", "needs_review", "未知", "未确认", "无法确认", "待确认", "待核对"}, func(word string) bool { return strings.Contains(diagnostic, word) })
				if uncertain || videoSubmissionPlainEvidencePattern.MatchString(diagnostic) || videoSubmissionAcceptedPattern.MatchString(diagnostic) {
					return ""
				}
				parameter := slices.ContainsFunc([]string{"画质", "时长", "比例", "参考", "duration", "quality", "resolution", "ratio", "reference"}, func(word string) bool { return strings.Contains(diagnostic, word) })
				rejected := slices.ContainsFunc([]string{"不支持", "最多", "至少", "必须", "不能", "不允许", "不合法", "超过", "超出", "invalid", "unsupported", "must", "maximum", "minimum"}, func(word string) bool { return strings.Contains(diagnostic, word) })
				parameterRejection = parameterRejection || parameter && rejected
				hasMessage = hasMessage || strings.TrimSpace(text) != ""
			}
		case "need", "balance", "limit":
			amount, ok := value.(float64)
			if !ok || math.IsNaN(amount) || math.IsInf(amount, 0) || amount < 0 {
				return ""
			}
		default:
			return ""
		}
	}
	if !hasMessage {
		return ""
	}
	code, _ := envelope["code"].(string)
	valid := false
	switch status {
	case http.StatusBadRequest:
		valid = slices.Contains([]string{"MODEL_NOT_FOUND", "BAD_KIND", "BAD_CHARS", "BAD_IDEMPOTENCY_KEY", "BAD_PRICING"}, code) || code == "HTTP_400" && parameterRejection
	case http.StatusUnauthorized:
		valid = code == "NO_KEY" || code == "BAD_KEY"
	case http.StatusPaymentRequired:
		valid = code == "INSUFFICIENT_CREDITS"
	case http.StatusForbidden:
		valid = code == "HTTP_403"
	case http.StatusRequestEntityTooLarge:
		valid = code == "HTTP_413"
	case http.StatusUnsupportedMediaType:
		valid = code == "HTTP_415"
	case http.StatusTooManyRequests:
		valid = code == "RATE_LIMIT"
	}
	if valid {
		return code
	}
	return ""
}

var (
	videoSubmissionAcceptedPattern      = regexp.MustCompile(`已受理|已接收|已提交|已开始|\b(?:accepted|queued|pending|processing|in[ _-]?progress|submitted|started)\b`)
	videoSubmissionPermanentPattern     = regexp.MustCompile(`审核|违规|不合规|鉴权|认证|凭证|余额不足|额度不足|不支持|无效|不合法|超出|被拒绝|\b(?:invalid|unsupported|unauthorized|unauthenticated|forbidden|moderation|censor|safety|violation|denied|insufficient|quota)\b`)
	videoSubmissionHardFailurePattern   = regexp.MustCompile(`审核|违规|不合规|鉴权|认证|凭证|余额不足|额度不足|\b(?:unauthorized|unauthenticated|forbidden|moderation|censor|safety|violation|denied|insufficient|quota|api[ _-]?key|access[ _-]?token)\b`)
	videoSubmissionNegatedBusyPattern   = regexp.MustCompile(`(?:不|未|并非|不是|没有)(?:再|处于)?(?:繁忙|拥挤)|\b(?:not|never|no[ ]+longer|isn['’]?t|wasn['’]?t)[ ]+(?:currently[ ]+|temporarily[ ]+)?(?:busy|overloaded)\b`)
	videoSubmissionPlainEvidencePattern = regexp.MustCompile(`(?i)\b(?:task|job|operation|video)[ _-]*(?:id|identifier)[ ]*[:=]|\btask_[a-z0-9]+|\b(?:output|base64|artifact)\b|data:`)
)

// isRetryableAsyncVideoSubmissionRejection requires a complete explicit error
// envelope, without receipts or output. A missing task id alone is not proof
// that the supplier rejected the operation.
func isRetryableAsyncVideoSubmissionRejection(status int, body []byte) bool {
	return classifyAsyncVideoSubmissionRejection(status, body, true)
}

// Rules may handle new explicit rejection diagnostics, but never infer a safe
// replay from an absent receipt, a transport failure or an ambiguous server error.
func isConfirmedAsyncVideoSubmissionRejection(status int, body []byte) bool {
	if status == http.StatusServiceUnavailable {
		return isRetryableAsyncVideoSubmissionRejection(status, body)
	}
	return classifyAsyncVideoSubmissionRejection(status, body, false)
}

func classifyAsyncVideoSubmissionRejection(status int, body []byte, legacy bool) bool {
	if legacy && status != http.StatusUnprocessableEntity && status != http.StatusTooManyRequests && status != http.StatusBadGateway && status != http.StatusServiceUnavailable {
		return false
	}
	if !legacy && (status < 400 || status >= 500 && status != http.StatusServiceUnavailable || status == http.StatusRequestTimeout || status == http.StatusConflict || status == http.StatusTooEarly) {
		return false
	}
	var envelope map[string]any
	if common.Unmarshal(body, &envelope) != nil {
		// Some Drama deployments return a short plain-text diagnostic. It must
		// be complete and cannot carry JSON/HTML, receipt or output evidence.
		plain := strings.TrimSpace(string(body))
		if len(plain) == 0 || len(plain) > 4096 || strings.ContainsAny(plain, "{}[]<>\"`") {
			return false
		}
		envelope = map[string]any{"message": plain}
	}
	if len(envelope) == 0 {
		return false
	}
	stack := []map[string]any{envelope}
	var diagnostics []string
	for visited := 0; len(stack) > 0; visited++ {
		if visited >= 16 {
			return false
		}
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for field, value := range current {
			name := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(field))
			switch name {
			case "error", "data":
				if value == nil {
					continue
				}
				if object, ok := value.(map[string]any); ok {
					stack = append(stack, object)
					continue
				}
				if name != "error" {
					return false
				}
				fallthrough
			case "message", "reason", "detail", "errormessage":
				text, ok := value.(string)
				if !ok {
					return false
				}
				diagnostics = append(diagnostics, text)
			case "code", "type", "object":
				if value == nil {
					continue
				}
				switch code := value.(type) {
				case float64:
					if code != 0 && code != float64(status) {
						return false
					}
				case string:
					code = strings.ToLower(strings.TrimSpace(code))
					if !legacy {
						if len(code) > 128 || strings.ContainsAny(code, " \t\r\n:/\\@") {
							return false
						}
						diagnostics = append(diagnostics, code)
					} else if code != strconv.Itoa(status) && !slices.Contains([]string{"", "0", "error", "new_api_error", "server_error", "upstream_error", "generation_failed", "video_generation_failed", "fail_to_fetch_task", "system_busy", "service_unavailable", "rate_limit_exceeded", "submission_unknown", "task_submission_unknown"}, code) {
						return false
					}
				default:
					return false
				}
			case "status":
				state, ok := value.(string)
				if !ok || !slices.Contains([]string{"error", "failed", "failure", "rejected"}, strings.ToLower(strings.TrimSpace(state))) {
					return false
				}
			case "success":
				if success, ok := value.(bool); !ok || success {
					return false
				}
			case "requestid", "traceid":
				if _, ok := value.(string); !ok {
					return false
				}
			case "param":
				if value != nil && value != "" {
					return false
				}
			default:
				// Unknown fields can contain accepted task identifiers or output.
				return false
			}
		}
	}
	diagnostic := strings.ToLower(strings.Join(diagnostics, " "))
	evidence := strings.NewReplacer("task_submission_state", "task submission state", "task_submission_status", "task submission status", "task_submission_result", "task submission result").Replace(diagnostic)
	if videoSubmissionPlainEvidencePattern.MatchString(evidence) {
		return false
	}
	diagnostic = strings.NewReplacer("_", " ", "-", " ").Replace(strings.ToLower(diagnostic))
	diagnostic = strings.Join(strings.Fields(diagnostic), " ")
	if diagnostic == "" || strings.Contains(diagnostic, "://") || videoSubmissionAcceptedPattern.MatchString(diagnostic) || legacy && videoSubmissionHardFailurePattern.MatchString(diagnostic) {
		return false
	}
	if !legacy {
		if status == http.StatusServiceUnavailable {
			return strings.Contains(diagnostic, "no available channel for model")
		}
		return !strings.Contains(diagnostic, "unknown") && !strings.Contains(diagnostic, "未知") && !strings.Contains(diagnostic, "unconfirmed") && !strings.Contains(diagnostic, "无法确认") && !strings.Contains(diagnostic, "未确认")
	}
	if status == http.StatusBadGateway {
		// The administrator explicitly accepts duplicate-generation risk for
		// this supplier's unknown submission result. Only this complete error
		// envelope gets one bounded replay; transport ambiguity stays excluded.
		english := (strings.Contains(diagnostic, "submission") || strings.Contains(diagnostic, "submit")) &&
			(strings.Contains(diagnostic, "state") || strings.Contains(diagnostic, "status") || strings.Contains(diagnostic, "result")) &&
			(strings.Contains(diagnostic, "unknown") || strings.Contains(diagnostic, "unconfirmed")) && !strings.Contains(diagnostic, "not unknown")
		chinese := strings.Contains(diagnostic, "提交") && (strings.Contains(diagnostic, "状态") || strings.Contains(diagnostic, "结果")) &&
			(strings.Contains(diagnostic, "未知") || strings.Contains(diagnostic, "未确认") || strings.Contains(diagnostic, "无法确认"))
		return (english || chinese) && !videoSubmissionPermanentPattern.MatchString(diagnostic)
	}
	if strings.Contains(diagnostic, "unknown") || strings.Contains(diagnostic, "未知") || strings.Contains(diagnostic, "unconfirmed") {
		return false
	}
	busy := strings.Contains(diagnostic, "繁忙") || strings.Contains(diagnostic, "拥挤") || strings.Contains(diagnostic, "busy") || strings.Contains(diagnostic, "overloaded")
	if busy {
		return !videoSubmissionPermanentPattern.MatchString(diagnostic) && !videoSubmissionNegatedBusyPattern.MatchString(diagnostic)
	}
	if status != http.StatusUnprocessableEntity || !strings.Contains(diagnostic, "生成失败") {
		return false
	}
	// Drama's generic rejection lists possible causes, rather than confirming
	// a parameter or copyright violation. Match the subjects and uncertainty in
	// each clause so punctuation, reference numbers and wording may vary.
	material, parameter, copyright := false, false, false
	for _, clause := range strings.FieldsFunc(diagnostic, func(char rune) bool { return strings.ContainsRune("，,。.;；!?！？\n", char) }) {
		tentative := strings.Contains(clause, "是否") || strings.Contains(clause, "检查") || strings.Contains(clause, "可能") || strings.Contains(clause, "确认")
		if tentative {
			material = material || strings.Contains(clause, "素材") || strings.Contains(clause, "公网") || strings.Contains(clause, "参考")
			parameter = parameter || strings.Contains(clause, "参数")
			copyright = copyright || strings.Contains(clause, "版权")
			continue
		}
		if videoSubmissionPermanentPattern.MatchString(clause) || strings.Contains(clause, "版权") || strings.Contains(clause, "参数") {
			return false
		}
	}
	return material && parameter && copyright
}

// validateMeasuredVideoPrecharge checks that the frozen task price reserves
// the plugin's declared upper bound for a measured video request.
func validateMeasuredVideoPrecharge(schema map[string]jsplugin.UsageFieldSchema, snap *billingexpr.BillingSnapshot, quota int) error {
	secondsField, declared := schema["seconds"]
	if !declared || secondsField.Type != "number" || secondsField.Unit != "second" {
		return errors.New("measured video billing requires a numeric seconds usage field with unit second")
	}
	if snap == nil || !snap.TaskUsageBilling || !billingexpr.UsedUsageKeys(snap.ExprString)["seconds"] {
		return errors.New("measured video billing requires a task pricing expression using seconds")
	}
	var seconds float64
	switch value := snap.UsageFacts["seconds"].(type) {
	case float64:
		seconds = value
	case float32:
		seconds = float64(value)
	case int:
		seconds = float64(value)
	case int64:
		seconds = float64(value)
	default:
		return errors.New("measured video billing requires a numeric precharge seconds limit")
	}
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 || seconds > relaycommon.MaxTaskDurationSeconds {
		return fmt.Errorf("measured video precharge seconds must be between 0 and %d", relaycommon.MaxTaskDurationSeconds)
	}
	if quota <= 0 || quota < snap.EstimatedQuotaAfterGroup {
		return errors.New("measured video billing requires a positive reserved quota covering the estimate")
	}
	return nil
}

// recalcQuotaFromRatios 根据 adjustedRatios 重新计算 quota。
// 公式: baseQuota × ∏(ratio) — 其中 baseQuota 是不含 OtherRatios 的基础额度。
func recalcQuotaFromRatios(info *relaycommon.RelayInfo, ratios map[string]float64) (int, bool) {
	// 从 PriceData 获取不含 OtherRatios 的基础价格
	baseQuota := info.PriceData.RemoveOtherRatiosFromFloat(float64(info.PriceData.Quota))
	priceData := info.PriceData
	if !priceData.ReplaceOtherRatios(ratios) {
		return 0, false
	}
	// 应用新的 ratios
	result := priceData.ApplyOtherRatiosToFloat(baseQuota)
	quota, clamp := common.QuotaFromFloatChecked(result)
	noteTaskQuotaClamp(info, clamp)
	return quota, true
}

// noteTaskQuotaClamp records the first quota saturation event onto the task's
// RelayInfo so LogTaskConsumption can surface it on the submit log's
// admin_info. First non-nil clamp wins.
func noteTaskQuotaClamp(info *relaycommon.RelayInfo, clamp *common.QuotaClamp) {
	if clamp == nil || info == nil {
		return
	}
	if info.QuotaClamp == nil {
		info.QuotaClamp = clamp
	}
}

var fetchRespBuilders = map[int]func(c *gin.Context) (respBody []byte, taskResp *dto.TaskError){
	relayconstant.RelayModeVideoFetchByID: videoFetchByIDRespBodyBuilder,
}

func RelayTaskFetch(c *gin.Context, relayMode int) (taskResp *dto.TaskError) {
	respBuilder, ok := fetchRespBuilders[relayMode]
	if !ok {
		taskResp = service.TaskErrorWrapperLocal(errors.New("invalid_relay_mode"), "invalid_relay_mode", http.StatusBadRequest)
	}

	respBody, taskErr := respBuilder(c)
	if taskErr != nil {
		return taskErr
	}
	if len(respBody) == 0 {
		respBody = []byte("{\"code\":\"success\",\"data\":null}")
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	_, err := io.Copy(c.Writer, bytes.NewBuffer(respBody))
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "copy_response_body_failed", http.StatusInternalServerError)
		return
	}
	return
}

func videoFetchByIDRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	taskId := c.Param("task_id")
	if taskId == "" {
		taskId = c.GetString("task_id")
	}
	userId := c.GetInt("id")

	originTask, exist, err := model.GetByTaskId(userId, taskId)
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
		return
	}
	if !exist || !service.CanvasTaskAccess(c, originTask) {
		taskResp = service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
		return
	}
	if originTask.IsDramaSeedAudio() {
		return nil, service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusNotFound)
	}

	isOpenAIVideoAPI := strings.HasPrefix(c.Request.RequestURI, "/v1/videos/")

	// Retrieval only presents persisted state. Polling owns upstream status
	// classification, result capture and the atomic terminal billing transition.
	if legacyResp := legacyVideoFetchResponse(originTask, isOpenAIVideoAPI); len(legacyResp) > 0 {
		respBody = legacyResp
		return
	}

	// OpenAI Video API 格式: 走各 adaptor 的 ConvertToOpenAIVideo
	if isOpenAIVideoAPI {
		if _, canvas := c.Get(service.CanvasGrantContextKey); canvas || originTask.PrivateData.HasUpstreamVideoDeliveryDecision() {
			// Match the host-owned submission receipt. Provider extensions may
			// contain reusable CDN capabilities that outlive this authorization.
			video := originTask.ToOpenAIVideo()
			if originTask.Status == model.TaskStatusSuccess && originTask.PrivateData.HasUpstreamVideoDeliveryDecision() {
				c.Header("Cache-Control", "no-store")
				var job model.AsyncMediaJob
				if err := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id = ?", originTask.TaskID, originTask.UserId).Take(&job).Error; err != nil {
					return nil, service.TaskErrorWrapperLocal(errors.New("Media task is unavailable"), "task_unavailable", http.StatusServiceUnavailable)
				}
				if job.Status != "succeeded" && job.Status != "expired" {
					video.Status, video.Progress, video.CompletedAt = kitdto.VideoStatusInProgress, 99, 0
				}
				video.ExpiresAt = job.ExpiresAt
			}
			if originTask.Status == model.TaskStatusFailure {
				failureReason := service.VideoTaskFailureReason(service.PublicTaskFailureReason(originTask))
				if originTask.PrivateData.VideoRouting != nil {
					failureReason = service.PublicVideoRoutingFailureReason(failureReason)
				}
				video.Error = &kitdto.OpenAIVideoError{
					Code:    "video_generation_failed",
					Message: failureReason,
				}
			}
			respBody, err = common.Marshal(video)
			if err != nil {
				taskResp = service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
			}
			return
		}
		adaptor := GetTaskAdaptor(originTask.Platform)
		if adaptor == nil {
			taskResp = service.TaskErrorWrapperLocal(fmt.Errorf("invalid channel id: %d", originTask.ChannelId), "invalid_channel_id", http.StatusBadRequest)
			return
		}
		if converter, ok := adaptor.(channel.OpenAIVideoConverter); ok {
			openAIVideoData, err := converter.ConvertToOpenAIVideo(originTask)
			if err != nil {
				taskResp = service.TaskErrorWrapper(err, "convert_to_openai_video_failed", http.StatusInternalServerError)
				return
			}
			respBody = openAIVideoData
			return
		}
		taskResp = service.TaskErrorWrapperLocal(fmt.Errorf("not_implemented:%s", originTask.Platform), "not_implemented", http.StatusNotImplemented)
		return
	}

	// 通用 TaskDto 格式
	respBody, err = common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: TaskModel2Dto(originTask),
	})
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
	}
	return
}

// legacyVideoFetchResponse preserves the Gemini/Vertex query envelope using
// the latest settled snapshot, without creating a second task state machine.
func legacyVideoFetchResponse(task *model.Task, isOpenAIVideoAPI bool) []byte {
	if isOpenAIVideoAPI || task.PrivateData.HasUpstreamVideoDeliveryDecision() {
		return nil
	}
	channelModel, err := model.GetChannelById(task.ChannelId, true)
	if err != nil {
		return nil
	}
	if channelModel.Type != constant.ChannelTypeVertexAi && channelModel.Type != constant.ChannelTypeGemini {
		return nil
	}

	format := detectVideoFormat(task.Data)
	out := map[string]any{
		"error":    nil,
		"format":   format,
		"metadata": nil,
		"status":   mapTaskStatusToSimple(task.Status),
		"task_id":  task.TaskID,
		"url":      task.GetResultURL(),
	}
	respBody, _ := common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: out,
	})
	return respBody
}

// detectVideoFormat 从 Gemini/Vertex 原始响应中探测视频格式
func detectVideoFormat(rawBody []byte) string {
	var raw map[string]any
	if err := common.Unmarshal(rawBody, &raw); err != nil {
		return "mp4"
	}
	respObj, ok := raw["response"].(map[string]any)
	if !ok {
		return "mp4"
	}
	vids, ok := respObj["videos"].([]any)
	if !ok || len(vids) == 0 {
		return "mp4"
	}
	v0, ok := vids[0].(map[string]any)
	if !ok {
		return "mp4"
	}
	mt, ok := v0["mimeType"].(string)
	if !ok || mt == "" || strings.Contains(mt, "mp4") {
		return "mp4"
	}
	return mt
}

// mapTaskStatusToSimple 将内部 TaskStatus 映射为简化状态字符串
func mapTaskStatusToSimple(status model.TaskStatus) string {
	switch status {
	case model.TaskStatusSuccess:
		return "succeeded"
	case model.TaskStatusFailure:
		return "failed"
	case model.TaskStatusQueued, model.TaskStatusSubmitted:
		return "queued"
	default:
		return "processing"
	}
}

func TaskModel2Dto(task *model.Task) *dto.TaskDto {
	item := &dto.TaskDto{
		ID:         task.ID,
		CreatedAt:  task.CreatedAt,
		UpdatedAt:  task.UpdatedAt,
		TaskID:     task.TaskID,
		Platform:   string(task.Platform),
		UserId:     task.UserId,
		Group:      task.Group,
		ChannelId:  task.ChannelId,
		Quota:      task.Quota,
		Action:     constant.NormalizeTaskAction(task.Action),
		Status:     string(task.Status),
		FailReason: service.PublicTaskFailureReason(task),
		ResultURL:  task.GetResultURL(),
		SubmitTime: task.SubmitTime,
		StartTime:  task.StartTime,
		FinishTime: task.FinishTime,
		Progress:   task.Progress,
		Properties: task.Properties,
		Username:   task.Username,
		Data:       task.Data,
	}
	if routing := task.PrivateData.VideoRouting; routing != nil {
		properties := task.Properties
		properties.UpstreamModelName = ""
		item.Properties = properties
		item.Data = nil
		item.Platform = ""
		item.ChannelId = 0
		item.FailReason = service.PublicVideoRoutingFailureReason(item.FailReason)
		item.ResultURL = ""
		if task.Status == model.TaskStatusSuccess {
			item.ResultURL = task.PrivateData.ResultURL
		}
		item.RequestedResolution = routing.SourceResolution
		item.ExecutionResolution = routing.ExecutionResolution
	}
	if task.PrivateData.HasUpstreamVideoDeliveryDecision() {
		item.Data, item.ResultURL = nil, ""
	}
	return item
}
