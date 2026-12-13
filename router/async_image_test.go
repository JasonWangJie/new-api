package router

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	stdlog "log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	mysqlDriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Every Redis key, including the gateway's existing authentication caches,
// stays inside the test namespace. Unsupported commands fail closed.
type imageRedisTestHook struct{ prefix string }

func (hook imageRedisTestHook) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	args := cmd.Args()
	positions := []int{}
	switch strings.ToLower(cmd.Name()) {
	case "ping":
	case "get", "set", "setnx", "setex", "hgetall", "hset", "hget", "hincrby", "expire", "pexpire", "ttl", "pttl", "zadd", "zrem", "zrange", "zcard", "zcount", "zscore", "zremrangebyscore", "incr", "incrby", "exists":
		positions = append(positions, 1)
	case "del", "mget":
		for i := 1; i < len(args); i++ {
			positions = append(positions, i)
		}
	case "eval", "evalsha":
		if len(args) < 3 {
			return ctx, errors.New("invalid test Redis script")
		}
		count, err := strconv.Atoi(toImageRedisString(args[2]))
		if err != nil {
			return ctx, err
		}
		for i := 3; i < 3+count; i++ {
			positions = append(positions, i)
		}
	case "script":
		if len(args) < 2 || strings.ToLower(toImageRedisString(args[1])) != "load" {
			return ctx, errors.New("unsupported test Redis command")
		}
	case "scan":
		if len(args) < 4 {
			return ctx, errors.New("unscoped test Redis scan")
		}
		scoped := false
		for i := 2; i+1 < len(args); i++ {
			if strings.EqualFold(toImageRedisString(args[i]), "match") && strings.HasPrefix(toImageRedisString(args[i+1]), hook.prefix) {
				scoped = true
			}
		}
		if !scoped {
			return ctx, errors.New("unscoped test Redis scan")
		}
	default:
		return ctx, errors.New("unsupported test Redis command: " + cmd.Name())
	}
	for _, position := range positions {
		if position >= len(args) {
			return ctx, errors.New("invalid test Redis key")
		}
		key := toImageRedisString(args[position])
		if !strings.HasPrefix(key, hook.prefix+":") {
			args[position] = hook.prefix + ":" + key
		}
	}
	return ctx, nil
}
func toImageRedisString(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case int:
		return strconv.Itoa(value)
	case int64:
		return strconv.FormatInt(value, 10)
	}
	return ""
}
func (hook imageRedisTestHook) AfterProcess(context.Context, redis.Cmder) error { return nil }
func (hook imageRedisTestHook) BeforeProcessPipeline(ctx context.Context, commands []redis.Cmder) (context.Context, error) {
	for _, command := range commands {
		if _, err := hook.BeforeProcess(ctx, command); err != nil {
			return ctx, err
		}
	}
	return ctx, nil
}
func (hook imageRedisTestHook) AfterProcessPipeline(context.Context, []redis.Cmder) error { return nil }

func imageRouterDatabase(t *testing.T, name string) *gorm.DB {
	t.Helper()

	if dsn := os.Getenv("ASYNC_IMAGE_TEST_MYSQL_DSN"); dsn != "" {
		cfg, err := mysqlDriver.ParseDSN(dsn)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(cfg.DBName, "new_api_image_test_"))
		cfg.DBName = ""
		admin, err := sql.Open("mysql", cfg.FormatDSN())
		require.NoError(t, err)
		database := "new_api_image_test_" + strings.ToLower(common.GetUUID())
		_, err = admin.ExecContext(t.Context(), "CREATE DATABASE `"+database+"` CHARACTER SET utf8mb4")
		require.NoError(t, err)
		cfg.DBName = database
		db, err := gorm.Open(mysql.Open(cfg.FormatDSN()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		require.NoError(t, err)
		t.Cleanup(func() {
			connection, _ := db.DB()
			_ = connection.Close()
			_, err := admin.ExecContext(context.Background(), "DROP DATABASE `"+database+"`")
			assert.NoError(t, err)
			_ = admin.Close()
		})
		return db
	}
	dsn := os.Getenv("ASYNC_IMAGE_TEST_PG_DSN")
	if dsn == "" {
		db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), name+".db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		require.NoError(t, err)
		t.Cleanup(func() { connection, _ := db.DB(); _ = connection.Close() })
		return db
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(cfg.Database, "new_api_image_test_"))
	schema := "image_api_test_" + strings.ToLower(common.GetUUID())
	admin := stdlib.OpenDB(*cfg)
	_, err = admin.ExecContext(context.Background(), "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	connection := stdlib.OpenDB(*cfg)
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: connection}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = connection.Close()
		_, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		assert.NoError(t, err)
		_ = admin.Close()
	})
	return db
}

func TestBananaLayeringThroughAsyncImageAPI(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldDB, oldLog, oldRedis := model.DB, model.LOG_DB, common.RDB
	oldRedisEnabled, oldCache, oldConsume := common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled
	oldExecute := service.ExecuteAsyncImageFunc
	oldEstimate, oldFreeze := service.EstimateAsyncImageQuotaFunc, service.FreezeAsyncImageBillingFunc
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RDB = oldDB, oldLog, oldRedis
		common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = oldRedisEnabled, oldCache, oldConsume
		service.ExecuteAsyncImageFunc = oldExecute
		service.EstimateAsyncImageQuotaFunc, service.FreezeAsyncImageBillingFunc = oldEstimate, oldFreeze
		common.SetDatabaseTypes(oldMainType, oldLogType)
	})
	model.DB, model.LOG_DB = imageRouterDatabase(t, "banana-main"), imageRouterDatabase(t, "banana-logs")
	dialect := common.DatabaseType(model.DB.Dialector.Name())
	common.SetDatabaseTypes(dialect, dialect)
	t.Setenv("LOG_SQL_DSN", "")
	logs := model.LOG_DB
	master := common.IsMasterNode
	common.IsMasterNode = false
	initErr := model.InitLogDB()
	common.IsMasterNode = master
	require.NoError(t, initErr)
	model.LOG_DB = logs
	versionSQL := "select version()"
	if dialect == common.DatabaseTypeSQLite {
		versionSQL = "select sqlite_version()"
	}
	var version string
	require.NoError(t, model.DB.Raw(versionSQL).Scan(&version).Error)
	t.Logf("database=%s version=%s", dialect, version)
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.CanvasGrant{}, &model.Channel{}, &model.Ability{}, &model.Option{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.QuotaData{}, &model.MediaInputObject{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	require.NoError(t, model.MigrateImageLogs(model.LOG_DB))
	require.NoError(t, model.MigrateImageModels(model.DB))
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { assert.NoError(t, rdb.Close()) })
	common.RDB, common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = rdb, true, false, true
	service.ExecuteAsyncImageFunc = relay.ExecuteAsyncImage
	service.EstimateAsyncImageQuotaFunc, service.FreezeAsyncImageBillingFunc = relay.EstimateAsyncImageQuota, relay.FreezeAsyncImageBilling
	service.InitHttpClient()
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
	cfg := service.DefaultImageRuntimeConfig()
	cfg.AsyncEnabled, cfg.ConvertAsyncPNGToJPEG = true, true
	require.NoError(t, service.SaveImageRuntimeConfig(t.Context(), cfg))
	_, err := service.SaveImageStorageProfile(t.Context(), model.ImageStorageProfile{Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir(), Active: true}, nil)
	require.NoError(t, err)
	const modelName = relaydto.Banana3ImageModel
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	previous := *settings
	t.Cleanup(func() { *settings = previous })
	settings.BillingMode = map[string]string{modelName: billing_setting.BillingModeTieredExpr}
	settings.BillingExpr = map[string]string{modelName: `param("output_mode") == "svg_layers" ? tier("async_svg_layer", fixed(0.004)) * image_count : param("generationConfig.imageConfig.task") == "SVG_LAYERING" ? tier("sync_svg_layer", fixed(0.20)) * image_count : param("layer") == true ? tier("sync_png_image", fixed(0.002)) * image_count : tier("image", fixed(0.002)) * image_count`}
	require.NoError(t, model.DB.Create(&model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "gemini"), Group: "default", Platform: "gemini", Enabled: true, AsyncEnabled: true, PoolMode: "model", Models: `[{"id":"gemini-nano-banana-3","max_output_images":1,"max_reference_images":1,"resolutions":["1K","2K"]}]`, Version: 1}).Error)
	const quota = 50000
	user := model.User{Username: "layer-api", AffCode: "layer-api", Group: "default", Status: common.UserStatusEnabled, Quota: quota}
	require.NoError(t, model.DB.Create(&user).Error)
	owner := model.Token{UserId: user.Id, Key: "bananalayerapikey", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: quota, Group: "default"}
	poor := model.Token{UserId: user.Id, Key: "bananalayerlow", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: common.QuotaRound(.002 * common.QuotaPerUnit), Group: "default"}
	require.NoError(t, model.DB.Create(&owner).Error)
	require.NoError(t, model.DB.Create(&poor).Error)

	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	png64 := base64.StdEncoding.EncodeToString(pngBytes.Bytes())
	var jpegBytes bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpegBytes, image.NewRGBA(image.Rect(0, 0, 2, 3)), nil))
	// The encoded native response exceeds the ordinary upstream receipt limit.
	embedded := `<image href="data:image/png;base64,` + png64 + `" width="2" height="3"/>`
	svg64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 2 3"><style>@import url('https://fonts.googleapis.com/css2?family=DM+Sans');.layer{fill:red}</style><g id="picture"><rect class="layer" width="2" height="3"/>` + strings.Repeat(embedded, 3) + `<g pointer-events="none" style="mix-blend-mode:multiply"/></g><!--` + strings.Repeat("x", 3<<20) + `--></svg>`))
	makeGemini := func(parts ...any) string {
		raw, err := common.Marshal(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": parts}}}})
		require.NoError(t, err)
		return string(raw)
	}
	inline := func(mime, data string) map[string]any {
		return map[string]any{"inlineData": map[string]string{"mimeType": mime, "data": data}}
	}
	pngPart := inline("image/png", png64)
	rasterResult := makeGemini(pngPart, map[string]string{"text": "image"}, pngPart, pngPart)
	syncRasterResult := makeGemini(inline("image/jpeg", base64.StdEncoding.EncodeToString(jpegBytes.Bytes())), pngPart, pngPart)
	svgResult := makeGemini(pngPart, map[string]string{"text": "preview"}, inline("image/svg+xml", svg64))
	var submits, polls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			polls.Add(1)
			switch r.URL.Path {
			case "/v1/tasks/task_130":
				_, _ = fmt.Fprintf(w, `{"task_id":"task_130","status":"succeeded","result":%s}`, rasterResult)
			case "/v1/tasks/task_130_svg":
				_, _ = fmt.Fprintf(w, `{"task_id":"task_130_svg","status":"succeeded","result":%s}`, svgResult)
			case "/v1/images/edits/task_132":
				_, _ = fmt.Fprintf(w, `{"task_id":"task_132","status":"completed","result":{"data":[{"b64_json":%q},{"b64_json":%q},{"b64_json":%q}]}}`, png64, png64, png64)
			default:
				t.Errorf("unexpected upstream poll: %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		submits.Add(1)
		assert.Equal(t, "/v1beta/models/gemini-nano-banana-3:generateContent", r.URL.Path)
		var body map[string]any
		if !assert.NoError(t, common.DecodeJson(r.Body, &body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("Prefer") == "respond-async" {
			assert.Equal(t, "Bearer layer-upstream-key", r.Header.Get("Authorization"))
			if strings.Contains(fmt.Sprint(body["generationConfig"]), "SVG_LAYERING") {
				assert.NotContains(t, fmt.Sprint(body["generationConfig"]), "imageSize")
				assert.NotContains(t, body, "layer")
				assert.NotContains(t, body, "max_layers")
				w.Header().Set("Location", "http://"+r.Host+"/v1/tasks/task_130_svg")
				w.WriteHeader(http.StatusAccepted)
				return
			}
			assert.Equal(t, true, body["layer"])
			assert.EqualValues(t, 4, body["max_layers"])
			w.Header().Set("Location", "/v1/tasks/task_130")
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprint(w, `{"task_id":"task_130","status":"processing"}`)
			return
		}
		if body["async"] == true {
			assert.Equal(t, "Bearer layer-upstream-key", r.Header.Get("Authorization"))
			assert.Contains(t, fmt.Sprint(body["generationConfig"]), "IMAGE_PNG")
			assert.Contains(t, fmt.Sprint(body["contents"]), "拆成4张")
			w.WriteHeader(http.StatusAccepted)
			_, _ = fmt.Fprint(w, `{"task_id":"task_132","query_path":"/v1/images/edits/task_132","status":"queued"}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer layer-upstream-key" {
			assert.Empty(t, r.Header.Get("Prefer"))
			if strings.Contains(fmt.Sprint(body["generationConfig"]), "SVG_LAYERING") {
				assert.NotContains(t, body, "max_layers")
				_, _ = fmt.Fprint(w, svgResult)
				return
			}
			assert.Equal(t, true, body["layer"])
			assert.EqualValues(t, 4, body["max_layers"])
			assert.Equal(t, "transparent", body["background"])
			assert.Contains(t, fmt.Sprint(body["generationConfig"]), "imageSize:2K")
			_, _ = fmt.Fprint(w, syncRasterResult)
			return
		}
		assert.Equal(t, "layer-upstream-key", r.Header.Get("x-goog-api-key"))
		if strings.Contains(fmt.Sprint(body["generationConfig"]), "SVG_LAYERING") {
			_, _ = fmt.Fprint(w, svgResult)
		} else {
			if strings.Contains(fmt.Sprint(body["contents"]), "layers") {
				assert.Contains(t, fmt.Sprint(body["generationConfig"]), "layer_max_count:4")
			}
			_, _ = fmt.Fprint(w, rasterResult)
		}
	}))
	t.Cleanup(upstream.Close)
	channel := model.Channel{Key: "layer-upstream-key", Type: constant.ChannelTypeGemini, Status: common.ChannelStatusEnabled, Models: modelName, Group: "default", BaseURL: &upstream.URL}
	require.NoError(t, model.DB.Create(&channel).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: modelName, ChannelId: channel.Id, Enabled: true}).Error)
	engine := gin.New()
	SetAsyncImagePublicRouter(engine)
	send := func(method, path, mime, token string, data []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer sk-"+token)
		req.Header.Set("Content-Type", mime)
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, req)
		return response
	}
	generate := []byte(`{"model":"gemini-nano-banana-3","prompt":"layers","output_mode":"layers"}`)
	response := send("POST", "/v1/images/generations_async", "application/json", owner.Key, generate)
	require.Equal(t, 400, response.Code, response.Body.String())
	for _, fields := range []string{
		`"output_mode":"svg_layers","layer_count":4`,
		`"output_mode":"svg_layers","resolution":"8K"`,
		`"output_mode":"layers","layer_count":9`,
		`"output_mode":"layers","n":2`,
	} {
		invalid := send("POST", "/v1/images/generations_async", "application/json", owner.Key, []byte(`{"model":"gemini-nano-banana-3","prompt":"layers",`+fields+`}`))
		assert.Equal(t, 400, invalid.Code, invalid.Body.String())
	}
	for _, tc := range []struct {
		name, protocol, mode string
		async, edit          bool
		billPreview          bool
		count, units         int
	}{
		{"130 layers", relaydto.ImageLayeringYottsuno, "layers", true, false, false, 3, 3},
		{"130 synchronous PNG with billed background", relaydto.ImageLayeringYottsuno, "layers", false, true, false, 3, 3},
		{"130 SVG", relaydto.ImageLayeringYottsuno, "svg_layers", true, true, false, 2, 3},
		{"130 synchronous SVG with billed preview", relaydto.ImageLayeringYottsuno, "svg_layers", false, true, true, 2, 4},
		{"131 layers", relaydto.ImageLayeringYY2IMG, "layers", false, false, false, 3, 3},
		{"131 SVG", relaydto.ImageLayeringYY2IMG, "svg_layers", false, false, false, 2, 3},
		{"132 layers", relaydto.ImageLayeringYali, "layers", true, true, false, 3, 3},
		{"ordinary image count pricing", "", "", false, false, false, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.billPreview {
				cfg.BillAsyncSVGPreview = true
				require.NoError(t, service.SaveImageRuntimeConfig(t.Context(), cfg))
			}
			capability := relaydto.ImageLayeringCapability{Generate: []string{"1K"}, LayerCounts: []int{4}}
			if tc.edit {
				capability.Generate, capability.Edit = nil, []string{"2K"}
				if tc.protocol == relaydto.ImageLayeringYottsuno {
					capability.Generate = []string{"2K"}
				}
			}
			profile := relaydto.ImageLayeringConfig{Protocol: tc.protocol, SyncUpstream: tc.protocol == relaydto.ImageLayeringYottsuno && !tc.async}
			if tc.mode == "svg_layers" {
				capability.LayerCounts, profile.SVGLayers = nil, &capability
			} else {
				profile.Layers = &capability
			}
			channelSettings := relaydto.ChannelSettings{}
			if tc.mode != "" {
				channelSettings.ImageLayering = &profile
			}
			channel.SetSetting(channelSettings)
			require.NoError(t, model.DB.Model(&channel).Update("setting", channel.Setting).Error)
			path, contentType := "/v1/images/generations_async", "application/json"
			body := []byte(fmt.Sprintf(`{"model":"%s","prompt":"layers","output_mode":"%s"}`, modelName, tc.mode))
			if tc.mode == "" {
				body = []byte(`{"model":"gemini-nano-banana-3","prompt":"an orange ball"}`)
			}
			if tc.edit {
				path = "/v1/images/edits_async"
				var data bytes.Buffer
				form := multipart.NewWriter(&data)
				if tc.mode == "layers" {
					require.NoError(t, form.WriteField("layer_count", "4"))
				}
				for name, value := range map[string]string{"model": modelName, "prompt": "layers", "output_mode": tc.mode, "resolution": "2K", "aspect_ratio": "2:3"} {
					require.NoError(t, form.WriteField(name, value))
				}
				file, err := form.CreateFormFile("image", "source.png")
				require.NoError(t, err)
				_, err = file.Write(pngBytes.Bytes())
				require.NoError(t, err)
				require.NoError(t, form.Close())
				body, contentType = data.Bytes(), form.FormDataContentType()
			}
			beforeSubmit := submits.Load()
			if tc.protocol == relaydto.ImageLayeringYottsuno && tc.mode == "svg_layers" {
				wrongTier := send("POST", "/v1/images/generations_async", "application/json", owner.Key,
					[]byte(`{"model":"gemini-nano-banana-3","prompt":"layers","output_mode":"svg_layers","resolution":"1K"}`))
				require.Equal(t, 400, wrongTier.Code, wrongTier.Body.String())
				assert.Equal(t, beforeSubmit, submits.Load())
			}
			if tc.mode != "" {
				low := send("POST", path, contentType, poor.Key, body)
				require.Equal(t, 403, low.Code, low.Body.String())
				assert.Equal(t, beforeSubmit, submits.Load())
			}
			accepted := send("POST", path, contentType, owner.Key, body)
			require.Equal(t, 202, accepted.Code, accepted.Body.String())
			var task struct {
				ID string `json:"task_id"`
			}
			require.NoError(t, common.Unmarshal(accepted.Body.Bytes(), &task))
			if tc.mode != "" {
				var queued model.AsyncImageTask
				require.NoError(t, model.DB.Where("task_id = ?", task.ID).Take(&queued).Error)
				data, err := service.DecryptImagePayload(queued.RequestCipher, "task:"+task.ID)
				require.NoError(t, err)
				var input service.AsyncImageRequest
				require.NoError(t, common.Unmarshal(data, &input))
				require.NotNil(t, input.Billing)
				require.NotNil(t, input.Billing.ImageLayerPricing)
				assert.Equal(t, tc.mode == "svg_layers", input.Billing.ImageSVGPerLayer)
				assert.Equal(t, tc.billPreview, input.Billing.ImageSVGPreviewBilled)
			}
			if tc.billPreview {
				cfg.BillAsyncSVGPreview = false
				require.NoError(t, service.SaveImageRuntimeConfig(t.Context(), cfg))
			}
			require.NoError(t, service.RunAsyncImageTask(t.Context(), task.ID))
			if tc.async {
				var pending model.AsyncImageTask
				require.NoError(t, model.DB.Where("task_id = ?", task.ID).Take(&pending).Error)
				require.NotEmpty(t, pending.UpstreamTaskId)
				require.NoError(t, model.DB.Model(&pending).Update("next_attempt_at", time.Now().Unix()).Error)
				require.NoError(t, service.RunAsyncImageTask(t.Context(), task.ID))
			}
			finished := send("GET", "/v1/media/tasks_async/"+task.ID, "", owner.Key, nil)
			require.Equal(t, 200, finished.Code, finished.Body.String())
			var result struct {
				Status string `json:"status"`
				Data   []struct {
					URL  string
					MIME string `json:"mime_type"`
					Role string
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(finished.Body.Bytes(), &result))
			require.Equal(t, "succeeded", result.Status, finished.Body.String())
			require.Len(t, result.Data, tc.count)
			if tc.mode == "svg_layers" {
				assert.Equal(t, "preview", result.Data[0].Role)
				assert.Equal(t, "svg", result.Data[1].Role)
				assert.Equal(t, "image/svg+xml", result.Data[1].MIME)
				fileURL, err := url.Parse(result.Data[1].URL)
				require.NoError(t, err)
				file := send("GET", fileURL.RequestURI(), "", owner.Key, nil)
				require.Equal(t, 200, file.Code)
				assert.Contains(t, file.Body.String(), `<g id="picture">`)
				assert.NotContains(t, file.Body.String(), "fonts.googleapis.com")
				assert.Contains(t, file.Header().Get("Content-Security-Policy"), "sandbox")
			} else if tc.mode == "layers" {
				for i, file := range result.Data {
					want := "image/png"
					if i == 0 && profile.SyncUpstream {
						want = "image/jpeg"
					}
					assert.Equal(t, want, file.MIME)
				}
			} else {
				for _, file := range result.Data {
					assert.Empty(t, file.MIME)
					assert.Empty(t, file.Role)
				}
			}
			var bill model.AsyncImageBill
			require.NoError(t, model.DB.Where("task_id = ?", task.ID).Take(&bill).Error)
			assert.Equal(t, "applied", bill.Status)
			unitPrice, reserved := .002, 8
			if tc.mode == "svg_layers" {
				unitPrice = .004
				if tc.billPreview {
					reserved++
				}
				var entry model.Log
				require.NoError(t, common.UnmarshalJsonStr(bill.LogPayload, &entry))
				var logFields map[string]any
				require.NoError(t, common.UnmarshalJsonStr(entry.Other, &logFields))
				assert.EqualValues(t, 3, logFields["svg_layer_count"])
				assert.Equal(t, tc.billPreview, logFields["svg_preview_billed"])
				assert.EqualValues(t, float64(tc.count), logFields["result_count"])
			} else if tc.mode == "" {
				reserved = 1
			}
			assert.Equal(t, common.QuotaRound(unitPrice*float64(tc.units)*common.QuotaPerUnit), bill.Quota)
			assert.Equal(t, common.QuotaRound(unitPrice*float64(reserved)*common.QuotaPerUnit), bill.ReservedQuota)
			assert.Equal(t, beforeSubmit+1, submits.Load())
		})
	}
	assert.EqualValues(t, 3, polls.Load())

	t.Run("layering selects a capable pool and only retries compatible channels", func(t *testing.T) {
		addChannel := func(name string, channelType int, priority int64, profile *relaydto.ImageLayeringConfig) model.Channel {
			t.Helper()
			candidate := model.Channel{Name: name, Key: name, Type: channelType, Status: common.ChannelStatusEnabled, Models: modelName, Group: "default", Priority: &priority}
			if channelType == constant.ChannelTypeOpenAI {
				candidate.ModelMapping = common.GetPointer(`{"gemini-nano-banana-3":"gpt-image-1"}`)
			}
			candidate.SetSetting(relaydto.ChannelSettings{ImageLayering: profile})
			require.NoError(t, model.DB.Create(&candidate).Error)
			require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: modelName, ChannelId: candidate.Id, Enabled: true}).Error)
			return candidate
		}
		svg := &relaydto.ImageLayeringCapability{Generate: []string{"2K"}}
		png := &relaydto.ImageLayeringCapability{Generate: []string{"2K"}, LayerCounts: []int{4}}
		primarySVG := addChannel("svg-primary", constant.ChannelTypeGemini, 0, &relaydto.ImageLayeringConfig{Protocol: relaydto.ImageLayeringYY2IMG, SVGLayers: svg})
		backupSVG := addChannel("svg-backup", constant.ChannelTypeGemini, 0, &relaydto.ImageLayeringConfig{Protocol: relaydto.ImageLayeringYY2IMG, SVGLayers: svg})
		primaryPNG := addChannel("png-only", constant.ChannelTypeGemini, 0, &relaydto.ImageLayeringConfig{Protocol: relaydto.ImageLayeringYottsuno, Layers: png})
		plain := addChannel("plain-gemini", constant.ChannelTypeGemini, 0, nil)
		addChannel("higher-priority-openai", constant.ChannelTypeOpenAI, 100, nil)

		var geminiPolicy model.ImageGroupPolicy
		require.NoError(t, model.DB.Where("policy_key = ?", service.ImageIdentityHash("default", "gemini")).Take(&geminiPolicy).Error)
		openAIPolicy := geminiPolicy
		openAIPolicy.Id = 0
		openAIPolicy.Platform, openAIPolicy.PolicyKey = "openai", service.ImageIdentityHash("default", "openai")
		require.NoError(t, model.DB.Create(&openAIPolicy).Error)
		bindings := []model.ImageChannelPool{
			{ChannelId: primarySVG.Id, Priority: 1}, {ChannelId: backupSVG.Id}, {ChannelId: primaryPNG.Id, Priority: 1},
			{ChannelId: plain.Id, Priority: 100, IsFallback: true},
		}
		for i := range bindings {
			bindings[i].BindingKey = service.ImagePoolBindingKey(geminiPolicy, modelName, "2K")
		}
		require.NoError(t, model.DB.Create(&bindings).Error)

		for _, tc := range []struct {
			mode         string
			wantID       int
			wantPlatform string
		}{
			{"standard", 0, "openai"}, {"layers", primaryPNG.Id, "gemini"}, {"svg_layers", primarySVG.Id, "gemini"},
		} {
			request, err := service.ParseAsyncImageRequest([]byte(fmt.Sprintf(`{"model":%q,"prompt":"pool routing","resolution":"2K","output_mode":%q}`, modelName, tc.mode)), "application/json", "/v1/images/generations_async", cfg)
			require.NoError(t, err)
			policy, _, err := service.ResolveAsyncImagePolicy(t.Context(), owner, request)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPlatform, policy.Platform, tc.mode)
			if tc.wantID > 0 {
				selected, _, err := service.PickImageChannel(t.Context(), policy, request, service.ImageAccountRouting{})
				require.NoError(t, err, tc.mode)
				assert.Equal(t, tc.wantID, selected.Id)
			}
			if tc.mode == "svg_layers" {
				retry := service.ImageAccountRouting{ExcludedChannels: []int{primarySVG.Id}, RetryFromChannelID: primarySVG.Id}
				selected, _, err := service.PickImageChannel(t.Context(), policy, request, retry)
				require.NoError(t, err)
				assert.Equal(t, backupSVG.Id, selected.Id, "ordinary fallback cannot take a layered request")
			}
		}
	})

	t.Run("previously accepted SVG keeps its frozen task price", func(t *testing.T) {
		cfg.LayeredSVGOutput = true
		svg, err := service.DownloadImageOutput(t.Context(), "data:image/svg+xml;base64,"+svg64, cfg)
		require.NoError(t, err)
		preview, err := service.DownloadImageOutput(t.Context(), "data:image/png;base64,"+png64, cfg)
		require.NoError(t, err)
		const expression = `param("output_mode") == "svg_layers" ? tier("old_svg_task", fixed(0.004)) : tier("image", fixed(0.002)) * image_count`
		one := 1
		reserved := common.QuotaRound(.004 * common.QuotaPerUnit)
		frozen := &billingexpr.RequestSnapshot{Params: map[string]any{"output_mode": "svg_layers"}, RequestedAt: time.Now()}
		snap := &billingexpr.BillingSnapshot{BillingMode: billing_setting.BillingModeTieredExpr, ExprString: expression, ExprHash: billingexpr.ExprHashString(expression), QuotaPerUnit: common.QuotaPerUnit, GroupRatio: 1,
			EstimatedImageCount: &one, EstimatedBillingUnit: billingexpr.BillingUnitRequest, EstimatedQuotaAfterGroup: reserved}
		price := types.PriceData{QuotaToPreConsume: reserved, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}}
		info := &relaycommon.RelayInfo{UserId: user.Id, OriginModelName: modelName, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: modelName}, StartTime: time.Now(), PriceData: price,
			TieredBillingSnapshot: snap, BillingRequestInput: &billingexpr.RequestInput{Frozen: frozen}}
		request := service.AsyncImageRequest{Platform: "gemini", Model: modelName, OutputMode: relaydto.ImageOutputSVGLayers,
			Billing: &service.MediaBillingSnapshot{Price: price, Tiered: snap, ImageLayerPricing: frozen}}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits_async", nil)
		task := model.AsyncImageTask{TaskId: "legacy-svg", UserId: user.Id, TokenId: owner.Id, ChannelId: channel.Id, Group: "default"}
		bill, err := service.FixAsyncImageBill(c, task, info, &relaydto.Usage{}, []service.ImageBytes{svg, preview}, request, model.ImageFundingSelection{Source: "wallet"})
		require.NoError(t, err)
		assert.Equal(t, reserved, bill.Quota)
		assert.Contains(t, bill.Snapshot, `"billing_quantity":1`)
	})
}

func TestAsyncTaskStats(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldDB, oldQuotaUnit, oldRedis, oldLimit := model.DB, common.QuotaPerUnit, common.RedisEnabled, common.GlobalApiRateLimitEnable
	t.Cleanup(func() {
		model.DB, common.QuotaPerUnit, common.RedisEnabled, common.GlobalApiRateLimitEnable = oldDB, oldQuotaUnit, oldRedis, oldLimit
	})
	common.QuotaPerUnit, common.RedisEnabled, common.GlobalApiRateLimitEnable = 500000, false, false
	t.Setenv("TZ", "Asia/Shanghai")
	location, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	now := time.Now().In(location)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, location)
	model.DB = imageRouterDatabase(t, "stats")
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.AsyncImageTask{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.Task{}))
	versionQuery := "SELECT version()"
	if model.DB.Dialector.Name() == "sqlite" {
		versionQuery = "SELECT sqlite_version()"
	}
	var version string
	require.NoError(t, model.DB.Raw(versionQuery).Scan(&version).Error)
	t.Logf("database=%s version=%s", model.DB.Dialector.Name(), version)
	user := model.User{Username: "statsowner", AffCode: "statsowner", Status: common.UserStatusEnabled, Quota: 6250000}
	other := model.User{Username: "statsother", AffCode: "statsother", Status: common.UserStatusEnabled}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&other).Error)
	token := model.Token{UserId: user.Id, Key: strings.Repeat("a", 48), Status: common.TokenStatusExhausted, ExpiredTime: -1}
	second := model.Token{UserId: user.Id, Key: strings.Repeat("b", 48), Status: common.TokenStatusEnabled, ExpiredTime: -1}
	otherToken := model.Token{UserId: other.Id, Key: strings.Repeat("c", 48), Status: common.TokenStatusEnabled, ExpiredTime: -1}
	for _, entry := range []*model.Token{&token, &second, &otherToken} {
		require.NoError(t, model.DB.Create(entry).Error)
	}
	engine := gin.New()
	SetAsyncImagePublicRouter(engine)
	request := func(path, authorization string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		engine.ServeHTTP(recorder, req)
		assert.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
		return recorder
	}
	readStats := func(kind, key string) map[string]any {
		path := "/v1/" + kind + "/tasks_async/stats?user_id=" + strconv.Itoa(other.Id) + "&api_key_id=" + strconv.Itoa(otherToken.Id) + "&timezone=UTC&date=2000-01-01"
		recorder := request(path, "Bearer sk-"+key)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var payload map[string]any
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
		assert.Len(t, payload, 8)
		assert.Equal(t, now.Format(time.DateOnly), payload["date"])
		assert.Equal(t, "Asia/Shanghai", payload["timezone"])
		return payload
	}

	empty := readStats("images", token.Key)
	assert.Equal(t, float64(0), empty["today_requests"])
	assert.Equal(t, float64(0), empty["success_rate"])
	assert.Equal(t, 12.5, empty["balance"])
	imageStatuses := []string{model.ImageTaskQueued, model.ImageTaskInvoking, model.ImageTaskUpstreamSucceeded, model.ImageTaskUploading, model.ImageTaskBillingPending, model.ImageTaskSucceeded, model.ImageTaskSucceeded, model.ImageTaskFailed, model.ImageTaskExecutionUnknown, model.ImageTaskStorageFailed, model.ImageTaskBillingFailed, model.ImageTaskExpired}
	for i, status := range imageStatuses {
		ownerToken := token.Id
		if i%2 != 0 {
			ownerToken = second.Id
		}
		require.NoError(t, model.DB.Create(&model.AsyncImageTask{TaskId: "stats-image-" + strconv.Itoa(i), UserId: user.Id, TokenId: ownerToken, Status: status, CreatedAt: start.Unix() + int64(i)}).Error)
	}
	for i, created := range []int64{start.Unix() - 1, start.AddDate(0, 0, 1).Unix()} {
		require.NoError(t, model.DB.Create(&model.AsyncImageTask{TaskId: "outside-image-" + strconv.Itoa(i), UserId: user.Id, Status: model.ImageTaskSucceeded, CreatedAt: created}).Error)
		require.NoError(t, model.DB.Create(&model.AsyncMediaJob{TaskId: "outside-video-" + strconv.Itoa(i), IdentityHash: "outside-" + strconv.Itoa(i), UserId: user.Id, Status: "succeeded", CreatedAt: created}).Error)
	}
	require.NoError(t, model.DB.Create(&model.AsyncImageTask{TaskId: "other-image", UserId: other.Id, Status: model.ImageTaskSucceeded, CreatedAt: start.Unix()}).Error)
	require.NoError(t, model.DB.Create(&model.AsyncMediaJob{TaskId: "other-video", IdentityHash: "other-video", UserId: other.Id, Status: "succeeded", CreatedAt: start.Unix()}).Error)
	videoCases := []struct{ status, storage, billing, upstream string }{
		{"queued", "pending", "pending", ""},
		{"submitting", "pending", "pending", ""},
		{"submitted", "pending", "reserved", string(model.TaskStatusInProgress)},
		{"submitted", "saving", "settled", string(model.TaskStatusSuccess)},
		{"succeeded", "succeeded", "settled", string(model.TaskStatusSuccess)},
		{"succeeded", "upstream", "settled", string(model.TaskStatusSuccess)},
		{"failed", "pending", "refunded", ""},
		{"execution_unknown", "pending", "unknown", ""},
		{"submitted", "failed", "settled", string(model.TaskStatusSuccess)},
		{"succeeded", "succeeded", "failed", string(model.TaskStatusSuccess)},
		{"expired", "expired", "settled", ""},
		{"submitted", "pending", "reserved", string(model.TaskStatusFailure)},
	}
	for i, entry := range videoCases {
		id := "stats-video-" + strconv.Itoa(i)
		require.NoError(t, model.DB.Create(&model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: user.Id, TokenId: second.Id, Status: entry.status, StorageStatus: entry.storage, BillingStatus: entry.billing, CreatedAt: start.Unix() + int64(i)}).Error)
		if entry.upstream != "" {
			// Multiple upstream rows must never multiply the persisted job count.
			for range 2 {
				require.NoError(t, model.DB.Create(&model.Task{TaskID: id, UserId: user.Id, Status: model.TaskStatus(entry.upstream), CreatedAt: start.Unix()}).Error)
			}
		}
	}
	// Neither a generic legacy task nor another owner's colliding ID is this user's failed video.
	require.NoError(t, model.DB.Create(&model.Task{TaskID: "unrelated-generic-task", UserId: user.Id, Status: model.TaskStatusSuccess, CreatedAt: start.Unix()}).Error)
	require.NoError(t, model.DB.Create(&model.Task{TaskID: "stats-video-4", UserId: other.Id, Status: model.TaskStatusFailure, CreatedAt: start.Unix()}).Error)
	for _, entry := range []struct {
		kind, object              string
		requests, success, failed float64
	}{
		{"images", "async_image.stats", 12, 2, 5},
		{"videos", "async_video.stats", 12, 2, 6},
		{"media", "async_media.stats", 24, 4, 11},
	} {
		t.Run(entry.kind, func(t *testing.T) {
			payload := readStats(entry.kind, token.Key)
			assert.Equal(t, entry.object, payload["object"])
			assert.Equal(t, entry.requests, payload["today_requests"])
			assert.Equal(t, entry.success, payload["success_count"])
			assert.Equal(t, entry.failed, payload["failure_count"])
			assert.InDelta(t, entry.success/(entry.success+entry.failed)*100, payload["success_rate"], 1e-10)
			assert.Equal(t, payload, readStats(entry.kind, second.Key))
		})
	}
	require.NoError(t, model.DB.Model(&user).Update("quota", 0).Error)
	assert.Equal(t, float64(0), readStats("images", token.Key)["balance"])

	t.Run("authentication", func(t *testing.T) {
		path := "/v1/images/tasks_async/stats"
		for _, authorization := range []string{"", token.Key, "Basic " + token.Key, "Bearer", "Bearer sk-", "Bearer invalid", "Bearer sk-" + strings.ToUpper(token.Key), "Bearer sk-" + token.Key + "-1", "Bearer sk-" + token.Key + " extra"} {
			recorder := request(path+"?key=sk-"+token.Key+"&api_key=sk-"+token.Key, authorization)
			assert.Equal(t, http.StatusUnauthorized, recorder.Code)
			assert.JSONEq(t, `{"error":{"type":"authentication_error","code":"authentication_error","message":"invalid API key"}}`, recorder.Body.String())
		}
		for _, header := range []string{"x-api-key", "x-goog-api-key", "Cookie", "Sec-WebSocket-Protocol"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set(header, "sk-"+token.Key)
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)
			assert.Equal(t, http.StatusUnauthorized, recorder.Code)
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Add("Authorization", "Bearer sk-"+token.Key)
		req.Header.Add("Authorization", "Bearer sk-"+second.Key)
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		assert.Equal(t, http.StatusUnauthorized, recorder.Code)
		assert.Equal(t, http.StatusOK, request(path, "bearer sk-"+token.Key).Code)
		for _, changes := range []map[string]any{
			{"status": common.TokenStatusDisabled},
			{"status": common.TokenStatusExpired},
			{"expired_time": time.Now().Unix() - 1},
			{"allow_ips": "203.0.113.0/24"},
			{"deleted_at": time.Now()},
		} {
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Updates(changes).Error)
			assert.Equal(t, http.StatusUnauthorized, request(path, "Bearer sk-"+token.Key).Code)
			require.NoError(t, model.DB.Unscoped().Model(&model.Token{}).Where("id = ?", token.Id).Updates(map[string]any{"status": common.TokenStatusExhausted, "expired_time": -1, "allow_ips": nil, "deleted_at": nil}).Error)
		}
		for _, changes := range []map[string]any{{"status": common.UserStatusDisabled}, {"deleted_at": time.Now()}} {
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", user.Id).Updates(changes).Error)
			assert.Equal(t, http.StatusUnauthorized, request(path, "Bearer sk-"+token.Key).Code)
			require.NoError(t, model.DB.Unscoped().Model(&model.User{}).Where("id = ?", user.Id).Updates(map[string]any{"status": common.UserStatusEnabled, "deleted_at": nil}).Error)
		}
	})

	t.Run("daylight saving boundaries", func(t *testing.T) {
		dstUser := model.User{Username: "stats_dst", Status: common.UserStatusEnabled}
		require.NoError(t, model.DB.Create(&dstUser).Error)
		zone, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		for _, day := range []string{"2026-03-08", "2026-11-01"} {
			start, err := time.ParseInLocation(time.DateOnly, day, zone)
			require.NoError(t, err)
			end := start.AddDate(0, 0, 1)
			for i, created := range []int64{start.Unix() - 1, start.Unix(), end.Unix() - 1, end.Unix()} {
				id := day + "-" + strconv.Itoa(i)
				require.NoError(t, model.DB.Create(&model.AsyncImageTask{TaskId: id, UserId: dstUser.Id, Status: model.ImageTaskSucceeded, CreatedAt: created}).Error)
				require.NoError(t, model.DB.Create(&model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: dstUser.Id, Status: "succeeded", CreatedAt: created}).Error)
			}
			stats, err := model.GetAsyncTaskStats(t.Context(), dstUser.Id, "media", start.Add(12*time.Hour))
			require.NoError(t, err)
			assert.Equal(t, model.AsyncTaskStats{TodayRequests: 4, SuccessCount: 4}, stats)
		}
	})

	t.Run("live balance", func(t *testing.T) {
		server := miniredis.RunT(t)
		oldClient, oldBatch := common.RDB, common.BatchUpdateEnabled
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		common.RDB, common.RedisEnabled, common.BatchUpdateEnabled = client, true, true
		t.Cleanup(func() {
			common.RDB, common.RedisEnabled, common.BatchUpdateEnabled = oldClient, false, oldBatch
			assert.NoError(t, client.Close())
			assert.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", user.Id).Update("quota", 0).Error)
		})
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", user.Id).Update("quota", 6250000).Error)
		path := "/v1/images/tasks_async/stats"
		// An uncertain live ledger cannot be replaced with a stale database snapshot.
		recorder := request(path, "Bearer sk-"+token.Key)
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.Contains(t, recorder.Body.String(), `"code":"stats_unavailable"`)
		cacheKey := "user:" + strconv.Itoa(user.Id)
		assert.False(t, server.Exists(cacheKey))
		_, err := model.GetUserCache(user.Id)
		require.NoError(t, err)
		require.NoError(t, client.HSet(t.Context(), cacheKey, "Quota", 1250000).Err())
		assert.Equal(t, 2.5, readStats("images", token.Key)["balance"])
		require.NoError(t, client.HSet(t.Context(), cacheKey, "Quota", 0).Err())
		assert.Equal(t, float64(0), readStats("images", token.Key)["balance"])
		server.SetError("ledger unavailable")
		recorder = request(path, "Bearer sk-"+token.Key)
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.Contains(t, recorder.Body.String(), `"code":"stats_unavailable"`)
		server.SetError("")
		server.Del(cacheKey)
		common.BatchUpdateEnabled = false
		assert.Equal(t, 12.5, readStats("images", token.Key)["balance"])
		assert.False(t, server.Exists(cacheKey), "read-only stats do not hydrate the live quota ledger")
	})

	t.Run("credential logging", func(t *testing.T) {
		var logs bytes.Buffer
		oldWriter, db := gin.DefaultWriter, model.DB
		gin.DefaultWriter = &logs
		model.DB = db.Session(&gorm.Session{Logger: logger.New(stdlog.New(&logs, "", 0), logger.Config{LogLevel: logger.Info})})
		t.Cleanup(func() { gin.DefaultWriter, model.DB = oldWriter, db })
		logEngine := gin.New()
		middleware.SetUpLogger(logEngine)
		SetAsyncImagePublicRouter(logEngine)
		for _, kind := range []string{"images", "videos", "media"} {
			for _, authorization := range []string{"", "Bearer sk-" + token.Key} {
				req := httptest.NewRequest(http.MethodGet, "/v1/"+kind+"/tasks_async/stats?key=sk-"+token.Key, nil)
				if authorization != "" {
					req.Header.Set("Authorization", authorization)
				}
				recorder := httptest.NewRecorder()
				logEngine.ServeHTTP(recorder, req)
			}
		}
		assert.Contains(t, logs.String(), "/tasks_async/stats")
		assert.NotContains(t, logs.String(), token.Key)
		assert.NotContains(t, logs.String(), "?key=")
	})

	t.Run("rate limit", func(t *testing.T) {
		oldNum, oldDuration := common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration
		common.GlobalApiRateLimitEnable, common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration = true, 1, 60
		t.Cleanup(func() {
			common.GlobalApiRateLimitEnable, common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration = false, oldNum, oldDuration
		})
		limited := gin.New()
		SetAsyncImagePublicRouter(limited)
		for i := range 2 {
			req := httptest.NewRequest(http.MethodGet, "/v1/images/tasks_async/stats", nil)
			req.RemoteAddr = "198.51.100.231:5000"
			recorder := httptest.NewRecorder()
			limited.ServeHTTP(recorder, req)
			assert.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
			if i == 0 {
				assert.Equal(t, http.StatusUnauthorized, recorder.Code)
			} else {
				assert.Equal(t, http.StatusTooManyRequests, recorder.Code)
				assert.Equal(t, "60", recorder.Header().Get("Retry-After"))
				assert.Contains(t, recorder.Body.String(), `"code":"rate_limit_exceeded"`)
			}
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Setenv("TZ", "invalid/timezone")
		recorder := request("/v1/media/tasks_async/stats", "Bearer sk-"+token.Key)
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.Contains(t, recorder.Body.String(), `"code":"stats_unavailable"`)
		t.Setenv("TZ", "Asia/Shanghai")
		db := model.DB
		model.DB = nil
		recorder = request("/v1/media/tasks_async/stats", "Bearer sk-"+token.Key)
		model.DB = db
		assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
		assert.Contains(t, recorder.Body.String(), `"code":"stats_unavailable"`)
		require.NoError(t, model.DB.Migrator().DropTable(&model.AsyncImageTask{}))
		recorder = request("/v1/media/tasks_async/stats", "Bearer sk-"+token.Key)
		assert.Equal(t, http.StatusInternalServerError, recorder.Code)
		assert.Contains(t, recorder.Body.String(), `"code":"stats_unavailable"`)
		assert.NotContains(t, recorder.Body.String(), "async_image_tasks")
	})
}

func TestCanvasControlPlaneRetainsNormalRateBudget(t *testing.T) {
	oldRedis, oldEnabled := common.RDB, common.RedisEnabled
	oldGlobal, oldCritical, oldCount := common.GlobalApiRateLimitEnable, common.CriticalRateLimitEnable, common.CriticalRateLimitNum
	oldSettings := system_setting.InfiniteCanvasSettingsSnapshot()
	redisServer := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	common.RDB, common.RedisEnabled = client, true
	common.GlobalApiRateLimitEnable, common.CriticalRateLimitEnable, common.CriticalRateLimitNum = false, true, 2
	t.Setenv("INFINITE_CANVAS_CLIENT_SECRET", strings.Repeat("fixture", 8))
	require.NoError(t, config.UpdateConfigFromMap(config.GlobalConfig.Get("infinite_canvas"), map[string]string{"enabled": "true", "url": "https://canvas.example.test", "client_id": "infinite-canvas"}))
	t.Cleanup(func() {
		require.NoError(t, config.UpdateConfigFromMap(config.GlobalConfig.Get("infinite_canvas"), map[string]string{"enabled": strconv.FormatBool(oldSettings.Enabled), "url": oldSettings.URL, "client_id": oldSettings.ClientID}))
		common.RDB, common.RedisEnabled = oldRedis, oldEnabled
		common.GlobalApiRateLimitEnable, common.CriticalRateLimitEnable, common.CriticalRateLimitNum = oldGlobal, oldCritical, oldCount
		require.NoError(t, client.Close())
	})
	engine := gin.New()
	SetApiRouter(engine)
	for _, route := range []struct {
		path, address string
		statuses      []int
	}{
		{"introspect", "203.0.113.155:1234", []int{200, 200, 200}},
		{"exchange", "203.0.113.155:1234", []int{401, 401, 429}},
		{"authorize", "203.0.113.156:1234", []int{401, 401, 429}},
	} {
		for _, status := range route.statuses {
			request := httptest.NewRequest(http.MethodPost, "/api/integrations/canvas/"+route.path, strings.NewReader(`{}`))
			request.RemoteAddr = route.address
			request.Header.Set("Content-Type", "application/json")
			if route.path != "authorize" {
				request.SetBasicAuth("infinite-canvas", system_setting.CanvasClientSecret())
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)
			assert.Equal(t, status, response.Code, route.path+": "+response.Body.String())
		}
	}
}

func TestAsyncImageAdminDiagnosticsRejectUserCredentials(t *testing.T) {
	previousDB, previousLogDB, previousRedis, previousLimit := model.DB, model.LOG_DB, common.RedisEnabled, common.GlobalApiRateLimitEnable
	previousType := common.MainDatabaseType()
	db := imageRouterDatabase(t, "admin-image-diagnostics")
	model.DB, model.LOG_DB, common.RedisEnabled, common.GlobalApiRateLimitEnable = db, db, false, false
	common.SetMainDatabaseType(common.DatabaseType(db.Dialector.Name()))
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RedisEnabled, common.GlobalApiRateLimitEnable = previousDB, previousLogDB, previousRedis, previousLimit
		common.SetMainDatabaseType(previousType)
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.AuditLog{}, &model.AsyncImageTask{}, &model.Option{}, &model.Channel{}))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
	rootPAT, userPAT := "diagnostic-root-pat", "diagnostic-user-pat"
	root := model.User{Username: "diagnostic-root", Role: common.RoleRootUser, Status: common.UserStatusEnabled, AccessToken: &rootPAT, AffCode: "diagnostic-root"}
	user := model.User{Username: "diagnostic-user", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AccessToken: &userPAT, AffCode: "diagnostic-user"}
	require.NoError(t, db.Create(&root).Error)
	require.NoError(t, db.Create(&user).Error)
	requestBody, err := common.Marshal(service.AsyncImageRequest{Model: "image-test", Prompt: "retained private prompt", Count: 1})
	require.NoError(t, err)
	cipher, err := service.EncryptImagePayload(requestBody, "task:asyncimg_admin_diagnostics")
	require.NoError(t, err)
	task := model.AsyncImageTask{TaskId: "asyncimg_admin_diagnostics", Status: model.ImageTaskFailed, UserId: user.Id, CreatedAt: time.Now().Unix(), RequestCipher: cipher, RequestRetainUntil: time.Now().Unix() + 3600}
	require.NoError(t, db.Create(&task).Error)
	engine := gin.New()
	SetApiRouter(engine)
	for _, path := range []string{"/api/admin/async-image-tasks/reliability", "/api/admin/async-image-tasks/" + task.TaskId + "/request", "/api/option/images/hosting"} {
		for _, tc := range []struct {
			name, credential string
			status           int
		}{{"unauthenticated", "", 401}, {"task owner", userPAT, 403}, {"root reader", rootPAT, 200}} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				request := httptest.NewRequest("GET", path, nil)
				if tc.credential != "" {
					request.Header.Set("Authorization", "Bearer "+tc.credential)
				}
				engine.ServeHTTP(recorder, request)
				assert.Equal(t, tc.status, recorder.Code, recorder.Body.String())
				assert.Contains(t, recorder.Header().Get("Cache-Control"), "no-store")
				if tc.status != 200 {
					assert.NotContains(t, recorder.Body.String(), "retained private prompt")
				}
			})
		}
	}
	for _, tc := range []struct {
		name, credential string
		status           int
	}{{"anonymous hosting writer", "", 401}, {"ordinary hosting writer", userPAT, 403}, {"root hosting writer", rootPAT, 200}} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPut, "/api/option/images/hosting", strings.NewReader(`{"revision":0,"enabled":false,"token":"never-echo-hosting-token"}`))
			request.Header.Set("Content-Type", "application/json")
			if tc.credential != "" {
				request.Header.Set("Authorization", "Bearer "+tc.credential)
			}
			engine.ServeHTTP(recorder, request)
			assert.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			assert.NotContains(t, recorder.Body.String(), "never-echo-hosting-token")
			assert.NotContains(t, recorder.Body.String(), "token_cipher")
		})
	}
}

func imageUploadRequest(t *testing.T, engine *gin.Engine, data []byte, filename, key, credential string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "file", "filename": filename}))
	header.Set("Content-Type", "image/png")
	part, err := writer.CreatePart(header)
	require.NoError(t, err)
	_, err = part.Write(data)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/v1/uploads/images_sc", &body)
	request.Header.Set("Authorization", "Bearer sk-"+credential)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Idempotency-Key", key)
	engine.ServeHTTP(recorder, request)
	return recorder
}

func mediaRetestTestOperator(t *testing.T, engine *gin.Engine, suffix string) (model.Token, func(string, string, string) *httptest.ResponseRecorder) {
	t.Helper()
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.AuditLog{}))
	admin := model.User{Username: "retest-" + suffix, AffCode: "retest-" + suffix, Group: "default", Role: common.RoleRootUser, Status: common.UserStatusEnabled, AuthVersion: 1, Quota: 10000000}
	require.NoError(t, model.DB.Create(&admin).Error)
	token := model.Token{UserId: admin.Id, Name: "Retest", Key: "operatorretest" + suffix, Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: admin.Quota, Group: "default"}
	require.NoError(t, model.DB.Create(&token).Error)
	bundle, err := service.CreateLoginSession(admin.Id, "password", "127.0.0.1", "test")
	require.NoError(t, err)
	return token, func(method, path, body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:32581"
		req.Header.Set("Authorization", "Bearer "+bundle.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(response, req)
		return response
	}
}

func mediaRetestTestTaskID(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result struct {
		Data struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	require.NotEmpty(t, result.Data.TaskID)
	return result.Data.TaskID
}

type mediaRetestTestModel struct {
	Model         string `json:"model"`
	UpstreamModel string `json:"upstream_model"`
}

type mediaRetestTestOptions struct {
	OriginalChannelID   int                    `json:"original_channel_id"`
	OriginalModel       string                 `json:"original_model"`
	OriginalUnavailable string                 `json:"original_unavailable_reason"`
	AutoModels          []mediaRetestTestModel `json:"auto_models"`
	Channels            []struct {
		ID     int                    `json:"id"`
		Models []mediaRetestTestModel `json:"models"`
	} `json:"channels"`
}

func mediaRetestOptionsResponse(t *testing.T, response *httptest.ResponseRecorder) mediaRetestTestOptions {
	t.Helper()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var result struct {
		Data mediaRetestTestOptions `json:"data"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &result))
	return result.Data
}

func TestAsyncImagePublicAdmissionRecoveryAndIsolation(t *testing.T) {
	oldEstimator := service.EstimateAsyncImageQuotaFunc
	service.EstimateAsyncImageQuotaFunc = func(context.Context, model.Token, service.AsyncImageRequest, string) (int, error) { return 1, nil }
	t.Cleanup(func() { service.EstimateAsyncImageQuotaFunc = oldEstimator })
	gin.SetMode(gin.TestMode)
	oldDB, oldLogs, oldRedis, oldEnabled, oldMemory, oldConsume, oldExport, oldExecutor := model.DB, model.LOG_DB, common.RDB, common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled, common.DataExportEnabled, service.ExecuteAsyncImageFunc
	mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RDB = oldDB, oldLogs, oldRedis
		common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled, common.DataExportEnabled = oldEnabled, oldMemory, oldConsume, oldExport
		service.ExecuteAsyncImageFunc = oldExecutor
		common.SetDatabaseTypes(mainType, logType)
	})
	model.DB = imageRouterDatabase(t, "main")
	model.LOG_DB = imageRouterDatabase(t, "logs")
	imageLogs := model.LOG_DB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	if os.Getenv("ASYNC_IMAGE_TEST_MYSQL_DSN") != "" {
		common.SetDatabaseTypes(common.DatabaseTypeMySQL, common.DatabaseTypeMySQL)
	}
	if os.Getenv("ASYNC_IMAGE_TEST_PG_DSN") != "" {
		common.SetDatabaseTypes(common.DatabaseTypePostgreSQL, common.DatabaseTypePostgreSQL)
	}
	t.Setenv("LOG_SQL_DSN", "")
	master := common.IsMasterNode
	common.IsMasterNode = false
	err := model.InitLogDB()
	common.IsMasterNode = master
	require.NoError(t, err)
	model.LOG_DB = imageLogs
	common.MemoryCacheEnabled, common.LogConsumeEnabled, common.DataExportEnabled = false, true, true
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.CanvasGrant{}, &model.Channel{}, &model.Ability{}, &model.Option{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.QuotaData{}, &model.MediaInputObject{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	require.NoError(t, model.MigrateImageLogs(model.LOG_DB))
	require.NoError(t, model.MigrateImageModels(model.DB))
	require.NoError(t, model.MigrateImageModels(model.DB))
	prefix := "new-api:image-test:" + common.GetUUID()
	t.Setenv("ASYNC_IMAGE_REDIS_PREFIX", prefix)
	var options *redis.Options
	if url := os.Getenv("ASYNC_IMAGE_TEST_REDIS_URL"); url != "" {
		var err error
		options, err = redis.ParseURL(url)
		require.NoError(t, err)
	} else {
		server := miniredis.RunT(t)
		options = &redis.Options{Addr: server.Addr()}
	}
	client := redis.NewClient(options)
	client.AddHook(imageRedisTestHook{prefix: prefix})
	common.RDB, common.RedisEnabled = client, true
	require.NoError(t, client.Ping(context.Background()).Err())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var cursor uint64
		for {
			keys, next, err := client.Scan(ctx, cursor, prefix+":*", 100).Result()
			if err != nil {
				break
			}
			if len(keys) > 0 {
				assert.NoError(t, client.Del(ctx, keys...).Err())
			}
			cursor = next
			if cursor == 0 {
				break
			}
		}
		_ = client.Close()
	})
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
	cfg := service.DefaultImageRuntimeConfig()
	cfg.AsyncEnabled = true
	require.NoError(t, service.SaveImageRuntimeConfig(context.Background(), cfg))
	profile, err := service.SaveImageStorageProfile(context.Background(), model.ImageStorageProfile{Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir(), Active: true}, nil)
	require.NoError(t, err)
	user := model.User{Username: "image-api-user", Group: "default", Status: common.UserStatusEnabled, Quota: 1000}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "imageapitestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000, Group: "default"}
	require.NoError(t, model.DB.Create(&token).Error)
	other := model.Token{UserId: user.Id, Key: "imageapiotherkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000, Group: "default"}
	require.NoError(t, model.DB.Create(&other).Error)
	catalog, err := common.Marshal([]service.ImageModelCapability{{Id: "image-model", MaxOutputImages: 2, MaxReferenceImages: 3, Resolutions: []string{"1K", "2K", "4K"}}})
	require.NoError(t, err)
	policy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "openai"), Group: "default", Platform: "openai", Enabled: true, AsyncEnabled: true, PoolMode: "resolution", Models: string(catalog), Version: 1}
	require.NoError(t, model.DB.Create(&policy).Error)
	channel := model.Channel{Key: "fake-upstream", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Models: "image-model", Group: "default"}
	require.NoError(t, model.DB.Create(&channel).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "image-model", ChannelId: channel.Id, Enabled: true}).Error)
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies(nil))
	SetAsyncImagePublicRouter(engine)
	SetApiRouter(engine)
	request := func(method, path, body, key, credential string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer sk-"+credential)
		request.Header.Set("Content-Type", "application/json")
		if key != "" {
			request.Header.Set("Idempotency-Key", key)
		}
		engine.ServeHTTP(recorder, request)
		return recorder
	}
	body := `{"model":"image-model","prompt":"private image prompt","n":2,"resolution":"1K","aspect_ratio":"1:1"}`
	accepted := request("POST", "/v1/images/generations_oa", body, "request-1", token.Key)
	require.Equal(t, 202, accepted.Code, accepted.Body.String())
	assert.Equal(t, "3", accepted.Header().Get("Retry-After"))
	assert.Equal(t, "no-store", accepted.Header().Get("Cache-Control"))
	var payload struct {
		TaskId string `json:"task_id"`
	}
	require.NoError(t, common.Unmarshal(accepted.Body.Bytes(), &payload))
	require.True(t, strings.HasPrefix(payload.TaskId, "asyncimg_"))
	replay := request("POST", "/v1/images/generations_oa", body, "request-1", token.Key)
	require.Equal(t, 202, replay.Code)
	assert.JSONEq(t, accepted.Body.String(), replay.Body.String())
	changed := request("POST", "/v1/images/generations_oa", body+" ", "request-1", token.Key)
	assert.Equal(t, 409, changed.Code)
	assert.Equal(t, 404, request("GET", "/v1/images/tasks_async/"+payload.TaskId, "", "", other.Key).Code)
	assert.Equal(t, 401, request("GET", "/v1/images/tasks_async/"+payload.TaskId, "", "", "invalidkey").Code)
	var invocations int
	var bitmap bytes.Buffer
	require.NoError(t, png.Encode(&bitmap, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	valid, err := service.ValidateImageBytes(bitmap.Bytes(), "image/png", 1<<20, 100)
	require.NoError(t, err)
	service.ExecuteAsyncImageFunc = func(ctx context.Context, task model.AsyncImageTask, _ service.AsyncImageRequest, selected *model.Channel, _ service.ImageRuntimeConfig, dispatch func() error) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
		invocations++
		require.Equal(t, channel.Id, selected.Id)
		if err := dispatch(); err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		require.NoError(t, model.DB.WithContext(ctx).Model(&model.ImageStorageProfile{}).Where("profile_id = ?", profile.ProfileId).Update("active", false).Error)
		log := model.Log{UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Quota: 50, Type: model.LogTypeConsume, RequestId: "async-image:" + task.TaskId, CreatedAt: time.Now().Unix()}
		encoded, err := common.Marshal(log)
		if err != nil {
			return nil, model.AsyncImageBill{}, err
		}
		return &service.AsyncImageOutput{Images: []service.ImageBytes{valid, valid}}, model.AsyncImageBill{TaskId: task.TaskId, UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, BillingRequestId: log.RequestId, Fingerprint: "fixed-api-bill", Quota: 50, FundingSource: "wallet", LogPayload: string(encoded)}, nil
	}
	require.NoError(t, service.RunAsyncImageTask(context.Background(), payload.TaskId))
	var task model.AsyncImageTask
	require.NoError(t, model.DB.Where("task_id = ?", payload.TaskId).Take(&task).Error)
	assert.Equal(t, model.ImageTaskStorageFailed, task.Status)
	assert.Equal(t, 1, invocations)
	assert.Empty(t, task.RequestCipher)
	require.NoError(t, model.DB.Model(&model.ImageStorageProfile{}).Where("profile_id = ?", profile.ProfileId).Update("active", true).Error)
	require.NoError(t, model.ResumeAsyncImageTask(context.Background(), task))
	require.NoError(t, service.RunAsyncImageTask(context.Background(), payload.TaskId))
	assert.Equal(t, 1, invocations, "post-processing recovery must never regenerate")
	_ = service.RunAsyncImageTask(context.Background(), payload.TaskId)
	assert.Equal(t, 1, invocations)
	query := request("GET", "/v1/tasks_sc/"+payload.TaskId, "", "", token.Key)
	require.Equal(t, 200, query.Code, query.Body.String())
	var success struct {
		Status string              `json:"status"`
		Data   []map[string]string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(query.Body.Bytes(), &success))
	assert.Equal(t, "succeeded", success.Status)
	require.Len(t, success.Data, 2)
	assert.NotContains(t, query.Body.String(), "private image prompt")
	assert.NotContains(t, query.Body.String(), profile.Root)
	resultURL, err := url.Parse(success.Data[0]["url"])
	require.NoError(t, err)
	assert.Empty(t, resultURL.RawQuery)
	assert.Regexp(t, `^/v1/media/files/img_[0-9a-f]{32}\.png$`, resultURL.Path)
	imageResponse := request(http.MethodGet, resultURL.RequestURI(), "", "", "")
	require.Equal(t, http.StatusOK, imageResponse.Code)
	assert.Equal(t, valid.Data, imageResponse.Body.Bytes())
	assert.Equal(t, "image/png", imageResponse.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", imageResponse.Header().Get("X-Content-Type-Options"))
	assert.Contains(t, imageResponse.Header().Get("Cache-Control"), "no-store")
	// Previously issued signed URLs retain their signature and expiry checks.
	var storedResult model.AsyncImageResult
	var storedObject model.ImageStorageObject
	require.NoError(t, model.DB.Where("task_id = ? AND image_index = ?", payload.TaskId, 0).Take(&storedResult).Error)
	require.NoError(t, model.DB.Where("object_id = ?", storedResult.ObjectId).Take(&storedObject).Error)
	legacyLink, err := service.ImageObjectURL(context.Background(), storedObject, "", 3600)
	require.NoError(t, err)
	legacyURL, err := url.Parse(legacyLink)
	require.NoError(t, err)
	tamperedURL := *legacyURL
	tamperedQuery := tamperedURL.Query()
	tamperedQuery.Set("signature", "invalid-signature")
	tamperedURL.RawQuery = tamperedQuery.Encode()
	assert.Equal(t, http.StatusNotFound, request(http.MethodGet, tamperedURL.RequestURI(), "", "", token.Key).Code)
	expiredURL := *legacyURL
	expiredQuery := expiredURL.Query()
	expiredTime := strconv.FormatInt(time.Now().Unix()-1, 10)
	objectID := strings.TrimSuffix(strings.TrimPrefix(expiredURL.Path, "/api/image-objects/"), "/content")
	mac := hmac.New(sha256.New, bytes.Repeat([]byte{4}, 32))
	_, err = mac.Write([]byte("new-api:image-view:" + objectID + ":" + expiredTime))
	require.NoError(t, err)
	expiredQuery.Set("expires", expiredTime)
	expiredQuery.Set("signature", base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
	expiredURL.RawQuery = expiredQuery.Encode()
	assert.Equal(t, http.StatusNotFound, request(http.MethodGet, expiredURL.RequestURI(), "", "", token.Key).Code)
	require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&user).Error)
	assert.Equal(t, 950, user.Quota)
	require.NoError(t, model.DB.Where("id = ?", token.Id).Take(&token).Error)
	assert.Equal(t, 950, token.RemainQuota)
	var logCount int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", "async-image:"+payload.TaskId).Count(&logCount).Error)
	assert.EqualValues(t, 1, logCount)
	// Management ownership is broader than the public submitting-token scope.
	management := gin.New()
	management.GET("/own/:task_id", func(c *gin.Context) { c.Set("id", user.Id); controller.GetImageTask(c, false) })
	management.GET("/foreign/:task_id", func(c *gin.Context) { c.Set("id", user.Id+100); controller.GetImageTask(c, false) })
	for path, status := range map[string]int{"/own/": 200, "/foreign/": 404} {
		recorder := httptest.NewRecorder()
		management.ServeHTTP(recorder, httptest.NewRequest("GET", path+payload.TaskId, nil))
		assert.Equal(t, status, recorder.Code)
	}
	geminiPolicy := policy
	geminiPolicy.Id, geminiPolicy.Platform = 0, "gemini"
	geminiPolicy.PolicyKey = service.ImageIdentityHash("default", "gemini")
	geminiPolicy.AsyncEnabled = false
	require.NoError(t, model.DB.Create(&geminiPolicy).Error)
	geminiChannel := channel
	geminiChannel.Id, geminiChannel.Type = 0, constant.ChannelTypeGemini
	geminiMapping := `{"image-model":"gemini-2.5-flash-image"}`
	geminiChannel.ModelMapping = &geminiMapping
	require.NoError(t, model.DB.Create(&geminiChannel).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "image-model", ChannelId: geminiChannel.Id, Enabled: true}).Error)
	assert.Equal(t, 403, request("POST", "/v1/uploads/images_sc", "{}", "disabled-upload", token.Key).Code)
	var ticketCount int64
	require.NoError(t, model.DB.Model(&model.ImageUploadAdmissionTicket{}).Where("token_id = ?", token.Id).Count(&ticketCount).Error)
	assert.Zero(t, ticketCount, "disabled policy must not consume an attempt")
	require.NoError(t, model.DB.Model(&model.ImageGroupPolicy{}).Where("id = ?", geminiPolicy.Id).Update("async_enabled", true).Error)
	cfg.UploadsPerMinute = 4
	require.NoError(t, service.SaveImageRuntimeConfig(context.Background(), cfg))
	// The validator accepts a short trailer and stores only the canonical image.
	uploadBytes := append(append([]byte(nil), valid.Data...), []byte("trailer")...)
	upload := imageUploadRequest(t, engine, uploadBytes, "../original.png", "upload-1", token.Key)
	require.Equal(t, 200, upload.Code, upload.Body.String())
	var input model.ImageInputObject
	require.NoError(t, model.DB.Where("token_id = ? AND key_hash = ?", token.Id, service.ImageIdentityHash("upload-1")).Take(&input).Error)
	assert.EqualValues(t, len(valid.Data), input.ByteSize)
	var uploadObject model.ImageStorageObject
	require.NoError(t, model.DB.Where("object_id = ?", input.ObjectId).Take(&uploadObject).Error)
	assert.EqualValues(t, len(valid.Data), uploadObject.ByteSize)
	var uploadIntent model.ImageUploadIntent
	require.NoError(t, model.DB.Where("intent_key = ?", input.IntentKey).Take(&uploadIntent).Error)
	assert.EqualValues(t, len(valid.Data), uploadIntent.ByteSize)
	var uploaded struct {
		URL       string `json:"url"`
		CreatedAt int64  `json:"created_at"`
	}
	require.NoError(t, common.Unmarshal(upload.Body.Bytes(), &uploaded))
	replayUpload := imageUploadRequest(t, engine, uploadBytes, "original.png", "upload-1", token.Key)
	require.Equal(t, 200, replayUpload.Code, replayUpload.Body.String())
	var resigned struct {
		URL       string `json:"url"`
		CreatedAt int64  `json:"created_at"`
	}
	require.NoError(t, common.Unmarshal(replayUpload.Body.Bytes(), &resigned))
	assert.Equal(t, uploaded.CreatedAt, resigned.CreatedAt)
	originalURL, err := url.Parse(uploaded.URL)
	require.NoError(t, err)
	resignedURL, err := url.Parse(resigned.URL)
	require.NoError(t, err)
	assert.Equal(t, originalURL.Path, resignedURL.Path, "re-signing preserves stable object identity")
	assert.Equal(t, "true", replayUpload.Header().Get("X-Idempotency-Replayed"))
	assert.Equal(t, 409, imageUploadRequest(t, engine, valid.Data, "different.png", "upload-1", token.Key).Code)
	assert.Equal(t, 400, request("POST", "/v1/uploads/images_sc", "{}", "bad-upload", token.Key).Code)
	limited := request("POST", "/v1/uploads/images_sc", "{}", "limited-upload", token.Key)
	assert.Equal(t, 429, limited.Code)
	assert.Equal(t, "60", limited.Header().Get("Retry-After"))
	scBody, err := common.Marshal(map[string]any{"model": "image-model", "prompt": "Edit the test original", "image_urls": []string{uploaded.URL}, "resolution": "1K", "ratio": "1:1"})
	require.NoError(t, err)
	assert.Equal(t, 202, request("POST", "/v1/images/generations_sc", string(scBody), "sc-generation", token.Key).Code)
	assert.Equal(t, 400, request("POST", "/v1/images/generations_sc", string(scBody), "sc-cross-token", other.Key).Code)
	bbBody, err := common.Marshal(map[string]any{"model": "image-model", "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Edit the test original"}, map[string]any{"type": "image_url", "image_url": map[string]string{"url": uploaded.URL}}}}}})
	require.NoError(t, err)
	assert.Equal(t, 202, request("POST", "/v1/chat/completions_gm", string(bbBody), "bb-generation", token.Key).Code)
	editBody, err := common.Marshal(map[string]any{"model": "image-model", "prompt": "Edit the original", "images": []any{map[string]string{"image_url": uploaded.URL}}})
	require.NoError(t, err)
	assert.Equal(t, 202, request("POST", "/v1/images/edits_oa", string(editBody), "oa-edit", token.Key).Code)
	t.Run("operator retests a failed image with the original reference", func(t *testing.T) {
		operator, admin := mediaRetestTestOperator(t, engine, "image")
		prompt := strings.Repeat("远山", 90) + "\nsecond line sk-" + strings.Repeat("A", 36)
		original, err := common.Marshal(map[string]any{"model": "image-model", "prompt": prompt, "images": []map[string]string{{"image_url": uploaded.URL}}, "size": "1024x1024"})
		require.NoError(t, err)
		accepted := request(http.MethodPost, "/v1/images/edits_oa", string(original), "retest-source-image", token.Key)
		require.Equal(t, http.StatusAccepted, accepted.Code, accepted.Body.String())
		var sourceID struct {
			TaskID string `json:"task_id"`
		}
		require.NoError(t, common.Unmarshal(accepted.Body.Bytes(), &sourceID))
		var source model.AsyncImageTask
		require.NoError(t, model.DB.Where("task_id = ?", sourceID.TaskID).Take(&source).Error)
		actionPath := "/api/admin/media-tasks/" + source.TaskId + "/retest"
		optionsBase := "/api/admin/media-tasks/" + source.TaskId + "/retest-options?token_id="
		optionsPath := optionsBase + strconv.Itoa(operator.Id)
		assert.Equal(t, http.StatusConflict, admin(http.MethodGet, optionsPath, "").Code)
		require.NoError(t, model.TerminateAsyncImageTask(t.Context(), source))
		require.NoError(t, model.DB.Model(&source).Update("channel_id", channel.Id).Error)
		beforeDispatch := mediaRetestOptionsResponse(t, admin(http.MethodGet, optionsPath, ""))
		assert.Equal(t, channel.Id, beforeDispatch.OriginalChannelID)
		assert.Equal(t, "image-model", beforeDispatch.OriginalModel)
		assert.Empty(t, beforeDispatch.OriginalUnavailable)

		former := model.Channel{Name: "Previous image dispatch", Key: "former-upstream", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusManuallyDisabled, Models: "image-model", Group: "default"}
		require.NoError(t, model.DB.Create(&former).Error)
		attemptHistory, err := common.Marshal([]service.ImageChannelAttempt{{ChannelId: channel.Id, Dispatched: true}, {ChannelId: former.Id, Dispatched: true}, {ChannelId: channel.Id}})
		require.NoError(t, err)
		require.NoError(t, model.DB.Model(&source).Updates(map[string]any{"attempts": string(attemptHistory), "dispatched_at": time.Now().Unix()}).Error)

		const selectedModel = "image-retest-alternate"
		const unsupportedModel = "image-retest-text-only"
		const upstreamModel = "image-engine-v2"
		retestCatalog, err := common.Marshal([]service.ImageModelCapability{
			{Id: "image-model", MaxOutputImages: 2, MaxReferenceImages: 3, Resolutions: []string{"1K", "2K", "4K"}},
			{Id: selectedModel, MaxOutputImages: 2, MaxReferenceImages: 3, Resolutions: []string{"1K"}},
			{Id: unsupportedModel, MaxOutputImages: 2, Resolutions: []string{"1K"}},
		})
		require.NoError(t, err)
		require.NoError(t, model.DB.Model(&policy).Update("models", string(retestCatalog)).Error)
		t.Cleanup(func() { require.NoError(t, model.DB.Model(&policy).Update("models", string(catalog)).Error) })
		alternate := model.Channel{Name: "Alternate image dispatch", Key: "alternate-upstream", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Models: selectedModel + "," + unsupportedModel, Group: "default", ModelMapping: common.GetPointer(`{"image-retest-alternate":"image-engine-v2"}`)}
		require.NoError(t, model.DB.Create(&alternate).Error)
		for _, name := range []string{selectedModel, unsupportedModel} {
			require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: name, ChannelId: alternate.Id, Enabled: true}).Error)
		}
		restricted := model.Token{UserId: operator.UserId, Name: "Restricted retest", Key: "restrictedimageretest", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000000, Group: "default", ModelLimitsEnabled: true, ModelLimits: "image-model"}
		require.NoError(t, model.DB.Create(&restricted).Error)
		assert.Equal(t, http.StatusUnauthorized, request(http.MethodGet, optionsPath, "", "", token.Key).Code)
		assert.Equal(t, http.StatusForbidden, admin(http.MethodGet, optionsBase+strconv.Itoa(token.Id), "").Code)
		options := mediaRetestOptionsResponse(t, admin(http.MethodGet, optionsPath, ""))
		assert.Equal(t, former.Id, options.OriginalChannelID)
		assert.NotEmpty(t, options.OriginalUnavailable)
		assert.Contains(t, options.AutoModels, mediaRetestTestModel{Model: "image-model"})
		var alternateOptions []mediaRetestTestModel
		for _, choice := range options.Channels {
			assert.NotEqual(t, former.Id, choice.ID)
			if choice.ID == alternate.Id {
				alternateOptions = choice.Models
			}
		}
		require.Equal(t, []mediaRetestTestModel{{Model: selectedModel, UpstreamModel: upstreamModel}}, alternateOptions)
		restrictedOptions := mediaRetestOptionsResponse(t, admin(http.MethodGet, optionsBase+strconv.Itoa(restricted.Id), ""))
		for _, choice := range restrictedOptions.Channels {
			assert.NotEqual(t, alternate.Id, choice.ID)
		}
		var sourceBalance model.User
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&sourceBalance).Error)
		detailPath := "/api/admin/async-image-tasks/" + source.TaskId + "/request"
		retained := admin(http.MethodGet, detailPath, "")
		require.Equal(t, http.StatusOK, retained.Code, retained.Body.String())
		assert.Contains(t, retained.Body.String(), `\nsecond line`)
		assert.NotContains(t, retained.Body.String(), strings.Repeat("A", 36))
		assert.NotContains(t, retained.Body.String(), uploaded.URL)
		assert.Equal(t, http.StatusUnauthorized, request(http.MethodGet, detailPath, "", "", token.Key).Code)
		post := fmt.Sprintf(`{"token_id":%d,"idempotency_key":"test-media-retest-image","channel_id":%d,"model":%q}`, operator.Id, alternate.Id, selectedModel)
		wrongKey := fmt.Sprintf(`{"token_id":%d,"idempotency_key":"test-media-retest-image"}`, token.Id)
		assert.Equal(t, http.StatusForbidden, admin(http.MethodPost, actionPath, wrongKey).Code)
		invalid := admin(http.MethodPost, actionPath, strings.Replace(post, selectedModel, unsupportedModel, 1))
		assert.GreaterOrEqual(t, invalid.Code, http.StatusBadRequest, invalid.Body.String())
		assert.Less(t, invalid.Code, http.StatusInternalServerError, invalid.Body.String())
		assert.Contains(t, strings.ToLower(invalid.Body.String()), "reference")
		newID := mediaRetestTestTaskID(t, admin(http.MethodPost, actionPath, post))
		assert.NotEqual(t, source.TaskId, newID)
		assert.Equal(t, newID, mediaRetestTestTaskID(t, admin(http.MethodPost, actionPath, post)))
		auto := fmt.Sprintf(`{"token_id":%d,"idempotency_key":"test-media-retest-image","channel_id":0,"model":"image-model"}`, operator.Id)
		changedSelection := admin(http.MethodPost, actionPath, auto)
		assert.Equal(t, http.StatusConflict, changedSelection.Code, changedSelection.Body.String())
		assert.Contains(t, changedSelection.Body.String(), "idempotency_conflict")
		autoID := mediaRetestTestTaskID(t, admin(http.MethodPost, actionPath, strings.Replace(auto, "test-media-retest-image", "new-media-retest-image-auto", 1)))
		var autoTask model.AsyncImageTask
		require.NoError(t, model.DB.Where("task_id = ?", autoID).Take(&autoTask).Error)
		assert.Equal(t, "image-model", autoTask.Model)
		require.NoError(t, model.TerminateAsyncImageTask(t.Context(), autoTask))
		var target model.AsyncImageTask
		require.NoError(t, model.DB.Where("task_id = ?", newID).Take(&target).Error)
		assert.Equal(t, operator.UserId, target.UserId)
		assert.Equal(t, operator.Id, target.TokenId)
		assert.Equal(t, selectedModel, target.Model)
		var inputs []model.ImageInputTaskReference
		require.NoError(t, model.DB.Where("task_id = ?", newID).Find(&inputs).Error)
		require.Len(t, inputs, 1)
		assert.NotEqual(t, input.InputId, inputs[0].InputId)
		previousExecute := service.ExecuteAsyncImageFunc
		t.Cleanup(func() { service.ExecuteAsyncImageFunc = previousExecute })
		service.ExecuteAsyncImageFunc = func(ctx context.Context, task model.AsyncImageTask, received service.AsyncImageRequest, ch *model.Channel, _ service.ImageRuntimeConfig, dispatch func() error) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
			assert.Equal(t, prompt, received.Prompt)
			assert.Equal(t, "1024x1024", received.Size)
			assert.Equal(t, alternate.Id, ch.Id)
			mapped, err := service.ResolveImageChannelUpstreamModel(*ch, selectedModel)
			require.NoError(t, err)
			assert.Equal(t, upstreamModel, mapped)
			require.NoError(t, dispatch())
			log, err := common.Marshal(model.Log{UserId: task.UserId, TokenId: task.TokenId, ChannelId: ch.Id, Quota: 50, Type: model.LogTypeConsume, RequestId: "async-image:" + task.TaskId, CreatedAt: time.Now().Unix()})
			require.NoError(t, err)
			return &service.AsyncImageOutput{Images: []service.ImageBytes{valid}}, model.AsyncImageBill{TaskId: task.TaskId, UserId: task.UserId, TokenId: task.TokenId, ChannelId: ch.Id, BillingRequestId: "async-image:" + task.TaskId, Fingerprint: "fixed-retest-image-bill", Quota: 50, FundingSource: "wallet", LogPayload: string(log)}, nil
		}
		require.NoError(t, service.RunAsyncImageTask(t.Context(), newID))
		var wallet model.User
		require.NoError(t, model.DB.Where("id = ?", operator.UserId).Take(&wallet).Error)
		assert.Equal(t, 9999950, wallet.Quota)
		wallet = model.User{}
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&wallet).Error)
		assert.Equal(t, sourceBalance.Quota, wallet.Quota)
		var sourceToken model.Token
		require.NoError(t, model.DB.Where("id = ?", token.Id).Take(&sourceToken).Error)
		assert.Equal(t, token.RemainQuota, sourceToken.RemainQuota)
		var audit model.AuditLog
		require.NoError(t, model.LOG_DB.Where("user_id = ? AND action = ?", operator.UserId, "media_task.retest").Take(&audit).Error)
		assert.NotContains(t, audit.Content, prompt)
		require.NotNil(t, audit.Other.Op)
		var recordedSelection struct {
			ChannelID int    `json:"channel_id"`
			Model     string `json:"model"`
		}
		auditParams, err := common.Marshal(audit.Other.Op.Params)
		require.NoError(t, err)
		require.NoError(t, common.Unmarshal(auditParams, &recordedSelection))
		assert.Equal(t, alternate.Id, recordedSelection.ChannelID)
		assert.Equal(t, selectedModel, recordedSelection.Model)
		snapshot, err := model.GetRetainedMediaReplaySnapshot(t.Context(), model.MediaReplayImage, source.TaskId, time.Now().Unix())
		require.NoError(t, err)
		assert.Equal(t, int64(86400), snapshot.RetainUntil-snapshot.FailedAt)
		require.NoError(t, model.DB.Model(&snapshot).Update("retain_until", time.Now().Unix()-1).Error)
		assert.Equal(t, http.StatusNotFound, admin(http.MethodGet, detailPath, "").Code)
		assert.Equal(t, http.StatusGone, admin(http.MethodGet, optionsPath, "").Code)
		assert.Equal(t, http.StatusGone, admin(http.MethodPost, actionPath, strings.Replace(post, "test-media-retest-image", "second-media-retest-image", 1)).Code)
		assert.Equal(t, newID, mediaRetestTestTaskID(t, admin(http.MethodPost, actionPath, post)))
	})
	require.NoError(t, model.DB.Model(&model.ImageInputObject{}).Where("token_id = ?", token.Id).Update("expires_at", time.Now().Unix()-1).Error)
	assert.Equal(t, 400, request("POST", "/v1/images/generations_sc", string(scBody), "sc-tombstone", token.Key).Code)
	cfg.InputBytesPerKey = int64(len(valid.Data)) - 1
	require.NoError(t, service.SaveImageRuntimeConfig(context.Background(), cfg))
	assert.Equal(t, 409, imageUploadRequest(t, engine, valid.Data, "quota.png", "upload-quota", other.Key).Code)
	panicAdmission := request("POST", "/v1/images/generations_oa", body, "panic-after-dispatch", token.Key)
	require.Equal(t, 202, panicAdmission.Code)
	var interrupted struct {
		TaskId string `json:"task_id"`
	}
	require.NoError(t, common.Unmarshal(panicAdmission.Body.Bytes(), &interrupted))
	service.ExecuteAsyncImageFunc = func(_ context.Context, _ model.AsyncImageTask, _ service.AsyncImageRequest, _ *model.Channel, _ service.ImageRuntimeConfig, dispatch func() error) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
		require.NoError(t, dispatch())
		panic("synthetic interruption after dispatch")
	}
	assert.Error(t, service.RunAsyncImageTask(context.Background(), interrupted.TaskId))
	require.NoError(t, model.DB.Model(&model.AsyncImageTask{}).Where("task_id = ?", interrupted.TaskId).Update("lease_expires_at", time.Now().Unix()-1).Error)
	require.NoError(t, model.RecoverAsyncImageTasks(context.Background(), 100, cfg.ExecutionTimeout, 0))
	var unknown model.AsyncImageTask
	require.NoError(t, model.DB.Where("task_id = ?", interrupted.TaskId).Take(&unknown).Error)
	assert.Equal(t, model.ImageTaskExecutionUnknown, unknown.Status)
	assert.Empty(t, unknown.RequestCipher)
	assert.ErrorIs(t, service.RunAsyncImageTask(context.Background(), interrupted.TaskId), model.ErrImageConflict)
	for _, tc := range []struct {
		name                      string
		updates                   map[string]any
		queryStatus, submitStatus int
	}{
		{"expired", map[string]any{"expired_time": time.Now().Unix() - 1}, 401, 401},
		{"IP denied", map[string]any{"expired_time": -1, "allow_ips": "127.0.0.1"}, 403, 403},
		{"exhausted read only", map[string]any{"allow_ips": nil, "status": common.TokenStatusExhausted}, 200, 401},
		{"disabled", map[string]any{"status": common.TokenStatusDisabled}, 401, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Updates(tc.updates).Error)
			assert.Equal(t, tc.queryStatus, request("GET", "/v1/images/tasks_async/"+payload.TaskId, "", "", token.Key).Code)
			assert.Equal(t, tc.submitStatus, request("POST", "/v1/images/generations_oa", body, common.GetUUID(), token.Key).Code)
		})
	}
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Update("status", common.TokenStatusEnabled).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Update("remain_quota", 0).Error)
	require.NoError(t, client.HSet(t.Context(), "token:"+common.GenerateHMAC(token.Key), "RemainQuota", 0).Err())
	require.NoError(t, model.AdjustUserQuotaDurable(user.Id, -user.Quota))
	oldPrices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { assert.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrices)) })
	priceMap := ratio_setting.GetModelPriceCopy()
	priceMap["image-model"] = 0
	encodedPrices, err := common.Marshal(priceMap)
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encodedPrices)))
	countToken := constant.CountToken
	constant.CountToken = false
	t.Cleanup(func() { constant.CountToken = countToken })
	service.EstimateAsyncImageQuotaFunc = relay.EstimateAsyncImageQuota
	free := request("POST", "/v1/images/generations_oa", body, "free-model", token.Key)
	assert.Equal(t, 202, free.Code, free.Body.String())
	priceMap["image-model"] = 0.01
	encodedPrices, err = common.Marshal(priceMap)
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encodedPrices)))
	paid := request("POST", "/v1/images/generations_oa", body, "paid-model", token.Key)
	assert.Equal(t, 403, paid.Code, paid.Body.String())
	t.Run("native upstream billing and ambiguous response", func(t *testing.T) {
		service.InitHttpClient()
		var responseBody atomic.Value
		var expectedPath atomic.Value
		var responseRequestID atomic.Value
		var responseStatus atomic.Int64
		var calls atomic.Int64
		expectedPath.Store("/v1/images/generations")
		responseRequestID.Store("")
		responseStatus.Store(http.StatusOK)
		responseBody.Store(`{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(valid.Data) + `"},{"b64_json":"` + base64.StdEncoding.EncodeToString(valid.Data) + `"}]}`)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, expectedPath.Load().(string), r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			if requestID := responseRequestID.Load().(string); requestID != "" {
				w.Header().Set("X-Goog-Request-Id", requestID)
			}
			w.WriteHeader(int(responseStatus.Load()))
			_, _ = w.Write([]byte(responseBody.Load().(string)))
		}))
		defer upstream.Close()
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("base_url", upstream.URL).Error)
		require.NoError(t, model.AdjustUserQuotaDurable(user.Id, 1000000))
		// This fixture allocates token quota; it is not a usage refund. Keep
		// the existing cache balance aligned without changing UsedQuota.
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Update("remain_quota", 1000000).Error)
		require.NoError(t, client.HSet(t.Context(), "token:"+common.GenerateHMAC(token.Key), "RemainQuota", 1000000).Err())
		service.ExecuteAsyncImageFunc = func(ctx context.Context, task model.AsyncImageTask, native service.AsyncImageRequest, selected *model.Channel, runtime service.ImageRuntimeConfig, dispatch func() error) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
			images, bill, err := relay.ExecuteAsyncImage(ctx, task, native, selected, runtime, dispatch)
			if err == nil {
				err = model.DB.Model(&model.ImageStorageProfile{}).Where("profile_id = ?", profile.ProfileId).Update("active", false).Error
			}
			return images, bill, err
		}
		realAdmission := request("POST", "/v1/images/generations_oa", body, "native-upstream", token.Key)
		require.Equal(t, 202, realAdmission.Code, realAdmission.Body.String())
		var nativeTask struct {
			TaskId string `json:"task_id"`
		}
		require.NoError(t, common.Unmarshal(realAdmission.Body.Bytes(), &nativeTask))
		require.NoError(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId))
		task = model.AsyncImageTask{}
		require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&task).Error)
		require.Equal(t, model.ImageTaskStorageFailed, task.Status, "native execution failed: %s %s", task.ErrorCode, task.ErrorMessage)
		var fixed model.AsyncImageBill
		require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&fixed).Error)
		assert.Equal(t, 10000, fixed.Quota, "two actual images, native upstream reports no token usage")
		require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&task).Error)
		require.Equal(t, model.ImageTaskStorageFailed, task.Status)
		assert.EqualValues(t, 1, calls.Load())
		// A later price change cannot change an already persisted bill.
		priceMap["image-model"] = 0.02
		prices, err := common.Marshal(priceMap)
		require.NoError(t, err)
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(prices)))
		require.NoError(t, model.DB.Model(&model.ImageStorageProfile{}).Where("profile_id = ?", profile.ProfileId).Update("active", true).Error)
		require.NoError(t, model.ResumeAsyncImageTask(context.Background(), task))
		require.NoError(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId))
		assert.ErrorIs(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId), model.ErrImageConflict)
		assert.EqualValues(t, 1, calls.Load(), "postprocessing and duplicate delivery never call upstream again")
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&user).Error)
		require.NoError(t, model.DB.Where("id = ?", token.Id).Take(&token).Error)
		assert.Equal(t, 990000, user.Quota)
		assert.Equal(t, 990000, token.RemainQuota)
		var consume model.Log
		require.NoError(t, model.LOG_DB.Where("request_id = ?", fixed.BillingRequestId).Take(&consume).Error)
		assert.Equal(t, 10000, consume.Quota)
		assert.Zero(t, consume.PromptTokens)
		assert.Zero(t, consume.CompletionTokens)
		require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", fixed.BillingRequestId).Count(&logCount).Error)
		assert.EqualValues(t, 1, logCount)
		// A broken HTTP 200 body can follow billable generation. Never retry it.
		service.ExecuteAsyncImageFunc = relay.ExecuteAsyncImage
		responseBody.Store(`{"data":[`)
		broken := request("POST", "/v1/images/generations_oa", body, "native-broken-response", token.Key)
		require.Equal(t, 202, broken.Code, broken.Body.String())
		require.NoError(t, common.Unmarshal(broken.Body.Bytes(), &nativeTask))
		require.NoError(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId))
		task = model.AsyncImageTask{}
		require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&task).Error)
		assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
		assert.Zero(t, task.NextAttemptAt)
		operator, admin := mediaRetestTestOperator(t, engine, "unknown")
		retained := admin(http.MethodGet, "/api/admin/async-image-tasks/"+task.TaskId+"/request", "")
		require.Equal(t, http.StatusOK, retained.Code, "unknown execution retains encrypted diagnostics")
		assert.Contains(t, retained.Body.String(), "private image prompt")
		post := fmt.Sprintf(`{"token_id":%d,"idempotency_key":"test-media-retest-unconfirmed"}`, operator.Id)
		retest := admin(http.MethodPost, "/api/admin/media-tasks/"+task.TaskId+"/retest", post)
		assert.Equal(t, http.StatusConflict, retest.Code)
		assert.Contains(t, retest.Body.String(), "not_confirmed_failed")
		assert.ErrorIs(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId), model.ErrImageConflict)
		assert.EqualValues(t, 2, calls.Load())
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&user).Error)
		assert.Equal(t, 970000, user.Quota, "ambiguous generation retains its reservation until reconciliation")
		var unknownBill model.AsyncImageBill
		require.NoError(t, model.DB.Where("task_id = ?", task.TaskId).Take(&unknownBill).Error)
		assert.Equal(t, "reserved", unknownBill.Status)
		assert.Equal(t, 20000, unknownBill.ReservedQuota)
		assert.ErrorIs(t, model.TerminateAsyncImageTask(t.Context(), task), model.ErrImageConflict)
		require.NoError(t, model.TerminateAsyncImageTaskAfterReconciliation(t.Context(), task))
		// Gemini uses its native protocol and the same durable settlement chain.
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", geminiChannel.Id).Update("base_url", upstream.URL).Error)
		expectedPath.Store("/v1beta/models/gemini-2.5-flash-image:generateContent")
		inline := map[string]any{"inlineData": map[string]string{"mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(valid.Data)}}
		geminiResponse, err := common.Marshal(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{inline, inline}}}}, "usageMetadata": map[string]int{"promptTokenCount": 10, "candidatesTokenCount": 20, "totalTokenCount": 30}})
		require.NoError(t, err)
		responseBody.Store(string(geminiResponse))
		gmBody := `{"model":"image-model","messages":[{"role":"user","content":"Generate test images"}]}`
		gmAdmission := request("POST", "/v1/chat/completions_gm", gmBody, "native-gemini", token.Key)
		require.Equal(t, 202, gmAdmission.Code, gmAdmission.Body.String())
		require.NoError(t, common.Unmarshal(gmAdmission.Body.Bytes(), &nativeTask))
		require.NoError(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId))
		task = model.AsyncImageTask{}
		require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&task).Error)
		require.Equal(t, model.ImageTaskSucceeded, task.Status, "%s %s", task.ErrorCode, task.ErrorMessage)
		assert.Equal(t, 2, task.ImageCount)
		assert.Equal(t, 20000, task.Quota)
		assert.ErrorIs(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId), model.ErrImageConflict)
		assert.EqualValues(t, 3, calls.Load())
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&user).Error)
		require.NoError(t, model.DB.Where("id = ?", token.Id).Take(&token).Error)
		assert.Equal(t, 970000, user.Quota)
		assert.Equal(t, 970000, token.RemainQuota)
		// Gemini failures must be classified from the original provider message,
		// while persisted diagnostics remain safe for public and admin views.
		responseStatus.Store(http.StatusBadRequest)
		responseRequestID.Store("gemini-provider-request-611")
		responseBody.Store(`{"error":{"code":"too_many_reference_images","message":"image: at most 8 images are allowed; Bearer private-key; https://signed.example/path?secret=token","status":"INVALID_ARGUMENT"}}`)
		gmRejected := request("POST", "/v1/chat/completions_gm", gmBody, "native-gemini-rejected", token.Key)
		require.Equal(t, 202, gmRejected.Code, gmRejected.Body.String())
		require.NoError(t, common.Unmarshal(gmRejected.Body.Bytes(), &nativeTask))
		require.NoError(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId))
		task = model.AsyncImageTask{}
		require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&task).Error)
		assert.Equal(t, model.ImageTaskFailed, task.Status)
		assert.Equal(t, 611, task.PublicErrorCode)
		assert.Contains(t, task.ErrorMessage, "at most 8 images are allowed")
		assert.NotContains(t, task.ErrorMessage, "private-key")
		assert.NotContains(t, task.ErrorMessage, "signed.example")
		var geminiAttempts []service.ImageChannelAttempt
		require.NoError(t, common.UnmarshalJsonStr(task.Attempts, &geminiAttempts))
		require.NotEmpty(t, geminiAttempts)
		geminiAttempt := geminiAttempts[len(geminiAttempts)-1]
		assert.Equal(t, http.StatusBadRequest, geminiAttempt.HTTPStatus)
		assert.Equal(t, "too_many_reference_images", geminiAttempt.ProviderCode)
		assert.Equal(t, "INVALID_ARGUMENT", geminiAttempt.ProviderStatus)
		assert.Equal(t, "gemini-provider-request-611", geminiAttempt.UpstreamRequestID)
		assert.Equal(t, task.ErrorMessage, geminiAttempt.ErrorMessage)
		gmRejectedQuery := request("GET", "/v1/tasks_sc/"+nativeTask.TaskId, "", "", token.Key)
		require.Equal(t, 200, gmRejectedQuery.Code, gmRejectedQuery.Body.String())
		var rejectedResult struct {
			Status       string `json:"status"`
			ErrorCode    int    `json:"error_code"`
			ErrorMessage string `json:"error_message"`
			FailReason   string `json:"fail_reason"`
		}
		require.NoError(t, common.Unmarshal(gmRejectedQuery.Body.Bytes(), &rejectedResult))
		assert.Equal(t, "failed", rejectedResult.Status)
		assert.Equal(t, 611, rejectedResult.ErrorCode)
		assert.Equal(t, rejectedResult.ErrorMessage, rejectedResult.FailReason)
		assert.Contains(t, rejectedResult.FailReason, task.ErrorMessage)
		responseStatus.Store(http.StatusOK)
		responseRequestID.Store("")
		responseBody.Store(`{"candidates":[`)
		gmBroken := request("POST", "/v1/chat/completions_gm", gmBody, "native-gemini-broken", token.Key)
		require.Equal(t, 202, gmBroken.Code, gmBroken.Body.String())
		require.NoError(t, common.Unmarshal(gmBroken.Body.Bytes(), &nativeTask))
		require.NoError(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId))
		task = model.AsyncImageTask{}
		require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&task).Error)
		assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
		assert.ErrorIs(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId), model.ErrImageConflict)
		assert.EqualValues(t, 5, calls.Load())
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&user).Error)
		assert.Equal(t, 960000, user.Quota, "Gemini ambiguous execution keeps its estimated reservation")
		require.NoError(t, model.TerminateAsyncImageTaskAfterReconciliation(t.Context(), task))
		pricing := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
		previousPricing := *pricing
		defer func() { *pricing = previousPricing }()
		*pricing = billing_setting.BillingSetting{BillingMode: map[string]string{"image-model": billing_setting.BillingModeTieredExpr}, BillingExpr: map[string]string{"image-model": `tier("tokens", p * 2 + c * 8)`}}
		for _, platform := range []string{"gemini", "openai"} {
			path, nativeBody := "/v1/chat/completions_gm", gmBody
			responseBody.Store(string(geminiResponse))
			if platform == "openai" {
				path, nativeBody = "/v1/images/generations_oa", body
				expectedPath.Store("/v1/images/generations")
				upstreamBody, err := common.Marshal(map[string]any{"data": []any{map[string]string{"b64_json": base64.StdEncoding.EncodeToString(valid.Data)}, map[string]string{"b64_json": base64.StdEncoding.EncodeToString(valid.Data)}}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 20, "total_tokens": 30}})
				require.NoError(t, err)
				responseBody.Store(string(upstreamBody))
			}
			qualified := request("POST", path, nativeBody, "native-token-priced-"+platform, token.Key)
			require.Equal(t, 202, qualified.Code, qualified.Body.String())
			require.NoError(t, common.Unmarshal(qualified.Body.Bytes(), &nativeTask))
			require.NoError(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId))
			task = model.AsyncImageTask{}
			require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&task).Error)
			require.Equal(t, model.ImageTaskSucceeded, task.Status, "%s %s", task.ErrorCode, task.ErrorMessage)
			assert.Equal(t, 90, task.Quota, "actual input/output tokens are charged once across both images")
			assert.ErrorIs(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId), model.ErrImageConflict)
			// Fixed image pricing above permits absent usage. Paid token pricing
			// must neither treat it as free nor replace it with a local estimate.
			if platform == "gemini" {
				missing, err := common.Marshal(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{inline, inline}}}}})
				require.NoError(t, err)
				responseBody.Store(string(missing))
			} else {
				responseBody.Store(`{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(valid.Data) + `"},{"b64_json":"` + base64.StdEncoding.EncodeToString(valid.Data) + `"}]}`)
			}
			missing := request("POST", path, nativeBody, "native-missing-usage-"+platform, token.Key)
			require.Equal(t, 202, missing.Code, missing.Body.String())
			require.NoError(t, common.Unmarshal(missing.Body.Bytes(), &nativeTask))
			require.NoError(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId))
			task = model.AsyncImageTask{}
			require.NoError(t, model.DB.Where("task_id = ?", nativeTask.TaskId).Take(&task).Error)
			assert.Equal(t, model.ImageTaskInvoking, task.Status)
			assert.Positive(t, task.UpstreamSucceededAt, "usable outputs are known even when billing usage is missing")
			assert.NotEmpty(t, task.RequestCipher, "local recovery keeps the accepted output")
			assert.ErrorIs(t, service.RunAsyncImageTask(context.Background(), nativeTask.TaskId), model.ErrImageConflict)
			var held model.AsyncImageBill
			require.NoError(t, model.DB.Where("task_id = ?", task.TaskId).Take(&held).Error)
			assert.Equal(t, "reserved", held.Status)
			assert.Positive(t, held.ReservedQuota, "missing usage cannot turn accepted work into a free request")
			require.NoError(t, model.TerminateAsyncImageTask(t.Context(), task))
		}
		assert.EqualValues(t, 9, calls.Load())
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&user).Error)
		require.NoError(t, model.DB.Where("id = ?", token.Id).Take(&token).Error)
		assert.Equal(t, 969820, user.Quota)
		assert.Equal(t, 969820, token.RemainQuota)
	})

	t.Run("async-video-local-recovery-and-range", func(t *testing.T) {
		service.InitHttpClient()
		require.NoError(t, model.AdjustUserQuotaDurable(user.Id, 1000000))
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Update("remain_quota", 1000000).Error)
		require.NoError(t, client.HSet(t.Context(), "token:"+common.GenerateHMAC(token.Key), "RemainQuota", 1000000).Err())
		require.NoError(t, model.DB.AutoMigrate(&model.Task{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.MediaArtifactObject{}))
		previousSubmit, previousPersist, previousAdaptor := service.SubmitAsyncVideoFunc, service.PersistAsyncVideoFunc, service.GetTaskAdaptorFunc
		service.SubmitAsyncVideoFunc, service.PersistAsyncVideoFunc = controller.ExecuteAsyncVideo, controller.PersistAsyncVideo
		service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(platform) }
		t.Cleanup(func() {
			service.SubmitAsyncVideoFunc, service.PersistAsyncVideoFunc, service.GetTaskAdaptorFunc = previousSubmit, previousPersist, previousAdaptor
		})
		originalFetch := *system_setting.GetFetchSetting()
		system_setting.GetFetchSetting().AllowPrivateIp = true
		system_setting.GetFetchSetting().AllowedPorts = []string{"1-65535"}
		t.Cleanup(func() { *system_setting.GetFetchSetting() = originalFetch })
		oldSecret := common.CryptoSecret
		common.CryptoSecret = "video-end-to-end-signing-secret"
		t.Cleanup(func() { common.CryptoSecret = oldSecret })
		mediaCfg := service.DefaultMediaRuntimeConfig()
		mediaCfg.VideoAsyncEnabled, mediaCfg.LocalPath, mediaCfg.MaxFileBytes = true, t.TempDir(), 4096
		require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), mediaCfg))
		box := func(kind string, payload []byte) []byte {
			result := make([]byte, 8+len(payload))
			binary.BigEndian.PutUint32(result, uint32(len(result)))
			copy(result[4:8], kind)
			copy(result[8:], payload)
			return result
		}
		handler := make([]byte, 25)
		copy(handler[8:12], "vide")
		video := box("ftyp", []byte("isom\x00\x00\x00\x00"))
		video = append(video, box("moov", box("trak", box("mdia", box("hdlr", handler))))...)
		video = append(video, box("mdat", []byte("local-video-sample"))...)
		var submits, xaiSubmits, downloads atomic.Int32
		upper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "POST" && r.URL.Path == "/v1/videos":
				assert.Equal(t, "Bearer frozen-video-key", r.Header.Get("Authorization"))
				submits.Add(1)
				var sent map[string]any
				if !assert.NoError(t, common.DecodeJson(r.Body, &sent)) {
					w.WriteHeader(400)
					return
				}
				assert.Equal(t, "sora-2", sent["model"])
				assert.NotContains(t, sent, "provider")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"upstream-video","status":"queued","model":"sora-2"}`))
			case r.Method == "POST" && r.URL.Path == "/v1/videos/edits":
				assert.Equal(t, "Bearer xai-frozen-video-key", r.Header.Get("Authorization"))
				xaiSubmits.Add(1)
				var sent map[string]any
				if !assert.NoError(t, common.DecodeJson(r.Body, &sent)) {
					w.WriteHeader(400)
					return
				}
				assert.Equal(t, "grok-imagine-video", sent["model"])
				assert.Equal(t, "https://cdn.example/source.mp4", sent["video"].(map[string]any)["url"])
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"request_id":"upstream-xai-edit","status":"pending"}`))
			case r.URL.Path == "/v1/videos/upstream-video":
				assert.Equal(t, "Bearer frozen-video-key", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"upstream-video","status":"completed","model":"sora-2"}`))
			case r.URL.Path == "/v1/videos/upstream-video/content":
				assert.Equal(t, "Bearer frozen-video-key", r.Header.Get("Authorization"))
				if downloads.Add(1) == 1 {
					_, _ = w.Write([]byte("<html>temporary download failure</html>"))
					return
				}
				w.Header().Set("Content-Type", "video/mp4")
				_, _ = w.Write(video)
			default:
				w.WriteHeader(404)
			}
		}))
		defer upper.Close()
		base, setting := upper.URL, `{"task_plugin_key":"sora"}`
		videoChannel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Key: "frozen-video-key", BaseURL: &base, Setting: &setting, Status: common.ChannelStatusEnabled, Models: "sora-2", Group: "default"}
		require.NoError(t, model.DB.Create(&videoChannel).Error)
		require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "sora-2", ChannelId: videoChannel.Id, Enabled: true}).Error)
		xaiCatalog, err := common.Marshal([]service.ImageModelCapability{{Id: "grok-imagine-video", Label: "Grok Imagine Video", MediaType: "video"}})
		require.NoError(t, err)
		xaiPolicy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "xai"), Group: "default", Platform: "xai", Enabled: true, AsyncEnabled: true, PoolMode: "model_resolution", Models: string(xaiCatalog), Version: 1}
		require.NoError(t, model.DB.Create(&xaiPolicy).Error)
		xaiChannel := model.Channel{Type: constant.ChannelTypeXai, Key: "xai-frozen-video-key", BaseURL: &base, Status: common.ChannelStatusEnabled, Models: "grok-imagine-video", Group: "default"}
		require.NoError(t, model.DB.Create(&xaiChannel).Error)
		require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "grok-imagine-video", ChannelId: xaiChannel.Id, Enabled: true}).Error)
		xaiEditBody := `{"provider":"xai","model":"grok-imagine-video","prompt":"replace the sky","video":"https://cdn.example/source.mp4"}`
		xaiEdit := request("POST", "/v1/videos/edits_async", xaiEditBody, "video-operation-scope", token.Key)
		require.Equal(t, 202, xaiEdit.Code, xaiEdit.Body.String())
		var xaiAccepted struct {
			TaskID string `json:"task_id"`
		}
		require.NoError(t, common.Unmarshal(xaiEdit.Body.Bytes(), &xaiAccepted))
		assert.Equal(t, 202, request("POST", "/v1/videos/edits_async", xaiEditBody, "video-operation-scope", token.Key).Code)
		xaiExtensionBody := `{"provider":"xai","model":"grok-imagine-video","prompt":"continue backward","video":{"file_id":"file-video"},"seconds":6,"extension_direction":"backward"}`
		assert.Equal(t, 409, request("POST", "/v1/videos/extensions_async", xaiExtensionBody, "video-operation-scope", token.Key).Code)
		var xaiJob model.AsyncMediaJob
		require.NoError(t, model.DB.Where("task_id = ?", xaiAccepted.TaskID).Take(&xaiJob).Error)
		xaiFrozenPayload, err := service.DecryptImagePayload(xaiJob.RequestCipher, "media-request:"+xaiJob.TaskId)
		require.NoError(t, err)
		var xaiFrozen service.AsyncVideoRequest
		require.NoError(t, common.Unmarshal(xaiFrozenPayload, &xaiFrozen))
		assert.Equal(t, "edit", xaiFrozen.Operation)
		claimed, err := model.ClaimAsyncMediaJob(t.Context(), &xaiJob, common.GetUUID(), 30)
		require.NoError(t, err)
		require.True(t, claimed)
		require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), xaiJob, mediaCfg))
		assert.EqualValues(t, 1, xaiSubmits.Load())
		var xaiTask model.Task
		require.NoError(t, model.DB.Where("task_id = ?", xaiAccepted.TaskID).Take(&xaiTask).Error)
		assert.Equal(t, "edit_video", xaiTask.Action)
		assert.Equal(t, "upstream-xai-edit", xaiTask.GetUpstreamTaskID())
		var multipartEdit bytes.Buffer
		multipartEditWriter := multipart.NewWriter(&multipartEdit)
		require.NoError(t, multipartEditWriter.WriteField("model", "grok-imagine-video"))
		require.NoError(t, multipartEditWriter.WriteField("prompt", "replace the sky"))
		require.NoError(t, multipartEditWriter.WriteField("video", "https://cdn.example/source.mp4"))
		require.NoError(t, multipartEditWriter.Close())
		multipartEditRequest := httptest.NewRequest("POST", "/v1/videos/edits_async", &multipartEdit)
		multipartEditRequest.Header.Set("Authorization", "Bearer sk-"+token.Key)
		multipartEditRequest.Header.Set("Content-Type", multipartEditWriter.FormDataContentType())
		multipartEditResponse := httptest.NewRecorder()
		engine.ServeHTTP(multipartEditResponse, multipartEditRequest)
		assert.Equal(t, 400, multipartEditResponse.Code)
		historyEditBody := `{"provider":"xai","model":"grok-imagine-video","prompt":"replace the sky","video":"https://cdn.example/source.mp4","source_task_id":"old-task"}`
		historyEdit := request("POST", "/v1/videos/edits_async", historyEditBody, "video-history-source", token.Key)
		assert.Equal(t, 400, historyEdit.Code)
		assert.Contains(t, historyEdit.Body.String(), "source_task_id")
		originalPrices := ratio_setting.GetModelPriceCopy()
		originalPriceJSON, err := common.Marshal(originalPrices)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = ratio_setting.UpdateModelPriceByJSONString(string(originalPriceJSON))
		})
		originalPrices["sora-2"] = 0.001
		encoded, err := common.Marshal(originalPrices)
		require.NoError(t, err)
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encoded)))
		videoBody := `{"model":"sora-2","provider":"sora","prompt":"a river","seconds":4,"size":"1280x720"}`
		response := request("POST", "/v1/videos/generations_async", videoBody, "video-local-1", token.Key)
		require.Equal(t, 202, response.Code, response.Body.String())
		require.Zero(t, submits.Load(), "HTTP admission must not wait for generation")
		var accepted struct {
			TaskId string `json:"task_id"`
		}
		require.NoError(t, common.Unmarshal(response.Body.Bytes(), &accepted))
		assert.Equal(t, 202, request("POST", "/v1/videos/generations_async", videoBody, "video-local-1", token.Key).Code)
		assert.Equal(t, 409, request("POST", "/v1/videos/generations_async", videoBody+" ", "video-local-1", token.Key).Code)
		assert.Equal(t, 404, request("GET", "/v1/media/tasks_async/"+accepted.TaskId, "", "", other.Key).Code)
		multipartTaskID := ""
		for range 2 {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			for _, field := range [][2]string{{"model", "sora-2"}, {"provider", "sora"}, {"prompt", "a river"}, {"seconds", "4"}, {"size", "1280x720"}} {
				require.NoError(t, writer.WriteField(field[0], field[1]))
			}
			require.NoError(t, writer.Close())
			req := httptest.NewRequest("POST", "/v1/videos/generations_async", &body)
			req.Header.Set("Content-Type", writer.FormDataContentType())
			req.Header.Set("Authorization", "Bearer sk-"+token.Key)
			req.Header.Set("Idempotency-Key", "multipart-video-replay")
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, req)
			require.Equal(t, 202, response.Code, response.Body.String())
			var replay struct {
				TaskID string `json:"task_id"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &replay))
			if multipartTaskID == "" {
				multipartTaskID = replay.TaskID
			} else {
				assert.Equal(t, multipartTaskID, replay.TaskID, "multipart boundary changes do not create a new task")
			}
		}
		var job model.AsyncMediaJob
		require.NoError(t, model.DB.Where("task_id = ?", accepted.TaskId).Take(&job).Error)
		t.Run("operator retests an original multipart video request", func(t *testing.T) {
			operator, admin := mediaRetestTestOperator(t, engine, "video")
			require.NoError(t, model.ChangeAsyncMediaJob(model.DB.WithContext(t.Context()).Model(&model.AsyncMediaJob{}).Where("task_id = ?", multipartTaskID), map[string]any{"status": "failed", "billing_status": "not_billable"}, ""))
			actionPath := "/api/admin/media-tasks/" + multipartTaskID + "/retest"
			optionsPath := fmt.Sprintf("/api/admin/media-tasks/%s/retest-options?token_id=%d", multipartTaskID, operator.Id)
			options := mediaRetestOptionsResponse(t, admin(http.MethodGet, optionsPath, ""))
			assert.Equal(t, "sora-2", options.OriginalModel)
			assert.Empty(t, options.OriginalUnavailable)
			assert.Contains(t, options.AutoModels, mediaRetestTestModel{Model: "sora-2"})
			var videoOptions []mediaRetestTestModel
			for _, choice := range options.Channels {
				if choice.ID == videoChannel.Id {
					videoOptions = choice.Models
				}
			}
			require.Equal(t, []mediaRetestTestModel{{Model: "sora-2", UpstreamModel: "sora-2"}}, videoOptions)
			legacy := fmt.Sprintf(`{"token_id":%d,"idempotency_key":"test-media-retest-video-legacy"}`, operator.Id)
			legacyID := mediaRetestTestTaskID(t, admin(http.MethodPost, actionPath, legacy))
			assert.Equal(t, legacyID, mediaRetestTestTaskID(t, admin(http.MethodPost, actionPath, legacy)))
			post := fmt.Sprintf(`{"token_id":%d,"idempotency_key":"test-media-retest-video","channel_id":%d,"model":"sora-2"}`, operator.Id, videoChannel.Id)
			newID := mediaRetestTestTaskID(t, admin(http.MethodPost, actionPath, post))
			assert.Equal(t, newID, mediaRetestTestTaskID(t, admin(http.MethodPost, actionPath, post)))
			assert.NotEqual(t, multipartTaskID, newID)
			var target model.AsyncMediaJob
			require.NoError(t, model.DB.Where("task_id = ?", newID).Take(&target).Error)
			assert.Equal(t, operator.Id, target.TokenId)
			assert.Equal(t, operator.UserId, target.UserId)
			assert.Equal(t, "sora-2", target.Model)
			var sourceBalance model.User
			require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&sourceBalance).Error)
			claimed, err := model.ClaimAsyncMediaJob(t.Context(), &target, common.GetUUID(), 30)
			require.NoError(t, err)
			require.True(t, claimed)
			require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), target, mediaCfg))
			assert.EqualValues(t, 1, submits.Load())
			submits.Store(0)
			var dispatched model.Task
			require.NoError(t, model.DB.Where("task_id = ?", newID).Take(&dispatched).Error)
			assert.Equal(t, operator.UserId, dispatched.UserId)
			assert.Equal(t, videoChannel.Id, dispatched.ChannelId)
			assert.Positive(t, dispatched.Quota)
			var wallet model.User
			require.NoError(t, model.DB.Where("id = ?", operator.UserId).Take(&wallet).Error)
			assert.Equal(t, 10000000-dispatched.Quota, wallet.Quota)
			wallet = model.User{}
			require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&wallet).Error)
			assert.Equal(t, sourceBalance.Quota, wallet.Quota)
		})
		frozenRequest, err := service.DecryptImagePayload(job.RequestCipher, "media-request:"+job.TaskId)
		require.NoError(t, err)
		var frozen service.AsyncVideoRequest
		require.NoError(t, common.Unmarshal(frozenRequest, &frozen))
		assert.Equal(t, "create", frozen.Operation)
		originalPrices["sora-2"] = 10
		encoded, err = common.Marshal(originalPrices)
		require.NoError(t, err)
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encoded)))
		run := func() error {
			require.NoError(t, model.DB.Model(&job).Update("next_attempt_at", 0).Error)
			job = model.AsyncMediaJob{}
			require.NoError(t, model.DB.Where("task_id = ?", accepted.TaskId).Take(&job).Error)
			claimed, err := model.ClaimAsyncMediaJob(t.Context(), &job, common.GetUUID(), 30)
			require.NoError(t, err)
			require.True(t, claimed)
			return service.ProcessAsyncMediaJob(t.Context(), job, mediaCfg)
		}
		require.NoError(t, run())
		assert.EqualValues(t, 1, submits.Load())
		var generated model.Task
		require.NoError(t, model.DB.Where("task_id = ?", accepted.TaskId).Take(&generated).Error)
		require.NotEmpty(t, generated.GetUpstreamTaskID())
		assert.Equal(t, frozen.Billing.Price.Quota, generated.Quota, "admission freezes the price before a later price change")
		// Changing live credentials cannot redirect a task already submitted.
		require.NoError(t, model.DB.Delete(&videoChannel).Error)
		tasks := map[string]*model.Task{generated.GetUpstreamTaskID(): &generated}
		require.NoError(t, service.UpdateVideoTasks(t.Context(), generated.Platform, map[int][]string{videoChannel.Id: {generated.GetUpstreamTaskID()}}, tasks))
		generated = model.Task{}
		require.NoError(t, model.DB.Where("task_id = ?", accepted.TaskId).Take(&generated).Error)
		require.EqualValues(t, model.TaskStatusSuccess, generated.Status)
		var wallet model.User
		var chargedToken model.Token
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&wallet).Error)
		require.NoError(t, model.DB.Where("id = ?", token.Id).Take(&chargedToken).Error)
		quota, remaining := wallet.Quota, chargedToken.RemainQuota
		require.NoError(t, run())
		assert.Zero(t, downloads.Load(), "status processing releases its lease before downloading")
		ready := request("GET", "/v1/media/tasks_async/"+accepted.TaskId, "", "", token.Key)
		assert.Contains(t, ready.Body.String(), `"storage_status":"ready"`)
		require.Error(t, run(), "damaged content must not be published")
		pending := request("GET", "/v1/media/tasks_async/"+accepted.TaskId, "", "", token.Key)
		assert.Contains(t, pending.Body.String(), `"storage_status":"failed"`)
		require.NoError(t, run())
		assert.EqualValues(t, 1, submits.Load(), "storage retry must not submit a new generation")
		require.NoError(t, model.DB.Where("id = ?", user.Id).Take(&wallet).Error)
		require.NoError(t, model.DB.Where("id = ?", token.Id).Take(&chargedToken).Error)
		assert.Equal(t, quota, wallet.Quota)
		assert.Equal(t, remaining, chargedToken.RemainQuota)
		upper.Close()
		complete := request("GET", "/v1/media/tasks_async/"+accepted.TaskId, "", "", token.Key)
		require.Equal(t, 200, complete.Code, complete.Body.String())
		var result struct {
			Status string `json:"status"`
			Data   []struct {
				URL string `json:"url"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(complete.Body.Bytes(), &result))
		require.Equal(t, "succeeded", result.Status)
		require.Len(t, result.Data, 1)
		parsed, err := url.Parse(result.Data[0].URL)
		require.NoError(t, err)
		local := httptest.NewRecorder()
		req := httptest.NewRequest("GET", parsed.RequestURI(), nil)
		req.Header.Set("Range", "bytes=8-15")
		engine.ServeHTTP(local, req)
		require.Equal(t, 206, local.Code, local.Body.String())
		assert.Equal(t, video[8:16], local.Body.Bytes())
		head := request("HEAD", parsed.RequestURI(), "", "", "")
		assert.Equal(t, 200, head.Code)
		assert.Empty(t, head.Body.Bytes())
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Updates(map[string]any{"expired_time": time.Now().Unix() - 1}).Error)
		assert.Equal(t, 404, request("GET", parsed.RequestURI(), "", "", "").Code)
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Updates(map[string]any{"expired_time": -1, "allow_ips": "127.0.0.1"}).Error)
		assert.Equal(t, 404, request("GET", parsed.RequestURI(), "", "", "").Code)
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Update("allow_ips", nil).Error)
		mediaCfg.VideoAsyncEnabled = false
		require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), mediaCfg))
		assert.Equal(t, 202, request("POST", "/v1/videos/generations_async", videoBody, "video-local-1", token.Key).Code, "replay does not depend on a deleted channel")
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Update("status", common.TokenStatusDisabled).Error)
		assert.Equal(t, 404, request("GET", parsed.RequestURI(), "", "", "").Code)
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Update("status", common.TokenStatusEnabled).Error)
	})
	t.Run("yuxibox-http-admission-mapping", func(t *testing.T) {
		service.InitHttpClient()
		require.NoError(t, model.AdjustUserQuotaDurable(user.Id, 1000000))
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", token.Id).Update("remain_quota", 1000000).Error)
		require.NoError(t, client.HSet(t.Context(), "token:"+common.GenerateHMAC(token.Key), "RemainQuota", 1000000).Err())
		require.NoError(t, model.DB.AutoMigrate(&model.Task{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.MediaArtifactObject{}))
		previousSubmit, previousPersist, previousAdaptor := service.SubmitAsyncVideoFunc, service.PersistAsyncVideoFunc, service.GetTaskAdaptorFunc
		service.SubmitAsyncVideoFunc, service.PersistAsyncVideoFunc = controller.ExecuteAsyncVideo, controller.PersistAsyncVideo
		service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(platform) }
		t.Cleanup(func() {
			service.SubmitAsyncVideoFunc, service.PersistAsyncVideoFunc, service.GetTaskAdaptorFunc = previousSubmit, previousPersist, previousAdaptor
		})
		previousSecret := common.CryptoSecret
		common.CryptoSecret = "yuxibox-http-admission-signing-secret"
		t.Cleanup(func() { common.CryptoSecret = previousSecret })
		previousMedia, err := service.GetMediaRuntimeConfig(t.Context())
		require.NoError(t, err)
		mediaCfg := service.DefaultMediaRuntimeConfig()
		mediaCfg.VideoAsyncEnabled, mediaCfg.LocalPath = true, t.TempDir()
		require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), mediaCfg))
		t.Cleanup(func() { assert.NoError(t, service.SaveMediaRuntimeConfig(context.Background(), previousMedia)) })
		pricing := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
		previousPricing := *pricing
		t.Cleanup(func() { *pricing = previousPricing })
		expressions := map[string]string{
			"yuxibox::yuxi-http-sz": `tier("seconds", u("seconds") * 0.000001)`,
			"yuxibox::yuxi-http-h3": `u("billing_period") == "off_peak" ? tier("off_peak", u("seconds") * 0.000001) : tier("peak", u("seconds") * 0.000002)`,
			"yuxibox::yuxi-http-g":  `tier("video", u("video_count") * 0.000005)`,
		}
		*pricing = billing_setting.BillingSetting{BillingMode: map[string]string{}, BillingExpr: map[string]string{}, PluginBillingExpr: expressions}
		var calls atomic.Int32
		submitted := make(chan map[string]any, 4)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !assert.Equal(t, http.MethodPost, r.Method) || !assert.Equal(t, "/v1/videos", r.URL.Path) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			assert.Equal(t, "Bearer frozen-yuxibox-http-key", r.Header.Get("Authorization"))
			var body map[string]any
			if !assert.NoError(t, common.DecodeJson(r.Body, &body)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			submitted <- body
			id := "yuxibox-http-upstream-" + strconv.Itoa(int(calls.Add(1)))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"` + id + `","status":"queued"}`))
		}))
		defer upstream.Close()
		base, setting := upstream.URL, `{"task_plugin_key":"yuxibox"}`
		mapping := `{"yuxi-http-sz":"seedance-2.5-yx-sz","yuxi-http-h3":"minimax-h3-fast","yuxi-http-g":"seedance-2.0-yx-g"}`
		yuxiboxChannel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Key: "frozen-yuxibox-http-key", BaseURL: &base, Setting: &setting, Status: common.ChannelStatusEnabled, Models: "yuxi-http-sz,yuxi-http-h3,yuxi-http-g", ModelMapping: &mapping, Group: "default"}
		require.NoError(t, model.DB.Create(&yuxiboxChannel).Error)
		for _, alias := range []string{"yuxi-http-sz", "yuxi-http-h3", "yuxi-http-g"} {
			require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: alias, ChannelId: yuxiboxChannel.Id, Enabled: true}).Error)
		}
		model.InitChannelCache()
		t.Cleanup(func() {
			assert.NoError(t, model.DB.Where("channel_id = ?", yuxiboxChannel.Id).Delete(&model.Ability{}).Error)
			assert.NoError(t, model.DB.Delete(&yuxiboxChannel).Error)
			model.InitChannelCache()
		})
		yuxiboxCatalog, err := common.Marshal([]service.ImageModelCapability{
			{Id: "yuxi-http-sz", MediaType: "video", VideoOverrides: service.VideoModelOverrides{Resolutions: []string{"720p"}, DefaultResolution: "720p", AspectRatios: []string{"16:9"}, DefaultAspectRatio: "16:9", MaxInputItems: map[string]int{"reference_images": 1, "reference_videos": 1, "reference_audios": 1}}},
			{Id: "yuxi-http-h3", MediaType: "video"},
			{Id: "yuxi-http-g", MediaType: "video"},
		})
		require.NoError(t, err)
		yuxiboxPolicy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "yuxibox"), Group: "default", Platform: "yuxibox", Enabled: true, AsyncEnabled: true, PoolMode: "model_resolution", Models: string(yuxiboxCatalog), Version: 1}
		require.NoError(t, model.DB.Create(&yuxiboxPolicy).Error)
		t.Cleanup(func() { assert.NoError(t, model.DB.Delete(&yuxiboxPolicy).Error) })
		signedImage := "https://cdn.example/image.png?signature=A%2FB&expires=2000000000"
		for _, tc := range []struct {
			name, alias, upstreamModel, resolution, ratio, quantity string
			seconds                                                 int
			fields, wire                                            map[string]any
		}{
			{name: "provider omitted", alias: "yuxi-http-sz", upstreamModel: "seedance-2.5-yx-sz", resolution: "720p", ratio: "16:9", quantity: "seconds", seconds: 5},
			{name: "explicit provider with scalar references", alias: "yuxi-http-sz", upstreamModel: "seedance-2.5-yx-sz", resolution: "720p", ratio: "16:9", quantity: "seconds", seconds: 5,
				fields: map[string]any{"provider": "yuxibox", "reference_images": signedImage, "reference_videos": "https://cdn.example/reference.mp4", "reference_audios": "https://cdn.example/reference.mp3", "enable_audio": true, "watermark": false},
				wire:   map[string]any{"reference_images": []any{signedImage}, "videos": []any{"https://cdn.example/reference.mp4"}, "audios": []any{"https://cdn.example/reference.mp3"}, "watermark": false}},
			{name: "H3 public alias", alias: "yuxi-http-h3", upstreamModel: "minimax-h3-fast", resolution: "768p", ratio: "9:16", quantity: "seconds", seconds: 5,
				fields: map[string]any{"provider": "yuxibox", "input_reference": signedImage, "resolution": "720p", "seed": 0}, wire: map[string]any{"reference_images": []any{signedImage}, "seed": 0}},
			{name: "G public alias paired frames", alias: "yuxi-http-g", upstreamModel: "seedance-2.0-yx-g", resolution: "720p", ratio: "9:16", quantity: "video_count", seconds: 15,
				fields: map[string]any{"provider": "yuxibox", "input_reference": signedImage, "last_frame": "https://cdn.example/last.png", "size": "720x1280"}, wire: map[string]any{"first_frame": signedImage, "last_frame": "https://cdn.example/last.png"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := map[string]any{"model": tc.alias, "prompt": "a blue glass cube"}
				for key, value := range tc.fields {
					body[key] = value
				}
				encoded, err := common.Marshal(body)
				require.NoError(t, err)
				key := "yuxibox-http-" + tc.alias + "-" + strconv.Itoa(int(calls.Load()))
				before := calls.Load()
				response := request(http.MethodPost, "/v1/videos/generations_async", string(encoded), key, token.Key)
				require.Equal(t, http.StatusAccepted, response.Code, response.Body.String())
				assert.Equal(t, before, calls.Load(), "admission must not submit synchronously")
				var receipt struct {
					TaskID string `json:"task_id"`
				}
				require.NoError(t, common.Unmarshal(response.Body.Bytes(), &receipt))
				replay := request(http.MethodPost, "/v1/videos/generations_async", string(encoded), key, token.Key)
				require.Equal(t, http.StatusAccepted, replay.Code, replay.Body.String())
				assert.JSONEq(t, response.Body.String(), replay.Body.String())
				assert.Equal(t, "true", replay.Header().Get("X-Idempotency-Replayed"))
				assert.Equal(t, http.StatusConflict, request(http.MethodPost, "/v1/videos/generations_async", string(encoded)+" ", key, token.Key).Code)
				assert.Equal(t, http.StatusNotFound, request(http.MethodGet, "/v1/media/tasks_async/"+receipt.TaskID, "", "", other.Key).Code)
				var job model.AsyncMediaJob
				require.NoError(t, model.DB.Where("task_id = ?", receipt.TaskID).Take(&job).Error)
				assert.Equal(t, "yuxibox", job.Provider)
				assert.Equal(t, tc.alias, job.Model)
				assert.Equal(t, yuxiboxChannel.Id, job.ChannelId)
				payload, err := service.DecryptImagePayload(job.RequestCipher, "media-request:"+job.TaskId)
				require.NoError(t, err)
				var frozen service.AsyncVideoRequest
				require.NoError(t, common.Unmarshal(payload, &frozen))
				require.NotNil(t, frozen.Execution)
				require.NotNil(t, frozen.Execution.TaskPlugin)
				assert.Equal(t, "yuxibox", frozen.Execution.TaskPlugin.Key)
				require.NotNil(t, frozen.Billing.Tiered)
				assert.Equal(t, expressions["yuxibox::"+tc.alias], frozen.Billing.Tiered.ExprString)
				quantity := tc.seconds
				if tc.quantity == "video_count" {
					quantity = 1
				}
				assert.EqualValues(t, quantity, frozen.Billing.Tiered.UsageFacts[tc.quantity])
				assert.Equal(t, tc.resolution, frozen.Billing.Tiered.UsageFacts["resolution"])
				if tc.alias == "yuxi-http-h3" {
					assert.Contains(t, []string{"peak", "off_peak"}, frozen.Billing.Tiered.UsageFacts["billing_period"])
				}
				var frozenBody map[string]any
				require.NoError(t, common.Unmarshal(frozen.Body, &frozenBody))
				assert.Equal(t, tc.alias, frozenBody["model"])
				assert.NotContains(t, frozenBody, "provider")
				claimed, err := model.ClaimAsyncMediaJob(t.Context(), &job, common.GetUUID(), 30)
				require.NoError(t, err)
				require.True(t, claimed)
				require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, mediaCfg))
				assert.Equal(t, before+1, calls.Load(), "the worker submits exactly one upstream operation")
				sent := <-submitted
				assert.Equal(t, tc.upstreamModel, sent["model"])
				assert.EqualValues(t, tc.seconds, sent["seconds"])
				assert.Equal(t, tc.resolution, sent["resolution"])
				assert.Equal(t, tc.ratio, sent["ratio"])
				assert.NotContains(t, sent, "provider")
				assert.NotContains(t, sent, "generate_audio")
				for key, value := range tc.wire {
					assert.EqualValues(t, value, sent[key], key)
				}
				var task model.Task
				require.NoError(t, model.DB.Where("task_id = ?", job.TaskId).Take(&task).Error)
				assert.Equal(t, tc.alias, task.Properties.OriginModelName)
				assert.Equal(t, tc.upstreamModel, task.Properties.UpstreamModelName)
				assert.Equal(t, "frozen-yuxibox-http-key", task.PrivateData.Key)
				assert.True(t, task.PrivateData.AsyncMedia)
			})
		}
		var jobsBefore int64
		require.NoError(t, model.DB.Model(&model.AsyncMediaJob{}).Count(&jobsBefore).Error)
		for _, body := range []string{
			`{"model":"yuxi-http-sz","provider":"unknown-provider","prompt":"a river"}`,
			`{"model":"yuxi-http-sz","provider":1,"prompt":"a river"}`,
			`{"model":"yuxi-http-sz","prompt":"a river","reference_images":"https://127.0.0.1/private.png"}`,
			`{"model":"yuxi-http-sz","prompt":"a river","reference_images":["https://cdn.example/a.png","https://cdn.example/b.png"]}`,
			`{"model":"yuxi-http-sz","prompt":"a river","resolution":"480p"}`,
			`{"model":"yuxi-http-sz","prompt":"a river","ratio":"9:16"}`,
			`{"model":"yuxi-http-g","prompt":"a river","input_reference":"https://cdn.example/first.png"}`,
			`{"model":"yuxi-http-h3","prompt":"a river"}`,
			`{"model":"yuxi-http-sz","prompt":"a river","metadata":{"seconds":99999}}`,
		} {
			response := request(http.MethodPost, "/v1/videos/generations_async", body, "", token.Key)
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		}
		var jobsAfter int64
		require.NoError(t, model.DB.Model(&model.AsyncMediaJob{}).Count(&jobsAfter).Error)
		assert.Equal(t, jobsBefore, jobsAfter, "invalid requests must fail before creating a job")
		assert.EqualValues(t, 4, calls.Load(), "replays and rejected requests must not submit more operations")
	})
	t.Run("Huahuo image submits once and reconciles by the persisted key", func(t *testing.T) {
		const imageAlias = "huahuo-image-test-alias"
		const upstreamModel = "future-huahuo-image-id"
		const upstreamKey = "offline-huahuo-image-key"
		imageUser := model.User{Username: "huahuo-image-router", AffCode: "hhim", Group: "default", Status: common.UserStatusEnabled, Quota: 10000}
		require.NoError(t, model.DB.Create(&imageUser).Error)
		imageToken := model.Token{UserId: imageUser.Id, Key: "huahuoimageroutertoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 10000, Group: "default"}
		require.NoError(t, model.DB.Create(&imageToken).Error)
		prices := ratio_setting.GetModelPriceCopy()
		prices[imageAlias] = 0.0002
		encodedPrices, err := common.Marshal(prices)
		require.NoError(t, err)
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encodedPrices)))
		var sends, polls atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer "+upstreamKey, r.Header.Get("Authorization"))
			if r.Method == http.MethodPost {
				attempt := sends.Add(1)
				assert.Equal(t, "/v1/images/generations", r.URL.Path)
				var dispatched model.AsyncImageTask
				if assert.NoError(t, model.DB.Where("upstream_task_id = ? AND provider = ?", r.Header.Get("Idempotency-Key"), constant.HuahuoImagePluginKey).Take(&dispatched).Error) {
					assert.Positive(t, dispatched.DispatchedAt, "generation starts only after the key is durable")
					assert.Equal(t, dispatched.HuahuoImageRequestKey(), r.Header.Get("Idempotency-Key"))
				}
				var sent map[string]any
				if assert.NoError(t, common.DecodeJson(r.Body, &sent)) {
					assert.Equal(t, upstreamModel, sent["model"])
					assert.Equal(t, "url", sent["response_format"])
					assert.Equal(t, "2K", sent["resolution"])
					if attempt == 1 {
						assert.Equal(t, "5:4", sent["size"])
					} else {
						assert.Equal(t, "1000x1437", sent["size"])
					}
				}
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"code":"ambiguous"}}`))
				return
			}
			polls.Add(1)
			assert.Equal(t, http.MethodGet, r.Method)
			const prefix = "/v1/images/requests/"
			assert.True(t, strings.HasPrefix(r.URL.Path, prefix))
			var dispatched model.AsyncImageTask
			requestKey := strings.TrimPrefix(r.URL.Path, prefix)
			assert.NoError(t, model.DB.Where("upstream_task_id = ?", requestKey).Take(&dispatched).Error)
			_, _ = w.Write([]byte(`{"status":"failed","delivery_status":"failed","request_id":"` + requestKey + `"}`))
		}))
		t.Cleanup(upstream.Close)
		mapping := `{"` + imageAlias + `":"` + upstreamModel + `"}`
		huahuo := model.Channel{Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Key: upstreamKey, BaseURL: &upstream.URL, Models: imageAlias, ModelMapping: &mapping, Group: "default"}
		huahuo.SetSetting(relaydto.ChannelSettings{TaskPluginKey: constant.HuahuoImagePluginKey})
		require.NoError(t, model.DB.Create(&huahuo).Error)
		require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: imageAlias, ChannelId: huahuo.Id, Enabled: true}).Error)
		models, err := common.Marshal([]service.ImageModelCapability{{Id: imageAlias, MaxOutputImages: 1, Resolutions: []string{"2K"}}})
		require.NoError(t, err)
		for _, platform := range []string{constant.HuahuoImagePluginKey, "mixed"} {
			policy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", platform), Group: "default", Platform: platform, Enabled: true, AsyncEnabled: true, PoolMode: "resolution", Models: string(models), Version: 1}
			require.NoError(t, model.DB.Create(&policy).Error)
			if platform == "mixed" {
				bindingKey := service.ImagePoolBindingKey(policy, imageAlias, "2K")
				require.NoError(t, model.DB.Create(&model.ImageChannelPool{BindingKey: bindingKey, Group: "default", Platform: "mixed", Mode: "resolution", Model: imageAlias, Resolution: "2K", ChannelId: huahuo.Id}).Error)
			}
		}
		previous, previousBilling := service.ExecuteAsyncImageFunc, service.FreezeAsyncImageBillingFunc
		service.ExecuteAsyncImageFunc = relay.ExecuteAsyncImage
		service.FreezeAsyncImageBillingFunc = relay.FreezeAsyncImageBilling
		t.Cleanup(func() {
			service.ExecuteAsyncImageFunc = previous
			service.FreezeAsyncImageBillingFunc = previousBilling
		})
		invalid := request(http.MethodPost, "/v1/images/generations_async", `{"model":"`+imageAlias+`","provider":"huahuo-image","prompt":"draw a river","n":2}`, "", imageToken.Key)
		require.Equal(t, http.StatusBadRequest, invalid.Code, invalid.Body.String())
		for _, details := range []string{`,"provider":"huahuo-image","aspect_ratio":"5:4"`, `,"size":"1000x1437"`} {
			accepted := request(http.MethodPost, "/v1/images/generations_async", `{"model":"`+imageAlias+`","prompt":"draw a river","resolution":"2K"`+details+`}`, "", imageToken.Key)
			require.Equal(t, http.StatusAccepted, accepted.Code, accepted.Body.String())
			var payload struct {
				TaskID string `json:"task_id"`
			}
			require.NoError(t, common.Unmarshal(accepted.Body.Bytes(), &payload))
			require.NoError(t, service.RunAsyncImageTask(t.Context(), payload.TaskID))
			var task model.AsyncImageTask
			require.NoError(t, model.DB.Where("task_id = ?", payload.TaskID).Take(&task).Error)
			assert.Equal(t, model.ImageTaskInvoking, task.Status)
			assert.Equal(t, constant.HuahuoImagePluginKey, task.Provider)
			require.NotEmpty(t, task.UpstreamTaskId)
			require.NoError(t, model.DB.Model(&task).Update("next_attempt_at", time.Now().Unix()-1).Error)
			require.NoError(t, model.DB.Model(&huahuo).Update("key", "changed-after-dispatch").Error)
			require.NoError(t, service.RunAsyncImageTask(t.Context(), payload.TaskID))
			require.NoError(t, model.DB.Model(&huahuo).Update("key", upstreamKey).Error)
			require.NoError(t, model.DB.Where("task_id = ?", payload.TaskID).Take(&task).Error)
			assert.Equal(t, model.ImageTaskExecutionUnknown, task.Status)
			assert.Equal(t, "upstream_unconfirmed", task.ReconciliationStatus)
			var bill model.AsyncImageBill
			require.NoError(t, model.DB.Where("task_id = ?", payload.TaskID).Take(&bill).Error)
			assert.Equal(t, "reserved", bill.Status)
			assert.Positive(t, bill.ReservedQuota)
			result := request(http.MethodGet, "/v1/images/tasks_async/"+payload.TaskID, "", "", imageToken.Key)
			require.Equal(t, http.StatusOK, result.Code, result.Body.String())
			assert.NotContains(t, result.Body.String(), task.UpstreamTaskId)
			assert.NotContains(t, result.Body.String(), upstreamKey)
		}
		assert.EqualValues(t, 2, sends.Load())
		assert.EqualValues(t, 2, polls.Load())
	})
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", user.Id).Update("status", common.UserStatusDisabled).Error)
	assert.Equal(t, 401, request("GET", "/v1/images/tasks_async/"+payload.TaskId, "", "", token.Key).Code)
}
func TestAsyncImageUpscalePublicContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldDB, oldLogs, oldRedis := model.DB, model.LOG_DB, common.RDB
	oldEnabled, oldCache, oldConsume := common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled
	oldEstimate, oldFreeze, oldExecute := service.EstimateAsyncImageQuotaFunc, service.FreezeAsyncImageBillingFunc, service.ExecuteAsyncImageFunc
	mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RDB = oldDB, oldLogs, oldRedis
		common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = oldEnabled, oldCache, oldConsume
		service.EstimateAsyncImageQuotaFunc, service.FreezeAsyncImageBillingFunc, service.ExecuteAsyncImageFunc = oldEstimate, oldFreeze, oldExecute
		common.SetDatabaseTypes(mainType, logType)
	})
	dialect := common.DatabaseTypeSQLite
	switch {
	case os.Getenv("ASYNC_IMAGE_TEST_MYSQL_DSN") != "":
		dialect = common.DatabaseTypeMySQL
	case os.Getenv("ASYNC_IMAGE_TEST_PG_DSN") != "":
		dialect = common.DatabaseTypePostgreSQL
	}
	model.DB, model.LOG_DB = imageRouterDatabase(t, "main"), imageRouterDatabase(t, "logs")
	common.SetDatabaseTypes(dialect, dialect)
	imageLogs := model.LOG_DB
	t.Setenv("LOG_SQL_DSN", "")
	master := common.IsMasterNode
	common.IsMasterNode = false
	initErr := model.InitLogDB()
	common.IsMasterNode = master
	require.NoError(t, initErr)
	model.LOG_DB = imageLogs
	redisClient := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { require.NoError(t, redisClient.Close()) })
	common.RDB, common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = redisClient, true, false, true
	service.EstimateAsyncImageQuotaFunc, service.FreezeAsyncImageBillingFunc = relay.EstimateAsyncImageQuota, relay.FreezeAsyncImageBilling
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")

	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.CanvasGrant{}, &model.Channel{}, &model.Ability{}, &model.Option{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.QuotaData{}, &model.MediaInputObject{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	require.NoError(t, model.MigrateImageLogs(model.LOG_DB))
	require.NoError(t, model.MigrateImageModels(model.DB))
	require.NoError(t, model.MigrateImageModels(model.DB))
	cfg := service.DefaultImageRuntimeConfig()
	cfg.AsyncEnabled = true
	require.NoError(t, service.SaveImageRuntimeConfig(t.Context(), cfg))
	_, err := service.SaveImageStorageProfile(t.Context(), model.ImageStorageProfile{Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir(), Active: true}, nil)
	require.NoError(t, err)

	const upscaleModel = "upscale-lanczos"
	const initialQuota = 10000
	const expression = `param("scale") <= 1 ? tier("1x", fixed(0.001)) : param("scale") <= 2 ? tier("2x", fixed(0.002)) : param("scale") <= 3 ? tier("3x", fixed(0.003)) : tier("4x", fixed(0.004))`
	settings := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	oldSettings := *settings
	t.Cleanup(func() { *settings = oldSettings })
	settings.BillingMode = map[string]string{upscaleModel: billing_setting.BillingModeTieredExpr}
	settings.BillingExpr = map[string]string{upscaleModel: expression}
	policy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "openai"), Group: "default", Platform: "openai", Enabled: true, AsyncEnabled: true, PoolMode: "model", Models: `[{"id":"upscale-lanczos","max_output_images":1,"max_reference_images":1}]`, Version: 1}
	require.NoError(t, model.DB.Create(&policy).Error)
	channel := model.Channel{Key: "test-upscale-channel", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Models: upscaleModel, Group: "default"}
	channel.SetOtherSettings(relaydto.ChannelOtherSettings{ImageUpscaleEnabled: true})
	require.NoError(t, model.DB.Create(&channel).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: upscaleModel, ChannelId: channel.Id, Enabled: true}).Error)
	user := model.User{Username: "upscale-image-api", AffCode: "upimg", Group: "default", Status: common.UserStatusEnabled, Quota: initialQuota}
	require.NoError(t, model.DB.Create(&user).Error)
	owner := model.Token{UserId: user.Id, Key: "upscaleimageapiown", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: initialQuota, Group: "default"}
	other := model.Token{UserId: user.Id, Key: "upscaleimageapiother", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 0, Group: "default"}
	require.NoError(t, model.DB.Create(&owner).Error)
	require.NoError(t, model.DB.Create(&other).Error)

	engine := gin.New()
	SetAsyncImagePublicRouter(engine)
	engine.GET("/workbench/:token_id", func(c *gin.Context) {
		c.Set("id", user.Id)
		controller.GetImageWorkbenchCapabilities(c)
	})
	send := func(method, path, contentType, token, idempotencyKey string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(method, path, bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer sk-"+token)
		request.Header.Set("Content-Type", contentType)
		request.Header.Set("Idempotency-Key", idempotencyKey)
		engine.ServeHTTP(recorder, request)
		return recorder
	}
	pngBytes := func(width, height int) []byte {
		t.Helper()
		var original bytes.Buffer
		require.NoError(t, png.Encode(&original, image.NewRGBA(image.Rect(0, 0, width, height))))
		return original.Bytes()
	}
	original := pngBytes(10, 8)
	post := func(token, scale, key string) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		require.NoError(t, form.WriteField("model", upscaleModel))
		require.NoError(t, form.WriteField("scale", scale))
		file, err := form.CreateFormFile("image", "source.png")
		require.NoError(t, err)
		_, err = file.Write(original)
		require.NoError(t, err)
		require.NoError(t, form.Close())
		return send(http.MethodPost, service.AsyncImageUpscalePath, form.FormDataContentType(), token, key, body.Bytes())
	}

	capabilities := send(http.MethodGet, "/workbench/"+strconv.Itoa(owner.Id), "", "", "", nil)
	require.Equal(t, http.StatusOK, capabilities.Code, capabilities.Body.String())
	assert.Contains(t, capabilities.Body.String(), `"upscale_models":["upscale-lanczos"]`)
	for _, scale := range []string{"0.9", "1.05", "4.1"} {
		assert.Equal(t, http.StatusBadRequest, post(owner.Key, scale, "invalid-"+scale).Code)
	}
	assert.Equal(t, http.StatusForbidden, post(other.Key, "1", "low-funds").Code)
	ordinary := send(http.MethodPost, "/v1/images/generations_async", "application/json", owner.Key, "", []byte(`{"model":"upscale-lanczos","prompt":"a landscape"}`))
	require.GreaterOrEqual(t, ordinary.Code, 400, ordinary.Body.String())

	// This name cannot resolve. The gateway must accept the URL for upstream
	// processing and leave source bytes and dimensions unset at admission.
	const remoteSource = "https://upscale-source.invalid/original.png"
	remoteBody := []byte(`{"model":"upscale-lanczos","image":"` + remoteSource + `","scale":1.4}`)
	remote := send(http.MethodPost, service.AsyncImageUpscalePath, "application/json", owner.Key, "upscale-remote", remoteBody)
	require.Equal(t, http.StatusAccepted, remote.Code, remote.Body.String())
	var remoteResult struct {
		TaskID string `json:"task_id"`
	}
	require.NoError(t, common.Unmarshal(remote.Body.Bytes(), &remoteResult))
	var remoteTask model.AsyncImageTask
	require.NoError(t, model.DB.Where("task_id = ?", remoteResult.TaskID).Take(&remoteTask).Error)
	remotePayload, err := service.DecryptImagePayload(remoteTask.RequestCipher, "task:"+remoteTask.TaskId)
	require.NoError(t, err)
	var remoteRequest service.AsyncImageRequest
	require.NoError(t, common.Unmarshal(remotePayload, &remoteRequest))
	require.Len(t, remoteRequest.Parts, 1)
	assert.Equal(t, remoteSource, remoteRequest.Parts[0].URL)
	assert.Empty(t, remoteRequest.UpscaleInput)
	assert.Zero(t, remoteRequest.UpscaleWidth)
	assert.Zero(t, remoteRequest.UpscaleHeight)
	replayedRemote := send(http.MethodPost, service.AsyncImageUpscalePath, "application/json", owner.Key, "upscale-remote", remoteBody)
	assert.Equal(t, "true", replayedRemote.Header().Get("X-Idempotency-Replayed"))
	assert.JSONEq(t, remote.Body.String(), replayedRemote.Body.String())

	created := post(owner.Key, "1.4", "upscale-request")
	require.Equal(t, http.StatusAccepted, created.Code, created.Body.String())
	var response struct {
		TaskID   string `json:"task_id"`
		QueryURL string `json:"query_url"`
	}
	require.NoError(t, common.Unmarshal(created.Body.Bytes(), &response))
	require.NotEmpty(t, response.TaskID)
	taskPath := service.AsyncImageUpscalePath + "/" + response.TaskID
	assert.True(t, strings.HasSuffix(response.QueryURL, taskPath))
	assert.Equal(t, response.QueryURL, created.Header().Get("Location"))
	replayed := post(owner.Key, "1.40", "upscale-request")
	require.Equal(t, 202, replayed.Code, replayed.Body.String())
	assert.Equal(t, "true", replayed.Header().Get("X-Idempotency-Replayed"))
	assert.JSONEq(t, created.Body.String(), replayed.Body.String())
	assert.Equal(t, http.StatusConflict, post(owner.Key, "2", "upscale-request").Code)
	assert.Equal(t, http.StatusUnauthorized, send(http.MethodGet, taskPath, "", "unknown", "", nil).Code)
	assert.Equal(t, http.StatusNotFound, send(http.MethodGet, taskPath, "", other.Key, "", nil).Code)
	assert.Equal(t, http.StatusNotFound, send(http.MethodGet, "/v1/media/tasks_async/"+response.TaskID, "", owner.Key, "", nil).Code)

	// Mock only the supplier output. Use the real frozen price, quota hold,
	// persisted output and settlement on the chosen database.
	settings.BillingExpr[upscaleModel] = strings.Replace(expression, "0.002", "0.009", 1)
	expectedCharge := common.QuotaRound(0.002 * common.QuotaPerUnit)
	billID := "async-image:" + response.TaskID
	service.ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, req service.AsyncImageRequest, _ *model.Channel, _ service.ImageRuntimeConfig, dispatch func() error) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
		require.NotNil(t, req.Billing)
		assert.Equal(t, expectedCharge, req.Billing.Price.QuotaToPreConsume)
		assert.Equal(t, "2x", req.Billing.Tiered.EstimatedTier)
		require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, expectedCharge, model.ImageFundingSelection{Source: "wallet"}))
		require.NoError(t, dispatch())
		data, err := service.ValidateImageBytes(pngBytes(14, 11), "image/png", cfg.DownloadMaxBytes, cfg.DownloadMaxPixels)
		require.NoError(t, err)
		log, err := common.Marshal(model.Log{UserId: user.Id, TokenId: owner.Id, ChannelId: current.ChannelId, Type: model.LogTypeConsume, Quota: expectedCharge, RequestId: billID, CreatedAt: time.Now().Unix()})
		require.NoError(t, err)
		return &service.AsyncImageOutput{Images: []service.ImageBytes{data}}, model.AsyncImageBill{TaskId: current.TaskId, UserId: user.Id, TokenId: owner.Id, ChannelId: current.ChannelId, BillingRequestId: billID, Fingerprint: "upscale-fake-image-bill", Quota: expectedCharge, FundingSource: "wallet", LogPayload: string(log)}, nil
	}
	require.NoError(t, service.RunAsyncImageTask(t.Context(), response.TaskID))
	finished := send(http.MethodGet, taskPath, "", owner.Key, "", nil)
	require.Equal(t, http.StatusOK, finished.Code, finished.Body.String())
	var result struct {
		Status string  `json:"status"`
		Scale  float64 `json:"scale"`
		Data   []struct {
			URL    string `json:"url"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(finished.Body.Bytes(), &result))
	assert.Equal(t, "succeeded", result.Status)
	assert.Equal(t, 1.4, result.Scale)
	require.Len(t, result.Data, 1)
	assert.Equal(t, 14, result.Data[0].Width)
	assert.Equal(t, 11, result.Data[0].Height)
	resultURL, err := url.Parse(result.Data[0].URL)
	require.NoError(t, err)
	fileResponse := send(http.MethodGet, resultURL.RequestURI(), "", "", "", nil)
	require.Equal(t, http.StatusOK, fileResponse.Code)
	assert.Equal(t, pngBytes(14, 11), fileResponse.Body.Bytes())
	assert.ErrorIs(t, service.RunAsyncImageTask(t.Context(), response.TaskID), model.ErrImageConflict)
	var balance model.User
	require.NoError(t, model.DB.Select("quota").Where("id = ?", user.Id).Take(&balance).Error)
	assert.Equal(t, initialQuota-expectedCharge, balance.Quota)
	var count int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", billID).Count(&count).Error)
	assert.EqualValues(t, 1, count)

	rejected := post(owner.Key, "1", "failed-upscale")
	require.Equal(t, http.StatusAccepted, rejected.Code, rejected.Body.String())
	var failure struct {
		TaskID string `json:"task_id"`
	}
	require.NoError(t, common.Unmarshal(rejected.Body.Bytes(), &failure))
	service.ExecuteAsyncImageFunc = func(ctx context.Context, current model.AsyncImageTask, req service.AsyncImageRequest, _ *model.Channel, _ service.ImageRuntimeConfig, dispatch func() error) (*service.AsyncImageOutput, model.AsyncImageBill, error) {
		require.NotNil(t, req.Billing)
		require.NoError(t, model.ReserveAsyncImageQuota(ctx, current, req.Billing.Price.QuotaToPreConsume, model.ImageFundingSelection{Source: "wallet"}))
		require.NoError(t, dispatch())
		return nil, model.AsyncImageBill{}, &service.AsyncImageFailure{Code: 604, InternalCode: "upstream_failed", Message: "Upstream rejected the input", UpstreamTerminal: true}
	}
	require.NoError(t, service.RunAsyncImageTask(t.Context(), failure.TaskID))
	failed := send(http.MethodGet, service.AsyncImageUpscalePath+"/"+failure.TaskID, "", owner.Key, "", nil)
	require.Equal(t, http.StatusOK, failed.Code, failed.Body.String())
	assert.Contains(t, failed.Body.String(), `"status":"failed"`)
	var refunded model.AsyncImageBill
	require.NoError(t, model.DB.Where("task_id = ?", failure.TaskID).Take(&refunded).Error)
	assert.Equal(t, "refunded", refunded.Status)
	require.NoError(t, model.DB.Select("quota").Where("id = ?", user.Id).Take(&balance).Error)
	assert.Equal(t, initialQuota-expectedCharge, balance.Quota)
	var remaining model.Token
	require.NoError(t, model.DB.Select("remain_quota").Where("id = ?", owner.Id).Take(&remaining).Error)
	assert.Equal(t, initialQuota-expectedCharge, remaining.RemainQuota)
}
