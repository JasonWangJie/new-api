package billing_setting

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
)

var (
	imageUpscaleScaleTiers       = [4]string{"1x", "2x", "3x", "4x"}
	imageUpscaleOutputPixelTiers = [4]string{"420w", "1680w", "6720w", "13440w"}
	imageUpscaleOutputPixelCaps  = [4]int64{4_200_000, 16_800_000, 67_200_000, common.ImageUpscaleMaxOutputPixels}
	imageUpscaleScalePattern     = imageUpscalePricingPattern("scale", [4]int64{1, 2, 3, 4}, imageUpscaleScaleTiers)
	imageUpscaleOutputPattern    = imageUpscalePricingPattern("output_pixels", imageUpscaleOutputPixelCaps, imageUpscaleOutputPixelTiers)
)

// These canonical expressions give every channel the same price brackets.
func imageUpscalePricingPattern(parameter string, caps [4]int64, tiers [4]string) *regexp.Regexp {
	var pattern strings.Builder
	pattern.WriteString(`^\s*`)
	for index, tier := range tiers {
		if index < len(tiers)-1 {
			fmt.Fprintf(&pattern, `param\(\s*"%s"\s*\)\s*<=\s*%d\s*\?\s*`, parameter, caps[index])
		}
		fmt.Fprintf(&pattern, `tier\(\s*"%s"\s*,\s*fixed\(\s*([0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)\s*\)\s*\)`, tier)
		if index < len(tiers)-1 {
			pattern.WriteString(`\s*:\s*`)
		}
	}
	pattern.WriteString(`\s*$`)
	return regexp.MustCompile(pattern.String())
}

// ImageUpscaleUsesOutputPixels identifies the configured output-pixel pricing shape.
func ImageUpscaleUsesOutputPixels(expression string) bool {
	return imageUpscaleOutputPattern.MatchString(expression)
}

// ImageUpscaleMaxPricePixels returns the first highest-priced bracket's upper bound.
// It allows a reservation when the source image dimensions are unknown.
func ImageUpscaleMaxPricePixels(expression string) int64 {
	prices := imageUpscaleOutputPattern.FindStringSubmatch(expression)
	if prices == nil {
		return 0
	}
	var highestBracket int
	highestPrice := -1.0
	for index, amount := range prices[1:] {
		price, err := strconv.ParseFloat(amount, 64)
		if err != nil {
			return 0
		}
		if price > highestPrice {
			highestPrice, highestBracket = price, index
		}
	}
	return imageUpscaleOutputPixelCaps[highestBracket]
}

func ValidateImageUpscalePricing(expression string) error {
	tiers, prices := imageUpscaleScaleTiers, imageUpscaleScalePattern.FindStringSubmatch(expression)
	if prices == nil {
		tiers, prices = imageUpscaleOutputPixelTiers, imageUpscaleOutputPattern.FindStringSubmatch(expression)
	}
	if prices == nil {
		return errors.New("image upscale pricing requires four fixed prices for either the scale or output pixel brackets")
	}
	for index, amount := range prices[1:] {
		price, err := strconv.ParseFloat(amount, 64)
		if err != nil {
			return fmt.Errorf("invalid %s image upscale price", tiers[index])
		}
		if _, err := common.QuotaRoundStrict(price * common.QuotaPerUnit); err != nil {
			return fmt.Errorf("invalid %s image upscale price: %w", tiers[index], err)
		}
	}
	_, err := billingexpr.CompileFromCache(expression)
	return err
}
