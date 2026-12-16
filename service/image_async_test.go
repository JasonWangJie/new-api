package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/pkg/mediaretry"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	kittypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func asyncImageBytesFixture(t *testing.T) ImageBytes {
	t.Helper()
	bitmap := image.NewRGBA(image.Rect(0, 0, 3, 2))
	bitmap.Set(0, 0, color.RGBA{R: 255, A: 255})
	var output bytes.Buffer
	require.NoError(t, png.Encode(&output, bitmap))
	valid, err := ValidateImageBytes(output.Bytes(), "image/png", 1<<20, 100)
	require.NoError(t, err)
	return valid
}

func TestAsyncImageUpscaleRequestValidation(t *testing.T) {
	const publicURL = "https://example.com/original.png"
	cfg := DefaultImageRuntimeConfig()
	image := asyncImageBytesFixture(t)
	for _, tc := range []struct {
		name, model, source, scale, output, wantError string
		width, height, pixels                         int
	}{
		{name: "one", model: "upscale-lanczos", source: publicURL, scale: "1", width: 3, height: 2, pixels: UpscaleMaxPixels},
		{name: "fraction_rounded_half_up", model: "upscale-span-48", source: publicURL, scale: "1.50", width: 5, height: 3, pixels: 8_400_000},
		{name: "maximum", model: "upscale-realesrgan", source: publicURL, scale: "4", width: 12, height: 8, pixels: 8_400_000},
		{name: "below_minimum", model: "upscale-span-48", source: publicURL, scale: "0.9", wantError: "scale must be a number"},
		{name: "above_maximum", model: "upscale-span-48", source: publicURL, scale: "4.1", wantError: "scale must be a number"},
		{name: "fractional_step", model: "upscale-span-48", source: publicURL, scale: "1.05", wantError: "scale must be a number"},
		{name: "quoted_scale", model: "upscale-span-48", source: publicURL, scale: `"2"`, wantError: "scale must be a number"},
		{name: "invalid_scheme", model: "upscale-span-48", source: "http://example.com/original.png", scale: "2", wantError: "requires an HTTPS URL"},
		{name: "private_host", model: "upscale-span-48", source: "https://127.0.0.1/original.png", scale: "2", wantError: "not public"},
		{name: "unsupported_output", model: "upscale-span-48", source: publicURL, scale: "2", output: ",\"output_format\":\"webp\"", wantError: "output_format must be png or jpeg"},
		{name: "unsupported_model", model: "image-generator", source: publicURL, scale: "2", wantError: "supported upscale model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Appendf(nil, `{"model":%q,"image":%q,"scale":%s%s}`, tc.model, tc.source, tc.scale, tc.output)
			request, err := ParseAsyncImageRequest(body, "application/json", AsyncImageUpscalePath, cfg)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.NoError(t, PrepareAsyncImageUpscale(t.Context(), &request, cfg))
			assert.Empty(t, request.UpscaleInput)
			assert.Zero(t, request.UpscaleWidth)
			assert.Zero(t, request.UpscaleHeight)
			require.NoError(t, prepareAsyncImageUpscale(t.Context(), &request, cfg, func(_ context.Context, url string, downloadConfig ImageRuntimeConfig) (ImageBytes, error) {
				assert.Equal(t, publicURL, url)
				assert.EqualValues(t, tc.pixels, downloadConfig.DownloadMaxPixels)
				assert.Equal(t, cfg.DownloadMaxBytes, downloadConfig.DownloadMaxBytes)
				return image, nil
			}))
			assert.Equal(t, tc.width, request.UpscaleWidth)
			assert.Equal(t, tc.height, request.UpscaleHeight)
			assert.Equal(t, image.Data, request.UpscaleInput)
			assert.Equal(t, "png", request.UpscaleOutputFormat)
		})
	}
	t.Run("output_dimensions_and_transparency", func(t *testing.T) {
		request := AsyncImageRequest{Kind: AsyncImageKindUpscale, Model: "upscale-lanczos", InputFormat: "multipart", Parts: []AsyncImageInputPart{{Type: "image_url"}}, UpscaleScaleTenths: 40, UpscaleInput: image.Data, UpscaleOutputFormat: "png"}
		limited := cfg
		limited.DownloadMaxPixels = 80
		require.NoError(t, PrepareAsyncImageUpscale(t.Context(), &request, limited))
		request.UpscaleOutputFormat = "jpeg"
		require.ErrorContains(t, PrepareAsyncImageUpscale(t.Context(), &request, cfg), "transparent source images require png output")
		request.UpscaleInput = []byte("invalid image")
		require.ErrorContains(t, PrepareAsyncImageUpscale(t.Context(), &request, cfg), "invalid image header")
	})
}

func asyncImageWorkerFixture(t *testing.T) (*gorm.DB, model.AsyncImageTask, AsyncImageRequest, ImageRuntimeConfig, model.Channel) {
	t.Helper()
	asyncImageKeyFixture(t)
	previousDB, previousRedis, previousEnabled := model.DB, common.RDB, common.RedisEnabled
	previousType := common.MainDatabaseType()
	previousCapability, previousEstimate, previousExecute := ImageChannelCapabilityFunc, EstimateAsyncImageQuotaFunc, ExecuteAsyncImageFunc
	dialector := gorm.Dialector(sqlite.Open(filepath.Join(t.TempDir(), "worker.db")))
	if dsn := os.Getenv("IMAGE_WORKER_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_worker_test", "use the dedicated disposable image worker database")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_WORKER_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_worker_test") || strings.Contains(dsn, "/new_api_image_worker_test"), "use the dedicated disposable image worker database")
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB = db
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	if address := os.Getenv("IMAGE_WORKER_TEST_REDIS_ADDR"); address != "" {
		require.Equal(t, "127.0.0.1:26380", address, "use the disposable local Redis instance")
		require.NoError(t, client.Close())
		client = redis.NewClient(&redis.Options{Addr: address, DB: 15, MaxRetries: -1})
		require.NoError(t, client.FlushDB(t.Context()).Err())
	}
	common.RDB, common.RedisEnabled = client, true
	entities := []any{&model.MediaRetryPolicyVersion{}, &model.MediaRetryEvent{}, &model.Channel{}, &model.Ability{}, &model.Option{}, &model.User{}, &model.Token{}, &model.UserSubscription{}, &model.SubscriptionPlan{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageBill{}, &model.AsyncImageEvent{}, &model.ImageOutbox{}, &model.ImageGroupPolicy{}, &model.TokenImagePlatformMapping{}, &model.ImageChannelPool{}, &model.ImageStorageProfile{}}
	// Storage scenarios migrate these tables after the base fixture is ready.
	// Real database subtests share their disposable database, unlike SQLite's
	// in-memory fixture, so their staged bytes and object identities need reset.
	storageEntities := []any{&model.AsyncImageStagingObject{}, &model.AsyncImageResult{}, &model.ImageUploadIntent{}, &model.ImageStorageObject{}, &model.ImageLibraryItem{}, &model.ImagePublication{}}
	require.NoError(t, db.Migrator().DropTable(storageEntities...))
	t.Cleanup(func() {
		model.DB, common.RDB, common.RedisEnabled = previousDB, previousRedis, previousEnabled
		common.SetMainDatabaseType(previousType)
		ImageChannelCapabilityFunc, EstimateAsyncImageQuotaFunc, ExecuteAsyncImageFunc = previousCapability, previousEstimate, previousExecute
		assert.NoError(t, client.Close())
		assert.NoError(t, db.Migrator().DropTable(storageEntities...))
		assert.NoError(t, db.Migrator().DropTable(entities...))
		connection, openErr := db.DB()
		if assert.NoError(t, openErr) {
			assert.NoError(t, connection.Close())
		}
	})
	require.NoError(t, db.AutoMigrate(entities...))
	cfg := DefaultImageRuntimeConfig()
	cfg.AsyncEnabled, cfg.CircuitBreaker, cfg.RetryJitter = true, true, 0
	require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
	ImageChannelCapabilityFunc = func(model.Channel, string) dto.ImageCapability {
		return dto.ImageCapability{Provider: "openai", Protocol: "openai_images", Generate: true, Edit: true}
	}
	EstimateAsyncImageQuotaFunc = func(context.Context, model.Token, AsyncImageRequest, string) (int, error) {
		return 100, nil
	}
	user := model.User{Username: "worker-test", Group: "default", Quota: 1000, Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "worker-token-key", Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000}
	require.NoError(t, db.Create(&token).Error)
	aPriority, bPriority := int64(100), int64(10)
	a := model.Channel{Key: "upstream-key-a", Status: common.ChannelStatusEnabled, Type: 1, Group: "default", Models: "image-model", Priority: &aPriority}
	b := model.Channel{Key: "upstream-key-b", Status: common.ChannelStatusEnabled, Type: 1, Group: "default", Models: "image-model", Priority: &bPriority}
	require.NoError(t, db.Create(&a).Error)
	require.NoError(t, db.Create(&b).Error)
	require.NoError(t, db.Create(&[]model.Ability{{Group: "default", Model: "image-model", ChannelId: a.Id, Enabled: true}, {Group: "default", Model: "image-model", ChannelId: b.Id, Enabled: true}}).Error)
	catalog, err := common.Marshal([]ImageModelCapability{{Id: "image-model", MaxOutputImages: 1, MaxReferenceImages: 1}})
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.ImageGroupPolicy{PolicyKey: ImageIdentityHash("default", "openai"), Group: "default", Platform: "openai", Enabled: true, AsyncEnabled: true, PoolMode: "resolution", Models: string(catalog)}).Error)
	require.NoError(t, model.InitializeMediaRetryPolicy(db))
	require.NoError(t, db.Create(&model.ImageStorageProfile{ProfileId: "worker-local", Class: "temporary", Backend: "local", Root: t.TempDir(), Active: true}).Error)
	now := time.Now().Unix()
	task := model.AsyncImageTask{TaskId: "asyncimg_worker_test", UserId: user.Id, TokenId: token.Id, Group: "default", Dialect: "async", Platform: "openai", Provider: "openai", ExecutionProtocol: "openai_images", Model: "image-model", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker-lease", LeaseExpiresAt: now + 120, StartedAt: now, CreatedAt: now, ChannelId: a.Id}
	request := AsyncImageRequest{Dialect: "async", Platform: "openai", Provider: "openai", PolicyPlatform: "openai", Model: "image-model", Count: 1, Kind: "text_to_image", SourcePath: "/v1/images/generations_async", Billing: &MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.0002, QuotaToPreConsume: 100}, Ratios: map[string]float64{"n": 1}}}
	data, err := common.Marshal(request)
	require.NoError(t, err)
	task.RequestCipher, err = EncryptImagePayload(data, "task:"+task.TaskId)
	require.NoError(t, err)
	data, err = common.Marshal(a)
	require.NoError(t, err)
	task.SelectedChannelCipher, err = EncryptImagePayload(data, "image-channel:"+task.TaskId)
	require.NoError(t, err)
	require.NoError(t, db.Create(&task).Error)
	return db, task, request, cfg, b
}

func asyncImageWorkerQuotaCacheFixture(t *testing.T, task model.AsyncImageTask) {
	t.Helper()
	previousBatch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() { common.BatchUpdateEnabled = previousBatch })
	_, err := model.GetUserCache(task.UserId)
	require.NoError(t, err)
	var token model.Token
	require.NoError(t, model.DB.First(&token, task.TokenId).Error)
	// Batch mode must use already initialized live quota rather than hydrate
	// a database snapshot. Set the same quota fields used by ordinary relays.
	require.NoError(t, common.RDB.HSet(t.Context(), "token:"+common.GenerateHMAC(token.Key), "Id", token.Id, "RemainQuota", token.RemainQuota, "UsedQuota", token.UsedQuota).Err())
}

func TestHuahuoImageDispatchRecoversOriginalAttempt(t *testing.T) {
	for _, scenario := range []string{"confirmed failure", "no matching rule", "same channel rule", "no alternate", "rule disabled before dispatch", "unconfirmed poll", "charge review"} {
		t.Run(scenario, func(t *testing.T) {
			db, task, _, cfg, alternate := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			task.Provider = constant.HuahuoImagePluginKey
			key := task.HuahuoImageRequestKey()
			require.NoError(t, db.Model(&task).Update("provider", task.Provider).Error)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			require.NoError(t, model.MarkAsyncImageDispatched(t.Context(), task, task.ChannelId))
			require.ErrorIs(t, model.MarkAsyncImageDispatched(t.Context(), task, alternate.Id), model.ErrImageConflict)
			var stored model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
			assert.Equal(t, key, stored.UpstreamTaskId)
			assert.Equal(t, task.ChannelId, stored.ChannelId)
			assert.Positive(t, stored.DispatchedAt)
			require.NoError(t, db.Model(&stored).Update("lease_expires_at", time.Now().Unix()-1).Error)
			require.NoError(t, model.RecoverAsyncImageTasks(t.Context(), 5, cfg.ExecutionTimeout, 0))
			recovered, err := model.ClaimAsyncImageTask(t.Context(), task.TaskId, "huahuo-recovered-lease", cfg.WorkerLease)
			require.NoError(t, err)
			assert.Equal(t, key, recovered.UpstreamTaskId)
			assert.Equal(t, task.ChannelId, recovered.ChannelId)
			policy, err := model.GetMediaRetryPolicy(t.Context())
			require.NoError(t, err)
			action, code := mediaretry.OtherChannel, "image_concurrency_limit"
			if scenario == "same channel rule" {
				action = mediaretry.SameChannel
			}
			if scenario == "no matching rule" {
				code = "upstream_job_failed" // The supplier code takes precedence.
			}
			policy.Rules = []mediaretry.Rule{{ID: "replace", Name: "Replace failed image", Enabled: true, Scope: mediaretry.Scope{Providers: []string{constant.HuahuoImagePluginKey}}, Match: mediaretry.Match{ErrorCodes: []string{code}}, Steps: []mediaretry.Step{{ID: "retry", Action: action, MaxAttempts: 1}}}}
			policy, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
			require.NoError(t, err)
			if scenario == "no alternate" {
				require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
			}
			failure := &AsyncImageFailure{Code: 603, InternalCode: "upstream_job_failed", ProviderCode: "image_concurrency_limit", Message: "Huahuo image generation failed", UpstreamTerminal: true}
			if scenario == "unconfirmed poll" {
				// A transient poll error is durable. On the next worker run, even a
				// matching rule must leave the original operation in place.
				failure.Code, failure.InternalCode, failure.UpstreamTerminal = 606, "upstream_failed", false
			}
			if scenario == "charge review" {
				failure.Code, failure.InternalCode, failure.UpstreamTerminal, failure.ExecutionUnknown = 608, "huahuo_delivery_timeout", false, true
			}
			polls := 0
			ExecuteAsyncImageFunc = func(_ context.Context, current model.AsyncImageTask, _ AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, _ func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				polls++
				assert.Equal(t, key, current.UpstreamTaskId)
				assert.Equal(t, task.ChannelId, channel.Id)
				assert.Equal(t, "upstream-key-a", channel.Key)
				return nil, model.AsyncImageBill{}, failure
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &recovered, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
			assert.Equal(t, 1, polls)
			event, err := model.GetLatestMediaRetryEvent(t.Context(), task.TaskId)
			require.NoError(t, err)
			if scenario == "no matching rule" || scenario == "same channel rule" {
				assert.Equal(t, scenario == "same channel rule", event.Matched)
				if event.Matched {
					var decision mediaretry.Decision
					require.NoError(t, common.UnmarshalJsonStr(event.DecisionJSON, &decision))
					assert.Equal(t, mediaretry.SameChannel, decision.RequestedAction)
					assert.Equal(t, "other_channel_required", decision.BlockedReason)
				}
				assert.Equal(t, model.ImageTaskFailed, stored.Status)
				assert.Equal(t, "refunded", stored.BillingStatus)
				assert.Zero(t, stored.RetryCount)
				return
			}
			if scenario == "charge review" {
				assert.Equal(t, model.ImageTaskExecutionUnknown, stored.Status)
				assert.Equal(t, "upstream_unconfirmed", stored.ReconciliationStatus)
				assert.Equal(t, key, stored.UpstreamTaskId)
				assert.Zero(t, stored.RetryCount)
			}
			if scenario == "confirmed failure" || scenario == "no alternate" || scenario == "rule disabled before dispatch" {
				require.True(t, event.Matched)
				assert.Equal(t, mediaretry.OtherChannel, event.Action)
				assert.Equal(t, "image_concurrency_limit", event.ErrorCode)
				assert.Equal(t, model.ImageTaskQueued, stored.Status)
				assert.Empty(t, stored.UpstreamTaskId)
				assert.Equal(t, 1, stored.RetryCount)
				ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, _ AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
					require.NotEqual(t, "no alternate", scenario, "failed routing must not submit to the original channel")
					require.Equal(t, alternate.Id, channel.Id)
					require.Empty(t, current.UpstreamTaskId)
					bill, err := model.GetAsyncImageReservation(ctx, current)
					require.NoError(t, err)
					require.NotNil(t, bill)
					assert.Equal(t, "reserved", bill.Status)
					assert.Equal(t, 100, bill.ReservedQuota)
					if scenario == "rule disabled before dispatch" {
						policy.Rules[0].Enabled = false
						_, err := model.SaveMediaRetryPolicy(ctx, policy, policy.Revision, task.UserId, nil)
						require.NoError(t, err)
						err = before()
						require.ErrorIs(t, err, errImageRetryPolicyChanged)
						return nil, model.AsyncImageBill{}, err
					}
					require.NoError(t, before())
					return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 604, InternalCode: "replacement_rejected", Message: "fixture rejected the replacement"}
				}
			}
			if scenario != "charge review" {
				require.NoError(t, db.Model(&stored).Update("next_attempt_at", time.Now().Unix()-1).Error)
				recovered, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "huahuo-next-lease", cfg.WorkerLease)
				require.NoError(t, err)
				require.NoError(t, invokeAsyncImageTask(t.Context(), &recovered, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
				switch scenario {
				case "confirmed failure":
					assert.Equal(t, 1, stored.RetryCount)
					assert.Equal(t, alternate.Id, stored.ChannelId)
					require.NoError(t, db.First(&event, event.ID).Error)
					assert.True(t, event.Executed)
					return
				case "no alternate":
					assert.Equal(t, model.ImageTaskFailed, stored.Status)
					assert.Equal(t, "refunded", stored.BillingStatus)
					assert.Zero(t, stored.RetryCount)
					return
				case "rule disabled before dispatch":
					require.Equal(t, model.ImageTaskQueued, stored.Status)
					assert.Zero(t, stored.DispatchedAt)
					ExecuteAsyncImageFunc = func(context.Context, model.AsyncImageTask, AsyncImageRequest, *model.Channel, ImageRuntimeConfig, func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
						t.Fatal("the disabled rule must not submit a replacement")
						return nil, model.AsyncImageBill{}, nil
					}
					require.NoError(t, db.Model(&stored).Update("next_attempt_at", time.Now().Unix()-1).Error)
					require.NoError(t, RunAsyncImageTask(t.Context(), task.TaskId))
					require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
					assert.Equal(t, model.ImageTaskFailed, stored.Status)
					assert.Equal(t, "refunded", stored.BillingStatus)
					assert.Zero(t, stored.RetryCount)
					return
				case "unconfirmed poll":
					assert.Equal(t, 2, polls)
					assert.Equal(t, model.ImageTaskInvoking, stored.Status)
					assert.Equal(t, key, stored.UpstreamTaskId)
					assert.Zero(t, stored.RetryCount)
				}
			}
			var bill model.AsyncImageBill
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, "reserved", bill.Status)
			assert.Equal(t, 100, bill.ReservedQuota)
		})
	}
}

func TestImagePoolFallbackChannelRouting(t *testing.T) {
	for _, scenario := range []string{
		"first request", "legacy retry", "configured retry", "mixed retry", "mixed other namespace", "historical fallback failure",
		"same channel retry", "fallback just failed", "not configured", "other resolution",
		"disabled channel", "disabled key", "open circuit", "full channel", "cooling account",
		"rule excludes fallback", "reference capacity preference",
	} {
		t.Run(scenario, func(t *testing.T) {
			db, task, request, cfg, fallback := asyncImageWorkerFixture(t)
			regular := model.Channel{Key: "regular-key", Status: common.ChannelStatusEnabled, Type: 1, Group: task.Group, Models: request.Model}
			require.NoError(t, db.Create(&regular).Error)
			require.NoError(t, db.Create(&model.Ability{Group: task.Group, Model: request.Model, ChannelId: regular.Id, Enabled: true}).Error)
			policy := model.ImageGroupPolicy{Group: task.Group, Platform: "openai", PoolMode: "model_resolution", AsyncEnabled: true}
			request.Resolution = "1K"
			if strings.HasPrefix(scenario, "mixed ") {
				policy.Platform, request.Provider = "mixed", ""
				request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: ImagePoolBindingKey(policy, request.Model, request.Resolution), PoolMode: policy.PoolMode}
			}
			key := ImagePoolBindingKey(policy, request.Model, request.Resolution)
			bindings := []model.ImageChannelPool{
				{BindingKey: key, Group: task.Group, Platform: policy.Platform, Mode: policy.PoolMode, Model: request.Model, Resolution: request.Resolution, ChannelId: task.ChannelId},
				{BindingKey: key, Group: task.Group, Platform: policy.Platform, Mode: policy.PoolMode, Model: request.Model, Resolution: request.Resolution, ChannelId: fallback.Id, IsFallback: true},
				{BindingKey: key, Group: task.Group, Platform: policy.Platform, Mode: policy.PoolMode, Model: request.Model, Resolution: request.Resolution, ChannelId: regular.Id, Priority: 10},
			}
			require.NoError(t, db.Create(&bindings).Error)
			failure := ImageChannelAttempt{ChannelId: task.ChannelId, KeyFingerprint: ImageIdentityHash("image-account", strconv.Itoa(task.ChannelId), "upstream-key-a"), Dispatched: true, FinishedAt: 1, Code: 605}
			routing := ImageAccountAttemptRouting([]ImageChannelAttempt{failure}, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches)
			want := regular.Id
			switch scenario {
			case "first request":
				routing = ImageAccountRouting{}
			case "legacy retry", "mixed retry":
				want = fallback.Id
			case "configured retry":
				routing = ImagePolicyRouting(ImageAccountRouting{}, model.ImageRetryPolicyState{Pending: true, Fact: mediaretry.Fact{ChannelID: task.ChannelId}, Decision: mediaretry.Decision{Action: mediaretry.OtherChannel}})
				want = fallback.Id
			case "historical fallback failure":
				previous := failure
				previous.ChannelId, previous.KeyFingerprint = fallback.Id, ImageIdentityHash("image-account", strconv.Itoa(fallback.Id), fallback.Key)
				routing = ImageAccountAttemptRouting([]ImageChannelAttempt{previous, failure}, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches)
				want = fallback.Id
			case "same channel retry":
				routing = ImagePolicyRouting(routing, model.ImageRetryPolicyState{Pending: true, Fact: mediaretry.Fact{ChannelID: task.ChannelId}, Decision: mediaretry.Decision{Action: mediaretry.LocalSameChannel}})
				want = task.ChannelId
			case "fallback just failed":
				failure.ChannelId, failure.KeyFingerprint = fallback.Id, ImageIdentityHash("image-account", strconv.Itoa(fallback.Id), fallback.Key)
				routing = ImageAccountAttemptRouting([]ImageChannelAttempt{failure}, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches)
			case "not configured", "other resolution", "mixed other namespace":
				require.NoError(t, db.Model(&bindings[1]).Update("is_fallback", false).Error)
				if scenario != "not configured" {
					other := bindings[1]
					other.Id, other.Resolution, other.IsFallback = 0, "2K", true
					other.BindingKey = ImagePoolBindingKey(policy, request.Model, other.Resolution)
					if scenario == "mixed other namespace" {
						other.Resolution = request.Resolution
						other.BindingKey = MediaPoolBindingKey(policy, request.Model, request.Resolution, "video")
					}
					require.NoError(t, db.Create(&other).Error)
				}
			case "disabled channel":
				require.NoError(t, db.Model(&fallback).Update("status", common.ChannelStatusManuallyDisabled).Error)
			case "disabled key":
				require.NoError(t, db.Model(&fallback).Update("channel_info", model.ChannelInfo{IsMultiKey: true, MultiKeyStatusList: map[int]int{0: common.ChannelStatusManuallyDisabled}}).Error)
			case "open circuit":
				for range cfg.FailureThreshold {
					require.NoError(t, RecordImageCircuit(t.Context(), "async", fallback.Id, false, cfg))
				}
			case "full channel":
				for i := range cfg.ImageConcurrency {
					require.NoError(t, common.RDB.ZAdd(t.Context(), ImageChannelConcurrencyKey(fallback.Id), &redis.Z{Score: float64(time.Now().Unix() + 60), Member: strconv.Itoa(i)}).Err())
				}
			case "cooling account":
				require.NoError(t, common.RDB.Set(t.Context(), ImageAccountCooldownKey(ImageIdentityHash("image-account", strconv.Itoa(fallback.Id), fallback.Key)), "1", time.Minute).Err())
			case "rule excludes fallback":
				routing = ImagePolicyRouting(routing, model.ImageRetryPolicyState{Pending: true, Fact: mediaretry.Fact{ChannelID: task.ChannelId}, Decision: mediaretry.Decision{Action: mediaretry.OtherChannel, AllowedChannelIDs: []int{regular.Id}}})
			case "reference capacity preference":
				request.Kind = "image_to_image"
				for range model.DefaultImageChannelMaxReferenceImages + 1 {
					request.Parts = append(request.Parts, AsyncImageInputPart{Type: "image_url", URL: "https://example.com/image.png"})
				}
				require.NoError(t, db.Model(&regular).Update("setting", `{"image_max_reference_images":16}`).Error)
			}
			selected, _, err := PickImageChannel(t.Context(), policy, request, routing)
			require.NoError(t, err)
			require.NotNil(t, selected)
			assert.Equal(t, want, selected.Id)
		})
	}
}

func TestTabtabReferenceDownloadRejection(t *testing.T) {
	const message = `"message":"reference media could not be downloaded: HTTP 404"`
	const details = `"details":{"field":"images","index":0,"url":"https://diagnostic.example/failed.png"}`
	const refusal = `{"code":"VALIDATION_FAILED",` + message + `,` + details + `,"request_id":"REQ_reference"}`
	for _, tc := range []struct {
		name, body string
		status     int
		readError  bool
		verified   bool
	}{
		{name: "documented input details", body: refusal, status: 400, verified: true},
		{name: "without details", body: `{"code":"VALIDATION_FAILED",` + message + `}`, status: 400, verified: true},
		{name: "empty data", body: strings.TrimSuffix(refusal, "}") + `,"data":{}}`, status: 400, verified: true},
		{name: "case insensitive diagnostic", body: strings.Replace(refusal, "reference media could not be downloaded", "REFERENCE MEDIA COULD NOT BE DOWNLOADED", 1), status: 400, verified: true},
		{name: "unknown code", body: strings.Replace(refusal, "VALIDATION_FAILED", "UPSTREAM_TIMEOUT", 1), status: 400},
		{name: "wrong status", body: refusal, status: 503},
		{name: "accepted receipt", body: strings.TrimSuffix(refusal, "}") + `,"data":{"id":"accepted-job","status":"processing"}}`, status: 400},
		{name: "output evidence", body: strings.TrimSuffix(refusal, "}") + `,"url":"https://output.example/result.png"}`, status: 400},
		{name: "receipt state in diagnostic", body: strings.Replace(refusal, "HTTP 404", "task_id=accepted-job, status=processing", 1), status: 400},
		{name: "receipt state without details", body: `{"code":"VALIDATION_FAILED","message":"reference media could not be downloaded; task_id=accepted-job, status=processing"}`, status: 400},
		{name: "opaque task ID in diagnostic", body: strings.Replace(refusal, "HTTP 404", "task_id=job123", 1), status: 400},
		{name: "output URL in diagnostic", body: strings.Replace(refusal, "HTTP 404", "result_url=https://output.example/final.png", 1), status: 400},
		{name: "active diagnostic cannot hide task ID", body: strings.Replace(refusal, "reference media could not be downloaded: HTTP 404", "reference media download failed; task_id=job123; download failed", 1), status: 400},
		{name: "active diagnostic cannot hide output", body: strings.Replace(refusal, "reference media could not be downloaded: HTTP 404", "reference media download failed; result_url=https://output.example/failed; download failed", 1), status: 400},
		{name: "unknown details", body: strings.Replace(refusal, `"index":0`, `"index":0,"task_id":"accepted-job"`, 1), status: 400},
		{name: "duplicate details field", body: strings.Replace(refusal, `"field":"images"`, `"field":"results","field":"images"`, 1), status: 400},
		{name: "duplicate root details", body: strings.TrimSuffix(refusal, "}") + `,"details":{"field":"images","index":0,"url":"https://diagnostic.example/other.png"}}`, status: 400},
		{name: "output field is not input", body: strings.Replace(refusal, `"field":"images"`, `"field":"results"`, 1), status: 400},
		{name: "invalid index", body: strings.Replace(refusal, `"index":0`, `"index":-1`, 1), status: 400},
		{name: "null index", body: strings.Replace(refusal, `"index":0`, `"index":null`, 1), status: 400},
		{name: "non URL detail", body: strings.Replace(refusal, "https://diagnostic.example/failed.png", "data:image/png;base64,unexpected", 1), status: 400},
		{name: "permanent invalid input", body: strings.Replace(refusal, "reference media could not be downloaded: HTTP 404", "reference media size is invalid", 1), status: 400},
		{name: "policy contradiction", body: strings.Replace(refusal, "HTTP 404", "content_policy_violation", 1), status: 400},
		{name: "truncated envelope", body: strings.TrimSuffix(refusal, "}"), status: 400},
		{name: "read failed after complete JSON", body: refusal, status: 400, readError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reader io.Reader = strings.NewReader(tc.body)
			if tc.readError {
				reader = io.MultiReader(reader, iotest.ErrReader(io.ErrUnexpectedEOF))
			}
			failure := ClassifyTabtabImageHTTPFailure(t.Context(), &http.Response{StatusCode: tc.status, Body: io.NopCloser(reader)}, "")
			require.NotNil(t, failure)
			assert.Equal(t, tc.verified, failure.ReferenceRejectionVerified)
			assert.Equal(t, tc.verified, failure.SubmissionRejected)
			assert.Equal(t, tc.verified, failure.RetrySameChannel)
			assert.Equal(t, !tc.verified, failure.ExecutionUnknown)
			if tc.verified {
				assert.Equal(t, 602, failure.Code)
				assert.Equal(t, "VALIDATION_FAILED", failure.ProviderCode)
				assert.False(t, failure.UpstreamTerminal, "a refused submission is not an accepted job's terminal result")
			} else {
				assert.Equal(t, 608, failure.Code)
			}
		})
	}
}

func TestTabtabReferenceDownloadLocalRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, mode, transport string
		priorReferenceRetry   bool
		totalBudgetSpent      bool
		noReferences          bool
		outputReceived        bool
		localRejected         bool
		wantRetry             bool
	}{
		{name: "remote input retries original channel", transport: "remote", wantRetry: true},
		{name: "mixed input retries original channel", transport: "mixed", wantRetry: true},
		{name: "second refusal stops", transport: "remote", wantRetry: true, localRejected: true},
		{name: "unknown transmitted input", transport: "unknown"},
		{name: "passthrough only", mode: "passthrough", transport: "remote"},
		{name: "already local", mode: "local", transport: "local", priorReferenceRetry: true},
		{name: "reference budget spent", transport: "remote", priorReferenceRetry: true},
		{name: "total budget spent", transport: "remote", totalBudgetSpent: true},
		{name: "no reference inputs", transport: "remote", noReferences: true},
		{name: "output already received", transport: "remote", outputReceived: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			if tc.wantRetry && !tc.localRejected {
				outputEntities := []any{&model.AsyncImageStagingObject{}, &model.ImageUploadIntent{}, &model.ImageStorageObject{}, &model.AsyncImageResult{}, &model.AsyncImageUsageProjection{}}
				require.NoError(t, db.AutoMigrate(outputEntities...))
				t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(outputEntities...)) })
			}
			mode := tc.mode
			if mode == "" {
				mode = "passthrough_fallback_local"
			}
			var original model.Channel
			require.NoError(t, db.First(&original, task.ChannelId).Error)
			original.SetSetting(dto.ChannelSettings{ImageReferenceTransportMode: mode})
			require.NoError(t, db.Model(&original).Update("setting", original.Setting).Error)
			request.Kind = "image_to_image"
			request.Parts = []AsyncImageInputPart{{Type: "image_url", URL: "https://original.example/reference.png"}}
			if tc.noReferences {
				request.Kind, request.Parts = "text_to_image", nil
			}
			payload, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = EncryptImagePayload(payload, "task:"+task.TaskId)
			require.NoError(t, err)
			if tc.priorReferenceRetry {
				task.ReferenceRetryCount = 1
			}
			if tc.totalBudgetSpent {
				task.RetryCount = cfg.TotalRetries
			}
			require.NoError(t, db.Model(&task).Updates(map[string]any{"request_cipher": task.RequestCipher, "reference_retry_count": task.ReferenceRetryCount, "retry_count": task.RetryCount}).Error)
			if tc.outputReceived {
				require.NoError(t, db.Create(&model.AsyncImageEvent{TaskId: task.TaskId, EventKey: "existing-output", EventType: "output_received", CreatedAt: time.Now().Unix()}).Error)
			}
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			calls := 0
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, config ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				assert.Equal(t, original.Id, channel.Id)
				assert.Equal(t, request.Parts, outbound.Parts, "recovery must retain original inputs, not the diagnostic URL")
				assert.Equal(t, request.Billing, outbound.Billing)
				require.NotNil(t, outbound.ReferenceTransportUsed)
				*outbound.ReferenceTransportUsed = tc.transport
				if calls == 2 {
					assert.Equal(t, "local", ImageChannelReferenceTransport(*channel, outbound.Platform, current.ReferenceRetryCount, config))
					*outbound.ReferenceTransportUsed = "local"
				}
				require.NoError(t, beforeInvoke())
				if calls == 1 || tc.localRejected {
					failure := ClassifyTabtabImageHTTPFailure(ctx, &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"code":"VALIDATION_FAILED","message":"reference media could not be downloaded","details":{"field":"images","index":0,"url":"https://diagnostic.example/failed.png"}}`))}, "")
					return nil, model.AsyncImageBill{}, failure
				}
				return &AsyncImageOutput{Images: []ImageBytes{asyncImageBytesFixture(t)}}, model.AsyncImageBill{TaskId: current.TaskId, UserId: current.UserId, TokenId: current.TokenId, ChannelId: channel.Id, FundingSource: "wallet", Quota: 80, Fingerprint: "tabtab-reference-final", BillingRequestId: "async-image:" + current.TaskId, LogPayload: "{}"}, nil
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, 1, calls)
			if !tc.wantRetry {
				assert.Equal(t, model.ImageTaskFailed, task.Status)
				assert.Zero(t, task.NextAttemptAt)
				return
			}
			require.Equal(t, model.ImageTaskQueued, task.Status)
			assert.Equal(t, 1, task.ReferenceRetryCount)
			assert.Equal(t, 1, task.RetryCount)
			var history []ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &history))
			require.Len(t, history, 1)
			assert.True(t, history[0].SubmissionRejected)
			assert.True(t, history[0].RetrySameChannel)
			assert.True(t, history[0].ReferenceFailure)
			assert.Equal(t, original.Id, ImageAccountAttemptRouting(history, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches).PinChannel)
			require.NoError(t, db.Model(&alternate).Update("priority", 1000).Error)
			require.NoError(t, common.RDB.Del(t.Context(), ImageAccountCooldownKey(history[0].KeyFingerprint)).Err())
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "tabtab-local-worker", cfg.WorkerLease)
			require.NoError(t, err)
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, 2, calls)
			assert.Equal(t, 1, task.ReferenceRetryCount)
			if tc.localRejected {
				assert.Equal(t, model.ImageTaskFailed, task.Status)
				assert.Zero(t, task.NextAttemptAt)
			} else {
				assert.Equal(t, model.ImageTaskUpstreamSucceeded, task.Status)
			}
			var bill model.AsyncImageBill
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, 100, bill.ReservedQuota, "local recovery must reuse the original reservation")
		})
	}
}

func TestAsyncImageTimeoutRuntimeConfigCompatibility(t *testing.T) {
	db, _, _, cfg, _ := asyncImageWorkerFixture(t)
	encoded, err := common.Marshal(cfg)
	require.NoError(t, err)
	var legacy map[string]any
	require.NoError(t, common.Unmarshal(encoded, &legacy))
	delete(legacy, "upstream_timeout_max_retries")
	delete(legacy, "upstream_timeout_retry_base_seconds")
	delete(legacy, "upstream_timeout_retry_max_seconds")
	delete(legacy, "mixed_timeout_retry_enabled")
	encoded, err = common.Marshal(legacy)
	require.NoError(t, err)
	require.NoError(t, db.Model(&model.Option{}).Where(map[string]any{"key": "image_runtime_config"}).Update("value", string(encoded)).Error)
	loaded, err := GetImageRuntimeConfig(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, loaded.TimeoutRetries)
	assert.Equal(t, 5, loaded.TimeoutRetryBase)
	assert.Equal(t, 10, loaded.TimeoutRetryMax)
	assert.False(t, loaded.MixedTimeoutRetryEnabled, "legacy mixed pools must retain their acceptance barrier")
	assert.Equal(t, cfg, loaded, "legacy configurations inherit only the newly added defaults")
	enabled := loaded
	enabled.MixedTimeoutRetryEnabled = true
	require.NoError(t, SaveImageRuntimeConfig(t.Context(), enabled))
	loaded, err = GetImageRuntimeConfig(t.Context())
	require.NoError(t, err)
	assert.True(t, loaded.MixedTimeoutRetryEnabled)

	disabled := loaded
	disabled.MixedTimeoutRetryEnabled = false
	disabled.TimeoutRetries = 0
	require.NoError(t, SaveImageRuntimeConfig(t.Context(), disabled))
	disabled.Revision++
	loaded, err = GetImageRuntimeConfig(t.Context())
	require.NoError(t, err)
	assert.Equal(t, disabled, loaded, "an explicit zero must disable timeout account switching")
	for _, tc := range []struct {
		name                   string
		retries, base, maximum int
	}{
		{name: "negative retries", retries: -1, base: 5, maximum: 10},
		{name: "excessive retries", retries: 1001, base: 5, maximum: 10},
		{name: "zero retry delay", base: 0, maximum: 10},
		{name: "maximum below base", base: 5, maximum: 4},
		{name: "excessive maximum delay", base: 5, maximum: 86401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := disabled
			invalid.TimeoutRetries, invalid.TimeoutRetryBase, invalid.TimeoutRetryMax = tc.retries, tc.base, tc.maximum
			require.Error(t, SaveImageRuntimeConfig(t.Context(), invalid))
			preserved, err := GetImageRuntimeConfig(t.Context())
			require.NoError(t, err)
			assert.Equal(t, disabled, preserved, "a rejected setting must preserve the last working configuration")
		})
	}
}

func TestMixedImageAdmissionAndPoolIsolation(t *testing.T) {
	for _, mode := range []string{"resolution", "model", "model_resolution"} {
		t.Run(mode, func(t *testing.T) {
			db, task, request, _, alternate := asyncImageWorkerFixture(t)
			require.NoError(t, db.Model(&alternate).Update("type", constant.ChannelTypeNewAPI).Error)
			_, parseErr := ParseAsyncImageRequest([]byte(`{"model":"image-model","prompt":"test","mixed_routing":{"group":"forged"}}`), "application/json", "/v1/images/generations_async", DefaultImageRuntimeConfig())
			require.ErrorContains(t, parseErr, "reserved for server")
			var token model.Token
			var original model.ImageGroupPolicy
			require.NoError(t, db.First(&token, task.TokenId).Error)
			require.NoError(t, db.Where("policy_key = ?", ImageIdentityHash(task.Group, "openai")).Take(&original).Error)
			policy := model.ImageGroupPolicy{PolicyKey: ImageIdentityHash(task.Group, "mixed"), Group: task.Group, Platform: "mixed", PoolMode: mode, Enabled: true, AsyncEnabled: true, Models: original.Models}
			require.NoError(t, db.Create(&policy).Error)
			require.NoError(t, db.Create(&model.TokenImagePlatformMapping{TokenId: token.Id, Platform: "newapi", Group: "provider-specific-group"}).Error)
			independent, _, err := ResolveImagePolicy(t.Context(), token, "mixed")
			require.NoError(t, err)
			assert.Equal(t, task.Group, independent.Group, "mixed routing does not inherit another provider's Token group")
			request.Provider, request.PolicyPlatform, request.Resolution = "", "", "1K"
			legacyPolicy, _, err := ResolveAsyncImagePolicy(t.Context(), token, request)
			require.NoError(t, err)
			assert.Equal(t, "openai", legacyPolicy.Platform, "historical envelopes do not opt into new mixed policies")
			require.NoError(t, PrepareMixedImageAdmission(t.Context(), token, &request))
			assert.Nil(t, request.MixedRouting, "an unbound model/resolution keeps the old route")
			bindingKey := ImagePoolBindingKey(policy, request.Model, request.Resolution)
			binding := model.ImageChannelPool{BindingKey: bindingKey, Group: task.Group, Platform: "mixed", Mode: mode, Model: request.Model, Resolution: request.Resolution, ChannelId: alternate.Id, Priority: 7}
			require.NoError(t, db.Create(&binding).Error)
			explicit := request
			explicit.Provider = "openai"
			require.NoError(t, PrepareMixedImageAdmission(t.Context(), token, &explicit))
			assert.Nil(t, explicit.MixedRouting, "an explicit provider always retains its platform")
			require.NoError(t, PrepareMixedImageAdmission(t.Context(), token, &request))
			require.NotNil(t, request.MixedRouting)
			assert.Equal(t, bindingKey, request.MixedRouting.BindingKey)
			resolved, _, err := ResolveAsyncImagePolicy(t.Context(), token, request)
			require.NoError(t, err)
			assert.Equal(t, "mixed", resolved.Platform)
			require.NoError(t, db.Model(&policy).Update("async_enabled", false).Error)
			disabled, _, err := ResolveAsyncImagePolicy(t.Context(), token, request)
			require.NoError(t, err)
			assert.False(t, disabled.AsyncEnabled)
			assert.Equal(t, "mixed", disabled.Platform, "disabling a mixed policy cannot move accepted tasks into an old pool")
			require.NoError(t, db.Model(&policy).Update("async_enabled", true).Error)
			candidates, err := ImageCandidateChannels(t.Context(), resolved, request.Model, request.Resolution)
			require.NoError(t, err)
			require.Len(t, candidates, 1)
			assert.Equal(t, alternate.Id, candidates[0].Id)
			assert.Equal(t, 7, candidates[0].GetWeight())
			assert.Zero(t, candidates[0].GetPriority(), "pool weights remove global channel priority")
			require.NoError(t, db.Model(&binding).Update("channel_id", 0).Error)
			candidates, err = ImageCandidateChannels(t.Context(), resolved, request.Model, request.Resolution)
			require.NoError(t, err)
			assert.Empty(t, candidates, "an explicit empty mixed binding stays closed")
			fresh := request
			fresh.MixedRouting, fresh.PolicyPlatform = nil, ""
			require.NoError(t, PrepareMixedImageAdmission(t.Context(), token, &fresh))
			require.NotNil(t, fresh.MixedRouting, "empty binding identity must not authorize legacy fallback")
			require.NoError(t, db.Delete(&binding).Error)
			candidates, err = ImageCandidateChannels(t.Context(), resolved, request.Model, request.Resolution)
			require.NoError(t, err)
			assert.Empty(t, candidates, "a removed mixed binding cannot broaden an accepted task")
			require.NoError(t, db.Model(&policy).Update("pool_mode", "changed").Error)
			_, _, err = ResolveAsyncImagePolicy(t.Context(), token, request)
			require.ErrorContains(t, err, "identity changed")
		})
	}
}

func TestAsyncImageUpscaleModelPoolRouting(t *testing.T) {
	db, task, _, _, channel := asyncImageWorkerFixture(t)
	const name = "upscale-lanczos"
	ImageChannelCapabilityFunc = func(model.Channel, string) dto.ImageCapability {
		return dto.ImageCapability{Provider: "openai", Protocol: "openai_images", Upscale: true}
	}
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: task.Group, Model: name, ChannelId: task.ChannelId, Enabled: true},
		{Group: task.Group, Model: name, ChannelId: channel.Id, Enabled: true},
	}).Error)
	var token model.Token
	require.NoError(t, db.First(&token, task.TokenId).Error)
	const catalog = `[{"id":"upscale-lanczos","max_output_images":1,"max_reference_images":1}]`
	for _, platform := range []string{"openai", "mixed"} {
		t.Run(platform, func(t *testing.T) {
			policy := model.ImageGroupPolicy{PolicyKey: ImageIdentityHash(task.Group, platform), Group: task.Group, Platform: platform, PoolMode: "resolution", Enabled: true, AsyncEnabled: true, Models: catalog}
			if platform == "mixed" {
				require.NoError(t, db.Create(&policy).Error)
			} else {
				require.NoError(t, db.Model(&policy).Where("policy_key = ?", policy.PolicyKey).Update("models", catalog).Error)
			}
			modelBindingPolicy := policy
			modelBindingPolicy.PoolMode = "model"
			binding := model.ImageChannelPool{BindingKey: ImagePoolBindingKey(modelBindingPolicy, name, ""), Group: task.Group, Platform: platform, Mode: "model", Model: name, ChannelId: channel.Id, Priority: 7}
			require.NoError(t, db.Create(&binding).Error)
			request := AsyncImageRequest{Platform: "openai", Dialect: "async", SourcePath: AsyncImageUpscalePath, Kind: AsyncImageKindUpscale, Model: name, Size: "2×", Count: 1, UpscaleScaleTenths: 20}
			if platform == "mixed" {
				require.NoError(t, PrepareMixedImageAdmission(t.Context(), token, &request))
				require.NotNil(t, request.MixedRouting)
				assert.Equal(t, binding.BindingKey, request.MixedRouting.BindingKey)
			}
			resolved, _, err := ResolveAsyncImagePolicy(t.Context(), token, request)
			require.NoError(t, err)
			require.Equal(t, platform, resolved.Platform)
			selected, _, err := PickImageChannel(t.Context(), resolved, request, ImageAccountRouting{})
			require.NoError(t, err)
			assert.Equal(t, channel.Id, selected.Id)
		})
	}
}

func TestMixedImageProviderCapabilitiesAndDuplicateAccounts(t *testing.T) {
	db, task, request, _, alternate := asyncImageWorkerFixture(t)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Update("type", constant.ChannelTypeVolcEngine).Error)
	require.NoError(t, db.Model(&alternate).Update("type", constant.ChannelTypeNewAPI).Error)
	previousValidation := ValidateMixedImageChannelRequestFunc
	t.Cleanup(func() { ValidateMixedImageChannelRequestFunc = previousValidation })
	ImageChannelCapabilityFunc = func(channel model.Channel, _ string) dto.ImageCapability {
		capability := dto.ImageCapability{Protocol: "openai_images", Generate: true, Edit: true}
		switch channel.Type {
		case constant.ChannelTypeVolcEngine:
			capability.Provider = "volcengine"
		case constant.ChannelTypeNewAPI:
			capability.Provider = "newapi"
		case constant.ChannelTypeOpenAI:
			capability.Provider = "openai"
		case constant.ChannelTypeAzure:
			capability.Provider = "azure"
		case constant.ChannelTypeAli:
			capability.Provider = "ali"
		case constant.ChannelTypeGemini:
			capability.Provider, capability.Protocol = "gemini", "gemini_native"
		case constant.ChannelTypeTaskPlugin:
			capability.Provider, capability.Protocol = "task-plugin", "openai_video"
		case constant.ChannelTypeAnthropic:
			capability.Provider, capability.Generate = "anthropic", false
		case 28:
			capability.Provider = "fallback-openai"
		default:
			return dto.ImageCapability{}
		}
		return capability
	}
	request.Provider, request.PolicyPlatform, request.Resolution = "", "mixed", "1K"
	catalog, err := common.Marshal([]ImageModelCapability{{Id: request.Model, MaxOutputImages: 2, MaxReferenceImages: 1}})
	require.NoError(t, err)
	policy := model.ImageGroupPolicy{PolicyKey: ImageIdentityHash(task.Group, "mixed"), Group: task.Group, Platform: "mixed", PoolMode: "model_resolution", Enabled: true, AsyncEnabled: true, Models: string(catalog)}
	require.NoError(t, db.Create(&policy).Error)
	key := ImagePoolBindingKey(policy, request.Model, request.Resolution)
	request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: key, PoolMode: policy.PoolMode}
	openAI := model.Channel{Key: "other-openai-protocol-key", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Group: task.Group, Models: request.Model, ModelMapping: common.GetPointer(`{"image-model":"openai-upstream-model"}`)}
	ali := model.Channel{Key: "ali-image-key", Type: constant.ChannelTypeAli, Status: common.ChannelStatusEnabled, Group: task.Group, Models: request.Model}
	require.NoError(t, db.Create(&openAI).Error)
	require.NoError(t, db.Create(&ali).Error)
	require.NoError(t, db.Create(&[]model.Ability{{Group: task.Group, Model: request.Model, ChannelId: openAI.Id, Enabled: true}, {Group: task.Group, Model: request.Model, ChannelId: ali.Id, Enabled: true}}).Error)
	require.NoError(t, db.Create(&[]model.ImageChannelPool{{BindingKey: key, ChannelId: task.ChannelId, Priority: 100}, {BindingKey: key, ChannelId: alternate.Id, Priority: 1}, {BindingKey: key, ChannelId: openAI.Id, Priority: 13}, {BindingKey: key, ChannelId: ali.Id, Priority: 1}}).Error)
	assert.True(t, ImageChannelSupportsPlatform(openAI, request.Model, "openai"), "ordinary OpenAI protocol routing remains available")
	assert.True(t, ImageChannelSupportsPlatform(openAI, request.Model, "mixed"), "mixed routing uses adaptor capability rather than channel type")
	assert.True(t, MixedImageChannelRequestSupported(openAI, request))
	assert.True(t, ImageChannelSupportsPlatform(model.Channel{Type: constant.ChannelTypeAzure}, request.Model, "mixed"), "registered OpenAI-compatible legacy transports remain eligible")
	assert.True(t, ImageChannelSupportsPlatform(model.Channel{Type: 28}, request.Model, "openai"), "mixed admission does not change legacy unknown-type fallback")
	excludedIDs := make([]int, 0)
	for _, channelType := range []int{constant.ChannelTypeTaskPlugin, constant.ChannelTypeUnknown, constant.ChannelTypeAnthropic, 28} {
		channel := model.Channel{Key: "non-image-protocol-key", Type: channelType, Status: common.ChannelStatusEnabled, Group: task.Group, Models: request.Model}
		require.NoError(t, db.Create(&channel).Error)
		require.NoError(t, db.Create(&model.Ability{Group: task.Group, Model: request.Model, ChannelId: channel.Id, Enabled: true}).Error)
		require.NoError(t, db.Create(&model.ImageChannelPool{BindingKey: key, ChannelId: channel.Id, Priority: 1000000}).Error)
		assert.False(t, ImageChannelSupportsPlatform(channel, request.Model, "mixed"), "same model cannot admit a non-image adaptor or incompatible protocol")
		assert.False(t, MixedImageChannelRequestSupported(channel, request))
		excludedIDs = append(excludedIDs, channel.Id)
	}
	options, err := GetImagePoolSelectionOptions(t.Context(), task.Group, "mixed")
	require.NoError(t, err)
	require.Len(t, options.Channels, 4)
	for _, option := range options.Channels {
		assert.NotContains(t, excludedIDs, option.Id)
	}
	candidates, err := ImageCandidateChannels(t.Context(), policy, request.Model, request.Resolution)
	require.NoError(t, err)
	require.Len(t, candidates, 4)
	for _, candidate := range candidates {
		assert.NotContains(t, excludedIDs, candidate.Id)
		if candidate.Id == openAI.Id {
			assert.Equal(t, 13, candidate.GetWeight(), "newly admitted providers retain pool weights")
			assert.Zero(t, candidate.GetPriority())
		}
	}
	preview, err := PreviewMediaRouting(t.Context(), MediaRoutingPreviewRequest{Group: task.Group, Platform: "mixed", MediaType: "image", Model: request.Model, Resolution: request.Resolution, Operation: request.Kind})
	require.NoError(t, err)
	require.Len(t, preview.Eligible, 4)
	for _, candidate := range preview.Eligible {
		assert.NotContains(t, excludedIDs, candidate.ChannelID)
		if candidate.ChannelID == openAI.Id {
			assert.Equal(t, "openai", candidate.Provider)
			assert.Equal(t, "openai-upstream-model", candidate.UpstreamModel)
			assert.Equal(t, 13, candidate.Weight)
		}
	}
	for _, candidate := range preview.Excluded {
		assert.Contains(t, excludedIDs, candidate.ChannelID)
		assert.Contains(t, candidate.Reasons, "platform_mismatch")
	}
	ValidateMixedImageChannelRequestFunc = func(channel model.Channel, request AsyncImageRequest) error {
		if channel.Id != alternate.Id && request.Count > 1 {
			return errors.New("provider model supports one output")
		}
		return nil
	}
	request.Count = 2
	selected, _, err := PickImageChannel(t.Context(), policy, request, ImageAccountRouting{})
	require.NoError(t, err)
	assert.Equal(t, alternate.Id, selected.Id, "incompatible output counts are excluded before weighting")
	maxReferences := 0
	var first model.Channel
	require.NoError(t, db.First(&first, task.ChannelId).Error)
	first.SetSetting(dto.ChannelSettings{ImageMaxReferenceImages: &maxReferences})
	require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{first.Id, openAI.Id, ali.Id}).Update("setting", first.Setting).Error)
	request.Count, request.Kind = 1, "image_to_image"
	request.Parts = []AsyncImageInputPart{{Type: "image_url", URL: "https://reference.example/image.png"}}
	selected, _, err = PickImageChannel(t.Context(), policy, request, ImageAccountRouting{})
	require.NoError(t, err)
	assert.Equal(t, alternate.Id, selected.Id, "configured reference zero is a strict mixed-pool limit")
	base := "https://supplier.example/v1"
	require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{first.Id, alternate.Id}).Update("base_url", base).Error)
	require.NoError(t, ValidateMixedImagePoolMembers(t.Context(), []int{first.Id, alternate.Id}))
	require.NoError(t, db.Model(&alternate).Updates(map[string]any{"key": first.Key, "base_url": "https://SUPPLIER.example:443/api"}).Error)
	err = ValidateMixedImagePoolMembers(t.Context(), []int{first.Id, alternate.Id})
	require.ErrorContains(t, err, "duplicate upstream origin and credential")
	assert.NotContains(t, err.Error(), first.Key)
}

func TestMixedImageFailurePreservesAcceptanceBoundary(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failure        AsyncImageFailure
		acceptedID     string
		wantStatus     string
		enabled        bool
		retryOnTimeout bool
		resultEvent    string
		outputCount    int
		completed      bool
		billStatus     string
	}{
		{name: "unknown transport timeout", failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "enabled mixed timeout switches account", enabled: true, retryOnTimeout: true, failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}, wantStatus: model.ImageTaskQueued},
		{name: "unconfirmed reservation prevents mixed timeout replay", enabled: true, retryOnTimeout: true, billStatus: "fixed", failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "enabling does not authorize an older attempt", enabled: true, failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "selected attempt retains its timeout policy", retryOnTimeout: true, failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}, wantStatus: model.ImageTaskQueued},
		{name: "enabled policy does not retry disconnects", enabled: true, retryOnTimeout: true, failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_disconnected", ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "enabled policy does not retry cancellations", enabled: true, retryOnTimeout: true, failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_canceled", ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "enabled policy retains unconfirmed server errors", enabled: true, retryOnTimeout: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 503}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "received output event prevents timeout replay", enabled: true, retryOnTimeout: true, resultEvent: "output_received", failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "received image count prevents timeout replay", enabled: true, retryOnTimeout: true, outputCount: 1, failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "saved completion retries only postprocessing", enabled: true, retryOnTimeout: true, completed: true, failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}, wantStatus: model.ImageTaskInvoking},
		{name: "enabled policy leaves accepted job polling fixed", enabled: true, retryOnTimeout: true, failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_transport_timeout"}, acceptedID: "accepted-provider-job", wantStatus: model.ImageTaskInvoking},
		{name: "unconfirmed server error", failure: AsyncImageFailure{Code: 606, HTTPStatus: 503}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "unconfirmed gateway error", failure: AsyncImageFailure{Code: 606, HTTPStatus: 502, ProviderCode: "upstream_request_failed", RetryableHTTPResponse: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "complete synchronous gateway failure can retry", failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_failed", HTTPStatus: 502, ProviderCode: "upstream_request_failed", SynchronousRetryableResponse: true}, wantStatus: model.ImageTaskQueued},
		{name: "unconfirmed quota response stays unknown", failure: AsyncImageFailure{Code: 606, HTTPStatus: 503, ProviderCode: "upstream_quota_unavailable", RetryableHTTPResponse: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "complete synchronous quota rejection can retry", failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_failed", HTTPStatus: 503, ProviderCode: "upstream_quota_unavailable", SynchronousRetryableResponse: true}, wantStatus: model.ImageTaskQueued},
		{name: "cancelled quota response stays unknown", failure: AsyncImageFailure{Code: 606, HTTPStatus: 503, ProviderCode: "upstream_quota_unavailable", SynchronousRetryableResponse: true, ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "cancelled synchronous response stays unknown", failure: AsyncImageFailure{Code: 606, HTTPStatus: 502, ProviderCode: "upstream_request_failed", SynchronousRetryableResponse: true, ExecutionUnknown: true}, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "crash recovery never resubmits", wantStatus: model.ImageTaskExecutionUnknown},
		{name: "enabled policy never replays interrupted dispatch", enabled: true, retryOnTimeout: true, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "explicit rate rejection can retry", failure: AsyncImageFailure{Code: 605, HTTPStatus: 429}, wantStatus: model.ImageTaskQueued},
		{name: "accepted job polling stays fixed", failure: AsyncImageFailure{Code: 606}, acceptedID: "accepted-provider-job", wantStatus: model.ImageTaskInvoking},
		{name: "accepted job cannot become a synchronous retry", failure: AsyncImageFailure{Code: 606, HTTPStatus: 502, SynchronousRetryableResponse: true}, acceptedID: "accepted-provider-job", wantStatus: model.ImageTaskInvoking},
		{name: "confirmed terminal transient failure can retry", failure: AsyncImageFailure{Code: 606, UpstreamTerminal: true}, acceptedID: "accepted-provider-job", wantStatus: model.ImageTaskQueued},
		{name: "empty submission rejection can switch account", failure: AsyncImageFailure{Code: 603, InternalCode: "upstream_image_submission_rejected", HTTPStatus: http.StatusBadRequest}, wantStatus: model.ImageTaskQueued},
		{name: "empty poll rejection cannot replace an accepted job", failure: AsyncImageFailure{Code: 603, InternalCode: "upstream_image_submission_rejected", HTTPStatus: http.StatusBadRequest}, acceptedID: "accepted-provider-job", wantStatus: model.ImageTaskExecutionUnknown},
		{name: "unclassified terminal failure cannot retry", failure: AsyncImageFailure{Code: 610, UpstreamTerminal: true}, acceptedID: "accepted-provider-job", wantStatus: model.ImageTaskFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, _ := asyncImageWorkerFixture(t)
			cfg.MixedTimeoutRetryEnabled = tc.enabled
			request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: "frozen-mixed-binding", PoolMode: "resolution"}
			if tc.completed {
				request.Completion = &AsyncImageCompletion{}
			}
			encoded, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = EncryptImagePayload(encoded, "task:"+task.TaskId)
			require.NoError(t, err)
			task.DispatchedAt, task.UpstreamTaskId = time.Now().Unix(), tc.acceptedID
			task.ImageCount = tc.outputCount
			attempts, err := common.Marshal([]ImageChannelAttempt{{AuditVersion: 1, ChannelId: task.ChannelId, Dispatched: true, RetryOnTimeout: tc.retryOnTimeout, StartedAt: task.DispatchedAt}})
			require.NoError(t, err)
			task.Attempts = string(attempts)
			require.NoError(t, db.Model(&task).Updates(map[string]any{"request_cipher": task.RequestCipher, "dispatched_at": task.DispatchedAt, "upstream_task_id": task.UpstreamTaskId, "attempts": task.Attempts, "image_count": task.ImageCount}).Error)
			if tc.resultEvent != "" {
				require.NoError(t, db.Create(&model.AsyncImageEvent{TaskId: task.TaskId, EventKey: "received-output", EventType: tc.resultEvent}).Error)
			}
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", task.UserId).Update("quota", 900).Error)
			require.NoError(t, db.Model(&model.Token{}).Where("id = ?", task.TokenId).Updates(map[string]any{"remain_quota": 900, "used_quota": 100}).Error)
			billStatus := tc.billStatus
			if billStatus == "" {
				billStatus = "reserved"
			}
			bill := model.AsyncImageBill{TaskId: task.TaskId, UserId: task.UserId, TokenId: task.TokenId, ReservedAt: time.Now().Unix(), ReservedQuota: 100, ReservedTokenQuota: 100, FundingSource: "wallet", Status: billStatus}
			require.NoError(t, db.Create(&bill).Error)
			if tc.name == "crash recovery never resubmits" || tc.name == "enabled policy never replays interrupted dispatch" {
				ExecuteAsyncImageFunc = func(context.Context, model.AsyncImageTask, AsyncImageRequest, *model.Channel, ImageRuntimeConfig, func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
					t.Fatal("an interrupted mixed dispatch must not submit again")
					return nil, model.AsyncImageBill{}, errors.New("unexpected submission")
				}
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			} else {
				require.NoError(t, failAsyncImageInvocation(t.Context(), task, &tc.failure, cfg))
			}
			var saved model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, tc.wantStatus, saved.Status)
			if tc.wantStatus == model.ImageTaskFailed {
				assert.Equal(t, "refunded", bill.Status)
			} else {
				assert.Equal(t, billStatus, bill.Status)
			}
			if tc.wantStatus == model.ImageTaskExecutionUnknown {
				assert.Zero(t, saved.NextAttemptAt)
				assert.Zero(t, saved.RetryCount)
				assert.Equal(t, task.RequestCipher, saved.RequestCipher)
				_, err := model.ClaimAsyncImageTask(t.Context(), saved.TaskId, "cannot-resubmit", cfg.WorkerLease)
				assert.ErrorIs(t, err, model.ErrImageConflict)
			}
		})
	}
}

func TestAsyncImageReferenceDownloadFailureSelectsTransportForChannelRetry(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		mixed                   bool
		channelMode             string
		sameChannel             bool
		otherKey                bool
		earlierAlternateTimeout bool
		failureMessage          string
		gemini                  bool
		localTimeoutRetry       bool
		alternateAvailable      bool
		terminalLocalRetry      bool
	}{
		{name: "confirmed vendor reference failure retries original channel locally", terminalLocalRetry: true, sameChannel: true, alternateAvailable: true, channelMode: "passthrough_fallback_local"},
		{name: "confirmed vendor reference failure selects another original channel key", terminalLocalRetry: true, sameChannel: true, alternateAvailable: true, otherKey: true, channelMode: "passthrough_fallback_local"},
		{name: "confirmed vendor reference failure in mixed pool retries locally", terminalLocalRetry: true, mixed: true, sameChannel: true, alternateAvailable: true, channelMode: "passthrough_fallback_local"},
		{name: "confirmed vendor reference failure respects passthrough mode", terminalLocalRetry: true, channelMode: "passthrough"},
		{name: "channel timeout preference keeps the original channel with healthy alternatives", sameChannel: true, alternateAvailable: true, localTimeoutRetry: true},
		{name: "channel timeout preference selects another original channel account", sameChannel: true, alternateAvailable: true, otherKey: true, localTimeoutRetry: true},
		{name: "channel timeout preference does not affect unreachable references", localTimeoutRetry: true, failureMessage: "参考素材链接无法访问（域名/端口不可达）"},
		{name: "single pool switches channel with original URL", channelMode: "passthrough"},
		{name: "mixed pool switches channel with original URL", mixed: true, channelMode: "passthrough"},
		{name: "new channel does not inherit global local fallback"},
		{name: "new channel uses original URL instead of local override", mixed: true, channelMode: "local"},
		{name: "same channel uses local fallback", sameChannel: true, channelMode: "passthrough"},
		{name: "mixed pool same channel uses local fallback", mixed: true, sameChannel: true},
		{name: "same channel other key uses local fallback", sameChannel: true, otherKey: true},
		{name: "returning to an earlier failed channel uses original URL", mixed: true, earlierAlternateTimeout: true},
		{name: "unreachable reference switches channel with original URL", mixed: true, failureMessage: "参考素材链接无法访问（域名/端口不可达）"},
		{name: "unreachable reference uses another key with local input", sameChannel: true, otherKey: true, failureMessage: "参考素材链接无法访问（域名/端口不可达）"},
		{name: "unreachable reference waits before retrying the same account locally", sameChannel: true, failureMessage: "参考素材链接无法访问（域名/端口不可达）"},
		{name: "provider download timeout switches channel with original URL", failureMessage: `Error while downloading https://***.com/***/***/*** Get "https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout`},
		{name: "provider download timeout retries another key with local input", sameChannel: true, otherKey: true, failureMessage: `Error while downloading https://***.com/***/***/*** Get "https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout`},
		{name: "Gemini wrapped download timeout switches channel with original URL", gemini: true},
		{name: "Gemini wrapped download timeout uses another key with local input", gemini: true, sameChannel: true, otherKey: true},
		{name: "Gemini wrapped download timeout waits before retrying the same account locally", gemini: true, sameChannel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			cfg.CircuitBreaker = false
			if tc.gemini {
				cfg.GeminiReferenceMode = "passthrough_fallback_local"
			}
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			request.Kind = "image_to_image"
			request.Parts = []AsyncImageInputPart{{Type: "image_url", URL: "https://reference.example/input.png"}}
			if tc.gemini {
				request.Platform, request.Provider, request.PolicyPlatform = "gemini", "gemini", "gemini"
				task.Platform, task.Provider, task.ExecutionProtocol = "gemini", "gemini", "gemini_native"
				ImageChannelCapabilityFunc = func(model.Channel, string) dto.ImageCapability {
					return dto.ImageCapability{Provider: "gemini", Protocol: "gemini_native", Generate: true, Edit: true}
				}
				require.NoError(t, db.Model(&model.ImageGroupPolicy{}).Where("policy_key = ?", ImageIdentityHash(task.Group, "openai")).Updates(map[string]any{"policy_key": ImageIdentityHash(task.Group, "gemini"), "platform": "gemini"}).Error)
				require.NoError(t, db.Model(&task).Updates(map[string]any{"platform": task.Platform, "provider": task.Provider, "execution_protocol": task.ExecutionProtocol}).Error)
				outputEntities := []any{&model.AsyncImageStagingObject{}, &model.ImageUploadIntent{}, &model.ImageStorageObject{}, &model.AsyncImageResult{}, &model.AsyncImageUsageProjection{}}
				require.NoError(t, db.AutoMigrate(outputEntities...))
				t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(outputEntities...)) })
			}
			target := alternate
			if tc.sameChannel {
				target = model.Channel{}
				require.NoError(t, db.First(&target, task.ChannelId).Error)
				if !tc.alternateAvailable {
					require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
				}
			}
			if tc.otherKey {
				target.Key += "\nnext-account"
				target.ChannelInfo.IsMultiKey = true
				require.NoError(t, db.Model(&target).Updates(map[string]any{"key": target.Key, "channel_info": target.ChannelInfo}).Error)
			}
			target.SetSetting(dto.ChannelSettings{ImageReferenceTransportMode: tc.channelMode})
			require.NoError(t, db.Model(&target).Update("setting", target.Setting).Error)
			if tc.localTimeoutRetry {
				var original model.Channel
				require.NoError(t, db.First(&original, task.ChannelId).Error)
				settings := make(map[string]any)
				if original.Setting != nil {
					require.NoError(t, common.UnmarshalJsonStr(*original.Setting, &settings))
				}
				settings["image_reference_timeout_retry_same_channel"] = true
				encoded, err := common.Marshal(settings)
				require.NoError(t, err)
				require.NoError(t, db.Model(&original).Update("setting", string(encoded)).Error)
			}
			if tc.mixed {
				var policy model.ImageGroupPolicy
				require.NoError(t, db.Where("policy_key = ?", ImageIdentityHash(task.Group, "openai")).Take(&policy).Error)
				policy.Id, policy.Platform, policy.PolicyKey = 0, "mixed", ImageIdentityHash(task.Group, "mixed")
				require.NoError(t, db.Create(&policy).Error)
				request.Provider, request.PolicyPlatform, request.Resolution = "", "mixed", "1K"
				key := ImagePoolBindingKey(policy, request.Model, request.Resolution)
				request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: key, PoolMode: policy.PoolMode}
				require.NoError(t, db.Create(&[]model.ImageChannelPool{{BindingKey: key, ChannelId: task.ChannelId, Priority: 100}, {BindingKey: key, ChannelId: alternate.Id, Priority: 1}}).Error)
			}
			encoded, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = EncryptImagePayload(encoded, "task:"+task.TaskId)
			require.NoError(t, err)
			task.DispatchedAt, task.UpstreamTaskId = time.Now().Unix(), "failed-reference-job"
			fingerprint := ImageIdentityHash("image-account", strconv.Itoa(task.ChannelId), "upstream-key-a")
			initialHistory := []ImageChannelAttempt{{ChannelId: task.ChannelId, KeyFingerprint: fingerprint, Dispatched: true, StartedAt: task.DispatchedAt, ReferenceMode: "passthrough", TransportUsed: "remote", RetryReferenceTimeoutLocally: tc.localTimeoutRetry}}
			if tc.terminalLocalRetry {
				initialHistory[0].ReferenceMode = tc.channelMode
			}
			if tc.gemini {
				task.DispatchedAt, task.UpstreamTaskId, initialHistory = 0, "", nil
			}
			if tc.earlierAlternateTimeout {
				initialHistory = append([]ImageChannelAttempt{{ChannelId: alternate.Id, KeyFingerprint: ImageIdentityHash("image-account", strconv.Itoa(alternate.Id), alternate.Key), Dispatched: true, FinishedAt: task.DispatchedAt - 1, ReferenceFailure: true, Code: 602, ErrorMessage: "reference material download timeout", TransportUsed: "remote"}}, initialHistory...)
				task.ReferenceRetryCount, task.RetryCount = 1, 1
			}
			encoded, err = common.Marshal(initialHistory)
			require.NoError(t, err)
			task.Attempts = string(encoded)
			require.NoError(t, db.Model(&task).Updates(map[string]any{"request_cipher": task.RequestCipher, "attempts": task.Attempts, "upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt, "reference_retry_count": task.ReferenceRetryCount, "retry_count": task.RetryCount}).Error)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			calls := 0
			rejectedKey := "upstream-key-a"
			completedAttempts := max(1, len(initialHistory))
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, config ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				if calls == 1 {
					if tc.gemini {
						rejectedKey = channel.Key
						fingerprint = ImageIdentityHash("image-account", strconv.Itoa(channel.Id), rejectedKey)
						require.Empty(t, current.UpstreamTaskId)
						require.NotNil(t, outbound.ReferenceTransportUsed)
						*outbound.ReferenceTransportUsed = "remote"
						require.NoError(t, beforeInvoke())
						failure := ClassifyGeminiAsyncImageHTTPFailure(ctx, &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":{"code":400,"type":"upstream_error","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`))})
						failure.ReferenceTransportFallback = ShouldFallbackGeminiReferenceTransport(failure)
						return nil, model.AsyncImageBill{}, failure
					}
					assert.Equal(t, "failed-reference-job", current.UpstreamTaskId)
					assert.ErrorIs(t, beforeInvoke(), model.ErrImageConflict)
					message := tc.failureMessage
					if message == "" {
						message = "参考素材下载超时（建连>4s 或读取>15s）"
					}
					failure := ClassifyAsyncImageFailure(errors.New(message), http.StatusOK)
					failure.Message = message
					failure.InternalCode, failure.UpstreamTerminal = "upstream_job_failed", true
					if tc.terminalLocalRetry {
						failure.Code, failure.RetrySameChannel = 602, true
						failure.Message = "无法下载参考图，请确认链接可直接访问，且未过期或要求登录"
					}
					return nil, model.AsyncImageBill{}, failure
				}
				assert.Equal(t, target.Id, channel.Id)
				if tc.otherKey {
					assert.NotEqual(t, rejectedKey, channel.Key)
				}
				wantMode := "passthrough"
				if tc.sameChannel {
					wantMode = "local"
				}
				assert.Equal(t, wantMode, ImageChannelReferenceTransport(*channel, outbound.Platform, current.ReferenceRetryCount, config))
				assert.Equal(t, request.Parts, outbound.Parts, "retry keeps the original reference URL")
				assert.Equal(t, request.Billing, outbound.Billing)
				assert.Equal(t, request.MixedRouting, outbound.MixedRouting)
				require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, 100, model.ImageFundingSelection{Source: "wallet"}))
				require.NoError(t, beforeInvoke())
				if tc.gemini {
					return &AsyncImageOutput{Images: []ImageBytes{asyncImageBytesFixture(t)}}, model.AsyncImageBill{TaskId: current.TaskId, UserId: current.UserId, TokenId: current.TokenId, ChannelId: channel.Id, FundingSource: "wallet", Quota: 80, Fingerprint: "reference-retry-success-bill", BillingRequestId: "async-image:" + current.TaskId, LogPayload: "{}"}, nil
				}
				require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Update("upstream_task_id", "replacement-job").Error)
				return nil, model.AsyncImageBill{}, &AsyncImagePending{}
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			require.Equal(t, model.ImageTaskQueued, task.Status)
			assert.Equal(t, completedAttempts, task.ReferenceRetryCount)
			assert.Empty(t, task.UpstreamTaskId)
			cooling, err := common.RDB.TTL(t.Context(), ImageAccountCooldownKey(fingerprint)).Result()
			require.NoError(t, err)
			assert.Positive(t, cooling)
			if tc.sameChannel && !tc.otherKey {
				require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "reference-cooling-worker", cfg.WorkerLease)
				require.NoError(t, err)
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				assert.Equal(t, 1, calls, "a cooling account must not submit another upstream request")
				assert.Equal(t, completedAttempts, task.ReferenceRetryCount, "cooldown waiting does not spend a reference retry")
				assert.Equal(t, model.ImageTaskQueued, task.Status)
				require.NoError(t, common.RDB.Del(t.Context(), ImageAccountCooldownKey(fingerprint)).Err())
			}
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "reference-retry-worker", cfg.WorkerLease)
			require.NoError(t, err)
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, 2, calls)
			if tc.gemini {
				assert.Empty(t, task.UpstreamTaskId)
				assert.Equal(t, model.ImageTaskUpstreamSucceeded, task.Status)
			} else {
				assert.Equal(t, "replacement-job", task.UpstreamTaskId)
			}
			var history []ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &history))
			require.Len(t, history, completedAttempts+1)
			if tc.gemini {
				assert.Empty(t, history[len(history)-2].UpstreamTaskID)
				assert.Equal(t, 602, history[len(history)-2].Code)
			} else {
				assert.Equal(t, "failed-reference-job", history[len(history)-2].UpstreamTaskID)
			}
			assert.Equal(t, tc.sameChannel, history[len(history)-1].ReferenceFallback)
			if tc.terminalLocalRetry && tc.sameChannel {
				last := &history[len(history)-1]
				last.FinishedAt, last.Code, last.ReferenceFailure, last.RetrySameChannel = time.Now().Unix(), 602, true, true
				routing := ImageAccountAttemptRouting(history, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches)
				assert.Zero(t, routing.PinChannel, "a failed local fallback must not pin another local retry")
				assert.Equal(t, target.Id, routing.AvoidChannel)
			}
			assert.Equal(t, tc.localTimeoutRetry && tc.sameChannel, history[len(history)-1].RetryReferenceTimeoutLocally)
			if tc.sameChannel {
				assert.Equal(t, "local", history[len(history)-1].ReferenceMode)
			} else {
				assert.Equal(t, "passthrough", history[len(history)-1].ReferenceMode)
			}
			var persistedChannel model.Channel
			require.NoError(t, db.First(&persistedChannel, target.Id).Error)
			assert.Equal(t, tc.channelMode, persistedChannel.GetSetting().ImageReferenceTransportMode, "retry must not change administrator settings")
			var bill model.AsyncImageBill
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			if tc.gemini {
				assert.Equal(t, "fixed", bill.Status, "successful native output prepares the final bill")
			} else {
				assert.Equal(t, "reserved", bill.Status)
			}
			assert.Equal(t, 100, bill.ReservedQuota, "account switching reuses the original hold")
		})
	}
}

func TestAsyncImageSynchronousGatewayRetriesUseExistingHold(t *testing.T) {
	const gatewayError = `{"success":false,"status":"error","data":null,"error":{"type":"upstream_request_failed","message":"The upstream image service could not complete the image request. Please retry shortly.","metadata":{"trace_id":"provider-trace"}}}`
	const quotaError = `{"success":false,"code":503,"status":"service_unavailable","data":null,"error":{"code":"upstream_quota_unavailable","type":"new_api_error","message":"The selected upstream image service has no available quota. Please retry shortly."}}`
	const creationError = `{"error":{"type":"new_api_error","message":"上游创建任务失败，状态码:502"}}`
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		onlyAccount bool
		capacity    bool
		gemini      bool
		success     bool
		blocked     string
		cancel      bool
	}{
		{name: "gateway failure switches channel", status: 502, body: gatewayError},
		{name: "service timeout response switches channel and settles once", status: 502, body: `{"error":{"code":"bad_response_body","type":"new_api_error","message":"service timeout, please try again later."}}`, success: true},
		{name: "service timeout response waits for only account", status: 502, body: `{"error":{"code":"bad_response_body","message":"service timeout, please try again later."}}`, onlyAccount: true},
		{name: "service error refusal switches channel and settles once", status: 400, body: `{"error":{"code":"invalid_request","type":"new_api_error","message":"service error, please try again later."}}`, success: true},
		{name: "gateway failure waits for only account", status: 502, body: gatewayError, onlyAccount: true},
		{name: "quota rejection switches channel", status: 503, body: quotaError},
		{name: "quota rejection waits for only account", status: 503, body: quotaError, onlyAccount: true},
		{name: "task creation rejection switches channel", status: 500, body: creationError},
		{name: "task creation rejection waits for only account", status: 500, body: creationError, onlyAccount: true},
		{name: "translated quota rejection switches channel", status: 503, body: `{"error":{"code":"upstream_quota_unavailable","type":"new_api_error","message":"上游可用额度不足，请稍后重试"},"retry_after_seconds":10,"region":"region-a"}`},
		{name: "quota category variant uses existing hold", status: 503, body: `{"error":{"code":"quota_exhausted","type":"insufficient_quota","message":"The upstream quota has been exhausted."},"data":{"retry_after_seconds":10}}`},
		{name: "credit diagnostic waits for only account", status: 503, body: `{"error":{"type":"server_error","message":"Insufficient upstream credits. Please retry later."},"support_url":"https://provider.example/help"}`, onlyAccount: true},
		{name: "capacity refusal switches channel and settles once", status: 400, body: `{"error":{"code":400,"message":"上游并发已满，请稍后重试"}}`, capacity: true, success: true},
		{name: "Gemini slots refusal switches channel and settles once", status: 400, body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"排队等待可用账户槽位超时，当前并发已满"}}`, capacity: true, gemini: true, success: true},
		{name: "processing refusal switches channel and settles once", status: 400, body: `{"error":{"message":"请求处理失败，请提供请求 ID 联系支持"}}`, success: true},
		{name: "capacity refusal waits for only account", status: 400, body: `{"error":{"message":"Account slots unavailable"}}`, capacity: true, onlyAccount: true},
		{name: "processing refusal waits for only account", status: 400, body: `{"error":{"message":"Request processing failed"}}`, onlyAccount: true},
		{name: "capacity receipt cannot bypass validation", status: 400, body: `{"error":{"message":"Upstream capacity is full","metadata":{"accepted":true,"task_id":"accepted-job"}}}`, blocked: model.ImageTaskFailed},
		{name: "unclassified capacity receipt cannot use old fallback", status: 400, body: `{"error":{"message":"Capacity check failed"},"metadata":{"accepted":true}}`, blocked: model.ImageTaskFailed},
		{name: "negated capacity cannot use generic capacity fallback", status: 400, body: `{"error":{"message":"Upstream capacity is not full; request processing did not fail"}}`, blocked: model.ImageTaskFailed},
		{name: "capacity refusal after parent cancellation stays unknown", status: 400, body: `{"error":{"message":"Account slots unavailable"}}`, capacity: true, cancel: true, blocked: model.ImageTaskExecutionUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			cfg.CircuitBreaker, cfg.TransientRetries, cfg.CapacityRetries = false, 1, 1
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			var policy model.ImageGroupPolicy
			require.NoError(t, db.Where("policy_key = ?", ImageIdentityHash(task.Group, "openai")).Take(&policy).Error)
			if tc.gemini {
				policy.Platform, policy.PolicyKey = "gemini", ImageIdentityHash(task.Group, "gemini")
				require.NoError(t, db.Save(&policy).Error)
				request.Platform, request.Provider, request.PolicyPlatform = "gemini", "gemini", "gemini"
				ImageChannelCapabilityFunc = func(model.Channel, string) dto.ImageCapability {
					return dto.ImageCapability{Provider: "gemini", Protocol: "gemini_native", Generate: true, Edit: true}
				}
				require.NoError(t, db.Model(&model.Channel{}).Where("id IN ?", []int{task.ChannelId, alternate.Id}).Update("type", constant.ChannelTypeGemini).Error)
			} else {
				policy.Id, policy.Platform, policy.PolicyKey = 0, "mixed", ImageIdentityHash(task.Group, "mixed")
				require.NoError(t, db.Create(&policy).Error)
				request.Provider, request.PolicyPlatform, request.Resolution = "", "mixed", "2K"
				key := ImagePoolBindingKey(policy, request.Model, request.Resolution)
				request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: key, PoolMode: policy.PoolMode}
				require.NoError(t, db.Create(&[]model.ImageChannelPool{{BindingKey: key, ChannelId: task.ChannelId, Priority: 1}, {BindingKey: key, ChannelId: alternate.Id, Priority: 0}}).Error)
			}
			require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
			encoded, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = EncryptImagePayload(encoded, "task:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
			primaryID, calls := task.ChannelId, 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.success {
				entities := []any{&model.AsyncImageStagingObject{}, &model.ImageUploadIntent{}, &model.ImageStorageObject{}, &model.AsyncImageResult{}, &model.AsyncImageUsageProjection{}}
				require.NoError(t, db.AutoMigrate(entities...))
				t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(entities...)) })
			}
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				wantID := primaryID
				if calls > 1 && !tc.onlyAccount {
					wantID = alternate.Id
				}
				assert.Equal(t, wantID, channel.Id)
				assert.Equal(t, request.MixedRouting, outbound.MixedRouting)
				assert.Equal(t, request.Billing, outbound.Billing)
				require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, 100, model.ImageFundingSelection{Source: "wallet"}))
				require.NoError(t, beforeInvoke())
				if calls > 1 && tc.success {
					return &AsyncImageOutput{Images: []ImageBytes{asyncImageBytesFixture(t)}}, model.AsyncImageBill{TaskId: current.TaskId, UserId: current.UserId, TokenId: current.TokenId, ChannelId: channel.Id, FundingSource: "wallet", Quota: 80, Fingerprint: "submission-retry-success", BillingRequestId: "async-image:" + current.TaskId, LogPayload: "{}"}, nil
				}
				failure := ClassifyOpenAIAsyncImageHTTPFailure(ctx, &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, "")
				if tc.gemini {
					failure = ClassifyGeminiAsyncImageHTTPFailure(ctx, &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))})
				} else {
					failure.SynchronousRetryableResponse = failure.RetryableHTTPResponse
					if tc.status == 400 {
						failure.SubmissionRejected = false // Match the synchronous relay gate.
					}
				}
				if tc.cancel {
					cancel()
				}
				return nil, model.AsyncImageBill{}, failure
			}
			require.NoError(t, invokeAsyncImageTask(ctx, &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			if tc.blocked != "" {
				assert.Equal(t, tc.blocked, task.Status)
				assert.Zero(t, task.NextAttemptAt)
				assert.Zero(t, task.RetryCount)
				assert.Equal(t, 1, calls)
				var bill model.AsyncImageBill
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
				wantBill := "refunded"
				if tc.blocked == model.ImageTaskExecutionUnknown {
					wantBill = "reserved"
				}
				assert.Equal(t, wantBill, bill.Status)
				return
			}
			require.Equal(t, model.ImageTaskQueued, task.Status)
			wantCode, wantBudget := 606, "transient"
			if tc.capacity {
				wantCode, wantBudget = 603, "capacity"
				assert.Equal(t, 1, task.CapacityRetryCount)
				assert.Zero(t, task.TransientRetryCount)
			} else {
				assert.Equal(t, 1, task.TransientRetryCount)
			}
			assert.Equal(t, 1, task.RetryCount)
			assert.Empty(t, task.UpstreamTaskId, "a rejected submission has no accepted upstream task")
			assert.Equal(t, wantCode, task.PublicErrorCode)
			fingerprint := ImageIdentityHash("image-account", strconv.Itoa(primaryID), "upstream-key-a")
			ttl, err := common.RDB.TTL(t.Context(), ImageAccountCooldownKey(fingerprint)).Result()
			require.NoError(t, err)
			assert.Positive(t, ttl)
			var history []ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &history))
			require.Len(t, history, 1)
			assert.Equal(t, !tc.gemini && tc.status != 500, history[0].SynchronousRetryableResponse)
			assert.Equal(t, tc.gemini || tc.status == 500, history[0].SubmissionRejected)
			var decision ImageRetryDecision
			require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
			wantAction := "retry_submission"
			if tc.status == 400 {
				wantAction = "switch_account"
			}
			assert.Equal(t, wantAction, decision.Action)
			assert.Equal(t, wantBudget, decision.Budget)
			reservation, err := model.GetAsyncImageReservation(t.Context(), task)
			require.NoError(t, err)
			require.NotNil(t, reservation)
			assert.Equal(t, "reserved", reservation.Status)
			assert.Equal(t, 100, reservation.ReservedQuota)
			if !tc.onlyAccount {
				require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusEnabled).Error)
			}
			if tc.onlyAccount {
				require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "wait-cooling", cfg.WorkerLease)
				require.NoError(t, err)
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				assert.Equal(t, 1, calls, "cooldown must defer without making another upstream call")
				assert.Equal(t, 1, task.RetryCount)
				require.NoError(t, common.RDB.Del(t.Context(), ImageAccountCooldownKey(fingerprint)).Err())
			}
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "bounded-response-retry", cfg.WorkerLease)
			require.NoError(t, err)
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, 2, calls)
			if tc.success {
				require.Equal(t, model.ImageTaskUpstreamSucceeded, task.Status)
				require.NoError(t, UploadAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				for range 2 {
					require.NoError(t, model.ApplyAsyncImageBill(t.Context(), task.TaskId, "submission-retry-success"))
				}
				var user model.User
				require.NoError(t, db.First(&user, task.UserId).Error)
				assert.Equal(t, 920, user.Quota, "a replacement success is charged once against the original reservation")
				var bill model.AsyncImageBill
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
				assert.Equal(t, "applied", bill.Status)
				assert.Equal(t, 100, bill.ReservedQuota)
				return
			}
			assert.Equal(t, model.ImageTaskFailed, task.Status)
			var bill model.AsyncImageBill
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, "refunded", bill.Status)
			assert.Equal(t, 100, bill.ReservedQuota, "retries must reuse one reservation")
			var refunds int64
			require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ? AND event_type = ?", task.TaskId, "reservation_refunded").Count(&refunds).Error)
			assert.EqualValues(t, 1, refunds)
		})
	}
}

func TestAsyncImageWorkerSafeRetryUsesLiveAccountAndFrozenPrice(t *testing.T) {
	for _, condition := range []string{"reference account exhausted", "channel circuit open", "busy channel uses alternate", "namespaced busy channel uses alternate", "selected key disabled before first dispatch", "completed upstream rate limit", "mixed completed upstream rate limit", "HTTP 429 capacity rejection", "completed upstream transient rejection", "single healthy account retains transient retry", "retest transient retry stays on selected channel", "legacy compatibility rejection", "empty submission rejection", "resolution mapping changed before retry"} {
		t.Run(condition, func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			wantChannelID, wantKey := alternate.Id, alternate.Key
			wantUpstreamModel := ""
			fingerprint := ImageIdentityHash("image-account", strconv.Itoa(task.ChannelId), "upstream-key-a")
			attempts := []ImageChannelAttempt{{ChannelId: task.ChannelId, KeyFingerprint: fingerprint, Dispatched: true, Code: 606}}
			switch condition {
			case "reference account exhausted":
				attempts = nil
				for range cfg.ReferenceRetries + 1 {
					attempts = append(attempts, ImageChannelAttempt{ChannelId: task.ChannelId, KeyFingerprint: fingerprint, Dispatched: true, ReferenceFailure: true, Code: 602})
				}
			case "channel circuit open":
				for range cfg.FailureThreshold {
					require.NoError(t, RecordImageCircuit(t.Context(), "async", task.ChannelId, false, cfg))
				}
			case "busy channel uses alternate", "namespaced busy channel uses alternate":
				if condition == "namespaced busy channel uses alternate" {
					common.RDB.AddHook(common.RedisNamespaceHook{Prefix: "image-worker-scope"})
					require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
				}
				attempts = nil
				var primary model.Channel
				require.NoError(t, db.First(&primary, task.ChannelId).Error)
				limit := 1
				primary.SetSetting(dto.ChannelSettings{ImageConcurrencyLimit: &limit})
				require.NoError(t, db.Model(&primary).Update("setting", primary.Setting).Error)
				require.NoError(t, common.RDB.ZAdd(t.Context(), ImageChannelConcurrencyKey(task.ChannelId), &redis.Z{Score: float64(time.Now().Unix() + 120), Member: "busy-worker"}).Err())
			case "selected key disabled before first dispatch":
				attempts = nil
				channelInfo := model.ChannelInfo{IsMultiKey: true, MultiKeyStatusList: map[int]int{0: common.ChannelStatusManuallyDisabled}}
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Update("channel_info", channelInfo).Error)
			case "completed upstream rate limit":
				attempts[0].Code, attempts[0].FinishedAt = 605, time.Now().Unix()
			case "mixed completed upstream rate limit":
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Update("type", constant.ChannelTypeVolcEngine).Error)
				require.NoError(t, db.Model(&alternate).Update("type", constant.ChannelTypeNewAPI).Error)
				attempts[0].Code, attempts[0].HTTPStatus, attempts[0].FinishedAt = 605, http.StatusTooManyRequests, time.Now().Unix()
				var policy model.ImageGroupPolicy
				require.NoError(t, db.Where("policy_key = ?", ImageIdentityHash(task.Group, "openai")).Take(&policy).Error)
				policy.Id, policy.Platform, policy.PolicyKey = 0, "mixed", ImageIdentityHash(task.Group, "mixed")
				require.NoError(t, db.Create(&policy).Error)
				request.Provider, request.PolicyPlatform, request.Resolution = "", "mixed", "1K"
				key := ImagePoolBindingKey(policy, request.Model, request.Resolution)
				request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: key, PoolMode: policy.PoolMode}
				require.NoError(t, db.Create(&[]model.ImageChannelPool{{BindingKey: key, ChannelId: task.ChannelId, Priority: 100}, {BindingKey: key, ChannelId: alternate.Id, Priority: 1}}).Error)
				ImageChannelCapabilityFunc = func(channel model.Channel, _ string) dto.ImageCapability {
					provider := "volcengine"
					if channel.Id == alternate.Id {
						provider = "newapi"
					}
					return dto.ImageCapability{Provider: provider, Protocol: "openai_images", Generate: true, Edit: true}
				}
				data, err := common.Marshal(request)
				require.NoError(t, err)
				task.RequestCipher, err = EncryptImagePayload(data, "task:"+task.TaskId)
				require.NoError(t, err)
				require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
			case "HTTP 429 capacity rejection":
				attempts[0].Code, attempts[0].HTTPStatus, attempts[0].FinishedAt = 603, 429, time.Now().Unix()
			case "completed upstream transient rejection":
				attempts[0].FinishedAt = time.Now().Unix()
			case "legacy compatibility rejection":
				attempts[0].KeyFingerprint, attempts[0].Code, attempts[0].HTTPStatus = "", 610, http.StatusUnprocessableEntity
				attempts[0].ProviderCode, attempts[0].FinishedAt = "image_size_not_supported", time.Now().Unix()
			case "empty submission rejection":
				attempts[0].Code, attempts[0].HTTPStatus, attempts[0].FinishedAt = 603, http.StatusBadRequest, time.Now().Unix()
				attempts[0].ErrorMessage = "Upstream image request failed"
			case "single healthy account retains transient retry":
				attempts[0].FinishedAt = time.Now().Unix()
				require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
				wantChannelID, wantKey = task.ChannelId, "upstream-key-a"
			case "retest transient retry stays on selected channel":
				attempts[0].FinishedAt = time.Now().Unix()
				request.RetestChannelID = task.ChannelId
				// This retry records an upstream receipt and does not store output.
				// Use an in-memory storage client to exercise that path in sandboxes
				// where Windows cannot resolve the local storage directory.
				credentials, err := common.Marshal(ImageStorageCredentials{AccessKey: "test", SecretKey: "test"})
				require.NoError(t, err)
				cipher, err := EncryptImagePayload(credentials, "storage:worker-local")
				require.NoError(t, err)
				require.NoError(t, db.Model(&model.ImageStorageProfile{}).Where("profile_id = ?", "worker-local").Updates(map[string]any{"backend": "s3", "bucket": "unused-retest-fixture", "region": "us-east-1", "credential_cipher": cipher}).Error)
				data, err := common.Marshal(request)
				require.NoError(t, err)
				task.RequestCipher, err = EncryptImagePayload(data, "task:"+task.TaskId)
				require.NoError(t, err)
				require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
				wantChannelID, wantKey = task.ChannelId, "upstream-key-a"
			case "resolution mapping changed before retry":
				attempts[0].FinishedAt = time.Now().Unix()
				wantUpstreamModel = "image-model-2K-current"
				alternate.SetSetting(dto.ChannelSettings{ImageResolutionModelMapping: map[string]map[string]string{"image-model": {"2K": wantUpstreamModel}}})
				require.NoError(t, db.Model(&alternate).Updates(map[string]any{"setting": alternate.Setting, "model_mapping": `{"image-model":"legacy-model","image-model-2K-current":"wrong-chain-target"}`}).Error)
				request.Size = "2048x2048"
				data, err := common.Marshal(request)
				require.NoError(t, err)
				task.RequestCipher, err = EncryptImagePayload(data, "task:"+task.TaskId)
				require.NoError(t, err)
				require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Update("request_cipher", task.RequestCipher).Error)
			}
			encoded, err := common.Marshal(attempts)
			require.NoError(t, err)
			task.Attempts = string(encoded)
			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Update("attempts", task.Attempts).Error)
			var selected model.Channel
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				selected = *channel
				assert.Equal(t, request.Billing, outbound.Billing, "retry must preserve the admitted price")
				assert.Equal(t, request.Size, outbound.Size)
				assert.Equal(t, request.Resolution, outbound.Resolution)
				require.NoError(t, beforeInvoke())
				require.NoError(t, db.WithContext(ctx).Model(&model.AsyncImageTask{}).Where("task_id = ?", current.TaskId).Update("upstream_task_id", "accepted-alternate-job").Error)
				return nil, model.AsyncImageBill{}, &AsyncImagePending{}
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			var saved model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			assert.Equal(t, wantChannelID, selected.Id, "task status %s, error %s: %s", saved.Status, saved.ErrorCode, saved.ErrorMessage)
			assert.Equal(t, wantKey, selected.Key)
			assert.Equal(t, wantChannelID, saved.ChannelId)
			if request.RetestChannelID > 0 {
				var history []ImageChannelAttempt
				require.NoError(t, common.UnmarshalJsonStr(saved.Attempts, &history))
				require.Len(t, history, 2)
				assert.True(t, history[1].Dispatched)
				assert.Equal(t, request.RetestChannelID, history[1].ChannelId)
			}
			if condition == "mixed completed upstream rate limit" {
				assert.Equal(t, "newapi", saved.Provider)
				var history []ImageChannelAttempt
				require.NoError(t, common.UnmarshalJsonStr(saved.Attempts, &history))
				require.Len(t, history, 2)
				assert.Equal(t, "newapi", history[1].Provider)
				assert.Equal(t, "openai_images", history[1].Protocol)
				assert.Equal(t, request.Model, history[1].UpstreamModel)
				assert.False(t, history[1].RetryOnTimeout)
			}
			data, err := DecryptImagePayload(saved.SelectedChannelCipher, "image-channel:"+task.TaskId)
			require.NoError(t, err)
			var frozen model.Channel
			require.NoError(t, common.Unmarshal(data, &frozen))
			assert.Equal(t, wantChannelID, frozen.Id, "subsequent polls must use the accepted retry account")
			assert.Equal(t, wantKey, frozen.Key)
			if wantUpstreamModel != "" {
				var mapping map[string]string
				require.NoError(t, common.UnmarshalJsonStr(frozen.GetModelMapping(), &mapping))
				assert.Equal(t, wantUpstreamModel, mapping[request.Model])
				assert.Equal(t, wantUpstreamModel, mapping[wantUpstreamModel], "frozen final target must stop ordinary mapping chains")
			}
		})
	}
}

func TestAsyncImageWorkerPreparationFailures(t *testing.T) {
	for _, tc := range []struct {
		name, status, internalCode string
		cause                      error
		code                       int
	}{
		{name: "unclassified preparation diagnostic", status: model.ImageTaskFailed, internalCode: "request_preparation_failed", cause: errors.New("invalid local image override; Bearer private-key; https://signed.example/image?token=private"), code: 610},
		{name: "preparation deadline retries before dispatch", status: model.ImageTaskQueued, internalCode: "request_preparation_timeout", cause: context.DeadlineExceeded, code: 606},
		{name: "preparation network timeout retries before dispatch", status: model.ImageTaskQueued, internalCode: "request_preparation_timeout", cause: &url.Error{Op: "Get", URL: "https://signed.example/image?token=private", Err: os.ErrDeadlineExceeded}, code: 606},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			ExecuteAsyncImageFunc = func(context.Context, model.AsyncImageTask, AsyncImageRequest, *model.Channel, ImageRuntimeConfig, func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				return nil, model.AsyncImageBill{}, tc.cause
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			var saved model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			assert.Equal(t, tc.status, saved.Status)
			assert.Equal(t, tc.code, saved.PublicErrorCode)
			assert.Equal(t, tc.internalCode, saved.ErrorCode)
			assert.Contains(t, saved.ErrorMessage, "preparation")
			assert.NotContains(t, saved.ErrorMessage, "private-key")
			assert.NotContains(t, saved.ErrorMessage, "signed.example")
			assert.Zero(t, saved.DispatchedAt, "preparation failures did not submit upstream generation")
			if tc.status == model.ImageTaskQueued {
				assert.Equal(t, 1, saved.RetryCount)
				assert.Equal(t, 1, saved.TransientRetryCount)
				assert.NotEmpty(t, saved.RequestCipher)
			} else {
				assert.Contains(t, saved.ErrorMessage, "invalid local image override", "the original non-secret cause must survive")
				assert.Zero(t, saved.RetryCount, "an unknown permanent cause does not authorize blind account rotation")
			}
			var attempts []ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(saved.Attempts, &attempts))
			require.Len(t, attempts, 1)
			assert.Equal(t, saved.ErrorMessage, attempts[0].ErrorMessage)
			assert.False(t, attempts[0].Dispatched)
		})
	}
}

func TestAsyncImageWorkerPolicyChangeOnlyRejectsNewSubmissions(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(strconv.FormatBool(accepted), func(t *testing.T) {
			db, task, request, cfg, _ := asyncImageWorkerFixture(t)
			if accepted {
				task.UpstreamTaskId, task.DispatchedAt = "accepted-original-job", time.Now().Unix()-1
				var acceptedChannel model.Channel
				require.NoError(t, db.First(&acceptedChannel, task.ChannelId).Error)
				acceptedChannel.ModelMapping = common.GetPointer(`{"image-model":"image-model-2K-accepted","image-model-2K-accepted":"image-model-2K-accepted"}`)
				data, err := common.Marshal(acceptedChannel)
				require.NoError(t, err)
				task.SelectedChannelCipher, err = EncryptImagePayload(data, "image-channel:"+task.TaskId)
				require.NoError(t, err)
				require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(map[string]any{"upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt, "selected_channel_cipher": task.SelectedChannelCipher}).Error)
			}
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", task.UserId).Update("quota", 900).Error)
			require.NoError(t, db.Model(&model.Token{}).Where("id = ?", task.TokenId).Updates(map[string]any{"remain_quota": 900, "used_quota": 100}).Error)
			require.NoError(t, db.Create(&model.AsyncImageBill{TaskId: task.TaskId, BillingRequestId: "async-image:" + task.TaskId, UserId: task.UserId, TokenId: task.TokenId, FundingSource: "wallet", ReservedAt: time.Now().Unix(), ReservedQuota: 100, ReservedTokenQuota: 100, Status: "reserved"}).Error)
			require.NoError(t, db.Model(&model.ImageGroupPolicy{}).Where(map[string]any{"group": "default"}).Updates(map[string]any{"async_enabled": false, "models": "[]"}).Error)
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{"status": common.ChannelStatusManuallyDisabled, "key": "replacement-key", "model_mapping": `{"image-model":"image-model-2K-replacement"}`, "setting": `{"image_resolution_model_mapping":{"image-model":{"2K":"image-model-2K-replacement"}}}`}).Error)
			cfg.AsyncEnabled = false
			calls := 0
			ExecuteAsyncImageFunc = func(_ context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, _ func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				assert.Equal(t, task.UpstreamTaskId, current.UpstreamTaskId)
				assert.Equal(t, task.ChannelId, channel.Id)
				assert.Equal(t, "upstream-key-a", channel.Key, "polling must keep the account that accepted the job")
				var mapping map[string]string
				require.NoError(t, common.UnmarshalJsonStr(channel.GetModelMapping(), &mapping))
				assert.Equal(t, "image-model-2K-accepted", mapping[request.Model], "polling must keep the upstream model that accepted the job")
				assert.Equal(t, request.Billing, outbound.Billing)
				return nil, model.AsyncImageBill{}, &AsyncImagePending{}
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			var saved model.AsyncImageTask
			var bill model.AsyncImageBill
			var user model.User
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			require.NoError(t, db.First(&user, task.UserId).Error)
			if accepted {
				assert.Equal(t, 1, calls)
				assert.Equal(t, model.ImageTaskInvoking, saved.Status)
				assert.Equal(t, "reserved", bill.Status)
				assert.Equal(t, 900, user.Quota)
				assert.Greater(t, saved.NextAttemptAt, time.Now().Unix())
			} else {
				assert.Zero(t, calls)
				assert.Equal(t, model.ImageTaskFailed, saved.Status)
				assert.Equal(t, "refunded", bill.Status)
				assert.Equal(t, 1000, user.Quota)
			}
		})
	}
}

func TestAsyncImageWorkerAcceptedTaskRequiresDurableBillingAndChannel(t *testing.T) {
	for _, missing := range []string{"billing reservation", "frozen channel configuration", "invalid encrypted image payload", "request could not be decrypted", "request is invalid"} {
		t.Run(missing, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			task.UpstreamTaskId, task.DispatchedAt = "accepted-job", time.Now().Unix()-1
			updates := map[string]any{"upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt}
			switch missing {
			case "frozen channel configuration", "invalid encrypted image payload":
				task.SelectedChannelCipher = nil
				if missing == "invalid encrypted image payload" {
					task.SelectedChannelCipher = []byte{0}
				}
				updates["selected_channel_cipher"] = task.SelectedChannelCipher
			case "request could not be decrypted":
				task.RequestCipher = []byte{0}
				updates["request_cipher"] = task.RequestCipher
			case "request is invalid":
				var err error
				task.RequestCipher, err = EncryptImagePayload([]byte(`{`), "task:"+task.TaskId)
				require.NoError(t, err)
				updates["request_cipher"] = task.RequestCipher
			}
			if missing != "billing reservation" {
				require.NoError(t, db.Create(&model.AsyncImageBill{TaskId: task.TaskId, UserId: task.UserId, TokenId: task.TokenId, ReservedAt: time.Now().Unix(), ReservedQuota: 100, FundingSource: "wallet", Status: "reserved"}).Error)
			}
			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(updates).Error)
			calls := 0
			ExecuteAsyncImageFunc = func(context.Context, model.AsyncImageTask, AsyncImageRequest, *model.Channel, ImageRuntimeConfig, func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				return nil, model.AsyncImageBill{}, &AsyncImagePending{}
			}
			require.ErrorContains(t, invokeAsyncImageTask(t.Context(), &task, cfg), missing)
			assert.Zero(t, calls, "incomplete accepted-job state must not create a new reservation or change accounts")
			var saved model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			assert.Equal(t, model.ImageTaskInvoking, saved.Status)
			if missing != "billing reservation" {
				var bill model.AsyncImageBill
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
				assert.Equal(t, "reserved", bill.Status, "missing reconciliation data must not refund accepted work")
			}
		})
	}
}

func TestAsyncImageWorkerAcceptedTaskWaitsForLocalCapacityWithoutRefund(t *testing.T) {
	for _, capacity := range []string{"global", "channel"} {
		t.Run(capacity, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			cfg.ImageConcurrency, cfg.TotalRetries, cfg.CapacityRetries = 1, 0, 0
			task.UpstreamTaskId, task.DispatchedAt = "accepted-capacity-job", time.Now().Unix()-1
			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(map[string]any{"upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt}).Error)
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", task.UserId).Update("quota", 900).Error)
			require.NoError(t, db.Create(&model.AsyncImageBill{TaskId: task.TaskId, UserId: task.UserId, TokenId: task.TokenId, ReservedAt: time.Now().Unix(), ReservedQuota: 100, FundingSource: "wallet", Status: "reserved"}).Error)
			busyKey := ImageRedisKey("invoke-slots")
			if capacity == "channel" {
				busyKey = ImageChannelConcurrencyKey(task.ChannelId)
			}
			require.NoError(t, common.RDB.ZAdd(t.Context(), busyKey, &redis.Z{Score: float64(time.Now().Unix() + 120), Member: "busy-worker"}).Err())
			calls := 0
			ExecuteAsyncImageFunc = func(_ context.Context, current model.AsyncImageTask, _ AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, _ func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				assert.Equal(t, "accepted-capacity-job", current.UpstreamTaskId)
				assert.Equal(t, "upstream-key-a", channel.Key)
				return nil, model.AsyncImageBill{}, &AsyncImagePending{}
			}
			for range 3 {
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				assert.Equal(t, model.ImageTaskInvoking, task.Status)
				assert.Zero(t, task.RetryCount)
				assert.Zero(t, task.CapacityRetryCount)
				assert.Equal(t, "accepted-capacity-job", task.UpstreamTaskId)
				assert.Empty(t, task.LeaseToken)
				assert.Greater(t, task.NextAttemptAt, time.Now().Unix())
				var bill model.AsyncImageBill
				var user model.User
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
				require.NoError(t, db.First(&user, task.UserId).Error)
				assert.Equal(t, "reserved", bill.Status)
				assert.Equal(t, 900, user.Quota)
				require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Update("next_attempt_at", time.Now().Unix()).Error)
				var err error
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, common.GetUUID(), 120)
				require.NoError(t, err)
			}
			assert.Zero(t, calls)
			require.NoError(t, common.RDB.ZRem(t.Context(), busyKey, "busy-worker").Err())
			cfg.PollInterval = 23
			beforePoll := time.Now().Unix()
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			assert.Equal(t, 1, calls, "released capacity resumes the original upstream job")
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.GreaterOrEqual(t, task.NextAttemptAt, beforePoll+23)
			assert.LessOrEqual(t, task.NextAttemptAt, time.Now().Unix()+23)
		})
	}
}

type imageRoutingUnavailableHook struct{}

func (imageRoutingUnavailableHook) BeforeProcess(ctx context.Context, _ redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (imageRoutingUnavailableHook) AfterProcess(context.Context, redis.Cmder) error {
	return nil
}

func (imageRoutingUnavailableHook) BeforeProcessPipeline(ctx context.Context, commands []redis.Cmder) (context.Context, error) {
	for _, command := range commands {
		if command.Name() == "zcount" {
			return ctx, errors.New("injected routing Redis outage")
		}
	}
	return ctx, nil
}

func (imageRoutingUnavailableHook) AfterProcessPipeline(context.Context, []redis.Cmder) error {
	return nil
}

func TestAsyncImageWorkerLocalDependenciesDoNotSpendGenerationRetries(t *testing.T) {
	for _, condition := range []string{"global capacity", "channel capacity", "routing controls unavailable", "quota cache missing", "quota reservation uncertain"} {
		t.Run(condition, func(t *testing.T) {
			db, task, _, cfg, alternate := asyncImageWorkerFixture(t)
			cfg.ImageConcurrency, cfg.TotalRetries, cfg.CapacityRetries, cfg.TransientRetries = 2, 0, 0, 0
			if condition == "routing controls unavailable" {
				cfg.CircuitBreaker, cfg.AccountCooldownSeconds = false, 0
				require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
				common.RDB.AddHook(imageRoutingUnavailableHook{})
			}
			calls := 0
			ExecuteAsyncImageFunc = func(context.Context, model.AsyncImageTask, AsyncImageRequest, *model.Channel, ImageRuntimeConfig, func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				if condition == "quota reservation uncertain" {
					return nil, model.AsyncImageBill{}, model.ErrImageQuotaCacheUncertain
				}
				return nil, model.AsyncImageBill{}, model.ErrImageQuotaCacheUnavailable
			}
			if condition == "global capacity" {
				require.NoError(t, common.RDB.ZAdd(t.Context(), ImageRedisKey("invoke-slots"), &redis.Z{Score: float64(time.Now().Unix() + 120), Member: "busy-1"}, &redis.Z{Score: float64(time.Now().Unix() + 120), Member: "busy-2"}).Err())
			}
			if condition == "channel capacity" {
				require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
				var channel model.Channel
				require.NoError(t, db.First(&channel, task.ChannelId).Error)
				limit := 1
				channel.SetSetting(dto.ChannelSettings{ImageConcurrencyLimit: &limit})
				require.NoError(t, db.Model(&channel).Update("setting", channel.Setting).Error)
				require.NoError(t, common.RDB.ZAdd(t.Context(), ImageChannelConcurrencyKey(task.ChannelId), &redis.Z{Score: float64(time.Now().Unix() + 120), Member: "busy-1"}).Err())
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Zero(t, task.RetryCount)
			assert.Zero(t, task.CapacityRetryCount)
			assert.Zero(t, task.TransientRetryCount)
			assert.Zero(t, task.DispatchedAt)
			assert.NotEmpty(t, task.RequestCipher)
			var decision ImageRetryDecision
			require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
			if condition == "quota reservation uncertain" {
				assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
				assert.Equal(t, "quota_cache_uncertain", task.ErrorCode)
				assert.Equal(t, "reconcile_unknown", decision.Action)
				assert.Zero(t, task.NextAttemptAt)
				assert.Equal(t, 1, calls)
			} else {
				assert.Equal(t, model.ImageTaskQueued, task.Status)
				assert.Greater(t, task.NextAttemptAt, time.Now().Unix())
				assert.LessOrEqual(t, task.NextAttemptAt, task.StartedAt+int64(cfg.ExecutionTimeout))
				if condition == "quota cache missing" {
					assert.Equal(t, "wait_local_dependency", decision.Action)
					assert.Equal(t, "prepare", decision.Stage)
					assert.Equal(t, 1, calls)
					var attempts []ImageChannelAttempt
					require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &attempts))
					require.Len(t, attempts, 1)
					assert.False(t, attempts[0].Dispatched)
					assert.Positive(t, attempts[0].FinishedAt)
					assert.Equal(t, 606, attempts[0].Code)
					require.NotNil(t, attempts[0].Decision)
					assert.Equal(t, "wait_local_dependency", attempts[0].Decision.Action)
				} else if condition == "routing controls unavailable" {
					assert.Equal(t, "wait_local_dependency", decision.Action)
					assert.Equal(t, "routing", decision.Stage)
					assert.Equal(t, "routing_controls_unavailable", task.ErrorCode)
					assert.Zero(t, calls)
				} else {
					assert.Equal(t, "wait_capacity", decision.Action)
					assert.Zero(t, calls)
				}
			}
			var user model.User
			require.NoError(t, db.First(&user, task.UserId).Error)
			assert.Equal(t, 1000, user.Quota)
		})
	}
}

func TestAsyncImageChannelTimeoutRespectsExecutionDeadline(t *testing.T) {
	for _, seconds := range []int{60, 600} {
		t.Run(strconv.Itoa(seconds), func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			cfg.ExecutionTimeout = 120
			var channel model.Channel
			require.NoError(t, db.First(&channel, task.ChannelId).Error)
			channel.SetSetting(dto.ChannelSettings{ImageAttemptTimeoutSeconds: &seconds})
			require.NoError(t, db.Model(&channel).Update("setting", channel.Setting).Error)
			ExecuteAsyncImageFunc = func(ctx context.Context, _ model.AsyncImageTask, _ AsyncImageRequest, _ *model.Channel, _ ImageRuntimeConfig, _ func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				assert.InDelta(t, min(seconds, cfg.ExecutionTimeout), time.Until(deadline).Seconds(), 2)
				return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 604, InternalCode: "invalid_input", Message: "confirmed rejection"}
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
		})
	}
}

func TestAsyncImageRetryWaitCannotExceedDeadline(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(strconv.FormatBool(accepted), func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			task.StartedAt = time.Now().Unix() - int64(cfg.ExecutionTimeout) + 5
			if accepted {
				task.UpstreamTaskId = "accepted-retry-job"
			}
			require.NoError(t, db.Model(&task).Updates(map[string]any{"started_at": task.StartedAt, "upstream_task_id": task.UpstreamTaskId}).Error)
			require.NoError(t, failAsyncImageInvocation(t.Context(), task, &AsyncImageFailure{Code: 606, InternalCode: "upstream_failed", Message: "temporarily unavailable", RetryAfter: 300 * time.Second}, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, task.StartedAt+int64(cfg.ExecutionTimeout), task.NextAttemptAt)
		})
	}
}

func TestAsyncImagePostprocessDiagnosticsAndUncertainQuota(t *testing.T) {
	for _, storage := range []bool{false, true} {
		t.Run(strconv.FormatBool(storage), func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			task.UpstreamSucceededAt = time.Now().Unix()
			task.Status = model.ImageTaskBillingPending
			if storage {
				task.Status = model.ImageTaskUploading
			}
			require.NoError(t, db.Model(&task).Updates(map[string]any{"status": task.Status, "upstream_succeeded_at": task.UpstreamSucceededAt}).Error)
			cause := errors.Join(model.ErrImageQuotaCacheUncertain, errors.New("password=private-value"))
			if storage {
				cause = errors.New("image MIME mismatch: declared image/png, detected image/jpeg")
			}
			require.NoError(t, scheduleImagePostprocessRetry(t.Context(), task, cfg, cause, storage))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			var decision ImageRetryDecision
			require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
			assert.Zero(t, task.RetryCount)
			assert.Positive(t, task.UpstreamSucceededAt)
			if storage {
				assert.Contains(t, task.ErrorMessage, "MIME mismatch")
				assert.Greater(t, task.NextAttemptAt, time.Now().Unix())
				assert.Equal(t, "resume_output", decision.Action)
			} else {
				assert.Equal(t, model.ImageTaskBillingFailed, task.Status)
				assert.Equal(t, "billing_quota_uncertain", task.ErrorCode)
				assert.NotContains(t, task.ErrorMessage, "private-value")
				assert.Zero(t, task.NextAttemptAt, "an uncertain financial operation must not be automatically repeated")
				assert.Equal(t, "manual_recovery", decision.Action)
				assert.Equal(t, "quota_confirmation_unknown", decision.Reason)
				notice := ImageTaskFailureNotice(task)
				assert.False(t, notice.Retryable)
				assert.Equal(t, "billing", notice.Stage)
				assert.Equal(t, "Ask an administrator to reconcile the quota reservation before trying again.", notice.Suggestion)
			}
		})
	}
}

func TestAsyncImageFailureNoticePreservesSpecificCausesAndRecovery(t *testing.T) {
	const reconcile = "Do not submit again until an administrator has checked the upstream result and billing."
	const retrySubmission = "The task is scheduled for another submission within its retry limits."
	const retryPoll = "The existing upstream job will be checked again; no new generation will be submitted."
	testCases := []struct {
		name       string
		task       model.AsyncImageTask
		decision   ImageRetryDecision
		summary    string
		summaryZh  string
		suggestion string
		retryable  bool
	}{
		{
			name:       "maximum acceptance age has its own explanation",
			task:       model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "task_age_exceeded", PublicErrorCode: 608},
			summary:    "Task exceeded the maximum age of 4 hours",
			summaryZh:  "任务超过 4 小时未完成，已自动结束",
			suggestion: reconcile,
		},
		{
			name:    "connection loss keeps its cause without guessing from message",
			task:    model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_transport_disconnected", PublicErrorCode: 608, ErrorMessage: "context deadline exceeded"},
			summary: "Upstream connection closed before the result was confirmed", suggestion: reconcile,
		},
		{
			name:    "unknown timeout",
			task:    model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_transport_timeout", PublicErrorCode: 608},
			summary: "Upstream request timed out", suggestion: reconcile,
		},
		{
			name:    "interrupted request",
			task:    model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_transport_canceled", PublicErrorCode: 608},
			summary: "Upstream request was interrupted", suggestion: reconcile,
		},
		{
			name:    "unreadable response",
			task:    model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_response_invalid", PublicErrorCode: 608},
			summary: "Upstream response could not be read or parsed", suggestion: reconcile,
		},
		{
			name:    "legacy unknown does not infer EOF from text",
			task:    model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "execution_unknown", PublicErrorCode: 608, ErrorMessage: "EOF"},
			summary: "Upstream execution could not be confirmed", suggestion: reconcile,
		},
		{
			name:    "unknown status with a legacy transient code remains conservative",
			task:    model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_failed", PublicErrorCode: 606},
			summary: "Upstream execution could not be confirmed", suggestion: reconcile,
		},
		{
			name:     "timeout with another scheduled account",
			task:     model.AsyncImageTask{Status: model.ImageTaskQueued, ErrorCode: "upstream_transport_timeout", PublicErrorCode: 606, NextAttemptAt: 100},
			decision: ImageRetryDecision{Version: 1, Action: "switch_account", Stage: "submit"},
			summary:  "Upstream request timed out", suggestion: retrySubmission, retryable: true,
		},
		{
			name:    "account pool exhausted",
			task:    model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "timeout_accounts_exhausted", PublicErrorCode: 606},
			summary: "No unused image account remains after request timeouts", suggestion: "Add an eligible account for this model and resolution, or check why the existing account timed out.",
		},
		{
			name:    "timeout retry limit reached",
			task:    model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "timeout_retries_exhausted", PublicErrorCode: 606},
			summary: "Image request timeout retry limit reached", suggestion: "Check upstream availability and account timeout settings before submitting again.",
		},
		{
			name:    "timeout overall deadline reached",
			task:    model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "timeout_deadline_exhausted", PublicErrorCode: 606},
			summary: "Image execution deadline expired after request timeouts", suggestion: "Check upstream availability and account timeout settings before submitting again.",
		},
		{
			name:     "known job timeout continues polling",
			task:     model.AsyncImageTask{Status: model.ImageTaskInvoking, ErrorCode: "upstream_transport_timeout", PublicErrorCode: 606, UpstreamTaskId: "accepted-job", NextAttemptAt: 100},
			decision: ImageRetryDecision{Version: 1, Action: "poll_same_job", Rule: "upstream_transient", Stage: "poll"},
			summary:  "Upstream request timed out", suggestion: retryPoll, retryable: true,
		},
		{
			name:     "pending known job is not presented as a failure",
			task:     model.AsyncImageTask{Status: model.ImageTaskInvoking, ErrorCode: "upstream_transport_timeout", PublicErrorCode: 606, UpstreamTaskId: "accepted-job", NextAttemptAt: 100},
			decision: ImageRetryDecision{Version: 1, Action: "poll_same_job", Rule: "upstream_pending", Stage: "poll"},
		},
		{
			name:    "confirmed output remains a postprocess failure",
			task:    model.AsyncImageTask{Status: model.ImageTaskStorageFailed, ErrorCode: "upstream_response_invalid", PublicErrorCode: 609, UpstreamSucceededAt: 50},
			summary: "Image post-processing needs attention", suggestion: "Check storage or billing recovery; do not repeat generation.",
		},
		{
			name:     "uncertain reservation is not automatically retried",
			task:     model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "quota_cache_uncertain", PublicErrorCode: 608, NextAttemptAt: 100},
			decision: ImageRetryDecision{Version: 1, Action: "switch_account", Stage: "prepare"},
			summary:  "Image quota reservation could not be confirmed", suggestion: "Ask an administrator to reconcile the quota reservation before trying again.",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			task := testCase.task
			if testCase.decision.Version != 0 {
				encoded, err := common.Marshal(testCase.decision)
				require.NoError(t, err)
				task.RetryDecision = string(encoded)
			}
			notice := ImageTaskFailureNotice(task)
			assert.Equal(t, testCase.summary, notice.Summary)
			assert.Equal(t, testCase.suggestion, notice.Suggestion)
			assert.Equal(t, testCase.retryable, notice.Retryable)
			if testCase.summaryZh != "" {
				assert.Equal(t, testCase.summaryZh, notice.SummaryText())
			}
			if testCase.summary != "" {
				assert.Regexp(t, `[\p{Han}]`, notice.SummaryText())
			}
			if testCase.suggestion != "" {
				assert.Regexp(t, `[\p{Han}]`, notice.SuggestionText())
			}
			if testCase.decision.Stage != "" {
				assert.Equal(t, testCase.decision.Stage, notice.Stage)
			}
		})
	}
}

func TestAsyncImageFailureNoticeExplainsRecordedCauses(t *testing.T) {
	testCases := []struct {
		name        string
		task        model.AsyncImageTask
		attempts    []ImageChannelAttempt
		summary     string
		params      map[string]any
		summaryText string
	}{
		{name: "safety rejection", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 601}, summary: "Upstream safety review did not pass", summaryText: "上游安全审核未通过"},
		{name: "reference byte limit", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 604, ErrorMessage: "image_url exceeds 50MB limit"}, summary: "Reference image exceeds the upstream limit of {{limit}}", params: map[string]any{"limit": "50MB"}, summaryText: "参考图超过上游 50MB 限制"},
		{name: "reference size compatibility retains provider limit", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_image_reference_incompatible", PublicErrorCode: 603, ErrorMessage: "reference image exceeds limit: 20 MB limit exceeded"}, summary: "Reference image exceeds the upstream limit of {{limit}}", params: map[string]any{"limit": "20MB"}, summaryText: "参考图超过上游 20MB 限制"},
		{name: "exhausted reference accounts retain provider limit", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "image_reference_accounts_exhausted", PublicErrorCode: 603}, attempts: []ImageChannelAttempt{{Code: 603, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ErrorMessage: "reference image exceeds limit: 20 MB limit exceeded", Dispatched: true, FinishedAt: 1}}, summary: "Reference image exceeds the upstream limit of {{limit}}", params: map[string]any{"limit": "20MB"}, summaryText: "参考图超过上游 20MB 限制"},
		{name: "exhausted reference accounts retain recorded link format", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "image_reference_accounts_exhausted", PublicErrorCode: 603}, attempts: []ImageChannelAttempt{{Code: 603, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ErrorMessage: "Only a specific YouTube video URL is supported", Dispatched: true, FinishedAt: 1}}, summary: "The upstream only supports a specific YouTube video URL format", summaryText: "上游只支持指定格式的 YouTube 视频链接"},
		{name: "measured size is not the limit", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 604, ErrorMessage: "Reference image size 25.4MB exceeds limit 20MB"}, summary: "Reference image exceeds the upstream limit of {{limit}}", params: map[string]any{"limit": "20MB"}, summaryText: "参考图超过上游 20MB 限制"},
		{name: "Chinese byte limit", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 604, ErrorMessage: "参考图大小25.4MB，上限20MB"}, summary: "Reference image exceeds the upstream limit of {{limit}}", params: map[string]any{"limit": "20MB"}, summaryText: "参考图超过上游 20MB 限制"},
		{name: "measured size without a limit is not guessed", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 604, ErrorMessage: "image_url rejected, image size 25.4MB"}, summary: "Upstream rejected image input or parameters", summaryText: "上游拒绝了图片输入或参数"},
		{name: "recorded timeout duration", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "timeout_accounts_exhausted", PublicErrorCode: 606}, attempts: []ImageChannelAttempt{{StartedAt: 100, FinishedAt: 400, Dispatched: true, TimedOut: true}}, summary: "The generation attempt timed out after {{seconds}} seconds, and no alternative account is available", params: map[string]any{"seconds": int64(300)}, summaryText: "本次生图尝试耗时 300 秒后超时，且没有备用账号可切换"},
		{name: "undispatched time is not an upstream timeout", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "timeout_accounts_exhausted", PublicErrorCode: 606}, attempts: []ImageChannelAttempt{{StartedAt: 100, FinishedAt: 400, TimedOut: true}}, summary: "No unused image account remains after request timeouts", summaryText: "请求超时后，没有剩余账号可切换"},
		{name: "job rate limit shown without changing its public category", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_job_failed", PublicErrorCode: 610, ErrorMessage: "请求过于频繁,请稍后重试"}, summary: "Upstream rate limit exceeded", summaryText: "上游请求频率受限"},
		{name: "provider rate limit code", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_job_failed", PublicErrorCode: 610}, attempts: []ImageChannelAttempt{{ProviderCode: "rate_limit_exceeded", FinishedAt: 400}}, summary: "Upstream rate limit exceeded", summaryText: "上游请求频率受限"},
		{name: "explicit text response", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 610, ErrorMessage: "抱歉，我无法直接生成或编辑图片，但可以帮您整理提示词。"}, summary: "The upstream returned text instead of an image", summaryText: "上游只返回了文字，没有返回图片"},
		{name: "prompt words are not a no-image diagnostic", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 610, ErrorMessage: "Please generate an image with the text no image"}, summary: "Upstream rejected the request; the exact cause is not confirmed", summaryText: "上游拒绝了请求，具体原因尚未确认"},
		{name: "quoted prompt is not a text-only reply", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 610, ErrorMessage: "Invalid request: prompt contains 我无法直接生成图片"}, summary: "Upstream rejected the request; the exact cause is not confirmed", summaryText: "上游拒绝了请求，具体原因尚未确认"},
		{name: "known empty output", task: model.AsyncImageTask{Status: model.ImageTaskStorageFailed, ErrorCode: "output_parse_failed", PublicErrorCode: 607, ErrorMessage: "Upstream image output is missing", UpstreamSucceededAt: 99}, summary: "The upstream did not return a usable image", summaryText: "上游没有返回可用图片"},
		{name: "local reference fetch failed", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "reference_download_failed", PublicErrorCode: 602, ErrorMessage: "Reference image 1: image reference download failed"}, summary: "The reference image could not be downloaded locally", summaryText: "本站下载参考图失败"},
		{name: "both reference transports failed", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "reference_download_failed", PublicErrorCode: 602}, attempts: []ImageChannelAttempt{{Dispatched: true, FinishedAt: 20, TransportUsed: "remote", ReferenceFailure: true, Code: 602, HTTPStatus: 502}, {ReferenceMode: "local", ReferenceFallback: true, FinishedAt: 40, Code: 602}}, summary: "The upstream could not fetch the reference image, and the local download fallback also failed", summaryText: "上游抓取参考图失败，本地回退下载也失败"},
		{name: "fallback marker alone does not invent prior upstream failure", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "reference_download_failed", PublicErrorCode: 602}, attempts: []ImageChannelAttempt{{ReferenceMode: "local", ReferenceFallback: true, FinishedAt: 40, Code: 602}}, summary: "The reference image could not be downloaded locally", summaryText: "本站下载参考图失败"},
		{name: "remote reference transport failed", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_failed", PublicErrorCode: 602}, attempts: []ImageChannelAttempt{{Dispatched: true, FinishedAt: 20, TransportUsed: "remote", ReferenceFailure: true, Code: 602}}, summary: "The upstream could not fetch the reference image", summaryText: "上游抓取参考图失败"},
		{name: "MIME mismatch is not a storage outage", task: model.AsyncImageTask{Status: model.ImageTaskStorageFailed, ErrorCode: "output_parse_failed", PublicErrorCode: 607, ErrorMessage: "declared image MIME does not match its bytes", UpstreamSucceededAt: 99}, summary: "The image format declared by the upstream does not match the image data", summaryText: "上游标注的图片格式与实际图片数据不一致"},
		{name: "invalid image container", task: model.AsyncImageTask{Status: model.ImageTaskStorageFailed, ErrorCode: "output_parse_failed", PublicErrorCode: 607, ErrorMessage: "invalid image container or excessive trailing data", UpstreamSucceededAt: 99}, summary: "The upstream image container is invalid or contains excessive trailing data", summaryText: "上游返回的图片容器校验失败：结构无效或尾部附加数据过多"},
		{name: "manual termination does not invent a restart", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "admin_terminated", PublicErrorCode: 608}, summary: "The task was manually terminated", summaryText: "任务已被手动终止"},
		{name: "typed EOF diagnostic", task: model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_transport_disconnected", PublicErrorCode: 608, ErrorMessage: "Upstream connection was interrupted after dispatch; execution could not be confirmed (EOF)"}, summary: "The upstream connection ended before returning a result (EOF)", summaryText: "上游尚未返回生成结果，连接就已结束（EOF）"},
		{name: "typed partial EOF diagnostic", task: model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_transport_disconnected", PublicErrorCode: 608, ErrorMessage: "Upstream connection was interrupted after dispatch; execution could not be confirmed (unexpected EOF)"}, summary: "The upstream connection ended before returning a complete result (unexpected EOF)", summaryText: "上游结果尚未完整返回，连接就意外结束（unexpected EOF）"},
		{name: "untrusted EOF mention does not become a diagnostic", task: model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_transport_disconnected", PublicErrorCode: 608, ErrorMessage: "provider echoed prompt EOF"}, summary: "Upstream connection closed before the result was confirmed", summaryText: "上游连接提前断开，生成结果未确认"},
		{name: "old safety attempt does not relabel a later disconnect", task: model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_transport_disconnected", PublicErrorCode: 608}, attempts: []ImageChannelAttempt{{Code: 601, ErrorMessage: "safety review failed", FinishedAt: 20}, {Code: 608, Dispatched: true, FinishedAt: 40}}, summary: "Upstream connection closed before the result was confirmed", summaryText: "上游连接提前断开，生成结果未确认"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			task := testCase.task
			if testCase.attempts != nil {
				encoded, err := common.Marshal(testCase.attempts)
				require.NoError(t, err)
				task.Attempts = string(encoded)
			}
			original := task
			notice := ImageTaskFailureNotice(task)
			assert.Equal(t, testCase.summary, notice.Summary)
			assert.Equal(t, testCase.params, notice.SummaryParams)
			expectedText := testCase.summaryText
			if expectedText == "" {
				expectedText = testCase.summary
			}
			assert.Equal(t, expectedText, notice.SummaryText())
			assert.NotContains(t, notice.SummaryText(), "{{")
			assert.Equal(t, original, task, "presentation must not modify task evidence or policy")
			assert.False(t, notice.Retryable)
		})
	}
	for _, unsafe := range []any{"Bearer secret-value", "https://signed.example/?token=secret", 300, -1.0} {
		notice := ImageFailureNotice{Summary: "Reference image exceeds the upstream limit of {{limit}}", SummaryParams: map[string]any{"limit": unsafe}}
		assert.NotContains(t, notice.SummaryText(), "{{")
		assert.NotContains(t, notice.SummaryText(), "secret")
	}
}

func TestAsyncImageFailureNoticeReadableHistoricalDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, code, message, summary, advice string
		publicCode                           int
		storageFailed                        bool
	}{
		{name: "legacy unknown category retains explicit size limit", code: "upstream_failed", publicCode: 610, message: "reference image exceeds limit: 20 MB limit exceeded", summary: "参考图超过上游 20MB 限制", advice: "压缩"},
		{name: "inline reference per-image limit", code: "upstream_failed", publicCode: 610, message: "Request rejected before routing: the inline image in the image field is too large. The per-image limit is 20971520 bytes (20 MiB).", summary: "参考图超过上游 20MiB 限制", advice: "压缩"},
		{name: "dimension multiple", code: "upstream_job_failed", publicCode: 610, message: "The requested image size is invalid. Width and height must both be divisible by 16.", summary: "图片宽度和高度都必须是 16 的整数倍", advice: "16 的整数倍"},
		{name: "unsupported reference source", code: "upstream_failed", publicCode: 610, message: "Provider API error: Only a specific YouTube video URL is supported (request id: 20261021090758101641609AE8GcbCM)", summary: "上游只支持指定格式的 YouTube 视频链接", advice: "链接格式"},
		{name: "reference compatibility retains its actual cause", code: "upstream_image_reference_incompatible", publicCode: 603, message: "Provider API error: Only a specific YouTube video URL is supported", summary: "上游只支持指定格式的 YouTube 视频链接", advice: "链接格式"},
		{name: "fileData restriction explains reference format without assuming YouTube only", code: "upstream_image_reference_incompatible", publicCode: 603, message: "fileData requires a user YouTube reference or a gateway file_id", summary: "上游拒绝了图片输入或参数", advice: "链接格式"},
		{name: "exhausted reference accounts do not assume a link format without history", code: "image_reference_accounts_exhausted", publicCode: 603, message: "No other eligible image account supports the reference input", summary: "图片处理容量暂时不可用", advice: "核查请求格式"},
		{name: "unsupported thinking level", code: "upstream_failed", publicCode: 610, message: "AI Studio 请求参数无效: 模型不支持 thinking level", summary: "当前模型不支持请求中的思考级别参数", advice: "思考级别参数"},
		{name: "no usable output or invalid count is not assumed to exceed maximum", code: "output_parse_failed", publicCode: 609, storageFailed: true, message: "upstream must return between 1 and 128 complete images", summary: "上游未返回符合要求的完整图片结果", advice: "没有可用图片或数量不符合要求"},
		{name: "output URL security remains enforced", code: "output_parse_failed", publicCode: 609, storageFailed: true, message: "image reference requires an HTTPS URL without credentials", summary: "上游返回的图片地址不符合安全 HTTPS 要求", advice: "联系服务方修正结果地址"},
		{name: "anonymous output URL requires a public address", code: "output_parse_failed", publicCode: 609, storageFailed: true, message: "image result address is not public", summary: "上游图片成品需要公网 HTTP 或 HTTPS 链接", advice: "不含内嵌账号密码"},
		{name: "explicit content rejection is distinguished from unknown", code: "upstream_failed", publicCode: 610, message: "The request violates content policies", summary: "上游因内容规则拒绝了本次请求", advice: "提示词和参考素材"},
		{name: "output policy rejection with typographic apostrophe", code: "upstream_failed", publicCode: 610, message: "We’re so sorry, but the image we created may violate our content policies. If you think we got it wrong, please retry or edit your prompt.", summary: "上游因内容规则拒绝了本次请求", advice: "提示词和参考素材"},
		{name: "input policy rejection with ASCII apostrophe", code: "upstream_failed", publicCode: 610, message: "We're so sorry, but the prompt may violate our content policies. If you think we got it wrong, please retry or edit your prompt.", summary: "上游因内容规则拒绝了本次请求", advice: "提示词和参考素材"},
		{name: "quoted policy phrase does not classify prompt text", code: "upstream_failed", publicCode: 610, message: "Invalid request: prompt contains content policies", summary: "上游拒绝了请求，具体原因尚未确认", advice: "核查请求格式"},
		{name: "unconfirmed rejection stays conservative", code: "upstream_failed", publicCode: 610, message: "Request contains an invalid argument.", summary: "上游拒绝了请求，具体原因尚未确认", advice: "核查请求格式"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: tc.code, PublicErrorCode: tc.publicCode, ErrorMessage: tc.message}
			if tc.storageFailed {
				task.Status, task.UpstreamSucceededAt = model.ImageTaskStorageFailed, 100
			}
			original := task
			notice := ImageTaskFailureNotice(task)
			assert.Equal(t, tc.summary, notice.SummaryText())
			if tc.code == "upstream_image_reference_incompatible" || tc.code == "image_reference_accounts_exhausted" {
				assert.NotContains(t, notice.SummaryText(), "尺寸")
				assert.NotContains(t, notice.SummaryText(), "分辨率")
			}
			assert.Contains(t, notice.SuggestionText(), tc.advice)
			assert.Contains(t, notice.MessageText(task.ErrorMessage), tc.summary+"\n处理建议：")
			assert.Contains(t, notice.MessageText(task.ErrorMessage), "\n原始错误："+tc.message)
			assert.NotEmpty(t, notice.Summary, "the translated UI still needs its English key")
			assert.False(t, notice.Retryable)
			assert.Equal(t, original, task, "historical diagnostic projection must remain read-only")
		})
	}
}

func TestAsyncImageFailureNoticeCompatibility(t *testing.T) {
	const raw = "No eligible upstream image provider supports the requested image size or resolution tier. Adjust size/resolution or select a compatible route. Bearer private-key https://signed.example/image?token=private"
	const summary = "The selected upstream route does not support the requested image size or resolution"
	for _, tc := range []struct {
		name       string
		status     string
		code       string
		publicCode int
		action     string
		reason     string
		upstreamID string
		successAt  int64
		nextAt     int64
		wantKey    string
		wantText   string
		wantAdvice string
		retryable  bool
	}{
		{name: "historical rejection explains why no retry occurred", status: model.ImageTaskFailed, code: "upstream_failed", publicCode: 610, action: "stop", reason: "unknown_error", wantKey: summary, wantText: "当前上游线路不支持本次请求的图片尺寸或分辨率档位。", wantAdvice: "本任务在上游拒绝后已停止，没有安排自动换号。请管理员检查支持该尺寸或分辨率的线路及账号，确认可用后再提交。"},
		{name: "scheduled failover preserves dimensions", status: model.ImageTaskQueued, code: "upstream_image_route_incompatible", publicCode: 603, action: "switch_account", reason: "incompatible_image_route", nextAt: 100, wantKey: summary, wantText: "当前上游线路不支持本次请求的图片尺寸或分辨率档位。", wantAdvice: "本任务已安排在重试限额内换号重试，并跳过不兼容账号；保留原图片尺寸和分辨率，不自动降低画质。", retryable: true},
		{name: "exhausted compatible accounts", status: model.ImageTaskFailed, code: "image_compatible_accounts_exhausted", publicCode: 603, action: "stop", reason: "no_compatible_account", wantKey: "No other eligible image account supports the requested size or resolution", wantText: "当前没有其他可用上游账号支持本次请求的图片尺寸或分辨率，已停止自动重试。", wantAdvice: "请管理员添加或启用支持该尺寸或分辨率的账号；也可自行选择受支持的尺寸或分辨率后新建任务。"},
		{name: "compatibility budget exhausted", status: model.ImageTaskFailed, code: "upstream_image_route_incompatible", publicCode: 603, action: "stop", reason: "compatibility_retry_budget_exhausted", wantKey: summary, wantText: "当前上游线路不支持本次请求的图片尺寸或分辨率档位。", wantAdvice: "自动重试次数已达到配置的预算上限，已停止继续提交。请管理员检查兼容线路和重试设置后再新建任务。"},
		{name: "total budget exhausted", status: model.ImageTaskFailed, code: "upstream_image_route_incompatible", publicCode: 603, action: "stop", reason: "total_retry_budget_exhausted", wantKey: summary, wantText: "当前上游线路不支持本次请求的图片尺寸或分辨率档位。", wantAdvice: "自动重试次数已达到配置的预算上限，已停止继续提交。请管理员检查兼容线路和重试设置后再新建任务。"},
		{name: "deadline prevents another submission", status: model.ImageTaskExpired, code: "execution_deadline", publicCode: 608, action: "stop", reason: "execution_deadline", wantKey: summary, wantText: "当前上游线路不支持本次请求的图片尺寸或分辨率档位。", wantAdvice: "任务已达到执行截止时间，已停止继续提交。请管理员检查兼容线路，确认后再新建任务。"},
		{name: "old size rejection cannot override unknown execution", status: model.ImageTaskExecutionUnknown, code: "upstream_transport_disconnected", publicCode: 608, action: "reconcile_unknown", reason: "execution_unknown", wantKey: "Upstream connection closed before the result was confirmed", wantText: "上游连接提前断开，生成结果未确认", wantAdvice: "管理员核查上游结果和计费前，请勿再次提交。"},
		{name: "known job continues polling without another generation", status: model.ImageTaskInvoking, code: "upstream_failed", publicCode: 610, action: "poll_same_job", reason: "accepted_job", upstreamID: "accepted-job", nextAt: 100, wantKey: summary, wantText: "当前上游线路不支持本次请求的图片尺寸或分辨率档位。", wantAdvice: "将继续查询原上游任务，不会提交新的生成请求。", retryable: true},
		{name: "accepted terminal job never promises another submission", status: model.ImageTaskFailed, code: "upstream_job_failed", publicCode: 603, action: "stop", upstreamID: "accepted-job", wantKey: summary, wantText: "当前上游线路不支持本次请求的图片尺寸或分辨率档位。", wantAdvice: "管理员核查上游结果和计费前，请勿再次提交。"},
		{name: "saved output never becomes size failover", status: model.ImageTaskStorageFailed, code: "upstream_image_route_incompatible", publicCode: 609, action: "manual_recovery", successAt: 90, wantKey: "Image post-processing needs attention", wantText: "图片后处理需要检查", wantAdvice: "请检查存储或计费恢复状态，不要重复生成。"},
		{name: "safety review cannot be relabeled as compatibility", status: model.ImageTaskFailed, code: "upstream_image_route_incompatible", publicCode: 601, action: "stop", wantKey: "Upstream safety review did not pass", wantText: "上游安全审核未通过", wantAdvice: "请查看上游说明；若审核失败不符合预期，请联系服务提供方。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history, err := common.Marshal([]ImageChannelAttempt{{ChannelId: 4, Dispatched: true, FinishedAt: 50, HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported", ErrorMessage: raw}})
			require.NoError(t, err)
			decision, err := common.Marshal(ImageRetryDecision{Version: 1, Action: tc.action, Reason: tc.reason, Stage: "submit"})
			require.NoError(t, err)
			task := model.AsyncImageTask{Status: tc.status, ErrorCode: tc.code, PublicErrorCode: tc.publicCode, ErrorMessage: raw, Attempts: string(history), RetryDecision: string(decision), UpstreamTaskId: tc.upstreamID, UpstreamSucceededAt: tc.successAt, NextAttemptAt: tc.nextAt}
			original := task
			notice := ImageTaskFailureNotice(task)
			assert.Equal(t, tc.wantKey, notice.Summary)
			assert.Equal(t, tc.wantAdvice, notice.SuggestionText())
			assert.Equal(t, tc.retryable, notice.Retryable)
			if tc.wantText != "" {
				assert.Equal(t, tc.wantText, notice.SummaryText())
				assert.Contains(t, notice.MessageText(raw), tc.wantText+"\n处理建议："+tc.wantAdvice+"\n原始错误：")
			} else {
				assert.Empty(t, notice.SummaryZh)
				assert.Equal(t, tc.wantKey, notice.SummaryText())
			}
			assert.Contains(t, notice.MessageText(raw), "No eligible upstream image provider")
			assert.NotContains(t, notice.MessageText(raw), "private-key")
			assert.NotContains(t, notice.MessageText(raw), "signed.example")
			assert.Equal(t, original, task, "readable explanations cannot alter historical retry evidence")
		})
	}
	notice := ImageTaskFailureNotice(model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_image_route_incompatible", PublicErrorCode: 603})
	message := notice.MessageText(raw + " password=private-password " + strings.Repeat("x", common.LocalLogContentLimit))
	assert.LessOrEqual(t, len([]rune(message)), common.LocalLogContentLimit)
	assert.True(t, strings.HasPrefix(message, "当前上游线路不支持本次请求的图片尺寸或分辨率档位。\n处理建议："))
	assert.NotContains(t, message, "private-key")
	assert.NotContains(t, message, "private-password")
}

func TestAsyncImageTransportFailureKeepsSafeEOFDiagnostics(t *testing.T) {
	testCases := []struct {
		name            string
		cause           error
		responseInvalid bool
		knownJob        bool
		internalCode    string
		diagnostic      string
	}{
		{name: "EOF", cause: io.EOF, internalCode: "upstream_transport_disconnected", diagnostic: " (EOF)"},
		{name: "unexpected EOF", cause: io.ErrUnexpectedEOF, internalCode: "upstream_transport_disconnected", diagnostic: " (unexpected EOF)"},
		{name: "truncated response", cause: io.ErrUnexpectedEOF, responseInvalid: true, internalCode: "upstream_response_invalid", diagnostic: " (unexpected EOF)"},
		{name: "known job EOF", cause: io.EOF, knownJob: true, internalCode: "upstream_transport_disconnected", diagnostic: " (EOF)"},
		{name: "timeout priority", cause: errors.Join(context.DeadlineExceeded, io.EOF), internalCode: "upstream_transport_timeout", diagnostic: " (EOF)"},
		{name: "response classification priority", cause: context.DeadlineExceeded, responseInvalid: true, internalCode: "upstream_response_invalid"},
		{name: "canceled request", cause: context.Canceled, internalCode: "upstream_transport_canceled"},
		{name: "untyped EOF text is not an EOF sentinel", cause: errors.New("EOF"), internalCode: "upstream_transport_disconnected"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cause := &url.Error{Op: "Post", URL: "https://private-user:private-password@upstream.example/generate?api_key=private-key", Err: testCase.cause}
			wrapped := kittypes.NewError(cause, kittypes.ErrorCodeDoRequestFailed, kittypes.ErrOptionWithHideErrMsg("upstream request failed"))
			task := model.AsyncImageTask{}
			if testCase.knownJob {
				task.UpstreamTaskId = "accepted-job"
			}
			failure := AsyncImageTransportFailure(wrapped, task, testCase.responseInvalid, nil)
			assert.Equal(t, testCase.internalCode, failure.InternalCode)
			assert.Equal(t, !testCase.knownJob, failure.ExecutionUnknown)
			if testCase.knownJob {
				assert.Equal(t, 606, failure.Code)
				assert.Contains(t, failure.Message, "only the existing upstream job may be polled again")
			} else {
				assert.Equal(t, 608, failure.Code)
			}
			if testCase.diagnostic != "" {
				assert.Contains(t, failure.Message, testCase.diagnostic)
			} else {
				assert.NotContains(t, failure.Message, "EOF")
			}
			for _, sensitive := range []string{"private-user", "private-password", "upstream.example", "api_key", "private-key"} {
				assert.NotContains(t, failure.Message, sensitive)
			}
		})
	}
}

func TestAsyncImageKnownUpstreamPollReleasesLeaseAndStaysProcessing(t *testing.T) {
	ctx := context.Background()
	previousDB, previousRedis, previousType := model.DB, common.RDB, common.MainDatabaseType()
	dialector := gorm.Dialector(sqlite.Open(filepath.Join(t.TempDir(), "polling.db")))
	databaseVersionQuery := "SELECT sqlite_version()"
	if dsn := os.Getenv("IMAGE_WORKER_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_worker_test", "use the dedicated disposable image worker database")
		dialector = mysql.Open(dsn)
		databaseVersionQuery = "SELECT VERSION()"
	} else if dsn := os.Getenv("IMAGE_WORKER_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_worker_test") || strings.Contains(dsn, "/new_api_image_worker_test"), "use the dedicated disposable image worker database")
		dialector = postgres.Open(dsn)
		databaseVersionQuery = "SELECT VERSION()"
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB = db
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	common.RDB = client
	t.Setenv("ASYNC_IMAGE_REDIS_PREFIX", "image-poll-test")
	t.Cleanup(func() {
		model.DB, common.RDB = previousDB, previousRedis
		common.SetMainDatabaseType(previousType)
		_ = client.Close()
		assert.NoError(t, db.Migrator().DropTable(&model.ImageOutbox{}, &model.AsyncImageEvent{}, &model.AsyncImageTask{}))
		sqlDB, openErr := db.DB()
		if openErr == nil {
			_ = sqlDB.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.MediaRetryPolicyVersion{}, &model.MediaRetryEvent{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.ImageOutbox{}, &model.AsyncImageBill{}))
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.MediaRetryPolicyVersion{}, &model.MediaRetryEvent{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.ImageOutbox{}, &model.AsyncImageBill{}))
	var databaseVersion string
	require.NoError(t, db.Raw(databaseVersionQuery).Scan(&databaseVersion).Error)
	t.Logf("Database version: %s", databaseVersion)

	now := time.Now().Unix()
	task := model.AsyncImageTask{
		TaskId:          "asyncimg_known_upstream_poll",
		Status:          model.ImageTaskInvoking,
		Version:         1,
		UpstreamTaskId:  "upstream-job-1",
		ChannelId:       7,
		DispatchedAt:    now - 5,
		StartedAt:       now - 5,
		NextAttemptAt:   now,
		LeaseToken:      "active-worker",
		LeaseExpiresAt:  now + 120,
		CreatedAt:       now - 5,
		ErrorCode:       "upstream_poll_failed",
		ErrorMessage:    "Temporary upstream failure",
		PublicErrorCode: 606,
	}
	require.NoError(t, db.Create(&task).Error)
	due := now + 10
	require.NoError(t, model.ScheduleAsyncImagePoll(ctx, task, due, "upstream_pending", ""))

	var scheduled model.AsyncImageTask
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&scheduled).Error)
	assert.Equal(t, model.ImageTaskInvoking, scheduled.Status)
	assert.Equal(t, model.ImageTaskInvoking, scheduled.DisplayStatus(), "an accepted upstream job is processing, not waiting for generation capacity")
	assert.Empty(t, scheduled.LeaseToken)
	assert.Zero(t, scheduled.LeaseExpiresAt, "the completed worker turn must not block the next poll for the full lease TTL")
	assert.Empty(t, scheduled.ErrorCode, "a healthy provider poll clears the current error while preserving history")
	assert.Empty(t, scheduled.ErrorMessage)
	assert.Zero(t, scheduled.PublicErrorCode)
	assert.Equal(t, task.ChannelId, scheduled.ChannelId)
	assert.Equal(t, task.DispatchedAt, scheduled.DispatchedAt)
	scheduledVersion := scheduled.Version
	require.NoError(t, model.RecoverAsyncImageTasks(ctx, 100, 1200, 0))
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&scheduled).Error)
	assert.Equal(t, scheduledVersion, scheduled.Version, "an intentionally idle poll must not be treated as a crashed invocation")
	assert.Equal(t, due, scheduled.NextAttemptAt)

	var command model.ImageOutbox
	require.NoError(t, db.Where("aggregate_id = ? AND kind = ?", task.TaskId, "execute").Take(&command).Error)
	assert.Equal(t, due, command.NextAttemptAt, "the outbox must not deliver a delayed poll before the task is due")
	require.NoError(t, deliverAsyncImageOutbox(ctx))
	count, err := client.ZCard(ctx, ImageRedisKey("queue")).Result()
	require.NoError(t, err)
	assert.Zero(t, count)

	require.NoError(t, db.Model(&model.ImageOutbox{}).Where("id = ?", command.Id).Update("next_attempt_at", now).Error)
	require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Update("next_attempt_at", now).Error)
	require.NoError(t, deliverAsyncImageOutbox(ctx))
	score, err := client.ZScore(ctx, ImageRedisKey("queue"), task.TaskId).Result()
	require.NoError(t, err)
	assert.Equal(t, float64(now), score)
	require.NoError(t, db.Where("id = ?", command.Id).Take(&command).Error)
	assert.Equal(t, "delivered", command.Status)

	claimed, err := model.ClaimAsyncImageTask(ctx, task.TaskId, "poll-worker", 120)
	require.NoError(t, err)
	assert.Equal(t, model.ImageTaskInvoking, claimed.Status)
	assert.Equal(t, task.ChannelId, claimed.ChannelId, "polling must retain the frozen upstream channel")
	assert.Equal(t, task.DispatchedAt, claimed.DispatchedAt, "polling must not look like a fresh generation dispatch")
	require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Update("lease_expires_at", now-1).Error)
	require.NoError(t, model.RecoverAsyncImageTasks(ctx, 100, 1200, 0))
	var recovered model.AsyncImageTask
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&recovered).Error)
	assert.Equal(t, model.ImageTaskInvoking, recovered.Status)
	assert.Empty(t, recovered.LeaseToken)
	assert.Zero(t, recovered.LeaseExpiresAt)

	retryTask, err := model.ClaimAsyncImageTask(ctx, task.TaskId, "storage-retry-worker", 120)
	require.NoError(t, err)
	cfg := DefaultImageRuntimeConfig()
	cfg.TotalRetries = 1
	cfg.TransientRetries = 1
	cfg.TransientRetryBase = 1
	cfg.TransientRetryMax = 1
	cfg.RetryJitter = 0
	require.NoError(t, failAsyncImageInvocation(ctx, retryTask, &AsyncImageFailure{Code: 606, InternalCode: "output_persist_failed", Message: "Upstream output could not be durably persisted"}, cfg))
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&recovered).Error)
	assert.Equal(t, model.ImageTaskInvoking, recovered.Status)
	assert.Equal(t, "upstream-job-1", recovered.UpstreamTaskId)
	assert.Equal(t, 7, recovered.ChannelId)
	assert.Equal(t, 1, recovered.TransientRetryCount)
	assert.Zero(t, recovered.RetryCount, "polling failures do not consume the submission budget")
}

func TestAsyncImageWorkerTerminalFailuresPreserveReplayBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failure      AsyncImageFailure
		billStatus   string
		wantStatus   string
		wantBill     string
		pollFailures int
		mixed        bool
		resultEvent  string
		noRetries    bool
		expired      bool
		synchronous  bool
	}{
		{name: "terminal connection failure reuses its hold", failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", UpstreamTerminal: true, RetrySameChannel: true}, billStatus: "reserved", wantStatus: model.ImageTaskQueued, wantBill: "reserved"},
		{name: "terminal connection failure cannot reuse a refunded hold", failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", UpstreamTerminal: true, RetrySameChannel: true}, billStatus: "refunded", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "terminal connection retry cannot replace output", resultEvent: "output_received", failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", UpstreamTerminal: true, RetrySameChannel: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "terminal connection retry obeys total budget", noRetries: true, failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", UpstreamTerminal: true, RetrySameChannel: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "terminal connection retry obeys deadline", expired: true, failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", UpstreamTerminal: true, RetrySameChannel: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "explicit native creation refusal reuses the hold", synchronous: true, mixed: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 500, SubmissionRejected: true}, billStatus: "reserved", wantStatus: model.ImageTaskQueued, wantBill: "reserved"},
		{name: "native creation refusal cannot reuse a refunded hold", synchronous: true, mixed: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 500, SubmissionRejected: true}, billStatus: "refunded", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "native creation refusal obeys total retry budget", synchronous: true, mixed: true, noRetries: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 500, SubmissionRejected: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "native creation refusal obeys deadline", synchronous: true, mixed: true, expired: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 500, SubmissionRejected: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "native creation refusal cannot replace output", synchronous: true, mixed: true, resultEvent: "output_received", failure: AsyncImageFailure{Code: 606, HTTPStatus: 500, SubmissionRejected: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "creation rejection flag cannot replace an accepted job", mixed: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 500, SubmissionRejected: true}, billStatus: "reserved", wantStatus: model.ImageTaskInvoking, wantBill: "reserved"},
		{name: "confirmed generation timeout", failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", UpstreamTerminal: true}, billStatus: "reserved", wantStatus: model.ImageTaskQueued, wantBill: "reserved"},
		{name: "policy rejection is terminal", failure: AsyncImageFailure{Code: 601, InternalCode: "upstream_job_failed", UpstreamTerminal: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "poll interruption stays with the existing job", failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_poll_failed"}, billStatus: "reserved", wantStatus: model.ImageTaskInvoking, wantBill: "reserved"},
		{name: "consecutive poll errors do not prove a failed generation", failure: AsyncImageFailure{Code: 605, InternalCode: "upstream_failed"}, billStatus: "reserved", wantStatus: model.ImageTaskInvoking, wantBill: "reserved", pollFailures: 10},
		{name: "poll deadline retains the accepted hold", failure: AsyncImageFailure{Code: 608, InternalCode: "execution_deadline"}, billStatus: "reserved", wantStatus: model.ImageTaskExecutionUnknown, wantBill: "reserved"},
		{name: "unrecoverable query rejection requires reconciliation", failure: AsyncImageFailure{Code: 610, HTTPStatus: http.StatusForbidden}, billStatus: "reserved", wantStatus: model.ImageTaskExecutionUnknown, wantBill: "reserved"},
		{name: "unconfirmed reference diagnostic cannot schedule another submission", synchronous: true, failure: AsyncImageFailure{Code: 610, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", Message: "Only a specific YouTube video URL is supported"}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "unknown execution retains its hold", failure: AsyncImageFailure{Code: 608, ExecutionUnknown: true}, billStatus: "reserved", wantStatus: model.ImageTaskExecutionUnknown, wantBill: "reserved"},
		{name: "compatibility rejection cannot replace an accepted job", failure: AsyncImageFailure{Code: 603, InternalCode: "upstream_image_route_incompatible", HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported"}, billStatus: "reserved", wantStatus: model.ImageTaskExecutionUnknown, wantBill: "reserved"},
		{name: "terminal accepted compatibility failure cannot resubmit", failure: AsyncImageFailure{Code: 603, InternalCode: "upstream_image_route_incompatible", HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported", UpstreamTerminal: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "reference incompatibility cannot replace an accepted job", failure: AsyncImageFailure{Code: 603, InternalCode: "upstream_image_reference_incompatible", HTTPStatus: http.StatusBadRequest, ProviderCode: "400"}, billStatus: "reserved", wantStatus: model.ImageTaskExecutionUnknown, wantBill: "reserved"},
		{name: "terminal accepted reference incompatibility cannot resubmit", failure: AsyncImageFailure{Code: 603, InternalCode: "upstream_image_reference_incompatible", HTTPStatus: http.StatusBadRequest, ProviderCode: "400", UpstreamTerminal: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "a settled bill cannot fund another submission", failure: AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", UpstreamTerminal: true}, billStatus: "applied", wantStatus: model.ImageTaskFailed, wantBill: "applied"},
		{name: "mixed terminal failure cannot reuse a refunded hold", mixed: true, failure: AsyncImageFailure{Code: 602, InternalCode: "upstream_job_failed", UpstreamTerminal: true}, billStatus: "refunded", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "mixed terminal failure cannot replace received output", mixed: true, resultEvent: "upstream_result_received", failure: AsyncImageFailure{Code: 602, InternalCode: "upstream_job_failed", UpstreamTerminal: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "mixed terminal failure cannot replace checkpointed output", mixed: true, resultEvent: "output_received", failure: AsyncImageFailure{Code: 602, InternalCode: "upstream_job_failed", UpstreamTerminal: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "mixed terminal failure obeys the total retry budget", mixed: true, noRetries: true, failure: AsyncImageFailure{Code: 602, InternalCode: "upstream_job_failed", UpstreamTerminal: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "mixed terminal failure cannot extend its deadline", mixed: true, expired: true, failure: AsyncImageFailure{Code: 602, InternalCode: "upstream_job_failed", UpstreamTerminal: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "synchronous response cannot reuse a refunded hold", mixed: true, synchronous: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 502, SynchronousRetryableResponse: true}, billStatus: "refunded", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "synchronous response obeys the total budget", mixed: true, synchronous: true, noRetries: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 502, SynchronousRetryableResponse: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "synchronous response obeys the deadline", mixed: true, synchronous: true, expired: true, failure: AsyncImageFailure{Code: 606, HTTPStatus: 502, SynchronousRetryableResponse: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
		{name: "synchronous response cannot replace received output", mixed: true, synchronous: true, resultEvent: "output_received", failure: AsyncImageFailure{Code: 606, HTTPStatus: 502, SynchronousRetryableResponse: true}, billStatus: "reserved", wantStatus: model.ImageTaskFailed, wantBill: "refunded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, _ := asyncImageWorkerFixture(t)
			if tc.mixed {
				request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: "mixed-terminal-binding", PoolMode: "resolution"}
				encoded, err := common.Marshal(request)
				require.NoError(t, err)
				task.RequestCipher, err = EncryptImagePayload(encoded, "task:"+task.TaskId)
				require.NoError(t, err)
				require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
			}
			if tc.resultEvent != "" {
				require.NoError(t, db.Create(&model.AsyncImageEvent{TaskId: task.TaskId, EventKey: "accepted-output", EventType: tc.resultEvent}).Error)
			}
			task.UpstreamTaskId, task.DispatchedAt = "original-provider-job", time.Now().Unix()-1
			if tc.synchronous {
				task.UpstreamTaskId = ""
			}
			task.TransientRetryCount = tc.pollFailures
			if tc.wantStatus == model.ImageTaskInvoking || tc.noRetries {
				cfg.TotalRetries = 0
			}
			if tc.name == "poll deadline retains the accepted hold" || tc.expired {
				task.StartedAt = time.Now().Unix() - int64(cfg.ExecutionTimeout) - 1
			}
			attempts, err := common.Marshal([]ImageChannelAttempt{{ChannelId: task.ChannelId, KeyFingerprint: "original-account", StartedAt: task.DispatchedAt, Dispatched: true}})
			require.NoError(t, err)
			task.Attempts = string(attempts)
			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(map[string]any{"upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt, "attempts": task.Attempts, "transient_retry_count": task.TransientRetryCount, "started_at": task.StartedAt}).Error)
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", task.UserId).Update("quota", 900).Error)
			require.NoError(t, db.Model(&model.Token{}).Where("id = ?", task.TokenId).Updates(map[string]any{"remain_quota": 900, "used_quota": 100}).Error)
			bill := model.AsyncImageBill{TaskId: task.TaskId, UserId: task.UserId, TokenId: task.TokenId, ReservedAt: time.Now().Unix(), ReservedQuota: 100, ReservedTokenQuota: 100, FundingSource: "wallet", Status: tc.billStatus}
			require.NoError(t, db.Create(&bill).Error)
			if tc.name == "poll deadline retains the accepted hold" {
				calls := 0
				ExecuteAsyncImageFunc = func(context.Context, model.AsyncImageTask, AsyncImageRequest, *model.Channel, ImageRuntimeConfig, func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
					calls++
					return nil, model.AsyncImageBill{}, errors.New("expired polling must not execute")
				}
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				assert.Zero(t, calls)
			} else {
				require.NoError(t, failAsyncImageInvocation(t.Context(), task, &tc.failure, cfg))
			}
			var saved model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, tc.wantStatus, saved.Status)
			assert.Equal(t, tc.wantBill, bill.Status)
			assert.Equal(t, 100, bill.ReservedQuota)
			assert.Equal(t, task.StartedAt, saved.StartedAt, "another account does not extend the execution deadline")
			if saved.Status == model.ImageTaskQueued {
				assert.Empty(t, saved.UpstreamTaskId)
				assert.Zero(t, saved.ChannelId)
				assert.Zero(t, saved.DispatchedAt)
				assert.Empty(t, saved.SelectedChannelCipher)
				assert.Equal(t, task.RequestCipher, saved.RequestCipher, "the original request and frozen price survive")
				assert.Equal(t, 1, saved.RetryCount)
			} else {
				assert.Equal(t, task.UpstreamTaskId, saved.UpstreamTaskId)
				assert.Zero(t, saved.RetryCount)
			}
			var history []ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(saved.Attempts, &history))
			require.Len(t, history, 1)
			assert.Equal(t, task.UpstreamTaskId, history[0].UpstreamTaskID, "the previous provider job remains auditable")
			if saved.Status == model.ImageTaskExecutionUnknown {
				_, err := model.ClaimAsyncImageTask(t.Context(), task.TaskId, "another-worker", cfg.WorkerLease)
				assert.ErrorIs(t, err, model.ErrImageConflict)
			}
			if saved.Status == model.ImageTaskInvoking {
				assert.Equal(t, min(tc.pollFailures+1, cfg.TransientRetries+1), saved.TransientRetryCount, "polling backoff saturates without exhausting generation retries")
				require.NoError(t, db.Model(&saved).Update("next_attempt_at", time.Now().Unix()).Error)
				saved, err = model.ClaimAsyncImageTask(t.Context(), saved.TaskId, "next-poll", cfg.WorkerLease)
				require.NoError(t, err)
				require.NoError(t, model.ScheduleAsyncImagePoll(t.Context(), saved, time.Now().Unix()+10, "upstream_pending", ""))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
				assert.Zero(t, saved.TransientRetryCount, "a valid pending response resets consecutive polling failures")
			}
		})
	}
}

func TestAsyncImageWorkerInvocationSlotsRemainExclusiveAfterRenewal(t *testing.T) {
	_, task, _, cfg, _ := asyncImageWorkerFixture(t)
	now := time.Now().Unix()
	keys := []string{ImageRedisKey("invoke-slots"), ImageChannelConcurrencyKey(task.ChannelId)}
	for _, key := range keys {
		acquired, err := imageInvocationAcquire.Run(t.Context(), common.RDB, []string{key}, now, now+10, 1, "active-worker", 60).Int()
		require.NoError(t, err)
		require.Equal(t, 1, acquired)
	}
	retained, err := imageInvocationRenew.Run(t.Context(), common.RDB, keys, "active-worker", now+60, 60).Int()
	require.NoError(t, err)
	require.Equal(t, 1, retained)
	for _, key := range keys {
		acquired, err := imageInvocationAcquire.Run(t.Context(), common.RDB, []string{key}, now+11, now+60, 1, "competing-worker", 60).Int()
		require.NoError(t, err)
		assert.Zero(t, acquired, "renewed upstream work still occupies both capacity limits")
	}
	require.NoError(t, common.RDB.Del(t.Context(), keys[1]).Err())
	retained, err = imageInvocationRenew.Run(t.Context(), common.RDB, keys, "active-worker", now+120, cfg.WorkerLease).Int()
	require.NoError(t, err)
	assert.Zero(t, retained, "losing either capacity slot invalidates the existing ownership")
	remaining, err := common.RDB.Exists(t.Context(), keys[1]).Result()
	require.NoError(t, err)
	assert.Zero(t, remaining, "renewal never recreates a lost slot")
}

func TestAsyncImageWorkerCompletionRecoveryUsesLocalBudgets(t *testing.T) {
	for _, tc := range []struct {
		name             string
		failure          AsyncImageFailure
		paused           string
		noAutomaticRetry bool
		requeryUsage     bool
	}{
		{name: "download", failure: AsyncImageFailure{Code: 606, InternalCode: "result_download_failed"}, paused: model.ImageTaskStorageFailed},
		{name: "billing", failure: AsyncImageFailure{Code: 606, InternalCode: "bill_preparation_failed"}, paused: model.ImageTaskBillingFailed},
		{name: "saved output timeout", failure: AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout"}, paused: model.ImageTaskStorageFailed},
		{name: "synchronous response after output stays local", failure: AsyncImageFailure{Code: 606, HTTPStatus: 502, SynchronousRetryableResponse: true}, paused: model.ImageTaskStorageFailed},
		{name: "size rejection after output acceptance remains local", failure: AsyncImageFailure{Code: 603, InternalCode: "upstream_image_route_incompatible", HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported"}, paused: model.ImageTaskStorageFailed},
		{name: "reference rejection after output acceptance remains local", failure: AsyncImageFailure{Code: 603, InternalCode: "upstream_image_reference_incompatible", HTTPStatus: http.StatusBadRequest, ProviderCode: "400"}, paused: model.ImageTaskStorageFailed},
		{name: "invalid output", failure: AsyncImageFailure{Code: 607, InternalCode: "output_parse_failed"}, paused: model.ImageTaskStorageFailed, noAutomaticRetry: true},
		{name: "missing checkpoint", failure: AsyncImageFailure{Code: 607, InternalCode: "completion_checkpoint_invalid"}, paused: model.ImageTaskStorageFailed, noAutomaticRetry: true},
		{name: "missing usage re-queries the same job", failure: AsyncImageFailure{Code: 606, InternalCode: "billing_usage_missing"}, paused: model.ImageTaskBillingFailed, requeryUsage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, _ := asyncImageWorkerFixture(t)
			cfg.TotalRetries, cfg.StorageRetries, cfg.BillingRetries, cfg.RetryBackoff = 0, 1, 1, 1
			task.StartedAt, task.DispatchedAt = time.Now().Unix()-int64(cfg.ExecutionTimeout)-60, time.Now().Unix()-5
			if tc.requeryUsage {
				task.UpstreamTaskId = "accepted-job-with-missing-usage"
			}
			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(map[string]any{"started_at": task.StartedAt, "dispatched_at": task.DispatchedAt, "upstream_task_id": task.UpstreamTaskId}).Error)
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", task.UserId).Update("quota", 900).Error)
			require.NoError(t, db.Model(&model.Token{}).Where("id = ?", task.TokenId).Updates(map[string]any{"remain_quota": 900, "used_quota": 100}).Error)
			require.NoError(t, db.Create(&model.AsyncImageBill{TaskId: task.TaskId, UserId: task.UserId, TokenId: task.TokenId, ReservedAt: time.Now().Unix(), ReservedQuota: 100, ReservedTokenQuota: 100, FundingSource: "wallet", Status: "reserved"}).Error)
			if tc.name == "missing checkpoint" {
				task.UpstreamSucceededAt = time.Now().Unix()
				require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Update("upstream_succeeded_at", task.UpstreamSucceededAt).Error)
			} else {
				require.NoError(t, PersistAsyncImageCompletion(t.Context(), &task, request, AsyncImageCompletion{Body: []byte(`{"data":[]}`), Usage: &dto.Usage{}, Billing: *request.Billing}))
			}
			require.NoError(t, db.Model(&model.ImageGroupPolicy{}).Where(map[string]any{"group": "default"}).Update("async_enabled", false).Error)
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{"status": common.ChannelStatusManuallyDisabled, "key": "replacement-key"}).Error)
			cfg.AsyncEnabled = false
			calls := 0
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				if tc.requeryUsage && calls > 1 {
					assert.Nil(t, outbound.Completion, "cached missing usage is replaced by another query")
					assert.Equal(t, task.UpstreamTaskId, current.UpstreamTaskId)
					assert.Equal(t, request.Billing, outbound.Billing)
					deadline, bounded := ctx.Deadline()
					require.True(t, bounded, "a completed-job usage query still has a per-attempt deadline")
					assert.LessOrEqual(t, time.Until(deadline), time.Duration(cfg.AttemptTimeout)*time.Second)
				} else {
					require.NotNil(t, outbound.Completion)
				}
				require.NotNil(t, outbound.Reservation)
				assert.Equal(t, "upstream-key-a", channel.Key)
				assert.Equal(t, task.UpstreamSucceededAt, current.UpstreamSucceededAt)
				assert.NoError(t, ctx.Err(), "the generation deadline does not expire a saved completion")
				require.NotNil(t, outbound.PostprocessContext)
				assert.NoError(t, outbound.PostprocessContext.Err())
				assert.ErrorIs(t, beforeInvoke(), model.ErrImageConflict, "completion recovery cannot dispatch another generation")
				return nil, model.AsyncImageBill{}, &tc.failure
			}
			invocationStarted := time.Now().Unix()
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			var saved model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			if tc.noAutomaticRetry {
				assert.Equal(t, tc.paused, saved.Status)
				assert.Zero(t, saved.NextAttemptAt, "unusable outputs are not mechanically retried")
				assert.NotEmpty(t, saved.RequestCipher, "accepted output evidence survives validation failures")
				var bill model.AsyncImageBill
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
				assert.Equal(t, "reserved", bill.Status)
				if tc.name == "missing checkpoint" {
					assert.Zero(t, calls, "a marker without evidence never permits a fresh submission")
				} else {
					assert.Equal(t, 1, calls)
				}
				return
			}
			assert.Equal(t, model.ImageTaskInvoking, saved.Status)
			assert.Zero(t, saved.RetryCount)
			assert.Greater(t, saved.NextAttemptAt, invocationStarted)
			assert.LessOrEqual(t, saved.NextAttemptAt, time.Now().Unix()+int64(cfg.RetryBackoff))
			assert.NotEmpty(t, saved.RequestCipher)
			if tc.requeryUsage {
				data, err := DecryptImagePayload(saved.RequestCipher, "task:"+saved.TaskId)
				require.NoError(t, err)
				var savedRequest AsyncImageRequest
				require.NoError(t, common.Unmarshal(data, &savedRequest))
				assert.Nil(t, savedRequest.Completion)
				assert.Equal(t, request.Billing, savedRequest.Billing)
				assert.Equal(t, task.UpstreamSucceededAt, saved.UpstreamSucceededAt)
				assert.Equal(t, task.UpstreamTaskId, saved.UpstreamTaskId)
			}
			require.NoError(t, db.Model(&saved).Update("next_attempt_at", time.Now().Unix()).Error)
			var err error
			saved, err = model.ClaimAsyncImageTask(t.Context(), saved.TaskId, "local-completion-worker", cfg.WorkerLease)
			require.NoError(t, err)
			require.NoError(t, invokeAsyncImageTask(t.Context(), &saved, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			assert.Equal(t, tc.paused, saved.Status)
			assert.Zero(t, saved.NextAttemptAt)
			assert.NotEmpty(t, saved.RequestCipher)
			assert.Equal(t, task.ChannelId, saved.ChannelId)
			assert.Equal(t, task.StartedAt, saved.StartedAt)
			assert.Equal(t, 2, calls)
			var bill model.AsyncImageBill
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, "reserved", bill.Status, "local recovery keeps the original hold")
			require.NoError(t, model.ResumeAsyncImageTask(t.Context(), saved))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
			assert.Equal(t, model.ImageTaskInvoking, saved.Status, "administrator recovery resumes the completion phase")
			assert.Zero(t, saved.StorageRetryCount)
			assert.Zero(t, saved.BillingRetryCount)
		})
	}
}

func TestAsyncImageWorkerExhaustedSelectionRetainsAccountHistory(t *testing.T) {
	db, task, _, cfg, alternate := asyncImageWorkerFixture(t)
	cfg.CapacityRetries = 1
	finished := ImageChannelAttempt{ChannelId: task.ChannelId, KeyFingerprint: ImageIdentityHash("image-account", strconv.Itoa(task.ChannelId), "upstream-key-a"), Dispatched: true, FinishedAt: time.Now().Unix(), Code: 606, HTTPStatus: http.StatusServiceUnavailable}
	encoded, err := common.Marshal([]ImageChannelAttempt{finished})
	require.NoError(t, err)
	task.ChannelId, task.DispatchedAt, task.Attempts = 0, 0, string(encoded)
	require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(map[string]any{"channel_id": 0, "dispatched_at": 0, "attempts": task.Attempts}).Error)
	require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
	for range cfg.FailureThreshold {
		require.NoError(t, RecordImageCircuit(t.Context(), "async", finished.ChannelId, false, cfg))
	}
	calls := 0
	ExecuteAsyncImageFunc = func(context.Context, model.AsyncImageTask, AsyncImageRequest, *model.Channel, ImageRuntimeConfig, func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
		calls++
		return nil, model.AsyncImageBill{}, errors.New("exhausted selection must not execute")
	}
	require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
	assert.Equal(t, model.ImageTaskQueued, task.Status)
	assert.Equal(t, 1, task.CapacityRetryCount)
	assert.Equal(t, string(encoded), task.Attempts, "capacity failures do not overwrite the completed account failure")
	require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
	task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "capacity-retry", cfg.WorkerLease)
	require.NoError(t, err)
	require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
	assert.Equal(t, model.ImageTaskFailed, task.Status, "no-account waiting remains bounded")
	assert.Equal(t, string(encoded), task.Attempts)
	assert.Zero(t, calls)
}

func TestAsyncImageWorkerTimeoutAccountSwitch(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           string
		timeoutRetries int
		totalRetries   int
		mixed          bool
		wantCalls      int
		wantRetries    int
		wantError      string
	}{
		{name: "wrapped timeout then success", timeoutRetries: 2, totalRetries: 16, wantCalls: 2, wantRetries: 1},
		{name: "three accounts time out", mode: "all timeout", timeoutRetries: 2, totalRetries: 16, wantCalls: 3, wantRetries: 2, wantError: "timeout_retries_exhausted"},
		{name: "no alternate account", mode: "disabled alternate", timeoutRetries: 2, totalRetries: 16, wantCalls: 1, wantRetries: 1, wantError: "timeout_accounts_exhausted"},
		{name: "copied credential is not another account", mode: "copied credential", timeoutRetries: 2, totalRetries: 16, wantCalls: 1, wantRetries: 1, wantError: "timeout_accounts_exhausted"},
		{name: "timeout retries disabled", timeoutRetries: 0, totalRetries: 16, wantCalls: 1, wantError: "timeout_retries_exhausted"},
		{name: "total retry budget exhausted first", mode: "all timeout", timeoutRetries: 2, totalRetries: 1, wantCalls: 2, wantRetries: 1, wantError: "timeout_retries_exhausted"},
		{name: "execution deadline wins", mode: "deadline", timeoutRetries: 2, totalRetries: 16, wantCalls: 1, wantError: "timeout_deadline_exhausted"},
		{name: "mixed timeout then success", mixed: true, timeoutRetries: 2, totalRetries: 16, wantCalls: 2, wantRetries: 1},
		{name: "mixed three accounts time out", mixed: true, mode: "all timeout", timeoutRetries: 2, totalRetries: 16, wantCalls: 3, wantRetries: 2, wantError: "timeout_retries_exhausted"},
		{name: "mixed copied credential is not another account", mixed: true, mode: "copied credential", timeoutRetries: 2, totalRetries: 16, wantCalls: 1, wantRetries: 1, wantError: "timeout_accounts_exhausted"},
		{name: "mixed timeout retries disabled", mixed: true, timeoutRetries: 0, totalRetries: 16, wantCalls: 1, wantError: "timeout_retries_exhausted"},
		{name: "mixed total retry budget exhausted first", mixed: true, mode: "all timeout", timeoutRetries: 2, totalRetries: 1, wantCalls: 2, wantRetries: 1, wantError: "timeout_retries_exhausted"},
		{name: "mixed execution deadline wins", mixed: true, mode: "deadline", timeoutRetries: 2, totalRetries: 16, wantCalls: 1, wantError: "timeout_deadline_exhausted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			cfg.TimeoutRetries, cfg.TotalRetries = tc.timeoutRetries, tc.totalRetries
			cfg.MixedTimeoutRetryEnabled = tc.mixed
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			switch tc.mode {
			case "all timeout":
				third := model.Channel{Key: "upstream-key-c", Status: common.ChannelStatusEnabled, Type: 1, Group: task.Group, Models: request.Model}
				require.NoError(t, db.Create(&third).Error)
				require.NoError(t, db.Create(&model.Ability{Group: task.Group, Model: request.Model, ChannelId: third.Id, Enabled: true}).Error)
			case "disabled alternate":
				require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
			case "copied credential":
				require.NoError(t, db.Model(&alternate).Update("key", "upstream-key-a").Error)
			}
			if tc.mixed {
				var policy model.ImageGroupPolicy
				require.NoError(t, db.Where("policy_key = ?", ImageIdentityHash(task.Group, "openai")).Take(&policy).Error)
				policy.Id, policy.Platform, policy.PolicyKey = 0, "mixed", ImageIdentityHash(task.Group, "mixed")
				require.NoError(t, db.Create(&policy).Error)
				request.Provider, request.PolicyPlatform, request.Resolution = "", "mixed", "2K"
				// This regression represents a mixed pool enabled before the
				// upgrade. New pools intentionally cannot inherit that exception.
				baseline, err := model.GetMediaRetryPolicy(t.Context())
				require.NoError(t, err)
				baseline.LegacyTimeoutScopeKeys = append(baseline.LegacyTimeoutScopeKeys, policy.PolicyKey)
				baselineJSON, err := common.Marshal(baseline)
				require.NoError(t, err)
				require.NoError(t, db.Model(&model.Option{}).Where(map[string]any{"key": model.MediaRetryPolicyOptionKey}).Update("value", string(baselineJSON)).Error)
				key := ImagePoolBindingKey(policy, request.Model, request.Resolution)
				request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: key, PoolMode: policy.PoolMode}
				var channels []model.Channel
				require.NoError(t, db.Order("id").Find(&channels).Error)
				for i, channel := range channels {
					weight := 0
					if i == 0 {
						weight = 1
					}
					require.NoError(t, db.Create(&model.ImageChannelPool{BindingKey: key, ChannelId: channel.Id, Priority: weight}).Error)
				}
				encoded, err := common.Marshal(request)
				require.NoError(t, err)
				task.RequestCipher, err = EncryptImagePayload(encoded, "task:"+task.TaskId)
				require.NoError(t, err)
				require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
			}
			outputEntities := []any{&model.AsyncImageStagingObject{}, &model.ImageUploadIntent{}, &model.ImageStorageObject{}, &model.AsyncImageResult{}, &model.AsyncImageUsageProjection{}}
			if tc.wantError == "" {
				require.NoError(t, db.AutoMigrate(outputEntities...))
				t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(outputEntities...)) })
			}
			originalStartedAt := task.StartedAt
			selected := make([]string, 0)
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				assert.NotContains(t, selected, channel.Key, "a task must never return to a timed-out credential")
				selected = append(selected, channel.Key)
				assert.Equal(t, request.Billing, outbound.Billing)
				assert.Equal(t, request.MixedRouting, outbound.MixedRouting)
				deadline, bounded := ctx.Deadline()
				require.True(t, bounded)
				assert.InDelta(t, 300, time.Until(deadline).Seconds(), 2)
				require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, 100, model.ImageFundingSelection{Source: "wallet"}))
				require.NoError(t, beforeInvoke())
				var user model.User
				require.NoError(t, db.First(&user, current.UserId).Error)
				assert.Equal(t, 900, user.Quota, "account switching must reuse one financial reservation")
				if len(selected) == 1 || tc.mode == "all timeout" {
					if tc.mode == "deadline" {
						require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", current.TaskId).Update("started_at", time.Now().Unix()-int64(cfg.ExecutionTimeout)-1).Error)
					}
					cause := &url.Error{Op: "Post", URL: "https://supplier.example/generate?api_key=private-token", Err: context.DeadlineExceeded}
					wrapped := kittypes.NewError(cause, kittypes.ErrorCodeDoRequestFailed, kittypes.ErrOptionWithHideErrMsg("upstream error: do request failed"))
					wrapped = kittypes.NewError(wrapped, kittypes.ErrorCodeDoRequestFailed, kittypes.ErrOptionWithHideErrMsg("safe repeated message"))
					assert.ErrorIs(t, wrapped, context.DeadlineExceeded)
					var recovered *url.Error
					require.ErrorAs(t, wrapped, &recovered)
					assert.Same(t, cause, recovered)
					assert.Equal(t, "safe repeated message", wrapped.Error())
					assert.Equal(t, "safe repeated message", wrapped.ToOpenAIError().Message)
					return nil, model.AsyncImageBill{}, wrapped
				}
				image := asyncImageBytesFixture(t)
				return &AsyncImageOutput{Images: []ImageBytes{image}}, model.AsyncImageBill{TaskId: current.TaskId, UserId: current.UserId, TokenId: current.TokenId, ChannelId: channel.Id, FundingSource: "wallet", Quota: 80, Fingerprint: "timeout-success-bill", BillingRequestId: "async-image:" + current.TaskId, LogPayload: "{}"}, nil
			}
			for range 4 {
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				if task.Status != model.ImageTaskQueued {
					break
				}
				assert.Zero(t, task.ChannelId)
				assert.Zero(t, task.DispatchedAt)
				assert.Empty(t, task.SelectedChannelCipher)
				assert.Equal(t, originalStartedAt, task.StartedAt)
				assert.GreaterOrEqual(t, task.NextAttemptAt, time.Now().Unix()+4)
				assert.LessOrEqual(t, task.NextAttemptAt, time.Now().Unix()+10)
				var decision ImageRetryDecision
				require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
				assert.Equal(t, "switch_account", decision.Action)
				assert.Equal(t, task.RetryCount, decision.Used, "the audit counts scheduled account switches")
				require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
				var err error
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, common.GetUUID(), cfg.WorkerLease)
				require.NoError(t, err)
			}
			assert.Len(t, selected, tc.wantCalls)
			assert.Equal(t, tc.wantRetries, task.RetryCount)
			var history []ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &history))
			require.Len(t, history, tc.wantCalls)
			for i, attempt := range history {
				assert.True(t, attempt.Dispatched)
				assert.True(t, attempt.RetryOnTimeout)
				assert.NotEmpty(t, attempt.CredentialFingerprint)
				assert.Equal(t, tc.wantError != "" || i == 0, attempt.TimedOut)
				assert.NotContains(t, attempt.ErrorMessage, "private-token")
			}
			if tc.wantError == "" {
				require.Equal(t, model.ImageTaskUpstreamSucceeded, task.Status)
				require.NoError(t, UploadAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				require.NoError(t, model.ApplyAsyncImageBill(t.Context(), task.TaskId, "timeout-success-bill"))
				require.NoError(t, model.ApplyAsyncImageBill(t.Context(), task.TaskId, "timeout-success-bill"))
				require.NoError(t, db.Model(&model.AsyncImageBill{}).Where("task_id = ?", task.TaskId).Update("log_status", "disabled").Error)
				require.NoError(t, model.CompleteAsyncImageTask(t.Context(), task, false))
			} else {
				assert.Equal(t, model.ImageTaskFailed, task.Status)
				assert.Equal(t, tc.wantError, task.ErrorCode)
				require.NoError(t, model.RefundAsyncImageReservation(t.Context(), task.TaskId))
			}
			var user model.User
			var token model.Token
			var bill model.AsyncImageBill
			require.NoError(t, db.First(&user, task.UserId).Error)
			require.NoError(t, db.First(&token, task.TokenId).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			var bills, refunds int64
			require.NoError(t, db.Model(&model.AsyncImageBill{}).Where("task_id = ?", task.TaskId).Count(&bills).Error)
			require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ? AND event_type = ?", task.TaskId, "reservation_refunded").Count(&refunds).Error)
			assert.EqualValues(t, 1, bills)
			cachedWallet, err := common.RDB.HGet(t.Context(), "user:"+strconv.Itoa(task.UserId), "Quota").Int()
			require.NoError(t, err)
			cachedToken, err := common.RDB.HGet(t.Context(), "token:"+common.GenerateHMAC(token.Key), "RemainQuota").Int()
			require.NoError(t, err)
			assert.Equal(t, user.Quota, cachedWallet)
			assert.Equal(t, token.RemainQuota, cachedToken)
			if tc.wantError == "" {
				assert.Equal(t, model.ImageTaskSucceeded, task.Status)
				assert.Equal(t, "applied", bill.Status)
				assert.Equal(t, 920, user.Quota)
				assert.Equal(t, 920, token.RemainQuota)
				assert.Equal(t, 80, token.UsedQuota)
				assert.Equal(t, 1, user.RequestCount)
				assert.Zero(t, refunds)
			} else {
				assert.Equal(t, "refunded", bill.Status)
				assert.Equal(t, 1000, user.Quota)
				assert.Equal(t, 1000, token.RemainQuota)
				assert.Zero(t, token.UsedQuota)
				assert.EqualValues(t, 1, refunds, "terminal retry and repeated refund must release the hold once")
			}
		})
	}
	wrapped := kittypes.NewError(context.DeadlineExceeded, kittypes.ErrorCodeDoRequestFailed, kittypes.ErrOptionWithHideErrMsg("safe error"))
	wrapped.SetMessage("replacement")
	assert.Equal(t, "replacement", wrapped.Error())
	assert.NotErrorIs(t, wrapped, context.DeadlineExceeded, "SetMessage preserves its existing cause-resetting contract")
}

func TestAsyncImageWorkerSingleAccountTransientRetriesRemainBounded(t *testing.T) {
	db, task, _, cfg, alternate := asyncImageWorkerFixture(t)
	cfg.TransientRetries = 2
	cfg.AccountCooldownSeconds = 0 // This case isolates submission retry limits.
	require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
	require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", task.TokenId).Update("unlimited_quota", true).Error)
	channelID := task.ChannelId
	calls := 0
	ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, _ AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
		calls++
		assert.Equal(t, channelID, channel.Id)
		require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, 100, model.ImageFundingSelection{Source: "wallet"}))
		require.NoError(t, beforeInvoke())
		return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 606, InternalCode: "upstream_failed", HTTPStatus: http.StatusServiceUnavailable}
	}
	for attempt := range cfg.TransientRetries + 1 {
		require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		var user model.User
		var bill model.AsyncImageBill
		require.NoError(t, db.First(&user, task.UserId).Error)
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
		if attempt < cfg.TransientRetries {
			assert.Equal(t, model.ImageTaskQueued, task.Status)
			assert.Equal(t, 900, user.Quota, "same-account retries reuse the original reservation")
			assert.Equal(t, "reserved", bill.Status)
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
			var err error
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, common.GetUUID(), cfg.WorkerLease)
			require.NoError(t, err)
		} else {
			assert.Equal(t, model.ImageTaskFailed, task.Status)
			assert.Equal(t, 1000, user.Quota)
			assert.Equal(t, "refunded", bill.Status)
		}
	}
	assert.Equal(t, cfg.TransientRetries+1, calls)
	assert.Equal(t, cfg.TransientRetries, task.RetryCount)
}

func TestAsyncImageWorkerTerminalConnectionRetryStaysOnChannel(t *testing.T) {
	db, task, _, cfg, _ := asyncImageWorkerFixture(t)
	asyncImageWorkerQuotaCacheFixture(t, task)
	cfg.TransientRetries, cfg.CircuitBreaker = 2, false
	require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
	channelID, startedAt := task.ChannelId, task.StartedAt
	fingerprint := ImageIdentityHash("image-account", strconv.Itoa(channelID), "upstream-key-a")
	submissions, polls := 0, 0
	ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, _ AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
		assert.Equal(t, channelID, channel.Id, "healthy alternate channels must not receive this retry")
		if current.UpstreamTaskId != "" {
			polls++
			assert.ErrorIs(t, beforeInvoke(), model.ErrImageConflict)
			return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", Message: "连接上游服务失败", HTTPStatus: http.StatusOK, UpstreamTerminal: true, RetrySameChannel: true}
		}
		submissions++
		require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, 100, model.ImageFundingSelection{Source: "wallet"}))
		require.NoError(t, beforeInvoke())
		require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", current.TaskId).Update("upstream_task_id", "connection-job-"+strconv.Itoa(submissions)).Error)
		return nil, model.AsyncImageBill{}, &AsyncImagePending{}
	}
	var err error
	for attempt := range cfg.TransientRetries + 1 {
		require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		require.NotEmpty(t, task.UpstreamTaskId)
		require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
		task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, common.GetUUID(), cfg.WorkerLease)
		require.NoError(t, err)
		require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		assert.Equal(t, startedAt, task.StartedAt)
		var user model.User
		var bill model.AsyncImageBill
		require.NoError(t, db.First(&user, task.UserId).Error)
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
		if attempt == cfg.TransientRetries {
			assert.Equal(t, model.ImageTaskFailed, task.Status)
			assert.Equal(t, "refunded", bill.Status)
			assert.Equal(t, 1000, user.Quota)
			break
		}
		require.Equal(t, model.ImageTaskQueued, task.Status)
		assert.Equal(t, "reserved", bill.Status)
		assert.Equal(t, 900, user.Quota, "retries retain one reservation")
		require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
		task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, common.GetUUID(), cfg.WorkerLease)
		require.NoError(t, err)
		require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		assert.Equal(t, attempt+1, submissions, "cooldown must wait on the original channel")
		assert.Equal(t, attempt+1, task.RetryCount, "cooldown does not spend generation retries")
		require.NoError(t, common.RDB.Del(t.Context(), ImageAccountCooldownKey(fingerprint)).Err())
		require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
		task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, common.GetUUID(), cfg.WorkerLease)
		require.NoError(t, err)
	}
	assert.Equal(t, cfg.TransientRetries+1, submissions)
	assert.Equal(t, cfg.TransientRetries+1, polls)
}

func TestAsyncImageWorkerCompatibilityFailover(t *testing.T) {
	const compatibilityMessage = "No eligible upstream image provider supports the requested image size or resolution tier. Adjust size/resolution or select a compatible route."
	const referenceMessage = "Provider API error: Only a specific YouTube video URL is supported (request id: upstream-reference-rejection)"
	for _, tc := range []struct {
		name       string
		mode       string
		reference  bool
		byteLimit  bool
		fileData   bool
		errorType  string
		spareKey   bool
		wantCalls  int
		wantRetry  int
		wantError  string
		wantReason string
	}{
		{name: "Gemini fileData constraint switches channel", reference: true, fileData: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini fileData constraint prefers another channel over spare key", reference: true, fileData: true, spareKey: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini fileData constraint excludes copied credentials", mode: "copied credential", reference: true, fileData: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini fileData constraint has no compatible candidate", mode: "no alternate", reference: true, fileData: true, wantCalls: 1, wantRetry: 1, wantError: "image_reference_accounts_exhausted", wantReason: "no_compatible_account"},
		{name: "Gemini fileData constraint obeys capacity budget", mode: "no capacity retry", reference: true, fileData: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "compatibility_retry_budget_exhausted"},
		{name: "Gemini fileData constraint obeys total budget", mode: "no total retry", reference: true, fileData: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "total_retry_budget_exhausted"},
		{name: "Gemini fileData constraint obeys switch budget", mode: "no account switch", reference: true, fileData: true, wantCalls: 1, wantRetry: 1, wantError: "account_switches_exhausted", wantReason: "account_switch_limit"},
		{name: "Gemini fileData constraint cannot replace unknown execution", mode: "unknown", reference: true, fileData: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "execution_unknown"},
		{name: "explicit rejection then compatible success", wantCalls: 2, wantRetry: 1},
		{name: "copied credential cannot become an alternative", mode: "copied credential", wantCalls: 2, wantRetry: 1},
		{name: "no compatible account remains", mode: "no alternate", wantCalls: 1, wantRetry: 1, wantError: "image_compatible_accounts_exhausted", wantReason: "no_compatible_account"},
		{name: "all compatible accounts reject", mode: "all reject", wantCalls: 2, wantRetry: 2, wantError: "image_compatible_accounts_exhausted", wantReason: "no_compatible_account"},
		{name: "capacity retries disabled", mode: "no capacity retry", wantCalls: 1, wantError: "upstream_image_route_incompatible", wantReason: "compatibility_retry_budget_exhausted"},
		{name: "total retries disabled", mode: "no total retry", wantCalls: 1, wantError: "upstream_image_route_incompatible", wantReason: "total_retry_budget_exhausted"},
		{name: "ordinary invalid dimensions remain terminal", mode: "invalid dimensions", wantCalls: 1, wantError: "upstream_failed", wantReason: "invalid_input"},
		{name: "safety rejection remains terminal", mode: "safety", wantCalls: 1, wantError: "upstream_failed", wantReason: "content_policy"},
		{name: "unknown execution is never resubmitted", mode: "unknown", wantCalls: 1, wantError: "upstream_image_route_incompatible", wantReason: "execution_unknown"},
		{name: "Gemini reference rejection then alternate success", reference: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini copied rejected credential is excluded", mode: "copied credential", reference: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini reference rejection has no alternative", mode: "no alternate", reference: true, wantCalls: 1, wantRetry: 1, wantError: "image_reference_accounts_exhausted", wantReason: "no_compatible_account"},
		{name: "Gemini all accounts reject the reference", mode: "all reject", reference: true, wantCalls: 2, wantRetry: 2, wantError: "image_reference_accounts_exhausted", wantReason: "no_compatible_account"},
		{name: "Gemini reference capacity retries disabled", mode: "no capacity retry", reference: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "compatibility_retry_budget_exhausted"},
		{name: "Gemini reference total retries disabled", mode: "no total retry", reference: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "total_retry_budget_exhausted"},
		{name: "Gemini reference zero account switches stops", mode: "no account switch", reference: true, wantCalls: 1, wantRetry: 1, wantError: "account_switches_exhausted", wantReason: "account_switch_limit"},
		{name: "Gemini reference one account switch succeeds", mode: "one account switch", reference: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini reference unknown execution is never resubmitted", mode: "unknown", reference: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "execution_unknown"},
		{name: "Gemini reference byte limit switches account", reference: true, byteLimit: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini reference byte limit upstream wrapper switches channel", reference: true, byteLimit: true, errorType: "upstream_error", wantCalls: 2, wantRetry: 1},
		{name: "Gemini reference byte limit prefers another channel over spare key", reference: true, byteLimit: true, spareKey: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini reference byte limit uses spare key without another channel", mode: "no alternate", reference: true, byteLimit: true, spareKey: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini reference byte limit excludes copied credentials", mode: "copied credential", reference: true, byteLimit: true, wantCalls: 2, wantRetry: 1},
		{name: "Gemini reference byte limit has no alternate account", mode: "no alternate", reference: true, byteLimit: true, wantCalls: 1, wantRetry: 1, wantError: "image_reference_accounts_exhausted", wantReason: "no_compatible_account"},
		{name: "Gemini reference byte limit capacity budget is enforced", mode: "no capacity retry", reference: true, byteLimit: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "compatibility_retry_budget_exhausted"},
		{name: "Gemini reference byte limit total budget is enforced", mode: "no total retry", reference: true, byteLimit: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "total_retry_budget_exhausted"},
		{name: "Gemini reference byte limit switch budget is enforced", mode: "no account switch", reference: true, byteLimit: true, wantCalls: 1, wantRetry: 1, wantError: "account_switches_exhausted", wantReason: "account_switch_limit"},
		{name: "Gemini reference byte limit unknown execution stays held", mode: "unknown", reference: true, byteLimit: true, wantCalls: 1, wantError: "upstream_image_reference_incompatible", wantReason: "execution_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			platform := "openai"
			if tc.reference {
				platform = "gemini"
				request.Platform, request.Provider, request.PolicyPlatform = platform, platform, platform
				task.Platform, task.Provider, task.ExecutionProtocol = platform, platform, "gemini_native"
				ImageChannelCapabilityFunc = func(model.Channel, string) dto.ImageCapability {
					return dto.ImageCapability{Provider: "gemini", Protocol: "gemini_native", Generate: true, Edit: true}
				}
				require.NoError(t, db.Model(&model.ImageGroupPolicy{}).Where("policy_key = ?", ImageIdentityHash("default", "openai")).Updates(map[string]any{"policy_key": ImageIdentityHash("default", platform), "platform": platform}).Error)
				require.NoError(t, db.Model(&task).Updates(map[string]any{"platform": task.Platform, "provider": task.Provider, "execution_protocol": task.ExecutionProtocol}).Error)
			}
			request.Size, request.Resolution = "4096x3272", "4K"
			catalog, err := common.Marshal([]ImageModelCapability{{Id: request.Model, Resolutions: []string{"4K"}, MaxOutputImages: 1, MaxReferenceImages: 1}})
			require.NoError(t, err)
			require.NoError(t, db.Model(&model.ImageGroupPolicy{}).Where("policy_key = ?", ImageIdentityHash("default", platform)).Update("models", string(catalog)).Error)
			payload, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = EncryptImagePayload(payload, "task:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
			primaryID, startedAt := task.ChannelId, task.StartedAt
			if tc.spareKey {
				var primary model.Channel
				require.NoError(t, db.First(&primary, primaryID).Error)
				primary.Key, primary.ChannelInfo.IsMultiKey = "upstream-key-a\nupstream-key-c", true
				require.NoError(t, db.Model(&primary).Updates(map[string]any{"key": primary.Key, "channel_info": primary.ChannelInfo}).Error)
			}
			switch tc.mode {
			case "copied credential":
				priority := int64(90)
				duplicate := model.Channel{Key: "upstream-key-a", Status: common.ChannelStatusEnabled, Type: 1, Group: task.Group, Models: task.Model, Priority: &priority}
				require.NoError(t, db.Create(&duplicate).Error)
				require.NoError(t, db.Create(&model.Ability{Group: task.Group, Model: task.Model, ChannelId: duplicate.Id, Enabled: true}).Error)
			case "no alternate":
				require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
			case "no capacity retry":
				cfg.CapacityRetries = 0
			case "no total retry":
				cfg.TotalRetries = 0
			case "no account switch":
				cfg.GeminiAccountSwitches = 0
			case "one account switch":
				cfg.GeminiAccountSwitches = 1
			}
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			outputEntities := []any{&model.AsyncImageStagingObject{}, &model.ImageUploadIntent{}, &model.ImageStorageObject{}, &model.AsyncImageResult{}, &model.AsyncImageUsageProjection{}}
			if tc.wantError == "" {
				require.NoError(t, db.AutoMigrate(outputEntities...))
				t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(outputEntities...)) })
			}
			code, message := "image_size_not_supported", compatibilityMessage
			status, reason := http.StatusUnprocessableEntity, "incompatible_image_route"
			if tc.reference {
				code, message, status, reason = "400", referenceMessage, http.StatusBadRequest, "incompatible_image_reference"
			}
			if tc.byteLimit {
				message = "reference image exceeds limit: 20 MB limit exceeded"
			}
			if tc.fileData {
				message = "Provider API error: fileData requires a user YouTube reference or a gateway file_id (request id: changing-provider-id)"
			}
			switch tc.mode {
			case "invalid dimensions":
				code, message = "invalid_request", "unsupported_image_dimensions: dimensions must be even"
			case "safety":
				code, message = "content_policy_violation", "Upstream safety review rejected the image"
			}
			body, err := common.Marshal(map[string]any{"error": map[string]string{"code": code, "message": message, "type": tc.errorType}})
			require.NoError(t, err)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write(body)
			}))
			t.Cleanup(upstream.Close)
			var selected []string
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				assert.NotContains(t, selected, channel.Key, "a rejected credential cannot be reused for the same request")
				selected = append(selected, channel.Key)
				assert.Equal(t, request.Size, outbound.Size, "failover never reduces image dimensions")
				assert.Equal(t, request.Resolution, outbound.Resolution)
				assert.Equal(t, request.Billing, outbound.Billing, "failover retains the admitted price")
				require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, 100, model.ImageFundingSelection{Source: "wallet"}))
				require.NoError(t, beforeInvoke())
				var user model.User
				require.NoError(t, db.First(&user, current.UserId).Error)
				assert.Equal(t, 900, user.Quota, "all attempts share one reservation")
				if len(selected) == 1 || tc.mode == "all reject" {
					httpRequest, requestErr := http.NewRequestWithContext(ctx, http.MethodPost, upstream.URL, nil)
					require.NoError(t, requestErr)
					response, responseErr := upstream.Client().Do(httpRequest)
					require.NoError(t, responseErr)
					var failure *AsyncImageFailure
					if tc.reference {
						failure = ClassifyGeminiAsyncImageHTTPFailure(ctx, response)
					} else {
						failure = ClassifyOpenAIAsyncImageHTTPFailure(ctx, response, "")
					}
					if tc.mode == "unknown" {
						failure.ExecutionUnknown = true
					}
					return nil, model.AsyncImageBill{}, failure
				}
				if tc.spareKey && tc.mode == "no alternate" {
					assert.Equal(t, primaryID, channel.Id)
				} else {
					assert.Equal(t, alternate.Id, channel.Id)
				}
				return &AsyncImageOutput{Images: []ImageBytes{asyncImageBytesFixture(t)}}, model.AsyncImageBill{TaskId: current.TaskId, UserId: current.UserId, TokenId: current.TokenId, ChannelId: channel.Id, FundingSource: "wallet", Quota: 80, Fingerprint: "compatible-success-bill", BillingRequestId: "async-image:" + current.TaskId, LogPayload: "{}"}, nil
			}
			for range 3 {
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				if task.Status != model.ImageTaskQueued {
					break
				}
				var decision ImageRetryDecision
				require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
				assert.Equal(t, "switch_account", decision.Action)
				assert.Equal(t, reason, decision.Reason)
				assert.Equal(t, "capacity", decision.Budget)
				assert.Zero(t, task.DispatchedAt)
				assert.Equal(t, startedAt, task.StartedAt)
				require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, common.GetUUID(), cfg.WorkerLease)
				require.NoError(t, err)
			}
			assert.Len(t, selected, tc.wantCalls)
			assert.Equal(t, tc.wantRetry, task.RetryCount)
			if tc.wantError == "" {
				require.Equal(t, model.ImageTaskUpstreamSucceeded, task.Status)
				require.NoError(t, UploadAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				require.NoError(t, model.ApplyAsyncImageBill(t.Context(), task.TaskId, "compatible-success-bill"))
				require.NoError(t, model.ApplyAsyncImageBill(t.Context(), task.TaskId, "compatible-success-bill"))
				require.NoError(t, db.Model(&model.AsyncImageBill{}).Where("task_id = ?", task.TaskId).Update("log_status", "disabled").Error)
				require.NoError(t, model.CompleteAsyncImageTask(t.Context(), task, false))
			} else {
				var decision ImageRetryDecision
				require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
				assert.Equal(t, tc.wantError, task.ErrorCode)
				assert.Equal(t, tc.wantReason, decision.Reason)
				if tc.mode == "unknown" {
					assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
					assert.Equal(t, "reconcile_unknown", decision.Action)
				} else {
					assert.Equal(t, model.ImageTaskFailed, task.Status)
					assert.Equal(t, "stop", decision.Action)
					require.NoError(t, model.RefundAsyncImageReservation(t.Context(), task.TaskId))
				}
			}
			var user model.User
			var bill model.AsyncImageBill
			require.NoError(t, db.First(&user, task.UserId).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			var bills, refunds int64
			require.NoError(t, db.Model(&model.AsyncImageBill{}).Where("task_id = ?", task.TaskId).Count(&bills).Error)
			require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ? AND event_type = ?", task.TaskId, "reservation_refunded").Count(&refunds).Error)
			assert.EqualValues(t, 1, bills)
			wantQuota, wantBill, wantRefunds := 1000, "refunded", int64(1)
			if tc.wantError == "" {
				wantQuota, wantBill, wantRefunds = 920, "applied", 0
			} else if tc.mode == "unknown" {
				wantQuota, wantBill, wantRefunds = 900, "reserved", 0
			}
			assert.Equal(t, wantQuota, user.Quota)
			assert.Equal(t, wantBill, bill.Status)
			assert.Equal(t, wantRefunds, refunds)
			if tc.mode != "invalid dimensions" && tc.mode != "safety" && tc.mode != "unknown" {
				stateKeys := []string{ImageRedisKey("breaker", "async", strconv.Itoa(primaryID)) + ":count", ImageAccountCooldownKey(ImageIdentityHash("image-account", strconv.Itoa(primaryID), "upstream-key-a"))}
				states, stateErr := common.RDB.Exists(t.Context(), stateKeys...).Result()
				require.NoError(t, stateErr)
				assert.Zero(t, states, "request incompatibility cannot penalize unrelated requests through global circuit or cooldown state")
			}
		})
	}
}

func TestAsyncImageAccountCooldownAndSupplierBudget(t *testing.T) {
	db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
	ctx := t.Context()
	cfg.AccountCooldownSeconds, cfg.SupplierRetryCapacity, cfg.SupplierRetryWindowSeconds = 60, 1, 60
	cfg.CircuitBreaker = false // Account cooldown is independently configurable.
	require.NoError(t, SaveImageRuntimeConfig(ctx, cfg))
	var primary model.Channel
	require.NoError(t, db.First(&primary, task.ChannelId).Error)
	fingerprint := ImageIdentityHash("image-account", strconv.Itoa(primary.Id), primary.Key)
	require.NoError(t, RecordImageAccountCooldown(ctx, fingerprint, &AsyncImageFailure{Code: 603, HTTPStatus: 429, RetryAfter: 120 * time.Second}, cfg))
	require.NoError(t, RecordImageAccountCooldown(ctx, fingerprint, &AsyncImageFailure{Code: 606}, cfg))
	ttl, err := common.RDB.TTL(ctx, ImageAccountCooldownKey(fingerprint)).Result()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, ttl, 119*time.Second, "a later failure cannot shorten Retry-After")
	policy := model.ImageGroupPolicy{Group: task.Group, Platform: request.Platform, PoolMode: "resolution"}
	selected, _, err := PickImageChannel(ctx, policy, request, ImageAccountRouting{})
	require.NoError(t, err)
	assert.Equal(t, alternate.Id, selected.Id)
	otherFingerprint := ImageIdentityHash("image-account", strconv.Itoa(alternate.Id), alternate.Key)
	require.NoError(t, RecordImageAccountCooldown(ctx, otherFingerprint, &AsyncImageFailure{Code: 606}, cfg))
	selected, _, err = PickImageChannel(ctx, policy, request, ImageAccountRouting{})
	require.NoError(t, err)
	assert.Equal(t, alternate.Id, selected.Id, "when all accounts cool down, use the earliest available credential without waiting")
	// Distinct credentials on the same provider origin share a retry bucket.
	assert.Equal(t, ImageSupplierRetryBudgetKey(primary, request.Model), ImageSupplierRetryBudgetKey(alternate, request.Model))
	wait, err := AcquireImageSupplierRetry(ctx, primary, request.Model, cfg)
	require.NoError(t, err)
	assert.Zero(t, wait)
	wait, err = AcquireImageSupplierRetry(ctx, alternate, request.Model, cfg)
	require.NoError(t, err)
	assert.InDelta(t, 60, wait, 1)
	require.NoError(t, ReturnImageSupplierRetry(ctx, primary, request.Model, cfg))
	wait, err = AcquireImageSupplierRetry(ctx, alternate, request.Model, cfg)
	require.NoError(t, err)
	assert.Zero(t, wait, "undispatched preparation returns its retry permit")
	base := "https://other-supplier.example/custom?token=private"
	alternate.BaseURL = &base
	assert.NotEqual(t, ImageSupplierRetryBudgetKey(primary, request.Model), ImageSupplierRetryBudgetKey(alternate, request.Model))
	assert.NotContains(t, ImageSupplierRetryBudgetKey(alternate, request.Model), "private")
}

func TestAsyncImageAllAccountCooldownRetainsRoutingControls(t *testing.T) {
	for _, condition := range []string{"disabled channel", "disabled key", "open circuit", "full channel", "timed-out credential"} {
		t.Run(condition, func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			cfg.AccountCooldownSeconds = 60
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			primaryFingerprint := ImageIdentityHash("image-account", strconv.Itoa(task.ChannelId), "upstream-key-a")
			alternateFingerprint := ImageIdentityHash("image-account", strconv.Itoa(alternate.Id), alternate.Key)
			require.NoError(t, common.RDB.Set(t.Context(), ImageAccountCooldownKey(primaryFingerprint), "cooling", 10*time.Second).Err())
			require.NoError(t, common.RDB.Set(t.Context(), ImageAccountCooldownKey(alternateFingerprint), "cooling", time.Minute).Err())
			routing := ImageAccountRouting{}
			switch condition {
			case "disabled channel":
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Update("status", common.ChannelStatusManuallyDisabled).Error)
			case "disabled key":
				info := model.ChannelInfo{IsMultiKey: true, MultiKeyStatusList: map[int]int{0: common.ChannelStatusManuallyDisabled}}
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Update("channel_info", info).Error)
			case "open circuit":
				for range cfg.FailureThreshold {
					require.NoError(t, RecordImageCircuit(t.Context(), "async", task.ChannelId, false, cfg))
				}
			case "full channel":
				for i := range cfg.ImageConcurrency {
					require.NoError(t, common.RDB.ZAdd(t.Context(), ImageChannelConcurrencyKey(task.ChannelId), &redis.Z{Score: float64(time.Now().Unix() + 60), Member: strconv.Itoa(i)}).Err())
				}
			case "timed-out credential":
				routing = ImageAccountAttemptRouting([]ImageChannelAttempt{{ChannelId: task.ChannelId, KeyFingerprint: primaryFingerprint, CredentialFingerprint: ImageIdentityHash("image-credential", "upstream-key-a"), Dispatched: true, FinishedAt: time.Now().Unix(), TimedOut: true}}, cfg.ReferenceRetries, "gemini", 0)
				assert.Empty(t, routing.Pin, "an exhausted Gemini switch budget must never pin a timed-out account")
			}
			policy := model.ImageGroupPolicy{Group: task.Group, Platform: request.Platform, PoolMode: "resolution"}
			selected, _, err := PickImageChannel(t.Context(), policy, request, routing)
			require.NoError(t, err)
			assert.Equal(t, alternate.Id, selected.Id, "the earliest cooldown is not permission to bypass other routing controls")
		})
	}
}

func TestAsyncImageReferenceTimeoutWaitsForCooldown(t *testing.T) {
	db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
	cfg.CircuitBreaker = false
	require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
	fingerprint := ImageIdentityHash("image-account", strconv.Itoa(task.ChannelId), "upstream-key-a")
	attempts := []ImageChannelAttempt{{ChannelId: task.ChannelId, KeyFingerprint: fingerprint, Dispatched: true, FinishedAt: time.Now().Unix(), ReferenceFailure: true, Code: 602, ErrorMessage: "参考素材下载超时", TransportUsed: "remote"}}
	routing := ImageAccountAttemptRouting(attempts, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches)
	require.NoError(t, RecordImageAccountCooldown(t.Context(), fingerprint, &AsyncImageFailure{Code: 602, Message: "参考素材下载超时"}, cfg))
	require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusManuallyDisabled).Error)
	policy := model.ImageGroupPolicy{Group: task.Group, Platform: request.Platform, PoolMode: "resolution"}
	_, _, err := PickImageChannel(t.Context(), policy, request, routing)
	var cooling *ImageAccountCooling
	require.ErrorAs(t, err, &cooling)
	assert.Positive(t, cooling.DelaySeconds)
	assert.LessOrEqual(t, cooling.DelaySeconds, cfg.AccountCooldownSeconds)
	require.NoError(t, common.RDB.Del(t.Context(), ImageAccountCooldownKey(fingerprint)).Err())
	selected, _, err := PickImageChannel(t.Context(), policy, request, routing)
	require.NoError(t, err)
	assert.Equal(t, task.ChannelId, selected.Id, "a single account may retry after its cooldown")
	var primary model.Channel
	require.NoError(t, db.First(&primary, task.ChannelId).Error)
	primary.Key = "upstream-key-a\nnext-account"
	primary.ChannelInfo.IsMultiKey = true
	require.NoError(t, db.Model(&primary).Updates(map[string]any{"key": primary.Key, "channel_info": primary.ChannelInfo}).Error)
	selected, _, err = PickImageChannel(t.Context(), policy, request, routing)
	require.NoError(t, err)
	assert.Equal(t, "next-account", selected.Key, "another key remains usable when no other channel is available")
	require.NoError(t, db.Model(&alternate).Update("status", common.ChannelStatusEnabled).Error)
	attempts = append([]ImageChannelAttempt{{ChannelId: task.ChannelId, KeyFingerprint: fingerprint, Dispatched: true, ReferenceFailure: true, Code: 602, ErrorMessage: "reference image fetch failed"}}, attempts...)
	for _, legacy := range []bool{false, true} {
		if legacy {
			for i := range attempts {
				attempts[i].KeyFingerprint = ""
			}
		}
		routing = ImageAccountAttemptRouting(attempts, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches)
		selected, _, err = PickImageChannel(t.Context(), policy, request, routing)
		require.NoError(t, err)
		assert.Equal(t, alternate.Id, selected.Id, "earlier reference failures must not pin a timed-out channel")
	}
	t.Run("channel preference respects capacity and stops pinning after local dispatch", func(t *testing.T) {
		remote := ImageChannelAttempt{ChannelId: task.ChannelId, KeyFingerprint: fingerprint, Dispatched: true, FinishedAt: time.Now().Unix(), ReferenceFailure: true, Code: 602, ErrorMessage: "参考素材下载超时（建连>4s 或读取>15s）", TransportUsed: "remote", RetryReferenceTimeoutLocally: true}
		routing := ImageAccountAttemptRouting([]ImageChannelAttempt{remote}, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches)
		assert.Equal(t, task.ChannelId, routing.PinChannel)
		assert.Equal(t, fingerprint, routing.Avoid)
		require.True(t, routing.WaitForCooldown)
		selected, _, err := PickImageChannel(t.Context(), policy, request, routing)
		require.NoError(t, err)
		assert.Equal(t, task.ChannelId, selected.Id)
		assert.Equal(t, "next-account", selected.Key)
		slotKey := ImageChannelConcurrencyKey(task.ChannelId)
		slots := make([]*redis.Z, cfg.ImageConcurrency)
		for i := range slots {
			slots[i] = &redis.Z{Score: float64(time.Now().Unix() + 60), Member: strconv.Itoa(i)}
		}
		require.NoError(t, common.RDB.ZAdd(t.Context(), slotKey, slots...).Err())
		_, _, err = PickImageChannel(t.Context(), policy, request, routing)
		assert.ErrorIs(t, err, ErrImageLocalCapacityBusy, "a full original channel must wait instead of silently switching channels")
		require.NoError(t, common.RDB.Del(t.Context(), slotKey).Err())
		local := remote
		local.ReferenceMode, local.TransportUsed, local.ReferenceFallback = "local", "local", true
		routing = ImageAccountAttemptRouting([]ImageChannelAttempt{remote, local}, cfg.ReferenceRetries, request.Platform, cfg.GeminiAccountSwitches)
		assert.Zero(t, routing.PinChannel)
		selected, _, err = PickImageChannel(t.Context(), policy, request, routing)
		require.NoError(t, err)
		assert.Equal(t, alternate.Id, selected.Id, "a failed local dispatch returns to bounded pool rotation")
	})
}

func TestAsyncImageWorkerTimeoutPreservesExecutionBarriers(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, condition := range []string{"accepted provider job", "parent cancellation", "lost lease", "unconfirmed response"} {
			t.Run(strconv.FormatBool(mixed)+"/"+condition, func(t *testing.T) {
				db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
				asyncImageWorkerQuotaCacheFixture(t, task)
				if mixed {
					cfg.MixedTimeoutRetryEnabled = true
					var policy model.ImageGroupPolicy
					require.NoError(t, db.Where("policy_key = ?", ImageIdentityHash(task.Group, "openai")).Take(&policy).Error)
					policy.Id, policy.Platform, policy.PolicyKey = 0, "mixed", ImageIdentityHash(task.Group, "mixed")
					require.NoError(t, db.Create(&policy).Error)
					request.Provider, request.PolicyPlatform, request.Resolution = "", "mixed", "2K"
					key := ImagePoolBindingKey(policy, request.Model, request.Resolution)
					request.MixedRouting = &ImageMixedRouting{Group: task.Group, BindingKey: key, PoolMode: policy.PoolMode}
					require.NoError(t, db.Create(&[]model.ImageChannelPool{{BindingKey: key, ChannelId: task.ChannelId, Priority: 1}, {BindingKey: key, ChannelId: alternate.Id, Priority: 0}}).Error)
					encoded, err := common.Marshal(request)
					require.NoError(t, err)
					task.RequestCipher, err = EncryptImagePayload(encoded, "task:"+task.TaskId)
					require.NoError(t, err)
					require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
				}
				require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
				if condition == "accepted provider job" {
					task.UpstreamTaskId, task.DispatchedAt = "existing-provider-job", time.Now().Unix()-1
					require.NoError(t, db.Model(&task).Updates(map[string]any{"upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt}).Error)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				ExecuteAsyncImageFunc = func(_ context.Context, current model.AsyncImageTask, _ AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
					calls++
					assert.Equal(t, "upstream-key-a", channel.Key)
					if condition == "accepted provider job" {
						assert.Equal(t, "existing-provider-job", current.UpstreamTaskId)
						assert.ErrorIs(t, beforeInvoke(), model.ErrImageConflict)
						return nil, model.AsyncImageBill{}, AsyncImageTransportFailure(context.DeadlineExceeded, current, false, nil)
					}
					require.NoError(t, beforeInvoke())
					if condition == "lost lease" {
						require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", current.TaskId).Update("lease_expires_at", time.Now().Unix()-1).Error)
						return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}
					}
					if condition == "parent cancellation" {
						cancel()
						return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 608, InternalCode: "upstream_transport_timeout", ExecutionUnknown: true}
					}
					return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", ExecutionUnknown: true}
				}
				invokeErr := invokeAsyncImageTask(ctx, &task, cfg)
				if condition == "lost lease" {
					require.ErrorIs(t, invokeErr, model.ErrImageConflict)
					require.NoError(t, model.RecoverAsyncImageTasks(t.Context(), 100, cfg.ExecutionTimeout, cfg.FailedRequestRetentionHours))
				} else {
					require.NoError(t, invokeErr)
				}
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				assert.Equal(t, 1, calls)
				assert.Zero(t, task.RetryCount)
				if condition == "accepted provider job" {
					assert.Equal(t, model.ImageTaskInvoking, task.Status)
					assert.Equal(t, "existing-provider-job", task.UpstreamTaskId)
					assert.Greater(t, task.NextAttemptAt, time.Now().Unix())
					cooling, err := common.RDB.Exists(t.Context(), ImageAccountCooldownKey(ImageIdentityHash("image-account", strconv.Itoa(task.ChannelId), "upstream-key-a"))).Result()
					require.NoError(t, err)
					assert.Zero(t, cooling, "poll timeouts must not cool down generation credentials")
				} else {
					assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
					assert.Zero(t, task.NextAttemptAt)
					var attempts []ImageChannelAttempt
					require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &attempts))
					require.Len(t, attempts, 1)
					assert.False(t, attempts[0].TimedOut)
				}
				var bill model.AsyncImageBill
				var user model.User
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
				require.NoError(t, db.First(&user, task.UserId).Error)
				assert.Equal(t, "reserved", bill.Status)
				assert.Equal(t, 900, user.Quota)
			})
		}
	}
}

func TestAsyncImageWorkerAcceptedDeadlineFailover(t *testing.T) {
	for _, mode := range []string{"replacement completes", "replacement deadline expires", "replacement transport timeout", "replacement terminal failure", "task retention caps grace", "frozen policy disabled", "timeout budget disabled", "total budget disabled", "grace already elapsed", "output already received", "completion already checkpointed", "reservation missing", "request cipher missing", "request cipher corrupt", "request JSON malformed", "old frozen channel missing"} {
		t.Run(mode, func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			if mode != "reservation missing" {
				require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			}
			now := time.Now().Unix()
			task.StartedAt = now - int64(cfg.ExecutionTimeout) - 5
			if mode == "grace already elapsed" {
				task.StartedAt -= int64(cfg.AttemptTimeout)
			}
			task.DispatchedAt, task.UpstreamTaskId = task.StartedAt+1, "original-provider-job"
			originalChannel, originalStartedAt := task.ChannelId, task.StartedAt
			history := []ImageChannelAttempt{{ChannelId: originalChannel, KeyFingerprint: ImageIdentityHash("image-account", strconv.Itoa(originalChannel), "upstream-key-a"), CredentialFingerprint: ImageIdentityHash("image-credential", "upstream-key-a"), StartedAt: task.DispatchedAt, Dispatched: true, RetryOnTimeout: mode != "frozen policy disabled", UpstreamTaskID: task.UpstreamTaskId}}
			encoded, err := common.Marshal(history)
			require.NoError(t, err)
			task.Attempts = string(encoded)
			if mode == "task retention caps grace" {
				task.ExpiresAt = now + 30
			}
			require.NoError(t, db.Model(&task).Updates(map[string]any{"started_at": task.StartedAt, "dispatched_at": task.DispatchedAt, "upstream_task_id": task.UpstreamTaskId, "attempts": task.Attempts, "expires_at": task.ExpiresAt}).Error)
			stale := task
			switch mode {
			case "timeout budget disabled":
				cfg.TimeoutRetries = 0
			case "total budget disabled":
				cfg.TotalRetries = 0
			case "output already received":
				require.NoError(t, db.Create(&model.AsyncImageEvent{TaskId: task.TaskId, EventKey: "old-output", EventType: "upstream_result_received", CreatedAt: now}).Error)
			case "completion already checkpointed":
				require.NoError(t, PersistAsyncImageCompletion(t.Context(), &task, request, AsyncImageCompletion{Body: []byte(`{"data":[]}`), Usage: &dto.Usage{}, Billing: *request.Billing}))
			case "request cipher missing":
				require.NoError(t, db.Model(&task).Update("request_cipher", nil).Error)
			case "request cipher corrupt":
				require.NoError(t, db.Model(&task).Update("request_cipher", []byte("corrupt request ciphertext")).Error)
			case "request JSON malformed":
				cipher, err := EncryptImagePayload([]byte(`{"model":`), "task:"+task.TaskId)
				require.NoError(t, err)
				require.NoError(t, db.Model(&task).Update("request_cipher", cipher).Error)
			case "old frozen channel missing":
				require.NoError(t, db.Model(&task).Update("selected_channel_cipher", nil).Error)
			}
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			calls := 0
			ExecuteAsyncImageFunc = func(_ context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				if mode == "completion already checkpointed" {
					require.NotNil(t, outbound.Completion)
					assert.Equal(t, originalChannel, channel.Id)
					assert.Equal(t, "original-provider-job", current.UpstreamTaskId)
					assert.ErrorIs(t, beforeInvoke(), model.ErrImageConflict)
					return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 606, InternalCode: "result_download_failed", Message: "retry local result download"}
				}
				return nil, model.AsyncImageBill{}, errors.New("the expired original job must not submit or poll again")
			}
			delegated := mode == "reservation missing" || strings.HasPrefix(mode, "request ") || mode == "old frozen channel missing"
			if delegated {
				require.NoError(t, db.Model(&task).Update("lease_expires_at", now-1).Error)
				for range 2 {
					require.NoError(t, model.RecoverAsyncImageTasks(t.Context(), 100, cfg.ExecutionTimeout, cfg.FailedRequestRetentionHours))
				}
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				require.Equal(t, model.ImageTaskInvoking, task.Status, "recovery delegates the accepted deadline to the worker policy")
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "delegated-deadline", cfg.WorkerLease)
				require.NoError(t, err)
			}
			invokeErr := invokeAsyncImageTask(t.Context(), &task, cfg)
			require.NoError(t, invokeErr)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			if mode == "completion already checkpointed" {
				assert.Equal(t, 1, calls)
				assert.Equal(t, model.ImageTaskInvoking, task.Status)
				assert.Zero(t, task.RetryCount, "checkpointed output only resumes local processing")
				assert.Equal(t, 1, task.StorageRetryCount)
				assert.Equal(t, originalChannel, task.ChannelId)
				assert.Equal(t, "original-provider-job", task.UpstreamTaskId)
				return
			}
			if mode == "reservation missing" {
				assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
				assert.Zero(t, task.RetryCount)
				assert.Zero(t, calls)
				require.NoError(t, model.RecoverAsyncImageTasks(t.Context(), 100, cfg.ExecutionTimeout, cfg.FailedRequestRetentionHours))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status, "an unavailable hold must not create a recovery loop")
				return
			}
			assert.Zero(t, calls)
			var bill model.AsyncImageBill
			var user model.User
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			require.NoError(t, db.First(&user, task.UserId).Error)
			assert.Equal(t, "reserved", bill.Status)
			assert.Equal(t, 900, user.Quota, "deadline recovery retains the original reservation")
			assert.Equal(t, originalStartedAt, task.StartedAt)
			retry := mode == "replacement completes" || mode == "replacement deadline expires" || mode == "replacement transport timeout" || mode == "replacement terminal failure" || mode == "task retention caps grace" || mode == "old frozen channel missing"
			if !retry {
				assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
				assert.Zero(t, task.RetryCount)
				assert.Equal(t, "original-provider-job", task.UpstreamTaskId)
				if delegated {
					for range 2 {
						require.NoError(t, model.RecoverAsyncImageTasks(t.Context(), 100, cfg.ExecutionTimeout, cfg.FailedRequestRetentionHours))
					}
					require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
					assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status, "an unreplayable request cannot cycle back into the queue")
					_, err := model.ClaimAsyncImageTask(t.Context(), task.TaskId, "forbidden-recovery-loop", cfg.WorkerLease)
					assert.ErrorIs(t, err, model.ErrImageConflict)
					assert.Zero(t, calls)
				}
				return
			}
			require.Equal(t, model.ImageTaskQueued, task.Status)
			assert.Equal(t, 1, task.RetryCount)
			assert.Empty(t, task.UpstreamTaskId)
			assert.Zero(t, task.ChannelId)
			assert.Zero(t, task.DispatchedAt)
			assert.Empty(t, task.SelectedChannelCipher)
			assert.Equal(t, stale.RequestCipher, task.RequestCipher)
			grace := originalStartedAt + int64(cfg.ExecutionTimeout+cfg.AttemptTimeout)
			if task.ExpiresAt > 0 {
				grace = min(grace, task.ExpiresAt)
			}
			var decision ImageRetryDecision
			require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
			assert.Equal(t, "switch_account", decision.Action)
			assert.Equal(t, grace, decision.Deadline, "the extra attempt has a fixed absolute deadline")
			require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &history))
			require.Len(t, history, 1)
			assert.Equal(t, "original-provider-job", history[0].UpstreamTaskID)
			assert.True(t, history[0].TimedOut)
			assert.Positive(t, history[0].FinishedAt)
			assert.ErrorIs(t, model.ScheduleAsyncImagePoll(t.Context(), stale, now+10, "upstream_pending", ""), model.ErrImageConflict)
			assert.Error(t, model.RecordAsyncImageUpstreamResult(t.Context(), stale, []string{"https://old.example/result.png"}), "a late old poll cannot publish output into the replacement")
			// Neither a spare key on the original channel nor a copy of its
			// credential on another channel is a valid failover destination.
			var primary model.Channel
			require.NoError(t, db.First(&primary, originalChannel).Error)
			primary.Key, primary.ChannelInfo.IsMultiKey = "upstream-key-a\nspare-old-channel-key", true
			require.NoError(t, db.Model(&primary).Updates(map[string]any{"key": primary.Key, "channel_info": primary.ChannelInfo}).Error)
			priority := int64(90)
			copyChannel := model.Channel{Key: "upstream-key-a", Type: 1, Status: common.ChannelStatusEnabled, Group: task.Group, Models: request.Model, Priority: &priority}
			require.NoError(t, db.Create(&copyChannel).Error)
			require.NoError(t, db.Create(&model.Ability{Group: task.Group, Model: request.Model, ChannelId: copyChannel.Id, Enabled: true}).Error)
			entities := []any{&model.AsyncImageStagingObject{}, &model.ImageUploadIntent{}, &model.ImageStorageObject{}, &model.AsyncImageResult{}, &model.AsyncImageUsageProjection{}}
			if mode == "replacement completes" {
				require.NoError(t, db.AutoMigrate(entities...))
				t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(entities...)) })
			}
			submissions, polls := 0, 0
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				assert.Equal(t, alternate.Id, channel.Id)
				assert.Equal(t, alternate.Key, channel.Key)
				assert.Equal(t, request.Billing, outbound.Billing)
				deadline, bounded := ctx.Deadline()
				require.True(t, bounded)
				assert.LessOrEqual(t, deadline.UnixNano(), time.Unix(grace, 0).UnixNano(), "the fixed deadline must also bound fractional seconds")
				if current.UpstreamTaskId == "" {
					submissions++
					require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, 100, model.ImageFundingSelection{Source: "wallet"}))
					require.NoError(t, beforeInvoke())
					if mode == "replacement transport timeout" {
						return nil, model.AsyncImageBill{}, context.DeadlineExceeded
					}
					require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", current.TaskId).Update("upstream_task_id", "replacement-provider-job").Error)
					return nil, model.AsyncImageBill{}, &AsyncImagePending{}
				}
				polls++
				assert.Equal(t, "replacement-provider-job", current.UpstreamTaskId)
				assert.ErrorIs(t, beforeInvoke(), model.ErrImageConflict)
				if mode == "replacement terminal failure" {
					return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 606, InternalCode: "upstream_job_failed", UpstreamTerminal: true, Message: "replacement generation failed"}
				}
				image := asyncImageBytesFixture(t)
				return &AsyncImageOutput{Images: []ImageBytes{image}}, model.AsyncImageBill{TaskId: current.TaskId, UserId: current.UserId, TokenId: current.TokenId, ChannelId: channel.Id, FundingSource: "wallet", Quota: 80, Fingerprint: "deadline-replacement-bill", BillingRequestId: "async-image:" + current.TaskId, LogPayload: "{}"}, nil
			}
			require.NoError(t, db.Model(&task).Update("next_attempt_at", now).Error)
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "deadline-replacement", cfg.WorkerLease)
			require.NoError(t, err)
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, 1, submissions)
			if mode == "replacement deadline expires" {
				require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &history))
				history[0].DeadlineRetryUntil = time.Now().Unix() - 1
				encoded, err := common.Marshal(history)
				require.NoError(t, err)
				require.NoError(t, db.Model(&task).Update("attempts", string(encoded)).Error)
			}
			if mode == "replacement completes" || mode == "replacement deadline expires" || mode == "replacement terminal failure" {
				require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()).Error)
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "replacement-poll", cfg.WorkerLease)
				require.NoError(t, err)
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			}
			assert.Equal(t, originalStartedAt, task.StartedAt)
			assert.Equal(t, 1, task.RetryCount, "the deadline grants only one replacement generation")
			if mode == "replacement completes" {
				assert.Equal(t, 1, polls)
				require.Equal(t, model.ImageTaskUpstreamSucceeded, task.Status)
				require.NoError(t, UploadAsyncImageTask(t.Context(), &task, cfg))
				for range 2 {
					require.NoError(t, model.ApplyAsyncImageBill(t.Context(), task.TaskId, "deadline-replacement-bill"))
				}
			} else if mode == "replacement deadline expires" || mode == "replacement transport timeout" || mode == "replacement terminal failure" {
				assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
				wantPolls := 0
				if mode == "replacement terminal failure" {
					wantPolls = 1
				}
				assert.Equal(t, wantPolls, polls)
				_, err := model.ClaimAsyncImageTask(t.Context(), task.TaskId, "forbidden-third-attempt", cfg.WorkerLease)
				assert.ErrorIs(t, err, model.ErrImageConflict)
			}
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			require.NoError(t, db.First(&user, task.UserId).Error)
			wantBill, wantQuota := "reserved", 900
			if mode == "replacement completes" {
				wantBill, wantQuota = "applied", 920
			}
			assert.Equal(t, wantBill, bill.Status)
			assert.Equal(t, wantQuota, user.Quota, "one hold is settled once or retained for unknown execution")
		})
	}
}

func TestAsyncImageTimeoutPolicyRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		policy, deadline, job, output bool
		wantStatus                    string
	}{
		{name: "new timeout policy expires and refunds", policy: true, deadline: true, wantStatus: model.ImageTaskFailed},
		{name: "legacy timeout remains unknown", deadline: true, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "lost lease stays unknown", policy: true, wantStatus: model.ImageTaskExecutionUnknown},
		{name: "known job keeps polling", policy: true, job: true, wantStatus: model.ImageTaskInvoking},
		{name: "known job deadline queues the policy decision", policy: true, job: true, deadline: true, wantStatus: model.ImageTaskInvoking},
		{name: "saved completion keeps its hold", policy: true, output: true, deadline: true, wantStatus: model.ImageTaskInvoking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			now := time.Now().Unix()
			updates := map[string]any{"dispatched_at": now - 5, "lease_expires_at": now - 1}
			if tc.deadline {
				updates["started_at"] = now - int64(cfg.ExecutionTimeout) - 1
			}
			if tc.job {
				updates["upstream_task_id"] = "original-provider-job"
			}
			if tc.output {
				updates["upstream_succeeded_at"] = now - 1
			}
			attempts, err := common.Marshal([]ImageChannelAttempt{{ChannelId: task.ChannelId, Dispatched: true, RetryOnTimeout: tc.policy}})
			require.NoError(t, err)
			updates["attempts"] = string(attempts)
			require.NoError(t, db.Model(&task).Updates(updates).Error)
			for range 2 {
				require.NoError(t, model.RecoverAsyncImageTasks(t.Context(), 100, cfg.ExecutionTimeout, cfg.FailedRequestRetentionHours))
			}
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, tc.wantStatus, task.Status)
			var bill model.AsyncImageBill
			var user model.User
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			require.NoError(t, db.First(&user, task.UserId).Error)
			if tc.wantStatus == model.ImageTaskFailed {
				assert.Equal(t, "timeout_deadline_exhausted", task.ErrorCode)
				assert.Equal(t, "refunded", bill.Status)
				assert.Equal(t, 1000, user.Quota)
				var count int64
				require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ? AND event_type = ?", task.TaskId, "reservation_refunded").Count(&count).Error)
				assert.EqualValues(t, 1, count)
			} else {
				assert.Equal(t, "reserved", bill.Status)
				assert.Equal(t, 900, user.Quota)
			}
		})
	}
}

func TestAsyncImageRetryDecisionsAndEncryptedFailureRetention(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		failure                AsyncImageFailure
		retries                int
		wantAction, wantReason string
	}{
		{"temporary rejection", AsyncImageFailure{Code: 606, InternalCode: "upstream_failed"}, 16, "retry_submission", "temporary_failure"},
		{"invalid prompt", AsyncImageFailure{Code: 604, InternalCode: "upstream_failed"}, 16, "stop", "invalid_input"},
		{"safety policy", AsyncImageFailure{Code: 601, InternalCode: "upstream_failed"}, 16, "stop", "content_policy"},
		{"budget exhausted", AsyncImageFailure{Code: 606, InternalCode: "upstream_failed"}, 0, "stop", "total_retry_budget_exhausted"},
		{"unknown dispatch", AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", ExecutionUnknown: true}, 16, "reconcile_unknown", "execution_unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			cfg.TotalRetries = tc.retries
			require.NoError(t, failAsyncImageInvocation(t.Context(), task, &tc.failure, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			var decision ImageRetryDecision
			require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
			assert.Equal(t, tc.wantAction, decision.Action)
			assert.Equal(t, tc.wantReason, decision.Reason)
			assert.NotEmpty(t, task.RequestCipher)
			_, err := DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
			require.NoError(t, err)
			if task.Terminal() {
				assert.True(t, task.FailedRequestRetainedAt(time.Now().Unix()))
				assert.InDelta(t, time.Now().Unix()+24*3600, task.RequestRetainUntil, 1)
			} else {
				assert.Zero(t, task.RequestRetainUntil)
			}
		})
	}
	t.Run("disabled retention and cooldown deadline", func(t *testing.T) {
		db, task, _, cfg, _ := asyncImageWorkerFixture(t)
		cfg.FailedRequestRetentionHours = 0
		task.StartedAt = time.Now().Unix() - int64(cfg.ExecutionTimeout)
		require.NoError(t, db.Model(&task).Update("started_at", task.StartedAt).Error)
		require.NoError(t, DeferAsyncImageSubmission(t.Context(), task, cfg, "account_cooldown", 60, 0, 0))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		assert.Equal(t, model.ImageTaskExpired, task.Status)
		assert.Empty(t, task.RequestCipher)
		assert.Zero(t, task.NextAttemptAt)
	})
}

func TestAsyncImageWorkerFallbackRetrySequence(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(map[bool]string{false: "builtin retry", true: "configured other channel"}[configured], func(t *testing.T) {
			db, task, request, cfg, fallback := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			cfg.CircuitBreaker, cfg.AccountCooldownSeconds = false, 0
			cfg.TransientRetries, cfg.TotalRetries = 3, 3
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			policy := model.ImageGroupPolicy{Group: task.Group, Platform: "openai", PoolMode: "resolution"}
			key := ImagePoolBindingKey(policy, request.Model, AsyncImageRoutingResolution(request))
			require.NoError(t, db.Create(&[]model.ImageChannelPool{
				{BindingKey: key, Group: task.Group, Platform: "openai", Mode: "resolution", ChannelId: task.ChannelId, Priority: 100},
				{BindingKey: key, Group: task.Group, Platform: "openai", Mode: "resolution", ChannelId: fallback.Id, IsFallback: true},
			}).Error)
			if configured {
				retryPolicy, err := model.GetMediaRetryPolicy(t.Context())
				require.NoError(t, err)
				retryPolicy.Rules = []mediaretry.Rule{{ID: "fallback-sequence", Name: "Retry unavailable supplier", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{"supplier unavailable"}}, Steps: []mediaretry.Step{{ID: "switch", Action: mediaretry.OtherChannel, MaxAttempts: 3}}, OnExhausted: mediaretry.Stop}}
				_, err = model.SaveMediaRetryPolicy(t.Context(), retryPolicy, retryPolicy.Revision, task.UserId, nil)
				require.NoError(t, err)
			}
			originalID := task.ChannelId
			var selected []int
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				selected = append(selected, channel.Id)
				assert.Equal(t, request.Billing, outbound.Billing)
				require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, 100, model.ImageFundingSelection{Source: "wallet"}))
				require.NoError(t, before())
				var user model.User
				require.NoError(t, db.First(&user, current.UserId).Error)
				assert.Equal(t, 900, user.Quota, "retries share one reservation")
				return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 606, InternalCode: "upstream_failed", Message: "supplier unavailable", SubmissionRejected: true}
			}
			for attempt := range 4 {
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				if attempt == 3 {
					break
				}
				require.Equal(t, model.ImageTaskQueued, task.Status)
				require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
				var err error
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, common.GetUUID(), cfg.WorkerLease)
				require.NoError(t, err)
			}
			assert.Equal(t, []int{originalID, fallback.Id, originalID, fallback.Id}, selected, "first attempt uses weights; retries prefer fallback, recover after its failure, and may reuse it later")
			assert.Equal(t, 3, task.RetryCount)
			assert.Equal(t, model.ImageTaskFailed, task.Status, "fallback does not extend the retry budget")
			var user model.User
			require.NoError(t, db.First(&user, task.UserId).Error)
			assert.Equal(t, 1000, user.Quota, "exhausting retries releases the original reservation")
			var reservations int64
			require.NoError(t, db.Model(&model.AsyncImageBill{}).Where("task_id = ?", task.TaskId).Count(&reservations).Error)
			assert.EqualValues(t, 1, reservations)
			var refunds int64
			require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ? AND event_type = ?", task.TaskId, "reservation_refunded").Count(&refunds).Error)
			assert.EqualValues(t, 1, refunds)
		})
	}
}

func TestAsyncImageConfiguredRetryActions(t *testing.T) {
	for _, action := range []string{mediaretry.SameChannel, mediaretry.OtherChannel, mediaretry.LocalSameChannel, mediaretry.LocalOtherChannel} {
		for _, scenario := range []string{"confirmed rejection", "unclassified HTTP 400", "unknown upstream job"} {
			t.Run(action+"/"+scenario, func(t *testing.T) {
				db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
				asyncImageWorkerQuotaCacheFixture(t, task)
				originalChannel := task.ChannelId
				require.NoError(t, db.AutoMigrate(&model.ImageInputAlias{}, &model.ImageInputObject{}))
				t.Cleanup(func() {
					assert.NoError(t, db.Migrator().DropTable(&model.ImageInputAlias{}, &model.ImageInputObject{}))
				})
				request.Kind, request.Parts = "image_to_image", []AsyncImageInputPart{{Type: "image_url", URL: asyncImageBytesFixture(t).DataURL()}}
				payload, err := common.Marshal(request)
				require.NoError(t, err)
				task.RequestCipher, err = EncryptImagePayload(payload, "task:"+task.TaskId)
				require.NoError(t, err)
				task.DispatchedAt = time.Now().Unix()
				if scenario == "unknown upstream job" {
					task.UpstreamTaskId = "original-unconfirmed-job"
				}
				require.NoError(t, db.Model(&task).Updates(map[string]any{"request_cipher": task.RequestCipher, "dispatched_at": task.DispatchedAt, "upstream_task_id": task.UpstreamTaskId}).Error)
				require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
				policy, err := model.GetMediaRetryPolicy(t.Context())
				require.NoError(t, err)
				policy.Rules = []mediaretry.Rule{{ID: "busy", Name: "Temporary capacity failure", Enabled: true, Category: "transient", Match: mediaretry.Match{ContainsAny: []string{"retryable capacity"}}, Steps: []mediaretry.Step{{ID: "retry", Action: action, MaxAttempts: 1}}, OnExhausted: mediaretry.ManualReview}}
				_, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
				require.NoError(t, err)
				failure := &AsyncImageFailure{Code: 606, InternalCode: "upstream_failed", Message: "retryable capacity", SubmissionRejected: true}
				if scenario != "confirmed rejection" {
					failure.Code, failure.HTTPStatus, failure.SubmissionRejected = 610, http.StatusBadRequest, false
					failure.ExecutionUnknown = scenario == "unknown upstream job"
				}
				require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, cfg))
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				require.Equal(t, model.ImageTaskQueued, task.Status)
				var planned model.ImageRetryPolicyState
				require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &planned))
				assert.Equal(t, scenario == "confirmed rejection", planned.Fact.Terminal)
				assert.Equal(t, scenario != "confirmed rejection", planned.Fact.Accepted)
				assert.Equal(t, scenario == "unknown upstream job", planned.Fact.Unknown)
				assert.Empty(t, planned.Decision.BlockedReason)
				preview, err := PreviewImageRetryEligibility(t.Context(), task.TaskId, planned.Fact, planned.Decision)
				require.NoError(t, err)
				require.True(t, preview.Eligible, preview.Reason)
				if action == mediaretry.SameChannel || action == mediaretry.LocalSameChannel {
					assert.Equal(t, []int{originalChannel}, preview.CandidateChannelIDs)
				} else {
					assert.Equal(t, []int{alternate.Id}, preview.CandidateChannelIDs)
				}
				require.NoError(t, db.Model(&task).Updates(map[string]any{"next_attempt_at": time.Now().Unix() - 1}).Error)
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "configured-retry-lease", 120)
				require.NoError(t, err)
				calls := 0
				ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, runtime ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
					calls++
					wantChannel := originalChannel
					if action == mediaretry.OtherChannel || action == mediaretry.LocalOtherChannel {
						wantChannel = alternate.Id
					}
					assert.Equal(t, wantChannel, channel.Id)
					assert.Empty(t, current.UpstreamTaskId, "custom replacement submits a new operation")
					wantTransport := "passthrough"
					if action == mediaretry.LocalSameChannel || action == mediaretry.LocalOtherChannel {
						wantTransport = "local"
					}
					assert.Equal(t, wantTransport, ImageChannelReferenceTransport(*channel, outbound.Platform, current.ReferenceRetryCount, runtime))
					assert.Equal(t, request.Parts, outbound.Parts)
					require.NoError(t, before())
					return nil, model.AsyncImageBill{}, failure
				}
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
				assert.Equal(t, 1, calls)
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				var state model.ImageRetryPolicyState
				require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &state))
				assert.Equal(t, 1, state.State.StepUses["busy/retry"])
				assert.True(t, state.Decision.Exhausted)
				assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
				var user model.User
				require.NoError(t, db.First(&user, task.UserId).Error)
				assert.Equal(t, 900, user.Quota, "replacement shares the original hold")
			})
		}
	}
}

func TestAsyncImageBuiltinPreviewSharesExecutionPlan(t *testing.T) {
	for _, scenario := range []string{"capacity", "unknown", "storage", "quota_uncertain", "anchored_storage_rule"} {
		t.Run(scenario, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			cfg.CapacityRetries, cfg.TransientRetries, cfg.StorageRetries, cfg.BillingRetries = 1, 1, 1, 1
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			policy, err := model.GetMediaRetryPolicy(t.Context())
			require.NoError(t, err)
			failure := &AsyncImageFailure{Code: 603, InternalCode: "capacity_unavailable", Message: "capacity unavailable"}
			storage := scenario == "storage" || scenario == "anchored_storage_rule"
			postprocess := storage || scenario == "quota_uncertain"
			if scenario == "anchored_storage_rule" {
				policy.Rules = []mediaretry.Rule{{ID: "anchored", Name: "Storage recovery", Enabled: true, Match: mediaretry.Match{Regex: "^storage_failed: local storage unavailable$"}, Steps: []mediaretry.Step{{ID: "save", Action: mediaretry.ResumeDownload, MaxAttempts: 1}}}}
				policy, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
				require.NoError(t, err)
			}
			cause := errors.New("local storage unavailable")
			if scenario == "quota_uncertain" {
				cause = model.ErrImageQuotaCacheUncertain
			}
			if postprocess {
				task.ImageCount, task.UpstreamSucceededAt = 1, time.Now().Unix()
				require.NoError(t, db.Model(&task).Updates(map[string]any{"image_count": 1, "upstream_succeeded_at": task.UpstreamSucceededAt}).Error)
			} else if scenario == "unknown" {
				failure = &AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", Message: "transport interrupted", ExecutionUnknown: true}
				task.DispatchedAt = time.Now().Unix()
				require.NoError(t, db.Model(&task).Update("dispatched_at", task.DispatchedAt).Error)
			}
			var plan imageFailurePlan
			if postprocess {
				plan, err = buildImagePostprocessPlan(t.Context(), task, cfg, cause, storage, &policy, "")
			} else {
				plan, err = buildImageFailurePlan(t.Context(), task, failure, cfg, &policy)
			}
			require.NoError(t, err)
			var fact mediaretry.Fact
			var state mediaretry.State
			require.NoError(t, common.UnmarshalJsonStr(plan.Event.FactJSON, &fact))
			require.NoError(t, common.UnmarshalJsonStr(plan.Event.StateJSON, &state))
			preview, err := PreviewImageFailureDecision(t.Context(), task.TaskId, fact, state, policy)
			require.NoError(t, err)
			assert.Equal(t, plan.Decision.Action, preview.Action)
			assert.Equal(t, plan.Decision.Category, preview.Category)
			assert.Equal(t, plan.Decision.RuleID, preview.RuleID)
			if scenario == "anchored_storage_rule" {
				assert.Equal(t, "anchored", preview.RuleID)
			}
			var unchanged model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&unchanged).Error)
			assert.Equal(t, task.Version, unchanged.Version)
			assert.Equal(t, task.RetryCount, unchanged.RetryCount)
			var count int64
			require.NoError(t, db.Model(&model.MediaRetryEvent{}).Count(&count).Error)
			assert.Zero(t, count, "preview records no decisions and sends nothing")
			var user model.User
			require.NoError(t, db.First(&user, task.UserId).Error)
			assert.Equal(t, 900, user.Quota, "preview preserves the single existing hold")
			if postprocess {
				err = scheduleImagePostprocessRetry(t.Context(), task, cfg, cause, storage)
			} else {
				err = failAsyncImageInvocation(t.Context(), task, failure, cfg)
			}
			require.NoError(t, err)
			event, err := model.GetLatestMediaRetryEvent(t.Context(), task.TaskId)
			require.NoError(t, err)
			var actual mediaretry.Decision
			require.NoError(t, common.UnmarshalJsonStr(event.DecisionJSON, &actual))
			assert.Equal(t, preview.Action, actual.Action)
			assert.Equal(t, preview.Category, actual.Category)
			currentState, err := CurrentMediaRetryPreviewState(t.Context(), task.TaskId, "image", state)
			require.NoError(t, err)
			queuedPreview, err := PreviewImageFailureDecision(t.Context(), task.TaskId, fact, currentState, policy)
			require.NoError(t, err)
			assert.Equal(t, actual.Action, queuedPreview.Action, "the same waiting failure must not reserve its last category retry again")
			assert.Equal(t, actual.RuleID, queuedPreview.RuleID)
		})
	}
}

func TestAsyncImageBuiltinRecoveryRecordsExecution(t *testing.T) {
	for _, stage := range []string{"poll", "storage"} {
		t.Run(stage, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			if stage == "poll" {
				task.UpstreamTaskId, task.DispatchedAt = "original-job", time.Now().Unix()
				require.NoError(t, db.Model(&task).Updates(map[string]any{"upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt}).Error)
				require.NoError(t, failAsyncImageInvocation(t.Context(), task, &AsyncImageFailure{Code: 606, Message: "temporary polling failure"}, cfg))
				ExecuteAsyncImageFunc = func(_ context.Context, current model.AsyncImageTask, _ AsyncImageRequest, _ *model.Channel, _ ImageRuntimeConfig, _ func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
					assert.Equal(t, "original-job", current.UpstreamTaskId)
					return nil, model.AsyncImageBill{}, &AsyncImagePending{TaskId: current.UpstreamTaskId}
				}
			} else {
				require.NoError(t, db.AutoMigrate(&model.AsyncImageStagingObject{}))
				t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(&model.AsyncImageStagingObject{})) })
				task.ImageCount, task.UpstreamSucceededAt = 1, time.Now().Unix()
				require.NoError(t, db.Model(&task).Updates(map[string]any{"image_count": 1, "upstream_succeeded_at": task.UpstreamSucceededAt}).Error)
				require.NoError(t, scheduleImagePostprocessRetry(t.Context(), task, cfg, errors.New("storage unavailable"), true))
			}
			event, err := model.GetLatestMediaRetryEvent(t.Context(), task.TaskId)
			require.NoError(t, err)
			require.False(t, event.Executed)
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
			if stage == "poll" {
				task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "builtin-poll", cfg.WorkerLease)
				require.NoError(t, err)
				require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			} else {
				// Missing staging evidence stops storage safely after the local
				// recovery action begins, without ever submitting generation.
				require.ErrorIs(t, RunAsyncImageTask(t.Context(), task.TaskId), model.ErrImageConflict)
			}
			require.NoError(t, db.First(&event, event.ID).Error)
			assert.True(t, event.Executed, "built-in actions must appear in execution statistics")
		})
	}
}

func TestAsyncImageLegacyPendingRetryUsesNewPolicy(t *testing.T) {
	for _, rejected := range []bool{true, false} {
		t.Run("confirmed_rejection_"+strconv.FormatBool(rejected), func(t *testing.T) {
			db, task, request, cfg, _ := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			originalChannel := task.ChannelId
			now := time.Now().Unix()
			attempts, err := common.Marshal([]ImageChannelAttempt{{ChannelId: originalChannel, Provider: task.Provider, StartedAt: now - 20, FinishedAt: now - 10, Dispatched: true, SubmissionRejected: rejected, HTTPStatus: 429, Code: 603, ErrorMessage: "capacity unavailable"}})
			require.NoError(t, err)
			require.NoError(t, db.Model(&task).Updates(map[string]any{"channel_id": 0, "dispatched_at": 0, "upstream_task_id": "", "retry_count": 1, "attempts": string(attempts), "retry_policy_state": "", "error_code": "upstream_failed", "error_message": "capacity unavailable", "public_error_code": 603}).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			policy, err := model.GetMediaRetryPolicy(t.Context())
			require.NoError(t, err)
			policy.Rules = []mediaretry.Rule{{ID: "new-stop", Name: "Stop waiting capacity retries", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{"capacity"}}, Steps: []mediaretry.Step{{ID: "stop", Action: mediaretry.Stop, MaxAttempts: 1}}}}
			_, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
			require.NoError(t, err)
			require.NoError(t, BootstrapPendingImageRetry(t.Context(), &task, request, cfg))
			var checkpoint model.ImageRetryPolicyState
			require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
			assert.True(t, checkpoint.BuiltinPending)
			assert.True(t, checkpoint.ReservedRetry)
			assert.Equal(t, originalChannel, checkpoint.Fact.ChannelID)
			assert.Equal(t, 429, checkpoint.Fact.HTTPStatus)
			assert.Zero(t, checkpoint.State.TotalUsed, "the waiting send has not spent its reserved retry")
			assert.Equal(t, rejected, checkpoint.Fact.Terminal)
			assert.Equal(t, !rejected, checkpoint.Fact.Unknown)
			sends := 0
			ExecuteAsyncImageFunc = func(context.Context, model.AsyncImageTask, AsyncImageRequest, *model.Channel, ImageRuntimeConfig, func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				sends++
				return nil, model.AsyncImageBill{}, errors.New("unexpected generation")
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Zero(t, sends)
			assert.Equal(t, model.ImageTaskFailed, task.Status, "a newly saved stop rule takes over the pending retry")
			assert.Equal(t, !rejected, task.TerminationRequiresReconciliation())
		})
	}
}

func TestAsyncImagePendingRuleReadsChangesBeforeDispatch(t *testing.T) {
	db, task, _, cfg, alternate := asyncImageWorkerFixture(t)
	asyncImageWorkerQuotaCacheFixture(t, task)
	originalChannel := task.ChannelId
	require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
	policy, err := model.GetMediaRetryPolicy(t.Context())
	require.NoError(t, err)
	policy.Rules = []mediaretry.Rule{{ID: "busy", Name: "Capacity", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{"capacity"}}, Steps: []mediaretry.Step{{ID: "retry", Action: mediaretry.OtherChannel, MaxAttempts: 1}}}}
	policy, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
	require.NoError(t, err)
	failure := &AsyncImageFailure{Code: 606, Message: "capacity", SubmissionRejected: true}
	require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, cfg))
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
	require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
	task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "first-worker", cfg.WorkerLease)
	require.NoError(t, err)
	calls := 0
	ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, request AsyncImageRequest, channel *model.Channel, runtime ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
		calls++
		assert.Equal(t, alternate.Id, channel.Id)
		policy.PauseResubmissions = true
		policy, err = model.SaveMediaRetryPolicy(ctx, policy, policy.Revision, task.UserId, nil)
		require.NoError(t, err)
		return nil, model.AsyncImageBill{}, before()
	}
	require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
	assert.Equal(t, model.ImageTaskQueued, task.Status)
	assert.Zero(t, task.DispatchedAt)
	var checkpoint model.ImageRetryPolicyState
	require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
	assert.Empty(t, checkpoint.State.StepUses, "a paused unsent request uses no rule step")
	assert.Equal(t, 1, task.RetryCount, "one pending reservation survives the pause")
	policy.PauseResubmissions = false
	policy.Rules[0].Steps[0].Action = mediaretry.SameChannel
	policy, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
	require.NoError(t, err)
	require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
	task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "second-worker", cfg.WorkerLease)
	require.NoError(t, err)
	ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, request AsyncImageRequest, channel *model.Channel, runtime ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
		calls++
		assert.Equal(t, originalChannel, channel.Id, "the revised action uses the original source channel")
		require.NoError(t, before())
		assert.ErrorIs(t, model.MarkAsyncImageDispatched(ctx, current, channel.Id), model.ErrImageConflict, "a stale worker cannot dispatch the same transition twice")
		return nil, model.AsyncImageBill{}, failure
	}
	require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
	require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
	assert.Equal(t, 2, calls)
	assert.Equal(t, 1, checkpoint.State.StepUses["busy/retry"])
	assert.True(t, checkpoint.Decision.Exhausted)
	assert.Equal(t, policy.Revision, checkpoint.Decision.Revision)
	var bill model.AsyncImageBill
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
	assert.Equal(t, "reserved", bill.Status)
	assert.Equal(t, 100, bill.ReservedQuota)
}

func TestAsyncImagePendingPollRuleChangesToResubmission(t *testing.T) {
	for _, scenario := range []struct {
		action  string
		expired bool
	}{{mediaretry.OtherChannel, false}, {mediaretry.OtherChannel, true}, {mediaretry.Stop, false}, {mediaretry.ManualReview, false}} {
		t.Run(scenario.action+"/replacement_expired_"+strconv.FormatBool(scenario.expired), func(t *testing.T) {
			db, task, _, cfg, alternate := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			task.UpstreamTaskId, task.DispatchedAt = "original-unconfirmed-job", time.Now().Unix()
			require.NoError(t, db.Model(&task).Updates(map[string]any{"upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt}).Error)
			policy, err := model.GetMediaRetryPolicy(t.Context())
			require.NoError(t, err)
			policy.Rules = []mediaretry.Rule{{ID: "pending", Name: "Pending upstream recovery", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{"poll timeout"}}, Steps: []mediaretry.Step{{ID: "step", Action: mediaretry.PollSameJob, MaxAttempts: 1}}}}
			policy, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
			require.NoError(t, err)
			require.NoError(t, failAsyncImageInvocation(t.Context(), task, &AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", Message: "poll timeout", ExecutionUnknown: true}, cfg))
			policy.Rules[0].Steps[0].Action = scenario.action
			_, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
			require.NoError(t, err)
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "changed-poll-rule", cfg.WorkerLease)
			require.NoError(t, err)
			calls := 0
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, _ AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				assert.Empty(t, current.UpstreamTaskId)
				assert.Equal(t, alternate.Id, channel.Id)
				require.NoError(t, before())
				failure := &AsyncImageFailure{Code: 604, InternalCode: "upstream_failed", Message: "invalid dimensions", SubmissionRejected: true}
				if scenario.expired {
					failure.InternalCode, failure.Message = "execution_deadline", "execution deadline reached"
				}
				return nil, model.AsyncImageBill{}, failure
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			assert.Zero(t, calls, "replace the old receipt transactionally before dispatching the revised action")
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			if !mediaretry.IsResubmission(scenario.action) {
				wantStatus := model.ImageTaskExecutionUnknown
				if scenario.action == mediaretry.Stop {
					wantStatus = model.ImageTaskFailed
				}
				assert.Equal(t, wantStatus, task.Status)
				assert.Equal(t, "original-unconfirmed-job", task.UpstreamTaskId)
				assert.Zero(t, task.RetryCount)
				var checkpoint model.ImageRetryPolicyState
				require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
				assert.Equal(t, scenario.action, checkpoint.Decision.Action)
				var bill model.AsyncImageBill
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
				assert.Equal(t, "reserved", bill.Status)
				return
			}
			assert.Equal(t, model.ImageTaskQueued, task.Status)
			assert.Empty(t, task.UpstreamTaskId)
			assert.Zero(t, task.DispatchedAt)
			assert.Equal(t, 1, task.RetryCount)
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "replacement-rule", cfg.WorkerLease)
			require.NoError(t, err)
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			assert.Equal(t, 1, calls)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			wantStatus := model.ImageTaskFailed
			if scenario.expired {
				wantStatus = model.ImageTaskExpired
			}
			assert.Equal(t, wantStatus, task.Status)
			assert.Equal(t, model.ImagePolicyUnconfirmed, task.ReconciliationStatus)
			assert.True(t, task.TerminationRequiresReconciliation())
			require.NoError(t, model.RefundAsyncImageReservation(t.Context(), task.TaskId))
			var bill model.AsyncImageBill
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, "reserved", bill.Status, "a failed replacement cannot confirm the original unknown operation")
		})
	}
}

func TestAsyncImageCustomRuleReplaysUnknownResult(t *testing.T) {
	for _, action := range []string{mediaretry.OtherChannel, mediaretry.Stop, "unmatched"} {
		for _, knownJob := range []bool{false, true} {
			t.Run(action+"/known_job_"+strconv.FormatBool(knownJob), func(t *testing.T) {
				db, task, _, cfg, _ := asyncImageWorkerFixture(t)
				asyncImageWorkerQuotaCacheFixture(t, task)
				require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
				policy, err := model.GetMediaRetryPolicy(t.Context())
				require.NoError(t, err)
				stepAction, keyword := action, "timeout"
				if action == "unmatched" {
					stepAction, keyword = mediaretry.OtherChannel, "different error"
				}
				policy.Rules = []mediaretry.Rule{{ID: "timeout", Name: "Timeout", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{keyword}}, Steps: []mediaretry.Step{{ID: "switch", Action: stepAction, MaxAttempts: 2}}}}
				_, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
				require.NoError(t, err)
				task.DispatchedAt = time.Now().Unix()
				if knownJob {
					task.UpstreamTaskId = "original-unconfirmed-job"
				}
				require.NoError(t, db.Model(&task).Updates(map[string]any{"dispatched_at": task.DispatchedAt, "upstream_task_id": task.UpstreamTaskId}).Error)
				failure := &AsyncImageFailure{Code: 608, InternalCode: "execution_unknown", Message: "timeout", ExecutionUnknown: true}
				if knownJob {
					polls := 0
					ExecuteAsyncImageFunc = func(_ context.Context, current model.AsyncImageTask, _ AsyncImageRequest, _ *model.Channel, _ ImageRuntimeConfig, _ func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
						polls++
						assert.Equal(t, "original-unconfirmed-job", current.UpstreamTaskId)
						return nil, model.AsyncImageBill{}, failure
					}
					require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
					assert.Equal(t, 1, polls)
				} else {
					require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, cfg))
				}
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
				wantStatus := model.ImageTaskQueued
				if action == mediaretry.Stop {
					wantStatus = model.ImageTaskFailed
				} else if action == "unmatched" {
					wantStatus = model.ImageTaskExecutionUnknown
					if knownJob {
						wantStatus = model.ImageTaskInvoking
					}
				}
				assert.Equal(t, wantStatus, task.Status)
				var state model.ImageRetryPolicyState
				if task.RetryPolicyState != "" {
					require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &state))
				}
				assert.Equal(t, action != "unmatched", state.Decision.Matched)
				if action != "unmatched" {
					assert.Equal(t, action, state.Decision.Action)
					assert.Empty(t, state.Decision.BlockedReason)
				}
				assert.Empty(t, state.State.StepUses)
				if action == mediaretry.OtherChannel {
					assert.Equal(t, 1, task.RetryCount)
					assert.True(t, state.Pending)
					assert.True(t, state.Fact.Unknown)
					assert.False(t, state.Fact.Terminal)
				}
				if action == mediaretry.Stop {
					assert.True(t, task.TerminationRequiresReconciliation())
					require.NoError(t, model.RefundAsyncImageReservation(t.Context(), task.TaskId))
					require.NoError(t, model.RecoverAsyncImageTasks(t.Context(), 100, cfg.ExecutionTimeout, cfg.FailedRequestRetentionHours))
				}
				var bill model.AsyncImageBill
				require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
				assert.Equal(t, "reserved", bill.Status, "unknown original execution keeps its hold even when a rule stops")
				if action == mediaretry.Stop {
					require.NoError(t, model.TerminateAsyncImageTaskAfterReconciliation(t.Context(), task))
					require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
					assert.Equal(t, "refunded", bill.Status, "explicit administrator reconciliation can release the hold")
				}
			})
		}
	}
}

func TestAsyncImageUpscaleDispatchedRecoveryPreservesOriginalJob(t *testing.T) {
	t.Run("file_fallback_checkpoint_preserves_reservation", func(t *testing.T) {
		db, task, request, _, _ := asyncImageWorkerFixture(t)
		asyncImageWorkerQuotaCacheFixture(t, task)
		task.RequestType, task.Model = AsyncImageKindUpscale, "upscale-lanczos"
		task.DispatchedAt, task.UpstreamTaskId = time.Now().Unix(), "upscale-provider-receipt"
		require.NoError(t, db.Model(&task).Updates(map[string]any{"request_type": task.RequestType, "model": task.Model, "dispatched_at": task.DispatchedAt, "upstream_task_id": task.UpstreamTaskId}).Error)
		require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
		original := task
		request.Kind, request.Model, request.InputFormat = task.RequestType, task.Model, "json"
		request.Parts = []AsyncImageInputPart{{Type: "image_url", URL: "https://source.example/original.png"}}
		request.UpscaleFileFallback, request.UpscaleInput = true, asyncImageBytesFixture(t).Data
		t.Setenv("ASYNC_MEDIA_TOKEN_PENDING_BYTES", "1")
		require.ErrorIs(t, CheckpointAsyncImageUpscaleFallback(t.Context(), &task, &request), model.ErrAsyncQueueFull)
		var stored model.AsyncImageTask
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
		assert.Equal(t, original.UpstreamTaskId, stored.UpstreamTaskId)
		assert.Equal(t, original.RequestCipher, stored.RequestCipher)
		t.Setenv("ASYNC_MEDIA_TOKEN_PENDING_BYTES", "134217728")
		require.NoError(t, CheckpointAsyncImageUpscaleFallback(t.Context(), &task, &request))
		assert.Equal(t, task.UpscaleFallbackSubmissionHandle(), task.UpstreamTaskId)
		assert.NotEqual(t, task.UpscaleSubmissionHandle(), task.UpstreamTaskId)
		assert.Equal(t, original.ChannelId, task.ChannelId)
		assert.Equal(t, original.DispatchedAt, task.DispatchedAt)
		assert.Equal(t, original.SelectedChannelCipher, task.SelectedChannelCipher)
		require.Error(t, CheckpointAsyncImageUpscaleFallback(t.Context(), &original, &request))
		payload, err := DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
		require.NoError(t, err)
		var saved AsyncImageRequest
		require.NoError(t, common.Unmarshal(payload, &saved))
		assert.True(t, saved.UpscaleFileFallback)
		assert.Equal(t, request.UpscaleInput, saved.UpscaleInput)
		assert.Equal(t, request.Parts, saved.Parts)
		bill, err := model.GetAsyncImageReservation(t.Context(), task)
		require.NoError(t, err)
		require.NotNil(t, bill)
		assert.Equal(t, "reserved", bill.Status)
		assert.Equal(t, 100, bill.ReservedQuota)
	})

	for _, tc := range []struct {
		name, action                          string
		hasReceipt, expired, confirmedFailure bool
	}{
		{name: "submission_handle_same_channel", action: mediaretry.SameChannel},
		{name: "submission_handle_other_channel", action: mediaretry.OtherChannel},
		{name: "provider_id_same_channel", action: mediaretry.SameChannel, hasReceipt: true},
		{name: "provider_id_other_channel", action: mediaretry.OtherChannel, hasReceipt: true},
		{name: "expired_deadline", action: mediaretry.OtherChannel, hasReceipt: true, expired: true},
		{name: "confirmed_failure_refunds", action: mediaretry.OtherChannel, hasReceipt: true, confirmedFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, request, cfg, _ := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			task.RequestType, task.Model = AsyncImageKindUpscale, "upscale-lanczos"
			task.DispatchedAt, task.StartedAt = time.Now().Unix(), time.Now().Unix()
			if tc.expired {
				task.DispatchedAt -= int64(time.Hour / time.Second)
				task.StartedAt = task.DispatchedAt
			}
			task.UpstreamTaskId = task.UpscaleSubmissionHandle()
			if tc.hasReceipt {
				task.UpstreamTaskId = "upscale-provider-receipt"
			}
			request.Kind, request.Model = task.RequestType, task.Model
			payload, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = EncryptImagePayload(payload, "task:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Model(&task).Updates(map[string]any{"request_type": task.RequestType, "model": task.Model, "dispatched_at": task.DispatchedAt, "started_at": task.StartedAt, "upstream_task_id": task.UpstreamTaskId, "request_cipher": task.RequestCipher}).Error)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			policy, err := model.GetMediaRetryPolicy(t.Context())
			require.NoError(t, err)
			policy.Rules = []mediaretry.Rule{{ID: "upscale-retry", Name: "Upscale retry", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{"upscale fixture"}}, Steps: []mediaretry.Step{{ID: "retry", Action: tc.action, MaxAttempts: 1}}}}
			_, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
			require.NoError(t, err)
			failure := &AsyncImageFailure{Code: 606, InternalCode: "upstream_transport_timeout", Message: "upscale fixture timed out", ExecutionUnknown: !tc.expired}
			if tc.expired {
				failure.InternalCode = "execution_deadline"
			}
			if tc.confirmedFailure {
				failure.InternalCode, failure.Message, failure.ExecutionUnknown, failure.UpstreamTerminal = "upstream_failed", "upscale fixture failed", false, true
			}
			require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, cfg))
			var current model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&current).Error)
			assert.Equal(t, task.UpstreamTaskId, current.UpstreamTaskId)
			assert.Equal(t, task.ChannelId, current.ChannelId)
			assert.Equal(t, task.SelectedChannelCipher, current.SelectedChannelCipher)
			assert.Equal(t, task.DispatchedAt, current.DispatchedAt)
			assert.Zero(t, current.RetryCount)
			var bill model.AsyncImageBill
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			if tc.confirmedFailure {
				assert.Equal(t, model.ImageTaskFailed, current.Status)
				assert.Equal(t, "refunded", bill.Status)
				return
			}
			assert.Equal(t, "reserved", bill.Status)
			var checkpoint model.ImageRetryPolicyState
			require.NoError(t, common.UnmarshalJsonStr(current.RetryPolicyState, &checkpoint))
			assert.Equal(t, tc.action, checkpoint.Decision.RequestedAction)
			if tc.expired {
				assert.Equal(t, model.ImageTaskExecutionUnknown, current.Status)
				assert.Equal(t, mediaretry.ManualReview, checkpoint.Decision.Action)
				assert.Equal(t, "execution_deadline_reached", checkpoint.Decision.BlockedReason)
				assert.Zero(t, current.NextAttemptAt)
				return
			}
			assert.Equal(t, model.ImageTaskInvoking, current.Status)
			assert.Equal(t, mediaretry.PollSameJob, checkpoint.Decision.Action)
			assert.Equal(t, "upstream_result_unknown", checkpoint.Decision.BlockedReason)
			require.NoError(t, db.Model(&current).Update("next_attempt_at", time.Now().Unix()-1).Error)
			current, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "upscale-recovery", 120)
			require.NoError(t, err)
			checkpoint, replay, err := refreshImageRetryDecision(t.Context(), &current, cfg)
			require.NoError(t, err)
			assert.False(t, replay)
			assert.Equal(t, mediaretry.PollSameJob, checkpoint.Decision.Action)
			assert.Equal(t, task.UpstreamTaskId, current.UpstreamTaskId)
			assert.Equal(t, task.SelectedChannelCipher, current.SelectedChannelCipher)
		})
	}
}

func TestAsyncImageSupplierWaitPreservesHoldAndBypassesAcceptedJobPolling(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(map[bool]string{false: "retry waits without consuming attempts", true: "accepted job bypasses retry controls"}[accepted], func(t *testing.T) {
			db, task, request, cfg, alternate := asyncImageWorkerFixture(t)
			cfg.SupplierRetryCapacity, cfg.SupplierRetryWindowSeconds = 1, 60
			require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
			var primary model.Channel
			require.NoError(t, db.First(&primary, task.ChannelId).Error)
			fingerprint := ImageIdentityHash("image-account", strconv.Itoa(primary.Id), primary.Key)
			history := []ImageChannelAttempt{{AuditVersion: 1, ChannelId: primary.Id, KeyFingerprint: fingerprint, Dispatched: true, Code: 606, FinishedAt: time.Now().Unix()}}
			if accepted {
				history[0].FinishedAt = 0
				task.UpstreamTaskId, task.DispatchedAt = "accepted-provider-job", time.Now().Unix()
				require.NoError(t, RecordImageAccountCooldown(t.Context(), fingerprint, &AsyncImageFailure{Code: 605}, cfg))
			}
			task.RetryCount = 1
			encoded, err := common.Marshal(history)
			require.NoError(t, err)
			task.Attempts = string(encoded)
			require.NoError(t, db.Model(&task).Updates(map[string]any{"attempts": task.Attempts, "retry_count": 1, "upstream_task_id": task.UpstreamTaskId, "dispatched_at": task.DispatchedAt}).Error)
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", task.UserId).Update("quota", 900).Error)
			require.NoError(t, db.Model(&model.Token{}).Where("id = ?", task.TokenId).Updates(map[string]any{"remain_quota": 900, "used_quota": 100}).Error)
			require.NoError(t, db.Create(&model.AsyncImageBill{TaskId: task.TaskId, UserId: task.UserId, TokenId: task.TokenId, ReservedAt: time.Now().Unix(), ReservedQuota: 100, ReservedTokenQuota: 100, FundingSource: "wallet", Status: "reserved"}).Error)
			wait, err := AcquireImageSupplierRetry(t.Context(), alternate, request.Model, cfg)
			require.NoError(t, err)
			require.Zero(t, wait)
			calls := 0
			ExecuteAsyncImageFunc = func(_ context.Context, current model.AsyncImageTask, _ AsyncImageRequest, selected *model.Channel, _ ImageRuntimeConfig, beforeInvoke func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				assert.True(t, accepted)
				assert.Equal(t, primary.Id, selected.Id)
				assert.Equal(t, "accepted-provider-job", current.UpstreamTaskId)
				assert.ErrorIs(t, beforeInvoke(), model.ErrImageConflict)
				return nil, model.AsyncImageBill{}, &AsyncImagePending{TaskId: current.UpstreamTaskId}
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, 1, task.RetryCount)
			assert.Zero(t, task.CapacityRetryCount)
			require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &history))
			assert.Len(t, history, 1)
			var decision ImageRetryDecision
			require.NoError(t, common.UnmarshalJsonStr(task.RetryDecision, &decision))
			if accepted {
				assert.Equal(t, 1, calls)
				assert.Equal(t, "poll_same_job", decision.Action)
			} else {
				assert.Zero(t, calls)
				assert.Equal(t, model.ImageTaskQueued, task.Status)
				assert.Equal(t, "wait_supplier_budget", decision.Action)
			}
			var user model.User
			var bill model.AsyncImageBill
			require.NoError(t, db.First(&user, task.UserId).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, 900, user.Quota)
			assert.Equal(t, "reserved", bill.Status)
			assert.NotEmpty(t, task.RequestCipher)
		})
	}
}

func TestAsyncImageChannelReferenceTransportOverrides(t *testing.T) {
	cfg := DefaultImageRuntimeConfig()
	for _, tc := range []struct {
		setting string
		count   int
		want    string
	}{{"", 0, cfg.OpenAIReferenceMode}, {"local", 0, "local"}, {"passthrough", 1, "passthrough"}, {"passthrough_fallback_local", 0, "passthrough_fallback_local"}, {"passthrough_fallback_local", 1, "local"}} {
		channel := model.Channel{}
		channel.SetSetting(dto.ChannelSettings{ImageReferenceTransportMode: tc.setting})
		require.NoError(t, channel.ValidateSettings())
		assert.Equal(t, tc.want, ImageChannelReferenceTransport(channel, "openai", tc.count, cfg))
	}
	channel := model.Channel{}
	channel.SetSetting(dto.ChannelSettings{ImageReferenceTransportMode: "invalid"})
	assert.Error(t, channel.ValidateSettings())
}

func TestAsyncImageReliabilityResolvedSamples(t *testing.T) {
	a := ImageChannelAttempt{AuditVersion: 1, ChannelId: 1, KeyFingerprint: "a", Dispatched: true, TransportUsed: "remote", ReferenceFailure: true}
	b := ImageChannelAttempt{AuditVersion: 1, ChannelId: 2, KeyFingerprint: "b", Dispatched: true, TransportUsed: "local", ReferenceFallback: true}
	var stats ImageReliabilityStats
	stats.Observe(model.AsyncImageTask{Status: model.ImageTaskSucceeded}, []ImageChannelAttempt{a})
	stats.Observe(model.AsyncImageTask{Status: model.ImageTaskSucceeded}, []ImageChannelAttempt{a, b})
	stats.Observe(model.AsyncImageTask{Status: model.ImageTaskFailed}, []ImageChannelAttempt{a, b})
	stats.Observe(model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown}, []ImageChannelAttempt{a, b})
	stats.Observe(model.AsyncImageTask{Status: model.ImageTaskQueued}, []ImageChannelAttempt{a, b})
	stats.Observe(model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "admin_terminated"}, []ImageChannelAttempt{a, b})
	stats.Observe(model.AsyncImageTask{Status: model.ImageTaskSucceeded}, []ImageChannelAttempt{{Dispatched: true, ReferenceMode: "local"}})
	assert.Equal(t, int64(7), stats.Total)
	assert.Equal(t, int64(5), stats.Audited)
	assert.Equal(t, int64(3), stats.Final.Succeeded)
	assert.Equal(t, int64(4), stats.Final.Resolved)
	require.NotNil(t, stats.Final.Percent)
	assert.Equal(t, 75.0, *stats.Final.Percent)
	assert.Equal(t, int64(1), stats.FirstSubmission.Succeeded)
	assert.Equal(t, int64(3), stats.FirstSubmission.Resolved)
	assert.Equal(t, int64(2), stats.Switch.Resolved)
	assert.Equal(t, int64(1), stats.Switch.Succeeded)
	require.NotNil(t, stats.LocalFallback.Percent)
	assert.Equal(t, 50.0, *stats.LocalFallback.Percent)
	assert.Equal(t, int64(1), stats.Unknown)
	assert.Equal(t, int64(1), stats.Pending)
	assert.Equal(t, int64(1), stats.Terminated)
}

func TestAsyncImageDurableReferenceRoutingAndRedisIsolation(t *testing.T) {
	asyncImageKeyFixture(t)
	ctx := context.Background()
	var history []ImageChannelAttempt
	for _, expected := range []struct {
		channel, pin int
		stop         bool
	}{{10, 10, false}, {10, 10, false}, {10, 0, false}, {20, 0, true}} {
		history = append(history, ImageChannelAttempt{ChannelId: expected.channel, Dispatched: true, ReferenceFailure: true, Code: 602})
		encoded, err := common.Marshal(history)
		require.NoError(t, err)
		history = nil
		require.NoError(t, common.Unmarshal(encoded, &history))
		pin, excluded, stop := ImageAttemptRouting(history, 2)
		assert.Equal(t, expected.pin, pin)
		assert.Equal(t, expected.stop, stop)
		if expected.pin == 0 {
			assert.Equal(t, []int{10}, excluded)
		}
	}
	pin, excluded, stop := ImageAttemptRouting([]ImageChannelAttempt{{ChannelId: 10, Code: 602, ReferenceFailure: false}}, 2)
	assert.Zero(t, pin)
	assert.Empty(t, excluded)
	assert.False(t, stop)
	accountA := ImageChannelAttempt{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, ReferenceFailure: true}
	accountB := accountA
	accountB.KeyFingerprint = "account-b"
	for _, tc := range []struct {
		history  []ImageChannelAttempt
		pin      string
		excluded []string
		stop     bool
	}{
		{[]ImageChannelAttempt{accountA}, "account-a", nil, false},
		{[]ImageChannelAttempt{accountA, accountA}, "account-a", nil, false},
		{[]ImageChannelAttempt{accountA, accountA, accountA}, "", []string{"account-a"}, false},
		{[]ImageChannelAttempt{accountA, accountA, accountA, accountB}, "", nil, true},
	} {
		routing := ImageAccountAttemptRouting(tc.history, 2, "openai", 3)
		assert.Equal(t, tc.pin, routing.Pin)
		assert.Equal(t, tc.excluded, routing.Excluded)
		assert.Equal(t, tc.stop, routing.Stop)
	}
	ambiguousFallback := accountA
	ambiguousFallback.Code = 601
	ambiguousFallback.ReferenceMode = "passthrough_fallback_local"
	routing := ImageAccountAttemptRouting([]ImageChannelAttempt{ambiguousFallback}, 0, "gemini", 3)
	assert.Equal(t, "account-a", routing.Pin, "the forced local fallback must reuse the selected account even when configured reference retries are zero")
	ambiguousFallback.KeyFingerprint = ""
	routing = ImageAccountAttemptRouting([]ImageChannelAttempt{ambiguousFallback}, 0, "gemini", 3)
	assert.Equal(t, 10, routing.PinChannel, "single-key channels must also remain pinned for the forced local fallback")
	assert.True(t, ImageAccountAttemptRouting([]ImageChannelAttempt{accountA, accountA, accountA}, 2, "gemini", 0).Stop)
	accountA.ReferenceFailure, accountB.ReferenceFailure = false, false
	assert.Equal(t, "account-b", ImageAccountAttemptRouting([]ImageChannelAttempt{accountA, accountB}, 2, "gemini", 1).Pin)
	transientA := ImageChannelAttempt{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, FinishedAt: 1, Code: 606}
	rateLimitedB := ImageChannelAttempt{ChannelId: 20, KeyFingerprint: "account-b", Dispatched: true, FinishedAt: 1, Code: 605}
	incompatibleA := ImageChannelAttempt{ChannelId: 10, KeyFingerprint: "account-a", CredentialFingerprint: "credential-a", Dispatched: true, FinishedAt: 1, Code: 610, HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported"}
	// Historical 610 diagnostics do not retain proof that the complete response
	// rejected execution; reading them back must not authorize account failover.
	unconfirmedReferenceA := ImageChannelAttempt{ChannelId: 10, KeyFingerprint: "account-a", CredentialFingerprint: "credential-a", Dispatched: true, FinishedAt: 1, Code: 610, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ErrorMessage: "Provider API error: Only a specific YouTube video URL is supported (request id: old-attempt)"}
	referenceVerifiedA := unconfirmedReferenceA
	referenceVerifiedA.Code = 603
	referenceSizeA := unconfirmedReferenceA
	referenceSizeA.Code, referenceSizeA.ErrorMessage = 603, "reference image exceeds limit: 20 MB limit exceeded"
	for _, tc := range []struct {
		name        string
		history     []ImageChannelAttempt
		platform    string
		maxSwitches int
		want        ImageAccountRouting
	}{
		{name: "completed transient failure prefers another account", history: []ImageChannelAttempt{transientA}, platform: "openai", want: ImageAccountRouting{Avoid: "account-a"}},
		{name: "only the latest transient account is avoided", history: []ImageChannelAttempt{transientA, rateLimitedB}, platform: "openai", want: ImageAccountRouting{Avoid: "account-b"}},
		{name: "Gemini switch budget retains same-account retries", history: []ImageChannelAttempt{transientA, rateLimitedB}, platform: "gemini", maxSwitches: 1, want: ImageAccountRouting{Pin: "account-b"}},
		{name: "Gemini zero switches permits bounded retries", history: []ImageChannelAttempt{transientA}, platform: "gemini", want: ImageAccountRouting{Pin: "account-a"}},
		{name: "Gemini permits a remaining switch", history: []ImageChannelAttempt{transientA}, platform: "gemini", maxSwitches: 1, want: ImageAccountRouting{Avoid: "account-a"}},
		{name: "undispatched errors retain account availability", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", FinishedAt: 1, Code: 606}}, platform: "openai"},
		{name: "incomplete dispatch never authorizes switching", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, Code: 606}}, platform: "openai"},
		{name: "legacy transient failure prefers another channel", history: []ImageChannelAttempt{{ChannelId: 10, Dispatched: true, FinishedAt: 1, Code: 606}}, platform: "openai", want: ImageAccountRouting{AvoidChannel: 10}},
		{name: "transient failure preserves a reference pin", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, ReferenceFailure: true, Code: 602}, transientA}, platform: "openai", want: ImageAccountRouting{Pin: "account-a", Avoid: "account-a"}},
		{name: "size rejection permanently excludes this task's credential", history: []ImageChannelAttempt{incompatibleA}, platform: "openai", want: ImageAccountRouting{IncompatibleAccounts: []string{"account-a"}, IncompatibleCredentials: []string{"credential-a"}}},
		{name: "Gemini zero switches stops size failover", history: []ImageChannelAttempt{incompatibleA}, platform: "gemini", want: ImageAccountRouting{IncompatibleAccounts: []string{"account-a"}, IncompatibleCredentials: []string{"credential-a"}, Stop: true}},
		{name: "legacy size rejection excludes its channel", history: []ImageChannelAttempt{{ChannelId: 10, Dispatched: true, FinishedAt: 1, HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported"}}, platform: "openai", want: ImageAccountRouting{IncompatibleChannels: []int{10}}},
		{name: "accepted jobs cannot authorize size failover", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, FinishedAt: 1, HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported", UpstreamTaskID: "accepted-job"}}, platform: "openai"},
		{name: "unfinished rejection cannot exclude an account", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported"}}, platform: "openai"},
		{name: "historical unconfirmed reference diagnostic cannot exclude its credential", history: []ImageChannelAttempt{unconfirmedReferenceA}, platform: "gemini", maxSwitches: 1},
		{name: "verified reference rejection excludes its credential", history: []ImageChannelAttempt{referenceVerifiedA}, platform: "gemini", maxSwitches: 1, want: ImageAccountRouting{IncompatibleAccounts: []string{"account-a"}, IncompatibleCredentials: []string{"credential-a"}}},
		{name: "confirmed reference size rejection prefers another channel", history: []ImageChannelAttempt{referenceSizeA}, platform: "gemini", maxSwitches: 1, want: ImageAccountRouting{Avoid: "account-a", AvoidChannel: 10, IncompatibleAccounts: []string{"account-a"}, IncompatibleCredentials: []string{"credential-a"}}},
		{name: "reference size channel preference obeys switch budget", history: []ImageChannelAttempt{referenceSizeA}, platform: "gemini", want: ImageAccountRouting{Avoid: "account-a", AvoidChannel: 10, IncompatibleAccounts: []string{"account-a"}, IncompatibleCredentials: []string{"credential-a"}, Stop: true}},
		{name: "legacy confirmed reference size rejection prefers another channel", history: []ImageChannelAttempt{{ChannelId: 10, Dispatched: true, FinishedAt: 1, Code: 603, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ErrorMessage: referenceSizeA.ErrorMessage}}, platform: "gemini", maxSwitches: 1, want: ImageAccountRouting{AvoidChannel: 10, IncompatibleChannels: []int{10}}},
		{name: "unfinished reference size rejection cannot prefer another channel", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", CredentialFingerprint: "credential-a", Dispatched: true, Code: 603, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ErrorMessage: referenceSizeA.ErrorMessage}}, platform: "gemini", maxSwitches: 1},
		{name: "undispatched reference size rejection cannot prefer another channel", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", CredentialFingerprint: "credential-a", FinishedAt: 1, Code: 603, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ErrorMessage: referenceSizeA.ErrorMessage}}, platform: "gemini", maxSwitches: 1},
		{name: "accepted reference size rejection cannot prefer another channel", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", CredentialFingerprint: "credential-a", Dispatched: true, FinishedAt: 1, Code: 603, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ErrorMessage: referenceSizeA.ErrorMessage, UpstreamTaskID: "accepted-job"}}, platform: "gemini", maxSwitches: 1},
		{name: "unconfirmed reference size category cannot exclude accounts or prefer another channel", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", CredentialFingerprint: "credential-a", Dispatched: true, FinishedAt: 1, Code: 604, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ErrorMessage: referenceSizeA.ErrorMessage}}, platform: "gemini", maxSwitches: 1},
		{name: "Gemini zero switches does not upgrade an unconfirmed reference diagnostic", history: []ImageChannelAttempt{unconfirmedReferenceA}, platform: "gemini", want: ImageAccountRouting{Pin: "account-a"}},
		{name: "Gemini zero switches stops verified reference failover", history: []ImageChannelAttempt{referenceVerifiedA}, platform: "gemini", want: ImageAccountRouting{IncompatibleAccounts: []string{"account-a"}, IncompatibleCredentials: []string{"credential-a"}, Stop: true}},
		{name: "legacy unconfirmed reference diagnostic cannot exclude its channel", history: []ImageChannelAttempt{{ChannelId: 10, Dispatched: true, FinishedAt: 1, Code: 610, HTTPStatus: http.StatusBadRequest, ErrorMessage: unconfirmedReferenceA.ErrorMessage}}, platform: "gemini", maxSwitches: 1},
		{name: "accepted jobs cannot authorize reference failover", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, FinishedAt: 1, HTTPStatus: http.StatusBadRequest, ErrorMessage: unconfirmedReferenceA.ErrorMessage, UpstreamTaskID: "accepted-job"}}, platform: "gemini", maxSwitches: 1},
		{name: "safety category cannot authorize reference failover", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, FinishedAt: 1, Code: 601, HTTPStatus: http.StatusBadRequest, ErrorMessage: unconfirmedReferenceA.ErrorMessage}}, platform: "gemini", maxSwitches: 1},
		{name: "historical safety status cannot authorize reference failover", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, FinishedAt: 1, Code: 610, HTTPStatus: http.StatusBadRequest, ProviderStatus: "SAFETY", ErrorMessage: unconfirmedReferenceA.ErrorMessage}}, platform: "gemini", maxSwitches: 1},
		{name: "historical authentication status cannot authorize reference failover", history: []ImageChannelAttempt{{ChannelId: 10, KeyFingerprint: "account-a", Dispatched: true, FinishedAt: 1, Code: 610, HTTPStatus: http.StatusBadRequest, ProviderCode: "400", ProviderStatus: "UNAUTHENTICATED", ErrorMessage: unconfirmedReferenceA.ErrorMessage}}, platform: "gemini", maxSwitches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := common.Marshal(tc.history)
			require.NoError(t, err)
			var restored []ImageChannelAttempt
			require.NoError(t, common.Unmarshal(encoded, &restored))
			if last := tc.history[len(tc.history)-1]; last.Dispatched && last.FinishedAt > 0 {
				tc.want.RetryFromChannelID = last.ChannelId
			}
			assert.Equal(t, tc.want, ImageAccountAttemptRouting(restored, 2, tc.platform, tc.maxSwitches))
		})
	}
	accountChannel := model.Channel{Id: 10, Key: "key-a\nkey-b", ChannelInfo: model.ChannelInfo{IsMultiKey: true}}
	available := ImageChannelAccounts(accountChannel, ImageAccountRouting{})
	require.Len(t, available, 2)
	remaining := ImageChannelAccounts(accountChannel, ImageAccountRouting{Excluded: []string{available[0].Fingerprint}})
	require.Len(t, remaining, 1)
	assert.Equal(t, "key-b", remaining[0].Key)
	accountChannel.ChannelInfo.MultiKeyStatusList = map[int]int{1: common.ChannelStatusManuallyDisabled}
	assert.Empty(t, ImageChannelAccounts(accountChannel, ImageAccountRouting{Pin: available[1].Fingerprint}))
	assert.Equal(t, 60, ImageRetryDelay(15, 60, 5, 0, 0, 900))
	assert.Equal(t, 900, ImageRetryDelay(15, 60, 0, 0, 3600*time.Second, 900))
	classified := ClassifyAsyncImageFailure(errors.New("image_url fetch failed: Bearer private-key https://signed.example/?secret=token"), 400)
	assert.Equal(t, 602, classified.Code)
	assert.NotContains(t, classified.Message, "private-key")
	assert.NotContains(t, classified.Message, "secret")
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	previous := common.RDB
	common.RDB = client
	t.Cleanup(func() { common.RDB = previous })
	t.Setenv("ASYNC_IMAGE_REDIS_PREFIX", "image-unit-test")
	cfg := DefaultImageRuntimeConfig()
	cfg.CircuitBreaker = true
	cfg.FailureThreshold = 2
	require.NoError(t, RecordImageCircuit(ctx, "async", 10, false, cfg))
	require.NoError(t, RecordImageCircuit(ctx, "async", 10, false, cfg))
	allowed, err := ImageCircuitAllows(ctx, "async", 10, cfg)
	require.NoError(t, err)
	assert.False(t, allowed)
	allowed, err = ImageCircuitAllows(ctx, "sync", 10, cfg)
	require.NoError(t, err)
	assert.True(t, allowed)
	require.NoError(t, RecordImageCircuit(ctx, "async", 10, true, cfg))
	allowed, err = ImageCircuitAllows(ctx, "async", 10, cfg)
	require.NoError(t, err)
	assert.True(t, allowed)
	valid := asyncImageBytesFixture(t)
	raw := "https://reference.example/image.png"
	identity := ImageIdentityHash("1", raw)
	plain, err := common.Marshal(valid)
	require.NoError(t, err)
	cipher, err := EncryptImagePayload(plain, "reference:"+identity)
	require.NoError(t, err)
	keys := []string{ImageRedisKey("reference-cache", "data"), ImageRedisKey("reference-cache", "expires"), ImageRedisKey("reference-cache", "sizes"), ImageRedisKey("reference-cache", "bytes")}
	result, err := imageReferenceCacheWrite.Run(ctx, client, keys, time.Now().Unix(), identity, time.Now().Unix()+60, len(cipher), len(cipher), cipher, 60).Int()
	require.NoError(t, err)
	assert.Equal(t, 1, result)
	result, err = imageReferenceCacheWrite.Run(ctx, client, keys, time.Now().Unix(), "another", time.Now().Unix()+60, len(cipher), len(cipher), cipher, 60).Int()
	require.NoError(t, err)
	assert.Zero(t, result, "the shared byte budget must reject another entry")
	cfg.ReferenceConcurrency = 1
	require.NoError(t, client.ZAdd(ctx, ImageRedisKey("reference-download-slots"), &redis.Z{Score: float64(time.Now().Unix() + 60), Member: "busy"}).Err())
	hit, err := DownloadImageReferenceCached(ctx, 1, raw, cfg)
	require.NoError(t, err)
	assert.Equal(t, valid.Data, hit.Data)
	_, err = DownloadImageReferenceCached(ctx, 2, raw, cfg)
	var failure *AsyncImageFailure
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, 603, failure.Code, "another Token cannot reuse private cached bytes")
}

func TestAsyncImageChannelReferenceCapacityRouting(t *testing.T) {
	assert.Equal(t, 14, DefaultImageRuntimeConfig().MaxReferences)

	legacyPriority, capablePriority := int64(100), int64(10)
	legacy := model.Channel{
		Id:       1,
		Type:     1,
		Key:      "legacy-key",
		Status:   common.ChannelStatusEnabled,
		Name:     "legacy-reference-limit",
		Models:   "image-model",
		Group:    "default",
		Priority: &legacyPriority,
	}
	capable := model.Channel{
		Id:       2,
		Type:     1,
		Key:      "extended-key",
		Status:   common.ChannelStatusEnabled,
		Name:     "extended-reference-limit",
		Models:   "image-model",
		Group:    "default",
		Priority: &capablePriority,
	}
	maxReferences := 14
	capable.SetSetting(dto.ChannelSettings{ImageMaxReferenceImages: &maxReferences})
	assert.Equal(t, model.DefaultImageChannelMaxReferenceImages, legacy.GetImageMaxReferenceImages())
	assert.Equal(t, maxReferences, capable.GetImageMaxReferenceImages())

	invalidLimit := dto.MaxImageN + 1
	invalid := model.Channel{}
	invalid.SetSetting(dto.ChannelSettings{ImageMaxReferenceImages: &invalidLimit})
	require.EqualError(t, invalid.ValidateSettings(), "invalid image_max_reference_images: 129")

	previousDB, previousCapability := model.DB, ImageChannelCapabilityFunc
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "reference-capacity.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB = db
	ImageChannelCapabilityFunc = func(model.Channel, string) dto.ImageCapability {
		return dto.ImageCapability{Provider: "openai", Protocol: "openai_images", Generate: true, Edit: true}
	}
	t.Cleanup(func() {
		model.DB, ImageChannelCapabilityFunc = previousDB, previousCapability
		connection, openErr := db.DB()
		if openErr == nil {
			_ = connection.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.ImageChannelPool{}, &model.Option{}))
	cfg := DefaultImageRuntimeConfig()
	cfg.AccountCooldownSeconds = 0 // Reference capacity routing is tested independently.
	require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
	require.NoError(t, db.Create(&[]model.Channel{legacy, capable}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "image-model", ChannelId: legacy.Id, Enabled: true},
		{Group: "default", Model: "image-model", ChannelId: capable.Id, Enabled: true},
	}).Error)

	policy := model.ImageGroupPolicy{Group: "default", Platform: "openai", AsyncProvider: "openai", PoolMode: "resolution"}
	request := AsyncImageRequest{Provider: "openai", Platform: "openai", Model: "image-model", Kind: "image_to_image"}
	for range 9 {
		request.Parts = append(request.Parts, AsyncImageInputPart{Type: "image_url", URL: "https://example.com/reference.png"})
	}
	selected, _, err := PickImageChannel(t.Context(), policy, request, ImageAccountRouting{})
	require.NoError(t, err)
	assert.Equal(t, capable.Id, selected.Id, "an extended-capacity channel must outrank a higher-priority legacy channel")

	request.Parts = request.Parts[:8]
	selected, _, err = PickImageChannel(t.Context(), policy, request, ImageAccountRouting{})
	require.NoError(t, err)
	assert.Equal(t, legacy.Id, selected.Id, "requests within the legacy limit keep priority-based routing")

	for range 7 {
		request.Parts = append(request.Parts, AsyncImageInputPart{Type: "image_url", URL: "https://example.com/reference.png"})
	}
	selected, _, err = PickImageChannel(t.Context(), policy, request, ImageAccountRouting{})
	require.NoError(t, err)
	assert.Equal(t, legacy.Id, selected.Id, "routing falls back to the original priority order when no channel covers the request")
}

func TestAsyncImageSynchronousGatewayResponseClassification(t *testing.T) {
	const timeoutError = `{"error":{"code":"bad_response_body","type":"new_api_error","message":"service timeout, please try again later."}}`
	const gatewayError = `{"error":{"code":"upstream_request_failed","type":"new_api_error","message":"The upstream image service could not complete the image request. Please retry shortly."}}`
	const quotaError = `{"error":{"code":"upstream_quota_unavailable","type":"new_api_error","message":"The selected upstream image service has no available quota. Please retry shortly."}}`
	for _, tc := range []struct {
		name, body           string
		status               int
		readError, retryable bool
	}{
		{name: "complete gateway failure", body: gatewayError, status: 502, retryable: true},
		{name: "complete service timeout response", body: timeoutError, status: 502, retryable: true},
		{name: "service timeout requires actual gateway status", body: timeoutError, status: 504},
		{name: "other response parsing failures stay blocked", body: strings.Replace(timeoutError, "service timeout, please try again later.", "response could not be parsed", 1), status: 502},
		{name: "transport failures stay blocked", body: strings.Replace(timeoutError, "bad_response_body", "do_request_failed", 1), status: 502},
		{name: "service timeout with receipt stays blocked", body: strings.TrimSuffix(timeoutError, "}") + `,"metadata":{"operation_id":"accepted-operation"}}`, status: 502},
		{name: "service timeout with output stays blocked", body: strings.TrimSuffix(timeoutError, "}") + `,"data":[{"url":"https://result.example/image.png"}]}`, status: 502},
		{name: "service timeout with unknown execution stays blocked", body: strings.TrimSuffix(timeoutError, "}") + `,"metadata":{"reason":"execution_unknown"}}`, status: 502},
		{name: "service timeout with authentication rejection stays blocked", body: strings.Replace(timeoutError, "new_api_error", "authentication_error", 1), status: 502},
		{name: "service timeout with invalid parameters stays blocked", body: strings.TrimSuffix(timeoutError, "}") + `,"metadata":{"reason":"invalid input parameters"}}`, status: 502},
		{name: "service timeout with policy rejection stays blocked", body: strings.TrimSuffix(timeoutError, "}") + `,"metadata":{"reason":"content_policy_violation"}}`, status: 502},
		{name: "service timeout must finish reading", body: timeoutError, status: 502, readError: true},
		{name: "service timeout cannot be truncated", body: timeoutError + strings.Repeat(" ", asyncImageProviderErrorBodyLimit), status: 502},
		{name: "service timeout needs valid JSON", body: timeoutError[:len(timeoutError)-1], status: 502},
		{name: "explicit quota rejection", body: quotaError, status: 503, retryable: true},
		{name: "known quota code accepts translated diagnostic and advice", body: `{"error":{"code":"upstream_quota_unavailable","type":"new_api_error","message":"上游额度暂不可用，请切换供应商或稍后重试"},"retryable":true,"retry_after_seconds":5,"region":"region-a"}`, status: 503, retryable: true},
		{name: "quota categories are case insensitive equivalents", body: `{"error":{"code":"QUOTA_EXHAUSTED","type":"INSUFFICIENT_QUOTA","message":"The upstream quota has been exhausted."},"metadata":{"code":"quota-unavailable","status":"503","type":"insufficient_balance"}}`, status: 503, retryable: true},
		{name: "quota diagnostic without provider specific code", body: `{"error":{"type":"server_error","message":"No available upstream quota. Please retry later."}}`, status: 503, retryable: true},
		{name: "insufficient credits with harmless data and links", body: `{"error":{"code":503,"type":"api_error","message":"Insufficient upstream credits."},"data":{"retry_after_seconds":5,"region":"region-a"},"support_url":"https://provider.example/help","upstream_request_id":"quota-success-trace"}`, status: 503, retryable: true},
		{name: "Chinese balance denial without stable code", body: `{"error":{"type":"upstream_error","message":"上游账户余额不足，稍后重试"}}`, status: 503, retryable: true},
		{name: "capacity denial uses transient submission budget", body: `{"error":{"type":"server_error","message":"Upstream capacity is temporarily unavailable."}}`, status: 503, retryable: true},
		{name: "quota not exhausted is not a denial", body: `{"error":{"type":"server_error","message":"Quota is not exhausted; the service is unavailable."}}`, status: 503},
		{name: "negated insufficient quota is not a denial", body: `{"error":{"type":"server_error","message":"Not insufficient quota; the service could not complete this request."}}`, status: 503},
		{name: "conditional quota advice is not a denial", body: `{"error":{"type":"server_error","message":"If quota is exhausted, please add credits."}}`, status: 503},
		{name: "unrelated quota and availability phrases are not combined", body: `{"error":{"type":"server_error","message":"Quota is sufficient. Image service is unavailable."}}`, status: 503},
		{name: "Chinese negated balance denial is not a denial", body: `{"error":{"type":"server_error","message":"不是余额不足，服务暂不可用"}}`, status: 503},
		{name: "Chinese unrelated quota and network clauses are not combined", body: `{"error":{"type":"server_error","message":"额度充足，网络不可用"}}`, status: 503},
		{name: "quota message cannot override authentication code", body: `{"error":{"code":"invalid_api_key","type":"upstream_error","message":"Insufficient upstream credits."}}`, status: 503},
		{name: "quota metadata category cannot hide policy", body: strings.TrimSuffix(quotaError, "}") + `,"metadata":{"code":"quota_exhausted_content_policy_violation"}}`, status: 503},
		{name: "quota metadata category cannot hide acceptance", body: strings.TrimSuffix(quotaError, "}") + `,"metadata":{"type":"quota_unavailable_task_accepted"}}`, status: 503},
		{name: "quota primary category cannot hide acceptance", body: `{"error":{"code":"quota_unavailable_task_accepted","type":"server_error","message":"Quota unavailable."}}`, status: 503},
		{name: "quota semantic denial cannot authorize other HTTP status", body: `{"error":{"code":"insufficient_quota","message":"Quota exhausted."}}`, status: 504},
		{name: "quota rejection with status metadata", body: strings.TrimSuffix(quotaError, "}") + `,"success":false,"status":"service_unavailable","code":503,"data":null,"metadata":{"upstream":{"status":"503","code":"upstream_quota_unavailable","type":"service_unavailable","trace_id":"quota-trace"}}}`, status: 503, retryable: true},
		{name: "quota error type supplies missing code", body: `{"error":{"type":"upstream_quota_unavailable","message":"The selected upstream image service has no available quota. Please retry shortly."}}`, status: 503, retryable: true},
		{name: "quota code requires service unavailable status", body: quotaError, status: 502},
		{name: "generic gateway failure is not a quota rejection", body: gatewayError, status: 503},
		{name: "quota rejection with conflicting status", body: strings.TrimSuffix(quotaError, "}") + `,"metadata":{"status":502}}`, status: 503},
		{name: "quota rejection with conflicting gateway name", body: strings.TrimSuffix(quotaError, "}") + `,"metadata":{"type":"bad_gateway"}}`, status: 503},
		{name: "quota rejection with conflicting error code", body: strings.TrimSuffix(quotaError, "}") + `,"metadata":{"code":"upstream_request_failed"}}`, status: 503},
		{name: "quota rejection with accepted task", body: strings.TrimSuffix(quotaError, "}") + `,"metadata":{"task_id":"accepted-task"}}`, status: 503},
		{name: "quota rejection with accepted status", body: strings.TrimSuffix(quotaError, "}") + `,"metadata":{"accepted":true}}`, status: 503},
		{name: "quota rejection with output", body: strings.TrimSuffix(quotaError, "}") + `,"data":[{"url":"https://result.example/image.png"}]}`, status: 503},
		{name: "quota rejection with policy signal", body: strings.Replace(quotaError, "new_api_error", "content_policy_violation", 1), status: 503},
		{name: "quota rejection read failure", body: quotaError, status: 503, readError: true},
		{name: "quota rejection truncated response", body: quotaError + strings.Repeat(" ", asyncImageProviderErrorBodyLimit), status: 503},
		{name: "empty failed envelope", body: strings.TrimSuffix(gatewayError, "}") + `,"success":false,"status":"error","code":502,"data":null}`, status: 502, retryable: true},
		{name: "top level failure diagnostic", body: strings.TrimSuffix(gatewayError, "}") + `,"message":"The upstream image service could not complete the image request. Please retry shortly."}`, status: 502, retryable: true},
		{name: "error type supplies missing code", body: `{"error":{"type":"upstream_request_failed","message":"Please retry shortly."}}`, status: 502, retryable: true},
		{name: "error type supplies null code", body: `{"error":{"code":null,"type":"upstream_request_failed","message":"Please retry shortly."}}`, status: 502, retryable: true},
		{name: "error type supplies empty code", body: `{"error":{"code":"","type":"upstream_request_failed","message":"Please retry shortly."}}`, status: 502, retryable: true},
		{name: "error type cannot override conflicting code", body: `{"error":{"code":"do_request_failed","type":"upstream_request_failed","message":"Please retry shortly."}}`, status: 502},
		{name: "request trace metadata", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"request_id":"upstream-request-1","trace":{"trace_id":"trace-1","attempt":2,"region":"region-a"}}`, 1), status: 502, retryable: true},
		{name: "envelope trace metadata", body: strings.TrimSuffix(gatewayError, "}") + `,"request_id":"gateway-request-1","trace_id":"trace-1","metadata":{"request_id":"upstream-request-1"}}`, status: 502, retryable: true},
		{name: "empty output fields", body: strings.TrimSuffix(gatewayError, "}") + `,"success":false,"data":[],"result":null,"task_id":""}`, status: 502, retryable: true},
		{name: "successful envelope", body: strings.TrimSuffix(gatewayError, "}") + `,"success":true}`, status: 502},
		{name: "running envelope", body: strings.TrimSuffix(gatewayError, "}") + `,"status":"running"}`, status: 502},
		{name: "conflicting envelope code", body: strings.TrimSuffix(gatewayError, "}") + `,"code":"invalid_api_key"}`, status: 502},
		{name: "metadata accepted task", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"upstream":{"task_id":"accepted-task"}}`, 1), status: 502},
		{name: "metadata generation receipt", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"generation_id":"gen-123"}`, 1), status: 502},
		{name: "metadata operation receipt", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"operation_id":"op-123"}`, 1), status: 502},
		{name: "metadata prediction receipt", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"prediction_id":"pred-123"}`, 1), status: 502},
		{name: "metadata choices output", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"choices":[{"message":{"content":"generated output"}}]}`, 1), status: 502},
		{name: "metadata content output", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"content":"generated output"}`, 1), status: 502},
		{name: "metadata nested receipt ID", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"receipts":[{"id":"accepted-job"}]}`, 1), status: 502},
		{name: "metadata running job", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"upstream":{"state":"processing"}}`, 1), status: 502},
		{name: "metadata success", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"upstream":{"success":true}}`, 1), status: 502},
		{name: "metadata output", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"response":{"images":[{"url":"https://result.example/image.png"}]}}`, 1), status: 502},
		{name: "metadata policy rejection", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"upstream":{"reason":"content_policy_violation"}}`, 1), status: 502},
		{name: "metadata authentication rejection", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"upstream":{"code":"invalid_api_key"}}`, 1), status: 502},
		{name: "metadata input rejection", body: strings.Replace(gatewayError, `"type":"new_api_error"`, `"type":"new_api_error","metadata":{"upstream":{"message":"unsupported_image_dimensions"}}`, 1), status: 502},
		{name: "raw diagnostic beyond retained limit", body: strings.Replace(gatewayError, "Please retry shortly.", strings.Repeat("x", asyncImageProviderMessageLimit+20)+" accepted task_id=already-submitted", 1), status: 502},
		{name: "different status", body: gatewayError, status: 504},
		{name: "different error code", body: strings.Replace(gatewayError, "upstream_request_failed", "do_request_failed", 1), status: 502},
		{name: "read failure", body: gatewayError, status: 502, readError: true},
		{name: "truncated response", body: gatewayError + strings.Repeat(" ", asyncImageProviderErrorBodyLimit), status: 502},
		{name: "invalid JSON", body: gatewayError[:len(gatewayError)-1], status: 502},
		{name: "HTML response", body: "<html>Bad Gateway</html>", status: 502},
		{name: "empty response", status: 502},
		{name: "accepted task evidence", body: strings.TrimSuffix(gatewayError, "}") + `,"task_id":"already-accepted"}`, status: 502},
		{name: "result evidence", body: strings.TrimSuffix(gatewayError, "}") + `,"data":[{"url":"https://result.example/image.png"}]}`, status: 502},
		{name: "policy signal", body: strings.Replace(gatewayError, "new_api_error", "content_policy_violation", 1), status: 502},
		{name: "authentication signal", body: strings.Replace(gatewayError, "new_api_error", "authentication_error", 1), status: 502},
		{name: "parameter signal", body: strings.Replace(gatewayError, "The upstream image service could not complete the image request. Please retry shortly.", "unsupported_image_dimensions", 1), status: 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reader io.Reader = strings.NewReader(tc.body)
			if tc.readError {
				reader = io.MultiReader(reader, iotest.ErrReader(io.ErrUnexpectedEOF))
			}
			failure := ClassifyOpenAIAsyncImageHTTPFailure(t.Context(), &http.Response{StatusCode: tc.status, Body: io.NopCloser(reader)}, "")
			assert.Equal(t, tc.retryable, failure.RetryableHTTPResponse)
			if tc.retryable {
				assert.Equal(t, 606, failure.Code, "validated gateway rejections use the existing transient budget")
			}
			assert.False(t, failure.SynchronousRetryableResponse, "the HTTP classifier cannot infer the upstream execution protocol")
			assert.False(t, failure.UpstreamTerminal)
		})
	}
}

func TestAsyncImageSubmissionRejectionAndReferenceTimeoutClassification(t *testing.T) {
	const serviceError = `{"error":{"code":"invalid_request","type":"new_api_error","message":"service error, please try again later."}}`
	const creationError = `{"error":{"type":"new_api_error","message":"上游创建任务失败，状态码:502"}}`
	const capacityError = `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"排队等待可用账户槽位超时，当前并发已满"}}`
	const processingError = `{"error":{"message":"请求处理失败，请提供请求 ID 联系支持"}}`
	for _, tc := range []struct {
		name, body string
		status     int
		code       int
		timeout    bool
		switchable bool
		readError  bool
		rejected   bool
		gemini     bool
	}{
		{name: "Gemini concurrency refusal switches account", status: 400, body: capacityError, code: 603, rejected: true, gemini: true},
		{name: "request processing refusal switches account", status: 400, body: processingError, code: 606, rejected: true},
		{name: "generic invalid request service error switches account", status: 400, body: serviceError, code: 606, rejected: true},
		{name: "Gemini generic service error switches account", status: 400, body: serviceError, code: 606, rejected: true, gemini: true},
		{name: "service error with receipt stays terminal", status: 400, body: strings.TrimSuffix(serviceError, "}") + `,"metadata":{"task_id":"accepted-job"}}`, code: 604},
		{name: "service error with output stays terminal", status: 400, body: strings.TrimSuffix(serviceError, "}") + `,"data":[{"url":"https://result.example/image.png"}]}`, code: 604},
		{name: "service error with unknown execution stays blocked", status: 400, body: strings.TrimSuffix(serviceError, "}") + `,"metadata":{"reason":"execution_unknown"}}`, code: 604},
		{name: "service error with input rejection stays terminal", status: 400, body: strings.TrimSuffix(serviceError, "}") + `,"metadata":{"reason":"invalid input parameters"}}`, code: 604},
		{name: "service error with authentication type stays terminal", status: 400, body: strings.Replace(serviceError, "new_api_error", "authentication_error", 1), code: 604},
		{name: "service error with policy rejection stays terminal", status: 400, body: strings.TrimSuffix(serviceError, "}") + `,"metadata":{"reason":"content_policy_violation"}}`, code: 604},
		{name: "service error requires exact diagnostic", status: 400, body: strings.Replace(serviceError, "service error, please try again later.", "If service error, please try again later.", 1), code: 604},
		{name: "service error must finish reading", status: 400, body: serviceError, code: 610, readError: true},
		{name: "service error cannot be truncated", status: 400, body: serviceError + strings.Repeat(" ", asyncImageProviderErrorBodyLimit), code: 604},
		{name: "service error needs valid JSON", status: 400, body: serviceError[:len(serviceError)-1], code: 610},
		{name: "English concurrent slots refusal", status: 400, body: `{"error":{"code":"400","type":"invalid_request_error","message":"Concurrent execution slots are full. Retry later."}}`, code: 603, rejected: true},
		{name: "resource pool exhausted refusal", status: 400, body: `{"error":{"message":"Upstream resource pool exhausted"}}`, code: 603, rejected: true},
		{name: "English request processing refusal", status: 400, body: `{"error":{"message":"Request processing failed. Provide the request ID to support."}}`, code: 606, rejected: true},
		{name: "unable to process request refusal", status: 400, body: `{"error":{"type":"new_api_error","message":"Unable to process the request; contact support."}}`, code: 606, rejected: true},
		{name: "provider temporary refusal with generic input code", status: 400, body: `{"error":{"code":"invalid_request","message":"service error, please try again later."}}`, code: 606, rejected: true},
		{name: "provider temporary refusal with API wrapper", status: 400, body: `{"error":{"code":"invalid_request","type":"openai_error","message":"service error, please try again later."}}`, code: 606, rejected: true},
		{name: "provider wrapper does not broaden other processing errors", status: 400, body: `{"error":{"code":"invalid_request","type":"openai_error","message":"Request processing failed."}}`, code: 604},
		{name: "provider temporary refusal cannot hide accepted task", status: 400, body: `{"error":{"code":"invalid_request","message":"service error, please try again later."},"task_id":"accepted-job"}`, code: 604},
		{name: "provider temporary refusal cannot hide output", status: 400, body: `{"error":{"code":"invalid_request","message":"service error, please try again later."},"data":[{"url":"https://result.example/image.png"}]}`, code: 604},
		{name: "provider temporary refusal must be fully read", status: 400, body: `{"error":{"code":"invalid_request","message":"service error, please try again later."}}`, code: 610, readError: true},
		{name: "provider temporary refusal cannot change authorization", status: 403, body: `{"error":{"code":"invalid_request","message":"service error, please try again later."}}`, code: 604},
		{name: "similar input rejection is not retryable", status: 400, body: `{"error":{"code":"invalid_request","message":"service error, please try again later. Invalid dimensions"}}`, code: 604},
		{name: "negated full capacity cannot fall back to capacity code", status: 400, body: `{"error":{"message":"Upstream capacity is not full; request processing did not fail"}}`, code: 610},
		{name: "conditional capacity advice is not a refusal", status: 400, body: `{"error":{"message":"If upstream capacity is full, retry later"}}`, code: 610},
		{name: "capacity compound negation is not a refusal", status: 400, body: `{"error":{"message":"Capacity has not been exhausted"}}`, code: 610},
		{name: "English processing failure negation is terminal", status: 400, body: `{"error":{"message":"No request processing failure occurred"}}`, code: 610},
		{name: "Chinese processing failure negation is terminal", status: 400, body: `{"error":{"message":"没有请求处理失败"}}`, code: 610},
		{name: "conditional capacity does not change processing budget", status: 400, body: `{"error":{"message":"请求处理失败；如果并发已满，请重试"}}`, code: 606, rejected: true},
		{name: "explicit capacity is more specific than request failure", status: 400, body: `{"error":{"message":"并发已满；请求处理失败"}}`, code: 603, rejected: true},
		{name: "resource download timeout is not concurrency", status: 400, body: `{"error":{"message":"素材资源下载超时"}}`, code: 610},
		{name: "URL capacity words cannot authorize retry", status: 400, body: `{"error":{"message":"Request failed; see https://provider.example/capacity_full"}}`, code: 610},
		{name: "trace ID capacity words cannot authorize retry", status: 400, body: `{"error":{"message":"Request failed; request_id=capacity_full"}}`, code: 610},
		{name: "Chinese request ID cannot authorize retry", status: 400, body: `{"error":{"message":"请求失败；请求 ID：capacity_full"}}`, code: 610},
		{name: "trace ID processing words cannot authorize retry", status: 400, body: `{"error":{"message":"Request failed; trace-id:request_processing_failed"}}`, code: 610},
		{name: "opaque ID cannot change processing budget", status: 400, body: `{"error":{"message":"Request processing failed; request_id=capacity_full"}}`, code: 606, rejected: true},
		{name: "bare capacity fallback cannot bypass accepted metadata", status: 400, body: `{"error":{"message":"Capacity check failed"},"metadata":{"accepted":true}}`, code: 610},
		{name: "capacity with structured queued state is not a refusal", status: 400, body: `{"error":{"message":"Upstream capacity is full","metadata":{"state":"queued"}}}`, code: 610},
		{name: "capacity with accepted receipt cannot fall back", status: 400, body: `{"error":{"message":"Upstream capacity is full","metadata":{"accepted":true,"task_id":"job-1"}}}`, code: 610},
		{name: "capacity with output cannot fall back", status: 400, body: `{"error":{"message":"Upstream capacity is full"},"data":[{"url":"https://result.example/image.png"}]}`, code: 610},
		{name: "capacity authentication code is not generic", status: 400, body: `{"error":{"code":"unauthorized","message":"Upstream capacity is full"}}`, code: 610},
		{name: "capacity unknown acceptance remains blocked", status: 400, body: `{"error":{"message":"Upstream capacity is full; execution_unknown"}}`, code: 610},
		{name: "capacity body must finish reading", status: 400, body: capacityError, readError: true, code: 610},
		{name: "capacity response may not be truncated", status: 400, body: `{"error":{"message":"Upstream capacity is full"}}` + strings.Repeat(" ", asyncImageProviderErrorBodyLimit), code: 610},
		{name: "capacity safety refusal stays terminal", status: 400, body: `{"error":{"message":"Upstream capacity is full; safety violation"}}`, code: 601},
		{name: "processing input parameters are terminal", status: 400, body: `{"error":{"message":"Request processing failed: invalid input parameters","param":"n"}}`, code: 610},
		{name: "processing authentication type is terminal", status: 400, body: `{"error":{"type":"authentication_error","message":"Request processing failed"}}`, code: 610},
		{name: "processing unknown provider code is terminal", status: 400, body: `{"error":{"code":"request_transport_failed","message":"Request processing failed"}}`, code: 610},
		{name: "processing output success cannot retry", status: 400, body: `{"error":{"message":"Request processing failed"},"success":true}`, code: 610},
		{name: "processing raw execution marker prevents retry", status: 400, body: `{"error":{"message":"Request processing failed; execution_unknown"}}`, code: 610},
		{name: "processing raw submission marker prevents retry", status: 400, body: `{"error":{"message":"Request processing failed; submission_unknown"}}`, code: 610},
		{name: "unknown execution beyond retained diagnostic still prevents retry", status: 400, body: `{"error":{"message":"Request processing failed` + strings.Repeat(" extra detail", asyncImageProviderMessageLimit/8) + `; execution_unknown"}}`, code: 610},
		{name: "explicit native task creation rejection", status: 500, body: creationError, code: 606, rejected: true},
		{name: "task creation diagnostic needs its HTTP status", status: 502, body: creationError, code: 606},
		{name: "ambiguous server error is not a creation refusal", status: 500, body: `{"error":{"message":"Upstream request failed"}}`, code: 606},
		{name: "creation refusal cannot override a transport error code", status: 500, body: strings.Replace(creationError, `"type":"new_api_error"`, `"type":"new_api_error","code":"do_request_failed"`, 1), code: 606},
		{name: "creation refusal cannot contain a task receipt", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"metadata":{"task_id":"accepted-task"}}`, code: 606},
		{name: "creation refusal cannot contain output", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"data":[{"url":"https://result.example/image.png"}]}`, code: 606},
		{name: "creation refusal cannot contain inline media", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"metadata":{"video":"opaque-output"}}`, code: 606},
		{name: "creation refusal cannot contradict policy", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"metadata":{"reason":"content_policy_violation"}}`, code: 606},
		{name: "creation refusal cannot contradict moderation", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"metadata":{"reason":"content moderation rejected"}}`, code: 606},
		{name: "creation refusal cannot contradict Chinese review", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"metadata":{"reason":"审核未通过"}}`, code: 606},
		{name: "creation refusal cannot contradict uncertain acceptance", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"metadata":{"reason":"execution_unknown"}}`, code: 606},
		{name: "creation refusal cannot contradict authentication", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"metadata":{"reason":"unauthorized"}}`, code: 606},
		{name: "creation refusal cannot contradict parameters", status: 500, body: strings.TrimSuffix(creationError, "}") + `,"metadata":{"reason":"invalid parameter"}}`, code: 606},
		{name: "creation refusal read must finish", status: 500, body: creationError, readError: true, code: 606},
		{name: "creation refusal response cannot be truncated", status: 500, body: creationError + strings.Repeat(" ", asyncImageProviderErrorBodyLimit), code: 606},
		{name: "creation refusal needs valid JSON", status: 500, body: creationError[:len(creationError)-1], code: 606},
		{name: "empty explicit rejection", status: 400, code: 603, switchable: true},
		{name: "unreadable rejection is not empty", status: 400, code: 610, readError: true},
		{name: "truncated rejection is not empty", status: 400, body: strings.Repeat(" ", asyncImageProviderErrorBodyLimit+1), code: 610},
		{name: "empty error object", status: 400, body: `{"error":{}}`, code: 603, switchable: true},
		{name: "generic error code without diagnostic", status: 400, body: `{"error":{"code":400}}`, code: 603, switchable: true},
		{name: "ordinary diagnostic does not authorize failover", status: 400, body: `{"error":{"message":"Invalid request body"}}`, code: 610},
		{name: "non JSON diagnostic is not empty", status: 400, body: "<html>access denied</html>", code: 610},
		{name: "top level authentication error is not empty", status: 400, body: `{"code":"unauthorized"}`, code: 610},
		{name: "top level policy error is not empty", status: 400, body: `{"type":"content_policy_violation"}`, code: 610},
		{name: "nested authentication type cannot switch", status: 400, body: `{"error":{"code":400,"type":"authentication_error"}}`, code: 610},
		{name: "accepted identifier cannot switch", status: 400, body: `{"task_id":"possibly-accepted-job"}`, code: 610},
		{name: "authorization rejection cannot switch", status: 401, code: 610},
		{name: "unclassified input rejection cannot switch", status: 422, code: 610},
		{name: "Chinese reference material timeout", status: 400, body: `{"error":{"message":"参考素材下载超时（建连>4s 或读取>15s）"}}`, code: 602, timeout: true},
		{name: "English reference material timeout", status: 400, body: `{"error":{"message":"reference material download timed out"}}`, code: 602, timeout: true},
		{name: "reference image total download budget exceeded", status: 400, body: `{"error":{"code":400,"message":"Reference image download exceeded its total time budget for https://signed.example/reference.jpg (budgetMs=35000; reason=timeout)"}}`, code: 602, timeout: true},
		{name: "reference image total download budget without timeout suffix", status: 400, body: `{"error":{"code":400,"message":"Reference image download exceeded its total time budget"}}`, code: 602, timeout: true},
		{name: "reference image download safety rejection stays terminal", status: 400, body: `{"error":{"message":"Reference image download exceeded its total time budget; safety review did not pass"}}`, code: 601},
		{name: "reference image download byte limit stays terminal", status: 400, body: `{"error":{"message":"Reference image download failed: image size exceeds limit"}}`, code: 604},
		{name: "reference material link is unreachable", status: 400, body: `{"error":{"message":"参考素材链接无法访问（域名/端口不可达）"}}`, code: 602},
		{name: "reference image cannot be downloaded", status: 400, body: `{"error":{"message":"无法下载参考图，请确认链接可直接访问，且未过期或要求登录"}}`, code: 602},
		{name: "reference material DNS fails", status: 400, body: `{"error":{"message":"参考素材域名解析失败（image.example.com），请确认链接可公开访问"}}`, code: 602},
		{name: "ambiguous reference upload stays unclassified", status: 400, body: `{"error":{"message":"参考图上传失败，请检查文件格式与大小后重试"}}`, code: 610},
		{name: "reference image link is unreachable", status: 400, body: `{"error":{"message":"参考图链接无法访问（域名/端口不可达）"}}`, code: 602},
		{name: "unrelated link error remains unclassified", status: 400, body: `{"error":{"message":"Webhook link is unreachable"}}`, code: 610},
		{name: "reference link safety rejection stays terminal", status: 400, body: `{"error":{"message":"参考素材链接无法访问；内容安全审核失败"}}`, code: 601},
		{name: "reference policy rejection remains terminal", status: 400, body: `{"error":{"message":"content_policy: reference material download timeout"}}`, code: 601},
		{name: "reference byte limit remains terminal", status: 400, body: `{"error":{"message":"reference material download: image size exceeds limit"}}`, code: 604},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := io.NopCloser(strings.NewReader(tc.body))
			if tc.readError {
				body = io.NopCloser(iotest.ErrReader(errors.New("response interrupted")))
			}
			response := &http.Response{StatusCode: tc.status, Body: body}
			failure := ClassifyOpenAIAsyncImageHTTPFailure(t.Context(), response, "")
			if tc.gemini {
				response.Body = io.NopCloser(strings.NewReader(tc.body))
				failure = ClassifyGeminiAsyncImageHTTPFailure(t.Context(), response)
			}
			assert.Equal(t, tc.code, failure.Code)
			assert.Equal(t, tc.rejected, failure.SubmissionRejected)
			assert.Equal(t, tc.timeout, IsImageReferenceDownloadTimeout(failure))
			assert.Equal(t, tc.switchable, failure.InternalCode == "upstream_image_submission_rejected")
			routing := ImageAccountAttemptRouting([]ImageChannelAttempt{{ChannelId: 1, KeyFingerprint: "failed-account", CredentialFingerprint: "same-credential", Dispatched: true, FinishedAt: 1, Code: failure.Code, HTTPStatus: failure.HTTPStatus, ErrorMessage: failure.Message, ProviderCode: failure.ProviderCode, ProviderStatus: failure.ProviderStatus}}, 2, "openai", 3)
			assert.Equal(t, tc.switchable, len(routing.IncompatibleAccounts) > 0)
			if tc.switchable {
				assert.Contains(t, routing.IncompatibleCredentials, "same-credential")
			}
		})
	}
}

func TestClassifyGeminiAsyncImageHTTPFailurePreservesProviderDiagnostics(t *testing.T) {
	testCases := []struct {
		name         string
		body         string
		header       http.Header
		expectedCode int
		providerCode string
		requestID    string
		message      string
		fallback     bool
		httpStatus   int
		internalCode string
		readError    bool
		truncated    bool
	}{
		{name: "size compatibility rejection", body: `{"error":{"code":"image_size_not_supported","message":"No eligible upstream image provider supports the requested image size or resolution tier. Adjust size/resolution or select a compatible route."}}`, expectedCode: 603, providerCode: "image_size_not_supported", message: "resolution tier", httpStatus: http.StatusUnprocessableEntity, internalCode: "upstream_image_route_incompatible"},
		{name: "compatibility rejection without provider code", body: `{"error":{"message":"No eligible upstream image provider supports the requested image size or resolution tier. Adjust size/resolution or select a compatible route."}}`, expectedCode: 603, message: "resolution tier", internalCode: "upstream_image_route_incompatible"},
		{name: "ordinary dimension rejection stays terminal", body: `{"error":{"code":"invalid_request","message":"unsupported_image_dimensions: dimensions must be even"}}`, expectedCode: 604, providerCode: "invalid_request", message: "dimensions must be even", httpStatus: http.StatusUnprocessableEntity},
		{name: "compatibility wording cannot override safety", body: `{"error":{"code":"image_size_not_supported","message":"No eligible upstream image provider supports the requested image size or resolution tier; safety review did not pass"}}`, expectedCode: 601, providerCode: "image_size_not_supported", message: "safety review", httpStatus: http.StatusUnprocessableEntity},
		{name: "provider safety status precedes compatibility code", body: `{"error":{"code":"image_size_not_supported","message":"No eligible upstream image provider supports the requested image size or resolution tier.","status":"SAFETY"}}`, expectedCode: 601, providerCode: "image_size_not_supported", message: "resolution tier", httpStatus: http.StatusUnprocessableEntity},
		{name: "authorization is not compatibility rejection", body: `{"error":{"code":"image_size_not_supported","message":"No eligible upstream image provider supports the requested image size or resolution tier."}}`, expectedCode: 610, providerCode: "image_size_not_supported", message: "resolution tier", httpStatus: http.StatusForbidden},
		{name: "provider reference compatibility rejection", body: `{"error":{"code":400,"message":"Provider API error: Only a specific YouTube video URL is supported (request id: provider-reference-request)"}}`, expectedCode: 603, providerCode: "400", message: "Only a specific YouTube", internalCode: "upstream_image_reference_incompatible", fallback: true},
		{name: "provider wrapper allows verified local reference fallback", body: `{"error":{"code":400,"type":"openai_error","message":"Provider API error: Only a specific YouTube video URL is supported (request id: provider-reference-request)"}}`, expectedCode: 603, providerCode: "400", message: "Only a specific YouTube", internalCode: "upstream_image_reference_incompatible", fallback: true},
		{name: "provider wrapper with accepted job cannot fall back", body: `{"error":{"code":400,"type":"openai_error","message":"Only a specific YouTube video URL is supported"},"task_id":"accepted-job"}`, expectedCode: 610, providerCode: "400", message: "Only a specific YouTube"},
		{name: "provider wrapper with output cannot fall back", body: `{"error":{"code":400,"type":"openai_error","message":"Only a specific YouTube video URL is supported"},"data":[{"url":"https://result.example/image.png"}]}`, expectedCode: 610, providerCode: "400", message: "Only a specific YouTube"},
		{name: "provider wrapper must be fully read", body: `{"error":{"code":400,"type":"openai_error","message":"Only a specific YouTube video URL is supported"}}`, expectedCode: 610, providerCode: "400", message: "Only a specific YouTube", readError: true},
		{name: "reference compatibility without provider code", body: `{"error":{"message":"Only a specific YouTube video URL is supported"}}`, expectedCode: 603, message: "Only a specific YouTube", internalCode: "upstream_image_reference_incompatible", fallback: true},
		{name: "reference compatibility is case insensitive", body: `{"error":{"code":"400","message":"ONLY A SPECIFIC YOUTUBE VIDEO URL IS SUPPORTED"}}`, expectedCode: 603, providerCode: "400", message: "YOUTUBE", internalCode: "upstream_image_reference_incompatible", fallback: true},
		{name: "fileData requirement with changing request ID", body: `{"error":{"code":400,"type":"openai_error","message":"Provider API error: fileData requires a user YouTube reference or a gateway file_id (request id: another-request-42)"}}`, expectedCode: 603, providerCode: "400", message: "fileData requires", internalCode: "upstream_image_reference_incompatible"},
		{name: "fileData constraint reworded", body: `{"error":{"code":400,"message":"Gateway rejected input: FILE_DATA only accepts a gateway file ID or YouTube URL."}}`, expectedCode: 603, providerCode: "400", message: "only accepts", internalCode: "upstream_image_reference_incompatible"},
		{name: "fileData postfix requirement", body: `{"error":{"code":400,"message":"fileData: a gateway file_id is required"}}`, expectedCode: 603, providerCode: "400", message: "is required", internalCode: "upstream_image_reference_incompatible"},
		{name: "Chinese remote URI requirement", body: `{"error":{"code":400,"message":"远程 URI 仅限 YouTube 视频或网关文件 ID"}}`, expectedCode: 603, providerCode: "400", message: "仅限", internalCode: "upstream_image_reference_incompatible"},
		{name: "fileData rejects remote HTTP links", body: `{"error":{"code":400,"message":"Remote HTTP URLs are not supported in fileData; use inlineData instead."}}`, expectedCode: 603, providerCode: "400", message: "not supported", internalCode: "upstream_image_reference_incompatible"},
		{name: "Chinese fileData transport restriction", body: `{"error":{"code":400,"message":"fileData 仅支持 YouTube 链接或网关 file_id，请更换参考图传输方式"}}`, expectedCode: 603, providerCode: "400", message: "仅支持", internalCode: "upstream_image_reference_incompatible"},
		{name: "YouTube constraint reworded preserves local fallback", body: `{"error":{"code":400,"message":"This provider supports only YouTube video links."}}`, expectedCode: 603, providerCode: "400", message: "supports only", internalCode: "upstream_image_reference_incompatible", fallback: true},
		{name: "negated fileData requirement remains terminal", body: `{"error":{"code":400,"message":"fileData does not require a gateway file_id or a YouTube reference"}}`, expectedCode: 610, providerCode: "400", message: "does not require"},
		{name: "conditional fileData advice remains terminal", body: `{"error":{"code":400,"message":"If fileData requires a YouTube reference or a gateway file_id, try a different input"}}`, expectedCode: 610, providerCode: "400", message: "If fileData"},
		{name: "quoted fileData request text remains terminal", body: `{"error":{"code":400,"message":"Invalid input: prompt contains fileData requires a user YouTube reference or a gateway file_id"}}`, expectedCode: 610, providerCode: "400", message: "prompt contains"},
		{name: "fileData constraint cannot hide accepted receipt", body: `{"error":{"code":400,"message":"fileData requires a user YouTube reference or a gateway file_id"},"metadata":{"task_id":"already-accepted"}}`, expectedCode: 610, providerCode: "400", message: "fileData requires"},
		{name: "fileData constraint cannot hide output", body: `{"error":{"code":400,"message":"fileData requires a user YouTube reference or a gateway file_id"},"data":[{"url":"https://result.example/image.png"}]}`, expectedCode: 610, providerCode: "400", message: "fileData requires"},
		{name: "fileData constraint cannot authorize read failure", body: `{"error":{"code":400,"message":"fileData requires a user YouTube reference or a gateway file_id"}}`, expectedCode: 610, providerCode: "400", message: "fileData requires", readError: true},
		{name: "fileData constraint cannot authorize truncated response", body: `{"error":{"code":400,"message":"fileData requires a user YouTube reference or a gateway file_id"}}`, expectedCode: 610, providerCode: "400", message: "fileData requires", truncated: true},
		{name: "fileData constraint retains safety precedence", body: `{"error":{"code":400,"message":"fileData requires a user YouTube reference or a gateway file_id; safety review did not pass"}}`, expectedCode: 601, providerCode: "400", message: "safety review"},
		{name: "fileData moderation rejection cannot switch", body: `{"error":{"code":400,"message":"fileData requires a YouTube reference or gateway file_id; moderation rejected"}}`, expectedCode: 610, providerCode: "400", message: "moderation rejected"},
		{name: "fileData nested review contradiction cannot switch", body: `{"error":{"code":400,"message":"fileData requires a YouTube reference or gateway file_id"},"metadata":{"reason":"审核未通过"}}`, expectedCode: 610, providerCode: "400", message: "fileData requires"},
		{name: "fileData ordinary parameter rejection cannot switch", body: `{"error":{"code":400,"message":"fileData requires a YouTube reference or gateway file_id; prompt parameter is invalid"}}`, expectedCode: 610, providerCode: "400", message: "parameter is invalid"},
		{name: "fileData credential rejection cannot switch", body: `{"error":{"code":403,"message":"fileData requires a user YouTube reference or a gateway file_id"}}`, expectedCode: 610, providerCode: "403", message: "fileData requires", httpStatus: http.StatusForbidden},
		{name: "fileData unknown acceptance cannot switch", body: `{"error":{"code":400,"message":"fileData requires a user YouTube reference or a gateway file_id; execution status unknown"}}`, expectedCode: 610, providerCode: "400", message: "execution status unknown"},
		{name: "fileData corrupt image remains terminal", body: `{"error":{"code":400,"message":"Invalid image container in fileData; requires a user YouTube reference or a gateway file_id"}}`, expectedCode: 610, providerCode: "400", message: "Invalid image"},
		{name: "generic YouTube input error remains terminal", body: `{"error":{"code":400,"message":"The supplied YouTube video URL is invalid"}}`, expectedCode: 610, providerCode: "400", message: "YouTube video URL is invalid"},
		{name: "quoted request text is not a reference rejection", body: `{"error":{"code":400,"message":"Invalid input: prompt contains Only a specific YouTube video URL is supported"}}`, expectedCode: 610, providerCode: "400", message: "prompt contains"},
		{name: "reference compatibility cannot override safety", body: `{"error":{"code":400,"message":"Only a specific YouTube video URL is supported; safety review did not pass"}}`, expectedCode: 601, providerCode: "400", message: "safety review"},
		{name: "provider safety status precedes reference compatibility", body: `{"error":{"code":400,"message":"Only a specific YouTube video URL is supported","status":"SAFETY"}}`, expectedCode: 601, providerCode: "400", message: "YouTube"},
		{name: "authorization is not reference compatibility", body: `{"error":{"code":403,"message":"Only a specific YouTube video URL is supported"}}`, expectedCode: 610, providerCode: "403", message: "YouTube", httpStatus: http.StatusForbidden},
		{name: "server failure is not reference rejection", body: `{"error":{"code":500,"message":"Only a specific YouTube video URL is supported"}}`, expectedCode: 606, providerCode: "500", message: "YouTube", httpStatus: http.StatusInternalServerError},
		{name: "reference fetch timeout", body: `{"error":{"code":400,"message":"reference image fetch: context deadline exceeded"}}`, expectedCode: 602, providerCode: "400", message: "reference image fetch", fallback: true},
		{name: "explicit fetch code with echoed credential remains recoverable", body: `{"error":{"code":"image_fetch_failed","message":"image_url fetch failed for https://signed.example/image.png?token=private-key; authorization=Bearer private-key api_key=private-key"}}`, expectedCode: 602, providerCode: "image_fetch_failed", message: "image_url fetch failed", fallback: true},
		{name: "explicit fetch code cannot hide accepted task", body: `{"error":{"code":"image_fetch_failed","message":"image_url fetch failed; authorization=Bearer private-key"},"task_id":"accepted-job"}`, expectedCode: 610, providerCode: "image_fetch_failed", message: "image_url fetch failed"},
		{name: "quoted input is not an explicit reference fetch failure", body: `{"error":{"code":400,"type":"openai_error","message":"Invalid input: prompt contains image_url fetch failed"}}`, expectedCode: 610, providerCode: "400", message: "prompt contains"},
		{name: "reference image download refusal", body: `{"error":{"code":400,"type":"openai_error","message":"无法下载参考图，请确认链接可直接访问，且未过期或要求登录"}}`, expectedCode: 602, providerCode: "400", message: "无法下载参考图", fallback: true},
		{name: "reference material DNS refusal", body: `{"error":{"code":400,"message":"参考素材域名解析失败（image.example.com），请确认链接可公开访问"}}`, expectedCode: 602, providerCode: "400", message: "参考素材域名解析失败", fallback: true},
		{name: "Chinese accepted task in diagnostic cannot authorize fallback", body: `{"error":{"code":400,"message":"参考素材域名解析失败，但任务已受理"}}`, expectedCode: 610, providerCode: "400", message: "参考素材域名解析失败"},
		{name: "Chinese unknown result in diagnostic cannot authorize fallback", body: `{"error":{"code":400,"message":"无法下载参考图，结果未知"}}`, expectedCode: 610, providerCode: "400", message: "无法下载参考图"},
		{name: "reference download accepted HTTP metadata cannot authorize fallback", body: `{"error":{"code":400,"message":"无法下载参考图"},"metadata":{"http_status":202}}`, expectedCode: 610, providerCode: "400", message: "无法下载参考图"},
		{name: "reference download accepted upstream status cannot authorize fallback", body: `{"error":{"code":400,"message":"无法下载参考图"},"metadata":{"upstream_status_code":"202"}}`, expectedCode: 610, providerCode: "400", message: "无法下载参考图"},
		{name: "reference download accepted timestamp cannot authorize fallback", body: `{"error":{"code":400,"message":"无法下载参考图"},"metadata":{"accepted_at":"2026-10-29T22:00:00Z"}}`, expectedCode: 610, providerCode: "400", message: "无法下载参考图"},
		{name: "reference download rejected HTTP metadata remains recoverable", body: `{"error":{"code":400,"message":"无法下载参考图"},"metadata":{"http_status":400}}`, expectedCode: 602, providerCode: "400", message: "无法下载参考图", fallback: true},
		{name: "reference download receipt cannot authorize fallback", body: `{"error":{"code":400,"message":"无法下载参考图，请确认链接可直接访问"},"metadata":{"task_id":"accepted-job"}}`, expectedCode: 610, providerCode: "400", message: "无法下载参考图"},
		{name: "reference download output cannot authorize fallback", body: `{"error":{"code":400,"message":"无法下载参考图，请确认链接可直接访问"},"result":{"url":"https://result.example/image.png"}}`, expectedCode: 610, providerCode: "400", message: "无法下载参考图"},
		{name: "reference download read failure cannot authorize fallback", body: `{"error":{"code":400,"message":"无法下载参考图，请确认链接可直接访问"}}`, expectedCode: 610, providerCode: "400", message: "无法下载参考图", readError: true},
		{name: "reference download truncated response cannot authorize fallback", body: `{"error":{"code":400,"message":"无法下载参考图，请确认链接可直接访问"}}`, expectedCode: 610, providerCode: "400", message: "无法下载参考图", truncated: true},
		{name: "reference image total download budget exceeded", body: `{"error":{"code":400,"message":"Reference image download exceeded its total time budget for https://signed.example/reference.jpg?token=private-key (budgetMs=35000; reason=timeout)"}}`, expectedCode: 602, providerCode: "400", message: "Reference image download exceeded its total time budget", fallback: true},
		{name: "provider reference byte limit compatibility", body: `{"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 603, providerCode: "400", message: "20 MB", internalCode: "upstream_image_reference_incompatible"},
		{name: "reference byte limit upstream error type", body: `{"error":{"code":400,"type":"upstream_error","message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 603, providerCode: "400", message: "20 MB", internalCode: "upstream_image_reference_incompatible"},
		{name: "reference byte limit gateway error type", body: `{"error":{"code":400,"type":"new_api_error","message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 603, providerCode: "400", message: "20 MB", internalCode: "upstream_image_reference_incompatible"},
		{name: "reference byte limit api error type", body: `{"error":{"code":400,"type":"api_error","message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 603, providerCode: "400", message: "20 MB", internalCode: "upstream_image_reference_incompatible"},
		{name: "reference byte limit bad request error type", body: `{"error":{"code":400,"type":"bad_request_error","message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 603, providerCode: "400", message: "20 MB", internalCode: "upstream_image_reference_incompatible"},
		{name: "reference byte limit authentication type stays terminal", body: `{"error":{"code":400,"type":"authentication_error","message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "reference byte limit unknown execution type stays terminal", body: `{"error":{"code":400,"type":"submission_unknown","message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "reference byte limit wrapper cannot hide accepted job", body: `{"error":{"code":400,"type":"upstream_error","message":"reference image exceeds limit: 20 MB limit exceeded","metadata":{"operation_id":"op-123"}}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "generic reference byte limit stays terminal", body: `{"error":{"code":400,"message":"reference image size exceeds 20MB"}}`, expectedCode: 604, providerCode: "400", message: "20MB"},
		{name: "reference byte limit quoted as input is not compatibility", body: `{"error":{"code":400,"message":"Invalid input: prompt contains reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "prompt contains"},
		{name: "reference byte limit safety remains terminal", body: `{"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded; safety review failed"}}`, expectedCode: 601, providerCode: "400", message: "safety"},
		{name: "reference byte limit authentication status cannot switch", body: `{"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded","status":"UNAUTHENTICATED"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "reference byte limit authentication type cannot switch", body: `{"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded","type":"authentication_error"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "reference byte limit forbidden code cannot switch", body: `{"error":{"code":403,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "403", message: "20 MB"},
		{name: "reference byte limit server error is not rejection", body: `{"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB", httpStatus: http.StatusBadGateway},
		{name: "provider reference download dial timeout", body: `{"error":{"code":400,"message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 602, providerCode: "400", message: "Error while downloading", fallback: true},
		{name: "download timeout with upstream diagnostic type", body: `{"error":{"code":400,"type":"upstream_error","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 602, providerCode: "400", message: "Error while downloading", fallback: true},
		{name: "download timeout with gateway diagnostic type", body: `{"error":{"code":400,"type":"new_api_error","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 602, providerCode: "400", message: "Error while downloading", fallback: true},
		{name: "wrapped download read failure cannot authorize retry", body: `{"error":{"code":400,"type":"upstream_error","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading", readError: true},
		{name: "wrapped download receipt cannot authorize retry", body: `{"error":{"code":400,"type":"upstream_error","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout","metadata":{"operation_id":"op-123"}}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading"},
		{name: "raw provider reference download dial timeout", body: `{"error":{"code":400,"message":"Error while downloading https://reference.example/image Get \"https://reference.example/image\": dial tcp 203.0.113.1:443: i/o timeout"}}`, expectedCode: 602, providerCode: "400", message: "Error while downloading", fallback: true},
		{name: "provider download policy rejection stays terminal", body: `{"error":{"code":400,"message":"Error while downloading https://reference.example/image Get \"https://reference.example/image\": dial tcp 203.0.113.1:443: i/o timeout; safety review failed"}}`, expectedCode: 601, providerCode: "400", message: "safety"},
		{name: "unrelated downloading timeout stays unclassified", body: `{"error":{"code":400,"message":"Error while downloading webhook: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "webhook"},
		{name: "quoted provider download timeout stays unclassified", body: `{"error":{"code":400,"message":"Invalid input: Error while downloading https://reference.example/image Get \"https://reference.example/image\": dial tcp 203.0.113.1:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Invalid input"},
		{name: "download timeout without HTTP transport remains unclassified", body: `{"error":{"code":400,"message":"Error while downloading https://reference.example/image: operation timeout"}}`, expectedCode: 610, providerCode: "400", message: "operation timeout"},
		{name: "reference size read failure cannot authorize failover", body: `{"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB", readError: true},
		{name: "reference size truncated response cannot authorize failover", body: `{"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB", truncated: true},
		{name: "reference size task receipt cannot authorize failover", body: `{"task_id":"accepted-job","error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "reference size running metadata cannot authorize failover", body: `{"metadata":{"state":"running"},"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "reference size output cannot authorize failover", body: `{"data":{"output_url":"https://output.example/image"},"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "reference size success cannot authorize failover", body: `{"success":true,"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "reference size harmless tracking metadata is allowed", body: `{"success":false,"data":null,"metadata":{"trace_id":"provider-trace","attempt":2},"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 603, providerCode: "400", message: "20 MB", internalCode: "upstream_image_reference_incompatible"},
		{name: "download read failure cannot authorize retry or local fallback", body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading", readError: true},
		{name: "download truncated response cannot authorize retry or local fallback", body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading", truncated: true},
		{name: "download task receipt cannot authorize retry or local fallback", body: `{"metadata":{"operation_id":"accepted-operation"},"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading"},
		{name: "download result cannot authorize retry", body: `{"result":{"url":"https://output.example/image"},"error":{"code":400,"message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading"},
		{name: "download accepted status cannot authorize retry", body: `{"metadata":{"status":202},"error":{"code":400,"message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading"},
		{name: "download unauthorized response cannot authorize retry", body: `{"error":{"code":400,"message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading", httpStatus: http.StatusUnauthorized},
		{name: "download forbidden code cannot authorize retry", body: `{"error":{"code":403,"message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "403", message: "Error while downloading"},
		{name: "download authentication type cannot authorize retry or local fallback", body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","type":"authentication_error","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading"},
		{name: "download authentication status cannot authorize retry", body: `{"error":{"code":400,"status":"UNAUTHENTICATED","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading"},
		{name: "reference size base64 image cannot authorize failover", body: `{"metadata":{"b64_image":"aW1hZ2U="},"error":{"code":400,"message":"reference image exceeds limit: 20 MB limit exceeded"}}`, expectedCode: 604, providerCode: "400", message: "20 MB"},
		{name: "download base64 image cannot authorize local fallback", body: `{"metadata":{"b64_image":"aW1hZ2U="},"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, expectedCode: 610, providerCode: "400", message: "Error while downloading"},
		{name: "reference fetch without Google envelope fields", body: `{"error":{"message":"reference image fetch: Get https://signed.example/image?token=private: i/o timeout"}}`, expectedCode: 602, message: "reference image fetch", fallback: true},
		{name: "reference download proxy failure", body: `{"error":{"code":400,"message":"Proxy error: Reference image download failed; direct=timeout; proxy=502"}}`, expectedCode: 602, providerCode: "400", message: "Reference image download failed", fallback: true},
		{name: "domestic reference relay failure", body: `{"error":{"code":400,"message":"参考图 #1 国内下载中转失败"}}`, expectedCode: 602, providerCode: "400", message: "国内下载中转失败", fallback: true},
		{name: "provider prompt length limit", body: `{"error":{"code":400,"message":"POST /: Your prompt cannot exceed 10000 characters.","status":"INVALID_ARGUMENT"}}`, expectedCode: 604, providerCode: "400", message: "10000 characters"},
		{name: "known service timeout", body: `{"error":{"code":400,"message":"service timeout, please try again later."}}`, expectedCode: 606, providerCode: "400", message: "service timeout"},
		{name: "known generation timeout", body: `{"error":{"code":400,"message":"生成超时，请重试"}}`, expectedCode: 606, providerCode: "400", message: "生成超时"},
		{name: "unknown timeout is not a rejection contract", body: `{"error":{"code":400,"message":"operation timeout"}}`, expectedCode: 610, providerCode: "400", message: "operation timeout"},
		{name: "authorization rejection remains terminal", body: `{"error":{"code":403,"message":"service timeout, please try again later."}}`, expectedCode: 610, providerCode: "403", message: "service timeout", httpStatus: http.StatusForbidden},
		{name: "safety rejection precedes reference transport", body: `{"error":{"code":400,"message":"reference image fetch failed: 图片未通过安全审核"}}`, expectedCode: 601, providerCode: "400", message: "安全审核"},
		{name: "byte limit precedes reference transport", body: `{"error":{"code":400,"message":"reference image fetch failed: image_url exceeds 50MB limit"}}`, expectedCode: 604, providerCode: "400", message: "50MB limit"},
		{name: "missing input precedes reference transport", body: `{"error":{"code":400,"message":"reference image fetch failed: missing reference image"}}`, expectedCode: 612, providerCode: "400", message: "missing reference image"},
		{
			name:         "reference image limit from provider code",
			body:         `{"error":{"code":"too_many_reference_images","message":"Invalid request","status":"INVALID_ARGUMENT"},"request_id":"gemini-body-request"}`,
			header:       http.Header{"X-Goog-Request-Id": []string{"gemini-header-request"}},
			expectedCode: 611,
			providerCode: "too_many_reference_images",
			requestID:    "gemini-body-request",
			message:      "Invalid request",
		},
		{
			name:         "missing reference image from original message",
			body:         `{"error":{"code":"invalid_request","message":"请上传参考图，未检测到参考图"}}`,
			header:       http.Header{"X-Request-Id": []string{"gemini-missing-reference"}},
			expectedCode: 612,
			providerCode: "invalid_request",
			requestID:    "gemini-missing-reference",
			message:      "请上传参考图，未检测到参考图",
		},
		{
			name:         "unprocessable prompt keeps a redacted original message",
			body:         `{"error":{"code":400,"message":"prompt or input images could not be processed; Bearer private-key; https://signed.example/path?secret=token; ` + strings.Repeat("x", asyncImageProviderMessageLimit+20) + `","status":"INVALID_ARGUMENT"}}`,
			header:       http.Header{"X-Goog-Request-Id": []string{"gemini-unprocessable"}},
			expectedCode: 613,
			providerCode: "400",
			requestID:    "gemini-unprocessable",
			message:      "prompt or input images could not be processed",
			fallback:     false,
		},
		{
			name:         "ambiguous safety rejection stays terminal",
			body:         `{"error":{"code":400,"message":"The request was rejected by the upstream safety policy.","status":"INVALID_ARGUMENT"}}`,
			expectedCode: 601,
			providerCode: "400",
			message:      "upstream safety policy",
			fallback:     false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			status := testCase.httpStatus
			if status == 0 {
				status = http.StatusBadRequest
			}
			var body io.Reader = strings.NewReader(testCase.body)
			if testCase.readError {
				body = io.MultiReader(body, iotest.ErrReader(errors.New("response interrupted")))
			}
			if testCase.truncated {
				body = io.MultiReader(body, strings.NewReader(strings.Repeat(" ", asyncImageProviderErrorBodyLimit+1)))
			}
			response := &http.Response{
				StatusCode: status,
				Header:     testCase.header,
				Body:       io.NopCloser(body),
			}

			failure := ClassifyGeminiAsyncImageHTTPFailure(t.Context(), response)

			require.NotNil(t, failure)
			assert.Equal(t, testCase.expectedCode, failure.Code)
			if testCase.internalCode != "" {
				assert.Equal(t, testCase.internalCode, failure.InternalCode)
			}
			assert.Equal(t, status, failure.HTTPStatus)
			assert.Equal(t, testCase.providerCode, failure.ProviderCode)
			assert.Equal(t, testCase.requestID, failure.UpstreamRequestID)
			assert.Contains(t, failure.Message, testCase.message)
			assert.NotContains(t, failure.Message, "private-key")
			assert.NotContains(t, failure.Message, "signed.example")
			assert.LessOrEqual(t, len([]rune(failure.Message)), asyncImageProviderMessageLimit)
			assert.Equal(t, testCase.fallback, ShouldFallbackGeminiReferenceTransport(failure))
			assert.False(t, failure.UpstreamTerminal, "an HTTP error alone does not prove a persisted upstream job is terminal")
		})
	}
	// Persisted summaries omit the full response envelope and read outcome.
	// The verified classification must survive serialization: matching text
	// alone cannot upgrade an ambiguous response into permission to fail over.
	for _, tc := range []struct {
		name      string
		receipt   bool
		readError bool
		truncated bool
		code      int
		want      ImageAccountRouting
	}{
		{name: "persisted verified rejection retains channel failover", code: 603, want: ImageAccountRouting{Avoid: "account-a", AvoidChannel: 10, IncompatibleAccounts: []string{"account-a"}, IncompatibleCredentials: []string{"credential-a"}}},
		{name: "persisted accepted receipt cannot authorize channel failover", receipt: true, code: 610},
		{name: "persisted interrupted response cannot authorize channel failover", readError: true, code: 610},
		{name: "persisted truncated response cannot authorize channel failover", truncated: true, code: 610},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{"error":{"code":400,"message":"fileData requires a gateway file_id"}}`
			if tc.receipt {
				payload = `{"error":{"code":400,"message":"fileData requires a gateway file_id"},"task_id":"accepted-job"}`
			}
			var body io.Reader = strings.NewReader(payload)
			if tc.readError {
				body = io.MultiReader(body, iotest.ErrReader(errors.New("response interrupted")))
			}
			if tc.truncated {
				body = io.MultiReader(body, strings.NewReader(strings.Repeat(" ", asyncImageProviderErrorBodyLimit+1)))
			}
			failure := ClassifyGeminiAsyncImageHTTPFailure(t.Context(), &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(body)})
			require.Equal(t, tc.code, failure.Code)
			encoded, err := common.Marshal([]ImageChannelAttempt{{
				ChannelId: 10, KeyFingerprint: "account-a", CredentialFingerprint: "credential-a",
				Dispatched: true, FinishedAt: 1, Code: failure.Code, HTTPStatus: failure.HTTPStatus,
				ErrorMessage: failure.Message, ProviderCode: failure.ProviderCode, ProviderStatus: failure.ProviderStatus,
			}})
			require.NoError(t, err)
			var restored []ImageChannelAttempt
			require.NoError(t, common.Unmarshal(encoded, &restored))
			tc.want.RetryFromChannelID = 10
			assert.Equal(t, tc.want, ImageAccountAttemptRouting(restored, 2, "gemini", 1))
		})
	}
	for _, tc := range []struct {
		name         string
		status       int
		mapping      string
		body         string
		wantCode     int
		wantInternal string
	}{
		{name: "actual rejection despite server error mapping", status: 422, mapping: `{"422":"500"}`, wantCode: 603, wantInternal: "upstream_image_route_incompatible"},
		{name: "mapped server error is not a compatibility rejection", status: 500, mapping: `{"500":"422"}`, wantCode: 610},
		{name: "reference rejection despite server error mapping", status: 400, mapping: `{"400":"500"}`, body: `{"error":{"code":400,"message":"Only a specific YouTube video URL is supported"}}`, wantCode: 603, wantInternal: "upstream_image_reference_incompatible"},
		{name: "mapped YouTube receipt cannot retry as server failure", status: 400, mapping: `{"400":"500"}`, body: `{"error":{"code":400,"message":"Only a specific YouTube video URL is supported"},"task_id":"accepted-job"}`, wantCode: 610},
		{name: "mapped reference download receipt cannot retry as server failure", status: 400, mapping: `{"400":"500"}`, body: `{"error":{"code":400,"message":"无法下载参考图"},"metadata":{"http_status":202}}`, wantCode: 610},
		{name: "mapped server error is not a reference rejection", status: 500, mapping: `{"500":"400"}`, body: `{"error":{"code":500,"message":"Only a specific YouTube video URL is supported"}}`, wantCode: 610},
		{name: "OpenAI policy type with a provider code cannot trigger reference failover", status: 400, body: `{"error":{"code":400,"type":"content_policy_violation","message":"Only a specific YouTube video URL is supported"}}`, wantCode: 610},
		{name: "OpenAI safety type without a provider code cannot trigger reference failover", status: 400, body: `{"error":{"type":"safety","message":"Only a specific YouTube video URL is supported"}}`, wantCode: 610},
		{name: "OpenAI invalid API key code cannot trigger reference failover", status: 400, body: `{"error":{"code":"invalid_api_key","message":"Only a specific YouTube video URL is supported"}}`, wantCode: 610},
		{name: "OpenAI forbidden provider code cannot trigger reference failover", status: 400, body: `{"error":{"code":403,"message":"Only a specific YouTube video URL is supported"}}`, wantCode: 610},
		{name: "OpenAI authentication type with a generic provider code cannot trigger reference failover", status: 400, body: `{"error":{"code":400,"type":"authentication_error","message":"Only a specific YouTube video URL is supported"}}`, wantCode: 610},
		{name: "OpenAI unauthenticated status cannot trigger reference failover", status: 400, body: `{"error":{"code":400,"status":"UNAUTHENTICATED","message":"Only a specific YouTube video URL is supported"}}`, wantCode: 610},
		{name: "OpenAI permission denied status cannot trigger reference failover", status: 400, body: `{"error":{"code":400,"status":"PERMISSION_DENIED","message":"Only a specific YouTube video URL is supported"}}`, wantCode: 610},
		{name: "OpenAI safety status survives a successful status mapping", status: 400, mapping: `{"400":"200"}`, body: `{"error":{"code":400,"status":"SAFETY","message":"Only a specific YouTube video URL is supported"}}`, wantCode: 601},
		{name: "OpenAI download unauthorized response cannot retry", status: 401, body: `{"error":{"code":400,"message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, wantCode: 610},
		{name: "OpenAI download forbidden response cannot retry", status: 403, body: `{"error":{"code":400,"message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, wantCode: 610},
		{name: "OpenAI download authentication type cannot retry", status: 400, body: `{"error":{"code":400,"type":"authentication_error","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, wantCode: 610},
		{name: "OpenAI download authentication status cannot retry", status: 400, body: `{"error":{"code":400,"status":"UNAUTHENTICATED","message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, wantCode: 610},
		{name: "OpenAI mapped server failure is not download rejection", status: 502, mapping: `{"502":"400"}`, body: `{"error":{"code":400,"message":"Error while downloading https://***.com/***/***/*** Get \"https://***.com/***/***/*** dial tcp ***.***.***.***:443: i/o timeout"}}`, wantCode: 610},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == "" {
				body = `{"error":{"code":"image_size_not_supported","message":"This route does not support the requested size"}}`
			}
			response := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(body))}
			failure := ClassifyOpenAIAsyncImageHTTPFailure(t.Context(), response, tc.mapping)
			assert.Equal(t, tc.wantCode, failure.Code)
			assert.Equal(t, tc.status, failure.HTTPStatus)
			if tc.wantInternal != "" {
				assert.Equal(t, tc.wantInternal, failure.InternalCode)
			} else {
				assert.NotContains(t, failure.InternalCode, "incompatible")
			}
		})
	}
	mappedUnreadable := ClassifyOpenAIAsyncImageHTTPFailure(t.Context(), &http.Response{
		StatusCode: http.StatusBadRequest,
		Body: io.NopCloser(io.MultiReader(
			strings.NewReader(`{"error":{"code":400,"message":"无法下载参考图"}}`),
			iotest.ErrReader(errors.New("response interrupted")),
		)),
	}, `{"400":"500"}`)
	assert.Equal(t, 610, mappedUnreadable.Code)
	assert.False(t, ShouldFallbackGeminiReferenceTransport(mappedUnreadable))
	mappedTemporaryUnreadable := ClassifyOpenAIAsyncImageHTTPFailure(t.Context(), &http.Response{
		StatusCode: http.StatusBadRequest,
		Body: io.NopCloser(io.MultiReader(
			strings.NewReader(`{"error":{"code":"invalid_request","message":"service error, please try again later."}}`),
			iotest.ErrReader(errors.New("response interrupted")),
		)),
	}, `{"400":"500"}`)
	assert.Equal(t, 604, mappedTemporaryUnreadable.Code)
	assert.False(t, mappedTemporaryUnreadable.RetryableHTTPResponse)
	assert.Equal(t, 603, ClassifyAsyncImageFailure(errors.New("no eligible image account in the selected pool"), 0).Code)
	assert.Equal(t, 602, ClassifyAsyncImageFailure(errors.New("无法下载参考图，请确认链接可直接访问，且未过期或要求登录"), 0).Code)
	assert.Equal(t, 602, ClassifyAsyncImageFailure(errors.New("参考素材域名解析失败（image.example.com）"), 0).Code)
	assert.Equal(t, 610, ClassifyAsyncImageFailure(errors.New("参考图上传失败，请检查文件格式与大小后重试"), 0).Code)
	assert.Equal(t, 606, ClassifyAsyncImageFailure(errors.New("生成超时，请重试"), 0).Code)
	assert.Equal(t, 606, ClassifyAsyncImageFailure(errors.Join(errors.New("prepare image request"), context.DeadlineExceeded), 0).Code)
	assert.Equal(t, 606, ClassifyAsyncImageFailure(&url.Error{Op: "Get", URL: "https://signed.example/image", Err: os.ErrDeadlineExceeded}, 0).Code)
	assert.Equal(t, 610, ClassifyAsyncImageFailure(errors.New("operation timeout"), 0).Code, "untyped wording does not prove a transport failure")
	assert.False(t, ShouldFallbackGeminiReferenceTransport(&AsyncImageFailure{Code: 602, HTTPStatus: http.StatusBadRequest, ExecutionUnknown: true}))
	terminal := &AsyncImageFailure{Code: 606, UpstreamTerminal: true, Message: "confirmed generation failure"}
	assert.Same(t, terminal, ClassifyAsyncImageFailure(terminal, 0), "classified domain failures retain the provider's terminal evidence")
}

func TestGeminiAsyncImageReferenceFailureSchedulesSingleLocalFallback(t *testing.T) {
	for _, code := range []int{602, 603} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			previousDB, previousType := model.DB, common.MainDatabaseType()
			dialector := gorm.Dialector(sqlite.Open(filepath.Join(t.TempDir(), "gemini-reference-fallback.db")))
			if dsn := os.Getenv("IMAGE_WORKER_TEST_MYSQL_DSN"); dsn != "" {
				require.Contains(t, dsn, "/new_api_image_worker_test", "use the dedicated disposable image worker database")
				dialector = mysql.Open(dsn)
			} else if dsn := os.Getenv("IMAGE_WORKER_TEST_PG_DSN"); dsn != "" {
				require.True(t, strings.Contains(dsn, "dbname=new_api_image_worker_test") || strings.Contains(dsn, "/new_api_image_worker_test"), "use the dedicated disposable image worker database")
				dialector = postgres.Open(dsn)
			}
			db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			model.DB = db
			common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
			t.Cleanup(func() {
				model.DB = previousDB
				common.SetMainDatabaseType(previousType)
				assert.NoError(t, db.Migrator().DropTable(&model.AsyncImageStagingObject{}, &model.ImageOutbox{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.AsyncImageTask{}))
				connection, openErr := db.DB()
				if openErr == nil {
					_ = connection.Close()
				}
			})
			require.NoError(t, db.AutoMigrate(&model.Option{}, &model.MediaRetryPolicyVersion{}, &model.MediaRetryEvent{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.ImageOutbox{}, &model.AsyncImageStagingObject{}, &model.AsyncImageBill{}))

			now := time.Now().Unix()
			attempts, err := common.Marshal([]ImageChannelAttempt{{
				ChannelId:     15,
				StartedAt:     now - 1,
				Dispatched:    true,
				ReferenceMode: "passthrough_fallback_local",
				TransportUsed: "remote",
			}})
			require.NoError(t, err)
			task := model.AsyncImageTask{
				TaskId:         "asyncimg_gemini_reference_fallback_" + strconv.Itoa(code),
				Status:         model.ImageTaskInvoking,
				Version:        1,
				ChannelId:      15,
				LeaseToken:     "gemini-reference-fallback-lease",
				LeaseExpiresAt: now + 60,
				DispatchedAt:   now - 1,
				RequestCipher:  []byte("encrypted-request"),
				Attempts:       string(attempts),
				CreatedAt:      now - 1,
			}
			require.NoError(t, db.Create(&task).Error)
			cfg := DefaultImageRuntimeConfig()
			cfg.GeminiReferenceMode = "passthrough_fallback_local"
			cfg.ReferenceRetries = 0
			cfg.ReferenceRetryBase = 1
			cfg.ReferenceRetryMax = 1
			cfg.RetryJitter = 0
			var failure *AsyncImageFailure
			if code == 602 {
				failure = ClassifyGeminiAsyncImageHTTPFailure(t.Context(), &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":400,"message":"Reference image download exceeded its total time budget for https://signed.example/reference.jpg (budgetMs=35000; reason=timeout)"}}`)),
				})
			} else if code == 603 {
				failure = ClassifyGeminiAsyncImageHTTPFailure(t.Context(), &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":400,"type":"openai_error","message":"Provider API error: Only a specific YouTube video URL is supported (request id: provider-reference-request)"}}`)),
				})
			}
			failure.ReferenceTransportFallback = ShouldFallbackGeminiReferenceTransport(failure)
			require.True(t, failure.ReferenceTransportFallback)

			require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, cfg))

			var stored model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
			assert.Equal(t, model.ImageTaskQueued, stored.Status)
			assert.Equal(t, 1, stored.RetryCount)
			assert.Equal(t, 1, stored.ReferenceRetryCount)
			assert.Zero(t, stored.DispatchedAt)
			assert.Zero(t, stored.ChannelId)
			assert.Zero(t, stored.FinishedAt)
			assert.Greater(t, stored.NextAttemptAt, now)
			assert.Equal(t, "local", ResolveImageReferenceTransportMode(cfg.GeminiReferenceMode, stored.ReferenceRetryCount))
			var storedAttempts []ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(stored.Attempts, &storedAttempts))
			require.Len(t, storedAttempts, 1)
			assert.True(t, storedAttempts[0].ReferenceFailure)
			assert.Equal(t, code, storedAttempts[0].Code)
			assert.Equal(t, "passthrough_fallback_local", storedAttempts[0].ReferenceMode)
			routing := ImageAccountAttemptRouting(storedAttempts, cfg.ReferenceRetries, "gemini", cfg.GeminiAccountSwitches)
			assert.False(t, routing.Stop)
			if code == 602 {
				assert.Zero(t, routing.PinChannel, "reference timeouts may rotate before trying local transport")
				assert.Equal(t, 15, routing.AvoidChannel)
			} else {
				assert.Equal(t, 15, routing.PinChannel, "the existing Gemini compatibility fallback stays on its original account")
			}

			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(map[string]any{
				"status":           model.ImageTaskInvoking,
				"version":          stored.Version + 1,
				"lease_token":      "gemini-reference-success-lease",
				"lease_expires_at": time.Now().Unix() + 60,
			}).Error)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
			bill := model.AsyncImageBill{
				TaskId:           stored.TaskId,
				BillingRequestId: "async-image:" + stored.TaskId,
				Fingerprint:      "gemini-reference-fallback-bill",
				UserId:           stored.UserId,
				TokenId:          stored.TokenId,
			}
			require.NoError(t, model.StageAsyncImageOutput(t.Context(), stored, []model.AsyncImageStagingObject{{
				Data:        []byte("generated-image"),
				Checksum:    "generated-image-checksum",
				Width:       1024,
				Height:      1024,
				ContentType: "image/png",
			}}, bill))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
			assert.Equal(t, model.ImageTaskUpstreamSucceeded, stored.Status)
			assert.Empty(t, stored.ErrorCode)
			assert.Empty(t, stored.ErrorMessage)
			assert.Zero(t, stored.PublicErrorCode)
		})
	}
}

func TestFailAsyncImageInvocationPersistsSanitizedProviderDiagnostics(t *testing.T) {
	previousDB := model.DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "provider-diagnostics.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB = db
	t.Cleanup(func() {
		model.DB = previousDB
		connection, openErr := db.DB()
		if openErr == nil {
			_ = connection.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.MediaRetryPolicyVersion{}, &model.MediaRetryEvent{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.ImageOutbox{}, &model.AsyncImageBill{}))

	now := time.Now().Unix()
	attempts, err := common.Marshal([]ImageChannelAttempt{{ChannelId: 17, StartedAt: now - 1, Dispatched: true}})
	require.NoError(t, err)
	task := model.AsyncImageTask{
		TaskId:         "asyncimg_provider_diagnostics",
		Status:         model.ImageTaskInvoking,
		Version:        1,
		ChannelId:      17,
		LeaseToken:     "provider-diagnostics-lease",
		LeaseExpiresAt: now + 60,
		DispatchedAt:   now - 1,
		Attempts:       string(attempts),
		CreatedAt:      now - 1,
	}
	require.NoError(t, db.Create(&task).Error)
	cfg := DefaultImageRuntimeConfig()
	cfg.TotalRetries = 0
	failure := &AsyncImageFailure{
		Code:              611,
		InternalCode:      "upstream_failed",
		Message:           "image: at most 8 images are allowed; Bearer private-key; https://signed.example/path?secret=token",
		HTTPStatus:        http.StatusBadRequest,
		ProviderCode:      "too_many_reference_images",
		ProviderStatus:    "INVALID_ARGUMENT",
		UpstreamRequestID: "gemini-request-611",
	}

	require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, cfg))

	var stored model.AsyncImageTask
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
	assert.Equal(t, model.ImageTaskFailed, stored.Status)
	assert.Equal(t, 611, stored.PublicErrorCode)
	assert.Contains(t, stored.ErrorMessage, "image: at most 8 images are allowed")
	assert.NotContains(t, stored.ErrorMessage, "private-key")
	assert.NotContains(t, stored.ErrorMessage, "signed.example")
	var storedAttempts []ImageChannelAttempt
	require.NoError(t, common.UnmarshalJsonStr(stored.Attempts, &storedAttempts))
	require.Len(t, storedAttempts, 1)
	assert.Equal(t, http.StatusBadRequest, storedAttempts[0].HTTPStatus)
	assert.Equal(t, "too_many_reference_images", storedAttempts[0].ProviderCode)
	assert.Equal(t, "INVALID_ARGUMENT", storedAttempts[0].ProviderStatus)
	assert.Equal(t, "gemini-request-611", storedAttempts[0].UpstreamRequestID)
	assert.Equal(t, stored.ErrorMessage, storedAttempts[0].ErrorMessage)
}

func TestInvalidImageReferenceFailureIsIndexedAndNotRetried(t *testing.T) {
	previousDB := model.DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "invalid-reference.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB = db
	t.Cleanup(func() {
		model.DB = previousDB
		connection, openErr := db.DB()
		if openErr == nil {
			_ = connection.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.MediaRetryPolicyVersion{}, &model.MediaRetryEvent{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.ImageOutbox{}, &model.AsyncImageBill{}))

	now := time.Now().Unix()
	attempts, err := common.Marshal([]ImageChannelAttempt{{ChannelId: 17, StartedAt: now - 1}})
	require.NoError(t, err)
	task := model.AsyncImageTask{
		TaskId:         "asyncimg_invalid_reference",
		Status:         model.ImageTaskInvoking,
		Version:        1,
		LeaseToken:     "invalid-reference-lease",
		LeaseExpiresAt: now + 60,
		Attempts:       string(attempts),
		CreatedAt:      now - 1,
	}
	require.NoError(t, db.Create(&task).Error)
	_, validationErr := ValidateImageBytes([]byte("oversized"), "", 1, 1)
	require.Error(t, validationErr)
	failure := NewImageReferenceFailure(3, validationErr)
	assert.Equal(t, 604, failure.Code)
	assert.Equal(t, "invalid_reference_image", failure.InternalCode)
	assert.Equal(t, "Reference image 3: image byte limit exceeded", failure.Message)
	sanitized := NewImageReferenceFailure(4, errors.New("download failed for https://signed.example/path/image.png?secret=private-token"))
	assert.NotContains(t, sanitized.Message, "signed.example")
	assert.NotContains(t, sanitized.Message, "private-token")

	require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, DefaultImageRuntimeConfig()))

	var stored model.AsyncImageTask
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
	assert.Equal(t, model.ImageTaskFailed, stored.Status)
	assert.Zero(t, stored.RetryCount)
	assert.Zero(t, stored.ReferenceRetryCount)
	assert.Zero(t, stored.NextAttemptAt)
	assert.Equal(t, failure.Message, stored.ErrorMessage)
}

func asyncImageKeyFixture(t *testing.T) {
	t.Helper()
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
}

func TestAsyncImageCipherBindingRotationAndMissingKeys(t *testing.T) {
	asyncImageKeyFixture(t)
	ciphertext, err := EncryptImagePayload([]byte("private prompt"), "task:1")
	require.NoError(t, err)
	assert.NotContains(t, string(ciphertext), "private prompt")
	plain, err := DecryptImagePayload(ciphertext, "task:1")
	require.NoError(t, err)
	assert.Equal(t, "private prompt", string(plain))
	_, err = DecryptImagePayload(ciphertext, "task:2")
	assert.Error(t, err)
	ciphertext[len(ciphertext)-1] ^= 1
	_, err = DecryptImagePayload(ciphertext, "task:1")
	assert.Error(t, err)
	ciphertext[len(ciphertext)-1] ^= 1
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))+",next:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "next")
	_, err = DecryptImagePayload(ciphertext, "task:1")
	assert.NoError(t, err)
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "")
	_, err = EncryptImagePayload([]byte("secret"), "task:1")
	assert.Error(t, err)
}

func TestAsyncImageCleanupPreviewActorScopeExpiryAndTamper(t *testing.T) {
	asyncImageKeyFixture(t)
	filters := ImageCleanupFilters{UserId: 10}
	now := int64(1000)
	preview, err := SignImageCleanupPreview("expired", filters, 7, now)
	require.NoError(t, err)
	assert.True(t, ValidateImageCleanupPreview(preview, "expired", filters, 7, now+1))
	assert.False(t, ValidateImageCleanupPreview(preview, "expired", filters, 8, now+1))
	assert.False(t, ValidateImageCleanupPreview(preview, "all", filters, 7, now+1))
	assert.False(t, ValidateImageCleanupPreview(preview, "expired", ImageCleanupFilters{UserId: 11}, 7, now+1))
	assert.False(t, ValidateImageCleanupPreview(preview, "expired", filters, 7, now+600))
	assert.False(t, ValidateImageCleanupPreview(preview+"tampered", "expired", filters, 7, now+1))
}

type imageResolverFixture struct{ addresses []netip.Addr }

func (fixture imageResolverFixture) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return fixture.addresses, nil
}

type imagePeerFixture struct {
	net.Conn
	peer   net.Addr
	closed bool
}

func (fixture *imagePeerFixture) RemoteAddr() net.Addr { return fixture.peer }
func (fixture *imagePeerFixture) Close() error {
	if fixture.Conn != nil {
		return fixture.Conn.Close()
	}
	fixture.closed = true
	return nil
}

func TestAsyncImageReferenceDNSRedirectAndConnectedPeer(t *testing.T) {
	cfg := DefaultImageRuntimeConfig()
	for _, tc := range []struct {
		name      string
		addresses []netip.Addr
		peer      string
		reject    bool
		dialed    bool
	}{
		{"mixed DNS", []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.1")}, "8.8.8.8", true, false},
		{"private peer", []netip.Addr{netip.MustParseAddr("8.8.8.8")}, "127.0.0.1", true, true},
		{"changed peer", []netip.Addr{netip.MustParseAddr("8.8.8.8")}, "9.9.9.9", true, true},
		{"pinned public peer", []netip.Addr{netip.MustParseAddr("8.8.8.8")}, "8.8.8.8", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := &imagePeerFixture{peer: &net.TCPAddr{IP: net.ParseIP(tc.peer), Port: 443}}
			var target string
			client := imageReferenceClient(cfg, imageResolverFixture{tc.addresses}, func(_ context.Context, _, address string) (net.Conn, error) { target = address; return peer, nil }, ValidateImageReferenceURL)
			conn, err := client.Transport.(*http.Transport).DialContext(context.Background(), "tcp", "reference.example:443")
			assert.Equal(t, tc.reject, err != nil)
			assert.Equal(t, tc.dialed, target != "")
			if tc.dialed {
				assert.Equal(t, "8.8.8.8:443", target)
			}
			if tc.reject && tc.dialed {
				assert.True(t, peer.closed)
			}
			if !tc.reject {
				require.NotNil(t, conn)
				require.NoError(t, conn.Close())
			}
			origin := &url.URL{Scheme: "https", Host: "reference.example"}
			via := []*http.Request{{URL: origin}}
			for _, location := range []string{"https://127.0.0.1/private", "http://reference.example/x", "https://user:secret@reference.example/x"} {
				parsed, parseErr := url.Parse(location)
				require.NoError(t, parseErr)
				assert.Error(t, client.CheckRedirect(&http.Request{URL: parsed}, via))
			}
			parsed, err := url.Parse("https://public.example/x")
			require.NoError(t, err)
			assert.NoError(t, client.CheckRedirect(&http.Request{URL: parsed}, via))
			assert.Error(t, client.CheckRedirect(&http.Request{URL: parsed}, make([]*http.Request, cfg.DownloadRedirects+1)))
		})
	}
}

func TestAsyncImageOutputDownloadsPublicHTTP(t *testing.T) {
	fixture := asyncImageBytesFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Referer"))
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "http://public.example/image.png", http.StatusFound)
		case "/private":
			http.Redirect(w, r, "http://127.0.0.1/image.png", http.StatusFound)
		case "/image.png":
			w.Header().Set("Content-Type", fixture.ContentType)
			_, _ = w.Write(fixture.Data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := DefaultImageRuntimeConfig()
	publicIP := netip.MustParseAddr("8.8.8.8")
	dialer := &net.Dialer{}
	client := imageReferenceClient(cfg, imageResolverFixture{[]netip.Addr{publicIP}}, func(ctx context.Context, network, address string) (net.Conn, error) {
		assert.Equal(t, "8.8.8.8:80", address)
		conn, err := dialer.DialContext(ctx, network, server.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return &imagePeerFixture{Conn: conn, peer: net.TCPAddrFromAddrPort(netip.AddrPortFrom(publicIP, 80))}, nil
	}, validatePublicUpstreamAsyncImageURL)
	defer client.CloseIdleConnections()

	parsed, err := validatePublicUpstreamAsyncImageURL("http://public.example/start?signature=example")
	require.NoError(t, err)
	output, err := downloadImageURL(t.Context(), parsed, cfg, true, client)
	require.NoError(t, err)
	assert.Equal(t, fixture.Checksum, output.Checksum)
	assert.Equal(t, fixture.ContentType, output.ContentType)

	parsed, err = validatePublicUpstreamAsyncImageURL("http://public.example/private")
	require.NoError(t, err)
	_, err = downloadImageURL(t.Context(), parsed, cfg, true, client)
	require.ErrorContains(t, err, "image result address is not public")

	_, err = DownloadImageReference(t.Context(), "http://public.example/image.png", cfg)
	require.ErrorContains(t, err, "requires an HTTPS URL")
}

func TestAsyncImageRoutingResolutionPreservesNativeDimensions(t *testing.T) {
	for _, tc := range []struct {
		name, fields, resolution string
	}{
		{name: "explicit tier takes precedence", fields: `"resolution":" 1k ","size":"4096x4096"`, resolution: "1K"},
		{name: "native tier", fields: `"size":"2k"`, resolution: "2K"},
		{name: "native square dimensions", fields: `"size":"2048x2048"`, resolution: "2K"},
		{name: "native wide dimensions use maximum edge", fields: `"size":"2384x1024"`, resolution: "4K"},
		{name: "automatic size", fields: `"size":"auto"`},
		{name: "explicit automatic tier", fields: `"resolution":"auto","size":"2048x2048"`, resolution: "AUTO"},
		{name: "provider-specific size", fields: `"size":"wide"`},
		{name: "no dimensions", fields: `"n":1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"image-model","prompt":"draw",` + tc.fields + `}`)
			request, err := ParseAsyncImageRequest(body, "application/json", "/v1/images/generations_async", DefaultImageRuntimeConfig())
			require.NoError(t, err)
			before, err := common.Marshal(request)
			require.NoError(t, err)
			assert.Equal(t, tc.resolution, AsyncImageRoutingResolution(request))
			after, err := common.Marshal(request)
			require.NoError(t, err)
			assert.JSONEq(t, string(before), string(after), "routing must preserve upstream dimensions and billing facts")
			request.Platform = "gemini"
			assert.Equal(t, tc.resolution, AsyncImageRoutingResolution(request), "selecting a transport must not change the routing tier")
		})
	}
}

func TestAsyncImageProtocolDimensionsAndRawIdempotency(t *testing.T) {
	for _, test := range []struct{ resolution, ratio, size string }{{"1K", "21:9", "2384x1024"}, {"2K", "5:4", "2048x1632"}, {"4K", "4:5", "3272x4096"}, {"2K", "16:9", "2048x1152"}, {"1K", "auto", "auto"}} {
		size, err := MapOpenAIImageDimensions(test.resolution, test.ratio)
		require.NoError(t, err)
		assert.Equal(t, test.size, size)
	}
	_, err := MapOpenAIImageDimensions("invalid", "auto")
	assert.Error(t, err)
	assert.Equal(t, "4K", ImageNativeTier(2384, 1024, "openai"))
	assert.Equal(t, "1K", ImageNativeTier(2384, 1024, "gemini"))
	assert.Equal(t, "2K", ImageNativeTier(2048, 1152, "openai"))
	assert.Equal(t, "2K", ImageNativeTier(2048, 1152, "gemini"))
	first := AsyncImageRequestHash("openai", "bb", "/v1/images/generations_oa", []byte(`{"prompt":"x"}`))
	assert.NotEqual(t, first, AsyncImageRequestHash("openai", "bb", "/v1/images/generations_oa", []byte(`{ "prompt":"x" }`)))
	assert.NotEqual(t, first, AsyncImageRequestHash("openai", "bb", "/v1/images/edits_oa", []byte(`{"prompt":"x"}`)))
	request, err := ParseAsyncImageRequest([]byte(`{"model":"gpt-image-2","prompt":"x","resolution":"1K","aspect_ratio":"21:9","output_compression":0,"stream":false}`), "application/json", "/v1/images/generations_oa", DefaultImageRuntimeConfig())
	require.NoError(t, err)
	assert.Equal(t, "2384x1024", request.Size)
	assert.True(t, request.ExplicitTier)
	assert.Equal(t, "0", string(request.Native["output_compression"]))
	assert.Equal(t, "false", string(request.Native["stream"]))
	request, err = ParseAsyncImageRequest([]byte(`{"prompt":"x","size":"auto","resolution":"1K"}`), "application/json", "/v1/images/generations_oa", DefaultImageRuntimeConfig())
	require.NoError(t, err)
	assert.Equal(t, "AUTO", request.Resolution)
	assert.Equal(t, "4K", ImageBillingSpecifications(request, []ImageBytes{{Width: 4096, Height: 4096}})[0]["resolution"])
	for _, body := range []string{`{"prompt":"x","n":0}`, `{"prompt":"x","n":129}`, `{"prompt":"x","n":18446744073709551615}`, `{"prompt":"x","stream":true}`, `{"prompt":"x","mask":{"image_url":"x"}}`} {
		_, err := ParseAsyncImageRequest([]byte(body), "application/json", "/v1/images/generations_oa", DefaultImageRuntimeConfig())
		assert.Error(t, err, body)
	}
}

func TestAsyncImageLayeringFieldsPreserveOtherModelParameters(t *testing.T) {
	const path = "/v1/images/generations_async"
	const modelName = "gpt-image-1"
	cfg := DefaultImageRuntimeConfig()

	request, err := ParseAsyncImageRequest([]byte(`{"model":"gpt-image-1","prompt":"draw","output_mode":"provider_extension","layer_count":1}`), "application/json", path, cfg)
	require.NoError(t, err)
	assert.Equal(t, `"provider_extension"`, string(request.Native["output_mode"]))
	assert.Equal(t, "1", string(request.Native["layer_count"]))
	assert.False(t, request.UsesImageLayering())

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(t, form.WriteField("model", modelName))
	require.NoError(t, form.WriteField("prompt", "draw"))
	require.NoError(t, form.WriteField("output_mode", `"provider_extension"`))
	require.NoError(t, form.WriteField("layer_count", "auto"))
	require.NoError(t, form.Close())
	request, err = ParseAsyncImageRequest(body.Bytes(), form.FormDataContentType(), path, cfg)
	require.NoError(t, err)
	assert.Equal(t, `"provider_extension"`, string(request.Native["output_mode"]))
	assert.Equal(t, `"auto"`, string(request.Native["layer_count"]))
	assert.False(t, request.UsesImageLayering())

	request, err = ParseAsyncImageRequest([]byte(`{"model":"gemini-nano-banana-3","prompt":"draw","output_mode":"standard"}`), "application/json", path, cfg)
	require.NoError(t, err)
	assert.Equal(t, `"standard"`, string(request.Native["output_mode"]))
	assert.False(t, request.UsesImageLayering())
}

func TestAsyncImageUnifiedCountAndGeminiDimensions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		body        string
		count       int
		provider    string
		resolution  string
		aspectRatio string
		references  int
		routeGemini bool
		wantError   bool
	}{
		{name: "provider count is billed and sent", body: `{"model":"image-model","prompt":"draw","create_count":2}`, count: 2},
		{name: "xai official single reference", body: `{"model":"grok-imagine-image-quality","prompt":"edit","n":1,"image":{"url":"https://example.com/input.png","type":"image_url"}}`, count: 1, references: 1},
		{name: "xai official multiple references", body: `{"model":"grok-imagine-image-quality","prompt":"edit","n":1,"images":[{"url":"https://example.com/first.png","type":"image_url"},{"url":"https://example.com/second.png"}]}`, count: 1, references: 2},
		{name: "empty image object rejected", body: `{"model":"grok-imagine-image-quality","prompt":"edit","n":1,"image":{}}`, wantError: true},
		{name: "official reference cannot bypass file ID rejection", body: `{"model":"grok-imagine-image-quality","prompt":"edit","n":1,"images":[{"url":"https://example.com/input.png","file_id":"private-file"}]}`, wantError: true},
		{name: "zero provider count", body: `{"model":"image-model","prompt":"draw","create_count":0}`, wantError: true},
		{name: "negative provider count", body: `{"model":"image-model","prompt":"draw","create_count":-1}`, wantError: true},
		{name: "provider count exceeds maximum", body: `{"model":"image-model","prompt":"draw","create_count":` + strconv.Itoa(dto.MaxImageN+1) + `}`, wantError: true},
		{name: "provider count overflows uint", body: `{"model":"image-model","prompt":"draw","create_count":18446744073709551616}`, wantError: true},
		{name: "provider count exceeds billing bound", body: `{"model":"image-model","prompt":"draw","create_count":18446744073709551615}`, wantError: true},
		{name: "explicit n conflicts with provider count", body: `{"model":"image-model","prompt":"draw","n":1,"create_count":2}`, wantError: true},
		{name: "provider count conflicts with batch", body: `{"model":"image-model","prompt":"draw","create_count":1,"batch_size":2}`, wantError: true},
		{name: "batch conflicts with provider count", body: `{"model":"image-model","prompt":"draw","batch_size":2,"create_count":1}`, wantError: true},
		{name: "parameters count is billed and sent", body: `{"model":"image-model","prompt":"draw","parameters":{"n":2}}`, count: 2},
		{name: "explicit count conflicts with parameters", body: `{"model":"image-model","prompt":"draw","n":2,"parameters":{"n":1}}`, wantError: true},
		{name: "gemini half K resolution preserves edit count", body: `{"provider":"gemini","model":"image-model","prompt":"edit","resolution":"0.5K","n":2,"images":[{"image_url":"https://example.com/input.png"}]}`, count: 2, provider: "gemini", resolution: "0.5K", references: 1},
		{name: "gemini half K size preserves edit count", body: `{"provider":"gemini","model":"image-model","prompt":"edit","size":"0.5K","n":2,"image_urls":["https://example.com/input.png"]}`, count: 2, provider: "gemini", resolution: "0.5K", references: 1},
		{name: "gemini ratio alias", body: `{"provider":"gemini","model":"image-model","prompt":"draw","resolution":"0.5K","n":2,"ratio":"4:5"}`, count: 2, provider: "gemini", resolution: "0.5K", aspectRatio: "4:5"},
		{name: "providerless half K resolution routes to gemini", body: `{"model":"image-model","prompt":"edit","resolution":"0.5K","ratio":"4:5","n":2,"images":[{"image_url":"https://example.com/input.png"}]}`, count: 2, resolution: "0.5K", aspectRatio: "4:5", references: 1, routeGemini: true},
		{name: "providerless half K size routes to gemini", body: `{"model":"image-model","prompt":"edit","size":"0.5K","ratio":"16:9","n":2,"image_urls":["https://example.com/input.png"]}`, count: 2, resolution: "0.5K", aspectRatio: "16:9", references: 1, routeGemini: true},
		{name: "openai half K resolution rejected", body: `{"provider":"openai","model":"image-model","prompt":"draw","resolution":"0.5K"}`, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := ParseAsyncImageRequest([]byte(tc.body), "application/json", "/v1/images/generations_async", DefaultImageRuntimeConfig())
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.count, request.Count)
			assert.Equal(t, strconv.Itoa(tc.count), string(request.Native["n"]), "native upstream count must match reservation count")
			assert.Equal(t, tc.references, request.ReferenceImageCount())
			if tc.resolution != "" {
				assert.Equal(t, tc.resolution, request.Resolution)
				assert.Equal(t, tc.provider, request.Provider)
			}
			if tc.aspectRatio != "" {
				assert.Equal(t, tc.aspectRatio, request.AspectRatio)
			}
			if tc.routeGemini {
				db, task, _, cfg, _ := asyncImageWorkerFixture(t)
				ImageChannelCapabilityFunc = func(model.Channel, string) dto.ImageCapability {
					return dto.ImageCapability{Provider: "gemini", Protocol: "gemini_native", Generate: true, Edit: true}
				}
				catalog, err := common.Marshal([]ImageModelCapability{{Id: "image-model", AllowHalfK: true, MaxOutputImages: 2, MaxReferenceImages: 1}})
				require.NoError(t, err)
				require.NoError(t, db.Create(&model.ImageGroupPolicy{PolicyKey: ImageIdentityHash("default", "gemini"), Group: "default", Platform: "gemini", Enabled: true, AsyncEnabled: true, PoolMode: "resolution", Models: string(catalog)}).Error)
				var token model.Token
				require.NoError(t, db.First(&token, task.TokenId).Error)
				policy, _, err := ValidateAsyncImageEligibility(t.Context(), token, request, cfg)
				require.NoError(t, err)
				assert.Equal(t, "gemini", policy.Platform)
				assert.Equal(t, "gemini", policy.AsyncProvider)
				selected, _, err := PickImageChannel(t.Context(), policy, request, ImageAccountRouting{})
				require.NoError(t, err)
				assert.Equal(t, "gemini", ImageChannelCapability(*selected, request.Model).Provider)
			}
		})
	}
}

func TestAsyncImageFixedBillMixedSpecificationsAndUsageBoundaries(t *testing.T) {
	previous := model.DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "bill.db")), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	t.Cleanup(func() {
		model.DB = previous
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}))
	user := model.User{Username: "image-bill-user", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/images/generations_oa", nil)
	expression := `param("resolution") == "4K" ? tier("large", fixed(0.04)) * image_count : tier("small", fixed(0.01)) * image_count`
	count := 2
	info := &relaycommon.RelayInfo{UserId: user.Id, OriginModelName: "image-model", ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "image-model"}, StartTime: time.Now(), Request: &dto.ImageRequest{}, TieredBillingSnapshot: &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), ExprVersion: 1, GroupRatio: 1, QuotaPerUnit: 500000, EstimatedImageCount: &count}, PriceData: types.PriceData{GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}
	task := model.AsyncImageTask{TaskId: "mixed-specifications", UserId: user.Id, TokenId: 1, ChannelId: 1, Model: "image-model", Group: "default"}
	request := AsyncImageRequest{Platform: "openai", Model: "image-model", Count: 7, Size: "auto", Resolution: "AUTO", Prompt: "private prompt", Native: map[string]common.RawMessage{"quality": common.RawMessage(`"high"`)}}
	info.BillingRequestInput = &billingexpr.RequestInput{Body: []byte(`{"model":"image-model","n":7,"size":"auto"}`)}
	images := []ImageBytes{{Width: 1024, Height: 1024}, {Width: 4096, Height: 4096}}
	usage := &dto.Usage{PromptTokens: 1, TotalTokens: 1}
	bill, err := FixAsyncImageBill(c, task, info, usage, images, request, model.ImageFundingSelection{Source: "wallet"})
	require.NoError(t, err)
	assert.Equal(t, 25000, bill.Quota, "sum 1K + 4K, never largest tier multiplied by count")
	assert.NotContains(t, bill.Snapshot, "private prompt")
	assert.Contains(t, bill.Snapshot, `"n":7`)
	assert.Contains(t, bill.Snapshot, `"quality":"high"`)
	usage.PromptTokens, usage.TotalTokens = 0, 0
	zeroUsageBill, err := FixAsyncImageBill(c, task, info, usage, images, request, model.ImageFundingSelection{Source: "wallet"})
	require.NoError(t, err)
	assert.Equal(t, 25000, zeroUsageBill.Quota, "image-count expressions charge actual outputs with zero tokens")
	var persistedUsage dto.Usage
	require.NoError(t, common.UnmarshalJsonStr(zeroUsageBill.Usage, &persistedUsage))
	assert.Zero(t, persistedUsage.PromptTokens)
	assert.Zero(t, persistedUsage.TotalTokens)
	for _, price := range []struct {
		unitPrice float64
		quota     int
	}{{0.01, 10000}, {0.1, 100000}} {
		legacyInfo := *info
		legacyInfo.TieredBillingSnapshot = nil
		legacyInfo.PriceData = types.PriceData{UsePrice: true, ModelPrice: price.unitPrice, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}
		legacyBill, err := FixAsyncImageBill(c, task, &legacyInfo, usage, images, request, model.ImageFundingSelection{Source: "wallet"})
		require.NoError(t, err)
		assert.Equal(t, price.quota, legacyBill.Quota, "both actual images are charged at unit price %g", price.unitPrice)
	}
	assert.Zero(t, usage.PromptTokens, "billing must not fabricate upstream usage")
	for _, tc := range []struct {
		name       string
		expression string
		usage      dto.Usage
		quota      int
		wantError  bool
	}{
		{"two images at 0.1 each cost 0.2", `tier("images", fixed(0.1)) * image_count`, dto.Usage{}, 100000, false},
		{"token fallback is charged once", `len > 100 ? tier("tokens", p * 2) : tier("images", fixed(0.01)) * image_count`, dto.Usage{PromptTokens: 200, TotalTokens: 200}, 200, false},
		{"batch rounding happens once", `tier("images", fixed(0.000001)) * image_count`, dto.Usage{}, 1, false},
		{"mixed units cannot duplicate aggregate usage", `param("resolution") == "4K" ? tier("tokens", p * 2) : tier("images", fixed(0.01)) * image_count`, dto.Usage{PromptTokens: 200, TotalTokens: 200}, 0, true},
		{"missing paid token usage cannot be silently free", `tier("tokens", p * 2 + c * 8)`, dto.Usage{}, 0, true},
		{"estimated token usage cannot replace actual usage", `tier("tokens", p * 2 + c * 8)`, dto.Usage{PromptTokens: 200, TotalTokens: 200, BillingUsage: &dto.BillingUsage{Estimated: true}}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caseInfo := *info
			caseInfo.PriceData = types.PriceData{QuotaToPreConsume: 100, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}
			caseInfo.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ExprString: tc.expression, ExprHash: billingexpr.ExprHashString(tc.expression), ExprVersion: 1, GroupRatio: 1, QuotaPerUnit: 500000, EstimatedImageCount: &count}
			if !billingexpr.UsedVarsByHash(tc.expression, caseInfo.TieredBillingSnapshot.ExprHash)["image_count"] {
				caseInfo.TieredBillingSnapshot.EstimatedImageCount = nil
			}
			actual, err := FixAsyncImageBill(c, task, &caseInfo, &tc.usage, images, request, model.ImageFundingSelection{Source: "wallet"})
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.quota, actual.Quota)
		})
	}
	request.ExplicitTier, request.Resolution, request.Size = true, "1K", "2384x1024"
	assert.Equal(t, "1K", ImageBillingSpecifications(request, images)[1]["resolution"])
	request.ExplicitTier, request.Resolution, request.Size = false, "", "4096x2304"
	assert.Equal(t, "4K", ImageBillingSpecifications(request, images)[0]["resolution"])
	usage.PromptTokens = -1
	_, err = FixAsyncImageBill(c, task, info, usage, images, request, model.ImageFundingSelection{Source: "wallet"})
	assert.Error(t, err)
	usage.PromptTokens = common.MaxQuota + 1
	_, err = FixAsyncImageBill(c, task, info, usage, images, request, model.ImageFundingSelection{Source: "wallet"})
	assert.Error(t, err)
	usage.PromptTokens = 1
	info.TieredBillingSnapshot.ExprString = `tier("huge", fixed(1000000)) * image_count`
	info.TieredBillingSnapshot.ExprHash = billingexpr.ExprHashString(info.TieredBillingSnapshot.ExprString)
	_, err = FixAsyncImageBill(c, task, info, usage, images, request, model.ImageFundingSelection{Source: "wallet"})
	assert.Error(t, err)
}

func TestAsyncImageGeminiOrderedParts(t *testing.T) {
	body := `{"model":"gemini-image","messages":[{"role":"user","content":[{"type":"text","text":"first"},{"type":"image_url","image_url":{"url":"https://example.com/image.png"}},{"type":"text","text":"last"}]}],"extra_body":{"google":{"image_config":{"image_size":"2K","aspect_ratio":"auto"}}}}`
	request, err := ParseAsyncImageRequest([]byte(body), "application/json", "/v1/chat/completions_gm", DefaultImageRuntimeConfig())
	require.NoError(t, err)
	assert.Equal(t, "first\nlast", request.Prompt)
	assert.Equal(t, "image_url", request.Parts[1].Type)
	assert.Equal(t, "last", request.Parts[2].Text)
	assert.Equal(t, "2K", request.Resolution)
	assert.Empty(t, request.AspectRatio)
	_, err = ParseAsyncImageRequest([]byte(`{"model":"gemini-image","prompt":"x","size":"2048x1152"}`), "application/json", "/v1/images/generations_sc", DefaultImageRuntimeConfig())
	assert.NoError(t, err)
	body = `{"model":"gemini-2.5-flash-image","messages":[{"role":"user","content":[{"type":"text","text":"edit"},{"type":"image_url","image_url":{"url":"https://example.com/1.png"}},{"type":"image_url","image_url":{"url":"https://example.com/2.png"}},{"type":"image_url","image_url":{"url":"https://example.com/3.png"}},{"type":"image_url","image_url":{"url":"https://example.com/4.png"}}]}]}`
	request, err = ParseAsyncImageRequest([]byte(body), "application/json", "/v1/chat/completions_gm", DefaultImageRuntimeConfig())
	require.NoError(t, err)
	assert.Equal(t, 4, request.ReferenceImageCount(), "model capability policy, not a hard-coded model-name heuristic, sets the model limit")
}

func TestAsyncImageValidationContainerMIMEAndPublicAddress(t *testing.T) {
	valid := asyncImageBytesFixture(t)
	_, err := ValidateImageBytes(valid.Data, "image/jpeg", 1<<20, 100)
	assert.Error(t, err)
	_, err = ValidateImageBytes(valid.Data, "image/png", 1<<20, 5)
	assert.Error(t, err)
	normalizedPNG, err := ValidateImageBytes(append(bytes.Clone(valid.Data), []byte("trailing")...), "image/png", 1<<20, 100)
	require.NoError(t, err)
	assert.Equal(t, valid.Data, normalizedPNG.Data)
	var encoded bytes.Buffer
	require.NoError(t, jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil))
	jpegBytes := bytes.Clone(encoded.Bytes())
	normalizedJPEG, err := ValidateImageBytes(append(bytes.Clone(jpegBytes), bytes.Repeat([]byte{0x5a}, 24)...), "image/jpeg", 1<<20, 100)
	require.NoError(t, err)
	assert.Equal(t, jpegBytes, normalizedJPEG.Data)
	_, err = ValidateImageBytes(append(bytes.Clone(jpegBytes), bytes.Repeat([]byte{0x5a}, maxNormalizedImageTrailingBytes+1)...), "image/jpeg", 1<<20, 100)
	assert.Error(t, err)
	assert.True(t, IsImageValidationError(err))
	for _, address := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "::1", "::ffff:127.0.0.1", "fc00::1", "2001:db8::1"} {
		assert.False(t, ImagePublicIP(netip.MustParseAddr(address)), address)
	}
	assert.True(t, ImagePublicIP(netip.MustParseAddr("8.8.8.8")))
	for _, value := range []string{"http://example.com/x", "https://user:pass@example.com/x", "https://127.0.0.1/x", "https://[::ffff:127.0.0.1]/x"} {
		_, err := ValidateImageReferenceURL(value)
		assert.Error(t, err, value)
	}
	_, err = ValidateImageReferenceURL("https://example.com:8443/x")
	assert.NoError(t, err)
	decoded, err := DownloadImageReference(context.Background(), valid.DataURL(), DefaultImageRuntimeConfig())
	require.NoError(t, err)
	assert.Equal(t, valid.Checksum, decoded.Checksum)
}

func TestAsyncImagePNGConversionPreservesTransparencyAnimationAndCompactPNGs(t *testing.T) {
	opaque := image.NewGray(image.Rect(0, 0, 32, 24))
	var still bytes.Buffer
	uncompressed := png.Encoder{CompressionLevel: png.NoCompression}
	require.NoError(t, uncompressed.Encode(&still, opaque))

	// One-frame APNG with its default image as the animation's first frame.
	var animation bytes.Buffer
	const endOfIHDR = 33
	animation.Write(still.Bytes()[:endOfIHDR])
	for _, chunk := range [][]byte{
		binary.BigEndian.AppendUint32([]byte("acTL"), 1),
		binary.BigEndian.AppendUint32([]byte("fcTL"), 0),
	} {
		if string(chunk[:4]) == "acTL" {
			chunk = binary.BigEndian.AppendUint32(chunk, 0)
		} else {
			for _, value := range []uint32{32, 24, 0, 0} {
				chunk = binary.BigEndian.AppendUint32(chunk, value)
			}
			chunk = append(chunk, 0, 1, 0, 10, 0, 0)
		}
		require.NoError(t, binary.Write(&animation, binary.BigEndian, uint32(len(chunk)-4)))
		animation.Write(chunk)
		require.NoError(t, binary.Write(&animation, binary.BigEndian, crc32.ChecksumIEEE(chunk)))
	}
	animation.Write(still.Bytes()[endOfIHDR:])

	var transparent, compact bytes.Buffer
	require.NoError(t, uncompressed.Encode(&transparent, image.NewNRGBA(opaque.Bounds())))
	require.NoError(t, png.Encode(&compact, opaque))
	cfg := DefaultImageRuntimeConfig()
	cfg.ConvertAsyncPNGToJPEG = true
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"transparent PNG", transparent.Bytes()},
		{"animated PNG", animation.Bytes()},
		{"smaller original PNG", compact.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}},
				Body: io.NopCloser(bytes.NewReader(tc.data)), ContentLength: int64(len(tc.data)),
			}
			result, err := readUpstreamAsyncImageResponse(response, cfg)
			require.NoError(t, err)
			assert.Equal(t, "image/png", result.ContentType)
			assert.Equal(t, tc.data, result.Data)
		})
	}
}

func TestAsyncImageOutputMIMECompatibility(t *testing.T) {
	pngImage := asyncImageBytesFixture(t)
	var jpegData bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpegData, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil))
	jpegImage, err := ValidateImageBytes(jpegData.Bytes(), "image/jpeg", 1<<20, 100)
	require.NoError(t, err)
	webpData, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	require.NoError(t, err)
	webpImage, err := ValidateImageBytes(webpData, "image/webp", 1<<20, 100)
	require.NoError(t, err)
	cfg := DefaultImageRuntimeConfig()
	cfg.DownloadMaxBytes, cfg.DownloadMaxPixels = 1<<20, 100
	cfg.ConvertAsyncPNGToJPEG = true
	task := model.AsyncImageTask{TaskId: "asyncimg_mime_compatibility", CreatedAt: 1793607929}
	for _, tc := range []struct {
		name, declared, extension string
		image                     ImageBytes
	}{
		{"PNG labeled JPEG", "image/jpeg", ".png", pngImage},
		{"JPEG labeled PNG", "image/png", ".jpg", jpegImage},
		{"WebP labeled JPEG", "image/jpeg", ".webp", webpImage},
		{"MIME case and parameters", `IMAGE/WEBP; name="image.webp"`, ".png", pngImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "data:" + tc.declared + ";base64," + base64.StdEncoding.EncodeToString(tc.image.Data)
			output, err := DownloadAsyncImageOutput(t.Context(), raw, cfg)
			require.NoError(t, err)
			assert.Equal(t, tc.image, output, "output MIME, dimensions, bytes and checksum must describe the decoded image")
			assert.Equal(t, tc.extension, filepath.Ext(ImageResultObjectKey(task, 0, output.ContentType)))
			response := &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{tc.declared}},
				Body: io.NopCloser(bytes.NewReader(tc.image.Data)), ContentLength: int64(len(tc.image.Data)),
			}
			downloaded, err := readUpstreamAsyncImageResponse(response, cfg)
			require.NoError(t, err)
			assert.Equal(t, tc.image, downloaded, "HTTP outputs must use the same validated content type and bytes")
			assert.Equal(t, tc.extension, filepath.Ext(ImageResultObjectKey(task, 0, downloaded.ContentType)))
			_, err = DownloadImageReference(t.Context(), raw, cfg)
			require.ErrorContains(t, err, "declared image MIME does not match its bytes")
			_, err = ValidateImageBytes(tc.image.Data, tc.declared, cfg.DownloadMaxBytes, cfg.DownloadMaxPixels)
			assert.ErrorContains(t, err, "declared image MIME does not match its bytes")
		})
	}
	badCRC := bytes.Clone(pngImage.Data)
	badCRC[len(badCRC)-1] ^= 1
	for _, tc := range []struct {
		name, declared, wantError string
		data                      []byte
		maxBytes, maxPixels       int64
	}{
		{name: "HTML MIME", declared: "text/html", data: pngImage.Data, wantError: "declared image MIME does not match its bytes"},
		{name: "generic binary MIME", declared: "application/octet-stream", data: pngImage.Data, wantError: "declared image MIME does not match its bytes"},
		{name: "malformed MIME", declared: "image/jpeg; bad", data: pngImage.Data, wantError: "declared image MIME does not match its bytes"},
		{name: "HTML body", declared: "image/jpeg", data: []byte("<!doctype html><html>upstream error</html>")},
		{name: "truncated PNG", declared: "image/jpeg", data: pngImage.Data[:len(pngImage.Data)-1], wantError: "invalid image container"},
		{name: "corrupt PNG CRC", declared: "image/jpeg", data: badCRC, wantError: "image could not be fully decoded"},
		{name: "excessive trailing data", declared: "image/jpeg", data: append(bytes.Clone(pngImage.Data), bytes.Repeat([]byte{0x5a}, maxNormalizedImageTrailingBytes+1)...), wantError: "invalid image container"},
		{name: "byte limit", declared: "image/jpeg", data: pngImage.Data, maxBytes: int64(len(pngImage.Data) - 1)},
		{name: "pixel limit", declared: "image/jpeg", data: pngImage.Data, maxPixels: 5, wantError: "image pixel limit exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limited := cfg
			if tc.maxBytes > 0 {
				limited.DownloadMaxBytes = tc.maxBytes
			}
			if tc.maxPixels > 0 {
				limited.DownloadMaxPixels = tc.maxPixels
			}
			raw := "data:" + tc.declared + ";base64," + base64.StdEncoding.EncodeToString(tc.data)
			output, err := DownloadAsyncImageOutput(t.Context(), raw, limited)
			require.Error(t, err)
			assert.True(t, IsImageValidationError(err))
			assert.Empty(t, output.Data)
			if tc.wantError != "" {
				assert.ErrorContains(t, err, tc.wantError)
			}
			response := &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{tc.declared}},
				Body: io.NopCloser(bytes.NewReader(tc.data)), ContentLength: int64(len(tc.data)),
			}
			downloaded, err := readUpstreamAsyncImageResponse(response, limited)
			require.Error(t, err)
			assert.True(t, IsImageValidationError(err))
			assert.Empty(t, downloaded.Data)
			if tc.wantError != "" {
				assert.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}

func TestAsyncImageStagedRasterValidation(t *testing.T) {
	pngImage := asyncImageBytesFixture(t)
	badPNG := bytes.Clone(pngImage.Data)
	badPNG[len(badPNG)-1] ^= 1 // Damage the IEND CRC without changing the PNG header.
	var jpegData bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpegData, image.NewRGBA(image.Rect(0, 0, 3, 2)), nil))
	cfg := DefaultImageRuntimeConfig()

	for _, tc := range []struct {
		name, mime string
		data, bad  []byte
	}{
		{"PNG", "image/png", pngImage.Data, badPNG},
		{"JPEG", "image/jpeg", jpegData.Bytes(), jpegData.Bytes()[:jpegData.Len()-1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "data:" + tc.mime + ";base64," + base64.StdEncoding.EncodeToString(tc.data)
			output, err := DownloadImageOutput(t.Context(), raw, cfg)
			require.NoError(t, err)
			require.Equal(t, tc.mime, output.ContentType)
			require.Equal(t, tc.data, output.Data)
			staged := model.AsyncImageStagingObject{
				Data: bytes.Clone(output.Data), ContentType: output.ContentType,
				Checksum: output.Checksum, Width: output.Width, Height: output.Height,
			}
			maxBytes, maxPixels := int64(len(output.Data)), int64(output.Width*output.Height)

			validated, err := validatedImageOutputs.validateStaged(staged, maxBytes, maxPixels)
			require.NoError(t, err)
			assert.Equal(t, output, validated)

			var restarted imageOutputValidationCache
			legacy := staged
			legacy.Data = append(bytes.Clone(staged.Data), []byte("legacy suffix")...)
			validated, err = restarted.validateStaged(legacy, int64(len(legacy.Data)), maxPixels)
			require.NoError(t, err)
			assert.Equal(t, output, validated, "an old row without a cache entry still uses container normalization")

			_, err = validatedImageOutputs.validateStaged(staged, maxBytes-1, maxPixels)
			assert.Error(t, err, "a verified image must fit the current byte limit")
			_, err = validatedImageOutputs.validateStaged(staged, maxBytes, maxPixels-1)
			assert.Error(t, err, "a verified image must fit the current pixel limit")

			wrongDimensions := staged
			wrongDimensions.Width, wrongDimensions.Height = 1, 1
			_, err = validatedImageOutputs.validateStaged(wrongDimensions, maxBytes, 1)
			assert.Error(t, err, "smaller staged dimensions must not bypass the pixel limit")
			validated, err = validatedImageOutputs.validateStaged(wrongDimensions, maxBytes, maxPixels)
			require.NoError(t, err)
			assert.Equal(t, output, validated, "legacy dimension metadata may differ from the decoded image")

			wrongMIME := staged
			wrongMIME.ContentType = "image/webp"
			_, err = validatedImageOutputs.validateStaged(wrongMIME, maxBytes, maxPixels)
			assert.ErrorContains(t, err, "declared image MIME does not match its bytes")

			wrongHash := staged
			wrongHash.Checksum = strings.Repeat("0", 64)
			_, err = validatedImageOutputs.validateStaged(wrongHash, maxBytes, maxPixels)
			assert.ErrorIs(t, err, model.ErrImageConflict)

			corrupted := staged
			corrupted.Data = tc.bad
			_, err = validatedImageOutputs.validateStaged(corrupted, maxBytes, maxPixels)
			assert.Error(t, err, "altered bytes must not reuse the original validation")
			corrupted.Checksum = fmt.Sprintf("%x", sha256.Sum256(corrupted.Data))
			_, err = validatedImageOutputs.validateStaged(corrupted, maxBytes, maxPixels)
			assert.Error(t, err, "a matching database checksum alone cannot validate corrupt data")
		})
	}
}

func asyncImageGIFFixture(t *testing.T, frames int) []byte {
	t.Helper()
	animation := &gif.GIF{LoopCount: 0}
	for i := range frames {
		frame := image.NewPaletted(image.Rect(0, 0, 3, 2), color.Palette{color.Black, color.White})
		frame.SetColorIndex(0, 0, uint8(i%2))
		animation.Image = append(animation.Image, frame)
		animation.Delay = append(animation.Delay, 5+i)
		animation.Disposal = append(animation.Disposal, gif.DisposalBackground)
	}
	var encoded bytes.Buffer
	require.NoError(t, gif.EncodeAll(&encoded, animation))
	return encoded.Bytes()
}

func TestAsyncImageGIFAndSVGOutputs(t *testing.T) {
	gifData := asyncImageGIFFixture(t, 2)
	svgData := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 3 2"><defs><linearGradient id="g"><stop offset="0" stop-color="red"/><stop offset="1" stop-color="blue"/></linearGradient></defs><path fill="url(#g)" d="M0 0H3V2H0Z"/></svg>`)
	cfg := DefaultImageRuntimeConfig()
	cfg.DownloadMaxPixels = 100
	for _, tc := range []struct {
		name, mime, extension string
		data                  []byte
	}{
		{"GIF", "image/gif", ".gif", gifData},
		{"SVG", "image/svg+xml", ".svg", svgData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// OpenAI base64 envelopes and CDNs may incorrectly label results PNG.
			for _, declared := range []string{tc.mime, "image/png", strings.ToUpper(tc.mime) + "; charset=utf-8"} {
				output, err := DownloadImageOutput(t.Context(), "data:"+declared+";base64,"+base64.StdEncoding.EncodeToString(tc.data), cfg)
				require.NoError(t, err)
				assert.Equal(t, tc.mime, output.ContentType)
				assert.Equal(t, 3, output.Width)
				assert.Equal(t, 2, output.Height)
				assert.Equal(t, tc.data, output.Data)
				assert.Equal(t, tc.extension, filepath.Ext(ImageResultObjectKey(model.AsyncImageTask{}, 0, output.ContentType)))
				rechecked, err := validateStoredImageBytes(output.Data, output.ContentType, cfg.DownloadMaxBytes, cfg.DownloadMaxPixels)
				require.NoError(t, err)
				assert.Equal(t, output, rechecked, "staging and archive validation must preserve bytes and checksum")
				response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {declared}}, Body: io.NopCloser(bytes.NewReader(tc.data)), ContentLength: int64(len(tc.data))}
				downloaded, err := readUpstreamAsyncImageResponse(response, cfg)
				require.NoError(t, err)
				assert.Equal(t, output, downloaded)
			}
			_, err := DownloadImageReference(t.Context(), "data:"+tc.mime+";base64,"+base64.StdEncoding.EncodeToString(tc.data), cfg)
			require.Error(t, err, "reference input format policy stays unchanged")
			_, err = validateStoredImageBytes(tc.data, "image/jpeg", cfg.DownloadMaxBytes, cfg.DownloadMaxPixels)
			require.ErrorContains(t, err, "MIME")
			shortLimit := cfg
			shortLimit.DownloadMaxBytes = int64(len(tc.data) - 1)
			_, err = validateImageOutputBytes(tc.data, tc.mime, shortLimit)
			require.Error(t, err)
		})
	}
	output, err := validateImageOutputBytes(append(bytes.Clone(gifData), []byte("tail")...), "image/gif", cfg)
	require.NoError(t, err)
	assert.Equal(t, gifData, output.Data)
	animation, err := gif.DecodeAll(bytes.NewReader(output.Data))
	require.NoError(t, err)
	require.Len(t, animation.Image, 2)
	assert.Equal(t, []int{5, 6}, animation.Delay)
	assert.Equal(t, []byte{gif.DisposalBackground, gif.DisposalBackground}, animation.Disposal)
	assert.Equal(t, 0, animation.LoopCount)
	assert.Equal(t, uint8(1), animation.Image[1].ColorIndexAt(0, 0))
	corrupt := bytes.Clone(gifData)
	// A valid descriptor with invalid LZW data must not be accepted by preflight.
	frameStart := bytes.LastIndex(corrupt, []byte{0x2c, 0, 0, 0, 0, 3, 0, 2, 0})
	require.GreaterOrEqual(t, frameStart, 0)
	lzwOffset := frameStart + 10
	if packed := corrupt[frameStart+9]; packed&0x80 != 0 {
		lzwOffset += 3 * (1 << ((packed & 7) + 1))
	}
	corrupt[lzwOffset] = 0xff
	for _, tc := range []struct {
		name   string
		data   []byte
		pixels int64
	}{
		{"truncated second frame", gifData[:len(gifData)-5], 100},
		{"invalid LZW", corrupt, 100},
		{"aggregate animation pixels", gifData, 11},
		{"canvas pixels", gifData, 5},
		{"frame count", asyncImageGIFFixture(t, 513), 100000},
		{"trailing payload", append(bytes.Clone(gifData), bytes.Repeat([]byte{'x'}, maxNormalizedImageTrailingBytes+1)...), 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateImageOutputBytes(tc.data, "image/gif", ImageRuntimeConfig{DownloadMaxBytes: 1 << 20, DownloadMaxPixels: tc.pixels})
			require.Error(t, err)
			assert.True(t, IsImageValidationError(err))
		})
	}
}

func TestAsyncImageGIFAndSVGUploadAndArchive(t *testing.T) {
	for _, tc := range []struct {
		name, mime string
		data       []byte
	}{
		{"GIF", "image/gif", asyncImageGIFFixture(t, 2)},
		{"SVG", "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="3" height="2"><rect width="3" height="2" fill="red"/></svg>`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			require.NoError(t, model.MigrateImageModels(db))
			_, err := SaveImageStorageProfile(t.Context(), model.ImageStorageProfile{Class: "durable", Backend: "local", Root: t.TempDir(), Active: true}, nil)
			require.NoError(t, err)
			output, err := validateImageOutputBytes(tc.data, tc.mime, cfg)
			require.NoError(t, err)
			task.Status, task.ImageCount = model.ImageTaskUploading, 1
			require.NoError(t, db.Save(&task).Error)
			require.NoError(t, db.Create(&model.AsyncImageStagingObject{TaskId: task.TaskId, ImageIndex: 0, Data: output.Data, ContentType: output.ContentType, Checksum: output.Checksum, Width: output.Width, Height: output.Height}).Error)
			require.NoError(t, UploadAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, model.ImageTaskBillingPending, task.Status)
			assert.Equal(t, 1, task.ResultCount)
			// The archive contract starts from a successfully settled task.
			task.Status, task.BillingStatus = model.ImageTaskSucceeded, "succeeded"
			require.NoError(t, db.Save(&task).Error)
			item, reused, err := ArchiveAsyncImageResult(t.Context(), task.UserId, task.TaskId, 0, "result", cfg)
			require.NoError(t, err)
			assert.False(t, reused)
			again, reused, err := ArchiveAsyncImageResult(t.Context(), task.UserId, task.TaskId, 0, "result", cfg)
			require.NoError(t, err)
			assert.True(t, reused)
			assert.Equal(t, item.AssetId, again.AssetId)
			var object model.ImageStorageObject
			require.NoError(t, db.Where("object_id = ?", item.ObjectId).Take(&object).Error)
			assert.Equal(t, tc.mime, object.ContentType)
			assert.Equal(t, output.Checksum, object.Checksum)
			assert.True(t, strings.HasSuffix(object.ObjectKey, "."+strings.ToLower(tc.name)))
			store, err := GetImageObjectStorage(t.Context(), object)
			require.NoError(t, err)
			stored, err := store.Read(t.Context(), object.ObjectKey, cfg.LibraryImageBytes)
			require.NoError(t, err)
			assert.Equal(t, tc.data, stored)
		})
	}
}

func TestAsyncImageGIFFrameCompatibility(t *testing.T) {
	t.Run("GIF87a static raster", func(t *testing.T) {
		var encoded bytes.Buffer
		palette := color.Palette{color.Black, color.White}
		require.NoError(t, gif.Encode(&encoded, image.NewPaletted(image.Rect(0, 0, 3, 2), palette), nil))
		data := bytes.Clone(encoded.Bytes())
		copy(data[:6], "GIF87a")
		output, err := validateImageOutputBytes(data, "IMAGE/GIF; charset=binary", ImageRuntimeConfig{DownloadMaxBytes: 1 << 20, DownloadMaxPixels: 6})
		require.NoError(t, err)
		assert.Equal(t, data, output.Data)
		assert.Equal(t, "image/gif", output.ContentType)
		assert.Equal(t, 3, output.Width)
		assert.Equal(t, 2, output.Height)
	})
	t.Run("transparent partial frame retains disposal and loop", func(t *testing.T) {
		palette := color.Palette{color.RGBA{}, color.RGBA{R: 255, A: 255}}
		first := image.NewPaletted(image.Rect(0, 0, 4, 3), palette)
		first.SetColorIndex(0, 0, 1)
		second := image.NewPaletted(image.Rect(1, 1, 3, 2), palette)
		second.SetColorIndex(2, 1, 1)
		var encoded bytes.Buffer
		require.NoError(t, gif.EncodeAll(&encoded, &gif.GIF{
			Image: []*image.Paletted{first, second}, Delay: []int{7, 12}, LoopCount: 3,
			Disposal: []byte{gif.DisposalNone, gif.DisposalPrevious},
			Config:   image.Config{ColorModel: palette, Width: 4, Height: 3},
		}))
		cfg := ImageRuntimeConfig{DownloadMaxBytes: 1 << 20, DownloadMaxPixels: 24}
		output, err := validateImageOutputBytes(encoded.Bytes(), "image/png", cfg)
		require.NoError(t, err)
		assert.Equal(t, encoded.Bytes(), output.Data)
		decoded, err := gif.DecodeAll(bytes.NewReader(output.Data))
		require.NoError(t, err)
		require.Len(t, decoded.Image, 2)
		assert.Equal(t, image.Rect(1, 1, 3, 2), decoded.Image[1].Bounds())
		_, _, _, alpha := decoded.Image[1].At(1, 1).RGBA()
		assert.Zero(t, alpha)
		assert.Equal(t, []int{7, 12}, decoded.Delay)
		assert.Equal(t, []byte{gif.DisposalNone, gif.DisposalPrevious}, decoded.Disposal)
		assert.Equal(t, 3, decoded.LoopCount)
		corrupt := bytes.Clone(encoded.Bytes())
		frame := bytes.LastIndex(corrupt, []byte{0x2c, 1, 0, 1, 0, 2, 0, 1, 0})
		require.GreaterOrEqual(t, frame, 0)
		corrupt[frame+1] = 3 // Second frame now extends beyond the canvas.
		_, err = validateImageOutputBytes(corrupt, "image/gif", cfg)
		require.ErrorContains(t, err, "frame bounds")
	})
	t.Run("maximum frame count and exact aggregate budget", func(t *testing.T) {
		data := asyncImageGIFFixture(t, 512)
		cfg := ImageRuntimeConfig{DownloadMaxBytes: 1 << 20, DownloadMaxPixels: 512 * 6}
		output, err := validateImageOutputBytes(data, "image/gif", cfg)
		require.NoError(t, err)
		assert.Equal(t, data, output.Data)
		cfg.DownloadMaxPixels--
		_, err = validateImageOutputBytes(data, "image/gif", cfg)
		require.ErrorContains(t, err, "pixel limit")
	})
}

func TestAsyncImageSVGEmbeddedRaster(t *testing.T) {
	var encoded bytes.Buffer
	require.NoError(t, jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 3, 2)), nil))
	jpegData := encoded.Bytes()
	// JPEG APP15 segments model a large valid data URI without a binary fixture.
	segment := append([]byte{0xff, 0xef, 0xff, 0xff}, make([]byte, 65533)...)
	largeJPEG := append(bytes.Clone(jpegData[:2]), bytes.Repeat(segment, 13)...)
	largeJPEG = append(largeJPEG, jpegData[2:]...)
	const svgStart = `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="3" height="2">`
	const jpegURI = "data:image/jpeg;base64,"
	href := jpegURI + base64.StdEncoding.EncodeToString(jpegData)
	largeHref := jpegURI + base64.StdEncoding.EncodeToString(largeJPEG)
	require.Greater(t, len(largeHref), 1<<20)
	const imageStart = `<image width="3" height="2" `
	const imageEnd = `"/>`
	imageElement := imageStart + `href="` + href + imageEnd
	pngData := asyncImageBytesFixture(t).Data
	const pngURI = "data:image/png;base64,"
	staticPNG := imageStart + `href="` + pngURI + base64.StdEncoding.EncodeToString(pngData) + imageEnd
	animationChunk := binary.BigEndian.AppendUint32([]byte("acTL"), 1)
	animationChunk = binary.BigEndian.AppendUint32(animationChunk, 0)
	animation := binary.BigEndian.AppendUint32(bytes.Clone(pngData[:33]), 8)
	animation = append(animation, animationChunk...)
	animation = binary.BigEndian.AppendUint32(animation, crc32.ChecksumIEEE(animationChunk))
	animation = append(animation, pngData[33:]...)

	for _, tc := range []struct {
		name, elements string
		pixels         int64
	}{
		{"href", imageElement, 12},
		{"large xlink href", imageStart + `xlink:href="` + largeHref + imageEnd, 12},
		{"multiple images at budget", imageElement + imageElement, 18},
		{"static PNG with alpha", staticPNG, 12},
		{"mixed rasters at budget", imageElement + staticPNG, 18},
	} {
		t.Run(tc.name, func(t *testing.T) {
			document := []byte(svgStart + tc.elements + "</svg>")
			cfg := DefaultImageRuntimeConfig()
			cfg.DownloadMaxPixels = tc.pixels
			output, err := DownloadImageOutput(t.Context(), "data:image/svg+xml;base64,"+base64.StdEncoding.EncodeToString(document), cfg)
			require.NoError(t, err)
			assert.Equal(t, "image/svg+xml", output.ContentType)
			assert.Equal(t, 3, output.Width)
			assert.Equal(t, 2, output.Height)
			assert.Equal(t, document, output.Data)
			stored, err := validateStoredImageBytes(output.Data, output.ContentType, int64(len(document)), tc.pixels)
			require.NoError(t, err)
			assert.Equal(t, output, stored)
		})
	}

	for _, tc := range []struct {
		name, elements string
		pixels         int64
	}{
		{"external resource", imageStart + `href="https://example.com/image.jpg` + imageEnd, 100},
		{"nested SVG", imageStart + `href="data:image/svg+xml;base64,PHN2Zy8+` + imageEnd, 100},
		{"non-JPEG bytes", imageStart + `href="` + jpegURI + base64.StdEncoding.EncodeToString(asyncImageBytesFixture(t).Data) + imageEnd, 100},
		{"PNG with incorrect MIME", imageStart + `href="` + pngURI + base64.StdEncoding.EncodeToString(jpegData) + imageEnd, 100},
		{"PNG trailing data", imageStart + `href="` + pngURI + base64.StdEncoding.EncodeToString(append(bytes.Clone(pngData), 'x')) + imageEnd, 100},
		{"PNG animation", imageStart + `href="` + pngURI + base64.StdEncoding.EncodeToString(animation) + imageEnd, 100},
		{"invalid base64", imageStart + `href="` + jpegURI + "invalid!" + imageEnd, 100},
		{"truncated JPEG", imageStart + `href="` + jpegURI + base64.StdEncoding.EncodeToString(jpegData[:len(jpegData)-2]) + imageEnd, 100},
		{"JPEG trailing data", imageStart + `href="` + jpegURI + base64.StdEncoding.EncodeToString(append(bytes.Clone(jpegData), 'x')) + imageEnd, 100},
		{"ambiguous href", imageStart + `href="` + href + `" xlink:href="` + href + imageEnd, 100},
		{"event handler", imageStart + `onload="alert(1)" href="` + href + imageEnd, 100},
		{"cumulative pixels", imageElement + imageElement, 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			document := []byte(svgStart + tc.elements + "</svg>")
			_, err := validateImageOutputBytes(document, "image/svg+xml", ImageRuntimeConfig{DownloadMaxBytes: int64(len(document)), DownloadMaxPixels: tc.pixels})
			require.Error(t, err)
			assert.True(t, IsImageValidationError(err))
		})
	}
}

func TestAsyncImageSVGRejectsActiveAndMalformedContent(t *testing.T) {
	cfg := ImageRuntimeConfig{DownloadMaxBytes: 1 << 20, DownloadMaxPixels: 100}
	for _, body := range []string{
		`<script>alert(1)</script>`,
		`<rect onload="alert(1)"/>`,
		`<foreignObject><div xmlns="http://www.w3.org/1999/xhtml">x</div></foreignObject>`,
		`<use href="https://example.com/a.svg#x"/>`,
		`<use href="data:image/svg+xml,x"/>`,
		`<use href="javascript:alert(1)"/>`,
		`<rect fill="url(https://example.com/a.svg#x)"/>`,
		`<rect style="fill:u\72l(https://example.com/x)"/>`,
		`<style>@import 'https://example.com/x';</style>`,
		`<style>rect { fill: url(//example.com/x); }</style>`,
		`<animate attributeName="href" values="javascript:alert(1)"/>`,
		`<set attributeName="onload" to="alert(1)"/>`,
		`<g xmlns="http://www.w3.org/1999/xhtml"><script/></g>`,
		`<use xmlns:xlink="http://www.w3.org/1999/xlink" xlink:href="https://example.com/x"/>`,
		`<g xml:base="https://example.com/"><use href="#x"/></g>`,
		`<rect fill="url(&#104;ttps://example.com/x)"/>`,
		`<rect style="fill:u/**/rl(https://example.com/x)"/>`,
		`<use id="recursive" href="#recursive"/>`,
		`<defs><g id="a"><use href="#b"/></g><g id="b"><use href="#a"/></g></defs>`,
		`<use href="#missing"/>`,
		strings.Repeat(`<g>`, 64) + strings.Repeat(`</g>`, 64),
		`<g>`,
	} {
		t.Run(body, func(t *testing.T) {
			_, err := validateImageOutputBytes([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="3" height="2">`+body+`</svg>`), "image/svg+xml", cfg)
			require.Error(t, err)
			assert.True(t, IsImageValidationError(err))
		})
	}
	for _, data := range []string{
		`<!DOCTYPE svg [<!ENTITY x "text">]><svg xmlns="http://www.w3.org/2000/svg" width="3" height="2">&x;</svg>`,
		`<?xml-stylesheet href="https://example.com/x"?><svg xmlns="http://www.w3.org/2000/svg" width="3" height="2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" width="NaN" height="2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" width="1e30" height="2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 0 2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" width="3" height="2"/><svg/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" width="3" width="4" height="2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" width="3em" height="2em"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" width="0x1p0" height="2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" width="3" height="1_0"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 0x1p0 2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 3 1_0"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0,,0,3,2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0,0,3,2,"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox=",0,0,3,2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0, ,0,3,2"/>`,
		`<svg xmlns="http://www.w3.org/2000/svg"/>`,
	} {
		_, err := validateImageOutputBytes([]byte(data), "image/svg+xml", cfg)
		require.Error(t, err, data)
	}
	t.Run("repeated references cannot expand exponentially", func(t *testing.T) {
		var document strings.Builder
		document.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" width="3" height="2"><defs><g id="s0"><rect width="1" height="1"/></g>`)
		for i := range 16 {
			fmt.Fprintf(&document, `<g id="s%d"><use href="#s%d"/><use href="#s%d"/></g>`, i+1, i, i)
		}
		document.WriteString(`</defs><use href="#s16"/></svg>`)
		_, err := validateImageOutputBytes([]byte(document.String()), "image/svg+xml", cfg)
		require.Error(t, err)
		assert.True(t, IsImageValidationError(err))
	})
}

func TestAsyncImageSVGStaticOutputs(t *testing.T) {
	for _, tc := range []struct {
		name          string
		document      string
		width, height int
	}{
		{
			name:     "BOM and XML declaration",
			document: "\xef\xbb\xbf" + `<?xml version="1.0" encoding="UTF-8"?><svg xmlns="http://www.w3.org/2000/svg" width="3" height="2"><text x="1" y="1">房子 &amp; house</text></svg>`,
			width:    3, height: 2,
		},
		{
			name:     "stylesheet gradient and local reuse",
			document: `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 3 2"><style><![CDATA[.paint { fill: url('#gradient'); stroke: rgb(0, 0, 0); } text { font-family: 'Noto Sans', sans-serif; font-size: 1px; }]]></style><defs><linearGradient id="gradient"><stop offset="0" stop-color="#fff"/><stop offset="1" stop-color="#000"/></linearGradient><path id="shape" d="M0 0L3 2"/></defs><use xlink:href="#shape" class="paint"/><text x="1" y="1" style="fill: #f00; opacity: 0.8">SVG</text></svg>`,
			width:    3, height: 2,
		},
		{
			name:     "viewBox with responsive dimensions",
			document: `<svg xmlns="http://www.w3.org/2000/svg" width="100%" height="100%" viewBox="0,0,3,2"/>`,
			width:    3, height: 2,
		},
		{
			name:     "viewBox mixed separators and decimal exponents",
			document: `<svg xmlns="http://www.w3.org/2000/svg" viewBox=" 0 , 0 3e0, .2e1 "/>`,
			width:    3, height: 2,
		},
		{
			name:     "single explicit dimension preserves aspect ratio",
			document: `<svg xmlns="http://www.w3.org/2000/svg" width="6" viewBox="0 0 3 2"/>`,
			width:    6, height: 4,
		},
		{
			name:     "physical units round up to pixels",
			document: `<svg xmlns="http://www.w3.org/2000/svg" width="1in" height="1pt"/>`,
			width:    96, height: 2,
		},
		{
			name:     "prefixed SVG namespace",
			document: `<s:svg xmlns:s="http://www.w3.org/2000/svg" width="3.5px" height="2.1px"><s:rect width="3" height="2"/></s:svg>`,
			width:    4, height: 3,
		},
		{
			name:     "accessibility text is not CSS",
			document: `<svg xmlns="http://www.w3.org/2000/svg" width="3" height="2" role="img" aria-label="Logo (draft): A &lt; B" aria-labelledby="title" aria-describedby="description"><title id="title">Logo</title><desc id="description">Draft</desc><rect class="shape draft:version" width="3" height="2"/></svg>`,
			width:    3, height: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.document)
			cfg := ImageRuntimeConfig{DownloadMaxBytes: 1 << 20, DownloadMaxPixels: 1000}
			output, err := validateImageOutputBytes(data, "image/svg+xml", cfg)
			require.NoError(t, err)
			assert.Equal(t, "image/svg+xml", output.ContentType)
			assert.Equal(t, tc.width, output.Width)
			assert.Equal(t, tc.height, output.Height)
			assert.Equal(t, data, output.Data, "stored SVG bytes remain stable for archival checksums")
			again, err := validateStoredImageBytes(output.Data, output.ContentType, 1<<20, 1000)
			require.NoError(t, err)
			assert.Equal(t, output.Checksum, again.Checksum)
			cfg.DownloadMaxPixels = int64(tc.width*tc.height - 1)
			_, err = validateImageOutputBytes(data, "image/svg+xml", cfg)
			require.ErrorContains(t, err, "pixel limit")
		})
	}
}

func TestResolveImageReferenceTransportMode(t *testing.T) {
	assert.Equal(t, "passthrough_fallback_local", ResolveImageReferenceTransportMode("passthrough_fallback_local", 0))
	assert.Equal(t, "local", ResolveImageReferenceTransportMode("passthrough_fallback_local", 1))
	assert.Equal(t, "passthrough", ResolveImageReferenceTransportMode("passthrough", 2))
	assert.Equal(t, "local", ResolveImageReferenceTransportMode("local", 2))
}

func TestAsyncImageHostingFallbackKeepsValidatedResults(t *testing.T) {
	for _, scenario := range []struct {
		name, fallback, wantSource string
		protected                  bool
	}{
		{name: "URL falls back to original while Base64 stays local", fallback: "upstream", wantSource: "upstream"},
		{name: "URL uses configured local fallback", fallback: "local", wantSource: "local"},
		{name: "protected image never leaves controlled storage", fallback: "upstream", wantSource: "local", protected: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			extra := []any{&model.ImageStorageObject{}, &model.ImageUploadIntent{}, &model.AsyncImageStagingObject{}, &model.AsyncImageResult{}, &model.CanvasGrant{}}
			require.NoError(t, db.AutoMigrate(extra...))
			t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(extra...)) })
			hosting := DefaultImageHostingConfig()
			hosting.Enabled, hosting.AllowPrivateNetwork = true, true
			hosting.BaseURL, hosting.Retries, hosting.TimeoutSeconds = "https://127.0.0.1:1", 0, 1
			hosting.FailureThreshold, hosting.URLFallback = 1, scenario.fallback
			hosting, err := SaveImageHostingConfig(t.Context(), hosting, "private-upload-token", false, 0)
			require.NoError(t, err)
			if scenario.protected {
				require.NoError(t, db.Create(&model.CanvasGrant{TokenID: task.TokenId, UserID: task.UserId, Subject: "protected-subject"}).Error)
			}
			valid := asyncImageBytesFixture(t)
			sourceURL := "https://provider.example.com/generated.png?expires=2000000000"
			staging := []model.AsyncImageStagingObject{
				{TaskId: task.TaskId, ImageIndex: 0, Data: valid.Data, ContentType: valid.ContentType, Width: valid.Width, Height: valid.Height, Checksum: valid.Checksum, SourceURL: sourceURL},
				{TaskId: task.TaskId, ImageIndex: 1, Data: valid.Data, ContentType: valid.ContentType, Width: valid.Width, Height: valid.Height, Checksum: valid.Checksum},
			}
			require.NoError(t, db.Create(&staging).Error)
			require.NoError(t, db.Model(&task).Updates(map[string]any{"status": model.ImageTaskUploading, "image_count": 2}).Error)
			require.NoError(t, db.First(&task, task.Id).Error)
			require.NoError(t, UploadAsyncImageTask(t.Context(), &task, cfg))
			var results []model.AsyncImageResult
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Order("image_index").Find(&results).Error)
			require.Len(t, results, 2)
			for index, result := range results {
				var object model.ImageStorageObject
				require.NoError(t, db.Where("object_id = ?", result.ObjectId).Take(&object).Error)
				want := "local"
				if index == 0 {
					want = scenario.wantSource
				}
				assert.Equal(t, want, object.DeliverySource)
				assert.Equal(t, valid.Width, object.Width)
				assert.Equal(t, valid.Height, object.Height)
				if want == "upstream" {
					assert.Equal(t, sourceURL, ImageResultDeliveryURL(object))
				} else {
					assert.Empty(t, ImageResultDeliveryURL(object))
				}
				store, err := GetImageObjectStorage(t.Context(), object)
				require.NoError(t, err)
				data, err := store.Read(t.Context(), object.ObjectKey, 1<<20)
				require.NoError(t, err)
				assert.Equal(t, valid.Data, data)
				// A resumed local phase reuses its committed delivery choice.
				before := object.DeliverySource
				require.NoError(t, SelectImageResultDelivery(t.Context(), task, &object, valid))
				assert.Equal(t, before, object.DeliverySource)
			}
			var current model.AsyncImageTask
			require.NoError(t, db.First(&current, task.Id).Error)
			assert.Equal(t, model.ImageTaskBillingPending, current.Status)
			assert.Equal(t, 2, current.ResultCount)
			assert.Zero(t, current.RetryCount)
			assert.Equal(t, task.SelectedChannelCipher, current.SelectedChannelCipher)
			assert.True(t, hosting.HasToken)
		})
	}
}

func TestAsyncImageLocalStorageAndDurableIntentRetry(t *testing.T) {
	asyncImageKeyFixture(t)
	previousDB := model.DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "storage.db")), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	t.Cleanup(func() { model.DB = previousDB; sqlDB, _ := db.DB(); _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	require.NoError(t, model.MigrateImageModels(db))
	require.NoError(t, model.MigrateImageModels(db))
	profile, err := SaveImageStorageProfile(context.Background(), model.ImageStorageProfile{Class: "temporary", Backend: "local", Root: t.TempDir(), Active: true}, nil)
	require.NoError(t, err)
	valid := asyncImageBytesFixture(t)
	store, err := OpenImageStorage(context.Background(), profile)
	require.NoError(t, err)
	key := "results/2026/09/16/image.png"
	intent := model.ImageUploadIntent{IntentKey: "deterministic-intent", Class: "temporary", ProfileId: profile.ProfileId, ObjectKey: key, Checksum: valid.Checksum, ByteSize: int64(len(valid.Data)), ContentType: valid.ContentType, Status: "pending", CreatedAt: time.Now().Unix()}
	first, err := StoreImageIntent(context.Background(), intent, valid, time.Now().Unix()+3600)
	require.NoError(t, err)
	second, err := StoreImageIntent(context.Background(), intent, valid, time.Now().Unix()+3600)
	require.NoError(t, err)
	assert.Equal(t, first.ObjectId, second.ObjectId)
	var count int64
	require.NoError(t, db.Model(&model.ImageStorageObject{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)
	read, err := store.Read(context.Background(), key, int64(len(valid.Data)))
	require.NoError(t, err)
	assert.Equal(t, valid.Data, read)
	for _, key := range []string{"../outside.png", "/outside.png", "C:/outside.png", "a/../../outside.png", "a\\outside.png"} {
		_, err := store.LocalPath(key, true)
		assert.Error(t, err, key)
	}
	expires := strconv.FormatInt(time.Now().Unix()+60, 10)
	signed, err := ImageObjectURL(context.Background(), first, "https://gateway.example", 60)
	require.NoError(t, err)
	assert.Contains(t, signed, "/api/image-objects/")
	assert.False(t, VerifyImageObjectSignature(first.ObjectId, expires, "test", "invalid"))
	link, err := url.Parse(signed)
	require.NoError(t, err)
	query := link.Query()
	assert.True(t, VerifyImageObjectSignature(first.ObjectId, query.Get("expires"), query.Get("key"), query.Get("signature")))
	assert.False(t, VerifyImageObjectSignature("another-object", query.Get("expires"), query.Get("key"), query.Get("signature")))
	assert.False(t, VerifyImageObjectSignature(first.ObjectId, "0", query.Get("key"), query.Get("signature")))
	assert.False(t, VerifyImageObjectSignature(first.ObjectId, query.Get("expires"), "unknown-key", query.Get("signature")))
	assert.False(t, VerifyImageObjectSignature(first.ObjectId, query.Get("expires")+"0", query.Get("key"), query.Get("signature")))
	require.NoError(t, store.Delete(context.Background(), key))
	require.NoError(t, store.Delete(context.Background(), key))
	_, err = store.Read(context.Background(), key, 1<<20)
	assert.ErrorIs(t, err, ErrImageObjectMissing)
	_, err = os.Stat(filepath.Join(profile.Root, "outside.png"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestVideoCapabilityNarrowingAndRequestValidation(t *testing.T) {
	profile := jsplugin.VideoProfile{Models: []string{"video-model"}, Modes: []jsplugin.VideoModeProfile{
		{Name: "text_to_video", Duration: &jsplugin.VideoDurationProfile{Min: 1, Max: 15, Step: 1, Default: 5}, Resolutions: []string{"480p", "720p", "1080p"}, DefaultResolution: "720p", AspectRatios: []string{"16:9", "9:16"}, DefaultAspectRatio: "16:9"},
		{Name: "image_to_video", Duration: &jsplugin.VideoDurationProfile{Min: 1, Max: 15, Step: 1, Default: 5}, Resolutions: []string{"720p"}, DefaultResolution: "720p", Inputs: []jsplugin.VideoInputProfile{{Name: "image", Kind: "image", Sources: []string{"url"}, MaxItems: 1, Required: true}}},
		{Name: "reference_to_video", Duration: &jsplugin.VideoDurationProfile{Min: 1, Max: 15, Step: 1, Default: 5}, Resolutions: []string{"480p", "720p"}, DefaultResolution: "720p", Inputs: []jsplugin.VideoInputProfile{{Name: "reference_images", Kind: "image", Sources: []string{"url", "data_uri"}, MaxItems: 7, Required: true}}},
	}}
	maximum := 10
	defaultDuration := 6
	narrowed, err := ApplyVideoModelOverrides(profile, VideoModelOverrides{
		Modes:             []string{"reference_to_video"},
		Duration:          &VideoDurationOverrides{Max: &maximum, Default: &defaultDuration},
		Resolutions:       []string{"720p"},
		DefaultResolution: "720p",
		MaxInputItems:     map[string]int{"reference_images": 3},
	})
	require.NoError(t, err)
	require.Len(t, narrowed.Modes, 1)
	assert.Equal(t, "reference_to_video", narrowed.Modes[0].Name)
	assert.Equal(t, 10, narrowed.Modes[0].Duration.Max)
	assert.Equal(t, 6, narrowed.Modes[0].Duration.Default)
	assert.Equal(t, []string{"720p"}, narrowed.Modes[0].Resolutions)
	assert.Equal(t, 3, narrowed.Modes[0].Inputs[0].MaxItems)
	assert.Equal(t, 15, profile.Modes[2].Duration.Max, "narrowing must not mutate the plugin declaration")

	request := map[string]any{"duration": float64(10), "resolution": "720p", "reference_images": []any{"https://cdn.example/one.png", "data:image/png;base64,eA=="}}
	require.NoError(t, ValidateVideoProfileRequest(narrowed, "reference_to_video", request, nil))
	request["duration"] = float64(11)
	assert.ErrorContains(t, ValidateVideoProfileRequest(narrowed, "reference_to_video", request, nil), "duration")
	request["duration"] = float64(10)
	request["reference_images"] = []any{"asset://one"}
	assert.ErrorContains(t, ValidateVideoProfileRequest(narrowed, "reference_to_video", request, nil), "source")
	request["reference_images"] = []any{"https://cdn.example/one.png"}
	request["reference_videos"] = []any{"https://cdn.example/video.mp4"}
	assert.ErrorContains(t, ValidateVideoProfileRequest(narrowed, "reference_to_video", request, nil), "not enabled")
	for _, tc := range []struct {
		name, action, wantError string
		references              []any
	}{
		{name: "canonical image references", action: "reference_to_video", references: []any{map[string]any{"type": "image", "role": "reference", "source": "https://cdn.example/one.png"}}},
		{name: "canonical references enforce source policy", action: "reference_to_video", references: []any{map[string]any{"type": "image", "role": "reference_image", "source": "asset://one"}}, wantError: "source"},
		{name: "canonical references enforce narrowed limit", action: "reference_to_video", references: []any{map[string]any{"type": "image", "role": "reference", "source": "https://cdn.example/one.png"}, map[string]any{"type": "image", "role": "reference", "source": "https://cdn.example/two.png"}, map[string]any{"type": "image", "role": "reference", "source": "https://cdn.example/three.png"}, map[string]any{"type": "image", "role": "reference", "source": "https://cdn.example/four.png"}}, wantError: "limit"},
		{name: "canonical references enforce media kind policy", action: "reference_to_video", references: []any{map[string]any{"type": "image", "role": "reference", "source": "https://cdn.example/one.png"}, map[string]any{"type": "video", "role": "reference_video", "source": "https://cdn.example/video.mp4"}}, wantError: "not enabled"},
		{name: "canonical first frame satisfies required image", action: "image_to_video", references: []any{map[string]any{"type": "image", "role": "first_frame", "source": "https://cdn.example/first.png"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := narrowed
			if tc.action == "image_to_video" {
				selected = profile
			}
			err := ValidateVideoProfileRequest(selected, tc.action, map[string]any{"references": tc.references}, nil)
			if tc.wantError != "" {
				assert.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}

	legacyNative := map[string]any{"metadata": map[string]any{"content": []any{map[string]any{
		"type": "image_url", "image_url": map[string]any{"url": "https://cdn.example/legacy.png"},
	}}}}
	require.NoError(t, ValidateVideoProfileRequest(profile, "image_to_video", legacyNative, nil))

	customInputProfile := jsplugin.VideoProfile{Models: []string{"video-model"}, Modes: []jsplugin.VideoModeProfile{{
		Name: "reference_to_video", Duration: &jsplugin.VideoDurationProfile{Values: []int{5}, Default: 5}, Resolutions: []string{"720p"}, DefaultResolution: "720p",
		Inputs: []jsplugin.VideoInputProfile{{Name: "storyboard", Kind: "image", Sources: []string{"url"}, MaxItems: 2, Required: true}},
	}}}
	require.NoError(t, ValidateVideoProfileRequest(customInputProfile, "reference_to_video", map[string]any{
		"storyboard": []any{"https://cdn.example/frame-1.png", "https://cdn.example/frame-2.png"},
	}, nil))
	assert.ErrorContains(t, ValidateVideoProfileRequest(customInputProfile, "reference_to_video", map[string]any{}, nil), "required")

	_, err = ApplyVideoModelOverrides(profile, VideoModelOverrides{Resolutions: []string{"4k"}})
	assert.ErrorContains(t, err, "expands")
	tooMany := 8
	_, err = ApplyVideoModelOverrides(profile, VideoModelOverrides{MaxInputItems: map[string]int{"reference_images": tooMany}})
	assert.ErrorContains(t, err, "expands")

	operationDuration := jsplugin.VideoDurationProfile{Min: 2, Max: 10, Step: 1, Default: 6}
	operationProfile := jsplugin.VideoProfile{Models: []string{"video-model"}, Modes: []jsplugin.VideoModeProfile{
		{Name: "edit_video", Inputs: []jsplugin.VideoInputProfile{{Name: "video", Kind: "video", Sources: []string{"url"}, MaxItems: 1, Required: true}}},
		{Name: "extend_video", Duration: &operationDuration, ExtensionDirections: []string{"forward", "backward"}, DefaultExtensionDirection: "backward", Inputs: []jsplugin.VideoInputProfile{{Name: "video", Kind: "video", Sources: []string{"url", "asset"}, MaxItems: 1, Required: true}}},
	}}
	editRequest := map[string]any{"prompt": "restyle", "video": "https://cdn.example/source.mp4"}
	require.NoError(t, ValidateVideoProfileRequest(operationProfile, "edit_video", editRequest, nil))
	editRequest["duration"] = float64(5)
	assert.ErrorContains(t, ValidateVideoProfileRequest(operationProfile, "edit_video", editRequest, nil), "fixed")
	delete(editRequest, "duration")
	delete(editRequest, "prompt")
	assert.ErrorContains(t, ValidateVideoProfileRequest(operationProfile, "edit_video", editRequest, nil), "prompt")
	editRequest["prompt"] = "restyle"
	editRequest["source_task_id"] = "old-task"
	assert.ErrorContains(t, ValidateVideoProfileRequest(operationProfile, "edit_video", editRequest, nil), "source_task_id")
	delete(editRequest, "source_task_id")

	extendRequest := map[string]any{"prompt": "continue", "video": "asset://source", "duration": float64(10), "extension_direction": "forward"}
	require.NoError(t, ValidateVideoProfileRequest(operationProfile, "extend_video", extendRequest, nil))
	extendRequest["extension_direction"] = "sideways"
	assert.ErrorContains(t, ValidateVideoProfileRequest(operationProfile, "extend_video", extendRequest, nil), "direction")
	extendRequest["extension_direction"] = "backward"
	extendRequest["seconds"] = float64(10)
	assert.ErrorContains(t, ValidateVideoProfileRequest(operationProfile, "extend_video", extendRequest, nil), "cannot both")

	directions := []string{"backward"}
	narrowedOperations, err := ApplyVideoModelOverrides(operationProfile, VideoModelOverrides{ExtensionDirections: directions, DefaultExtensionDirection: "backward"})
	require.NoError(t, err)
	assert.Empty(t, narrowedOperations.Modes[0].ExtensionDirections)
	assert.Equal(t, directions, narrowedOperations.Modes[1].ExtensionDirections)
	mixedAspectProfile := jsplugin.VideoProfile{Models: []string{"video-model"}, Modes: []jsplugin.VideoModeProfile{
		{Name: "text_to_video", AspectRatios: []string{"16:9", "9:16"}, DefaultAspectRatio: "16:9"},
		operationProfile.Modes[0],
	}}
	narrowedAspects, err := ApplyVideoModelOverrides(mixedAspectProfile, VideoModelOverrides{AspectRatios: []string{"9:16"}, DefaultAspectRatio: "9:16"})
	require.NoError(t, err)
	assert.Equal(t, []string{"9:16"}, narrowedAspects.Modes[0].AspectRatios)
	assert.Equal(t, "9:16", narrowedAspects.Modes[0].DefaultAspectRatio)
	assert.Empty(t, narrowedAspects.Modes[1].AspectRatios)
	_, err = ApplyVideoModelOverrides(jsplugin.VideoProfile{Models: []string{"video-model"}, Modes: []jsplugin.VideoModeProfile{operationProfile.Modes[0]}}, VideoModelOverrides{ExtensionDirections: directions})
	assert.ErrorContains(t, err, "unavailable")
}

func TestVideoPoolResolutionPresets(t *testing.T) {
	for _, testCase := range []struct {
		input, expected string
	}{
		{"480p", "1K"}, {"720p", "1K"}, {"1080p", "2K"}, {"2K", "2K"}, {"4K", "4K"}, {"1920x1080", "2K"}, {"3840x2160", "4K"},
	} {
		assert.Equal(t, testCase.expected, VideoPoolResolution(testCase.input), testCase.input)
	}
}

func TestVideoReadinessReportsSafeFailureReasons(t *testing.T) {
	previousDB := model.DB
	previousRedis, previousRedisEnabled := common.RDB, common.RedisEnabled
	previousSecret, previousPlugins := common.CryptoSecret, constant.TaskPluginEnabled
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "video-readiness.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB = db
	common.RDB = nil
	common.RedisEnabled = false
	common.CryptoSecret = ""
	constant.TaskPluginEnabled = false
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "")
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "")
	t.Cleanup(func() {
		model.DB = previousDB
		common.RDB, common.RedisEnabled = previousRedis, previousRedisEnabled
		common.CryptoSecret, constant.TaskPluginEnabled = previousSecret, previousPlugins
		connection, closeErr := db.DB()
		if assert.NoError(t, closeErr) {
			assert.NoError(t, connection.Close())
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	require.NoError(t, SaveMediaRuntimeConfig(t.Context(), DefaultMediaRuntimeConfig()))

	readiness, err := GetVideoReadiness(t.Context())
	require.NoError(t, err)
	assert.False(t, readiness.Ready)
	require.Len(t, readiness.Checks, 5)
	for _, check := range readiness.Checks {
		assert.False(t, check.Ready, check.Key)
		assert.NotEmpty(t, check.Reason, check.Key)
		assert.NotContains(t, check.Reason, "ASYNC_IMAGE_PAYLOAD_KEYS")
		assert.NotContains(t, check.Reason, "CRYPTO_SECRET")
	}
}

func TestAsyncImageLocalReferenceCheckpoint(t *testing.T) {
	t.Run("partial preparation reuses durable slots across channels", func(t *testing.T) {
		db, task, request, cfg, other := asyncImageWorkerFixture(t)
		entities := []any{&model.ImageInputAlias{}, &model.ImageInputObject{}}
		require.NoError(t, db.AutoMigrate(entities...))
		t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(entities...)) })
		cfg.ReferenceConcurrency = 0 // Cache misses fail before networking.
		image := asyncImageBytesFixture(t)
		first, mask := "https://reference.example/first.png", "https://reference.example/mask.png"
		request.Parts = []AsyncImageInputPart{{Type: "text", Text: "retain prompt order"}, {Type: "image_url", URL: first}, {Type: "mask", URL: mask}}
		seed := func(source string) {
			identity := ImageIdentityHash(strconv.Itoa(task.TokenId), source)
			plain, err := common.Marshal(image)
			require.NoError(t, err)
			cipher, err := EncryptImagePayload(plain, "reference:"+identity)
			require.NoError(t, err)
			keys := []string{ImageRedisKey("reference-cache", "data"), ImageRedisKey("reference-cache", "expires"), ImageRedisKey("reference-cache", "sizes"), ImageRedisKey("reference-cache", "bytes")}
			result, err := imageReferenceCacheWrite.Run(t.Context(), common.RDB, keys, time.Now().Unix(), identity, time.Now().Unix()+60, len(cipher), cfg.ReferenceCacheBytes, cipher, 60).Int()
			require.NoError(t, err)
			require.Equal(t, 1, result)
		}
		seed(first)
		err := PrepareAsyncImageLocalReferences(t.Context(), &task, &request, cfg)
		require.Error(t, err)
		require.Contains(t, err.Error(), "capacity")
		var stored model.AsyncImageTask
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
		data, err := DecryptImagePayload(stored.RequestCipher, "task:"+task.TaskId)
		require.NoError(t, err)
		var recovered AsyncImageRequest
		require.NoError(t, common.Unmarshal(data, &recovered))
		require.True(t, recovered.LocalReferencesRequested)
		require.Equal(t, image.DataURL(), recovered.Parts[1].LocalURL)
		assert.Equal(t, first, recovered.Parts[1].URL)
		assert.Empty(t, recovered.Parts[2].LocalURL)
		assert.Equal(t, model.AsyncImageExecutionDeadline(task, cfg.ExecutionTimeout), recovered.Parts[1].LocalExpiresAt)
		// Lose every volatile cache entry and change the execution channel. Only the
		// previously incomplete mask is supplied again; downloading first is blocked.
		require.NoError(t, common.RDB.FlushDB(t.Context()).Err())
		seed(mask)
		require.NoError(t, db.Model(&stored).Update("channel_id", other.Id).Error)
		stored.ChannelId = other.Id
		stale := stored
		require.NoError(t, PrepareAsyncImageLocalReferences(t.Context(), &stored, &recovered, cfg))
		require.Len(t, recovered.Parts, 3)
		assert.Equal(t, "text", recovered.Parts[0].Type)
		assert.Equal(t, "image_url", recovered.Parts[1].Type)
		assert.Equal(t, "mask", recovered.Parts[2].Type)
		assert.Equal(t, image.DataURL(), recovered.Parts[2].LocalURL)
		assert.ErrorIs(t, model.SaveAsyncImageLocalReferences(t.Context(), &stale, stored.RequestCipher), model.ErrImageConflict)
		require.NoError(t, common.RDB.FlushDB(t.Context()).Err())
		require.NoError(t, PrepareAsyncImageLocalReferences(t.Context(), &stored, &recovered, cfg))
		lower := cfg
		lower.DownloadMaxBytes = int64(len(image.Data) - 1)
		_, err = ResolveAsyncImageInputPart(t.Context(), task.TokenId, recovered.Parts[1], lower)
		require.Error(t, err, "the new channel's stricter size limit still applies")
		expired := recovered.Parts[1]
		expired.LocalExpiresAt = time.Now().Unix() - 1
		_, err = ResolveAsyncImageInputPart(t.Context(), task.TokenId, expired, cfg)
		require.ErrorContains(t, err, "expired")
		// A local copy retains original SC ownership and expiry checks.
		local := recovered.Parts[1]
		local.LocalBound = true
		input := model.ImageInputObject{InputId: "sc-local-copy", TokenId: task.TokenId, KeyHash: ImageIdentityHash("sc-local-copy"), Status: "active", ExpiresAt: time.Now().Unix() + 60}
		require.NoError(t, db.Create(&input).Error)
		require.NoError(t, db.Create(&model.ImageInputAlias{UrlHash: ImageIdentityHash(first), InputId: input.InputId, TokenId: task.TokenId}).Error)
		_, err = ResolveAsyncImageInputPart(t.Context(), task.TokenId, local, cfg)
		require.NoError(t, err)
		_, err = ResolveAsyncImageInputPart(t.Context(), task.TokenId+1, local, cfg)
		require.ErrorContains(t, err, "another Token")
		require.NoError(t, db.Model(&input).Update("expires_at", time.Now().Unix()-1).Error)
		_, err = ResolveAsyncImageInputPart(t.Context(), task.TokenId, local, cfg)
		require.ErrorContains(t, err, "expired")
	})
	t.Run("pending byte budget and sent requests cannot be overwritten", func(t *testing.T) {
		db, task, _, _, _ := asyncImageWorkerFixture(t)
		original := append([]byte(nil), task.RequestCipher...)
		t.Setenv("ASYNC_MEDIA_TOKEN_PENDING_BYTES", strconv.Itoa(len(original)))
		require.ErrorIs(t, model.SaveAsyncImageLocalReferences(t.Context(), &task, append(original, 0)), model.ErrAsyncQueueFull)
		t.Setenv("ASYNC_MEDIA_TOKEN_PENDING_BYTES", strconv.Itoa(128<<20))
		require.NoError(t, db.Model(&task).Update("dispatched_at", time.Now().Unix()).Error)
		require.ErrorIs(t, model.SaveAsyncImageLocalReferences(t.Context(), &task, original), model.ErrImageConflict)
		var saved model.AsyncImageTask
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&saved).Error)
		assert.Equal(t, original, saved.RequestCipher)
	})
}

func TestAsyncImagePolicyUnavailableRecovery(t *testing.T) {
	for _, phase := range []string{"new submission", "accepted poll", "accepted output"} {
		t.Run(phase, func(t *testing.T) {
			db, task, request, cfg, _ := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			checkpoint := model.ImageRetryPolicyState{Pending: true, Decision: mediaretry.Decision{Matched: true, RuleID: "rule", StepID: "step", Action: mediaretry.OtherChannel}, Fact: mediaretry.Fact{Message: "temporary", MediaType: "image", Deadline: time.Now().Unix() + 300}}
			if phase == "accepted poll" {
				task.UpstreamTaskId = "accepted-job"
				task.DispatchedAt = time.Now().Unix()
				checkpoint.Decision.Action = mediaretry.PollSameJob
				checkpoint.Fact.HasUpstreamTask = true
				checkpoint.Fact.Accepted = true
			}
			if phase == "accepted output" {
				task.UpstreamSucceededAt = time.Now().Unix()
				request.Completion = &AsyncImageCompletion{Body: common.RawMessage(`{"data":[]}`)}
				checkpoint.Decision.Action = mediaretry.ResumeDownload
				checkpoint.Fact.HasOutput = true
			}
			encoded, err := common.Marshal(checkpoint)
			require.NoError(t, err)
			task.RetryPolicyState = string(encoded)
			data, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = EncryptImagePayload(data, "task:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Model(&task).Updates(map[string]any{"upstream_task_id": task.UpstreamTaskId, "upstream_succeeded_at": task.UpstreamSucceededAt, "dispatched_at": task.DispatchedAt, "retry_policy_state": task.RetryPolicyState, "request_cipher": task.RequestCipher}).Error)
			require.NoError(t, db.Model(&model.Option{}).Where(map[string]any{"key": model.MediaRetryPolicyOptionKey}).Update("value", "{").Error)
			calls := 0
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				assert.Equal(t, task.ChannelId, channel.Id)
				assert.Equal(t, task.UpstreamTaskId, current.UpstreamTaskId)
				assert.ErrorIs(t, before(), model.ErrImageConflict, "recovery cannot generate again")
				code := "upstream_poll_failed"
				if phase == "accepted output" {
					code = "result_download_failed"
					require.NotNil(t, outbound.Completion)
				}
				return nil, model.AsyncImageBill{}, &AsyncImageFailure{Code: 606, InternalCode: code, Message: "temporary recovery failure"}
			}
			err = invokeAsyncImageTask(t.Context(), &task, cfg)
			if phase == "new submission" {
				require.ErrorIs(t, err, errImageRetryPolicyUnavailable)
				assert.Zero(t, calls)
				return
			}
			require.NoError(t, err)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, 1, calls)
			assert.Equal(t, model.ImageTaskInvoking, task.Status)
			assert.Zero(t, task.RetryCount)
			assert.Greater(t, task.NextAttemptAt, time.Now().Unix())
			var bill model.AsyncImageBill
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
			assert.Equal(t, "reserved", bill.Status)
		})
	}
	t.Run("billing confirmation proceeds without a usable policy", func(t *testing.T) {
		db, task, _, cfg, _ := asyncImageWorkerFixture(t)
		require.NoError(t, db.AutoMigrate(&model.AsyncImageStagingObject{}))
		t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(&model.AsyncImageStagingObject{})) })
		cfg.AutoArchive = false
		require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
		checkpoint := model.ImageRetryPolicyState{Pending: true, Fact: mediaretry.Fact{HasOutput: true, Stage: "billing"}, Decision: mediaretry.Decision{Matched: true, RuleID: "rule", StepID: "step", Action: mediaretry.ResumeBilling}}
		data, err := common.Marshal(checkpoint)
		require.NoError(t, err)
		require.NoError(t, db.Model(&task).Updates(map[string]any{"status": model.ImageTaskBillingFailed, "image_count": 1, "result_count": 1, "request_cipher": nil, "lease_token": "", "lease_expires_at": 0, "next_attempt_at": time.Now().Unix(), "retry_policy_state": string(data)}).Error)
		require.NoError(t, db.Create(&model.AsyncImageBill{TaskId: task.TaskId, UserId: task.UserId, TokenId: task.TokenId, ChannelId: task.ChannelId, Status: "applied", LogStatus: "done", Fingerprint: "already-applied", Quota: 80}).Error)
		require.NoError(t, db.Model(&model.Option{}).Where(map[string]any{"key": model.MediaRetryPolicyOptionKey}).Update("value", "{").Error)
		require.NoError(t, RunAsyncImageTask(t.Context(), task.TaskId))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		assert.Equal(t, model.ImageTaskSucceeded, task.Status)
		var user model.User
		require.NoError(t, db.First(&user, task.UserId).Error)
		assert.Equal(t, 1000, user.Quota, "confirmation does not charge an already applied bill again")
	})
	t.Run("stop honors disabled failed request retention", func(t *testing.T) {
		db, task, _, cfg, _ := asyncImageWorkerFixture(t)
		cfg.FailedRequestRetentionHours = 0
		checkpoint := model.ImageRetryPolicyState{Fact: mediaretry.Fact{Message: "invalid input"}, Decision: mediaretry.Decision{Matched: true, RuleID: "stop", Action: mediaretry.Stop}}
		require.NoError(t, commitImagePolicyDecision(t.Context(), task, &AsyncImageFailure{Code: 604, Message: "invalid input"}, cfg, checkpoint, map[string]any{}))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		assert.Equal(t, model.ImageTaskFailed, task.Status)
		assert.Empty(t, task.RequestCipher)
		assert.Zero(t, task.RequestRetainUntil)
	})
}

func TestAsyncImageDispatchRechecksAndBuiltinTakeover(t *testing.T) {
	for _, change := range []string{"disable channel", "revoke token", "new local rule", "new stop rule"} {
		t.Run(change, func(t *testing.T) {
			db, task, request, cfg, _ := asyncImageWorkerFixture(t)
			asyncImageWorkerQuotaCacheFixture(t, task)
			require.NoError(t, db.AutoMigrate(&model.ImageInputAlias{}, &model.ImageInputObject{}))
			t.Cleanup(func() {
				assert.NoError(t, db.Migrator().DropTable(&model.ImageInputAlias{}, &model.ImageInputObject{}))
			})
			request.Parts = []AsyncImageInputPart{{Type: "image_url", URL: asyncImageBytesFixture(t).DataURL()}}
			request.Kind = "image_to_image"
			data, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = EncryptImagePayload(data, "task:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
			failure := &AsyncImageFailure{Code: 606, Message: "temporary capacity", SubmissionRejected: true}
			require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			var checkpoint model.ImageRetryPolicyState
			require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
			require.True(t, checkpoint.BuiltinPending)
			policy, err := model.GetMediaRetryPolicy(t.Context())
			require.NoError(t, err)
			action := mediaretry.LocalSameChannel
			if change == "new stop rule" {
				action = mediaretry.Stop
			}
			policy.Rules = []mediaretry.Rule{{ID: "takeover", Name: "Immediate takeover", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{"capacity"}}, Steps: []mediaretry.Step{{ID: "step", Action: action, MaxAttempts: 1}}}}
			_, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
			require.NoError(t, err)
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "takeover-worker", cfg.WorkerLease)
			require.NoError(t, err)
			calls := 0
			ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
				calls++
				assert.True(t, outbound.LocalReferencesRequested, "new custom local action replaces the waiting built-in step")
				if change == "disable channel" {
					require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("status", common.ChannelStatusManuallyDisabled).Error)
				}
				if change == "revoke token" {
					require.NoError(t, db.Model(&model.Token{}).Where("id = ?", task.TokenId).Update("status", common.TokenStatusDisabled).Error)
				}
				err := before()
				if change == "new local rule" {
					require.NoError(t, err)
					return nil, model.AsyncImageBill{}, failure
				}
				require.ErrorIs(t, err, errImageRetryPolicyChanged)
				return nil, model.AsyncImageBill{}, err
			}
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
			if change == "new stop rule" {
				assert.Zero(t, calls)
				assert.Equal(t, model.ImageTaskFailed, task.Status)
				return
			}
			assert.Equal(t, 1, calls)
			assert.Equal(t, 1, task.RetryCount, "taking over a queued retry never reserves another total attempt")
			if change == "new local rule" {
				assert.Equal(t, 1, checkpoint.State.StepUses["takeover/step"])
				return
			}
			assert.Zero(t, task.DispatchedAt)
			assert.Empty(t, checkpoint.State.StepUses, "permission changes before sending consume no rule attempt")
			assert.Equal(t, model.ImageTaskQueued, task.Status)
		})
	}
	t.Run("preparation failures use steps without spending the generation budget", func(t *testing.T) {
		db, task, request, cfg, _ := asyncImageWorkerFixture(t)
		asyncImageWorkerQuotaCacheFixture(t, task)
		require.NoError(t, db.AutoMigrate(&model.ImageInputAlias{}, &model.ImageInputObject{}))
		t.Cleanup(func() {
			assert.NoError(t, db.Migrator().DropTable(&model.ImageInputAlias{}, &model.ImageInputObject{}))
		})
		cfg.TotalRetries = 1
		require.NoError(t, SaveImageRuntimeConfig(t.Context(), cfg))
		cfg.ReferenceConcurrency = 0 // Misses stop before any remote request.
		source := "https://reference.example/preparation.png"
		request.Kind, request.Parts = "image_to_image", []AsyncImageInputPart{{Type: "image_url", URL: source}}
		data, err := common.Marshal(request)
		require.NoError(t, err)
		task.RequestCipher, err = EncryptImagePayload(data, "task:"+task.TaskId)
		require.NoError(t, err)
		require.NoError(t, db.Model(&task).Update("request_cipher", task.RequestCipher).Error)
		require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 100, model.ImageFundingSelection{Source: "wallet"}))
		policy, err := model.GetMediaRetryPolicy(t.Context())
		require.NoError(t, err)
		policy.Rules = []mediaretry.Rule{{ID: "prepare", Name: "Prepare locally", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{"capacity"}}, Steps: []mediaretry.Step{{ID: "local", Action: mediaretry.LocalSameChannel, MaxAttempts: 2}, {ID: "send", Action: mediaretry.SameChannel, MaxAttempts: 1}}}}
		_, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
		require.NoError(t, err)
		failure := &AsyncImageFailure{Code: 606, Message: "temporary capacity", SubmissionRejected: true}
		require.NoError(t, failAsyncImageInvocation(t.Context(), task, failure, cfg))
		calls := 0
		ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, outbound AsyncImageRequest, channel *model.Channel, _ ImageRuntimeConfig, before func() error) (*AsyncImageOutput, model.AsyncImageBill, error) {
			calls++
			require.NoError(t, before())
			return nil, model.AsyncImageBill{}, failure
		}
		for count := range 2 {
			require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
			task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "prepare-worker", cfg.WorkerLease)
			require.NoError(t, err)
			require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			var checkpoint model.ImageRetryPolicyState
			require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
			assert.Equal(t, count+1, checkpoint.State.StepUses["prepare/local"])
			assert.Zero(t, checkpoint.State.TotalUsed)
			assert.Equal(t, 1, task.RetryCount, "only the next unsent generation is reserved")
			assert.Equal(t, model.ImageTaskQueued, task.Status)
		}
		assert.Zero(t, calls)
		image := asyncImageBytesFixture(t)
		identity := ImageIdentityHash(strconv.Itoa(task.TokenId), source)
		plain, err := common.Marshal(image)
		require.NoError(t, err)
		cipher, err := EncryptImagePayload(plain, "reference:"+identity)
		require.NoError(t, err)
		keys := []string{ImageRedisKey("reference-cache", "data"), ImageRedisKey("reference-cache", "expires"), ImageRedisKey("reference-cache", "sizes"), ImageRedisKey("reference-cache", "bytes")}
		require.NoError(t, imageReferenceCacheWrite.Run(t.Context(), common.RDB, keys, time.Now().Unix(), identity, time.Now().Unix()+60, len(cipher), cfg.ReferenceCacheBytes, cipher, 60).Err())
		require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
		task, err = model.ClaimAsyncImageTask(t.Context(), task.TaskId, "send-worker", cfg.WorkerLease)
		require.NoError(t, err)
		require.NoError(t, invokeAsyncImageTask(t.Context(), &task, cfg))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		var checkpoint model.ImageRetryPolicyState
		require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
		assert.Equal(t, 1, calls)
		assert.Equal(t, 1, task.RetryCount)
		assert.Equal(t, 1, checkpoint.State.StepUses["prepare/send"])
	})
	for _, unavailable := range []string{"upstream_task_unavailable", "frozen_channel_unavailable"} {
		t.Run(unavailable, func(t *testing.T) {
			db, task, _, cfg, _ := asyncImageWorkerFixture(t)
			if unavailable == "frozen_channel_unavailable" {
				task.UpstreamTaskId, task.SelectedChannelCipher = "receipt", nil
			}
			checkpoint := model.ImageRetryPolicyState{Fact: mediaretry.Fact{HasUpstreamTask: true, Terminal: true}, Decision: mediaretry.Decision{Matched: true, RuleID: "changed", StepID: "poll", Action: mediaretry.PollSameJob, RequestedAction: mediaretry.PollSameJob}}
			require.NoError(t, commitImagePolicyDecision(t.Context(), task, &AsyncImageFailure{Message: "changed waiting rule"}, cfg, checkpoint, map[string]any{}))
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
			assert.Equal(t, mediaretry.ManualReview, checkpoint.Decision.Action)
			assert.Equal(t, unavailable, checkpoint.Decision.BlockedReason)
			assert.Equal(t, mediaretry.PollSameJob, checkpoint.Decision.RequestedAction)
			assert.Zero(t, task.NextAttemptAt)
		})
	}
	t.Run("postprocessing honors revised delay and download stage", func(t *testing.T) {
		db, task, _, cfg, _ := asyncImageWorkerFixture(t)
		require.NoError(t, db.Model(&task).Updates(map[string]any{"image_count": 1, "upstream_succeeded_at": time.Now().Unix()}).Error)
		task.ImageCount, task.UpstreamSucceededAt = 1, time.Now().Unix()
		require.NoError(t, scheduleImagePostprocessRetry(t.Context(), task, cfg, errors.New("storage unavailable"), true))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		var checkpoint model.ImageRetryPolicyState
		require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
		assert.Equal(t, "download", checkpoint.Fact.Stage)
		require.True(t, checkpoint.BuiltinPending)
		policy, err := model.GetMediaRetryPolicy(t.Context())
		require.NoError(t, err)
		policy.Rules = []mediaretry.Rule{{ID: "storage", Name: "Wait before restoring", Enabled: true, Scope: mediaretry.Scope{Stages: []string{"download"}}, Match: mediaretry.Match{ContainsAny: []string{"storage"}}, Steps: []mediaretry.Step{{ID: "restore", Action: mediaretry.ResumeDownload, MaxAttempts: 1, DelaySeconds: 60}}}}
		_, err = model.SaveMediaRetryPolicy(t.Context(), policy, policy.Revision, task.UserId, nil)
		require.NoError(t, err)
		require.NoError(t, db.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
		require.NoError(t, RunAsyncImageTask(t.Context(), task.TaskId))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		assert.Equal(t, model.ImageTaskStorageFailed, task.Status, "a delayed output must never enter generation queue status")
		assert.Greater(t, task.NextAttemptAt, time.Now().Unix()+30)
		assert.Zero(t, task.RetryCount)
		require.NoError(t, common.UnmarshalJsonStr(task.RetryPolicyState, &checkpoint))
		assert.Empty(t, checkpoint.State.StepUses)
	})
}
