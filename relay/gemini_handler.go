package relay

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func GeminiHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {
	info.InitChannelMeta(c)
	info.GeminiImageLayeringMode = ""
	info.BillingImageCount = nil

	geminiReq, ok := info.Request.(*dto.GeminiChatRequest)
	if !ok {
		return types.NewErrorWithStatusCode(fmt.Errorf("invalid request type, expected *dto.GeminiChatRequest, got %T", info.Request), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}

	request, err := common.DeepCopy(geminiReq)
	if err != nil {
		return types.NewError(fmt.Errorf("failed to copy request to GeminiChatRequest: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}

	// model mapped 模型映射
	err = helper.ModelMappedHelper(c, info, request)
	if err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return newConvertRequestFailedError(c, info, err)
	}
	channelURL, _ := url.Parse(info.ChannelBaseUrl)
	layering := info.ChannelSetting.ImageLayering
	yottsuno := info.ChannelType == constant.ChannelTypeGemini && info.UpstreamModelName == dto.Banana3ImageModel &&
		(channelURL != nil && channelURL.Scheme == "https" && strings.EqualFold(channelURL.Hostname(), "api.yottsuno.online") ||
			layering != nil && layering.Protocol == dto.ImageLayeringYottsuno)
	if !yottsuno {
		request.Background, request.Layer, request.MaxLayers = nil, nil, nil
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}

	adaptor.Init(info)

	if info.ChannelSetting.SystemPrompt != "" {
		if request.SystemInstructions == nil {
			request.SystemInstructions = &dto.GeminiChatContent{
				Parts: []dto.GeminiPart{
					{Text: info.ChannelSetting.SystemPrompt},
				},
			}
		} else if len(request.SystemInstructions.Parts) == 0 {
			request.SystemInstructions.Parts = []dto.GeminiPart{{Text: info.ChannelSetting.SystemPrompt}}
		} else if info.ChannelSetting.SystemPromptOverride {
			common.SetContextKey(c, constant.ContextKeySystemPromptOverride, true)
			merged := false
			for i := range request.SystemInstructions.Parts {
				if request.SystemInstructions.Parts[i].Text == "" {
					continue
				}
				request.SystemInstructions.Parts[i].Text = info.ChannelSetting.SystemPrompt + "\n" + request.SystemInstructions.Parts[i].Text
				merged = true
				break
			}
			if !merged {
				request.SystemInstructions.Parts = append([]dto.GeminiPart{{Text: info.ChannelSetting.SystemPrompt}}, request.SystemInstructions.Parts...)
			}
		}
	}

	// Clean up empty system instruction
	if request.SystemInstructions != nil {
		hasContent := false
		for _, part := range request.SystemInstructions.Parts {
			if part.Text != "" {
				hasContent = true
				break
			}
		}
		if !hasContent {
			request.SystemInstructions = nil
		}
	}

	var requestBody io.Reader
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		if yottsuno {
			outbound, err := storage.Bytes()
			if err != nil {
				return types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			}
			if apiErr := prepareGeminiLayeringBilling(c, info, outbound); apiErr != nil {
				return apiErr
			}
		}
		requestBody = common.NewReplayableBodyReader(storage)
	} else {
		// 使用 ConvertGeminiRequest 转换请求格式
		convertedRequest, err := adaptor.ConvertGeminiRequest(c, info, request)
		if err != nil {
			return newConvertRequestFailedError(c, info, err)
		}
		relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)
		jsonData, err := common.Marshal(convertedRequest)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}

		// apply param override
		if len(info.ParamOverride) > 0 {
			jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
			if err != nil {
				return newAPIErrorFromParamOverride(err)
			}
		}
		if yottsuno {
			if apiErr := prepareGeminiLayeringBilling(c, info, jsonData); apiErr != nil {
				return apiErr
			}
		}

		logger.LogDebug(c, "Gemini request body: %s", jsonData)

		body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		defer closer.Close()
		jsonData = nil
		requestBody = body
	}

	// Native Gemini image requests share the synchronous image circuit only.
	// Ordinary Gemini chat and the independent async worker retain their paths.
	imageRequest := info.GeminiImageLayeringMode != ""
	for _, modality := range request.GenerationConfig.ResponseModalities {
		if strings.EqualFold(modality, "IMAGE") {
			imageRequest = true
			break
		}
	}
	if imageRequest && model.DB != nil {
		circuit, err := service.GetImageRuntimeConfig(c.Request.Context())
		if err != nil {
			return types.NewErrorWithStatusCode(fmt.Errorf("image runtime configuration is unavailable"), types.ErrorCodeModelPriceError, http.StatusServiceUnavailable)
		}
		allowed, err := service.ImageCircuitAllows(c.Request.Context(), "sync", info.ChannelId, circuit)
		if err != nil || !allowed {
			return types.NewErrorWithStatusCode(fmt.Errorf("image channel circuit is unavailable"), types.ErrorCodeDoRequestFailed, http.StatusServiceUnavailable)
		}
		defer func() {
			_ = service.RecordImageCircuit(c.Request.Context(), "sync", info.ChannelId, newAPIError == nil, circuit)
		}()
	}
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		logger.LogError(c, "Do gemini request failed: "+err.Error())
		return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}

	statusCodeMappingStr := c.GetString("status_code_mapping")

	var httpResp *http.Response
	if resp != nil {
		httpResp = resp.(*http.Response)
		info.IsStream = info.IsStream || strings.HasPrefix(httpResp.Header.Get("Content-Type"), "text/event-stream")
		if httpResp.StatusCode != http.StatusOK {
			newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
			// reset status code 重置状态码
			service.ResetStatusCode(newAPIError, statusCodeMappingStr)
			return newAPIError
		}
		if info.GeminiImageLayeringMode != "" && info.IsStream {
			service.CloseResponseBodyGracefully(httpResp)
			return types.NewOpenAIError(fmt.Errorf("upstream returned a stream for a synchronous layering request"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
	}

	usage, openaiErr := adaptor.DoResponse(c, resp.(*http.Response), info)
	if openaiErr != nil {
		service.ResetStatusCode(openaiErr, statusCodeMappingStr)
		return openaiErr
	}

	service.PostTextConsumeQuota(c, info, usage.(*dto.Usage), nil)
	return nil
}

func prepareGeminiLayeringBilling(c *gin.Context, info *relaycommon.RelayInfo, outbound []byte) *types.NewAPIError {
	invalid := func(message string) *types.NewAPIError {
		return types.NewErrorWithStatusCode(fmt.Errorf("%s", message), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	var fields struct {
		Layer      *bool   `json:"layer"`
		MaxLayers  *int    `json:"max_layers"`
		Background *string `json:"background"`
	}
	if err := common.Unmarshal(outbound, &fields); err != nil {
		return invalid("invalid Gemini image layering parameters")
	}
	if fields.MaxLayers != nil && (*fields.MaxLayers < 1 || *fields.MaxLayers > 6) {
		return invalid("max_layers must be an integer between 1 and 6")
	}
	if fields.Background != nil && !slices.Contains([]string{"auto", "transparent", "opaque"}, *fields.Background) {
		return invalid("background must be auto, transparent or opaque")
	}
	pngLayers := fields.Layer != nil && *fields.Layer
	svgLayers := gjson.GetBytes(outbound, "generationConfig.imageConfig.task").String() == "SVG_LAYERING"
	if !pngLayers && !svgLayers {
		return nil
	}
	if info.IsStream || strings.Contains(strings.ToLower(c.GetHeader("Prefer")), "respond-async") {
		return invalid("Gemini image layering requires synchronous generateContent")
	}
	if svgLayers && (pngLayers || fields.MaxLayers != nil) {
		return invalid("SVG_LAYERING cannot be combined with PNG layering parameters")
	}

	snap := info.TieredBillingSnapshot
	pricingError := func() *types.NewAPIError {
		return types.NewErrorWithStatusCode(fmt.Errorf("Gemini image layering requires fixed unit pricing multiplied by image_count"), types.ErrorCodeModelPriceError, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if snap == nil || snap.EstimatedImageCount == nil || info.BillingRequestInput == nil {
		return pricingError()
	}
	used := billingexpr.UsedVarsByHash(snap.ExprString, snap.ExprHash)
	for _, key := range []string{"p", "c", "len", "cr", "cc", "cc1h", "img", "img_cr", "img_o", "ai", "ao", "u"} {
		if used[key] {
			return pricingError()
		}
	}
	// Check the selected unit price across the allowed quantity range and freeze
	// the time for request-dependent prices until the response is settled.
	input := *info.BillingRequestInput
	if input.EvaluationTime == nil {
		input.EvaluationTime = common.GetPointer(time.Now())
	}
	var unitCost float64
	for count := 1; count <= dto.MaxImageLayerResults; count++ {
		input.ImageCount = &count
		cost, trace, err := billingexpr.RunExprByHashWithRequest(snap.ExprString, snap.ExprHash, billingexpr.TokenParams{}, input)
		if err != nil || trace.BillingUnit != billingexpr.BillingUnitRequest {
			return pricingError()
		}
		if count == 1 {
			unitCost = cost
		}
		if expected := unitCost * float64(count); math.Abs(cost-expected) > expected*1e-12 {
			return pricingError()
		}
	}
	input.ImageCount = nil
	info.BillingRequestInput = &input
	if apiErr := service.PrepareImageBillingForRequest(c, info, dto.MaxImageLayerResults, false); apiErr != nil {
		return apiErr
	}
	info.GeminiImageLayeringMode = dto.ImageOutputLayers
	if svgLayers {
		info.GeminiImageLayeringMode = dto.ImageOutputSVGLayers
	}
	return nil
}

func GeminiEmbeddingHandler(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {
	info.InitChannelMeta(c)

	isBatch := strings.HasSuffix(c.Request.URL.Path, "batchEmbedContents")
	info.IsGeminiBatchEmbedding = isBatch

	var req dto.Request
	var err error
	var inputTexts []string

	if isBatch {
		batchRequest := &dto.GeminiBatchEmbeddingRequest{}
		err = common.UnmarshalBodyReusable(c, batchRequest)
		if err != nil {
			return types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
		}
		req = batchRequest
		for _, r := range batchRequest.Requests {
			for _, part := range r.Content.Parts {
				if part.Text != "" {
					inputTexts = append(inputTexts, part.Text)
				}
			}
		}
	} else {
		singleRequest := &dto.GeminiEmbeddingRequest{}
		err = common.UnmarshalBodyReusable(c, singleRequest)
		if err != nil {
			return types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
		}
		req = singleRequest
		for _, part := range singleRequest.Content.Parts {
			if part.Text != "" {
				inputTexts = append(inputTexts, part.Text)
			}
		}
	}

	err = helper.ModelMappedHelper(c, info, req)
	if err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, req); err != nil {
		return newConvertRequestFailedError(c, info, err)
	}

	req.SetModelName("models/" + info.UpstreamModelName)

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)

	var requestBody io.Reader
	jsonData, err := common.Marshal(req)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}

	// apply param override
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return newAPIErrorFromParamOverride(err)
		}
	}
	logger.LogDebug(c, "Gemini embedding request body: %s", jsonData)
	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	defer closer.Close()
	jsonData = nil
	requestBody = body

	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		logger.LogError(c, "Do gemini request failed: "+err.Error())
		return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}

	statusCodeMappingStr := c.GetString("status_code_mapping")
	var httpResp *http.Response
	if resp != nil {
		httpResp = resp.(*http.Response)
		if httpResp.StatusCode != http.StatusOK {
			newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
			service.ResetStatusCode(newAPIError, statusCodeMappingStr)
			return newAPIError
		}
	}

	usage, openaiErr := adaptor.DoResponse(c, resp.(*http.Response), info)
	if openaiErr != nil {
		service.ResetStatusCode(openaiErr, statusCodeMappingStr)
		return openaiErr
	}

	service.PostTextConsumeQuota(c, info, usage.(*dto.Usage), nil)
	return nil
}
