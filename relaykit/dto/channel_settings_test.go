package dto

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestChannelImageExecutionSettings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		valid bool
	}{
		{"inherit", `{}`, true},
		{"configured", `{"image_max_reference_bytes":20971520,"image_attempt_timeout_seconds":600,"image_concurrency_limit":8}`, true},
		{"zero bytes", `{"image_max_reference_bytes":0}`, false},
		{"oversized bytes", `{"image_max_reference_bytes":67108865}`, false},
		{"negative timeout", `{"image_attempt_timeout_seconds":-1}`, false},
		{"oversized timeout", `{"image_attempt_timeout_seconds":86401}`, false},
		{"zero capacity", `{"image_concurrency_limit":0}`, false},
		{"oversized capacity", `{"image_concurrency_limit":10001}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var settings ChannelSettings
			require.NoError(t, kitutil.Unmarshal([]byte(tc.input), &settings))
			if tc.valid {
				require.NoError(t, settings.ValidateImageGeneration())
			} else {
				require.Error(t, settings.ValidateImageGeneration())
			}
			if tc.name == "inherit" {
				encoded, err := kitutil.Marshal(settings)
				require.NoError(t, err)
				assert.NotContains(t, string(encoded), "image_max_reference_bytes")
				assert.NotContains(t, string(encoded), "image_attempt_timeout_seconds")
				assert.NotContains(t, string(encoded), "image_concurrency_limit")
			}
		})
	}
}

func TestWolongChannelVideoCapabilities(t *testing.T) {
	two, zero := 2, 0
	base := TaskVideoModelConfig{Duration: TaskVideoDuration{Values: []int{5, 10}, Default: 5}, Resolutions: []string{"1440p"}, AspectRatios: []string{"auto", "3:2"}, Modes: []string{"text_to_video", "first_last_frame"}, References: TaskVideoReferences{Images: &two, Videos: &zero, Audios: &zero}, BillingMode: "per_request"}
	settings := ChannelSettings{TaskPluginKey: "wolong", TaskPluginModelConfigs: map[string]TaskVideoModelConfig{"future-wolong": base}}
	require.NoError(t, settings.ValidateTaskVideoModels(3600))
	for _, change := range []func(*TaskVideoModelConfig){
		func(c *TaskVideoModelConfig) { c.AspectRatios = []string{"adaptive"} },
		func(c *TaskVideoModelConfig) { c.Resolutions = []string{"bad/size"} },
		func(c *TaskVideoModelConfig) { c.Resolutions = []string{"-invalid"} },
		func(c *TaskVideoModelConfig) { c.References.ImageUpload = true },
		func(c *TaskVideoModelConfig) { c.References.ImageDataURI = true },
		func(c *TaskVideoModelConfig) { one := 1; c.References.Images = &one },
	} {
		config := base
		change(&config)
		assert.Error(t, config.ValidateForPlugin("wolong", 3600))
	}
	for _, name := range []string{"-model", "vendor/model", "模型", strings.Repeat("a", 255)} {
		settings.TaskPluginModelConfigs = map[string]TaskVideoModelConfig{name: base}
		assert.NoError(t, settings.ValidateTaskVideoModels(3600))
	}
	for _, name := range []string{"", " model", "model ", "model,name", "model*", "model\nname", strings.Repeat("a", 256), strings.Repeat("图", 86)} {
		settings.TaskPluginModelConfigs = map[string]TaskVideoModelConfig{name: base}
		assert.Error(t, settings.ValidateTaskVideoModels(3600))
	}
}

func TestPresetCustomVideoCapabilities(t *testing.T) {
	two, zero := 2, 0
	for _, key := range []string{"drama", "yali", "tabtab", "nldw", "yuxibox", "tianyue"} {
		t.Run(key, func(t *testing.T) {
			base := TaskVideoModelConfig{Duration: TaskVideoDuration{Values: []int{5}}, Resolutions: []string{"720p"}, AspectRatios: []string{"16:9"}, Modes: []string{"text_to_video", "reference_to_video", "image_to_video"}, References: TaskVideoReferences{Images: &two, Videos: &zero, Audios: &zero}, BillingMode: "per_request"}
			settings := ChannelSettings{TaskPluginKey: key, TaskPluginModelConfigs: map[string]TaskVideoModelConfig{"vendor/future": base}}
			require.NoError(t, settings.ValidateTaskVideoModels(3600))
			for _, mode := range []string{"image_to_video", "first_last_frame"} {
				configured := base
				configured.Modes = []string{mode}
				err := configured.ValidateForPlugin(key, 3600)
				allowed := mode == "image_to_video" || key == "drama" || key == "tabtab" || key == "yuxibox"
				if allowed {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			}
			withoutImages := base
			withoutImages.References.Images = &zero
			withoutImages.Modes = []string{"image_to_video"}
			require.ErrorContains(t, withoutImages.ValidateForPlugin(key, 3600), "image_to_video requires image support")
			base.References.ImageDataURI = true
			require.Error(t, base.ValidateForPlugin(key, 3600))
			base.References.ImageDataURI = false
			base.Resolutions, base.AspectRatios = []string{"1440p"}, []string{"3:2"}
			require.NoError(t, base.ValidateForPlugin(key, 3600))
		})
	}
}

func TestChannelImageResolutionModelMapping(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mapping     string
		decodeError bool
		invalid     bool
	}{
		{name: "disabled", mapping: `null`},
		{name: "empty", mapping: `{}`},
		{name: "multiple models", mapping: `{"seedream-5-pro":{"1K":"seedream-5-pro-1K","2K":"seedream-5-pro-2K"},"custom.image":{"4K":"vendor/image-hd"}}`},
		{name: "duplicate source", mapping: `{"image":{"1K":"first"},"image":{"2K":"second"}}`, decodeError: true},
		{name: "duplicate tier", mapping: `{"image":{"1K":"first","1K":"second"}}`, decodeError: true},
		{name: "empty model", mapping: `{"":{"1K":"target"}}`, invalid: true},
		{name: "source whitespace", mapping: `{" image":{"1K":"target"}}`, invalid: true},
		{name: "wildcard", mapping: `{"image*":{"1K":"target"}}`, invalid: true},
		{name: "empty target", mapping: `{"image":{"1K":""}}`, invalid: true},
		{name: "target whitespace", mapping: `{"image":{"1K":"target "}}`, invalid: true},
		{name: "control character", mapping: `{"image":{"1K":"target\nname"}}`, invalid: true},
		{name: "oversized UTF8 name", mapping: `{"image":{"1K":"` + strings.Repeat("图", 86) + `"}}`, invalid: true},
		{name: "extended tiers", mapping: `{"image":{"8K":"target","12K":"target-hi"}}`},
		{name: "unknown tier", mapping: `{"image":{"33K":"target"}}`, invalid: true},
		{name: "noncanonical tier", mapping: `{"image":{"2k":"target"}}`, invalid: true},
		{name: "no targets", mapping: `{"image":{}}`, invalid: true},
		{name: "null targets", mapping: `{"image":null}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var settings ChannelSettings
			err := kitutil.Unmarshal([]byte(`{"image_resolution_model_mapping":`+tc.mapping+`}`), &settings)
			if tc.decodeError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.invalid {
				require.Error(t, settings.ValidateImageGeneration())
				return
			}
			require.NoError(t, settings.ValidateImageGeneration())
			encoded, err := kitutil.Marshal(settings)
			require.NoError(t, err)
			if len(settings.ImageResolutionModelMapping) > 0 {
				assert.JSONEq(t, tc.mapping, gjson.GetBytes(encoded, "image_resolution_model_mapping").Raw)
			} else {
				assert.False(t, gjson.GetBytes(encoded, "image_resolution_model_mapping").Exists())
			}
		})
	}
}

func TestChannelVideoResolutionModelMapping(t *testing.T) {
	for _, tc := range []struct {
		name, mapping string
		invalid       bool
	}{
		{name: "exact video specifications", mapping: `{"h3":{"480p":"h3-small","720p":"h3-main","2k":"h3-main"}}`},
		{name: "duplicate model", mapping: `{"h3":{"720p":"one"},"h3":{"2k":"two"}}`, invalid: true},
		{name: "duplicate specification", mapping: `{"h3":{"720p":"one","720p":"two"}}`, invalid: true},
		{name: "native specification", mapping: `{"h3":{"768p":"target"}}`, invalid: true},
		{name: "noncanonical specification", mapping: `{"h3":{"2K":"target"}}`, invalid: true},
		{name: "empty model specifications", mapping: `{"h3":{}}`, invalid: true},
		{name: "invalid target", mapping: `{"h3":{"720p":"target,other"}}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var settings ChannelSettings
			err := kitutil.Unmarshal([]byte(`{"task_plugin_key":"yali","video_resolution_model_mapping":`+tc.mapping+`}`), &settings)
			if err == nil {
				err = settings.ValidateTaskVideoModels(3600)
			}
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			encoded, err := kitutil.Marshal(settings)
			require.NoError(t, err)
			assert.JSONEq(t, tc.mapping, gjson.GetBytes(encoded, "video_resolution_model_mapping").Raw)
		})
	}
}

func TestAdvancedCustomValidateResponsesToChatConverterPath(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
			},
		},
	}
	require.NoError(t, valid.Validate())

	validGemini := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
			},
		},
	}
	require.NoError(t, validGemini.Validate())

	tests := []struct {
		name         string
		incomingPath string
	}{
		{name: "chat completions", incomingPath: "/v1/chat/completions"},
		{name: "responses compact", incomingPath: "/v1/responses/compact"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &AdvancedCustomConfig{
				Routes: []AdvancedCustomRoute{
					{
						IncomingPath: tt.incomingPath,
						UpstreamPath: "/v1/chat/completions",
						Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
					},
				},
			}
			err := config.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "converter does not match incoming_path")
		})
	}
}

func TestAdvancedCustomValidateModelListRouteConstraints(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: AdvancedCustomModelListPath,
				UpstreamPath: "https://upstream.example/custom/models",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, valid.Validate())

	tests := []struct {
		name   string
		routes []AdvancedCustomRoute
		want   string
	}{
		{
			name: "model matching rules",
			routes: []AdvancedCustomRoute{
				{
					IncomingPath: AdvancedCustomModelListPath,
					UpstreamPath: "/v1/models",
					Models:       []string{"gpt-4o"},
				},
			},
			want: "models must be empty",
		},
		{
			name: "converter",
			routes: []AdvancedCustomRoute{
				{
					IncomingPath: AdvancedCustomModelListPath,
					UpstreamPath: "/v1/models",
					Converter:    advancedCustomConverterOpenAIChatToOpenAIResponses,
				},
			},
			want: "converter must be none",
		},
		{
			name: "model placeholder",
			routes: []AdvancedCustomRoute{
				{
					IncomingPath: AdvancedCustomModelListPath,
					UpstreamPath: "/v1/models/{model}",
				},
			},
			want: "upstream_path must not contain {model}",
		},
		{
			name: "duplicate routes",
			routes: []AdvancedCustomRoute{
				{IncomingPath: AdvancedCustomModelListPath, UpstreamPath: "/v1/models"},
				{IncomingPath: AdvancedCustomModelListPath, UpstreamPath: "/provider/models"},
			},
			want: "duplicates the /v1/models route",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&AdvancedCustomConfig{Routes: tt.routes}).Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestAdvancedCustomModelListRouteRequiresExactIncomingPath(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/{model}",
				UpstreamPath: "/generic/{model}",
			},
			{
				IncomingPath: AdvancedCustomModelListPath,
				UpstreamPath: "/provider/models",
			},
		},
	}
	require.NoError(t, config.Validate())

	route, ok := config.ModelListRoute()
	require.True(t, ok)
	assert.Equal(t, "/provider/models", route.UpstreamPath)
}

func TestAdvancedCustomValidateBalanceRouteConstraints(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{{
			IncomingPath: AdvancedCustomBalancePath,
			UpstreamPath: "/provider/balance",
			Converter:    advancedCustomConverterNone,
		}},
	}
	require.NoError(t, valid.Validate())

	route, ok := valid.BalanceRoute()
	require.True(t, ok)
	assert.Equal(t, "/provider/balance", route.UpstreamPath)

	tests := []struct {
		name   string
		routes []AdvancedCustomRoute
		want   string
	}{
		{
			name: "model matching rules",
			routes: []AdvancedCustomRoute{{
				IncomingPath: AdvancedCustomBalancePath,
				UpstreamPath: "/provider/balance",
				Models:       []string{"gpt-4o"},
			}},
			want: "models must be empty",
		},
		{
			name: "converter",
			routes: []AdvancedCustomRoute{{
				IncomingPath: AdvancedCustomBalancePath,
				UpstreamPath: "/provider/balance",
				Converter:    advancedCustomConverterOpenAIChatToOpenAIResponses,
			}},
			want: "converter must be none",
		},
		{
			name: "model placeholder",
			routes: []AdvancedCustomRoute{{
				IncomingPath: AdvancedCustomBalancePath,
				UpstreamPath: "/provider/{model}/balance",
			}},
			want: "upstream_path must not contain {model}",
		},
		{
			name: "duplicate routes",
			routes: []AdvancedCustomRoute{
				{IncomingPath: AdvancedCustomBalancePath, UpstreamPath: "/provider/balance"},
				{IncomingPath: AdvancedCustomBalancePath, UpstreamPath: "/provider/credits"},
			},
			want: "duplicates the /v1/dashboard/billing/credit_grants route",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&AdvancedCustomConfig{Routes: tt.routes}).Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestAdvancedCustomValidateDuplicateIncomingPathWithDisjointModels(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"gpt-4o"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"gemini-2.5-flash"},
			},
		},
	}

	require.NoError(t, config.Validate())
}

func TestAdvancedCustomValidateDuplicateIncomingPathRejectsOverlappingModels(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"shared-model"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"shared-model"},
			},
		},
	}

	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "models overlaps")
}

func TestAdvancedCustomValidateDuplicateIncomingPathRejectsMultipleCatchAllRoutes(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
			},
		},
	}

	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catch-all already exists")
}

func TestAdvancedCustomValidateDuplicateIncomingPathRequiresCatchAllLast(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"gemini-2.5-flash"},
			},
		},
	}

	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catch-all route must be last")
}

func TestAdvancedCustomMatchPathForModel(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"gemini-2.5-flash"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"gpt-4o"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/responses",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, config.Validate())

	geminiRoute, ok := config.MatchPathForModel("/v1/responses", "gemini-2.5-flash")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToGemini, geminiRoute.Converter)

	chatRoute, ok := config.MatchPathForModel("/v1/responses", "gpt-4o")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToOpenAIChat, chatRoute.Converter)

	fallbackRoute, ok := config.MatchPathForModel("/v1/responses", "unknown-model")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterNone, fallbackRoute.Converter)
}

func TestAdvancedCustomMatchPathForModelRegexRules(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"re:(?i)^OAI-"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/responses",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, config.Validate())

	geminiRoute, ok := config.MatchPathForModel("/v1/responses", "gemini-2.5-flash")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToGemini, geminiRoute.Converter)

	chatRoute, ok := config.MatchPathForModel("/v1/responses", "oai-test")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToOpenAIChat, chatRoute.Converter)

	fallbackRoute, ok := config.MatchPathForModel("/v1/responses", "gpt-4o")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterNone, fallbackRoute.Converter)
}

func TestAdvancedCustomRouteModelRegexRulesAreCachedCompiled(t *testing.T) {
	require.True(t, matchAdvancedCustomRouteModelRule("re:^cache-probe-", "cache-probe-model"))

	cached, ok := advancedCustomModelRegexCache.Load("^cache-probe-")
	require.True(t, ok)
	require.NotNil(t, cached)
	_, isRegexp := cached.(*regexp.Regexp)
	require.True(t, isRegexp)

	// Invalid patterns never match and are cached as nil so they are not recompiled.
	require.False(t, matchAdvancedCustomRouteModelRule("re:(", "anything"))
	cached, ok = advancedCustomModelRegexCache.Load("(")
	require.True(t, ok)
	re, _ := cached.(*regexp.Regexp)
	require.Nil(t, re)

	// Cached entries keep matching correctly on subsequent calls.
	require.True(t, matchAdvancedCustomRouteModelRule("re:^cache-probe-", "cache-probe-other"))
	require.False(t, matchAdvancedCustomRouteModelRule("re:^cache-probe-", "other-model"))
}

func TestAdvancedCustomMatchPathForModelExactRuleDoesNotMatchPrefix(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"gemini"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/responses",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, config.Validate())

	fallbackRoute, ok := config.MatchPathForModel("/v1/responses", "gemini-2.5-flash")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterNone, fallbackRoute.Converter)
}

func TestAdvancedCustomValidateDuplicateIncomingPathRejectsInvalidRegexModels(t *testing.T) {
	tests := []struct {
		name   string
		models []string
		want   string
	}{
		{name: "empty regex", models: []string{"re:"}, want: "regex is empty"},
		{name: "invalid regex", models: []string{"re:["}, want: "regex is invalid"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &AdvancedCustomConfig{
				Routes: []AdvancedCustomRoute{
					{
						IncomingPath: "/v1/responses",
						UpstreamPath: "/v1beta/models/{model}:generateContent",
						Converter:    advancedCustomConverterOpenAIResponsesToGemini,
						Models:       tt.models,
					},
				},
			}

			err := config.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestAdvancedCustomValidateDuplicateIncomingPathRejectsDuplicateRegexModels(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"re:^gemini-"},
			},
		},
	}

	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "models overlaps")
}

func TestAdvancedCustomMatchPathForModelUsesFirstMatchingRegexRoute(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterOpenAIResponsesToOpenAIChat,
				Models:       []string{"gemini-2.5-flash"},
			},
		},
	}
	require.NoError(t, config.Validate())

	route, ok := config.MatchPathForModel("/v1/responses", "gemini-2.5-flash")
	require.True(t, ok)
	assert.Equal(t, advancedCustomConverterOpenAIResponsesToGemini, route.Converter)
}

func TestAdvancedCustomSupportedEndpointTypesForModel(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/responses",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Converter:    advancedCustomConverterOpenAIResponsesToGemini,
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1beta/models/{model}:generateContent",
				UpstreamPath: "/v1beta/models/{model}:generateContent",
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1beta/models/{model}:streamGenerateContent",
				UpstreamPath: "/v1beta/models/{model}:streamGenerateContent",
				Models:       []string{"re:^gemini-"},
			},
			{
				IncomingPath: "/v1/chat/completions",
				UpstreamPath: "/v1/chat/completions",
				Models:       []string{"gpt-4o"},
			},
			{
				IncomingPath: "/v1/messages",
				UpstreamPath: "/v1/messages",
			},
			{
				IncomingPath: "/custom/endpoint",
				UpstreamPath: "/custom/endpoint",
			},
		},
	}
	require.NoError(t, config.Validate())

	assert.Equal(t, []types.EndpointType{
		types.EndpointTypeOpenAIResponse,
		types.EndpointTypeGemini,
		types.EndpointTypeAnthropic,
	}, config.SupportedEndpointTypesForModel("gemini-2.5-flash"))
	assert.Equal(t, []types.EndpointType{
		types.EndpointTypeOpenAI,
		types.EndpointTypeAnthropic,
	}, config.SupportedEndpointTypesForModel("gpt-4o"))
	assert.Equal(t, []types.EndpointType{
		types.EndpointTypeAnthropic,
	}, config.SupportedEndpointTypesForModel("other-model"))
}

func TestAdvancedCustomValidateAlphaSearchConverterPath(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath: "/v1/alpha/search",
				UpstreamPath: "/v1/alpha/search",
				Converter:    advancedCustomConverterNone,
			},
		},
	}
	require.NoError(t, valid.Validate())
	assert.Equal(t, []types.EndpointType{
		types.EndpointTypeOpenAIAlphaSearch,
	}, valid.SupportedEndpointTypesForModel("gpt-5.1"))

	nonNoneConverters := []string{
		advancedCustomConverterClaudeMessagesToOpenAIChat,
		advancedCustomConverterOpenAIChatToClaudeMessages,
		advancedCustomConverterOpenAIChatToOpenAIResponses,
		advancedCustomConverterOpenAIResponsesToOpenAIChat,
		advancedCustomConverterOpenAIResponsesToGemini,
		advancedCustomConverterGeminiContentToOpenAIChat,
		advancedCustomConverterOpenAIChatToGeminiContent,
	}
	for _, converter := range nonNoneConverters {
		t.Run(converter, func(t *testing.T) {
			config := &AdvancedCustomConfig{
				Routes: []AdvancedCustomRoute{
					{
						IncomingPath: "/v1/alpha/search",
						UpstreamPath: "/v1/alpha/search",
						Converter:    converter,
					},
				},
			}
			err := config.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "converter does not match incoming_path")
		})
	}
}

func TestAdvancedCustomValidateRoutePassThroughBody(t *testing.T) {
	valid := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath:           "/v1/chat/completions",
				UpstreamPath:           "/v1/chat/completions",
				PassThroughBodyEnabled: true,
			},
			{
				IncomingPath:           "/v1/rerank",
				UpstreamPath:           "/v1/rerank",
				Converter:              AdvancedCustomConverterSGLangRerank,
				PassThroughBodyEnabled: true,
			},
			{
				IncomingPath: "/v1/messages",
				UpstreamPath: "/v1/chat/completions",
				Converter:    advancedCustomConverterClaudeMessagesToOpenAIChat,
			},
		},
	}
	require.NoError(t, valid.Validate())

	route, ok := valid.MatchPathForModel("/v1/chat/completions", "gpt-4o")
	require.True(t, ok)
	assert.True(t, route.PassThroughBodyEnabled)
	route, ok = valid.MatchPathForModel("/v1/messages", "gpt-4o")
	require.True(t, ok)
	assert.False(t, route.PassThroughBodyEnabled)

	encoded, err := json.Marshal(valid.Routes[2])
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "pass_through_body_enabled")

	tests := []struct {
		name  string
		route AdvancedCustomRoute
		want  string
	}{
		{
			name: "converter route",
			route: AdvancedCustomRoute{
				IncomingPath:           "/v1/messages",
				UpstreamPath:           "/v1/chat/completions",
				Converter:              advancedCustomConverterClaudeMessagesToOpenAIChat,
				PassThroughBodyEnabled: true,
			},
			want: "pass_through_body_enabled requires converter none",
		},
		{
			name: "model list route",
			route: AdvancedCustomRoute{
				IncomingPath:           AdvancedCustomModelListPath,
				UpstreamPath:           "/v1/models",
				PassThroughBodyEnabled: true,
			},
			want: "pass_through_body_enabled must be false for /v1/models",
		},
		{
			name: "balance route",
			route: AdvancedCustomRoute{
				IncomingPath:           AdvancedCustomBalancePath,
				UpstreamPath:           "/provider/balance",
				PassThroughBodyEnabled: true,
			},
			want: "pass_through_body_enabled must be false for /v1/dashboard/billing/credit_grants",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&AdvancedCustomConfig{Routes: []AdvancedCustomRoute{tt.route}}).Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestChannelSettingsHTTPTransportJSONRoundTrip(t *testing.T) {
	legacy := `{"proxy":"http://127.0.0.1:8080","force_format":true}`
	var settings ChannelSettings
	require.NoError(t, json.Unmarshal([]byte(legacy), &settings))
	assert.Equal(t, "http://127.0.0.1:8080", settings.Proxy)
	assert.True(t, settings.ForceFormat)
	assert.Empty(t, settings.HTTPProtocol)
	assert.Zero(t, settings.HTTP2ConnectionShards)

	encoded, err := json.Marshal(settings)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "http_protocol")
	assert.NotContains(t, string(encoded), "http2_connection_shards")

	explicit := ChannelSettings{
		Proxy:                 "socks5://127.0.0.1:1080",
		HTTPProtocol:          HTTPProtocolHTTP1,
		HTTP2ConnectionShards: 1,
	}
	encoded, err = json.Marshal(explicit)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"http_protocol":"http1"`)

	var decoded ChannelSettings
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, explicit.HTTPProtocol, decoded.HTTPProtocol)
	assert.Equal(t, 1, decoded.HTTP2ConnectionShards)

	sharded := ChannelSettings{HTTP2ConnectionShards: 4}
	encoded, err = json.Marshal(sharded)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"http2_connection_shards":4`)
	assert.NotContains(t, string(encoded), "http_protocol")
}

func TestChannelSettingsValidateHTTPTransport(t *testing.T) {
	require.NoError(t, (&ChannelSettings{}).ValidateHTTPTransport())
	require.NoError(t, (&ChannelSettings{HTTPProtocol: "AUTO"}).ValidateHTTPTransport())
	require.NoError(t, (&ChannelSettings{HTTPProtocol: "http1"}).ValidateHTTPTransport())
	require.NoError(t, (&ChannelSettings{HTTP2ConnectionShards: 8}).ValidateHTTPTransport())

	err := (&ChannelSettings{HTTPProtocol: "http2"}).ValidateHTTPTransport()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http_protocol")

	err = (&ChannelSettings{HTTP2ConnectionShards: -1}).ValidateHTTPTransport()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http2_connection_shards")

	err = (&ChannelSettings{HTTP2ConnectionShards: 9}).ValidateHTTPTransport()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http2_connection_shards")

	err = (&ChannelSettings{HTTPProtocol: "http1", HTTP2ConnectionShards: 2}).ValidateHTTPTransport()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "http2_connection_shards")
}

func TestChannelOtherSettingsValidateToolLossPolicy(t *testing.T) {
	require.NoError(t, (*ChannelOtherSettings)(nil).ValidateToolLossPolicy())
	require.NoError(t, (&ChannelOtherSettings{}).ValidateToolLossPolicy())
	require.NoError(t, (&ChannelOtherSettings{ToolLossPolicy: "allow"}).ValidateToolLossPolicy())
	require.NoError(t, (&ChannelOtherSettings{ToolLossPolicy: "safe"}).ValidateToolLossPolicy())
	require.NoError(t, (&ChannelOtherSettings{ToolLossPolicy: "strict"}).ValidateToolLossPolicy())

	err := (&ChannelOtherSettings{ToolLossPolicy: "drop"}).ValidateToolLossPolicy()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tool_loss_policy")
}

func TestUpstreamAsyncConfigValidationMatchingAndCloneIsolation(t *testing.T) {
	var settings ChannelOtherSettings
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"upstream_async":{"profiles":[{
			"id":"vendor-video","media_type":"video","models":["mapped-video"],"operations":["generate","edit"],
			"submit":{"task_id_path":"data.task_id"},
			"poll":{"request":{"method":"POST","path":"/v1/tasks/{task_id}","query":{"model":"{upstream_model}"},"headers":{"Authorization":"Bearer {api_key}"},"body":{"id":"{task_id}"}},
			"response":{"status_path":"data.status","status_values":{"queued":["pending",1],"in_progress":["running"],"succeeded":["succeeded",true],"failed":["failed",false]},"progress_path":"data.progress","failure_reason_path":"data.error.message","result_path":"data.output.url","actual_seconds_path":"data.output.seconds","usage_paths":{"total_tokens":"usage.total_tokens"},"download_headers":{"Authorization":"Bearer {api_key}"}}}
		}]}}
	`), &settings))
	require.NotNil(t, settings.UpstreamAsync)
	require.NoError(t, settings.UpstreamAsync.Validate())

	profile, matched := settings.UpstreamAsync.Match("video", "mapped-video", "generate")
	require.True(t, matched)
	assert.Equal(t, "vendor-video", profile.ID)
	profile.Models[0] = "changed"
	profile.Poll.Request.Headers["Authorization"] = "changed"
	profile.Poll.Response.ActualSecondsPath = "changed"
	assert.Equal(t, "mapped-video", settings.UpstreamAsync.Profiles[0].Models[0])
	assert.Equal(t, "Bearer {api_key}", settings.UpstreamAsync.Profiles[0].Poll.Request.Headers["Authorization"])
	assert.Equal(t, "data.output.seconds", settings.UpstreamAsync.Profiles[0].Poll.Response.ActualSecondsPath)
	assert.True(t, settings.UpstreamAsync.HasMatch("video", "mapped-video", "edit"))
	assert.False(t, settings.UpstreamAsync.HasMatch("video", "other", "generate"))

	values := settings.UpstreamAsync.Profiles[0].Poll.Response.StatusValues
	assert.True(t, values.Queued[0].Matches(gjson.Parse(`"pending"`)))
	assert.False(t, values.Queued[0].Matches(gjson.Parse(`1`)), "JSON types must not be coerced")
	assert.True(t, values.Queued[1].Matches(gjson.Parse(`1.0`)), "numeric JSON values compare by value")
}

func TestUpstreamAsyncConfigRejectsInvalidRules(t *testing.T) {
	validProfile := func() UpstreamAsyncProfile {
		return UpstreamAsyncProfile{
			ID:         "profile",
			MediaType:  "image",
			Models:     []string{"image-model"},
			Operations: []string{"generate"},
			Submit:     UpstreamAsyncSubmit{TaskIDPath: "data.id"},
			Poll: UpstreamAsyncPoll{
				Request: UpstreamAsyncPollRequest{Method: "GET", Path: "/tasks/{task_id}"},
				Response: UpstreamAsyncPollResponse{
					StatusPath: "data.status",
					StatusValues: UpstreamAsyncStatusValues{
						Succeeded: []UpstreamAsyncStatusValue{UpstreamAsyncStatusValue(`"done"`)},
						Failed:    []UpstreamAsyncStatusValue{UpstreamAsyncStatusValue(`"failed"`)},
					},
					ResultPath: "data.urls",
				},
			},
		}
	}

	tests := []struct {
		name   string
		mutate func(*UpstreamAsyncProfile)
		want   string
	}{
		{name: "image extend", mutate: func(profile *UpstreamAsyncProfile) { profile.Operations = []string{"extend"} }, want: "does not allow extend"},
		{name: "unsafe path", mutate: func(profile *UpstreamAsyncProfile) { profile.Poll.Response.StatusPath = "data.status|@pretty" }, want: "restricted GJSON"},
		{name: "video duration on image", mutate: func(profile *UpstreamAsyncProfile) { profile.Poll.Response.ActualSecondsPath = "data.seconds" }, want: "only supported for video"},
		{name: "empty video duration path", mutate: func(profile *UpstreamAsyncProfile) {
			profile.MediaType = "video"
			profile.Poll.Response.ActualSecondsPath = "  "
		}, want: "restricted GJSON"},
		{name: "unknown placeholder", mutate: func(profile *UpstreamAsyncProfile) { profile.Poll.Request.Path = "/tasks/{secret}" }, want: "unsupported placeholder"},
		{name: "GET body", mutate: func(profile *UpstreamAsyncProfile) { profile.Poll.Request.Body = map[string]any{"id": "{task_id}"} }, want: "not allowed for GET"},
		{name: "surrounding path whitespace", mutate: func(profile *UpstreamAsyncProfile) { profile.Poll.Request.Path = " /tasks/{task_id}" }, want: "surrounding whitespace"},
		{name: "surrounding model whitespace", mutate: func(profile *UpstreamAsyncProfile) { profile.Models = []string{" image-model"} }, want: "invalid model"},
		{name: "unsafe header", mutate: func(profile *UpstreamAsyncProfile) {
			profile.Poll.Request.Headers = map[string]string{"Host": "other.example"}
		}, want: "unsafe header"},
		{name: "header whitespace", mutate: func(profile *UpstreamAsyncProfile) {
			profile.Poll.Request.Headers = map[string]string{" Authorization ": "Bearer {api_key}"}
		}, want: "unsafe header"},
		{name: "unsupported usage", mutate: func(profile *UpstreamAsyncProfile) {
			profile.Poll.Response.UsagePaths = map[string]string{"quota": "usage.quota"}
		}, want: "unsupported target"},
		{name: "overlapping statuses", mutate: func(profile *UpstreamAsyncProfile) {
			profile.Poll.Response.StatusValues.Succeeded = []UpstreamAsyncStatusValue{UpstreamAsyncStatusValue(`1`)}
			profile.Poll.Response.StatusValues.Failed = []UpstreamAsyncStatusValue{UpstreamAsyncStatusValue(`1.0`)}
		}, want: "overlaps"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile := validProfile()
			tt.mutate(&profile)
			err := (&UpstreamAsyncConfig{Profiles: []UpstreamAsyncProfile{profile}}).Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}

	first := validProfile()
	second := validProfile()
	second.ID = "overlap"
	err := (&UpstreamAsyncConfig{Profiles: []UpstreamAsyncProfile{first, second}}).Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "overlaps")
}

func TestUpstreamAsyncConfigStrictDecode(t *testing.T) {
	base := `{"profiles":[{"id":"p","media_type":"video","models":[],"operations":["generate"],"submit":{"task_id_path":"id"},"poll":{"request":{"method":"GET","path":"/tasks/{task_id}"},"response":{"status_path":"status","status_values":{"succeeded":["done"],"failed":["failed"]},"result_path":"url"}}}]}`
	var config UpstreamAsyncConfig
	require.NoError(t, kitutil.Unmarshal([]byte(base), &config))
	require.NoError(t, config.Validate())
	assert.Empty(t, config.Profiles[0].Poll.Response.ActualSecondsPath)

	withSeconds := strings.Replace(base, `"result_path":"url"`, `"result_path":"url","actual_seconds_path":"data.duration"`, 1)
	require.NoError(t, kitutil.Unmarshal([]byte(withSeconds), &config))
	require.NoError(t, config.Validate())
	assert.Equal(t, "data.duration", config.Profiles[0].Poll.Response.ActualSecondsPath)

	unsafeSeconds := strings.Replace(base, `"result_path":"url"`, `"result_path":"url","actual_seconds_path":"data.duration|@pretty"`, 1)
	require.NoError(t, kitutil.Unmarshal([]byte(unsafeSeconds), &config))
	require.ErrorContains(t, config.Validate(), "restricted GJSON")

	invalid := strings.Replace(base, `"result_path":"url"`, `"result_path":"url","unexpected":true`, 1)
	err := kitutil.Unmarshal([]byte(invalid), &config)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown field")
}
