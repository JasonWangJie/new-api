package relay

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func prepareAsyncImageLayerPrice(info *relaycommon.RelayInfo, mode string, maxUnits int) error {
	snapshot := info.TieredBillingSnapshot
	if snapshot == nil || snapshot.EstimatedBillingUnit != billingexpr.BillingUnitRequest || info.BillingRequestInput == nil {
		return errors.New("image layering requires a fixed price expression for the output_mode")
	}
	frozen, err := billingexpr.FreezeTaskRequestInput(snapshot.ExprString, *info.BillingRequestInput, time.Now())
	if err != nil {
		return err
	}
	info.BillingRequestInput.Frozen = frozen
	if mode == dto.ImageOutputSVGLayers && frozen.Params["output_mode"] != dto.ImageOutputSVGLayers {
		return errors.New("SVG layering requires an explicit per-layer price for svg_layers output_mode")
	}
	// Check the selected branch across all supported quantities before reserving
	// the maximum. References to image_count in other branches do not suffice.
	var unitPrice float64
	params := billingexpr.TokenParams{P: float64(snapshot.EstimatedPromptTokens), C: float64(snapshot.EstimatedCompletionTokens), Len: float64(snapshot.EstimatedPromptTokens)}
	for units := 1; units <= maxUnits; units++ {
		input := *info.BillingRequestInput
		input.ImageCount = &units
		price, trace, err := billingexpr.RunExprByHashWithRequest(snapshot.ExprString, snapshot.ExprHash, params, input)
		if err != nil || trace.BillingUnit != billingexpr.BillingUnitRequest {
			return errors.New("image layering pricing must use a fixed price for the selected output_mode")
		}
		if units == 1 {
			unitPrice = price
		}
		if trace.ImageCount == nil {
			return errors.New("image layering pricing must multiply the layer unit price by image_count")
		}
		want := unitPrice * float64(units)
		if math.Abs(price-want) > math.Abs(want)*1e-12 {
			return errors.New("invalid price for image layering quantity")
		}
	}
	input := *info.BillingRequestInput
	input.ImageCount = &maxUnits
	quote, err := billingexpr.ComputeTieredQuotaWithRequest(snapshot, params, input)
	if err != nil || quote.Clamp != nil || quote.BillingUnit != billingexpr.BillingUnitRequest {
		return errors.New("invalid quota reservation for image layering")
	}
	snapshot.EstimatedImageCount = quote.ImageCount
	snapshot.EstimatedQuotaBeforeGroup, snapshot.EstimatedQuotaAfterGroup = quote.ActualQuotaBeforeGroup, quote.ActualQuotaAfterGroup
	snapshot.EstimatedTier, snapshot.EstimatedFixedPrice = quote.MatchedTier, quote.FixedPrice
	info.PriceData.QuotaToPreConsume = quote.ActualQuotaAfterGroup
	return nil
}

func buildAsyncImageLayeringBody(protocol string, request service.AsyncImageRequest, parts []dto.GeminiPart) ([]byte, error) {
	imageConfig := map[string]any{"imageSize": request.Resolution}
	if request.AspectRatio != "" {
		imageConfig["aspectRatio"] = request.AspectRatio
	}
	generation := map[string]any{"imageConfig": imageConfig}
	body := map[string]any{"generationConfig": generation}
	switch protocol {
	case dto.ImageLayeringYottsuno:
		generation["responseModalities"] = []string{"TEXT", "IMAGE"}
		if request.OutputMode == dto.ImageOutputSVGLayers {
			// The upstream SVG task uses native 2K layers and ignores imageSize.
			delete(imageConfig, "imageSize")
			imageConfig["task"] = "SVG_LAYERING"
		} else {
			body["background"], body["layer"], body["max_layers"] = "transparent", true, request.LayerCount
			imageConfig["outputMimeType"] = "image/png"
		}
	case dto.ImageLayeringYY2IMG:
		if request.OutputMode == dto.ImageOutputSVGLayers {
			imageConfig["task"] = "SVG_LAYERING"
		} else {
			imageConfig["layer"], imageConfig["layer_max_count"] = true, request.LayerCount
			generation["responseModalities"] = []string{"IMAGE"}
		}
	case dto.ImageLayeringYali:
		body["async"] = true
		imageConfig["background"] = "AUTO"
		if request.AspectRatio == "" {
			imageConfig["aspectRatio"] = "1:1"
		}
		generation["responseFormat"] = map[string]any{"image": map[string]string{"mimeType": "IMAGE_PNG"}}
		generation["thinkingConfig"] = map[string]string{"thinkingLevel": "HIGH"}
		parts = append(parts, dto.GeminiPart{Text: fmt.Sprintf("将参考图拆成%d张独立、全画布对齐的图层，先返回补全的背景，再依次返回透明PNG前景。保留原位置与比例，不要拼成一张图。", request.LayerCount)})
	default:
		return nil, errors.New("image layering protocol is unavailable")
	}
	body["contents"] = []dto.GeminiChatContent{{Role: "user", Parts: parts}}
	return common.Marshal(body)
}

var imageLayeringJobID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,191}$`)

func executeAsyncImageLayering(c *gin.Context, info *relaycommon.RelayInfo, task *model.AsyncImageTask, request service.AsyncImageRequest, parsed *dto.GeminiChatRequest, maxBytes int64, beforeInvoke func() error) ([]byte, error) {
	profile := info.ChannelSetting.ImageLayering
	if profile == nil || profile.Validate() != nil {
		return nil, errors.New("image layering channel configuration is unavailable")
	}
	protocol := profile.Protocol
	async := protocol != dto.ImageLayeringYY2IMG
	queryPrefix := "/v1/tasks/"
	if protocol == dto.ImageLayeringYali {
		queryPrefix = "/v1/images/edits/"
	}
	id := task.UpstreamTaskId
	method, path := http.MethodPost, "/v1beta/models/"+request.Model+":generateContent"
	var body []byte
	if id != "" {
		if !async || !imageLayeringJobID.MatchString(id) {
			return nil, errors.New("invalid stored image layering task identity")
		}
		method, path = http.MethodGet, queryPrefix+id
	} else {
		if parsed == nil || len(parsed.Contents) != 1 {
			return nil, errors.New("invalid prepared image layering input")
		}
		var err error
		body, err = buildAsyncImageLayeringBody(protocol, request, parsed.Contents[0].Parts)
		if err != nil {
			return nil, err
		}
	}
	upstream, err := http.NewRequestWithContext(c.Request.Context(), method, strings.TrimRight(info.ChannelBaseUrl, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if protocol == dto.ImageLayeringYY2IMG {
		upstream.Header.Set("x-goog-api-key", info.ApiKey)
	} else {
		upstream.Header.Set("Authorization", "Bearer "+info.ApiKey)
	}
	if id == "" {
		upstream.Header.Set("Content-Type", "application/json")
		if protocol == dto.ImageLayeringYottsuno && !profile.SyncUpstream {
			upstream.Header.Set("Prefer", "respond-async")
		}
		if err := beforeInvoke(); err != nil {
			return nil, err
		}
	}
	response, err := relaychannel.DoRequest(c, upstream, info)
	if err != nil {
		return nil, service.AsyncImageTransportFailure(err, *task, false, nil)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		failure := service.ClassifyGeminiAsyncImageHTTPFailure(c.Request.Context(), response)
		if id != "" {
			failure.ExecutionUnknown = true
		}
		return nil, failure
	}
	defer service.CloseResponseBodyGracefully(response)
	location := response.Header.Get("Location")
	var raw []byte
	if id != "" || protocol != dto.ImageLayeringYottsuno || response.StatusCode != http.StatusAccepted || response.ContentLength != 0 || location == "" {
		raw, err = service.ReadBoundedUpstreamAsyncJSON(response, maxBytes)
		if err != nil {
			return nil, service.AsyncImageTransportFailure(err, *task, true, response.Header)
		}
	}
	if id == "" && async && response.StatusCode == http.StatusAccepted {
		parsedID := gjson.GetBytes(raw, "task_id").String()
		if parsedID == "" {
			parsedID = gjson.GetBytes(raw, "id").String()
		}
		reportedPath := gjson.GetBytes(raw, "query_path").String()
		if protocol == dto.ImageLayeringYottsuno && location != "" {
			reportedURL, locationErr := upstream.URL.Parse(location)
			if locationErr != nil || reportedURL.User != nil || reportedURL.Fragment != "" || reportedURL.RawQuery != "" || reportedURL.ForceQuery ||
				!strings.EqualFold(reportedURL.Scheme, upstream.URL.Scheme) || !strings.EqualFold(reportedURL.Host, upstream.URL.Host) {
				return nil, &service.AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", Message: "Upstream image layering task reported an unexpected Location", ExecutionUnknown: true}
			}
			location = reportedURL.EscapedPath()
			if parsedID == "" {
				parsedID, _ = strings.CutPrefix(location, queryPrefix)
			}
			if location != queryPrefix+parsedID {
				return nil, &service.AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", Message: "Upstream image layering task reported an unexpected Location", ExecutionUnknown: true}
			}
		}
		if !imageLayeringJobID.MatchString(parsedID) || reportedPath != "" && reportedPath != queryPrefix+parsedID ||
			recordAsyncImageUpstreamJob(c.Request.Context(), task, parsedID) != nil {
			return nil, &service.AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", Message: "Image layering task acceptance could not be recorded", ExecutionUnknown: true}
		}
		return nil, &service.AsyncImagePending{TaskId: parsedID}
	}
	if id == "" && response.StatusCode == http.StatusOK {
		return raw, nil
	}
	if id == "" {
		return nil, &service.AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", Message: "Unexpected image layering submission status", ExecutionUnknown: true}
	}
	return parseAsyncImageLayeringPoll(raw, id)
}

func parseAsyncImageLayeringPoll(raw []byte, id string) ([]byte, error) {
	fields := gjson.ParseBytes(raw)
	reportedID := fields.Get("task_id").String()
	if reportedID == "" {
		reportedID = fields.Get("id").String()
	}
	if reportedID == id {
		switch strings.ToLower(fields.Get("status").String()) {
		case "queued", "pending", "processing", "running", "in_progress":
			return nil, &service.AsyncImagePending{TaskId: id}
		case "completed", "succeeded":
			result := fields.Get("result")
			if result.IsObject() {
				return []byte(result.Raw), nil
			}
			return nil, &service.AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed", Message: "Completed image layering task did not include its result"}
		case "failed", "cancelled", "canceled", "expired":
			status := fields.Get("http_status").Int()
			message := fields.Get("error.message").String()
			if message == "" {
				message = fields.Get("error").Str
			}
			if message == "" {
				message = "Upstream image layering task failed"
			}
			if status < 400 || status > 599 {
				status = 0
			}
			failure := service.ClassifyAsyncImageFailure(errors.New(message), int(status))
			failure.InternalCode, failure.UpstreamTerminal = "upstream_job_failed", true
			return nil, failure
		}
	}
	return nil, &service.AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", Message: "Image layering task response could not be confirmed", ExecutionUnknown: true}
}
