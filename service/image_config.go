package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"gorm.io/gorm"
)

type ImageRuntimeConfig struct {
	Revision                       int64  `json:"revision"`
	AsyncEnabled                   bool   `json:"async_enabled"`
	AutoArchive                    bool   `json:"auto_archive_to_library"`
	ConvertAsyncPNGToJPEG          bool   `json:"convert_async_png_to_jpeg"`
	BillAsyncSVGPreview            bool   `json:"bill_async_svg_preview"`
	LayeredSVGOutput               bool   `json:"-"`
	Workers                        int    `json:"worker_concurrency"`
	WorkerLease                    int    `json:"worker_lease_seconds"`
	RecoveryInterval               int    `json:"recovery_interval_seconds"`
	PollInterval                   int    `json:"poll_interval_seconds"`
	ExecutionTimeout               int    `json:"execution_timeout_seconds"`
	AttemptTimeout                 int    `json:"account_attempt_timeout_seconds"`
	ImageConcurrency               int    `json:"image_concurrency"`
	StorageRetries                 int    `json:"storage_retry_attempts"`
	BillingRetries                 int    `json:"billing_retry_attempts"`
	RetryBackoff                   int    `json:"retry_backoff_seconds"`
	OpenAIReferenceMode            string `json:"openai_reference_transport_mode"`
	GeminiReferenceMode            string `json:"gemini_reference_transport_mode"`
	GeminiAccountSwitches          int    `json:"gemini_async_max_account_switches"`
	CircuitBreaker                 bool   `json:"image_circuit_breaker_enabled"`
	FailureThreshold               int    `json:"failure_threshold"`
	Cooldown                       int    `json:"cooldown_seconds"`
	ReferenceRetries               int    `json:"reference_fetch_max_retries"`
	ReferenceRetryBase             int    `json:"reference_retry_base_seconds"`
	ReferenceRetryMax              int    `json:"reference_retry_max_seconds"`
	TransientRetries               int    `json:"upstream_transient_max_retries"`
	TransientRetryBase             int    `json:"upstream_transient_retry_base_seconds"`
	TransientRetryMax              int    `json:"upstream_transient_retry_max_seconds"`
	TimeoutRetries                 int    `json:"upstream_timeout_max_retries"`
	MixedTimeoutRetryEnabled       bool   `json:"mixed_timeout_retry_enabled"`
	TimeoutRetryBase               int    `json:"upstream_timeout_retry_base_seconds"`
	TimeoutRetryMax                int    `json:"upstream_timeout_retry_max_seconds"`
	CapacityRetries                int    `json:"capacity_max_retries"`
	CapacityRetryBase              int    `json:"capacity_retry_base_seconds"`
	CapacityRetryMax               int    `json:"capacity_retry_max_seconds"`
	TotalRetries                   int    `json:"total_max_retries"`
	RetryJitter                    int    `json:"retry_jitter_percent"`
	RetryAfterMax                  int    `json:"retry_after_max_seconds"`
	FailedRequestRetentionHours    int    `json:"failed_request_retention_hours"`
	AccountCooldownSeconds         int    `json:"account_cooldown_seconds"`
	SupplierRetryCapacity          int    `json:"supplier_retry_capacity"`
	SupplierRetryWindowSeconds     int    `json:"supplier_retry_window_seconds"`
	DownloadMaxBytes               int64  `json:"download_max_bytes"`
	ExtendedResultDownloadMaxBytes int64  `json:"extended_result_download_max_bytes"`
	DownloadMaxPixels              int64  `json:"download_max_pixels"`
	MaxReferences                  int    `json:"max_reference_images"`
	DownloadTimeout                int    `json:"download_timeout_seconds"`
	DownloadRedirects              int    `json:"download_max_redirects"`
	ReferenceConcurrency           int    `json:"reference_fetch_concurrency"`
	ReferenceCacheTTL              int    `json:"reference_cache_ttl_seconds"`
	ReferenceCacheBytes            int64  `json:"reference_cache_max_bytes"`
	UploadTimeout                  int    `json:"upload_timeout_seconds"`
	StorageUploadConcurrency       int    `json:"storage_upload_concurrency"`
	UploadsPerMinute               int    `json:"upload_per_minute"`
	InputBytesPerKey               int64  `json:"max_input_bytes_per_key"`
	SingleUploadBytes              int64  `json:"max_upload_bytes"`
	SignedURLExpiry                int    `json:"signed_url_expiry_seconds"`
	InputRetentionHours            int    `json:"input_retention_hours"`
	TaskRetentionDays              int    `json:"task_retention_days"`
	ResultRetentionDays            int    `json:"result_retention_days"`
	PromptPreview                  bool   `json:"prompt_preview_enabled"`
	PromptPreviewChars             int    `json:"prompt_preview_max_chars"`
	LibraryRetentionDays           int    `json:"library_retention_days"`
	LibraryItems                   int    `json:"library_max_items_per_user"`
	LibraryBytes                   int64  `json:"library_max_bytes_per_user"`
	LibraryImageBytes              int64  `json:"library_max_image_bytes"`
	LibraryImagePixels             int64  `json:"library_max_image_pixels"`
	ImportsPerMinute               int    `json:"library_import_per_minute"`
	SubmissionsPerMinute           int    `json:"library_submission_per_minute"`
}

func DefaultImageRuntimeConfig() ImageRuntimeConfig {
	return ImageRuntimeConfig{ExtendedResultDownloadMaxBytes: dto.MaxExtendedImageResultBytes, StorageUploadConcurrency: 4, TimeoutRetries: 2, TimeoutRetryBase: 5, TimeoutRetryMax: 10, FailedRequestRetentionHours: 24, AccountCooldownSeconds: 60, SupplierRetryCapacity: 10, SupplierRetryWindowSeconds: 60, Workers: 4, WorkerLease: 120, RecoveryInterval: 30, PollInterval: 10, ExecutionTimeout: 1200, AttemptTimeout: 300, ImageConcurrency: 4, StorageRetries: 5, BillingRetries: 10, RetryBackoff: 30, OpenAIReferenceMode: "passthrough_fallback_local", GeminiReferenceMode: "passthrough", GeminiAccountSwitches: 3, FailureThreshold: 5, Cooldown: 300, ReferenceRetries: 2, ReferenceRetryBase: 15, ReferenceRetryMax: 60, TransientRetries: 3, TransientRetryBase: 15, TransientRetryMax: 60, CapacityRetries: 5, CapacityRetryBase: 30, CapacityRetryMax: 300, TotalRetries: 16, RetryJitter: 20, RetryAfterMax: 900, DownloadMaxBytes: 32 << 20, DownloadMaxPixels: 80_000_000, MaxReferences: 14, DownloadTimeout: 30, DownloadRedirects: 3, ReferenceConcurrency: 8, ReferenceCacheTTL: 60, ReferenceCacheBytes: 128 << 20, UploadTimeout: 300, UploadsPerMinute: 20, InputBytesPerKey: 1 << 30, SingleUploadBytes: 32 << 20, SignedURLExpiry: 3600, InputRetentionHours: 24, TaskRetentionDays: 90, ResultRetentionDays: 90, PromptPreview: true, PromptPreviewChars: 160, LibraryRetentionDays: 90, LibraryItems: 1000, LibraryBytes: 5 << 30, LibraryImageBytes: 20 << 20, LibraryImagePixels: 40_000_000, ImportsPerMinute: 20, SubmissionsPerMinute: 10}
}

// ForImageResult applies additional output capacity without widening input or video limits.
// A nil channel selects the runtime limit for an already authorized result.
func (cfg ImageRuntimeConfig) ForImageResult(channel *model.Channel, modelName, resolution string) ImageRuntimeConfig {
	if !dto.IsExtendedImageResolution(resolution) {
		return cfg
	}
	limit := cfg.ExtendedResultDownloadMaxBytes
	if limit == 0 {
		limit = dto.MaxExtendedImageResultBytes
	}
	if channel != nil {
		if upstream, err := ResolveImageChannelUpstreamModel(*channel, modelName); err == nil {
			profile := channel.GetSetting().ImageExtendedResolutions[upstream]
			if profile.DownloadMaxBytes > 0 {
				limit = min(limit, profile.DownloadMaxBytes)
			}
			if profile.DownloadTimeoutSeconds > 0 {
				cfg.DownloadTimeout = profile.DownloadTimeoutSeconds
			}
		}
	}
	cfg.DownloadMaxBytes = limit
	return cfg
}

func GetImageRuntimeConfig(ctx context.Context) (ImageRuntimeConfig, error) {
	cfg := DefaultImageRuntimeConfig()
	var option model.Option
	err := model.DB.WithContext(ctx).Where(map[string]any{"key": "image_runtime_config"}).Take(&option).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := common.UnmarshalJsonStr(option.Value, &cfg); err != nil {
		return cfg, err
	}
	cfg.FailedRequestRetentionHours = model.MediaReplayRetentionSeconds / 3600
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	imageStorageUploads.configure(cfg.StorageUploadConcurrency, cfg.Revision)
	return cfg, nil
}

func (cfg ImageRuntimeConfig) Validate() error {
	if cfg.PollInterval < 1 || cfg.PollInterval > 3600 {
		return errors.New("image polling interval must be between 1 and 3600 seconds")
	}
	if cfg.StorageUploadConcurrency < 1 || cfg.StorageUploadConcurrency > 32 {
		return errors.New("image storage upload concurrency must be between 1 and 32")
	}
	if cfg.Revision < 0 || cfg.Revision > model.MaxOptionRevision {
		return model.ErrOptionRevisionInvalid
	}
	if cfg.FailedRequestRetentionHours < 0 || cfg.FailedRequestRetentionHours > 168 || cfg.AccountCooldownSeconds < 0 || cfg.AccountCooldownSeconds > 3600 || cfg.SupplierRetryCapacity < 0 || cfg.SupplierRetryCapacity > 1000 || cfg.SupplierRetryWindowSeconds < 1 || cfg.SupplierRetryWindowSeconds > 3600 {
		return errors.New("invalid image request retention or retry control limits")
	}
	positive := []int{cfg.Workers, cfg.WorkerLease, cfg.RecoveryInterval, cfg.ExecutionTimeout, cfg.AttemptTimeout, cfg.ImageConcurrency, cfg.RetryBackoff, cfg.ReferenceRetryBase, cfg.ReferenceRetryMax, cfg.TransientRetryBase, cfg.TransientRetryMax, cfg.CapacityRetryBase, cfg.CapacityRetryMax, cfg.RetryAfterMax, cfg.FailureThreshold, cfg.Cooldown, cfg.MaxReferences, cfg.DownloadTimeout, cfg.ReferenceConcurrency, cfg.UploadTimeout, cfg.UploadsPerMinute, cfg.SignedURLExpiry, cfg.InputRetentionHours, cfg.TaskRetentionDays, cfg.ResultRetentionDays, cfg.PromptPreviewChars, cfg.LibraryRetentionDays, cfg.LibraryItems, cfg.ImportsPerMinute, cfg.SubmissionsPerMinute}
	for _, value := range positive {
		if value <= 0 {
			return errors.New("image runtime limits must be positive")
		}
	}
	if cfg.StorageRetries < 0 || cfg.BillingRetries < 0 || cfg.ReferenceRetries < 0 || cfg.TransientRetries < 0 || cfg.TimeoutRetries < 0 || cfg.CapacityRetries < 0 || cfg.TotalRetries < 0 || cfg.GeminiAccountSwitches < 0 || cfg.DownloadRedirects < 0 || cfg.ReferenceCacheTTL < 0 || cfg.ReferenceCacheBytes < 0 || cfg.RetryJitter < 0 || cfg.RetryJitter > 100 {
		return errors.New("invalid image retry/cache limits")
	}
	if cfg.TimeoutRetries > 1000 || cfg.TimeoutRetryBase < 1 || cfg.TimeoutRetryMax < cfg.TimeoutRetryBase || cfg.TimeoutRetryMax > 86400 {
		return errors.New("invalid image timeout retry limits")
	}
	if cfg.UploadsPerMinute > 1000 || cfg.InputBytesPerKey <= 0 || cfg.InputBytesPerKey > 100<<30 || cfg.SingleUploadBytes <= 0 || cfg.SingleUploadBytes > 64<<20 || cfg.UploadTimeout > 600 || cfg.InputRetentionHours > 720 {
		return errors.New("SC upload limits exceed supported bounds")
	}
	if cfg.DownloadMaxBytes <= 0 || cfg.DownloadMaxPixels <= 0 || cfg.LibraryBytes <= 0 || cfg.LibraryImageBytes <= 0 || cfg.LibraryImagePixels <= 0 || cfg.MaxReferences > 128 {
		return errors.New("invalid image storage limits")
	}
	if cfg.ExtendedResultDownloadMaxBytes < 0 || cfg.ExtendedResultDownloadMaxBytes > dto.MaxExtendedImageResultBytes {
		return errors.New("invalid extended image result download limit")
	}
	// Bound administrator values before duration, exponential backoff and
	// response-size arithmetic; configurations can also arrive from the DB.
	if cfg.Workers > 10000 || cfg.ImageConcurrency > 10000 || cfg.ReferenceConcurrency > 10000 || cfg.WorkerLease > 86400 || cfg.ExecutionTimeout > 86400 || cfg.AttemptTimeout > cfg.ExecutionTimeout || cfg.RecoveryInterval > 86400 || cfg.RetryBackoff > 86400 || cfg.Cooldown > 86400 || cfg.DownloadTimeout > 600 || cfg.DownloadRedirects > 10 || cfg.SignedURLExpiry > 604800 || cfg.TaskRetentionDays > 36500 || cfg.ResultRetentionDays > 36500 || cfg.LibraryRetentionDays > 36500 || cfg.ReferenceCacheTTL > 86400 || cfg.ReferenceCacheBytes > 1<<30 || cfg.DownloadMaxBytes > 64<<20 || cfg.DownloadMaxPixels > 320_000_000 || cfg.LibraryImageBytes > 64<<20 || cfg.LibraryImagePixels > 320_000_000 || cfg.LibraryBytes > 1<<40 {
		return errors.New("image runtime limits exceed supported arithmetic bounds")
	}
	for _, value := range []int{cfg.StorageRetries, cfg.BillingRetries, cfg.ReferenceRetries, cfg.TransientRetries, cfg.CapacityRetries, cfg.TotalRetries, cfg.GeminiAccountSwitches, cfg.FailureThreshold} {
		if value > 1000 {
			return errors.New("image retry budget exceeds supported bounds")
		}
	}
	for _, value := range []int{cfg.ReferenceRetryBase, cfg.ReferenceRetryMax, cfg.TransientRetryBase, cfg.TransientRetryMax, cfg.CapacityRetryBase, cfg.CapacityRetryMax, cfg.RetryAfterMax} {
		if value > 86400 {
			return errors.New("image retry delay exceeds supported bounds")
		}
	}
	for _, mode := range []string{cfg.OpenAIReferenceMode, cfg.GeminiReferenceMode} {
		if mode != "passthrough" && mode != "local" && mode != "passthrough_fallback_local" {
			return errors.New("unsupported reference transport mode")
		}
	}
	return nil
}

func SaveImageRuntimeConfig(ctx context.Context, cfg ImageRuntimeConfig, expectedRevision ...int64) error {
	cfg.FailedRequestRetentionHours = model.MediaReplayRetentionSeconds / 3600
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := common.Marshal(cfg)
	if err != nil {
		return err
	}
	var expected *int64
	if len(expectedRevision) > 0 {
		expected = &expectedRevision[0]
	}
	revision, err := model.SaveVersionedOption(ctx, "image_runtime_config", string(data), expected)
	if err == nil {
		imageStorageUploads.configure(cfg.StorageUploadConcurrency, revision)
	}
	return err
}

type ImageModelCapability struct {
	Id                 string              `json:"id"`
	Label              string              `json:"label"`
	MediaType          string              `json:"media_type,omitempty"`
	Qualities          []string            `json:"qualities,omitempty"`
	Resolutions        []string            `json:"resolutions,omitempty"`
	Formats            []string            `json:"formats,omitempty"`
	Backgrounds        []string            `json:"backgrounds,omitempty"`
	MaxOutputImages    int                 `json:"max_output_images"`
	MaxReferenceImages int                 `json:"max_reference_images"`
	AllowHalfK         bool                `json:"allow_half_k"`
	VideoOverrides     VideoModelOverrides `json:"video_overrides,omitempty"`
}

// Nil allowlists inherit plugin choices; explicit empty lists disable them and
// must survive saving an inactive policy draft.
type VideoModelOverrides struct {
	Modes                     []string                `json:"modes,omitzero"`
	Duration                  *VideoDurationOverrides `json:"duration,omitempty"`
	Resolutions               []string                `json:"resolutions,omitzero"`
	DefaultResolution         string                  `json:"default_resolution,omitempty"`
	AspectRatios              []string                `json:"aspect_ratios,omitzero"`
	DefaultAspectRatio        string                  `json:"default_aspect_ratio,omitempty"`
	ExtensionDirections       []string                `json:"extension_directions,omitzero"`
	DefaultExtensionDirection string                  `json:"default_extension_direction,omitempty"`
	MaxInputItems             map[string]int          `json:"max_input_items,omitempty"`
}

type VideoDurationOverrides struct {
	Min     *int  `json:"min,omitempty"`
	Max     *int  `json:"max,omitempty"`
	Values  []int `json:"values,omitzero"`
	Default *int  `json:"default,omitempty"`
}

func (capability ImageModelCapability) MatchesMedia(modelName, mediaType string) bool {
	return capability.Id == modelName && (capability.MediaType == "" || capability.MediaType == mediaType)
}

func ValidateImageModelName(name string) error {
	if name != strings.TrimSpace(name) || name == "" || len(name) > 255 || !utf8.ValidString(name) || strings.Contains(name, "*") {
		return errors.New("invalid image model name")
	}
	for _, character := range name {
		if unicode.IsControl(character) {
			return errors.New("invalid image model name")
		}
	}
	return nil
}

func ImageIdentityHash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func ResolveImagePolicy(ctx context.Context, token model.Token, platform string) (model.ImageGroupPolicy, []ImageModelCapability, error) {
	group := token.Group
	if group == "" {
		var user model.User
		if err := model.DB.WithContext(ctx).Where("id = ?", token.UserId).First(&user).Error; err != nil {
			return model.ImageGroupPolicy{}, nil, err
		}
		group = user.Group
	}
	var mapping model.TokenImagePlatformMapping
	err := model.DB.WithContext(ctx).Where("token_id = ? AND platform = ?", token.Id, platform).Take(&mapping).Error
	if err == nil {
		group = mapping.Group
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return model.ImageGroupPolicy{}, nil, err
	}
	var policy model.ImageGroupPolicy
	err = model.DB.WithContext(ctx).Where("policy_key = ?", ImageIdentityHash(group, platform)).Take(&policy).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		policy = model.ImageGroupPolicy{Group: group, Platform: platform, PoolMode: "resolution"}
		return policy, nil, nil
	}
	if err != nil {
		return policy, nil, err
	}
	var models []ImageModelCapability
	if err := common.UnmarshalJsonStr(policy.Models, &models); err != nil {
		return policy, nil, fmt.Errorf("invalid image model catalog: %w", err)
	}
	for i := range models {
		if models[i].Label == "" {
			models[i].Label = models[i].Id
		}
		if models[i].MediaType != "video" && models[i].MaxOutputImages == 0 {
			models[i].MaxOutputImages = dto.MaxImageN
		}
		if models[i].MediaType != "video" && len(models[i].Resolutions) == 0 {
			models[i].Resolutions = []string{"1K", "2K", "4K"}
		}
	}
	return policy, models, nil
}

func ResolveAsyncImagePolicy(ctx context.Context, token model.Token, request AsyncImageRequest) (model.ImageGroupPolicy, []ImageModelCapability, error) {
	if request.MixedRouting != nil {
		if request.Provider != "" || request.Dialect != "async" || request.Platform != "openai" {
			return model.ImageGroupPolicy{}, nil, errors.New("invalid mixed image routing state")
		}
		policy, catalog, err := ResolveImagePolicy(ctx, token, "mixed")
		if err != nil {
			return policy, nil, err
		}
		identity := request.MixedRouting
		if policy.Group != identity.Group || policy.PoolMode != identity.PoolMode || ImagePoolBindingKey(policy, request.Model, AsyncImageRoutingResolution(request)) != identity.BindingKey {
			return policy, nil, errors.New("mixed image routing identity changed before execution")
		}
		return policy, catalog, nil
	}
	if request.PolicyPlatform != "" {
		request.Platform = request.PolicyPlatform
		return resolveInheritedImagePolicy(ctx, token, request)
	}
	if request.Dialect != "async" {
		return resolveInheritedImagePolicy(ctx, token, request)
	}
	var owner model.User
	if err := model.DB.WithContext(ctx).Where("id = ?", token.UserId).Take(&owner).Error; err != nil {
		return model.ImageGroupPolicy{}, nil, err
	}
	providers := RegisteredImageProviders()
	if request.Provider != "" {
		providers = []string{request.Provider}
	}
	var best model.ImageGroupPolicy
	var bestCatalog []ImageModelCapability
	var priority int64
	referenceCount := request.ReferenceImageCount()
	bestSupportsLayering := false
	bestSupportsReferenceCount := false
	found := false
	resolution := AsyncImageRoutingResolution(request)
	for _, provider := range providers {
		for _, family := range []string{"openai", "gemini"} {
			candidate := request
			candidate.Provider, candidate.Platform = provider, family
			policy, catalog, err := resolveInheritedImagePolicy(ctx, token, candidate)
			if err != nil {
				return policy, nil, err
			}
			if !policy.Enabled || !policy.AsyncEnabled {
				continue
			}
			if !IsUserSelectableGroup(owner.Group, policy.Group) {
				continue
			}
			if !slices.ContainsFunc(catalog, func(capability ImageModelCapability) bool {
				return capability.MatchesMedia(request.Model, "image") &&
					(!dto.IsExtendedImageResolution(resolution) || slices.Contains(capability.Resolutions, resolution))
			}) {
				continue
			}
			channels, err := ImageCandidateChannels(ctx, policy, request.Model, resolution)
			if err != nil {
				return policy, nil, err
			}
			for _, channel := range channels {
				if request.RetestChannelID > 0 && channel.Id != request.RetestChannelID {
					continue
				}
				capability := ImageChannelCapability(channel, request.Model)
				if capability.Provider != provider || !ImageCapabilitySupportsRequest(capability, request) || !ImageUpscaleChannelSupportsInput(channel, request) ||
					!ImageChannelSupportsResolution(channel, request.Model, resolution, request.Kind) {
					continue
				}
				if (capability.Provider == constant.HuahuoImagePluginKey || channel.Type == constant.ChannelTypeNewAPI && channel.GetSetting().TianyueMediaCompatibility) && !MixedImageChannelRequestSupported(channel, request) {
					continue
				}
				// Prefer a policy that can perform the requested layering before
				// comparing channel priority. Keep the ordinary candidate when no
				// compatible policy exists so admission can return its usual 400.
				supportsLayering := ImageChannelSupportsLayering(channel, request)
				if bestSupportsLayering && !supportsLayering {
					continue
				}
				supportsReferenceCount := imageChannelSupportsReferenceCount(channel, referenceCount)
				if !found || supportsLayering != bestSupportsLayering ||
					(supportsReferenceCount && !bestSupportsReferenceCount) ||
					(supportsReferenceCount == bestSupportsReferenceCount && channel.GetPriority() > priority) {
					best, bestCatalog, priority, found = policy, catalog, channel.GetPriority(), true
					bestSupportsLayering = supportsLayering
					bestSupportsReferenceCount = supportsReferenceCount
					best.AsyncProvider = provider
				}
			}
		}
	}
	if found {
		return best, bestCatalog, nil
	}
	return resolveInheritedImagePolicy(ctx, token, request)
}

// PrepareMixedImageAdmission is intentionally called only for new submissions.
// Recovery of historical tasks cannot opt into a newly enabled mixed pool.
func PrepareMixedImageAdmission(ctx context.Context, token model.Token, request *AsyncImageRequest) error {
	if request.Dialect != "async" || request.Provider != "" || request.Platform != "openai" {
		return nil
	}
	policy, catalog, err := ResolveImagePolicy(ctx, token, "mixed")
	if err != nil {
		return err
	}
	if !policy.Enabled || !policy.AsyncEnabled || !slices.ContainsFunc(catalog, func(capability ImageModelCapability) bool { return capability.MatchesMedia(request.Model, "image") }) {
		return nil
	}
	var owner model.User
	if err := model.DB.WithContext(ctx).Where("id = ?", token.UserId).Take(&owner).Error; err != nil {
		return err
	}
	if !IsUserSelectableGroup(owner.Group, policy.Group) {
		return errors.New("mixed image group is outside user permissions")
	}
	key := ImagePoolBindingKey(policy, request.Model, AsyncImageRoutingResolution(*request))
	var bindingCount int64
	if err := model.DB.WithContext(ctx).Model(&model.ImageChannelPool{}).Where("binding_key = ? AND channel_id >= ?", key, 0).Count(&bindingCount).Error; err != nil {
		return err
	}
	if bindingCount == 0 {
		return nil
	}
	request.MixedRouting = &ImageMixedRouting{Group: policy.Group, BindingKey: key, PoolMode: policy.PoolMode}
	request.PolicyPlatform = "mixed"
	return nil
}

func resolveInheritedImagePolicy(ctx context.Context, token model.Token, request AsyncImageRequest) (model.ImageGroupPolicy, []ImageModelCapability, error) {
	if request.Provider == "" || request.Provider == "openai" || request.Provider == "gemini" {
		return ResolveImagePolicy(ctx, token, request.Platform)
	}
	provider, catalog, err := ResolveImagePolicy(ctx, token, request.Provider)
	if err != nil || provider.Id != 0 {
		return provider, catalog, err
	}
	defaults, catalog, err := ResolveImagePolicy(ctx, token, request.Platform)
	if err != nil {
		return defaults, catalog, err
	}
	// A provider Token mapping can override its group even when it inherits the
	// protocol-family catalog. Look for that family's policy in the mapped group.
	var mapping model.TokenImagePlatformMapping
	lookupErr := model.DB.WithContext(ctx).Where("token_id = ? AND platform = ?", token.Id, request.Provider).Take(&mapping).Error
	if lookupErr == nil {
		// Resolve the defaults directly so a family Token mapping cannot override it.
		var policy model.ImageGroupPolicy
		lookupErr = model.DB.WithContext(ctx).Where("policy_key = ?", ImageIdentityHash(mapping.Group, request.Platform)).Take(&policy).Error
		if lookupErr == nil {
			if err := common.UnmarshalJsonStr(policy.Models, &catalog); err != nil {
				return policy, nil, err
			}
			defaults = policy
			for i := range catalog {
				if catalog[i].Label == "" {
					catalog[i].Label = catalog[i].Id
				}
				if catalog[i].MediaType != "video" && catalog[i].MaxOutputImages == 0 {
					catalog[i].MaxOutputImages = dto.MaxImageN
				}
				if catalog[i].MediaType != "video" && len(catalog[i].Resolutions) == 0 {
					catalog[i].Resolutions = []string{"1K", "2K", "4K"}
				}
			}
		} else if errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			defaults.Group = mapping.Group
			defaults.Enabled = false
			defaults.AsyncEnabled = false
		} else {
			return defaults, nil, lookupErr
		}
	} else if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
		return defaults, nil, lookupErr
	}
	return defaults, catalog, nil
}
