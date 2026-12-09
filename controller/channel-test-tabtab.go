package controller

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func applyInteractiveTabtabImageDimensions(body []byte, info *relaycommon.RelayInfo, input *channelTestInput) ([]byte, error) {
	capability := service.TabtabImageCapability(info.UpstreamModelName, info.ChannelOtherSettings.TabtabImageModelProfiles)
	var fields map[string]common.RawMessage
	if err := common.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	if slices.Contains(capability.Parameters, "width") {
		// The GPT Task API uses the same pixel size as the OpenAI workbench.
		size, err := service.MapOpenAIImageDimensions(input.Resolution, input.AspectRatio)
		if err != nil {
			return nil, err
		}
		fields["size"] = common.RawMessage(strconv.Quote(size))
	} else {
		if slices.Contains(capability.Parameters, "resolution") {
			fields["resolution"] = common.RawMessage(strconv.Quote(input.Resolution))
		}
		if slices.Contains(capability.Parameters, "aspect_ratio") && input.AspectRatio != "auto" {
			fields["aspect_ratio"] = common.RawMessage(strconv.Quote(input.AspectRatio))
		}
	}
	return common.Marshal(fields)
}

const (
	channelTestImagePendingCode           types.ErrorCode = "channel_test_upstream_image_pending"
	channelTestImageAcceptanceUnknownCode types.ErrorCode = "channel_test_upstream_acceptance_unknown"
	channelTestImageFailedCode            types.ErrorCode = "channel_test_upstream_image_failed"
	channelTestImagePreviewFailedCode     types.ErrorCode = "channel_test_upstream_image_preview_failed"
)

func interactiveChannelImageOperation(input *channelTestInput) string {
	if len(input.ImageURLs) > 0 {
		return dto.UpstreamAsyncOperationEdit
	}
	return dto.UpstreamAsyncOperationGenerate
}

// A probe owns one upstream submission without creating a site task or
// entering the site's billing lifecycle.
func runInteractiveAsyncImageTest(c *gin.Context, info *relaycommon.RelayInfo, adaptor relaychannel.Adaptor, input *channelTestInput, profile *dto.UpstreamAsyncProfile, body []byte) (*channelTestOutput, *types.NewAPIError) {
	ctx := c.Request.Context()
	tabtab := info.ChannelType == constant.ChannelTypeTabTab
	if tabtab {
		var err error
		body, err = service.TabtabImageSubmission(body, info.UpstreamModelName, 1, info.ChannelOtherSettings.TabtabImageModelProfiles)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed)
		}
	}
	values := service.UpstreamAsyncTemplateContext{
		Model: info.OriginModelName, UpstreamModel: info.UpstreamModelName, APIKey: info.ApiKey,
	}
	var submit *http.Request
	if profile.Submit.Request != nil {
		var source map[string]any
		if err := common.Unmarshal(body, &source); err != nil || source == nil {
			return nil, types.NewError(errors.New("Image test submit source must be a JSON object"), types.ErrorCodeConvertRequestFailed)
		}
		source["model"], source["prompt"], source["n"], source["create_count"] = input.Model, input.Prompt, 1, 1
		source["resolution"], source["aspect_ratio"] = input.Resolution, input.AspectRatio
		if len(input.imageReferences) > 0 {
			source["image_urls"] = input.imageReferences
		}
		var err error
		submit, err = service.BuildUpstreamAsyncSubmitRequest(ctx, info.ChannelBaseUrl, profile, values, source, bytes.NewReader(body), "application/json")
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed)
		}
		if err := service.ValidateUpstreamAsyncImageSubmitCount(submit, 1); err != nil {
			return nil, types.NewError(err, types.ErrorCodeChannelParamOverrideInvalid)
		}
		if !tabtab && len(input.imageReferences) > 0 && profile.Submit.Request.Body != nil {
			reader, err := submit.GetBody()
			if err != nil {
				return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed)
			}
			encoded, err := io.ReadAll(reader)
			_ = reader.Close()
			if err != nil {
				return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed)
			}
			if !slices.ContainsFunc(interactiveChannelTestImageSequences(encoded), func(sequence []string) bool {
				return slices.Equal(sequence, input.imageReferences)
			}) {
				return nil, types.NewError(errors.New("Channel parameter overrides cannot replace or remove the test reference images"), types.ErrorCodeChannelParamOverrideInvalid)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, types.NewError(err, types.ErrorCodeDoRequestFailed)
	}
	acceptanceUnknown := types.NewError(errors.New("Could not confirm whether the upstream accepted the image task."), channelTestImageAcceptanceUnknownCode)
	var response *http.Response
	var err error
	if submit != nil {
		var credentials []string
		for name, values := range submit.Header {
			if !strings.EqualFold(name, "Content-Type") {
				credentials = append(credentials, values...)
			}
		}
		common.SetContextKey(c, constant.ContextKeyChannelTestCredentials, credentials)
		response, err = relaychannel.DoRequest(c, submit, info)
	} else {
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		c.Request.ContentLength = int64(len(body))
		var raw any
		raw, err = adaptor.DoRequest(c, info, bytes.NewReader(body))
		response, _ = raw.(*http.Response)
	}
	if err != nil || response == nil {
		return nil, acceptanceUnknown
	}
	credentials := common.GetContextKeyStringSlice(c, constant.ContextKeyChannelTestCredentials)
	for _, value := range profile.Poll.Request.Headers {
		credentials = append(credentials, value)
	}
	common.SetContextKey(c, constant.ContextKeyChannelTestCredentials, credentials)
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		if tabtab {
			failure := service.ClassifyTabtabImageHTTPFailure(ctx, response, c.GetString("status_code_mapping"))
			if failure.SubmissionRejected {
				return nil, types.NewError(failure, types.ErrorCodeBadResponseStatusCode)
			}
		} else if status := response.StatusCode; status >= http.StatusBadRequest && status < http.StatusInternalServerError && status != http.StatusRequestTimeout {
			return nil, readInteractiveChannelTestError(c, response)
		} else {
			service.CloseResponseBodyGracefully(response)
		}
		return nil, acceptanceUnknown
	}
	normalized, err := readInteractiveAsyncImageTaskResponse(response, info.ChannelBaseUrl, "", tabtab)
	if err == nil {
		values.TaskID, err = service.ParseUpstreamAsyncTaskID(profile, normalized)
	}
	if err != nil {
		return nil, acceptanceUnknown
	}
	resultUnknown := types.NewError(errors.New("The upstream accepted the image task, but its result could not be confirmed."), channelTestImagePendingCode)
	result, err := service.ParseUpstreamAsyncPollResponse(profile, normalized)
	if err != nil {
		return nil, resultUnknown
	}

	cfg := service.DefaultImageRuntimeConfig()
	if input.imageResultConfig.DownloadMaxBytes > 0 {
		cfg = input.imageResultConfig
	}
	ticker := time.NewTicker(time.Duration(cfg.PollInterval) * time.Second)
	defer ticker.Stop()
	for waitBeforePolling := false; ; waitBeforePolling = true {
		switch result.Status {
		case model.TaskStatusSuccess:
			download := service.DownloadUpstreamAsyncImages
			if tabtab {
				download = service.DownloadTianyueImages
			}
			images, err := download(ctx, result.URLs, profile, info.ChannelBaseUrl, info.ChannelSetting.Proxy, values, cfg)
			if err != nil {
				return nil, types.NewError(err, channelTestImagePreviewFailedCode)
			}
			preview, err := channelTestImagePreview(images[0], input)
			if err != nil {
				return nil, types.NewError(err, channelTestImagePreviewFailedCode)
			}
			return &channelTestOutput{Model: input.Model, Mode: input.Mode, EndpointType: input.EndpointType, Image: preview}, nil
		case model.TaskStatusFailure:
			message := result.Reason
			if message == "" {
				message = "The upstream image task failed."
			}
			return nil, types.NewError(errors.New(message), channelTestImageFailedCode)
		}
		if waitBeforePolling {
			select {
			case <-ctx.Done():
				return nil, resultUnknown
			case <-ticker.C:
			}
		}
		response, err = service.PollUpstreamAsync(ctx, info.ChannelBaseUrl, info.ChannelSetting.Proxy, profile, values)
		if err != nil {
			// Only the already-accepted task's read can be retried.
			continue
		}
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= http.StatusInternalServerError {
			service.CloseResponseBodyGracefully(response)
			continue
		}
		normalized, err = readInteractiveAsyncImageTaskResponse(response, info.ChannelBaseUrl, values.TaskID, tabtab)
		if err != nil {
			return nil, resultUnknown
		}
		result, err = service.ParseUpstreamAsyncPollResponse(profile, normalized)
		if err != nil || result.Status == model.TaskStatusUnknown {
			return nil, resultUnknown
		}
	}
}

func readInteractiveAsyncImageTaskResponse(response *http.Response, baseURL, taskID string, tabtab bool) ([]byte, error) {
	defer service.CloseResponseBodyGracefully(response)
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, errors.New("Upstream image task status could not be read")
	}
	body, err := service.ReadUpstreamAsyncResponse(response, 64<<10)
	if err != nil || !tabtab {
		return body, err
	}
	return service.NormalizeTabtabImageTask(body, baseURL, taskID)
}
