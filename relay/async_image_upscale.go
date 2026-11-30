package relay

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
)

const upscaleSubmitPath = "/v1/images/edits/async"

var upscaleDownloadProfile = dto.UpstreamAsyncProfile{ID: "yali-upscale", MediaType: dto.UpstreamAsyncMediaImage}

func validateAsyncImageUpscaleOutput(request service.AsyncImageRequest, images []service.ImageBytes, cfg service.ImageRuntimeConfig) error {
	if len(images) != 1 {
		return &service.AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed", Message: "Upstream upscale task must return one image"}
	}
	image := images[0]
	if image.Width <= 0 || image.Height <= 0 || max(image.Width, image.Height) > service.UpscaleMaxEdge || int64(image.Width)*int64(image.Height) > min(cfg.DownloadMaxPixels, service.UpscaleMaxPixels) {
		return &service.AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed", Message: "Upstream upscale result exceeds the output dimensions limit"}
	}
	knownDimensions := request.UpscaleWidth != 0 || request.UpscaleHeight != 0
	if (knownDimensions && (image.Width != request.UpscaleWidth || image.Height != request.UpscaleHeight)) || image.ContentType != "image/"+request.UpscaleOutputFormat {
		return &service.AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed", Message: "Upstream upscale result does not match the requested dimensions or format"}
	}
	return nil
}

type upscaleUpstreamResponse struct {
	TaskID  string `json:"task_id"`
	Model   string `json:"model"`
	Status  string `json:"status"`
	Billing *struct {
		ChargedMinor *int64 `json:"charged_minor"`
	} `json:"billing"`
	Error struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	} `json:"result"`
}

func executeUpscaleUpstream(ctx context.Context, task *model.AsyncImageTask, request *service.AsyncImageRequest, info *relaycommon.RelayInfo, cfg service.ImageRuntimeConfig, beforeInvoke func() error) (string, error) {
	return executeUpscaleWithURLFallback(ctx, task, request, info, cfg, beforeInvoke, service.PrepareAsyncImageUpscaleFallback)
}

func executeUpscaleWithURLFallback(ctx context.Context, task *model.AsyncImageTask, request *service.AsyncImageRequest, info *relaycommon.RelayInfo, cfg service.ImageRuntimeConfig, beforeInvoke func() error, prepareFallback func(context.Context, *service.AsyncImageRequest, service.ImageRuntimeConfig) error) (string, error) {
	base, err := url.Parse(strings.TrimRight(info.ChannelBaseUrl, "/"))
	if err != nil || base.Hostname() == "" || (base.Scheme != "https" && base.Scheme != "http") || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Path != "" {
		return "", &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_channel_base", Message: "Upscale channel base URL is invalid"}
	}
	client, err := service.GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
	if err != nil {
		return "", &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_channel_transport", Message: "Upscale channel transport is unavailable"}
	}
	transport := *client
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	handle := task.UpscaleSubmissionHandle()
	if request.UpscaleFileFallback {
		handle = task.UpscaleFallbackSubmissionHandle()
	}
	key := strings.TrimPrefix(handle, "yali:")
	urlInput := request.InputFormat == "json" && !request.UpscaleFileFallback && len(request.UpscaleInput) == 0
	resumeFallback := false
	if urlInput && task.UpstreamTaskId != "" && task.Attempts != "" {
		var attempts []service.ImageChannelAttempt
		if common.UnmarshalJsonStr(task.Attempts, &attempts) == nil && len(attempts) > 0 {
			resumeFallback = len(attempts[len(attempts)-1].LocalReferenceAttempts) > 0
		}
	}
	var response *http.Response
	var payload upscaleUpstreamResponse
	submitted := false
	if current := task.UpstreamTaskId; current != "" && !resumeFallback {
		path := "/v1/images/tasks/" + url.PathEscape(current)
		if current == handle {
			path = "/v1/upscale/submissions/" + url.PathEscape(key)
		}
		query, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String()+path, nil)
		if err != nil {
			return "", err
		}
		response, payload, err = doUpscaleUpstreamRequest(&transport, query, info.ApiKey)
		if err != nil {
			return "", service.AsyncImageTransportFailure(err, *task, response != nil, nil)
		}
		if response.StatusCode == http.StatusNotFound && current == handle && payload.TaskID == "" && payload.Status == "" && payload.Billing == nil && len(payload.Result.Data) == 0 {
			response = nil
		}
	}
	if response == nil && !resumeFallback {
		submit, err := buildUpscaleUpstreamRequest(ctx, base.String()+upscaleSubmitPath, info, key, *request, urlInput)
		if err != nil {
			return "", err
		}
		if task.UpstreamTaskId == "" {
			if err := beforeInvoke(); err != nil {
				return "", err
			}
			task.UpstreamTaskId = handle
		}
		response, payload, err = doUpscaleUpstreamRequest(&transport, submit, info.ApiKey)
		if err != nil {
			return "", service.AsyncImageTransportFailure(err, *task, response != nil, nil)
		}
		submitted = true
	}
	if urlInput && (resumeFallback || upscaleURLDownloadRefused(task.UpstreamTaskId, handle, info.UpstreamModelName, response.StatusCode, payload, submitted)) {
		replacement := *request
		fallbackConfig := cfg
		if limit := info.ChannelSetting.ImageMaxReferenceBytes; limit != nil && *limit > 0 {
			fallbackConfig.DownloadMaxBytes = min(fallbackConfig.DownloadMaxBytes, *limit)
		}
		fallbackHandle := task.UpscaleFallbackSubmissionHandle()
		fallbackKey := strings.TrimPrefix(fallbackHandle, "yali:")
		var submit *http.Request
		err := prepareUpscaleLocalReference(ctx, task, func() error {
			if err := prepareFallback(ctx, &replacement, fallbackConfig); err != nil {
				return err
			}
			var err error
			submit, err = buildUpscaleUpstreamRequest(ctx, base.String()+upscaleSubmitPath, info, fallbackKey, replacement, false)
			if err != nil {
				return &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_reference_image", Message: "The original image exceeds the requirements of the selected channel", UpstreamTerminal: true}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		if err := service.CheckpointAsyncImageUpscaleFallback(ctx, task, &replacement); err != nil {
			if errors.Is(err, model.ErrAsyncQueueFull) {
				// The GET succeeded even though there is no room to stage the bytes.
				if err := model.TransitionImageTask(ctx, *task, map[string]any{"attempts": task.Attempts}, "upscale_local_download_succeeded", "", ""); err != nil {
					return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_receipt_unstored", Message: "The local image download history could not be stored"}
				}
				return "", &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_reference_image", Message: "The original image exceeds the available fallback upload capacity", UpstreamTerminal: true}
			}
			return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_receipt_unstored", Message: "The image upload fallback could not be stored"}
		}
		*request = replacement
		handle = fallbackHandle
		response, payload, err = doUpscaleUpstreamRequest(&transport, submit, info.ApiKey)
		if err != nil {
			return "", service.AsyncImageTransportFailure(err, *task, response != nil, nil)
		}
		submitted = true
	}
	return consumeUpscaleUpstreamResponse(ctx, task, info.UpstreamModelName, response, payload, submitted, handle)
}

func prepareUpscaleLocalReference(ctx context.Context, task *model.AsyncImageTask, prepare func() error) error {
	// The worker callback writes the dispatch with a newer task version.
	var current model.AsyncImageTask
	if err := model.DB.WithContext(ctx).Where("task_id = ? AND lease_token = ? AND status = ? AND upstream_task_id = ?",
		task.TaskId, task.LeaseToken, model.ImageTaskInvoking, task.UpstreamTaskId).Take(&current).Error; err != nil {
		return &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_receipt_unstored", Message: "The local image download history could not be loaded"}
	}
	*task = current
	var attempts []service.ImageChannelAttempt
	if current.Attempts != "" {
		if err := common.UnmarshalJsonStr(current.Attempts, &attempts); err != nil {
			return &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_receipt_unstored", Message: "The local image download history could not be loaded"}
		}
	}
	if len(attempts) == 0 {
		attempts = append(attempts, service.ImageChannelAttempt{
			AuditVersion: 1, Provider: current.Provider, Protocol: current.ExecutionProtocol, ChannelId: current.ChannelId,
			StartedAt: current.DispatchedAt, Dispatched: true, TransportUsed: "remote",
		})
	}
	last := &attempts[len(attempts)-1]
	persist := func(writeCtx context.Context, event string) error {
		encoded, err := common.Marshal(attempts)
		if err == nil && event != "" {
			err = model.TransitionImageTask(writeCtx, *task, map[string]any{"attempts": string(encoded)}, event, "", "")
			if err == nil {
				task.Version++
			}
		}
		if err != nil {
			return &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_receipt_unstored", Message: "The local image download history could not be stored"}
		}
		task.Attempts = string(encoded)
		return nil
	}
	failure := &service.AsyncImageFailure{Code: 602, InternalCode: "reference_download_failed", UpstreamTerminal: true}
	const message = "The original image could not be fetched or validated for upload"
	failure.Message = message
	for {
		count := len(last.LocalReferenceAttempts)
		if count > 0 {
			previous := &last.LocalReferenceAttempts[count-1]
			if previous.Outcome == "downloading" {
				// A recovered worker consumes the interrupted attempt's reserved slot.
				previous.Outcome, previous.FinishedAt, previous.Retryable = "failed", time.Now().Unix(), true
				previous.ErrorMessage = "image reference download interrupted"
				if err := persist(ctx, "upscale_local_download_failed"); err != nil {
					return err
				}
			}
			failure.Message = message + ": " + previous.ErrorMessage
			if !previous.Retryable || count >= service.UpscaleLocalReferenceMaxAttempts {
				return failure
			}
			timer := time.NewTimer(time.Duration(count) * time.Second)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return service.AsyncImageTransportFailure(ctx.Err(), *task, false, nil)
			}
		}
		if ctx.Err() != nil {
			return service.AsyncImageTransportFailure(ctx.Err(), *task, false, nil)
		}
		last.LocalReferenceAttempts = append(last.LocalReferenceAttempts, service.ImageLocalReferenceAttempt{
			StartedAt: time.Now().Unix(), Outcome: "downloading",
		})
		if err := persist(ctx, "upscale_local_download_started"); err != nil {
			return err
		}

		err := prepare()
		attempt := &last.LocalReferenceAttempts[count]
		attempt.FinishedAt = time.Now().Unix()
		if err == nil {
			attempt.Outcome = "succeeded"
			// Publish success atomically with the encrypted bytes and fallback handle.
			return persist(ctx, "")
		}
		attempt.Outcome = "failed"
		attempt.ErrorMessage, attempt.Retryable = service.ImageReferenceDownloadFailure(err)
		if ctx.Err() != nil {
			attempt.ErrorMessage, attempt.Retryable = "image reference download interrupted", true
		}
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		persistErr := persist(writeCtx, "upscale_local_download_failed")
		cancel()
		if persistErr != nil {
			return persistErr
		}
		if ctx.Err() != nil && len(last.LocalReferenceAttempts) < service.UpscaleLocalReferenceMaxAttempts {
			return service.AsyncImageTransportFailure(ctx.Err(), *task, false, nil)
		}
		var invalid *service.AsyncImageFailure
		if errors.As(err, &invalid) {
			return invalid
		}
	}
}

func buildUpscaleUpstreamRequest(ctx context.Context, endpoint string, info *relaycommon.RelayInfo, key string, request service.AsyncImageRequest, urlInput bool) (*http.Request, error) {
	scale := float64(request.UpscaleScaleTenths) / 10
	if urlInput {
		if len(request.Parts) != 1 || request.Parts[0].URL == "" {
			return nil, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_reference_image", Message: "Original image URL is unavailable"}
		}
		body, err := common.Marshal(struct {
			Model        string  `json:"model"`
			Image        string  `json:"image"`
			Scale        float64 `json:"scale"`
			OutputFormat string  `json:"output_format"`
		}{info.UpstreamModelName, request.Parts[0].URL, scale, request.UpscaleOutputFormat})
		if err != nil {
			return nil, err
		}
		upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		upstream.Header.Set("Content-Type", "application/json")
		upstream.Header.Set("Idempotency-Key", key)
		return upstream, nil
	}
	limit := info.ChannelSetting.ImageMaxReferenceBytes
	if len(request.UpscaleInput) == 0 || limit != nil && *limit > 0 && int64(len(request.UpscaleInput)) > *limit || !service.ImageUpscaleModelSupportsInput(info.UpstreamModelName, request.UpscaleInputWidth, request.UpscaleInputHeight) {
		return nil, &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_reference_image", Message: "Original image is unavailable or exceeds the selected channel limit"}
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	// Persisting the task-derived boundary keeps the entire retry body stable.
	if err := form.SetBoundary("image-upscale-" + key[:48]); err != nil {
		return nil, err
	}
	for _, field := range []struct{ name, value string }{
		{"model", info.UpstreamModelName},
		{"scale", strconv.FormatFloat(scale, 'f', -1, 64)},
		{"output_format", request.UpscaleOutputFormat},
	} {
		if err := form.WriteField(field.name, field.value); err != nil {
			return nil, err
		}
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "image", "filename": "original." + strings.TrimPrefix(request.UpscaleInputContentType, "image/")}))
	header.Set("Content-Type", request.UpscaleInputContentType)
	file, err := form.CreatePart(header)
	if err != nil {
		return nil, err
	}
	if _, err := file.Write(request.UpscaleInput); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body.Bytes()))
	if err != nil {
		return nil, err
	}
	upstream.Header.Set("Content-Type", form.FormDataContentType())
	upstream.Header.Set("Idempotency-Key", key)
	return upstream, nil
}

func doUpscaleUpstreamRequest(client *http.Client, request *http.Request, apiKey string) (*http.Response, upscaleUpstreamResponse, error) {
	request.Header.Set("Authorization", "Bearer "+apiKey)
	response, err := client.Do(request)
	if err != nil {
		return nil, upscaleUpstreamResponse{}, err
	}
	defer response.Body.Close()
	var payload upscaleUpstreamResponse
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err == nil && len(body) > limit {
		err = errors.New("upscale response exceeds the byte limit")
	}
	if err == nil && len(body) != 0 {
		err = common.Unmarshal(body, &payload)
	}
	if err != nil && (response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= http.StatusInternalServerError) {
		// A provider or its edge may return plain text for transient errors.
		return response, upscaleUpstreamResponse{}, nil
	}
	return response, payload, err
}

func upscaleURLDownloadRefused(current, handle, model string, status int, payload upscaleUpstreamResponse, submitted bool) bool {
	if len(payload.Result.Data) != 0 || payload.Model != "" && payload.Model != model {
		return false
	}
	if payload.Billing != nil && payload.Billing.ChargedMinor != nil && *payload.Billing.ChargedMinor != 0 {
		return false
	}
	if payload.TaskID == "" {
		if !submitted || status != http.StatusBadRequest || current != handle || payload.Status != "" || payload.Billing != nil {
			return false
		}
	} else if status < http.StatusOK || status >= http.StatusMultipleChoices || payload.Status != "failed" || payload.Billing == nil || payload.Billing.ChargedMinor == nil ||
		!validUpscaleUpstreamID(payload.TaskID) || current != handle && current != payload.TaskID {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(payload.Error.Code))
	switch code {
	case "image_download_failed", "image_fetch_failed", "image_url_download_failed", "image_url_fetch_failed", "reference_download_failed", "reference_image_download_failed":
		return true
	case "invalid_image":
		message := strings.ToLower(strings.TrimSpace(payload.Error.Message))
		message = strings.TrimRight(message, ".。！!")
		if payload.TaskID == "" && payload.Error.Type == "upscale_error" &&
			message == "input image is invalid, unsupported or exceeds limits" {
			// YALI uses this HTTP 400 envelope for a URL it cannot resolve.
			// Require full local validation before changing the input transport.
			return true
		}
		switch message {
		case "image download failed", "image fetch failed", "failed to download image", "failed to fetch image", "failed to download image from url", "failed to fetch image from url", "could not download image", "could not fetch image", "下载图片失败", "图片下载失败", "无法下载图片", "原图下载失败", "无法下载原图", "参考图下载失败", "无法下载参考图":
			return true
		}
	}
	return false
}

func validUpscaleUpstreamID(id string) bool {
	return strings.HasPrefix(id, "upscale_") && len(id) > len("upscale_") && len(id) <= 191 && !strings.ContainsAny(id, "/?#\\\r\n")
}

func consumeUpscaleUpstreamResponse(ctx context.Context, task *model.AsyncImageTask, upstreamModel string, response *http.Response, payload upscaleUpstreamResponse, submitted bool, handle string) (string, error) {
	status := response.StatusCode
	retryAfter := service.ImageRetryAfter(response.Header.Get("Retry-After"), time.Now())
	if status == http.StatusTooManyRequests {
		return "", &service.AsyncImagePending{TaskId: task.UpstreamTaskId, RetryAfter: retryAfter}
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		providerCode := service.SanitizeAsyncImageDiagnostic(payload.Error.Code, 120)
		knownTask := validUpscaleUpstreamID(payload.TaskID) && (task.UpstreamTaskId == handle || task.UpstreamTaskId == payload.TaskID) && (payload.Model == "" || payload.Model == upstreamModel)
		if knownTask && task.UpstreamTaskId != payload.TaskID {
			if err := recordAsyncImageUpstreamJob(ctx, task, payload.TaskID); err != nil {
				return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_receipt_unstored", Message: "Upstream upscale task receipt could not be stored"}
			}
		}
		if submitted && payload.TaskID == "" && payload.Status == "" && payload.Billing == nil && len(payload.Result.Data) == 0 &&
			(status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden) {
			return "", &service.AsyncImageFailure{Code: 604, InternalCode: "upstream_submission_rejected", Message: "The upstream service rejected the image upscale request", HTTPStatus: status, ProviderCode: providerCode, UpstreamTerminal: true}
		}
		return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_poll_http_error", Message: "The upscale task could not be confirmed by the upstream service", HTTPStatus: status, ProviderCode: providerCode, RetryAfter: retryAfter}
	}
	id := payload.TaskID
	if !validUpscaleUpstreamID(id) || (task.UpstreamTaskId != handle && task.UpstreamTaskId != id) || (payload.Model != "" && payload.Model != upstreamModel) {
		return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_receipt_invalid", Message: "Upstream upscale task receipt is invalid"}
	}
	if task.UpstreamTaskId != id {
		if err := recordAsyncImageUpstreamJob(ctx, task, id); err != nil {
			return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_receipt_unstored", Message: "Upstream upscale task receipt could not be stored"}
		}
	}
	switch payload.Status {
	case "validating", "reserving", "queued", "running", "materializing", "settling", "releasing":
		return "", &service.AsyncImagePending{TaskId: id}
	case "failed", "cancelled", "expired":
		return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_failed", Message: "The upstream service could not complete the image upscale task", ProviderCode: service.SanitizeAsyncImageDiagnostic(payload.Error.Code, 120), ProviderStatus: payload.Status, UpstreamTerminal: true}
	case "completed":
		if submitted && len(payload.Result.Data) == 0 {
			return "", &service.AsyncImagePending{TaskId: id}
		}
		if len(payload.Result.Data) == 1 && service.PublicUpstreamAsyncResultURL(payload.Result.Data[0].URL) {
			return payload.Result.Data[0].URL, nil
		}
		return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_result_missing", Message: "The upstream service did not return one downloadable upscale result"}
	default:
		return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_status_unknown", Message: "The upstream service returned an unknown upscale task status"}
	}
}
