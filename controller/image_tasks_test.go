package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/pkg/mediaretry"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	globalsetting "github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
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
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

func TestImageTaskPresentationDatabaseMatrix(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			var dialector gorm.Dialector
			switch engine {
			case "mysql":
				dsn := os.Getenv("IMAGE_TASK_TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("IMAGE_TASK_TEST_MYSQL_DSN is not configured")
				}
				require.Contains(t, dsn, "/new_api_image_test_presentation", "Use the dedicated disposable presentation database")
				dialector = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("IMAGE_TASK_TEST_PG_DSN")
				if dsn == "" {
					t.Skip("IMAGE_TASK_TEST_PG_DSN is not configured")
				}
				require.Contains(t, dsn, "dbname=new_api_image_test_presentation", "Use the dedicated disposable presentation database")
				dialector = postgres.Open(dsn)
			default:
				dialector = sqlite.Open(filepath.Join(t.TempDir(), "presentation.db"))
			}
			db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			logDialector := gorm.Dialector(sqlite.Open(filepath.Join(t.TempDir(), "refund-logs.db")))
			logEngine := "sqlite"
			if engine == "mysql" && os.Getenv("IMAGE_TASK_TEST_LOG_MYSQL_DSN") != "" {
				dsn := os.Getenv("IMAGE_TASK_TEST_LOG_MYSQL_DSN")
				require.Contains(t, dsn, "/new_api_refund_test_logs", "Use the dedicated disposable refund log database")
				logDialector, logEngine = mysql.Open(dsn), engine
			}
			if engine == "postgres" && os.Getenv("IMAGE_TASK_TEST_LOG_PG_DSN") != "" {
				dsn := os.Getenv("IMAGE_TASK_TEST_LOG_PG_DSN")
				require.Contains(t, dsn, "dbname=new_api_refund_test_logs", "Use the dedicated disposable refund log database")
				logDialector, logEngine = postgres.Open(dsn), engine
			}
			logDB, err := gorm.Open(logDialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			previousDB, previousLogDB, previousType := model.DB, model.LOG_DB, common.MainDatabaseType()
			previousLogType := common.LogDatabaseType()
			model.DB, model.LOG_DB = db, logDB
			common.SetMainDatabaseType(common.DatabaseType(engine))
			common.SetLogDatabaseType(common.DatabaseType(logEngine))
			entities := []any{&model.User{}, &model.UserSubscription{}, &model.Token{}, &model.CanvasGrant{}, &model.Channel{}, &model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncImageEvent{}, &model.AsyncImageBill{}, &model.AsyncImageUsageProjection{}, &model.QuotaData{}, &model.ImageOutbox{}, &model.AsyncImageResult{}, &model.ImageStorageObject{}, &model.ImageStorageProfile{}, &model.Option{}, &model.Task{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.MediaArtifactObject{}}
			t.Cleanup(func() {
				model.DB, model.LOG_DB = previousDB, previousLogDB
				common.SetMainDatabaseType(previousType)
				common.SetLogDatabaseType(previousLogType)
				assert.NoError(t, db.Migrator().DropTable(entities...))
				assert.NoError(t, logDB.Migrator().DropTable(&model.Log{}, &model.AsyncImageLogReceipt{}))
				logConnection, logCloseErr := logDB.DB()
				if assert.NoError(t, logCloseErr) {
					assert.NoError(t, logConnection.Close())
				}
				connection, closeErr := db.DB()
				if assert.NoError(t, closeErr) {
					assert.NoError(t, connection.Close())
				}
			})
			for range 2 {
				require.NoError(t, db.AutoMigrate(&model.TaskPerfSample{}, &model.AsyncImageTask{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}))
				assert.True(t, db.Migrator().HasIndex(&model.AsyncImageTask{}, "idx_image_created_task"))
			}
			// Rebuild the released table shape, then exercise the same startup
			// migration against both existing data and its unique task identifier.
			require.NoError(t, db.Migrator().DropIndex(&model.AsyncImageTask{}, "idx_image_created_task"))
			require.NoError(t, db.Migrator().DropColumn(&model.AsyncImageTask{}, "OutputMode"))
			legacyImage := model.AsyncImageTask{TaskId: "legacy-image-list-upgrade", UserId: 90101, TokenId: 90201, Status: model.ImageTaskSucceeded, BillingStatus: "succeeded", Quota: 120, ImageCount: 2, ResultCount: 2, PromptSummary: "historical image prompt", RequestCipher: []byte("historical encrypted request"), Attempts: `[{"channel_id":301}]`, CreatedAt: 1700000000, FinishedAt: 1700000020}
			require.NoError(t, db.Omit("OutputMode").Create(&legacyImage).Error)
			require.NoError(t, db.Migrator().DropColumn(&model.AsyncMediaJob{}, "RefundLogPayload"))
			legacy := model.AsyncMediaJob{TaskId: "legacy-video-refund-upgrade", IdentityHash: "legacy-video-refund-identity", UserId: 90101, TokenId: 90201, Provider: "drama", Model: "legacy-video-model", Group: "refund-upgrade", Status: "execution_unknown", StorageStatus: "pending", BillingStatus: "unknown", Quota: 120, ErrorMessage: "historical video submission diagnostic", CreatedAt: 1700000000, ExpiresAt: 1800000000}
			require.NoError(t, db.Omit("RefundLogPayload").Create(&legacy).Error)
			for range 2 {
				require.NoError(t, db.AutoMigrate(entities...))
				require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.AsyncImageLogReceipt{}))
				assert.True(t, db.Migrator().HasIndex(&model.AsyncImageTask{}, "idx_image_created_task"))
				assert.True(t, db.Migrator().HasIndex(&model.AsyncImageTask{}, "idx_image_user_created"))
				assert.True(t, db.Migrator().HasColumn(&model.AsyncImageTask{}, "OutputMode"))
			}
			var upgradedImage model.AsyncImageTask
			require.NoError(t, db.Take(&upgradedImage, legacyImage.Id).Error)
			assert.Equal(t, legacyImage, upgradedImage, "adding the list index must preserve historical task content and accounting")
			duplicateImage := legacyImage
			duplicateImage.Id = 0
			require.Error(t, db.Create(&duplicateImage).Error, "adding the list index must preserve task_id uniqueness")
			require.NoError(t, db.Delete(&legacyImage).Error)
			var upgraded model.AsyncMediaJob
			require.NoError(t, db.Take(&upgraded, legacy.ID).Error)
			assert.Equal(t, legacy, upgraded, "adding the refund log outbox must preserve historical task and accounting data")
			assert.Empty(t, upgraded.RefundLogPayload)
			duplicateLegacy := legacy
			duplicateLegacy.ID, duplicateLegacy.IdentityHash = 0, "legacy-video-refund-duplicate"
			require.Error(t, db.Create(&duplicateLegacy).Error, "upgrading must preserve task_id uniqueness")
			require.NoError(t, db.Delete(&legacy).Error)
			var version string
			versionQuery := "SELECT VERSION()"
			if engine == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("Database version: %s", version)
			logVersionQuery := "SELECT VERSION()"
			if logEngine == "sqlite" {
				logVersionQuery = "SELECT sqlite_version()"
			}
			var logVersion string
			require.NoError(t, logDB.Raw(logVersionQuery).Scan(&logVersion).Error)
			t.Logf("Separate log database (%s) version: %s", logEngine, logVersion)
			now := time.Now().Unix()
			require.NoError(t, db.Create(&model.User{Id: 101, Username: "creator", DisplayName: "Creative account", Password: "password-secret-canary", AffCode: "creator"}).Error)
			require.NoError(t, db.Create(&model.User{Id: 102, Username: "other", AffCode: "other"}).Error)
			require.NoError(t, db.Create(&model.Token{Id: 201, UserId: 101, Name: "Studio Key", Key: "token-secret-canary"}).Error)
			require.NoError(t, db.Create(&model.Token{Id: 202, UserId: 102, Name: "Other user key", Key: "other-token-secret"}).Error)
			t.Run("image_layer_media_filters", func(t *testing.T) {
				t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
				t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
				const day = "2026-12-16"
				historical := time.Date(2026, time.December, 16, 13, 41, 18, 0, time.FixedZone("UTC+8", 8*3600)).Unix()
				const pngID = "asyncimg_layer-history-png"
				const svgID = "asyncimg_layer-history-svg"
				const failedID = "asyncimg_layer-history-failed"
				const queuedID = "asyncimg_layer-new-svg"
				png := model.AsyncImageTask{TaskId: pngID, Model: dto.Banana3ImageModel, UserId: 101, TokenId: 201, Status: model.ImageTaskSucceeded, ResultCount: 6, ImageCount: 6, BillingStatus: "succeeded", Quota: 120, CreatedAt: historical, FinishedAt: historical + 10, ExpiresAt: historical + 60}
				svg := png
				svg.TaskId, svg.ResultCount = svgID, 2
				failed := png
				failed.TaskId, failed.Status, failed.FinishedAt, failed.ExpiresAt = failedID, model.ImageTaskFailed, now-1, now+3600
				failed.ResultCount, failed.ImageCount, failed.Quota, failed.RequestRetainUntil = 0, 0, 0, now+3600
				failed.CreatedAt++
				var err error
				failed.RequestCipher, err = service.EncryptImagePayload([]byte(`{"output_mode":"layers"}`), "task:"+failedID)
				require.NoError(t, err)
				ordinary, other, unknown := png, png, failed
				ordinary.TaskId = "asyncimg_layer-ordinary-multi-image"
				other.TaskId, other.UserId, other.TokenId = "asyncimg_layer-other-owner", 102, 202
				unknown.TaskId, unknown.RequestCipher = "asyncimg_layer-unknown-mode", nil
				legacyTasks := []model.AsyncImageTask{png, svg, failed, ordinary, other, unknown}
				require.NoError(t, db.Omit("OutputMode").Create(&legacyTasks).Error)
				bills := []model.AsyncImageBill{
					{TaskId: pngID, BillingRequestId: pngID, Snapshot: `{"output_mode":"layers","billing_quantity":6}`},
					{TaskId: svgID, BillingRequestId: svgID, Snapshot: `{"output_mode":"svg_layers","billing_quantity":6}`},
					{TaskId: ordinary.TaskId, BillingRequestId: ordinary.TaskId, Snapshot: `{"image_count":6,"expression":{"params":{"output_mode":"layers"}}}`},
					{TaskId: other.TaskId, BillingRequestId: other.TaskId, Snapshot: `{"output_mode":"layers"}`},
				}
				require.NoError(t, db.Create(&bills).Error)
				queued := model.AsyncImageTask{TaskId: queuedID, Model: dto.Banana3ImageModel, UserId: 101, TokenId: 201, Status: model.ImageTaskQueued, OutputMode: dto.ImageOutputSVGLayers, CreatedAt: historical + 20}
				require.NoError(t, db.Create(&queued).Error)
				t.Cleanup(func() {
					require.NoError(t, db.Where("task_id IN ?", []string{pngID, svgID, ordinary.TaskId, other.TaskId}).Delete(&model.AsyncImageBill{}).Error)
					require.NoError(t, db.Where("task_id IN ?", []string{pngID, svgID, failedID, ordinary.TaskId, other.TaskId, unknown.TaskId, queuedID}).Delete(&model.AsyncImageTask{}).Error)
				})
				for range 2 {
					require.NoError(t, service.BackfillAsyncImageOutputModes(t.Context()))
				}
				for _, tc := range []struct {
					name, filter string
					admin        bool
					total        int
					succeeded    int
					ids          []string
				}{
					{"historical PNG and retained failure", "layers", false, 2, 1, []string{failedID, pngID}},
					{"new and historical SVG", "svg_layers", false, 2, 1, []string{queuedID, svgID}},
					{"administrator sees every matching owner", "layers", true, 3, 2, []string{failedID, pngID, other.TaskId}},
					{"pagination retains PNG statistics", "layers&page=2&page_size=1", false, 2, 1, []string{pngID}},
					{"all images include ordinary and unclassified tasks", "image", false, 6, 3, []string{queuedID, pngID, svgID, failedID, ordinary.TaskId, unknown.TaskId}},
				} {
					t.Run(tc.name, func(t *testing.T) {
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Request = httptest.NewRequest(http.MethodGet, "/?q=gemini-nano-banana-3&media_type="+tc.filter+"&timezone=Asia%2FShanghai&start_date="+day+"&end_date="+day, nil)
						ListMediaTasks(c, tc.admin)
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						var response struct {
							Data struct {
								Total int `json:"total"`
								Items []struct {
									TaskID    string `json:"task_id"`
									MediaType string `json:"media_type"`
								} `json:"items"`
								Stats struct {
									Succeeded int `json:"succeeded"`
								} `json:"stats"`
							} `json:"data"`
						}
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
						assert.Equal(t, tc.total, response.Data.Total)
						assert.Equal(t, tc.succeeded, response.Data.Stats.Succeeded)
						var ids []string
						for _, item := range response.Data.Items {
							assert.Equal(t, "image", item.MediaType)
							ids = append(ids, item.TaskID)
						}
						assert.ElementsMatch(t, tc.ids, ids)
					})
				}
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodGet, "/?media_type=svg_layers&timezone=Asia%2FShanghai&start_date="+day+"&end_date="+day, nil)
				GetImageReliability(c)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				var reliability struct {
					Data service.ImageReliabilityReport `json:"data"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &reliability))
				assert.EqualValues(t, 2, reliability.Data.Totals.Total)
			})
			require.NoError(t, db.Create(&model.Channel{Id: 301, Name: "Sunburst upstream", Key: "channel-secret-canary"}).Error)
			attempts, err := common.Marshal([]service.ImageChannelAttempt{{
				ChannelId: 301, KeyFingerprint: "fingerprint-canary", KeyIndex: 2, StartedAt: now - 40, FinishedAt: now - 10,
				Dispatched: true, HTTPStatus: http.StatusBadRequest, ErrorMessage: `{"message":"sanitized provider detail","input":"history-private-prompt"}`,
				ProviderCode: "invalid_request", ProviderStatus: "INVALID_ARGUMENT", UpstreamRequestID: "provider-request-1",
				LocalReferenceAttempts: []service.ImageLocalReferenceAttempt{
					{StartedAt: now - 24, FinishedAt: now - 22, Outcome: "failed", ErrorMessage: "image reference timed out at https://private.example/original?signature=local-download-secret"},
					{StartedAt: now - 21, FinishedAt: now - 18, Outcome: "succeeded"},
				},
			}})
			require.NoError(t, err)
			task := model.AsyncImageTask{TaskId: "asyncimg_success", UpstreamTaskId: "private-upstream-image", UserId: 101, TokenId: 201, ChannelId: 301, Group: "default", Platform: "openai", Dialect: "bb", RequestType: "image_to_image", Model: "gpt-image-2.5-sunburst", Status: model.ImageTaskSucceeded, BillingStatus: "succeeded", ImageCount: 1, ResultCount: 1, CreatedAt: now - 50, StartedAt: now - 40, FinishedAt: now - 10, Attempts: string(attempts), ReferenceUrls: `["https://example.com/private-reference"]`, RequestedResolution: "2K", ActualSize: "2048x1186"}
			require.NoError(t, db.Create(&task).Error)
			polling := model.AsyncImageTask{TaskId: "asyncimg_upstream_polling", UserId: 101, TokenId: 201, ChannelId: 301, Group: "default", Platform: "openai", Dialect: "async", RequestType: "text_to_image", Model: "async-image-model", Status: model.ImageTaskQueued, UpstreamTaskId: "private-upstream-job", DispatchedAt: now - 20, StartedAt: now - 20, NextAttemptAt: now + 10, CreatedAt: now - 20}
			require.NoError(t, db.Create(&polling).Error)
			require.NoError(t, db.Create(&model.AsyncImageTask{TaskId: "asyncimg_other", UserId: 102, TokenId: 202, Status: model.ImageTaskQueued, CreatedAt: now - 50}).Error)
			require.NoError(t, db.Create(&model.AsyncImageEvent{TaskId: task.TaskId, EventKey: "presentation-event", EventType: "settled", Status: model.ImageTaskSucceeded, Message: "routing-event-canary", CreatedAt: now - 10}).Error)
			require.NoError(t, db.Create(&model.ImageStorageProfile{ProfileId: "presentation-profile", Provider: "local", Class: "temporary", Root: "private-storage-canary"}).Error)
			require.NoError(t, db.Create(&model.ImageStorageObject{ObjectId: "presentation-output", ProfileId: "presentation-profile", ObjectKey: "private-object-canary", Width: 2048, Height: 1186, Status: "active"}).Error)
			require.NoError(t, db.Create(&model.AsyncImageResult{TaskId: task.TaskId, ImageIndex: 0, ObjectId: "presentation-output"}).Error)
			t.Run("audio task appears in searchable media center and detail", func(t *testing.T) {
				audio := model.Task{TaskID: "task_seed_audio_list", CreatedAt: now - 30, UpdatedAt: now - 20, SubmitTime: now - 30, Platform: "drama", UserId: 101, Group: "default", ChannelId: 301, Quota: 1750000, Action: "generate_audio", Status: model.TaskStatusQueued, Properties: model.Properties{OriginModelName: "seed-audio-1.5"}, PrivateData: model.TaskPrivateData{TokenId: 201}}
				audio.SetData(map[string]any{"model": "seed-audio-1.5", "status": "queued"})
				require.NoError(t, db.Create(&audio).Error)
				t.Cleanup(func() { assert.NoError(t, db.Delete(&audio).Error) })
				date := time.Unix(audio.CreatedAt, 0).UTC().Format(time.DateOnly)
				for _, admin := range []bool{false, true} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Request = httptest.NewRequest(http.MethodGet, "/?media_type=audio&q=seed-audio-1.5&start_date="+date+"&end_date="+date, nil)
					ListMediaTasks(c, admin)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var list struct{ Data struct{ Items []gin.H } }
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &list))
					require.Len(t, list.Data.Items, 1)
					assert.Equal(t, "audio", list.Data.Items[0]["media_type"])
					assert.Equal(t, "seed-audio-1.5", list.Data.Items[0]["model"])
				}
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", 101)
				c.Params = gin.Params{{Key: "task_id", Value: audio.TaskID}}
				c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
				GetMediaTask(c, false)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				assert.Contains(t, recorder.Body.String(), `"media_type":"audio"`)
			})
			t.Run("failed video duration uses its current attempt event", func(t *testing.T) {
				jobs := []model.AsyncMediaJob{
					{TaskId: "task_duration_failed", Status: "failed", BillingStatus: "refunded"},
					{TaskId: "task_duration_without_event", Status: "failed", BillingStatus: "refunded"},
					{TaskId: "task_duration_with_receipt", Status: "failed", BillingStatus: "refunded"},
					{TaskId: "task_duration_retrying", Status: "submitting", BillingStatus: "reserved"},
				}
				for i := range jobs {
					jobs[i].IdentityHash, jobs[i].Group = jobs[i].TaskId, "video-duration"
					jobs[i].UserId, jobs[i].TokenId, jobs[i].Provider = 101, 201, "drama"
					jobs[i].CreatedAt, jobs[i].ExpiresAt, jobs[i].AttemptGeneration = now-30, now+3600, 1
				}
				require.NoError(t, db.Create(&jobs).Error)
				receipt := model.Task{TaskID: jobs[2].TaskId, UserId: 101, Status: model.TaskStatusFailure, FinishTime: now - 25}
				require.NoError(t, db.Create(&receipt).Error)
				events := []model.AsyncMediaEvent{
					{TaskId: jobs[0].TaskId, EventKey: "duration-failed", EventType: "failed", Status: "failed", AttemptGeneration: 1, CreatedAt: now - 28},
					{TaskId: jobs[0].TaskId, EventKey: "duration-refunded", EventType: "billing_refunded", Status: "failed", AttemptGeneration: 1, CreatedAt: now - 20},
					{TaskId: jobs[1].TaskId, EventKey: "duration-stale-failure", EventType: "failed", Status: "failed", AttemptGeneration: 0, CreatedAt: now - 26},
					{TaskId: jobs[2].TaskId, EventKey: "duration-receipt-failure", EventType: "failed", Status: "failed", AttemptGeneration: 1, CreatedAt: now - 23},
					{TaskId: jobs[3].TaskId, EventKey: "duration-retrying-failure", EventType: "failed", Status: "failed", AttemptGeneration: 1, CreatedAt: now - 27},
				}
				require.NoError(t, db.Create(&events).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&events).Error)
					assert.NoError(t, db.Delete(&receipt).Error)
					assert.NoError(t, db.Delete(&jobs).Error)
				})
				date := time.Unix(jobs[0].CreatedAt, 0).UTC().Format(time.DateOnly)
				for _, admin := range []bool{false, true} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Request = httptest.NewRequest(http.MethodGet, "/?group=video-duration&sort_by=finished_at&sort_order=desc&start_date="+date+"&end_date="+date, nil)
					ListMediaTasks(c, admin)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var list struct {
						Data struct {
							Items []gin.H
							Stats struct {
								AverageDurationMS *float64 `json:"average_duration_ms"`
							}
						}
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &list))
					require.Len(t, list.Data.Items, len(jobs))
					assert.Equal(t, jobs[2].TaskId, list.Data.Items[0]["task_id"])
					assert.Equal(t, jobs[0].TaskId, list.Data.Items[1]["task_id"])
					assert.Equal(t, float64(now-28), list.Data.Items[1]["finished_at"])
					assert.Equal(t, float64(2000), list.Data.Items[1]["duration_ms"])
					for _, item := range list.Data.Items[2:] {
						assert.Zero(t, item["finished_at"])
						assert.Nil(t, item["duration_ms"])
					}
					assert.Nil(t, list.Data.Stats.AverageDurationMS)

					recorder = httptest.NewRecorder()
					c, _ = gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Params = gin.Params{{Key: "task_id", Value: jobs[0].TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
					GetMediaTask(c, admin)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var detail struct{ Data struct{ Task gin.H } }
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &detail))
					assert.Equal(t, float64(now-28), detail.Data.Task["finished_at"])
					assert.Equal(t, float64(2000), detail.Data.Task["duration_ms"])
				}
			})
			t.Run("average duration uses successful image and video tasks across pages", func(t *testing.T) {
				images := []model.AsyncImageTask{
					{TaskId: "asyncimg_duration_succeeded", Status: model.ImageTaskSucceeded, FinishedAt: now - 20},
					{TaskId: "asyncimg_duration_failed", Status: model.ImageTaskFailed, FinishedAt: now},
					{TaskId: "asyncimg_duration_missing_finish", Status: model.ImageTaskSucceeded},
				}
				for i := range images {
					images[i].Group, images[i].UserId, images[i].TokenId, images[i].CreatedAt = "average-duration", 101, 201, now-60
				}
				video := model.AsyncMediaJob{TaskId: "task_duration_succeeded", IdentityHash: "video-duration-succeeded", UserId: 101, TokenId: 201, Provider: "drama", Group: "average-duration", Status: "succeeded", StorageStatus: "upstream", BillingStatus: "settled", CreatedAt: now - 60, ExpiresAt: now + 3600}
				receipt := model.Task{TaskID: video.TaskId, UserId: 101, Status: model.TaskStatusSuccess, FinishTime: now - 40}
				require.NoError(t, db.Create(&images).Error)
				require.NoError(t, db.Create(&video).Error)
				require.NoError(t, db.Create(&receipt).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&receipt).Error)
					assert.NoError(t, db.Delete(&video).Error)
					assert.NoError(t, db.Delete(&images).Error)
				})
				date := time.Unix(video.CreatedAt, 0).UTC().Format(time.DateOnly)
				params := url.Values{"group": {video.Group}, "page_size": {"1"}, "start_date": {date}, "end_date": {date}}
				for _, admin := range []bool{false, true} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Request = httptest.NewRequest(http.MethodGet, "/?"+params.Encode(), nil)
					ListMediaTasks(c, admin)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var response struct {
						Data struct {
							Items []gin.H
							Total int
							Stats struct {
								AverageDurationMS *float64 `json:"average_duration_ms"`
							}
						}
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					require.NotNil(t, response.Data.Stats.AverageDurationMS)
					assert.Len(t, response.Data.Items, 1)
					assert.Equal(t, 4, response.Data.Total)
					assert.Equal(t, float64(30000), *response.Data.Stats.AverageDurationMS)
				}
			})
			t.Run("refunded task costs", func(t *testing.T) {
				images := []model.AsyncImageTask{
					{TaskId: "asyncimg_refund_cost_confirmed", BillingStatus: "refunded"},
					{TaskId: "asyncimg_refund_cost_zero", BillingStatus: "refunded"},
					{TaskId: "asyncimg_refund_cost_missing", BillingStatus: "refunded"},
					{TaskId: "asyncimg_refund_cost_foreign_bill", BillingStatus: "refunded"},
					{TaskId: "asyncimg_refund_cost_unconfirmed", BillingStatus: "refunded"},
				}
				for i := range images {
					images[i].UserId, images[i].TokenId, images[i].Group = 101, 201, "refund-cost"
					images[i].Status, images[i].CreatedAt = model.ImageTaskFailed, now-30
				}
				require.NoError(t, db.Create(&images).Error)
				bills := []model.AsyncImageBill{
					{TaskId: images[0].TaskId, UserId: 101, TokenId: 201, Status: "refunded", ReservedQuota: 250000, ReservedAt: now - 20, BillingRequestId: "refund-cost-confirmed"},
					{TaskId: images[1].TaskId, UserId: 101, TokenId: 201, Status: "refunded", ReservedQuota: 0, ReservedAt: now - 20, BillingRequestId: "refund-cost-zero"},
					{TaskId: images[3].TaskId, UserId: 102, TokenId: 202, Status: "refunded", ReservedQuota: 999999, ReservedAt: now - 20, BillingRequestId: "refund-cost-foreign"},
					{TaskId: images[4].TaskId, UserId: 101, TokenId: 201, Status: "reserved", ReservedQuota: 999999, ReservedAt: now - 20, BillingRequestId: "refund-cost-unconfirmed"},
				}
				require.NoError(t, db.Create(&bills).Error)
				videoIDs := []string{"video_refund_cost_full", "video_refund_cost_legacy", "video_refund_cost_partial", "video_refund_cost_ambiguous", "video_refund_cost_foreign", "video_refund_cost_missing"}
				jobs := make([]model.AsyncMediaJob, 0, len(videoIDs))
				for _, id := range videoIDs {
					jobs = append(jobs, model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: 101, TokenId: 201, Group: "refund-cost", Status: "failed", BillingStatus: "refunded", CreatedAt: now - 30, ExpiresAt: now + 3600})
				}
				require.NoError(t, db.Create(&jobs).Error)
				logs := []model.Log{
					{Other: `{"task_id":"video_refund_cost_full","reason":"generation failed","actual_quota":0,"pre_consumed_quota":125000}`, Quota: 125000, RequestId: "refund-cost-full"},
					{Other: `{"task_id":"video_refund_cost_full","reason":"generation failed","actual_quota":0,"pre_consumed_quota":125000}`, Quota: 125000, RequestId: "refund-cost-full"},
					{Other: `{"task_id":"video_refund_cost_legacy","reason":"generation failed"}`, Quota: 62500, RequestId: "refund-cost-legacy"},
					{Other: `{"task_id":"video_refund_cost_partial","actual_quota":5000,"pre_consumed_quota":10000}`, Quota: 5000, RequestId: "refund-cost-partial"},
					{Other: `{"task_id":"video_refund_cost_ambiguous","reason":"generation failed","actual_quota":0,"pre_consumed_quota":125000}`, Quota: 125000, RequestId: "refund-cost-ambiguous-one"},
					{Other: `{"task_id":"video_refund_cost_ambiguous","reason":"generation failed","actual_quota":0,"pre_consumed_quota":250000}`, Quota: 250000, RequestId: "refund-cost-ambiguous-two"},
					{Other: `{"task_id":"video_refund_cost_foreign","reason":"generation failed"}`, Quota: 999999, RequestId: "refund-cost-foreign", TokenId: 202},
					{Other: `{"task_id":"videoXrefundXcostXmissing","reason":"generation failed"}`, Quota: 999999, RequestId: "refund-cost-wildcard-decoy"},
				}
				for i := range logs {
					logs[i].Type, logs[i].UserId, logs[i].CreatedAt = model.LogTypeRefund, 101, now-10
					if logs[i].TokenId == 0 {
						logs[i].TokenId = 201
					}
				}
				require.NoError(t, logDB.Create(&logs).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&images).Error)
					assert.NoError(t, db.Delete(&bills).Error)
					assert.NoError(t, db.Delete(&jobs).Error)
					assert.NoError(t, logDB.Delete(&logs).Error)
				})
				known := map[string]float64{images[0].TaskId: 0.5, images[1].TaskId: 0, videoIDs[0]: 0.25, videoIDs[1]: 0.125}
				type refundCostView struct {
					TaskID       string   `json:"task_id"`
					Cost         float64  `json:"cost"`
					RefundedCost *float64 `json:"refunded_cost"`
				}
				for _, admin := range []bool{false, true} {
					t.Run(fmt.Sprintf("admin=%t", admin), func(t *testing.T) {
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Request = httptest.NewRequest(http.MethodGet, "/?group=refund-cost", nil)
						ListMediaTasks(c, admin)
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						var response struct {
							Data struct{ Items []refundCostView }
						}
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
						require.Len(t, response.Data.Items, len(images)+len(jobs))
						for _, item := range response.Data.Items {
							assert.Zero(t, item.Cost, "the actual charge remains zero after a refund")
							amount, found := known[item.TaskID]
							if found {
								require.NotNil(t, item.RefundedCost, item.TaskID)
								assert.Equal(t, amount, *item.RefundedCost, item.TaskID)
							} else {
								assert.Nil(t, item.RefundedCost, item.TaskID)
							}
							recorder = httptest.NewRecorder()
							c, _ = gin.CreateTestContext(recorder)
							c.Set("id", 101)
							c.Params = gin.Params{{Key: "task_id", Value: item.TaskID}}
							c.Request = httptest.NewRequest(http.MethodGet, "/"+item.TaskID, nil)
							GetMediaTask(c, admin)
							require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
							var detail struct{ Data struct{ Task refundCostView } }
							require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &detail))
							assert.Equal(t, item, detail.Data.Task)
						}
					})
				}
				t.Run("durable refund amount survives missing history", func(t *testing.T) {
					previousRedis := common.RedisEnabled
					common.RedisEnabled = false
					defer func() { common.RedisEnabled = previousRedis }()
					payer := model.User{Id: 103, Username: "refund-payer", AffCode: "refund-payer", Quota: 750000, UsedQuota: 250000}
					key := model.Token{Id: 203, UserId: payer.Id, Key: "refund-cost-payer-key", RemainQuota: 750000, UsedQuota: 250000}
					channel := model.Channel{Id: 303, Name: "refund-cost-payer-channel", UsedQuota: 250000}
					require.NoError(t, db.Create(&payer).Error)
					require.NoError(t, db.Create(&key).Error)
					require.NoError(t, db.Create(&channel).Error)
					job := model.AsyncMediaJob{TaskId: "video_refund_cost_persisted", IdentityHash: "refund-cost-persisted", UserId: payer.Id, TokenId: key.Id, ChannelId: channel.Id, Status: "submitted", BillingStatus: "reserved", Quota: 250000, CreatedAt: now - 30, ExpiresAt: now + 3600}
					native := model.Task{TaskID: job.TaskId, UserId: payer.Id, ChannelId: channel.Id, Status: model.TaskStatusSubmitted, Quota: job.Quota, SubmitTime: job.CreatedAt,
						PrivateData: model.TaskPrivateData{AsyncMedia: true, TokenId: key.Id, DurableBilling: true, SubmitAccountingRecorded: true}}
					require.NoError(t, db.Create(&job).Error)
					require.NoError(t, db.Create(&native).Error)
					t.Cleanup(func() {
						assert.NoError(t, db.Delete(&native).Error)
						assert.NoError(t, db.Delete(&job).Error)
						assert.NoError(t, db.Delete(&key).Error)
						assert.NoError(t, db.Delete(&payer).Error)
						assert.NoError(t, db.Delete(&channel).Error)
					})
					native.Status, native.FailReason = model.TaskStatusFailure, "generation failed"
					replay := native
					won, _, err := model.SettleTaskBilling(t.Context(), &native, model.TaskStatusSubmitted, 0, nil, "")
					require.NoError(t, err)
					require.True(t, won)
					var saved model.Task
					require.NoError(t, db.Take(&saved, native.ID).Error)
					assert.Zero(t, saved.Quota)
					require.NotNil(t, saved.PrivateData.RefundedQuota)
					assert.Equal(t, 250000, *saved.PrivateData.RefundedQuota)
					won, _, err = model.SettleTaskBilling(t.Context(), &replay, model.TaskStatusSubmitted, 0, nil, "")
					require.NoError(t, err)
					assert.False(t, won, "retaining the amount must not permit another refund")
					require.NoError(t, db.Take(&payer, payer.Id).Error)
					assert.Equal(t, 1000000, payer.Quota)
					previousLogs := model.LOG_DB
					model.LOG_DB = nil
					defer func() { model.LOG_DB = previousLogs }()
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", payer.Id)
					c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/"+job.TaskId, nil)
					GetMediaTask(c, false)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var detail struct{ Data struct{ Task refundCostView } }
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &detail))
					require.NotNil(t, detail.Data.Task.RefundedCost)
					assert.Equal(t, 0.5, *detail.Data.Task.RefundedCost)
				})
				t.Run("unavailable refund history keeps task lists available", func(t *testing.T) {
					require.NoError(t, logDB.Migrator().RenameTable(&model.Log{}, "unavailable_refund_history"))
					defer func() { require.NoError(t, logDB.Migrator().RenameTable("unavailable_refund_history", &model.Log{})) }()
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Request = httptest.NewRequest(http.MethodGet, "/?group=refund-cost", nil)
					ListMediaTasks(c, false)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var response struct {
						Data struct{ Items []refundCostView }
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					require.Len(t, response.Data.Items, len(images)+len(jobs))
					for _, item := range response.Data.Items {
						if strings.HasPrefix(item.TaskID, "video_") {
							assert.Nil(t, item.RefundedCost, item.TaskID)
						}
					}
				})
			})

			t.Run("public image query failure semantics", func(t *testing.T) {
				for _, tc := range []struct {
					name, status, action, summary string
					task                          model.AsyncImageTask
					retryable                     bool
				}{
					{name: "quota_wait", status: "queued", action: "wait_local_dependency", summary: "图片额度校验暂时不可用", retryable: true, task: model.AsyncImageTask{Status: model.ImageTaskQueued, ErrorCode: "quota_cache_unavailable", PublicErrorCode: 606, ErrorMessage: "Local wallet cache temporarily unavailable", NextAttemptAt: now + 10}},
					{name: "capacity_wait", status: "queued", action: "wait_capacity", summary: "图片处理容量暂时不可用", retryable: true, task: model.AsyncImageTask{Status: model.ImageTaskQueued, ErrorCode: "local_capacity_busy", PublicErrorCode: 603, ErrorMessage: "Local image capacity is busy", NextAttemptAt: now + 10}},
					{name: "material_rejected", status: "failed", summary: "参考图超过上游 20MB 限制", task: model.AsyncImageTask{Status: model.ImageTaskFailed, ErrorCode: "upstream_job_failed", PublicErrorCode: 604, ErrorMessage: "参考图过大（25.4MB，上限 20MB）"}},
					{name: "pending_job", status: "processing", task: model.AsyncImageTask{Status: model.ImageTaskQueued, UpstreamTaskId: "accepted", NextAttemptAt: now + 10}},
					{name: "unknown", status: "failed", summary: "上游请求超时", task: model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, ErrorCode: "upstream_transport_timeout", PublicErrorCode: 608, ErrorMessage: `{"error":{"message":"request timed out; Bearer private-token"},"input":"private-prompt"}`, DispatchedAt: now - 1}},
				} {
					t.Run(tc.name, func(t *testing.T) {
						tc.task.TaskId, tc.task.UserId, tc.task.TokenId = "public_notice_"+tc.name, 101, 201
						if tc.action != "" {
							decision, err := common.Marshal(service.ImageRetryDecision{Version: 1, Action: tc.action, Stage: "prepare"})
							require.NoError(t, err)
							tc.task.RetryDecision = string(decision)
						}
						require.NoError(t, db.Create(&tc.task).Error)
						t.Cleanup(func() { assert.NoError(t, db.Delete(&tc.task).Error) })
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Set("token_id", 201)
						c.Params = gin.Params{{Key: "task_id", Value: tc.task.TaskId}}
						c.Request = httptest.NewRequest(http.MethodGet, "/v1/images/tasks_async/"+tc.task.TaskId, nil)
						QueryAsyncImage(c)
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						var response map[string]any
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
						assert.Equal(t, tc.status, response["status"])
						assert.EqualValues(t, tc.task.PublicErrorCode, response["failure_code"])
						assert.Equal(t, tc.summary, response["error_summary"])
						assert.Equal(t, tc.retryable, response["error_retryable"])
						assert.Contains(t, response, "error_stage")
						assert.NotContains(t, recorder.Body.String(), "private-token")
						assert.NotContains(t, recorder.Body.String(), "private-prompt")
						if tc.status == "failed" {
							assert.EqualValues(t, tc.task.PublicErrorCode, response["error_code"])
							assert.Equal(t, response["error_message"], response["fail_reason"])
						} else {
							assert.NotContains(t, response, "fail_reason")
						}
						if tc.name == "material_rejected" {
							assert.Contains(t, response["fail_reason"], "上限 20MB")
						}
						if tc.retryable {
							assert.NotEmpty(t, response["error_suggestion"])
							assert.NotEmpty(t, response["error_message"])
						}
					})
				}
			})
			t.Run("image size compatibility explanations share the committed retry decision", func(t *testing.T) {
				const upstreamReason = "No eligible upstream image provider supports the requested image size or resolution tier. Adjust size/resolution or select a compatible route."
				for _, item := range []struct {
					name, status, internal, action, reason, suggestion string
					publicCode                                         int
					retryable                                          bool
				}{
					{"legacy", model.ImageTaskFailed, "upstream_failed", "stop", "unknown_error", "停止", 610, false},
					{"switch", model.ImageTaskQueued, "upstream_image_route_incompatible", "switch_account", "incompatible_image_route", "安排", 603, true},
					{"exhausted", model.ImageTaskFailed, "image_compatible_accounts_exhausted", "stop", "no_compatible_account", "管理员", 603, false},
					{"budget", model.ImageTaskFailed, "upstream_image_route_incompatible", "stop", "compatibility_retry_budget_exhausted", "预算", 603, false},
				} {
					t.Run(item.name, func(t *testing.T) {
						history, err := common.Marshal([]service.ImageChannelAttempt{{ChannelId: 301, Dispatched: true, FinishedAt: now - 1, HTTPStatus: http.StatusUnprocessableEntity, ProviderCode: "image_size_not_supported", ErrorMessage: upstreamReason}})
						require.NoError(t, err)
						decision := service.ImageRetryDecision{Version: 1, Stage: "submit", Action: item.action, Reason: item.reason, Rule: item.internal, Budget: "capacity", Used: 1, Limit: 3, TotalUsed: 1, TotalLimit: 16}
						current := model.AsyncImageTask{TaskId: "asyncimg_compatibility_" + item.name, UserId: 101, TokenId: 201, ChannelId: 301, Group: "default", Model: "image-model", Platform: "openai", Dialect: "async", Status: item.status, BillingStatus: "refunded", PublicErrorCode: item.publicCode, ErrorCode: item.internal, ErrorMessage: upstreamReason + "; Bearer compatibility-secret-canary", Attempts: string(history), RequestedSize: "2048x1152", RequestedResolution: "2K", CreatedAt: now, ExpiresAt: now + 3600}
						if item.retryable {
							current.NextAttemptAt, current.BillingStatus = now+10, "reserved"
							decision.NextAttemptAt = current.NextAttemptAt
						}
						encoded, err := common.Marshal(decision)
						require.NoError(t, err)
						current.RetryDecision = string(encoded)
						require.NoError(t, db.Create(&current).Error)
						t.Cleanup(func() {
							assert.NoError(t, db.Where("task_id = ?", current.TaskId).Delete(&model.AsyncImageTask{}).Error)
						})
						var explanation string
						for _, endpoint := range []string{"image-public", "media-public", "owner", "admin", "owner-list", "admin-list", "media-list"} {
							recorder := httptest.NewRecorder()
							c, _ := gin.CreateTestContext(recorder)
							c.Set("id", current.UserId)
							c.Set("token_id", current.TokenId)
							c.Params = gin.Params{{Key: "task_id", Value: current.TaskId}}
							path := "/v1/images/tasks_async/" + current.TaskId
							if endpoint != "image-public" {
								path = "/v1/media/tasks_async/" + current.TaskId
							}
							c.Request = httptest.NewRequest(http.MethodGet, path+"?task_id="+current.TaskId+"&media_type=image", nil)
							switch endpoint {
							case "image-public", "media-public":
								QueryAsyncImage(c)
							case "owner-list", "admin-list":
								ListImageTasks(c, endpoint == "admin-list")
							case "media-list":
								ListMediaTasks(c, false)
							default:
								GetMediaTask(c, endpoint == "admin")
							}
							require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
							var body map[string]any
							require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
							view := body
							if strings.HasSuffix(endpoint, "-list") {
								items := body["data"].(map[string]any)["items"].([]any)
								require.Len(t, items, 1, endpoint)
								view = items[0].(map[string]any)
							} else if endpoint == "owner" || endpoint == "admin" {
								view = body["data"].(map[string]any)["task"].(map[string]any)
							}
							assert.Contains(t, view["error_summary"], "上游", endpoint)
							assert.Contains(t, view["error_summary"], "分辨率", endpoint)
							assert.Contains(t, view["error_suggestion"], item.suggestion, endpoint)
							assert.NotEmpty(t, view["error_summary_key"], endpoint)
							assert.NotEmpty(t, view["error_suggestion_key"], endpoint)
							assert.Equal(t, item.retryable, view["error_retryable"], endpoint)
							assert.Contains(t, view["error_detail"], upstreamReason, endpoint)
							assert.Contains(t, view["error_message"], view["error_summary"], endpoint)
							assert.Contains(t, view["error_message"], view["error_suggestion"], endpoint)
							assert.NotContains(t, recorder.Body.String(), "compatibility-secret-canary")
							if explanation == "" {
								explanation = view["error_message"].(string)
							} else {
								assert.Equal(t, explanation, view["error_message"], endpoint)
							}
							if strings.HasSuffix(endpoint, "public") && !item.retryable {
								assert.Equal(t, explanation, view["fail_reason"])
							}
						}
						var persisted model.AsyncImageTask
						require.NoError(t, db.Where("task_id = ?", current.TaskId).Take(&persisted).Error)
						assert.Equal(t, current, persisted, "readable errors must not change historical retry or billing records")
					})
				}
			})
			t.Run("reliability and encrypted request diagnostics", func(t *testing.T) {
				t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
				t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
				request := service.AsyncImageRequest{Model: "image-model", Prompt: `{"scene":"山水","note":"Bearer credential-canary"}`, Size: "Bearer size-secret-canary", Resolution: "api_key=resolution-secret-canary", Count: 1, Parts: []service.AsyncImageInputPart{{Type: "image_url", URL: "https://example.com/ref?signature=private-url-canary"}}, ClientIP: "client-ip-canary", Billing: &service.MediaBillingSnapshot{}}
				plain, err := common.Marshal(request)
				require.NoError(t, err)
				cipher, err := service.EncryptImagePayload(plain, "task:asyncimg_diagnostics")
				require.NoError(t, err)
				diagnostics := model.AsyncImageTask{TaskId: "asyncimg_diagnostics", Status: model.ImageTaskFailed, UserId: 101, TokenId: 201, Group: "diagnostic-test", Model: "image-model", RequestCipher: cipher, RequestRetainUntil: now + 3600, CreatedAt: now}
				require.NoError(t, db.Create(&diagnostics).Error)
				second := diagnostics
				second.Id, second.TaskId, second.Status = 0, diagnostics.TaskId+"_second", model.ImageTaskSucceeded
				require.NoError(t, db.Create(&second).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Where("task_id IN ?", []string{diagnostics.TaskId, second.TaskId}).Delete(&model.AsyncImageTask{}).Error)
				})
				router := gin.New()
				router.GET("/request/:task_id", GetImageRetainedRequest)
				router.GET("/reliability", GetImageReliability)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequest("GET", "/request/"+diagnostics.TaskId, nil))
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				assert.Contains(t, recorder.Header().Get("Cache-Control"), "no-store")
				assert.Contains(t, recorder.Body.String(), "山水")
				assert.Contains(t, recorder.Body.String(), `\"scene\":\"山水\"`, "retained request prompts preserve JSON-shaped user content")
				for _, secret := range []string{"credential-canary", "size-secret-canary", "resolution-secret-canary", "private-url-canary", "client-ip-canary", "billing", "request_cipher"} {
					assert.NotContains(t, recorder.Body.String(), secret)
				}
				query := "/reliability?group=diagnostic-test&page_size=1"
				recorder = httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequest("GET", query, nil))
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				var report struct {
					Data service.ImageReliabilityReport
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &report))
				assert.Equal(t, int64(2), report.Data.Totals.Total, "statistics must not inherit the task page size")
				assert.Equal(t, int64(1), report.Data.Totals.Failed)
				assert.Equal(t, int64(1), report.Data.Totals.Succeeded)
				assert.Zero(t, report.Data.Totals.Audited)
				assert.Nil(t, report.Data.Totals.LocalFallback.Percent)
				for _, dates := range []string{"&start_date=2026-01-01&end_date=2026-12-31", "&start_date=2026-01-01", "&timezone=invalid"} {
					recorder = httptest.NewRecorder()
					router.ServeHTTP(recorder, httptest.NewRequest("GET", query+dates, nil))
					assert.Equal(t, http.StatusBadRequest, recorder.Code)
				}
				require.NoError(t, db.Model(&diagnostics).Update("request_retain_until", now-1).Error)
				recorder = httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequest("GET", "/request/"+diagnostics.TaskId, nil))
				assert.Equal(t, http.StatusNotFound, recorder.Code)
				assert.NotContains(t, recorder.Body.String(), "山水")
			})

			t.Run("task search", func(t *testing.T) {
				require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(map[string]any{"requested_size": "1792x1024", "aspect_ratio": "16:9", "prompt_summary": "A futuristic city"}).Error)
				require.NoError(t, db.Create(&model.Channel{Id: 302, Name: "Studio_%! upstream", Key: "search-channel-secret"}).Error)
				searchImages := []model.AsyncImageTask{
					{TaskId: "asyncimg_search_literal", UserId: 101, TokenId: 201, ChannelId: 302, Model: "literal_%!image", Status: model.ImageTaskQueued, CreatedAt: now},
					{TaskId: "asyncimg_search_decoy", UserId: 101, TokenId: 201, Model: "literalXYZ!image", Status: model.ImageTaskQueued, CreatedAt: now},
					{TaskId: "asyncimg_search_foreign", UserId: 102, TokenId: 202, ChannelId: 302, Model: "literal_%!image", Status: model.ImageTaskQueued, CreatedAt: now},
				}
				searchVideos := []model.AsyncMediaJob{
					{TaskId: "video_search_owned", IdentityHash: "search-owned", UserId: 101, TokenId: 201, ChannelId: 301, Model: "SearchVideo-Model", Status: "queued", StorageStatus: "pending", CreatedAt: now, ExpiresAt: now + 3600},
					{TaskId: "video_search_foreign", IdentityHash: "search-foreign", UserId: 102, TokenId: 202, ChannelId: 302, Model: "SearchVideo-Model", Status: "queued", StorageStatus: "pending", CreatedAt: now, ExpiresAt: now + 3600},
				}
				require.NoError(t, db.Create(&searchImages).Error)
				require.NoError(t, db.Create(&searchVideos).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&searchImages).Error)
					assert.NoError(t, db.Delete(&searchVideos).Error)
					assert.NoError(t, db.Delete(&model.Channel{}, 302).Error)
				})
				for _, handler := range []struct {
					name  string
					media bool
					list  func(*gin.Context, bool)
				}{{"images", false, ListImageTasks}, {"media", true, ListMediaTasks}} {
					t.Run(handler.name, func(t *testing.T) {
						for _, tc := range []struct {
							name     string
							admin    bool
							params   url.Values
							imageIDs []string
							videoIDs []string
						}{
							{name: "complete task ID", params: url.Values{"q": {task.TaskId}}, imageIDs: []string{task.TaskId}},
							{name: "partial task ID", params: url.Values{"q": {"upstream_poll"}}, imageIDs: []string{polling.TaskId}},
							{name: "partial model ignores case and surrounding whitespace", params: url.Values{"q": {"  IMAGE-2.5-SUN  "}}, imageIDs: []string{task.TaskId}},
							{name: "model filter accepts partial names", params: url.Values{"model": {"2.5-SUN"}}, imageIDs: []string{task.TaskId}},
							{name: "requested resolution", params: url.Values{"q": {"2k"}}, imageIDs: []string{task.TaskId}},
							{name: "requested size", params: url.Values{"q": {"1792"}}, imageIDs: []string{task.TaskId}},
							{name: "actual size", params: url.Values{"q": {"1186"}}, imageIDs: []string{task.TaskId}},
							{name: "aspect ratio", params: url.Values{"q": {"16:9"}}, imageIDs: []string{task.TaskId}},
							{name: "prompt remains searchable", params: url.Values{"q": {"futuristic"}}, imageIDs: []string{task.TaskId}},
							{name: "administrator partial channel name", admin: true, params: url.Values{"q": {"BURST UP"}}, imageIDs: []string{task.TaskId, polling.TaskId}, videoIDs: []string{"video_search_owned"}},
							{name: "owner cannot infer channel names", params: url.Values{"q": {"burst up"}}},
							{name: "channel matches obey status filter", admin: true, params: url.Values{"q": {"burst up"}, "status": {"failed"}}},
							{name: "channel matches obey date filter", admin: true, params: url.Values{"q": {"burst up"}, "start_date": {"2099-01-01"}, "end_date": {"2099-01-01"}}},
							{name: "literal wildcards preserve ownership", params: url.Values{"q": {"literal_%!"}}, imageIDs: []string{"asyncimg_search_literal"}},
							{name: "model filter treats wildcards literally", params: url.Values{"model": {"literal_%!"}}, imageIDs: []string{"asyncimg_search_literal"}},
							{name: "channel wildcards are literal", admin: true, params: url.Values{"q": {"Studio_%!"}}, imageIDs: []string{"asyncimg_search_literal", "asyncimg_search_foreign"}, videoIDs: []string{"video_search_foreign"}},
							{name: "other user task ID stays hidden", params: url.Values{"q": {"search_foreign"}}},
							{name: "video model search preserves ownership", params: url.Values{"q": {"VIDEO-MOD"}}, videoIDs: []string{"video_search_owned"}},
							{name: "video model filter accepts partial names", params: url.Values{"model": {"VIDEO-MOD"}}, videoIDs: []string{"video_search_owned"}},
						} {
							t.Run(tc.name, func(t *testing.T) {
								if tc.params.Get("start_date") == "" {
									tc.params.Set("start_date", time.Unix(now-50, 0).UTC().Format("2006-01-02"))
									tc.params.Set("end_date", time.Unix(now, 0).UTC().Format("2006-01-02"))
								}
								tc.params.Set("timezone", "UTC")
								recorder := httptest.NewRecorder()
								c, _ := gin.CreateTestContext(recorder)
								c.Set("id", 101)
								c.Request = httptest.NewRequest(http.MethodGet, "/?"+tc.params.Encode(), nil)
								handler.list(c, tc.admin)
								require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								var response struct {
									Data struct {
										Items []struct {
											TaskID string `json:"task_id"`
										}
										Total int
										Stats struct{ Total int }
									}
								}
								require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
								want := append([]string{}, tc.imageIDs...)
								if handler.media {
									want = append(want, tc.videoIDs...)
								}
								ids := make([]string, 0, len(response.Data.Items))
								for _, item := range response.Data.Items {
									ids = append(ids, item.TaskID)
								}
								assert.ElementsMatch(t, want, ids)
								assert.Equal(t, len(want), response.Data.Total)
								assert.Equal(t, len(want), response.Data.Stats.Total)
							})
						}
					})
				}
			})

			t.Run("displayed platform filters", func(t *testing.T) {
				images := []model.AsyncImageTask{
					{TaskId: "asyncimg_platform_legacy_openai", UserId: 101, TokenId: 201, Group: "platform-filter", Platform: "openai", Status: model.ImageTaskQueued, CreatedAt: now},
					{TaskId: "asyncimg_platform_legacy_gemini", UserId: 101, TokenId: 201, Group: "platform-filter", Platform: "gemini", Status: model.ImageTaskQueued, CreatedAt: now},
					{TaskId: "asyncimg_platform_provider_gemini", UserId: 101, TokenId: 201, Group: "platform-filter", Platform: "openai", Provider: "gemini", Status: model.ImageTaskQueued, CreatedAt: now},
					{TaskId: "asyncimg_platform_other_provider", UserId: 101, TokenId: 201, Group: "platform-filter", Platform: "openai", Provider: "doubao", Status: model.ImageTaskQueued, CreatedAt: now},
					{TaskId: "asyncimg_platform_foreign", UserId: 102, TokenId: 202, Group: "platform-filter", Platform: "gemini", Provider: "gemini", Status: model.ImageTaskQueued, CreatedAt: now},
				}
				videos := []model.AsyncMediaJob{
					{TaskId: "video_platform_openai", IdentityHash: "platform-openai", UserId: 101, TokenId: 201, Group: "platform-filter", Provider: "openai", Status: "queued", StorageStatus: "pending", CreatedAt: now, ExpiresAt: now + 3600},
					{TaskId: "video_platform_gemini", IdentityHash: "platform-gemini", UserId: 101, TokenId: 201, Group: "platform-filter", Provider: "gemini", Status: "queued", StorageStatus: "pending", CreatedAt: now, ExpiresAt: now + 3600},
				}
				require.NoError(t, db.Create(&images).Error)
				require.NoError(t, db.Model(&images[1]).Update("provider", nil).Error)
				require.NoError(t, db.Create(&videos).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&images).Error)
					assert.NoError(t, db.Delete(&videos).Error)
				})
				for _, handler := range []struct {
					name  string
					media bool
					list  func(*gin.Context, bool)
				}{{"images", false, ListImageTasks}, {"media", true, ListMediaTasks}} {
					t.Run(handler.name, func(t *testing.T) {
						for _, tc := range []struct {
							name     string
							admin    bool
							platform string
							imageIDs []string
							videoIDs []string
						}{
							{name: "OpenAI excludes a different displayed provider", platform: "openai", imageIDs: []string{images[0].TaskId}, videoIDs: []string{videos[0].TaskId}},
							{name: "Gemini includes provider and legacy NULL fallback within owner", platform: "gemini", imageIDs: []string{images[1].TaskId, images[2].TaskId}, videoIDs: []string{videos[1].TaskId}},
							{name: "administrator Gemini includes other users", admin: true, platform: "gemini", imageIDs: []string{images[1].TaskId, images[2].TaskId, images[4].TaskId}, videoIDs: []string{videos[1].TaskId}},
							{name: "unselected platform includes all owner providers", imageIDs: []string{images[0].TaskId, images[1].TaskId, images[2].TaskId, images[3].TaskId}, videoIDs: []string{videos[0].TaskId, videos[1].TaskId}},
							{name: "unmatched platform returns empty results and statistics", platform: "missing"},
						} {
							t.Run(tc.name, func(t *testing.T) {
								date := time.Unix(now, 0).UTC().Format("2006-01-02")
								params := url.Values{"group": {"platform-filter"}, "platform": {tc.platform}, "start_date": {date}, "end_date": {date}, "timezone": {"UTC"}}
								recorder := httptest.NewRecorder()
								c, _ := gin.CreateTestContext(recorder)
								c.Set("id", 101)
								c.Request = httptest.NewRequest(http.MethodGet, "/?"+params.Encode(), nil)
								handler.list(c, tc.admin)
								require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								var response struct {
									Data struct {
										Items []struct {
											TaskID string `json:"task_id"`
										}
										Total int
										Stats struct{ Total int }
									}
								}
								require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
								want := append([]string{}, tc.imageIDs...)
								if handler.media {
									want = append(want, tc.videoIDs...)
								}
								ids := make([]string, 0, len(response.Data.Items))
								for _, item := range response.Data.Items {
									ids = append(ids, item.TaskID)
								}
								assert.ElementsMatch(t, want, ids)
								assert.Equal(t, len(want), response.Data.Total)
								assert.Equal(t, len(want), response.Data.Stats.Total)
							})
						}
					})
				}
			})

			t.Run("successful actual cost follows filters across every page", func(t *testing.T) {
				images := []model.AsyncImageTask{
					{TaskId: "cost_image_alpha", UserId: 101, TokenId: 201, ChannelId: 301, Group: "cost-summary", Platform: "openai", Model: "cost-alpha", Status: model.ImageTaskSucceeded, BillingStatus: "succeeded", Quota: 125000, CreatedAt: now},
					{TaskId: "cost_image_beta", UserId: 101, TokenId: 201, Group: "cost-summary", Platform: "gemini", Model: "cost-beta", Status: model.ImageTaskSucceeded, BillingStatus: "succeeded", Quota: 375000, CreatedAt: now},
					{TaskId: "cost_image_free", UserId: 101, TokenId: 201, Group: "cost-summary", Status: model.ImageTaskSucceeded, BillingStatus: "not_billable", CreatedAt: now},
					{TaskId: "cost_image_unsettled", UserId: 101, TokenId: 201, Group: "cost-summary", Status: model.ImageTaskSucceeded, BillingStatus: "pending", Quota: 910000, CreatedAt: now},
					{TaskId: "cost_image_pending", UserId: 101, TokenId: 201, Group: "cost-summary", Status: model.ImageTaskBillingPending, BillingStatus: "pending", Quota: 300000, CreatedAt: now},
					{TaskId: "cost_image_failed", UserId: 101, TokenId: 201, Group: "cost-summary", Status: model.ImageTaskFailed, BillingStatus: "succeeded", Quota: 400000, CreatedAt: now},
					{TaskId: "cost_image_refunded", UserId: 101, TokenId: 201, Group: "cost-summary", Status: model.ImageTaskFailed, BillingStatus: "refunded", Quota: 800000, CreatedAt: now},
					{TaskId: "cost_image_foreign", UserId: 102, TokenId: 202, Group: "cost-summary", Platform: "openai", Status: model.ImageTaskSucceeded, BillingStatus: "succeeded", Quota: 500000, CreatedAt: now},
				}
				videos := []model.AsyncMediaJob{
					{TaskId: "cost_video_final", IdentityHash: "cost-video-final", UserId: 101, TokenId: 201, ChannelId: 301, Group: "cost-summary", Provider: "openai", Status: "succeeded", StorageStatus: "upstream", BillingStatus: "settled", Quota: 999999, CreatedAt: now, ExpiresAt: now + 3600},
					{TaskId: "cost_video_standalone", IdentityHash: "cost-video-standalone", UserId: 101, TokenId: 201, Group: "cost-summary", Provider: "gemini", Status: "succeeded", StorageStatus: "upstream", BillingStatus: "settled", Quota: 250000, CreatedAt: now, ExpiresAt: now + 3600},
					{TaskId: "cost_video_reserved", IdentityHash: "cost-video-reserved", UserId: 101, TokenId: 201, Group: "cost-summary", Status: "submitted", StorageStatus: "pending", BillingStatus: "reserved", Quota: 900000, CreatedAt: now, ExpiresAt: now + 3600},
					{TaskId: "cost_video_failed", IdentityHash: "cost-video-failed", UserId: 101, TokenId: 201, Group: "cost-summary", Status: "failed", StorageStatus: "pending", BillingStatus: "refunded", Quota: 800000, CreatedAt: now, ExpiresAt: now + 3600},
					{TaskId: "cost_video_billing_failed", IdentityHash: "cost-video-billing-failed", UserId: 101, TokenId: 201, Group: "cost-summary", Status: "succeeded", StorageStatus: "upstream", BillingStatus: "failed", Quota: 700000, CreatedAt: now, ExpiresAt: now + 3600},
				}
				settled := model.Task{TaskID: videos[0].TaskId, UserId: 101, Status: model.TaskStatusSuccess, Quota: 625000, FinishTime: now}
				require.NoError(t, db.Create(&images).Error)
				require.NoError(t, db.Create(&videos).Error)
				require.NoError(t, db.Create(&settled).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&images).Error)
					assert.NoError(t, db.Delete(&videos).Error)
					assert.NoError(t, db.Delete(&settled).Error)
				})
				for _, handler := range []struct {
					name string
					list func(*gin.Context, bool)
				}{{"images", ListImageTasks}, {"media", ListMediaTasks}} {
					t.Run(handler.name, func(t *testing.T) {
						for _, tc := range []struct {
							name       string
							admin      bool
							params     url.Values
							imageQuota int64
							videoQuota int64
						}{
							{name: "administrator all matches", admin: true, imageQuota: 1000000, videoQuota: 875000},
							{name: "owner only", imageQuota: 500000, videoQuota: 875000},
							{name: "last page keeps full summary", admin: true, params: url.Values{"page": {"2"}}, imageQuota: 1000000, videoQuota: 875000},
							{name: "out of range page keeps full summary", admin: true, params: url.Values{"page": {"99"}}, imageQuota: 1000000, videoQuota: 875000},
							{name: "success filter", admin: true, params: url.Values{"status": {"succeeded"}}, imageQuota: 1000000, videoQuota: 875000},
							{name: "failed excludes previously charged and refunded", admin: true, params: url.Values{"status": {"failed"}}},
							{name: "billing filter", admin: true, params: url.Values{"billing_status": {"succeeded"}}, imageQuota: 1000000},
							{name: "free successful tasks", admin: true, params: url.Values{"billing_status": {"not_billable"}}},
							{name: "platform filter", admin: true, params: url.Values{"platform": {"openai"}}, imageQuota: 625000, videoQuota: 625000},
							{name: "model filter", admin: true, params: url.Values{"model": {"cost-alpha"}}, imageQuota: 125000},
							{name: "channel search", admin: true, params: url.Values{"q": {"Sunburst"}}, imageQuota: 125000, videoQuota: 625000},
							{name: "API key filter", admin: true, params: url.Values{"api_key_id": {"202"}}, imageQuota: 500000},
							{name: "date excludes all", admin: true, params: url.Values{"start_date": {"2099-01-01"}, "end_date": {"2099-01-01"}}},
							{name: "no matches", admin: true, params: url.Values{"q": {"missing-cost-task"}}},
							{name: "empty scope on later page", admin: true, params: url.Values{"q": {"missing-cost-task"}, "page": {"99"}}},
						} {
							t.Run(tc.name, func(t *testing.T) {
								params := tc.params
								if params == nil {
									params = url.Values{}
								}
								params.Set("group", "cost-summary")
								params.Set("page_size", "1")
								params.Set("timezone", "UTC")
								if params.Get("start_date") == "" {
									date := time.Unix(now, 0).UTC().Format("2006-01-02")
									params.Set("start_date", date)
									params.Set("end_date", date)
								}
								recorder := httptest.NewRecorder()
								c, _ := gin.CreateTestContext(recorder)
								c.Set("id", 101)
								c.Request = httptest.NewRequest(http.MethodGet, "/?"+params.Encode(), nil)
								handler.list(c, tc.admin)
								require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								var response struct {
									Data struct {
										Items []gin.H
										Total int
										Pages int
										Stats struct {
											Total         int
											SucceededCost *float64 `json:"succeeded_cost"`
										}
									}
								}
								require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
								require.NotNil(t, response.Data.Stats.SucceededCost)
								assert.Equal(t, response.Data.Stats.Total, response.Data.Total)
								assert.Equal(t, response.Data.Total, response.Data.Pages, "a one-item page keeps the filtered scope's page count")
								if params.Get("page") == "99" {
									assert.Empty(t, response.Data.Items)
									wantTotal := 8
									if handler.name == "media" {
										wantTotal += 5
									}
									if params.Get("q") != "" {
										wantTotal = 0
									}
									assert.Equal(t, wantTotal, response.Data.Total)
								}
								quota := tc.imageQuota
								if handler.name == "media" {
									quota += tc.videoQuota
								}
								assert.Equal(t, float64(quota)/common.QuotaPerUnit, *response.Data.Stats.SucceededCost)
								assert.LessOrEqual(t, len(response.Data.Items), 1)
							})
						}
					})
				}
			})

			t.Run("platform options follow configured channels instead of task rows", func(t *testing.T) {
				previousCapability, previousRegistry := service.ImageChannelCapabilityFunc, jsplugin.DefaultRegistry
				jsplugin.DefaultRegistry = jsplugin.NewRegistry()
				service.ImageChannelCapabilityFunc = func(channel model.Channel, modelName string) dto.ImageCapability {
					if modelName != "image-model" {
						return dto.ImageCapability{}
					}
					providers := map[int]string{constant.ChannelTypeOpenAI: "openai", constant.ChannelTypeGemini: "gemini", constant.ChannelTypeAzure: "azure"}
					provider := providers[channel.Type]
					return dto.ImageCapability{Provider: provider, Generate: provider != ""}
				}
				t.Cleanup(func() {
					service.ImageChannelCapabilityFunc, jsplugin.DefaultRegistry = previousCapability, previousRegistry
				})
				require.NoError(t, jsplugin.DefaultRegistry.ReplaceOverrides([]*jsplugin.LoadedPlugin{
					{Meta: jsplugin.Meta{Key: "kling", Models: []string{"video-model"}, ChannelTypes: []int{constant.ChannelTypeKling}, Protocols: []jsplugin.ProtocolClaim{{Name: "openai_video"}}}},
					{Meta: jsplugin.Meta{Key: "unconfigured-video", Models: []string{"video-model"}, Protocols: []jsplugin.ProtocolClaim{{Name: "openai_video"}}}},
				}))
				pluginSetting := `{"task_plugin_key":"kling"}`
				channels := []model.Channel{
					{Id: 401, Type: constant.ChannelTypeOpenAI, Models: "image-model", Name: "private-channel", Key: "private-key"},
					{Id: 402, Type: constant.ChannelTypeOpenAI, Models: "image-model"},
					{Id: 403, Type: constant.ChannelTypeGemini, Models: " image-model , chat-model "},
					{Id: 404, Type: constant.ChannelTypeAzure, Models: "image-model", Status: common.ChannelStatusManuallyDisabled},
					{Id: 405, Type: constant.ChannelTypeTaskPlugin, Models: "video-model", Setting: &pluginSetting},
					{Id: 406, Type: constant.ChannelTypeKling, Models: "video-model"},
					{Id: 407, Type: constant.ChannelTypeTaskPlugin, Models: "video-model"},
					{Id: 408, Type: constant.ChannelTypeGemini, Models: "chat-model"},
				}
				require.NoError(t, db.Create(&channels).Error)
				t.Cleanup(func() { assert.NoError(t, db.Delete(&channels).Error) })
				for _, removeChannels := range []bool{false, true} {
					if removeChannels {
						require.NoError(t, db.Delete(&channels).Error)
					}
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodGet, "/api/user/media-tasks/platforms", nil)
					GetMediaTaskPlatforms(c)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var response struct {
						Success bool
						Data    []string
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					require.True(t, response.Success)
					if removeChannels {
						assert.Equal(t, []string{}, response.Data, "existing task rows do not retain removed platform options")
					} else {
						assert.Equal(t, []string{"azure", "gemini", "kling", "openai"}, response.Data, "deduplicate configured providers and exclude unbound plugins and chat-only models")
					}
				}
			})

			for _, admin := range []bool{true, false} {
				t.Run(map[bool]string{true: "administrator", false: "owner"}[admin], func(t *testing.T) {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					startDate, endDate := time.Unix(now-50, 0).UTC().Format("2006-01-02"), time.Unix(now, 0).UTC().Format("2006-01-02")
					c.Request = httptest.NewRequest(http.MethodGet, "/?start_date="+startDate+"&end_date="+endDate+"&timezone=UTC", nil)
					ListImageTasks(c, admin)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var list struct {
						Data struct {
							Items []gin.H
							Stats map[string]float64
						}
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &list))
					assert.Equal(t, float64(1), list.Data.Stats["succeeded"])
					assert.Equal(t, float64(1), list.Data.Stats["processing"])
					if admin {
						assert.Len(t, list.Data.Items, 3)
					} else {
						require.Len(t, list.Data.Items, 2)
						assert.Equal(t, float64(0), list.Data.Stats["queued"])
					}
					for _, item := range list.Data.Items {
						assert.NotContains(t, item, "upstream_task_id")
						if item["id"] == polling.TaskId {
							assert.Equal(t, model.ImageTaskInvoking, item["status"])
							assert.Equal(t, "generating", item["stage"])
						}
						if item["id"] != task.TaskId {
							continue
						}
						assert.Equal(t, "Studio Key", item["api_key_name"])
						assert.Equal(t, []any{"local"}, item["storage_providers"])
						if admin {
							assert.Equal(t, "Creative account", item["user_name"])
							assert.Equal(t, "Sunburst upstream", item["channel_name"])
						} else {
							for _, field := range []string{"channel_name", "user_name", "channel_id", "user_id", "attempts", "attempt_history", "reference_urls"} {
								assert.NotContains(t, item, field)
							}
						}
					}
					for _, secret := range []string{"password-secret-canary", "token-secret-canary", "channel-secret-canary", "private-storage-canary", "private-object-canary"} {
						assert.NotContains(t, recorder.Body.String(), secret)
					}
					assert.NotContains(t, recorder.Body.String(), polling.UpstreamTaskId)
					detailRecorder := httptest.NewRecorder()
					detailContext, _ := gin.CreateTestContext(detailRecorder)
					detailContext.Set("id", 101)
					detailContext.Params = gin.Params{{Key: "task_id", Value: task.TaskId}}
					detailContext.Request = httptest.NewRequest(http.MethodGet, "/", nil)
					GetImageTask(detailContext, admin)
					require.Equal(t, http.StatusOK, detailRecorder.Code, detailRecorder.Body.String())
					var detail struct {
						Data struct {
							Task    gin.H
							Results []gin.H
						}
					}
					require.NoError(t, common.Unmarshal(detailRecorder.Body.Bytes(), &detail))
					assert.Equal(t, "Studio Key", detail.Data.Task["api_key_name"])
					assert.Len(t, detail.Data.Results, 1)
					if admin {
						assert.Equal(t, task.UpstreamTaskId, detail.Data.Task["upstream_task_id"])
						history, historyErr := common.Marshal(detail.Data.Task["attempt_history"])
						assert.Contains(t, detailRecorder.Body.String(), "routing-event-canary")
						require.NoError(t, historyErr)
						assert.Contains(t, string(history), "Sunburst upstream")
						assert.Contains(t, string(history), `"http_status":400`)
						assert.Contains(t, string(history), `"error_message":"sanitized provider detail"`)
						assert.Contains(t, string(history), `"provider_code":"invalid_request"`)
						assert.Contains(t, string(history), `"provider_status":"INVALID_ARGUMENT"`)
						assert.Contains(t, string(history), `"upstream_request_id":"provider-request-1"`)
						assert.Contains(t, string(history), `"local_reference_attempts":[`)
						assert.Contains(t, string(history), `"outcome":"failed"`)
						assert.Contains(t, string(history), `"outcome":"succeeded"`)
						assert.NotContains(t, detailRecorder.Body.String(), "local-download-secret")
						assert.NotContains(t, string(history), "fingerprint-canary")
						assert.NotContains(t, detailRecorder.Body.String(), "history-private-prompt", "both readable and legacy serialized history must redact echoed input")
					} else {
						assert.NotContains(t, detail.Data.Task, "upstream_task_id")
						assert.NotContains(t, detailRecorder.Body.String(), task.UpstreamTaskId)
						assert.NotContains(t, detailRecorder.Body.String(), "Sunburst upstream")
						assert.NotContains(t, detailRecorder.Body.String(), "routing-event-canary")
						assert.NotContains(t, detailRecorder.Body.String(), "fingerprint-canary")
						assert.NotContains(t, detailRecorder.Body.String(), "provider-request-1")
					}
					for _, secret := range []string{"password-secret-canary", "token-secret-canary", "channel-secret-canary", "private-storage-canary", "private-object-canary"} {
						assert.NotContains(t, detailRecorder.Body.String(), secret)
					}
				})
			}
			for status, expected := range map[string]int{model.ImageTaskQueued: 0, model.ImageTaskInvoking: 1} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", 101)
				startDate, endDate := time.Unix(now-50, 0).UTC().Format("2006-01-02"), time.Unix(now, 0).UTC().Format("2006-01-02")
				c.Request = httptest.NewRequest(http.MethodGet, "/?status="+status+"&start_date="+startDate+"&end_date="+endDate+"&timezone=UTC", nil)
				ListImageTasks(c, false)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				var response struct {
					Data struct {
						Items []gin.H
					}
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				assert.Len(t, response.Data.Items, expected)
			}
			deniedRecorder := httptest.NewRecorder()
			denied, _ := gin.CreateTestContext(deniedRecorder)
			denied.Set("id", 102)
			denied.Params = gin.Params{{Key: "task_id", Value: task.TaskId}}
			denied.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			GetImageTask(denied, false)
			assert.Equal(t, http.StatusNotFound, deniedRecorder.Code)
			assert.False(t, strings.Contains(deniedRecorder.Body.String(), "Studio Key"))
			assert.NotContains(t, deniedRecorder.Body.String(), task.UpstreamTaskId)

			recoverable := model.AsyncImageTask{TaskId: "asyncimg_recoverable", UserId: 101, TokenId: 201, Status: model.ImageTaskStorageFailed, ImageCount: 1, CreatedAt: now}
			require.NoError(t, db.Create(&recoverable).Error)
			require.NoError(t, db.Create(&model.AsyncImageBill{TaskId: recoverable.TaskId, BillingRequestId: "recoverable-bill", UserId: 101, TokenId: 201, CreatedAt: now}).Error)
			deniedRecorder = httptest.NewRecorder()
			denied, _ = gin.CreateTestContext(deniedRecorder)
			denied.Set("id", 102)
			denied.Params = gin.Params{{Key: "task_id", Value: recoverable.TaskId}}
			denied.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			ManageMediaTask(denied, false, "resume")
			assert.Equal(t, http.StatusNotFound, deniedRecorder.Code)
			ownerRecorder := httptest.NewRecorder()
			owner, _ := gin.CreateTestContext(ownerRecorder)
			owner.Set("id", 101)
			owner.Params = gin.Params{{Key: "task_id", Value: recoverable.TaskId}}
			owner.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			ManageMediaTask(owner, false, "resume")
			require.Equal(t, http.StatusOK, ownerRecorder.Code, ownerRecorder.Body.String())
			require.NoError(t, db.Where("task_id = ?", recoverable.TaskId).Take(&recoverable).Error)
			assert.Equal(t, model.ImageTaskUpstreamSucceeded, recoverable.Status)
			t.Run("uncertain billing requires administrator quota reconciliation", func(t *testing.T) {
				for _, tc := range []struct {
					name, body string
					admin      bool
					direct     bool
					want       int
				}{
					{name: "administrator_missing_confirmation", admin: true, direct: true, body: `{}`, want: http.StatusBadRequest},
					{name: "administrator_false_confirmation", admin: true, direct: true, body: `{"confirm_quota_reconciled":false}`, want: http.StatusBadRequest},
					{name: "administrator_invalid_confirmation", admin: true, direct: true, body: `{"confirm_quota_reconciled":`, want: http.StatusBadRequest},
					{name: "owner_cannot_resume", body: `{}`, want: http.StatusConflict},
					{name: "owner_cannot_bypass_with_flag", body: `{"confirm_quota_reconciled":true}`, want: http.StatusConflict},
					{name: "administrator_confirmed", admin: true, direct: true, body: `{"confirm_quota_reconciled":true}`, want: http.StatusOK},
					{name: "unified_administrator_confirmed", admin: true, body: `{"confirm_quota_reconciled":true}`, want: http.StatusOK},
				} {
					t.Run(tc.name, func(t *testing.T) {
						uncertain := model.AsyncImageTask{TaskId: "asyncimg_billing_uncertain_" + tc.name, UserId: 101, TokenId: 201, Version: 1, Status: model.ImageTaskBillingFailed, BillingStatus: "failed", ErrorCode: "billing_quota_uncertain", ErrorMessage: "Quota mutation result needs reconciliation", PublicErrorCode: 609, UpstreamSucceededAt: now - 5, ImageCount: 1, ResultCount: 1, BillingRetryCount: 2, CreatedAt: now, ExpiresAt: now + 3600}
						require.NoError(t, db.Create(&uncertain).Error)
						bill := model.AsyncImageBill{TaskId: uncertain.TaskId, BillingRequestId: "uncertain-bill-" + tc.name, UserId: 101, TokenId: 201, Status: "reserved", CreatedAt: now}
						require.NoError(t, db.Create(&bill).Error)
						t.Cleanup(func() {
							assert.NoError(t, db.Where("aggregate_id = ?", uncertain.TaskId).Delete(&model.ImageOutbox{}).Error)
							assert.NoError(t, db.Where("task_id = ?", uncertain.TaskId).Delete(&model.AsyncImageEvent{}).Error)
							assert.NoError(t, db.Delete(&bill).Error)
							assert.NoError(t, db.Delete(&uncertain).Error)
						})
						assert.Equal(t, false, imageTaskDTO(uncertain, false)["can_resume"])
						assert.Equal(t, true, imageTaskDTO(uncertain, true)["can_resume"])
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Params = gin.Params{{Key: "task_id", Value: uncertain.TaskId}}
						c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+uncertain.TaskId+"/resume", strings.NewReader(tc.body))
						if tc.direct {
							ManageImageTask(c, "resume")
						} else {
							ManageMediaTask(c, tc.admin, "resume")
						}
						require.Equal(t, tc.want, recorder.Code, recorder.Body.String())
						var stored model.AsyncImageTask
						require.NoError(t, db.Where("id = ?", uncertain.Id).Take(&stored).Error)
						var storedBill model.AsyncImageBill
						require.NoError(t, db.Where("id = ?", bill.Id).Take(&storedBill).Error)
						assert.Equal(t, bill, storedBill, "manual recovery must never mutate the wallet or replay billing in the HTTP handler")
						if tc.want != http.StatusOK {
							assert.Equal(t, uncertain, stored, "unconfirmed recovery must leave all accounting and task fields unchanged")
							return
						}
						assert.Equal(t, model.ImageTaskBillingPending, stored.Status)
						assert.Empty(t, stored.ErrorCode)
						assert.Zero(t, stored.PublicErrorCode)
						assert.Positive(t, stored.NextAttemptAt)
						assert.Equal(t, uncertain.UpstreamSucceededAt, stored.UpstreamSucceededAt)
						assert.Equal(t, uncertain.ImageCount, stored.ImageCount)
						assert.Equal(t, uncertain.ResultCount, stored.ResultCount)
					})
				}
			})

			t.Run("successful file expiry cleanup preserves outcomes and accounting", func(t *testing.T) {
				cfg := service.DefaultMediaRuntimeConfig()
				cfg.LocalPath = t.TempDir()
				require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))
				cleaned := make([]model.AsyncMediaJob, 100)
				for i := range cleaned {
					id := fmt.Sprintf("file-expiry-cleaned-%d", i)
					cleaned[i] = model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: 101, TokenId: 201, Status: "succeeded", StorageStatus: "expired", BillingStatus: "settled", CreatedAt: now, ExpiresAt: now - 1}
					if i%2 == 0 {
						cleaned[i].Status, cleaned[i].BillingStatus = "failed", "refunded"
					}
				}
				require.NoError(t, db.Create(&cleaned).Error)
				require.NoError(t, db.Model(&cleaned).Updates(map[string]any{"request_cipher": nil, "channel_cipher": nil}).Error)
				completed := model.AsyncMediaJob{TaskId: "file-expiry-success", IdentityHash: "file-expiry-success", UserId: 101, TokenId: 201, Status: "succeeded", StorageStatus: "succeeded", BillingStatus: "settled", Quota: 240, CreatedAt: now, ExpiresAt: now - 1, RequestCipher: []byte("expired-request"), ChannelCipher: []byte("expired-channel"), OutputRootPath: cfg.LocalPath, OutputObjectKey: "expired.bin"}
				failed := model.AsyncMediaJob{TaskId: "file-expiry-failure", IdentityHash: "file-expiry-failure", UserId: 101, TokenId: 201, Status: "failed", StorageStatus: "pending", BillingStatus: "unknown", Quota: 120, CreatedAt: now, ExpiresAt: now - 1, RequestCipher: []byte("expired-request"), ChannelCipher: []byte("expired-channel")}
				rootOnly := model.AsyncMediaJob{TaskId: "file-expiry-root-only", IdentityHash: "file-expiry-root-only", UserId: 101, TokenId: 201, Status: "failed", StorageStatus: "expired", BillingStatus: "refunded", CreatedAt: now, ExpiresAt: now - 1, OutputRootPath: cfg.LocalPath}
				require.NoError(t, os.WriteFile(filepath.Join(cfg.LocalPath, completed.OutputObjectKey), []byte("expired output"), 0600))
				require.NoError(t, db.Create(&completed).Error)
				require.NoError(t, db.Create(&failed).Error)
				require.NoError(t, db.Create(&rootOnly).Error)
				require.NoError(t, db.Model(&rootOnly).Updates(map[string]any{"request_cipher": nil, "channel_cipher": nil}).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&cleaned).Error)
					assert.NoError(t, db.Delete(&completed).Error)
					assert.NoError(t, db.Delete(&failed).Error)
					assert.NoError(t, db.Delete(&rootOnly).Error)
				})
				var userBefore model.User
				var tokenBefore model.Token
				var logsBefore int64
				require.NoError(t, db.Take(&userBefore, 101).Error)
				require.NoError(t, db.Take(&tokenBefore, 201).Error)
				require.NoError(t, logDB.Model(&model.Log{}).Count(&logsBefore).Error)
				for range 2 {
					require.NoError(t, service.CleanupMediaObjects(t.Context()))
				}
				for _, before := range []model.AsyncMediaJob{completed, failed, rootOnly} {
					var after model.AsyncMediaJob
					require.NoError(t, db.Take(&after, before.ID).Error)
					assert.Equal(t, before.Status, after.Status)
					assert.Equal(t, before.BillingStatus, after.BillingStatus)
					assert.Equal(t, before.Quota, after.Quota)
					assert.Equal(t, "expired", after.StorageStatus)
					assert.Empty(t, after.RequestCipher)
					assert.Empty(t, after.ChannelCipher)
					assert.Empty(t, after.OutputRootPath)
					assert.Empty(t, after.OutputObjectKey)
				}
				_, fileErr := os.Stat(filepath.Join(cfg.LocalPath, completed.OutputObjectKey))
				assert.ErrorIs(t, fileErr, os.ErrNotExist)
				t.Run("failed deletes do not hide later expired jobs or artifacts", func(t *testing.T) {
					blockedPath := filepath.Join(cfg.LocalPath, "blocked-output")
					require.NoError(t, os.Mkdir(blockedPath, 0700))
					blocker := filepath.Join(blockedPath, "still-present.bin")
					require.NoError(t, os.WriteFile(blocker, []byte("deletion must fail for a nonempty directory"), 0600))
					blockedJobs := make([]model.AsyncMediaJob, 100)
					blockedObjects := make([]model.MediaArtifactObject, 100)
					for i := range blockedJobs {
						id := fmt.Sprintf("file-expiry-blocked-%d", i)
						blockedJobs[i] = model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: 101, TokenId: 201, Status: "succeeded", StorageStatus: "succeeded", BillingStatus: "settled", Quota: 240, CreatedAt: now, ExpiresAt: now - 1, OutputRootPath: cfg.LocalPath, OutputObjectKey: "blocked-output"}
						blockedObjects[i] = model.MediaArtifactObject{ObjectId: id, IdentityHash: id, TaskId: id, UserId: 101, TokenId: 201, RootPath: cfg.LocalPath, ObjectKey: "blocked-output", Status: "active", ExpiresAt: now - 1}
					}
					require.NoError(t, db.Create(&blockedJobs).Error)
					require.NoError(t, db.Create(&blockedObjects).Error)
					laterJob := model.AsyncMediaJob{TaskId: "file-expiry-after-errors", IdentityHash: "file-expiry-after-errors", UserId: 101, TokenId: 201, Status: "succeeded", StorageStatus: "succeeded", BillingStatus: "settled", Quota: 240, CreatedAt: now, ExpiresAt: now - 1, OutputRootPath: cfg.LocalPath, OutputObjectKey: "later-output.bin"}
					laterObject := model.MediaArtifactObject{ObjectId: "file-expiry-after-errors", IdentityHash: "file-expiry-after-errors", TaskId: laterJob.TaskId, UserId: 101, TokenId: 201, RootPath: cfg.LocalPath, ObjectKey: "later-artifact.bin", Status: "active", ExpiresAt: now - 1}
					require.NoError(t, db.Create(&laterJob).Error)
					require.NoError(t, db.Create(&laterObject).Error)
					require.NoError(t, os.WriteFile(filepath.Join(cfg.LocalPath, laterJob.OutputObjectKey), []byte("later output"), 0600))
					require.NoError(t, os.WriteFile(filepath.Join(cfg.LocalPath, laterObject.ObjectKey), []byte("later artifact"), 0600))
					t.Cleanup(func() {
						assert.NoError(t, db.Delete(&blockedJobs).Error)
						assert.NoError(t, db.Delete(&blockedObjects).Error)
						assert.NoError(t, db.Delete(&laterJob).Error)
						assert.NoError(t, db.Delete(&laterObject).Error)
					})
					for range 2 {
						require.Error(t, service.CleanupMediaObjects(t.Context()), "failed deletions remain visible without stopping later cleanup")
					}
					var after model.AsyncMediaJob
					require.NoError(t, db.Take(&after, laterJob.ID).Error)
					assert.Equal(t, "succeeded", after.Status)
					assert.Equal(t, "settled", after.BillingStatus)
					assert.Equal(t, laterJob.Quota, after.Quota)
					assert.Equal(t, "expired", after.StorageStatus)
					assert.Empty(t, after.OutputObjectKey)
					for _, name := range []string{laterJob.OutputObjectKey, laterObject.ObjectKey} {
						_, err := os.Stat(filepath.Join(cfg.LocalPath, name))
						assert.ErrorIs(t, err, os.ErrNotExist, "later files must be cleaned beyond a full page of failed deletions")
					}
					var retained model.AsyncMediaJob
					require.NoError(t, db.Take(&retained, blockedJobs[0].ID).Error)
					assert.Equal(t, blockedJobs[0].OutputRootPath, retained.OutputRootPath)
					assert.Equal(t, blockedJobs[0].OutputObjectKey, retained.OutputObjectKey)
					var remaining int64
					require.NoError(t, db.Model(&model.MediaArtifactObject{}).Where("id = ?", laterObject.ID).Count(&remaining).Error)
					assert.Zero(t, remaining)
					require.NoError(t, db.Model(&model.MediaArtifactObject{}).Where("object_key = ?", "blocked-output").Count(&remaining).Error)
					assert.EqualValues(t, len(blockedObjects), remaining, "failed file deletion must retain its retry records")
					require.NoError(t, os.Remove(blocker))
					for range 2 {
						require.NoError(t, service.CleanupMediaObjects(t.Context()))
					}
					require.NoError(t, db.Take(&retained, blockedJobs[0].ID).Error)
					assert.Equal(t, "succeeded", retained.Status)
					assert.Equal(t, "settled", retained.BillingStatus)
					assert.Equal(t, "expired", retained.StorageStatus)
					assert.Empty(t, retained.OutputObjectKey)
					require.NoError(t, db.Model(&model.MediaArtifactObject{}).Where("object_key = ?", "blocked-output").Count(&remaining).Error)
					assert.Zero(t, remaining, "repairing the deletion error must allow the retained rows to be retried")
				})
				var userAfter model.User
				var tokenAfter model.Token
				var logsAfter int64
				require.NoError(t, db.Take(&userAfter, 101).Error)
				require.NoError(t, db.Take(&tokenAfter, 201).Error)
				require.NoError(t, logDB.Model(&model.Log{}).Count(&logsAfter).Error)
				assert.Equal(t, userBefore, userAfter)
				assert.Equal(t, tokenBefore, tokenAfter)
				assert.Equal(t, logsBefore, logsAfter, "file expiry must not repeat a financial adjustment")
			})
			t.Run("cleaned image results keep retained successful task metadata without links", func(t *testing.T) {
				retained := model.AsyncImageTask{TaskId: "asyncimg_policy_cleaned", UserId: 101, TokenId: 201, Status: model.ImageTaskSucceeded, BillingStatus: "succeeded", Progress: 100, Quota: 240, ImageCount: 2, ResultCount: 2, CreatedAt: now - 3*3600, ExpiresAt: now + 180*86400}
				require.NoError(t, db.Create(&retained).Error)
				objects := []model.ImageStorageObject{
					{ObjectId: "policy-cleaned-live-sibling", IdentityHash: "policy-cleaned-live-sibling", ProfileId: "presentation-profile", ContentType: "image/png", Status: "active", ExpiresAt: retained.ExpiresAt},
					{ObjectId: "policy-cleaned-deleted", IdentityHash: "policy-cleaned-deleted", ProfileId: "presentation-profile", ContentType: "image/png", Status: "deleted", ExpiresAt: retained.ExpiresAt},
				}
				require.NoError(t, db.Create(&objects).Error)
				results := []model.AsyncImageResult{{TaskId: retained.TaskId, ImageIndex: 0, ObjectId: objects[0].ObjectId}, {TaskId: retained.TaskId, ImageIndex: 1, ObjectId: objects[1].ObjectId}}
				require.NoError(t, db.Create(&results).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&results).Error)
					assert.NoError(t, db.Delete(&objects).Error)
					assert.NoError(t, db.Delete(&retained).Error)
				})
				for _, surface := range []string{"public", "owner", "administrator"} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Set("token_id", 201)
					c.Params = gin.Params{{Key: "task_id", Value: retained.TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+retained.TaskId, nil)
					if surface == "public" {
						QueryAsyncImage(c)
					} else {
						GetImageTask(c, surface == "administrator")
					}
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var view gin.H
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &view))
					if surface == "public" {
						assert.Empty(t, view["data"])
						assert.Equal(t, "expired", view["storage_status"])
					} else {
						assert.Empty(t, view["data"].(map[string]any)["results"])
						view = view["data"].(map[string]any)["task"].(map[string]any)
						assert.EqualValues(t, retained.ExpiresAt, view["expires_at"])
						assert.EqualValues(t, retained.Quota, view["quota"])
						assert.Equal(t, "succeeded", view["billing_status"])
					}
					assert.Equal(t, "succeeded", view["status"], surface)
					assert.Equal(t, true, view["result_expired"], surface)
				}
				items, err := imageTasksToDTO(t.Context(), []model.AsyncImageTask{retained}, false, false)
				require.NoError(t, err)
				assert.Equal(t, true, items[0]["result_expired"])
				for _, admin := range []bool{false, true} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Params = gin.Params{{Key: "task_id", Value: retained.TaskId}, {Key: "image_index", Value: "1"}}
					c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
					ViewImageTaskResult(c, admin)
					assert.Equal(t, http.StatusNotFound, recorder.Code, recorder.Body.String())
				}
				for _, state := range []string{"deleting", "missing"} {
					if state == "deleting" {
						require.NoError(t, db.Model(&objects[1]).Update("status", state).Error)
					} else {
						require.NoError(t, db.Delete(&objects[1]).Error)
					}
					items, err := imageTasksToDTO(t.Context(), []model.AsyncImageTask{retained}, false, false)
					require.NoError(t, err)
					assert.Equal(t, false, items[0]["result_expired"], state)
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Set("token_id", 201)
					c.Params = gin.Params{{Key: "task_id", Value: retained.TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/v1/images/tasks_async/"+retained.TaskId, nil)
					QueryAsyncImage(c)
					assert.Equal(t, http.StatusServiceUnavailable, recorder.Code, state)
					for _, admin := range []bool{false, true} {
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Params = gin.Params{{Key: "task_id", Value: retained.TaskId}, {Key: "image_index", Value: "1"}}
						c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
						ViewImageTaskResult(c, admin)
						assert.Equal(t, http.StatusServiceUnavailable, recorder.Code, state)
					}
				}
				var unchanged model.AsyncImageTask
				require.NoError(t, db.Take(&unchanged, retained.Id).Error)
				assert.Equal(t, retained, unchanged, "file cleanup must not change task retention or accounting")
			})
			t.Run("successful image metadata survives file expiry without links", func(t *testing.T) {
				expired := model.AsyncImageTask{TaskId: "asyncimg_file_expiry", UserId: 101, TokenId: 201, Status: model.ImageTaskSucceeded, BillingStatus: "succeeded", Progress: 100, ResultCount: 1, ExpiresAt: now - 1, PromptSummary: "expired-private-prompt", RequestCipher: []byte("expired-private-request")}
				require.NoError(t, db.Create(&expired).Error)
				t.Cleanup(func() { assert.NoError(t, db.Delete(&expired).Error) })
				require.NoError(t, model.EraseExpiredAsyncImageTaskContent(t.Context()))
				for _, surface := range []string{"public", "owner", "administrator"} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Set("token_id", 201)
					c.Params = gin.Params{{Key: "task_id", Value: expired.TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+expired.TaskId, nil)
					if surface == "public" {
						QueryAsyncImage(c)
					} else {
						GetImageTask(c, surface == "administrator")
					}
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var view gin.H
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &view))
					if surface == "public" {
						assert.Empty(t, view["data"])
					} else {
						assert.Empty(t, view["data"].(map[string]any)["results"])
						view = view["data"].(map[string]any)["task"].(map[string]any)
					}
					assert.Equal(t, "succeeded", view["status"])
					assert.Equal(t, "completed", view["stage"])
					assert.Equal(t, true, view["result_expired"])
					assert.NotContains(t, recorder.Body.String(), "expired-private")
				}
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", 101)
				c.Params = gin.Params{{Key: "task_id", Value: expired.TaskId}, {Key: "image_index", Value: "0"}}
				c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
				ViewImageTaskResult(c, false)
				assert.Equal(t, http.StatusNotFound, recorder.Code)
			})
			t.Run("Drama upstream queue and progress remain separate from local processing", func(t *testing.T) {
				job := model.AsyncMediaJob{TaskId: "task_drama_progress", IdentityHash: "drama-progress", UserId: 101, TokenId: 201, ChannelId: 301, Provider: "drama", Model: "seedance2.0-A", Status: "submitted", StorageStatus: "pending", BillingStatus: "reserved", DispatchedAt: now - 5, CreatedAt: now, ExpiresAt: now + 3600}
				upstream := model.Task{TaskID: job.TaskId, UserId: job.UserId, ChannelId: job.ChannelId, Platform: "drama", Action: "text_to_video", Status: model.TaskStatusQueued, Progress: "0%", Data: []byte(`{"status":"queued","progress":0,"id":"private-drama-id"}`)}
				require.NoError(t, db.Create(&job).Error)
				require.NoError(t, db.Create(&upstream).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&upstream).Error)
					assert.NoError(t, db.Delete(&job).Error)
				})
				for _, tc := range []struct {
					name, jobStatus, storage, provider, data, taskProgress, status, stage string
					taskStatus                                                            model.TaskStatus
					progress                                                              int
					taskQuota                                                             int
					jobBilling, billing                                                   string
					upstreamProgress                                                      any
					expired                                                               bool
					resultExpired                                                         bool
					noTask, terminable                                                    bool
					administratorProtected                                                bool
					output                                                                string
				}{
					{name: "local queue before submission", jobStatus: "queued", noTask: true, terminable: true, status: "queued", stage: "queued", progress: 0},
					{name: "submission before task receipt", jobStatus: "submitting", noTask: true, status: "invoking", stage: "generating", progress: 10},
					{name: "unknown submission is a public terminal failure", jobStatus: "execution_unknown", noTask: true, status: "execution_unknown", stage: "failed", progress: 0},
					{name: "not started", taskStatus: model.TaskStatusNotStart, taskProgress: "0%", data: `{"status":"queued","progress":0}`, status: "queued", stage: "queued", progress: 10, upstreamProgress: float64(0)},
					{name: "submitted", taskStatus: model.TaskStatusSubmitted, taskProgress: "10%", data: `{"status":"queued","progress":0}`, status: "queued", stage: "queued", progress: 10, upstreamProgress: float64(0)},
					{name: "queued", taskStatus: model.TaskStatusQueued, taskProgress: "20%", data: `{"status":"queued","progress":0}`, status: "queued", stage: "queued", progress: 14, upstreamProgress: float64(0)},
					{name: "generating", taskStatus: model.TaskStatusInProgress, taskProgress: "50%", data: `{"status":"in_progress","progress":37.5}`, status: "invoking", stage: "generating", progress: 35, upstreamProgress: float64(37.5)},
					{name: "missing upstream progress", taskStatus: model.TaskStatusInProgress, taskProgress: "30%", data: `{"status":"in_progress"}`, status: "invoking", stage: "generating", progress: 21},
					{name: "invalid upstream progress", taskStatus: model.TaskStatusInProgress, taskProgress: "30%", data: `{"status":"in_progress","progress":101}`, status: "invoking", stage: "generating", progress: 21},
					{name: "awaiting upstream billing", taskStatus: model.TaskStatusInProgress, taskProgress: "99%", data: `{"status":"completed","progress":100}`, status: "invoking", stage: "generating", progress: 69, upstreamProgress: float64(100)},
					{name: "upstream completed", taskStatus: model.TaskStatusSuccess, taskProgress: "100%", data: `{"status":"completed","progress":100}`, status: "upstream_succeeded", stage: "saving", progress: 70, upstreamProgress: float64(100), administratorProtected: true},
					{name: "known completion supersedes unknown submission", jobStatus: "execution_unknown", taskStatus: model.TaskStatusSuccess, taskProgress: "100%", data: `{"status":"completed","progress":100}`, status: "upstream_succeeded", stage: "saving", progress: 70, upstreamProgress: float64(100), administratorProtected: true},
					{name: "completed awaiting storage", jobStatus: "succeeded", taskStatus: model.TaskStatusSuccess, taskProgress: "100%", data: `{"status":"completed","progress":100}`, status: "upstream_succeeded", stage: "saving", progress: 70, upstreamProgress: float64(100), administratorProtected: true},
					{name: "saving takes precedence", taskStatus: model.TaskStatusQueued, storage: "saving", taskProgress: "20%", data: `{"status":"queued","progress":0}`, status: "uploading", stage: "saving", progress: 80, upstreamProgress: float64(0)},
					{name: "storage failure takes precedence", taskStatus: model.TaskStatusQueued, storage: "failed", taskProgress: "20%", data: `{"status":"queued","progress":0}`, status: "storage_failed", stage: "saving", progress: 80, upstreamProgress: float64(0)},
					{name: "completed job takes precedence", taskStatus: model.TaskStatusQueued, jobStatus: "succeeded", storage: "upstream", taskProgress: "20%", data: `{"status":"queued","progress":0}`, status: "succeeded", stage: "completed", progress: 100, upstreamProgress: float64(0), administratorProtected: true},
					{name: "missing saved output", taskStatus: model.TaskStatusSuccess, jobStatus: "succeeded", storage: "succeeded", taskProgress: "100%", data: `{"status":"completed","progress":100}`, status: "succeeded", stage: "completed", progress: 100, resultExpired: true, upstreamProgress: float64(100), administratorProtected: true},
					{name: "expired saved output", taskStatus: model.TaskStatusSuccess, jobStatus: "succeeded", storage: "succeeded", output: "expired", taskProgress: "100%", data: `{"status":"completed","progress":100}`, status: "succeeded", stage: "completed", progress: 100, resultExpired: true, upstreamProgress: float64(100), administratorProtected: true},
					{name: "foreign saved output", taskStatus: model.TaskStatusSuccess, jobStatus: "succeeded", storage: "succeeded", output: "foreign", taskProgress: "100%", data: `{"status":"completed","progress":100}`, status: "succeeded", stage: "completed", progress: 100, resultExpired: true, upstreamProgress: float64(100), administratorProtected: true},
					{name: "retained success remains successful after expiry", taskStatus: model.TaskStatusSuccess, jobStatus: "succeeded", storage: "expired", jobBilling: "settled", billing: "settled", taskProgress: "100%", status: "succeeded", stage: "completed", progress: 100, expired: true, resultExpired: true, administratorProtected: true},
					{name: "historical Drama success is recovered from native receipt", taskStatus: model.TaskStatusSuccess, jobStatus: "expired", storage: "expired", jobBilling: "settled", billing: "settled", status: "succeeded", stage: "completed", progress: 100, expired: true, resultExpired: true, administratorProtected: true},
					{name: "historical Sora success is recovered from native receipt", taskStatus: model.TaskStatusSuccess, jobStatus: "expired", provider: "sora", storage: "expired", jobBilling: "settled", billing: "settled", status: "succeeded", stage: "completed", progress: 100, expired: true, resultExpired: true, administratorProtected: true},
					{name: "historical success derives settled cost from its native receipt", taskStatus: model.TaskStatusSuccess, taskQuota: 240, jobStatus: "expired", provider: "sora", storage: "expired", jobBilling: "reserved", billing: "settled", status: "succeeded", stage: "completed", progress: 100, expired: true, resultExpired: true, administratorProtected: true},
					{name: "historical success with stale unknown billing keeps its settled cost", taskStatus: model.TaskStatusSuccess, taskQuota: 240, jobStatus: "expired", storage: "expired", jobBilling: "unknown", billing: "settled", status: "succeeded", stage: "completed", progress: 100, expired: true, resultExpired: true, administratorProtected: true},
					{name: "historical success cannot clear explicit billing failure", taskStatus: model.TaskStatusSuccess, taskQuota: 240, jobStatus: "expired", storage: "expired", jobBilling: "failed", billing: "failed", status: "succeeded", stage: "completed", progress: 100, expired: true, resultExpired: true, administratorProtected: true},
					{name: "expired other provider cannot remain in the saving phase", taskStatus: model.TaskStatusSuccess, jobStatus: "submitted", provider: "sora", storage: "pending", billing: "settled", status: "expired", stage: "failed", progress: 100, expired: true, administratorProtected: true},
					{name: "completed job without native receipt remains successful", jobStatus: "succeeded", noTask: true, storage: "expired", jobBilling: "settled", billing: "settled", status: "succeeded", stage: "completed", progress: 100, expired: true, resultExpired: true, administratorProtected: true},
					{name: "native failure cannot become a success after file expiry", taskStatus: model.TaskStatusFailure, jobStatus: "succeeded", storage: "expired", jobBilling: "refunded", billing: "refunded", status: "failed", stage: "failed", progress: 100, expired: true, administratorProtected: true},
					{name: "other provider expired native failure agrees with filters", taskStatus: model.TaskStatusFailure, jobStatus: "expired", provider: "sora", storage: "expired", jobBilling: "refunded", billing: "refunded", status: "failed", stage: "failed", progress: 100, expired: true, administratorProtected: true},
					{name: "failure takes precedence", taskStatus: model.TaskStatusFailure, taskProgress: "100%", data: `{"status":"failed","progress":100}`, status: "failed", stage: "failed", progress: 10, upstreamProgress: float64(100), administratorProtected: true},
					{name: "expired Drama native failure remains failed", taskStatus: model.TaskStatusFailure, taskProgress: "100%", data: `{"status":"failed","progress":100}`, billing: "refunded", status: "failed", stage: "failed", progress: 100, expired: true, upstreamProgress: float64(100), administratorProtected: true},
					{name: "historical Drama expired native failure remains failed", taskStatus: model.TaskStatusFailure, jobStatus: "expired", storage: "expired", jobBilling: "refunded", billing: "refunded", status: "failed", stage: "failed", progress: 100, expired: true, administratorProtected: true},
					{name: "expired failed job without native task remains failed", noTask: true, jobStatus: "failed", storage: "expired", jobBilling: "refunded", billing: "refunded", status: "failed", stage: "failed", expired: true, administratorProtected: true},
					{name: "failed task refund remains unconfirmed", taskStatus: model.TaskStatusFailure, taskProgress: "100%", taskQuota: 120, billing: "failed", data: `{"status":"failed","progress":100}`, status: "failed", stage: "failed", progress: 10, upstreamProgress: float64(100)},
					{name: "zero task quota cannot clear known billing failure", taskStatus: model.TaskStatusFailure, taskProgress: "100%", jobBilling: "failed", billing: "failed", data: `{"status":"failed","progress":100}`, status: "failed", stage: "failed", progress: 10, upstreamProgress: float64(100)},
					{name: "expiry takes precedence", taskStatus: model.TaskStatusQueued, taskProgress: "20%", data: `{"status":"queued","progress":0}`, status: "expired", stage: "failed", progress: 100, expired: true, upstreamProgress: float64(0)},
					{name: "other providers retain their status", taskStatus: model.TaskStatusQueued, provider: "sora", taskProgress: "20%", data: `{"status":"queued","progress":0}`, status: "invoking", stage: "generating", progress: 14},
					{name: "Wolong zero upstream progress", taskStatus: model.TaskStatusInProgress, provider: "wolong", taskProgress: "0%", data: `{"ok":true,"task":{"status":"running","progress":0}}`, status: "invoking", stage: "generating", progress: 10, upstreamProgress: float64(0)},
					{name: "Wolong fractional upstream progress", taskStatus: model.TaskStatusInProgress, provider: "wolong", taskProgress: "37%", data: `{"ok":true,"task":{"status":"running","progress":37.5}}`, status: "invoking", stage: "generating", progress: 25, upstreamProgress: 37.5},
					{name: "Wolong unknown progress is omitted", taskStatus: model.TaskStatusInProgress, provider: "wolong", taskProgress: "37%", data: `{"ok":true,"task":{"status":"running","progress":null}}`, status: "invoking", stage: "generating", progress: 25},
				} {
					t.Run(tc.name, func(t *testing.T) {
						job.Status, job.StorageStatus, job.Provider, job.ExpiresAt, job.DispatchedAt = "submitted", "pending", "drama", now+3600, now-5
						job.BillingStatus, job.Quota, job.ErrorMessage = "reserved", 0, ""
						if tc.jobBilling != "" {
							job.BillingStatus = tc.jobBilling
						}
						if tc.jobStatus != "" {
							job.Status = tc.jobStatus
						}
						if job.Status == "execution_unknown" {
							job.BillingStatus, job.Quota = "unknown", 2250000
							job.ErrorMessage = "Upstream submission could not be confirmed; the video operation will not be repeated"
						}
						if tc.storage != "" {
							job.StorageStatus = tc.storage
						}
						if tc.provider != "" {
							job.Provider = tc.provider
						}
						if tc.expired {
							job.ExpiresAt = now - 1
						}
						if tc.terminable {
							job.DispatchedAt = 0
						}
						upstream.Platform = constant.TaskPlatform(job.Provider)
						upstream.Status, upstream.Progress, upstream.Data = tc.taskStatus, tc.taskProgress, []byte(tc.data)
						upstream.Quota = tc.taskQuota
						require.NoError(t, db.Save(&job).Error)
						if tc.noTask {
							require.NoError(t, db.Delete(&upstream).Error)
						} else {
							require.NoError(t, db.Save(&upstream).Error)
						}
						if tc.output != "" {
							object := model.MediaArtifactObject{ObjectId: "drama-output-" + tc.output, IdentityHash: "drama-output-" + tc.output, TaskId: job.TaskId, UserId: job.UserId, Status: "active", ExpiresAt: now + 3600}
							if tc.output == "expired" {
								object.ExpiresAt = now - 1
							} else {
								object.UserId = 102
							}
							require.NoError(t, db.Create(&object).Error)
							t.Cleanup(func() { assert.NoError(t, db.Delete(&object).Error) })
						}
						for _, surface := range []string{"public", "owner", "administrator"} {
							recorder := httptest.NewRecorder()
							c, _ := gin.CreateTestContext(recorder)
							c.Set("id", 101)
							c.Set("token_id", 201)
							c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
							c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
							if surface == "public" {
								QueryAsyncMedia(c)
							} else {
								GetMediaTask(c, surface == "administrator")
							}
							require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
							var view gin.H
							require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &view))
							if surface != "public" {
								if tc.resultExpired {
									assert.Empty(t, view["data"].(map[string]any)["results"], surface)
								}
								view = view["data"].(map[string]any)["task"].(map[string]any)
							} else if tc.resultExpired {
								assert.Empty(t, view["data"], surface)
							}
							expectedStatus := tc.status
							expectedTerminable := tc.terminable
							if tc.status == "execution_unknown" {
								expectedStatus = "failed"
								assert.Equal(t, "unknown", view["billing_status"], surface)
								assert.Equal(t, float64(job.Quota), view["quota"], surface)
								assert.Equal(t, 4.5, view["cost"], surface)
								assert.Zero(t, view["finished_at"], surface)
								assert.False(t, view["can_resume"].(bool), surface)
								if surface == "public" {
									assert.Equal(t, "execution_unknown", view["error_code"])
									assert.Equal(t, false, view["error_retryable"])
								} else {
									expectedTerminable = surface == "administrator"
								}
							} else {
								assert.NotEqual(t, "execution_unknown", view["error_code"], surface)
								assert.NotContains(t, view, "error_retryable", surface)
							}
							assert.Equal(t, expectedStatus, view["status"], surface)
							assert.Equal(t, tc.resultExpired, view["result_expired"], surface)
							if tc.billing != "" {
								assert.Equal(t, tc.billing, view["billing_status"], surface)
							}
							assert.Equal(t, tc.stage, view["stage"], surface)
							assert.Equal(t, float64(tc.progress), view["progress"], surface)
							if tc.upstreamProgress == nil {
								assert.NotContains(t, view, "upstream_progress", surface)
							} else {
								assert.Equal(t, tc.upstreamProgress, view["upstream_progress"], surface)
							}
							if surface == "administrator" {
								expectedTerminable = !tc.administratorProtected
							}
							assert.Equal(t, expectedTerminable, view["can_terminate"], surface)
						}
						if tc.resultExpired {
							recorder := httptest.NewRecorder()
							c, _ := gin.CreateTestContext(recorder)
							c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
							serveAuthorizedMediaTaskResult(c, job, "video")
							c.Writer.WriteHeaderNow()
							assert.Equal(t, http.StatusNotFound, recorder.Code, "expired successful metadata must not restore media access")
						}
						var persisted model.AsyncMediaJob
						require.NoError(t, db.Where("id = ?", job.ID).Take(&persisted).Error)
						assert.Equal(t, job, persisted, "queries must preserve the job, quotation, billing and scheduling state")
						filterStatus := tc.status
						if filterStatus == "execution_unknown" {
							filterStatus = "failed"
						}
						for _, admin := range []bool{false, true} {
							filters := []string{"", "&status=" + filterStatus, "&stage=" + tc.stage, "&status=queued&stage=generating"}
							if tc.billing != "" {
								filters = append(filters, "&billing_status="+tc.billing)
							}
							if tc.resultExpired {
								filters = append(filters, "&status=expired", "&stage=failed")
							}
							for _, filter := range filters {
								recorder := httptest.NewRecorder()
								c, _ := gin.CreateTestContext(recorder)
								c.Set("id", 101)
								c.Request = httptest.NewRequest(http.MethodGet, "/?task_id="+job.TaskId+filter, nil)
								ListMediaTasks(c, admin)
								var response struct {
									Data struct {
										Items []gin.H
										Total int
										Stats map[string]float64
									}
								}
								require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
								if filter == "&status=queued&stage=generating" || tc.resultExpired && (filter == "&status=expired" || filter == "&stage=failed") {
									assert.Empty(t, response.Data.Items)
									assert.Zero(t, response.Data.Total)
									continue
								}
								require.Len(t, response.Data.Items, 1, filter)
								assert.Equal(t, 1, response.Data.Total, filter)
								expectedStatus := tc.status
								if expectedStatus == "execution_unknown" {
									expectedStatus = "failed"
								}
								assert.Equal(t, expectedStatus, response.Data.Items[0]["status"], filter)
								assert.Equal(t, tc.resultExpired, response.Data.Items[0]["result_expired"], filter)
								if tc.billing != "" {
									assert.Equal(t, tc.billing, response.Data.Items[0]["billing_status"], filter)
								}
								stat := "processing"
								if tc.status == "queued" || tc.status == "succeeded" {
									stat = tc.status
								}
								if tc.stage == "failed" || tc.status == "storage_failed" {
									stat = "failed"
								}
								assert.Equal(t, float64(1), response.Data.Stats[stat], filter)
								if tc.status == "succeeded" && tc.taskStatus == model.TaskStatusSuccess {
									settledQuota := tc.taskQuota
									if tc.billing == "failed" {
										settledQuota = 0
									}
									assert.InDelta(t, float64(settledQuota)/common.QuotaPerUnit, response.Data.Stats["succeeded_cost"], 1e-9, filter)
								}
								if stat != "queued" {
									assert.Zero(t, response.Data.Stats["queued"], filter)
								}
							}
						}
					})
				}
				require.NoError(t, db.Model(&job).Updates(map[string]any{"provider": "drama", "status": "submitted", "storage_status": "pending", "expires_at": now + 3600}).Error)
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", 101)
				c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
				c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
				ManageMediaTask(c, false, "terminate")
				assert.Equal(t, http.StatusConflict, recorder.Code, "an accepted upstream task must not become locally terminable")
				var stored model.AsyncMediaJob
				require.NoError(t, db.Where("id = ?", job.ID).Take(&stored).Error)
				assert.Equal(t, "submitted", stored.Status)
				require.NoError(t, db.Delete(&upstream).Error)
				require.NoError(t, db.Model(&job).Updates(map[string]any{"status": "queued", "dispatched_at": 0}).Error)
				localRecorder := httptest.NewRecorder()
				localContext, _ := gin.CreateTestContext(localRecorder)
				localContext.Set("id", 101)
				localContext.Params = c.Params
				localContext.Request = httptest.NewRequest(http.MethodPost, "/", nil)
				ManageMediaTask(localContext, false, "terminate")
				assert.Equal(t, http.StatusOK, localRecorder.Code, "a local queue without an upstream task remains terminable")
			})

			t.Run("mixed media queues preserve owner filters statistics and update ordering", func(t *testing.T) {
				jobs := []model.AsyncMediaJob{
					{TaskId: "mixed_drama_local", Provider: "drama", Status: "queued"},
					{TaskId: "mixed_drama_upstream", Provider: "drama", Status: "submitted"},
					{TaskId: "mixed_drama_running", Provider: "drama", Status: "submitted"},
					{TaskId: "mixed_sora", Provider: "sora", Status: "submitted"},
					{TaskId: "mixed_null_provider", Status: "submitted"},
					{TaskId: "mixed_foreign", Provider: "drama", Status: "submitted", UserId: 102, TokenId: 202},
					{TaskId: "mixed_foreign_task", Provider: "drama", Status: "submitted"},
				}
				for i := range jobs {
					jobs[i].IdentityHash, jobs[i].Group = jobs[i].TaskId, "drama-mixed"
					jobs[i].StorageStatus, jobs[i].CreatedAt, jobs[i].ExpiresAt = "pending", now-100+int64(i), now+3600
					if jobs[i].UserId == 0 {
						jobs[i].UserId, jobs[i].TokenId = 101, 201
					}
				}
				upstreamTasks := []model.Task{
					{TaskID: jobs[1].TaskId, UserId: 101, Platform: "drama", Status: model.TaskStatusQueued, UpdatedAt: now + 20, Data: []byte(`{"status":"queued","progress":0}`)},
					{TaskID: jobs[2].TaskId, UserId: 101, Platform: "drama", Status: model.TaskStatusInProgress, UpdatedAt: now + 10, Data: []byte(`{"status":"in_progress","progress":40}`)},
					{TaskID: jobs[3].TaskId, UserId: 101, Platform: "sora", Status: model.TaskStatusQueued},
					{TaskID: jobs[5].TaskId, UserId: 102, Platform: "drama", Status: model.TaskStatusQueued},
					{TaskID: jobs[6].TaskId, UserId: 102, Platform: "drama", Status: model.TaskStatusQueued, Data: []byte(`{"status":"queued","progress":99}`)},
				}
				images := []model.AsyncImageTask{
					{TaskId: "asyncimg_mixed_queue", UserId: 101, TokenId: 201, Group: "drama-mixed", Status: model.ImageTaskQueued, CreatedAt: now - 80},
					{TaskId: "asyncimg_mixed_running", UserId: 101, TokenId: 201, ChannelId: 301, Group: "drama-mixed", Status: model.ImageTaskInvoking, CreatedAt: now - 70},
				}
				require.NoError(t, db.Create(&jobs).Error)
				require.NoError(t, db.Model(&jobs[4]).Update("provider", nil).Error)
				require.NoError(t, db.Create(&upstreamTasks).Error)
				require.NoError(t, db.Create(&images).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Delete(&images).Error)
					assert.NoError(t, db.Delete(&upstreamTasks).Error)
					assert.NoError(t, db.Delete(&jobs).Error)
				})
				for _, tc := range []struct {
					name, filter              string
					admin                     bool
					ids                       []string
					total, queued, processing int
				}{
					{name: "owner combined queues", filter: "status=queued", ids: []string{jobs[0].TaskId, jobs[1].TaskId, images[0].TaskId}, total: 3, queued: 3},
					{name: "owner generating excludes both drama queues", filter: "stage=generating", ids: []string{jobs[2].TaskId, jobs[3].TaskId, jobs[4].TaskId, jobs[6].TaskId, images[1].TaskId}, total: 5, processing: 5},
					{name: "administrator includes foreign queue", admin: true, filter: "stage=queued", ids: []string{jobs[0].TaskId, jobs[1].TaskId, jobs[5].TaskId, images[0].TaskId}, total: 4, queued: 4},
					{name: "provider intersects queue and stage", filter: "provider=drama&stage=queued&status=queued", ids: []string{jobs[0].TaskId, jobs[1].TaskId}, total: 2, queued: 2},
					{name: "sora queue status retains old classification", filter: "provider=sora&status=queued", total: 0},
					{name: "last page keeps all matching statistics", filter: "status=queued&page=2&page_size=2&sort_by=created_at&sort_order=asc", ids: []string{images[0].TaskId}, total: 3, queued: 3},
					{name: "updated sorting uses polled task timestamp", filter: "provider=drama&sort_by=updated_at&sort_order=desc&page_size=1", ids: []string{jobs[1].TaskId}, total: 4, queued: 2, processing: 2},
				} {
					t.Run(tc.name, func(t *testing.T) {
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Request = httptest.NewRequest(http.MethodGet, "/?group=drama-mixed&start_date=2000-01-01&end_date=2100-01-01&"+tc.filter, nil)
						ListMediaTasks(c, tc.admin)
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						var response struct {
							Data struct {
								Items []gin.H
								Total int
								Stats map[string]float64
							}
						}
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
						ids := make([]string, 0, len(response.Data.Items))
						for _, item := range response.Data.Items {
							ids = append(ids, item["task_id"].(string))
							if item["task_id"] == jobs[6].TaskId {
								assert.NotContains(t, item, "upstream_progress", "another owner's task snapshot must not contribute progress")
							}
						}
						assert.ElementsMatch(t, tc.ids, ids)
						assert.Equal(t, tc.total, response.Data.Total)
						assert.Equal(t, float64(tc.total), response.Data.Stats["total"])
						assert.Equal(t, float64(tc.queued), response.Data.Stats["queued"])
						assert.Equal(t, float64(tc.processing), response.Data.Stats["processing"])
					})
				}
			})

			video := model.AsyncMediaJob{TaskId: "task-matrix-video", IdentityHash: "matrix-video", UserId: 101, TokenId: 201, ChannelId: 301, Provider: "sora", Model: "sora-2", Group: "default", Status: "submitted", StorageStatus: "failed", BillingStatus: "settled", Quota: 500, CreatedAt: now, ExpiresAt: now + 3600}
			video, reused, err := model.AcceptAsyncMediaJob(t.Context(), video)
			require.NoError(t, err)
			assert.False(t, reused)
			same, reused, err := model.AcceptAsyncMediaJob(t.Context(), video)
			require.NoError(t, err)
			assert.True(t, reused)
			assert.Equal(t, video.TaskId, same.TaskId)
			conflict := video
			conflict.RequestHash = "different"
			_, _, err = model.AcceptAsyncMediaJob(t.Context(), conflict)
			assert.ErrorIs(t, err, model.ErrImageConflict)
			require.NoError(t, db.Model(&video).Updates(map[string]any{"status": "submitted", "storage_status": "failed", "billing_status": "settled"}).Error)
			for _, query := range []string{"request_type=video", "media_type=video&request_type=video", "request_type=text_to_video"} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", 101)
				c.Request = httptest.NewRequest(http.MethodGet, "/?"+query, nil)
				ListMediaTasks(c, false)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				var response struct {
					Data struct {
						Items []gin.H
						Total int
					}
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				require.Len(t, response.Data.Items, 1, query)
				assert.Equal(t, video.TaskId, response.Data.Items[0]["id"])
				assert.Equal(t, 1, response.Data.Total)
			}
			// A delayed pair of old upstream jobs must leave room for new work.
			waiting := []model.AsyncMediaJob{
				{TaskId: "wait-old-1", IdentityHash: "wait-old-1", Status: "submitted", CreatedAt: now - 100},
				{TaskId: "wait-old-2", IdentityHash: "wait-old-2", Status: "submitted", CreatedAt: now - 99},
				{TaskId: "wait-new", IdentityHash: "wait-new", Status: "queued", CreatedAt: now},
			}
			require.NoError(t, db.Create(&waiting).Error)
			require.NoError(t, db.Model(&video).Update("next_attempt_at", now+60).Error)
			due, err := model.GetDueAsyncMediaJobs(t.Context(), now, 2)
			require.NoError(t, err)
			require.Len(t, due, 2)
			assert.Equal(t, waiting[0].TaskId, due[0].TaskId)
			assert.Equal(t, waiting[1].TaskId, due[1].TaskId)
			require.NoError(t, db.Model(&model.AsyncMediaJob{}).Where("id IN ?", []int{waiting[0].ID, waiting[1].ID}).Update("next_attempt_at", now+3).Error)
			due, err = model.GetDueAsyncMediaJobs(t.Context(), now+3, 2)
			require.NoError(t, err)
			require.Len(t, due, 2)
			assert.Equal(t, waiting[2].TaskId, due[0].TaskId, "new submissions get a turn even while old upstream jobs remain pending")
			require.NoError(t, db.Model(&waiting[2]).Update("next_attempt_at", now+10).Error)
			arrival := model.AsyncMediaJob{TaskId: "wait-new-arrival", IdentityHash: "wait-new-arrival", Status: "queued", CreatedAt: now + 4}
			require.NoError(t, db.Create(&arrival).Error)
			due, err = model.GetDueAsyncMediaJobs(t.Context(), now+4, 2)
			require.NoError(t, err)
			require.Len(t, due, 2)
			assert.Equal(t, waiting[0].TaskId, due[0].TaskId, "continuous new submissions must not starve overdue upstream reconciliation")
			require.NoError(t, db.Delete(&arrival).Error)
			require.NoError(t, db.Where("id IN ?", []int{waiting[0].ID, waiting[1].ID, waiting[2].ID}).Delete(&model.AsyncMediaJob{}).Error)
			require.NoError(t, db.Model(&video).Update("next_attempt_at", 0).Error)
			t.Run("ready video remains in saving filters and statistics", func(t *testing.T) {
				completed := model.Task{TaskID: video.TaskId, UserId: video.UserId, Status: model.TaskStatusSuccess}
				require.NoError(t, db.Create(&completed).Error)
				for _, provider := range []string{"sora", "drama"} {
					require.NoError(t, db.Model(&video).Updates(map[string]any{"provider": provider, "storage_status": "ready"}).Error)
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", video.UserId)
					c.Request = httptest.NewRequest(http.MethodGet, "/?media_type=video&stage=saving&status=uploading", nil)
					ListMediaTasks(c, false)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var response struct {
						Data struct {
							Items []gin.H
							Total int
							Stats map[string]float64
						}
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					require.Len(t, response.Data.Items, 1, provider)
					assert.Equal(t, "uploading", response.Data.Items[0]["status"])
					assert.Equal(t, "saving", response.Data.Items[0]["stage"])
					assert.Equal(t, "ready", response.Data.Items[0]["storage_status"])
					assert.Equal(t, float64(1), response.Data.Stats["processing"])
				}
				require.NoError(t, db.Delete(&completed).Error)
				require.NoError(t, db.Model(&video).Updates(map[string]any{"provider": "sora", "storage_status": "failed"}).Error)
			})
			for _, owner := range []int{101, 102} {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", owner)
				c.Request = httptest.NewRequest("GET", "/?media_type=video&provider=sora&stage=saving", nil)
				ListMediaTasks(c, false)
				require.Equal(t, 200, recorder.Code, recorder.Body.String())
				var response struct {
					Data struct {
						Items []gin.H
						Total int
					}
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				if owner == 101 {
					require.Len(t, response.Data.Items, 1)
					assert.Equal(t, "video", response.Data.Items[0]["media_type"])
				} else {
					assert.Empty(t, response.Data.Items)
				}
				assert.NotContains(t, recorder.Body.String(), "token-secret-canary")
			}
			claimed, err := model.ClaimAsyncMediaJob(t.Context(), &video, "matrix-lease", 30)
			require.NoError(t, err)
			require.True(t, claimed)
			duplicate, err := model.ClaimAsyncMediaJob(t.Context(), &video, "other-lease", 30)
			require.NoError(t, err)
			assert.False(t, duplicate)
			require.NoError(t, model.UpdateAsyncMediaJob(t.Context(), video, map[string]any{"lease_token": "", "lease_expires_at": 0}))
			// A mismatched token owner must never expose another user's key name.
			task.TokenId = 202
			items, err := imageTasksToDTO(t.Context(), []model.AsyncImageTask{task}, false, false)
			require.NoError(t, err)
			assert.Empty(t, items[0]["api_key_name"])
			task.Attempts = "null"
			items, err = imageTasksToDTO(t.Context(), []model.AsyncImageTask{task}, true, true)
			require.NoError(t, err)
			assert.Equal(t, true, items[0]["attempt_history_unavailable"])
			// Completed references follow task retention; active requests are retained.
			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", task.TaskId).Updates(map[string]any{"expires_at": now - 1, "prompt_summary": "expired prompt", "request_cipher": []byte("expired cipher")}).Error)
			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", "asyncimg_other").Updates(map[string]any{"expires_at": now - 1, "reference_urls": "active-reference"}).Error)
			require.NoError(t, model.EraseExpiredAsyncImageTaskContent(t.Context()))
			require.NoError(t, model.EraseExpiredAsyncImageTaskContent(t.Context()))
			var expired, active model.AsyncImageTask
			require.NoError(t, db.Where("task_id = ?", task.TaskId).Take(&expired).Error)
			require.NoError(t, db.Where("task_id = ?", "asyncimg_other").Take(&active).Error)
			assert.Empty(t, expired.ReferenceUrls)
			assert.Empty(t, expired.PromptSummary)
			assert.Empty(t, expired.RequestCipher)
			assert.Equal(t, model.ImageTaskSucceeded, expired.Status)
			assert.Equal(t, "active-reference", active.ReferenceUrls)

			fallback := model.AsyncImageTask{TaskId: "asyncimg_public_fallback", UserId: 101, TokenId: 201, ChannelId: 301, Status: model.ImageTaskInvoking, Version: 1, UpstreamTaskId: "upstream-fallback", LeaseToken: "image-fallback-lease", LeaseExpiresAt: now + 120, ErrorCode: "result_download_failed", CreatedAt: now, ExpiresAt: now + 3600}
			require.NoError(t, db.Create(&fallback).Error)
			firstURL := "https://cdn.example.com/first.png?signature=result-only"
			latestURL := "https://cdn.example.com/latest.png?signature=result-only"
			require.NoError(t, model.RecordAsyncImageUpstreamResult(t.Context(), fallback, []string{firstURL}))
			require.NoError(t, model.RecordAsyncImageUpstreamResult(t.Context(), fallback, []string{latestURL}))
			require.NoError(t, model.ScheduleAsyncImagePoll(t.Context(), fallback, now+10, "upstream_pending", ""))
			var milestoneCount, queueCount int64
			require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ?", fallback.TaskId).Count(&milestoneCount).Error)
			require.NoError(t, db.Model(&model.ImageOutbox{}).Where("aggregate_id = ? AND kind = ?", fallback.TaskId, "execute").Count(&queueCount).Error)
			assert.EqualValues(t, 1, milestoneCount, "repeated polls must not grow the timeline")
			assert.EqualValues(t, 1, queueCount, "suppressing the timeline must keep the durable poll command")
			require.NoError(t, db.Model(&model.ImageOutbox{}).Where("aggregate_id = ? AND kind = ?", fallback.TaskId, "execute").Update("status", "delivered").Error)
			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", fallback.TaskId).Update("next_attempt_at", now).Error)
			claimedImage, err := model.ClaimAsyncImageTask(t.Context(), fallback.TaskId, "image-second-lease", 120)
			require.NoError(t, err)
			require.NoError(t, model.ScheduleAsyncImagePoll(t.Context(), claimedImage, now+10, "upstream_pending", ""))
			require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ?", fallback.TaskId).Count(&milestoneCount).Error)
			require.NoError(t, db.Model(&model.ImageOutbox{}).Where("aggregate_id = ? AND kind = ?", fallback.TaskId, "execute").Count(&queueCount).Error)
			assert.EqualValues(t, 1, milestoneCount)
			assert.EqualValues(t, 1, queueCount, "delivered poll commands should be compacted")
			for _, key := range []string{"legacy-poll-one", "legacy-poll-two"} {
				require.NoError(t, db.Create(&model.AsyncImageEvent{TaskId: fallback.TaskId, EventKey: key, EventType: "upstream_pending", Status: model.ImageTaskInvoking, CreatedAt: now}).Error)
			}

			queryRecorder := httptest.NewRecorder()
			queryContext, _ := gin.CreateTestContext(queryRecorder)
			queryContext.Set("id", 101)
			queryContext.Set("token_id", 201)
			queryContext.Params = gin.Params{{Key: "task_id", Value: fallback.TaskId}}
			queryContext.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+fallback.TaskId, nil)
			QueryAsyncImage(queryContext)
			require.Equal(t, http.StatusOK, queryRecorder.Code)
			var queried gin.H
			require.NoError(t, common.Unmarshal(queryRecorder.Body.Bytes(), &queried))
			assert.Empty(t, queried["data"], "unsettled fallback results must not be released")
			assert.NotContains(t, queryRecorder.Body.String(), latestURL)
			otherRecorder := httptest.NewRecorder()
			otherContext, _ := gin.CreateTestContext(otherRecorder)
			otherContext.Set("id", 102)
			otherContext.Set("token_id", 202)
			otherContext.Params = gin.Params{{Key: "task_id", Value: fallback.TaskId}}
			otherContext.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+fallback.TaskId, nil)
			QueryAsyncImage(otherContext)
			assert.Equal(t, http.StatusNotFound, otherRecorder.Code)
			assert.NotContains(t, otherRecorder.Body.String(), latestURL)

			detailRecorder := httptest.NewRecorder()
			detailContext, _ := gin.CreateTestContext(detailRecorder)
			detailContext.Set("id", 101)
			detailContext.Params = gin.Params{{Key: "task_id", Value: fallback.TaskId}}
			detailContext.Request = httptest.NewRequest(http.MethodGet, "/api/user/async-image-tasks/"+fallback.TaskId, nil)
			GetImageTask(detailContext, false)
			require.Equal(t, http.StatusOK, detailRecorder.Code, detailRecorder.Body.String())
			var fallbackDetail struct {
				Data struct {
					Results []gin.H
					Events  []model.AsyncImageEvent
				}
			}
			require.NoError(t, common.Unmarshal(detailRecorder.Body.Bytes(), &fallbackDetail))
			assert.Empty(t, fallbackDetail.Data.Results, "unsettled fallback results must not be released")
			assert.NotContains(t, detailRecorder.Body.String(), latestURL)
			require.Len(t, fallbackDetail.Data.Events, 2, "legacy repeated poll events should display once")
			assert.Equal(t, "", fallbackDetail.Data.Events[0].Message)

			require.NoError(t, db.Model(&model.AsyncImageTask{}).Where("task_id = ?", fallback.TaskId).Updates(map[string]any{"status": model.ImageTaskFailed, "expires_at": now - 1}).Error)
			for _, admin := range []bool{false, true} {
				expiredRecorder := httptest.NewRecorder()
				expiredContext, _ := gin.CreateTestContext(expiredRecorder)
				expiredContext.Set("id", 101)
				expiredContext.Params = gin.Params{{Key: "task_id", Value: fallback.TaskId}}
				expiredContext.Request = httptest.NewRequest(http.MethodGet, "/api/user/async-image-tasks/"+fallback.TaskId, nil)
				GetImageTask(expiredContext, admin)
				require.Equal(t, http.StatusOK, expiredRecorder.Code, expiredRecorder.Body.String())
				var expiredDetail struct {
					Data struct {
						Results []gin.H
					}
				}
				require.NoError(t, common.Unmarshal(expiredRecorder.Body.Bytes(), &expiredDetail))
				assert.Empty(t, expiredDetail.Data.Results, "expired task results must be hidden for owners and administrators")
				assert.NotContains(t, expiredRecorder.Body.String(), latestURL)
			}

			t.Run("video durable account audit and timeline", func(t *testing.T) {
				job, reused, err := model.AcceptAsyncMediaJob(t.Context(), model.AsyncMediaJob{TaskId: "task_video_audit", IdentityHash: "video-audit", UserId: 101, TokenId: 201, ChannelId: 301, Provider: "sora", Model: "sora-2", ExpiresAt: now + 3600})
				require.NoError(t, err)
				require.False(t, reused)
				readDetail := func(userID int, admin bool) (gin.H, []gin.H) {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", userID)
					c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/api/media-tasks/"+job.TaskId, nil)
					GetMediaTask(c, admin)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					for _, secret := range []string{"audit-native-secret", "audit-plugin-state-secret", "audit-upstream-response-secret", `"private_data"`} {
						assert.NotContains(t, recorder.Body.String(), secret)
					}
					var response struct {
						Data struct {
							Task   gin.H
							Events []gin.H
						}
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					return response.Data.Task, response.Data.Events
				}
				view, events := readDetail(102, true)
				assert.NotContains(t, view, "upstream_task_id", "unaccepted tasks have no upstream identifier")
				assert.Empty(t, view["attempt_history"])
				assert.Equal(t, false, view["attempt_history_unavailable"])
				require.Len(t, events, 1)
				assert.Equal(t, "accepted", events[0]["event_type"])
				require.NoError(t, model.UpdateAsyncMediaJob(t.Context(), job, map[string]any{"status": "submitting"}))
				require.NoError(t, model.DispatchAsyncMediaJob(t.Context(), job, map[string]any{"dispatched_at": now, "billing_status": "reserved"}, 2, "original"))
				require.NoError(t, model.UpdateAsyncMediaJob(t.Context(), job, map[string]any{"status": "submitted"}))
				native := model.Task{TaskID: job.TaskId, UserId: job.UserId, ChannelId: job.ChannelId, Status: model.TaskStatusNotStart, PrivateData: model.TaskPrivateData{AsyncMedia: true, TokenId: job.TokenId, UpstreamTaskID: "private-upstream-video", Key: "audit-native-secret", PluginState: []byte(`{"private":"audit-plugin-state-secret"}`), UpstreamAsyncResponse: []byte(`{"private":"audit-upstream-response-secret"}`)}}
				require.NoError(t, db.Create(&native).Error)
				t.Cleanup(func() { require.NoError(t, db.Delete(&native).Error) })
				view, events = readDetail(102, true)
				assert.Equal(t, native.PrivateData.UpstreamTaskID, view["upstream_task_id"])
				history := view["attempt_history"].([]any)
				require.Len(t, history, 1)
				attempt := history[0].(map[string]any)
				assert.Equal(t, "accepted", attempt["status"], "receipt must not be displayed as successful generation")
				assert.Equal(t, float64(2), attempt["key_index"])
				assert.Zero(t, attempt["finished_at"])
				assert.Equal(t, "original", attempt["reference_mode"])
				assert.Equal(t, true, attempt["dispatched"])
				assert.NotEmpty(t, attempt["channel_name"])
				assert.Equal(t, "reserved", view["reconciliation_status"])
				before := len(events)
				require.NoError(t, model.UpdateAsyncMediaJob(t.Context(), job, map[string]any{"status": "submitted", "lease_token": "", "next_attempt_at": now + 3}))
				_, events = readDetail(102, true)
				assert.Len(t, events, before, "polls and identical transitions must not add timeline noise")
				owner, ownerEvents := readDetail(101, false)
				assert.NotContains(t, owner, "upstream_task_id")
				assert.NotContains(t, owner, "attempt_history")
				assert.NotContains(t, owner, "reconciliation_status")
				require.NotEmpty(t, ownerEvents)
				for _, event := range ownerEvents {
					assert.Len(t, event, 5, "only the public event contract may leave the API")
					assert.Empty(t, event["message"])
					for _, field := range []string{"channel_id", "key_index", "event_key", "attempt_generation", "reference_mode"} {
						assert.NotContains(t, event, field)
					}
				}
				for _, admin := range []bool{true, false} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", job.UserId)
					c.Request = httptest.NewRequest(http.MethodGet, "/api/media-tasks?media_type=video&task_id="+job.TaskId, nil)
					ListMediaTasks(c, admin)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var list struct {
						Data struct{ Items []gin.H }
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &list))
					require.Len(t, list.Data.Items, 1)
					assert.Equal(t, job.TaskId, list.Data.Items[0]["task_id"])
					assert.NotContains(t, recorder.Body.String(), "upstream_task_id")
					assert.NotContains(t, recorder.Body.String(), native.PrivateData.UpstreamTaskID)
				}
				publicRecorder := httptest.NewRecorder()
				public, _ := gin.CreateTestContext(publicRecorder)
				public.Set("id", job.UserId)
				public.Set("token_id", job.TokenId)
				public.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
				public.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+job.TaskId, nil)
				QueryAsyncMedia(public)
				require.Equal(t, http.StatusOK, publicRecorder.Code, publicRecorder.Body.String())
				assert.NotContains(t, publicRecorder.Body.String(), "upstream_task_id")
				assert.NotContains(t, publicRecorder.Body.String(), native.PrivateData.UpstreamTaskID)
				require.NoError(t, model.UpdateAsyncMediaJob(t.Context(), job, map[string]any{"status": "failed", "billing_status": "unknown", "error_message": "submission receipt lost; authorization: Bearer audit-secret-canary; https://private.example/ref.png?signature=audit-url-canary"}))
				view, _ = readDetail(102, true)
				history = view["attempt_history"].([]any)
				attempt = history[0].(map[string]any)
				assert.Equal(t, "execution_unknown", attempt["status"])
				assert.Equal(t, "upstream_unconfirmed", view["reconciliation_status"])
				assert.NotZero(t, attempt["finished_at"])
				assert.Zero(t, attempt["error_code"], "an unavailable provider error code must not be invented")
				assert.NotEmpty(t, attempt["error_message"])
				assert.NotContains(t, attempt["error_message"], "audit-secret-canary")
				assert.NotContains(t, attempt["error_message"], "audit-url-canary")
				recorder := httptest.NewRecorder()
				other, _ := gin.CreateTestContext(recorder)
				other.Set("id", 102)
				other.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
				other.Request = httptest.NewRequest(http.MethodGet, "/api/media-tasks/"+job.TaskId, nil)
				GetMediaTask(other, false)
				assert.Equal(t, http.StatusNotFound, recorder.Code)
				assert.NotContains(t, recorder.Body.String(), "attempt_history")
				assert.NotContains(t, recorder.Body.String(), native.PrivateData.UpstreamTaskID)
				legacy := model.AsyncMediaJob{TaskId: "task_video_audit_legacy", IdentityHash: "video-audit-legacy", UserId: 101, TokenId: 201, ChannelId: 301, Provider: "sora", Model: "sora-2", Status: "failed", BillingStatus: "unknown", CreatedAt: now - 100, ExpiresAt: now + 3600}
				require.NoError(t, db.Create(&legacy).Error)
				job = legacy
				view, events = readDetail(102, true)
				assert.Equal(t, true, view["attempt_history_unavailable"])
				assert.Empty(t, view["attempt_history"])
				assert.Empty(t, events, "reading historical tasks must not manufacture timeline records")
				require.NoError(t, model.DispatchAsyncMediaJob(t.Context(), job, map[string]any{"status": "submitting", "dispatched_at": now}, -1, ""))
				view, _ = readDetail(102, true)
				history = view["attempt_history"].([]any)
				require.Len(t, history, 1)
				assert.Nil(t, history[0].(map[string]any)["key_index"], "a missing live key index must not become slot zero")
				assert.Equal(t, true, view["attempt_history_unavailable"], "future observed dispatch cannot fill missing historical records")
			})

			t.Run("video request details survive submission and storage", func(t *testing.T) {
				t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
				t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
				request := service.AsyncVideoRequest{
					Body:        []byte(`{"model":"video-model","prompt":"A cinematic landscape","seconds":"8","size":"1280x720","image":"https://cdn.example.com/input.png?signature=owner-signature","reference_images":["https://cdn.example.com/input.png?signature=owner-signature"],"metadata":{"resolution":"720p","content":[{"type":"video_url","video_url":{"url":"https://cdn.example.com/reference.mp4"}},{"type":"audio_url","audio_url":{"url":"https://cdn.example.com/sound.mp3"}}],"authorization":"nested-secret-canary"},"watermark":false,"seed":0,"api_key":"body-key-canary","image_base64":"binary-canary"}`),
					ContentType: "application/json", ClientIP: "client-ip-canary", Channel: model.Channel{Key: "channel-credential-canary"},
					Execution: &model.TaskExecutionSnapshot{RequestID: "private-request-id-canary"},
				}
				request.Details = request.RequestDetails()
				encoded, err := common.Marshal(request)
				require.NoError(t, err)
				job := model.AsyncMediaJob{TaskId: "task_video_request_details", IdentityHash: "video-request-details", UserId: 101, TokenId: 201, ChannelId: 301, Provider: "test-video", Model: "video-model", Status: "queued", StorageStatus: "pending", BillingStatus: "pending", RequestCipher: nil, CreatedAt: now, ExpiresAt: now + 3600, LeaseToken: "video-details-lease", LeaseExpiresAt: now + 120}
				job.RequestCipher, err = service.EncryptImagePayload(encoded, "media-request:"+job.TaskId)
				require.NoError(t, err)
				require.NoError(t, db.Create(&job).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Where("task_id = ?", job.TaskId).Delete(&model.AsyncMediaJob{}).Error)
					assert.NoError(t, db.Where("task_id = ?", job.TaskId).Delete(&model.Task{}).Error)
				})
				previousSubmit, previousPersist := service.SubmitAsyncVideoFunc, service.PersistAsyncVideoFunc
				t.Cleanup(func() { service.SubmitAsyncVideoFunc, service.PersistAsyncVideoFunc = previousSubmit, previousPersist })
				service.SubmitAsyncVideoFunc = func(ctx context.Context, current model.AsyncMediaJob, submitted service.AsyncVideoRequest) error {
					assert.Equal(t, request.Body, submitted.Body, "display filtering must not modify upstream request bytes")
					assert.Equal(t, request.Channel.Key, submitted.Channel.Key)
					return db.WithContext(ctx).Create(&model.Task{TaskID: current.TaskId, UserId: current.UserId, ChannelId: current.ChannelId, Status: model.TaskStatusSubmitted, Action: "reference_to_video", CreatedAt: now}).Error
				}
				cfg := service.DefaultMediaRuntimeConfig()
				require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
				require.NoError(t, db.Where("id = ?", job.ID).Take(&job).Error)
				assert.Equal(t, "submitted", job.Status)
				retained, err := service.DecryptImagePayload(job.RequestCipher, "media-request:"+job.TaskId)
				require.NoError(t, err)
				var snapshot map[string]any
				require.NoError(t, common.Unmarshal(retained, &snapshot))
				assert.Len(t, snapshot, 1, "the execution envelope must be replaced by a display-only snapshot")
				assert.Contains(t, snapshot, "request_details")
				for _, secret := range []string{"client-ip-canary", "channel-credential-canary", "private-request-id-canary", "nested-secret-canary", "body-key-canary", "binary-canary", `"Channel"`, `"Billing"`, `"Body"`} {
					assert.NotContains(t, string(retained), secret)
				}
				// Polling an accepted task and saving a completed video preserve
				// the display snapshot without retaining the execution envelope.
				require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
				require.NoError(t, db.Where("id = ?", job.ID).Take(&job).Error)
				require.NoError(t, db.Model(&model.Task{}).Where("task_id = ?", job.TaskId).Updates(map[string]any{"status": model.TaskStatusSuccess, "finish_time": now}).Error)
				saves := 0
				service.PersistAsyncVideoFunc = func(context.Context, model.AsyncMediaJob, *model.Task) error { saves++; return nil }
				require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
				require.NoError(t, db.Where("id = ?", job.ID).Take(&job).Error)
				assert.Equal(t, "ready", job.StorageStatus)
				assert.Zero(t, saves, "status confirmation hands the result to a separate download worker")
				require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
				require.NoError(t, db.Where("id = ?", job.ID).Take(&job).Error)
				assert.Equal(t, 1, saves)
				assert.Equal(t, "succeeded", job.Status)
				assert.NotEmpty(t, job.RequestCipher)
				// An upstream result avoids requiring a local artifact for this
				// presentation fixture, while exercising the successful-task view.
				require.NoError(t, db.Model(&job).Update("storage_status", "upstream").Error)
				for _, item := range []struct {
					name   string
					userID int
					admin  bool
					want   int
				}{{"owner", 101, false, http.StatusOK}, {"administrator", 102, true, http.StatusOK}, {"other user", 102, false, http.StatusNotFound}} {
					t.Run(item.name, func(t *testing.T) {
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", item.userID)
						c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
						c.Request = httptest.NewRequest(http.MethodGet, "/api/media-tasks/"+job.TaskId, nil)
						GetMediaTask(c, item.admin)
						require.Equal(t, item.want, recorder.Code, recorder.Body.String())
						assert.Contains(t, recorder.Header().Get("Cache-Control"), "no-store")
						if item.want != http.StatusOK {
							assert.NotContains(t, recorder.Body.String(), "owner-signature")
							assert.NotContains(t, recorder.Body.String(), "A cinematic landscape")
							return
						}
						var response struct {
							Data struct {
								Task service.AsyncVideoRequestDetails
							}
						}
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
						require.NotNil(t, response.Data.Task.RequestedSeconds)
						assert.Equal(t, float64(8), *response.Data.Task.RequestedSeconds)
						assert.Contains(t, recorder.Body.String(), `"requested_resolution":"720p"`)
						assert.ElementsMatch(t, []service.AsyncVideoReferenceMedia{{Type: "image", URL: "https://cdn.example.com/input.png?signature=owner-signature"}, {Type: "video", URL: "https://cdn.example.com/reference.mp4"}, {Type: "audio", URL: "https://cdn.example.com/sound.mp3"}}, response.Data.Task.ReferenceMedia)
						assert.Equal(t, false, response.Data.Task.RequestParameters["watermark"])
						assert.Equal(t, float64(0), response.Data.Task.RequestParameters["seed"])
					})
				}
				for _, scope := range []string{"poll", "owner list", "admin list"} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Set("token_id", 201)
					c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/?task_id="+job.TaskId, nil)
					if scope != "poll" {
						ListMediaTasks(c, scope == "admin list")
					} else {
						QueryAsyncMedia(c)
					}
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					for _, private := range []string{"request_parameters", "reference_media", "owner-signature", "A cinematic landscape"} {
						assert.NotContains(t, recorder.Body.String(), private)
					}
					if scope == "poll" {
						assert.NotContains(t, recorder.Body.String(), "requested_seconds")
						assert.NotContains(t, recorder.Body.String(), "requested_resolution")
					} else {
						assert.Contains(t, recorder.Body.String(), `"requested_seconds":8`)
						assert.Contains(t, recorder.Body.String(), `"requested_resolution":"720p"`)
					}
				}
				require.NoError(t, db.Model(&job).Update("request_cipher", []byte("damaged-request-cipher")).Error)
				for _, list := range []bool{false, true} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/?task_id="+job.TaskId, nil)
					if list {
						ListMediaTasks(c, false)
					} else {
						GetMediaTask(c, false)
					}
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					assert.NotContains(t, recorder.Body.String(), "requested_seconds")
					assert.NotContains(t, recorder.Body.String(), "requested_resolution")
				}
				require.NoError(t, db.Model(&job).Update("expires_at", now-1).Error)
				require.NoError(t, db.Where("id = ?", job.ID).Take(&job).Error)
				require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
				require.NoError(t, db.Where("id = ?", job.ID).Take(&job).Error)
				assert.Empty(t, job.RequestCipher, "existing expiration cleanup removes request details")
				for _, expiresAt := range []int64{now - 1, now + 3600} {
					require.NoError(t, db.Model(&job).Update("expires_at", expiresAt).Error)
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", 101)
					c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
					c.Request = httptest.NewRequest(http.MethodGet, "/api/media-tasks/"+job.TaskId, nil)
					GetMediaTask(c, false)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					for _, field := range []string{"request_parameters", "reference_media", "requested_seconds", "requested_resolution"} {
						assert.NotContains(t, recorder.Body.String(), field, "expired and legacy tasks must not fabricate request parameters")
					}
				}
			})

			t.Run("video failures share readable details across queries", func(t *testing.T) {
				const rawReason = "The request failed because the output video may contain sensitive information."
				type videoFailureCase struct {
					name, raw, status, jobStatus, billing, summary, suggestion, detail string
					withTask, protected, routed                                        bool
					publicSummary                                                      string
				}
				cases := []videoFailureCase{
					{name: "history", raw: rawReason, summary: "敏感", detail: rawReason, withTask: true},
					{name: "no-task", protected: true, raw: rawReason, summary: "敏感", detail: rawReason},
					{name: "unknown-502", raw: "Upstream submission could not be confirmed; the video operation will not be repeated\nupstream video submission failed (HTTP 502, code task_submission_unknown): Task submission state is unknown.", status: "execution_unknown", billing: "unknown", summary: "提交结果尚未确认", suggestion: "不会自动再次提交", detail: "HTTP 502, code task_submission_unknown"},
					{name: "unknown-no-receipt", raw: "Upstream submission could not be confirmed; the video operation will not be repeated", status: "execution_unknown", billing: "unknown", summary: "无法判断上游是否已受理", suggestion: "核对上游任务状态和费用", detail: "Upstream submission could not be confirmed"},
					{name: "unknown-empty-reason", status: "execution_unknown", billing: "unknown", summary: "提交结果尚未确认", suggestion: "不会自动再次提交", detail: "execution_unknown"},
					{name: "administrator-ended", protected: true, raw: "Terminated by administrator after upstream verification", billing: "unknown", summary: "管理员已结束本地任务处理", suggestion: "不代表上游任务已取消或费用已退回", detail: "Terminated by administrator"},
					{name: "billing-confirmation", raw: "Task billing confirmation requires reconciliation", status: "invoking", jobStatus: "submitted", billing: "failed", summary: "视频任务费用确认尚未完成", suggestion: "此状态不代表费用已退回", detail: "Task billing confirmation requires reconciliation"},
					{name: "video-copyright", protected: true, raw: "The request failed because the output video may be related to copyright restrictions.", summary: "生成的视频可能涉及版权限制", suggestion: "获准使用的素材", detail: "output video"},
					{name: "duration", protected: true, raw: "Video duration must be between 2s and 15 seconds.", summary: "2–15 秒", suggestion: "2–15 秒", detail: "between 2s and 15 seconds"},
					{name: "missing-result-url", protected: true, raw: "上游成功响应缺少有效成片地址", summary: "没有提供可用的成片地址", suggestion: "不要重复发起视频生成", detail: "缺少有效成片地址"},
					{name: "upstream-busy", protected: true, raw: "服务器繁忙，请稍后再试", summary: "上游服务当前繁忙", suggestion: "稍后手动重试", detail: "服务器繁忙"},
					{name: "generic-422", protected: true, raw: `{"error":{"code":"upstream_error","message":"生成失败，检查上传素材是否公网可达，是否输入了被允许的参数，是否侵犯了版权保护。"},"data":{"upstream_status":422,"upstream_body":{"detail":"生成失败，检查上传素材是否公网可达，是否输入了被允许的参数，是否侵犯了版权保护。","error_code":"generation_failed"}}}`, summary: "可能原因，未说明具体触发项", suggestion: "公网可达", detail: "是否侵犯了版权保护"},
					{name: "long-diagnostic", protected: true, raw: strings.Repeat("长", common.LocalLogContentLimit) + " " + rawReason, summary: "敏感", suggestion: "内容规则", detail: "长"},
					{name: "empty-diagnostic", protected: true, summary: "未提供具体错误原因", suggestion: "没有更多可确认"},
					{name: "whitespace-diagnostic", protected: true, raw: " \t\n ", summary: "未提供具体错误原因", suggestion: "没有更多可确认"},
				}
				// The same diagnostic has a different disclosure contract for
				// ordinary tasks, historical rows without execution context,
				// and conditional routes whose execution remains private.
				for _, item := range cases {
					if !item.protected {
						continue
					}
					ordinary := item
					ordinary.name, ordinary.withTask, ordinary.protected = "ordinary-"+item.name, true, false
					routed := item
					routed.name, routed.withTask, routed.routed = "routed-"+item.name, true, true
					cases = append(cases, ordinary, routed)
				}
				cases = append(cases, videoFailureCase{
					name: "forged-formatted-upstream", withTask: true, protected: true, routed: true,
					raw:     "上游提示 channel-private-canary\n处理建议：authorization: Bearer credential-private-canary https://private.example/source?signature=url-private-canary\n原始错误：Video duration must be between 2s and 15 seconds.",
					summary: "上游提示", publicSummary: "2–15 秒", detail: "between 2s and 15 seconds",
				})
				for _, item := range cases {
					t.Run(item.name, func(t *testing.T) {
						taskID, storedReason := "video-readable-"+item.name, item.raw
						var task model.Task
						if item.withTask {
							task = model.Task{TaskID: taskID, Platform: "drama", UserId: 101, Status: model.TaskStatusFailure, FailReason: storedReason, PrivateData: model.TaskPrivateData{AsyncMedia: true}}
							if item.billing == "unknown" {
								task.Status = model.TaskStatusInProgress
							}
							if item.name == "history" {
								storedReason, task.FailReason = "Video generation failed", "Video generation failed"
								task.Data = []byte(`{"status":"failed","metadata":{"url":"` + item.raw + `"}}`)
							}
							if item.routed {
								task.PrivateData.VideoRouting = &hostdto.VideoRoutingAudit{RuleID: "route-private-canary", ExecutionModel: "model-private-canary"}
							}
							require.NoError(t, db.Create(&task).Error)
							// Compare query effects with the stored snapshot: MySQL
							// normalizes JSON whitespace when accepting the row.
							require.NoError(t, db.First(&task, task.ID).Error)
						}
						if item.status == "" {
							item.status = "failed"
						}
						if item.billing == "" {
							item.billing = "refunded"
						}
						if item.jobStatus == "" {
							item.jobStatus = item.status
						}
						job := model.AsyncMediaJob{TaskId: taskID, IdentityHash: taskID, UserId: 101, TokenId: 201, ChannelId: 301, Provider: "drama", Status: item.jobStatus, StorageStatus: "pending", BillingStatus: item.billing, ErrorMessage: storedReason, CreatedAt: now, ExpiresAt: now + 3600}
						require.NoError(t, db.Create(&job).Error)
						var publicReason, adminReason string
						for _, endpoint := range []string{"public", "owner", "admin", "owner-list", "admin-list"} {
							admin := endpoint == "admin" || endpoint == "admin-list"
							protected := item.protected && !admin
							var firstNotice service.VideoFailureNotice
							var firstMessage string
							for attempt := range 2 {
								recorder := httptest.NewRecorder()
								c, _ := gin.CreateTestContext(recorder)
								c.Set("id", job.UserId)
								c.Set("token_id", job.TokenId)
								c.Params = gin.Params{{Key: "task_id", Value: taskID}}
								c.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+taskID+"?task_id="+taskID, nil)
								switch endpoint {
								case "public":
									QueryAsyncMedia(c)
								case "owner-list", "admin-list":
									ListMediaTasks(c, endpoint == "admin-list")
								default:
									GetMediaTask(c, endpoint == "admin")
								}
								require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								var body map[string]any
								require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
								view := body
								if strings.HasSuffix(endpoint, "-list") {
									items := body["data"].(map[string]any)["items"].([]any)
									require.Len(t, items, 1)
									view = items[0].(map[string]any)
								} else if endpoint != "public" {
									view = body["data"].(map[string]any)["task"].(map[string]any)
								}
								expectedStatus := item.status
								if item.status == "execution_unknown" {
									expectedStatus = "failed"
									if endpoint == "public" {
										assert.Equal(t, "execution_unknown", view["error_code"])
										assert.Equal(t, false, view["error_retryable"])
									}
								}
								assert.Equal(t, expectedStatus, view["status"], endpoint)
								assert.Equal(t, item.billing, view["billing_status"], endpoint)
								summary := item.summary
								if protected && item.publicSummary != "" {
									summary = item.publicSummary
								}
								assert.Contains(t, view["error_summary"], summary, endpoint)
								assert.Contains(t, view["error_suggestion"], item.suggestion, endpoint)
								assert.NotEmpty(t, view["error_suggestion"], endpoint)
								if protected {
									assert.Empty(t, view["error_detail"], endpoint)
									assert.Equal(t, fmt.Sprint(view["error_summary"])+"\n处理建议："+fmt.Sprint(view["error_suggestion"]), view["error_message"], endpoint)
									for _, private := range []string{"channel-private-canary", "route-private-canary", "model-private-canary"} {
										assert.NotContains(t, recorder.Body.String(), private, endpoint)
									}
								} else {
									assert.Contains(t, view["error_detail"], item.detail, endpoint)
									assert.Contains(t, view["error_message"], item.detail, endpoint)
								}
								for _, secret := range []string{"credential-private-canary", "url-private-canary", "https://private.example"} {
									assert.NotContains(t, recorder.Body.String(), secret, endpoint)
								}
								if item.name == "generic-422" {
									assert.NotContains(t, view["error_summary"], "版权限制", "the upstream offered possibilities, not a confirmed copyright finding")
								}
								if endpoint == "public" {
									publicReason = view["error_message"].(string)
								} else if item.protected && admin {
									if endpoint == "admin" {
										adminReason = view["error_message"].(string)
									} else {
										assert.Equal(t, adminReason, view["error_message"], endpoint)
									}
								} else {
									assert.Equal(t, publicReason, view["error_message"], endpoint)
								}
								notice := service.VideoFailureNotice{Summary: view["error_summary"].(string), Suggestion: view["error_suggestion"].(string), Detail: view["error_detail"].(string)}
								if attempt == 0 {
									firstNotice, firstMessage = notice, view["error_message"].(string)
								} else {
									assert.Equal(t, firstNotice, notice, "repeated queries preserve the role-specific explanation")
									assert.Equal(t, firstMessage, view["error_message"], "repeated queries must not stack explanations")
								}
							}
						}

						if item.name == "routed-long-diagnostic" {
							for range 2 {
								recorder := httptest.NewRecorder()
								c, _ := gin.CreateTestContext(recorder)
								c.Set("id", job.UserId)
								c.Params = gin.Params{{Key: "key", Value: taskID}}
								c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+taskID, nil)
								GetTask(c)
								require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								var legacy map[string]any
								require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &legacy))
								assert.Equal(t, publicReason, legacy["fail_reason"], "legacy task queries preserve the protected explanation")
								assert.Contains(t, legacy["fail_reason"], "敏感")
								assert.NotContains(t, legacy, "platform")
								assert.NotContains(t, recorder.Body.String(), "长长")
							}
						}
						var persisted model.AsyncMediaJob
						require.NoError(t, db.Where("task_id = ?", taskID).Take(&persisted).Error)
						assert.Equal(t, job, persisted, "queries must leave historical diagnostics and accounting unchanged")
						if item.withTask {
							var persistedTask model.Task
							require.NoError(t, db.First(&persistedTask, task.ID).Error)
							assert.Equal(t, task, persistedTask, "queries must leave the upstream task and accounting unchanged")
						}
					})
				}
			})

			t.Run("queued video routing whitespace does not imply failure", func(t *testing.T) {
				const taskID = "video-queued-whitespace"
				task := model.Task{TaskID: taskID, UserId: 101, Platform: "drama", Status: model.TaskStatusQueued, FailReason: " \t\n ", PrivateData: model.TaskPrivateData{AsyncMedia: true, TokenId: 201, VideoRouting: &hostdto.VideoRoutingAudit{RuleID: "private-queued-rule", ExecutionModel: "private-queued-model"}}}
				require.NoError(t, db.Create(&task).Error)
				job := model.AsyncMediaJob{TaskId: taskID, IdentityHash: taskID, UserId: 101, TokenId: 201, ChannelId: 301, Provider: "drama", Status: "queued", BillingStatus: "reserved", ErrorMessage: task.FailReason, CreatedAt: now, ExpiresAt: now + 3600}
				require.NoError(t, db.Create(&job).Error)
				for _, endpoint := range []string{"public", "owner"} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Set("id", job.UserId)
					c.Set("token_id", job.TokenId)
					c.Params = gin.Params{{Key: "task_id", Value: taskID}}
					c.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+taskID, nil)
					if endpoint == "public" {
						QueryAsyncMedia(c)
					} else {
						GetMediaTask(c, false)
					}
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var body map[string]any
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
					if endpoint == "owner" {
						body = body["data"].(map[string]any)["task"].(map[string]any)
					}
					assert.Equal(t, "queued", body["status"], endpoint)
					assert.Equal(t, "reserved", body["billing_status"], endpoint)
					for _, key := range []string{"error_summary", "error_suggestion", "error_detail", "error_message"} {
						assert.Empty(t, body[key], endpoint+" "+key)
					}
					assert.NotContains(t, recorder.Body.String(), "private-queued")
				}
			})

			t.Run("video submission refunds preserve accounting and terminal state", func(t *testing.T) {
				t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
				t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
				previousSubmit, previousRedis := service.SubmitAsyncVideoFunc, common.RedisEnabled
				previousDataExport, previousNodeName := common.DataExportEnabled, common.NodeName
				common.RedisEnabled = false
				common.DataExportEnabled, common.NodeName = true, "video-refund-node"
				t.Cleanup(func() {
					service.SubmitAsyncVideoFunc, common.RedisEnabled = previousSubmit, previousRedis
					common.DataExportEnabled, common.NodeName = previousDataExport, previousNodeName
				})
				const initialQuota, reservedQuota = 1000, 120
				for index, item := range []struct {
					name, failedTable, billing                                  string
					reserve, recovery, lateRefund                               bool
					logFailure, refundLogFailure, ackFailure, disableConsumeLog bool
					existingConsume, usageFailure, disableDataExport            bool
					wallet, token, quota, logs                                  int
				}{
					{name: "refunded with consume logging disabled", reserve: true, disableConsumeLog: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 1},
					{name: "refunded with matching preconsume log", reserve: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 2},
					{name: "refunded with usage export disabled", reserve: true, disableDataExport: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 2},
					{name: "funding failure", reserve: true, failedTable: "users", billing: "failed", wallet: initialQuota - reservedQuota, token: initialQuota, quota: reservedQuota},
					{name: "token failure", reserve: true, failedTable: "tokens", billing: "failed", wallet: initialQuota, token: initialQuota - reservedQuota, quota: reservedQuota},
					{name: "not reserved", billing: "not_billable", wallet: initialQuota, token: initialQuota},
					{name: "reservation recovered after interruption", reserve: true, recovery: true, billing: "unknown", wallet: initialQuota - reservedQuota, token: initialQuota - reservedQuota, quota: reservedQuota},
					{name: "late refund survives stale recovery update", reserve: true, recovery: true, lateRefund: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 2},
					{name: "refund log database unavailable", reserve: true, logFailure: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 2},
					{name: "refund log failure rolls back paired consume", reserve: true, logFailure: true, refundLogFailure: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 2},
					{name: "refund log written before acknowledgement failure", reserve: true, ackFailure: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 2},
					{name: "refund usage projection unavailable", reserve: true, usageFailure: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 2},
					{name: "existing consume log is not duplicated", reserve: true, existingConsume: true, billing: "refunded", wallet: initialQuota, token: initialQuota, logs: 2},
				} {
					t.Run(item.name, func(t *testing.T) {
						previousConsumeLog := common.LogConsumeEnabled
						previousDataExport, previousNodeName := common.DataExportEnabled, common.NodeName
						common.LogConsumeEnabled = !item.disableConsumeLog
						common.DataExportEnabled = !item.disableDataExport
						t.Cleanup(func() {
							common.LogConsumeEnabled = previousConsumeLog
							common.DataExportEnabled, common.NodeName = previousDataExport, previousNodeName
						})
						user := model.User{Id: 1101 + index, Username: "video-refund-" + strings.ReplaceAll(item.name, " ", "-"), AffCode: "video-refund-" + string(rune('a'+index)), Quota: initialQuota, UsedQuota: 37, RequestCount: 3}
						token := model.Token{Id: 1201 + index, UserId: user.Id, Name: "Refund key", Key: "video-refund-key-" + string(rune('a'+index)), RemainQuota: initialQuota, UsedQuota: 23}
						require.NoError(t, db.Create(&user).Error)
						require.NoError(t, db.Create(&token).Error)
						job := model.AsyncMediaJob{TaskId: "video-refund-" + string(rune('a'+index)), IdentityHash: "video-refund-" + string(rune('a'+index)), UserId: user.Id, TokenId: token.Id, ChannelId: 301, Provider: "drama", Model: "video-refund-model", Group: "default", Status: "queued", StorageStatus: "pending", BillingStatus: "pending", CreatedAt: now, ExpiresAt: now + 3600, LeaseToken: "refund-lease", LeaseExpiresAt: now + 120}
						var err error
						job.RequestCipher, err = service.EncryptImagePayload([]byte(`{}`), "media-request:"+job.TaskId)
						require.NoError(t, err)
						require.NoError(t, db.Create(&job).Error)
						c, _ := gin.CreateTestContext(httptest.NewRecorder())
						c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
						c.Set("async_media_execution", true)
						c.Set(common.RequestIdKey, "video-refund-request-"+string(rune('a'+index)))
						var channelBefore model.Channel
						require.NoError(t, db.Take(&channelBefore, job.ChannelId).Error)
						if item.existingConsume {
							other := model.NewLogOther()
							other.SetPublic("task_id", job.TaskId)
							other.SetPublic("is_task", true)
							other.SetPublic("billing_source", service.BillingSourceWallet)
							other.SetPublic("reason", "Existing task consumption")
							other.SetPublic("billing_phase", "submitted")
							require.NoError(t, logDB.Create(&model.Log{UserId: user.Id, Username: user.Username, TokenId: token.Id, ChannelId: job.ChannelId, Type: model.LogTypeConsume, ModelName: job.Model, Group: job.Group, Quota: reservedQuota, CreatedAt: now, RequestId: c.GetString(common.RequestIdKey), Other: other.JSONString()}).Error)
							require.NoError(t, db.Create(&model.QuotaData{UserID: user.Id, Username: user.Username, ModelName: job.Model, CreatedAt: now - now%3600, UseGroup: job.Group, TokenID: token.Id, ChannelID: job.ChannelId, NodeName: "video-refund-node", Count: 1, Quota: reservedQuota}).Error)
						}
						info := &relaycommon.RelayInfo{
							UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, OriginModelName: job.Model, UsingGroup: job.Group,
							UserSetting:   dto.UserSetting{BillingPreference: "wallet_only"},
							ChannelMeta:   &relaycommon.ChannelMeta{ChannelId: job.ChannelId},
							TaskRelayInfo: &relaycommon.TaskRelayInfo{PublicTaskID: job.TaskId},
						}
						if item.recovery {
							require.Nil(t, service.PreConsumeDurableTaskBilling(c, reservedQuota, info))
							require.NoError(t, db.Model(&job).Updates(map[string]any{"status": "submitting", "billing_status": "reserved", "quota": reservedQuota, "dispatched_at": now}).Error)
							require.NoError(t, db.Take(&job, job.ID).Error)
						}
						lateRefundTriggered := false
						if item.lateRefund {
							refundPending := true
							// The worker still holds its stale job snapshot. Refund
							// before its native-task lookup, outside the later job
							// transaction (SQLite may lock at BEGIN IMMEDIATE).
							require.NoError(t, db.Callback().Query().Before("gorm:query").Register("video-refund-before-recovery", func(tx *gorm.DB) {
								if refundPending && tx.Statement.Table == "tasks" {
									refundPending = false
									lateRefundTriggered = true
									info.Billing.Refund(c)
								}
							}))
							t.Cleanup(func() { assert.NoError(t, db.Callback().Query().Remove("video-refund-before-recovery")) })
						}
						var submissions int
						submitErr := errors.New("video submission failed (HTTP 429, code fail_to_fetch_task): upstream capacity exhausted")
						service.SubmitAsyncVideoFunc = func(ctx context.Context, current model.AsyncMediaJob, _ service.AsyncVideoRequest) error {
							submissions++
							require.False(t, item.recovery, "lease recovery must not repeat an upstream submission")
							if !item.reserve {
								return submitErr
							}
							require.Nil(t, service.PreConsumeDurableTaskBilling(c, reservedQuota, info))
							require.NoError(t, model.UpdateAsyncMediaJob(ctx, current, map[string]any{"billing_status": "reserved", "quota": reservedQuota, "dispatched_at": now}))
							var reservedUser model.User
							var reservedToken model.Token
							require.NoError(t, db.Take(&reservedUser, user.Id).Error)
							require.NoError(t, db.Take(&reservedToken, token.Id).Error)
							assert.Equal(t, initialQuota-reservedQuota, reservedUser.Quota)
							assert.Equal(t, initialQuota-reservedQuota, reservedToken.RemainQuota)
							if item.failedTable != "" {
								require.NoError(t, db.Callback().Update().Before("gorm:update").Register("video-refund-failure", func(tx *gorm.DB) {
									if tx.Statement.Table == item.failedTable {
										tx.AddError(errors.New("injected refund write failure"))
									}
								}))
								t.Cleanup(func() { assert.NoError(t, db.Callback().Update().Remove("video-refund-failure")) })
							}
							if item.logFailure {
								require.NoError(t, logDB.Callback().Create().Before("gorm:create").Register("video-refund-log-failure", func(tx *gorm.DB) {
									if tx.Statement.Table == "logs" {
										if item.refundLogFailure {
											log, ok := tx.Statement.Dest.(*model.Log)
											if !ok || log.Type != model.LogTypeRefund {
												return
											}
										}
										tx.AddError(errors.New("injected refund log database failure"))
									}
								}))
								t.Cleanup(func() { assert.NoError(t, logDB.Callback().Create().Remove("video-refund-log-failure")) })
							}
							if item.ackFailure {
								require.NoError(t, db.Callback().Update().Before("gorm:update").Register("video-refund-log-ack-failure", func(tx *gorm.DB) {
									updates, ok := tx.Statement.Dest.(map[string]any)
									if ok && tx.Statement.Table == "async_media_jobs" && updates["refund_log_payload"] == "" {
										tx.AddError(errors.New("injected refund log acknowledgement failure"))
									}
								}))
								t.Cleanup(func() { assert.NoError(t, db.Callback().Update().Remove("video-refund-log-ack-failure")) })
							}
							if item.usageFailure {
								require.NoError(t, db.Callback().Create().Before("gorm:create").Register("video-refund-usage-failure", func(tx *gorm.DB) {
									if tx.Statement.Table == "async_image_usage_projections" {
										tx.AddError(errors.New("injected refund usage projection failure"))
									}
								}))
								t.Cleanup(func() { assert.NoError(t, db.Callback().Create().Remove("video-refund-usage-failure")) })
							}
							// Refund must survive cancellation of the upstream submission context.
							cancelled, cancel := context.WithCancel(c.Request.Context())
							cancel()
							c.Request = c.Request.WithContext(cancelled)
							info.Billing.Refund(c)
							if item.failedTable != "" {
								require.NoError(t, db.Callback().Update().Remove("video-refund-failure"))
							}
							info.Billing.Refund(c)
							return submitErr
						}
						processErr := service.ProcessAsyncMediaJob(t.Context(), job, service.DefaultMediaRuntimeConfig())
						if item.lateRefund {
							require.True(t, lateRefundTriggered, "the independent refund must arrive after the worker snapshot and before its CAS transaction")
						}
						if item.recovery {
							require.NoError(t, processErr)
						} else {
							require.ErrorIs(t, processErr, submitErr)
						}
						require.NoError(t, db.Take(&job, job.ID).Error)
						assert.Equal(t, "failed", job.Status)
						assert.Equal(t, item.billing, job.BillingStatus)
						assert.Equal(t, item.quota, job.Quota)
						assert.Empty(t, job.LeaseToken)
						assert.Zero(t, job.NextAttemptAt)
						if item.logFailure || item.ackFailure || item.usageFailure {
							assert.NotEmpty(t, job.RefundLogPayload, "refund log stays pending until its persistence can be acknowledged")
							var count int64
							require.NoError(t, logDB.Model(&model.Log{}).Where("token_id = ?", token.Id).Count(&count).Error)
							if item.ackFailure || item.usageFailure {
								assert.EqualValues(t, item.logs, count, "both logs commit before the acknowledgement can fail")
							} else {
								assert.Zero(t, count)
							}
							require.NoError(t, db.Model(&model.AsyncImageUsageProjection{}).Where("event_id = ?", "video-submission-preconsume:"+job.TaskId).Count(&count).Error)
							assert.Zero(t, count, "usage delivery and acknowledgement must commit together")
							require.NoError(t, db.Take(&user, user.Id).Error)
							require.NoError(t, db.Take(&token, token.Id).Error)
							assert.Equal(t, initialQuota, user.Quota, "log failure must not undo the completed wallet refund")
							assert.Equal(t, initialQuota, token.RemainQuota)
							if item.logFailure {
								require.NoError(t, logDB.Callback().Create().Remove("video-refund-log-failure"))
							} else if item.ackFailure {
								require.NoError(t, db.Callback().Update().Remove("video-refund-log-ack-failure"))
							} else {
								require.NoError(t, db.Callback().Create().Remove("video-refund-usage-failure"))
							}
							common.LogConsumeEnabled = false
							common.DataExportEnabled, common.NodeName = false, "different-replay-node"
							for range 2 {
								require.NoError(t, model.ReplayAsyncMediaRefundLogs(t.Context(), 10))
							}
							require.NoError(t, db.Take(&job, job.ID).Error)
							assert.Empty(t, job.RefundLogPayload)
						}
						require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, service.DefaultMediaRuntimeConfig()))
						require.NoError(t, db.Take(&job, job.ID).Error)
						assert.Equal(t, "failed", job.Status)
						assert.Equal(t, item.billing, job.BillingStatus, "worker recovery must preserve the confirmed refund result")
						assert.Equal(t, item.quota, job.Quota)
						expectedSubmissions := 1
						if item.recovery {
							expectedSubmissions = 0
						}
						assert.Equal(t, expectedSubmissions, submissions)
						require.NoError(t, db.Take(&user, user.Id).Error)
						require.NoError(t, db.Take(&token, token.Id).Error)
						assert.Equal(t, item.wallet, user.Quota)
						assert.Equal(t, item.token, token.RemainQuota)
						assert.Equal(t, 23+initialQuota-item.token, token.UsedQuota)
						assert.Equal(t, 37, user.UsedQuota, "new audit logs must not change finalized usage counters")
						assert.Equal(t, 3, user.RequestCount, "a preconsume audit is not another request")
						var channelAfter model.Channel
						require.NoError(t, db.Take(&channelAfter, job.ChannelId).Error)
						assert.Equal(t, channelBefore.UsedQuota, channelAfter.UsedQuota)
						var logs []model.Log
						require.NoError(t, logDB.Where("token_id = ?", token.Id).Find(&logs).Error)
						require.Len(t, logs, item.logs, "confirmed rollback delivers each audit entry once")
						var consumed, refunded, consumeCount, refundCount int
						var consumeCreatedAt int64
						for _, log := range logs {
							require.Contains(t, []int{model.LogTypeConsume, model.LogTypeRefund}, log.Type)
							switch log.Type {
							case model.LogTypeConsume:
								consumeCount++
								consumed += log.Quota
								consumeCreatedAt = log.CreatedAt
								assert.Zero(t, log.PromptTokens)
								assert.Zero(t, log.CompletionTokens)
								assert.Zero(t, log.UseTime)
							case model.LogTypeRefund:
								refundCount++
								refunded += log.Quota
							}
							assert.Equal(t, reservedQuota, log.Quota)
							assert.Equal(t, job.Model, log.ModelName)
							assert.Equal(t, job.Group, log.Group)
							assert.Equal(t, job.ChannelId, log.ChannelId)
							assert.Equal(t, c.GetString(common.RequestIdKey), log.RequestId)
							var other map[string]any
							require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
							assert.Equal(t, true, other["is_task"])
							assert.Equal(t, job.TaskId, other["task_id"])
							assert.Equal(t, service.BillingSourceWallet, other["billing_source"])
							assert.NotEmpty(t, other["reason"])
							if log.Type == model.LogTypeConsume && !item.existingConsume {
								assert.Equal(t, "submission_preconsume", other["billing_phase"])
							}
						}
						if item.logs == 2 {
							assert.Equal(t, 1, consumeCount)
							assert.Equal(t, 1, refundCount)
							assert.Equal(t, consumed, refunded, "the completed refund has zero net consumption")
						} else {
							assert.Zero(t, consumeCount)
							assert.Equal(t, item.logs, refundCount)
						}
						var projections []model.AsyncImageUsageProjection
						require.NoError(t, db.Where("event_id = ?", "video-submission-preconsume:"+job.TaskId).Find(&projections).Error)
						projectsUsage := item.logs == 2 && !item.disableDataExport && !item.existingConsume
						expectedUsage, expectedCount := 0, 0
						if projectsUsage {
							require.Len(t, projections, 1, "replaying delivery must leave exactly one usage projection")
							actual := projections[0]
							actual.Id = 0
							assert.Equal(t, model.AsyncImageUsageProjection{EventId: "video-submission-preconsume:" + job.TaskId, UserID: user.Id, Username: user.Username, ModelName: job.Model, CreatedAt: consumeCreatedAt - consumeCreatedAt%3600, UseGroup: job.Group, TokenID: token.Id, ChannelID: job.ChannelId, NodeName: "video-refund-node", Quota: reservedQuota}, actual, "usage keeps the captured billing dimensions without adding request or token counts")
							expectedUsage = reservedQuota
						} else {
							assert.Empty(t, projections, "disabled exports and adopted consumption must not acquire a second usage entry")
						}
						if item.existingConsume {
							expectedUsage, expectedCount = reservedQuota, 1
						}
						recorder := httptest.NewRecorder()
						usageContext, _ := gin.CreateTestContext(recorder)
						usageContext.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/data/?username=%s&start_timestamp=%d&end_timestamp=%d", url.QueryEscape(user.Username), now-3600, time.Now().Unix()+3600), nil)
						GetAllQuotaDates(usageContext)
						require.Equal(t, http.StatusOK, recorder.Code)
						var usageResponse struct {
							Success bool              `json:"success"`
							Data    []model.QuotaData `json:"data"`
						}
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &usageResponse))
						require.True(t, usageResponse.Success)
						var usageQuota, usageCount, usageTokens int
						for _, usage := range usageResponse.Data {
							usageQuota += usage.Quota
							usageCount += usage.Count
							usageTokens += usage.TokenUsed
						}
						assert.Equal(t, expectedUsage, usageQuota, "/api/data includes each newly delivered preconsume exactly once")
						assert.Equal(t, expectedCount, usageCount)
						assert.Zero(t, usageTokens)
						if expectedUsage != 0 {
							assert.Zero(t, usageQuota-refunded, "the API usage-minus-refund formula must net a fully refunded submission to zero")
						}
					})
				}
				t.Run("legacy pending refund does not gain a consume entry", func(t *testing.T) {
					previousConsumeLog := common.LogConsumeEnabled
					common.LogConsumeEnabled = true
					t.Cleanup(func() { common.LogConsumeEnabled = previousConsumeLog })
					var ownerBefore model.User
					var tokenBefore model.Token
					require.NoError(t, db.Take(&ownerBefore, 101).Error)
					require.NoError(t, db.Take(&tokenBefore, 201).Error)
					other := model.NewLogOther()
					other.SetPublic("is_task", true)
					other.SetPublic("task_id", "video-legacy-pending-refund")
					legacyLog := model.Log{UserId: 101, TokenId: 201, ChannelId: 301, ModelName: "legacy-video", Type: model.LogTypeRefund, Quota: reservedQuota, Group: "default", RequestId: "legacy-video-refund-request", CreatedAt: now - 10, Other: other.JSONString()}
					payload, err := common.Marshal(legacyLog)
					require.NoError(t, err)
					job := model.AsyncMediaJob{TaskId: "video-legacy-pending-refund", IdentityHash: "video-legacy-pending-refund", UserId: 101, TokenId: 201, ChannelId: 301, Model: legacyLog.ModelName, Group: "default", Status: "failed", BillingStatus: "refunded", RefundLogPayload: string(payload), CreatedAt: now - 10, ExpiresAt: now + 3600}
					require.NoError(t, db.Create(&job).Error)
					for range 2 {
						require.NoError(t, model.ReplayAsyncMediaRefundLogs(t.Context(), 100))
					}
					var logs []model.Log
					require.NoError(t, logDB.Where("request_id = ?", legacyLog.RequestId).Find(&logs).Error)
					require.Len(t, logs, 1)
					assert.Equal(t, model.LogTypeRefund, logs[0].Type)
					assert.Equal(t, reservedQuota, logs[0].Quota)
					var projectionCount int64
					require.NoError(t, db.Model(&model.AsyncImageUsageProjection{}).Where("event_id = ?", "video-submission-preconsume:"+job.TaskId).Count(&projectionCount).Error)
					assert.Zero(t, projectionCount, "legacy refund-only replay must not backfill usage implicitly")
					require.NoError(t, db.Take(&job, job.ID).Error)
					assert.Empty(t, job.RefundLogPayload)
					var ownerAfter model.User
					var tokenAfter model.Token
					require.NoError(t, db.Take(&ownerAfter, ownerBefore.Id).Error)
					require.NoError(t, db.Take(&tokenAfter, tokenBefore.Id).Error)
					assert.Equal(t, ownerBefore.Quota, ownerAfter.Quota)
					assert.Equal(t, ownerBefore.UsedQuota, ownerAfter.UsedQuota)
					assert.Equal(t, ownerBefore.RequestCount, ownerAfter.RequestCount)
					assert.Equal(t, tokenBefore.RemainQuota, tokenAfter.RemainQuota)
					assert.Equal(t, tokenBefore.UsedQuota, tokenAfter.UsedQuota)
				})
				t.Run("accepted task does not gain a missing submission consume entry", func(t *testing.T) {
					previousConsumeLog := common.LogConsumeEnabled
					common.LogConsumeEnabled = true
					t.Cleanup(func() { common.LogConsumeEnabled = previousConsumeLog })
					job := model.AsyncMediaJob{TaskId: "video-accepted-refund-audit", IdentityHash: "video-accepted-refund-audit", UserId: 101, TokenId: 201, ChannelId: 301, Model: "accepted-video", Group: "default", Status: "submitted", BillingStatus: "reserved", Quota: reservedQuota, CreatedAt: now, ExpiresAt: now + 3600}
					require.NoError(t, db.Create(&job).Error)
					require.NoError(t, db.Create(&model.Task{TaskID: job.TaskId, UserId: job.UserId, ChannelId: job.ChannelId, Platform: "drama", Status: model.TaskStatusSubmitted, Quota: reservedQuota}).Error)
					other := model.NewLogOther()
					other.SetPublic("is_task", true)
					other.SetPublic("task_id", job.TaskId)
					refund := model.RecordTaskBillingLogParams{UserId: job.UserId, TokenId: job.TokenId, ChannelId: job.ChannelId, ModelName: job.Model, LogType: model.LogTypeRefund, Quota: reservedQuota, Group: job.Group, Other: other, RequestId: "accepted-video-refund-request"}
					for range 2 {
						require.NoError(t, model.SaveAsyncMediaSubmissionRefund(t.Context(), job.TaskId, job.UserId, map[string]any{"billing_status": "refunded", "quota": 0}, &refund))
					}
					var logs []model.Log
					require.NoError(t, logDB.Where("request_id = ?", refund.RequestId).Find(&logs).Error)
					require.Len(t, logs, 1)
					assert.Equal(t, model.LogTypeRefund, logs[0].Type)
					assert.Equal(t, reservedQuota, logs[0].Quota)
					var projectionCount int64
					require.NoError(t, db.Model(&model.AsyncImageUsageProjection{}).Where("event_id = ?", "video-submission-preconsume:"+job.TaskId).Count(&projectionCount).Error)
					assert.Zero(t, projectionCount, "accepted tasks keep their existing consume/export path")
				})
			})
			t.Run("video submission errors retain diagnostics without replay", func(t *testing.T) {
				t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
				t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
				previousSubmit := service.SubmitAsyncVideoFunc
				t.Cleanup(func() { service.SubmitAsyncVideoFunc = previousSubmit })
				for _, dispatched := range []bool{true, false} {
					name, status, billing, summary := "before-dispatch", "failed", "not_billable", "视频生成参数不符合上游要求"
					diagnostic := "Invalid parameter: duration; Authorization: Basic cHJpdmF0ZS1jcmVkZW50aWFs; api_key=private-api-canary"
					if dispatched {
						name, status, billing, summary = "after-dispatch", "failed", "unknown", "视频提交结果尚未确认"
						diagnostic = `video submission failed (HTTP 502, code fail_to_fetch_task): {"code":"task_submission_unknown","message":"task submission state is unknown","data":null,"request":{"prompt":"private-request-canary","api_key":"private-api-canary"}}`
					}
					t.Run(name, func(t *testing.T) {
						request := service.AsyncVideoRequest{Body: []byte(`{"model":"video-model","prompt":"private-request-canary"}`), ContentType: "application/json"}
						encoded, err := common.Marshal(request)
						require.NoError(t, err)
						job := model.AsyncMediaJob{TaskId: "video-submit-" + name, IdentityHash: "video-submit-" + name, UserId: 101, TokenId: 201, ChannelId: 301, Provider: "drama", Status: "queued", StorageStatus: "pending", BillingStatus: "pending", CreatedAt: now, ExpiresAt: now + 3600, LeaseToken: "video-submit-lease", LeaseExpiresAt: now + 120}
						job.RequestCipher, err = service.EncryptImagePayload(encoded, "media-request:"+job.TaskId)
						require.NoError(t, err)
						require.NoError(t, db.Create(&job).Error)
						originalCipher := bytes.Clone(job.RequestCipher)
						submissions := 0
						submitErr := errors.New(diagnostic)
						service.SubmitAsyncVideoFunc = func(ctx context.Context, current model.AsyncMediaJob, submitted service.AsyncVideoRequest) error {
							submissions++
							assert.Equal(t, request.Body, submitted.Body)
							if dispatched {
								require.NoError(t, model.UpdateAsyncMediaJob(ctx, current, map[string]any{"dispatched_at": now, "billing_status": "reserved", "quota": 120}))
							}
							return submitErr
						}
						require.ErrorIs(t, service.ProcessAsyncMediaJob(t.Context(), job, service.DefaultMediaRuntimeConfig()), submitErr)
						require.NoError(t, db.Where("id = ?", job.ID).Take(&job).Error)
						assert.Equal(t, status, job.Status)
						assert.Equal(t, billing, job.BillingStatus)
						assert.Zero(t, job.NextAttemptAt)
						assert.Empty(t, job.LeaseToken)
						assert.Zero(t, job.LeaseExpiresAt)
						assert.Equal(t, originalCipher, job.RequestCipher)
						assert.Contains(t, job.ErrorMessage, "处理建议：")
						if dispatched {
							assert.Equal(t, now, job.DispatchedAt)
							assert.Contains(t, job.ErrorMessage, "HTTP 502, code fail_to_fetch_task")
							assert.Contains(t, job.ErrorMessage, "task_submission_unknown")
							originalReason := job.ErrorMessage
							require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, service.DefaultMediaRuntimeConfig()))
							require.NoError(t, db.Where("id = ?", job.ID).Take(&job).Error)
							assert.Equal(t, originalReason, job.ErrorMessage, "lease recovery must retain the original sanitized submission diagnostic")
							assert.Equal(t, "failed", job.Status)
							assert.Equal(t, "unknown", job.BillingStatus)
							assert.Zero(t, job.NextAttemptAt)
							assert.Equal(t, originalCipher, job.RequestCipher)
						}
						assert.Equal(t, 1, submissions, "unknown dispatch must not submit the video again")
						for _, private := range []string{"cHJpdmF0ZS1jcmVkZW50aWFs", "private-api-canary", "private-request-canary"} {
							assert.NotContains(t, job.ErrorMessage, private)
						}
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", job.UserId)
						c.Set("token_id", job.TokenId)
						c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
						c.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+job.TaskId, nil)
						QueryAsyncMedia(c)
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						var view map[string]any
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &view))
						assert.Equal(t, status, view["status"])
						assert.Equal(t, billing, view["billing_status"])
						assert.Contains(t, view["error_summary"], summary)
						assert.NotEmpty(t, view["error_suggestion"])
						if dispatched {
							assert.Contains(t, view["error_detail"], "HTTP 502, code fail_to_fetch_task")
							assert.Contains(t, view["error_detail"], "task_submission_unknown")
						}
						for _, private := range []string{"cHJpdmF0ZS1jcmVkZW50aWFs", "private-api-canary", "private-request-canary"} {
							assert.NotContains(t, recorder.Body.String(), private)
						}
					})
				}
			})

			t.Run("age held quota requires both confirmations", func(t *testing.T) {
				var originalUser model.User
				var originalToken model.Token
				require.NoError(t, db.First(&originalUser, 101).Error)
				require.NoError(t, db.First(&originalToken, 201).Error)
				previousRedis, previousRDB := common.RedisEnabled, common.RDB
				common.RedisEnabled, common.RDB = false, nil
				t.Cleanup(func() {
					common.RedisEnabled, common.RDB = previousRedis, previousRDB
					assert.NoError(t, db.Model(&model.User{}).Where("id = ?", originalUser.Id).Update("quota", originalUser.Quota).Error)
					assert.NoError(t, db.Model(&model.Token{}).Where("id = ?", originalToken.Id).Updates(map[string]any{"remain_quota": originalToken.RemainQuota, "used_quota": originalToken.UsedQuota}).Error)
				})
				for _, batch := range []bool{false, true} {
					id := fmt.Sprintf("asyncimg_age_held_quota_%t", batch)
					held := model.AsyncImageTask{TaskId: id, UserId: 101, TokenId: 201, Status: model.ImageTaskFailed, BillingStatus: "reserved", Version: 1, ErrorCode: "task_age_exceeded", PublicErrorCode: 608, ReconciliationStatus: "quota_unconfirmed", CreatedAt: now - model.AsyncMediaMaxTaskAgeSeconds - 60, FinishedAt: now}
					bill := model.AsyncImageBill{TaskId: id, BillingRequestId: "age-held:" + id, UserId: 101, TokenId: 201, Status: "fixed", FundingSource: "wallet", ReservedAt: held.CreatedAt, ReservedQuota: 100, ReservedTokenQuota: 100, Quota: 100, CreatedAt: held.CreatedAt}
					require.NoError(t, db.Model(&model.User{}).Where("id = ?", originalUser.Id).Update("quota", 900).Error)
					require.NoError(t, db.Model(&model.Token{}).Where("id = ?", originalToken.Id).Updates(map[string]any{"remain_quota": 900, "used_quota": 100}).Error)
					require.NoError(t, db.Create(&held).Error)
					require.NoError(t, db.Create(&bill).Error)
					for _, step := range []struct {
						name            string
						upstreamChecked bool
						quotaReconciled bool
						wantStatus      int
						wantBatchStatus string
						completed       bool
					}{
						{name: "quota confirmation missing", upstreamChecked: true, wantStatus: http.StatusBadRequest, wantBatchStatus: "failed"},
						{name: "upstream confirmation missing", quotaReconciled: true, wantStatus: http.StatusConflict, wantBatchStatus: "failed"},
						{name: "both confirmed", upstreamChecked: true, quotaReconciled: true, wantStatus: http.StatusOK, wantBatchStatus: "terminated", completed: true},
						{name: "repeated confirmation", upstreamChecked: true, quotaReconciled: true, wantStatus: http.StatusConflict, wantBatchStatus: "skipped", completed: true},
					} {
						body := map[string]any{"confirm_upstream_checked": step.upstreamChecked, "confirm_quota_reconciled": step.quotaReconciled}
						path := "/api/admin/async-image-tasks/" + id + "/terminate"
						if batch {
							body["task_ids"], path = []string{id}, "/api/admin/async-image-tasks/batch-terminate"
						}
						encoded, err := common.Marshal(body)
						require.NoError(t, err)
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Params = gin.Params{{Key: "task_id", Value: id}}
						c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encoded))
						if batch {
							BatchTerminateImageTasks(c)
							require.Equal(t, http.StatusOK, recorder.Code, step.name+": "+recorder.Body.String())
							var response struct {
								Data struct {
									Items []struct{ Status string }
								}
							}
							require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
							require.Len(t, response.Data.Items, 1)
							assert.Equal(t, step.wantBatchStatus, response.Data.Items[0].Status, step.name)
						} else {
							ManageImageTask(c, "terminate")
							assert.Equal(t, step.wantStatus, recorder.Code, step.name+": "+recorder.Body.String())
						}
						if !step.quotaReconciled {
							assert.Contains(t, recorder.Body.String(), "Confirm the quota reservation has been reconciled before resuming billing")
						}
						var saved model.AsyncImageTask
						var savedBill model.AsyncImageBill
						var user model.User
						var token model.Token
						require.NoError(t, db.Where("task_id = ?", id).Take(&saved).Error)
						require.NoError(t, db.Where("task_id = ?", id).Take(&savedBill).Error)
						require.NoError(t, db.First(&user, 101).Error)
						require.NoError(t, db.First(&token, 201).Error)
						view := imageTaskDTO(saved, true)
						assert.Equal(t, !step.completed, view["can_terminate"], step.name)
						assert.Equal(t, !step.completed, view["termination_requires_reconciliation"], step.name)
						assert.Equal(t, !step.completed, view["termination_requires_quota_reconciliation"], step.name)
						var refunds int64
						require.NoError(t, db.Model(&model.AsyncImageEvent{}).Where("task_id = ? AND event_type = ?", id, "reservation_refunded").Count(&refunds).Error)
						if step.completed {
							assert.Equal(t, "refunded", savedBill.Status)
							assert.Equal(t, "refunded", saved.ReconciliationStatus)
							assert.Equal(t, 1000, user.Quota)
							assert.Equal(t, 1000, token.RemainQuota)
							assert.Zero(t, token.UsedQuota)
							assert.EqualValues(t, 1, refunds)
						} else {
							assert.Equal(t, held, saved, "missing either confirmation must leave the held task unchanged")
							assert.Equal(t, "fixed", savedBill.Status)
							assert.Equal(t, 900, user.Quota)
							assert.Equal(t, 900, token.RemainQuota)
							assert.Equal(t, 100, token.UsedQuota)
							assert.Zero(t, refunds)
						}
					}
				}
			})
			t.Run("completed expired videos and successful images remain protected", func(t *testing.T) {
				for _, item := range []struct {
					name      string
					video     bool
					succeeded bool
				}{
					{name: "image expired"},
					{name: "image success", succeeded: true},
					{name: "video expired", video: true},
					{name: "video success expired", video: true, succeeded: true},
				} {
					t.Run(item.name, func(t *testing.T) {
						id := "age-end-" + strings.ReplaceAll(item.name, " ", "-")
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Params = gin.Params{{Key: "task_id", Value: id}}
						c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+id+"/terminate", strings.NewReader(`{}`))
						if !item.video {
							id = "asyncimg_" + id
							status := model.ImageTaskExpired
							if item.succeeded {
								status = model.ImageTaskSucceeded
							}
							imageTask := model.AsyncImageTask{TaskId: id, UserId: 101, TokenId: 201, Status: status, BillingStatus: "refunded", Version: 1, CreatedAt: now - model.AsyncMediaMaxTaskAgeSeconds - 60, ExpiresAt: now - 1}
							require.NoError(t, db.Create(&imageTask).Error)
							if !item.succeeded {
								require.NoError(t, db.Create(&model.AsyncImageBill{TaskId: id, UserId: 101, TokenId: 201, Status: "refunded", Fingerprint: id, FundingSource: "wallet", ReservedAt: now - model.AsyncMediaMaxTaskAgeSeconds - 60, ReservedQuota: 10}).Error)
							}
							c.Params[0].Value = id
							view := imageTaskDTO(imageTask, true)
							assert.Equal(t, !item.succeeded, view["can_terminate"])
							assert.Equal(t, false, view["termination_requires_reconciliation"])
							ManageImageTask(c, "terminate")
							var saved model.AsyncImageTask
							require.NoError(t, db.Where("task_id = ?", id).Take(&saved).Error)
							if item.succeeded {
								assert.Equal(t, http.StatusConflict, recorder.Code)
								assert.Equal(t, imageTask, saved)
							} else {
								assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								assert.Equal(t, model.ImageTaskFailed, saved.Status)
								assert.Equal(t, "task_age_exceeded", saved.ErrorCode)
								assert.Equal(t, "refunded", saved.BillingStatus)
							}
							return
						}
						billing := "refunded"
						var nativeStatus model.TaskStatus = model.TaskStatusFailure
						if item.succeeded {
							billing, nativeStatus = "settled", model.TaskStatusSuccess
						}
						job := model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: 101, TokenId: 201, Provider: "drama", Status: "expired", StorageStatus: "expired", BillingStatus: billing, CreatedAt: now - model.AsyncMediaMaxTaskAgeSeconds - 60, ExpiresAt: now - 1, AttemptGeneration: 1}
						native := model.Task{TaskID: id, UserId: 101, Status: nativeStatus, AttemptGeneration: 1, PrivateData: model.TaskPrivateData{AsyncMedia: true, TokenId: 201}}
						require.NoError(t, db.Create(&job).Error)
						require.NoError(t, db.Create(&native).Error)
						view, _, err := videoJobView(c, job, true, false)
						require.NoError(t, err)
						expectedStatus := "failed"
						if item.succeeded {
							expectedStatus = "succeeded"
						}
						assert.Equal(t, expectedStatus, view["status"])
						assert.Equal(t, item.succeeded, view["result_expired"])
						assert.Equal(t, false, view["can_terminate"])
						c.Request = httptest.NewRequest(http.MethodPost, c.Request.URL.String(), strings.NewReader(`{"confirm_upstream_checked":true}`))
						ManageMediaTask(c, true, "terminate")
						var saved model.AsyncMediaJob
						require.NoError(t, db.Where("id = ?", job.ID).Take(&saved).Error)
						assert.Equal(t, http.StatusConflict, recorder.Code, recorder.Body.String())
						assert.Equal(t, job, saved)
						var savedNative model.Task
						require.NoError(t, db.Where("id = ?", native.ID).Take(&savedNative).Error)
						assert.Equal(t, native, savedNative)
					})
				}
			})
			t.Run("pre-dispatch quota failure closes only proven uncharged tasks", func(t *testing.T) {
				t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
				t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
				for index, tc := range []struct {
					name, wantBilling                string
					tokenCold, redisError            bool
					rollbackFailure, rollbackNoMatch bool
					wantTokenQuota                   int
				}{
					{name: "wallet cache miss", wantBilling: "not_billable", wantTokenQuota: 1000},
					{name: "token cache miss", wantBilling: "not_billable", tokenCold: true, wantTokenQuota: 1000},
					{name: "wallet cache error", wantBilling: "unknown", redisError: true, wantTokenQuota: 1000},
					{name: "token rollback fails", wantBilling: "failed", rollbackFailure: true, wantTokenQuota: 900},
					{name: "token rollback matches no row", wantBilling: "failed", rollbackNoMatch: true, wantTokenQuota: 900},
				} {
					t.Run(tc.name, func(t *testing.T) {
						redisServer := miniredis.RunT(t)
						client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
						previousRedis, previousClient, previousBatch := common.RedisEnabled, common.RDB, common.BatchUpdateEnabled
						previousSubmit := service.SubmitAsyncVideoFunc
						common.RedisEnabled, common.RDB, common.BatchUpdateEnabled = true, client, true
						t.Cleanup(func() {
							common.RedisEnabled, common.RDB, common.BatchUpdateEnabled = previousRedis, previousClient, previousBatch
							service.SubmitAsyncVideoFunc = previousSubmit
							assert.NoError(t, client.Close())
						})

						id := "pre-dispatch-" + strings.ReplaceAll(tc.name, " ", "-")
						accountName := fmt.Sprintf("video-cache-%d", index)
						user := model.User{Username: accountName, AffCode: accountName, Quota: 1000}
						require.NoError(t, db.Create(&user).Error)
						token := model.Token{UserId: user.Id, Key: id, RemainQuota: 1000, UnlimitedQuota: !tc.tokenCold}
						require.NoError(t, db.Create(&token).Error)
						_, err := model.GetUserCache(user.Id)
						require.NoError(t, err)
						job := model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: user.Id, TokenId: token.Id, ChannelId: 301, Status: "queued", BillingStatus: "pending", StorageStatus: "pending", CreatedAt: now, ExpiresAt: now + 3600, LeaseToken: id, LeaseExpiresAt: now + 120}
						job.RequestCipher, err = service.EncryptImagePayload([]byte(`{}`), "media-request:"+id)
						require.NoError(t, err)
						require.NoError(t, db.Create(&job).Error)

						// Evict the wallet after the quota read and before its reservation.
						// The first token update is the debit and the second is compensation.
						const callback = "test:video-pre-dispatch-cache"
						if !tc.tokenCold {
							tokenWrites := 0
							require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
								if tx.Statement.Table != "tokens" {
									return
								}
								tokenWrites++
								if tokenWrites == 1 {
									key := fmt.Sprintf("user:%d", user.Id)
									redisServer.Del(key)
									if tc.redisError {
										assert.NoError(t, redisServer.Set(key, "unexpected cache type"))
									}
								}
								if tokenWrites == 2 && tc.rollbackFailure {
									tx.AddError(errors.New("token refund write failed"))
								}
								if tokenWrites == 2 && tc.rollbackNoMatch {
									tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Eq{Column: "id", Value: 0}}})
								}
							}))
							t.Cleanup(func() { assert.NoError(t, db.Callback().Update().Remove(callback)) })
						}

						upstreamCalled := false
						service.SubmitAsyncVideoFunc = func(ctx context.Context, job model.AsyncMediaJob, _ service.AsyncVideoRequest) error {
							require.NoError(t, model.UpdateAsyncMediaJob(ctx, job, map[string]any{"billing_status": "reserving"}))
							c := taskSubmissionTestContext()
							c.Request = c.Request.WithContext(ctx)
							c.Set("async_media_execution", true)
							c.Set("async_media_execution_lease_token", job.LeaseToken)
							info := &relaycommon.RelayInfo{UserId: user.Id, TokenId: token.Id, TokenKey: token.Key, TokenUnlimited: token.UnlimitedQuota, TaskRelayInfo: &relaycommon.TaskRelayInfo{PublicTaskID: job.TaskId}}
							info.UserSetting.BillingPreference = "wallet_only"
							if apiErr := service.PreConsumeDurableTaskBilling(c, 100, info); apiErr != nil {
								return apiErr.Err
							}
							upstreamCalled = true
							return nil
						}
						require.Error(t, service.ProcessAsyncMediaJob(t.Context(), job, service.DefaultMediaRuntimeConfig()))
						assert.False(t, upstreamCalled)
						require.NoError(t, db.Take(&job, job.ID).Error)
						assert.Equal(t, "failed", job.Status)
						assert.Equal(t, tc.wantBilling, job.BillingStatus)
						assert.Zero(t, job.Quota)
						assert.Zero(t, job.DispatchedAt)
						require.NoError(t, db.Take(&user, user.Id).Error)
						require.NoError(t, db.Take(&token, token.Id).Error)
						assert.Equal(t, 1000, user.Quota)
						assert.Equal(t, tc.wantTokenQuota, token.RemainQuota)
						assert.Equal(t, 1000-tc.wantTokenQuota, token.UsedQuota)
						var logs int64
						require.NoError(t, logDB.Model(&model.Log{}).Where("user_id = ? AND type IN ?", user.Id, []int{model.LogTypeConsume, model.LogTypeRefund}).Count(&logs).Error)
						assert.Zero(t, logs)
					})
				}
			})
			t.Run("termination preserves unconfirmed submission funding", func(t *testing.T) {
				for _, tc := range []struct {
					billing    string
					dispatched bool
				}{
					{billing: "pending"}, {billing: "pending", dispatched: true},
					{billing: "not_billable"}, {billing: "refunded"}, {billing: "reserving"},
					{billing: "reserved"}, {billing: "unknown"}, {billing: "settled"}, {billing: "failed"},
				} {
					t.Run(fmt.Sprintf("%s dispatched=%t", tc.billing, tc.dispatched), func(t *testing.T) {
						billing := tc.billing
						id := "orphan-termination-" + billing
						if tc.dispatched {
							id += "-dispatched"
						}
						job := model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: 101, TokenId: 201, ChannelId: 301, Status: "submitting", BillingStatus: billing, RequestCipher: []byte("reservation-reconciliation-evidence"), CreatedAt: now, ExpiresAt: now + 3600, LeaseToken: "active-submission", LeaseExpiresAt: now + 120}
						if tc.dispatched {
							job.DispatchedAt = now
						}
						require.NoError(t, db.Create(&job).Error)
						err := service.TerminateAsyncMediaTask(t.Context(), job)
						var saved model.AsyncMediaJob
						require.NoError(t, db.Take(&saved, job.ID).Error)
						if tc.dispatched || billing != "pending" && billing != "not_billable" && billing != "refunded" {
							require.Error(t, err)
							assert.Equal(t, job, saved, "uncertain funding must remain available for reconciliation")
							return
						}
						require.NoError(t, err)
						assert.Equal(t, "failed", saved.Status)
						assert.Empty(t, saved.RequestCipher)
						assert.Empty(t, saved.LeaseToken)
						assert.Greater(t, saved.AttemptGeneration, job.AttemptGeneration)
						assert.ErrorIs(t, model.UpdateAsyncMediaJob(t.Context(), job, map[string]any{"billing_status": "reserving"}), model.ErrImageConflict)
					})
				}
			})
			t.Run("administrator ends zero-charge videos using billing evidence", func(t *testing.T) {
				for _, tc := range []struct {
					name                 string
					accounted            bool
					jobQuota, wantStatus int
				}{
					{name: "confirmed zero with removed billing accounts", accounted: true, wantStatus: http.StatusOK},
					{name: "zero without accounting proof", wantStatus: http.StatusConflict},
					{name: "zero with outstanding job quota", accounted: true, jobQuota: 100, wantStatus: http.StatusConflict},
				} {
					t.Run(tc.name, func(t *testing.T) {
						id := "zero-end-" + strings.ReplaceAll(tc.name, " ", "-")
						job := model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: 999901, TokenId: 999902, ChannelId: 301, Status: "execution_unknown", BillingStatus: "unknown", Quota: tc.jobQuota, CreatedAt: now, ExpiresAt: now + 3600, DispatchedAt: now}
						task := model.Task{TaskID: id, UserId: job.UserId, ChannelId: job.ChannelId, Status: model.TaskStatusUnknown, PrivateData: model.TaskPrivateData{AsyncMedia: true, DurableBilling: true, SubmitAccountingRecorded: tc.accounted, TokenId: job.TokenId}}
						require.NoError(t, db.Create(&job).Error)
						require.NoError(t, db.Create(&task).Error)
						for range 2 {
							recorder := httptest.NewRecorder()
							c, _ := gin.CreateTestContext(recorder)
							c.Params = gin.Params{{Key: "task_id", Value: id}}
							c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+id+"/terminate", strings.NewReader(`{"confirm_upstream_checked":true}`))
							ManageMediaTask(c, true, "terminate")
							require.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
						}
						var saved model.AsyncMediaJob
						require.NoError(t, db.Take(&saved, job.ID).Error)
						if tc.wantStatus == http.StatusConflict {
							assert.Equal(t, job, saved)
							return
						}
						assert.Equal(t, "not_billable", saved.BillingStatus)
						assert.Equal(t, "failed", saved.Status)
						require.NoError(t, db.Take(&task, task.ID).Error)
						assert.EqualValues(t, model.TaskStatusFailure, task.Status)
						assert.Nil(t, task.PrivateData.RefundedQuota)
						var refunds int64
						require.NoError(t, logDB.Model(&model.Log{}).Where("user_id = ? AND type = ?", job.UserId, model.LogTypeRefund).Count(&refunds).Error)
						assert.Zero(t, refunds)
					})
				}
			})
			t.Run("administrator terminates unresolved videos and protects completed tasks", func(t *testing.T) {
				t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
				t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=")
				previousRedis, previousBatch, previousLog := common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled
				common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = false, false, true
				t.Cleanup(func() {
					common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = previousRedis, previousBatch, previousLog
				})
				for caseIndex, tc := range []struct {
					name, status, storage, billing string
					nativeStatus                   model.TaskStatus
					leased, output, refunded       bool
					subscription, reset            bool
					refundFailure, logFailure      bool
					aged                           bool
					originalReservation            int
					protected, refundMarker        bool
					reconciliationConflict         bool
				}{
					{name: "queued", status: "queued", nativeStatus: model.TaskStatusQueued},
					{name: "submitting with live lease", status: "submitting", nativeStatus: model.TaskStatusSubmitted, leased: true},
					{name: "processing with live lease", status: "submitted", nativeStatus: model.TaskStatusInProgress, leased: true},
					{name: "age limit refund", status: "submitted", nativeStatus: model.TaskStatusFailure, aged: true},
					{name: "reconciling output", status: "reconciling", nativeStatus: model.TaskStatusInProgress, output: true},
					{name: "unknown", status: "execution_unknown", nativeStatus: model.TaskStatusUnknown, billing: "unknown"},
					{name: "saving", status: "submitted", nativeStatus: model.TaskStatusSuccess, storage: "saving", output: true, protected: true},
					{name: "storage failed", status: "submitted", nativeStatus: model.TaskStatusSuccess, storage: "failed", output: true, protected: true},
					{name: "billing failed", status: "submitted", nativeStatus: model.TaskStatusSuccess, billing: "failed", output: true, protected: true},
					{name: "succeeded", status: "succeeded", nativeStatus: model.TaskStatusSuccess, storage: "upstream", billing: "settled", output: true, protected: true},
					{name: "succeeded after partial settlement", status: "succeeded", nativeStatus: model.TaskStatusSuccess, billing: "settled", output: true, originalReservation: 250, protected: true},
					{name: "expired success", status: "expired", nativeStatus: model.TaskStatusSuccess, storage: "expired", billing: "settled", output: true, protected: true},
					{name: "failed projection with native success", status: "failed", nativeStatus: model.TaskStatusSuccess, billing: "failed", output: true, protected: true},
					{name: "success projection before native status", status: "succeeded", nativeStatus: model.TaskStatusInProgress, billing: "settled", output: true, protected: true},
					{name: "expired pending", status: "expired", nativeStatus: model.TaskStatusUnknown, storage: "expired"},
					{name: "failed charged", status: "failed", nativeStatus: model.TaskStatusFailure},
					{name: "failed refunded", status: "failed", nativeStatus: model.TaskStatusFailure, billing: "refunded", refunded: true, protected: true},
					{name: "failed not billable", status: "failed", nativeStatus: model.TaskStatusFailure, billing: "not_billable", refunded: true, protected: true},
					{name: "refunded job with stale native quota", status: "failed", nativeStatus: model.TaskStatusInProgress, billing: "refunded", protected: true},
					{name: "refunded active job with stale native quota", status: "submitted", nativeStatus: model.TaskStatusInProgress, billing: "refunded", reconciliationConflict: true},
					{name: "not billable active job with stale native quota", status: "submitted", nativeStatus: model.TaskStatusInProgress, billing: "not_billable", reconciliationConflict: true},
					{name: "refunded native with stale job status", status: "submitted", nativeStatus: model.TaskStatusFailure, billing: "reserved", refunded: true, refundMarker: true, protected: true},
					{name: "legacy failed refund without marker", status: "submitted", nativeStatus: model.TaskStatusFailure, billing: "reserved", refunded: true, protected: true},
					{name: "failed unknown zero quota", status: "failed", nativeStatus: model.TaskStatusFailure, billing: "unknown", refunded: true},
					{name: "failed accounting zero quota", status: "failed", nativeStatus: model.TaskStatusFailure, billing: "failed", refunded: true},
					{name: "subscription", status: "submitted", nativeStatus: model.TaskStatusInProgress, subscription: true},
					{name: "subscription reset", status: "submitted", nativeStatus: model.TaskStatusInProgress, subscription: true, reset: true},
					{name: "refund rollback", status: "submitted", nativeStatus: model.TaskStatusInProgress, refundFailure: true},
					{name: "refund log replay", status: "submitted", nativeStatus: model.TaskStatusInProgress, logFailure: true},
				} {
					t.Run(tc.name, func(t *testing.T) {
						id := "all-state-" + strings.ReplaceAll(tc.name, " ", "-")
						quota := 100
						if tc.refunded {
							quota = 0
						}
						user := model.User{Username: fmt.Sprintf("video-end-%d", caseIndex), AffCode: fmt.Sprintf("video-end-%d", caseIndex), Quota: 1000 - quota, UsedQuota: quota, RequestCount: 1}
						require.NoError(t, db.Create(&user).Error)
						token := model.Token{UserId: user.Id, Key: id, RemainQuota: 1000 - quota, UsedQuota: quota}
						require.NoError(t, db.Create(&token).Error)
						channel := model.Channel{Name: id, UsedQuota: int64(quota)}
						require.NoError(t, db.Create(&channel).Error)
						job := model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Provider: "drama", Model: "video-model", Status: tc.status, StorageStatus: tc.storage, BillingStatus: tc.billing, Quota: quota, AttemptGeneration: 1, CreatedAt: now, ExpiresAt: now + 3600, RequestCipher: []byte("private-request"), ChannelCipher: []byte("private-channel")}
						if tc.originalReservation > 0 {
							job.Quota = tc.originalReservation
						}
						if job.StorageStatus == "" {
							job.StorageStatus = "pending"
						}
						if job.BillingStatus == "" {
							job.BillingStatus = "reserved"
						}
						if tc.leased {
							job.LeaseToken, job.LeaseExpiresAt = "live-worker", now+3600
						}
						if tc.status == "expired" {
							job.ExpiresAt = now - 1
						}
						native := model.Task{TaskID: id, UserId: user.Id, ChannelId: channel.Id, Platform: "drama", Status: tc.nativeStatus, Quota: quota, AttemptGeneration: 1, SubmitTime: now, PrivateData: model.TaskPrivateData{TokenId: token.Id, AsyncMedia: true, DurableBilling: true, SubmitAccountingRecorded: true, BillingSource: "wallet", UpstreamTaskID: "upstream-" + id}}
						showFailedRequest := tc.name == "processing with live lease" || tc.aged
						if showFailedRequest || tc.name == "failed refunded" {
							job.Model = ""
							native.Properties = model.Properties{OriginModelName: "public-video-alias", UpstreamModelName: "private-video-target"}
						}
						if showFailedRequest {
							request := service.AsyncVideoRequest{
								Body:        []byte(`{"model":"public-video-alias","seconds":8,"resolution":"720p","seed":0,"authorization":"request-secret-canary"}`),
								ContentType: "application/json",
								Channel:     model.Channel{Key: "channel-credential-canary"},
							}
							plain, err := common.Marshal(request)
							require.NoError(t, err)
							job.RequestCipher, err = service.EncryptImagePayload(plain, "media-request:"+id)
							require.NoError(t, err)
						}
						if tc.aged {
							job.CreatedAt -= model.AsyncMediaMaxTaskAgeSeconds + 60
							native.PrivateData.VideoTerminalConfirmed = true
						}
						var subscription model.UserSubscription
						if tc.subscription {
							period := now - 100
							subscription = model.UserSubscription{UserId: user.Id, AmountTotal: 1000, AmountUsed: 100, StartTime: period, LastResetTime: period, EndTime: now + 3600, Status: "active"}
							require.NoError(t, db.Create(&subscription).Error)
							native.PrivateData.BillingSource, native.PrivateData.SubscriptionId, native.PrivateData.SubscriptionPeriodStart = "subscription", subscription.Id, &period
							if tc.reset {
								require.NoError(t, db.Model(&subscription).Updates(map[string]any{"last_reset_time": now, "amount_used": 40}).Error)
							}
						}
						if tc.output {
							native.PrivateData.ResultURL = "https://cdn.example/video.mp4"
							native.PrivateData.MediaRetryFact = &mediaretry.Fact{HasOutput: true}
						}
						if tc.refundMarker {
							native.PrivateData.RefundedQuota = common.GetPointer(100)
						}
						require.NoError(t, db.Create(&job).Error)
						require.NoError(t, db.Create(&native).Error)
						stale := native
						if tc.protected || tc.reconciliationConflict {
							recorder := httptest.NewRecorder()
							c, _ := gin.CreateTestContext(recorder)
							c.Params = gin.Params{{Key: "task_id", Value: id}}
							c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+id+"/terminate", strings.NewReader(`{"confirm_upstream_checked":true}`))
							view, _, err := videoJobView(c, job, true, true)
							require.NoError(t, err)
							assert.Equal(t, !tc.protected, view["can_terminate"])
							if tc.name == "failed refunded" {
								assert.Equal(t, "public-video-alias", view["model"], "older refunds can fall back to the original public model")
								assert.Nil(t, view["request_parameters"], "missing historical requests must not be fabricated")
							}
							ManageMediaTask(c, true, "terminate")
							assert.Equal(t, http.StatusConflict, recorder.Code, recorder.Body.String())
							var after model.Task
							var afterJob model.AsyncMediaJob
							require.NoError(t, db.Take(&after, native.ID).Error)
							require.NoError(t, db.Take(&afterJob, job.ID).Error)
							assert.Equal(t, native, after, "completed task and its output must remain unchanged")
							assert.Equal(t, job, afterJob, "completed task payloads and financial evidence must remain unchanged")
							require.NoError(t, db.Take(&user, user.Id).Error)
							require.NoError(t, db.Take(&token, token.Id).Error)
							require.NoError(t, db.Take(&channel, channel.Id).Error)
							assert.Equal(t, 1000-quota, user.Quota)
							assert.Equal(t, quota, user.UsedQuota)
							assert.Equal(t, 1000-quota, token.RemainQuota)
							assert.Equal(t, quota, token.UsedQuota)
							assert.EqualValues(t, quota, channel.UsedQuota)
							var refunds int64
							require.NoError(t, logDB.Model(&model.Log{}).Where("user_id = ? AND type = ?", user.Id, model.LogTypeRefund).Count(&refunds).Error)
							assert.Zero(t, refunds)
							return
						}
						if tc.refundFailure {
							require.NoError(t, db.Model(&token).Update("used_quota", 0).Error)
							require.Error(t, service.TerminateAsyncMediaTask(t.Context(), job))
							var after model.Task
							require.NoError(t, db.Take(&after, native.ID).Error)
							assert.Equal(t, stale.Status, after.Status)
							assert.Equal(t, quota, after.Quota)
							require.NoError(t, db.Take(&user, user.Id).Error)
							assert.Equal(t, 900, user.Quota, "failed token refund rolls the wallet back")
							require.NoError(t, db.Model(&token).Update("used_quota", quota).Error)
						}
						if tc.logFailure {
							const callback = "test:termination_log_unavailable"
							require.NoError(t, logDB.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
								tx.AddError(errors.New("log database unavailable"))
							}))
							require.Error(t, service.TerminateAsyncMediaTask(t.Context(), job))
							require.NoError(t, logDB.Callback().Create().Remove(callback))
							require.NoError(t, db.Take(&job, job.ID).Error)
							assert.Equal(t, "refunded", job.BillingStatus)
							assert.NotEmpty(t, job.RefundLogPayload)
							require.NoError(t, model.ReplayAsyncMediaRefundLogs(t.Context(), 100))
						}
						if tc.aged {
							require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, service.DefaultMediaRuntimeConfig()))
							require.NoError(t, db.Take(&job, job.ID).Error)
							assert.Equal(t, "age_limit_complete", job.ReferenceRecoveryStage)
						} else {
							for range 2 {
								recorder := httptest.NewRecorder()
								c, _ := gin.CreateTestContext(recorder)
								c.Params = gin.Params{{Key: "task_id", Value: id}}
								c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+id+"/terminate", strings.NewReader(`{"confirm_upstream_checked":true}`))
								view, _, err := videoJobView(c, job, true, false)
								require.NoError(t, err)
								assert.Equal(t, job.ReferenceRecoveryStage != model.AsyncMediaAdminTerminatedStage, view["can_terminate"])
								ManageMediaTask(c, true, "terminate")
								require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								require.NoError(t, db.Take(&job, job.ID).Error)
							}
						}
						require.NoError(t, db.Take(&native, native.ID).Error)
						assert.EqualValues(t, model.TaskStatusFailure, native.Status)
						assert.Zero(t, native.Quota)
						assert.Empty(t, native.PrivateData.ResultURL)
						assert.Greater(t, native.AttemptGeneration, stale.AttemptGeneration)
						assert.Equal(t, "failed", job.Status)
						expectedBilling := "refunded"
						if quota == 0 {
							expectedBilling = "not_billable"
						}
						assert.Equal(t, expectedBilling, job.BillingStatus)
						assert.Zero(t, job.Quota)
						if showFailedRequest {
							plain, err := service.DecryptImagePayload(job.RequestCipher, "media-request:"+id)
							require.NoError(t, err)
							var snapshot map[string]any
							require.NoError(t, common.Unmarshal(plain, &snapshot))
							assert.Len(t, snapshot, 1)
							assert.Contains(t, snapshot, "request_details")
							submittedDate := time.Unix(job.CreatedAt, 0).UTC().Format(time.DateOnly)
							for _, list := range []bool{true, false} {
								recorder := httptest.NewRecorder()
								c, _ := gin.CreateTestContext(recorder)
								c.Params = gin.Params{{Key: "task_id", Value: id}}
								c.Request = httptest.NewRequest(http.MethodGet, "/?task_id="+id+"&timezone=UTC&start_date="+submittedDate+"&end_date="+submittedDate, nil)
								if list {
									ListMediaTasks(c, true)
									assert.NotContains(t, recorder.Body.String(), "request_parameters")
								} else {
									GetMediaTask(c, true)
									assert.Contains(t, recorder.Body.String(), `"request_parameters":{`)
									assert.Contains(t, recorder.Body.String(), `"authorization":"[redacted]"`)
									assert.Contains(t, recorder.Body.String(), `"seed":0`)
								}
								require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
								assert.Contains(t, recorder.Body.String(), `"model":"public-video-alias"`)
								assert.Contains(t, recorder.Body.String(), `"requested_seconds":8`)
								assert.Contains(t, recorder.Body.String(), `"requested_resolution":"720p"`)
								for _, private := range []string{"request-secret-canary", "channel-credential-canary", "private-video-target"} {
									assert.NotContains(t, recorder.Body.String(), private)
								}
							}
						} else {
							assert.Empty(t, job.RequestCipher)
						}
						assert.Empty(t, job.ChannelCipher)
						assert.Empty(t, job.LeaseToken)
						assert.Zero(t, job.LeaseExpiresAt)
						require.NoError(t, db.Take(&user, user.Id).Error)
						require.NoError(t, db.Take(&token, token.Id).Error)
						require.NoError(t, db.Take(&channel, channel.Id).Error)
						wallet := 1000
						if tc.subscription {
							wallet = 900
							require.NoError(t, db.Take(&subscription, subscription.Id).Error)
							used := int64(0)
							if tc.reset {
								used = 40
							}
							assert.Equal(t, used, subscription.AmountUsed)
						}
						assert.Equal(t, wallet, user.Quota)
						assert.Zero(t, user.UsedQuota)
						assert.Equal(t, 1, user.RequestCount)
						assert.Equal(t, 1000, token.RemainQuota)
						assert.Zero(t, token.UsedQuota)
						assert.Zero(t, channel.UsedQuota)
						var refunds []model.Log
						require.NoError(t, logDB.Where("user_id = ? AND type = ?", user.Id, model.LogTypeRefund).Find(&refunds).Error)
						if quota > 0 {
							require.Len(t, refunds, 1)
							assert.Equal(t, quota, refunds[0].Quota)
						} else {
							assert.Empty(t, refunds)
						}
						stale.Status = model.TaskStatusSuccess
						won, err := stale.UpdateWithStatus(tc.nativeStatus)
						require.NoError(t, err)
						assert.False(t, won, "late worker cannot overwrite the administrator termination")
						assert.ErrorIs(t, model.UpdateAsyncMediaJob(t.Context(), model.AsyncMediaJob{ID: job.ID, LeaseToken: "live-worker", AttemptGeneration: 1}, map[string]any{"status": "submitted"}), model.ErrImageConflict)
					})
				}
			})
			t.Run("completed videos without native tasks cannot be terminated", func(t *testing.T) {
				for _, status := range []string{"succeeded", "failed"} {
					id := "completed-orphan-" + status
					billing := "settled"
					if status == "failed" {
						billing = "refunded"
					}
					job := model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: 101, TokenId: 201, Status: status, BillingStatus: billing, RequestCipher: []byte("preserved-payload"), CreatedAt: now, ExpiresAt: now + 3600}
					require.NoError(t, db.Create(&job).Error)
					view, _, err := videoJobView(taskSubmissionTestContext(), job, true, true)
					require.NoError(t, err)
					assert.Equal(t, false, view["can_terminate"])
					assert.ErrorIs(t, service.TerminateAsyncMediaTask(t.Context(), job), model.ErrImageConflict)
					var after model.AsyncMediaJob
					require.NoError(t, db.Take(&after, job.ID).Error)
					assert.Equal(t, job, after)
				}
			})
			t.Run("video completion wins before termination acquires its locks", func(t *testing.T) {
				for _, completed := range []string{"native", "job"} {
					t.Run(completed, func(t *testing.T) {
						id := "completion-before-termination-" + completed
						user := model.User{Username: "complete-" + completed, AffCode: "complete-" + completed, Quota: 900, UsedQuota: 100, RequestCount: 1}
						require.NoError(t, db.Create(&user).Error)
						token := model.Token{UserId: user.Id, Key: id, RemainQuota: 900, UsedQuota: 100}
						require.NoError(t, db.Create(&token).Error)
						channel := model.Channel{Name: id, UsedQuota: 100}
						require.NoError(t, db.Create(&channel).Error)
						job := model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Status: "submitted", BillingStatus: "reserved", StorageStatus: "pending", Quota: 100, AttemptGeneration: 1, RequestCipher: []byte("preserved-request"), CreatedAt: now, ExpiresAt: now + 3600}
						native := model.Task{TaskID: id, UserId: user.Id, ChannelId: channel.Id, Status: model.TaskStatusInProgress, Quota: 100, AttemptGeneration: 1, PrivateData: model.TaskPrivateData{AsyncMedia: true, TokenId: token.Id, DurableBilling: true, SubmitAccountingRecorded: true, BillingSource: "wallet"}}
						require.NoError(t, db.Create(&job).Error)
						require.NoError(t, db.Create(&native).Error)
						view, _, err := videoJobView(taskSubmissionTestContext(), job, true, false)
						require.NoError(t, err)
						assert.Equal(t, true, view["can_terminate"])
						reads := 0
						var completionErr error
						const callback = "test:video_completes_before_termination_lock"
						require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
							if tx.Statement.Table != "tasks" {
								return
							}
							reads++
							if reads != 2 {
								return
							}
							if completed == "native" {
								completionErr = db.Model(&model.Task{}).Where("id = ?", native.ID).Updates(map[string]any{"status": model.TaskStatusSuccess, "private_data": model.TaskPrivateData{AsyncMedia: true, TokenId: token.Id, DurableBilling: true, SubmitAccountingRecorded: true, BillingSource: "wallet", ResultURL: "https://cdn.example/completed.mp4"}}).Error
							} else {
								completionErr = db.Model(&model.AsyncMediaJob{}).Where("id = ?", job.ID).Updates(map[string]any{"status": "succeeded", "billing_status": "settled"}).Error
							}
						}))
						err = model.TerminateAsyncMediaTask(t.Context(), job, "Terminated by administrator", nil)
						require.NoError(t, db.Callback().Query().Remove(callback))
						require.NoError(t, completionErr)
						require.Error(t, err)
						require.NoError(t, db.Take(&native, native.ID).Error)
						require.NoError(t, db.Take(&job, job.ID).Error)
						assert.Equal(t, 100, native.Quota)
						assert.EqualValues(t, 1, native.AttemptGeneration)
						assert.EqualValues(t, 1, job.AttemptGeneration)
						assert.NotEmpty(t, job.RequestCipher)
						if completed == "native" {
							assert.EqualValues(t, model.TaskStatusSuccess, native.Status)
							assert.Equal(t, "https://cdn.example/completed.mp4", native.PrivateData.ResultURL)
						} else {
							assert.Equal(t, "succeeded", job.Status)
						}
						require.NoError(t, db.Take(&user, user.Id).Error)
						assert.Equal(t, 900, user.Quota)
						var refunds int64
						require.NoError(t, logDB.Model(&model.Log{}).Where("user_id = ? AND type = ?", user.Id, model.LogTypeRefund).Count(&refunds).Error)
						assert.Zero(t, refunds)
					})
				}
			})
			t.Run("waiting video reconciliation can end with one refund", func(t *testing.T) {
				previousRedis, previousBatch, previousLog := common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled
				common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = false, false, true
				t.Cleanup(func() {
					common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = previousRedis, previousBatch, previousLog
				})
				for _, tc := range []struct {
					name                                   string
					manual, owner, missingConfirmation     bool
					concurrent                             bool
					capturedDiagnostic, storedDiagnostic   bool
					output, leased, expired, refundFailure bool
					want                                   int
				}{
					{name: "manual wait", manual: true, want: http.StatusOK},
					{name: "automatic reconciliation", want: http.StatusOK},
					{name: "concurrent administrator requests", concurrent: true, want: http.StatusOK},
					{name: "expired reconciliation", manual: true, expired: true, want: http.StatusOK},
					{name: "captured error with generic reason", manual: true, capturedDiagnostic: true, want: http.StatusOK},
					{name: "stored error with empty reason", manual: true, storedDiagnostic: true, want: http.StatusOK},
					{name: "missing confirmation", missingConfirmation: true, want: http.StatusConflict},
					{name: "owner cannot refund", owner: true, want: http.StatusForbidden},
					{name: "known output can be ended", output: true, want: http.StatusOK},
					{name: "active worker can be ended", leased: true, want: http.StatusOK},
					{name: "interrupted refund is recoverable", refundFailure: true, want: http.StatusConflict},
				} {
					t.Run(tc.name, func(t *testing.T) {
						require.NoError(t, db.Model(&model.User{}).Where("id = ?", 101).Updates(map[string]any{"quota": 900, "used_quota": 100, "request_count": 1}).Error)
						require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 201).Updates(map[string]any{"remain_quota": 900, "used_quota": 100}).Error)
						require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 301).Update("used_quota", 100).Error)
						id := "waiting-refund-" + strings.ReplaceAll(tc.name, " ", "-")
						job := model.AsyncMediaJob{TaskId: id, IdentityHash: id, UserId: 101, TokenId: 201, ChannelId: 301, Provider: "drama", Model: "seedance2.0-A", Status: "reconciling", StorageStatus: "pending", BillingStatus: "reserved", Quota: 100, CreatedAt: now, ExpiresAt: now + 3600, DispatchedAt: now - 30}
						native := model.Task{TaskID: id, UserId: 101, ChannelId: 301, Platform: "drama", Status: model.TaskStatusInProgress, Quota: 100, SubmitTime: now - 30, PrivateData: model.TaskPrivateData{TokenId: 201, AsyncMedia: true, DurableBilling: true, SubmitAccountingRecorded: true, BillingSource: "wallet", UpstreamTaskID: "original-" + id,
							VideoReconciliation: &model.VideoTaskReconciliation{StartedAt: now - 20, DeadlineAt: now + 3600, ManualRequired: tc.manual, Reason: `resolve reference[0]: Get "https://private.example/source?token=secret-canary": i/o timeout`, Revision: 1},
							MediaRetryFact:      &mediaretry.Fact{Stage: "poll", Unknown: true, HasOutput: tc.output},
						}}
						if tc.capturedDiagnostic {
							native.PrivateData.MediaRetryFact.Message = native.PrivateData.VideoReconciliation.Reason
							native.PrivateData.VideoReconciliation.Reason = "Upstream failure conflicts with output, status, or task identity; reconcile the original operation"
						}
						if tc.storedDiagnostic {
							job.ErrorMessage = native.PrivateData.VideoReconciliation.Reason
							native.PrivateData.VideoReconciliation.Reason = ""
						}
						if tc.expired {
							job.ExpiresAt = now - 1
						}
						if tc.leased {
							job.LeaseToken, job.LeaseExpiresAt = "live-worker", now+3600
						}
						if tc.refundFailure {
							require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 201).Update("used_quota", 0).Error)
						}
						require.NoError(t, db.Create(&job).Error)
						require.NoError(t, db.Create(&native).Error)
						body := `{"confirm_upstream_checked":true}`
						if tc.missingConfirmation {
							body = `{}`
						}
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Params = gin.Params{{Key: "task_id", Value: id}}
						c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+id+"/terminate", strings.NewReader(body))
						view, _, err := videoJobView(c, job, !tc.owner, true)
						require.NoError(t, err)
						assert.Equal(t, !tc.owner, view["can_terminate"])
						assert.Equal(t, true, view["termination_requires_reconciliation"])
						assert.Contains(t, view["error_message"], "i/o timeout")
						assert.NotContains(t, view["error_message"], "secret-canary")
						assert.NotEmpty(t, view["error_summary"])
						ownerView, _, err := videoJobView(c, job, false, true)
						require.NoError(t, err)
						assert.Equal(t, view["error_message"], ownerView["error_message"])
						assert.Equal(t, view["error_detail"], ownerView["error_detail"])
						reconciliation := ownerView["video_reconciliation"].(*model.VideoTaskReconciliation)
						assert.Contains(t, reconciliation.Reason, "i/o timeout")
						assert.NotContains(t, reconciliation.Reason, "secret-canary")
						if tc.concurrent {
							start := make(chan struct{})
							responses := make(chan int, 2)
							var workers sync.WaitGroup
							for range 2 {
								workers.Go(func() {
									response := httptest.NewRecorder()
									requestContext, _ := gin.CreateTestContext(response)
									requestContext.Set("id", 101)
									requestContext.Params = gin.Params{{Key: "task_id", Value: id}}
									requestContext.Request = httptest.NewRequest(http.MethodPost, c.Request.URL.String(), strings.NewReader(body))
									<-start
									ManageMediaTask(requestContext, true, "terminate")
									responses <- response.Code
								})
							}
							close(start)
							workers.Wait()
							statuses := []int{<-responses, <-responses}
							assert.Contains(t, statuses, http.StatusOK)
							for _, status := range statuses {
								assert.Contains(t, []int{http.StatusOK, http.StatusConflict}, status)
							}
						} else {
							ManageMediaTask(c, !tc.owner, "terminate")
							assert.Equal(t, tc.want, recorder.Code, recorder.Body.String())
						}
						if tc.refundFailure {
							var held model.AsyncMediaJob
							require.NoError(t, db.First(&held, job.ID).Error)
							assert.Equal(t, job.ReferenceRecoveryStage, held.ReferenceRecoveryStage)
							assert.Equal(t, job.Status, held.Status, "failed refunds preserve the original task for an explicit retry")
							var user model.User
							require.NoError(t, db.First(&user, 101).Error)
							assert.Equal(t, 900, user.Quota, "partial refund must roll back the wallet")
							require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 201).Update("used_quota", 100).Error)
							require.NoError(t, service.TerminateAsyncMediaTask(t.Context(), held))
						}
						var saved model.Task
						var savedJob model.AsyncMediaJob
						require.NoError(t, db.First(&saved, native.ID).Error)
						require.NoError(t, db.First(&savedJob, job.ID).Error)
						var refunds []model.Log
						require.NoError(t, logDB.Where("type = ?", model.LogTypeRefund).Find(&refunds).Error)
						var matching []model.Log
						for _, log := range refunds {
							var other map[string]any
							require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
							if other["task_id"] == id {
								matching = append(matching, log)
							}
						}
						if tc.want != http.StatusOK && !tc.refundFailure {
							assert.Equal(t, native.Status, saved.Status)
							assert.Equal(t, job.Status, savedJob.Status)
							assert.Equal(t, 100, saved.Quota)
							assert.Empty(t, matching)
							return
						}
						assert.EqualValues(t, model.TaskStatusFailure, saved.Status)
						assert.Contains(t, saved.FailReason, "i/o timeout")
						assert.NotContains(t, saved.FailReason, "secret-canary")
						assert.Zero(t, saved.Quota)
						assert.Equal(t, "failed", savedJob.Status)
						assert.Equal(t, "refunded", savedJob.BillingStatus)
						assert.Zero(t, savedJob.Quota)
						require.Len(t, matching, 1)
						assert.Equal(t, 100, matching[0].Quota)
						var user model.User
						var token model.Token
						var channel model.Channel
						require.NoError(t, db.First(&user, 101).Error)
						require.NoError(t, db.First(&token, 201).Error)
						require.NoError(t, db.First(&channel, 301).Error)
						assert.Equal(t, 1000, user.Quota)
						assert.Zero(t, user.UsedQuota)
						assert.Equal(t, 1, user.RequestCount)
						assert.Equal(t, 1000, token.RemainQuota)
						assert.Zero(t, token.UsedQuota)
						assert.Zero(t, channel.UsedQuota)
						assert.Greater(t, saved.AttemptGeneration, native.AttemptGeneration)
						native.Status = model.TaskStatusSuccess
						won, _, err := model.SettleTaskBilling(t.Context(), &native, model.TaskStatusInProgress, 100, nil, "")
						require.NoError(t, err)
						assert.False(t, won, "a stale poll cannot settle after the refund fence")
						assert.ErrorIs(t, service.ReconcileTerminatedAsyncMediaReservation(t.Context(), savedJob), model.ErrImageConflict)
						view, _, err = videoJobView(c, savedJob, true, true)
						require.NoError(t, err)
						assert.Equal(t, "failed", view["status"])
						assert.Equal(t, "refunded", view["billing_status"])
						assert.Equal(t, false, view["can_terminate"])
					})
				}
			})
			t.Run("unknown video execution requires administrator reconciliation", func(t *testing.T) {
				const submissionDiagnostic = "video submission failed (HTTP 502, code fail_to_fetch_task): code task_submission_unknown: task submission state is unknown"
				for _, item := range []struct {
					name       string
					status     string
					provider   string
					overdue    bool
					admin      bool
					body       string
					leased     bool
					expired    bool
					accepted   bool
					otherUser  bool
					want       int
					terminable bool
				}{
					{name: "confirmed administrator", status: "execution_unknown", admin: true, body: `{"confirm_upstream_checked":true}`, want: http.StatusOK, terminable: true},
					{name: "missing confirmation", status: "execution_unknown", admin: true, body: `{}`, want: http.StatusConflict, terminable: true},
					{name: "invalid confirmation", status: "execution_unknown", admin: true, body: `{"confirm_upstream_checked":`, want: http.StatusConflict, terminable: true},
					{name: "owner cannot reconcile", status: "execution_unknown", body: `{"confirm_upstream_checked":true}`, want: http.StatusForbidden},
					{name: "active lease", status: "execution_unknown", admin: true, body: `{"confirm_upstream_checked":true}`, leased: true, want: http.StatusConflict},
					{name: "expired job", status: "execution_unknown", admin: true, body: `{"confirm_upstream_checked":true}`, expired: true, want: http.StatusOK, terminable: true},
					{name: "expired unknown needs confirmation", status: "execution_unknown", admin: true, body: `{}`, expired: true, want: http.StatusConflict, terminable: true},
					{name: "aged NLDW unknown still needs confirmation", provider: "nldw", overdue: true, status: "execution_unknown", admin: true, body: `{}`, expired: true, want: http.StatusConflict, terminable: true},
					{name: "aged NLDW unknown administrator confirmed", provider: "nldw", overdue: true, status: "execution_unknown", admin: true, body: `{"confirm_upstream_checked":true}`, expired: true, want: http.StatusOK, terminable: true},
					{name: "aged Yuxibox unknown still needs confirmation", provider: "yuxibox", overdue: true, status: "execution_unknown", admin: true, body: `{}`, expired: true, want: http.StatusConflict, terminable: true},
					{name: "aged Yuxibox unknown administrator confirmed", provider: "yuxibox", overdue: true, status: "execution_unknown", admin: true, body: `{"confirm_upstream_checked":true}`, expired: true, want: http.StatusOK, terminable: true},
					{name: "aged pending unknown retains active lease fence", provider: "yuxibox", overdue: true, status: "execution_unknown", admin: true, body: `{"confirm_upstream_checked":true}`, leased: true, expired: true, want: http.StatusConflict},
					{name: "accepted upstream task", status: "execution_unknown", admin: true, body: `{"confirm_upstream_checked":true}`, accepted: true, want: http.StatusConflict},
					{name: "other user", status: "queued", otherUser: true, want: http.StatusConflict, terminable: true},
					{name: "queued owner", status: "queued", want: http.StatusOK, terminable: true},
					{name: "submitted job", status: "submitted", admin: true, body: `{"confirm_upstream_checked":true}`, want: http.StatusConflict},
					{name: "failed job", status: "failed", admin: true, body: `{"confirm_upstream_checked":true}`, want: http.StatusConflict},
				} {
					t.Run(item.name, func(t *testing.T) {
						job := model.AsyncMediaJob{TaskId: "video-terminate-" + strings.ReplaceAll(item.name, " ", "-"), IdentityHash: "terminate-" + item.name, UserId: 101, TokenId: 201, Status: item.status, StorageStatus: "pending", BillingStatus: "unknown", Quota: 500, RequestCipher: []byte("encrypted-video-request"), CreatedAt: now, ExpiresAt: now + 3600, LeaseToken: "expired-video-lease", NextAttemptAt: now + 30}
						job.Provider = item.provider
						if item.overdue {
							job.CreatedAt = now - model.AsyncMediaMaxTaskAgeSeconds - 1
						}
						if item.status == "execution_unknown" {
							job.ErrorMessage = service.VideoTaskFailureReason("Upstream submission could not be confirmed; the video operation will not be repeated\n" + submissionDiagnostic)
						}
						if item.status != "queued" {
							job.DispatchedAt = now - 30
						}
						if item.leased {
							job.LeaseExpiresAt = now + 120
						}
						if item.expired {
							job.ExpiresAt = now - 1
						}
						require.NoError(t, db.Create(&job).Error)
						if item.accepted {
							require.NoError(t, db.Create(&model.Task{TaskID: job.TaskId, UserId: job.UserId, Status: model.TaskStatusSubmitted, Quota: job.Quota}).Error)
						}
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", job.UserId)
						if item.otherUser {
							c.Set("id", 102)
						}
						c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
						c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+job.TaskId+"/terminate", strings.NewReader(item.body))
						view, _, err := videoJobView(c, job, item.admin, false)
						require.NoError(t, err)
						assert.Equal(t, item.admin || item.terminable, view["can_terminate"])
						if item.provider != "" {
							assert.Equal(t, true, view["termination_requires_reconciliation"], "age expiry must not bypass upstream verification for a dispatched unknown operation")
						}
						ManageMediaTask(c, item.admin, "terminate")
						want := item.want
						if item.admin && want == http.StatusOK {
							want = http.StatusConflict
						}
						require.Equal(t, want, recorder.Code, recorder.Body.String())
						var stored model.AsyncMediaJob
						require.NoError(t, db.Where("id = ?", job.ID).Take(&stored).Error)
						if want != http.StatusOK {
							assert.Equal(t, job, stored, "rejected termination must leave the job unchanged")
							return
						}
						assert.Equal(t, "failed", stored.Status)
						assert.Empty(t, stored.RequestCipher)
						if item.status == "execution_unknown" {
							assert.Equal(t, job.BillingStatus, stored.BillingStatus)
							assert.Equal(t, job.Quota, stored.Quota)
							assert.Contains(t, stored.ErrorMessage, "Terminated by administrator")
							assert.Contains(t, stored.ErrorMessage, submissionDiagnostic, "ending local processing must retain the original upstream submission diagnostic")
							assert.Equal(t, 1, strings.Count(stored.ErrorMessage, "处理建议："))
							assert.Equal(t, 1, strings.Count(stored.ErrorMessage, "原始错误："))
							assert.Equal(t, stored.ErrorMessage, service.VideoTaskFailureReason(stored.ErrorMessage))
							assert.Zero(t, stored.NextAttemptAt)
							assert.ErrorIs(t, model.UpdateAsyncMediaJob(t.Context(), job, map[string]any{"status": "submitted"}), model.ErrImageConflict, "an expired worker must not revive the terminated task")
						} else {
							assert.Equal(t, "not_billable", stored.BillingStatus)
						}
						view, _, err = videoJobView(c, stored, item.admin, false)
						require.NoError(t, err)
						assert.Equal(t, "failed", view["status"])
						assert.Equal(t, false, view["can_terminate"])
						if item.status == "execution_unknown" {
							assert.Contains(t, view["error_summary"], "管理员已结束本地任务处理")
							assert.Contains(t, view["error_suggestion"], "不代表上游任务已取消或费用已退回")
							assert.Equal(t, "unknown", view["billing_status"])
							assert.Equal(t, job.Quota, view["quota"])
							assert.Contains(t, view["error_detail"], submissionDiagnostic)
							assert.Equal(t, stored.ErrorMessage, view["error_message"], "query projection must not add another explanation layer")
						}
						repeated := httptest.NewRecorder()
						repeatContext, _ := gin.CreateTestContext(repeated)
						repeatContext.Set("id", job.UserId)
						repeatContext.Params = c.Params
						repeatContext.Request = httptest.NewRequest(http.MethodPost, c.Request.URL.String(), strings.NewReader(item.body))
						ManageMediaTask(repeatContext, item.admin, "terminate")
						assert.Equal(t, http.StatusConflict, repeated.Code, "termination must not be repeated")
					})
				}
			})
			t.Run("unknown execution requires administrator reconciliation", func(t *testing.T) {
				unknown := model.AsyncImageTask{TaskId: "asyncimg_unknown_reconcile", UserId: 101, TokenId: 201, Status: model.ImageTaskExecutionUnknown, Version: 1, CreatedAt: now, ExpiresAt: now + 3600}
				require.NoError(t, db.Create(&unknown).Error)
				assert.Equal(t, false, imageTaskDTO(unknown, false)["can_terminate"])
				assert.Equal(t, true, imageTaskDTO(unknown, true)["can_terminate"])
				for _, item := range []struct {
					name  string
					admin bool
					body  string
					want  int
				}{
					{"owner cannot release unknown work", false, `{"confirm_upstream_checked":true}`, http.StatusForbidden},
					{"administrator must confirm upstream check", true, `{}`, http.StatusConflict},
					{"administrator releases after confirmation", true, `{"confirm_upstream_checked":true}`, http.StatusOK},
				} {
					t.Run(item.name, func(t *testing.T) {
						recorder := httptest.NewRecorder()
						c, _ := gin.CreateTestContext(recorder)
						c.Set("id", 101)
						c.Params = gin.Params{{Key: "task_id", Value: unknown.TaskId}}
						c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+unknown.TaskId+"/terminate", strings.NewReader(item.body))
						ManageMediaTask(c, item.admin, "terminate")
						assert.Equal(t, item.want, recorder.Code, recorder.Body.String())
					})
				}
				require.NoError(t, db.Where("task_id = ?", unknown.TaskId).Take(&unknown).Error)
				assert.Equal(t, model.ImageTaskFailed, unknown.Status)
			})
		})
	}
}

func TestImageTaskFailureNoticeContract(t *testing.T) {
	for _, tc := range []struct {
		name, summary, suggestion, stage string
		task                             model.AsyncImageTask
		action, rule                     string
		retryable                        bool
	}{
		{name: "material_limit", task: model.AsyncImageTask{Status: model.ImageTaskFailed, PublicErrorCode: 604, ErrorCode: "upstream_job_failed", ErrorMessage: "参考图过大（25.4MB，上限 20MB）", DispatchedAt: 1}, summary: "参考图超过上游 20MB 限制", suggestion: "压缩每张参考图", stage: "submit"},
		{name: "review_is_neutral", task: model.AsyncImageTask{Status: model.ImageTaskFailed, PublicErrorCode: 601, ErrorCode: "upstream_job_failed", ErrorMessage: "guardrails detection failed", DispatchedAt: 1}, summary: "上游安全审核未通过", suggestion: "若审核失败不符合预期", stage: "submit"},
		{name: "generic_argument_not_user_fault", task: model.AsyncImageTask{Status: model.ImageTaskFailed, PublicErrorCode: 610, ErrorCode: "upstream_failed", ErrorMessage: "Request contains an invalid argument.", DispatchedAt: 1}, summary: "上游拒绝了请求，具体原因尚未确认", suggestion: "服务提供方", stage: "submit"},
		{name: "busy_recovery_committed", task: model.AsyncImageTask{Status: model.ImageTaskQueued, PublicErrorCode: 606, ErrorCode: "upstream_job_failed", ErrorMessage: "服务繁忙,请稍后重试", NextAttemptAt: 123}, action: "retry_submission", summary: "上游图片服务暂时异常", suggestion: "重试限制内再次提交", stage: "submit", retryable: true},
		{name: "busy_no_recovery_committed", task: model.AsyncImageTask{Status: model.ImageTaskFailed, PublicErrorCode: 606, ErrorCode: "upstream_job_failed", ErrorMessage: "服务繁忙,请稍后重试"}, summary: "上游图片服务暂时异常", suggestion: "服务提供方", stage: "routing"},
		{name: "accepted_job_poll_only", task: model.AsyncImageTask{Status: model.ImageTaskQueued, UpstreamTaskId: "accepted", PublicErrorCode: 608, ErrorCode: "upstream_response_invalid", ErrorMessage: "poll response unavailable", NextAttemptAt: 123}, action: "poll_same_job", summary: "上游响应读取或解析失败", suggestion: "不会提交新的生成请求", stage: "poll", retryable: true},
		{name: "accepted_job_cannot_claim_submission", task: model.AsyncImageTask{Status: model.ImageTaskQueued, UpstreamTaskId: "accepted", PublicErrorCode: 606, ErrorCode: "upstream_failed", ErrorMessage: "transient", NextAttemptAt: 123}, action: "retry_submission", summary: "上游图片服务暂时异常", suggestion: "服务提供方", stage: "submit"},
		{name: "output_processing_only", task: model.AsyncImageTask{Status: model.ImageTaskUploading, UpstreamSucceededAt: 1, PublicErrorCode: 607, ErrorCode: "upload_failed", ErrorMessage: "storage unavailable", NextAttemptAt: 123}, action: "resume_output", summary: "图片后处理需要检查", suggestion: "不会重复生成", stage: "postprocess", retryable: true},
		{name: "unknown_never_resubmits", task: model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, PublicErrorCode: 608, ErrorCode: "upstream_transport_timeout", ErrorMessage: "timeout", DispatchedAt: 1, NextAttemptAt: 123}, action: "retry_submission", summary: "上游请求超时", suggestion: "请勿再次提交", stage: "submit"},
		{name: "admin_ended_unknown_stays_conservative", task: model.AsyncImageTask{Status: model.ImageTaskFailed, PublicErrorCode: 608, ErrorCode: "admin_terminated", ErrorMessage: "ended", DispatchedAt: 1}, action: "poll_same_job", rule: "recovered", summary: "任务已被手动终止", stage: "poll"},
		{name: "local_quota_cache_wait", task: model.AsyncImageTask{Status: model.ImageTaskQueued, PublicErrorCode: 606, ErrorCode: "quota_cache_unavailable", ErrorMessage: "quota cache unavailable", NextAttemptAt: 123}, action: "wait_local_dependency", summary: "图片额度校验暂时不可用", suggestion: "等待本地依赖恢复", stage: "prepare", retryable: true},
		{name: "quota_unknown_is_local", task: model.AsyncImageTask{Status: model.ImageTaskExecutionUnknown, PublicErrorCode: 608, ErrorCode: "quota_cache_uncertain", ErrorMessage: "quota cache uncertain"}, summary: "无法确认图片额度预留结果", suggestion: "核对额度预留", stage: "routing"},
		{name: "local_capacity_wait", task: model.AsyncImageTask{Status: model.ImageTaskQueued, PublicErrorCode: 603, ErrorCode: "local_capacity_busy", ErrorMessage: "busy", NextAttemptAt: 123}, action: "wait_capacity", summary: "图片处理容量暂时不可用", suggestion: "等待可用容量", stage: "routing", retryable: true},
		{name: "expired_before_dispatch", task: model.AsyncImageTask{Status: model.ImageTaskExpired, PublicErrorCode: 608, ErrorCode: "execution_deadline", ErrorMessage: "deadline"}, summary: "图片执行期限已到", suggestion: "派发上游前已过期", stage: "routing"},
		{name: "healthy_poll_hides_old_error", task: model.AsyncImageTask{Status: model.ImageTaskQueued, UpstreamTaskId: "accepted", PublicErrorCode: 606, ErrorCode: "upstream_failed", ErrorMessage: "old poll failure", NextAttemptAt: 123}, action: "poll_same_job", rule: "upstream_pending", stage: "poll"},
		{name: "succeeded_hides_old_error", task: model.AsyncImageTask{Status: model.ImageTaskSucceeded, PublicErrorCode: 606, ErrorCode: "upstream_failed", ErrorMessage: "old poll failure"}, stage: "routing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.action != "" {
				decision, err := common.Marshal(service.ImageRetryDecision{Version: 1, Action: tc.action, Rule: tc.rule, Stage: tc.stage})
				require.NoError(t, err)
				tc.task.RetryDecision = string(decision)
			}
			data := imageTaskDTO(tc.task, false)
			assert.Equal(t, tc.task.PublicErrorCode, data["failure_code"])
			assert.Equal(t, tc.summary, data["error_summary"])
			if tc.name == "material_limit" {
				assert.Equal(t, "Reference image exceeds the upstream limit of {{limit}}", data["error_summary_key"])
				assert.Equal(t, map[string]any{"limit": "20MB"}, data["error_summary_params"])
			}
			assert.Contains(t, data["error_suggestion"], tc.suggestion)
			assert.Equal(t, tc.retryable, data["error_retryable"])
			assert.Equal(t, tc.stage, data["error_stage"])
		})
	}
	data := imageTaskDTO(model.AsyncImageTask{Status: model.ImageTaskFailed, PublicErrorCode: 610, ErrorMessage: `{"detail":{"message":"upstream rejected request; Bearer private-token"},"input":"private-prompt"}`}, false)
	assert.Contains(t, data["error_message"], "upstream rejected request")
	assert.NotContains(t, data["error_message"], "private-token")
	assert.NotContains(t, data["error_message"], "private-prompt")
}

func TestAsyncImageExternalReferencePreview(t *testing.T) {
	request := service.AsyncImageRequest{Parts: []service.AsyncImageInputPart{
		{Type: "text", Text: "draw this"},
		{Type: "image_url", URL: " https://example.com/reference.png "},
		{Type: "image_url", URL: "http://example.com/reference2.png"},
		{Type: "image_url", URL: "data:image/png;base64,private-base64-canary"},
		{Type: "image_url", URL: "newapi-input://private-input"},
		{Type: "mask", URL: "https://example.com/mask.png"},
	}}
	assert.Equal(t, []string{"https://example.com/reference.png", "http://example.com/reference2.png"}, request.ReferenceURLs())
}

func TestAsyncVideoRequestDetails(t *testing.T) {
	for _, item := range []struct {
		name       string
		body       string
		seconds    float64
		resolution string
		media      []service.AsyncVideoReferenceMedia
		absent     []string
	}{
		{
			name:       "nested generation settings and mixed references",
			body:       `{"parameters":{"duration":6,"resolution":"1080p"},"size":"1920x1080","metadata":{"duration":9,"input":{"media":[{"type":"reference_video","url":"https://cdn.example.com/clip.mp4?signature=caller-owned"},{"type":"reference_audio","url":"https://cdn.example.com/audio.mp3"}]},"first_frame_url":"https://cdn.example.com/first.png","private_key":"private-key-canary"},"prompt":"landscape Bearer text-credential-canary","nested":{"x-api-key":"nested-key-canary"}}`,
			seconds:    6,
			resolution: "1080p",
			media:      []service.AsyncVideoReferenceMedia{{Type: "video", URL: "https://cdn.example.com/clip.mp4?signature=caller-owned"}, {Type: "audio", URL: "https://cdn.example.com/audio.mp3"}, {Type: "image", URL: "https://cdn.example.com/first.png"}},
			absent:     []string{"private-key-canary", "text-credential-canary", "nested-key-canary"},
		},
		{
			name:  "reference specifications do not become requested specifications",
			body:  `{"reference_videos":[{"url":"https://cdn.example.com/reference.mp4","duration":15,"resolution":"4K","size":"3840x2160"}]}`,
			media: []service.AsyncVideoReferenceMedia{{Type: "video", URL: "https://cdn.example.com/reference.mp4"}},
		},
		{
			name:       "pixel size is retained when resolution is absent",
			body:       `{"input":{"parameters":{"seconds":5,"size":"1280x720"}}}`,
			seconds:    5,
			resolution: "1280x720",
		},
		{
			name:       "top level resolution takes precedence over nested settings",
			body:       `{"resolution":"2K","metadata":{"resolution":"720p"}}`,
			resolution: "2K",
		},
		{
			name:       "metadata input retains generation settings",
			body:       `{"metadata":{"input":{"duration":"10","resolution":"720p"}}}`,
			seconds:    10,
			resolution: "720p",
		},
		{
			name: "non-specification resolution data is not projected",
			body: `{"resolution":"https://cdn.example.com/video.mp4?signature=private-canary","size":{"resolution":"720p"}}`,
		},
		{
			name:   "binary payloads and unsafe URLs stay hidden",
			body:   `{"seconds":"NaN","image":"HTTPS://url-user:url-secret-canary@cdn.example.com/ref.png","video":"javascript:video-url-canary","audio":"data:audio/mp3;base64,inline-audio-canary","nested":{"image_base64":"raw-binary-canary"}}`,
			absent: []string{"url-secret-canary", "inline-audio-canary", "raw-binary-canary"},
		},
		{
			name:   "oversized fields are bounded",
			body:   `{"prompt":"` + strings.Repeat("p", 65537) + `","image":"https://cdn.example.com/ref.png"}`,
			media:  []service.AsyncVideoReferenceMedia{{Type: "image", URL: "https://cdn.example.com/ref.png"}},
			absent: []string{strings.Repeat("p", 1024)},
		},
	} {
		t.Run(item.name, func(t *testing.T) {
			details := (service.AsyncVideoRequest{Body: []byte(item.body), ContentType: "application/json"}).RequestDetails()
			require.NotNil(t, details)
			if item.seconds == 0 {
				assert.Nil(t, details.RequestedSeconds)
			} else {
				require.NotNil(t, details.RequestedSeconds)
				assert.Equal(t, item.seconds, *details.RequestedSeconds)
			}
			assert.ElementsMatch(t, item.media, details.ReferenceMedia)
			encoded, err := common.Marshal(details)
			require.NoError(t, err)
			var projected map[string]any
			require.NoError(t, common.Unmarshal(encoded, &projected))
			if item.resolution == "" {
				assert.NotContains(t, projected, "requested_resolution")
			} else {
				assert.Equal(t, item.resolution, projected["requested_resolution"])
			}
			legacy := &service.AsyncVideoRequestDetails{RequestParameters: details.RequestParameters}
			retained := (service.AsyncVideoRequest{Details: legacy}).RequestDetails()
			require.NotNil(t, retained)
			retainedJSON, err := common.Marshal(retained)
			require.NoError(t, err)
			var retainedProjection map[string]any
			require.NoError(t, common.Unmarshal(retainedJSON, &retainedProjection))
			if item.resolution != "" {
				assert.Equal(t, item.resolution, retainedProjection["requested_resolution"], "historical snapshots derive specifications from retained parameters")
			} else {
				assert.NotContains(t, retainedProjection, "requested_resolution")
			}
			if item.seconds != 0 {
				require.NotNil(t, retained.RequestedSeconds)
				assert.Equal(t, item.seconds, *retained.RequestedSeconds)
			}
			for _, private := range item.absent {
				assert.NotContains(t, string(encoded), private)
			}
			assert.Less(t, len(encoded), 256<<10)
		})
	}
	t.Run("multipart keeps fields and file metadata without bytes", func(t *testing.T) {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		require.NoError(t, writer.WriteField("seconds", "12"))
		require.NoError(t, writer.WriteField("size", "720x1280"))
		require.NoError(t, writer.WriteField("metadata", `{"audio_url":"https://cdn.example.com/sound.mp3","password":"form-secret-canary"}`))
		file, err := writer.CreateFormFile("input_reference", "reference.png")
		require.NoError(t, err)
		_, err = file.Write([]byte("uploaded-file-bytes-canary"))
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		details := (service.AsyncVideoRequest{Body: body.Bytes(), ContentType: writer.FormDataContentType()}).RequestDetails()
		require.NotNil(t, details)
		require.NotNil(t, details.RequestedSeconds)
		assert.Equal(t, float64(12), *details.RequestedSeconds)
		assert.Equal(t, "720x1280", details.RequestedResolution)
		assert.Equal(t, []service.AsyncVideoReferenceMedia{{Type: "audio", URL: "https://cdn.example.com/sound.mp3"}}, details.ReferenceMedia)
		encoded, err := common.Marshal(details)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), "reference.png")
		assert.NotContains(t, string(encoded), "uploaded-file-bytes-canary")
		assert.NotContains(t, string(encoded), "form-secret-canary")
	})
	for _, request := range []service.AsyncVideoRequest{{Body: []byte(`{"model":`), ContentType: "application/json"}, {Body: []byte(`{}`), ContentType: "invalid"}} {
		assert.Nil(t, request.RequestDetails())
	}
}

func setupVideoRetryTestDatabase(t *testing.T, user *model.User, token *model.Token) *gorm.DB {
	t.Helper()
	db := model.DB
	if dialect := os.Getenv("RETRY_POLICY_TEST_DIALECT"); dialect != "" && dialect != "sqlite" {
		previousDB, previousLogDB := model.DB, model.LOG_DB
		previousType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
		_, isolatedDSN := newAuditTestDatabase(t, dialect, os.Getenv("RETRY_POLICY_TEST_DSN"))
		t.Setenv("SQL_DSN", isolatedDSN)
		require.NoError(t, model.InitDB())
		db = model.DB
		model.LOG_DB = db
		common.SetDatabaseTypes(common.DatabaseType(dialect), common.DatabaseType(dialect))
		t.Cleanup(func() {
			connection, _ := db.DB()
			_ = connection.Close()
			model.DB, model.LOG_DB = previousDB, previousLogDB
			common.SetDatabaseTypes(previousType, previousLogType)
		})
		require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}))
		require.NoError(t, db.Create(user).Error)
		require.NoError(t, db.Create(token).Error)
	}
	return db
}

func TestConfiguredInitialVideoRecoveryAccounting(t *testing.T) {
	const modelName = "seedance2.0-E-720p"
	for _, tc := range []struct {
		name, action                              string
		localFailure, unknown, legacy, revokeAuto bool
	}{
		{name: "same", action: mediaretry.SameChannel}, {name: "other", action: mediaretry.OtherChannel}, {name: "local same", action: mediaretry.LocalSameChannel}, {name: "local other", action: mediaretry.LocalOtherChannel},
		{name: "other prefers zero weight fallback", action: mediaretry.OtherChannel},
		{name: "local failure advances step without generating", action: mediaretry.LocalSameChannel, localFailure: true},
		{name: "custom unknown follows configured channel retry", action: mediaretry.OtherChannel, unknown: true},
		{name: "captured legacy unknown replays once", action: mediaretry.SameChannel, unknown: true, legacy: true},
		{name: "revoked automatic group blocks replacement", action: mediaretry.OtherChannel, revokeAuto: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := tc.action
			user, token := setupResponsesWSRequestTest(t)
			db := setupVideoRetryTestDatabase(t, user, token)
			require.NoError(t, db.AutoMigrate(&model.UserSubscription{}, &model.AsyncImageUsageProjection{}, &model.AsyncImageLogReceipt{}))
			require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.Task{}, &model.TaskPerfSample{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.Log{}, &model.Option{}, &model.ImageGroupPolicy{}, &model.TokenImagePlatformMapping{}, &model.ImageChannelPool{}, &model.MediaInputObject{}, &model.MediaRetryPolicyVersion{}, &model.MediaRetryEvent{}))
			if tc.revokeAuto {
				require.NoError(t, db.Model(token).Updates(map[string]any{"group": "auto", "auto_groups": `["default"]`}).Error)
				groups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
				previousGroups := groups.ReadAll()
				t.Cleanup(func() { groups.Clear(); groups.AddAll(previousGroups) })
				groups.Set(user.Group, map[string]string{"+:auto": "automatic routing"})
			}
			t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "initial-retry:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32)))
			t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "initial-retry")
			previousRegistry := jsplugin.DefaultRegistry
			jsplugin.DefaultRegistry = jsplugin.NewRegistry()
			t.Cleanup(func() { jsplugin.DefaultRegistry = previousRegistry })
			source, err := builtinplugins.Source("drama")
			require.NoError(t, err)
			plugin, err := jsplugin.DefaultRegistry.RegisterFactory(source, jsplugin.Options{Key: "drama"})
			require.NoError(t, err)
			var calls atomic.Int32
			var credentials []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				credentials = append(credentials, r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					if tc.revokeAuto {
						assert.NoError(t, db.Model(token).Update("auto_groups", `["removed-group"]`).Error)
					}
					if tc.unknown {
						w.WriteHeader(502)
						_, _ = w.Write([]byte(`{"message":"task submission state is unknown"}`))
						return
					}
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"error":{"code":"reference_not_available","message":"reference material unavailable"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"id":"accepted-after-recovery","status":"queued"}`))
			}))
			t.Cleanup(upstream.Close)
			setting := `{"task_plugin_key":"drama"}`
			channels := []model.Channel{{Type: constant.ChannelTypeTaskPlugin, Key: "first-key", BaseURL: &upstream.URL, Models: modelName, Group: "default", Status: common.ChannelStatusEnabled, Setting: &setting}, {Type: constant.ChannelTypeTaskPlugin, Key: "second-key", BaseURL: &upstream.URL, Models: modelName, Group: "default", Status: common.ChannelStatusEnabled, Setting: &setting}}
			if tc.name == "other prefers zero weight fallback" {
				channels = append(channels, model.Channel{Type: constant.ChannelTypeTaskPlugin, Key: "ordinary-third-key", BaseURL: &upstream.URL, Models: modelName, Group: "default", Status: common.ChannelStatusEnabled, Setting: &setting})
			}
			require.NoError(t, db.Create(&channels).Error)
			for _, channel := range channels {
				require.NoError(t, db.Create(&model.Ability{ChannelId: channel.Id, Group: "default", Model: modelName, Enabled: true}).Error)
			}
			if tc.name == "other prefers zero weight fallback" {
				poolPolicy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "drama"), Group: "default", Platform: "drama", Enabled: true, AsyncEnabled: true, PoolMode: "model", Models: `[{"id":"seedance2.0-E-720p","media_type":"video"}]`}
				require.NoError(t, db.Create(&poolPolicy).Error)
				binding := service.ImagePoolBindingKey(poolPolicy, modelName, "")
				require.NoError(t, db.Create(&[]model.ImageChannelPool{
					{BindingKey: binding, Group: "default", Platform: "drama", Mode: "model", Model: modelName, ChannelId: channels[0].Id, Priority: 100},
					{BindingKey: binding, Group: "default", Platform: "drama", Mode: "model", Model: modelName, ChannelId: channels[1].Id, IsFallback: true},
					{BindingKey: binding, Group: "default", Platform: "drama", Mode: "model", Model: modelName, ChannelId: channels[2].Id, Priority: 100},
				}).Error)
			}
			policy := mediaretry.Policy{Rules: []mediaretry.Rule{{ID: "reference", Name: "Reference recovery", Enabled: true, Scope: mediaretry.Scope{MediaTypes: []string{"video"}}, Match: mediaretry.Match{ContainsAny: []string{"material unavailable"}}, Steps: []mediaretry.Step{{ID: "recover", Action: action, MaxAttempts: 1}}}}}
			if tc.localFailure {
				policy.Rules[0].Steps = append(policy.Rules[0].Steps, mediaretry.Step{ID: "fallback", Action: mediaretry.OtherChannel, MaxAttempts: 1})
			}
			if tc.unknown && !tc.legacy {
				policy.Rules[0].Match.ContainsAny = []string{"unknown"}
			}
			if tc.legacy {
				require.NoError(t, model.InitializeMediaRetryPolicy(db))
				policy.LegacyTimeoutEnabled = true
			}
			_, err = model.SaveMediaRetryPolicy(t.Context(), policy, 0, user.Id, nil)
			require.NoError(t, err)
			now := time.Now().Unix()
			job := model.AsyncMediaJob{TaskId: model.GenerateTaskID(), IdentityHash: common.GetUUID(), UserId: user.Id, TokenId: token.Id, ChannelId: channels[0].Id, Provider: "drama", Model: modelName, Group: "default", Status: "queued", BillingStatus: "pending", StorageStatus: "pending", LeaseToken: "initial-lease", LeaseExpiresAt: now + 120, CreatedAt: now, ExpiresAt: now + 86400}
			require.NoError(t, db.Create(&job).Error)
			body := []byte(`{"model":"seedance2.0-E-720p","prompt":"retry ordered references","seconds":8,"resolution":"720p","references":[{"type":"image","role":"reference","source":"data:image/png;base64,AAAA"}]}`)
			request := service.AsyncVideoRequest{Body: body, ContentType: "application/json", ClientIP: "203.0.113.10", Channel: channels[0], PluginHash: plugin.Engine.SourceFingerprint(), Execution: &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{Key: "drama", Version: plugin.Meta.Version, APIVersion: 1}}, Billing: service.MediaBillingSnapshot{Price: types.PriceData{Quota: 100, QuotaToPreConsume: 100}}, ReferenceRecoveryVersion: 1, ReferenceRecoveryDeadline: now + 120, ReferenceURLExpiresAt: now + 3600, ReferenceInputs: []service.AsyncVideoReferenceInput{{Index: 0, Path: "/references/0/source", Kind: "image", Role: "reference", Source: "data:image/png;base64,AAAA"}}}
			if tc.localFailure {
				request.ReferenceRecoveryDeadline = now - 1
			}
			err = ExecuteAsyncVideo(t.Context(), job, request)
			if tc.revokeAuto {
				require.ErrorContains(t, err, "automatic group permission changed")
				assert.EqualValues(t, 1, calls.Load(), "revoked group must not receive a replacement request")
				require.NoError(t, db.Take(user, user.Id).Error)
				assert.Equal(t, 1000, user.Quota, "explicit refusal refunds the single reservation")
				return
			}
			require.NoError(t, err)
			assert.EqualValues(t, 2, calls.Load())
			expectedChannel := channels[0]
			if action == mediaretry.OtherChannel || action == mediaretry.LocalOtherChannel || tc.localFailure {
				expectedChannel = channels[1]
			}
			assert.Equal(t, []string{"Bearer first-key", "Bearer " + expectedChannel.Key}, credentials)
			var task model.Task
			require.NoError(t, db.Where("task_id = ?", job.TaskId).Take(&task).Error)
			assert.Equal(t, expectedChannel.Id, task.ChannelId)
			assert.Equal(t, channels[0].Id, task.BillingChannelID())
			if tc.unknown && !tc.legacy {
				require.Len(t, task.PrivateData.VideoAttempts, 1)
				assert.Equal(t, model.TaskStatusUnknown, task.PrivateData.VideoAttempts[0].Status)
				assert.Equal(t, channels[0].Id, task.PrivateData.VideoAttempts[0].ChannelID)
				assert.Contains(t, task.PrivateData.VideoAttempts[0].Reason, "unknown")
			}
			require.NotNil(t, task.PrivateData.MediaRetryState)
			assert.Equal(t, 1, task.PrivateData.MediaRetryState.TotalUsed)
			if !tc.legacy {
				assert.Equal(t, 1, task.PrivateData.MediaRetryState.StepUses["reference/recover"])
			}
			if tc.localFailure {
				assert.Equal(t, 1, task.PrivateData.MediaRetryState.StepUses["reference/fallback"])
			}
			require.NoError(t, db.Take(user, user.Id).Error)
			require.NoError(t, db.Take(token, token.Id).Error)
			assert.Equal(t, 900, user.Quota)
			assert.Equal(t, 100, user.UsedQuota)
			assert.Equal(t, 100, token.UsedQuota)
			assert.Zero(t, token.RemainQuota)
			for i := range channels {
				require.NoError(t, db.Take(&channels[i], channels[i].Id).Error)
			}
			assert.EqualValues(t, 100, channels[0].UsedQuota)
			assert.Zero(t, channels[1].UsedQuota)
			var events []model.MediaRetryEvent
			require.NoError(t, db.Where("task_id = ?", job.TaskId).Find(&events).Error)
			if tc.localFailure {
				require.Len(t, events, 2)
			} else {
				require.Len(t, events, 1)
			}
			assert.True(t, events[0].Executed)
			if tc.unknown && !tc.legacy {
				assert.Equal(t, action, events[0].Action)
				var originalFact mediaretry.Fact
				require.NoError(t, common.UnmarshalJsonStr(events[0].FactJSON, &originalFact))
				assert.True(t, originalFact.Unknown)
				assert.False(t, originalFact.Terminal, "custom replay must not fabricate a confirmed rejection")
			}
			var savedJob model.AsyncMediaJob
			require.NoError(t, db.Take(&savedJob, job.ID).Error)
			plain, err := service.DecryptImagePayload(savedJob.RequestCipher, "media-request:"+job.TaskId)
			require.NoError(t, err)
			var saved service.AsyncVideoRequest
			require.NoError(t, common.Unmarshal(plain, &saved))
			assert.Equal(t, 1, saved.InitialRetryState.TotalUsed)
			assert.Equal(t, channels[0].Id, saved.InitialBillingChannelID)
			if tc.legacy {
				require.NotNil(t, saved.RetryFact.VideoEvidence)
				assert.True(t, saved.RetryFact.VideoEvidence.LegacySubmissionUsed)
				var originalFact mediaretry.Fact
				require.NoError(t, common.UnmarshalJsonStr(events[0].FactJSON, &originalFact))
				require.NotNil(t, originalFact.VideoEvidence)
				assert.False(t, originalFact.VideoEvidence.LegacySubmissionUsed)
				livePolicy, err := model.GetMediaRetryPolicy(t.Context())
				require.NoError(t, err)
				preview, err := service.PreviewInitialVideoFailure(t.Context(), job.TaskId, originalFact, mediaretry.State{Now: time.Now().Unix(), TotalLimit: 16}, livePolicy)
				require.NoError(t, err)
				assert.Empty(t, preview.Action, "historical sample cannot restore a consumed legacy replay")
			}
			if tc.name == "other" {
				liveState, err := service.CurrentMediaRetryPreviewState(t.Context(), job.TaskId, "video", mediaretry.State{TotalLimit: 16})
				require.NoError(t, err)
				assert.Equal(t, 1, liveState.TotalUsed)
				assert.Equal(t, 1, liveState.StepUses["reference/recover"], "historical preview must retain current usage")
				var fact mediaretry.Fact
				require.NoError(t, common.UnmarshalJsonStr(events[0].FactJSON, &fact))
				currentDecision, err := mediaretry.Evaluate(policy, fact, liveState)
				require.NoError(t, err)
				assert.True(t, currentDecision.Exhausted)
				task.PrivateData.VideoTerminalConfirmed = true
				require.NoError(t, db.Model(&task).Update("private_data", task.PrivateData).Error)
				multi := model.ChannelInfo{IsMultiKey: true, MultiKeyMode: constant.MultiKeyModePolling}
				require.NoError(t, db.Model(&channels[1]).Updates(map[string]any{"key": "second-key\nthird-key", "channel_info": multi}).Error)
				const guard = "retry-preview-no-writes"
				denyWrite := func(tx *gorm.DB) { tx.AddError(errors.New("preview must not mutate database state")) }
				require.NoError(t, db.Callback().Create().Before("gorm:create").Register(guard, denyWrite))
				require.NoError(t, db.Callback().Update().Before("gorm:update").Register(guard, denyWrite))
				require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register(guard, denyWrite))
				t.Cleanup(func() {
					assert.NoError(t, db.Callback().Create().Remove(guard))
					assert.NoError(t, db.Callback().Update().Remove(guard))
					assert.NoError(t, db.Callback().Delete().Remove(guard))
				})
				eligibility, err := service.PreviewVideoRetryEligibility(t.Context(), job.TaskId, fact, mediaretry.Decision{Matched: true, Action: mediaretry.OtherChannel})
				require.NoError(t, err)
				assert.True(t, eligibility.Eligible, eligibility.Reason)
				assert.Equal(t, []int{channels[1].Id}, eligibility.CandidateChannelIDs, "same/other uses the selected failure's channel")
			}
		})
	}
}

func TestAsyncVideoReferenceRetryAdmissionAndAccounting(t *testing.T) {
	for _, tc := range []struct {
		name, changed, wantError string
	}{
		{name: "exhausted token reuses its original reservation"},
		{name: "immediate output settles the original reservation", changed: "immediate"},
		{name: "submit adjustment retains the actual original reservation", changed: "adjusted hold"},
		{name: "current user group restrictions apply", changed: "group", wantError: "group permission changed"},
		{name: "automatic group revocation blocks terminal recovery", changed: "auto group", wantError: "automatic group permission changed"},
		{name: "invalid automatic group state fails closed", changed: "invalid auto group", wantError: "automatic group permission is invalid"},
		{name: "global automatic group revocation blocks terminal recovery", changed: "global auto group", wantError: "automatic group permission changed"},
		{name: "disabled token cannot resubmit", changed: "disabled token", wantError: "Token is unavailable"},
		{name: "expired token cannot resubmit", changed: "expired token", wantError: "Token is unavailable"},
		{name: "disabled owner cannot resubmit", changed: "disabled owner", wantError: "owner is unavailable"},
		{name: "client IP restriction remains active", changed: "IP", wantError: "outside Token permissions"},
		{name: "removed model permission cannot resubmit", changed: "model", wantError: "model permission changed"},
		{name: "removed original account cannot resubmit", changed: "account", wantError: "account is unavailable"},
		{name: "disabled original account cannot resubmit", changed: "disabled account", wantError: "account is unavailable"},
		{name: "disabled channel cannot resubmit", changed: "channel", wantError: "channel is unavailable"},
		{name: "changed plugin cannot resubmit", changed: "plugin", wantError: "provider changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, token := setupResponsesWSRequestTest(t)
			db := setupVideoRetryTestDatabase(t, user, token)
			require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.Task{}, &model.TaskPerfSample{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.Log{}, &model.Option{}, &model.ImageGroupPolicy{}, &model.TokenImagePlatformMapping{}, &model.ImageChannelPool{}))
			require.NoError(t, db.Model(user).Updates(map[string]any{"group": "vip", "quota": 900, "used_quota": 100, "request_count": 1}).Error)
			require.NoError(t, db.Model(token).Updates(map[string]any{"group": "default", "status": common.TokenStatusExhausted, "remain_quota": 0, "used_quota": 100}).Error)
			require.NoError(t, db.Take(user, user.Id).Error)
			require.NoError(t, db.Take(token, token.Id).Error)
			groups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
			previousGroups := groups.ReadAll()
			t.Cleanup(func() { groups.Clear(); groups.AddAll(previousGroups) })
			groups.Set("vip", map[string]string{"+:auto": "automatic routing"})

			source, err := builtinplugins.Source("drama")
			require.NoError(t, err)
			if tc.changed == "immediate" {
				source = strings.Replace(source, "return { taskId, taskData: body, state: extractUsage(ctx) };", `return { taskId, taskData: body, state: extractUsage(ctx), immediate: { taskId, status: "SUCCESS", progress: "100%", url: "https://cdn.example/video.mp4" } };`, 1)
				cfg := service.DefaultMediaRuntimeConfig()
				cfg.LocalPath = t.TempDir()
				require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))
			}
			previousRegistry := jsplugin.DefaultRegistry
			jsplugin.DefaultRegistry = jsplugin.NewRegistry()
			t.Cleanup(func() { jsplugin.DefaultRegistry = previousRegistry })
			plugin, err := jsplugin.DefaultRegistry.RegisterFactory(source, jsplugin.Options{Key: "drama"})
			require.NoError(t, err)
			var submissions atomic.Int32
			posted := make(chan map[string]any, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				submissions.Add(1)
				assert.Equal(t, "/v1/videos", r.URL.Path)
				assert.Equal(t, "Bearer original-upstream-key", r.Header.Get("Authorization"))
				var body map[string]any
				if err := common.DecodeJson(r.Body, &body); !assert.NoError(t, err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				posted <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"replacement-native-job","status":"queued"}`))
			}))
			t.Cleanup(upstream.Close)
			setting := `{"task_plugin_key":"drama"}`
			channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Key: "original-upstream-key", BaseURL: &upstream.URL, Models: "seedance2.5-E", Group: "default", Status: common.ChannelStatusEnabled, Setting: &setting, UsedQuota: 100}
			require.NoError(t, db.Create(&channel).Error)
			require.NoError(t, db.Create(&model.Ability{ChannelId: channel.Id, Group: "default", Model: "seedance2.5-E", Enabled: true}).Error)
			now := time.Now().Unix()
			job := model.AsyncMediaJob{TaskId: model.GenerateTaskID(), IdentityHash: fmt.Sprintf("reference-retry-%d", user.Id), UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Provider: "drama", Model: "seedance2.5-E", Group: "default", Status: "queued", BillingStatus: "reserved", StorageStatus: "pending", Quota: 100, AttemptGeneration: 1, ReferenceRetryCount: 1, ReferenceRecoveryStage: "submit", LeaseToken: "reference-recovery-lease", LeaseExpiresAt: now + 120, CreatedAt: now, ExpiresAt: now + 86400}
			require.NoError(t, db.Create(&job).Error)
			execution := &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{Key: "drama", Version: plugin.Meta.Version, APIVersion: 1}}
			task := model.Task{TaskID: job.TaskId, Platform: "drama", UserId: user.Id, ChannelId: channel.Id, Group: "default", Status: model.TaskStatusQueued, Quota: 100, AttemptGeneration: 1, SubmitTime: now, Properties: model.Properties{OriginModelName: job.Model, UpstreamModelName: job.Model}, PrivateData: model.TaskPrivateData{AsyncMedia: true, DurableBilling: true, SubmitAccountingRecorded: true, TokenId: token.Id, Key: channel.Key, Execution: execution}}
			require.NoError(t, db.Create(&task).Error)
			references := []any{map[string]any{"type": "audio", "role": "reference", "source": "https://gateway.example/audio.mp3"}, map[string]any{"type": "image", "role": "reference", "source": "https://gateway.example/image.png"}, map[string]any{"type": "video", "role": "reference", "source": "https://gateway.example/video.mp4"}}
			body, err := common.Marshal(map[string]any{"model": job.Model, "prompt": "keep media order", "seconds": 8, "resolution": "720p", "references": references})
			require.NoError(t, err)
			request := service.AsyncVideoRequest{Body: body, ContentType: "application/json", ClientIP: "203.0.113.10", Channel: channel, Execution: execution, PluginHash: plugin.Engine.SourceFingerprint(), Billing: service.MediaBillingSnapshot{Price: types.PriceData{Quota: 100, QuotaToPreConsume: 100}}}
			switch tc.changed {
			case "adjusted hold":
				request.Billing.Price.Quota, request.Billing.Price.QuotaToPreConsume = 80, 80
			case "group":
				groups.Set("vip", map[string]string{"-:default": "restricted"})
			case "auto group":
				require.NoError(t, db.Model(token).Updates(map[string]any{"group": "auto", "auto_groups": `["removed-group"]`}).Error)
			case "invalid auto group":
				require.NoError(t, db.Model(token).Updates(map[string]any{"group": "auto", "auto_groups": `invalid`}).Error)
			case "global auto group":
				previous := globalsetting.AutoGroups2JsonString()
				t.Cleanup(func() { require.NoError(t, globalsetting.UpdateAutoGroupsByJsonString(previous)) })
				require.NoError(t, globalsetting.UpdateAutoGroupsByJsonString(`[]`))
				require.NoError(t, db.Model(token).Updates(map[string]any{"group": "auto", "auto_groups": ""}).Error)
			case "disabled token":
				require.NoError(t, db.Model(token).Update("status", common.TokenStatusDisabled).Error)
			case "expired token":
				require.NoError(t, db.Model(token).Update("expired_time", now-1).Error)
			case "disabled owner":
				require.NoError(t, db.Model(user).Update("status", common.UserStatusDisabled).Error)
			case "IP":
				require.NoError(t, db.Model(token).Update("allow_ips", "198.51.100.0/24").Error)
			case "model":
				require.NoError(t, db.Model(token).Updates(map[string]any{"model_limits_enabled": true, "model_limits": "other-video-model"}).Error)
			case "account":
				require.NoError(t, db.Model(&channel).Update("key", "different-upstream-key").Error)
			case "disabled account":
				info := model.ChannelInfo{IsMultiKey: true, MultiKeyStatusList: map[int]int{0: common.ChannelStatusManuallyDisabled}}
				require.NoError(t, db.Model(&channel).Update("channel_info", info).Error)
			case "channel":
				require.NoError(t, db.Model(&channel).Update("status", common.ChannelStatusManuallyDisabled).Error)
			case "plugin":
				request.PluginHash = "different-plugin-fingerprint"
			}
			err = ExecuteAsyncVideoReferenceRetry(t.Context(), job, task, request)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Zero(t, submissions.Load(), "rejected recovery must not reach upstream")
			} else {
				require.NoError(t, err)
				assert.EqualValues(t, 1, submissions.Load())
				assert.Equal(t, references, (<-posted)["references"], "retry changes no material position or role")
				require.Error(t, ExecuteAsyncVideoReferenceRetry(t.Context(), job, task, request), "the stale queued attempt must not dispatch twice")
				assert.EqualValues(t, 1, submissions.Load())
			}
			var storedTask model.Task
			require.NoError(t, db.Take(&storedTask, task.ID).Error)
			assert.Equal(t, task.TaskID, storedTask.TaskID)
			assert.Equal(t, 100, storedTask.Quota)
			if tc.wantError == "" {
				assert.Equal(t, "replacement-native-job", storedTask.PrivateData.UpstreamTaskID)
				if tc.changed == "immediate" {
					assert.EqualValues(t, model.TaskStatusSuccess, storedTask.Status)
					assert.Equal(t, "https://cdn.example/video.mp4", storedTask.PrivateData.ResultURL)
					assert.True(t, storedTask.PrivateData.VideoTerminalConfirmed)
					require.NoError(t, db.Take(&job, job.ID).Error)
					assert.NotEmpty(t, job.OutputObjectKey, "immediate output survives later artifact storage retries")
				} else {
					assert.EqualValues(t, model.TaskStatusSubmitted, storedTask.Status)
				}
			}
			var tasks, logs int64
			require.NoError(t, db.Model(&model.Task{}).Where("task_id = ?", task.TaskID).Count(&tasks).Error)
			require.NoError(t, db.Model(&model.Log{}).Where("user_id = ?", user.Id).Count(&logs).Error)
			assert.EqualValues(t, 1, tasks, "replacement native receipt belongs to the original task")
			assert.Zero(t, logs, "recovery must not emit a second consume or refund")
			require.NoError(t, db.Take(user, user.Id).Error)
			require.NoError(t, db.Take(token, token.Id).Error)
			require.NoError(t, db.Take(&channel, channel.Id).Error)
			assert.Equal(t, 900, user.Quota)
			assert.Equal(t, 100, user.UsedQuota)
			assert.Equal(t, 1, user.RequestCount)
			assert.Zero(t, token.RemainQuota)
			assert.Equal(t, 100, token.UsedQuota)
			assert.EqualValues(t, 100, channel.UsedQuota)
		})
	}
}

func TestAsyncVideoReferenceRecoveryAdministratorReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name, stage, body string
		admin, expired    bool
		want              int
	}{
		{name: "administrator confirms unknown submission", stage: "unknown", admin: true, body: `{"confirm_upstream_checked":true}`, want: http.StatusOK},
		{name: "administrator may reconcile an expired unknown submission", stage: "unknown", admin: true, expired: true, body: `{"confirm_upstream_checked":true}`, want: http.StatusOK},
		{name: "administrator must confirm upstream verification", stage: "unknown", admin: true, body: `{}`, want: http.StatusConflict},
		{name: "owner cannot reconcile unknown submission", stage: "unknown", body: `{"confirm_upstream_checked":true}`, want: http.StatusForbidden},
		{name: "administrator can terminate an ordinary queued recovery", stage: "prepare", admin: true, body: `{"confirm_upstream_checked":true}`, want: http.StatusOK},
		{name: "owner cannot terminate an ordinary queued recovery", stage: "prepare", body: `{"confirm_upstream_checked":true}`, want: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, token := setupResponsesWSRequestTest(t)
			db := setupVideoRetryTestDatabase(t, user, token)
			require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Task{}, &model.TaskPerfSample{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.Log{}, &model.AsyncImageLogReceipt{}, &model.MediaInputObject{}, &model.CanvasGrant{}))
			require.NoError(t, db.Model(user).Updates(map[string]any{"quota": 900, "used_quota": 100, "request_count": 1}).Error)
			require.NoError(t, db.Model(token).Updates(map[string]any{"remain_quota": 0, "used_quota": 100}).Error)
			channel := model.Channel{Key: "original-upstream-key", UsedQuota: 100}
			require.NoError(t, db.Create(&channel).Error)
			now := time.Now().Unix()
			job := model.AsyncMediaJob{TaskId: model.GenerateTaskID(), IdentityHash: fmt.Sprintf("reference-reconcile-%d", user.Id), UserId: user.Id, TokenId: token.Id, ChannelId: channel.Id, Provider: "drama", Model: "seedance2.5-E", Group: "default", Status: "execution_unknown", BillingStatus: "unknown", StorageStatus: "pending", Quota: 100, AttemptGeneration: 1, ReferenceRetryCount: 1, ReferenceRecoveryStage: tc.stage, RequestCipher: []byte("encrypted-original-request"), CreatedAt: now, ExpiresAt: now + 86400, ErrorMessage: "Upstream recovery submission could not be confirmed"}
			task := model.Task{TaskID: job.TaskId, Platform: "drama", UserId: user.Id, ChannelId: channel.Id, Group: "default", Status: model.TaskStatusUnknown, Quota: 100, AttemptGeneration: 1, SubmitTime: now, PrivateData: model.TaskPrivateData{AsyncMedia: true, DurableBilling: true, SubmitAccountingRecorded: true, TokenId: token.Id, BillingSource: "wallet", Key: channel.Key}}
			if tc.expired {
				job.ExpiresAt = now - 1
			}
			if tc.stage == "prepare" {
				job.Status, job.BillingStatus, task.Status = "queued", "reserved", model.TaskStatusQueued
			}
			require.NoError(t, db.Create(&job).Error)
			require.NoError(t, db.Create(&task).Error)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set("id", user.Id)
			c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
			c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+job.TaskId+"/terminate", strings.NewReader(tc.body))
			ManageMediaTask(c, tc.admin, "terminate")
			require.Equal(t, tc.want, recorder.Code, recorder.Body.String())
			var storedTask model.Task
			var storedJob model.AsyncMediaJob
			require.NoError(t, db.Take(&storedTask, task.ID).Error)
			require.NoError(t, db.Take(&storedJob, job.ID).Error)
			wallet, quota, used, refunds := 900, 100, 100, int64(0)
			if tc.want == http.StatusOK {
				wallet, quota, used, refunds = 1000, 0, 0, 1
				assert.EqualValues(t, model.TaskStatusFailure, storedTask.Status)
				assert.Equal(t, "failed", storedJob.Status)
				assert.Equal(t, "refunded", storedJob.BillingStatus)
				assert.Equal(t, model.AsyncMediaAdminTerminatedStage, storedJob.ReferenceRecoveryStage)
				assert.Empty(t, storedJob.RequestCipher)
				repeated := httptest.NewRecorder()
				repeatContext, _ := gin.CreateTestContext(repeated)
				repeatContext.Set("id", user.Id)
				repeatContext.Params = c.Params
				repeatContext.Request = httptest.NewRequest(http.MethodPost, c.Request.URL.String(), strings.NewReader(tc.body))
				ManageMediaTask(repeatContext, tc.admin, "terminate")
				assert.Equal(t, http.StatusOK, repeated.Code, "confirmation is idempotent and cannot refund a second time")
			} else {
				assert.Equal(t, task.Status, storedTask.Status)
				assert.Equal(t, job.Status, storedJob.Status)
				assert.Equal(t, job.BillingStatus, storedJob.BillingStatus)
				assert.Equal(t, job.RequestCipher, storedJob.RequestCipher)
			}
			assert.Equal(t, quota, storedTask.Quota)
			assert.Equal(t, quota, storedJob.Quota)
			require.NoError(t, db.Take(user, user.Id).Error)
			require.NoError(t, db.Take(token, token.Id).Error)
			require.NoError(t, db.Take(&channel, channel.Id).Error)
			assert.Equal(t, wallet, user.Quota)
			assert.Equal(t, wallet-900, token.RemainQuota)
			assert.Equal(t, used, user.UsedQuota)
			assert.Equal(t, used, token.UsedQuota)
			assert.EqualValues(t, used, channel.UsedQuota)
			assert.Equal(t, 1, user.RequestCount)
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ?", user.Id).Find(&logs).Error)
			require.Len(t, logs, int(refunds))
			if len(logs) > 0 {
				assert.Equal(t, model.LogTypeRefund, logs[0].Type)
				assert.Equal(t, 100, logs[0].Quota)
			}
		})
	}
}
