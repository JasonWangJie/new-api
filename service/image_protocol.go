package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

type AsyncImageInputPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	URL  string `json:"url,omitempty"`
	// Private normalized state, never parsed from client request fields. The
	// original URL remains available for SC ownership and expiry checks.
	LocalURL       string `json:"local_url,omitempty"`
	LocalExpiresAt int64  `json:"local_expires_at,omitempty"`
	LocalBound     bool   `json:"local_bound,omitempty"`
}

type AsyncImageRequest struct {
	UpscaleScaleTenths       int                          `json:"upscale_scale_tenths,omitempty"`
	UpscaleWidth             int                          `json:"upscale_width,omitempty"`
	UpscaleHeight            int                          `json:"upscale_height,omitempty"`
	UpscaleOutputFormat      string                       `json:"upscale_output_format,omitempty"`
	UpscaleInput             []byte                       `json:"upscale_input,omitempty"`
	UpscaleInputContentType  string                       `json:"upscale_input_content_type,omitempty"`
	UpscaleInputWidth        int                          `json:"upscale_input_width,omitempty"`
	UpscaleInputHeight       int                          `json:"upscale_input_height,omitempty"`
	UpscaleFileFallback      bool                         `json:"upscale_file_fallback,omitempty"`
	RetestChannelID          int                          `json:"retest_channel_id,omitempty"`
	LocalReferencesRequested bool                         `json:"local_references_requested,omitempty"`
	MixedRouting             *ImageMixedRouting           `json:"mixed_routing,omitempty"`
	ReferenceTransportUsed   *string                      `json:"-"`
	Completion               *AsyncImageCompletion        `json:"completion,omitempty"`
	PostprocessContext       context.Context              `json:"-"`
	Reservation              *model.AsyncImageBill        `json:"-"`
	Billing                  *MediaBillingSnapshot        `json:"billing,omitempty"`
	Provider                 string                       `json:"provider,omitempty"`
	PolicyPlatform           string                       `json:"policy_platform,omitempty"`
	ClientIP                 string                       `json:"client_ip,omitempty"`
	Platform                 string                       `json:"platform"`
	Dialect                  string                       `json:"dialect"`
	SourcePath               string                       `json:"source_path"`
	InputFormat              string                       `json:"input_format,omitempty"`
	Model                    string                       `json:"model"`
	Prompt                   string                       `json:"prompt"`
	Kind                     string                       `json:"kind"`
	Size                     string                       `json:"size,omitempty"`
	Resolution               string                       `json:"resolution,omitempty"`
	AspectRatio              string                       `json:"aspect_ratio,omitempty"`
	ExplicitTier             bool                         `json:"explicit_tier"`
	Count                    int                          `json:"count"`
	OutputMode               string                       `json:"output_mode,omitempty"`
	LayerCount               int                          `json:"layer_count,omitempty"`
	Parts                    []AsyncImageInputPart        `json:"parts"`
	Native                   map[string]common.RawMessage `json:"native,omitempty"`
}

// ImageMixedRouting is written only by admission and stored inside the encrypted
// task envelope. Execution provider selection must never replace this identity.
type ImageMixedRouting struct {
	Group      string `json:"group"`
	BindingKey string `json:"binding_key"`
	PoolMode   string `json:"pool_mode"`
}

// AsyncImageCompletion is private, encrypted evidence of an accepted output.
// Recovery consumes this response and its frozen billing facts, never a second
// generation. Keeping it in the request envelope needs no schema migration.
type AsyncImageCompletion struct {
	EvaluatedAt   time.Time                 `json:"evaluated_at"`
	Body          common.RawMessage         `json:"body"`
	Usage         *dto.Usage                `json:"usage"`
	Billing       MediaBillingSnapshot      `json:"billing"`
	BillingBody   []byte                    `json:"billing_body"`
	UpstreamModel string                    `json:"upstream_model"`
	BillingModel  string                    `json:"billing_model"`
	URLs          []string                  `json:"urls,omitempty"`
	Profile       *dto.UpstreamAsyncProfile `json:"profile,omitempty"`
	UsageFields   map[string]bool           `json:"usage_fields,omitempty"`
}

func (request AsyncImageRequest) ReferenceImageCount() int {
	count := 0
	for _, part := range request.Parts {
		if part.Type == "image_url" {
			count++
		}
	}
	return count
}

// ReferenceURLs retains external image references for the administrator task
// view without copying embedded image data or internal input handles.
func (request AsyncImageRequest) ReferenceURLs() []string {
	urls := make([]string, 0)
	for _, part := range request.Parts {
		if part.Type != "image_url" {
			continue
		}
		value := strings.TrimSpace(part.URL)
		lower := strings.ToLower(value)
		if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
			urls = append(urls, value)
		}
	}
	return urls
}

func AsyncImageRequestHash(platform, dialect, path string, raw []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.TrimSpace(platform) + "\x00" + strings.TrimSpace(dialect) + "\x00" + strings.TrimSpace(path) + "\x00"))
	_, _ = h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

const Seedream55ImageModel = "seedream-5.5"

func MapImageModelDimensions(modelName, resolution, ratio string) (string, error) {
	if !strings.EqualFold(modelName, Seedream55ImageModel) || !strings.EqualFold(resolution, "4K") {
		return MapOpenAIImageDimensions(resolution, ratio)
	}
	ratio = strings.TrimSpace(ratio)
	if ratio == "" {
		ratio = "1:1"
	}
	size := map[string]string{
		"1:1":  "2880x2880",
		"2:3":  "2351x3527",
		"3:2":  "3527x2351",
		"4:3":  "3325x2494",
		"3:4":  "2494x3325",
		"16:9": "3840x2160",
		"9:16": "2160x3840",
		"21:9": "4399x1885",
	}[ratio]
	if size == "" {
		return "", errors.New("unsupported_image_dimensions: invalid aspect_ratio for seedream-5.5 4K")
	}
	return size, nil
}

func MapOpenAIImageDimensions(resolution, ratio string) (string, error) {
	resolution = strings.ToUpper(strings.TrimSpace(resolution))
	ratio = strings.TrimSpace(ratio)
	if ratio == "" {
		ratio = "1:1"
	}
	tier := dto.ImageResolutionTierK(resolution)
	if resolution == "AUTO" {
		if ratio != "auto" && ratio != "自动" {
			if _, err := MapOpenAIImageDimensions("1K", ratio); err != nil {
				return "", err
			}
		}
		return "auto", nil
	}
	if tier == 0 {
		return "", errors.New("unsupported_image_dimensions: invalid resolution")
	}
	if ratio == "auto" || ratio == "自动" {
		if !dto.IsExtendedImageResolution(resolution) {
			return "auto", nil
		}
		ratio = "1:1"
	}
	rows := map[string][3]string{
		"1:1": {"1024x1024", "2048x2048", "4096x4096"}, "3:2": {"1536x1024", "2048x1152", "4096x2304"}, "16:9": {"1536x1024", "2048x1152", "4096x2304"}, "2:3": {"1024x1536", "1152x2048", "2304x4096"}, "9:16": {"1024x1536", "1152x2048", "2304x4096"}, "5:4": {"1280x1024", "2048x1632", "4096x3272"}, "4:5": {"1024x1280", "1632x2048", "3272x4096"}, "4:3": {"1360x1024", "2048x1536", "4096x3072"}, "3:4": {"1024x1360", "1536x2048", "3072x4096"}, "21:9": {"2384x1024", "2048x880", "4096x1752"}, "9:21": {"1024x2384", "880x2048", "1752x4096"}, "2:1": {"2048x1024", "2048x1024", "4096x2048"}, "1:2": {"1024x2048", "1024x2048", "2048x4096"},
	}
	sizes, ok := rows[ratio]
	if !ok {
		return "", errors.New("unsupported_image_dimensions: invalid aspect_ratio")
	}
	switch tier {
	case 1:
		return sizes[0], nil
	case 2:
		return sizes[1], nil
	case 4:
		return sizes[2], nil
	}
	width, height, _ := imageDimensions(sizes[2])
	return fmt.Sprintf("%dx%d", width*tier/4, height*tier/4), nil
}

func ImageNativeTier(width, height int, platform string) string {
	dimension := max(width, height)
	if platform == "gemini" {
		dimension = min(width, height)
	}
	if dimension <= 1024 {
		return "1K"
	}
	if dimension <= 2048 {
		return "2K"
	}
	return "4K"
}

// AsyncImageRoutingResolution derives a pool and model-mapping tier without
// changing native request fields or the explicit dimensions used for billing.
func AsyncImageRoutingResolution(request AsyncImageRequest) string {
	if resolution := strings.ToUpper(strings.TrimSpace(request.Resolution)); resolution != "" {
		return resolution
	}
	size := strings.ToUpper(strings.TrimSpace(request.Size))
	if size == "0.5K" || dto.ImageResolutionTierK(size) > 0 {
		return size
	}
	if width, height, ok := imageDimensions(request.Size); ok {
		// Native pixel sizes use the OpenAI input convention. A unified request
		// can select a Gemini transport later; that must not change its pool.
		return ImageNativeTier(width, height, "openai")
	}
	return ""
}

func imageDimensions(value string) (int, int, bool) {
	value = strings.NewReplacer("X", "x", "*", "x", "×", "x").Replace(strings.TrimSpace(value))
	left, right, ok := strings.Cut(value, "x")
	if !ok {
		return 0, 0, false
	}
	width, err := strconv.Atoi(left)
	if err != nil || width <= 0 {
		return 0, 0, false
	}
	height, err := strconv.Atoi(right)
	return width, height, err == nil && height > 0
}

func normalizeAsyncOpenAIDimensions(request *AsyncImageRequest) error {
	size, resolution, ratio := strings.TrimSpace(request.Size), strings.ToUpper(strings.TrimSpace(request.Resolution)), strings.TrimSpace(request.AspectRatio)
	if strings.EqualFold(ratio, "auto") || ratio == "自动" {
		ratio = "auto"
	}
	if resolution != "" && resolution != "AUTO" && dto.ImageResolutionTierK(resolution) == 0 {
		return errors.New("unsupported_image_dimensions: invalid resolution")
	}
	if ratio != "" && ratio != "auto" {
		if _, err := MapOpenAIImageDimensions("1K", ratio); err != nil {
			return err
		}
	}
	if sizeTier := strings.ToUpper(size); dto.ImageResolutionTierK(sizeTier) > 0 {
		if resolution != "" && resolution != sizeTier && (dto.IsExtendedImageResolution(resolution) || dto.IsExtendedImageResolution(sizeTier)) {
			return errors.New("unsupported_image_dimensions: size conflicts with resolution")
		}
		if resolution == "" {
			resolution = sizeTier
		}
		size = ""
	}
	if strings.Contains(size, ":") || size == "自动" {
		if ratio == "" {
			ratio = size
		}
		size = ""
	}
	if strings.EqualFold(size, "auto") {
		if !dto.IsExtendedImageResolution(resolution) {
			request.Size, request.Resolution, request.AspectRatio = "auto", "AUTO", ratio
			return nil
		}
		size = ""
	}
	if width, height, ok := imageDimensions(size); ok {
		nativeTier := ImageNativeTier(width, height, "openai")
		if dto.IsExtendedImageResolution(resolution) && max(width, height) == dto.ImageResolutionTierK(resolution)*1024 {
			nativeTier = resolution
			request.ExplicitTier = true
		}
		if !strings.EqualFold(request.Model, Seedream55ImageModel) && resolution != "" && resolution != "AUTO" && resolution != nativeTier {
			return errors.New("unsupported_image_dimensions: native size conflicts with resolution")
		}
		request.Size, request.Resolution, request.AspectRatio = fmt.Sprintf("%dx%d", width, height), resolution, ratio
		return nil
	}
	if size != "" {
		if resolution != "" || ratio != "" {
			return errors.New("unsupported_image_dimensions: ambiguous native size")
		}
		request.Size = size
		return nil
	}
	if ratio != "" && resolution == "" {
		return errors.New("unsupported_image_dimensions: resolution required")
	}
	if resolution != "" {
		mapped, err := MapImageModelDimensions(request.Model, resolution, ratio)
		if err != nil {
			return err
		}
		request.Size = mapped
		request.ExplicitTier = resolution != "AUTO"
	}
	request.Resolution, request.AspectRatio = resolution, ratio
	return nil
}

func normalizeAsyncGeminiDimensions(request *AsyncImageRequest) error {
	resolution := strings.ToUpper(strings.TrimSpace(request.Resolution))
	ratio := strings.TrimSpace(request.AspectRatio)
	size := strings.TrimSpace(request.Size)
	sizeTier := strings.ToUpper(size)
	if sizeTier == "0.5K" || dto.ImageResolutionTierK(sizeTier) > 0 {
		if resolution == "" {
			resolution = sizeTier
		} else if resolution != sizeTier && (dto.IsExtendedImageResolution(resolution) || dto.IsExtendedImageResolution(sizeTier)) {
			return errors.New("unsupported_image_dimensions: size conflicts with image_size")
		} else if ratio == "" && !dto.IsExtendedImageResolution(resolution) {
			return errors.New("unsupported_image_dimensions: invalid aspect_ratio")
		}
	} else if ratio == "" && size != "" {
		if width, height, ok := imageDimensions(size); ok {
			a, b := width, height
			for b != 0 {
				a, b = b, a%b
			}
			ratio = fmt.Sprintf("%d:%d", width/a, height/a)
		} else {
			ratio = size
		}
	}
	if resolution != "" && resolution != "0.5K" && dto.ImageResolutionTierK(resolution) == 0 {
		return errors.New("unsupported_image_dimensions: invalid image_size")
	}
	if strings.EqualFold(ratio, "auto") || ratio == "自动" {
		ratio = ""
	}
	if ratio != "" && !slices.Contains([]string{"1:1", "2:3", "3:2", "4:5", "5:4", "4:3", "3:4", "16:9", "9:16", "21:9", "9:21"}, ratio) {
		return errors.New("unsupported_image_dimensions: invalid aspect_ratio")
	}
	request.Resolution, request.AspectRatio, request.Size = resolution, ratio, resolution
	request.ExplicitTier = resolution != ""
	return nil
}

// NormalizeMixedGeminiImageRequest converts only the transport dimensions of a
// unified request. Its original platform, pool identity and native billing
// fields remain unchanged so selecting Gemini cannot change the public price.
func NormalizeMixedGeminiImageRequest(request AsyncImageRequest) (AsyncImageRequest, error) {
	if request.Count != 1 {
		return request, errors.New("Gemini native image generation requires exactly one image")
	}
	for _, part := range request.Parts {
		if part.Type != "text" && part.Type != "image_url" {
			return request, errors.New("Gemini native image generation does not support masks or other image input parts")
		}
	}
	for name := range request.Native {
		switch name {
		case "model", "prompt", "n", "size", "resolution", "aspect_ratio", "ratio", "image", "images", "image_urls", "user", "response_format", "stream":
		default:
			return request, fmt.Errorf("Gemini native image generation does not support parameter %s", name)
		}
	}
	// Pixel dimensions belong to the unified request's routing tier, even
	// though Gemini uses a different native convention for elongated images.
	request.Resolution = AsyncImageRoutingResolution(request)
	if request.Resolution == "AUTO" {
		request.Resolution = ""
	}
	if strings.EqualFold(strings.TrimSpace(request.Size), "auto") || request.Size == "自动" {
		request.Size = ""
	}
	if err := normalizeAsyncGeminiDimensions(&request); err != nil {
		return request, err
	}
	return request, nil
}

func ParseAsyncImageRequest(raw []byte, contentType, path string, cfg ImageRuntimeConfig) (AsyncImageRequest, error) {
	if path == AsyncImageUpscalePath {
		return parseAsyncImageUpscale(raw, contentType, cfg)
	}
	request := AsyncImageRequest{SourcePath: path, Count: 1, Kind: "text_to_image", Dialect: "bb", Platform: "openai"}
	if strings.HasSuffix(path, "_gm") {
		request.Platform = "gemini"
	}
	if strings.HasSuffix(path, "_sc") {
		request.Platform, request.Dialect = "gemini", "sc"
	}
	fields := make(map[string]common.RawMessage)
	if strings.HasSuffix(path, "_async") {
		request.Dialect = "async"
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return request, errors.New("invalid content type")
	}
	if mediaType == "multipart/form-data" && request.Platform == "openai" {
		request.InputFormat = "multipart"
		reader := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
		multipartReferenceIndex := 0
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return request, errors.New("invalid multipart body")
			}
			name := part.FormName()
			data, readErr := io.ReadAll(io.LimitReader(part, cfg.DownloadMaxBytes+1))
			_ = part.Close()
			if part.FileName() != "" {
				multipartReferenceIndex++
				if readErr != nil || int64(len(data)) > cfg.DownloadMaxBytes {
					return request, fmt.Errorf("Reference image %d: multipart image byte limit exceeded", multipartReferenceIndex)
				}
				indexedImage := false
				if index, ok := strings.CutPrefix(name, "image["); ok {
					if index, ok = strings.CutSuffix(index, "]"); ok {
						_, indexErr := strconv.ParseUint(index, 10, 32)
						indexedImage = indexErr == nil
					}
				}
				if name != "image" && name != "image[]" && name != "mask" && !indexedImage {
					return request, errors.New("unsupported multipart file field")
				}
				if name != "mask" && request.ReferenceImageCount() >= cfg.MaxReferences {
					return request, errors.New("too_many_reference_images_for_model")
				}
				image, err := ValidateImageBytes(data, "", cfg.DownloadMaxBytes, cfg.DownloadMaxPixels)
				if err != nil {
					return request, fmt.Errorf("Reference image %d: %w", multipartReferenceIndex, err)
				}
				if name == "mask" {
					mask, err := common.Marshal(map[string]string{"image_url": image.DataURL()})
					if err != nil {
						return request, err
					}
					fields["mask"] = mask
				} else {
					request.Parts = append(request.Parts, AsyncImageInputPart{Type: "image_url", URL: image.DataURL()})
				}
				continue
			}
			if readErr != nil {
				return request, errors.New("multipart field could not be read")
			}
			if len(data) > 64<<10 {
				return request, errors.New("multipart field limit exceeded")
			}
			value := strings.TrimSpace(string(data))
			if request.Dialect == "async" && !slices.Contains([]string{"model", "prompt", "provider", "size", "quality", "response_format", "output_format", "background", "user", "aspect_ratio", "resolution"}, name) {
				var decoded any
				if common.Unmarshal(data, &decoded) == nil {
					fields[name] = common.RawMessage(data)
					continue
				}
			}
			if name == "n" || name == "stream" || name == "watermark" || name == "output_compression" || name == "partial_images" || name == "frame_count" || name == "frame_duration_ms" {
				fields[name] = common.RawMessage(data)
			} else {
				encoded, err := common.Marshal(value)
				if err != nil {
					return request, err
				}
				fields[name] = encoded
			}
		}
	} else {
		if mediaType != "application/json" {
			return request, errors.New("JSON content type required")
		}
		if err := common.Unmarshal(raw, &fields); err != nil || fields == nil {
			return request, errors.New("invalid JSON request body")
		}
	}
	var stream *bool
	if _, supplied := fields["mixed_routing"]; supplied {
		return request, errors.New("mixed_routing is reserved for server task state")
	}
	if value, ok := fields["provider"]; ok {
		if common.Unmarshal(value, &request.Provider) != nil || !RegisteredImageProvider(request.Provider) {
			return request, errors.New("invalid image provider")
		}
		delete(fields, "provider")
	}
	if value, ok := fields["stream"]; ok && request.Dialect != "sc" {
		if err := common.Unmarshal(value, &stream); err != nil {
			return request, errors.New("stream must be a boolean")
		}
		if stream != nil && *stream {
			return request, errors.New("streaming is not supported by async image endpoints")
		}
	}
	if value, ok := fields["model"]; ok {
		if err := common.Unmarshal(value, &request.Model); err != nil {
			return request, errors.New("model must be a string")
		}
	}
	request.Model = strings.TrimSpace(request.Model)
	if request.Model == "" && request.Platform == "openai" && request.Dialect != "async" {
		request.Model = "gpt-image-2"
	}
	if err := ValidateImageModelName(request.Model); err != nil {
		return request, err
	}
	if common.IsImageUpscaleModel(request.Model) {
		return request, errors.New("upscale models require the dedicated upscale endpoint")
	}
	if request.Platform == "openai" && slices.Contains([]string{"gpt-image-2.6-flare", "gpt-image-2.6-sunburst"}, request.Model) {
		var format string
		if raw, present := fields["output_format"]; present {
			if common.Unmarshal(raw, &format) != nil || !slices.Contains([]string{"png", "webp", "jpeg", "gif", "svg"}, format) {
				return request, errors.New("output_format must be one of png, webp, jpeg, gif, svg")
			}
		} else {
			format = "png"
			fields["output_format"] = common.RawMessage(`"png"`)
		}
		for _, parameter := range []struct {
			name             string
			minimum, maximum int
			defaultValue     string
		}{
			{"frame_count", 2, 16, "9"},
			{"frame_duration_ms", 20, 2000, "200"},
		} {
			raw, present := fields[parameter.name]
			if present {
				if format != "gif" {
					return request, fmt.Errorf("%s requires output_format=gif", parameter.name)
				}
				var value int
				if common.Unmarshal(raw, &value) != nil || value < parameter.minimum || value > parameter.maximum {
					return request, fmt.Errorf("%s must be an integer between %d and %d", parameter.name, parameter.minimum, parameter.maximum)
				}
			} else if format == "gif" {
				fields[parameter.name] = common.RawMessage(parameter.defaultValue)
			}
		}
	}
	if request.Platform == "gemini" && request.Dialect == "bb" {
		var body struct {
			Messages []struct {
				Role    string            `json:"role"`
				Content common.RawMessage `json:"content"`
			} `json:"messages"`
			ExtraBody struct {
				Google struct {
					ImageConfig struct {
						ImageSize   string `json:"image_size"`
						AspectRatio string `json:"aspect_ratio"`
					} `json:"image_config"`
				} `json:"google"`
			} `json:"extra_body"`
		}
		if err := common.Unmarshal(raw, &body); err != nil || len(body.Messages) == 0 {
			return request, errors.New("messages are required")
		}
		var prompts []string
		for _, message := range body.Messages {
			if message.Role != "user" {
				return request, errors.New("only user messages are supported")
			}
			var text string
			if common.Unmarshal(message.Content, &text) == nil {
				text = strings.TrimSpace(text)
				if text == "" {
					return request, errors.New("message content is empty")
				}
				request.Parts = append(request.Parts, AsyncImageInputPart{Type: "text", Text: text})
				prompts = append(prompts, text)
				continue
			}
			var parts []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			}
			if err := common.Unmarshal(message.Content, &parts); err != nil || len(parts) == 0 {
				return request, errors.New("invalid message content")
			}
			for _, part := range parts {
				if part.Type == "text" {
					text = strings.TrimSpace(part.Text)
					if text == "" {
						return request, errors.New("empty text part")
					}
					request.Parts = append(request.Parts, AsyncImageInputPart{Type: "text", Text: text})
					prompts = append(prompts, text)
				} else if part.Type == "image_url" && strings.TrimSpace(part.ImageURL.URL) != "" {
					request.Parts = append(request.Parts, AsyncImageInputPart{Type: "image_url", URL: strings.TrimSpace(part.ImageURL.URL)})
				} else {
					return request, errors.New("unsupported or empty content part")
				}
			}
		}
		request.Prompt = strings.Join(prompts, "\n")
		request.Resolution, request.AspectRatio = body.ExtraBody.Google.ImageConfig.ImageSize, body.ExtraBody.Google.ImageConfig.AspectRatio
	} else {
		for name, target := range map[string]*string{"prompt": &request.Prompt, "size": &request.Size, "resolution": &request.Resolution, "aspect_ratio": &request.AspectRatio} {
			if value, ok := fields[name]; ok {
				if err := common.Unmarshal(value, target); err != nil {
					return request, fmt.Errorf("%s must be a string", name)
				}
			}
		}
		if request.Platform == "gemini" || request.Dialect == "async" {
			if value, ok := fields["ratio"]; ok && request.AspectRatio == "" {
				if err := common.Unmarshal(value, &request.AspectRatio); err != nil {
					return request, errors.New("ratio must be a string")
				}
			}
		}
		var urls []string
		if value, ok := fields["image_urls"]; ok {
			if err := common.Unmarshal(value, &urls); err != nil {
				return request, errors.New("image_urls must be an array")
			}
		}
		if value, present := fields["image"]; present && request.Dialect == "async" {
			var one string
			var multiple []string
			if common.Unmarshal(value, &one) == nil {
				multiple = []string{one}
			} else if common.Unmarshal(value, &multiple) != nil {
				var image struct {
					URL    string `json:"url"`
					FileId string `json:"file_id"`
				}
				if common.Unmarshal(value, &image) != nil || strings.TrimSpace(image.URL) == "" {
					return request, errors.New("image must be a URL, URL object, or array of URLs")
				}
				if image.FileId != "" {
					return request, errors.New("file_id references are not supported")
				}
				multiple = []string{image.URL}
			}
			urls = append(urls, multiple...)
			delete(fields, "image")
		}
		for _, value := range urls {
			value = strings.TrimSpace(value)
			if value == "" {
				if request.Dialect == "sc" {
					return request, errors.New("image_urls must not contain empty values")
				}
				continue
			}
			request.Parts = append(request.Parts, AsyncImageInputPart{Type: "image_url", URL: value})
		}
		if request.Platform == "openai" {
			var images []struct {
				URL       string `json:"image_url"`
				NativeURL string `json:"url"`
				FileId    string `json:"file_id"`
			}
			if value, ok := fields["images"]; ok {
				if err := common.Unmarshal(value, &images); err != nil {
					return request, errors.New("invalid images array")
				}
			}
			for _, image := range images {
				if image.FileId != "" {
					return request, errors.New("file_id references are not supported")
				}
				if image.URL == "" {
					image.URL = image.NativeURL
				}
				if value := strings.TrimSpace(image.URL); value != "" {
					request.Parts = append(request.Parts, AsyncImageInputPart{Type: "image_url", URL: value})
				}
			}
			if value, ok := fields["n"]; ok {
				if err := common.Unmarshal(value, &request.Count); err != nil || request.Count < 1 || request.Count > dto.MaxImageN {
					return request, fmt.Errorf("n must be an integer between 1 and %d", dto.MaxImageN)
				}
			}
			if request.Dialect == "async" {
				quantities := make(map[string]common.RawMessage)
				for _, key := range []string{"create_count", "batch_size", "num_outputs"} {
					if raw, exists := fields[key]; exists {
						quantities[key] = raw
					}
				}
				if raw, exists := fields["input"]; exists {
					var input map[string]common.RawMessage
					if err := common.Unmarshal(raw, &input); err != nil {
						return request, errors.New("invalid provider image input")
					}
					if count, exists := input["num_outputs"]; exists {
						quantities["input.num_outputs"] = count
					}
				}
				if raw, exists := fields["parameters"]; exists {
					var parameters map[string]common.RawMessage
					if common.Unmarshal(raw, &parameters) != nil {
						return request, errors.New("invalid image parameters")
					}
					if count, exists := parameters["n"]; exists {
						quantities["parameters.n"] = count
					}
				}
				if raw, exists := fields["sequential_image_generation_options"]; exists {
					var options map[string]common.RawMessage
					if err := common.Unmarshal(raw, &options); err != nil {
						return request, errors.New("invalid sequential image options")
					}
					if count, exists := options["max_images"]; exists {
						quantities["sequential_image_generation_options.max_images"] = count
					}
				}
				_, quantitySet := fields["n"]
				for name, raw := range quantities {
					var count uint
					if common.Unmarshal(raw, &count) != nil || count < 1 || count > dto.MaxImageN {
						return request, fmt.Errorf("%s must be an integer between 1 and %d", name, dto.MaxImageN)
					}
					if quantitySet && int(count) != request.Count {
						return request, errors.New("conflicting image quantities")
					}
					request.Count = int(count)
					quantitySet = true
				}
			}
			if value, present := fields["parameters"]; present {
				var parameters dto.ImageBillingParameters
				if err := common.Unmarshal(value, &parameters); err != nil {
					return request, errors.New("invalid image parameters")
				}
				quantity := dto.ImageRequest{N: common.GetPointer(uint(request.Count)), BillingParameters: &parameters}
				count, err := quantity.ImageCount(true)
				if err != nil {
					return request, err
				}
				request.Count = int(count)
			}
			request.Native = fields
		}
		request.Prompt = strings.TrimSpace(request.Prompt)
		request.Parts = append(request.Parts, AsyncImageInputPart{Type: "text", Text: request.Prompt})
	}
	if request.Prompt == "" || len(request.Prompt) > 64<<10 {
		return request, errors.New("prompt is required and must not exceed 64 KiB")
	}
	if request.Dialect == "async" && request.Model == dto.Banana3ImageModel {
		if err := normalizeImageLayering(&request, fields); err != nil {
			return request, err
		}
	}
	if request.Provider == constant.HuahuoImagePluginKey && (request.Dialect != "async" || request.Count != 1) {
		return request, errors.New("Huahuo images require an asynchronous request with n=1")
	}
	references := request.ReferenceImageCount()
	if references > cfg.MaxReferences {
		return request, errors.New("too_many_reference_images_for_model")
	}
	if references > 0 {
		request.Kind = "image_to_image"
	}
	if (strings.HasSuffix(path, "edits_oa") || strings.HasSuffix(path, "edits_async")) && references == 0 {
		return request, errors.New("reference images are required for edits")
	}
	if _, ok := fields["mask"]; ok && references == 0 {
		return request, errors.New("mask requires reference images")
	}
	if raw, ok := fields["mask"]; ok {
		var mask struct {
			URL string `json:"image_url"`
		}
		var maskURL string
		if request.Dialect == "async" && common.Unmarshal(raw, &maskURL) == nil {
			mask.URL = maskURL
		} else if err := common.Unmarshal(raw, &mask); err != nil {
			return request, errors.New("mask.image_url is required")
		}
		if mask.URL == "" {
			return request, errors.New("mask.image_url is required")
		}
		request.Parts = append(request.Parts, AsyncImageInputPart{Type: "mask", URL: mask.URL})
	}
	referenceIndex := 0
	for _, part := range request.Parts {
		if part.Type != "image_url" && part.Type != "mask" {
			continue
		}
		referenceIndex++
		if !strings.HasPrefix(strings.ToLower(part.URL), "data:") {
			if IsGatewayImageReference(part.URL) {
				continue
			}
			if _, err := ValidateImageReferenceURL(part.URL); err != nil {
				return request, fmt.Errorf("Reference image %d: %w", referenceIndex, err)
			}
			continue
		}
		if _, err := DownloadImageReference(context.Background(), part.URL, cfg); err != nil {
			return request, fmt.Errorf("Reference image %d: %w", referenceIndex, err)
		}
	}
	if request.Platform == "openai" {
		halfK := strings.EqualFold(strings.TrimSpace(request.Resolution), "0.5K") || strings.EqualFold(strings.TrimSpace(request.Size), "0.5K")
		if request.UsesImageLayering() {
			// Layering has already normalized and validated its native dimensions.
		} else if request.Dialect == "async" && (request.Provider == "tabtab" || request.Provider == constant.HuahuoImagePluginKey) {
			// Some providers accept fixed sizes and aspect ratios outside the OpenAI presets.
			// Preserve their dimensions until the selected channel mapping is
			// known; its shared admission/submission validator owns the limits.
			request.Size = strings.TrimSpace(request.Size)
			request.Resolution = strings.ToUpper(strings.TrimSpace(request.Resolution))
			request.AspectRatio = strings.TrimSpace(request.AspectRatio)
		} else if request.Dialect == "async" && (request.Provider == "gemini" || request.Provider == "" && halfK) {
			if err := normalizeAsyncGeminiDimensions(&request); err != nil {
				return request, err
			}
		} else if request.Dialect != "async" || request.Size == "" || dto.IsExtendedImageResolution(AsyncImageRoutingResolution(request)) {
			if err := normalizeAsyncOpenAIDimensions(&request); err != nil {
				return request, err
			}
		}
		_, _, pixelSize := imageDimensions(request.Size)
		seedreamPixels := pixelSize && strings.EqualFold(request.Model, Seedream55ImageModel) &&
			request.Provider != "tabtab" && request.Provider != constant.HuahuoImagePluginKey && request.Provider != "gemini"
		if request.Dialect != "async" || seedreamPixels {
			delete(request.Native, "resolution")
			delete(request.Native, "aspect_ratio")
		}
		if seedreamPixels {
			// The selected pixel size already includes the aspect ratio.
			delete(request.Native, "ratio")
		}
		delete(request.Native, "image_urls")
		delete(request.Native, "images")
		if request.Count != 1 {
			request.Native["n"], err = common.Marshal(request.Count)
			if err != nil {
				return request, err
			}
		}
		for name, value := range map[string]string{"model": request.Model, "prompt": request.Prompt, "size": request.Size} {
			if value != "" {
				data, err := common.Marshal(value)
				if err != nil {
					return request, err
				}
				request.Native[name] = data
			}
		}
	} else if err := normalizeAsyncGeminiDimensions(&request); err != nil {
		return request, err
	}
	return request, nil
}
