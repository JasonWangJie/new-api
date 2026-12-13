package service

import (
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
)

func ImageUpscalePricingConfigured(modelName string) bool {
	if !common.IsImageUpscaleModel(modelName) || billing_setting.GetBillingMode(modelName) != billing_setting.BillingModeTieredExpr {
		return false
	}
	expression, ok := billing_setting.GetBillingExpr(modelName)
	return ok && billing_setting.ValidateImageUpscalePricing(expression) == nil
}

func AsyncImageCanBillWithoutOutputSize(request AsyncImageRequest, snapshot *billingexpr.BillingSnapshot) bool {
	if request.Kind == AsyncImageKindUpscale {
		return false
	}
	if snapshot == nil || snapshot.BillingMode != "tiered_expr" {
		return true
	}
	_, _, nativeSize := imageDimensions(request.Size)
	sizeKnown := request.Platform == "openai" && request.Size != "" && request.Size != "auto"
	resolutionKnown := request.ExplicitTier && request.Resolution != "" && request.Resolution != "AUTO" ||
		!request.ExplicitTier && request.Platform == "openai" && nativeSize
	return !billingexpr.ImagePricingNeedsOutputSize(snapshot.ExprString, sizeKnown, resolutionKnown)
}

// FixAsyncImageBill evaluates the captured price configuration exactly once.
// It has no debit, log-store write, or additive cache update. An expression
// failure is an error rather than a fallback to an estimated reservation.
func FixAsyncImageBill(c *gin.Context, task model.AsyncImageTask, info *relaycommon.RelayInfo, usage *dto.Usage, images []ImageBytes, requestFacts AsyncImageRequest, funding model.ImageFundingSelection) (model.AsyncImageBill, error) {
	count := len(images)
	if info == nil || usage == nil || count < 1 || count > dto.MaxImageN || info.Billing != nil {
		return model.AsyncImageBill{}, errors.New("invalid deferred image billing context")
	}
	upscale := requestFacts.Kind == AsyncImageKindUpscale
	if upscale && (count != 1 || requestFacts.UpscaleScaleTenths < 10 || requestFacts.UpscaleScaleTenths > 40 ||
		info.TieredBillingSnapshot == nil || info.TieredBillingSnapshot.EstimatedBillingUnit != billingexpr.BillingUnitRequest) {
		return model.AsyncImageBill{}, errors.New("invalid image upscale billing context")
	}
	// Outbound billing preparation has already captured the effective prompt
	// extension flag, including frozen channel overrides. Refresh only quantity;
	// mixed routing continues using its public price rather than provider surcharges.
	promptExtend := info.PriceData.OtherRatios()["prompt_extend"] == common.ZImagePromptExtendMultiplier
	if requestFacts.UsesImageLayering() {
		if info.TieredBillingSnapshot == nil || info.TieredBillingSnapshot.EstimatedBillingUnit != billingexpr.BillingUnitRequest {
			return model.AsyncImageBill{}, errors.New("layered image task is missing its frozen price")
		}
	} else {
		if err := EstimateImageBillingForRequest(info, count, promptExtend); err != nil {
			return model.AsyncImageBill{}, err
		}
	}
	units := count
	svgPerLayer := requestFacts.OutputMode == dto.ImageOutputSVGLayers && requestFacts.Billing != nil && requestFacts.Billing.ImageSVGPerLayer
	svgLayers, billSVGPreview := 0, false
	if requestFacts.OutputMode == dto.ImageOutputSVGLayers {
		units = 1
		if svgPerLayer {
			if err := ValidateLayeredImageResults(dto.ImageOutputSVGLayers, images); err != nil {
				return model.AsyncImageBill{}, err
			}
			for _, image := range images {
				if image.ContentType == "image/svg+xml" {
					svgLayers = image.svgRasterLayers
					break
				}
			}
			if svgLayers < 1 || svgLayers > dto.MaxImageLayerResults {
				return model.AsyncImageBill{}, fmt.Errorf("upstream SVG must embed between 1 and %d raster layers", dto.MaxImageLayerResults)
			}
			units = svgLayers
			billSVGPreview = requestFacts.Billing.ImageSVGPreviewBilled
			if billSVGPreview {
				units++
			}
		}
	}
	info.BillingImageCount = &units
	billingUsage := effectiveBillingUsage(usage)
	if billingUsage == nil {
		return model.AsyncImageBill{}, errors.New("image billing usage is missing")
	}
	// Reject invalid quantities before shared arithmetic and normalization.
	counts := []int{billingUsage.PromptTokens, billingUsage.CompletionTokens, billingUsage.TotalTokens, billingUsage.ClaudeCacheCreation1hTokens, billingUsage.ClaudeCacheCreation5mTokens, billingUsage.PromptTokensDetails.CachedCreationTokens, billingUsage.PromptTokensDetails.CacheWriteTokens, billingUsage.PromptTokensDetails.CachedTokens, billingUsage.PromptTokensDetails.ImageTokens, billingUsage.PromptTokensDetails.AudioTokens, billingUsage.CompletionTokenDetails.ImageTokens, billingUsage.CompletionTokenDetails.AudioTokens}
	for _, value := range counts {
		if value < 0 || value > common.MaxQuota {
			return model.AsyncImageBill{}, errors.New("invalid upstream image token usage")
		}
	}
	summary := calculateTextQuotaSummary(c, info, billingUsage)
	if info.PriceData.UsePrice && !summary.hasBillableUsage() {
		// Actual image outputs are the billing subject for legacy unit prices.
		// Keep upstream token usage unchanged even when it is entirely zero.
		summary.Quota = info.PriceData.QuotaToPreConsume
		summary.FixedPriceBilling = true
	}
	var tieredResult *billingexpr.TieredResult
	var perImageResults []billingexpr.TieredResult
	tokenPricing := !info.PriceData.UsePrice
	specifications := ImageBillingSpecifications(requestFacts, images)
	if snapshot := info.TieredBillingSnapshot; snapshot != nil && snapshot.BillingMode == "tiered_expr" {
		request := billingexpr.RequestInput{}
		if info.BillingRequestInput != nil {
			request = *info.BillingRequestInput
		}
		request.ImageCount = &units
		pixelPricing := upscale && billing_setting.ImageUpscaleUsesOutputPixels(snapshot.ExprString)
		if pixelPricing {
			if _, ok := specifications[0]["output_pixels"]; !ok {
				return model.AsyncImageBill{}, errors.New("image upscale settlement is missing validated output dimensions")
			}
			body, err := common.Marshal(specifications[0])
			if err != nil {
				return model.AsyncImageBill{}, err
			}
			request.Body = body
		}
		params := BuildTieredTokenParams(billingUsage, summary.IsClaudeUsageSemantic, billingexpr.UsedVarsByHash(snapshot.ExprString, snapshot.ExprHash))
		if requestFacts.UsesImageLayering() {
			// Select the same fixed-price tier used for the hold. Usage from
			// asynchronous suppliers is optional and does not set the price.
			params = billingexpr.TokenParams{P: float64(snapshot.EstimatedPromptTokens), C: float64(snapshot.EstimatedCompletionTokens), Len: float64(snapshot.EstimatedPromptTokens)}
		}
		result, err := billingexpr.ComputeTieredQuotaWithRequest(snapshot, params, request)
		if err != nil {
			return model.AsyncImageBill{}, err
		}
		if upscale {
			if result.BillingUnit != billingexpr.BillingUnitRequest || result.Clamp != nil {
				return model.AsyncImageBill{}, errors.New("invalid image upscale settlement charge")
			}
			if pixelPricing {
				if result.ActualQuotaAfterGroup > snapshot.EstimatedQuotaAfterGroup {
					return model.AsyncImageBill{}, errors.New("image upscale settlement exceeds its reserved price")
				}
			} else if result.MatchedTier != snapshot.EstimatedTier || result.ActualQuotaAfterGroup != snapshot.EstimatedQuotaAfterGroup {
				return model.AsyncImageBill{}, errors.New("image upscale settlement does not match its frozen price")
			}
		}
		if requestFacts.UsesImageLayering() {
			if result.BillingUnit != billingexpr.BillingUnitRequest || result.Clamp != nil || result.ActualQuotaAfterGroup > info.PriceData.QuotaToPreConsume {
				return model.AsyncImageBill{}, errors.New("layered image settlement exceeds its frozen price or uses the wrong billing unit")
			}
		} else if result.ImageCount != nil && result.BillingUnit == billingexpr.BillingUnitRequest {
			// Evaluate image-count expressions against each actual specification.
			// Uniform explicit aliases keep the requested tier, while mixed auto
			// outputs are summed individually rather than using their largest tier.
			var beforeGroup float64
			one := 1
			for _, specification := range specifications {
				body, err := common.Marshal(specification)
				if err != nil {
					return model.AsyncImageBill{}, err
				}
				perRequest := request
				perRequest.Body = body
				perRequest.ImageCount = &one
				part, err := billingexpr.ComputeTieredQuotaWithRequest(snapshot, params, perRequest)
				if err != nil {
					return model.AsyncImageBill{}, err
				}
				if part.BillingUnit != billingexpr.BillingUnitRequest {
					return model.AsyncImageBill{}, errors.New("mixed image and token pricing cannot allocate aggregate upstream usage")
				}
				if part.Clamp != nil {
					return model.AsyncImageBill{}, errors.New("actual image bill exceeds the single-request quota boundary")
				}
				beforeGroup += part.ActualQuotaBeforeGroup
				perImageResults = append(perImageResults, part)
			}
			// Round the complete bill once, matching uniform image_count pricing.
			// Token-priced leaves above retain the aggregate usage exactly once.
			quota, err := billingexpr.QuotaRoundStrict(beforeGroup * snapshot.GroupRatio)
			if err != nil {
				return model.AsyncImageBill{}, err
			}
			result = perImageResults[0]
			result.ActualQuotaAfterGroup = quota
			result.ActualQuotaBeforeGroup = beforeGroup
			result.ImageCount = &count
			if len(perImageResults) > 1 {
				result.MatchedTier = "multiple_images"
			}
		}
		noteQuotaClamp(info, result.Clamp)
		tokenPricing = result.BillingUnit == billingexpr.BillingUnitToken
		tieredResult = &result
		summary.Quota = composeTieredTextQuota(info, summary, result.ActualQuotaAfterGroup, &result)
	}
	if tokenPricing && info.PriceData.QuotaToPreConsume > 0 && (!summary.hasBillableUsage() || usage.BillingUsage != nil && usage.BillingUsage.Estimated) {
		return model.AsyncImageBill{}, errors.New("actual upstream token usage is unavailable for the captured nonzero image price")
	}
	if summary.Quota < 0 {
		return model.AsyncImageBill{}, errors.New("negative image bill rejected")
	}
	other := GenerateTextOtherInfo(c, info, summary.ModelRatio, summary.GroupRatio, summary.CompletionRatio, summary.CacheTokens, summary.CacheRatio, summary.ModelPrice, info.PriceData.GroupRatioInfo.GroupSpecialRatio)
	other.SetPublic("async_image", true)
	other.SetPublic("image_count", count)
	if requestFacts.UsesImageLayering() {
		other.SetPublic("output_mode", requestFacts.OutputMode)
		other.SetPublic("billing_quantity", units)
	}
	if svgPerLayer {
		other.SetPublic("svg_layer_count", svgLayers)
		other.SetPublic("svg_preview_billed", billSVGPreview)
		other.SetPublic("result_count", count)
	}
	other.SetPublic("image_billing_specifications", specifications)
	content := fmt.Sprintf("异步图片生成，数量 %d", count)
	if upscale {
		scale := float64(requestFacts.UpscaleScaleTenths) / 10
		other.SetPublic("operation", AsyncImageKindUpscale)
		other.SetPublic("scale", scale)
		if pixels, ok := specifications[0]["output_pixels"]; ok {
			other.SetPublic("output_pixels", pixels)
		}
		content = fmt.Sprintf("异步图片超分，倍率 %g×", scale)
	}
	if c.GetString("async_image_result_source") == "upstream" {
		other.SetPublic("result_source", "upstream")
		other.SetPublic("image_billing_specification_source", "request")
	}
	if tieredResult != nil {
		InjectTieredBillingInfo(other, info, tieredResult)
	}
	attachQuotaSaturation(c, info, other)
	snapshotFields := map[string]any{"price": info.PriceData, "other_ratios": info.PriceData.OtherRatios(), "expression": info.TieredBillingSnapshot, "actual": tieredResult, "per_image": perImageResults, "specifications": specifications, "image_count": count, "quota_per_unit": common.QuotaPerUnit}
	if requestFacts.UsesImageLayering() {
		snapshotFields["output_mode"], snapshotFields["billing_quantity"] = requestFacts.OutputMode, units
	}
	priceSnapshot, err := common.Marshal(snapshotFields)
	if err != nil {
		return model.AsyncImageBill{}, err
	}
	usageBytes, err := common.Marshal(usage)
	if err != nil {
		return model.AsyncImageBill{}, err
	}
	var user model.User
	if err := model.DB.WithContext(c.Request.Context()).Where("id = ?", task.UserId).Take(&user).Error; err != nil {
		return model.AsyncImageBill{}, err
	}
	log := model.Log{UserId: task.UserId, Username: user.Username, TokenId: task.TokenId, TokenName: c.GetString("token_name"), ChannelId: task.ChannelId, Type: model.LogTypeConsume, ModelName: info.GetBillingModelName(), CreatedAt: time.Now().Unix(), Quota: summary.Quota, PromptTokens: summary.PromptTokens, CompletionTokens: summary.CompletionTokens, UseTime: int(time.Since(info.StartTime).Seconds()), Group: task.Group, RequestId: "async-image:" + task.TaskId, Content: content, Other: other.JSONString()}
	logBytes, err := common.Marshal(log)
	if err != nil {
		return model.AsyncImageBill{}, err
	}
	bill := model.AsyncImageBill{TaskId: task.TaskId, BillingRequestId: log.RequestId, UserId: task.UserId, TokenId: task.TokenId, ChannelId: task.ChannelId, Quota: summary.Quota, FundingSource: funding.Source, SubscriptionId: funding.SubscriptionId, Snapshot: string(priceSnapshot), Usage: string(usageBytes), LogPayload: string(logBytes), CreatedAt: log.CreatedAt}
	if funding.Source == "subscription" {
		bill.SubscriptionAmount = int64(bill.Quota)
	}
	bill.Fingerprint = ImageIdentityHash(bill.TaskId, bill.BillingRequestId, fmt.Sprint(bill.Quota), bill.FundingSource, fmt.Sprint(bill.SubscriptionId), bill.Snapshot, bill.Usage, bill.LogPayload)
	return bill, nil
}

// ImageBillingSpecifications exposes only pricing scalars, never prompt or
// reference bytes. The original n stays frozen independently of image_count.
func ImageBillingSpecifications(request AsyncImageRequest, images []ImageBytes) []map[string]any {
	specifications := make([]map[string]any, len(images))
	for i, image := range images {
		tier := request.Resolution
		if image.Width > 0 && image.Height > 0 && (!request.ExplicitTier || tier == "" || tier == "AUTO") {
			tier = ImageNativeTier(image.Width, image.Height, request.Platform)
			if width, height, native := imageDimensions(request.Size); native && request.Platform == "openai" && !request.ExplicitTier {
				tier = ImageNativeTier(width, height, request.Platform)
			}
		}
		if image.Width == 0 && image.Height == 0 && !request.ExplicitTier && request.Platform == "openai" {
			if width, height, native := imageDimensions(request.Size); native {
				tier = ImageNativeTier(width, height, request.Platform)
			}
		}
		if tier == "0.5K" {
			tier = "1K"
		}
		specifications[i] = map[string]any{"model": request.Model, "n": request.Count, "resolution": tier, "billing_resolution": tier}
		if request.UsesImageLayering() {
			specifications[i]["output_mode"] = request.OutputMode
			if request.OutputMode == dto.ImageOutputLayers {
				specifications[i]["layer_count"] = request.LayerCount
			}
		}
		if request.Kind == AsyncImageKindUpscale {
			specifications[i]["scale"] = float64(request.UpscaleScaleTenths) / 10
			if pixels := ImageUpscaleOutputPixels(image.Width, image.Height); pixels > 0 {
				specifications[i]["output_pixels"] = pixels
			}
		}
		if image.Width > 0 && image.Height > 0 {
			specifications[i]["size"] = fmt.Sprintf("%dx%d", image.Width, image.Height)
			specifications[i]["actual_width"] = image.Width
			specifications[i]["actual_height"] = image.Height
		}
		if request.Size != "" && request.Size != "auto" && request.Platform == "openai" {
			specifications[i]["size"] = request.Size
		}
		if request.Platform == "gemini" {
			specifications[i]["generationConfig"] = map[string]any{"imageConfig": map[string]string{"imageSize": tier, "aspectRatio": request.AspectRatio}}
			specifications[i]["extra_body"] = map[string]any{"google": map[string]any{"image_config": map[string]string{"image_size": tier, "aspect_ratio": request.AspectRatio}}}
		}
		for _, name := range []string{"quality", "style", "background", "output_format", "output_compression", "moderation", "input_fidelity"} {
			if raw, ok := request.Native[name]; ok {
				var value any
				if common.Unmarshal(raw, &value) == nil {
					specifications[i][name] = value
				}
			}
		}
	}
	return specifications
}
