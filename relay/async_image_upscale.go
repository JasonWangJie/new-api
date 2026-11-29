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

func validateAsyncImageUpscaleOutput(request service.AsyncImageRequest, images []service.ImageBytes) error {
	if len(images) != 1 || images[0].Width != request.UpscaleWidth || images[0].Height != request.UpscaleHeight || images[0].ContentType != "image/"+request.UpscaleOutputFormat {
		return &service.AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed", Message: "Upstream upscale result does not match the requested dimensions or format"}
	}
	return nil
}

type upscaleUpstreamResponse struct {
	TaskID string `json:"task_id"`
	Model  string `json:"model"`
	Status string `json:"status"`
	Error  struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	} `json:"result"`
}

func executeUpscaleUpstream(ctx context.Context, task *model.AsyncImageTask, request service.AsyncImageRequest, info *relaycommon.RelayInfo, beforeInvoke func() error) (string, error) {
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
	key := strings.TrimPrefix(handle, "yali:")
	var response *http.Response
	var payload upscaleUpstreamResponse
	if current := task.UpstreamTaskId; current != "" {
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
		if response.StatusCode != http.StatusNotFound || current != handle {
			return consumeUpscaleUpstreamResponse(ctx, task, info.UpstreamModelName, response, payload, false, handle)
		}
	}
	limit := info.ChannelSetting.ImageMaxReferenceBytes
	if len(request.UpscaleInput) == 0 || limit != nil && *limit > 0 && int64(len(request.UpscaleInput)) > *limit || !service.ImageUpscaleModelSupportsInput(info.UpstreamModelName, request.UpscaleInputWidth, request.UpscaleInputHeight) {
		return "", &service.AsyncImageFailure{Code: 604, InternalCode: "invalid_reference_image", Message: "Original image is unavailable or exceeds the selected channel limit"}
	}
	submit, err := buildUpscaleUpstreamRequest(ctx, base.String()+upscaleSubmitPath, info.UpstreamModelName, key, request)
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
	return consumeUpscaleUpstreamResponse(ctx, task, info.UpstreamModelName, response, payload, true, handle)
}

func buildUpscaleUpstreamRequest(ctx context.Context, endpoint, model, key string, request service.AsyncImageRequest) (*http.Request, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	// Persisting the task-derived boundary keeps the entire retry body stable.
	if err := form.SetBoundary("image-upscale-" + key[:48]); err != nil {
		return nil, err
	}
	for _, field := range []struct{ name, value string }{
		{"model", model},
		{"scale", strconv.FormatFloat(float64(request.UpscaleScaleTenths)/10, 'f', -1, 64)},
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
	if err != nil && (response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices) {
		// A provider or its edge may return plain text for capacity or 404.
		err = nil
	}
	return response, payload, err
}

func consumeUpscaleUpstreamResponse(ctx context.Context, task *model.AsyncImageTask, upstreamModel string, response *http.Response, payload upscaleUpstreamResponse, submitted bool, handle string) (string, error) {
	status := response.StatusCode
	retryAfter := service.ImageRetryAfter(response.Header.Get("Retry-After"), time.Now())
	if status == http.StatusTooManyRequests {
		return "", &service.AsyncImagePending{TaskId: task.UpstreamTaskId, RetryAfter: retryAfter}
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		providerCode := service.SanitizeAsyncImageDiagnostic(payload.Error.Code, 120)
		if submitted && (status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden || status == http.StatusUnprocessableEntity) {
			return "", &service.AsyncImageFailure{Code: 604, InternalCode: "upstream_submission_rejected", Message: "The upstream service rejected the image upscale request", HTTPStatus: status, ProviderCode: providerCode, UpstreamTerminal: true}
		}
		return "", &service.AsyncImageFailure{Code: 606, InternalCode: "upstream_poll_http_error", Message: "The upscale task could not be confirmed by the upstream service", HTTPStatus: status, ProviderCode: providerCode, RetryAfter: retryAfter}
	}
	id := payload.TaskID
	if !strings.HasPrefix(id, "upscale_") || len(id) > 191 || strings.ContainsAny(id, "/?#\\\r\n") || (task.UpstreamTaskId != handle && task.UpstreamTaskId != id) || (payload.Model != "" && payload.Model != upstreamModel) {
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
