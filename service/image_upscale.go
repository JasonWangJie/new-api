package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"io"
	"mime"
	"mime/multipart"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

const (
	AsyncImageUpscalePath = "/v1/images/upscales_async"
	AsyncImageKindUpscale = "upscale"
	UpscaleMaxPixels      = common.ImageUpscaleMaxOutputPixels
	UpscaleMaxEdge        = 16_384
)

func IsImageUpscaleModel(name string) bool { return common.IsImageUpscaleModel(name) }

func ImageUpscaleModels() []string { return common.ImageUpscaleModels() }

func ImageUpscaleChannelSupportsInput(channel model.Channel, request AsyncImageRequest) bool {
	if request.Kind != AsyncImageKindUpscale || request.UpscaleInputWidth == 0 || request.UpscaleInputHeight == 0 {
		return true
	}
	if limit := channel.GetSetting().ImageMaxReferenceBytes; limit != nil && *limit > 0 && int64(len(request.UpscaleInput)) > *limit {
		return false
	}
	model, err := ResolveImageChannelUpstreamModel(channel, request.Model)
	return err == nil && ImageUpscaleModelSupportsInput(model, request.UpscaleInputWidth, request.UpscaleInputHeight)
}

func ImageUpscaleModelSupportsInput(name string, width, height int) bool {
	edge := UpscaleMaxEdge
	if name != "upscale-lanczos" {
		edge = 4096
	}
	return width > 0 && height > 0 && max(width, height) <= edge && int64(width)*int64(height) <= imageUpscaleInputPixelLimit(name)
}

func imageUpscaleInputPixelLimit(name string) int64 {
	if name == "upscale-lanczos" {
		return UpscaleMaxPixels
	}
	return 8_400_000
}

// ImageUpscaleOutputPixels returns zero for dimensions outside the upstream contract.
func ImageUpscaleOutputPixels(width, height int) int64 {
	if min(width, height) <= 0 || max(width, height) > UpscaleMaxEdge {
		return 0
	}
	pixels := int64(width) * int64(height)
	if pixels > UpscaleMaxPixels {
		return 0
	}
	return pixels
}

func AsyncImageUpscaleRequestHash(request AsyncImageRequest) string {
	var source string
	if request.InputFormat == "multipart" {
		sum := sha256.Sum256(request.UpscaleInput)
		source = hex.EncodeToString(sum[:])
	} else {
		source = request.Parts[0].URL
	}
	return ImageIdentityHash(AsyncImageUpscalePath, request.Model, request.InputFormat, source, strconv.Itoa(request.UpscaleScaleTenths), request.UpscaleOutputFormat)
}

func parseAsyncImageUpscale(raw []byte, contentType string, cfg ImageRuntimeConfig) (AsyncImageRequest, error) {
	request := AsyncImageRequest{Kind: AsyncImageKindUpscale, Platform: "openai", Dialect: "async", SourcePath: AsyncImageUpscalePath, InputFormat: "json", Count: 1, UpscaleOutputFormat: "png"}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return request, errors.New("invalid upscale content type")
	}
	fields := make(map[string]common.RawMessage)
	switch mediaType {
	case "application/json":
		if err := common.Unmarshal(raw, &fields); err != nil {
			return request, errors.New("invalid upscale request JSON")
		}
	case "multipart/form-data":
		request.InputFormat = "multipart"
		reader := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return request, errors.New("invalid upscale multipart form")
			}
			name := part.FormName()
			if name == "image" && part.FileName() != "" && request.UpscaleInput == nil {
				limit := min(cfg.DownloadMaxBytes, cfg.SingleUploadBytes, 64<<20)
				data, err := io.ReadAll(io.LimitReader(part, limit+1))
				if err != nil || int64(len(data)) > limit {
					return request, errors.New("uploaded image exceeds the byte limit")
				}
				request.UpscaleInput = data
				continue
			}
			if name != "model" && name != "scale" && name != "output_format" || part.FileName() != "" || fields[name] != nil {
				return request, errors.New("invalid or duplicate upscale form field")
			}
			data, err := io.ReadAll(io.LimitReader(part, 129))
			if err != nil || len(data) > 128 {
				return request, errors.New("upscale form field exceeds the length limit")
			}
			if name == "scale" {
				fields[name] = data
			} else {
				fields[name], err = common.Marshal(string(data))
				if err != nil {
					return request, err
				}
			}
		}
	default:
		return request, errors.New("upscale requests require application/json or multipart/form-data")
	}
	for name := range fields {
		switch name {
		case "model", "image", "scale", "output_format":
		default:
			return request, errors.New("unsupported upscale request field: " + name)
		}
	}
	if err := common.Unmarshal(fields["model"], &request.Model); err != nil || !common.IsImageUpscaleModel(request.Model) {
		return request, errors.New("model must be a supported upscale model")
	}
	part := AsyncImageInputPart{Type: "image_url"}
	if mediaType == "application/json" {
		var source string
		if err := common.Unmarshal(fields["image"], &source); err != nil || source == "" {
			return request, errors.New("image must contain one public HTTPS image URL")
		}
		if len(source) > 8192 {
			return request, errors.New("image URL exceeds 8192 bytes")
		}
		if _, err := ValidateImageReferenceURL(source); err != nil {
			return request, err
		}
		part.URL = source
	} else if len(request.UpscaleInput) == 0 {
		return request, errors.New("one original image file is required")
	}
	request.Parts = []AsyncImageInputPart{part}
	whole, fraction, decimal := strings.Cut(string(fields["scale"]), ".")
	multiplier, err := strconv.Atoi(whole)
	if err == nil && len(whole) == 1 && multiplier >= 1 && multiplier <= 4 && (!decimal || fraction != "") {
		request.UpscaleScaleTenths = multiplier * 10
		if significant := strings.TrimRight(fraction, "0"); len(significant) == 1 && significant[0] >= '1' && significant[0] <= '9' {
			request.UpscaleScaleTenths += int(significant[0] - '0')
		} else if significant != "" {
			request.UpscaleScaleTenths = 0
		}
	}
	if request.UpscaleScaleTenths < 10 || request.UpscaleScaleTenths > 40 {
		return request, errors.New("scale must be a number from 1 to 4 in steps of 0.1")
	}
	request.Size = strconv.FormatFloat(float64(request.UpscaleScaleTenths)/10, 'f', -1, 64) + "×"
	if output, exists := fields["output_format"]; exists {
		var format string
		if err := common.Unmarshal(output, &format); err != nil || format != "png" && format != "jpeg" {
			return request, errors.New("output_format must be png or jpeg")
		}
		request.UpscaleOutputFormat = format
	}
	return request, nil
}

// PrepareAsyncImageUpscale validates an uploaded file and locks its exact target dimensions.
func PrepareAsyncImageUpscale(ctx context.Context, request *AsyncImageRequest, cfg ImageRuntimeConfig) error {
	if request.InputFormat != "multipart" {
		return nil
	}
	return prepareAsyncImageUpscale(ctx, request, cfg, DownloadImageReference)
}

// PrepareAsyncImageUpscaleFallback materializes the URL only after the original
// upstream operation has definitively failed to fetch it.
func PrepareAsyncImageUpscaleFallback(ctx context.Context, request *AsyncImageRequest, cfg ImageRuntimeConfig) error {
	if request.Kind != AsyncImageKindUpscale || request.InputFormat != "json" || request.UpscaleFileFallback || len(request.UpscaleInput) != 0 {
		return errors.New("invalid upscale URL fallback")
	}
	if err := prepareAsyncImageUpscale(ctx, request, cfg, DownloadImageReference); err != nil {
		return err
	}
	request.UpscaleFileFallback = true
	return nil
}

// CheckpointAsyncImageUpscaleFallback stores the replacement bytes and handle
// together before any multipart request can leave the worker.
func CheckpointAsyncImageUpscaleFallback(ctx context.Context, task *model.AsyncImageTask, request *AsyncImageRequest) error {
	if task == nil || request == nil || !request.UpscaleFileFallback || len(request.UpscaleInput) == 0 {
		return model.ErrImageConflict
	}
	data, err := common.Marshal(request)
	if err != nil {
		return err
	}
	cipher, err := EncryptImagePayload(data, "task:"+task.TaskId)
	if err != nil {
		return err
	}
	return model.SaveAsyncImageUpscaleFallback(ctx, task, cipher)
}

func prepareAsyncImageUpscale(ctx context.Context, request *AsyncImageRequest, cfg ImageRuntimeConfig, download func(context.Context, string, ImageRuntimeConfig) (ImageBytes, error)) error {
	if request.Kind != AsyncImageKindUpscale {
		return nil
	}
	if len(request.Parts) != 1 || request.UpscaleScaleTenths < 10 || request.UpscaleScaleTenths > 40 {
		return errors.New("invalid image upscale input")
	}
	inputConfig := cfg
	inputConfig.DownloadMaxPixels = imageUpscaleInputPixelLimit(request.Model)
	inputConfig.DownloadMaxBytes = min(inputConfig.DownloadMaxBytes, inputConfig.SingleUploadBytes, 64<<20)
	var original ImageBytes
	var err error
	if request.InputFormat == "multipart" {
		original, err = ValidateImageBytes(request.UpscaleInput, "", inputConfig.DownloadMaxBytes, inputConfig.DownloadMaxPixels)
	} else {
		original, err = download(ctx, request.Parts[0].URL, inputConfig)
	}
	if err != nil {
		return err
	}
	if original.ContentType == "image/webp" && len(original.Data) > 20 && string(original.Data[12:16]) == "VP8X" && original.Data[20]&0x02 != 0 {
		return errors.New("animated WebP is not supported for image upscale")
	}
	if !ImageUpscaleModelSupportsInput(request.Model, original.Width, original.Height) {
		return errors.New("original image exceeds the model's maximum dimensions")
	}
	width := (int64(original.Width)*int64(request.UpscaleScaleTenths) + 5) / 10
	height := (int64(original.Height)*int64(request.UpscaleScaleTenths) + 5) / 10
	if ImageUpscaleOutputPixels(int(width), int(height)) == 0 {
		return errors.New("scaled image exceeds the output dimensions limit")
	}
	if request.UpscaleOutputFormat == "jpeg" && original.ContentType != "image/jpeg" {
		decoded, _, err := image.Decode(bytes.NewReader(original.Data))
		if err != nil {
			return errors.New("original image could not be decoded")
		}
		if opaque, ok := decoded.(interface{ Opaque() bool }); ok {
			if !opaque.Opaque() {
				return errors.New("transparent source images require png output")
			}
		}
	}
	request.UpscaleWidth, request.UpscaleHeight = int(width), int(height)
	request.UpscaleInput, request.UpscaleInputContentType = original.Data, original.ContentType
	request.UpscaleInputWidth, request.UpscaleInputHeight = original.Width, original.Height
	return nil
}
