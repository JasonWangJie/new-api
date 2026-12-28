package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/ali"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func convertChatCompatibilityRequest(t *testing.T, request *dto.GeneralOpenAIRequest, channelType int, mapping map[string]string) []byte {
	t.Helper()
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })
	settings := model_setting.GetGlobalSettings()
	oldPassThrough, oldBlacklist := settings.PassThroughRequestEnabled, settings.ThinkingModelBlacklist
	oldEffortTailModels := settings.EffortTailModelIDs
	settings.PassThroughRequestEnabled = false
	settings.ThinkingModelBlacklist = nil
	settings.EffortTailModelIDs = []string{"gpt-5.1-codex-max"}
	t.Cleanup(func() {
		settings.PassThroughRequestEnabled = oldPassThrough
		settings.ThinkingModelBlacklist = oldBlacklist
		settings.EffortTailModelIDs = oldEffortTailModels
	})

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	if mapping != nil {
		encoded, err := common.Marshal(mapping)
		require.NoError(t, err)
		c.Set("model_mapping", string(encoded))
	}
	info := &relaycommon.RelayInfo{
		OriginModelName: request.Model,
		Request:         request,
		RelayFormat:     types.RelayFormatOpenAI,
		IsStream:        request.IsStream(nil),
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:          channelType,
			UpstreamModelName:    request.Model,
			SupportStreamOptions: true,
		},
	}
	require.NoError(t, helper.ModelMappedHelper(c, info, request))
	require.NoError(t, helper.ApplyReasoningModelSuffix(c, info, request))
	var converted any
	var err error
	if channelType == constant.ChannelTypeAli {
		converted, err = (&ali.Adaptor{}).ConvertOpenAIRequest(c, info, request)
	} else {
		converted, err = (&openai.Adaptor{}).ConvertOpenAIRequest(c, info, request)
	}
	require.NoError(t, err)
	encoded, err := common.Marshal(converted)
	require.NoError(t, err)
	return encoded
}

func TestChannelTestOpenAIChatCompatibility(t *testing.T) {
	for _, tt := range []struct {
		name        string
		model       string
		upstream    string
		endpoint    string
		channelType int
		stream      bool
		wantLimit   string
	}{
		{name: "GPT6 automatic", model: "gpt-6-astra", upstream: "gpt-6-astra", channelType: constant.ChannelTypeOpenAI, wantLimit: "max_completion_tokens"},
		{name: "GPT6 explicit Azure stream", model: "gpt-6-astra", upstream: "gpt-6-astra", endpoint: string(constant.EndpointTypeOpenAI), channelType: constant.ChannelTypeAzure, stream: true, wantLimit: "max_completion_tokens"},
		{name: "alias maps to GPT6", model: "customer-model", upstream: "gpt-6-astra", channelType: constant.ChannelTypeOpenAI, wantLimit: "max_completion_tokens"},
		{name: "GPT5 alias maps to Qwen", model: "gpt-5.6-luna", upstream: "qwen-turbo", channelType: constant.ChannelTypeAli, wantLimit: "max_tokens"},
		{name: "GPT5 stream", model: "gpt-5.6-luna", upstream: "gpt-5.6-luna", channelType: constant.ChannelTypeOpenAI, stream: true, wantLimit: "max_completion_tokens"},
		{name: "GPT4 explicit", model: "gpt-4.1", upstream: "gpt-4.1", endpoint: string(constant.EndpointTypeOpenAI), channelType: constant.ChannelTypeOpenAI, wantLimit: "max_tokens"},
		{name: "o series", model: "o3-mini", upstream: "o3-mini", channelType: constant.ChannelTypeAzure, wantLimit: "max_completion_tokens"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request, ok := buildTestRequest(tt.model, tt.endpoint, &model.Channel{}, tt.stream).(*dto.GeneralOpenAIRequest)
			require.True(t, ok)
			encoded := convertChatCompatibilityRequest(t, request, tt.channelType, map[string]string{tt.model: tt.upstream})
			want := map[string]any{
				"model":      tt.upstream,
				"messages":   []dto.Message{{Role: "user", Content: "hi"}},
				"stream":     tt.stream,
				tt.wantLimit: 16,
			}
			if tt.stream {
				want["stream_options"] = map[string]any{"include_usage": true}
			}
			wantJSON, err := common.Marshal(want)
			require.NoError(t, err)
			assert.JSONEq(t, string(wantJSON), string(encoded))
		})
	}
}

func TestOpenAIChatSamplingCompatibility(t *testing.T) {
	const sampling = `{"temperature":0.2,"top_p":0.8,"logprobs":true,"top_logprobs":5}`
	for _, tt := range []struct {
		name       string
		model      string
		effort     string
		reasoning  string
		mapping    map[string]string
		zeroValues bool
		wantModel  string
		wantEffort string
		wantRole   string
		wantParams string
	}{
		{name: "GPT5.1 explicit none", model: "gpt-5.1", effort: "none", wantEffort: "none", wantRole: "developer", wantParams: sampling},
		{name: "GPT5.2 default none", model: "gpt-5.2", wantRole: "developer", wantParams: sampling},
		{name: "GPT5.2 dated snapshot", model: "gpt-5.2-2025-12-11", wantRole: "developer", wantParams: sampling},
		{name: "GPT5.4 reasoning", model: "gpt-5.4", effort: "high", wantEffort: "high", wantRole: "developer", wantParams: `{}`},
		{name: "GPT5.4 snapshot none", model: "gpt-5.4-2026-03-05", effort: "none", wantEffort: "none", wantRole: "developer", wantParams: sampling},
		{name: "explicit zero values", model: "gpt-5.4", effort: "none", zeroValues: true, wantEffort: "none", wantRole: "developer", wantParams: `{"temperature":0,"top_p":0,"logprobs":false}`},
		{name: "GPT5 original", model: "gpt-5", wantRole: "developer", wantParams: `{}`},
		{name: "GPT5.6 existing policy", model: "gpt-5.6-luna", wantRole: "developer", wantParams: `{}`},
		{name: "pro variant", model: "gpt-5.2-pro-2025-12-11", wantRole: "developer", wantParams: `{}`},
		{name: "chat variant", model: "gpt-5.2-chat-latest", wantRole: "developer", wantParams: `{}`},
		{name: "codex model name keeps max", model: "gpt-5.1-codex-max", wantRole: "developer", wantParams: `{}`},
		{name: "GPT6", model: "gpt-6-astra", wantRole: "developer", wantParams: `{}`},
		{name: "GPT6 snapshot", model: "gpt-6-astra-2026-09-03", wantRole: "developer", wantParams: `{}`},
		{name: "GPT6 effort suffix", model: "gpt-6-astra-high", wantModel: "gpt-6-astra", wantEffort: "high", wantRole: "developer", wantParams: `{}`},
		{name: "none effort suffix", model: "gpt-5.2-none", wantModel: "gpt-5.2", wantEffort: "none", wantRole: "developer", wantParams: sampling},
		{name: "modifier overrides explicit effort", model: "gpt-5.2@thinking:off", effort: "high", wantModel: "gpt-5.2", wantEffort: "none", wantRole: "developer", wantParams: sampling},
		{name: "mapped modifier wins", model: "customer-model@thinking:off", mapping: map[string]string{"customer-model": "gpt-5.2@effort:high"}, wantModel: "gpt-5.2", wantEffort: "high", wantRole: "developer", wantParams: `{}`},
		{name: "nested reasoning disabled", model: "gpt-5.2", reasoning: `{"enabled":false}`, wantEffort: "none", wantRole: "developer", wantParams: sampling},
		{name: "o1 mini role exception", model: "o1-mini", wantRole: "system", wantParams: `{"top_p":0.8,"logprobs":true,"top_logprobs":5}`},
		{name: "GPT4 unchanged", model: "gpt-4.1", wantRole: "system", wantParams: sampling},
		{name: "future model unchanged", model: "gpt-7", wantRole: "system", wantParams: sampling},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := &dto.GeneralOpenAIRequest{
				Model: tt.model,
				Messages: []dto.Message{
					{Role: "system", Content: "first instruction"},
					{Role: "system", Content: "second instruction"},
					{Role: "user", Content: "hi"},
				},
				ReasoningEffort: tt.effort,
			}
			require.NoError(t, common.UnmarshalJsonStr(sampling, request))
			if tt.reasoning != "" {
				request.Reasoning = []byte(tt.reasoning)
			}
			if tt.zeroValues {
				request.Temperature = lo.ToPtr(0.0)
				request.TopP = lo.ToPtr(0.0)
				request.LogProbs = lo.ToPtr(false)
				request.TopLogProbs = nil
			}
			encoded := convertChatCompatibilityRequest(t, request, constant.ChannelTypeOpenAI, tt.mapping)
			var want map[string]any
			require.NoError(t, common.UnmarshalJsonStr(tt.wantParams, &want))
			want["model"] = tt.model
			if tt.wantModel != "" {
				want["model"] = tt.wantModel
			}
			want["messages"] = []dto.Message{
				{Role: tt.wantRole, Content: "first instruction"},
				{Role: "system", Content: "second instruction"},
				{Role: "user", Content: "hi"},
			}
			if tt.wantEffort != "" {
				want["reasoning_effort"] = tt.wantEffort
			}
			wantJSON, err := common.Marshal(want)
			require.NoError(t, err)
			assert.JSONEq(t, string(wantJSON), string(encoded))
		})
	}
}

func TestOpenAIChatTokenLimitCompatibility(t *testing.T) {
	for _, modelName := range []string{"gpt-5", "o3-mini", "gpt-6-astra"} {
		for _, tt := range []struct {
			name  string
			input string
			want  string
		}{
			{name: "omitted", input: `{}`, want: `{}`},
			{name: "legacy only", input: `{"max_tokens":100}`, want: `{"max_completion_tokens":100}`},
			{name: "completion only", input: `{"max_completion_tokens":50}`, want: `{"max_completion_tokens":50}`},
			{name: "both positive stay present", input: `{"max_tokens":100,"max_completion_tokens":50}`, want: `{"max_tokens":100,"max_completion_tokens":50}`},
			{name: "zero completion falls back", input: `{"max_tokens":100,"max_completion_tokens":0}`, want: `{"max_completion_tokens":100}`},
			{name: "legacy zero stays present", input: `{"max_tokens":0}`, want: `{"max_tokens":0}`},
			{name: "completion zero stays present", input: `{"max_completion_tokens":0}`, want: `{"max_completion_tokens":0}`},
			{name: "both zero stay present", input: `{"max_tokens":0,"max_completion_tokens":0}`, want: `{"max_tokens":0,"max_completion_tokens":0}`},
		} {
			t.Run(modelName+"/"+tt.name, func(t *testing.T) {
				request := &dto.GeneralOpenAIRequest{Model: modelName, Messages: []dto.Message{{Role: "user", Content: "hi"}}}
				require.NoError(t, common.UnmarshalJsonStr(tt.input, request))
				encoded := convertChatCompatibilityRequest(t, request, constant.ChannelTypeOpenAI, nil)
				want := dto.GeneralOpenAIRequest{Model: modelName, Messages: []dto.Message{{Role: "user", Content: "hi"}}}
				require.NoError(t, common.UnmarshalJsonStr(tt.want, &want))
				wantJSON, err := common.Marshal(want)
				require.NoError(t, err)
				assert.JSONEq(t, string(wantJSON), string(encoded))
			})
		}
	}
}

func TestDirectOpenAIResponsesKeepsExistingParameters(t *testing.T) {
	const body = `{"model":"gpt-6-astra","input":"hi","max_output_tokens":100,"temperature":0.2,"top_p":0.8,"top_logprobs":5,"include":["message.output_text.logprobs"],"reasoning":{"effort":"high"}}`
	var request dto.OpenAIResponsesRequest
	require.NoError(t, common.UnmarshalJsonStr(body, &request))
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-6-astra",
		RelayFormat:     types.RelayFormatOpenAIResponses,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       constant.ChannelTypeOpenAI,
			UpstreamModelName: "gpt-6-astra",
		},
	}
	converted, err := (&openai.Adaptor{}).ConvertOpenAIResponsesRequest(nil, info, request)
	require.NoError(t, err)
	encoded, err := common.Marshal(converted)
	require.NoError(t, err)
	assert.JSONEq(t, body, string(encoded))
}

func TestInteractiveChannelTestReturnsSelectedModelOutputWithoutSiteBilling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, _ := newAuditTestDatabase(t, "sqlite", "")
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.User{}, &model.Log{}, &model.AsyncImageTask{}, &model.Option{}))
	previousDB, previousLog := model.DB, model.LOG_DB
	previousRedis, previousCache, previousConsumeLog := common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled
	previousStreamingTimeout := constant.StreamingTimeout
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = false, false, true
	constant.StreamingTimeout = 10
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLog
		common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = previousRedis, previousCache, previousConsumeLog
		constant.StreamingTimeout = previousStreamingTimeout
	})
	service.InitHttpClient()
	user := model.User{Username: "channel-tester", Group: "default", Quota: 10000}
	require.NoError(t, db.Create(&user).Error)

	var pngBody bytes.Buffer
	require.NoError(t, png.Encode(&pngBody, image.NewRGBA(image.Rect(0, 0, 3, 2))))
	imageBase64 := base64.StdEncoding.EncodeToString(pngBody.Bytes())
	geminiImage := `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` +
		imageBase64 + `"}}]}}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":2}}`
	const prompt = "Type and verify this test prompt"
	const firstReference = "https://images.example.com/first.png"
	const secondReference = "https://images.example.com/second.webp"
	references := []string{firstReference, secondReference}
	const overrideCredential = "provider-opaque-override-credential"
	const oauthAccessToken = "provider-opaque-oauth-access-token"
	const unknownUpstreamErrorCode = "upstream-private-opaque-code"
	for _, scenario := range []struct {
		name, model, promptPath, result string
		channelType                     int
		mode, defaultMode               string
		endpoint                        constant.EndpointType
		requestPath                     string
		expectedText                    string
		expectedErrorCode               types.ErrorCode
		imageURLs                       []string
		referencePath                   string
		resolution, ratio, size         string
		explicitSize                    string
	}{
		{
			name: "chat", model: "unpriced-interactive-model", channelType: constant.ChannelTypeOpenAI,
			mode: channelTestModeChat, endpoint: constant.EndpointTypeOpenAI, requestPath: "/v1/chat/completions",
			promptPath: "messages.0.content", result: `{"choices":[{"message":{"role":"assistant","content":"Hello from this channel","reasoning_content":"hidden reasoning"}}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`,
			expectedText: "Hello from this channel",
		},
		{
			name: "upstream error masks raw keys and override values", model: "unpriced-interactive-model", channelType: constant.ChannelTypeOpenAI,
			mode: channelTestModeChat, endpoint: constant.EndpointTypeOpenAI, requestPath: "/v1/chat/completions",
			promptPath: "messages.0.content", result: `{"error":{"type":"upstream_error","code":"` + unknownUpstreamErrorCode +
				`","message":"Rejected fixture-credential and ` + overrideCredential + `"}}`,
			expectedText: "Rejected *** and ***", expectedErrorCode: types.ErrorCodeBadResponse,
		},
		{
			name: "Codex stream masks nested OAuth access token", model: "gpt-6.1-sol", channelType: constant.ChannelTypeCodex,
			mode: channelTestModeChat, endpoint: constant.EndpointTypeOpenAIResponse, requestPath: "/backend-api/codex/responses",
			promptPath: "input.0.content",
			result: `data: {"type":"response.output_text.delta","delta":"The reflected token was ` + oauthAccessToken + `"}` + "\n\n" +
				`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":5,"output_tokens":5}}}` + "\n\n",
			expectedText: "The reflected token was ***",
		},
		{
			name: "mapped OpenAI image", model: "custom-model-alias", channelType: constant.ChannelTypeOpenAI,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeImageGeneration, requestPath: "/v1/images/generations",
			promptPath: "prompt", result: `{"data":[{"b64_json":"` + imageBase64 + `"}]}`,
			imageURLs: []string{" ", "\t"},
			size:      "1536x1024",
		},
		{
			name: "mapped OpenAI image automatic aspect ratio", model: "custom-model-alias", channelType: constant.ChannelTypeOpenAI,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeImageGeneration, requestPath: "/v1/images/generations",
			promptPath: "prompt", result: `{"data":[{"b64_json":"` + imageBase64 + `"}]}`,
			resolution: "4K", ratio: "auto", size: "auto",
		},
		{
			name: "mapped OpenAI image with references", model: "custom-model-alias", channelType: constant.ChannelTypeOpenAI,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeImageGeneration, requestPath: "/v1/images/edits",
			promptPath: "prompt", result: `{"data":[{"b64_json":"` + imageBase64 + `"}]}`,
			imageURLs: []string{" " + firstReference + " ", "", secondReference}, referencePath: "images.#.image_url",
			resolution: "2K", ratio: "1:1", size: "2048x2048",
		},
		{
			name: "native Gemini image", model: "gemini-3-pro-image-preview", channelType: constant.ChannelTypeGemini,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeGemini, requestPath: "/v1beta/models/gemini-3-pro-image-preview:generateContent",
			promptPath: "contents.0.parts.0.text", result: geminiImage,
			imageURLs: references, referencePath: "contents.0.parts.#.fileData.fileUri",
			resolution: "4K", ratio: "3:4",
		},
		{
			name: "Gemini alias manual image mode", model: "gemini-nano-banana-2.1", channelType: constant.ChannelTypeGemini,
			mode: channelTestModeImage, defaultMode: channelTestModeChat, endpoint: constant.EndpointTypeGemini,
			requestPath: "/v1beta/models/gemini-nano-banana-2.1:generateContent", promptPath: "contents.0.parts.0.text",
			result: geminiImage,
		},
		{
			name: "native Gemini image automatic aspect ratio", model: "gemini-3-pro-image-preview", channelType: constant.ChannelTypeGemini,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeGemini, requestPath: "/v1beta/models/gemini-3-pro-image-preview:generateContent",
			promptPath: "contents.0.parts.0.text", result: geminiImage,
			resolution: "2K", ratio: "auto",
		},
		{
			name: "configured Gemini 8K generation", model: "gemini-nano-banana-3", channelType: constant.ChannelTypeGemini,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeGemini, requestPath: "/v1beta/models/gemini-nano-banana-3:generateContent",
			promptPath: "contents.0.parts.0.text", result: geminiImage, resolution: "8K", ratio: "1:1",
		},
		{
			name: "native xAI image", model: "grok-imagine-image", channelType: constant.ChannelTypeXai,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeImageGeneration, requestPath: "/v1/images/generations",
			promptPath: "prompt", result: `{"data":[{"b64_json":"` + imageBase64 + `"}]}`,
			resolution: "2K", ratio: "3:4",
		},
		{
			name: "VolcEngine image with references", model: "doubao-seedream-5-0-lite-fixture", channelType: constant.ChannelTypeVolcEngine,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeImageGeneration, requestPath: "/api/v3/images/generations",
			promptPath: "prompt", result: `{"data":[{"b64_json":"` + imageBase64 + `"}]}`,
			imageURLs: references, referencePath: "image",
			size: "1536x1024",
		},
		{
			name: "Advanced Custom image translates ordered references", model: "seedream-5.5", channelType: constant.ChannelTypeAdvancedCustom,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeImageGeneration, requestPath: "/api/v3/images/generations",
			promptPath: "prompt", result: `{"data":[{"b64_json":"` + imageBase64 + `"}]}`,
			imageURLs: references, referencePath: "image",
			resolution: "4K", ratio: "3:4", size: "2494x3325",
		},
		{
			name: "Advanced Custom Seedream preserves a supplied size", model: "seedream-5.5", channelType: constant.ChannelTypeAdvancedCustom,
			mode: channelTestModeImage, endpoint: constant.EndpointTypeImageGeneration, requestPath: "/api/v3/images/generations",
			promptPath: "prompt", result: `{"data":[{"b64_json":"` + imageBase64 + `"}]}`,
			imageURLs: references, referencePath: "image",
			resolution: "4K", ratio: "3:4", size: "3840x2160", explicitSize: "3840x2160",
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var requests atomic.Int32
			resolution, ratio := scenario.resolution, scenario.ratio
			if resolution == "" {
				resolution = "1K"
			}
			if ratio == "" {
				ratio = "16:9"
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var input common.RawMessage
				if !assert.NoError(t, common.DecodeJson(r.Body, &input)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, scenario.requestPath, r.URL.Path)
				assert.Equal(t, prompt, gjson.GetBytes(input, scenario.promptPath).String())
				if scenario.referencePath != "" {
					actual := gjson.GetBytes(input, scenario.referencePath).Array()
					if assert.Len(t, actual, len(references)) {
						for index, reference := range references {
							assert.Equal(t, reference, actual[index].String())
						}
					}
				} else if scenario.mode == channelTestModeImage {
					assert.False(t, gjson.GetBytes(input, "images").Exists())
				}
				switch scenario.endpoint {
				case constant.EndpointTypeImageGeneration:
					upstreamModel := scenario.model
					switch scenario.channelType {
					case constant.ChannelTypeOpenAI:
						upstreamModel = "gpt-image-2.5-flare"
						if scenario.resolution == "2K" {
							upstreamModel = "mapped-for-2k"
						}
					case constant.ChannelTypeAdvancedCustom:
						upstreamModel = "Seedream 5.5"
						assert.False(t, gjson.GetBytes(input, "images").Exists())
						assert.True(t, gjson.GetBytes(input, "watermark").Exists())
						assert.False(t, gjson.GetBytes(input, "watermark").Bool())
					}
					assert.Equal(t, upstreamModel, gjson.GetBytes(input, "model").String())
					assert.EqualValues(t, 1, gjson.GetBytes(input, "n").Int())
					if scenario.channelType == constant.ChannelTypeXai {
						assert.False(t, gjson.GetBytes(input, "size").Exists())
						assert.Equal(t, strings.ToLower(resolution), gjson.GetBytes(input, "resolution").String())
						assert.Equal(t, ratio, gjson.GetBytes(input, "aspect_ratio").String())
					} else {
						assert.Equal(t, scenario.size, gjson.GetBytes(input, "size").String())
					}
				case constant.EndpointTypeGemini:
					assert.Equal(t, "IMAGE", gjson.GetBytes(input, "generationConfig.responseModalities.1").String())
					assert.Equal(t, resolution, gjson.GetBytes(input, "generationConfig.imageConfig.imageSize").String())
					aspectRatio := gjson.GetBytes(input, "generationConfig.imageConfig.aspectRatio")
					if ratio == "auto" {
						assert.False(t, aspectRatio.Exists())
					} else {
						assert.Equal(t, ratio, aspectRatio.String())
					}
				}
				if scenario.channelType == constant.ChannelTypeCodex {
					assert.Equal(t, "Bearer "+oauthAccessToken, r.Header.Get("Authorization"))
					assert.True(t, gjson.GetBytes(input, "stream").Bool())
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				if scenario.expectedErrorCode != "" {
					assert.Equal(t, overrideCredential, r.Header.Get("X-Fixture"))
				}
				_, _ = w.Write([]byte(scenario.result))
			}))
			defer upstream.Close()
			channel := model.Channel{
				Type: scenario.channelType, Models: scenario.model, BaseURL: &upstream.URL, Key: "fixture-credential",
				TestTime: 700, ResponseTime: 800, Status: common.ChannelStatusEnabled,
			}
			if scenario.resolution == "8K" {
				channel.SetSetting(dto.ChannelSettings{ImageExtendedResolutions: map[string]dto.ImageExtendedResolution{
					scenario.model: {TextToImage: []string{"8K"}},
				}})
			}
			if scenario.model == "custom-model-alias" {
				channel.ModelMapping = lo.ToPtr(`{"custom-model-alias":"alias-hop","alias-hop":"gpt-image-2.5-flare"}`)
				if scenario.resolution == "2K" {
					channel.SetSetting(dto.ChannelSettings{ImageResolutionModelMapping: dto.ImageResolutionModelMapping{
						scenario.model: {"2K": "mapped-for-2k"},
					}})
				}
			}
			if scenario.channelType == constant.ChannelTypeAdvancedCustom {
				channel.ModelMapping = lo.ToPtr(`{"seedream-5.5":"Seedream 5.5"}`)
				channel.OtherSettings = `{"advanced_custom":{"advanced_routes":[` +
					`{"incoming_path":"/v1/images/generations","upstream_path":"/api/v3/images/generations"},` +
					`{"incoming_path":"/v1/images/edits","upstream_path":"/api/v3/images/generations"}]}}`
				channel.ParamOverride = lo.ToPtr(`{"operations":[` +
					`{"mode":"copy","from":"images.#.image_url","to":"image"},` +
					`{"mode":"delete","path":"images"},` +
					`{"mode":"set","path":"watermark","value":false}]}`)
			}
			if scenario.expectedErrorCode != "" {
				channel.HeaderOverride = lo.ToPtr(`{"x-fixture":"` + overrideCredential + `"}`)
			}
			if scenario.channelType == constant.ChannelTypeCodex {
				channel.Key = `{"account_id":"fixture-account","access_token":"` + oauthAccessToken + `"}`
			}
			require.NoError(t, db.Create(&channel).Error)
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Set("id", user.Id) })
			router.GET("/test/:id/options", GetChannelTestOptions)
			router.POST("/test/:id", RunInteractiveChannelTest)
			path := "/test/" + strconv.Itoa(channel.Id)
			options := httptest.NewRecorder()
			router.ServeHTTP(options, httptest.NewRequest(http.MethodGet, path+"/options", nil))
			require.Equal(t, http.StatusOK, options.Code)
			defaultMode := scenario.defaultMode
			if defaultMode == "" {
				defaultMode = scenario.mode
			}
			assert.Equal(t, defaultMode, gjson.GetBytes(options.Body.Bytes(), "data.models.0.default_mode").String())
			assert.Equal(t, string(scenario.endpoint), gjson.GetBytes(options.Body.Bytes(), "data.models.0."+scenario.mode+"_endpoint_types.0").String())

			testRequest := channelTestInput{Model: scenario.model, Mode: scenario.mode, Prompt: prompt, ImageURLs: scenario.imageURLs,
				Resolution: scenario.resolution, AspectRatio: scenario.ratio, Size: scenario.explicitSize}
			body, err := common.Marshal(testRequest)
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var response struct {
				Success   bool              `json:"success"`
				Message   string            `json:"message"`
				ErrorCode types.ErrorCode   `json:"error_code"`
				Data      channelTestOutput `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			if scenario.expectedErrorCode != "" {
				assert.False(t, response.Success)
				assert.Equal(t, scenario.expectedText, response.Message)
				assert.Equal(t, scenario.expectedErrorCode, response.ErrorCode)
			} else {
				require.True(t, response.Success, response.Message)
				assert.Equal(t, scenario.model, response.Data.Model)
				assert.Equal(t, scenario.endpoint, response.Data.EndpointType)
				if scenario.mode == channelTestModeChat {
					assert.Equal(t, scenario.expectedText, response.Data.Text)
				} else {
					require.NotNil(t, response.Data.Image)
					assert.Equal(t, 3, response.Data.Image.Width)
					assert.Equal(t, 2, response.Data.Image.Height)
					assert.Equal(t, "data:image/png;base64,"+imageBase64, response.Data.Image.DataURL)
					assert.Equal(t, resolution, response.Data.Image.RequestedResolution)
					assert.Equal(t, ratio, response.Data.Image.AspectRatio)
				}
			}

			invalid := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"not-configured","mode":"chat"}`))
			invalid.Header.Set("Content-Type", "application/json")
			rejected := httptest.NewRecorder()
			router.ServeHTTP(rejected, invalid)
			assert.Equal(t, http.StatusBadRequest, rejected.Code)
			if scenario.mode == channelTestModeImage {
				invalidSpecs := []string{`"resolution":"8K"`, `"aspect_ratio":"9:0"`}
				if scenario.resolution == "8K" {
					assert.JSONEq(t, `["1K","2K","4K","8K"]`, gjson.GetBytes(options.Body.Bytes(), "data.models.0.image_resolutions").Raw)
					assert.JSONEq(t, `["1K","2K","4K"]`, gjson.GetBytes(options.Body.Bytes(), "data.models.0.image_edit_resolutions").Raw)
					invalidSpecs[0] = `"resolution":"8K","image_urls":["` + firstReference + `"]`
				}
				for _, invalidSpec := range invalidSpecs {
					invalid := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"`+scenario.model+`","mode":"image",`+invalidSpec+`}`))
					invalid.Header.Set("Content-Type", "application/json")
					rejected := httptest.NewRecorder()
					router.ServeHTTP(rejected, invalid)
					assert.Equal(t, http.StatusBadRequest, rejected.Code)
				}
			}
			if scenario.channelType == constant.ChannelTypeXai {
				invalid := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"grok-imagine-image","mode":"image","resolution":"4K","aspect_ratio":"3:4"}`))
				invalid.Header.Set("Content-Type", "application/json")
				rejected := httptest.NewRecorder()
				router.ServeHTTP(rejected, invalid)
				require.Equal(t, http.StatusOK, rejected.Code)
				assert.False(t, gjson.GetBytes(rejected.Body.Bytes(), "success").Bool())
				assert.Contains(t, gjson.GetBytes(rejected.Body.Bytes(), "message").String(), "1k or 2k")
			}
			if scenario.referencePath != "" {
				testRequest.ImageURLs = []string{"https://127.0.0.1/private.png"}
				body, err := common.Marshal(testRequest)
				require.NoError(t, err)
				invalidURL := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				invalidURL.Header.Set("Content-Type", "application/json")
				rejected := httptest.NewRecorder()
				router.ServeHTTP(rejected, invalidURL)
				assert.Equal(t, http.StatusBadRequest, rejected.Code)
				assert.NotContains(t, rejected.Body.String(), "127.0.0.1")
			}
			if scenario.requestPath == "/v1/images/edits" || scenario.channelType == constant.ChannelTypeAdvancedCustom {
				override := `{"images":[]}`
				if scenario.channelType == constant.ChannelTypeAdvancedCustom {
					override = `{"operations":[{"mode":"delete","path":"images"},` +
						`{"mode":"set","path":"image","value":["` + secondReference + `","` + firstReference + `"]}]}`
				}
				require.NoError(t, db.Model(&channel).Update("param_override", override).Error)
				overrideRequest := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				overrideRequest.Header.Set("Content-Type", "application/json")
				blockedOverride := httptest.NewRecorder()
				router.ServeHTTP(blockedOverride, overrideRequest)
				assert.Equal(t, http.StatusOK, blockedOverride.Code)
				assert.False(t, gjson.GetBytes(blockedOverride.Body.Bytes(), "success").Bool())
				assert.Equal(t, string(types.ErrorCodeChannelParamOverrideInvalid), gjson.GetBytes(blockedOverride.Body.Bytes(), "error_code").String())
			}
			assert.EqualValues(t, 1, requests.Load())
			var persisted model.Channel
			require.NoError(t, db.First(&persisted, channel.Id).Error)
			assert.EqualValues(t, 700, persisted.TestTime)
			assert.EqualValues(t, 800, persisted.ResponseTime)
		})
	}
	t.Run("configured asynchronous Seedream submits once and previews its 2K result", func(t *testing.T) {
		const upstreamID = "i_seedream_fixture"
		const credential = "aicreate-fixture-key"
		for _, imageURLs := range [][]string{nil, references} {
			var submissions, polls, downloads atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, credential, r.Header.Get("X-API-Key"))
				switch r.URL.Path {
				case "/api/v1/images":
					submissions.Add(1)
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
					var body map[string]any
					assert.NoError(t, common.DecodeJson(r.Body, &body))
					expected := map[string]any{"model": "seedream-5.5", "prompt": prompt, "resolution": "2k", "ratio": "3:4", "n": 1}
					if len(imageURLs) > 0 {
						expected["images"] = imageURLs
					}
					encoded, err := common.Marshal(expected)
					assert.NoError(t, err)
					actual, err := common.Marshal(body)
					assert.NoError(t, err)
					assert.JSONEq(t, string(encoded), string(actual))
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, `{"id":"`+upstreamID+`"}`)
				case "/api/v1/images/" + upstreamID:
					polls.Add(1)
					assert.Equal(t, http.MethodGet, r.Method)
					resultURL := "http://" + r.Host + "/files/image.png"
					_, _ = io.WriteString(w, `{"status":"completed","urls":["`+resultURL+`"]}`)
				case "/files/image.png":
					downloads.Add(1)
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(pngBody.Bytes())
				default:
					assert.Failf(t, "unexpected upstream request", "%s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			channel := model.Channel{
				Type: constant.ChannelTypeOpenAI, Models: "seedream-5.5", Key: credential,
				BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled,
			}
			channel.SetSetting(dto.ChannelSettings{ImageResolutionModelMapping: dto.ImageResolutionModelMapping{
				"seedream-5.5": {"2K": "seedream-5.5"},
			}})
			channel.OtherSettings = `{"upstream_async":{"profiles":[{
				"id":"aicreate-image","media_type":"image","models":["seedream-5.5"],"operations":["generate","edit"],
				"submit":{"task_id_path":"id","request":{"method":"POST","path":"/api/v1/images","headers":{"X-API-Key":"{api_key}"},
				"body":{"model":"{upstream_model}","prompt":"{request.prompt}","n":"{request.n}","images":"{request.image_urls}","ratio":"{request.aspect_ratio}","resolution":"2k"}}},
				"poll":{"request":{"method":"GET","path":"/api/v1/images/{task_id}","headers":{"X-API-Key":"{api_key}"}},
				"response":{"status_path":"status","status_values":{"succeeded":["completed"],"failed":["failed"]},"result_path":"urls",
				"download_headers":{"X-API-Key":"{api_key}"}}}}]}}`
			require.NoError(t, channel.ValidateSettings())
			require.NoError(t, db.Create(&channel).Error)
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Set("id", user.Id) })
			router.GET("/test/:id/options", GetChannelTestOptions)
			router.POST("/test/:id", RunInteractiveChannelTest)
			path := "/test/" + strconv.Itoa(channel.Id)
			options := httptest.NewRecorder()
			router.ServeHTTP(options, httptest.NewRequest(http.MethodGet, path+"/options", nil))
			require.Equal(t, http.StatusOK, options.Code)
			modelOption := gjson.GetBytes(options.Body.Bytes(), "data.models.0")
			assert.Equal(t, "image-generation", modelOption.Get("image_endpoint_types.0").String())
			assert.JSONEq(t, `["2K"]`, modelOption.Get("image_resolutions").Raw)

			body, err := common.Marshal(channelTestInput{Model: "seedream-5.5", Mode: channelTestModeImage, Prompt: prompt, ImageURLs: imageURLs, AspectRatio: "3:4"})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			upstream.Close()
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			result := gjson.ParseBytes(recorder.Body.Bytes())
			assert.True(t, result.Get("success").Bool(), recorder.Body.String())
			assert.Equal(t, "data:image/png;base64,"+imageBase64, result.Get("data.image.data_url").String())
			assert.Equal(t, "2K", result.Get("data.image.requested_resolution").String())
			assert.EqualValues(t, 1, submissions.Load())
			assert.EqualValues(t, 1, polls.Load())
			assert.EqualValues(t, 1, downloads.Load())
		}
	})
	t.Run("TabTab submits once and observes only the accepted task", func(t *testing.T) {
		const receipt = `{"code":"OK","data":{"id":"tabtab-task-fixture","status":"processing"}}`
		const success = `{"code":"OK","data":{"id":"tabtab-task-fixture","status":"succeeded","results":[{"url":"/files/image.png","mime_type":"image/png"}]}}`
		const failure = `{"code":"OK","data":{"id":"tabtab-task-fixture","status":"failed","error_message":"Fixture provider declined"}}`
		for _, scenario := range []struct {
			name, submit, poll string
			wantPolls          int32
			firstPollError     bool
			cancelAtPoll       bool
			withReferences     bool
			wantError          types.ErrorCode
		}{
			{name: "successful polled preview", submit: receipt, poll: success, wantPolls: 1},
			{name: "successful terminal receipt with references", submit: success, withReferences: true},
			{name: "retry only status after a transient 503", submit: receipt, poll: success, wantPolls: 2, firstPollError: true},
			{name: "terminal provider failure", submit: receipt, poll: failure, wantPolls: 1, wantError: channelTestImageFailedCode},
			{name: "canceled accepted task remains pending", submit: receipt, poll: receipt, wantPolls: 1, cancelAtPoll: true, wantError: channelTestImagePendingCode},
			{name: "ambiguous submission does not poll or resubmit", submit: `{"code":"OK","data":{"status":"processing"}}`, wantError: channelTestImageAcceptanceUnknownCode},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				var submissions, polls, downloads atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "Bearer tabtab-fixture-key", r.Header.Get("Authorization"))
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/task/create":
						submissions.Add(1)
						assert.Equal(t, http.MethodPost, r.Method)
						body, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						args := map[string]any{"prompt": prompt, "size": "1K", "ratio": "16:9"}
						if scenario.withReferences {
							args["images"] = references
							args["size"] = "2K"
							args["ratio"] = "3:4"
						}
						expected, err := common.Marshal(map[string]any{"model": "seedream-5.5", "args": args})
						assert.NoError(t, err)
						assert.JSONEq(t, string(expected), string(body))
						_, _ = io.WriteString(w, scenario.submit)
					case "/api/task/status":
						poll := polls.Add(1)
						assert.Equal(t, http.MethodGet, r.Method)
						assert.Equal(t, "tabtab-task-fixture", r.URL.Query().Get("id"))
						if poll == 1 && scenario.firstPollError {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						_, _ = io.WriteString(w, scenario.poll)
						if scenario.cancelAtPoll {
							w.(http.Flusher).Flush()
							cancel()
						}
					case "/files/image.png":
						downloads.Add(1)
						assert.Equal(t, http.MethodGet, r.Method)
						w.Header().Set("Content-Type", "image/png")
						_, _ = w.Write(pngBody.Bytes())
					default:
						t.Errorf("Unexpected TabTab request %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer upstream.Close()
				channel := model.Channel{
					Type: constant.ChannelTypeTabTab, Models: "seedream-5.5,seedream-5-pro,unknown",
					ModelMapping: lo.ToPtr(`{"seedream-5-pro":"seedream-5.5"}`),
					BaseURL:      &upstream.URL, Key: "tabtab-fixture-key", Status: common.ChannelStatusEnabled,
				}
				require.NoError(t, db.Create(&channel).Error)
				router := gin.New()
				router.Use(func(c *gin.Context) { c.Set("id", user.Id) })
				router.GET("/test/:id/options", GetChannelTestOptions)
				router.POST("/test/:id", RunInteractiveChannelTest)
				path := "/test/" + strconv.Itoa(channel.Id)
				options := httptest.NewRecorder()
				router.ServeHTTP(options, httptest.NewRequest(http.MethodGet, path+"/options", nil))
				require.Equal(t, http.StatusOK, options.Code)
				models := gjson.GetBytes(options.Body.Bytes(), "data.models").Array()
				require.Len(t, models, 3)
				assert.Equal(t, "image-generation", models[0].Get("image_endpoint_types.0").String())
				assert.Equal(t, "image-generation", models[1].Get("image_endpoint_types.0").String())
				assert.False(t, models[2].Get("image_endpoint_types").Exists())

				testRequest := channelTestInput{Model: "seedream-5-pro", Mode: channelTestModeImage, Prompt: prompt}
				if scenario.withReferences {
					testRequest.ImageURLs = references
					testRequest.Resolution = "2K"
					testRequest.AspectRatio = "3:4"
				}
				body, err := common.Marshal(testRequest)
				require.NoError(t, err)
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				result := gjson.ParseBytes(recorder.Body.Bytes())
				assert.EqualValues(t, 1, submissions.Load())
				assert.Equal(t, scenario.wantPolls, polls.Load())
				if scenario.wantError != "" {
					assert.False(t, result.Get("success").Bool(), recorder.Body.String())
					assert.Equal(t, string(scenario.wantError), result.Get("error_code").String(), recorder.Body.String())
					assert.Zero(t, downloads.Load())
					return
				}
				require.True(t, result.Get("success").Bool(), recorder.Body.String())
				assert.EqualValues(t, 1, downloads.Load())
				assert.Equal(t, "seedream-5-pro", result.Get("data.model").String())
				assert.Equal(t, "data:image/png;base64,"+imageBase64, result.Get("data.image.data_url").String())
				assert.EqualValues(t, 3, result.Get("data.image.width").Int())
				assert.EqualValues(t, 2, result.Get("data.image.height").Int())
				if scenario.withReferences {
					assert.Equal(t, "2K", result.Get("data.image.requested_resolution").String())
					assert.Equal(t, "3:4", result.Get("data.image.aspect_ratio").String())
				} else {
					assert.Equal(t, "1K", result.Get("data.image.requested_resolution").String())
					assert.Equal(t, "16:9", result.Get("data.image.aspect_ratio").String())
				}
			})
		}
	})
	t.Run("request cancellation and expired deadline", func(t *testing.T) {
		clientContext, cancelRequest := context.WithCancel(t.Context())
		defer cancelRequest()
		watchdog, stopWatchdog := context.WithTimeout(t.Context(), 5*time.Second)
		defer stopWatchdog()
		upstreamCanceled := make(chan error, 1)
		var attempts atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			cancelRequest()
			select {
			case <-r.Context().Done():
				upstreamCanceled <- r.Context().Err()
			case <-watchdog.Done():
			}
		}))
		defer upstream.Close()
		channel := model.Channel{
			Type: constant.ChannelTypeOpenAI, Models: "interactive-context-model",
			BaseURL: &upstream.URL, Key: "fixture-credential", Status: common.ChannelStatusEnabled,
		}
		require.NoError(t, db.Create(&channel).Error)
		run := func(ctx context.Context) gjson.Result {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set("id", user.Id)
			c.Params = gin.Params{{Key: "id", Value: strconv.Itoa(channel.Id)}}
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/test/"+strconv.Itoa(channel.Id),
				strings.NewReader(`{"model":"interactive-context-model","mode":"chat"}`))
			c.Request.Header.Set("Content-Type", "application/json")
			RunInteractiveChannelTest(c)
			require.Equal(t, http.StatusOK, recorder.Code)
			response := gjson.ParseBytes(recorder.Body.Bytes())
			assert.False(t, response.Get("success").Bool())
			assert.False(t, response.Get("data").Exists())
			return response
		}

		run(clientContext)
		select {
		case err := <-upstreamCanceled:
			require.ErrorIs(t, err, context.Canceled)
		case <-watchdog.Done():
			t.Fatal("canceling the interactive request did not cancel the upstream request")
		}
		expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancelExpired()
		assert.Equal(t, "Channel test timed out", run(expired).Get("message").String())
		assert.EqualValues(t, 1, attempts.Load(), "an expired deadline must not submit another upstream request")
	})
	var consumeLogs int64
	require.NoError(t, db.Model(&model.Log{}).Count(&consumeLogs).Error)
	assert.Zero(t, consumeLogs)
	var siteTasks int64
	require.NoError(t, db.Model(&model.AsyncImageTask{}).Count(&siteTasks).Error)
	assert.Zero(t, siteTasks)
	var persistedUser model.User
	require.NoError(t, db.First(&persistedUser, user.Id).Error)
	assert.EqualValues(t, user.Quota, persistedUser.Quota)
}

func TestSeedream55ImageAPIPixelDimensions(t *testing.T) {
	for _, tc := range []struct {
		name, dimensions, wantSize string
	}{
		{"default ratio", `"resolution":"4K"`, "2880x2880"},
		{"square", `"resolution":"4K","aspect_ratio":"1:1"`, "2880x2880"},
		{"2:3", `"resolution":"4K","aspect_ratio":"2:3"`, "2351x3527"},
		{"3:2", `"resolution":"4K","aspect_ratio":"3:2"`, "3527x2351"},
		{"4:3", `"resolution":"4K","aspect_ratio":"4:3"`, "3325x2494"},
		{"3:4", `"resolution":"4K","aspect_ratio":"3:4"`, "2494x3325"},
		{"16:9", `"resolution":"4K","aspect_ratio":"16:9"`, "3840x2160"},
		{"9:16", `"resolution":"4K","aspect_ratio":"9:16"`, "2160x3840"},
		{"21:9", `"resolution":"4K","aspect_ratio":"21:9"`, "4399x1885"},
		{"explicit pixels take priority", `"resolution":"4K","aspect_ratio":"3:4","size":"1920x1080"`, "1920x1080"},
		{"unsupported ratio without size", `"resolution":"4K","aspect_ratio":"5:4"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"model":"seedream-5.5","prompt":"draw",` + tc.dimensions + `}`)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			request, err := helper.GetAndValidateRequest(c, types.RelayFormatOpenAIImage)
			if tc.wantSize == "" {
				assert.ErrorContains(t, err, "invalid aspect_ratio")
			} else {
				require.NoError(t, err)
				body, err := common.Marshal(request)
				require.NoError(t, err)
				assert.Equal(t, tc.wantSize, gjson.GetBytes(body, "size").String())
			}
			for _, path := range []string{"/v1/images/generations_oa", "/v1/images/generations_async"} {
				parsed, err := service.ParseAsyncImageRequest(raw, "application/json", path, service.DefaultImageRuntimeConfig())
				if tc.wantSize == "" {
					assert.ErrorContains(t, err, "invalid aspect_ratio", path)
					continue
				}
				require.NoError(t, err, path)
				assert.Equal(t, tc.wantSize, parsed.Size, path)
				assert.JSONEq(t, strconv.Quote(tc.wantSize), string(parsed.Native["size"]), path)
				assert.NotContains(t, parsed.Native, "resolution", path)
				assert.Equal(t, "4K", service.AsyncImageRoutingResolution(parsed), path)
			}
		})
	}
}

func TestInteractiveChannelTestShowsAssistantTextAfterResponsesStreamReasoning(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/test/1", nil)
	reasoning := strings.Repeat("r", 9<<10)
	response := []byte(`data: {"type":"response.reasoning_summary_text.delta","delta":"` + reasoning + `"}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"Hello"}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":" world"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello world"}]}]}}` + "\n\n")
	input := &channelTestInput{
		Model: "gpt-6.1-sol", Mode: channelTestModeChat, EndpointType: constant.EndpointTypeOpenAIResponse,
	}
	output, err := readInteractiveChannelTestOutput(c, response, input, true)
	require.NoError(t, err)
	assert.Equal(t, "Hello world", output.Text)
	partial, _, _ := bytes.Cut(response, []byte(`data: {"type":"response.completed"`))
	_, err = readInteractiveChannelTestOutput(c, partial, input, true)
	require.ErrorContains(t, err, "without a completion event")
	_, err = readInteractiveChannelTestOutput(c, append(bytes.Clone(partial), []byte(`data: {"type":"response.incomplete"}`)...), input, true)
	require.ErrorContains(t, err, "status incomplete")
}

func TestInteractiveChannelTestImagePreviewBoundaries(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/test/1", nil)
	var pixels bytes.Buffer
	require.NoError(t, png.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 3, 2))))
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pixels.Bytes())
	svg := `<svg xmlns="http://www.w3.org/2000/svg" width="3" height="2"><rect width="3" height="2" fill="red"/></svg>`
	input := &channelTestInput{
		Model: "gpt-image-2.5-flare", Mode: channelTestModeImage, EndpointType: constant.EndpointTypeImageGeneration,
	}
	for _, scenario := range []struct{ name, body, diagnostic string }{
		{name: "URL image", body: `{"data":[{"url":"` + dataURL + `"}]}`},
		{name: "empty result", body: `{"data":[]}`, diagnostic: "complete images"},
		{name: "empty image item", body: `{"data":[{}]}`, diagnostic: "upstream image data item is empty"},
		{name: "multiple images", body: `{"data":[{"url":"` + dataURL + `"},{"url":"` + dataURL + `"}]}`, diagnostic: "complete images"},
		{name: "private URL", body: `{"data":[{"url":"https://127.0.0.1/image.png"}]}`, diagnostic: "image reference address is not public"},
		{name: "SVG", body: `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString([]byte(svg)) + `"}]}`, diagnostic: "The upstream returned SVG"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			output, err := readInteractiveChannelTestOutput(c, []byte(scenario.body), input, false)
			if scenario.diagnostic != "" {
				require.ErrorContains(t, err, scenario.diagnostic)
				assert.Nil(t, output)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, &channelTestImage{DataURL: dataURL, Width: 3, Height: 2}, output.Image)
		})
	}
}

func TestValidateInteractiveChannelTestReferencesAdvancedCustomMappings(t *testing.T) {
	before := []byte(`{"images":[{"image_url":"https://cdn.example/one.png"},{"image_url":"https://cdn.example/two.png"}]}`)
	for _, scenario := range []struct {
		name      string
		after     string
		wantError bool
	}{
		{
			name:  "nested URL array",
			after: `{"input":{"reference_image_urls":["https://cdn.example/one.png","https://cdn.example/two.png"]}}`,
		},
		{
			name:  "nested URL objects",
			after: `{"image_config":{"images":[{"url":"https://cdn.example/one.png"},{"url":"https://cdn.example/two.png"}]}}`,
		},
		{
			name:      "missing reference",
			after:     `{"input":{"images":["https://cdn.example/one.png"]}}`,
			wantError: true,
		},
		{
			name:      "reordered references",
			after:     `{"input":{"images":["https://cdn.example/two.png","https://cdn.example/one.png"]}}`,
			wantError: true,
		},
		{
			name:      "replacement",
			after:     `{"input":{"images":["https://cdn.example/other.png","https://cdn.example/two.png"]}}`,
			wantError: true,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			err := validateInteractiveChannelTestReferences(before, []byte(scenario.after), types.RelayFormatOpenAIImage, constant.ChannelTypeAdvancedCustom)
			if scenario.wantError {
				require.ErrorContains(t, err, "cannot replace or remove")
				return
			}
			require.NoError(t, err)
		})
	}

	err := validateInteractiveChannelTestReferences(before, []byte(`{"input":{"reference_image_urls":["https://cdn.example/one.png","https://cdn.example/two.png"]}}`),
		types.RelayFormatOpenAIImage, constant.ChannelTypeCustom)
	require.ErrorContains(t, err, "cannot replace or remove")
}
