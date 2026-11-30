package billing_setting

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImageUpscalePricingUsesNextWholeNumberBracket(t *testing.T) {
	const expression = `param("scale") <= 1 ? tier("1x", fixed(0)) :
param("scale") <= 2 ? tier("2x", fixed(0.02)) :
param("scale") <= 3 ? tier("3x", fixed(0.03)) :
tier("4x", fixed(0.04))`
	require.NoError(t, ValidateImageUpscalePricing(expression))
	assert.False(t, ImageUpscaleUsesOutputPixels(expression))
	assert.Zero(t, ImageUpscaleMaxPricePixels(expression))
	for _, tc := range []struct {
		scale float64
		tier  string
		cost  float64
	}{
		{1, "1x", 0},
		{1.1, "2x", 20000},
		{2, "2x", 20000},
		{2.1, "3x", 30000},
		{3, "3x", 30000},
		{3.1, "4x", 40000},
		{4, "4x", 40000},
	} {
		t.Run(fmt.Sprint(tc.scale), func(t *testing.T) {
			body, err := common.Marshal(map[string]float64{"scale": tc.scale})
			require.NoError(t, err)
			cost, trace, err := billingexpr.RunExprWithRequest(expression, billingexpr.TokenParams{}, billingexpr.RequestInput{Body: body})
			require.NoError(t, err)
			assert.Equal(t, tc.tier, trace.MatchedTier)
			assert.Equal(t, tc.cost, cost)
			assert.Equal(t, billingexpr.BillingUnitRequest, trace.BillingUnit)
		})
	}
	for _, bad := range []string{
		strings.Replace(expression, "<= 2", "< 2", 1),
		strings.Replace(expression, "fixed(0.04)", "p", 1),
		strings.Replace(expression, "fixed(0.04)", "fixed(1e20)", 1),
		strings.Replace(expression, "fixed(0.04)", "fixed(-0.01)", 1),
	} {
		assert.Error(t, ValidateImageUpscalePricing(bad))
	}
}

func TestImageUpscalePricingUsesOutputPixelBrackets(t *testing.T) {
	const expression = `param("output_pixels") <= 4200000 ? tier("420w", fixed(0.01)) :
param("output_pixels") <= 16800000 ? tier("1680w", fixed(0.02)) :
param("output_pixels") <= 67200000 ? tier("6720w", fixed(0.03)) :
tier("13440w", fixed(0.04))`
	require.NoError(t, ValidateImageUpscalePricing(expression))
	assert.True(t, ImageUpscaleUsesOutputPixels(expression))
	assert.EqualValues(t, 134_400_000, ImageUpscaleMaxPricePixels(expression))
	nonmonotonic := strings.Replace(expression, "fixed(0.02)", "fixed(0.08)", 1)
	assert.EqualValues(t, 16_800_000, ImageUpscaleMaxPricePixels(nonmonotonic))
	tiedMaximum := strings.Replace(expression, "fixed(0.01)", "fixed(0.04)", 1)
	assert.EqualValues(t, 4_200_000, ImageUpscaleMaxPricePixels(tiedMaximum))
	for _, tc := range []struct {
		pixels int
		tier   string
		cost   float64
	}{
		{4_200_000, "420w", 10000},
		{4_200_001, "1680w", 20000},
		{16_800_000, "1680w", 20000},
		{16_800_001, "6720w", 30000},
		{67_200_000, "6720w", 30000},
		{67_200_001, "13440w", 40000},
		{134_400_000, "13440w", 40000},
	} {
		t.Run(fmt.Sprint(tc.pixels), func(t *testing.T) {
			body, err := common.Marshal(map[string]int{"output_pixels": tc.pixels, "scale": 1})
			require.NoError(t, err)
			cost, trace, err := billingexpr.RunExprWithRequest(expression, billingexpr.TokenParams{}, billingexpr.RequestInput{Body: body})
			require.NoError(t, err)
			assert.Equal(t, tc.tier, trace.MatchedTier)
			assert.Equal(t, tc.cost, cost)
			assert.Equal(t, billingexpr.BillingUnitRequest, trace.BillingUnit)
		})
	}
	for _, bad := range []string{
		strings.Replace(expression, "<= 4200000", "<= 4200001", 1),
		strings.Replace(expression, "<= 16800000", "< 16800000", 1),
		strings.Replace(expression, `param("output_pixels")`, `param("scale")`, 1),
		strings.Replace(expression, `"13440w"`, `"4x"`, 1),
		strings.Replace(expression, "fixed(0.04)", "fixed(-0.01)", 1),
	} {
		assert.False(t, ImageUpscaleUsesOutputPixels(bad))
		assert.Zero(t, ImageUpscaleMaxPricePixels(bad))
		assert.Error(t, ValidateImageUpscalePricing(bad))
	}
	tooLarge := strings.Replace(expression, "fixed(0.04)", "fixed(1e20)", 1)
	assert.ErrorContains(t, ValidateImageUpscalePricing(tooLarge), "invalid 13440w image upscale price")
}

func TestSmokeTestTaskExprValidatesDeclaredUsageVectors(t *testing.T) {
	videoSchema := map[string]jsplugin.UsageFieldSchema{
		"seconds": {Type: "number", Unit: "second"},
		"mode":    {Enum: []string{"std", "pro"}},
		"quality": {Enum: []string{"sd", "hd"}},
	}

	tests := []struct {
		name          string
		schema        map[string]jsplugin.UsageFieldSchema
		expression    string
		expectedError string
	}{
		{
			name:          "fixed prices are not task usage prices",
			schema:        videoSchema,
			expression:    `true ? tier("normal", u("seconds") * 0.4) : tier("fixed", fixed(0.01))`,
			expectedError: "fixed pricing is not supported for task usage expressions",
		},
		{
			name:       "declared numeric and enum facts",
			schema:     videoSchema,
			expression: `u("mode") == "pro" ? tier("pro", u("seconds") * 0.8) : tier("std", u("seconds") * 0.4)`,
		},
		{
			name:          "undeclared literal key",
			schema:        videoSchema,
			expression:    `tier("base", u("clips") * 0.1)`,
			expectedError: `usage key "clips" is not declared`,
		},
		{
			name:          "negative duration boundary",
			schema:        videoSchema,
			expression:    fmt.Sprintf(`u("seconds") == %d ? -1 : 0`, relaycommon.MaxTaskDurationSeconds),
			expectedError: "result must be finite and non-negative",
		},
		{
			name:          "negative count boundary",
			schema:        map[string]jsplugin.UsageFieldSchema{"clips": {Type: "number", Unit: "count"}},
			expression:    fmt.Sprintf(`u("clips") == %d ? -1 : 0`, dto.MaxImageN),
			expectedError: "result must be finite and non-negative",
		},
		{
			name:          "negative token boundary",
			schema:        map[string]jsplugin.UsageFieldSchema{"tokens": {Type: "number", Unit: "token"}},
			expression:    fmt.Sprintf(`u("tokens") == %d ? -1 : 0`, common.MaxQuota),
			expectedError: "result must be finite and non-negative",
		},
		{
			name:          "negative credit boundary",
			schema:        map[string]jsplugin.UsageFieldSchema{"units": {Type: "number", Unit: "credit"}},
			expression:    fmt.Sprintf(`u("units") == %d ? -1 : 0`, common.MaxQuota),
			expectedError: "result must be finite and non-negative",
		},
		{
			name:          "negative enum combination",
			schema:        videoSchema,
			expression:    `u("mode") == "pro" && u("quality") == "hd" ? -1 : 0`,
			expectedError: "result must be finite and non-negative",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := SmokeTestTaskExpr(testCase.expression, testCase.schema)
			if testCase.expectedError == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, testCase.expectedError)
		})
	}
}

func TestSmokeTestTaskExprCapsOversizedEnumProductsAtLastCombination(t *testing.T) {
	schema := make(map[string]jsplugin.UsageFieldSchema, 7)
	condition := ""
	for index := range 7 {
		schema[fmt.Sprintf("enum_%d", index)] = jsplugin.UsageFieldSchema{Enum: []string{"first", "middle", "last"}}
		if condition != "" {
			condition += " && "
		}
		condition += fmt.Sprintf(`u("enum_%d") == "last"`, index)
	}

	err := SmokeTestTaskExpr(condition+" ? -1 : 0", schema)
	require.ErrorContains(t, err, "result must be finite and non-negative")
}

func TestSmokeTestExprRejectsTaskUsageWithoutSchema(t *testing.T) {
	err := SmokeTestExpr(`u("mode") == "std" ? 1 : 2`)
	require.Error(t, err)
	assert.ErrorContains(t, err, "mode")
	assert.ErrorContains(t, err, "no task plugin usage schema")

	require.NoError(t, SmokeTestExpr(`tier("base", p * 2 + c * 8)`))
}
