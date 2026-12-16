package relay

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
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

func TestExtractAsyncImageOutputCompatibility(t *testing.T) {
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	encoded := base64.StdEncoding.EncodeToString(bitmap.Bytes())
	var animation bytes.Buffer
	palette := color.Palette{color.Black, color.White}
	require.NoError(t, gif.EncodeAll(&animation, &gif.GIF{
		Image: []*image.Paletted{image.NewPaletted(image.Rect(0, 0, 2, 3), palette), image.NewPaletted(image.Rect(0, 0, 2, 3), palette)},
		Delay: []int{3, 5},
	}))
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="2" height="3"><path d="M0 0L2 3"/></svg>`)
	imageURI := "data:image/png;base64," + encoded
	inline := `{"inlineData":{"mimeType":"image/png","data":"` + encoded + `"}}`
	file := `{"fileData":{"mimeType":"image/png","fileUri":"` + imageURI + `"}}`
	native := `{"candidates":[{"finishReason":"STOP","content":{"parts":[` + file + `,{"text":"![image](https://127.0.0.1/ignored.png)"}]}}]}`
	openai := `{"data":[{"url":"` + imageURI + `"}]}`
	for _, tc := range []struct {
		name, platform, body, wantError string
		wantCount                       int
		maxBytes, maxPixels             int64
		wantData                        []byte
		wantMIME                        string
	}{
		{name: "native inline remains supported", body: `{"candidates":[{"content":{"parts":[` + inline + `]}}]}`, wantCount: 1},
		{name: "fileData plus Markdown counts once", body: native, wantCount: 1},
		{name: "fileData without MIME validates its bytes", body: `{"candidates":[{"content":{"parts":[{"fileData":{"fileUri":"` + imageURI + `"}}]}}]}`, wantCount: 1},
		{name: "OpenAI URL wrapper on Gemini", body: openai, wantCount: 1},
		{name: "OpenAI base64 wrapper on Gemini", body: `{"data":[{"b64_json":"` + encoded + `"}]}`, wantCount: 1},
		{name: "null error still allows a successful wrapper", body: `{"error":null,"data":[{"url":"` + imageURI + `"}]}`, wantCount: 1},
		{name: "existing OpenAI URL", platform: "openai", body: openai, wantCount: 1},
		{name: "existing OpenAI base64 takes precedence", platform: "openai", body: `{"data":[{"url":"https://127.0.0.1/ignored.png","b64_json":"` + encoded + `"}]}`, wantCount: 1},
		{name: "OpenAI base64 preserves animated GIF", platform: "openai", body: `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(animation.Bytes()) + `"}]}`, wantCount: 1, wantData: animation.Bytes(), wantMIME: "image/gif"},
		{name: "OpenAI base64 detects SVG instead of text", platform: "openai", body: `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(svg) + `"}]}`, wantCount: 1, wantData: svg, wantMIME: "image/svg+xml"},
		{name: "OpenAI base64 rejects HTML disguised as SVG", platform: "openai", body: `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString([]byte(`<html><script>alert(1)</script></html>`)) + `"}]}`, wantError: "SVG"},
		{name: "native takes precedence over duplicate wrapper", body: strings.TrimSuffix(native, "}") + `,"data":[{"url":"https://127.0.0.1/ignored.png"}]}`, wantCount: 1},
		{name: "inline takes precedence within one part", body: `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + encoded + `"},"fileData":{"mimeType":"image/png","fileUri":"https://127.0.0.1/ignored.png"}}]}}]}`, wantCount: 1},
		{name: "thought images are not final images", body: `{"candidates":[{"content":{"parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"` + encoded + `"}},{"thought":true,"fileData":{"mimeType":"image/png","fileUri":"https://127.0.0.1/ignored.png"}},` + file + `]}}]}`, wantCount: 1},
		{name: "legitimate repeated outputs are retained", body: `{"candidates":[{"content":{"parts":[` + file + `,` + file + `]}}]}`, wantCount: 2},
		{name: "maximum count remains supported", body: `{"data":[` + strings.TrimSuffix(strings.Repeat(`{"url":"`+imageURI+`"},`, dto.MaxImageN), ",") + `]}`, wantCount: dto.MaxImageN},
		{name: "too many native images fail before download", body: `{"candidates":[{"content":{"parts":[` + strings.TrimSuffix(strings.Repeat(`{"fileData":{"mimeType":"image/png","fileUri":"https://127.0.0.1/blocked.png"}},`, dto.MaxImageN+1), ",") + `]}}]}`, wantError: "upstream must return between 1 and 128 complete images"},
		{name: "too many wrapper images fail before download", body: `{"data":[` + strings.TrimSuffix(strings.Repeat(`{"url":"https://127.0.0.1/blocked.png"},`, dto.MaxImageN+1), ",") + `]}`, wantError: "upstream must return between 1 and 128 complete images"},
		{name: "private fileData URL stays blocked", body: `{"candidates":[{"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://127.0.0.1/blocked.png"}}]}}]}`, wantError: "image result address is not public"},
		{name: "private HTTP wrapper URL stays blocked", body: `{"data":[{"url":"http://127.0.0.1/blocked.png"}]}`, wantError: "image result address is not public"},
		{name: "HTTP fileData with embedded credentials stays blocked", body: `{"candidates":[{"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":"http://user:password@example.com/image.png"}}]}}]}`, wantError: "anonymous image result requires a public HTTP(S) URL without credentials"},
		{name: "empty file URI cannot fall back", body: `{"candidates":[{"content":{"parts":[{"fileData":{"mimeType":"image/png","fileUri":""}}]}}],"data":[{"url":"` + imageURI + `"}]}`, wantError: "upstream image file URI is empty"},
		{name: "text only never becomes an image", body: `{"candidates":[{"content":{"parts":[{"text":"![image](https://127.0.0.1/blocked.png)"}]}}]}`, wantError: "upstream must return between 1 and 128 complete images"},
		{name: "text candidate cannot authorize wrapper fallback", body: `{"candidates":[{"content":{"parts":[{"text":"No image"}]}}],"data":[{"url":"` + imageURI + `"}]}`, wantError: "upstream must return between 1 and 128 complete images"},
		{name: "thought candidate cannot authorize wrapper fallback", body: `{"candidates":[{"content":{"parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"` + encoded + `"}}]}}],"data":[{"url":"` + imageURI + `"}]}`, wantError: "upstream must return between 1 and 128 complete images"},
		{name: "blocked prompt cannot authorize wrapper fallback", body: `{"promptFeedback":{"blockReason":"SAFETY"},"data":[{"url":"` + imageURI + `"}]}`, wantError: "upstream must return between 1 and 128 complete images"},
		{name: "blocked prompt cannot authorize native fileData", body: strings.TrimSuffix(native, "}") + `,"promptFeedback":{"blockReason":"SAFETY"}}`, wantError: "upstream must return between 1 and 128 complete images"},
		{name: "explicit error cannot authorize wrapper fallback", body: `{"error":{"message":"generation failed"},"data":[{"url":"` + imageURI + `"}]}`, wantError: "upstream image response contains an error"},
		{name: "non image fileData is ignored", body: `{"candidates":[{"content":{"parts":[{"fileData":{"mimeType":"video/mp4","fileUri":"` + imageURI + `"}}]}}]}`, wantError: "upstream must return between 1 and 128 complete images"},
		{name: "empty wrapper item is rejected", body: `{"data":[{}]}`, wantError: "upstream image data item is empty"},
		{name: "one invalid image rejects the whole output", body: `{"data":[{"url":"` + imageURI + `"},{"b64_json":"bm90IGFuIGltYWdl"}]}`, wantError: "invalid image header"},
		{name: "fileData byte limit is enforced", body: native, maxBytes: 1, wantError: "invalid or oversized image data URI"},
		{name: "wrapper pixel limit is enforced", body: openai, maxPixels: 1, wantError: "image pixel limit exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			platform := tc.platform
			if platform == "" {
				platform = "gemini"
			}
			cfg := service.DefaultImageRuntimeConfig()
			if tc.maxBytes > 0 {
				cfg.DownloadMaxBytes = tc.maxBytes
			}
			if tc.maxPixels > 0 {
				cfg.DownloadMaxPixels = tc.maxPixels
			}
			images, err := ExtractAsyncImageOutputs(t.Context(), []byte(tc.body), platform, cfg)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Empty(t, images, "invalid batches must not expose a partial success")
				return
			}
			require.NoError(t, err)
			require.Len(t, images, tc.wantCount)
			wantData, wantMIME := tc.wantData, tc.wantMIME
			if wantData == nil {
				wantData, wantMIME = bitmap.Bytes(), "image/png"
			}
			for _, actual := range images {
				assert.Equal(t, wantData, actual.Data)
				assert.Equal(t, wantMIME, actual.ContentType)
				assert.Equal(t, 2, actual.Width)
				assert.Equal(t, 3, actual.Height)
			}
		})
	}
}

func TestHuahuoImagePluginRoutesAndReceipts(t *testing.T) {
	task := model.AsyncImageTask{TaskId: "huahuo-image-test"}
	key := task.HuahuoImageRequestKey()
	const imageURL = "https://images.example/result.png?signature=private"
	for _, tc := range []struct {
		name, body, result string
		status             int
		query              bool
	}{
		{name: "immediate output", status: 200, body: `{"task_id":"vendor-id","data":[{"url":"` + imageURL + `"}]}`, result: "success"},
		{name: "unreadable submit response", status: 502, body: `<html>bad gateway</html>`},
		{name: "explicit capacity rejection", status: 429, body: `{"error":{"code":"image_concurrency_limit"}}`, result: "failure"},
		{name: "conflicting capacity receipt", status: 429, body: `{"task_id":"accepted","error":{"code":"image_concurrency_limit"}}`},
		{name: "temporary missing receipt", status: 404, body: `{"error":{"code":"not_found"}}`, query: true},
		{name: "output pending", status: 409, body: `{"error":{"code":"output_pending"}}`, query: true},
		{name: "in progress", status: 200, body: `{"status":"in_progress"}`, query: true},
		{name: "completed output", status: 200, body: `{"status":"completed","data":[{"url":"` + imageURL + `"}]}`, query: true, result: "success"},
		{name: "result belongs to another request", status: 200, body: `{"status":"completed","request_id":"another-key","data":[{"url":"` + imageURL + `"}]}`, query: true},
		{name: "completed without output", status: 200, body: `{"status":"completed"}`, query: true},
		{name: "output host is private", status: 200, body: `{"status":"completed","data":[{"url":"https://127.0.0.1/private"}]}`, query: true},
		{name: "terminal generation failure", status: 200, body: `{"status":"failed","error":{"code":"generation_failed"}}`, query: true, result: "failure"},
		{name: "failure belongs to another request", status: 200, body: `{"status":"failed","request_id":"another-key"}`, query: true},
		{name: "conflicting failed receipt", status: 200, body: `{"status":"failed","data":[{"url":"` + imageURL + `"}]}`, query: true},
		{name: "failed receipt with charge evidence", status: 200, body: `{"status":"failed","credit_state":"reserved","credit_amount":2}`, query: true, result: "review"},
		{name: "unsubmitted", status: 200, body: `{"status":"not_submitted"}`, query: true, result: "failure"},
		{name: "delivery timeout receipt", status: 200, body: `{"status":"failed","delivery_status":"failed","request_id":"` + key + `"}`, query: true, result: "review"},
		{name: "delivery timeout with a separate trace ID", status: 408, body: `{"request_id":"trace-id","error":{"code":"delivery_timeout"}}`, result: "review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := task
			if tc.query {
				current.UpstreamTaskId = key
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer offline-fixture", r.Header.Get("Authorization"))
				if tc.query {
					assert.Equal(t, http.MethodGet, r.Method)
					assert.Equal(t, "/v1/images/requests/"+key, r.URL.Path)
					assert.Empty(t, r.Header.Get("Idempotency-Key"))
				} else {
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, "/v1/images/generations", r.URL.Path)
					assert.Equal(t, key, r.Header.Get("Idempotency-Key"))
					var payload map[string]any
					if assert.NoError(t, common.DecodeJson(r.Body, &payload)) {
						assert.Equal(t, map[string]any{
							"model": "future-upstream-id", "prompt": "one illustration", "n": float64(1),
							"size": "16:9", "resolution": "2K", "quality": "high", "response_format": "url",
							"images": []any{"https://images.example/input.png"},
						}, payload)
					}
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(upstream.Close)
			mapping := `{"public-alias":"future-upstream-id"}`
			channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Models: "public-alias", ModelMapping: &mapping, BaseURL: &upstream.URL}
			channel.SetSetting(dto.ChannelSettings{TaskPluginKey: constant.HuahuoImagePluginKey})
			request := service.AsyncImageRequest{
				Dialect: "async", Model: "public-alias", Prompt: "one illustration", Count: 1, Kind: "image_to_image",
				AspectRatio: "16:9", Resolution: "2K", Native: map[string]common.RawMessage{"quality": []byte(`"high"`)},
				Parts: []service.AsyncImageInputPart{{Type: "image_url", URL: "https://images.example/input.png"}},
			}
			assert.True(t, service.ImageChannelSupportsPlatform(channel, request.Model, "mixed"))
			assert.True(t, service.MixedImageChannelRequestSupported(channel, request))
			assert.False(t, service.SynchronousImageChannelSupported(channel, request.Model, "/v1/images/generations"))
			unsupported := request
			unsupported.Count = 2
			assert.False(t, service.MixedImageChannelRequestSupported(channel, unsupported))
			conflicting := request
			conflicting.Size = "1000x1437"
			assert.False(t, service.MixedImageChannelRequestSupported(channel, conflicting))
			matching := request
			matching.Size = "1600x900"
			assert.True(t, service.MixedImageChannelRequestSupported(channel, matching))
			info := &relaycommon.RelayInfo{OriginModelName: request.Model, ChannelMeta: &relaycommon.ChannelMeta{ApiKey: "offline-fixture", ChannelBaseUrl: upstream.URL, UpstreamModelName: "future-upstream-id"}}
			dispatches := 0
			result, err := executeHuahuoImageRequest(t.Context(), current, request, channel, info, []string{"https://images.example/input.png"}, func() error { dispatches++; return nil })
			if tc.query {
				assert.Zero(t, dispatches)
			} else {
				assert.Equal(t, 1, dispatches)
			}
			switch tc.result {
			case "success":
				require.NoError(t, err)
				assert.Equal(t, imageURL, result)
			case "failure", "review":
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, tc.result == "failure", failure.UpstreamTerminal)
				assert.Equal(t, tc.result == "review", failure.ExecutionUnknown)
				assert.Empty(t, result)
			default:
				var pending *service.AsyncImagePending
				require.ErrorAs(t, err, &pending)
				assert.Equal(t, key, pending.TaskId)
				assert.Empty(t, result)
			}
		})
	}
}

func TestHuahuoImageCompletionRefreshAfterWorkerRestart(t *testing.T) {
	ctx := t.Context()
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "huahuo-success.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_job_test") || strings.Contains(dsn, "/new_api_image_job_test"))
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := db.DB()
	require.NoError(t, err)
	previousDB, previousLogs, previousRedis := model.DB, model.LOG_DB, common.RDB
	previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousCount, previousRedisEnabled, previousBatch := constant.CountToken, common.RedisEnabled, common.BatchUpdateEnabled
	previousExecute := service.ExecuteAsyncImageFunc
	redisServer := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	model.DB, model.LOG_DB, common.RDB = db, db, redisClient
	dialect := common.DatabaseType(db.Dialector.Name())
	common.SetDatabaseTypes(dialect, dialect)
	constant.CountToken, common.RedisEnabled, common.BatchUpdateEnabled = false, true, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RDB = previousDB, previousLogs, previousRedis
		common.SetDatabaseTypes(previousMainType, previousLogType)
		constant.CountToken, common.RedisEnabled, common.BatchUpdateEnabled = previousCount, previousRedisEnabled, previousBatch
		service.ExecuteAsyncImageFunc = previousExecute
		assert.NoError(t, redisClient.Close())
		assert.NoError(t, connection.Close())
	})
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "huahuo-fixture:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "huahuo-fixture")
	t.Setenv("LOG_SQL_DSN", "")
	master := common.IsMasterNode
	common.IsMasterNode = false
	err = model.InitLogDB()
	common.IsMasterNode = master
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.Channel{}, &model.Option{}, &model.Log{}))
	require.NoError(t, model.MigrateImageModels(db))
	require.NoError(t, model.MigrateImageLogs(db))
	require.NoError(t, model.InitializeMediaRetryPolicy(db))
	cfg := service.DefaultImageRuntimeConfig()
	cfg.AsyncEnabled, cfg.AutoArchive = true, false
	require.NoError(t, service.SaveImageRuntimeConfig(ctx, cfg))
	root := t.TempDir()
	_, err = service.SaveImageStorageProfile(ctx, model.ImageStorageProfile{Class: "temporary", Backend: "local", Provider: "local", Root: root, Active: true}, nil)
	require.NoError(t, err)
	user := model.User{Username: "hh-image-" + common.GetUUID()[:8], AffCode: common.GetUUID()[:8], Group: "default", Status: common.UserStatusEnabled, Quota: 10000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: common.GetUUID(), Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 10000}
	require.NoError(t, db.Create(&token).Error)
	now := time.Now().Unix()
	task := model.AsyncImageTask{TaskId: "huahuo-success-" + common.GetUUID(), UserId: user.Id, TokenId: token.Id, Group: "default", Provider: constant.HuahuoImagePluginKey, ExecutionProtocol: "openai_images", Model: "test-alias", Platform: "openai", Dialect: "async", Status: model.ImageTaskInvoking, Version: 1, CreatedAt: now, StartedAt: now, LeaseToken: "original-worker", LeaseExpiresAt: now + 120, ExpiresAt: now + 3600}
	key := task.HuahuoImageRequestKey()
	const staleURL = "https://images.example/generated.png?signature=stale"
	const freshURL = "https://images.example/generated.png?signature=fresh"
	requests := make(chan string, 3)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		assert.Equal(t, "Bearer offline-huahuo-channel", r.Header.Get("Authorization"))
		switch r.Method {
		case http.MethodPost:
			assert.Equal(t, key, r.Header.Get("Idempotency-Key"))
			_, _ = fmt.Fprintf(w, `{"task_id":"vendor-image","request_id":%q,"data":[{"url":%q}]}`, key, staleURL)
		case http.MethodGet:
			assert.Empty(t, r.Header.Get("Idempotency-Key"))
			_, _ = fmt.Fprintf(w, `{"status":"completed","task_id":"vendor-image","request_id":%q,"data":[{"url":%q}]}`, key, freshURL)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	t.Cleanup(upstream.Close)
	mapping := `{"test-alias":"vendor-future-model"}`
	channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Key: "offline-huahuo-channel", BaseURL: &upstream.URL, Models: task.Model, ModelMapping: &mapping, Group: task.Group}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: constant.HuahuoImagePluginKey})
	require.NoError(t, db.Create(&channel).Error)
	task.ChannelId = channel.Id
	request := service.AsyncImageRequest{Model: task.Model, Platform: "openai", Dialect: "async", Count: 1, Kind: "text_to_image", Prompt: "test image", SourcePath: "/v1/images/generations_async", Billing: &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.0002, QuotaToPreConsume: 100, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}}
	encoded, err := common.Marshal(request)
	require.NoError(t, err)
	task.RequestCipher, err = service.EncryptImagePayload(encoded, "task:"+task.TaskId)
	require.NoError(t, err)
	encoded, err = common.Marshal(channel)
	require.NoError(t, err)
	task.SelectedChannelCipher, err = service.EncryptImagePayload(encoded, "image-channel:"+task.TaskId)
	require.NoError(t, err)
	require.NoError(t, db.Create(&task).Error)
	_, _, err = executeAsyncImage(ctx, task, request, &channel, cfg, func() error {
		return model.MarkAsyncImageDispatched(ctx, task, channel.Id)
	}, func(_ context.Context, signedURL string, _ service.ImageRuntimeConfig) (service.ImageBytes, error) {
		assert.Equal(t, staleURL, signedURL)
		return service.ImageBytes{}, service.ErrUpstreamAsyncImageTransport
	})
	var failure *service.AsyncImageFailure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "result_download_failed", failure.InternalCode)
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
	require.Positive(t, task.UpstreamSucceededAt)
	assert.Equal(t, key, task.UpstreamTaskId)
	assert.NotContains(t, string(task.RequestCipher), staleURL)
	require.NoError(t, db.Model(&task).Update("lease_expires_at", now-1).Error)
	require.NoError(t, model.RecoverAsyncImageTasks(ctx, 10, cfg.ExecutionTimeout, cfg.FailedRequestRetentionHours))
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	validImage, err := service.ValidateImageBytes(bitmap.Bytes(), "image/png", 1<<20, 100)
	require.NoError(t, err)
	var downloadURLs []string
	service.ExecuteAsyncImageFunc = func(ctx context.Context, task model.AsyncImageTask, request service.AsyncImageRequest, channel *model.Channel, cfg service.ImageRuntimeConfig, beforeInvoke func() error) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
		require.NotNil(t, request.Completion)
		assert.Equal(t, []string{staleURL}, request.Completion.URLs)
		assert.Equal(t, "vendor-future-model", request.Completion.UpstreamModel)
		return executeAsyncImage(ctx, task, request, channel, cfg, beforeInvoke, func(_ context.Context, signedURL string, _ service.ImageRuntimeConfig) (service.ImageBytes, error) {
			downloadURLs = append(downloadURLs, signedURL)
			if signedURL == staleURL {
				return service.ImageBytes{}, service.ErrHuahuoImageResultURLExpired
			}
			assert.Equal(t, freshURL, signedURL)
			return validImage, nil
		})
	}
	require.NoError(t, service.RunAsyncImageTask(ctx, task.TaskId))
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
	require.Equal(t, model.ImageTaskSucceeded, task.Status, "%s %s", task.ErrorCode, task.ErrorMessage)
	assert.Equal(t, []string{staleURL, freshURL}, downloadURLs)
	require.Len(t, requests, 2)
	assert.Equal(t, "POST /v1/images/generations", <-requests)
	assert.Equal(t, "GET /v1/images/requests/"+key, <-requests)
	assert.Equal(t, 1, task.ResultCount)
	assert.Equal(t, 100, task.Quota)
	var bill model.AsyncImageBill
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&bill).Error)
	assert.Equal(t, "applied", bill.Status)
	assert.Equal(t, 100, bill.ReservedQuota)
	assert.Equal(t, 100, bill.Quota)
	var result model.AsyncImageResult
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&result).Error)
	var object model.ImageStorageObject
	require.NoError(t, db.Where("object_id = ?", result.ObjectId).Take(&object).Error)
	storage, err := service.GetImageObjectStorage(ctx, object)
	require.NoError(t, err)
	stored, err := storage.Read(ctx, object.ObjectKey, 1<<20)
	require.NoError(t, err)
	assert.Equal(t, validImage.Data, stored)
	assert.Empty(t, task.RequestCipher)
	assert.NotContains(t, bill.LogPayload, "signature=")
}

func TestTabtabImageModelContracts(t *testing.T) {
	for _, tc := range []struct {
		model, fields, wantArgs string
	}{
		{"gemini-nano-banana-2.1", `,"resolution":"4K","aspect_ratio":"8:1"`, `{"prompt":"draw","size":"4K","ratio":"8:1"}`},
		{"gemini-3.1-flash-image", `,"size":"2K","ratio":"1:8"`, `{"prompt":"draw","size":"2K","ratio":"1:8"}`},
		{"gemini-3-pro-image", ``, `{"prompt":"draw","size":"2K","ratio":"1:1"}`},
		{"gemini-3.1-flash-lite-image", ``, `{"prompt":"draw","ratio":"1:1"}`},
		{"gpt-image-2", `,"width":1536,"height":1024,"background":"transparent","quality":"high","output_format":"webp"`, `{"prompt":"draw","size":"1536x1024","background":"transparent","quality":"high","output_format":"webp"}`},
		{"gpt-image-2.5-flare", `,"size":"1024x1536","quality":"max"`, `{"prompt":"draw","size":"1024x1536","quality":"max"}`},
		{"gpt-image-2.5-sunburst", `,"size":"auto","quality":"xhigh"`, `{"prompt":"draw","size":"auto","quality":"xhigh"}`},
		{"gpt-image-2-r", `,"quality":"high"`, `{"prompt":"draw","size":"1K","ratio":"1:1","quality":"high"}`},
		{"gpt-image-2.5-r", `,"size":"4K","ratio":"9:16"`, `{"prompt":"draw","size":"4K","ratio":"9:16"}`},
		{"seedream-5-pro", `,"size":"2K","ratio":"9:21"`, `{"prompt":"draw","size":"2K","ratio":"9:21"}`},
		{"seedream-5.5", `,"background":"transparent","ratio":"16:9"`, `{"prompt":"draw","size":"1K","ratio":"16:9","background":"transparent"}`},
		{"mj", ``, `{"prompt":"draw"}`},
	} {
		t.Run(tc.model, func(t *testing.T) {
			body, err := service.TabtabImageSubmission([]byte(`{"model":"`+tc.model+`","prompt":"draw","n":1`+tc.fields+`}`), tc.model, 1, nil)
			require.NoError(t, err)
			var envelope map[string]common.RawMessage
			require.NoError(t, common.Unmarshal(body, &envelope))
			assert.JSONEq(t, tc.wantArgs, string(envelope["args"]))
			assert.JSONEq(t, `"`+tc.model+`"`, string(envelope["model"]))
			mapping, err := common.Marshal(map[string]string{"public-image": tc.model})
			require.NoError(t, err)
			channel := model.Channel{Type: constant.ChannelTypeTabTab, ModelMapping: common.GetPointer(string(mapping))}
			capability := imageChannelCapability(channel, "public-image")
			assert.True(t, capability.Generate)
			assert.Equal(t, "tabtab", capability.Provider)
			assert.False(t, capability.TokenUsage)
			catalog, supported := service.TabtabWorkbenchImageCapability(tc.model, service.ImageModelCapability{MaxOutputImages: dto.MaxImageN, Resolutions: []string{"1K", "2K", "4K"}}, nil)
			require.True(t, supported)
			assert.Equal(t, 1, catalog.MaxOutputImages)
			switch tc.model {
			case "mj", "gemini-3.1-flash-lite-image":
				assert.Equal(t, []string{"AUTO"}, catalog.Resolutions)
			case "seedream-5-pro", "seedream-5.5", "gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst":
				assert.Equal(t, []string{"1K", "2K"}, catalog.Resolutions)
			default:
				assert.Equal(t, []string{"1K", "2K", "4K"}, catalog.Resolutions)
			}
		})
	}
	for _, tc := range []struct{ name, model, fields string }{
		{"unsupported model", "unknown", ``},
		{"count override", "gpt-image-2", `,"n":2`},
		{"nested args bypass", "gpt-image-2", `,"args":{"n":128}`},
		{"provider multiplier", "gpt-image-2", `,"parameters":{"n":128}`},
		{"dimension overflow", "gpt-image-2", `,"width":9223372036854775807,"height":9223372036854775807`},
		{"invalid dimension area", "gpt-image-2", `,"width":16,"height":16`},
		{"single dimension", "gpt-image-2", `,"width":1024`},
		{"ratio conflict", "gemini-3-pro-image", `,"ratio":"1:1","aspect_ratio":"16:9"`},
		{"unavailable extreme ratio", "gemini-3-pro-image", `,"ratio":"8:1"`},
		{"fixed lite size", "gemini-3.1-flash-lite-image", `,"resolution":"2K"`},
		{"seedream 4K", "seedream-5-pro", `,"size":"4K"`},
		{"seedream 5.5 4K", "seedream-5.5", `,"size":"4K"`},
		{"seedream transparent ratio", "seedream-5.5", `,"background":"transparent","ratio":"21:9"`},
		{"seedream 5.5 unsupported format", "seedream-5.5", `,"output_format":"webp"`},
		{"seedream 5 pro unsupported background", "seedream-5-pro", `,"background":"transparent"`},
		{"unsupported mask", "gpt-image-2-r", `,"mask":"https://cdn.example/mask.png"`},
		{"unsupported mj size", "mj", `,"size":"1K"`},
		{"private reference", "gpt-image-2", `,"images":["https://127.0.0.1/image.png"]`},
		{"invalid inline reference", "gpt-image-2", `,"images":["data:image/png;base64,!"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.TabtabImageSubmission([]byte(`{"model":"`+tc.model+`","prompt":"draw","n":1`+tc.fields+`}`), tc.model, 1, nil)
			require.Error(t, err)
		})
	}
	for _, fields := range []string{`"n":2`, `"args":{"n":128}`, `"mask":{"image_url":"https://cdn.example/mask.png"}`} {
		channel := model.Channel{Type: constant.ChannelTypeTabTab, ParamOverride: common.GetPointer(`{` + fields + `}`)}
		request := service.AsyncImageRequest{Platform: "openai", Model: "gemini-3-pro-image", Prompt: "draw", Count: 1}
		require.Error(t, validateMixedImageChannelRequest(channel, request), "invalid overrides must be excluded before mixed selection")
	}
	channel := model.Channel{Type: constant.ChannelTypeTabTab}
	request := service.AsyncImageRequest{Platform: "openai", Model: "gpt-image-2", Prompt: "draw", Count: 1, Billing: &service.MediaBillingSnapshot{Price: types.PriceData{QuotaToPreConsume: 1000}}}
	require.ErrorContains(t, validateMixedImageChannelRequest(channel, request), "token usage")
	for _, tc := range []struct{ model, fields, wantArgs string }{
		{"gemini-nano-banana-2.1", `,"resolution":"2K","aspect_ratio":"8:1"`, `{"prompt":"draw","size":"2K","ratio":"8:1"}`},
		{"gpt-image-2", `,"resolution":"1K","aspect_ratio":"16:9"`, `{"prompt":"draw","size":"1536x1024"}`},
		{"gpt-image-2", `,"size":"1024x1024","resolution":"1K","aspect_ratio":"1:1"`, `{"prompt":"draw","size":"1024x1024"}`},
		{"gemini-3.1-flash-lite-image", `,"size":"auto"`, `{"prompt":"draw","ratio":"1:1"}`},
		{"mj", `,"size":"auto"`, `{"prompt":"draw"}`},
	} {
		t.Run("public parser "+tc.model+tc.fields, func(t *testing.T) {
			request, err := service.ParseAsyncImageRequest([]byte(`{"provider":"tabtab","model":"`+tc.model+`","prompt":"draw","n":1`+tc.fields+`}`), "application/json", "/v1/images/generations_async", service.DefaultImageRuntimeConfig())
			require.NoError(t, err)
			require.NoError(t, validateMixedImageChannelRequest(channel, request))
			encoded, err := common.Marshal(request.Native)
			require.NoError(t, err)
			body, err := service.TabtabImageSubmission(encoded, request.Model, request.Count, nil)
			require.NoError(t, err)
			var envelope map[string]common.RawMessage
			require.NoError(t, common.Unmarshal(body, &envelope))
			assert.JSONEq(t, tc.wantArgs, string(envelope["args"]))
		})
	}
	for _, body := range []string{
		`{"code":"POINTS_NOT_ENOUGH","data":{"status":"processing"}}`,
		`{"code":"POINTS_NOT_ENOUGH","job_id":"accepted"}`,
		`{"code":"POINTS_NOT_ENOUGH","data":{"nested":{"url":"https://cdn.example/output.png"}}}`,
		`{"code":"UPSTREAM_TIMEOUT","message":"timeout"}`,
		`{"code":"POINTS_NOT_ENOUGH","data":{"id":"accepted"},"data":null}`,
	} {
		_, err := service.NormalizeTabtabImageTask([]byte(body), "https://api.example", "")
		require.Error(t, err)
		var rejected *service.AsyncImageFailure
		assert.False(t, errors.As(err, &rejected), "contradictory or uncertain rejection must retain execution_unknown")
	}
	for _, body := range []string{
		`{"code":"OK","data":{"id":"accepted","status":"failed","results":[{"url":"https://cdn.example/output.png"}]}}`,
		`{"code":"OK","data":{"id":"accepted","status":"failed","output":{"url":"https://cdn.example/output.png"}}}`,
	} {
		_, err := service.NormalizeTabtabImageTask([]byte(body), "https://api.example", "accepted")
		require.Error(t, err, "a failure with output evidence must continue querying the accepted job")
	}
	const failedMetadata = `{"code":"OK","message":"success","data":{"id":"accepted","usage_record_id":"accepted","request_id":"MTASK_metadata","model":"seedream-5-pro","model_code":"seedream-5-pro","status":"failed","charged_points":0,"results":[],"error_code":"UPSTREAM_UNAVAILABLE","error_message":"generate failed","generation_time_ms":33029,"provider_request_id":"3c7705ed-76ba-4b7c-a1d2-471d624810ed","created_at":"2026-10-29T05:22:01.76606Z","updated_at":"2026-10-29T05:22:34.82783Z"},"request_id":"REQ_metadata"}`
	for _, tc := range []struct {
		name, body, requestID string
		invalid               bool
	}{
		{name: "failed task metadata", body: failedMetadata, requestID: "3c7705ed-76ba-4b7c-a1d2-471d624810ed"},
		{name: "failed task falls back to data request ID", body: strings.Replace(failedMetadata, `"provider_request_id":"3c7705ed-76ba-4b7c-a1d2-471d624810ed",`, "", 1), requestID: "MTASK_metadata"},
		{name: "failed task falls back to envelope request ID", body: strings.NewReplacer(`"provider_request_id":"3c7705ed-76ba-4b7c-a1d2-471d624810ed",`, "", `"request_id":"MTASK_metadata",`, "").Replace(failedMetadata), requestID: "REQ_metadata"},
		{name: "failed task metadata cannot change accepted ID", body: strings.Replace(failedMetadata, `"usage_record_id":"accepted"`, `"usage_record_id":"another-task"`, 1), invalid: true},
		{name: "failed task metadata cannot contradict model", body: strings.Replace(failedMetadata, `"model_code":"seedream-5-pro"`, `"model_code":"another-model"`, 1), invalid: true},
		{name: "failed task rejects invalid timestamp", body: strings.Replace(failedMetadata, "2026-10-29T05:22:01.76606Z", "not-a-timestamp", 1), invalid: true},
		{name: "failed task rejects nonstring metadata", body: strings.Replace(failedMetadata, `"created_at":"2026-10-29T05:22:01.76606Z"`, `"created_at":123`, 1), invalid: true},
		{name: "failed task rejects oversized request ID", body: strings.Replace(failedMetadata, "3c7705ed-76ba-4b7c-a1d2-471d624810ed", strings.Repeat("r", 192), 1), invalid: true},
		{name: "failed task rejects request ID whitespace boundary", body: strings.Replace(failedMetadata, "3c7705ed-76ba-4b7c-a1d2-471d624810ed", " provider-request", 1), invalid: true},
		{name: "failed task rejects request ID control character", body: strings.Replace(failedMetadata, "3c7705ed-76ba-4b7c-a1d2-471d624810ed", `provider\nrequest`, 1), invalid: true},
		{name: "failed task metadata cannot hide output", body: strings.Replace(failedMetadata, `"charged_points":0`, `"charged_points":0,"output":{"url":"https://cdn.example/image.png"}`, 1), invalid: true},
		{name: "failed task rejects duplicate metadata", body: strings.Replace(failedMetadata, `"usage_record_id":"accepted"`, `"usage_record_id":"another-task","usage_record_id":"accepted"`, 1), invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := service.NormalizeTabtabImageTask([]byte(tc.body), "https://api.example", "accepted")
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			var projected struct {
				TaskID    string   `json:"task_id"`
				Status    string   `json:"status"`
				Reason    string   `json:"reason"`
				ErrorCode string   `json:"error_code"`
				RequestID string   `json:"request_id"`
				URLs      []string `json:"urls"`
			}
			require.NoError(t, common.Unmarshal(body, &projected))
			assert.Equal(t, "accepted", projected.TaskID)
			assert.Equal(t, "failed", projected.Status)
			assert.Equal(t, "generate failed", projected.Reason)
			assert.Equal(t, "UPSTREAM_UNAVAILABLE", projected.ErrorCode)
			assert.Equal(t, tc.requestID, projected.RequestID)
			assert.Empty(t, projected.URLs)
		})
	}
	assert.NotContains(t, service.SanitizeAsyncImageDiagnostic("provider failed with sk_test-secret-value", 200), "sk_test-secret-value")
	policy := service.ImageModelCapability{Resolutions: []string{"1K", "4K"}, Qualities: []string{"high", "xhigh"}, Formats: []string{"png", "gif"}, Backgrounds: []string{"opaque", "unsupported"}, MaxOutputImages: 5}
	projected, supported := service.TabtabWorkbenchImageCapability("gpt-image-2", policy, nil)
	require.True(t, supported)
	assert.Equal(t, []string{"1K"}, projected.Resolutions)
	assert.Equal(t, []string{"high"}, projected.Qualities)
	assert.Equal(t, []string{"png"}, projected.Formats)
	assert.Equal(t, []string{"opaque"}, projected.Backgrounds)
	assert.Equal(t, []string{"1K", "4K"}, policy.Resolutions, "capability projection must not mutate the administrator policy")
	_, supported = service.TabtabWorkbenchImageCapability("gpt-image-2", service.ImageModelCapability{Resolutions: []string{"4K"}}, nil)
	assert.False(t, supported, "an impossible policy resolution must not be advertised as executable")

	for _, tc := range []struct {
		channelType int
		profiles    string
		wantError   string
	}{
		{constant.ChannelTypeTabTab, `{"future-seedream":"seedream-5.5"}`, ""},
		{constant.ChannelTypeTabTab, `{"seedream-5.5":"mj"}`, "cannot override built-in"},
		{constant.ChannelTypeTabTab, `{"future-seedream":"unrecognized"}`, "invalid TabTab image profile"},
		{constant.ChannelTypeTabTab, `{"future-*":"seedream-5.5"}`, "invalid TabTab image model name"},
		{constant.ChannelTypeNewAPI, `{"future-seedream":"seedream-5.5"}`, "requires a TabTab channel"},
	} {
		channel := model.Channel{Type: tc.channelType, OtherSettings: `{"tabtab_image_model_profiles":` + tc.profiles + `}`}
		err := channel.ValidateSettings()
		if tc.wantError == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, tc.wantError)
		}
	}
}

func TestTabtabHTTPFailureAcceptanceBarrier(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		rejected   bool
	}{
		{"documented validation refusal", `{"code":"VALIDATION_FAILED","message":"size is invalid","request_id":"REQ_refusal"}`, 400, true},
		{"documented exhausted points", `{"code":"POINTS_NOT_ENOUGH","message":"Not enough points","data":null}`, 402, true},
		{"documented model capacity", `{"code":"MODEL_UNAVAILABLE","message":"No executor"}`, 503, true},
		{"4xx accepted receipt", `{"code":"VALIDATION_FAILED","data":{"id":"USG_accepted","status":"processing"}}`, 400, false},
		{"4xx top-level output", `{"code":"VALIDATION_FAILED","url":"https://cdn.example/output.png"}`, 400, false},
		{"duplicate hidden receipt", `{"code":"VALIDATION_FAILED","data":{"id":"USG_accepted"},"data":null}`, 400, false},
		{"truncated JSON", `{"code":"VALIDATION_FAILED"`, 400, false},
		{"wrong code status pair", `{"code":"VALIDATION_FAILED"}`, 503, false},
		{"ambiguous upstream timeout", `{"code":"UPSTREAM_TIMEOUT","message":"sk_test-provider-secret timed out"}`, 504, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{StatusCode: tc.status, Header: http.Header{"X-Request-Id": []string{"REQ_header"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			failure := service.ClassifyTabtabImageHTTPFailure(t.Context(), response, "")
			assert.Equal(t, tc.rejected, failure.SubmissionRejected)
			assert.Equal(t, !tc.rejected, failure.ExecutionUnknown)
			assert.Equal(t, tc.status, failure.HTTPStatus)
			assert.NotContains(t, failure.Message, "sk_test-provider-secret")
			if !tc.rejected {
				assert.Equal(t, 608, failure.Code)
				assert.False(t, failure.RetryableHTTPResponse)
			}
		})
	}
}

func TestTabtabAsyncImageLifecycle(t *testing.T) {
	previousDB, previousType, previousCount, previousRedis := model.DB, common.MainDatabaseType(), constant.CountToken, common.RedisEnabled
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "tabtab-image.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_job_test") || strings.Contains(dsn, "/new_api_image_job_test"))
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	entities := []any{&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.ImageInputAlias{}, &model.Channel{}, &model.Ability{}, &model.ImageGroupPolicy{}}
	model.DB, constant.CountToken, common.RedisEnabled = db, false, false
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	t.Cleanup(func() {
		model.DB, constant.CountToken, common.RedisEnabled = previousDB, previousCount, previousRedis
		common.SetMainDatabaseType(previousType)
		assert.NoError(t, db.Migrator().DropTable(entities...))
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "tabtab:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "tabtab")
	require.NoError(t, db.AutoMigrate(entities...))
	versionQuery := "SELECT sqlite_version()"
	if db.Dialector.Name() != "sqlite" {
		versionQuery = "SELECT VERSION()"
	}
	var databaseVersion string
	require.NoError(t, db.Raw(versionQuery).Scan(&databaseVersion).Error)
	t.Logf("%s %s", db.Dialector.Name(), databaseVersion)
	user := model.User{Username: "tabtab-user", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "tabtab-test-token", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)
	service.InitHttpClient()
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	reference := "data:image/png;base64," + base64.StdEncoding.EncodeToString(bitmap.Bytes())
	for _, tc := range []struct {
		name                    string
		mask, failure, rejected bool
		seedreamProfile         bool
		override                string
		httpReceiptConflict     bool
		failureBody             string
		wantRequestID           string
	}{
		{name: "relative result"}, {name: "image edit and mask", mask: true}, {name: "configured image model", seedreamProfile: true}, {name: "terminal failure", failure: true}, {name: "explicit rejection", rejected: true}, {name: "override bypass", override: `{"args":{"n":128}}`}, {name: "HTTP refusal with receipt", httpReceiptConflict: true},
		{name: "terminal failure with provider metadata", failure: true, failureBody: `{"code":"OK","message":"success","data":{"id":"USG_test","usage_record_id":"USG_test","request_id":"MTASK_accepted","model":"gpt-image-2","model_code":"gpt-image-2","status":"failed","charged_points":0,"results":[],"error_code":"UPSTREAM_UNAVAILABLE","error_message":"generate failed","generation_time_ms":33029,"provider_request_id":"3c7705ed-76ba-4b7c-a1d2-471d624810ed","created_at":"2026-10-29T05:22:01.76606Z","updated_at":"2026-10-29T05:22:34.82783Z"},"request_id":"REQ_poll"}`, wantRequestID: "3c7705ed-76ba-4b7c-a1d2-471d624810ed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creates, polls, downloads := 0, 0, 0
			upstreamModel := "gpt-image-2"
			if tc.seedreamProfile {
				upstreamModel = "future-seedream"
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer tabtab-upstream-test", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/task/create":
					creates++
					assert.Equal(t, http.MethodPost, r.Method)
					var received struct {
						Model string         `json:"model"`
						Args  map[string]any `json:"args"`
					}
					require.NoError(t, common.DecodeJson(r.Body, &received))
					assert.Equal(t, upstreamModel, received.Model)
					assert.Equal(t, "draw", received.Args["prompt"])
					assert.NotContains(t, received.Args, "n")
					if tc.mask {
						assert.Equal(t, []any{reference}, received.Args["images"])
						assert.Equal(t, reference, received.Args["mask"])
					}
					if tc.seedreamProfile {
						assert.Equal(t, "2K", received.Args["size"])
						assert.Equal(t, "16:9", received.Args["ratio"])
						assert.Equal(t, "transparent", received.Args["background"])
						assert.Equal(t, []any{reference}, received.Args["images"])
					}
					if tc.rejected {
						_, _ = w.Write([]byte(`{"code":"POINTS_NOT_ENOUGH","message":"Not enough points"}`))
						return
					}
					if tc.httpReceiptConflict {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"code":"VALIDATION_FAILED","data":{"id":"USG_accepted","status":"processing"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"code":"OK","data":{"id":"USG_test","status":"processing"}}`))
				case "/api/task/status":
					polls++
					assert.Equal(t, http.MethodGet, r.Method)
					assert.Equal(t, "USG_test", r.URL.Query().Get("id"))
					if tc.failure {
						if tc.failureBody != "" {
							_, _ = w.Write([]byte(tc.failureBody))
							return
						}
						_, _ = w.Write([]byte(`{"code":"OK","data":{"id":"USG_test","status":"failed","error_code":"UPSTREAM_UNAVAILABLE","error_message":"Generation failed"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"code":"OK","data":{"id":"USG_test","status":"succeeded","results":[{"url":"/files/result.png","mime_type":"image/png"}],"charged_points":20000}}`))
				case "/files/result.png":
					downloads++
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(bitmap.Bytes())
				default:
					t.Errorf("unexpected upstream URL: %s", r.URL)
					w.WriteHeader(404)
				}
			}))
			defer upstream.Close()
			mapping := `{"image-alias":"image-intermediate","image-intermediate":"` + upstreamModel + `"}`
			channel := &model.Channel{Id: 64, Type: constant.ChannelTypeTabTab, Key: "tabtab-upstream-test", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, Models: "image-alias", Group: "default", ModelMapping: &mapping}
			if tc.override != "" {
				channel.ParamOverride = &tc.override
			}
			request := service.AsyncImageRequest{Platform: "openai", Provider: "tabtab", Dialect: "async", Model: "image-alias", Prompt: "draw", Count: 1, Kind: "text_to_image", SourcePath: "/v1/images/generations_async", Native: map[string]common.RawMessage{"model": common.RawMessage(`"image-alias"`), "prompt": common.RawMessage(`"draw"`), "n": common.RawMessage(`1`)}, Billing: &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.01, QuotaToPreConsume: 5000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}}
			if tc.mask {
				request.Kind, request.SourcePath = "image_to_image", "/v1/images/edits_async"
				request.Parts = []service.AsyncImageInputPart{{Type: "image_url", URL: reference}, {Type: "mask", URL: reference}}
			}
			if tc.seedreamProfile {
				require.NoError(t, db.Create(channel).Error)
				require.NoError(t, db.Create(&model.Ability{Group: "default", Model: request.Model, ChannelId: channel.Id, Enabled: true}).Error)
				options, err := service.GetImagePoolSelectionOptions(t.Context(), "default", "mixed")
				require.NoError(t, err)
				assert.Empty(t, options.Models)
				channel.OtherSettings = `{"tabtab_image_model_profiles":{"future-seedream":"seedream-5.5"}}`
				require.NoError(t, channel.ValidateSettings())
				require.NoError(t, db.Model(channel).Update("settings", channel.OtherSettings).Error)
				options, err = service.GetImagePoolSelectionOptions(t.Context(), "default", "mixed")
				require.NoError(t, err)
				require.Len(t, options.Models, 1)
				assert.Equal(t, request.Model, options.Models[0].Id)
				assert.Equal(t, []int{channel.Id}, options.Models[0].ChannelIds)
				parsed, err := service.ParseAsyncImageRequest([]byte(`{"provider":"tabtab","model":"image-alias","prompt":"draw","resolution":"2K","aspect_ratio":"16:9","background":"transparent"}`),
					"application/json", "/v1/images/generations_async", service.DefaultImageRuntimeConfig())
				require.NoError(t, err)
				parsed.Billing = request.Billing
				request = parsed
				request.Kind = "image_to_image"
				request.Parts = []service.AsyncImageInputPart{{Type: "image_url", URL: reference}}
				require.NoError(t, validateMixedImageChannelRequest(*channel, request))
			}
			task := model.AsyncImageTask{TaskId: "tabtab-" + tc.name, UserId: user.Id, TokenId: token.Id, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120}
			payload, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = service.EncryptImagePayload(payload, "task:"+task.TaskId)
			require.NoError(t, err)
			channelPayload, err := common.Marshal(channel)
			require.NoError(t, err)
			task.SelectedChannelCipher, err = service.EncryptImagePayload(channelPayload, "image-channel:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Create(&task).Error)
			dispatches := 0
			beforeInvoke := func() error { dispatches++; return model.MarkAsyncImageDispatched(t.Context(), task, channel.Id) }
			_, _, err = ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
			if tc.override != "" {
				require.Error(t, err)
				assert.Zero(t, creates)
				assert.Zero(t, dispatches)
				return
			}
			if tc.rejected || tc.httpReceiptConflict {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.False(t, failure.SubmissionRejected)
				assert.True(t, failure.ExecutionUnknown, "a 2xx error body cannot authorize another generation without a receipt")
				return
			}
			var pending *service.AsyncImagePending
			require.ErrorAs(t, err, &pending)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, "USG_test", task.UpstreamTaskId)
			request.Reservation, err = model.GetAsyncImageReservation(t.Context(), task)
			require.NoError(t, err)
			output, bill, err := ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
			assert.Equal(t, 1, creates)
			assert.Equal(t, 1, polls)
			assert.Equal(t, 1, dispatches)
			if tc.failure {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.True(t, failure.UpstreamTerminal)
				assert.Equal(t, 610, failure.Code, "provider diagnostics must not change retry classification")
				assert.Equal(t, "UPSTREAM_UNAVAILABLE", failure.ProviderCode)
				assert.Equal(t, tc.wantRequestID, failure.UpstreamRequestID)
				message := "UPSTREAM_UNAVAILABLE: Generation failed"
				if tc.failureBody != "" {
					message = "UPSTREAM_UNAVAILABLE: generate failed"
				}
				assert.Equal(t, message, failure.Message)
				assert.False(t, failure.SubmissionRejected, "an accepted failed task is not a new submission rejection")
				hold, err := model.GetAsyncImageReservation(t.Context(), task)
				require.NoError(t, err)
				require.NotNil(t, hold)
				assert.Equal(t, "reserved", hold.Status, "the worker owns terminal refund; the relay must retain the original hold")
				assert.Equal(t, 5000, hold.ReservedQuota)
				assert.Zero(t, downloads)
				return
			}
			require.NoError(t, err)
			require.Len(t, output.Images, 1)
			assert.Equal(t, bitmap.Bytes(), output.Images[0].Data)
			assert.Equal(t, 5000, bill.Quota)
			assert.Equal(t, 1, downloads)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			completion, err := service.DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
			require.NoError(t, err)
			var recovered service.AsyncImageRequest
			require.NoError(t, common.Unmarshal(completion, &recovered))
			require.NotNil(t, recovered.Completion)
			_, recoveredBill, err := ExecuteAsyncImage(t.Context(), task, recovered, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
			require.NoError(t, err)
			assert.Equal(t, bill.Quota, recoveredBill.Quota)
			assert.Equal(t, 1, creates, "checkpoint recovery must not generate again")
			assert.Equal(t, 1, polls, "saved successful output must not be polled again")
			assert.Equal(t, 2, downloads)
			var holds int64
			require.NoError(t, db.Model(&model.AsyncImageBill{}).Where("task_id = ?", task.TaskId).Count(&holds).Error)
			assert.EqualValues(t, 1, holds, "recovery must reuse the existing billing reservation")
		})
	}
}

func TestImageUpscaleSettlementKeepsFrozenRequestPrice(t *testing.T) {
	const name = "upscale-lanczos"
	const expression = `param("scale") <= 1 ? tier("1x", fixed(0.01)) :
param("scale") <= 2 ? tier("2x", fixed(0.02)) :
param("scale") <= 3 ? tier("3x", fixed(0.03)) :
tier("4x", fixed(0.04))`
	previousDB, previousCount, previousQuotaUnit := model.DB, constant.CountToken, common.QuotaPerUnit
	previousDBType, previousRedis, previousDataExport := common.MainDatabaseType(), common.RedisEnabled, common.DataExportEnabled
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	previousModes, previousExpressions := settings.BillingMode, settings.BillingExpr
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "upscale-price.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test", "use a dedicated disposable database")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_job_test") || strings.Contains(dsn, "/new_api_image_job_test"), "use a dedicated disposable database")
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.QuotaPerUnit = db, false, 500000
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	common.RedisEnabled, common.DataExportEnabled = false, false
	settings.BillingMode = map[string]string{name: billing_setting.BillingModeTieredExpr}
	settings.BillingExpr = map[string]string{name: expression}
	t.Cleanup(func() {
		settings.BillingMode, settings.BillingExpr = previousModes, previousExpressions
		model.DB, constant.CountToken, common.QuotaPerUnit = previousDB, previousCount, previousQuotaUnit
		common.SetMainDatabaseType(previousDBType)
		common.RedisEnabled, common.DataExportEnabled = previousRedis, previousDataExport
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.AsyncImageTask{}, &model.AsyncImageBill{}, &model.AsyncImageEvent{}, &model.AsyncImageStagingObject{}, &model.ImageOutbox{}, &model.ImageStorageObject{}, &model.AsyncImageResult{}))
	user := model.User{Username: "upscale-price-user-" + common.GetUUID()[:8], AffCode: common.GetUUID()[:8], Group: "default", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	request := service.AsyncImageRequest{
		Kind: service.AsyncImageKindUpscale, Platform: "openai", Dialect: "async",
		Model: name, Count: 1, UpscaleScaleTenths: 21,
	}
	snapshot, err := FreezeAsyncImageBilling(t.Context(), model.Token{UserId: user.Id}, request, user.Group, nil)
	require.NoError(t, err)
	require.NotNil(t, snapshot.Tiered)
	assert.Equal(t, "3x", snapshot.Tiered.EstimatedTier)
	assert.Equal(t, 15000, snapshot.Price.QuotaToPreConsume)
	settings.BillingExpr[name] = strings.Replace(expression, "fixed(0.03)", "fixed(0.09)", 1)

	images := []service.ImageBytes{{Width: 21, Height: 42}}
	body, err := common.Marshal(service.ImageBillingSpecifications(request, images)[0])
	require.NoError(t, err)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/upscales_async", nil).WithContext(t.Context())
	info := &relaycommon.RelayInfo{
		OriginModelName: name, StartTime: time.Now(), ChannelMeta: &relaycommon.ChannelMeta{},
		PriceData: snapshot.Price, TieredBillingSnapshot: snapshot.Tiered,
		BillingRequestInput: &billingexpr.RequestInput{Body: body},
	}
	task := model.AsyncImageTask{TaskId: "asyncimg_upscale-price", UserId: user.Id, Group: user.Group}
	bill, err := service.FixAsyncImageBill(c, task, info, &dto.Usage{}, images, request, model.ImageFundingSelection{Source: "wallet"})
	require.NoError(t, err)
	assert.Equal(t, 15000, bill.Quota)
	var log model.Log
	require.NoError(t, common.UnmarshalJsonStr(bill.LogPayload, &log))
	assert.Equal(t, name, log.ModelName)
	assert.Equal(t, 15000, log.Quota)
	var fields map[string]any
	require.NoError(t, common.UnmarshalJsonStr(log.Other, &fields))
	assert.Equal(t, service.AsyncImageKindUpscale, fields["operation"])
	assert.Equal(t, 2.1, fields["scale"])

	t.Run("actual_pixels_use_frozen_prices_and_refund_url_hold", func(t *testing.T) {
		// The second bracket is deliberately the most expensive.
		const pixelExpression = `param("output_pixels") <= 4200000 ? tier("420w", fixed(0.01)) :
param("output_pixels") <= 16800000 ? tier("1680w", fixed(0.06)) :
param("output_pixels") <= 67200000 ? tier("6720w", fixed(0.03)) :
tier("13440w", fixed(0.05))`
		settings.BillingExpr[name] = pixelExpression
		request.InputFormat = "json"
		request.Parts = []service.AsyncImageInputPart{{Type: "image_url", URL: "https://cdn.example.com/original.png"}}
		token := model.Token{UserId: user.Id, Key: common.GetUUID(), RemainQuota: 1000000, Status: common.TokenStatusEnabled}
		require.NoError(t, db.Create(&token).Error)
		channel := model.Channel{Name: "upscale-billing-fixture"}
		require.NoError(t, db.Create(&channel).Error)

		snapshot, err := FreezeAsyncImageBilling(t.Context(), token, request, user.Group, nil)
		require.NoError(t, err)
		require.NotNil(t, snapshot.Tiered)
		assert.Equal(t, "1680w", snapshot.Tiered.EstimatedTier)
		assert.Equal(t, 30000, snapshot.Price.QuotaToPreConsume)
		uploaded := request
		uploaded.InputFormat = "multipart"
		uploaded.UpscaleWidth, uploaded.UpscaleHeight = 10000, 13000
		uploadPrice, err := FreezeAsyncImageBilling(t.Context(), token, uploaded, user.Group, nil)
		require.NoError(t, err)
		assert.Equal(t, "13440w", uploadPrice.Tiered.EstimatedTier)
		assert.Equal(t, 25000, uploadPrice.Price.QuotaToPreConsume)

		now := time.Now().Unix()
		task := model.AsyncImageTask{
			TaskId: "asyncimg_" + common.GetUUID(), UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id,
			Group: user.Group, RequestType: service.AsyncImageKindUpscale, Model: name, Status: model.ImageTaskInvoking,
			Version: 1, LeaseToken: "upscale-price-lease", LeaseExpiresAt: now + 120, CreatedAt: now,
		}
		require.NoError(t, db.Create(&task).Error)
		funding := model.ImageFundingSelection{Source: "wallet"}
		require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, snapshot.Price.QuotaToPreConsume, funding))
		var held model.AsyncImageBill
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&held).Error)
		assert.Equal(t, 30000, held.ReservedQuota)
		assert.Equal(t, 30000, held.ReservedTokenQuota)

		settings.BillingExpr[name] = expression
		completionBody := []byte(`{"scale":2.1,"output_pixels":16800000}`)
		info := &relaycommon.RelayInfo{
			OriginModelName: name, StartTime: time.Now(), ChannelMeta: &relaycommon.ChannelMeta{},
			PriceData: snapshot.Price, TieredBillingSnapshot: snapshot.Tiered,
			BillingRequestInput: &billingexpr.RequestInput{Body: completionBody},
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, service.AsyncImageUpscalePath, nil).WithContext(t.Context())
		_, err = service.FixAsyncImageBill(c, task, info, &dto.Usage{}, []service.ImageBytes{{Width: 16385, Height: 1}}, request, funding)
		require.ErrorContains(t, err, "missing validated output dimensions")
		var output bytes.Buffer
		require.NoError(t, png.Encode(&output, image.NewRGBA(image.Rect(0, 0, 42, 21))))
		measured, err := service.ValidateImageBytes(output.Bytes(), "image/png", 1<<20, 10000)
		require.NoError(t, err)
		bill, err := service.FixAsyncImageBill(c, task, info, &dto.Usage{}, []service.ImageBytes{measured}, request, funding)
		require.NoError(t, err)
		assert.Equal(t, 5000, bill.Quota)
		assert.Contains(t, bill.Snapshot, `"output_pixels":882`)
		assert.Contains(t, bill.LogPayload, `output_pixels`)
		require.NoError(t, model.StageAsyncImageOutput(t.Context(), task, []model.AsyncImageStagingObject{{
			Data: measured.Data, ContentType: measured.ContentType, Checksum: measured.Checksum, Width: measured.Width, Height: measured.Height,
		}}, bill))
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		require.NoError(t, db.Model(&task).Update("status", model.ImageTaskUploading).Error)
		task.Status = model.ImageTaskUploading
		object := model.ImageStorageObject{ObjectId: task.TaskId, IdentityHash: task.TaskId, Status: "active"}
		require.NoError(t, db.Create(&object).Error)
		require.NoError(t, model.RegisterAsyncImageResults(t.Context(), task, []model.AsyncImageResult{{TaskId: task.TaskId, ObjectId: object.ObjectId}}))
		require.NoError(t, model.ApplyAsyncImageBill(t.Context(), task.TaskId, bill.Fingerprint))
		require.NoError(t, model.ApplyAsyncImageBill(t.Context(), task.TaskId, bill.Fingerprint))
		require.NoError(t, db.First(&user, user.Id).Error)
		require.NoError(t, db.First(&token, token.Id).Error)
		assert.Equal(t, 995000, user.Quota)
		assert.Equal(t, 995000, token.RemainQuota)
		assert.Equal(t, 5000, user.UsedQuota)
		assert.Equal(t, 5000, token.UsedQuota)
		assert.Equal(t, 1, user.RequestCount)
	})
}

func TestMixedImageBillingUsesPublicAlias(t *testing.T) {
	previousDB, previousCount, previousQuotaUnit := model.DB, constant.CountToken, common.QuotaPerUnit
	previousPrices := ratio_setting.ModelPrice2JSONString()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "mixed-image-pricing.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.QuotaPerUnit = db, false, 500000
	t.Cleanup(func() {
		model.DB, constant.CountToken, common.QuotaPerUnit = previousDB, previousCount, previousQuotaUnit
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices))
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}))
	user := model.User{Username: "mixed-price-user", Group: "default", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	prices := ratio_setting.GetModelPriceCopy()
	prices["mixed-image-alias"], prices["mixed-vendor-model"] = 0.04, 99
	encoded, err := common.Marshal(prices)
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encoded)))
	request := service.AsyncImageRequest{Platform: "openai", Dialect: "async", Model: "mixed-image-alias", Count: 2, Prompt: "draw", Size: "1024x1024", Native: map[string]common.RawMessage{}, MixedRouting: &service.ImageMixedRouting{Group: "default"}}
	for _, channelType := range []int{constant.ChannelTypeVolcEngine, constant.ChannelTypeNewAPI, constant.ChannelTypeAli, constant.ChannelTypeOpenAI} {
		t.Run(strconv.Itoa(channelType), func(t *testing.T) {
			mapping := `{"mixed-image-alias":"mixed-vendor-model"}`
			selected := &model.Channel{Type: channelType, Key: "local-test-only", ModelMapping: &mapping}
			billing, err := FreezeAsyncImageBilling(t.Context(), model.Token{UserId: user.Id}, request, "default", selected)
			require.NoError(t, err)
			assert.Equal(t, 0.04, billing.Price.ModelPrice)
			assert.Equal(t, 40000, billing.Price.QuotaToPreConsume)
			assert.Equal(t, float64(2), billing.Price.OtherRatios()["n"])
		})
	}
	request.Model = "unpriced-mixed-alias"
	mapping := `{"unpriced-mixed-alias":"mixed-vendor-model"}`
	_, err = FreezeAsyncImageBilling(t.Context(), model.Token{UserId: user.Id}, request, "default", &model.Channel{Type: constant.ChannelTypeNewAPI, ModelMapping: &mapping})
	require.ErrorContains(t, err, "requires an explicit billing configuration")
}

func TestMixedImageBillingExecutionAndRecovery(t *testing.T) {
	previousDB, previousCount, previousRedis, previousQuotaUnit := model.DB, constant.CountToken, common.RedisEnabled, common.QuotaPerUnit
	previousType := common.MainDatabaseType()
	previousPrices := ratio_setting.ModelPrice2JSONString()
	billingSettings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	previousModes, previousExpressions := maps.Clone(billingSettings.BillingMode), maps.Clone(billingSettings.BillingExpr)
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "mixed-execution-billing.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test", "use a dedicated disposable database")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_job_test") || strings.Contains(dsn, "/new_api_image_job_test"), "use a dedicated disposable database")
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.RedisEnabled, common.QuotaPerUnit = db, false, false, 500000
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	t.Cleanup(func() {
		common.SetMainDatabaseType(previousType)
		assert.NoError(t, db.Migrator().DropTable(&model.AsyncImageBill{}, &model.AsyncImageEvent{}, &model.AsyncImageTask{}, &model.ImageInputAlias{}, &model.UserSubscription{}, &model.Token{}, &model.User{}))
		model.DB, constant.CountToken, common.RedisEnabled, common.QuotaPerUnit = previousDB, previousCount, previousRedis, previousQuotaUnit
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices))
		billingSettings.BillingMode, billingSettings.BillingExpr = previousModes, previousExpressions
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.ImageInputAlias{}))
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "mixed-billing:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "mixed-billing")
	prices := ratio_setting.GetModelPriceCopy()
	prices["mixed-billing-image"], prices["z-image-mixed-billing"] = 0.04, 0.04
	encoded, err := common.Marshal(prices)
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encoded)))
	billingSettings.BillingMode["mixed-expression-image"] = billing_setting.BillingModeTieredExpr
	billingSettings.BillingExpr["mixed-expression-image"] = `tier("image", fixed(0.03)) * image_count`
	service.InitHttpClient()
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	for _, tc := range []struct {
		name, alias string
		mixed       bool
		reserved    int
		actual      int
	}{
		{name: "mixed_unit_price", alias: "mixed-billing-image", mixed: true, reserved: 40000, actual: 20000},
		{name: "mixed_expression", alias: "mixed-expression-image", mixed: true, reserved: 30000, actual: 15000},
		{name: "legacy_ali_surcharge", alias: "mixed-billing-image", reserved: 80000, actual: 40000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := model.User{Username: tc.name, AffCode: tc.name[:min(len(tc.name), 32)], Group: "default", Status: common.UserStatusEnabled, Quota: 1000000}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: tc.name, Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
			require.NoError(t, db.Create(&token).Error)
			received := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				received <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"output":{"results":[{"b64_image":%q}]},"usage":{"image_count":1}}`, base64.StdEncoding.EncodeToString(bitmap.Bytes()))
			}))
			defer upstream.Close()
			mapping, err := common.Marshal(map[string]string{tc.alias: "z-image-mixed-billing"})
			require.NoError(t, err)
			channel := &model.Channel{Id: 45, Type: constant.ChannelTypeAli, Key: "local-mixed-billing", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, ModelMapping: common.GetPointer(string(mapping)), ParamOverride: common.GetPointer(`{"operations":[{"path":"parameters.prompt_extend","mode":"set","value":true}]}`)}
			request, err := service.ParseAsyncImageRequest([]byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","n":2,"size":"1024x1024","parameters":{"prompt_extend":false}}`, tc.alias)), "application/json", "/v1/images/generations_async", service.DefaultImageRuntimeConfig())
			require.NoError(t, err)
			if tc.mixed {
				request.MixedRouting = &service.ImageMixedRouting{Group: "default"}
			}
			billing, err := FreezeAsyncImageBilling(t.Context(), token, request, "default", channel)
			require.NoError(t, err)
			request.Billing = &billing
			task := model.AsyncImageTask{TaskId: tc.name, UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120}
			channelPayload, err := common.Marshal(channel)
			require.NoError(t, err)
			task.SelectedChannelCipher, err = service.EncryptImagePayload(channelPayload, "image-channel:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Create(&task).Error)
			dispatches := 0
			output, bill, err := ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), func() error {
				dispatches++
				reservation, err := model.GetAsyncImageReservation(t.Context(), task)
				require.NoError(t, err)
				require.NotNil(t, reservation)
				assert.Equal(t, tc.reserved, reservation.ReservedQuota, "reserve the complete public bill before sending")
				return model.MarkAsyncImageDispatched(t.Context(), task, channel.Id)
			})
			require.NoError(t, err)
			require.NotNil(t, output)
			require.Len(t, output.Images, 1)
			assert.Equal(t, tc.actual, bill.Quota)
			body := <-received
			var sent struct {
				Parameters struct {
					N            int  `json:"n"`
					PromptExtend bool `json:"prompt_extend"`
				} `json:"parameters"`
			}
			require.NoError(t, common.Unmarshal(body, &sent))
			assert.Equal(t, 2, sent.Parameters.N)
			assert.True(t, sent.Parameters.PromptExtend, "the channel override is sent without changing the mixed price")
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			payload, err := service.DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
			require.NoError(t, err)
			var recovered service.AsyncImageRequest
			require.NoError(t, common.Unmarshal(payload, &recovered))
			require.NotNil(t, recovered.Completion)
			if tc.mixed {
				require.NotNil(t, recovered.MixedRouting)
			}
			_, recoveredBill, err := ExecuteAsyncImage(t.Context(), task, recovered, channel, service.DefaultImageRuntimeConfig(), func() error { dispatches++; return nil })
			require.NoError(t, err)
			assert.Equal(t, bill.Quota, recoveredBill.Quota)
			assert.Equal(t, 1, dispatches)
			assert.Empty(t, received, "completion recovery must not submit again")
			var log model.Log
			require.NoError(t, common.UnmarshalJsonStr(recoveredBill.LogPayload, &log))
			assert.Equal(t, tc.alias, log.ModelName)
		})
	}
	for _, tc := range []struct {
		name, upstream, wantError string
		channelType               int
		mask, tokenPrice          bool
		passThrough               bool
	}{
		{name: "ali_token_not_dispatched", upstream: "z-image", channelType: constant.ChannelTypeAli, tokenPrice: true, wantError: "token usage"},
		{name: "ali_mask_not_dispatched", upstream: "qwen-image-edit-plus", channelType: constant.ChannelTypeAli, mask: true, wantError: "mask"},
		{name: "ali_edit_preserves_size", upstream: "qwen-image-edit-plus", channelType: constant.ChannelTypeAli},
		{name: "openai_mask_preserved", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, mask: true},
		{name: "openai_multipart_passthrough", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, mask: true, passThrough: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := model.User{Username: tc.name, AffCode: tc.name[:min(len(tc.name), 32)], Status: common.UserStatusEnabled, Quota: 1000000}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: tc.name, Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
			require.NoError(t, db.Create(&token).Error)
			received := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body []byte
				var readErr error
				if tc.passThrough {
					if !assert.NoError(t, r.ParseMultipartForm(1<<20)) {
						return
					}
					defer r.MultipartForm.RemoveAll()
					assert.Len(t, r.MultipartForm.File["mask"], 1)
					assert.Len(t, r.MultipartForm.File["image[]"], 1)
					body, readErr = common.Marshal(map[string]any{"model": r.FormValue("model"), "size": r.FormValue("size"), "mask": len(r.MultipartForm.File["mask"])})
				} else {
					body, readErr = io.ReadAll(r.Body)
				}
				assert.NoError(t, readErr)
				received <- body
				w.Header().Set("Content-Type", "application/json")
				if tc.channelType == constant.ChannelTypeAli {
					_, _ = fmt.Fprintf(w, `{"output":{"results":[{"b64_image":%q}]},"usage":{"image_count":1}}`, base64.StdEncoding.EncodeToString(bitmap.Bytes()))
				} else {
					_, _ = fmt.Fprintf(w, `{"data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString(bitmap.Bytes()))
				}
			}))
			defer upstream.Close()
			channel := &model.Channel{Id: 51, Type: tc.channelType, Key: "local", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, ModelMapping: common.GetPointer(fmt.Sprintf(`{"mixed-billing-image":%q}`, tc.upstream))}
			channel.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: tc.passThrough})
			dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(bitmap.Bytes())
			body := map[string]any{"model": "mixed-billing-image", "prompt": "draw", "n": 1, "size": "1024x1024", "images": []map[string]string{{"image_url": dataURL}}}
			if tc.mask {
				body["mask"] = dataURL
			}
			encoded, err := common.Marshal(body)
			require.NoError(t, err)
			request, err := service.ParseAsyncImageRequest(encoded, "application/json", "/v1/images/edits_async", service.DefaultImageRuntimeConfig())
			require.NoError(t, err)
			if tc.passThrough {
				request.InputFormat = "multipart"
			}
			request.MixedRouting = &service.ImageMixedRouting{Group: "default"}
			billing, err := FreezeAsyncImageBilling(t.Context(), token, request, "default", channel)
			require.NoError(t, err)
			if tc.tokenPrice {
				billing.Price.UsePrice = false
				billing.Tiered = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ExprString: `tier("tokens", p * 2 + c * 8)`, GroupRatio: 1}
			}
			request.Billing = &billing
			task := model.AsyncImageTask{TaskId: tc.name, UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120}
			channelBytes, err := common.Marshal(channel)
			require.NoError(t, err)
			task.SelectedChannelCipher, err = service.EncryptImagePayload(channelBytes, "image-channel:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Create(&task).Error)
			dispatches := 0
			output, bill, err := ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), func() error { dispatches++; return model.MarkAsyncImageDispatched(t.Context(), task, channel.Id) })
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Zero(t, dispatches)
				assert.Empty(t, received)
				reservation, reserveErr := model.GetAsyncImageReservation(t.Context(), task)
				require.NoError(t, reserveErr)
				assert.Nil(t, reservation, "incompatible candidates must not reserve funds")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, output)
			assert.Equal(t, 20000, bill.Quota)
			assert.Equal(t, 1, dispatches)
			var sent map[string]any
			require.NoError(t, common.Unmarshal(<-received, &sent))
			assert.Equal(t, tc.upstream, sent["model"], "the recorded upstream model must match JSON and multipart dispatch")
			if tc.channelType == constant.ChannelTypeAli {
				assert.Equal(t, "1024*1024", sent["parameters"].(map[string]any)["size"])
				assert.NotNil(t, sent["input"])
			} else {
				assert.NotNil(t, sent["mask"])
				assert.Equal(t, "1024x1024", sent["size"])
			}
		})
	}
	for _, tc := range []struct {
		name, body, expression string
		mixed, historical      bool
		quota                  int
		missing                bool
		canonicalInput         bool
	}{
		{name: "required_usage_missing", body: `{"input":10}`, expression: `tier("tokens", p * 2 + c * 8)`, mixed: true, missing: true},
		{name: "unused_usage_missing", body: `{"output":20}`, expression: `tier("tokens", c * 8)`, mixed: true, quota: 80},
		{name: "real_mapped_usage", body: `{"input":10,"output":20}`, expression: `tier("tokens", p * 2 + c * 8)`, mixed: true, quota: 90},
		{name: "missing_canonical_uses_alias", body: `{"input":10,"output":20}`, expression: `tier("tokens", p * 2 + c * 8)`, mixed: true, canonicalInput: true, quota: 90},
		{name: "explicit_canonical_zero_preserved", body: `{"input":10,"prompt":0,"output":20}`, expression: `tier("tokens", p * 2 + c * 8)`, mixed: true, canonicalInput: true, quota: 80},
		{name: "missing_alias_uses_canonical", body: `{"prompt":10,"output":20}`, expression: `tier("tokens", p * 2 + c * 8)`, mixed: true, canonicalInput: true, quota: 90},
		{name: "conflicting_alias_keeps_canonical", body: `{"input":20,"prompt":10,"output":20}`, expression: `tier("tokens", p * 2 + c * 8)`, mixed: true, canonicalInput: true, quota: 90},
		{name: "fixed_provider_partial_usage", body: `{"input":10}`, expression: `tier("tokens", p * 2 + c * 8)`, quota: 10},
		{name: "historical_completion_without_presence", body: `{"output":20}`, expression: `tier("tokens", c * 8)`, mixed: true, historical: true, quota: 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := model.User{Username: tc.name, AffCode: tc.name[:min(len(tc.name), 32)], Status: common.UserStatusEnabled, Quota: 1000000}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: tc.name, Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
			require.NoError(t, db.Create(&token).Error)
			downloads := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				downloads <- r.URL.Path
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(bitmap.Bytes())
			}))
			defer upstream.Close()
			profile := service.TianyueAsyncImageProfile("frozen-upstream")
			profile.Poll.Response.UsagePaths = map[string]string{"input_tokens": "usage.input", "output_tokens": "usage.output", "input_tokens_details.cached_tokens": "usage.cache"}
			if tc.canonicalInput {
				profile.Poll.Response.UsagePaths["prompt_tokens"] = "usage.prompt"
			}
			parsed, err := service.ParseUpstreamAsyncPollResponse(profile, []byte(fmt.Sprintf(`{"status":"SUCCESS","url":%q,"usage":%s}`, upstream.URL+"/image.png", tc.body)))
			require.NoError(t, err)
			billing := service.MediaBillingSnapshot{Price: types.PriceData{QuotaToPreConsume: 1000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}, Tiered: &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ExprString: tc.expression, ExprHash: billingexpr.ExprHashString(tc.expression), GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit, ExprVersion: 1}, ImageQuotaBeforeGroup: 1000}
			completion := service.AsyncImageCompletion{EvaluatedAt: time.Now(), Body: []byte(`{"data":[]}`), Usage: parsed.Usage, UsageFields: parsed.UsageFields, Profile: profile, URLs: parsed.URLs, Billing: billing, BillingBody: []byte(`{"n":1}`), UpstreamModel: "frozen-upstream", BillingModel: "frozen-alias"}
			if tc.historical {
				completion.UsageFields = nil
			}
			request := service.AsyncImageRequest{Platform: "openai", Model: "frozen-alias", Count: 1, Kind: "text_to_image", Billing: &billing}
			if tc.mixed {
				request.MixedRouting = &service.ImageMixedRouting{Group: "default"}
			}
			task := model.AsyncImageTask{TaskId: tc.name, UserId: user.Id, TokenId: token.Id, ChannelId: 51, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120}
			task.SelectedChannelCipher, err = service.EncryptImagePayload([]byte(`{"id":51,"key":"local"}`), "image-channel:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Create(&task).Error)
			require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 1000, model.ImageFundingSelection{Source: "wallet"}))
			require.NoError(t, service.PersistAsyncImageCompletion(t.Context(), &task, request, completion))
			payload, err := service.DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
			require.NoError(t, err)
			var recovered service.AsyncImageRequest
			require.NoError(t, common.Unmarshal(payload, &recovered))
			require.NotNil(t, recovered.Completion)
			assert.Equal(t, completion.UsageFields, recovered.Completion.UsageFields)
			channel := &model.Channel{Id: 51, Type: constant.ChannelTypeAli, Key: "local", BaseURL: &upstream.URL, Status: common.ChannelStatusManuallyDisabled}
			dispatches := 0
			_, bill, err := ExecuteAsyncImage(t.Context(), task, recovered, channel, service.DefaultImageRuntimeConfig(), func() error { dispatches++; return nil })
			assert.Zero(t, dispatches, "accepted completion recovery never submits again")
			if tc.missing {
				require.ErrorContains(t, err, "token usage")
				assert.Empty(t, downloads)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.quota, bill.Quota)
				assert.Equal(t, "/image.png", <-downloads)
			}
			reservation, reserveErr := model.GetAsyncImageReservation(t.Context(), task)
			require.NoError(t, reserveErr)
			require.NotNil(t, reservation)
			assert.Equal(t, "reserved", reservation.Status)
			assert.Equal(t, 1000, reservation.ReservedQuota)
		})
	}

	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("token_ratio_mixed_%t", mixed), func(t *testing.T) {
			info := &relaycommon.RelayInfo{ImageMixedBilling: mixed, ImageQuotaBeforeGroup: 1000, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAli, UpstreamModelName: "z-image"}, PriceData: types.PriceData{GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}
			require.Nil(t, service.EstimateImageBillingForRequest(info, 3, true))
			want, n, extension := 6000, 3.0, 2.0
			if mixed {
				want, n, extension = 1000, 1, 1
			}
			assert.Equal(t, want, info.PriceData.QuotaToPreConsume)
			assert.Equal(t, n, info.PriceData.OtherRatios()["n"])
			assert.Equal(t, extension, info.PriceData.OtherRatios()["prompt_extend"])
		})
	}
	// Quantity limits apply before either legacy or frozen expression arithmetic.
	for _, expression := range []bool{false, true} {
		info := &relaycommon.RelayInfo{ImageMixedBilling: true}
		if expression {
			info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{BillingMode: billing_setting.BillingModeTieredExpr}
		}
		require.NotNil(t, service.EstimateImageBillingForRequest(info, dto.MaxImageN+1, true))
	}
}

func TestMixedImageChannelValidatesNativeLimitsBeforeSelection(t *testing.T) {
	var referencePNG bytes.Buffer
	require.NoError(t, png.Encode(&referencePNG, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	dataReference := "data:image/png;base64," + base64.StdEncoding.EncodeToString(referencePNG.Bytes())
	previousAddress := system_setting.ServerAddress
	system_setting.ServerAddress = "https://gateway.example"
	t.Cleanup(func() { system_setting.ServerAddress = previousAddress })
	for _, tc := range []struct {
		name, upstream    string
		referenceURL      string
		aspectRatio, size string
		count, references int
		channelType       int
		override          string
		native            map[string]common.RawMessage
		wantError         string
		undeclaredModel   bool
		tokenPrice        bool
		mask              bool
		passThrough       bool
		tianyue           bool
		usagePaths        map[string]string
		customProfile     bool
		submitBody        map[string]any
	}{
		{name: "pro_single", upstream: "doubao-seedream-5-0-pro-260628", count: 1},
		{name: "ark_explicit_nonstreaming", upstream: "doubao-seedream-5-0-pro-260628", count: 1, native: map[string]common.RawMessage{"stream": common.RawMessage(`false`)}},
		{name: "newapi_explicit_nonstreaming", upstream: "image-model", channelType: constant.ChannelTypeNewAPI, count: 1, native: map[string]common.RawMessage{"stream": common.RawMessage(`false`)}},
		{name: "pro_group_rejected", upstream: "doubao-seedream-5-0-pro-260628", count: 2, wantError: "between 1 and 1"},
		{name: "lite_total_limit", upstream: "doubao-seedream-5-0-260128", count: 2, references: 14, wantError: "15"},
		{name: "unsupported_quality", upstream: "doubao-seedream-5-0-pro-260628", count: 1, native: map[string]common.RawMessage{"quality": common.RawMessage(`"hd"`)}, wantError: "parameter quality"},
		{name: "openai_public_parameters", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 2, native: map[string]common.RawMessage{"quality": common.RawMessage(`"high"`)}},
		{name: "openai_rejects_ali_container", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 2, native: map[string]common.RawMessage{"parameters": common.RawMessage(`{"n":2}`)}, wantError: "parameter parameters"},
		{name: "ali_native_parameters", upstream: "z-image", channelType: constant.ChannelTypeAli, count: 2, native: map[string]common.RawMessage{"parameters": common.RawMessage(`{"n":2,"prompt_extend":true}`)}},
		{name: "ali_native_input", upstream: "z-image", channelType: constant.ChannelTypeAli, count: 2, native: map[string]common.RawMessage{"input": common.RawMessage(`{"prompt":"draw"}`)}},
		{name: "ali_token_price_rejected", upstream: "z-image", channelType: constant.ChannelTypeAli, count: 1, tokenPrice: true, wantError: "token usage"},
		{name: "openai_token_price_supported", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, tokenPrice: true},
		{name: "ali_mask_rejected", upstream: "qwen-image-edit-plus", channelType: constant.ChannelTypeAli, count: 1, references: 1, mask: true, wantError: "mask"},
		{name: "openai_mask_supported", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, references: 1, mask: true},
		{name: "openai_empty_mask_override_rejected", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, references: 1, mask: true, override: `{"operations":[{"path":"mask","mode":"set","value":""}]}`, wantError: "mask"},
		{name: "openai_passthrough_skips_override", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, passThrough: true, override: `{"operations":[{"path":"n","mode":"set","value":2}]}`},
		{name: "tianyue_mask_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, references: 1, mask: true, tianyue: true, wantError: "mask"},
		{name: "tianyue_wide_ratio_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, aspectRatio: "21:9", tianyue: true, wantError: "aspect_ratio"},
		{name: "tianyue_nonstandard_ratio_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, aspectRatio: "5:4", tianyue: true, wantError: "aspect_ratio"},
		{name: "tianyue_landscape_ratio_supported", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, aspectRatio: "16:9", tianyue: true},
		{name: "tianyue_size_ratio_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, size: "2100x900", tianyue: true, wantError: "aspect_ratio"},
		{name: "tianyue_size_ratio_supported", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, size: "1600x900", tianyue: true},
		{name: "tianyue_override_ratio_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, tianyue: true, override: `{"operations":[{"path":"aspect_ratio","mode":"set","value":"21:9"}]}`, wantError: "aspect_ratio"},
		{name: "tianyue_template_ratio_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, tianyue: true, submitBody: map[string]any{"model": "{upstream_model}", "duration": 1, "aspect_ratio": "21:9"}, wantError: "aspect_ratio"},
		{name: "ordinary_newapi_wide_ratio_supported", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, aspectRatio: "21:9", native: map[string]common.RawMessage{"aspect_ratio": common.RawMessage(`"21:9"`)}},
		{name: "tianyue_uploaded_local_reference_supported", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, references: 1, referenceURL: dataReference, tianyue: true},
		{name: "tianyue_gateway_reference_supported", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, references: 1, referenceURL: "https://gateway.example/api/image-objects/imo_owned/content", tianyue: true},
		{name: "tianyue_local_reference_batch_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 2, references: 1, referenceURL: dataReference, tianyue: true, wantError: "require n=1"},
		{name: "tianyue_local_reference_mask_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, references: 1, referenceURL: dataReference, mask: true, tianyue: true, wantError: "mask"},
		{name: "tianyue_private_external_reference_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, references: 1, referenceURL: "https://127.0.0.1/reference.png", tianyue: true, wantError: "address is not public"},
		{name: "tianyue_builtin_token_usage_rejected", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, tokenPrice: true, tianyue: true, wantError: "token usage"},
		{name: "custom_profile_without_usage_rejected", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, tokenPrice: true, customProfile: true, wantError: "token usage"},
		{name: "custom_profile_total_only_rejected", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, tokenPrice: true, customProfile: true, usagePaths: map[string]string{"total_tokens": "usage.total"}, wantError: "token usage"},
		{name: "custom_profile_input_only_rejected", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, tokenPrice: true, customProfile: true, usagePaths: map[string]string{"input_tokens": "usage.input"}, wantError: "token usage"},
		{name: "custom_profile_real_usage_supported", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, tokenPrice: true, customProfile: true, usagePaths: map[string]string{"input_tokens": "usage.input", "output_tokens": "usage.output"}},
		{name: "custom_profile_fixed_price_without_usage_supported", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, customProfile: true},
		{name: "tianyue_explicit_profile_usage_precedes_builtin", upstream: "seedream-5-pro-1K", channelType: constant.ChannelTypeNewAPI, count: 1, tokenPrice: true, customProfile: true, tianyue: true, usagePaths: map[string]string{"prompt_tokens": "usage.input", "completion_tokens": "usage.output"}},
		{name: "siliconflow_passthrough_requires_conversion", upstream: "Qwen/Qwen-Image", channelType: constant.ChannelTypeSiliconFlow, count: 1, passThrough: true, wantError: "pass-through"},
		{name: "ali_passthrough_requires_native_body", upstream: "z-image", channelType: constant.ChannelTypeAli, count: 1, passThrough: true, wantError: "pass-through"},
		{name: "ali_quantity_conflict", upstream: "z-image", channelType: constant.ChannelTypeAli, count: 2, native: map[string]common.RawMessage{"parameters": common.RawMessage(`{"n":3}`)}, wantError: "count conflicts"},
		{name: "xai_output_limit", upstream: "grok-imagine-image", channelType: constant.ChannelTypeXai, count: 11, wantError: "10 output images"},
		{name: "xai_reference_limit", upstream: "grok-imagine-image", channelType: constant.ChannelTypeXai, count: 1, references: 4, wantError: "3 reference images"},
		{name: "imagen_native_count", upstream: "imagen-4.0-generate-001", channelType: constant.ChannelTypeGemini, count: 2},
		{name: "imagen_override_count", upstream: "imagen-4.0-generate-001", channelType: constant.ChannelTypeGemini, count: 2, override: `{"operations":[{"path":"parameters.sampleCount","mode":"set","value":3}]}`, wantError: "sampleCount conflicts"},
		{name: "jimeng_single", upstream: "jimeng_high_aes_general_v21_L", channelType: constant.ChannelTypeJimeng, count: 1},
		{name: "jimeng_cannot_represent_batch", upstream: "jimeng_high_aes_general_v21_L", channelType: constant.ChannelTypeJimeng, count: 2, wantError: "batch count"},
		{name: "undeclared_parameter", upstream: "gpt-image-1", channelType: constant.ChannelTypeOpenAI, count: 1, native: map[string]common.RawMessage{"undeclared_option": common.RawMessage(`true`)}, wantError: "parameter undeclared_option"},
		{name: "undeclared_ali_model", upstream: "undeclared-image-model", channelType: constant.ChannelTypeAli, count: 1, undeclaredModel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapping, err := common.Marshal(map[string]string{"public-alias": tc.upstream})
			require.NoError(t, err)
			channelType := tc.channelType
			if channelType == 0 {
				channelType = constant.ChannelTypeVolcEngine
			}
			ch := model.Channel{Type: channelType, ModelMapping: common.GetPointer(string(mapping))}
			if tc.override != "" {
				ch.ParamOverride = &tc.override
			}
			ch.SetSetting(dto.ChannelSettings{PassThroughBodyEnabled: tc.passThrough, TianyueMediaCompatibility: tc.tianyue})
			if tc.customProfile || tc.submitBody != nil {
				profile := service.TianyueAsyncImageProfile(tc.upstream)
				profile.Poll.Response.UsagePaths = tc.usagePaths
				profile.Submit.Request.Body = tc.submitBody
				ch.SetOtherSettings(dto.ChannelOtherSettings{UpstreamAsync: &dto.UpstreamAsyncConfig{Profiles: []dto.UpstreamAsyncProfile{*profile}}})
			}
			request := service.AsyncImageRequest{Model: "public-alias", Count: tc.count, Prompt: "draw", Size: "1024x1024", Native: tc.native}
			request.AspectRatio = tc.aspectRatio
			if tc.size != "" {
				request.Size = tc.size
			}
			if tc.tokenPrice {
				request.Billing = &service.MediaBillingSnapshot{Price: types.PriceData{QuotaToPreConsume: 1000}, Tiered: &billingexpr.BillingSnapshot{BillingMode: billing_setting.BillingModeTieredExpr, ExprString: `tier("tokens", p * 2 + c * 8)`}}
			}
			for i := range tc.references {
				reference := fmt.Sprintf("https://example.com/%d.png", i)
				if tc.referenceURL != "" {
					reference = tc.referenceURL
					request.Kind, request.Dialect = "image_to_image", "async"
				}
				request.Parts = append(request.Parts, service.AsyncImageInputPart{Type: "image_url", URL: reference})
			}
			if tc.mask {
				request.Kind, request.Dialect = "image_to_image", "async"
				request.Parts = append(request.Parts, service.AsyncImageInputPart{Type: "mask", URL: "https://example.com/mask.png"})
			}
			if tc.undeclaredModel {
				assert.False(t, service.MixedImageChannelRequestSupported(ch, request), "an adaptor must declare the mapped model before mixed admission")
				return
			}
			originalParts := append([]service.AsyncImageInputPart(nil), request.Parts...)
			err = validateMixedImageChannelRequest(ch, request)
			assert.Equal(t, originalParts, request.Parts, "admission must not replace the persisted reference input")
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestTianyueImageRatioRoutesCompatibleChannel(t *testing.T) {
	previousDB, previousType, previousRedis := model.DB, common.MainDatabaseType(), common.RDB
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "tianyue-ratio-routing.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_job_test") || strings.Contains(dsn, "/new_api_image_job_test"))
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, common.RDB = db, nil
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	entities := []any{&model.Channel{}, &model.Ability{}, &model.ImageChannelPool{}, &model.Option{}}
	t.Cleanup(func() {
		model.DB, common.RDB = previousDB, previousRedis
		common.SetMainDatabaseType(previousType)
		assert.NoError(t, db.Migrator().DropTable(entities...))
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	require.NoError(t, db.AutoMigrate(entities...))
	cfg := service.DefaultImageRuntimeConfig()
	cfg.CircuitBreaker, cfg.AccountCooldownSeconds = false, 0
	require.NoError(t, service.SaveImageRuntimeConfig(t.Context(), cfg))
	primary := model.Channel{Type: constant.ChannelTypeNewAPI, Key: "tianyue-ratio-primary", Status: common.ChannelStatusEnabled, Models: "public-alias", Group: "ratio-group", Priority: common.GetPointer(int64(10))}
	primary.SetSetting(dto.ChannelSettings{TianyueMediaCompatibility: true})
	alternate := model.Channel{Type: constant.ChannelTypeNewAPI, Key: "tianyue-ratio-alternate", Status: common.ChannelStatusEnabled, Models: "public-alias", Group: "ratio-group", Priority: common.GetPointer(int64(0))}
	require.NoError(t, db.Create(&primary).Error)
	require.NoError(t, db.Create(&alternate).Error)
	for _, channel := range []model.Channel{primary, alternate} {
		require.NoError(t, db.Create(&model.Ability{Group: channel.Group, Model: "public-alias", ChannelId: channel.Id, Enabled: true}).Error)
	}
	mixedPolicy := model.ImageGroupPolicy{Group: "ratio-group", Platform: "mixed", AsyncEnabled: true, PoolMode: "model"}
	bindingKey := service.ImagePoolBindingKey(mixedPolicy, "public-alias", "1K")
	for _, channel := range []model.Channel{primary, alternate} {
		weight := 0
		if channel.Id == primary.Id {
			weight = 100
		}
		require.NoError(t, db.Create(&model.ImageChannelPool{BindingKey: bindingKey, Group: mixedPolicy.Group, Platform: mixedPolicy.Platform, Mode: mixedPolicy.PoolMode, Model: "public-alias", ChannelId: channel.Id, Priority: weight}).Error)
	}
	for _, tc := range []struct {
		name, ratio string
		mixed       bool
		wantChannel int
	}{
		{name: "mixed wide ratio keeps original input", ratio: "21:9", mixed: true, wantChannel: alternate.Id},
		{name: "provider pinned wide ratio keeps original input", ratio: "21:9", wantChannel: alternate.Id},
		{name: "mixed supported ratio retains preferred channel", ratio: "16:9", mixed: true, wantChannel: primary.Id},
		{name: "provider pinned supported ratio retains preferred channel", ratio: "16:9", wantChannel: primary.Id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := service.AsyncImageRequest{Model: "public-alias", Platform: "openai", Provider: "newapi", Dialect: "async", Kind: "text_to_image", Prompt: "draw", Count: 1, Size: "1024x1024", Resolution: "1K", AspectRatio: tc.ratio, Native: map[string]common.RawMessage{"aspect_ratio": common.RawMessage(strconv.Quote(tc.ratio))}}
			policy := model.ImageGroupPolicy{Group: "ratio-group", Platform: "openai", AsyncEnabled: true, PoolMode: "model", AsyncProvider: "newapi"}
			if tc.mixed {
				policy = mixedPolicy
				request.Provider = ""
				request.MixedRouting = &service.ImageMixedRouting{Group: policy.Group, BindingKey: bindingKey, PoolMode: policy.PoolMode}
			}
			original, err := common.Marshal(request)
			require.NoError(t, err)
			selected, _, err := service.PickImageChannel(t.Context(), policy, request, service.ImageAccountRouting{})
			require.NoError(t, err)
			require.NotNil(t, selected)
			assert.Equal(t, tc.wantChannel, selected.Id)
			after, err := common.Marshal(request)
			require.NoError(t, err)
			assert.JSONEq(t, string(original), string(after), "channel selection must preserve the requested ratio and native parameters")
		})
	}
}

func TestMixedGeminiImageRoutingAndExecution(t *testing.T) {
	previousDB, previousType := model.DB, common.MainDatabaseType()
	previousCount, previousRedis, previousUnit := constant.CountToken, common.RedisEnabled, common.QuotaPerUnit
	previousPrices := ratio_setting.ModelPrice2JSONString()
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	previousModes, previousExpressions := maps.Clone(settings.BillingMode), maps.Clone(settings.BillingExpr)
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "mixed-gemini.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test", "use a dedicated disposable database")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.Contains(t, dsn, "new_api_image_job_test", "use a dedicated disposable database")
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.RedisEnabled, common.QuotaPerUnit = db, false, false, 500000
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	entities := []any{&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.ImageInputAlias{}, &model.Channel{}, &model.Ability{}, &model.ImageGroupPolicy{}, &model.ImageChannelPool{}, &model.TokenImagePlatformMapping{}, &model.Option{}}
	t.Cleanup(func() {
		assert.NoError(t, db.Migrator().DropTable(entities...))
		model.DB, constant.CountToken, common.RedisEnabled, common.QuotaPerUnit = previousDB, previousCount, previousRedis, previousUnit
		common.SetMainDatabaseType(previousType)
		assert.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices))
		settings.BillingMode, settings.BillingExpr = previousModes, previousExpressions
		connection, err := db.DB()
		require.NoError(t, err)
		assert.NoError(t, connection.Close())
	})
	require.NoError(t, db.AutoMigrate(entities...))
	require.NoError(t, db.AutoMigrate(entities...))
	versionQuery := "SELECT sqlite_version()"
	if db.Dialector.Name() != "sqlite" {
		versionQuery = "SELECT VERSION()"
	}
	var version string
	require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
	t.Logf("Database version: %s", version)
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "mixed-gemini:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("g"), 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "mixed-gemini")
	cfg := service.DefaultImageRuntimeConfig()
	cfg.AccountCooldownSeconds = 0
	encoded, err := common.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.Option{Key: "image_runtime_config", Value: string(encoded)}).Error)
	const alias = "mixed-gemini-public-alias"
	prices := ratio_setting.GetModelPriceCopy()
	prices[alias], prices["gemini-3.1-flash-image"] = 0.04, 99
	encoded, err = common.Marshal(prices)
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encoded)))
	user := model.User{Username: "mixed-gemini-user", Group: "default", Status: common.UserStatusEnabled, Quota: 10000000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "mixed-gemini-token", Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)
	catalog, err := common.Marshal([]service.ImageModelCapability{{Id: alias, MediaType: "image", Resolutions: []string{"1K", "2K", "4K", "8K"}, MaxOutputImages: 2, MaxReferenceImages: 8}})
	require.NoError(t, err)
	policy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "mixed"), Group: "default", Platform: "mixed", PoolMode: "model_resolution", Enabled: true, AsyncEnabled: true, Models: string(catalog)}
	require.NoError(t, db.Create(&policy).Error)
	mapping := fmt.Sprintf(`{%q:"gemini-3.1-flash-image"}`, alias)
	channel := model.Channel{Id: 45, Type: constant.ChannelTypeGemini, Name: "Gemini mixed fixture", Key: "gemini-test-key", Status: common.ChannelStatusEnabled, Group: "default", Models: alias, ModelMapping: &mapping}
	channel.SetSetting(dto.ChannelSettings{
		ImageResolutionModelMapping: dto.ImageResolutionModelMapping{alias: {"2K": "gemini-3.1-flash-image", "8K": "gemini-nano-banana-3"}},
		ImageExtendedResolutions:    map[string]dto.ImageExtendedResolution{"gemini-nano-banana-3": {TextToImage: []string{"8K"}}},
	})
	require.NoError(t, channel.ValidateSettings())
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "default", Model: alias, ChannelId: channel.Id, Enabled: true}).Error)
	key := service.ImagePoolBindingKey(policy, alias, "2K")
	require.NoError(t, db.Create(&model.ImageChannelPool{BindingKey: key, Group: "default", Platform: "mixed", Mode: policy.PoolMode, Model: alias, Resolution: "2K", ChannelId: channel.Id, Priority: 7}).Error)
	require.NoError(t, db.Create(&model.ImageChannelPool{BindingKey: service.ImagePoolBindingKey(policy, alias, "8K"), Group: "default", Platform: "mixed", Mode: policy.PoolMode, Model: alias, Resolution: "8K", ChannelId: channel.Id, Priority: 7}).Error)
	options, err := service.GetImagePoolSelectionOptions(t.Context(), "default", "mixed")
	require.NoError(t, err)
	require.Len(t, options.Models, 1)
	assert.Equal(t, []int{45}, options.Models[0].ChannelIds)
	preview, err := service.PreviewMediaRouting(t.Context(), service.MediaRoutingPreviewRequest{Group: "default", Platform: "mixed", MediaType: "image", Model: alias, Resolution: "2K", Operation: "text_to_image"})
	require.NoError(t, err)
	require.Len(t, preview.Eligible, 1)
	assert.Equal(t, "gemini_native", preview.Eligible[0].Protocol)
	assert.Equal(t, "gemini-3.1-flash-image", preview.Eligible[0].UpstreamModel)
	assert.Equal(t, 7, preview.Eligible[0].Weight)
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	imageBase64 := base64.StdEncoding.EncodeToString(bitmap.Bytes())
	service.InitHttpClient()
	for _, tc := range []struct {
		name, expression, usage string
		resolution              string
		reference, missingUsage bool
		malformedUsage          bool
		omitUsage               bool
		quota                   int
	}{
		{name: "unit_price", quota: 20000},
		{name: "unit_price_without_usage", omitUsage: true, quota: 20000},
		{name: "reference_expression", reference: true, expression: `tier("image", fixed(0.03)) * image_count`, quota: 15000},
		{name: "token_expression", expression: `tier("tokens", p * 2 + c * 4)`, quota: 140},
		{name: "token_expression_public_facts", expression: `param("resolution") == "2K" ? tier("tokens", p * 2 + c * 4) : tier("other", p * 20 + c * 40)`, quota: 140},
		{name: "configured_8k_route_and_price", resolution: "8K", expression: `param("resolution") == "8K" ? tier("8K", fixed(0.06)) * image_count : tier("default", fixed(0.03)) * image_count`, quota: 30000},
		{name: "explicit_zero_completion", expression: `tier("tokens", p * 2 + c * 4)`, usage: `,"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":0,"totalTokenCount":120}`, quota: 100},
		{name: "missing_token_usage", expression: `tier("tokens", p * 2 + c * 4)`, missingUsage: true},
		{name: "missing_usage_in_image_price_condition", expression: `p == 0 ? tier("zero", fixed(0.01)) * image_count : tier("image", fixed(0.03)) * image_count`, missingUsage: true},
		{name: "missing_output_usage", expression: `tier("tokens", p * 2 + c * 4)`, usage: `,"usageMetadata":{"promptTokenCount":100,"totalTokenCount":120}`, missingUsage: true},
		{name: "negative_token_usage", expression: `tier("tokens", p * 2 + c * 4)`, usage: `,"usageMetadata":{"promptTokenCount":-100,"candidatesTokenCount":20,"totalTokenCount":120}`, missingUsage: true},
		{name: "quota_overflow_usage", expression: `tier("tokens", p * 2 + c * 4)`, usage: `,"usageMetadata":{"promptTokenCount":2147483648,"candidatesTokenCount":20,"totalTokenCount":2147483668}`, missingUsage: true},
		{name: "fractional_token_usage", expression: `tier("tokens", p * 2 + c * 4)`, usage: `,"usageMetadata":{"promptTokenCount":100.5,"candidatesTokenCount":20,"totalTokenCount":120}`, malformedUsage: true},
		{name: "overflow_token_usage", expression: `tier("tokens", p * 2 + c * 4)`, usage: `,"usageMetadata":{"promptTokenCount":9223372036854775809,"candidatesTokenCount":20,"totalTokenCount":120}`, malformedUsage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolution := cmp.Or(tc.resolution, "2K")
			upstreamModel := "gemini-3.1-flash-image"
			requestCfg := cfg
			if resolution == "8K" {
				upstreamModel = "gemini-nano-banana-3"
				requestCfg.DownloadMaxBytes = 32
			}
			delete(settings.BillingMode, alias)
			delete(settings.BillingExpr, alias)
			if tc.expression != "" {
				settings.BillingMode[alias], settings.BillingExpr[alias] = billing_setting.BillingModeTieredExpr, tc.expression
			}
			received := make(chan []byte, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/v1beta/models/"+upstreamModel+":generateContent", r.URL.Path)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				received <- body
				w.Header().Set("Content-Type", "application/json")
				usage := `,"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"totalTokenCount":120}`
				if tc.missingUsage || tc.omitUsage {
					usage = ""
				}
				if tc.usage != "" {
					usage = tc.usage
				}
				_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":%q}}]},"finishReason":"STOP"}]%s}`, imageBase64, usage)
			}))
			defer upstream.Close()
			selectedChannel := channel
			selectedChannel.BaseURL = &upstream.URL
			require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("base_url", upstream.URL).Error)
			request, err := service.ParseAsyncImageRequest([]byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","resolution":%q,"aspect_ratio":"3:2"}`, alias, resolution)), "application/json", "/v1/images/generations_async", cfg)
			require.NoError(t, err)
			if tc.reference {
				request.Kind = "image_to_image"
				request.Parts = append(request.Parts, service.AsyncImageInputPart{Type: "image_url", URL: "data:image/png;base64," + imageBase64})
			}
			require.NoError(t, service.PrepareMixedImageAdmission(t.Context(), token, &request))
			require.NotNil(t, request.MixedRouting)
			billing, err := FreezeAsyncImageBilling(t.Context(), token, request, "default", &selectedChannel)
			require.NoError(t, err)
			request.Billing = &billing
			selected, _, err := service.PickImageChannel(t.Context(), policy, request, service.ImageAccountRouting{})
			require.NoError(t, err)
			require.Equal(t, 45, selected.Id)
			assert.Equal(t, "openai", request.Platform, "selection preserves the public request and frozen pricing facts")
			task := model.AsyncImageTask{TaskId: "mixed-gemini-" + tc.name, UserId: user.Id, TokenId: token.Id, ChannelId: selected.Id, Group: "default", Provider: "gemini", ExecutionProtocol: "gemini_native", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120}
			payload, err := common.Marshal(selected)
			require.NoError(t, err)
			task.SelectedChannelCipher, err = service.EncryptImagePayload(payload, "image-channel:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Create(&task).Error)
			dispatches := 0
			output, bill, executionErr := ExecuteAsyncImage(t.Context(), task, request, selected, requestCfg, func() error { dispatches++; return model.MarkAsyncImageDispatched(t.Context(), task, selected.Id) })
			assert.Equal(t, 1, dispatches)
			require.NotEmpty(t, received)
			body := <-received
			var sent dto.GeminiChatRequest
			require.NoError(t, common.Unmarshal(body, &sent))
			assert.JSONEq(t, fmt.Sprintf(`{"imageSize":%q,"aspectRatio":"3:2"}`, resolution), string(sent.GenerationConfig.ImageConfig))
			if tc.reference {
				require.Len(t, sent.Contents[0].Parts, 2)
				require.NotNil(t, sent.Contents[0].Parts[1].InlineData)
			}
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			if tc.malformedUsage {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, executionErr, &failure)
				assert.True(t, failure.ExecutionUnknown, "malformed protocol responses cannot authorize another generation")
				assert.Nil(t, output)
				assert.Zero(t, bill.Quota)
				reservation, err := model.GetAsyncImageReservation(t.Context(), task)
				require.NoError(t, err)
				require.NotNil(t, reservation)
				assert.Equal(t, "reserved", reservation.Status)
				return
			}
			payload, err = service.DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
			require.NoError(t, err)
			var recovered service.AsyncImageRequest
			require.NoError(t, common.Unmarshal(payload, &recovered))
			require.NotNil(t, recovered.MixedRouting)
			require.NotNil(t, recovered.Completion)
			_, recoveredBill, recoveryErr := ExecuteAsyncImage(t.Context(), task, recovered, selected, requestCfg, func() error { dispatches++; return nil })
			assert.Equal(t, 1, dispatches, "completion recovery cannot generate again")
			assert.Empty(t, received)
			if tc.missingUsage {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, executionErr, &failure)
				assert.Equal(t, "billing_usage_missing", failure.InternalCode)
				require.Error(t, recoveryErr)
				reservation, err := model.GetAsyncImageReservation(t.Context(), task)
				require.NoError(t, err)
				require.NotNil(t, reservation)
				assert.Equal(t, "reserved", reservation.Status)
				return
			}
			require.NoError(t, executionErr)
			require.NotNil(t, output)
			require.Len(t, output.Images, 1)
			assert.Equal(t, tc.quota, bill.Quota)
			require.NoError(t, recoveryErr)
			assert.Equal(t, bill.Quota, recoveredBill.Quota)
			var log model.Log
			require.NoError(t, common.UnmarshalJsonStr(bill.LogPayload, &log))
			assert.Equal(t, alias, log.ModelName)
		})
	}
	t.Run("accepted_reference_job_only_polls", func(t *testing.T) {
		calls := make(chan string, 2)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls <- r.Method + " " + r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(`{"status":"running"}`))
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"gemini-job"}`))
		}))
		defer upstream.Close()
		selected := channel
		selected.BaseURL = &upstream.URL
		var profile dto.UpstreamAsyncConfig
		require.NoError(t, common.UnmarshalJsonStr(`{"profiles":[{"id":"mixed-gemini-job","media_type":"image","models":["gemini-3.1-flash-image"],"operations":["generate"],"submit":{"task_id_path":"id","request":{"method":"POST","path":"/jobs"}},"poll":{"request":{"method":"GET","path":"/tasks/{task_id}"},"response":{"status_path":"status","status_values":{"in_progress":["running"],"succeeded":["done"],"failed":["failed"]},"result_path":"urls"}}}]}`, &profile))
		require.NoError(t, profile.Validate())
		selected.SetOtherSettings(dto.ChannelOtherSettings{UpstreamAsync: &profile})
		request := service.AsyncImageRequest{Platform: "openai", Dialect: "async", Model: alias, Prompt: "draw", Count: 1, Resolution: "2K", Kind: "image_to_image", Parts: []service.AsyncImageInputPart{{Type: "text", Text: "draw"}, {Type: "image_url", URL: "data:image/png;base64," + imageBase64}}, MixedRouting: &service.ImageMixedRouting{Group: "default", BindingKey: key, PoolMode: policy.PoolMode}, Billing: &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.04, QuotaToPreConsume: 20000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}}
		task := model.AsyncImageTask{TaskId: "mixed-gemini-poll", UserId: user.Id, TokenId: token.Id, ChannelId: selected.Id, Group: "default", Provider: "gemini", ExecutionProtocol: "gemini_native", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120}
		payload, err := common.Marshal(selected)
		require.NoError(t, err)
		task.SelectedChannelCipher, err = service.EncryptImagePayload(payload, "image-channel:"+task.TaskId)
		require.NoError(t, err)
		require.NoError(t, db.Create(&task).Error)
		dispatches := 0
		_, _, err = ExecuteAsyncImage(t.Context(), task, request, &selected, cfg, func() error { dispatches++; return model.MarkAsyncImageDispatched(t.Context(), task, selected.Id) })
		var pending *service.AsyncImagePending
		require.ErrorAs(t, err, &pending)
		assert.Equal(t, "POST /jobs", <-calls)
		require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
		assert.Equal(t, "gemini-job", task.UpstreamTaskId)
		request.Reservation, err = model.GetAsyncImageReservation(t.Context(), task)
		require.NoError(t, err)
		request.Parts[1].URL = "https://expired.invalid/reference.png"
		_, _, err = ExecuteAsyncImage(t.Context(), task, request, &selected, cfg, func() error { dispatches++; return nil })
		require.ErrorAs(t, err, &pending)
		assert.Equal(t, "GET /tasks/gemini-job", <-calls)
		assert.Equal(t, 1, dispatches, "an accepted job is only queried, even if its reference is now unavailable")
	})
	t.Run("incompatible_requests_are_not_candidates", func(t *testing.T) {
		for _, tc := range []struct{ name, fields, override string }{
			{name: "multiple_images", fields: `,"n":2`},
			{name: "mask", fields: `,"images":[{"image_url":"https://reference.invalid/a.png"}],"mask":{"image_url":"https://reference.invalid/mask.png"}`},
			{name: "background", fields: `,"background":"transparent"`},
			{name: "quality", fields: `,"quality":"high"`},
			{name: "override_count", override: `{"operations":[{"path":"generationConfig.candidateCount","mode":"set","value":2}]}`},
			{name: "override_discards_reference", fields: `,"image_urls":["https://reference.invalid/a.png"]`, override: `{"operations":[{"path":"contents.0.parts.0","mode":"set","value":{"text":"override"}}]}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request, err := service.ParseAsyncImageRequest([]byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","resolution":"2K"%s}`, alias, tc.fields)), "application/json", "/v1/images/generations_async", cfg)
				require.NoError(t, err)
				candidate := channel
				if tc.override != "" {
					candidate.ParamOverride = &tc.override
				}
				assert.False(t, service.MixedImageChannelRequestSupported(candidate, request))
			})
		}
	})
	t.Run("dimensions_preserve_the_public_request", func(t *testing.T) {
		for _, tc := range []struct {
			name, size, resolution, ratio, wantResolution, wantRatio string
			invalid                                                  bool
		}{
			{name: "pixels", size: "1536x1024", wantResolution: "2K", wantRatio: "3:2"},
			{name: "explicit_tier", size: "1536x1024", resolution: "1K", ratio: "16:9", wantResolution: "1K", wantRatio: "16:9"},
			{name: "auto", size: "auto", resolution: "AUTO", ratio: "3:2", wantRatio: "3:2"},
			{name: "half_k", resolution: "0.5K", ratio: "1:1", wantResolution: "0.5K", wantRatio: "1:1"},
			{name: "unsupported_ratio", resolution: "2K", ratio: "2:1", invalid: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request := service.AsyncImageRequest{Platform: "openai", Dialect: "async", Model: alias, Count: 1, Prompt: "draw", Size: tc.size, Resolution: tc.resolution, AspectRatio: tc.ratio, Native: map[string]common.RawMessage{"prompt": common.RawMessage(`"draw"`)}}
				normalized, err := service.NormalizeMixedGeminiImageRequest(request)
				if tc.invalid {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.wantResolution, normalized.Resolution)
				assert.Equal(t, tc.wantRatio, normalized.AspectRatio)
				assert.Equal(t, tc.size, request.Size)
				assert.Equal(t, tc.resolution, request.Resolution)
				assert.Equal(t, "openai", request.Platform)
				assert.Equal(t, map[string]common.RawMessage{"prompt": common.RawMessage(`"draw"`)}, request.Native)
			})
		}
	})
}

func TestMixedImageFinalNativeCountGuard(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		count      int
		wantError  string
	}{
		{name: "imagen_count", body: `{"parameters":{"sampleCount":2}}`, count: 2},
		{name: "imagen_override", body: `{"parameters":{"sampleCount":3}}`, count: 2, wantError: "sampleCount conflicts"},
		{name: "unsigned_overflow", body: `{"parameters":{"sampleCount":18446744073709551615}}`, count: 2, wantError: "sampleCount conflicts"},
		{name: "missing_batch", body: `{"prompt":"draw"}`, count: 2, wantError: "batch count"},
		{name: "single_without_quantity", body: `{"prompt":"draw"}`, count: 1},
		{name: "unbounded_expected", body: `{"n":129}`, count: 129, wantError: "outside the allowed range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			// Match the replayable JSON bodies prepared by the relay.
			request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(tc.body)), nil }
			err := service.ValidateMixedImageSubmitCount(request, tc.count)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
	t.Run("imagen_override_stops_before_dispatch", func(t *testing.T) {
		previousPassThrough := model_setting.GetGlobalSettings().PassThroughRequestEnabled
		model_setting.GetGlobalSettings().PassThroughRequestEnabled = false
		t.Cleanup(func() { model_setting.GetGlobalSettings().PassThroughRequestEnabled = previousPassThrough })
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"imagen-4.0-generate-001","prompt":"draw","n":2}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("async_image_execution", true)
		common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeGemini)
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "imagen-4.0-generate-001")
		var overrides map[string]any
		require.NoError(t, common.UnmarshalJsonStr(`{"operations":[{"path":"parameters.sampleCount","mode":"set","value":3}]}`, &overrides))
		common.SetContextKey(c, constant.ContextKeyChannelParamOverride, overrides)
		request := &dto.ImageRequest{Model: "imagen-4.0-generate-001", Prompt: "draw", N: common.GetPointer(uint(2)), Size: "1024x1024"}
		info := &relaycommon.RelayInfo{OriginModelName: request.Model, Request: request, RelayMode: relayconstant.RelayModeImagesGenerations, ImageMixedBilling: true, PriceData: types.PriceData{UsePrice: true, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}
		dispatches := 0
		_, apiErr := ExecuteImageRequest(c, info, false, func() error { dispatches++; return errors.New("unexpected dispatch") })
		require.NotNil(t, apiErr)
		assert.Contains(t, apiErr.Error(), "sampleCount conflicts")
		assert.Zero(t, dispatches, "reject native quantity changes before reserving or sending")
	})
	// Corrupt configuration must fail locally without invoking repair-on-read getters.
	for _, field := range []string{"setting", "other_settings", "param_override"} {
		t.Run(field, func(t *testing.T) {
			previousDB := model.DB
			model.DB = nil
			t.Cleanup(func() { model.DB = previousDB })
			invalid := "{broken"
			channel := model.Channel{Type: constant.ChannelTypeNewAPI}
			switch field {
			case "setting":
				channel.Setting = &invalid
			case "other_settings":
				channel.OtherSettings = invalid
			case "param_override":
				channel.ParamOverride = &invalid
			}
			err := validateMixedImageChannelRequest(channel, service.AsyncImageRequest{Model: "gpt-image-1", Count: 1})
			require.ErrorContains(t, err, "invalid image channel")
			assert.Equal(t, "{broken", invalid)
		})
	}
}

func TestAsyncImageUnreadableReceiptDoesNotRepeatSubmission(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		limit     int64
		readError bool
	}{
		{name: "truncated_json", body: `{"id":"accepted-job"`, limit: 1024},
		{name: "non_json", body: `<html>gateway error</html>`, limit: 1024},
		{name: "oversized_receipt", body: `{"id":"accepted-job"}`, limit: 4},
		{name: "read_failure", limit: 1024, readError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, upstreamID := range []string{"", "accepted-job"} {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Set("async_image_resume_task", upstreamID)
				c.Set("async_image_response_limit", tc.limit)
				var reader io.Reader = strings.NewReader(tc.body)
				if tc.readError {
					reader = iotest.ErrReader(io.ErrUnexpectedEOF)
				}
				response := &http.Response{StatusCode: http.StatusAccepted, Header: make(http.Header), Body: io.NopCloser(reader)}
				_, apiErr := handleUpstreamAsyncImageResponse(c, &relaycommon.RelayInfo{}, response, &dto.UpstreamAsyncProfile{})
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, apiErr, &failure)
				if upstreamID == "" {
					assert.Equal(t, 608, failure.Code)
					assert.Equal(t, "execution_unknown", failure.InternalCode)
					assert.True(t, failure.ExecutionUnknown, "an unreadable accepted submission must never be retried")
				} else {
					assert.Equal(t, 606, failure.Code)
					assert.False(t, failure.ExecutionUnknown, "known upstream jobs can safely retry polling")
				}
			}
		})
	}
}

func TestAsyncImageTerminalFailureClassification(t *testing.T) {
	var profile dto.UpstreamAsyncProfile
	require.NoError(t, common.UnmarshalJsonStr(`{"poll":{"response":{"status_path":"status","status_values":{"failed":["failed"]},"failure_reason_path":"reason","result_path":"urls"}}}`, &profile))
	for _, tc := range []struct {
		name, reason string
		code         int
	}{
		{name: "service_timeout", reason: "Service timeout, please try again later", code: 606},
		{name: "policy_precedes_timeout", reason: "图片审核失败，生成超时，请重试", code: 601},
		{name: "prompt_length_limit", reason: "POST /: Your prompt cannot exceed 10000 characters.", code: 604},
		{name: "busy_ascii_comma", reason: "服务繁忙,请稍后重试", code: 606},
		{name: "busy_fullwidth_comma", reason: "服务繁忙，请稍后重试", code: 606},
		{name: "asset_busy", reason: "参考image上传失败：POST / 上游服务繁忙：asset name service busy, please try again later", code: 606},
		{name: "internal_error", reason: "Internal error encountered.", code: 606},
		{name: "oversize_before_busy", reason: "参考image上传失败：参考图过大（25.4MB，上限 20MB）；服务繁忙,请稍后重试", code: 604},
		{name: "guardrail_before_busy", reason: "guardrails detection failed: 服务繁忙,请稍后重试", code: 601},
		{name: "invalid_argument_remains_conservative", reason: "AI Studio ProxyUnaryCall 返回 HTTP 400、协议错误码 3: Request contains an invalid argument.", code: 610},
		{name: "unclassified_failure", reason: "provider-specific rejection", code: 610},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set("async_image_resume_task", "accepted-job")
			c.Set("async_image_response_limit", int64(1024))
			body, err := common.Marshal(map[string]string{"status": "failed", "reason": tc.reason})
			require.NoError(t, err)
			response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}
			_, apiErr := handleUpstreamAsyncImageResponse(c, &relaycommon.RelayInfo{}, response, &profile)
			var failure *service.AsyncImageFailure
			require.ErrorAs(t, apiErr, &failure)
			assert.Equal(t, tc.code, failure.Code)
			assert.Equal(t, tc.reason, failure.Message)
			assert.Equal(t, "upstream_job_failed", failure.InternalCode)
			assert.True(t, failure.UpstreamTerminal)
			assert.False(t, failure.ExecutionUnknown)
		})
	}
}

func TestAsyncImageFailureDiagnosticsAndTransportBarrier(t *testing.T) {
	for _, tc := range []struct {
		name, body, message string
		status, code        int
	}{
		{name: "nested_detail", body: `{"detail":[{"loc":["body","references",0,"source"],"msg":"reference image size exceeds 20MB","input":"private-prompt"}],"prompt":"private-prompt","request_id":"diagnostic-id"}`, message: "/body/references/0/source: reference image size exceeds 20MB", status: 400, code: 604},
		{name: "encoded_json_error", body: `{"error":"{\"message\":\"服务繁忙,请稍后重试\",\"input\":\"private-prompt\"}"}`, message: "服务繁忙,请稍后重试", status: 400, code: 606},
		{name: "malformed_json_error", body: `{"error":"{\"message\":\"broken\",\"input\":\"private-prompt\""}`, message: "Upstream image request failed", status: 400, code: 610},
		{name: "no_diagnostic_fields", body: `{"input":{"request_id":"private-prompt"},"prompt":"private-prompt"}`, message: "Upstream image request failed", status: 400, code: 610},
		{name: "explicit_busy_rejection", body: `{"error":{"message":"服务繁忙，请稍后重试"}}`, message: "服务繁忙，请稍后重试", status: 400, code: 606},
		{name: "authorization_not_busy_contract", body: `{"error":{"message":"服务繁忙，请稍后重试"}}`, message: "服务繁忙，请稍后重试", status: 403, code: 610},
		{name: "limit_not_busy", body: `{"error":{"message":"参考image上传失败：参考图过大（25.4MB，上限 20MB）；服务繁忙,请稍后重试"}}`, message: "25.4MB，上限 20MB", status: 400, code: 604},
		{name: "refusal_not_busy", body: `{"error":{"message":"upstream refusal: 服务繁忙,请稍后重试"}}`, message: "upstream refusal", status: 400, code: 601},
		{name: "generic_invalid_argument", body: `{"error":{"code":400,"message":"Request contains an invalid argument.","status":"INVALID_ARGUMENT"}}`, message: "Request contains an invalid argument.", status: 400, code: 610},
		{name: "third_party_unavailable_is_not_review", body: `{"error":{"message":"third-party service unavailable"}}`, message: "third-party service unavailable", status: 503, code: 606},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{StatusCode: tc.status, Header: http.Header{"X-Request-Id": []string{"header-diagnostic-id"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			failure := service.ClassifyGeminiAsyncImageHTTPFailure(t.Context(), response)
			assert.Equal(t, tc.code, failure.Code)
			assert.Contains(t, failure.Message, tc.message)
			assert.NotContains(t, failure.Message, "private-prompt")
			assert.NotContains(t, failure.UpstreamRequestID, "private-prompt")
			assert.NotEmpty(t, failure.UpstreamRequestID)
			assert.False(t, failure.ExecutionUnknown)
			assert.False(t, failure.UpstreamTerminal, "an HTTP query error cannot terminate an accepted upstream job")
		})
	}
	assert.Empty(t, service.SanitizeAsyncImageDiagnostic(`{"input":"private-prompt"`, 1024))
	for _, tc := range []struct {
		name, internal string
		err            error
		response       bool
	}{
		{name: "deadline", internal: "upstream_transport_timeout", err: &url.Error{Op: "Post", URL: "https://signed.example/image?token=private-token", Err: context.DeadlineExceeded}},
		{name: "disconnect", internal: "upstream_transport_disconnected", err: io.ErrUnexpectedEOF},
		{name: "canceled", internal: "upstream_transport_canceled", err: context.Canceled},
		{name: "parse", internal: "upstream_response_invalid", err: errors.New(`bad response contains private-prompt`), response: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, jobID := range []string{"", "accepted-job"} {
				failure := service.AsyncImageTransportFailure(tc.err, model.AsyncImageTask{UpstreamTaskId: jobID}, tc.response, http.Header{"X-Request-Id": []string{"upstream-request-id"}})
				assert.Equal(t, tc.internal, failure.InternalCode)
				assert.Equal(t, "upstream-request-id", failure.UpstreamRequestID)
				assert.NotContains(t, failure.Message, "signed.example")
				assert.NotContains(t, failure.Message, "private-token")
				assert.NotContains(t, failure.Message, "private-prompt")
				assert.Equal(t, jobID == "", failure.ExecutionUnknown)
				if jobID == "" {
					assert.Equal(t, 608, failure.Code)
				} else {
					assert.Equal(t, 606, failure.Code)
					assert.Contains(t, failure.Message, "only the existing upstream job may be polled again")
				}
			}
		})
	}
}

func TestExtractAsyncImageOutputsGeminiThoughts(t *testing.T) {
	var small, final bytes.Buffer
	require.NoError(t, png.Encode(&small, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	require.NoError(t, png.Encode(&final, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	smallImage := dto.GeminiPart{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: base64.StdEncoding.EncodeToString(small.Bytes())}}
	finalImage := dto.GeminiPart{ThoughtSignature: common.RawMessage(`"final-image-signature"`), InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: base64.StdEncoding.EncodeToString(final.Bytes())}}
	thoughtImage := smallImage
	thoughtImage.Thought = true
	invalidThought := dto.GeminiPart{Thought: true, InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: "not an image"}}
	thoughts := make([]dto.GeminiPart, dto.MaxImageN+1)
	finals := make([]dto.GeminiPart, dto.MaxImageN+1)
	for i := range thoughts {
		thoughts[i], finals[i] = invalidThought, finalImage
	}
	for _, tc := range []struct {
		name       string
		candidates [][]dto.GeminiPart
		wantSizes  [][2]int
		wantError  bool
	}{
		{name: "thought_before_signed_final", candidates: [][]dto.GeminiPart{{thoughtImage, finalImage}}, wantSizes: [][2]int{{2, 3}}},
		{name: "invalid_thought_after_final", candidates: [][]dto.GeminiPart{{finalImage, invalidThought}}, wantSizes: [][2]int{{2, 3}}},
		{name: "finals_across_candidates_keep_order_and_sizes", candidates: [][]dto.GeminiPart{{smallImage, thoughtImage}, {invalidThought, finalImage}}, wantSizes: [][2]int{{1, 1}, {2, 3}}},
		{name: "thoughts_only", candidates: [][]dto.GeminiPart{{thoughtImage, invalidThought}}, wantError: true},
		{name: "thoughts_do_not_count_toward_output_limit", candidates: [][]dto.GeminiPart{append(thoughts, finalImage)}, wantSizes: [][2]int{{2, 3}}},
		{name: "final_output_limit_still_enforced", candidates: [][]dto.GeminiPart{finals}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := dto.GeminiChatResponse{Candidates: make([]dto.GeminiChatCandidate, len(tc.candidates))}
			for i, parts := range tc.candidates {
				response.Candidates[i].Content.Parts = parts
			}
			body, err := common.Marshal(response)
			require.NoError(t, err)
			images, err := ExtractAsyncImageOutputs(t.Context(), body, "gemini", service.DefaultImageRuntimeConfig())
			if tc.wantError {
				require.ErrorContains(t, err, "complete images")
				assert.Empty(t, images)
				return
			}
			require.NoError(t, err)
			require.Len(t, images, len(tc.wantSizes))
			for i, size := range tc.wantSizes {
				assert.Equal(t, size[0], images[i].Width)
				assert.Equal(t, size[1], images[i].Height)
			}
		})
	}
}

func TestAsyncImageCompletionRecoveryPreservesAcceptedOutputAndPrice(t *testing.T) {
	previousDB, previousCount, previousRedis := model.DB, constant.CountToken, common.RedisEnabled
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "completion-recovery.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.RedisEnabled = db, false, false
	t.Cleanup(func() {
		model.DB, constant.CountToken, common.RedisEnabled = previousDB, previousCount, previousRedis
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}))
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "completion-test:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "completion-test")
	user := model.User{Username: "completion-recovery-user", Status: common.UserStatusDisabled}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "completion-recovery-token", ModelLimitsEnabled: true, ModelLimits: "removed-model", UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)
	require.NoError(t, db.Delete(&token).Error)
	var pngImage bytes.Buffer
	require.NoError(t, png.Encode(&pngImage, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	imageData := base64.StdEncoding.EncodeToString(pngImage.Bytes())
	for _, tc := range []struct {
		name, platform    string
		responseFormat    string
		resolutionMapping bool
	}{
		{name: "openai", platform: "openai"},
		{name: "gemini", platform: "gemini"},
		{name: "gemini_file_data", platform: "gemini", responseFormat: "file_data"},
		{name: "gemini_openai_wrapper", platform: "gemini", responseFormat: "openai"},
		{name: "openai_resolution_mapping", platform: "openai", resolutionMapping: true},
		{name: "gemini_resolution_mapping", platform: "gemini", resolutionMapping: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var response any = dto.ImageResponse{Data: []dto.ImageData{{B64Json: imageData}}}
			channelType := constant.ChannelTypeOpenAI
			if tc.platform == "gemini" {
				channelType = constant.ChannelTypeGemini
				if tc.responseFormat == "file_data" {
					response = dto.GeminiChatResponse{Candidates: []dto.GeminiChatCandidate{{Content: dto.GeminiChatContent{Parts: []dto.GeminiPart{{FileData: &dto.GeminiFileData{MimeType: "image/png", FileUri: "data:image/png;base64," + imageData}}}}}}}
				} else if tc.responseFormat != "openai" {
					response = dto.GeminiChatResponse{Candidates: []dto.GeminiChatCandidate{{Content: dto.GeminiChatContent{Parts: []dto.GeminiPart{
						{Thought: true, InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: imageData}},
						{ThoughtSignature: common.RawMessage(`"final-image-signature"`), InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: imageData}},
					}}}}}
				}
			}
			body, err := common.Marshal(response)
			require.NoError(t, err)
			completion := &service.AsyncImageCompletion{
				Body: body, Usage: &dto.Usage{PromptTokens: 400, CompletionTokens: 4923, TotalTokens: 5323, CompletionTokenDetails: dto.OutputTokenDetails{ReasoningTokens: 2545}}, BillingBody: []byte(`{"n":1}`), UpstreamModel: "frozen-upstream", BillingModel: "frozen-billing",
				Billing: service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.01, QuotaToPreConsume: 5000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}},
			}
			if tc.platform == "gemini" {
				expression := `tier("image", fixed(0.01)) * image_count`
				completion.Billing.Tiered = &billingexpr.BillingSnapshot{BillingMode: billing_setting.BillingModeTieredExpr, ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit, ExprVersion: 1}
			}
			request := service.AsyncImageRequest{
				Platform: tc.platform, Model: "accepted-image", Count: 1, Kind: "image_to_image", Completion: completion,
				Parts:       []service.AsyncImageInputPart{{Type: "image_url", URL: "https://expired.invalid/reference.png"}},
				Native:      map[string]common.RawMessage{"ignored_after_completion": common.RawMessage(`invalid JSON`)},
				Billing:     &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 999}},
				Reservation: &model.AsyncImageBill{FundingSource: "wallet"},
			}
			invalidMapping := "invalid mapping"
			unreachableURL := "http://127.0.0.1:1"
			channel := &model.Channel{Id: 14, Type: channelType, Key: "frozen-key", BaseURL: &unreachableURL, Status: common.ChannelStatusManuallyDisabled, ModelMapping: &invalidMapping}
			if tc.resolutionMapping {
				channel.SetSetting(dto.ChannelSettings{ImageResolutionModelMapping: dto.ImageResolutionModelMapping{"accepted-image": {"1K": "changed-1k-upstream", "2K": "changed-2k-upstream"}}})
				completion.BillingModel = request.Model
			}
			task := model.AsyncImageTask{TaskId: "completion-" + tc.name, UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Group: "default", UpstreamSucceededAt: time.Now().Unix()}
			attemptContext, cancel := context.WithCancel(t.Context())
			cancel()
			dispatches := 0
			output, bill, err := ExecuteAsyncImage(attemptContext, task, request, channel, service.DefaultImageRuntimeConfig(), func() error {
				dispatches++
				return nil
			})
			require.NoError(t, err)
			require.NotNil(t, output)
			require.Len(t, output.Images, 1)
			assert.Equal(t, 2, output.Images[0].Width)
			assert.Equal(t, 3, output.Images[0].Height)
			assert.Equal(t, 5000, bill.Quota, "recovery must use the accepted price, even if current pricing changed")
			var log model.Log
			require.NoError(t, common.UnmarshalJsonStr(bill.LogPayload, &log))
			assert.Equal(t, completion.BillingModel, log.ModelName)
			assert.Equal(t, 400, log.PromptTokens)
			assert.Equal(t, 4923, log.CompletionTokens)
			var other struct {
				ImageCount     int              `json:"image_count"`
				Specifications []map[string]any `json:"image_billing_specifications"`
			}
			require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
			assert.Equal(t, 1, other.ImageCount)
			assert.Len(t, other.Specifications, 1)
			var usage dto.Usage
			require.NoError(t, common.UnmarshalJsonStr(bill.Usage, &usage))
			assert.Equal(t, *completion.Usage, usage, "filtering thought images must preserve upstream token usage")
			if tc.resolutionMapping {
				assert.Equal(t, request.Model, log.ModelName, "resolution aliases must not replace the public billing model")
			}
			assert.Zero(t, dispatches, "accepted output must never generate or poll again")
		})
	}

	service.InitHttpClient()
	for _, tc := range []struct {
		name, imageData string
		valid           bool
	}{
		{name: "oversized_valid_output", imageData: imageData, valid: true},
		{name: "oversized_invalid_output", imageData: base64.StdEncoding.EncodeToString([]byte("not an image"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := map[string]any{
				"candidates": []dto.GeminiChatCandidate{{Content: dto.GeminiChatContent{Parts: []dto.GeminiPart{
					{Thought: true, InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: imageData}},
					{InlineData: &dto.GeminiInlineData{MimeType: "image/png", Data: tc.imageData}},
				}}}},
				"usageMetadata": map[string]int{"promptTokenCount": 1, "candidatesTokenCount": 1, "totalTokenCount": 2},
				"metadata":      "",
			}
			encoded, err := common.Marshal(response)
			require.NoError(t, err)
			response["metadata"] = strings.Repeat("x", (32<<20)+1-len(encoded))
			encoded, err = common.Marshal(response)
			require.NoError(t, err)
			upstreamRequests := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamRequests <- r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(encoded)
			}))
			defer upstream.Close()
			freshUser := model.User{Username: tc.name, AffCode: tc.name, Status: common.UserStatusEnabled, Quota: 1000000}
			require.NoError(t, db.Create(&freshUser).Error)
			freshToken := model.Token{UserId: freshUser.Id, Key: tc.name, Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
			require.NoError(t, db.Create(&freshToken).Error)
			request := service.AsyncImageRequest{
				Platform: "gemini", Dialect: "async", Model: "gemini-image-test", Resolution: "2K", Prompt: "draw", Count: 1,
				Parts:   []service.AsyncImageInputPart{{Type: "text", Text: "draw"}},
				Billing: &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.01, QuotaToPreConsume: 5000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}},
			}
			channel := &model.Channel{Id: 14, Type: constant.ChannelTypeGemini, Key: "synthetic-upstream-key", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled}
			channel.SetSetting(dto.ChannelSettings{ImageResolutionModelMapping: dto.ImageResolutionModelMapping{"gemini-image-test": {"1K": "gemini-image-test-1k", "2K": "gemini-image-test-2k"}}})
			channel.ModelMapping = common.GetPointer(`{"gemini-image-test":"gemini-image-test-2k","gemini-image-test-2k":"gemini-image-test-2k"}`)
			task := model.AsyncImageTask{TaskId: tc.name, UserId: freshUser.Id, TokenId: freshToken.Id, ChannelId: channel.Id, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "oversized-worker", LeaseExpiresAt: time.Now().Unix() + 120}
			requestBytes, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = service.EncryptImagePayload(requestBytes, "task:"+task.TaskId)
			require.NoError(t, err)
			channelBytes, err := common.Marshal(channel)
			require.NoError(t, err)
			task.SelectedChannelCipher, err = service.EncryptImagePayload(channelBytes, "image-channel:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Create(&task).Error)
			output, bill, err := ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), func() error {
				return model.MarkAsyncImageDispatched(t.Context(), task, channel.Id)
			})
			if tc.valid {
				require.NoError(t, err)
				require.NotNil(t, output)
				require.Len(t, output.Images, 1)
				assert.Equal(t, 2, output.Images[0].Width)
				assert.Equal(t, 5000, bill.Quota, "large metadata must not prevent a valid current invocation from finishing")
				var log model.Log
				require.NoError(t, common.UnmarshalJsonStr(bill.LogPayload, &log))
				assert.Equal(t, request.Model, log.ModelName, "the resolution-specific upstream name must not change the public billing model")
				var other map[string]any
				require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
				assert.Equal(t, "gemini-image-test-2k", other["upstream_model_name"])
			} else {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.True(t, failure.ExecutionUnknown, "unsaved output cannot authorize a second generation")
				assert.Equal(t, 608, failure.Code)
				assert.Nil(t, output)
			}
			assert.Contains(t, <-upstreamRequests, "/models/gemini-image-test-2k:")
			assert.Empty(t, upstreamRequests)
			var stored model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
			assert.Zero(t, stored.UpstreamSucceededAt)
			assert.Equal(t, task.RequestCipher, stored.RequestCipher, "oversized checkpoints must not overwrite the original request")
		})
	}
}

func TestOpenAIAsyncImageAnimationParameters(t *testing.T) {
	for _, tc := range []struct {
		name, model, path, fields, expected string
		multipart                           bool
	}{
		{"default PNG", "gpt-image-2.6-flare", "generations_async", `{}`, `{"output_format":"png"}`, false},
		{"GIF defaults", "gpt-image-2.6-sunburst", "generations_async", `{"output_format":"gif"}`, `{"output_format":"gif","frame_count":9,"frame_duration_ms":200}`, false},
		{"GIF minimum", "gpt-image-2.6-flare", "edits_async", `{"output_format":"gif","frame_count":2,"frame_duration_ms":20}`, `{"output_format":"gif","frame_count":2,"frame_duration_ms":20}`, true},
		{"GIF maximum", "gpt-image-2.6-sunburst", "generations_oa", `{"output_format":"gif","frame_count":16,"frame_duration_ms":2000}`, `{"output_format":"gif","frame_count":16,"frame_duration_ms":2000}`, true},
		{"GIF independent count default", "gpt-image-2.6-flare", "generations_oa", `{"output_format":"gif","frame_duration_ms":50}`, `{"output_format":"gif","frame_count":9,"frame_duration_ms":50}`, false},
		{"GIF independent duration default", "gpt-image-2.6-sunburst", "generations_oa", `{"output_format":"gif","frame_count":15}`, `{"output_format":"gif","frame_count":15,"frame_duration_ms":200}`, true},
		{"SVG", "gpt-image-2.6-flare", "edits_async", `{"output_format":"svg"}`, `{"output_format":"svg"}`, false},
		{"WebP", "gpt-image-2.6-sunburst", "generations_async", `{"output_format":"webp"}`, `{"output_format":"webp"}`, false},
		{"JPEG", "gpt-image-2.6-flare", "generations_async", `{"output_format":"jpeg"}`, `{"output_format":"jpeg"}`, false},
		{"other models keep provider extensions", "gpt-image-2", "generations_async", `{"frame_count":30,"output_format":"provider-native"}`, `{"frame_count":30,"output_format":"provider-native"}`, false},
		{"other models keep omitted fields", "gpt-image-2", "generations_async", `{}`, `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fields map[string]common.RawMessage
			require.NoError(t, common.UnmarshalJsonStr(tc.fields, &fields))
			fields["model"], _ = common.Marshal(tc.model)
			fields["prompt"] = common.RawMessage(`"draw"`)
			if strings.HasPrefix(tc.path, "edits") {
				fields["image_urls"] = common.RawMessage(`["https://example.com/reference.png"]`)
			}
			raw, err := common.Marshal(fields)
			require.NoError(t, err)
			contentType := "application/json"
			if tc.multipart {
				var body bytes.Buffer
				writer := multipart.NewWriter(&body)
				for key, raw := range fields {
					var value string
					if common.Unmarshal(raw, &value) != nil {
						value = string(raw)
					}
					require.NoError(t, writer.WriteField(key, value))
				}
				require.NoError(t, writer.Close())
				raw, contentType = body.Bytes(), writer.FormDataContentType()
			}
			request, err := service.ParseAsyncImageRequest(raw, contentType, "/v1/images/"+tc.path, service.DefaultImageRuntimeConfig())
			require.NoError(t, err)
			actual := make(map[string]common.RawMessage)
			for _, key := range []string{"output_format", "frame_count", "frame_duration_ms"} {
				if value, present := request.Native[key]; present {
					actual[key] = value
				}
			}
			encoded, err := common.Marshal(actual)
			require.NoError(t, err)
			assert.JSONEq(t, tc.expected, string(encoded))
			if tc.model != "gpt-image-2" {
				require.NoError(t, validateMixedImageChannelRequest(model.Channel{Type: constant.ChannelTypeOpenAI}, request))
				mapping, err := common.Marshal(map[string]string{tc.model: tc.model + "-upstream"})
				require.NoError(t, err)
				require.NoError(t, validateMixedImageChannelRequest(model.Channel{Type: constant.ChannelTypeOpenAI, ModelMapping: common.GetPointer(string(mapping))}, request), "upstream aliases must preserve the public image parameter contract")
				mapping, err = common.Marshal(map[string]string{"public-image": tc.model})
				require.NoError(t, err)
				request.Model = "public-image"
				require.NoError(t, validateMixedImageChannelRequest(model.Channel{Type: constant.ChannelTypeOpenAI, ModelMapping: common.GetPointer(string(mapping))}, request), "public aliases must retain the upstream model capability")
			}
		})
	}
	for _, tc := range []struct{ name, fields, errorField string }{
		{"unknown format", `"output_format":"bmp"`, "output_format"},
		{"empty format", `"output_format":""`, "output_format"},
		{"null format", `"output_format":null`, "output_format"},
		{"wrong format type", `"output_format":3`, "output_format"},
		{"count requires GIF", `"frame_count":9`, "frame_count"},
		{"duration requires GIF", `"output_format":"svg","frame_duration_ms":200`, "frame_duration_ms"},
		{"count zero", `"output_format":"gif","frame_count":0`, "frame_count"},
		{"count below minimum", `"output_format":"gif","frame_count":1`, "frame_count"},
		{"count above maximum", `"output_format":"gif","frame_count":17`, "frame_count"},
		{"negative count", `"output_format":"gif","frame_count":-1`, "frame_count"},
		{"fraction count", `"output_format":"gif","frame_count":9.5`, "frame_count"},
		{"string count", `"output_format":"gif","frame_count":"9"`, "frame_count"},
		{"null count", `"output_format":"gif","frame_count":null`, "frame_count"},
		{"boolean count", `"output_format":"gif","frame_count":true`, "frame_count"},
		{"overflow count", `"output_format":"gif","frame_count":18446744073709551615`, "frame_count"},
		{"duration below minimum", `"output_format":"gif","frame_duration_ms":19`, "frame_duration_ms"},
		{"duration above maximum", `"output_format":"gif","frame_duration_ms":2001`, "frame_duration_ms"},
		{"fraction duration", `"output_format":"gif","frame_duration_ms":200.5`, "frame_duration_ms"},
		{"null duration", `"output_format":"gif","frame_duration_ms":null`, "frame_duration_ms"},
		{"string duration", `"output_format":"gif","frame_duration_ms":"200"`, "frame_duration_ms"},
		{"overflow duration", `"output_format":"gif","frame_duration_ms":18446744073709551615`, "frame_duration_ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"model":"gpt-image-2.6-flare","prompt":"draw",` + tc.fields + `}`)
			_, err := service.ParseAsyncImageRequest(raw, "application/json", "/v1/images/generations_async", service.DefaultImageRuntimeConfig())
			require.ErrorContains(t, err, tc.errorField)
			var fields map[string]common.RawMessage
			require.NoError(t, common.Unmarshal(raw, &fields))
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			for key, value := range fields {
				text := string(value)
				if key == "model" || key == "prompt" || key == "output_format" {
					_ = common.Unmarshal(value, &text)
				}
				require.NoError(t, writer.WriteField(key, text))
			}
			require.NoError(t, writer.Close())
			_, err = service.ParseAsyncImageRequest(body.Bytes(), writer.FormDataContentType(), "/v1/images/generations_oa", service.DefaultImageRuntimeConfig())
			require.ErrorContains(t, err, tc.errorField)
		})
	}
}

func TestOpenAIAsyncImageOutboundParameters(t *testing.T) {
	previousDB, previousCount, previousRedis := model.DB, constant.CountToken, common.RedisEnabled
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "openai-outbound.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.RedisEnabled = db, false, false
	t.Cleanup(func() {
		model.DB, constant.CountToken, common.RedisEnabled = previousDB, previousCount, previousRedis
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.ImageInputAlias{}))
	user := model.User{Username: "openai-outbound-user", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "openai-outbound-token", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)
	service.InitHttpClient()

	const referenceURL = "https://example.com/reference%20image.png?sig=synthetic%2Fsignature%2Bvalue&part=1"
	const maskURL = "https://example.com/mask.png?sig=synthetic%3Dmask"
	var pngImage, jpegImage bytes.Buffer
	require.NoError(t, png.Encode(&pngImage, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	require.NoError(t, jpeg.Encode(&jpegImage, image.NewRGBA(image.Rect(0, 0, 2, 3)), nil))
	for _, tc := range []struct {
		name, path, referenceField string
		imageModel                 string
		imageFields                map[string]any
		expectedImageFields        map[string]string
		providerStatus, requestID  string
		secrets                    []string
		channelReferenceLimit      int64
		localReferenceRejected     bool
		unreadableResponse         bool
		maxReferences              int
		referenceRetryCount        int
		status, failureCode        int
		responseMessage            string
		responseJSON               string
		providerCode               string
		statusMapping              string
		fileFormat                 string
		passThrough                bool
		geometry                   bool
		official                   bool
		defaultBaseURL             bool
		volcengine                 bool
		xai                        bool
		newapi                     bool
		synchronousRetry           bool
		submissionRejected         bool
		resolutionMapping          bool
		resolution                 string
		parameterOverride          string
		modelConflict              bool
		templateBody               map[string]any
		expectedTemplate           string
	}{
		{name: "gif_json_defaults", path: "/v1/images/generations_async", referenceField: "images", imageModel: "gpt-image-2.6-flare", imageFields: map[string]any{"output_format": "gif"}, expectedImageFields: map[string]string{"output_format": `"gif"`, "frame_count": "9", "frame_duration_ms": "200"}},
		{name: "gif_json_explicit", path: "/v1/images/edits_async", referenceField: "images", imageModel: "gpt-image-2.6-sunburst", imageFields: map[string]any{"output_format": "gif", "frame_count": 15, "frame_duration_ms": 2000}, expectedImageFields: map[string]string{"output_format": `"gif"`, "frame_count": "15", "frame_duration_ms": "2000"}},
		{name: "gif_legacy_multipart", path: "/v1/images/edits_oa", fileFormat: "png", imageModel: "gpt-image-2.6-flare", imageFields: map[string]any{"output_format": "gif", "frame_count": 2, "frame_duration_ms": 20}, expectedImageFields: map[string]string{"output_format": `"gif"`, "frame_count": "2", "frame_duration_ms": "20"}},
		{name: "gif_multipart_passthrough", path: "/v1/images/edits_async", fileFormat: "png", passThrough: true, imageModel: "gpt-image-2.6-sunburst", imageFields: map[string]any{"output_format": "gif"}, expectedImageFields: map[string]string{"output_format": `"gif"`, "frame_count": "9", "frame_duration_ms": "200"}},
		{name: "svg_json_passthrough", path: "/v1/images/edits_async", referenceField: "images", passThrough: true, imageModel: "gpt-image-2.6-flare", imageFields: map[string]any{"output_format": "svg"}, expectedImageFields: map[string]string{"output_format": `"svg"`}},
		{name: "png_legacy_default", path: "/v1/images/generations_oa", referenceField: "images", imageModel: "gpt-image-2.6-sunburst", expectedImageFields: map[string]string{"output_format": `"png"`}},
		{name: "official_json_edit_geometry", path: "/v1/images/generations_async", referenceField: "images", geometry: true, official: true},
		{name: "official_multipart_edit_geometry", path: "/v1/images/edits_async", fileFormat: "png", geometry: true, official: true, defaultBaseURL: true},
		{name: "compatible_json_edit_geometry", path: "/v1/images/generations_async", referenceField: "images", geometry: true},
		{name: "compatible_multipart_edit_geometry", path: "/v1/images/edits_async", fileFormat: "png", geometry: true},
		{name: "volcengine_edits_json", path: "/v1/images/edits_async", referenceField: "image", volcengine: true},
		{name: "volcengine_edits_json_passthrough", path: "/v1/images/edits_async", referenceField: "image", volcengine: true, passThrough: true},
		{name: "volcengine_edits_uploaded_reference", path: "/v1/images/edits_async", fileFormat: "png", volcengine: true},
		{name: "volcengine_generations_reference", path: "/v1/images/generations_async", referenceField: "image_urls", volcengine: true},
		{name: "resolution_mapping_json", path: "/v1/images/edits_async", referenceField: "images", resolutionMapping: true},
		{name: "resolution_mapping_json_passthrough", path: "/v1/images/edits_async", referenceField: "images", resolutionMapping: true, passThrough: true},
		{name: "resolution_mapping_2k_json_passthrough", path: "/v1/images/edits_async", referenceField: "images", resolutionMapping: true, resolution: "2K", passThrough: true},
		{name: "resolution_mapping_multipart_passthrough", path: "/v1/images/edits_async", fileFormat: "jpeg", resolutionMapping: true, passThrough: true},
		{name: "resolution_mapping_rejects_model_override", path: "/v1/images/edits_async", referenceField: "images", resolutionMapping: true, parameterOverride: `{"model":"other-model"}`, modelConflict: true},
		{name: "resolution_mapping_rejects_model_deletion", path: "/v1/images/edits_async", referenceField: "images", resolutionMapping: true, parameterOverride: `{"operations":[{"path":"model","mode":"delete"}]}`, modelConflict: true},
		{name: "resolution_mapping_rejects_template_alias", path: "/v1/images/edits_async", referenceField: "images", resolutionMapping: true, templateBody: map[string]any{"model": "{request.model}", "n": "{request.n}"}, modelConflict: true},
		{name: "resolution_mapping_template_model", path: "/v1/images/edits_async", referenceField: "images", resolutionMapping: true, templateBody: map[string]any{"model": "{upstream_model}", "n": "{request.n}"}, expectedTemplate: `{"model":"gpt-image-2","n":1}`},
		{name: "resolution_mapping_template_custom_field", path: "/v1/images/edits_async", referenceField: "images", resolutionMapping: true, templateBody: map[string]any{"provider_model": "{upstream_model}", "n": "{request.n}"}, expectedTemplate: `{"provider_model":"gpt-image-2","n":1}`},
		{name: "xai_normalized_geometry", path: "/v1/images/generations_async", referenceField: "images", xai: true},
		{name: "xai_provider_diagnostic", path: "/v1/images/generations_async", referenceField: "images", xai: true, status: http.StatusBadRequest, failureCode: 610, responseMessage: "unknown provider for model grok-imagine-image-2.0"},
		{name: "edits_oa", path: "/v1/images/edits_oa", referenceField: "image_urls"},
		{name: "edits_async", path: "/v1/images/edits_async", referenceField: "image"},
		{name: "generations_oa_with_reference", path: "/v1/images/generations_oa", referenceField: "images"},
		{name: "generations_async_with_reference", path: "/v1/images/generations_async", referenceField: "images"},
		{name: "channel_switch_keeps_original_reference_after_retry", path: "/v1/images/generations_async", referenceField: "images", referenceRetryCount: 1},
		{name: "edits_oa_body_passthrough", path: "/v1/images/edits_oa", referenceField: "images", passThrough: true},
		{name: "edits_async_body_passthrough", path: "/v1/images/edits_async", referenceField: "image", passThrough: true},
		{name: "edits_async_multipart_png", path: "/v1/images/edits_async", fileFormat: "png"},
		{name: "edits_async_multipart_jpeg", path: "/v1/images/edits_async", fileFormat: "jpeg"},
		{name: "edits_async_multipart_jpeg_body_passthrough", path: "/v1/images/edits_async", fileFormat: "jpeg", passThrough: true},
		{name: "edits_oa_multipart_png", path: "/v1/images/edits_oa", fileFormat: "png"},
		{name: "multipart_mask_does_not_count_as_reference", path: "/v1/images/edits_async", fileFormat: "png", maxReferences: 1},
		{name: "channel_reference_limit_before_dispatch", path: "/v1/images/edits_async", fileFormat: "png", channelReferenceLimit: 8, localReferenceRejected: true},
		{name: "channel_reference_limit_keeps_remote_provider_reason", path: "/v1/images/edits_async", referenceField: "images", channelReferenceLimit: 8, status: http.StatusBadRequest, failureCode: 604, responseMessage: "参考image上传失败：参考图过大（25.4MB，上限 20MB）"},
		{name: "accepted_response_parse_failure_keeps_request_id", path: "/v1/images/edits_async", referenceField: "images", status: http.StatusOK, unreadableResponse: true},
		{name: "reference_fetch_diagnostics", path: "/v1/images/edits_async", referenceField: "images", status: http.StatusBadRequest, failureCode: 602, providerCode: "image_fetch_failed", responseMessage: "image_url fetch failed for https://example.com/private.png?token=secret-url; authorization=Bearer secret-bearer api_key=secret-key"},
		{name: "upstream_service_diagnostics", path: "/v1/images/edits_async", referenceField: "images", status: http.StatusBadGateway, failureCode: 606, providerCode: "overloaded", responseMessage: "upstream image worker unavailable"},
		{name: "synchronous_gateway_failure_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 502, failureCode: 606, providerCode: "upstream_request_failed", responseMessage: "The upstream image service could not complete the image request. Please retry shortly."},
		{name: "synchronous_service_timeout_response_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 502, failureCode: 606, providerCode: "bad_response_body", responseMessage: "service timeout, please try again later."},
		{name: "asynchronous_service_timeout_response_stays_unknown", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 502, failureCode: 608, providerCode: "bad_response_body", responseMessage: "service timeout, please try again later.", templateBody: map[string]any{"model": "{upstream_model}", "n": "{request.n}"}, expectedTemplate: `{"model":"gpt-image-2","n":1}`},
		{name: "service_timeout_response_with_receipt_stays_unknown", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 502, failureCode: 608, providerCode: "bad_response_body", responseMessage: "service timeout, please try again later.", responseJSON: `{"error":{"code":"bad_response_body","type":"invalid_request_error","message":"service timeout, please try again later.","metadata":{"task_id":"accepted-job"}}}`},
		{name: "service_timeout_response_with_output_stays_unknown", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 502, failureCode: 608, providerCode: "bad_response_body", responseMessage: "service timeout, please try again later.", responseJSON: `{"error":{"code":"bad_response_body","type":"invalid_request_error","message":"service timeout, please try again later."},"data":[{"url":"https://result.example/image.png"}]}`},
		{name: "synchronous_gateway_failure_with_metadata_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 502, failureCode: 606, providerCode: "upstream_request_failed", responseMessage: "image worker unavailable", responseJSON: `{"success":false,"code":502,"status":"error","data":null,"error":{"code":"upstream_request_failed","type":"new_api_error","message":"image worker unavailable","metadata":{"trace_id":"provider-trace","retryable":true}}}`},
		{name: "synchronous_gateway_error_type_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 502, failureCode: 606, providerCode: "upstream_request_failed", responseMessage: "image worker unavailable", responseJSON: `{"error":{"type":"upstream_request_failed","message":"image worker unavailable"}}`},
		{name: "synchronous_quota_rejection_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 503, failureCode: 606, providerCode: "upstream_quota_unavailable", responseMessage: "The selected upstream image service has no available quota. Please retry shortly."},
		{name: "synchronous_capacity_refusal_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 400, failureCode: 603, providerCode: "400", responseMessage: "排队等待可用账户槽位超时，当前并发已满"},
		{name: "synchronous_processing_refusal_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 400, failureCode: 606, responseMessage: "请求处理失败，请提供请求 ID 联系支持"},
		{name: "synchronous_service_error_refusal_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 400, failureCode: 606, providerCode: "invalid_request", responseMessage: "service error, please try again later."},
		{name: "asynchronous_service_error_creation_refusal_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, submissionRejected: true, status: 400, failureCode: 606, providerCode: "invalid_request", responseMessage: "service error, please try again later.", templateBody: map[string]any{"model": "{upstream_model}", "n": "{request.n}"}, expectedTemplate: `{"model":"gpt-image-2","n":1}`},
		{name: "service_error_refusal_with_input_conflict_does_not_retry", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 400, failureCode: 604, providerCode: "invalid_request", responseMessage: "service error, please try again later.", responseJSON: `{"error":{"code":"invalid_request","type":"invalid_request_error","message":"service error, please try again later.","param":"n"}}`},
		{name: "asynchronous_capacity_creation_refusal_retries", path: "/v1/images/edits_async", referenceField: "images", newapi: true, submissionRejected: true, status: 400, failureCode: 603, responseMessage: "Account slots unavailable", templateBody: map[string]any{"model": "{upstream_model}", "n": "{request.n}"}, expectedTemplate: `{"model":"gpt-image-2","n":1}`},
		{name: "capacity_refusal_with_receipt_does_not_retry", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 400, failureCode: 610, responseMessage: "Upstream capacity is full", responseJSON: `{"error":{"type":"invalid_request_error","message":"Upstream capacity is full","metadata":{"task_id":"accepted-job"}}}`},
		{name: "synchronous_quota_semantics_and_metadata_retry", path: "/v1/images/edits_async", referenceField: "images", newapi: true, synchronousRetry: true, status: 503, failureCode: 606, providerCode: "quota_exhausted", responseMessage: "额度已经用尽，请稍后再试", responseJSON: `{"status_code":503,"retryable":true,"documentation_url":"https://docs.example/errors#quota","error":{"code":"quota_exhausted","type":"insufficient_quota","message":"额度已经用尽，请稍后再试","metadata":{"source":{"code":"insufficient_credits","http_status":503}}}}`},
		{name: "quota_rejection_with_receipt_stays_unknown", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 503, failureCode: 606, providerCode: "upstream_quota_unavailable", responseMessage: "No available quota", responseJSON: `{"error":{"code":"upstream_quota_unavailable","message":"No available quota","metadata":{"task_id":"accepted-job"}}}`},
		{name: "asynchronous_quota_rejection_keeps_acceptance_boundary", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 503, failureCode: 606, providerCode: "upstream_quota_unavailable", responseMessage: "No available quota", templateBody: map[string]any{"model": "{upstream_model}", "n": "{request.n}"}, expectedTemplate: `{"model":"gpt-image-2","n":1}`},
		{name: "gateway_metadata_with_accepted_job_stays_unknown", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 502, failureCode: 606, providerCode: "upstream_request_failed", responseMessage: "image worker unavailable", responseJSON: `{"error":{"code":"upstream_request_failed","message":"image worker unavailable","metadata":{"task_id":"accepted-job"}}}`},
		{name: "gateway_metadata_with_output_stays_unknown", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 502, failureCode: 606, providerCode: "upstream_request_failed", responseMessage: "image worker unavailable", responseJSON: `{"error":{"code":"upstream_request_failed","message":"image worker unavailable","metadata":{"result":{"url":"https://result.example/image.png"}}}}`},
		{name: "asynchronous_gateway_failure_keeps_acceptance_boundary", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 502, failureCode: 606, providerCode: "upstream_request_failed", responseMessage: "The upstream image service could not complete the image request. Please retry shortly.", templateBody: map[string]any{"model": "{upstream_model}", "n": "{request.n}"}, expectedTemplate: `{"model":"gpt-image-2","n":1}`},
		{name: "asynchronous_gateway_metadata_keeps_acceptance_boundary", path: "/v1/images/edits_async", referenceField: "images", newapi: true, status: 502, failureCode: 606, providerCode: "upstream_request_failed", responseMessage: "image worker unavailable", responseJSON: `{"success":false,"data":null,"error":{"type":"upstream_request_failed","message":"image worker unavailable","metadata":{"trace_id":"provider-trace"}}}`, templateBody: map[string]any{"model": "{upstream_model}", "n": "{request.n}"}, expectedTemplate: `{"model":"gpt-image-2","n":1}`},
		{name: "mapped_status_keeps_original_diagnostic", path: "/v1/images/edits_async", referenceField: "images", status: http.StatusBadGateway, failureCode: 605, providerCode: "overloaded", responseMessage: "upstream image worker unavailable", statusMapping: `{"502":"429"}`},
		{name: "mapped_status_not_overridden_by_generic_error_type", path: "/v1/images/edits_async", referenceField: "images", status: http.StatusBadRequest, failureCode: 605, responseMessage: "please retry later", statusMapping: `{"400":"429"}`},
		{name: "server_status_not_overridden_by_generic_error_type", path: "/v1/images/edits_async", referenceField: "images", status: http.StatusBadGateway, failureCode: 606, responseMessage: "please retry later"},
		{
			name: "credential_diagnostics_redact_all_provider_fields", path: "/v1/images/edits_async", referenceField: "images", status: http.StatusUnauthorized, failureCode: 610,
			responseMessage: "Incorrect API key provided: sk-proj-SYNTHETIC123456789NOTAREALKEY",
			providerCode:    "https://example.com/private-code?signature=SYNTHETIC-CODE-SECRET",
			providerStatus:  "sk-proj-SYNTHETICSTATUS123456789NOTAREALKEY",
			requestID:       "https://example.com/private-request?signature=SYNTHETIC-REQUEST-SECRET sk-proj-SYNTHETICREQUEST123456789NOTAREALKEY",
			secrets: []string{
				"sk-proj-SYNTHETIC123456789NOTAREALKEY", "SYNTHETIC-CODE-SECRET", "sk-proj-SYNTHETICSTATUS123456789NOTAREALKEY",
				"SYNTHETIC-REQUEST-SECRET", "sk-proj-SYNTHETICREQUEST123456789NOTAREALKEY", "https://example.com/private-code", "https://example.com/private-request",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type recordedRequest struct {
				method, path, contentType, authorization, marker string
				body                                             []byte
			}
			received := make(chan recordedRequest, 1)
			responseStatus := tc.status
			if responseStatus == 0 {
				responseStatus = http.StatusBadRequest
			}
			responseMessage := tc.responseMessage
			if responseMessage == "" {
				responseMessage = "synthetic request capture complete"
			}
			providerError := map[string]string{"message": responseMessage, "type": "invalid_request_error"}
			if tc.providerCode != "" {
				providerError["code"] = tc.providerCode
			}
			if tc.providerStatus != "" {
				providerError["status"] = tc.providerStatus
			}
			requestID := tc.requestID
			if requestID == "" {
				requestID = "synthetic-upstream-request"
			}
			responseBody, err := common.Marshal(map[string]any{"error": providerError})
			require.NoError(t, err)
			if tc.responseJSON != "" {
				responseBody = []byte(tc.responseJSON)
			}
			if tc.unreadableResponse {
				responseBody = []byte(`{"data":[`)
			}
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, readErr := io.ReadAll(r.Body)
				if !assert.NoError(t, readErr) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				received <- recordedRequest{r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), r.Header.Get("Authorization"), r.Header.Get("X-Image-Probe"), body}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-Id", requestID)
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(responseStatus)
				_, _ = w.Write(responseBody)
			}))
			if tc.official {
				upstream.StartTLS()
				address := upstream.Listener.Addr().(*net.TCPAddr)
				transport := upstream.Client().Transport.(*http.Transport).Clone()
				transport.Proxy = nil
				transport.TLSClientConfig.ServerName = address.IP.String()
				transport.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
					assert.Equal(t, "api.openai.com:443", target)
					return new(net.Dialer).DialContext(ctx, network, address.String())
				}
				client := service.GetHttpClient()
				originalTransport := client.Transport
				client.Transport = transport
				t.Cleanup(func() {
					client.Transport = originalTransport
					transport.CloseIdleConnections()
				})
			} else {
				upstream.Start()
			}
			defer upstream.Close()
			baseURL := upstream.URL
			if tc.official {
				baseURL = "https://api.openai.com"
				if tc.defaultBaseURL {
					baseURL = ""
				}
			}
			mapping := `{"image-alias":"gpt-image-2"}`
			parameters := `{"quality":"low","vendor_override":true}`
			if tc.parameterOverride != "" {
				parameters = tc.parameterOverride
			}
			headers := `{"X-Image-Probe":"synthetic"}`
			channel := &model.Channel{Id: 1, Key: "synthetic-upstream-key", BaseURL: &baseURL, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Models: "image-alias", Group: "default", ModelMapping: &mapping, ParamOverride: &parameters, HeaderOverride: &headers}
			if tc.newapi {
				channel.Type = constant.ChannelTypeNewAPI
			}
			if tc.xai {
				channel.Type = constant.ChannelTypeXai
				mapping = `{"image-alias":"grok-imagine-image-quality"}`
				channel.ParamOverride = nil
			}
			if tc.volcengine {
				channel.Type = constant.ChannelTypeVolcEngine
				mapping = `{"image-alias":"doubao-seedream-5-0-pro-260628"}`
			}
			channel.StatusCodeMapping = &tc.statusMapping
			channelSettings := dto.ChannelSettings{PassThroughBodyEnabled: tc.passThrough}
			if tc.referenceRetryCount > 0 {
				channelSettings.ImageReferenceTransportMode = "passthrough"
			}
			if tc.resolutionMapping {
				channelSettings.ImageResolutionModelMapping = dto.ImageResolutionModelMapping{"image-alias": {"1K": "gpt-image-2", "2K": "gpt-image-2-2k"}}
				mapping = `{"image-alias":"gpt-image-2","gpt-image-2":"gpt-image-2"}`
				if tc.resolution == "2K" {
					mapping = `{"image-alias":"gpt-image-2-2k","gpt-image-2-2k":"gpt-image-2-2k"}`
				}
			}
			if tc.channelReferenceLimit > 0 {
				channelSettings.ImageMaxReferenceBytes = &tc.channelReferenceLimit
			}
			channel.SetSetting(channelSettings)
			if tc.templateBody != nil {
				var config dto.UpstreamAsyncConfig
				require.NoError(t, common.UnmarshalJsonStr(`{"profiles":[{"id":"resolution-template","media_type":"image","models":["gpt-image-2"],"operations":["edit"],"submit":{"task_id_path":"id","request":{"method":"POST","path":"/v1/images/edits","headers":{"Authorization":"Bearer {api_key}"}}},"poll":{"request":{"method":"GET","path":"/tasks/{task_id}"},"response":{"status_path":"status","status_values":{"succeeded":["done"],"failed":["failed"]},"result_path":"urls"}}}]}`, &config))
				config.Profiles[0].Submit.Request.Body = tc.templateBody
				require.NoError(t, config.Validate())
				channel.SetOtherSettings(dto.ChannelOtherSettings{UpstreamAsync: &config})
			}
			body := map[string]any{
				"model": "image-alias", "prompt": "draw a river", "n": 1,
				"size": "1024x1024", "quality": "high", "response_format": "b64_json",
				"mask":      map[string]string{"image_url": maskURL},
				"watermark": false, "seed": 0, "custom_toggle": false,
				"vendor_options": map[string]any{"strength": 0, "enabled": false},
			}
			if tc.imageModel != "" {
				body["model"] = tc.imageModel
				maps.Copy(body, tc.imageFields)
			}
			if tc.resolution == "2K" {
				body["size"] = "2048x2048"
			}
			geometry := map[string]string{"resolution": "2K", "aspect_ratio": "16:9", "ratio": "16:9"}
			if tc.geometry {
				delete(body, "size")
				for field, value := range geometry {
					body[field] = value
				}
			}
			if tc.xai {
				delete(body, "mask")
				body["resolution"], body["aspect_ratio"], body["size"] = "2K", "16:9", "2048x1152"
			}
			if tc.volcengine {
				delete(body, "mask")
				body["size"] = "1.5K"
			}
			if tc.referenceField == "images" {
				body[tc.referenceField] = []map[string]string{{"image_url": referenceURL}}
			} else if tc.referenceField != "" {
				body[tc.referenceField] = []string{referenceURL}
			}
			raw, err := common.Marshal(body)
			require.NoError(t, err)
			contentType := "application/json"
			imageBytes, imageFilename := pngImage.Bytes(), "input.png"
			if tc.fileFormat != "" {
				var formBody bytes.Buffer
				form := multipart.NewWriter(&formBody)
				for key, value := range body {
					if key == "mask" {
						continue
					}
					text, ok := value.(string)
					if !ok {
						encoded, err := common.Marshal(value)
						require.NoError(t, err)
						text = string(encoded)
					}
					require.NoError(t, form.WriteField(key, text))
				}
				if tc.fileFormat == "jpeg" {
					imageBytes, imageFilename = jpegImage.Bytes(), "input.jpg"
				}
				part, err := form.CreateFormFile("image", imageFilename)
				require.NoError(t, err)
				_, err = part.Write(imageBytes)
				require.NoError(t, err)
				if !tc.volcengine {
					part, err = form.CreateFormFile("mask", "mask.png")
					require.NoError(t, err)
					_, err = part.Write(pngImage.Bytes())
					require.NoError(t, err)
				}
				require.NoError(t, form.Close())
				raw, contentType = formBody.Bytes(), form.FormDataContentType()
			}
			cfg := service.DefaultImageRuntimeConfig()
			cfg.OpenAIReferenceMode = "passthrough"
			if tc.referenceRetryCount > 0 {
				cfg.OpenAIReferenceMode = "passthrough_fallback_local"
			}
			if tc.maxReferences > 0 {
				cfg.MaxReferences = tc.maxReferences
			}
			request, err := service.ParseAsyncImageRequest(raw, contentType, tc.path, cfg)
			require.NoError(t, err)
			if tc.geometry {
				require.Equal(t, "2048x1152", request.Size)
				body["size"] = "2048x1152"
			}
			request.Billing = &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.01, QuotaToPreConsume: 5000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}
			persisted, err := common.Marshal(request)
			require.NoError(t, err)
			request = service.AsyncImageRequest{}
			require.NoError(t, common.Unmarshal(persisted, &request))
			task := model.AsyncImageTask{TaskId: "openai-outbound-" + tc.name, UserId: user.Id, TokenId: token.Id, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120, ReferenceRetryCount: tc.referenceRetryCount}
			require.NoError(t, db.Create(&task).Error)
			dispatches := 0
			_, _, err = ExecuteAsyncImage(t.Context(), task, request, channel, cfg, func() error {
				dispatches++
				return model.MarkAsyncImageDispatched(t.Context(), task, channel.Id)
			})
			require.Error(t, err)
			if tc.modelConflict {
				assert.ErrorContains(t, err, "outbound image model conflicts")
				assert.Zero(t, dispatches, "model conflicts must fail before quota reservation or dispatch")
				assert.Empty(t, received)
				var reservations int64
				require.NoError(t, db.Model(&model.AsyncImageBill{}).Where("task_id = ?", task.TaskId).Count(&reservations).Error)
				assert.Zero(t, reservations)
				return
			}
			if tc.localReferenceRejected {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, 604, failure.Code)
				assert.Contains(t, failure.Message, "Reference image 1:")
				assert.Contains(t, failure.Message, "reference image limit: 8 bytes")
				assert.Zero(t, dispatches, "a known oversized reference must be rejected before quota reservation or upstream dispatch")
				assert.Empty(t, received)
				return
			}
			if tc.unreadableResponse {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, 608, failure.Code)
				assert.Equal(t, "upstream_response_invalid", failure.InternalCode)
				assert.Equal(t, http.StatusOK, failure.HTTPStatus, "a response parser error must retain the actual upstream status")
				assert.True(t, failure.ExecutionUnknown)
				assert.Equal(t, requestID, failure.UpstreamRequestID)
				assert.Equal(t, 1, dispatches)
				assert.Len(t, received, 1)
				return
			}
			if tc.failureCode != 0 {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, tc.failureCode, failure.Code)
				assert.Equal(t, tc.synchronousRetry, failure.SynchronousRetryableResponse)
				assert.Equal(t, tc.submissionRejected, failure.SubmissionRejected)
				assert.False(t, failure.UpstreamTerminal)
				assert.Equal(t, tc.status, failure.HTTPStatus, "attempt diagnostics must keep the real upstream status")
				assert.Equal(t, 7*time.Second, failure.RetryAfter)
				if len(tc.secrets) > 0 {
					assert.Contains(t, failure.Message, "Incorrect API key provided:")
					for field, value := range map[string]string{"message": failure.Message, "provider_code": failure.ProviderCode, "provider_status": failure.ProviderStatus, "request_id": failure.UpstreamRequestID} {
						assert.NotEmpty(t, value, "field %s should retain a redacted diagnostic", field)
						for _, secret := range tc.secrets {
							assert.NotContains(t, value, secret, "field %s must not persist provider-echoed credentials or signed URLs", field)
						}
					}
				} else {
					expectedCode := tc.providerCode
					if expectedCode == "" {
						expectedCode = "invalid_request_error"
					}
					assert.Equal(t, expectedCode, failure.ProviderCode)
					assert.Equal(t, requestID, failure.UpstreamRequestID)
				}
				if tc.failureCode == 602 {
					assert.Contains(t, failure.Message, "image_url fetch failed")
					for _, secret := range []string{"secret-url", "secret-bearer", "secret-key", "https://example.com/private.png"} {
						assert.NotContains(t, failure.Message, secret)
					}
				} else if len(tc.secrets) == 0 {
					assert.Equal(t, tc.responseMessage, failure.Message)
				}
			}
			require.Equal(t, 1, dispatches)
			require.Len(t, received, 1)
			record := <-received
			assert.Equal(t, http.MethodPost, record.method)
			if tc.volcengine {
				assert.Equal(t, "/api/v3/images/generations", record.path)
			} else {
				assert.Equal(t, "/v1/images/edits", record.path)
			}
			assert.Equal(t, "Bearer synthetic-upstream-key", record.authorization)
			if tc.expectedTemplate != "" {
				assert.JSONEq(t, tc.expectedTemplate, string(record.body))
				return
			}
			assert.Equal(t, "synthetic", record.marker)
			if tc.volcengine {
				assert.Equal(t, "application/json", record.contentType)
				var outbound struct {
					Model     string   `json:"model"`
					Image     []string `json:"image"`
					Size      string   `json:"size"`
					Seed      *int     `json:"seed"`
					Watermark *bool    `json:"watermark"`
				}
				require.NoError(t, common.Unmarshal(record.body, &outbound))
				assert.Equal(t, "doubao-seedream-5-0-pro-260628", outbound.Model)
				assert.Equal(t, "1.5K", outbound.Size)
				require.Len(t, outbound.Image, 1)
				if tc.fileFormat == "" {
					assert.Equal(t, referenceURL, outbound.Image[0])
				} else {
					assert.Equal(t, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(imageBytes), outbound.Image[0])
				}
				require.NotNil(t, outbound.Seed)
				require.NotNil(t, outbound.Watermark)
				assert.Zero(t, *outbound.Seed)
				assert.False(t, *outbound.Watermark)
				assert.NotContains(t, string(record.body), "sequential_image_generation")
				return
			}
			if tc.xai {
				assert.JSONEq(t, `{"model":"grok-imagine-image-quality","prompt":"draw a river","n":1,"resolution":"2k","aspect_ratio":"16:9","response_format":"b64_json","image":{"url":"`+referenceURL+`","type":"image_url"}}`, string(record.body))
				return
			}
			if tc.fileFormat != "" {
				require.Contains(t, record.contentType, "multipart/form-data", "file uploads must retain their upstream transport format")
				replayed := httptest.NewRequest(http.MethodPost, record.path, bytes.NewReader(record.body))
				replayed.Header.Set("Content-Type", record.contentType)
				require.NoError(t, replayed.ParseMultipartForm(1<<20))
				defer replayed.MultipartForm.RemoveAll()
				imageField, expectedModel := "image", "gpt-image-2"
				if tc.passThrough {
					imageField, expectedModel = "image[]", "image-alias"
				}
				if tc.resolutionMapping {
					expectedModel = "gpt-image-2"
				}
				if tc.imageModel != "" {
					expectedModel = tc.imageModel
					for _, key := range []string{"output_format", "frame_count", "frame_duration_ms"} {
						value := tc.expectedImageFields[key]
						assert.Equal(t, strings.Trim(value, `"`), replayed.PostForm.Get(key))
					}
				}
				assert.Equal(t, expectedModel, replayed.PostForm.Get("model"))
				assert.Equal(t, "draw a river", replayed.PostForm.Get("prompt"))
				for field, value := range map[string]string{"n": "1", "size": body["size"].(string), "response_format": "b64_json", "watermark": "false", "seed": "0", "custom_toggle": "false"} {
					assert.Equal(t, value, replayed.PostForm.Get(field), "multipart field %s must survive persistence and relay conversion", field)
				}
				if tc.geometry {
					for field, value := range geometry {
						if tc.official {
							assert.NotContains(t, replayed.PostForm, field)
						} else {
							assert.Equal(t, value, replayed.PostForm.Get(field))
						}
					}
				}
				assert.JSONEq(t, `{"strength":0,"enabled":false}`, replayed.PostForm.Get("vendor_options"))
				for _, file := range []struct {
					field, contentType string
					data               []byte
				}{
					{field: imageField, contentType: "image/" + tc.fileFormat, data: imageBytes},
					{field: "mask", contentType: "image/png", data: pngImage.Bytes()},
				} {
					require.Len(t, replayed.MultipartForm.File[file.field], 1)
					header := replayed.MultipartForm.File[file.field][0]
					assert.Equal(t, file.contentType, header.Header.Get("Content-Type"), "field %s must declare its real image encoding", file.field)
					reader, err := header.Open()
					require.NoError(t, err)
					actual, err := io.ReadAll(reader)
					require.NoError(t, err)
					require.NoError(t, reader.Close())
					assert.Equal(t, file.data, actual)
				}
				return
			}
			assert.Equal(t, "application/json", record.contentType)
			var outbound map[string]common.RawMessage
			require.NoError(t, common.Unmarshal(record.body, &outbound))
			expectedModel, expectedQuality := `"gpt-image-2"`, `"low"`
			if tc.passThrough {
				expectedModel, expectedQuality = `"image-alias"`, `"high"`
				assert.NotContains(t, outbound, "vendor_override", "body passthrough bypasses channel parameter overrides")
			} else {
				assert.JSONEq(t, "true", string(outbound["vendor_override"]))
			}
			if tc.resolutionMapping {
				expectedModel = `"gpt-image-2"`
				if tc.resolution == "2K" {
					expectedModel = `"gpt-image-2-2k"`
				}
			}
			if tc.imageModel != "" {
				expectedModel = `"` + tc.imageModel + `"`
				for _, key := range []string{"output_format", "frame_count", "frame_duration_ms"} {
					if value, present := tc.expectedImageFields[key]; present {
						assert.JSONEq(t, value, string(outbound[key]))
					} else {
						assert.NotContains(t, outbound, key)
					}
				}
			}
			assert.JSONEq(t, expectedModel, string(outbound["model"]))
			assert.JSONEq(t, expectedQuality, string(outbound["quality"]))
			for _, key := range []string{"prompt", "n", "size", "response_format", "watermark", "seed", "custom_toggle", "vendor_options", "mask"} {
				encoded, err := common.Marshal(body[key])
				require.NoError(t, err)
				assert.JSONEq(t, string(encoded), string(outbound[key]), "field %s must survive persistence and relay conversion", key)
			}
			if tc.geometry {
				for field, value := range geometry {
					if tc.official {
						assert.NotContains(t, outbound, field)
					} else {
						assert.JSONEq(t, strconv.Quote(value), string(outbound[field]))
					}
				}
			}
			var images []struct {
				URL string `json:"image_url"`
			}
			require.NoError(t, common.Unmarshal(outbound["images"], &images))
			require.Len(t, images, 1)
			assert.Equal(t, referenceURL, images[0].URL, "external signed URL bytes must be preserved")
			assert.NotContains(t, outbound, "image")
			assert.NotContains(t, outbound, "image_urls")
		})
	}
}

func TestSeedreamFinalImageSubmission(t *testing.T) {
	service.InitHttpClient()
	const pro = "doubao-seedream-5-0-pro-260628"
	const flash = "doubao-seedream-5-0-flash-260915"
	const lite = "doubao-seedream-5-0-260128"
	for _, tc := range []struct {
		name, model, size, failure string
		count, references          int
		asynchronous, passThrough  bool
		fields, override           map[string]any
		template                   map[string]any
	}{
		{name: "sync_pro_preserves_native_options", model: pro, references: 3, size: "1.5K"},
		{name: "async_flash_ten_references", model: flash, references: 10, asynchronous: true},
		{name: "lite_group", model: lite, count: 3, size: "3K", asynchronous: true},
		{name: "lite_native_group", model: lite, count: 3, asynchronous: true, fields: map[string]any{"sequential_image_generation": "auto", "sequential_image_generation_options": map[string]any{"max_images": 3}}},
		{name: "lite_maximum_group", model: lite, count: 15, asynchronous: true},
		{name: "lite_reference_group_boundary", model: lite, count: 14, references: 1, asynchronous: true},
		{name: "lite_reference_output_total_limit", model: lite, count: 15, references: 1, asynchronous: true, failure: "must total at most 15"},
		{name: "legacy_45_group", model: "doubao-seedream-4-5-251128", count: 2, asynchronous: true},
		{name: "single_image_passthrough_mapping", model: pro, references: 3, asynchronous: true, passThrough: true},
		{name: "pro_rejects_group", model: pro, count: 2, failure: "supports between 1 and 1"},
		{name: "flash_rejects_disabled_sequential", model: flash, fields: map[string]any{"sequential_image_generation": "disabled"}, failure: "does not support sequential"},
		{name: "pro_rejects_options", model: pro, fields: map[string]any{"sequential_image_generation_options": map[string]any{"max_images": 1}}, failure: "does not support sequential"},
		{name: "pro_rejects_web_search", model: pro, fields: map[string]any{"web_search": true}, failure: "web_search is not supported"},
		{name: "pro_rejects_stream", model: pro, fields: map[string]any{"stream": true}, failure: "stream is not supported"},
		{name: "async_stream_override", model: lite, asynchronous: true, override: map[string]any{"stream": true}, failure: "stream is not supported"},
		{name: "pro_reference_limit", model: pro, references: 11, failure: "at most 10 reference"},
		{name: "lite_reference_limit", model: lite, references: 15, failure: "at most 14 reference"},
		{name: "lite_rejects_sixteen", model: lite, count: 16, failure: "supports between 1 and 15"},
		{name: "negative_count_override", model: lite, override: map[string]any{"n": -1}, failure: "invalid image billing parameters"},
		{name: "huge_count_override", model: lite, override: map[string]any{"n": uint64(18446744073686646784)}, failure: "n must be an integer"},
		{name: "negative_native_quantity", model: lite, fields: map[string]any{"sequential_image_generation_options": map[string]any{"max_images": -1}}, failure: "max_images conflicts"},
		{name: "huge_native_quantity", model: lite, fields: map[string]any{"sequential_image_generation_options": map[string]any{"max_images": uint64(18446744073686646784)}}, failure: "max_images conflicts"},
		{name: "native_quantity_conflict", model: lite, count: 3, fields: map[string]any{"sequential_image_generation_options": map[string]any{"max_images": 4}}, failure: "max_images conflicts"},
		{name: "disabled_group_conflict", model: lite, count: 3, fields: map[string]any{"sequential_image_generation": "disabled"}, failure: "disabled conflicts"},
		{name: "model_override_cannot_bypass_pro", model: pro, override: map[string]any{"model": lite}, failure: "model conflicts"},
		{name: "group_override_cannot_bypass_pro", model: pro, override: map[string]any{"n": 2}, failure: "supports between 1 and 1"},
		{name: "native_options_override_cannot_bypass_pro", model: pro, override: map[string]any{"sequential_image_generation_options": map[string]any{"max_images": 1}}, failure: "does not support sequential"},
		{name: "provider_quantity_conflict", model: pro, fields: map[string]any{"parameters": map[string]any{"n": 2}}, failure: "parameters.n conflicts"},
		{name: "async_layers_are_unsupported", model: pro, asynchronous: true, fields: map[string]any{"layer_decomposition": true}, failure: "layer_decomposition is not supported"},
		{name: "mask_is_unsupported", model: pro, fields: map[string]any{"mask": "https://example.com/mask.png"}, failure: "does not support mask"},
		{name: "passthrough_sequential_is_checked", model: pro, asynchronous: true, passThrough: true, fields: map[string]any{"sequential_image_generation": "disabled"}, failure: "does not support sequential"},
		{name: "submit_template_cannot_add_pro_group_options", model: pro, asynchronous: true, template: map[string]any{"model": pro, "n": 1, "sequential_image_generation_options": map[string]any{"max_images": 1}}, failure: "does not support sequential"},
		{name: "submit_template_cannot_change_model", model: pro, asynchronous: true, template: map[string]any{"model": lite, "n": 1}, failure: "model conflicts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := max(1, tc.count)
			size := tc.size
			if size == "" {
				size = "2K"
			}
			body := map[string]any{"model": "image-alias", "prompt": "draw a river", "n": count, "size": size, "seed": 0, "watermark": false, "vendor_options": map[string]any{"strength": 0, "enabled": false}}
			references := make([]string, tc.references)
			for index := range references {
				references[index] = "https://example.com/reference-" + string(rune('a'+index)) + ".png"
			}
			if len(references) > 0 {
				body["image"] = references
			}
			for name, value := range tc.fields {
				body[name] = value
			}
			encoded, err := common.Marshal(body)
			require.NoError(t, err)
			var request dto.ImageRequest
			require.NoError(t, common.Unmarshal(encoded, &request))
			var outbound map[string]common.RawMessage
			calls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				assert.Equal(t, "/api/v3/images/generations", r.URL.Path)
				assert.Equal(t, "Bearer synthetic-seedream-key", r.Header.Get("Authorization"))
				assert.NoError(t, common.DecodeJson(r.Body, &outbound))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"synthetic request capture complete","type":"invalid_request_error"}}`)
			}))
			t.Cleanup(upstream.Close)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewReader(encoded))
			c.Request.Header.Set("Content-Type", "application/json")
			storage, err := common.CreateBodyStorage(encoded)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, storage.Close()) })
			c.Set(common.KeyBodyStorage, storage)
			mapping, err := common.Marshal(map[string]string{"image-alias": "mapped-image", "mapped-image": tc.model})
			require.NoError(t, err)
			c.Set("model_mapping", string(mapping))
			c.Set("async_image_execution", tc.asynchronous)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeVolcEngine)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyChannelKey, "synthetic-seedream-key")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "image-alias")
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passThrough})
			if tc.template != nil {
				var config dto.UpstreamAsyncConfig
				require.NoError(t, common.UnmarshalJsonStr(`{"profiles":[{"id":"seedream-template","media_type":"image","operations":["generate"],"submit":{"task_id_path":"id","request":{"method":"POST","path":"/api/v3/images/generations"}},"poll":{"request":{"method":"GET","path":"/tasks/{task_id}"},"response":{"status_path":"status","status_values":{"succeeded":["done"],"failed":["failed"]},"result_path":"urls"}}}]}`, &config))
				config.Profiles[0].Models = []string{tc.model}
				template, err := common.Marshal(tc.template)
				require.NoError(t, err)
				require.NoError(t, common.Unmarshal(template, &config.Profiles[0].Submit.Request.Body))
				require.NoError(t, config.Validate())
				common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{UpstreamAsync: &config})
			}
			if tc.override != nil {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, tc.override)
			}
			info := &relaycommon.RelayInfo{Request: &request, OriginModelName: "image-alias", RelayMode: relayconstant.RelayModeImagesGenerations, PriceData: types.PriceData{UsePrice: true, ModelPrice: 0.01, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}
			dispatches := 0
			_, apiErr := ExecuteImageRequest(c, info, false, func() error { dispatches++; return nil })
			require.NotNil(t, apiErr)
			if tc.failure != "" {
				assert.ErrorContains(t, apiErr, tc.failure)
				assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				assert.Zero(t, calls)
				assert.Zero(t, dispatches, "invalid provider parameters must fail before quota reservation or dispatch")
				return
			}
			assert.Equal(t, 1, calls)
			assert.Equal(t, 1, dispatches)
			assert.Equal(t, count, info.ImageRequestCount)
			assert.Equal(t, common.QuotaRound(0.01*common.QuotaPerUnit*float64(count)), info.PriceData.QuotaToPreConsume)
			assert.JSONEq(t, `"`+tc.model+`"`, string(outbound["model"]))
			assert.JSONEq(t, `"`+size+`"`, string(outbound["size"]))
			assert.JSONEq(t, `0`, string(outbound["seed"]))
			assert.JSONEq(t, `false`, string(outbound["watermark"]))
			assert.JSONEq(t, `{"strength":0,"enabled":false}`, string(outbound["vendor_options"]))
			if count > 1 {
				assert.JSONEq(t, `"auto"`, string(outbound["sequential_image_generation"]))
				options, err := common.Marshal(map[string]int{"max_images": count})
				require.NoError(t, err)
				assert.JSONEq(t, string(options), string(outbound["sequential_image_generation_options"]))
			} else {
				assert.NotContains(t, outbound, "sequential_image_generation")
				assert.NotContains(t, outbound, "sequential_image_generation_options")
			}
			if len(references) > 0 {
				var actual []string
				require.NoError(t, common.Unmarshal(outbound["image"], &actual))
				assert.Equal(t, references, actual)
			}
		})
	}
}

func TestTianyueAsyncImageOutbound(t *testing.T) {
	previousDB, previousType, previousCount, previousRedis, previousAddress := model.DB, common.MainDatabaseType(), constant.CountToken, common.RedisEnabled, system_setting.ServerAddress
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "tianyue-outbound.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test", "use a dedicated disposable database")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_job_test") || strings.Contains(dsn, "/new_api_image_job_test"), "use a dedicated disposable database")
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.RedisEnabled, system_setting.ServerAddress = db, false, false, "https://gateway.example"
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	t.Cleanup(func() {
		model.DB, constant.CountToken, common.RedisEnabled, system_setting.ServerAddress = previousDB, previousCount, previousRedis, previousAddress
		common.SetMainDatabaseType(previousType)
		assert.NoError(t, db.Migrator().DropTable(&model.AsyncImageBill{}, &model.AsyncImageEvent{}, &model.AsyncImageTask{}, &model.ImageInputAlias{}, &model.UserSubscription{}, &model.Token{}, &model.User{}))
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "tianyue:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "tianyue")
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.ImageInputAlias{}))
	user := model.User{Username: "tianyue-user", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "tianyue-token", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)
	service.InitHttpClient()
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	const temporaryTianyueFailure = `{"code":"success","message":"","data":{"id":1104911,"task_id":"tianyue-job","status":"FAILURE","fail_reason":"生成失败，请稍后重试","progress":"100%","data":{"error":{"code":"task_failed","message":"生成失败，请稍后重试"},"object":"video","status":"failed","message":"生成失败，请稍后重试","task_id":"task_inner-failed-operation","metadata":{},"progress":100,"fail_reason":"生成失败，请稍后重试"}}}`
	const referenceFailureMessage = "无法下载参考图，请确认链接可直接访问，且未过期或要求登录"
	const connectionFailureMessage = "连接上游服务失败"
	const referenceTianyueFailure = `{"code":"success","message":"","data":{"id":1129573,"task_id":"tianyue-job","status":"FAILURE","fail_reason":"无法下载参考图，请确认链接可直接访问，且未过期或要求登录","result_url":"无法下载参考图，请确认链接可直接访问，且未过期或要求登录","properties":{"input":"","upstream_model_name":"seedream-5-pro-2K","origin_model_name":"seedream-5-pro-2K"},"data":{"url":"none","error":{"code":"task_failed","message":"无法下载参考图，请确认链接可直接访问，且未过期或要求登录"},"model":"TY-video-model","object":"video","status":"failed","message":"无法下载参考图，请确认链接可直接访问，且未过期或要求登录","task_id":"task_inner-failed-operation","metadata":{"url":"none"},"progress":100,"fail_reason":"无法下载参考图，请确认链接可直接访问，且未过期或要求登录"}}}`
	const connectionTianyueFailure = `{"code":"success","message":"","data":{"id":1129372,"task_id":"tianyue-job","status":"FAILURE","fail_reason":"连接上游服务失败","result_url":"连接上游服务失败","data":{"error":{"code":"task_failed","message":"连接上游服务失败"},"detail":"502, message='retryable http 502', url='https://provider.example/generate'","object":"video","status":"failed"}}}`
	for _, tc := range []struct {
		name                       string
		model, resolution          string
		ratio                      string
		resumeOnly                 bool
		reference, multipart, mask bool
		disabled, badOverride      bool
		badTemplate, customProfile bool
		providerErrorCode          string
		creationFailure            bool
		pollFailure                string
		failureCode                int
		failureMessage             string
		sameChannelRetry           bool
		disconnect, failed         bool
	}{
		{name: "asynchronous_text_1k"},
		{name: "asynchronous_text_2k", model: "seedream-5-pro-2K", resolution: "2K"},
		{name: "historical_wide_ratio_resumes_poll_only", ratio: "21:9", resumeOnly: true},
		{name: "provider_request_failure", providerErrorCode: "do_request_failed"},
		{name: "provider_response_read_failure", providerErrorCode: "read_response_body_failed"},
		{name: "provider_bad_response", providerErrorCode: "bad_response"},
		{name: "provider_bad_response_body", providerErrorCode: "bad_response_body"},
		{name: "provider_empty_response", providerErrorCode: "empty_response"},
		{name: "explicit_creation_rejection", creationFailure: true},
		{name: "creation_text_with_transport_code_stays_unknown", creationFailure: true, providerErrorCode: "do_request_failed"},
		{name: "transport_eof", disconnect: true},
		{name: "uploaded_reference", reference: true},
		{name: "multipart_reference_2k", reference: true, multipart: true, model: "seedream-5-pro-2K", resolution: "2K"},
		{name: "asynchronous_yb_receipt_and_poll", reference: true, model: "gpt-image-2-yb"},
		{name: "asynchronous_failure", failed: true},
		{name: "asynchronous_temporary_failure", pollFailure: temporaryTianyueFailure, failureCode: 606},
		{name: "reference_download_same_channel", pollFailure: referenceTianyueFailure, failureCode: 602, failureMessage: referenceFailureMessage, sameChannelRetry: true},
		{name: "reference_download_wrong_outer_task", pollFailure: strings.Replace(referenceTianyueFailure, `"task_id":"tianyue-job"`, `"task_id":"another-job"`, 1), failureMessage: referenceFailureMessage},
		{name: "reference_download_native_still_running", pollFailure: strings.Replace(referenceTianyueFailure, `"status":"failed"`, `"status":"running"`, 1), failureMessage: referenceFailureMessage},
		{name: "reference_download_actual_result_url", pollFailure: strings.Replace(referenceTianyueFailure, `"result_url":"`+referenceFailureMessage+`"`, `"result_url":"https://result.example/image.png"`, 1), failureMessage: referenceFailureMessage},
		{name: "reference_download_actual_native_url", pollFailure: strings.Replace(referenceTianyueFailure, `"url":"none"`, `"url":"https://result.example/image.png"`, 1), failureMessage: referenceFailureMessage},
		{name: "reference_download_actual_metadata_url", pollFailure: strings.Replace(referenceTianyueFailure, `"metadata":{"url":"none"}`, `"metadata":{"url":"https://result.example/image.png"}`, 1), failureMessage: referenceFailureMessage},
		{name: "reference_download_unknown_nested_receipt", pollFailure: strings.Replace(referenceTianyueFailure, `"metadata":{"url":"none"}`, `"metadata":{"url":"none","task_id":"other-accepted-job"}`, 1), failureMessage: referenceFailureMessage},
		{name: "reference_download_policy_diagnostic", pollFailure: strings.Replace(referenceTianyueFailure, `"metadata":{"url":"none"}`, `"metadata":{"url":"none","error":{"type":"content_policy_violation"}}`, 1), failureMessage: referenceFailureMessage},
		{name: "reference_download_unknown_native_code", pollFailure: strings.Replace(referenceTianyueFailure, `"code":"task_failed"`, `"code":"invalid_argument"`, 1), failureMessage: referenceFailureMessage},
		{name: "connection_failure_retries_same_channel", pollFailure: connectionTianyueFailure, failureCode: 606, failureMessage: connectionFailureMessage, sameChannelRetry: true},
		{name: "connection_failure_wrong_outer_task", pollFailure: strings.Replace(connectionTianyueFailure, `"task_id":"tianyue-job"`, `"task_id":"another-job"`, 1), failureMessage: connectionFailureMessage},
		{name: "connection_failure_native_still_running", pollFailure: strings.Replace(connectionTianyueFailure, `"status":"failed"`, `"status":"running"`, 1), failureMessage: connectionFailureMessage},
		{name: "connection_failure_unknown_native_code", pollFailure: strings.Replace(connectionTianyueFailure, `"code":"task_failed"`, `"code":"invalid_argument"`, 1), failureMessage: connectionFailureMessage},
		{name: "connection_failure_native_result", pollFailure: strings.Replace(connectionTianyueFailure, `"object":"video"`, `"object":"video","url":"https://result.example/image.png"`, 1), failureMessage: connectionFailureMessage},
		{name: "connection_failure_accepted_receipt", pollFailure: strings.Replace(connectionTianyueFailure, `"object":"video"`, `"object":"video","metadata":{"task_id":"other-accepted-job"}`, 1), failureMessage: connectionFailureMessage},
		{name: "connection_failure_authentication_diagnostic", pollFailure: strings.Replace(connectionTianyueFailure, `"object":"video"`, `"object":"video","metadata":{"error":{"type":"authentication_error"}}`, 1), failureMessage: connectionFailureMessage},
		{name: "connection_failure_non_string_task_id", pollFailure: strings.Replace(connectionTianyueFailure, `"object":"video"`, `"object":"video","task_id":123`, 1), failureMessage: connectionFailureMessage},
		{name: "temporary_failure_wrong_outer_task", pollFailure: strings.Replace(temporaryTianyueFailure, `"task_id":"tianyue-job"`, `"task_id":"another-job"`, 1)},
		{name: "temporary_failure_inner_still_running", pollFailure: strings.Replace(temporaryTianyueFailure, `"status":"failed"`, `"status":"running"`, 1)},
		{name: "temporary_failure_inner_different_error", pollFailure: strings.Replace(temporaryTianyueFailure, `"code":"task_failed"`, `"code":"invalid_argument"`, 1)},
		{name: "temporary_failure_raw_output", pollFailure: strings.Replace(temporaryTianyueFailure, `"metadata":{}`, `"metadata":{"result":{"url":"https://result.example/image.png"}}`, 1)},
		{name: "temporary_failure_raw_receipt", pollFailure: strings.Replace(temporaryTianyueFailure, `"metadata":{}`, `"metadata":{"task_id":"other-accepted-job"}`, 1)},
		{name: "temporary_failure_raw_success", pollFailure: strings.Replace(temporaryTianyueFailure, `"metadata":{}`, `"metadata":{"success":true}`, 1)},
		{name: "temporary_failure_raw_policy", pollFailure: strings.Replace(temporaryTianyueFailure, `"metadata":{}`, `"metadata":{"error":{"type":"content_policy_violation"}}`, 1)},
		{name: "temporary_failure_raw_moderation", pollFailure: strings.Replace(temporaryTianyueFailure, `"metadata":{}`, `"metadata":{"reason":"content moderation rejected"}`, 1)},
		{name: "temporary_failure_raw_Chinese_review", pollFailure: strings.Replace(temporaryTianyueFailure, `"metadata":{}`, `"metadata":{"reason":"审核未通过"}`, 1)},
		{name: "temporary_failure_raw_authentication", pollFailure: strings.Replace(temporaryTianyueFailure, `"metadata":{}`, `"metadata":{"error":{"type":"authentication_error"}}`, 1)},
		{name: "temporary_failure_raw_parameter", pollFailure: strings.Replace(temporaryTianyueFailure, `"metadata":{}`, `"metadata":{"error":{"message":"unsupported parameter resolution"}}`, 1)},
		{name: "mask_is_rejected", reference: true, mask: true},
		{name: "unsafe_override_is_rejected", badOverride: true},
		{name: "unsafe_async_template_is_rejected", badTemplate: true},
		{name: "custom_profile_with_builtin_id_is_preserved", customProfile: true},
		{name: "ordinary_newapi_edits_are_preserved", reference: true, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type receivedRequest struct {
				method, path string
				body         map[string]common.RawMessage
			}
			received := make(chan receivedRequest, 3)
			polls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]common.RawMessage
				if r.Method == http.MethodPost {
					assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
					assert.NoError(t, common.DecodeJson(r.Body, &body))
				}
				assert.Equal(t, "Bearer tianyue-upstream-key", r.Header.Get("Authorization"))
				received <- receivedRequest{r.Method, r.URL.Path, body}
				if r.URL.Path == "/image.png" {
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(bitmap.Bytes())
					return
				}
				if tc.disconnect {
					connection, _, err := w.(http.Hijacker).Hijack()
					if assert.NoError(t, err) {
						assert.NoError(t, connection.Close())
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.providerErrorCode != "" || tc.creationFailure {
					w.Header().Set(common.RequestIdKey, "tianyue-provider-request-id")
					w.WriteHeader(http.StatusInternalServerError)
					message := "TianYue could not confirm image generation; Authorization: Bearer private-provider-key"
					providerError := map[string]string{"message": message, "type": "new_api_error", "code": tc.providerErrorCode}
					if tc.creationFailure {
						providerError = map[string]string{"message": "上游创建任务失败，状态码:502"}
						if tc.providerErrorCode != "" {
							providerError["code"] = tc.providerErrorCode
						}
					}
					encoded, err := common.Marshal(map[string]any{"error": providerError})
					if assert.NoError(t, err) {
						_, _ = w.Write(encoded)
					}
					return
				}
				if !tc.disabled {
					if r.Method == http.MethodGet {
						polls++
					}
					if tc.customProfile {
						if r.Method == http.MethodPost {
							w.WriteHeader(http.StatusAccepted)
							_, _ = w.Write([]byte(`{"job":{"identifier":"custom-job","state":"queued"}}`))
						} else if polls == 1 {
							_, _ = w.Write([]byte(`{"job":{"identifier":"custom-job","state":"running","progress":30}}`))
						} else {
							_, _ = w.Write([]byte(`{"job":{"identifier":"custom-job","state":"done","output":"http://` + r.Host + `/image.png"}}`))
						}
						return
					}
					if r.Method == http.MethodPost {
						w.WriteHeader(http.StatusAccepted)
						_, _ = w.Write([]byte(`{"code":"success","data":{"task_id":"tianyue-job","status":"IN_PROGRESS"}}`))
					} else if polls == 1 {
						_, _ = w.Write([]byte(`{"code":"success","data":{"task_id":"tianyue-job","status":"IN_PROGRESS","progress":"30%"}}`))
					} else if tc.failed {
						_, _ = w.Write([]byte(`{"code":"success","data":{"task_id":"tianyue-job","status":"FAILURE","fail_reason":"Image generation rejected"}}`))
					} else if tc.pollFailure != "" {
						_, _ = w.Write([]byte(tc.pollFailure))
					} else {
						_, _ = w.Write([]byte(`{"code":"success","data":{"task_id":"tianyue-job","status":"SUCCESS","data":{"content_url":"/image.png"}}}`))
					}
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"synthetic capture completed"}}`))
			}))
			t.Cleanup(upstream.Close)
			mapped := "seedream-5-pro-1K"
			if tc.model != "" {
				mapped = tc.model
			}
			mapping, err := common.Marshal(map[string]string{"image-alias": mapped})
			require.NoError(t, err)
			mappingText := string(mapping)
			channel := &model.Channel{Id: 30, Type: constant.ChannelTypeNewAPI, Key: "tianyue-upstream-key", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, Models: "image-alias", Group: "default", ModelMapping: &mappingText}
			channel.SetSetting(dto.ChannelSettings{TianyueMediaCompatibility: !tc.disabled})
			if tc.badOverride {
				override := `{"duration":2}`
				channel.ParamOverride = &override
			}
			if tc.badTemplate || tc.customProfile {
				var custom dto.UpstreamAsyncConfig
				require.NoError(t, common.Unmarshal([]byte(`{"profiles":[{"id":"tianyue-image","media_type":"image","models":["seedream-5-pro-1K"],"operations":["generate"],"submit":{"task_id_path":"job.identifier","request":{"method":"POST","path":"/custom/images/jobs","headers":{"Authorization":"Bearer {api_key}"}}},"poll":{"request":{"method":"GET","path":"/custom/images/jobs/{task_id}","headers":{"Authorization":"Bearer {api_key}"}},"response":{"status_path":"job.state","progress_path":"job.progress","status_values":{"queued":["queued"],"in_progress":["running"],"succeeded":["done"],"failed":["failed"]},"result_path":"job.output","download_headers":{"Authorization":"Bearer {api_key}"}}}}]}`), &custom))
				if tc.badTemplate {
					custom.Profiles[0].Submit.Request.Body = map[string]any{"model": "{upstream_model}", "prompt": "{request.prompt}", "duration": float64(2)}
				}
				require.NoError(t, custom.Validate())
				channel.SetOtherSettings(dto.ChannelOtherSettings{UpstreamAsync: &custom})
			}
			request := service.AsyncImageRequest{Platform: "openai", Provider: "newapi", Dialect: "async", Model: "image-alias", Prompt: "test picture", Count: 1, Kind: "text_to_image", Size: "1024x1024", Resolution: "1K", SourcePath: "/v1/images/generations_async", Native: map[string]common.RawMessage{"model": common.RawMessage(`"image-alias"`), "prompt": common.RawMessage(`"test picture"`), "n": common.RawMessage(`1`), "size": common.RawMessage(`"1024x1024"`)}}
			if tc.ratio != "" {
				request.AspectRatio, request.Size = tc.ratio, "2384x1024"
				request.Native["aspect_ratio"], err = common.Marshal(tc.ratio)
				require.NoError(t, err)
				request.Native["size"] = common.RawMessage(`"2384x1024"`)
			}
			if tc.resolution != "" {
				request.Resolution = tc.resolution
			}
			if tc.reference {
				request.Kind, request.SourcePath = "image_to_image", "/v1/images/edits_async"
				request.Parts = []service.AsyncImageInputPart{{Type: "image_url", URL: "data:image/png;base64," + base64.StdEncoding.EncodeToString(bitmap.Bytes())}}
			}
			if tc.multipart {
				request.InputFormat = "multipart"
			}
			if tc.mask {
				request.Parts = append(request.Parts, service.AsyncImageInputPart{Type: "mask", URL: request.Parts[0].URL})
			}
			request.Billing = &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.01, QuotaToPreConsume: 5000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}
			task := model.AsyncImageTask{TaskId: "tianyue-" + tc.name, UserId: user.Id, TokenId: token.Id, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120, StartedAt: time.Now().Unix()}
			payload, err := common.Marshal(request)
			require.NoError(t, err)
			task.RequestCipher, err = service.EncryptImagePayload(payload, "task:"+task.TaskId)
			require.NoError(t, err)
			channelPayload, err := common.Marshal(channel)
			require.NoError(t, err)
			task.SelectedChannelCipher, err = service.EncryptImagePayload(channelPayload, "image-channel:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, db.Create(&task).Error)
			dispatches := 0
			beforeInvoke := func() error {
				dispatches++
				return model.MarkAsyncImageDispatched(t.Context(), task, channel.Id)
			}
			if tc.resumeOnly {
				// Seed a historical accepted receipt without issuing a generation.
				require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 5000, model.ImageFundingSelection{Source: "wallet"}))
				require.NoError(t, model.MarkAsyncImageDispatched(t.Context(), task, channel.Id))
				require.NoError(t, recordAsyncImageUpstreamJob(t.Context(), &task, "tianyue-job"))
				var pending *service.AsyncImagePending
				_, _, err := ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
				require.ErrorAs(t, err, &pending)
				require.Len(t, received, 1)
				polled := <-received
				assert.Equal(t, http.MethodGet, polled.method)
				assert.Equal(t, "/v1/video/generations/tianyue-job", polled.path)
				output, bill, err := ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
				require.NoError(t, err)
				require.NotNil(t, output)
				require.Len(t, output.Images, 1)
				assert.Equal(t, bitmap.Bytes(), output.Images[0].Data)
				assert.Equal(t, 5000, bill.Quota)
				require.Len(t, received, 2)
				for _, path := range []string{"/v1/video/generations/tianyue-job", "/image.png"} {
					polled := <-received
					assert.Equal(t, http.MethodGet, polled.method)
					assert.Equal(t, path, polled.path)
				}
				assert.Zero(t, dispatches, "historical wide-ratio tasks must only poll and download the accepted result")
				return
			}
			_, _, err = ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
			require.Error(t, err)
			if tc.mask || tc.badOverride || tc.badTemplate {
				assert.Zero(t, dispatches)
				assert.Empty(t, received)
				if tc.badTemplate {
					assert.ErrorContains(t, err, "duration=1")
				}
				return
			}
			require.Len(t, received, 1)
			sent := <-received
			assert.Equal(t, 1, dispatches)
			if tc.disabled {
				assert.Equal(t, "/v1/images/edits", sent.path)
				var references []map[string]string
				require.NoError(t, common.Unmarshal(sent.body["images"], &references))
				require.Len(t, references, 1)
				assert.True(t, strings.HasPrefix(references[0]["image_url"], "data:"))
				return
			}
			expectedPath := "/v1/video/generations"
			if tc.customProfile {
				expectedPath = "/custom/images/jobs"
			}
			assert.Equal(t, expectedPath, sent.path)
			assert.Equal(t, http.MethodPost, sent.method)
			assert.JSONEq(t, `"`+mapped+`"`, string(sent.body["model"]))
			assert.JSONEq(t, `1`, string(sent.body["duration"]))
			assert.JSONEq(t, `"1:1"`, string(sent.body["aspect_ratio"]))
			assert.JSONEq(t, `"`+request.Resolution+`"`, string(sent.body["output_resolution"]))
			assert.NotContains(t, sent.body, "size")
			if tc.providerErrorCode != "" || tc.disconnect || tc.creationFailure {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				if tc.creationFailure && tc.providerErrorCode == "" {
					assert.Equal(t, 606, failure.Code)
					assert.True(t, failure.SubmissionRejected)
					assert.False(t, failure.ExecutionUnknown)
					assert.False(t, failure.UpstreamTerminal)
					assert.False(t, failure.SynchronousRetryableResponse)
					assert.Equal(t, "上游创建任务失败，状态码:502", failure.Message)
					return
				}
				assert.Equal(t, 608, failure.Code)
				assert.True(t, failure.ExecutionUnknown, "an unconfirmed dispatched generation must retain its reservation for reconciliation")
				assert.False(t, failure.UpstreamTerminal)
				if tc.disconnect {
					assert.Equal(t, "upstream_transport_disconnected", failure.InternalCode)
					assert.NotEmpty(t, failure.Message, "the OS-specific disconnect text must not change the safe failure contract")
					assert.Zero(t, failure.HTTPStatus)
					assert.Empty(t, failure.UpstreamRequestID)
					assert.Empty(t, failure.ProviderCode)
				} else {
					assert.Equal(t, "execution_unknown", failure.InternalCode)
					if tc.creationFailure {
						assert.False(t, failure.SubmissionRejected)
						assert.Equal(t, "上游创建任务失败，状态码:502", failure.Message)
					} else {
						assert.Contains(t, failure.Message, "TianYue could not confirm image generation")
					}
					assert.NotContains(t, failure.Message, "private-provider-key")
					assert.Equal(t, http.StatusInternalServerError, failure.HTTPStatus)
					assert.Equal(t, "tianyue-provider-request-id", failure.UpstreamRequestID)
					assert.Equal(t, tc.providerErrorCode, failure.ProviderCode)
				}
				return
			}
			if tc.reference {
				var references []string
				require.NoError(t, common.Unmarshal(sent.body["images"], &references))
				require.Len(t, references, 1)
				assert.True(t, strings.HasPrefix(references[0], "https://gateway.example/api/image-task-references/"))
				assert.Contains(t, references[0], "signature=")
				assert.NotContains(t, references[0], "data:")
			}
			var pending *service.AsyncImagePending
			require.ErrorAs(t, err, &pending)
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			expectedTaskID, expectedPollPath := "tianyue-job", "/v1/video/generations/tianyue-job"
			if tc.customProfile {
				expectedTaskID, expectedPollPath = "custom-job", "/custom/images/jobs/custom-job"
			}
			assert.Equal(t, expectedTaskID, task.UpstreamTaskId)
			payload, err = service.DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
			require.NoError(t, err)
			var recovered service.AsyncImageRequest
			require.NoError(t, common.Unmarshal(payload, &recovered))
			_, _, err = ExecuteAsyncImage(t.Context(), task, recovered, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
			require.ErrorAs(t, err, &pending)
			require.Len(t, received, 1)
			polled := <-received
			assert.Equal(t, expectedPollPath, polled.path)
			assert.Equal(t, http.MethodGet, polled.method)
			assert.Equal(t, 1, dispatches, "polling a known task must never submit again")
			output, bill, err := ExecuteAsyncImage(t.Context(), task, recovered, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
			if tc.failed || tc.pollFailure != "" {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.True(t, failure.UpstreamTerminal)
				assert.Equal(t, "upstream_job_failed", failure.InternalCode)
				if tc.pollFailure != "" {
					wantCode := tc.failureCode
					if wantCode == 0 {
						wantCode = 610
					}
					assert.Equal(t, wantCode, failure.Code)
					wantMessage := tc.failureMessage
					if wantMessage == "" {
						wantMessage = "生成失败，请稍后重试"
					}
					assert.Equal(t, wantMessage, failure.Message)
					assert.Equal(t, tc.sameChannelRetry, failure.RetrySameChannel)
				} else {
					assert.Equal(t, "Image generation rejected", failure.Message)
				}
				require.Len(t, received, 1)
				assert.Equal(t, expectedPollPath, (<-received).path)
				assert.Equal(t, 1, dispatches, "a failed upstream job must not be submitted again")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, output)
			require.Len(t, output.Images, 1)
			assert.Equal(t, bitmap.Bytes(), output.Images[0].Data)
			assert.Equal(t, 5000, bill.Quota)
			require.Len(t, received, 2)
			assert.Equal(t, expectedPollPath, (<-received).path)
			assert.Equal(t, "/image.png", (<-received).path)
			assert.Equal(t, 1, dispatches, "completed polling and downloading must not repeat submission")
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			payload, err = service.DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
			require.NoError(t, err)
			require.NoError(t, common.Unmarshal(payload, &recovered))
			require.NotNil(t, recovered.Completion)
			_, recoveredBill, err := ExecuteAsyncImage(t.Context(), task, recovered, channel, service.DefaultImageRuntimeConfig(), beforeInvoke)
			require.NoError(t, err)
			assert.Equal(t, bill.Quota, recoveredBill.Quota)
			require.Len(t, received, 1)
			assert.Equal(t, "/image.png", (<-received).path)
			assert.Equal(t, 1, dispatches, "completion recovery must only download the saved result")
		})
	}
}

func TestGeminiAsyncImageCustomSubmitAndResume(t *testing.T) {
	previousDB, previousCount, previousRedis := model.DB, constant.CountToken, common.RedisEnabled
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "gemini-submit.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.RedisEnabled = db, false, false
	t.Cleanup(func() {
		model.DB, constant.CountToken, common.RedisEnabled = previousDB, previousCount, previousRedis
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.ImageInputAlias{}))
	user := model.User{Username: "gemini-submit-user", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{Id: 17, UserId: user.Id, Key: "gemini-submit-token", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)
	service.InitHttpClient()
	var referenceBytes bytes.Buffer
	require.NoError(t, png.Encode(&referenceBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	referenceBase64 := base64.StdEncoding.EncodeToString(referenceBytes.Bytes())
	canonicalReference := "data:image/png;base64," + referenceBase64
	sourceReference := "data:image/png;base64," + referenceBase64[:32] + "\n" + referenceBase64[32:]
	for _, tc := range []struct {
		name              string
		body              map[string]any
		reference         bool
		invalid           bool
		resolutionMapping bool
		parameterOverride string
		expectedBody      string
	}{
		{name: "template", body: map[string]any{"prompt": "{request.prompt}", "n": "{request.n}"}},
		{name: "native_body"},
		{name: "converted_reference_template", body: map[string]any{"image_urls": "{request.image_urls}", "n": "{request.n}"}, reference: true},
		{name: "conflicting_count", body: map[string]any{"n": float64(2)}, invalid: true},
		{name: "resolution_mapping_native_body", resolutionMapping: true},
		{name: "resolution_mapping_custom_field", resolutionMapping: true, body: map[string]any{"provider_model": "{upstream_model}", "n": "{request.n}"}, expectedBody: `{"provider_model":"gemini-image-test","n":1}`},
		{name: "resolution_mapping_conflicting_template", resolutionMapping: true, body: map[string]any{"model": "{request.model}"}, invalid: true},
		{name: "resolution_mapping_conflicting_override", resolutionMapping: true, parameterOverride: `{"model":"other-model"}`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type recordedRequest struct{ method, path, auth, query, body string }
			received := make(chan recordedRequest, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				received <- recordedRequest{r.Method, r.URL.Path, r.Header.Get("X-Custom-Key"), r.URL.Query().Get("model"), string(body)}
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(`{"status":"running"}`))
					return
				}
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"id":"vendor-job"}`))
			}))
			defer upstream.Close()
			var config dto.UpstreamAsyncConfig
			require.NoError(t, common.UnmarshalJsonStr(`{"profiles":[{"id":"custom","media_type":"image","models":["gemini-image-test"],"operations":["generate"],"submit":{"task_id_path":"id","request":{"method":"POST","path":"/custom/jobs","headers":{"X-Custom-Key":"{api_key}"},"query":{"model":"{upstream_model}"}}},"poll":{"request":{"method":"GET","path":"/tasks/{task_id}"},"response":{"status_path":"status","status_values":{"in_progress":["running"],"succeeded":["done"],"failed":["failed"]},"result_path":"urls"}}}]}`, &config))
			config.Profiles[0].Submit.Request.Body = tc.body
			require.NoError(t, config.Validate())
			channel := &model.Channel{Id: 1, Key: "upstream-key", BaseURL: &upstream.URL, Type: constant.ChannelTypeGemini, Status: common.ChannelStatusEnabled, Models: "gemini-image-test", Group: "default"}
			channel.SetOtherSettings(dto.ChannelOtherSettings{UpstreamAsync: &config})
			request := service.AsyncImageRequest{Platform: "gemini", Model: "gemini-image-test", Prompt: "draw", Count: 1, Parts: []service.AsyncImageInputPart{{Type: "text", Text: "draw"}}, Billing: &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.01, QuotaToPreConsume: 5000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}}
			if tc.resolutionMapping {
				request.Model, request.Resolution = "gemini-alias", "1K"
				channel.ModelMapping = common.GetPointer(`{"gemini-alias":"gemini-image-test","gemini-image-test":"gemini-image-test"}`)
				channel.SetSetting(dto.ChannelSettings{ImageResolutionModelMapping: dto.ImageResolutionModelMapping{"gemini-alias": {"1K": "gemini-image-test"}}})
			}
			if tc.parameterOverride != "" {
				channel.ParamOverride = &tc.parameterOverride
			}
			if tc.reference {
				channel.SetSetting(dto.ChannelSettings{ImageReferenceTransportMode: "local"})
				request.Parts = append(request.Parts, service.AsyncImageInputPart{Type: "image_url", URL: sourceReference})
			}
			task := model.AsyncImageTask{TaskId: "gemini-submit-" + tc.name, UserId: user.Id, TokenId: token.Id, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120}
			require.NoError(t, db.Create(&task).Error)
			dispatches := 0
			_, _, err := ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), func() error {
				dispatches++
				return model.MarkAsyncImageDispatched(t.Context(), task, channel.Id)
			})
			if tc.invalid {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, http.StatusBadRequest, failure.HTTPStatus)
				assert.Zero(t, dispatches)
				assert.Empty(t, received)
				return
			}
			var pending *service.AsyncImagePending
			require.ErrorAs(t, err, &pending)
			assert.Equal(t, 1, dispatches)
			record := <-received
			assert.Equal(t, http.MethodPost, record.method)
			assert.Equal(t, "/custom/jobs", record.path)
			assert.Equal(t, "upstream-key", record.auth)
			assert.Equal(t, "gemini-image-test", record.query)
			if tc.expectedBody != "" {
				assert.JSONEq(t, tc.expectedBody, record.body)
			} else if tc.reference {
				expected, err := common.Marshal(map[string]any{"image_urls": []string{canonicalReference}, "n": 1})
				require.NoError(t, err)
				assert.JSONEq(t, string(expected), record.body, "custom templates must receive the validated and converted reference")
			} else if tc.body != nil {
				assert.JSONEq(t, `{"prompt":"draw","n":1}`, record.body)
			} else {
				assert.Contains(t, record.body, `"contents"`)
				assert.NotContains(t, record.body, `"model"`, "Gemini uses the URL model without an injected JSON field")
			}
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
			assert.Equal(t, "vendor-job", task.UpstreamTaskId)
			request.Reservation, err = model.GetAsyncImageReservation(t.Context(), task)
			require.NoError(t, err)
			require.NotNil(t, request.Reservation)
			request.ClientIP = "192.0.2.10"
			request.Parts = append(request.Parts, service.AsyncImageInputPart{Type: "image_url", URL: "https://expired.invalid/reference.png"})
			require.NoError(t, db.Model(&token).Update("allow_ips", "198.51.100.0/24").Error)
			require.NoError(t, db.Model(&user).Update("status", common.UserStatusDisabled).Error)
			require.NoError(t, db.Delete(&token).Error)
			defer func() {
				require.NoError(t, db.Unscoped().Model(&model.Token{}).Where("id = ?", token.Id).Updates(map[string]any{"deleted_at": nil, "allow_ips": nil}).Error)
				require.NoError(t, db.Model(&user).Update("status", common.UserStatusEnabled).Error)
			}()
			_, _, err = ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), func() error { dispatches++; return nil })
			require.ErrorAs(t, err, &pending)
			assert.Equal(t, 1, dispatches, "polling must not cross the submission barrier again")
			record = <-received
			assert.Equal(t, http.MethodGet, record.method)
			assert.Equal(t, "/tasks/vendor-job", record.path)
		})
	}
}

func TestAsyncImageSettlementPreservesPromptExtension(t *testing.T) {
	previousDB, previousQuotaUnit := model.DB, common.QuotaPerUnit
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "ali-image-bill.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, common.QuotaPerUnit = db, 500000
	t.Cleanup(func() {
		model.DB, common.QuotaPerUnit = previousDB, previousQuotaUnit
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}))
	user := model.User{Username: "ali-image-bill-user", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	for _, tc := range []struct {
		name             string
		extend, fallback bool
		want             int
	}{
		{name: "local_extended", extend: true, want: 10000},
		{name: "fallback_extended", extend: true, fallback: true, want: 10000},
		{name: "local_disabled", want: 5000},
		{name: "fallback_disabled", fallback: true, want: 5000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations_async", nil)
			images := []service.ImageBytes{{Width: 1024, Height: 1024}}
			if tc.fallback {
				c.Set("async_image_result_source", "upstream")
				images[0] = service.ImageBytes{}
			}
			info := &relaycommon.RelayInfo{UserId: user.Id, OriginModelName: "z-image", ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAli, UpstreamModelName: "z-image"}, StartTime: time.Now(), Request: &dto.ImageRequest{}, PriceData: types.PriceData{UsePrice: true, ModelPrice: 0.01, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}}
			require.Nil(t, service.EstimateImageBillingForRequest(info, 2, tc.extend))
			assert.Equal(t, 2*tc.want, info.PriceData.QuotaToPreConsume)
			bill, err := service.FixAsyncImageBill(c, model.AsyncImageTask{TaskId: "ali-bill-" + tc.name, UserId: user.Id, TokenId: 1, ChannelId: 1}, info, &dto.Usage{}, images, service.AsyncImageRequest{Platform: "openai", Model: "z-image", Count: 2}, model.ImageFundingSelection{Source: "wallet"})
			require.NoError(t, err)
			assert.Equal(t, tc.want, bill.Quota, "settle actual image count using the captured prompt-extension multiplier")
		})
	}
}

func TestUpstreamImageResultReadRetriesExistingTask(t *testing.T) {
	service.InitHttpClient()
	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	redirectAuthorization := make(chan string, 1)
	privateRedirects := make(chan struct{}, 1)
	privateDestination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		privateRedirects <- struct{}{}
	}))
	defer privateDestination.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/partial":
			w.Header().Set("Content-Length", "12")
			_, _ = w.Write([]byte("partial"))
		case "/busy":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/redirect":
			http.Redirect(w, request, "/image", http.StatusFound)
		case "/redirect-private":
			http.Redirect(w, request, privateDestination.URL, http.StatusFound)
		case "/image":
			redirectAuthorization <- request.Header.Get("Authorization")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes.Bytes())
		}
	}))
	defer upstream.Close()
	profile := &dto.UpstreamAsyncProfile{}
	profile.Poll.Response.DownloadHeaders = map[string]string{"Authorization": "Bearer {api_key}"}
	cfg := service.DefaultImageRuntimeConfig()
	for _, path := range []string{"/partial", "/busy", "/unavailable"} {
		_, err := service.DownloadUpstreamAsyncImages(t.Context(), []string{upstream.URL + path}, profile, upstream.URL, "", service.UpstreamAsyncTemplateContext{APIKey: "test-key"}, cfg)
		require.ErrorIs(t, err, service.ErrUpstreamAsyncImageTransport, path)
		failure := classifyAsyncImageOutputFailure(model.AsyncImageTask{UpstreamTaskId: "vendor-job-1"}, err)
		assert.Equal(t, 606, failure.Code, path)
		assert.Equal(t, "result_download_failed", failure.InternalCode, path)
		assert.False(t, failure.ExecutionUnknown, path)
		assert.Equal(t, 607, classifyAsyncImageOutputFailure(model.AsyncImageTask{}, err).Code, path)
	}
	_, err := service.DownloadUpstreamAsyncImages(t.Context(), []string{upstream.URL + "/missing"}, profile, upstream.URL, "", service.UpstreamAsyncTemplateContext{APIKey: "test-key"}, cfg)
	require.Error(t, err)
	assert.NotErrorIs(t, err, service.ErrUpstreamAsyncImageTransport)
	images, err := service.DownloadUpstreamAsyncImages(t.Context(), []string{upstream.URL + "/redirect"}, profile, upstream.URL, "", service.UpstreamAsyncTemplateContext{APIKey: "test-key"}, cfg)
	require.NoError(t, err)
	require.Len(t, images, 1)
	assert.Equal(t, "Bearer test-key", <-redirectAuthorization)
	_, err = service.DownloadUpstreamAsyncImages(t.Context(), []string{upstream.URL + "/redirect-private"}, profile, upstream.URL, "", service.UpstreamAsyncTemplateContext{APIKey: "test-key"}, cfg)
	require.ErrorContains(t, err, "not public")
	assert.Empty(t, privateRedirects)
}

func TestUpscaleURLDownloadRefusal(t *testing.T) {
	const handle = "yali:primary-handle"
	const id = "upscale_fixture"
	const model = "upscale-span-48"
	for _, tc := range []struct {
		name, current, body string
		status              int
		submitted, want     bool
	}{
		{"documented_pre_admission_fixture", handle, `{"error":{"type":"upscale_error","code":"invalid_image","message":"Input image is invalid, unsupported or exceeds limits"}}`, 400, true, true},
		{"wrong_error_type", handle, `{"error":{"type":"another_error","code":"invalid_image","message":"Input image is invalid, unsupported or exceeds limits"}}`, 400, true, false},
		{"generic_with_billing_evidence", handle, `{"billing":{"amount_minor":12},"error":{"type":"upscale_error","code":"invalid_image","message":"Input image is invalid, unsupported or exceeds limits"}}`, 400, true, false},
		{"generic_only", handle, `{"error":{"code":"invalid_image","message":"Invalid image"}}`, 400, true, false},
		{"sized_image", handle, `{"error":{"type":"upscale_error","code":"invalid_image","message":"Image exceeds limits"}}`, 400, true, false},
		{"explicit_submit_code", handle, `{"error":{"code":"image_url_fetch_failed","message":"Upstream could not read URL"}}`, 400, true, true},
		{"explicit_submit_message", handle, `{"error":{"code":"invalid_image","message":"Failed to download image from URL"}}`, 400, true, true},
		{"unknown_submit", handle, `{"error":{"code":"image_url_fetch_failed"}}`, 503, true, false},
		{"selective_fallback_after_zero_billed_failed_poll", id, `{"task_id":"upscale_fixture","status":"failed","billing":{"charged_minor":0},"error":{"code":"image_url_fetch_failed"}}`, 200, false, true},
		{"async_failure_generic", id, `{"task_id":"upscale_fixture","status":"failed","billing":{"charged_minor":0},"error":{"type":"upscale_error","code":"invalid_image","message":"Input image is invalid, unsupported or exceeds limits"}}`, 200, false, false},
		{"async_charge_unknown", id, `{"task_id":"upscale_fixture","status":"failed","error":{"code":"image_url_fetch_failed"}}`, 200, false, false},
		{"async_charge_nonzero", id, `{"task_id":"upscale_fixture","status":"failed","billing":{"charged_minor":1000},"error":{"code":"image_url_fetch_failed"}}`, 200, false, false},
		{"poll_different_task", id, `{"task_id":"upscale_other","status":"failed","billing":{"charged_minor":0},"error":{"code":"image_url_fetch_failed"}}`, 200, false, false},
		{"pending_job", id, `{"task_id":"upscale_fixture","status":"running","billing":{"charged_minor":0},"error":{"code":"image_url_fetch_failed"}}`, 200, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload upscaleUpstreamResponse
			require.NoError(t, common.UnmarshalJsonStr(tc.body, &payload))
			assert.Equal(t, tc.want, upscaleURLDownloadRefused(tc.current, handle, model, tc.status, payload, tc.submitted))
		})
	}
	request := service.AsyncImageRequest{InputFormat: "json", UpscaleOutputFormat: "png"}
	require.NoError(t, validateAsyncImageUpscaleOutput(request, []service.ImageBytes{{Width: 12000, Height: 11200, ContentType: "image/png"}}))
	require.Error(t, validateAsyncImageUpscaleOutput(request, []service.ImageBytes{{Width: 12000, Height: 11201, ContentType: "image/png"}}))
	require.Error(t, validateAsyncImageUpscaleOutput(request, []service.ImageBytes{{Width: 42, Height: 13, ContentType: "image/jpeg"}}))
	require.Error(t, validateAsyncImageUpscaleOutput(request, []service.ImageBytes{{Width: 1, Height: service.UpscaleMaxEdge + 1, ContentType: "image/png"}}))
}

func TestRecordAsyncImageUpstreamJobAfterDispatch(t *testing.T) {
	previousDB, previousType := model.DB, common.MainDatabaseType()
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "upstream-job.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test", "use a dedicated disposable database")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_job_test") || strings.Contains(dsn, "/new_api_image_job_test"), "use a dedicated disposable database")
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB = db
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetMainDatabaseType(previousType)
		assert.NoError(t, db.Migrator().DropTable(&model.AsyncImageBill{}, &model.AsyncImageEvent{}, &model.AsyncImageTask{}, &model.User{}))
		connection, openErr := db.DB()
		if openErr == nil {
			_ = connection.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.User{}))
	require.NoError(t, db.AutoMigrate(&model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.User{}))
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "checkpoint-test:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "checkpoint-test")

	now := time.Now().Unix()
	task := model.AsyncImageTask{
		TaskId:         "asyncimg_stale_after_dispatch",
		Status:         model.ImageTaskInvoking,
		Version:        1,
		LeaseToken:     "worker-lease",
		LeaseExpiresAt: now + 120,
		CreatedAt:      now,
	}
	require.NoError(t, db.Create(&task).Error)
	require.NoError(t, model.MarkAsyncImageDispatched(t.Context(), task, 20))

	require.NoError(t, recordAsyncImageUpstreamJob(t.Context(), &task, "vendor-job-1"))
	assert.Equal(t, "vendor-job-1", task.UpstreamTaskId)
	assert.EqualValues(t, 3, task.Version)
	require.NoError(t, recordAsyncImageUpstreamJob(t.Context(), &task, "vendor-job-1"))
	assert.EqualValues(t, 3, task.Version)
	require.ErrorIs(t, recordAsyncImageUpstreamJob(t.Context(), &task, "vendor-job-2"), model.ErrImageConflict)

	var stored model.AsyncImageTask
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
	assert.Equal(t, "vendor-job-1", stored.UpstreamTaskId)
	var accepted int64
	require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ? AND event_type = ?", task.TaskId, "upstream_accepted").Count(&accepted).Error)
	assert.EqualValues(t, 1, accepted)

	t.Run("upscale_recovers_and_reuses_submission", func(t *testing.T) {
		task := model.AsyncImageTask{TaskId: "asyncimg_upscale-recovery", RequestType: service.AsyncImageKindUpscale, Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "upscale-lease", LeaseExpiresAt: now + 120, CreatedAt: now, StartedAt: now, NextAttemptAt: now}
		require.NoError(t, db.Create(&task).Error)
		key := strings.TrimPrefix(task.UpscaleSubmissionHandle(), "yali:")
		const upstreamID = "upscale_fixture-task"
		const result = "https://cdn.example.com/result.png?signature=ok"
		var mutex sync.Mutex
		var calls []string
		var firstBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mutex.Lock()
			defer mutex.Unlock()
			calls = append(calls, r.Method+" "+r.URL.Path)
			assert.Equal(t, "Bearer fixture-upscale", r.Header.Get("Authorization"))
			switch r.URL.Path {
			case upscaleSubmitPath:
				assert.Equal(t, key, r.Header.Get("Idempotency-Key"))
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if firstBody == nil {
					firstBody = body
					r.Body = io.NopCloser(bytes.NewReader(body))
					assert.Equal(t, "upscale-span-48", r.FormValue("model"))
					assert.Equal(t, "1.5", r.FormValue("scale"))
					assert.Equal(t, "png", r.FormValue("output_format"))
					file, header, err := r.FormFile("image")
					if assert.NoError(t, err) {
						input, err := io.ReadAll(file)
						assert.NoError(t, err)
						assert.Equal(t, "fixture original", string(input))
						assert.Equal(t, "image/png", header.Header.Get("Content-Type"))
						_ = file.Close()
					}
					w.Header().Set("Retry-After", "4")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				assert.Equal(t, firstBody, body)
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{"task_id":"`+upstreamID+`","model":"upscale-span-48","status":"queued"}`)
			case "/v1/upscale/submissions/" + key:
				w.WriteHeader(http.StatusNotFound)
			case "/v1/images/tasks/" + upstreamID:
				_, _ = io.WriteString(w, `{"task_id":"`+upstreamID+`","status":"completed","result":{"data":[{"url":"`+result+`"}]}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: server.URL, UpstreamModelName: "upscale-span-48", ApiKey: "fixture-upscale"}}
		request := service.AsyncImageRequest{Kind: service.AsyncImageKindUpscale, Model: "upscale-span-48", UpscaleScaleTenths: 15, UpscaleOutputFormat: "png", UpscaleInputContentType: "image/png", UpscaleInput: []byte("fixture original"), UpscaleInputWidth: 8, UpscaleInputHeight: 6, UpscaleWidth: 12, UpscaleHeight: 9}
		var pending *service.AsyncImagePending
		cfg := service.DefaultImageRuntimeConfig()
		_, err := executeUpscaleUpstream(t.Context(), &task, &request, info, cfg, func() error {
			return model.MarkAsyncImageDispatched(t.Context(), task, 20)
		})
		require.ErrorAs(t, err, &pending)
		assert.Equal(t, 4*time.Second, pending.RetryAfter)
		require.NoError(t, db.Model(&task).Update("lease_expires_at", now-1).Error)
		recovered, err := model.ClaimAsyncImageTask(t.Context(), task.TaskId, "upscale-replacement-lease", 120)
		require.NoError(t, err)
		require.Equal(t, task.UpscaleSubmissionHandle(), recovered.UpstreamTaskId)
		assert.Equal(t, recovered.DispatchedAt+1800, model.AsyncImageExecutionDeadline(recovered, 1200))
		_, err = executeUpscaleUpstream(t.Context(), &recovered, &request, info, cfg, nil)
		require.ErrorAs(t, err, &pending)
		require.Equal(t, upstreamID, recovered.UpstreamTaskId)
		url, err := executeUpscaleUpstream(t.Context(), &recovered, &request, info, cfg, nil)
		require.NoError(t, err)
		assert.Equal(t, result, url)
		mutex.Lock()
		assert.Equal(t, []string{"POST " + upscaleSubmitPath, "GET /v1/upscale/submissions/" + key, "POST " + upscaleSubmitPath, "GET /v1/images/tasks/" + upstreamID}, calls)
		mutex.Unlock()
		require.NoError(t, validateAsyncImageUpscaleOutput(request, []service.ImageBytes{{Width: 12, Height: 9, ContentType: "image/png"}}))
		require.Error(t, validateAsyncImageUpscaleOutput(request, []service.ImageBytes{{Width: 12, Height: 10, ContentType: "image/png"}}))
		channel := model.Channel{ModelMapping: common.GetPointer(`{"upscale-lanczos":"upscale-span-48"}`)}
		request.Model, request.UpscaleInputWidth, request.UpscaleInputHeight = "upscale-lanczos", 4097, 1280
		assert.False(t, service.ImageUpscaleChannelSupportsInput(channel, request))
		request.UpscaleInputWidth, request.UpscaleInputHeight = 4096, 2048
		assert.True(t, service.ImageUpscaleChannelSupportsInput(channel, request))
		request.UpscaleInputHeight = 2051
		assert.False(t, service.ImageUpscaleChannelSupportsInput(channel, request))
	})

	t.Run("upscale_URL_falls_back_to_durable_file_after_download_refusal", func(t *testing.T) {
		cfg := service.DefaultImageRuntimeConfig()
		user := model.User{Username: "upscale-url-fallback", AffCode: "upurl"}
		require.NoError(t, db.Create(&user).Error)
		task := model.AsyncImageTask{TaskId: "asyncimg_upscale-url-fallback", UserId: user.Id, RequestType: service.AsyncImageKindUpscale, Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "upscale-url-lease", LeaseExpiresAt: now + 120, CreatedAt: now, StartedAt: now, NextAttemptAt: now}
		require.NoError(t, db.Create(&task).Error)
		primaryKey := strings.TrimPrefix(task.UpscaleSubmissionHandle(), "yali:")
		fallbackKey := strings.TrimPrefix(task.UpscaleFallbackSubmissionHandle(), "yali:")
		require.NotEqual(t, primaryKey, fallbackKey)
		const source = "https://cdn.example.com/original.png?signature=fixture"
		const upstreamID = "upscale_fixture-fallback"
		const result = "https://cdn.example.com/result.png?signature=fixture"
		var mutex sync.Mutex
		var calls []string
		var fallbackBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mutex.Lock()
			defer mutex.Unlock()
			key := r.Header.Get("Idempotency-Key")
			calls = append(calls, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+key))
			assert.Equal(t, "Bearer fixture-upscale", r.Header.Get("Authorization"))
			switch {
			case r.Method == http.MethodPost && key == primaryKey:
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, `{"model":"upscale-span-48","image":"`+source+`","scale":1.5,"output_format":"png"}`, string(body))
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"type":"upscale_error","code":"invalid_image","message":"Input image is invalid, unsupported or exceeds limits"}}`)
			case r.Method == http.MethodPost && key == fallbackKey:
				assert.True(t, strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				if fallbackBody == nil {
					fallbackBody = body
					r.Body = io.NopCloser(bytes.NewReader(body))
					assert.Equal(t, "upscale-span-48", r.FormValue("model"))
					assert.Equal(t, "1.5", r.FormValue("scale"))
					assert.Equal(t, "png", r.FormValue("output_format"))
					file, _, err := r.FormFile("image")
					if assert.NoError(t, err) {
						data, err := io.ReadAll(file)
						assert.NoError(t, err)
						assert.Equal(t, "fixture original", string(data))
						_ = file.Close()
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				assert.Equal(t, fallbackBody, body)
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{"task_id":"`+upstreamID+`","status":"queued"}`)
			case r.URL.Path == "/v1/upscale/submissions/"+fallbackKey:
				w.WriteHeader(http.StatusNotFound)
			case r.URL.Path == "/v1/images/tasks/"+upstreamID:
				_, _ = io.WriteString(w, `{"task_id":"`+upstreamID+`","status":"completed","result":{"data":[{"url":"`+result+`"}]}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()
		info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: server.URL, UpstreamModelName: "upscale-span-48", ApiKey: "fixture-upscale"}}
		info.ChannelSetting.ImageMaxReferenceBytes = common.GetPointer(int64(1024))
		request := service.AsyncImageRequest{Kind: service.AsyncImageKindUpscale, Model: "upscale-span-48", InputFormat: "json", UpscaleScaleTenths: 15, UpscaleOutputFormat: "png", Parts: []service.AsyncImageInputPart{{Type: "image_url", URL: source}}}
		var preparerCalls int
		prepare := func(_ context.Context, replacement *service.AsyncImageRequest, downloadConfig service.ImageRuntimeConfig) error {
			preparerCalls++
			assert.EqualValues(t, 1024, downloadConfig.DownloadMaxBytes)
			mutex.Lock()
			assert.Equal(t, []string{"POST " + upscaleSubmitPath + " " + primaryKey}, calls)
			mutex.Unlock()
			assert.Empty(t, replacement.UpscaleInput)
			assert.Equal(t, source, replacement.Parts[0].URL)
			var current model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&current).Error)
			var history []service.ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(current.Attempts, &history))
			require.Len(t, history, 1)
			require.Len(t, history[0].LocalReferenceAttempts, preparerCalls)
			assert.Equal(t, "downloading", history[0].LocalReferenceAttempts[preparerCalls-1].Outcome)
			if preparerCalls < service.UpscaleLocalReferenceMaxAttempts {
				return context.DeadlineExceeded
			}
			replacement.UpscaleFileFallback = true
			replacement.UpscaleInput = []byte("fixture original")
			replacement.UpscaleInputContentType = "image/png"
			replacement.UpscaleInputWidth, replacement.UpscaleInputHeight = 8, 6
			replacement.UpscaleWidth, replacement.UpscaleHeight = 12, 9
			return nil
		}
		_, err := executeUpscaleWithURLFallback(t.Context(), &task, &request, info, cfg, func() error {
			return model.MarkAsyncImageDispatched(t.Context(), task, 20)
		}, prepare)
		var failure *service.AsyncImageFailure
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, http.StatusServiceUnavailable, failure.HTTPStatus)
		assert.Equal(t, 3, preparerCalls)
		require.NoError(t, db.Model(&task).Update("lease_expires_at", now-1).Error)
		recovered, err := model.ClaimAsyncImageTask(t.Context(), task.TaskId, "upscale-url-replacement-lease", 120)
		require.NoError(t, err)
		require.Equal(t, task.UpscaleFallbackSubmissionHandle(), recovered.UpstreamTaskId)
		var history []service.ImageChannelAttempt
		require.NoError(t, common.UnmarshalJsonStr(recovered.Attempts, &history))
		require.Len(t, history, 1)
		local := history[0].LocalReferenceAttempts
		require.Len(t, local, 3)
		assert.Equal(t, "failed", local[0].Outcome)
		assert.Equal(t, "failed", local[1].Outcome)
		assert.Equal(t, "image reference download timed out", local[0].ErrorMessage)
		assert.Equal(t, "succeeded", local[2].Outcome)
		assert.Positive(t, local[2].FinishedAt)
		assert.Zero(t, recovered.ReferenceRetryCount)
		assert.Zero(t, recovered.RetryCount)
		data, err := service.DecryptImagePayload(recovered.RequestCipher, "task:"+task.TaskId)
		require.NoError(t, err)
		var checkpoint service.AsyncImageRequest
		require.NoError(t, common.Unmarshal(data, &checkpoint))
		require.True(t, checkpoint.UpscaleFileFallback)
		assert.Equal(t, "json", checkpoint.InputFormat)
		assert.Equal(t, "fixture original", string(checkpoint.UpscaleInput))
		_, err = executeUpscaleWithURLFallback(t.Context(), &recovered, &checkpoint, info, cfg, nil, prepare)
		var pending *service.AsyncImagePending
		require.ErrorAs(t, err, &pending)
		require.Equal(t, upstreamID, recovered.UpstreamTaskId)
		url, err := executeUpscaleWithURLFallback(t.Context(), &recovered, &checkpoint, info, cfg, nil, prepare)
		require.NoError(t, err)
		assert.Equal(t, result, url)
		assert.Equal(t, 3, preparerCalls)
		mutex.Lock()
		assert.Equal(t, []string{"POST " + upscaleSubmitPath + " " + primaryKey, "POST " + upscaleSubmitPath + " " + fallbackKey, "GET /v1/upscale/submissions/" + fallbackKey, "POST " + upscaleSubmitPath + " " + fallbackKey, "GET /v1/images/tasks/" + upstreamID}, calls)
		mutex.Unlock()
	})

	for _, tc := range []struct {
		name        string
		initial     []service.ImageLocalReferenceAttempt
		downloadErr error
		wantCalls   int
	}{
		{name: "permanent_failure", downloadErr: errors.New("invalid image header"), wantCalls: 1},
		{
			name: "recovered_interruption_consumes_a_slot",
			initial: []service.ImageLocalReferenceAttempt{
				{StartedAt: now - 3, FinishedAt: now - 2, Outcome: "failed", Retryable: true, ErrorMessage: "image reference download timed out"},
				{StartedAt: now - 1, Outcome: "downloading"},
			},
			downloadErr: context.DeadlineExceeded, wantCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := model.AsyncImageTask{
				TaskId: "asyncimg_upscale-" + tc.name, RequestType: service.AsyncImageKindUpscale, ChannelId: 20,
				Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "local-reference-lease", LeaseExpiresAt: now + 120, DispatchedAt: now,
			}
			task.UpstreamTaskId = task.UpscaleSubmissionHandle()
			attempts, err := common.Marshal([]service.ImageChannelAttempt{{ChannelId: 20, Dispatched: true, LocalReferenceAttempts: tc.initial}})
			require.NoError(t, err)
			task.Attempts = string(attempts)
			require.NoError(t, db.Create(&task).Error)
			calls := 0
			prepare := func() error {
				calls++
				return tc.downloadErr
			}
			for range 2 {
				var failure *service.AsyncImageFailure
				require.ErrorAs(t, prepareUpscaleLocalReference(t.Context(), &task, prepare), &failure)
				assert.Equal(t, "reference_download_failed", failure.InternalCode)
				assert.True(t, failure.UpstreamTerminal)
			}
			assert.Equal(t, tc.wantCalls, calls)
			var stored model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&stored).Error)
			var history []service.ImageChannelAttempt
			require.NoError(t, common.UnmarshalJsonStr(stored.Attempts, &history))
			require.Len(t, history, 1)
			require.Len(t, history[0].LocalReferenceAttempts, len(tc.initial)+tc.wantCalls)
			for _, attempt := range history[0].LocalReferenceAttempts {
				assert.Equal(t, "failed", attempt.Outcome)
				assert.Positive(t, attempt.FinishedAt)
				assert.NotEmpty(t, attempt.ErrorMessage)
			}
			decision := service.ImageFailureRetryDecision(stored, &service.AsyncImageFailure{
				Code: 602, InternalCode: "reference_download_failed", UpstreamTerminal: true,
			}, service.DefaultImageRuntimeConfig(), map[string]any{"status": model.ImageTaskFailed})
			assert.Equal(t, "upscale_local_reference_download_failed", decision.Reason)
		})
	}

	request := service.AsyncImageRequest{Platform: "openai", Model: "checkpoint-image", Count: 1}
	completion := service.AsyncImageCompletion{EvaluatedAt: time.Date(2026, time.October, 13, 8, 15, 0, 0, time.UTC), Body: []byte(`{"data":[]}`), Usage: &dto.Usage{}}
	for _, name := range []string{"current_lease_after_dispatch", "expired_lease", "superseded_lease", "admin_terminated"} {
		t.Run(name, func(t *testing.T) {
			checkpointTask := model.AsyncImageTask{TaskId: "checkpoint-" + name, Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "checkpoint-worker", LeaseExpiresAt: now + 120, ChannelId: 20}
			requestBytes, err := common.Marshal(request)
			require.NoError(t, err)
			checkpointTask.RequestCipher, err = service.EncryptImagePayload(requestBytes, "task:"+checkpointTask.TaskId)
			require.NoError(t, err)
			checkpointTask.SelectedChannelCipher, err = service.EncryptImagePayload([]byte(`{"id":20,"key":"synthetic-key"}`), "image-channel:"+checkpointTask.TaskId)
			require.NoError(t, err)
			if name == "expired_lease" {
				checkpointTask.LeaseExpiresAt = now - 1
			}
			require.NoError(t, db.Create(&checkpointTask).Error)
			switch name {
			case "current_lease_after_dispatch":
				require.NoError(t, model.MarkAsyncImageDispatched(t.Context(), checkpointTask, checkpointTask.ChannelId))
			case "superseded_lease":
				require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", checkpointTask.TaskId).Updates(map[string]any{"lease_token": "replacement-worker", "version": 2}).Error)
			case "admin_terminated":
				require.NoError(t, model.TerminateAsyncImageTask(t.Context(), checkpointTask))
			}
			var before model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", checkpointTask.TaskId).Take(&before).Error)
			err = service.PersistAsyncImageCompletion(t.Context(), &checkpointTask, request, completion)
			if name == "current_lease_after_dispatch" {
				require.NoError(t, err, "a live owner must reload the version incremented by dispatch")
				assert.Equal(t, before.Version+1, checkpointTask.Version)
				assert.Equal(t, completion.EvaluatedAt.Unix(), checkpointTask.UpstreamSucceededAt)
				data, err := service.DecryptImagePayload(checkpointTask.RequestCipher, "task:"+checkpointTask.TaskId)
				require.NoError(t, err)
				var recovered service.AsyncImageRequest
				require.NoError(t, common.Unmarshal(data, &recovered))
				require.NotNil(t, recovered.Completion)
				assert.JSONEq(t, string(completion.Body), string(recovered.Completion.Body))
				laterCompletion := completion
				laterCompletion.EvaluatedAt = completion.EvaluatedAt.Add(time.Hour)
				require.NoError(t, service.PersistAsyncImageCompletion(t.Context(), &checkpointTask, request, laterCompletion))
				assert.Equal(t, completion.EvaluatedAt.Unix(), checkpointTask.UpstreamSucceededAt, "repeat checkpoints must retain the first provider completion time")
				data, err = service.DecryptImagePayload(checkpointTask.RequestCipher, "task:"+checkpointTask.TaskId)
				require.NoError(t, err)
				var repeated service.AsyncImageRequest
				require.NoError(t, common.Unmarshal(data, &repeated))
				require.NotNil(t, repeated.Completion)
				assert.True(t, completion.EvaluatedAt.Equal(repeated.Completion.EvaluatedAt), "the saved pricing time must match the first completion marker")
				return
			}
			require.Error(t, err)
			var after model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", checkpointTask.TaskId).Take(&after).Error)
			assert.Equal(t, before.Status, after.Status)
			assert.Equal(t, before.Version, after.Version)
			assert.Equal(t, before.RequestCipher, after.RequestCipher)
			assert.Equal(t, before.UpstreamSucceededAt, after.UpstreamSucceededAt, "a stale worker cannot revive or overwrite a task")
		})
	}

	var pngImage bytes.Buffer
	require.NoError(t, png.Encode(&pngImage, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	for _, tc := range []struct {
		name  string
		bytes int
	}{
		{name: "checkpoint_at_32_mib", bytes: 32 << 20},
		{name: "checkpoint_above_32_mib", bytes: (32 << 20) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Getenv("IMAGE_UPSTREAM_JOB_TEST_SMALL_PACKET") != "" {
				require.Equal(t, "mysql", db.Dialector.Name(), "small-packet mode requires the isolated MySQL fixture")
				t.Skip("the isolated small-packet fixture exercises its lower checkpoint limit")
			}
			response := map[string]any{"data": []dto.ImageData{{B64Json: base64.StdEncoding.EncodeToString(pngImage.Bytes())}}, "metadata": ""}
			body, err := common.Marshal(response)
			require.NoError(t, err)
			boundedCompletion := service.AsyncImageCompletion{EvaluatedAt: completion.EvaluatedAt, Body: body, Usage: &dto.Usage{}}
			encodedRequest := request
			encodedRequest.Completion = &boundedCompletion
			baseEnvelope, err := common.Marshal(encodedRequest)
			require.NoError(t, err)
			response["metadata"] = strings.Repeat("x", tc.bytes-len(baseEnvelope))
			boundedCompletion.Body, err = common.Marshal(response)
			require.NoError(t, err)
			checkpointTask := model.AsyncImageTask{TaskId: tc.name, Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "boundary-worker", LeaseExpiresAt: time.Now().Unix() + 120}
			requestBytes, err := common.Marshal(request)
			require.NoError(t, err)
			checkpointTask.RequestCipher, err = service.EncryptImagePayload(requestBytes, "task:"+checkpointTask.TaskId)
			require.NoError(t, err)
			checkpointTask.SelectedChannelCipher, err = service.EncryptImagePayload([]byte(`{"id":20,"key":"synthetic-key"}`), "image-channel:"+checkpointTask.TaskId)
			require.NoError(t, err)
			originalCipher := append([]byte(nil), checkpointTask.RequestCipher...)
			require.NoError(t, db.Create(&checkpointTask).Error)
			err = service.PersistAsyncImageCompletion(t.Context(), &checkpointTask, request, boundedCompletion)
			if tc.name == "checkpoint_above_32_mib" {
				require.ErrorIs(t, err, service.ErrAsyncImageCompletionTooLarge)
			} else {
				require.NoError(t, err)
			}
			var stored model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", checkpointTask.TaskId).Take(&stored).Error)
			if err != nil {
				assert.Equal(t, originalCipher, stored.RequestCipher)
				assert.Zero(t, stored.UpstreamSucceededAt)
				assert.EqualValues(t, 1, stored.Version)
				return
			}
			assert.Positive(t, stored.UpstreamSucceededAt)
			data, err := service.DecryptImagePayload(stored.RequestCipher, "task:"+stored.TaskId)
			require.NoError(t, err)
			var recovered service.AsyncImageRequest
			require.NoError(t, common.Unmarshal(data, &recovered))
			require.NotNil(t, recovered.Completion)
			var imageResponse dto.ImageResponse
			require.NoError(t, common.Unmarshal(recovered.Completion.Body, &imageResponse))
			require.Len(t, imageResponse.Data, 1)
			assert.Equal(t, base64.StdEncoding.EncodeToString(pngImage.Bytes()), imageResponse.Data[0].B64Json)
		})
	}
	t.Run("checkpoint_respects_mysql_small_packet", func(t *testing.T) {
		if os.Getenv("IMAGE_UPSTREAM_JOB_TEST_SMALL_PACKET") == "" {
			t.Skip("requires an isolated MySQL instance configured with a 4 MiB packet")
		}
		require.Equal(t, "mysql", db.Dialector.Name())
		var packetBytes int64
		require.NoError(t, db.Raw("SELECT @@max_allowed_packet").Scan(&packetBytes).Error)
		require.EqualValues(t, 4<<20, packetBytes, "configure the disposable instance before starting the test process")
		response := map[string]any{"data": []dto.ImageData{{B64Json: base64.StdEncoding.EncodeToString(pngImage.Bytes())}}, "metadata": ""}
		body, err := common.Marshal(response)
		require.NoError(t, err)
		response["metadata"] = strings.Repeat("x", (3<<20)-len(body))
		body, err = common.Marshal(response)
		require.NoError(t, err)
		checkpointTask := model.AsyncImageTask{TaskId: "checkpoint-small-mysql-packet", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "small-packet-worker", LeaseExpiresAt: time.Now().Unix() + 120}
		requestBytes, err := common.Marshal(request)
		require.NoError(t, err)
		checkpointTask.RequestCipher, err = service.EncryptImagePayload(requestBytes, "task:"+checkpointTask.TaskId)
		require.NoError(t, err)
		checkpointTask.SelectedChannelCipher, err = service.EncryptImagePayload([]byte(`{"id":20,"key":"synthetic-key"}`), "image-channel:"+checkpointTask.TaskId)
		require.NoError(t, err)
		originalCipher := append([]byte(nil), checkpointTask.RequestCipher...)
		require.NoError(t, db.Create(&checkpointTask).Error)
		err = service.PersistAsyncImageCompletion(t.Context(), &checkpointTask, request, service.AsyncImageCompletion{Body: body, Usage: &dto.Usage{}})
		require.ErrorIs(t, err, service.ErrAsyncImageCompletionTooLarge)
		var stored model.AsyncImageTask
		require.NoError(t, db.Where("task_id = ?", checkpointTask.TaskId).Take(&stored).Error)
		assert.Equal(t, originalCipher, stored.RequestCipher, "an output exceeding the server packet budget must not overwrite encrypted evidence")
		assert.Zero(t, stored.UpstreamSucceededAt)
		assert.EqualValues(t, 1, stored.Version)
	})
}

func TestTianyueSynchronousImageCompletionRecovery(t *testing.T) {
	previousDB, previousType, previousCount, previousRedis := model.DB, common.MainDatabaseType(), constant.CountToken, common.RedisEnabled
	var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "tianyue-sync-completion.db"))
	if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_MYSQL_DSN"); dsn != "" {
		require.Contains(t, dsn, "/new_api_image_job_test", "use a dedicated disposable database")
		dialector = mysql.Open(dsn)
	} else if dsn := os.Getenv("IMAGE_UPSTREAM_JOB_TEST_PG_DSN"); dsn != "" {
		require.True(t, strings.Contains(dsn, "dbname=new_api_image_job_test") || strings.Contains(dsn, "/new_api_image_job_test"), "use a dedicated disposable database")
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB, constant.CountToken, common.RedisEnabled = db, false, false
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	t.Cleanup(func() {
		model.DB, constant.CountToken, common.RedisEnabled = previousDB, previousCount, previousRedis
		common.SetMainDatabaseType(previousType)
		assert.NoError(t, db.Migrator().DropTable(&model.AsyncImageBill{}, &model.AsyncImageEvent{}, &model.AsyncImageTask{}, &model.UserSubscription{}, &model.Token{}, &model.User{}))
		connection, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, connection.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.UserSubscription{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}))
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "tianyue-sync:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("k"), 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "tianyue-sync")
	user := model.User{Username: "tianyue-sync-user", Status: common.UserStatusEnabled, Quota: 1000000}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "tianyue-sync-token", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)
	service.InitHttpClient()
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	received := make(chan string, 4)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Method + " " + r.URL.Path
		assert.Equal(t, "Bearer tianyue-upstream-key", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/image.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(bitmap.Bytes())
		default:
			t.Errorf("historical completion recovery sent an unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	channel := &model.Channel{Id: 34, Type: constant.ChannelTypeNewAPI, Key: "tianyue-upstream-key", BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled}
	channel.SetSetting(dto.ChannelSettings{TianyueMediaCompatibility: true})
	request := service.AsyncImageRequest{
		Platform: "openai", Provider: "newapi", Dialect: "async", Model: "seedream-5-pro", Prompt: "test picture", Count: 1,
		Kind: "text_to_image", AspectRatio: "21:9", Size: "2384x1024", Resolution: "1K", SourcePath: "/v1/images/generations_async",
		Native:  map[string]common.RawMessage{"model": common.RawMessage(`"seedream-5-pro"`), "prompt": common.RawMessage(`"test picture"`), "n": common.RawMessage(`1`)},
		Billing: &service.MediaBillingSnapshot{Price: types.PriceData{UsePrice: true, ModelPrice: 0.01, QuotaToPreConsume: 5000, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}},
	}
	task := model.AsyncImageTask{TaskId: "tianyue-sync-completion", UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Group: "default", Status: model.ImageTaskInvoking, Version: 1, LeaseToken: "worker", LeaseExpiresAt: time.Now().Unix() + 120}
	payload, err := common.Marshal(request)
	require.NoError(t, err)
	task.RequestCipher, err = service.EncryptImagePayload(payload, "task:"+task.TaskId)
	require.NoError(t, err)
	channelPayload, err := common.Marshal(channel)
	require.NoError(t, err)
	task.SelectedChannelCipher, err = service.EncryptImagePayload(channelPayload, "image-channel:"+task.TaskId)
	require.NoError(t, err)
	require.NoError(t, db.Create(&task).Error)
	// Simulate a pre-upgrade synchronous response that was durably accepted
	// before the worker stopped. New submissions use the asynchronous endpoint.
	require.NoError(t, model.ReserveAsyncImageQuota(t.Context(), task, 5000, model.ImageFundingSelection{Source: "wallet"}))
	require.NoError(t, model.MarkAsyncImageDispatched(t.Context(), task, channel.Id))
	completion := service.AsyncImageCompletion{
		EvaluatedAt: time.Now(), Body: []byte(`{"created":1,"data":[{"url":"/image.png"}]}`), Usage: &dto.Usage{},
		Billing: *request.Billing, UpstreamModel: request.Model, BillingModel: request.Model,
		URLs:    []string{upstream.URL + "/image.png"},
		Profile: &dto.UpstreamAsyncProfile{ID: "tianyue-sync-image", MediaType: dto.UpstreamAsyncMediaImage, Poll: dto.UpstreamAsyncPoll{Response: dto.UpstreamAsyncPollResponse{DownloadHeaders: map[string]string{"Authorization": "Bearer {api_key}"}}}},
	}
	require.NoError(t, service.PersistAsyncImageCompletion(t.Context(), &task, request, completion))
	payload, err = service.DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
	require.NoError(t, err)
	require.NoError(t, common.Unmarshal(payload, &request))
	dispatches := 0
	output, bill, err := ExecuteAsyncImage(t.Context(), task, request, channel, service.DefaultImageRuntimeConfig(), func() error {
		dispatches++
		return model.MarkAsyncImageDispatched(t.Context(), task, channel.Id)
	})
	require.NoError(t, err, "a historical synchronous completion must finish without a provider job ID")
	require.NotNil(t, output)
	require.Len(t, output.Images, 1)
	assert.Equal(t, 2, output.Images[0].Width)
	assert.Equal(t, 3, output.Images[0].Height)
	assert.Equal(t, 5000, bill.Quota)
	require.Len(t, received, 1)
	assert.Equal(t, "GET /image.png", <-received)
	require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&task).Error)
	assert.Empty(t, task.UpstreamTaskId, "synchronous completion must not invent a provider job")
	assert.Positive(t, task.UpstreamSucceededAt)
	payload, err = service.DecryptImagePayload(task.RequestCipher, "task:"+task.TaskId)
	require.NoError(t, err)
	var recovered service.AsyncImageRequest
	require.NoError(t, common.Unmarshal(payload, &recovered))
	require.NotNil(t, recovered.Completion)
	require.NotNil(t, recovered.Completion.Profile)
	assert.Equal(t, []string{upstream.URL + "/image.png"}, recovered.Completion.URLs)
	recoveredOutput, recoveredBill, err := ExecuteAsyncImage(t.Context(), task, recovered, channel, service.DefaultImageRuntimeConfig(), func() error {
		dispatches++
		return nil
	})
	require.NoError(t, err)
	require.NotNil(t, recoveredOutput)
	require.Len(t, recoveredOutput.Images, 1)
	assert.Equal(t, output.Images[0].Data, recoveredOutput.Images[0].Data)
	assert.Equal(t, bill.Quota, recoveredBill.Quota)
	require.Len(t, received, 1)
	assert.Equal(t, "GET /image.png", <-received)
	assert.Empty(t, received, "checkpoint recovery must only download the accepted image")
	assert.Zero(t, dispatches, "historical completion recovery must not submit a new generation")
	require.NoError(t, db.Take(&user, user.Id).Error)
	assert.Equal(t, 995000, user.Quota, "checkpoint recovery must reuse the existing reservation")
	var reservations int64
	require.NoError(t, db.Model(&model.AsyncImageBill{}).Where("task_id = ?", task.TaskId).Count(&reservations).Error)
	assert.EqualValues(t, 1, reservations)
}

func TestBuildGeminiAsyncImagePartsReferenceTransport(t *testing.T) {
	previousDB := model.DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "gemini-reference-transport.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	model.DB = db
	t.Cleanup(func() {
		model.DB = previousDB
		connection, openErr := db.DB()
		if openErr == nil {
			_ = connection.Close()
		}
	})
	require.NoError(t, db.AutoMigrate(&model.ImageInputAlias{}))

	t.Run("passes external URL to upstream before fallback", func(t *testing.T) {
		cfg := service.DefaultImageRuntimeConfig()
		cfg.GeminiReferenceMode = "passthrough_fallback_local"
		referenceURL := "https://signed.example/reference.jpg?token=private"
		request := service.AsyncImageRequest{Parts: []service.AsyncImageInputPart{
			{Type: "text", Text: "edit"},
			{Type: "image_url", URL: referenceURL},
		}}

		parts, err := buildGeminiAsyncImageParts(t.Context(), model.AsyncImageTask{TokenId: 7}, request, cfg)
		require.NoError(t, err)
		require.Len(t, parts, 2)
		require.NotNil(t, parts[1].FileData)
		assert.Equal(t, referenceURL, parts[1].FileData.FileUri)
		assert.Equal(t, "image/jpeg", parts[1].FileData.MimeType)
		assert.Nil(t, parts[1].InlineData)
	})

	t.Run("known image URL extensions include a MIME type", func(t *testing.T) {
		cfg := service.DefaultImageRuntimeConfig()
		cfg.GeminiReferenceMode = "passthrough_fallback_local"
		for _, tc := range []struct{ extension, mimeType string }{
			{"PNG", "image/png"},
			{"webp", "image/webp"},
			{"gif", "image/gif"},
		} {
			t.Run(tc.extension, func(t *testing.T) {
				request := service.AsyncImageRequest{Parts: []service.AsyncImageInputPart{{Type: "image_url", URL: "https://signed.example/reference." + tc.extension + "?token=private"}}}
				parts, err := buildGeminiAsyncImageParts(t.Context(), model.AsyncImageTask{TokenId: 7}, request, cfg)
				require.NoError(t, err)
				require.Len(t, parts, 1)
				require.NotNil(t, parts[0].FileData)
				assert.Equal(t, tc.mimeType, parts[0].FileData.MimeType)
			})
		}
	})

	t.Run("extensionless URL must be resolved instead of sending incomplete fileData", func(t *testing.T) {
		previousRedis := common.RDB
		common.RDB = nil
		t.Cleanup(func() { common.RDB = previousRedis })
		cfg := service.DefaultImageRuntimeConfig()
		cfg.GeminiReferenceMode = "passthrough_fallback_local"
		request := service.AsyncImageRequest{Parts: []service.AsyncImageInputPart{{Type: "image_url", URL: "https://signed.example/reference?token=private"}}}
		parts, err := buildGeminiAsyncImageParts(t.Context(), model.AsyncImageTask{TokenId: 7}, request, cfg)
		require.ErrorContains(t, err, "Redis is required for reference download admission")
		assert.Empty(t, parts)
	})

	t.Run("indexes invalid locally transported reference without URL", func(t *testing.T) {
		cfg := service.DefaultImageRuntimeConfig()
		cfg.GeminiReferenceMode = "local"
		request := service.AsyncImageRequest{Parts: []service.AsyncImageInputPart{
			{Type: "text", Text: "edit"},
			{Type: "image_url", URL: "data:image/jpeg;base64,bm90LWltYWdl"},
		}}

		_, err := buildGeminiAsyncImageParts(t.Context(), model.AsyncImageTask{TokenId: 7}, request, cfg)
		require.Error(t, err)
		var failure *service.AsyncImageFailure
		require.ErrorAs(t, err, &failure)
		assert.Equal(t, 604, failure.Code)
		assert.Equal(t, "invalid_reference_image", failure.InternalCode)
		assert.Equal(t, "Reference image 1: invalid image header", failure.Message)
		assert.NotContains(t, failure.Message, "bm90LWltYWdl")
	})
}
