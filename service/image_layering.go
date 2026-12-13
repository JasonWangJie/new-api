package service

import (
	"bytes"
	"errors"
	"image"
	"regexp"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

func (request AsyncImageRequest) UsesImageLayering() bool {
	return request.OutputMode == dto.ImageOutputLayers || request.OutputMode == dto.ImageOutputSVGLayers
}

func normalizeImageLayering(request *AsyncImageRequest, fields map[string]common.RawMessage) error {
	if raw, present := fields["output_mode"]; present {
		if common.Unmarshal(raw, &request.OutputMode) != nil || !slices.Contains([]string{"standard", dto.ImageOutputLayers, dto.ImageOutputSVGLayers}, request.OutputMode) {
			return errors.New("output_mode must be standard, layers or svg_layers")
		}
		delete(fields, "output_mode")
	}
	if raw, present := fields["layer_count"]; present {
		if request.OutputMode != dto.ImageOutputLayers || common.Unmarshal(raw, &request.LayerCount) != nil || request.LayerCount < 2 || request.LayerCount > dto.MaxImageLayerResults {
			return errors.New("layer_count is only supported in layers mode and must be an integer between 2 and 8")
		}
		delete(fields, "layer_count")
	}
	if !request.UsesImageLayering() {
		request.OutputMode = ""
		return nil
	}
	if request.Model != dto.Banana3ImageModel || request.Count != 1 || request.ReferenceImageCount() > 1 {
		return errors.New("image layering requires gemini-nano-banana-3, n=1 and at most one reference image")
	}
	for _, name := range []string{"mask", "layer", "layer_max_count", "layerMaxCount", "max_layers", "task", "async", "contents", "generationConfig", "generation_config", "extra_body", "parameters", "sequential_image_generation_options", "output_format", "background"} {
		if _, exists := fields[name]; exists {
			return errors.New(name + " cannot be combined with output_mode layering")
		}
	}
	if request.OutputMode == dto.ImageOutputLayers && request.LayerCount == 0 {
		request.LayerCount = 4
	}
	if err := normalizeAsyncGeminiDimensions(request); err != nil {
		return err
	}
	if request.Resolution == "" {
		request.Resolution, request.Size = "1K", "1K"
	}
	if !slices.Contains([]string{"1K", "2K", "4K", "8K"}, request.Resolution) || request.OutputMode == dto.ImageOutputSVGLayers && request.Resolution == "8K" {
		return errors.New("unsupported resolution for image layering")
	}
	request.ExplicitTier = true
	return nil
}

func ImageChannelSupportsLayering(channel model.Channel, request AsyncImageRequest) bool {
	if !request.UsesImageLayering() {
		return true
	}
	profile := channel.GetSetting().ImageLayering
	if channel.Type != constant.ChannelTypeGemini || request.Model != dto.Banana3ImageModel || profile == nil || profile.Validate() != nil ||
		!profile.Supports(request.OutputMode, request.Kind, request.Resolution, request.LayerCount) {
		return false
	}
	upstream, err := ResolveImageChannelUpstreamModel(channel, request.Model)
	return err == nil && upstream == dto.Banana3ImageModel
}

// ValidateLayeredImageResults verifies the downloadable outputs before either
// the immutable bill or the published result manifest can be created.
func ValidateLayeredImageResults(mode string, images []ImageBytes) error {
	if mode == dto.ImageOutputSVGLayers {
		if len(images) != 2 || images[0].ContentType == images[1].ContentType ||
			images[0].ContentType != "image/svg+xml" && images[1].ContentType != "image/svg+xml" ||
			!slices.Contains([]string{"image/svg+xml", "image/png", "image/jpeg", "image/webp"}, images[0].ContentType) ||
			!slices.Contains([]string{"image/svg+xml", "image/png", "image/jpeg", "image/webp"}, images[1].ContentType) {
			return errors.New("upstream must return a layered SVG and one raster preview")
		}
		return nil
	}
	if len(images) < 2 || len(images) > dto.MaxImageLayerResults {
		return errors.New("upstream must return between 2 and 8 separate layer images")
	}
	transparent := false
	for _, result := range images {
		if result.Width != images[0].Width || result.Height != images[0].Height || !slices.Contains([]string{"image/png", "image/jpeg"}, result.ContentType) {
			return errors.New("upstream image layers must share a canvas and use PNG or JPEG")
		}
		if result.ContentType == "image/png" && !transparent {
			decoded, _, err := image.Decode(bytes.NewReader(result.Data))
			if err != nil {
				return errors.New("upstream PNG image layer is invalid")
			}
			if opacity, ok := decoded.(interface{ Opaque() bool }); ok {
				transparent = !opacity.Opaque()
			}
		}
	}
	if !transparent {
		return errors.New("upstream did not return a transparent PNG layer")
	}
	return nil
}

var layerSVGStyle = regexp.MustCompile(`(?s)<style(?:\s[^>]*)?>.*?</style\s*>`)
var layerSVGFontImport = regexp.MustCompile(`@import\s+url\(\s*(?:'https://fonts\.googleapis\.com/css2\?[^'<>\r\n]*'|"https://fonts\.googleapis\.com/css2\?[^"<>\r\n]*")\s*\)\s*;`)

func stripLayerSVGFontImports(data []byte) []byte {
	return layerSVGStyle.ReplaceAllFunc(data, func(style []byte) []byte {
		return layerSVGFontImport.ReplaceAll(style, nil)
	})
}
