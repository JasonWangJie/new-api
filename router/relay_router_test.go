package router

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	dto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestBananaLayeringThroughSyncGeminiAPI(t *testing.T) {
	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 3))))
	embedded := `<image width="2" height="3" href="data:image/png;base64,` + base64.StdEncoding.EncodeToString(pngBytes.Bytes()) + `"/>`
	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 2 3"><defs><g id="subject">` + embedded + `</g></defs><g>` + embedded + `<use href="#subject"/><use href="#subject"/></g><text>Editable</text></svg>`
	var submits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		submits.Add(1)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Empty(t, r.Header.Get("Prefer"))
		assert.Equal(t, "/v1beta/models/"+dto.Banana3ImageModel+":generateContent", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		const bg = `{"fileData":{"mimeType":"image/jpeg","fileUri":"https://example.com/background.jpg"}}`
		const pngLayer = `{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/front.png"}}`
		const pngLayer2 = `{"fileData":{"mimeType":"image/png","fileUri":"https://example.com/foreground.png"}}`
		var parts string
		switch {
		case gjson.GetBytes(body, "generationConfig.imageConfig.task").String() == "SVG_LAYERING":
			parts = fmt.Sprintf(`{"inlineData":{"mimeType":"image/svg+xml","data":%q}},%s`, base64.StdEncoding.EncodeToString([]byte(svg)), pngLayer)
		case gjson.GetBytes(body, "layer").Bool():
			assert.EqualValues(t, 4, gjson.GetBytes(body, "max_layers").Int())
			assert.Equal(t, "transparent", gjson.GetBytes(body, "background").String())
			parts = strings.Join([]string{bg, pngLayer, pngLayer2, pngLayer, `{"thought":true,"fileData":{"mimeType":"image/png","fileUri":"https://example.com/thought.png"}}`, `{"text":"https://example.com/text.png"}`}, ",")
		default:
			assert.True(t, gjson.GetBytes(body, "layer").Exists())
			parts = bg
		}
		_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"parts":[%s]}}]}`, parts)
	}))
	t.Cleanup(upstream.Close)
	engine, user, token := setupBananaSyncRouter(t, upstream.URL, "fixture-channel-key", `param("output_mode") == "svg_layers" ? tier("async_svg_layer", fixed(0.10)) * image_count : param("generationConfig.imageConfig.task") == "SVG_LAYERING" ? tier("sync_svg_layer", fixed(0.20)) * image_count : param("layer") == true ? tier("sync_png_image", fixed(0.10)) * image_count : tier("image", fixed(0.10)) * image_count`)
	poor := model.Token{UserId: user.Id, Key: "bananasynclow", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: common.QuotaRound(0.10 * common.QuotaPerUnit), Group: "default"}
	require.NoError(t, model.DB.Create(&poor).Error)

	for _, tc := range []struct {
		name, params, task string
		status, count      int
		price              float64
		send               bool
	}{
		{name: "ordinary explicit false", params: `,"layer":false`, status: http.StatusOK, count: 1, price: 0.10, send: true},
		{name: "PNG actual files", params: `,"layer":true,"max_layers":4,"background":"transparent"`, status: http.StatusOK, count: 3, price: 0.30, send: true},
		{name: "SVG rasters including definitions", task: `,"task":"SVG_LAYERING"`, status: http.StatusOK, count: 2, price: 0.40, send: true},
		{name: "invalid count", params: `,"layer":true,"max_layers":7`, status: http.StatusBadRequest},
		{name: "balance below layer reservation", params: `,"layer":true,"max_layers":4`, status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := submits.Load()
			var prior model.User
			require.NoError(t, model.DB.First(&prior, user.Id).Error)
			key := token.Key
			if tc.status == http.StatusForbidden {
				key = poor.Key
			}
			req := httptest.NewRequest(http.MethodPost, "/v1beta/models/"+dto.Banana3ImageModel+":generateContent", strings.NewReader(`{"contents":[{"parts":[{"text":"Split"}]}],"generationConfig":{"responseModalities":["IMAGE"],"imageConfig":{"aspectRatio":"3:2"`+tc.task+`}}`+tc.params+`}`))
			req.Header.Set("Authorization", "Bearer sk-"+key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if !tc.send {
				assert.Equal(t, before, submits.Load())
				require.Eventually(t, func() bool {
					var after model.User
					return model.DB.First(&after, user.Id).Error == nil && after.Quota == prior.Quota
				}, 5*time.Second, 10*time.Millisecond)
				return
			}
			require.Equal(t, before+1, submits.Load())
			var entries []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ? AND user_id = ?", model.LogTypeConsume, user.Id).Order("id DESC").Find(&entries).Error)
			require.Len(t, entries, int(before)+1)
			assert.EqualValues(t, tc.count, gjson.Get(entries[0].Other, "image_count").Int())
			quota := common.QuotaRound(tc.price * common.QuotaPerUnit)
			assert.Equal(t, quota, entries[0].Quota)
			var after model.User
			require.NoError(t, model.DB.First(&after, user.Id).Error)
			assert.Equal(t, quota, prior.Quota-after.Quota)
		})
	}
}

func setupBananaSyncRouter(t *testing.T, upstreamURL, channelKey, expression string) (*gin.Engine, model.User, model.Token) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	oldDB, oldLog := model.DB, model.LOG_DB
	oldRedis, oldCache, oldConsume := common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLog
		common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = oldRedis, oldCache, oldConsume
		common.SetDatabaseTypes(oldMainType, oldLogType)
	})
	model.DB = imageRouterDatabase(t, "banana-sync")
	dialect := common.DatabaseType(model.DB.Dialector.Name())
	common.SetDatabaseTypes(dialect, dialect)
	common.RedisEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = false, false, true
	t.Setenv("LOG_SQL_DSN", "")
	master := common.IsMasterNode
	common.IsMasterNode = false
	initErr := model.InitLogDB()
	common.IsMasterNode = master
	require.NoError(t, initErr)
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{}, &model.Option{}, &model.Log{}, &model.SubscriptionPlan{}, &model.UserSubscription{}))
	versionSQL := "select version()"
	if dialect == common.DatabaseTypeSQLite {
		versionSQL = "select sqlite_version()"
	}
	var version string
	require.NoError(t, model.DB.Raw(versionSQL).Scan(&version).Error)
	t.Logf("database=%s version=%s", dialect, version)
	service.InitHttpClient()
	pricing := config.GlobalConfig.Get("billing_setting").(*billing_setting.BillingSetting)
	previous := *pricing
	t.Cleanup(func() { *pricing = previous })
	pricing.BillingMode = map[string]string{dto.Banana3ImageModel: billing_setting.BillingModeTieredExpr}
	pricing.BillingExpr = map[string]string{dto.Banana3ImageModel: expression}
	const balance = 50_000_000
	user := model.User{Username: "banana-sync", Group: "default", Status: common.UserStatusEnabled, Quota: balance}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "bananasynclocalkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: balance, Group: "default"}
	require.NoError(t, model.DB.Create(&token).Error)
	channel := model.Channel{Id: 130, Name: "Banana layers", Key: channelKey, Type: constant.ChannelTypeGemini, Status: common.ChannelStatusEnabled, Models: dto.Banana3ImageModel, Group: "default", BaseURL: &upstreamURL}
	if strings.HasPrefix(upstreamURL, "http://127.0.0.1:") {
		channel.SetSetting(dto.ChannelSettings{ImageLayering: &dto.ImageLayeringConfig{Protocol: dto.ImageLayeringYottsuno, Layers: &dto.ImageLayeringCapability{Edit: []string{"1K"}, LayerCounts: []int{4}}}})
	}
	require.NoError(t, model.DB.Create(&channel).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: dto.Banana3ImageModel, ChannelId: channel.Id, Enabled: true, Weight: 1}).Error)
	engine := gin.New()
	SetRelayRouter(engine)
	return engine, user, token
}

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}
