package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type asyncImageResponseWriter struct {
	Headers http.Header
	Status  int
	Body    bytes.Buffer
	Limit   int64
	Err     error
}

const (
	asyncImageUpstreamRequestIDContextKey = "async_image_upstream_request_id"
	asyncImageUpstreamStatusContextKey    = "async_image_upstream_status"
	asyncImageResolutionModelContextKey   = "async_image_resolution_model"
)

func (writer *asyncImageResponseWriter) Header() http.Header { return writer.Headers }
func (writer *asyncImageResponseWriter) WriteHeader(status int) {
	if writer.Status == 0 {
		writer.Status = status
	}
}
func (writer *asyncImageResponseWriter) Flush() { writer.WriteHeader(http.StatusOK) }
func (writer *asyncImageResponseWriter) Write(data []byte) (int, error) {
	if writer.Status == 0 {
		writer.Status = http.StatusOK
	}
	if int64(writer.Body.Len())+int64(len(data)) > writer.Limit {
		writer.Err = errors.New("image response byte limit exceeded")
		return 0, writer.Err
	}
	return writer.Body.Write(data)
}

// EstimateAsyncImageQuota checks the configured price using validated request
// scalars. It does not select a channel, download references or reserve funds.
func FreezeAsyncImageBilling(ctx context.Context, token model.Token, request service.AsyncImageRequest, group string, selected *model.Channel) (service.MediaBillingSnapshot, error) {
	if request.Count < 1 || request.Count > dto.MaxImageN {
		return service.MediaBillingSnapshot{}, errors.New("invalid image count")
	}
	upscale := request.Kind == service.AsyncImageKindUpscale
	var upscaleExpression string
	if upscale {
		if request.Count != 1 || request.UpscaleScaleTenths < 10 || request.UpscaleScaleTenths > 40 {
			return service.MediaBillingSnapshot{}, errors.New("invalid image upscale pricing parameters")
		}
		upscaleExpression, _ = billing_setting.GetBillingExpr(request.Model)
		if !service.IsImageUpscaleModel(request.Model) || billing_setting.GetBillingMode(request.Model) != billing_setting.BillingModeTieredExpr ||
			billing_setting.ValidateImageUpscalePricing(upscaleExpression) != nil {
			return service.MediaBillingSnapshot{}, fmt.Errorf("image upscale model %s requires four fixed prices", request.Model)
		}
		// Upscaling always uses the public model's price in the selected group.
		selected = nil
	}
	if request.MixedRouting != nil {
		// A mixed pool has one customer-facing price. Channel mappings and
		// self-use fallback must not make a random first selection set the bill.
		if !helper.HasPriceOrRatioEntry(request.Model) {
			return service.MediaBillingSnapshot{}, fmt.Errorf("mixed image model %s requires an explicit billing configuration", request.Model)
		}
		selected = nil
	}
	var user model.User
	if err := model.DB.WithContext(ctx).Where("id = ? AND status = ?", token.UserId, common.UserStatusEnabled).Take(&user).Error; err != nil {
		return service.MediaBillingSnapshot{}, err
	}
	writer := &asyncImageResponseWriter{Headers: make(http.Header), Limit: 1 << 20}
	c, _ := gin.CreateTestContext(writer)
	c.Request, _ = http.NewRequestWithContext(ctx, http.MethodPost, "/v1/images/generations", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	base := model.UserBase{Id: user.Id, Group: user.Group, Quota: user.Quota, Status: user.Status, Username: user.Username, Email: user.Email, Setting: user.Setting}
	base.WriteContext(c)
	common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, group)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, request.Model)
	common.SetContextKey(c, constant.ContextKeyTokenGroup, group)
	var parsed dto.Request
	if request.Platform == "openai" {
		native := make(map[string]common.RawMessage)
		maps.Copy(native, request.Native)
		delete(native, "images")
		delete(native, "mask")
		delete(native, "image")
		body, err := common.Marshal(native)
		if err != nil {
			return service.MediaBillingSnapshot{}, err
		}
		image := &dto.ImageRequest{}
		if err := common.Unmarshal(body, image); err != nil {
			return service.MediaBillingSnapshot{}, err
		}
		if raw, ok := request.Native["parameters"]; ok {
			parameters := &dto.ImageBillingParameters{}
			if err := common.Unmarshal(raw, parameters); err != nil {
				return service.MediaBillingSnapshot{}, fmt.Errorf("invalid image billing parameters: %w", err)
			}
			image.BillingParameters = parameters
		}
		image.Model, image.Prompt, image.Size, image.N = request.Model, request.Prompt, request.Size, common.GetPointer(uint(request.Count))
		parsed = image
	} else {
		config, err := common.Marshal(map[string]string{"imageSize": request.Resolution, "aspectRatio": request.AspectRatio})
		if err != nil {
			return service.MediaBillingSnapshot{}, err
		}
		parsed = &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{{Role: "user", Parts: []dto.GeminiPart{{Text: request.Prompt}}}}, GenerationConfig: dto.GeminiChatGenerationConfig{ResponseModalities: []string{"TEXT", "IMAGE"}, ImageConfig: config}}
	}
	var info *relaycommon.RelayInfo
	if request.Platform == "openai" {
		info = relaycommon.GenRelayInfoImage(c, parsed)
	} else {
		info = relaycommon.GenRelayInfoGemini(c, parsed)
	}
	info.ChannelMeta = &relaycommon.ChannelMeta{}
	info.ImageMixedBilling = request.MixedRouting != nil
	if selected != nil {
		if setupErr := middleware.SetupContextForSelectedChannel(c, selected, request.Model); setupErr != nil {
			return service.MediaBillingSnapshot{}, setupErr
		}
		info.InitChannelMeta(c)
		if err := helper.ModelMappedHelper(c, info, parsed); err != nil {
			return service.MediaBillingSnapshot{}, err
		}
	}
	estimatedImage := service.ImageBytes{Width: 1024, Height: 1024}
	if upscale {
		estimatedImage.Width, estimatedImage.Height = request.UpscaleWidth, request.UpscaleHeight
	}
	facts := service.ImageBillingSpecifications(request, []service.ImageBytes{estimatedImage})[0]
	if upscale {
		if pixels := billing_setting.ImageUpscaleMaxPricePixels(upscaleExpression); pixels > 0 && facts["output_pixels"] == nil {
			// The URL is still going directly to the provider. Hold the most
			// expensive bracket even when configured prices are nonmonotonic.
			facts["output_pixels"] = pixels
		}
	}
	encoded, err := common.Marshal(facts)
	if err != nil {
		return service.MediaBillingSnapshot{}, err
	}
	info.BillingRequestInput = &billingexpr.RequestInput{Body: encoded}
	c.Set("async_image_billing_facts", facts)
	meta := parsed.GetTokenCountMeta()
	estimated, err := service.EstimateRequestToken(c, meta, info)
	if err != nil {
		return service.MediaBillingSnapshot{}, err
	}
	info.SetEstimatePromptTokens(estimated)
	price, err := helper.ModelPriceHelper(c, info, estimated, meta)
	if err != nil {
		return service.MediaBillingSnapshot{}, err
	}
	if upscale && (info.TieredBillingSnapshot == nil || info.TieredBillingSnapshot.EstimatedBillingUnit != billingexpr.BillingUnitRequest ||
		info.TieredBillingSnapshot.ExprString != upscaleExpression) {
		return service.MediaBillingSnapshot{}, errors.New("image upscale pricing changed during admission")
	}
	info.PriceData = price
	svgPerLayer := request.OutputMode == dto.ImageOutputSVGLayers
	billSVGPreview := false
	if request.UsesImageLayering() {
		maxUnits := dto.MaxImageLayerResults
		if svgPerLayer {
			cfg, err := service.GetImageRuntimeConfig(ctx)
			if err != nil {
				return service.MediaBillingSnapshot{}, err
			}
			billSVGPreview = cfg.BillAsyncSVGPreview
			if billSVGPreview {
				maxUnits++
			}
		}
		if err := prepareAsyncImageLayerPrice(info, request.OutputMode, maxUnits); err != nil {
			return service.MediaBillingSnapshot{}, err
		}
	} else if request.Platform == "openai" {
		if err := service.EstimateImageBillingForRequest(info, request.Count, parsed.(*dto.ImageRequest).BillingParameters != nil && parsed.(*dto.ImageRequest).BillingParameters.PromptExtend != nil && *parsed.(*dto.ImageRequest).BillingParameters.PromptExtend); err != nil {
			return service.MediaBillingSnapshot{}, err
		}
	}
	snapshot := service.MediaBillingSnapshot{Price: info.PriceData, Ratios: info.PriceData.OtherRatios(), Tiered: info.TieredBillingSnapshot, Clamp: info.QuotaClamp, ImageQuotaBeforeGroup: info.ImageQuotaBeforeGroup, ImageLayerPricing: info.BillingRequestInput.Frozen,
		ImageSVGPerLayer: svgPerLayer, ImageSVGPreviewBilled: billSVGPreview}
	if selected != nil && selected.Type == constant.ChannelTypeTaskPlugin && selected.GetSetting().TaskPluginKey == constant.HuahuoImagePluginKey {
		if err := validateMixedImageTokenUsage(&snapshot, dto.ImageCapability{}, nil); err != nil {
			return service.MediaBillingSnapshot{}, err
		}
	}
	return snapshot, nil
}

func EstimateAsyncImageQuota(ctx context.Context, token model.Token, request service.AsyncImageRequest, group string) (int, error) {
	if request.UsesImageLayering() && request.Billing != nil {
		return request.Billing.Price.QuotaToPreConsume, nil
	}
	if request.Billing != nil {
		return request.Billing.Price.QuotaToPreConsume, nil
	}
	snapshot, err := FreezeAsyncImageBilling(ctx, token, request, group, nil)
	return snapshot.Price.QuotaToPreConsume, err
}

func ExecuteAsyncImage(ctx context.Context, task model.AsyncImageTask, request service.AsyncImageRequest, channel *model.Channel, cfg service.ImageRuntimeConfig, beforeInvoke func() error) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
	return executeAsyncImage(ctx, task, request, channel, cfg, beforeInvoke, service.DownloadHuahuoImageResult)
}

type huahuoImageDownloader func(context.Context, string, service.ImageRuntimeConfig) (service.ImageBytes, error)

func executeAsyncImage(ctx context.Context, task model.AsyncImageTask, request service.AsyncImageRequest, channel *model.Channel, cfg service.ImageRuntimeConfig, beforeInvoke func() error, downloadHuahuo huahuoImageDownloader) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
	huahuo := channel.Type == constant.ChannelTypeTaskPlugin && channel.GetSetting().TaskPluginKey == constant.HuahuoImagePluginKey
	upscale := request.Kind == service.AsyncImageKindUpscale
	resolution := service.AsyncImageRoutingResolution(request)
	extendedResolution := dto.IsExtendedImageResolution(resolution)
	resultCfg := cfg.ForImageResult(channel, request.Model, resolution)
	postprocessParent := request.PostprocessContext
	if postprocessParent == nil {
		postprocessParent = context.WithoutCancel(ctx)
	}
	postprocessCtx := postprocessParent
	if request.Completion != nil {
		var cancelPostprocess context.CancelFunc
		postprocessCtx, cancelPostprocess = context.WithTimeout(postprocessParent, time.Duration(max(1, cfg.UploadTimeout, resultCfg.DownloadTimeout))*time.Second)
		defer cancelPostprocess()
		ctx = postprocessCtx
	}
	// A known upstream job has already consumed provider resources. Revoking
	// submission permissions must not cancel its internal polling or accounting.
	accepted := task.UpstreamTaskId != "" || request.Completion != nil
	if !accepted && !service.ImageChannelSupportsLayering(*channel, request) {
		return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: "The selected channel does not support this image layering operation", HTTPStatus: http.StatusBadRequest}
	}
	if request.MixedRouting != nil && !accepted && !upscale {
		if err := validateMixedImageChannelRequest(*channel, request); err != nil {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
		}
	}
	tokenQuery := model.DB.WithContext(ctx)
	if accepted {
		tokenQuery = tokenQuery.Unscoped()
	}
	var token model.Token
	if err := tokenQuery.Where("id = ? AND user_id = ?", task.TokenId, task.UserId).Take(&token).Error; err != nil {
		return nil, model.AsyncImageBill{}, err
	}
	if limits := token.GetIpLimits(); !accepted && len(limits) > 0 && request.ClientIP != "" {
		ip := net.ParseIP(request.ClientIP)
		if ip == nil || !common.IsIpInCIDRList(ip, limits) {
			return nil, model.AsyncImageBill{}, errors.New("client address is outside Token permissions")
		}
	}
	var user model.User
	userQuery := model.DB.WithContext(ctx).Where("id = ?", task.UserId)
	if accepted {
		userQuery = userQuery.Unscoped()
	} else {
		userQuery = userQuery.Where("status = ?", common.UserStatusEnabled)
	}
	if err := userQuery.Take(&user).Error; err != nil {
		return nil, model.AsyncImageBill{}, err
	}
	limit := int64(dto.MaxImageN) * cfg.DownloadMaxBytes * 2
	if extendedResolution {
		limit = resultCfg.DownloadMaxBytes*2 + 1<<20
	}
	if request.UsesImageLayering() {
		limit = min(int64(dto.MaxImageLayerResults)*resultCfg.DownloadMaxBytes*2+1<<20, 128<<20)
		request.Platform = "gemini"
	}
	writer := &asyncImageResponseWriter{Headers: make(http.Header), Limit: limit}
	c, _ := gin.CreateTestContext(writer)
	c.Set("async_image_response_limit", limit)
	c.Set("async_image_execution", true)
	c.Set("async_image_resume_task", task.UpstreamTaskId)
	c.Set(contextKeyUpstreamAsyncOperation, dto.UpstreamAsyncOperationGenerate)
	if strings.Contains(request.SourcePath, "/images/edits") {
		c.Set(contextKeyUpstreamAsyncOperation, dto.UpstreamAsyncOperationEdit)
	}
	c.Set("async_image_upstream_job", func(id string) error {
		return recordAsyncImageUpstreamJob(ctx, &task, id)
	})
	if task.ExecutionProtocol == "openai_images" || upscale {
		request.Platform = "openai"
	}
	if task.ExecutionProtocol == "gemini_native" && request.Platform != "gemini" {
		request.Platform = "gemini"
	}
	if task.ExecutionProtocol == "gemini_native" {
		c.Set(contextKeyUpstreamAsyncOperation, dto.UpstreamAsyncOperationGenerate)
	}
	upstreamPath := "/v1/images/generations"
	tianyue := channel.Type == constant.ChannelTypeNewAPI && channel.GetSetting().TianyueMediaCompatibility
	if tianyue {
		c.Set(contextKeyUpstreamAsyncOperation, dto.UpstreamAsyncOperationGenerate)
	}
	if request.Kind == "image_to_image" && !tianyue && !(service.ImageChannelCapability(*channel, request.Model).ReferenceField != "" && request.Dialect == "async") {
		upstreamPath = "/v1/images/edits"
	}
	if request.Platform == "gemini" {
		upstreamPath = "/v1beta/models/" + request.Model + ":generateContent"
	}
	c.Request, _ = http.NewRequestWithContext(ctx, http.MethodPost, upstreamPath, nil)
	c.Request.Header.Set("Content-Type", "application/json")
	base := model.UserBase{Id: user.Id, Group: user.Group, Quota: user.Quota, Status: user.Status, Username: user.Username, Email: user.Email, Setting: user.Setting}
	base.WriteContext(c)
	if err := middleware.SetupContextForToken(c, &token); err != nil {
		return nil, model.AsyncImageBill{}, err
	}
	common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, task.Group)
	common.SetContextKey(c, constant.ContextKeyTokenGroup, task.Group)
	if err := middleware.SetupContextForSelectedChannel(c, channel, request.Model); err != nil {
		return nil, model.AsyncImageBill{}, err
	}
	if completion := request.Completion; completion != nil {
		var info *relaycommon.RelayInfo
		if request.Platform == "openai" {
			info = relaycommon.GenRelayInfoImage(c, nil)
		} else {
			info = relaycommon.GenRelayInfoGemini(c, nil)
		}
		info.InitChannelMeta(c)
		info.ImageMixedBilling = request.MixedRouting != nil
		info.UpstreamModelName, info.BillingModelName = completion.UpstreamModel, completion.BillingModel
		info.PriceData = completion.Billing.Price
		for key, ratio := range completion.Billing.Ratios {
			info.PriceData.AddOtherRatio(key, ratio)
		}
		info.TieredBillingSnapshot, info.QuotaClamp, info.ImageQuotaBeforeGroup = completion.Billing.Tiered, completion.Billing.Clamp, completion.Billing.ImageQuotaBeforeGroup
		if request.Reservation == nil {
			var err error
			request.Reservation, err = model.GetAsyncImageReservation(postprocessCtx, task)
			if err != nil {
				return nil, model.AsyncImageBill{}, err
			}
		}
		if request.Reservation == nil {
			return nil, model.AsyncImageBill{}, errors.New("completed upstream image request is missing its billing reservation")
		}
		funding := model.ImageFundingSelection{Source: request.Reservation.FundingSource, SubscriptionId: request.Reservation.SubscriptionId}
		return finalizeAsyncImageCompletion(postprocessCtx, c, task, info, request, *completion, resultCfg, funding, downloadHuahuo)
	}
	if request.MixedRouting != nil || extendedResolution || len(channel.GetSetting().ImageResolutionModelMapping[request.Model]) > 0 {
		mapped := &relaycommon.RelayInfo{OriginModelName: request.Model, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: request.Model}}
		if err := helper.ModelMappedHelper(c, mapped, nil); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		c.Set(asyncImageResolutionModelContextKey, mapped.UpstreamModelName)
	}
	var parsed dto.Request
	var nativeBody []byte
	var submitImageURLs []string
	executionRequest := request
	remoteReferences, localReferences := false, false
	geminiReferenceFallbackEligible := false
	referenceCfg := cfg
	if channelLimit := channel.GetSetting().ImageMaxReferenceBytes; channelLimit != nil && *channelLimit > 0 {
		referenceCfg.DownloadMaxBytes = min(referenceCfg.DownloadMaxBytes, *channelLimit)
	}
	if upscale {
		parsed = &dto.ImageRequest{Model: request.Model, N: common.GetPointer(uint(1))}
		nativeBody = []byte("{}")
		if !accepted && !service.ImageChannelCapability(*channel, request.Model).Upscale {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: "The selected channel does not support image upscaling"}
		}
		if request.ReferenceTransportUsed != nil {
			*request.ReferenceTransportUsed = "local"
			if request.InputFormat == "json" && len(request.UpscaleInput) == 0 {
				*request.ReferenceTransportUsed = "remote"
			}
		}
	} else if request.Platform == "openai" {
		if channel.Type == constant.ChannelTypeOpenAI {
			baseURL, err := url.Parse(channel.GetBaseURL())
			if err == nil && strings.EqualFold(baseURL.Hostname(), "api.openai.com") {
				// OpenAI Images takes the normalized size. Keep the gateway
				// dimensions on the task for billing, templates, and retries.
				request.Native = maps.Clone(request.Native)
				delete(request.Native, "aspect_ratio")
				delete(request.Native, "ratio")
				delete(request.Native, "resolution")
			}
		}
		var images []map[string]string
		mode := service.ImageChannelReferenceTransport(*channel, request.Platform, task.ReferenceRetryCount, cfg)
		referenceIndex := 0
		for partIndex, part := range request.Parts {
			if accepted {
				break
			}
			if part.Type != "image_url" && part.Type != "mask" {
				continue
			}
			referenceIndex++
			if tianyue && part.Type == "mask" {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: "TianYue image generation does not support masks", HTTPStatus: http.StatusBadRequest}
			}
			reference := part.URL
			bound, err := service.IsBoundImageReference(ctx, task.TokenId, reference)
			if err != nil {
				return nil, model.AsyncImageBill{}, service.NewImageReferenceFailure(referenceIndex, err)
			}
			if bound || part.LocalURL != "" || mode == "local" || strings.HasPrefix(strings.ToLower(reference), "data:") {
				image, err := resolveAsyncImageReference(ctx, task.TokenId, part, referenceCfg)
				if err != nil {
					return nil, model.AsyncImageBill{}, service.NewImageReferenceFailure(referenceIndex, err)
				}
				reference = image.DataURL()
				if tianyue {
					reference, err = service.TianyueImageReferenceURL(task, partIndex, cfg)
					if err != nil {
						return nil, model.AsyncImageBill{}, service.NewImageReferenceFailure(referenceIndex, err)
					}
				}
				localReferences = true
			} else {
				remoteReferences = true
			}
			if part.Type == "mask" {
				mask, err := common.Marshal(map[string]string{"image_url": reference})
				if err != nil {
					return nil, model.AsyncImageBill{}, err
				}
				request.Native["mask"] = mask
				continue
			}
			submitImageURLs = append(submitImageURLs, reference)
			images = append(images, map[string]string{"image_url": reference})
		}
		if len(images) > 0 {
			capability := service.ImageChannelCapability(*channel, request.Model)
			if tianyue || capability.ReferenceField != "" && request.Dialect == "async" {
				urls := make([]string, 0, len(images))
				for _, image := range images {
					urls = append(urls, image["image_url"])
				}
				data, err := common.Marshal(urls)
				if err != nil {
					return nil, model.AsyncImageBill{}, err
				}
				delete(request.Native, "images")
				field := capability.ReferenceField
				if tianyue {
					field = "images"
				}
				request.Native[field] = data
			} else {
				data, err := common.Marshal(images)
				if err != nil {
					return nil, model.AsyncImageBill{}, err
				}
				request.Native["images"] = data
			}
		}
		if tianyue && !accepted {
			var err error
			request.Native, err = service.TianyueImageRequest(request, submitImageURLs)
			if err != nil {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
			}
		}
		var err error
		nativeBody, err = common.Marshal(request.Native)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		imageRequest := &dto.ImageRequest{}
		if err := common.Unmarshal(nativeBody, imageRequest); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		if raw, ok := request.Native["parameters"]; ok {
			parameters := &dto.ImageBillingParameters{}
			if err := common.Unmarshal(raw, parameters); err != nil {
				return nil, model.AsyncImageBill{}, fmt.Errorf("invalid image billing parameters: %w", err)
			}
			imageRequest.BillingParameters = parameters
		}
		parsed = imageRequest
	} else {
		if request.MixedRouting != nil && !request.UsesImageLayering() {
			var err error
			executionRequest, err = service.NormalizeMixedGeminiImageRequest(request)
			if err != nil {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
			}
		}
		referenceCfg.GeminiReferenceMode = service.ImageChannelReferenceTransport(*channel, request.Platform, 0, cfg)
		if request.UsesImageLayering() && channel.GetSetting().ImageLayering != nil && channel.GetSetting().ImageLayering.Protocol != dto.ImageLayeringYottsuno {
			referenceCfg.GeminiReferenceMode = "local"
		}
		var parts []dto.GeminiPart
		if !accepted {
			var err error
			parts, err = buildGeminiAsyncImageParts(ctx, task, executionRequest, referenceCfg)
			if err != nil {
				return nil, model.AsyncImageBill{}, err
			}
		}
		geminiReferenceFallbackEligible = referenceCfg.GeminiReferenceMode == "passthrough_fallback_local" && task.ReferenceRetryCount == 0 && slices.ContainsFunc(parts, func(part dto.GeminiPart) bool {
			return part.FileData != nil
		})
		for _, part := range parts {
			if part.FileData != nil {
				remoteReferences = true
				submitImageURLs = append(submitImageURLs, part.FileData.FileUri)
			} else if part.InlineData != nil {
				localReferences = true
				submitImageURLs = append(submitImageURLs, "data:"+part.InlineData.MimeType+";base64,"+part.InlineData.Data)
			}
		}
		imageConfig := map[string]string{}
		if executionRequest.Resolution != "" {
			imageConfig["imageSize"] = executionRequest.Resolution
		}
		if executionRequest.AspectRatio != "" {
			imageConfig["aspectRatio"] = executionRequest.AspectRatio
		}
		config, err := common.Marshal(imageConfig)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		geminiRequest := &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{{Role: "user", Parts: parts}}, GenerationConfig: dto.GeminiChatGenerationConfig{ResponseModalities: []string{"TEXT", "IMAGE"}, ImageConfig: config}}
		parsed = geminiRequest
		nativeBody, err = common.Marshal(geminiRequest)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
	}
	submitSource, err := asyncImageSubmitSource(executionRequest, nativeBody, submitImageURLs)
	if err != nil {
		return nil, model.AsyncImageBill{}, err
	}
	if request.ReferenceTransportUsed != nil && !upscale {
		switch {
		case remoteReferences && localReferences:
			*request.ReferenceTransportUsed = "mixed"
		case remoteReferences:
			*request.ReferenceTransportUsed = "remote"
		case localReferences:
			*request.ReferenceTransportUsed = "local"
		}
	}
	c.Set(contextKeyUpstreamAsyncSubmitSource, submitSource)
	contentType := "application/json"
	editFormat := service.ImageChannelCapability(*channel, request.Model).EditFormat
	if editFormat == "" && upstreamPath == "/v1/images/edits" {
		// Retain uploaded-file requests for compatible providers that support
		// multipart edits but do not implement JSON image references.
		editFormat = request.InputFormat
	}
	if request.Platform == "openai" && request.Kind == "image_to_image" && editFormat == "multipart" && !tianyue && !accepted {
		var encoded bytes.Buffer
		form := multipart.NewWriter(&encoded)
		for key, raw := range request.Native {
			if key == "images" || key == "mask" {
				continue
			}
			var value string
			if common.Unmarshal(raw, &value) != nil {
				value = string(raw)
			}
			if key == "model" && c.GetString(asyncImageResolutionModelContextKey) != "" {
				value = c.GetString(asyncImageResolutionModelContextKey)
			}
			if err := form.WriteField(key, value); err != nil {
				return nil, model.AsyncImageBill{}, err
			}
		}
		referenceIndex := 0
		for index, part := range request.Parts {
			if part.Type != "image_url" && part.Type != "mask" {
				continue
			}
			referenceIndex++
			image, err := resolveAsyncImageReference(ctx, task.TokenId, part, referenceCfg)
			if err != nil {
				return nil, model.AsyncImageBill{}, service.NewImageReferenceFailure(referenceIndex, err)
			}
			field := "image[]"
			if part.Type == "mask" {
				field = "mask"
			}
			header := make(textproto.MIMEHeader)
			header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{
				"name": field, "filename": fmt.Sprintf("reference-%d.%s", index, strings.TrimPrefix(image.ContentType, "image/")),
			}))
			header.Set("Content-Type", image.ContentType)
			output, err := form.CreatePart(header)
			if err != nil {
				return nil, model.AsyncImageBill{}, err
			}
			if _, err := output.Write(image.Data); err != nil {
				return nil, model.AsyncImageBill{}, err
			}
		}
		if err := form.Close(); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		nativeBody, contentType = encoded.Bytes(), form.FormDataContentType()
		if request.ReferenceTransportUsed != nil && referenceIndex > 0 {
			*request.ReferenceTransportUsed = "local"
		}
	}
	c.Request.Header.Set("Content-Type", contentType)
	c.Request.Body = io.NopCloser(bytes.NewReader(nativeBody))
	c.Request.ContentLength = int64(len(nativeBody))
	storage, err := common.CreateBodyStorage(nativeBody)
	if err != nil {
		return nil, model.AsyncImageBill{}, err
	}
	defer storage.Close()
	c.Set(common.KeyBodyStorage, storage)
	var info *relaycommon.RelayInfo
	if request.Platform == "openai" {
		info = relaycommon.GenRelayInfoImage(c, parsed)
	} else {
		info = relaycommon.GenRelayInfoGemini(c, parsed)
	}
	info.InitChannelMeta(c)
	info.ImageMixedBilling = request.MixedRouting != nil
	billingRequest := request
	if request.MixedRouting != nil {
		billingRequest.Platform = "openai"
	}
	facts := service.ImageBillingSpecifications(billingRequest, []service.ImageBytes{{Width: 1024, Height: 1024}})[0]
	encodedFacts, err := common.Marshal(facts)
	if err != nil {
		return nil, model.AsyncImageBill{}, err
	}
	info.BillingRequestInput = &billingexpr.RequestInput{Body: encodedFacts}
	c.Set("async_image_billing_facts", facts)
	meta := parsed.GetTokenCountMeta()
	estimated, err := service.EstimateRequestToken(c, meta, info)
	if err != nil {
		return nil, model.AsyncImageBill{}, err
	}
	info.SetEstimatePromptTokens(estimated)
	price := info.PriceData
	if upscale && (request.Billing == nil || request.Billing.Tiered == nil ||
		request.Billing.Tiered.EstimatedBillingUnit != billingexpr.BillingUnitRequest) {
		return nil, model.AsyncImageBill{}, errors.New("image upscale task is missing its frozen price")
	}
	if request.UsesImageLayering() && (request.Billing == nil || request.Billing.ImageLayerPricing == nil || request.Billing.Tiered == nil || request.Billing.Tiered.EstimatedBillingUnit != billingexpr.BillingUnitRequest) {
		return nil, model.AsyncImageBill{}, errors.New("layered image task is missing its frozen price")
	}
	if request.Billing != nil {
		price = request.Billing.Price
		for key, ratio := range request.Billing.Ratios {
			price.AddOtherRatio(key, ratio)
		}
		info.TieredBillingSnapshot, info.QuotaClamp, info.ImageQuotaBeforeGroup = request.Billing.Tiered, request.Billing.Clamp, request.Billing.ImageQuotaBeforeGroup
	} else {
		var err error
		price, err = helper.ModelPriceHelper(c, info, estimated, meta)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
	}
	info.PriceData = price
	var funding model.ImageFundingSelection
	if request.Reservation != nil {
		funding = model.ImageFundingSelection{Source: request.Reservation.FundingSource, SubscriptionId: request.Reservation.SubscriptionId}
	} else {
		funding, err = model.SelectImageFunding(ctx, user.Id, price.QuotaToPreConsume, user.GetSetting().BillingPreference)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		if !token.UnlimitedQuota && token.RemainQuota < price.QuotaToPreConsume {
			return nil, model.AsyncImageBill{}, model.ErrImageInsufficientQuota
		}
	}
	var usage *dto.Usage
	dispatched := false
	upstreamBeforeInvoke := func() error {
		if request.ReferenceTransportUsed != nil && *request.ReferenceTransportUsed != "" {
			profile, custom := info.ChannelOtherSettings.UpstreamAsync.Match(dto.UpstreamAsyncMediaImage, info.UpstreamModelName, upstreamAsyncImageOperation(c))
			if len(info.ParamOverride) > 0 || custom && profile.Submit.Request != nil && profile.Submit.Request.Body != nil {
				// Arbitrary administrator templates can replace reference fields.
				// Do not infer transmitted transport from the prepared source.
				*request.ReferenceTransportUsed = "unknown"
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := model.ReserveAsyncImageQuota(ctx, task, info.PriceData.QuotaToPreConsume, funding); err != nil {
			return err
		}
		if err := beforeInvoke(); err != nil {
			return err
		}
		dispatched = true
		return nil
	}
	if request.UsesImageLayering() {
		result, err := executeAsyncImageLayering(c, info, &task, request, parsed.(*dto.GeminiChatRequest), limit, upstreamBeforeInvoke)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		if _, err := writer.Write(result); err != nil {
			return nil, model.AsyncImageBill{}, service.AsyncImageTransportFailure(err, task, true, nil)
		}
		usage = &dto.Usage{UsageSource: "upstream"}
	} else if upscale {
		if err := helper.ModelMappedHelper(c, info, parsed); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		resultURL, err := executeUpscaleUpstream(ctx, &task, &request, info, cfg, upstreamBeforeInvoke)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		_, _ = writer.Write([]byte("{}"))
		c.Set(contextKeyUpstreamAsyncImageURLs, []string{resultURL})
		c.Set(contextKeyUpstreamAsyncImageProfile, &upscaleDownloadProfile)
		usage = &dto.Usage{UsageSource: "upstream_async"}
	} else if huahuo {
		if err := helper.ModelMappedHelper(c, info, parsed); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		billing := service.MediaBillingSnapshot{Price: info.PriceData, Tiered: info.TieredBillingSnapshot}
		if err := validateMixedImageTokenUsage(&billing, dto.ImageCapability{}, nil); err != nil {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
		}
		resultURL, err := executeHuahuoImageRequest(ctx, task, request, *channel, info, submitImageURLs, upstreamBeforeInvoke)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		if task.UpstreamTaskId == "" {
			task.UpstreamTaskId = task.HuahuoImageRequestKey()
		}
		_, _ = writer.Write([]byte("{}"))
		c.Set(contextKeyUpstreamAsyncImageURLs, []string{resultURL})
		c.Set(contextKeyUpstreamAsyncImageProfile, &huahuoImageDownloadProfile)
		usage = &dto.Usage{UsageSource: "upstream_async"}
	} else if request.Platform == "openai" {
		result, apiErr := ExecuteImageRequest(c, info, false, upstreamBeforeInvoke)
		if apiErr != nil {
			var pending *service.AsyncImagePending
			if errors.As(apiErr, &pending) {
				return nil, model.AsyncImageBill{}, pending
			}
			var terminal *service.AsyncImageFailure
			if errors.As(apiErr, &terminal) {
				if terminal.UpstreamRequestID == "" {
					terminal.UpstreamRequestID = c.GetString(asyncImageUpstreamRequestIDContextKey)
				}
				if terminal.HTTPStatus == 0 {
					terminal.HTTPStatus = c.GetInt(asyncImageUpstreamStatusContextKey)
				}
				return nil, model.AsyncImageBill{}, terminal
			}
			if !dispatched && task.UpstreamTaskId == "" {
				// Local preparation and reservation errors retain their cause so
				// the worker can distinguish a missing cache from an uncertain debit.
				return nil, model.AsyncImageBill{}, apiErr
			}
			failure := service.ClassifyAsyncImageFailure(apiErr, apiErr.StatusCode)
			failure.RetryAfter = service.ImageRetryAfter(c.GetString("async_image_retry_after"), time.Now())
			upstreamHeaders := make(http.Header)
			upstreamHeaders.Set(common.UpstreamRequestIdKey, c.GetString(asyncImageUpstreamRequestIDContextKey))
			switch apiErr.GetErrorCode() {
			case types.ErrorCodeDoRequestFailed:
				failure = service.AsyncImageTransportFailure(apiErr, task, false, upstreamHeaders)
			case types.ErrorCodeReadResponseBodyFailed, types.ErrorCodeBadResponse, types.ErrorCodeBadResponseBody, types.ErrorCodeEmptyResponse:
				failure = service.AsyncImageTransportFailure(apiErr, task, true, upstreamHeaders)
			}
			if upstreamStatus := c.GetInt(asyncImageUpstreamStatusContextKey); upstreamStatus > 0 {
				failure.HTTPStatus = upstreamStatus
			}
			return nil, model.AsyncImageBill{}, failure
		}
		usage = result.Usage
	} else {
		if err := helper.ModelMappedHelper(c, info, parsed); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		adaptor := GetAdaptor(info.ApiType)
		if adaptor == nil {
			return nil, model.AsyncImageBill{}, errors.New("Gemini image adaptor is unavailable")
		}
		adaptor.Init(info)
		imageOperation := upstreamAsyncImageOperation(c)
		asyncProfile, hasAsyncProfile := info.ChannelOtherSettings.UpstreamAsync.Match(dto.UpstreamAsyncMediaImage, info.UpstreamModelName, imageOperation)
		converted, err := adaptor.ConvertGeminiRequest(c, info, parsed.(*dto.GeminiChatRequest))
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		body, err := common.Marshal(converted)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		if request.Dialect == "async" && request.MixedRouting == nil {
			var native map[string]common.RawMessage
			if err := common.Unmarshal(body, &native); err != nil {
				return nil, model.AsyncImageBill{}, err
			}
			for key, value := range request.Native {
				switch key {
				case "model", "prompt", "n", "size", "images", "mask", "quality", "output_format", "background", "response_format", "resolution", "aspect_ratio":
					continue
				}
				native[key] = value
			}
			body, err = common.Marshal(native)
			if err != nil {
				return nil, model.AsyncImageBill{}, err
			}
		}
		if len(info.ParamOverride) > 0 {
			body, err = relaycommon.ApplyParamOverrideWithRelayInfo(body, info)
			if err != nil {
				return nil, model.AsyncImageBill{}, err
			}
		}
		if err := validateAsyncImageResolutionModel(c, body, false); err != nil {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
		}
		if (request.MixedRouting != nil || extendedResolution) && !accepted {
			if err := validateMixedGeminiImageSubmission(body, executionRequest); err != nil {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		var submitRequest *http.Request
		if hasAsyncProfile && asyncProfile.Submit.Request != nil && task.UpstreamTaskId == "" {
			submitRequest, err = service.BuildUpstreamAsyncSubmitRequest(ctx, info.ChannelBaseUrl, asyncProfile, upstreamAsyncImageTemplateContext(info, ""), submitSource, bytes.NewReader(body), c.Request.Header.Get("Content-Type"))
			if err != nil {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
			}
			if asyncProfile.Submit.Request.Body != nil {
				if err := validateAsyncImageResolutionSubmitModel(c, submitRequest); err != nil {
					return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
				}
				if err := service.ValidateUpstreamAsyncImageSubmitCount(submitRequest, request.Count); err != nil {
					return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
				}
				if request.MixedRouting != nil || extendedResolution {
					reader, err := submitRequest.GetBody()
					if err != nil {
						return nil, model.AsyncImageBill{}, err
					}
					encoded, err := io.ReadAll(io.LimitReader(reader, (64<<20)+1))
					_ = reader.Close()
					if err != nil || len(encoded) > 64<<20 {
						return nil, model.AsyncImageBill{}, errors.New("Gemini image submit body exceeds the byte limit")
					}
					if err := validateMixedGeminiImageSubmission(encoded, executionRequest); err != nil {
						return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_request", Message: err.Error(), HTTPStatus: http.StatusBadRequest}
					}
				}
			}
		}
		if task.UpstreamTaskId == "" {
			if err := upstreamBeforeInvoke(); err != nil {
				return nil, model.AsyncImageBill{}, err
			}
		}
		var response any
		if hasAsyncProfile && task.UpstreamTaskId != "" {
			response, err = service.PollUpstreamAsync(c.Request.Context(), info.ChannelBaseUrl, info.ChannelSetting.Proxy, asyncProfile, upstreamAsyncImageTemplateContext(info, task.UpstreamTaskId))
		} else if submitRequest != nil {
			wasStream := info.IsStream
			info.IsStream = false
			response, err = relaychannel.DoRequest(c, submitRequest, info)
			info.IsStream = wasStream
		} else {
			response, err = adaptor.DoRequest(c, info, bytes.NewReader(body))
		}
		if err != nil {
			return nil, model.AsyncImageBill{}, service.AsyncImageTransportFailure(err, task, false, nil)
		}
		httpResponse, ok := response.(*http.Response)
		if !ok || httpResponse == nil {
			return nil, model.AsyncImageBill{}, service.AsyncImageTransportFailure(errors.New("upstream response is missing"), task, true, nil)
		}
		httpResponse.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(httpResponse.Body, limit+1), httpResponse.Body}
		if (!hasAsyncProfile && httpResponse.StatusCode != http.StatusOK) || (hasAsyncProfile && (httpResponse.StatusCode < http.StatusOK || httpResponse.StatusCode >= http.StatusMultipleChoices)) {
			failure := service.ClassifyGeminiAsyncImageHTTPFailure(ctx, httpResponse)
			if geminiReferenceFallbackEligible && task.RetryCount < cfg.TotalRetries && service.ShouldFallbackGeminiReferenceTransport(failure) {
				failure.ReferenceTransportFallback = true
			}
			return nil, model.AsyncImageBill{}, failure
		}
		if hasAsyncProfile {
			dynamicUsage, dynamicErr := handleUpstreamAsyncImageResponse(c, info, httpResponse, asyncProfile)
			if dynamicErr != nil {
				var pending *service.AsyncImagePending
				if errors.As(dynamicErr, &pending) {
					return nil, model.AsyncImageBill{}, pending
				}
				var failure *service.AsyncImageFailure
				if errors.As(dynamicErr, &failure) {
					if failure.UpstreamRequestID == "" {
						failure.UpstreamRequestID = service.AsyncImageResponseRequestID(httpResponse.Header)
					}
					if failure.HTTPStatus == 0 {
						failure.HTTPStatus = httpResponse.StatusCode
					}
					return nil, model.AsyncImageBill{}, failure
				}
				return nil, model.AsyncImageBill{}, dynamicErr
			}
			usage = dynamicUsage
		} else {
			value, apiErr := adaptor.DoResponse(c, httpResponse, info)
			if apiErr != nil {
				// HTTP 200 already followed a dispatched generation. A response read
				// or conversion failure cannot prove the request was not executed.
				failure := service.AsyncImageTransportFailure(apiErr, task, true, httpResponse.Header)
				failure.HTTPStatus = httpResponse.StatusCode
				return nil, model.AsyncImageBill{}, failure
			}
			usage, ok = value.(*dto.Usage)
			if !ok {
				return nil, model.AsyncImageBill{}, errors.New("Gemini usage is missing")
			}
			if request.MixedRouting != nil {
				// The general Gemini relay can estimate missing usage. Mixed
				// settlement instead captures exactly what this response reported.
				metadata := gjson.GetBytes(writer.Body.Bytes(), "usageMetadata")
				fields := make(map[string]bool)
				for target, name := range map[string]string{
					"prompt_tokens": "promptTokenCount", "completion_tokens": "candidatesTokenCount", "prompt_tokens_details.cached_tokens": "cachedContentTokenCount",
				} {
					value := metadata.Get(name)
					fields[target] = value.Exists() && value.Type == gjson.Number
				}
				for name, prefix := range map[string]string{"promptTokensDetails": "prompt_tokens_details.", "candidatesTokensDetails": "completion_tokens_details."} {
					for _, detail := range metadata.Get(name).Array() {
						modality, count := strings.ToUpper(detail.Get("modality").String()), detail.Get("tokenCount")
						if count.Type != gjson.Number {
							continue
						}
						switch modality {
						case "IMAGE":
							fields[prefix+"image_tokens"] = true
						case "AUDIO":
							fields[prefix+"audio_tokens"] = true
						}
					}
				}
				usage = &dto.Usage{}
				var actual dto.GeminiUsageMetadata
				if metadata.IsObject() && common.Unmarshal([]byte(metadata.Raw), &actual) == nil {
					counts := []int{actual.PromptTokenCount, actual.ToolUsePromptTokenCount, actual.CandidatesTokenCount, actual.ThoughtsTokenCount, actual.TotalTokenCount, actual.CachedContentTokenCount}
					for _, details := range [][]dto.GeminiPromptTokensDetails{actual.PromptTokensDetails, actual.ToolUsePromptTokensDetails, actual.CandidatesTokensDetails} {
						for _, detail := range details {
							counts = append(counts, detail.TokenCount)
						}
					}
					valid := true
					for _, count := range counts {
						valid = valid && count >= 0 && count <= common.MaxQuota
					}
					// Bound every aggregate before the canonical DTO adds its axes.
					valid = valid && actual.ToolUsePromptTokenCount <= common.MaxQuota-actual.PromptTokenCount && actual.ThoughtsTokenCount <= common.MaxQuota-actual.CandidatesTokenCount
					totals := make(map[string]int)
					for i, details := range [][]dto.GeminiPromptTokensDetails{actual.PromptTokensDetails, actual.ToolUsePromptTokensDetails, actual.CandidatesTokensDetails} {
						for _, detail := range details {
							axis := "input:" + strings.ToUpper(strings.TrimSpace(detail.Modality))
							if i == 2 {
								axis = "output:" + strings.ToUpper(strings.TrimSpace(detail.Modality))
							}
							if detail.TokenCount < 0 || detail.TokenCount > common.MaxQuota-totals[axis] {
								valid = false
								continue
							}
							totals[axis] += detail.TokenCount
						}
					}
					if !valid {
						actual = dto.GeminiUsageMetadata{}
						fields = map[string]bool{"invalid_upstream_usage": true}
					} else if fields["prompt_tokens"] && fields["completion_tokens"] {
						// Explicit zero output must not become total-minus-prompt or
						// a local text/image estimate during canonical settlement.
						input := actual.PromptTokenCount + actual.ToolUsePromptTokenCount
						output := actual.CandidatesTokenCount + actual.ThoughtsTokenCount
						if output > common.MaxQuota-input {
							actual = dto.GeminiUsageMetadata{}
							fields = map[string]bool{"invalid_upstream_usage": true}
						} else {
							actual.TotalTokenCount = input + output
						}
					}
					if canonical, valid := dto.NewGeminiChatBillingUsage(&actual).CanonicalUsage(); valid {
						usage = canonical
					}
				} else {
					// Keep explicit absence through usage_fields,omitempty so a
					// recovered receipt cannot skip the same billing requirement.
					fields = map[string]bool{"prompt_tokens": false, "completion_tokens": false}
				}
				c.Set(contextKeyUpstreamAsyncUsageFields, fields)
			}
		}
	}
	billingBody := nativeBody
	if request.MixedRouting != nil || upscale || request.UsesImageLayering() {
		billingBody = encodedFacts
	}
	completion := service.AsyncImageCompletion{
		EvaluatedAt: time.Now(),
		Body:        writer.Body.Bytes(), Usage: usage,
		Billing:     service.MediaBillingSnapshot{Price: info.PriceData, Ratios: info.PriceData.OtherRatios(), Tiered: info.TieredBillingSnapshot, Clamp: info.QuotaClamp, ImageQuotaBeforeGroup: info.ImageQuotaBeforeGroup},
		BillingBody: billingBody, UpstreamModel: info.UpstreamModelName, BillingModel: info.GetBillingModelName(),
	}
	if fields, exists := c.Get(contextKeyUpstreamAsyncUsageFields); exists {
		completion.UsageFields, _ = fields.(map[string]bool)
	}
	if tianyue {
		if _, dynamic := c.Get(contextKeyUpstreamAsyncImageURLs); !dynamic {
			var response struct {
				Data []struct {
					URL string `json:"url"`
				} `json:"data"`
			}
			if common.Unmarshal(completion.Body, &response) == nil && len(response.Data) > 0 {
				urls := make([]string, 0, len(response.Data))
				for _, item := range response.Data {
					if item.URL == "" {
						urls = nil
						break
					}
					resultURL := item.URL
					if strings.HasPrefix(resultURL, "/") && !strings.HasPrefix(resultURL, "//") {
						base, baseErr := url.Parse(strings.TrimRight(info.ChannelBaseUrl, "/") + "/")
						parsed, parseErr := url.Parse(resultURL)
						if baseErr == nil && parseErr == nil {
							resultURL = base.ResolveReference(parsed).String()
						}
					}
					urls = append(urls, resultURL)
				}
				if len(urls) > 0 {
					c.Set(contextKeyUpstreamAsyncImageURLs, urls)
					c.Set(contextKeyUpstreamAsyncImageProfile, &dto.UpstreamAsyncProfile{ID: "tianyue-sync-image", MediaType: dto.UpstreamAsyncMediaImage, Poll: dto.UpstreamAsyncPoll{Response: dto.UpstreamAsyncPollResponse{DownloadHeaders: map[string]string{"Authorization": "Bearer {api_key}"}}}})
				}
			}
		}
	}
	if task.UpstreamSucceededAt > 0 {
		completion.EvaluatedAt = time.Unix(task.UpstreamSucceededAt, 0)
	}
	if rawURLs, exists := c.Get(contextKeyUpstreamAsyncImageURLs); exists {
		urls, valid := rawURLs.([]string)
		profileValue, profileExists := c.Get(contextKeyUpstreamAsyncImageProfile)
		profile, profileValid := profileValue.(*dto.UpstreamAsyncProfile)
		if !valid || !profileExists || !profileValid {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed", Message: "Upstream image result metadata is invalid"}
		}
		completion.URLs, completion.Profile = append([]string(nil), urls...), profile
	}
	postprocessCtx, cancelPostprocess := context.WithTimeout(postprocessParent, time.Duration(max(1, cfg.UploadTimeout, resultCfg.DownloadTimeout))*time.Second)
	defer cancelPostprocess()
	if err := service.PersistAsyncImageCompletion(postprocessCtx, &task, request, completion); err != nil {
		if errors.Is(err, service.ErrAsyncImageCompletionTooLarge) {
			common.SysLog("async image completion exceeds its durable checkpoint limit: " + task.TaskId)
			output, bill, finalizeErr := finalizeAsyncImageCompletion(postprocessCtx, c, task, info, request, completion, resultCfg, funding, downloadHuahuo)
			if finalizeErr != nil {
				// No response was saved. A local failure cannot authorize another
				// generation; a known provider job can still be queried in place.
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 608, InternalCode: "completion_unpersisted", Message: "Accepted image output could not finish local processing", ExecutionUnknown: true}
			}
			return output, bill, nil
		}
		return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 608, InternalCode: "completion_persist_failed", Message: "Upstream image completion could not be durably persisted", ExecutionUnknown: true}
	}
	return finalizeAsyncImageCompletion(postprocessCtx, c, task, info, request, completion, resultCfg, funding, downloadHuahuo)
}

// finalizeAsyncImageCompletion consumes durable upstream evidence and never
// crosses the submission barrier, including after a worker restart.
func finalizeAsyncImageCompletion(ctx context.Context, c *gin.Context, task model.AsyncImageTask, info *relaycommon.RelayInfo, request service.AsyncImageRequest, completion service.AsyncImageCompletion, cfg service.ImageRuntimeConfig, funding model.ImageFundingSelection, downloadHuahuo huahuoImageDownloader) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
	c.Request = c.Request.WithContext(ctx)
	if request.UsesImageLayering() {
		cfg.ConvertAsyncPNGToJPEG = false
		cfg.LayeredSVGOutput = request.OutputMode == dto.ImageOutputSVGLayers
	}
	if request.Kind == service.AsyncImageKindUpscale {
		cfg.DownloadMaxPixels = service.UpscaleMaxPixels
		cfg.ConvertAsyncPNGToJPEG = false
	}
	if cfg.ConvertAsyncPNGToJPEG {
		// Preserve any format chosen by the request or required by its protocol.
		_, hasOutputFormat := request.Native["output_format"]
		var background string
		if raw, ok := request.Native["background"]; ok {
			_ = common.Unmarshal(raw, &background)
		}
		cfg.ConvertAsyncPNGToJPEG = !hasOutputFormat && !strings.EqualFold(strings.TrimSpace(background), "transparent")
	}
	if request.MixedRouting != nil && completion.UsageFields != nil {
		if completion.UsageFields["invalid_upstream_usage"] {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "billing_usage_missing", Message: "Upstream image task reported invalid token usage"}
		}
		// Validate only the captured price's required fields. Optional cache
		// breakdowns may be absent; known historical checkpoints have no such
		// presence evidence and retain their existing recovery behavior.
		profile := dto.UpstreamAsyncProfile{}
		if completion.Profile != nil {
			profile = *completion.Profile
		}
		profile.Poll.Response.UsagePaths = make(map[string]string)
		for target, reported := range completion.UsageFields {
			if reported {
				profile.Poll.Response.UsagePaths[target] = "reported"
			}
		}
		if err := validateMixedImageTokenUsage(&completion.Billing, dto.ImageCapability{}, &profile); err != nil {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "billing_usage_missing", Message: err.Error()}
		}
	}
	var images []service.ImageBytes
	var upstreamURLs []string
	var err error
	billingRequest := request
	if request.MixedRouting != nil {
		billingRequest.Platform = "openai"
	}
	tianyueResult := request.Kind != service.AsyncImageKindUpscale && (info.ChannelType == constant.ChannelTypeTabTab || info.ChannelType == constant.ChannelTypeNewAPI && info.ChannelSetting.TianyueMediaCompatibility)
	template := upstreamAsyncImageTemplateContext(info, task.UpstreamTaskId)
	preferUpstream := info.ChannelOtherSettings.PreferUpstreamAsyncResult
	if preferUpstream && !request.UsesImageLayering() && (task.UpstreamTaskId != "" || task.UpstreamSucceededAt > 0) {
		reason := "Upstream result does not provide eligible media links"
		if !service.AsyncImageCanBillWithoutOutputSize(billingRequest, info.TieredBillingSnapshot) {
			reason = "This image operation or its pricing requires local output validation"
		} else {
			urls := completion.URLs
			if completion.Profile == nil {
				urls, _ = imageOutputReferences(completion.Body, request.Platform, dto.MaxImageN)
			}
			if len(urls) > 0 && len(urls) <= request.Count && len(urls) <= dto.MaxImageN {
				upstreamURLs, err = resolveAsyncImageResultURLs(ctx, urls, completion.Profile, info, template, tianyueResult)
				if err != nil {
					reason = err.Error()
				}
			}
		}
		if len(upstreamURLs) == 0 {
			if err := model.RecordAsyncImageResultDeliveryFallback(ctx, task, reason); err != nil {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "result_record_failed", Message: "Image delivery decision could not be recorded"}
			}
		}
		err = nil
	}
	if len(upstreamURLs) > 0 {
		if completion.Profile != nil {
			c.Set(contextKeyUpstreamAsyncImageProfile, completion.Profile)
		}
		if err := model.RecordAsyncImageUpstreamResult(ctx, task, upstreamURLs); err != nil {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "result_record_failed", Message: "Upstream image result could not be recorded"}
		}
		images = make([]service.ImageBytes, len(upstreamURLs))
		c.Set("async_image_result_source", "upstream")
	} else if completion.Profile != nil && completion.Profile.ID == constant.HuahuoImagePluginKey && info.ChannelType == constant.ChannelTypeTaskPlugin && info.ChannelSetting.TaskPluginKey == constant.HuahuoImagePluginKey {
		if len(completion.URLs) != 1 {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed", Message: "Huahuo image result is missing"}
		}
		image, downloadErr := downloadHuahuo(ctx, completion.URLs[0], cfg)
		if errors.Is(downloadErr, service.ErrHuahuoImageResultURLExpired) && task.UpstreamTaskId != "" {
			resultURL, pollErr := executeHuahuoImageRequest(ctx, task, request, model.Channel{}, info, nil, nil)
			if pollErr != nil || resultURL == completion.URLs[0] {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "result_download_failed", Message: "Huahuo image delivery URL could not be refreshed"}
			}
			completion.URLs = []string{resultURL}
			if persistErr := service.PersistAsyncImageCompletion(ctx, &task, request, completion); persistErr != nil {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "result_download_failed", Message: "Refreshed Huahuo image URL could not be saved"}
			}
			image, downloadErr = downloadHuahuo(ctx, resultURL, cfg)
		}
		if errors.Is(downloadErr, service.ErrHuahuoImageResultURLExpired) {
			downloadErr = service.ErrUpstreamAsyncImageTransport
		}
		if downloadErr == nil {
			images = []service.ImageBytes{image}
		}
		err = downloadErr
	} else if profile := completion.Profile; profile != nil {
		urls := completion.URLs
		c.Set(contextKeyUpstreamAsyncImageProfile, profile)
		c.Set(contextKeyUpstreamAsyncImageURLs, urls)
		publicURLs := make([]string, 0, len(urls))
		if request.Kind != service.AsyncImageKindUpscale && len(profile.Poll.Response.DownloadHeaders) == 0 {
			for _, resultURL := range urls {
				if !service.PublicUpstreamAsyncResultURL(resultURL) {
					publicURLs = nil
					break
				}
				publicURLs = append(publicURLs, resultURL)
			}
		}
		// A download profile can accompany a synchronous response. Provider job
		// milestones apply only when the provider returned a job ID.
		if task.UpstreamTaskId != "" {
			if err := model.RecordAsyncImageUpstreamResult(ctx, task, publicURLs); err != nil {
				return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "result_record_failed", Message: "Upstream image result could not be recorded"}
			}
		}
		download := service.DownloadUpstreamAsyncImages
		if tianyueResult {
			download = service.DownloadTianyueImages
		}
		images, err = download(ctx, urls, profile, info.ChannelBaseUrl, info.ChannelSetting.Proxy, template, cfg)
		if !preferUpstream && errors.Is(err, service.ErrUpstreamAsyncImageTransport) && len(publicURLs) == len(urls) &&
			(task.StorageRetryCount >= cfg.StorageRetries || task.TransientRetryCount >= cfg.TransientRetries || task.RetryCount >= cfg.TotalRetries) {
			upstreamURLs = publicURLs
			// Only quantity and the original request specification are known when
			// downloading fails. Do not invent output dimensions or token usage.
			images = make([]service.ImageBytes, len(upstreamURLs))
			c.Set("async_image_result_source", "upstream")
			err = nil
		}
	} else if request.UsesImageLayering() {
		download := service.DownloadAsyncImageOutput
		if profile := info.ChannelSetting.ImageLayering; profile != nil && profile.Protocol == dto.ImageLayeringYottsuno && info.ChannelSetting.Proxy != "" {
			download = func(ctx context.Context, reference string, cfg service.ImageRuntimeConfig) (service.ImageBytes, error) {
				return service.DownloadYottsunoLayeringResult(ctx, reference, info, cfg)
			}
		}
		images, err = extractImageOutputs(ctx, completion.Body, "gemini", cfg, dto.MaxImageLayerResults, download)
		if err == nil {
			err = service.ValidateLayeredImageResults(request.OutputMode, images)
		}
		for i := range images {
			images[i].SourceURL = ""
		}
	} else {
		images, err = ExtractAsyncImageOutputs(ctx, completion.Body, request.Platform, cfg)
	}
	if err != nil {
		return nil, model.AsyncImageBill{}, classifyAsyncImageOutputFailure(task, err)
	}
	if request.Kind == service.AsyncImageKindUpscale {
		if err := validateAsyncImageUpscaleOutput(request, images); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		images[0].SourceURL = ""
	}
	usage := completion.Usage
	if usage == nil {
		return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 607, Message: "Upstream usage is missing"}
	}
	info.BillingRequestInput = &billingexpr.RequestInput{Body: completion.BillingBody, ImageCount: common.GetPointer(len(images)), EvaluationTime: &completion.EvaluatedAt}
	if request.UsesImageLayering() {
		if request.Billing == nil || request.Billing.ImageLayerPricing == nil {
			return nil, model.AsyncImageBill{}, errors.New("layered image task is missing its frozen pricing inputs")
		}
		info.BillingRequestInput.Frozen = request.Billing.ImageLayerPricing
	}
	bill, err := service.FixAsyncImageBill(c, task, info, usage, images, billingRequest, funding)
	if err != nil {
		if _, dynamic := c.Get(contextKeyUpstreamAsyncImageProfile); dynamic && usage.TotalTokens == 0 && usage.PromptTokens == 0 && usage.CompletionTokens == 0 && usage.InputTokens == 0 && usage.OutputTokens == 0 {
			return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "billing_usage_missing", Message: "Upstream image task did not report required billing usage"}
		}
		return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 606, InternalCode: "bill_preparation_failed", Message: err.Error()}
	}
	if len(upstreamURLs) > 0 {
		return &service.AsyncImageOutput{UpstreamURLs: upstreamURLs}, bill, nil
	}
	return &service.AsyncImageOutput{Images: images}, bill, nil
}

func resolveAsyncImageResultURLs(ctx context.Context, urls []string, downloadProfile *dto.UpstreamAsyncProfile, info *relaycommon.RelayInfo, template service.UpstreamAsyncTemplateContext, tianyue bool) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, service.AsyncResultLinkTimeout)
	defer cancel()
	links := make([]string, 0, len(urls))
	for _, rawURL := range urls {
		profile := downloadProfile
		if tianyue {
			var err error
			profile, err = service.TianyueImageResultProfile(profile, rawURL, info.ChannelBaseUrl)
			if err != nil {
				return nil, errors.New("Upstream image result does not have an eligible link")
			}
		}
		headers, anonymous, err := service.BuildUpstreamAsyncDownloadHeaders(profile, rawURL, info.ChannelBaseUrl, template)
		if err != nil {
			return nil, errors.New("Upstream image result download requires an eligible link")
		}
		link, err := service.ResolveUpstreamAsyncResultURL(ctx, &relaychannel.TaskContentRequest{
			URL: rawURL, Method: http.MethodGet, Headers: headers, Credentialless: anonymous,
		}, info.ChannelBaseUrl, info.ChannelSetting.Proxy, info.ApiKey)
		if err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	return links, nil
}

func classifyAsyncImageOutputFailure(task model.AsyncImageTask, err error) *service.AsyncImageFailure {
	if (task.UpstreamTaskId != "" || task.UpstreamSucceededAt > 0) &&
		(errors.Is(err, service.ErrUpstreamAsyncImageTransport) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			err.Error() == "image reference download failed" || err.Error() == "image reference read failed" || strings.HasPrefix(err.Error(), "image reference returned HTTP 5")) {
		return &service.AsyncImageFailure{Code: 606, InternalCode: "result_download_failed", Message: "Upstream image result download was interrupted"}
	}
	return &service.AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed", Message: err.Error()}
}

func recordAsyncImageUpstreamJob(ctx context.Context, task *model.AsyncImageTask, id string) error {
	if id == "" || len(id) > 191 {
		return errors.New("invalid upstream image task id")
	}
	// Dispatch increments the task version through the worker's beforeInvoke
	// callback. Reload the leased row before recording the returned upstream ID.
	var current model.AsyncImageTask
	if err := model.DB.WithContext(ctx).Where("task_id = ? AND lease_token = ?", task.TaskId, task.LeaseToken).Take(&current).Error; err != nil {
		return err
	}
	if current.UpstreamTaskId == id {
		*task = current
		return nil
	}
	if current.UpstreamTaskId != "" {
		if current.RequestType != service.AsyncImageKindUpscale || current.UpstreamTaskId != task.UpstreamTaskId ||
			current.UpstreamTaskId != current.UpscaleSubmissionHandle() && current.UpstreamTaskId != current.UpscaleFallbackSubmissionHandle() {
			return model.ErrImageConflict
		}
	}
	if err := model.TransitionImageTask(ctx, current, map[string]any{"upstream_task_id": id}, "upstream_accepted", "", ""); err != nil {
		return err
	}
	return model.DB.WithContext(ctx).Where("task_id = ? AND lease_token = ?", task.TaskId, task.LeaseToken).Take(task).Error
}

// resolveAsyncImageReference applies the selected channel's effective input
// limit while retaining the field index added by NewImageReferenceFailure.
func resolveAsyncImageReference(ctx context.Context, tokenID int, part service.AsyncImageInputPart, cfg service.ImageRuntimeConfig) (service.ImageBytes, error) {
	image, err := service.ResolveAsyncImageInputPart(ctx, tokenID, part, cfg)
	if err != nil && (strings.Contains(err.Error(), "byte limit exceeded") || err.Error() == "stored image exceeds read limit" || err.Error() == "invalid or oversized image data URI") {
		return image, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_reference_image", Message: fmt.Sprintf("%s (reference image limit: %d bytes)", err.Error(), cfg.DownloadMaxBytes)}
	}
	return image, err
}

func buildGeminiAsyncImageParts(ctx context.Context, task model.AsyncImageTask, request service.AsyncImageRequest, cfg service.ImageRuntimeConfig) ([]dto.GeminiPart, error) {
	parts := make([]dto.GeminiPart, 0, len(request.Parts))
	mode := service.ResolveImageReferenceTransportMode(cfg.GeminiReferenceMode, task.ReferenceRetryCount)
	referenceIndex := 0
	for _, part := range request.Parts {
		if part.Type == "text" {
			parts = append(parts, dto.GeminiPart{Text: part.Text})
			continue
		}
		referenceIndex++
		bound, err := service.IsBoundImageReference(ctx, task.TokenId, part.URL)
		if err != nil {
			return nil, service.NewImageReferenceFailure(referenceIndex, err)
		}
		if !bound && part.LocalURL == "" && mode != "local" && !strings.HasPrefix(strings.ToLower(part.URL), "data:") {
			mimeType := ""
			if parsed, err := url.Parse(part.URL); err == nil {
				switch strings.ToLower(path.Ext(parsed.Path)) {
				case ".jpg", ".jpeg":
					mimeType = "image/jpeg"
				case ".png":
					mimeType = "image/png"
				case ".webp":
					mimeType = "image/webp"
				case ".gif":
					mimeType = "image/gif"
				}
			}
			if mimeType != "" {
				parts = append(parts, dto.GeminiPart{FileData: &dto.GeminiFileData{FileUri: part.URL, MimeType: mimeType}})
				continue
			}
		}
		image, err := resolveAsyncImageReference(ctx, task.TokenId, part, cfg)
		if err != nil {
			return nil, service.NewImageReferenceFailure(referenceIndex, err)
		}
		parts = append(parts, dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: image.ContentType, Data: base64.StdEncoding.EncodeToString(image.Data)}})
	}
	return parts, nil
}

func ExtractAsyncImageOutputs(ctx context.Context, body []byte, platform string, cfg service.ImageRuntimeConfig) ([]service.ImageBytes, error) {
	return extractImageOutputs(ctx, body, platform, cfg, dto.MaxImageN, service.DownloadAsyncImageOutput)
}

// ExtractSingleImageOutput validates that the provider supplied one complete preview.
func ExtractSingleImageOutput(ctx context.Context, body []byte, platform string, cfg service.ImageRuntimeConfig) (service.ImageBytes, error) {
	cfg.ConvertAsyncPNGToJPEG = false
	images, err := extractImageOutputs(ctx, body, platform, cfg, 1, service.DownloadAsyncImageOutput)
	if err != nil {
		return service.ImageBytes{}, err
	}
	return images[0], nil
}

func imageOutputReferences(body []byte, platform string, maxImages int) ([]string, error) {
	var references []string
	openAIResponse := platform == "openai"
	if !openAIResponse {
		var response dto.GeminiChatResponse
		if err := common.Unmarshal(body, &response); err != nil {
			return nil, err
		}
		blocked := response.PromptFeedback != nil && response.PromptFeedback.BlockReason != nil && *response.PromptFeedback.BlockReason != ""
		// Some Gemini-compatible endpoints return an OpenAI image envelope.
		// An existing native candidate must not be bypassed by a second format.
		openAIResponse = len(response.Candidates) == 0 && !blocked
		if !blocked {
			for _, candidate := range response.Candidates {
				for _, part := range candidate.Content.Parts {
					// Thought images are intermediate outputs, not final billable images.
					if part.Thought {
						continue
					}
					if part.InlineData != nil && strings.HasPrefix(part.InlineData.MimeType, "image/") {
						references = append(references, "data:"+part.InlineData.MimeType+";base64,"+part.InlineData.Data)
					} else if part.FileData != nil && (part.FileData.MimeType == "" || strings.HasPrefix(part.FileData.MimeType, "image/")) {
						if strings.TrimSpace(part.FileData.FileUri) == "" {
							return nil, errors.New("upstream image file URI is empty")
						}
						references = append(references, part.FileData.FileUri)
					}
				}
			}
		}
	}
	if openAIResponse {
		var response struct {
			Error common.RawMessage `json:"error"`
			Data  []struct {
				URL string `json:"url"`
				B64 string `json:"b64_json"`
			} `json:"data"`
		}
		if err := common.Unmarshal(body, &response); err != nil {
			return nil, err
		}
		if len(response.Error) > 0 && strings.TrimSpace(string(response.Error)) != "null" {
			return nil, errors.New("upstream image response contains an error")
		}
		for _, item := range response.Data {
			if item.B64 != "" {
				prefix := bytes.TrimSpace(bytes.TrimPrefix(decodeAsyncImagePrefix(item.B64), []byte{0xef, 0xbb, 0xbf}))
				contentType := http.DetectContentType(prefix)
				if bytes.HasPrefix(prefix, []byte("<")) {
					// HTTP sniffing classifies SVG as text/XML. The output validator
					// below still requires a complete, safe SVG document.
					contentType = "image/svg+xml"
				}
				references = append(references, "data:"+contentType+";base64,"+item.B64)
			} else if item.URL != "" {
				references = append(references, item.URL)
			} else {
				return nil, errors.New("upstream image data item is empty")
			}
		}
	}
	if len(references) == 0 || len(references) > maxImages {
		return nil, fmt.Errorf("upstream must return between 1 and %d complete images", maxImages)
	}
	return references, nil
}

func extractImageOutputs(ctx context.Context, body []byte, platform string, cfg service.ImageRuntimeConfig, maxImages int, download func(context.Context, string, service.ImageRuntimeConfig) (service.ImageBytes, error)) ([]service.ImageBytes, error) {
	references, err := imageOutputReferences(body, platform, maxImages)
	if err != nil {
		return nil, err
	}
	images := make([]service.ImageBytes, 0, len(references))
	for _, reference := range references {
		image, err := download(ctx, reference, cfg)
		if err != nil {
			return nil, err
		}
		images = append(images, image)
	}
	return images, nil
}

func decodeAsyncImagePrefix(value string) []byte {
	if len(value) > 512 {
		value = value[:512]
	}
	decoded, _ := base64.StdEncoding.DecodeString(value)
	return decoded
}

// asyncImageSubmitSource is the pure normalized view used by custom submit
// templates during both candidate admission and actual dispatch.
func asyncImageSubmitSource(request service.AsyncImageRequest, nativeBody []byte, references []string) (map[string]any, error) {
	var source map[string]any
	if err := common.Unmarshal(nativeBody, &source); err != nil {
		return nil, err
	}
	if source == nil {
		source = make(map[string]any)
	}
	source["model"], source["prompt"], source["n"] = request.Model, request.Prompt, request.Count
	if len(references) > 0 {
		source["image_urls"] = references
	}
	if _, exists := source["create_count"]; !exists {
		source["create_count"] = request.Count
	}
	if request.AspectRatio != "" {
		source["aspect_ratio"] = request.AspectRatio
	}
	if request.Resolution != "" {
		source["resolution"] = request.Resolution
	}
	return source, nil
}
