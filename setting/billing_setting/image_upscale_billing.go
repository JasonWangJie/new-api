package billing_setting

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
)

// The model pricing editor stores the four USD amounts as a fixed-price
// expression. Match that shape so bracket boundaries stay the same for all
// channels, regardless of vendor pricing or configuration.
var imageUpscalePricePattern = regexp.MustCompile(
	"^\\s*" + imageUpscaleTierPattern(1) + imageUpscaleTierPattern(2) + imageUpscaleTierPattern(3) + imageUpscaleTierPattern(4) + "\\s*$",
)

func imageUpscaleTierPattern(scale int) string {
	name := strconv.Itoa(scale)
	tier := "tier\\(\\s*\"" + name + "x\"\\s*,\\s*fixed\\(\\s*([0-9]+(?:\\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)\\s*\\)\\s*\\)"
	if scale == 4 {
		return tier
	}
	return "param\\(\\s*\"scale\"\\s*\\)\\s*<=\\s*" + name + "\\s*\\?\\s*" + tier + "\\s*:\\s*"
}

func ValidateImageUpscalePricing(expression string) error {
	prices := imageUpscalePricePattern.FindStringSubmatch(expression)
	if prices == nil {
		return errors.New("image upscale pricing requires four fixed prices for the 1x, 2x, 3x and 4x brackets")
	}
	for index, amount := range prices[1:] {
		price, err := strconv.ParseFloat(amount, 64)
		if err != nil {
			return fmt.Errorf("invalid %dx image upscale price", index+1)
		}
		if _, err := common.QuotaRoundStrict(price * common.QuotaPerUnit); err != nil {
			return fmt.Errorf("invalid %dx image upscale price: %w", index+1, err)
		}
	}
	_, err := billingexpr.CompileFromCache(expression)
	return err
}
