package dto

import (
	"fmt"
	"slices"
)

const (
	Banana3ImageModel     = "gemini-nano-banana-3"
	ImageOutputLayers     = "layers"
	ImageOutputSVGLayers  = "svg_layers"
	MaxImageLayerResults  = 8
	ImageLayeringYottsuno = "yottsuno"
	ImageLayeringYY2IMG   = "yy2img"
	ImageLayeringYali     = "yali"
)

// ImageLayeringConfig opts a channel into the native protocol for Banana 3.
// The channel's regular model and resolution rules still apply.
type ImageLayeringConfig struct {
	Protocol     string                   `json:"protocol"`
	SyncUpstream bool                     `json:"sync_upstream,omitempty"`
	Layers       *ImageLayeringCapability `json:"layers,omitempty"`
	SVGLayers    *ImageLayeringCapability `json:"svg_layers,omitempty"`
}

type ImageLayeringCapability struct {
	Generate    []string `json:"text_to_image,omitempty"`
	Edit        []string `json:"image_to_image,omitempty"`
	LayerCounts []int    `json:"layer_counts,omitempty"`
}

func (p ImageLayeringConfig) Validate() error {
	if !slices.Contains([]string{ImageLayeringYottsuno, ImageLayeringYY2IMG, ImageLayeringYali}, p.Protocol) || p.Layers == nil && p.SVGLayers == nil {
		return fmt.Errorf("image_layering requires a supported protocol and an output mode")
	}
	if p.SyncUpstream && p.Protocol != ImageLayeringYottsuno {
		return fmt.Errorf("image_layering.sync_upstream is only supported with yottsuno")
	}
	for _, mode := range []string{ImageOutputLayers, ImageOutputSVGLayers} {
		capability := p.Layers
		if mode == ImageOutputSVGLayers {
			capability = p.SVGLayers
		}
		if capability == nil {
			continue
		}
		if len(capability.Generate)+len(capability.Edit) == 0 {
			return fmt.Errorf("image_layering.%s requires at least one operation and resolution", mode)
		}
		if mode == ImageOutputSVGLayers {
			if p.Protocol == ImageLayeringYali || len(capability.LayerCounts) != 0 {
				return fmt.Errorf("image_layering.svg_layers requires yottsuno or yy2img and does not accept layer_counts")
			}
		} else {
			if len(capability.LayerCounts) == 0 || len(capability.LayerCounts) > MaxImageLayerResults-1 {
				return fmt.Errorf("image_layering.layers requires valid layer_counts")
			}
			for i, count := range capability.LayerCounts {
				if count < 2 || count > MaxImageLayerResults || slices.Contains(capability.LayerCounts[:i], count) ||
					p.Protocol == ImageLayeringYottsuno && count > 6 || p.Protocol == ImageLayeringYali && count != 4 {
					return fmt.Errorf("invalid image_layering layer count: %d", count)
				}
			}
		}
		if p.Protocol == ImageLayeringYali && len(capability.Generate) > 0 {
			return fmt.Errorf("yali image_layering currently supports image_to_image only")
		}
		for _, tiers := range [][]string{capability.Generate, capability.Edit} {
			for i, tier := range tiers {
				if mode == ImageOutputSVGLayers && p.Protocol == ImageLayeringYottsuno && tier != "2K" {
					return fmt.Errorf("image_layering.svg_layers with yottsuno uses a fixed 2K resolution")
				}
				if !slices.Contains([]string{"1K", "2K", "4K", "8K"}, tier) || slices.Contains(tiers[:i], tier) ||
					tier == "8K" && mode == ImageOutputSVGLayers || p.Protocol == ImageLayeringYali && tier != "2K" {
					return fmt.Errorf("invalid image_layering resolution: %s", tier)
				}
			}
		}
	}
	return nil
}

func (p ImageLayeringConfig) Supports(mode, kind, resolution string, count int) bool {
	capability := p.Layers
	if mode == ImageOutputSVGLayers {
		capability = p.SVGLayers
	}
	if capability == nil || mode == ImageOutputLayers && !slices.Contains(capability.LayerCounts, count) {
		return false
	}
	if kind == "image_to_image" {
		return slices.Contains(capability.Edit, resolution)
	}
	return kind == "text_to_image" && slices.Contains(capability.Generate, resolution)
}
