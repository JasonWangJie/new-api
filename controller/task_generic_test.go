package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	taskjs "github.com/QuantumNous/new-api/relay/channel/task/jsplugin"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func setupGenericTaskTest(t *testing.T) *model.Task {
	t.Helper()
	originalDB := model.DB
	previousRedisEnabled := common.RedisEnabled
	previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	common.RedisEnabled = false
	dbType := common.DatabaseTypeSQLite
	var driver gorm.Dialector = sqlite.Open(":memory:")
	if dsn := os.Getenv("TASK_MEDIA_TEST_MYSQL_DSN"); dsn != "" {
		dbType, driver = common.DatabaseTypeMySQL, mysql.Open(dsn)
	} else if dsn := os.Getenv("TASK_MEDIA_TEST_POSTGRES_DSN"); dsn != "" {
		dbType, driver = common.DatabaseTypePostgreSQL, postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
	}
	database, err := gorm.Open(driver, &gorm.Config{})
	require.NoError(t, err)
	if dbType != common.DatabaseTypeSQLite {
		var databaseName string
		query := "SELECT DATABASE()"
		if dbType == common.DatabaseTypePostgreSQL {
			query = "SELECT current_database()"
		}
		require.NoError(t, database.Raw(query).Scan(&databaseName).Error)
		require.True(t, strings.HasPrefix(databaseName, "new_api_controller_test"), "media tests require an isolated new_api_controller_test database")
	}
	rows := []any{&model.Task{}, &model.Channel{}, &model.User{}, &model.Token{}, &model.CanvasGrant{}, &model.Option{}, &model.TaskPerfSample{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.MediaArtifactObject{}, &model.MediaRetryEvent{}, &model.MediaInputObject{}}
	for range 2 {
		require.NoError(t, database.AutoMigrate(rows...))
	}
	for _, row := range rows {
		require.NoError(t, database.Unscoped().Where("1 = 1").Delete(row).Error)
	}
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	model.DB = database
	common.SetDatabaseTypes(dbType, previousLogType)
	t.Cleanup(func() {
		for _, row := range rows {
			require.NoError(t, database.Unscoped().Where("1 = 1").Delete(row).Error)
		}
		model.DB = originalDB
		common.RedisEnabled = previousRedisEnabled
		common.SetDatabaseTypes(previousMainType, previousLogType)
		require.NoError(t, sqlDB.Close())
	})

	require.NoError(t, database.Create(&model.User{
		Id: 7, Username: "artifact-owner", Status: common.UserStatusEnabled,
		Role: common.RoleCommonUser, Group: "default",
	}).Error)
	baseURL := "https://example.com"
	require.NoError(t, database.Create(&model.Channel{
		Id: 1, Name: "artifact", Key: "key", BaseURL: &baseURL, Status: common.ChannelStatusEnabled,
	}).Error)
	task := &model.Task{
		TaskID: "task_generic", Platform: "document", UserId: 7, ChannelId: 1,
		Status: model.TaskStatusSuccess, Progress: "100%", SubmitTime: 10, FinishTime: 20,
	}
	require.NoError(t, database.Create(task).Error)
	return task
}

func allowPrivateTaskMediaTest(t *testing.T) {
	t.Helper()
	originalFetchSetting := *system_setting.GetFetchSetting()
	system_setting.GetFetchSetting().EnableSSRFProtection = true
	system_setting.GetFetchSetting().AllowPrivateIp = true
	system_setting.GetFetchSetting().AllowedPorts = []string{"1-65535"}
	t.Cleanup(func() { *system_setting.GetFetchSetting() = originalFetchSetting })
	service.InitHttpClient()
}

func taskMediaMP4Fixture() []byte {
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
	return append(video, box("mdat", []byte("video-sample"))...)
}

func TestAsyncVideoReconciliationManagementRetainsReservation(t *testing.T) {
	task := setupGenericTaskTest(t)
	now := time.Now().Unix()
	task.Status, task.Progress, task.FinishTime, task.Quota = model.TaskStatusInProgress, "40%", 0, 120
	task.PrivateData = model.TaskPrivateData{AsyncMedia: true, UpstreamTaskID: "existing-video", VideoReconciliation: &model.VideoTaskReconciliation{
		StartedAt: now - 7200, DeadlineAt: now - 3600, ManualRequired: true, Reason: "transport_error", Revision: 1,
	}}
	require.NoError(t, model.DB.Save(task).Error)
	job := model.AsyncMediaJob{TaskId: task.TaskID, IdentityHash: "reconciliation-management", UserId: task.UserId, TokenId: 2, ChannelId: task.ChannelId, Provider: "drama", Status: "reconciling", StorageStatus: "pending", BillingStatus: "reserved", ExpiresAt: now - 1, CreatedAt: now - 7200}
	require.NoError(t, model.DB.Create(&job).Error)
	require.NoError(t, model.DB.AutoMigrate(&model.TaskPerfSample{}, &model.AsyncImageTask{}))
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.AsyncImageTask{}).Error)
	for _, filter := range []string{"status=invoking", "stage=generating"} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/admin/media-tasks?media_type=video&start_date=2000-01-01&end_date=2099-01-01&"+filter, nil)
		ListMediaTasks(c, true)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var response struct {
			Data struct {
				Total int `json:"total"`
				Stats struct {
					Processing int `json:"processing"`
					Failed     int `json:"failed"`
				} `json:"stats"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		assert.Equal(t, 1, response.Data.Total, "awaiting reconciliation remains discoverable after media retention expires")
		assert.Equal(t, 1, response.Data.Stats.Processing)
		assert.Zero(t, response.Data.Stats.Failed)
	}
	for _, admin := range []bool{false, true} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		view, _, err := videoJobView(c, job, admin, false)
		require.NoError(t, err)
		assert.Equal(t, "invoking", view["status"])
		assert.Equal(t, "reserved", view["billing_status"])
		assert.Equal(t, 120, view["quota"])
		assert.Equal(t, admin, view["can_resume"])
		assert.Equal(t, admin, view["can_terminate"])
		assert.NotNil(t, view["video_reconciliation"])
	}
	for _, provider := range []string{"drama", "grok"} {
		for _, expired := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/queued/expired=%v", provider, expired), func(t *testing.T) {
				require.NoError(t, model.DB.Model(task).Update("status", model.TaskStatusQueued).Error)
				job.Provider, job.ExpiresAt = provider, now+3600
				if expired {
					job.ExpiresAt = now - 1
				}
				require.NoError(t, model.DB.Save(&job).Error)
				status, stage := "invoking", "generating"
				if provider == "drama" {
					status, stage = "queued", "queued"
				}
				for _, filter := range []string{"status=" + status, "stage=" + stage} {
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodGet, "/api/admin/media-tasks?media_type=video&start_date=2000-01-01&end_date=2099-01-01&"+filter, nil)
					ListMediaTasks(c, true)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var response struct {
						Data struct {
							Total int `json:"total"`
							Items []struct {
								Status string `json:"status"`
							} `json:"items"`
						} `json:"data"`
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					require.Equal(t, 1, response.Data.Total, recorder.Body.String())
					require.Len(t, response.Data.Items, 1)
					assert.Equal(t, status, response.Data.Items[0].Status)
				}
			})
		}
	}
	require.NoError(t, model.DB.Model(task).Update("status", model.TaskStatusInProgress).Error)
	job.Provider, job.ExpiresAt = "drama", now-1
	require.NoError(t, model.DB.Save(&job).Error)
	for _, item := range []struct {
		name   string
		admin  bool
		status int
	}{
		{"owner cannot reopen reconciliation", false, http.StatusConflict},
		{"administrator resumes existing query", true, http.StatusOK},
		{"repeated resume cannot reopen active window", true, http.StatusConflict},
	} {
		t.Run(item.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set("id", task.UserId)
			c.Params = gin.Params{{Key: "task_id", Value: task.TaskID}}
			c.Request = httptest.NewRequest(http.MethodPost, "/api/admin/media-tasks/"+task.TaskID+"/resume", nil)
			ManageMediaTask(c, item.admin, "resume")
			assert.Equal(t, item.status, recorder.Code, recorder.Body.String())
		})
	}
	var stored model.Task
	require.NoError(t, model.DB.Where("id = ?", task.ID).Take(&stored).Error)
	assert.Equal(t, task.Quota, stored.Quota)
	assert.Equal(t, task.Status, stored.Status)
	assert.Equal(t, task.AttemptGeneration, stored.AttemptGeneration)
	assert.Equal(t, "existing-video", stored.PrivateData.UpstreamTaskID)
	require.NotNil(t, stored.PrivateData.VideoReconciliation)
	assert.False(t, stored.PrivateData.VideoReconciliation.ManualRequired)
	assert.EqualValues(t, 2, stored.PrivateData.VideoReconciliation.Revision)
	assert.EqualValues(t, 1440*60, stored.PrivateData.VideoReconciliation.DeadlineAt-stored.PrivateData.VideoReconciliation.StartedAt)
}

func TestGetTaskDoesNotProjectArtifacts(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.FailReason = "https://stale-upstream.invalid/video.mp4"
	task.PrivateData = model.TaskPrivateData{
		ResultURL: "https://private-upstream.invalid/video.mp4",
		Execution: &model.TaskExecutionSnapshot{
			TaskPlugin: &model.TaskPluginSnapshot{Key: "missing-plugin", Name: "Missing"},
		},
	}
	require.NoError(t, model.DB.Save(task).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", 7)
	c.Params = gin.Params{{Key: "key", Value: task.TaskID}}
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID, nil)

	GetTask(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, task.TaskID, response["task_id"])
	assert.NotContains(t, response, "artifacts")
	assert.NotContains(t, recorder.Body.String(), "upstream.invalid")
}

func TestGetTaskArtifactsReturnsEmptyForLegacyTask(t *testing.T) {
	task := setupGenericTaskTest(t)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", task.UserId)
	c.Params = gin.Params{{Key: "key", Value: task.TaskID}}
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID+"/artifacts", nil)

	GetTaskArtifacts(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
	var response struct {
		TaskID    string                 `json:"task_id"`
		Artifacts []taskArtifactResponse `json:"artifacts"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, task.TaskID, response.TaskID)
	assert.Empty(t, response.Artifacts)
}

func TestTaskArtifactAuthorizationKeepsForeignTasksHidden(t *testing.T) {
	task := setupGenericTaskTest(t)

	commonUser, _ := gin.CreateTestContext(httptest.NewRecorder())
	commonUser.Set("id", 8)
	commonUser.Set("role", common.RoleCommonUser)
	_, exists, err := getTaskForArtifactRequest(commonUser, task.TaskID)
	require.NoError(t, err)
	assert.False(t, exists)

	admin, _ := gin.CreateTestContext(httptest.NewRecorder())
	admin.Set("id", 8)
	admin.Set("role", common.RoleAdminUser)
	found, exists, err := getTaskForArtifactRequest(admin, task.TaskID)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, task.TaskID, found.TaskID)

	apiToken, _ := gin.CreateTestContext(httptest.NewRecorder())
	apiToken.Set("id", 8)
	apiToken.Set("role", common.RoleRootUser)
	apiToken.Set("token_id", 99)
	_, exists, err = getTaskForArtifactRequest(apiToken, task.TaskID)
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestDashboardTaskArtifactsReturnsLegacyCapabilityWithoutUpstreamURL(t *testing.T) {
	task := setupGenericTaskTest(t)
	previousSecret := common.CryptoSecret
	previousPublicAddress := system_setting.TaskPublicAddress
	common.CryptoSecret = "controller-task-artifact-access-secret"
	system_setting.TaskPublicAddress = "https://gateway.example/prefix"
	t.Cleanup(func() {
		common.CryptoSecret = previousSecret
		system_setting.TaskPublicAddress = previousPublicAddress
	})
	task.Action = constant.TaskActionTextToVideo
	task.FailReason = "https://upstream.invalid/private-video.mp4?signature=secret"
	require.NoError(t, model.DB.Save(task).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", task.UserId)
	c.Set("role", common.RoleCommonUser)
	c.Params = gin.Params{{Key: "task_id", Value: task.TaskID}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/task/"+task.TaskID+"/artifacts", nil)

	GetDashboardTaskArtifacts(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Artifacts        []taskArtifactResponse `json:"artifacts"`
			LegacyContentURL string                 `json:"legacy_content_url"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Empty(t, response.Data.Artifacts)
	contentURL, err := url.Parse(response.Data.LegacyContentURL)
	require.NoError(t, err)
	assert.Equal(t, "/prefix/v1/tasks/"+task.TaskID+"/artifacts/video/content", contentURL.Path)
	assert.True(t, service.VerifyTaskArtifactAccess(
		contentURL.Query().Get(service.TaskArtifactAccessQueryParameter),
		task.TaskID,
		"video",
	))
	assert.NotContains(t, recorder.Body.String(), "upstream.invalid")
	assert.NotContains(t, recorder.Body.String(), "signature=secret")
}

func TestTaskArtifactAccessRequiresActiveOwner(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.Action = constant.TaskActionTextToVideo
	task.FailReason = "https://upstream.invalid/private-video.mp4"
	require.NoError(t, model.DB.Save(task).Error)
	require.NoError(t, model.DB.Model(&model.User{}).
		Where("id = ?", task.UserId).
		Update("status", common.UserStatusDisabled).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.TaskArtifactAccessContextKey, true)
	c.Params = gin.Params{
		{Key: "key", Value: task.TaskID},
		{Key: "artifact_key", Value: "video"},
	}
	c.Request = httptest.NewRequest(
		http.MethodGet,
		"/v1/tasks/"+task.TaskID+"/artifacts/video/content",
		nil,
	)

	TaskArtifactContent(c)

	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
}

func TestTaskArtifactAccessRejectsAmbiguousHistoricalTaskID(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.Action = constant.TaskActionTextToVideo
	task.FailReason = "https://first-upstream.invalid/video.mp4"
	require.NoError(t, model.DB.Save(task).Error)
	require.NoError(t, model.DB.Create(&model.User{
		Id: 8, Username: "other-artifact-owner", Status: common.UserStatusEnabled,
		Role: common.RoleCommonUser, Group: "default", AffCode: "artifact-owner-8",
	}).Error)
	require.NoError(t, model.DB.Create(&model.Task{
		TaskID: task.TaskID, Platform: task.Platform, UserId: 8, ChannelId: task.ChannelId,
		Action: constant.TaskActionTextToVideo, Status: model.TaskStatusSuccess,
		FailReason: "https://second-upstream.invalid/video.mp4",
	}).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.TaskArtifactAccessContextKey, true)
	c.Params = gin.Params{
		{Key: "key", Value: task.TaskID},
		{Key: "artifact_key", Value: "video"},
	}
	c.Request = httptest.NewRequest(
		http.MethodGet,
		"/v1/tasks/"+task.TaskID+"/artifacts/video/content",
		nil,
	)

	TaskArtifactContent(c)

	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), "upstream.invalid")
}

func TestLegacyVideoArtifactContentUsesGetResultURL(t *testing.T) {
	task := setupGenericTaskTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "bytes=0-3", r.Header.Get("Range"))
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-3/4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("data"))
	}))
	defer upstream.Close()
	allowPrivateTaskMediaTest(t)

	task.Action = constant.TaskActionTextToVideo
	task.PrivateData.ResultURL = upstream.URL
	task.FailReason = "https://stale.invalid/legacy-fallback.mp4"
	require.NoError(t, model.DB.Save(task).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.TaskArtifactAccessContextKey, true)
	c.Params = gin.Params{
		{Key: "key", Value: task.TaskID},
		{Key: "artifact_key", Value: "video"},
	}
	c.Request = httptest.NewRequest(
		http.MethodGet,
		"/v1/tasks/"+task.TaskID+"/artifacts/video/content",
		nil,
	)
	c.Request.Header.Set("Range", "bytes=0-3")

	TaskArtifactContent(c)

	assert.Equal(t, http.StatusPartialContent, recorder.Code)
	assert.Equal(t, "data", recorder.Body.String())
	assert.Equal(t, "bytes 0-3/4", recorder.Header().Get("Content-Range"))
}

func TestDisabledArtifactStorePreservesPluginUpstreamContent(t *testing.T) {
	task := setupGenericTaskTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "provider-key", r.Header.Get("x-goog-api-key"))
		assert.Equal(t, "bytes=0-13", r.Header.Get("Range"))
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-13/14")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("artifact-bytes"))
	}))
	defer upstream.Close()
	allowPrivateTaskMediaTest(t)
	previousMemoryCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled = previousMemoryCache })

	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{
		"type":     constant.ChannelTypeGemini,
		"key":      "provider-key",
		"base_url": upstream.URL,
	}).Error)
	task.Platform = constant.TaskPlatform("google")
	task.PrivateData.Execution = &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{
		Key: "google", Name: "Google Veo (Gemini API)", Version: "1.0.0", APIVersion: 1,
	}}
	task.SetData(map[string]any{"response": map[string]any{
		"generateVideoResponse": map[string]any{
			"generatedVideos": []any{map[string]any{"video": map[string]any{"uri": upstream.URL}}},
		},
	}})
	require.NoError(t, model.DB.Save(task).Error)
	require.False(t, service.GetTaskArtifactStore().Enabled())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.TaskArtifactAccessContextKey, true)
	c.Params = gin.Params{
		{Key: "key", Value: task.TaskID},
		{Key: "artifact_key", Value: "video"},
	}
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID+"/artifacts/video/content", nil)
	c.Request.Header.Set("Range", "bytes=0-13")

	TaskArtifactContent(c)

	assert.Equal(t, http.StatusPartialContent, recorder.Code)
	assert.Equal(t, "artifact-bytes", recorder.Body.String())
	assert.Equal(t, "video/mp4", recorder.Header().Get("Content-Type"))
	assert.Equal(t, "bytes 0-13/14", recorder.Header().Get("Content-Range"))
}

func TestProjectedTaskArtifactValidationRejectsAmbiguousIdentity(t *testing.T) {
	validated, err := validateProjectedTaskArtifacts([]relaychannel.TaskArtifact{
		{Key: "video-main", Type: "video", MimeType: "video/mp4"},
		{Key: "cover.main", Type: "image", MimeType: "image/png"},
	})
	require.NoError(t, err)
	require.Len(t, validated, 2)
	assert.Equal(t, "video-main", validated[0].Key)

	for _, artifacts := range [][]relaychannel.TaskArtifact{
		{{Key: "../video", Type: "video"}},
		{{Key: "video/0", Type: "video"}},
		{{Key: "video-main", Type: "video"}, {Key: "video-main", Type: "image"}},
		{{Key: "video-main", Type: "unknown"}},
		{{Key: "video-main", Type: "video", MimeType: "video/mp4\r\nX-Test: injected"}},
	} {
		_, err := validateProjectedTaskArtifacts(artifacts)
		assert.ErrorIs(t, err, errTaskArtifactPlugin)
	}
}

func TestProxyTaskMediaForwardsRangeAndFiltersResponseHeaders(t *testing.T) {
	task := setupGenericTaskTest(t)
	var receivedRange, receivedAuthorization string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRange = r.Header.Get("Range")
		receivedAuthorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Set-Cookie", "provider=secret")
		w.Header().Set("WWW-Authenticate", "Bearer provider")
		w.Header().Set("X-Provider-Secret", "hidden")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("data"))
	}))
	defer upstream.Close()

	allowPrivateTaskMediaTest(t)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/task_generic/artifacts/video-main/content", nil)
	c.Request.Header.Set("Range", "bytes=0-3")

	err := proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{
		URL:     upstream.URL,
		Method:  http.MethodGet,
		Headers: map[string]string{"Authorization": "Bearer provider-secret"},
	})

	require.NoError(t, err)
	assert.Equal(t, http.StatusPartialContent, recorder.Code)
	assert.Equal(t, "data", recorder.Body.String())
	assert.Equal(t, "bytes=0-3", receivedRange)
	assert.Equal(t, "Bearer provider-secret", receivedAuthorization)
	assert.Equal(t, "bytes 0-3/10", recorder.Header().Get("Content-Range"))
	assert.Equal(t, "bytes", recorder.Header().Get("Accept-Ranges"))
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
	assert.Equal(t, "sandbox; default-src 'none'", recorder.Header().Get("Content-Security-Policy"))
	assert.Equal(t, "no-referrer", recorder.Header().Get("Referrer-Policy"))
	assert.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"))
	assert.Empty(t, recorder.Header().Get("Set-Cookie"))
	assert.Empty(t, recorder.Header().Get("WWW-Authenticate"))
	assert.Empty(t, recorder.Header().Get("X-Provider-Secret"))
}

func TestProxyTaskMediaPassesThroughUnsatisfiedRange(t *testing.T) {
	task := setupGenericTaskTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes */10")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer upstream.Close()

	allowPrivateTaskMediaTest(t)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)

	require.NoError(t, proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{
		URL: upstream.URL, Method: http.MethodGet,
	}))
	assert.Equal(t, http.StatusRequestedRangeNotSatisfiable, recorder.Code)
	assert.Equal(t, "bytes */10", recorder.Header().Get("Content-Range"))
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
}

func TestTaskMediaResponseHeaderTimeoutDoesNotTruncateBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(75 * time.Millisecond)
		_, _ = w.Write([]byte("complete-body"))
	}))
	defer upstream.Close()

	request, err := http.NewRequest(http.MethodGet, upstream.URL, nil)
	require.NoError(t, err)
	response, err := doTaskMediaRequest(upstream.Client(), request, 20*time.Millisecond)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	assert.Equal(t, "complete-body", string(body))
}

func TestTaskMediaResponseHeaderTimeoutCancelsBeforeHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(75 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	}))
	defer upstream.Close()

	request, err := http.NewRequest(http.MethodGet, upstream.URL, nil)
	require.NoError(t, err)
	_, err = doTaskMediaRequest(upstream.Client(), request, 10*time.Millisecond)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestWriteVideoDataURLStreamsAndSupportsHead(t *testing.T) {
	const dataURL = "data:video/mp4;base64,Y29tcGxldGUtYm9keQ=="

	getRecorder := httptest.NewRecorder()
	getContext, _ := gin.CreateTestContext(getRecorder)
	getContext.Request = httptest.NewRequest(http.MethodGet, "/content", nil)
	require.NoError(t, writeVideoDataURL(getContext, dataURL))
	assert.Equal(t, http.StatusOK, getRecorder.Code)
	assert.Equal(t, "complete-body", getRecorder.Body.String())
	assert.Equal(t, "13", getRecorder.Header().Get("Content-Length"))

	headRecorder := httptest.NewRecorder()
	headContext, _ := gin.CreateTestContext(headRecorder)
	headContext.Request = httptest.NewRequest(http.MethodHead, "/content", nil)
	require.NoError(t, writeVideoDataURL(headContext, dataURL))
	assert.Equal(t, http.StatusOK, headRecorder.Code)
	assert.Empty(t, headRecorder.Body.String())
	assert.Equal(t, "13", headRecorder.Header().Get("Content-Length"))
}

func TestWriteVideoDataURLRejectsOversizedPayloadBeforeDecode(t *testing.T) {
	previousLimit := taskMediaDataURLMaxEncodedBytes
	taskMediaDataURLMaxEncodedBytes = 32
	t.Cleanup(func() { taskMediaDataURLMaxEncodedBytes = previousLimit })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)

	err := writeVideoDataURL(c, "data:video/mp4;base64,"+strings.Repeat("A", 64))

	assert.ErrorIs(t, err, errTaskMediaRequestRejected)
	assert.Empty(t, recorder.Header().Get("Content-Type"))
}

func TestProxyTaskMediaAllowsOnlyCredentiallessCrossOriginRedirect(t *testing.T) {
	task := setupGenericTaskTest(t)
	var destinationAuthorization, destinationProviderKey, destinationRange string
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destinationAuthorization = r.Header.Get("Authorization")
		destinationProviderKey = r.Header.Get("X-Provider-Key")
		destinationRange = r.Header.Get("Range")
		_, _ = w.Write([]byte("redirected"))
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	defer source.Close()
	allowPrivateTaskMediaTest(t)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)
	c.Request.Header.Set("Range", "bytes=0-3")

	err := proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{
		URL: source.URL, Method: http.MethodGet, Credentialless: true,
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "redirected", recorder.Body.String())
	assert.Empty(t, destinationAuthorization)
	assert.Equal(t, "bytes=0-3", destinationRange)

	destinationRange = ""
	rejectedRecorder := httptest.NewRecorder()
	rejectedContext, _ := gin.CreateTestContext(rejectedRecorder)
	rejectedContext.Request = httptest.NewRequest(http.MethodGet, "/content", nil)
	err = proxyTaskMedia(rejectedContext, task, &relaychannel.TaskContentRequest{
		URL: source.URL, Method: http.MethodGet,
		Headers: map[string]string{"Authorization": "Bearer provider-secret"},
	})
	var proxyErr *taskMediaProxyError
	require.ErrorAs(t, err, &proxyErr)
	assert.Equal(t, "artifact_request_rejected", proxyErr.code)
	assert.Empty(t, destinationRange)

	// Dynamic upstream downloads may start with same-origin credentials and
	// continue at a public CDN. The redirected request must lose every secret.
	task.PrivateData.UpstreamAsync = &relaydto.UpstreamAsyncProfile{}
	redirectedRecorder := httptest.NewRecorder()
	redirectedContext, _ := gin.CreateTestContext(redirectedRecorder)
	redirectedContext.Request = httptest.NewRequest(http.MethodGet, "/content", nil)
	redirectedContext.Request.Header.Set("Range", "bytes=0-3")
	require.NoError(t, proxyTaskMedia(redirectedContext, task, &relaychannel.TaskContentRequest{
		URL: source.URL, Method: http.MethodGet,
		Headers: map[string]string{"Authorization": "Bearer provider-secret", "X-Provider-Key": "private"},
	}))
	assert.Equal(t, http.StatusOK, redirectedRecorder.Code)
	assert.Equal(t, "redirected", redirectedRecorder.Body.String())
	assert.Empty(t, destinationAuthorization)
	assert.Empty(t, destinationProviderKey)
	assert.Equal(t, "bytes=0-3", destinationRange)
}

func TestProxyTaskMediaYuxiboxPublicHTTPSRedirect(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.Platform = "yuxibox"
	previousCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled = previousCache })
	const origin = "https://8.8.8.8"
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Update("base_url", origin).Error)
	previousFetch := *system_setting.GetFetchSetting()
	t.Cleanup(func() { *system_setting.GetFetchSetting() = previousFetch })
	*system_setting.GetFetchSetting() = system_setting.FetchSetting{
		EnableSSRFProtection: true, ApplyIPFilterForDomain: true, AllowedPorts: []string{"443"},
	}
	service.InitHttpClient()

	var target string
	var receivedSource, receivedDestination http.Header
	var persistedVideo []byte
	var requestMethods []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestMethods = append(requestMethods, r.Method)
		if r.URL.Path == "/provider/content" || r.URL.Path == "/v1/videos/upstream-h3/content" {
			receivedSource = r.Header.Clone()
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://1.1.1.1/result", http.StatusFound)
			return
		}
		receivedDestination = r.Header.Clone()
		w.Header().Set("Content-Type", "video/mp4")
		if r.URL.Path == "/persisted.mp4" {
			w.Header().Set("Content-Length", fmt.Sprint(len(persistedVideo)))
			_, _ = w.Write(persistedVideo)
			return
		}
		w.Header().Set("Content-Length", "4")
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.WriteHeader(http.StatusPartialContent)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("data"))
		}
	}))
	defer upstream.Close()
	// Keep public HTTPS URLs and run the real redirect policy, but route test
	// connections to the local TLS fixture without external network requests.
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	require.NotEmpty(t, upstream.Certificate().DNSNames)
	transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	transport.TLSClientConfig.ServerName = upstream.Certificate().DNSNames[0]
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
	}
	protected := service.GetSSRFProtectedHTTPClient()
	previousTransport := protected.Transport
	relayClient := service.GetHttpClient()
	previousRelayTransport := relayClient.Transport
	protected.Transport = transport
	relayClient.Transport = transport
	t.Cleanup(func() {
		protected.Transport = previousTransport
		relayClient.Transport = previousRelayTransport
		transport.CloseIdleConnections()
	})

	for _, sample := range []struct {
		name, method, target, insecureSetting, initialURL string
		rejected                                          bool
	}{
		{name: "GET preserves range without secrets", method: http.MethodGet, target: "https://1.1.1.1/result"},
		{name: "HEAD preserves range without secrets", method: http.MethodHead, target: "https://1.1.1.1/result"},
		{name: "same CDN redirect does not restore secrets", method: http.MethodGet, target: "https://1.1.1.1/redirect"},
		{name: "HTTP rejected", method: http.MethodGet, target: "http://1.1.1.1/result", rejected: true},
		{name: "private target rejected", method: http.MethodGet, target: "https://127.0.0.1/result", rejected: true},
		{name: "SSRF disabled rejected", method: http.MethodGet, target: "https://1.1.1.1/result", insecureSetting: "disabled", rejected: true},
		{name: "private fetch enabled rejected", method: http.MethodGet, target: "https://1.1.1.1/result", insecureSetting: "private", rejected: true},
		{name: "DNS protection disabled rejected", method: http.MethodGet, target: "https://1.1.1.1/result", insecureSetting: "dns", rejected: true},
		{name: "initial cross-origin URL rejected", method: http.MethodGet, initialURL: "https://1.1.1.1/provider/content", rejected: true},
		{name: "initial HTTP URL rejected", method: http.MethodGet, initialURL: "http://8.8.8.8/provider/content", rejected: true},
	} {
		t.Run(sample.name, func(t *testing.T) {
			fetchSetting := system_setting.GetFetchSetting()
			fetchSetting.EnableSSRFProtection = sample.insecureSetting != "disabled"
			fetchSetting.AllowPrivateIp = sample.insecureSetting == "private"
			fetchSetting.ApplyIPFilterForDomain = sample.insecureSetting != "dns"
			target, receivedSource, receivedDestination = sample.target, nil, nil
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(sample.method, "/content", nil)
			c.Request.Header.Set("Range", "bytes=0-3")
			c.Request.Header.Set("If-Range", "etag-fixture")
			c.Request.Header.Set("Authorization", "Bearer client-secret")
			initialURL := origin + "/provider/content"
			if sample.initialURL != "" {
				initialURL = sample.initialURL
			}
			err := proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{
				URL: initialURL, Method: sample.method,
				Headers: map[string]string{"Authorization": "Bearer provider-secret", "X-Provider-Key": "private", "Cookie": "session=secret"},
			})
			if sample.initialURL != "" {
				assert.ErrorIs(t, err, errTaskMediaRequestRejected)
				assert.Nil(t, receivedSource, "initial URL rejection must happen before sending credentials")
				return
			}
			require.NotNil(t, receivedSource, "initial request failed: %v", err)
			assert.Equal(t, "Bearer provider-secret", receivedSource.Get("Authorization"))
			if sample.rejected {
				assert.ErrorIs(t, err, errTaskMediaRequestRejected)
				assert.Nil(t, receivedDestination, "rejected targets must not receive a request")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, http.StatusPartialContent, recorder.Code)
			assert.Equal(t, "bytes 0-3/10", recorder.Header().Get("Content-Range"))
			assert.Equal(t, "4", recorder.Header().Get("Content-Length"))
			if sample.method == http.MethodHead {
				assert.Empty(t, recorder.Body.String())
			} else {
				assert.Equal(t, "data", recorder.Body.String())
			}
			assert.Equal(t, "bytes=0-3", receivedDestination.Get("Range"))
			assert.Equal(t, "etag-fixture", receivedDestination.Get("If-Range"))
			for _, name := range []string{"Authorization", "X-Provider-Key", "Cookie"} {
				assert.Empty(t, receivedDestination.Get(name), name+" must not cross origins")
			}
		})
	}
	t.Run("H3 content redirect persists a validated video", func(t *testing.T) {
		previousRegistry := pluginruntime.DefaultRegistry
		pluginruntime.DefaultRegistry = pluginruntime.NewRegistry()
		t.Cleanup(func() { pluginruntime.DefaultRegistry = previousRegistry })
		source, err := builtinplugins.Source("yuxibox")
		require.NoError(t, err)
		plugin, err := pluginruntime.DefaultRegistry.RegisterFactory(source, pluginruntime.Options{Key: "yuxibox"})
		require.NoError(t, err)
		t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "yuxibox-storage")
		t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "yuxibox-storage:"+base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))))
		cfg := service.DefaultMediaRuntimeConfig()
		cfg.VideoAsyncEnabled, cfg.LocalPath, cfg.MaxFileBytes = true, t.TempDir(), 4096
		require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))
		setting := `{"task_plugin_key":"yuxibox"}`
		baseURL := origin
		frozen := model.Channel{Id: task.ChannelId, Type: constant.ChannelTypeTaskPlugin, Key: "channel-key", BaseURL: &baseURL, Setting: &setting}
		channelBytes, err := common.Marshal(frozen)
		require.NoError(t, err)
		channelCipher, err := service.EncryptImagePayload(channelBytes, "media-channel:"+task.TaskID)
		require.NoError(t, err)
		job := model.AsyncMediaJob{
			TaskId: task.TaskID, IdentityHash: "yuxibox-h3-storage", UserId: task.UserId, TokenId: 2, ChannelId: task.ChannelId,
			Provider: "yuxibox", Model: "minimax-h3-15s", Status: "submitted", StorageStatus: "saving", BillingStatus: "settled",
			ChannelCipher: channelCipher, LeaseToken: "yuxibox-storage-lease", ExpiresAt: time.Now().Unix() + 3600,
		}
		require.NoError(t, model.DB.Create(&job).Error)
		task.PrivateData = model.TaskPrivateData{
			AsyncMedia: true, UpstreamTaskID: "upstream-h3", Key: "original-key",
			Execution: &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{Key: "yuxibox", Version: plugin.Meta.Version, APIVersion: 1}},
		}
		task.Properties.OriginModelName, task.Properties.UpstreamModelName = "minimax-h3-15s", "minimax-h3-15s"
		task.Data = []byte(`{"id":"upstream-h3","status":"completed"}`)
		require.NoError(t, model.DB.Save(task).Error)
		captured, err := service.CaptureAsyncMediaOutput(t.Context(), task)
		require.NoError(t, err)
		require.True(t, captured)
		require.NoError(t, model.DB.First(&job, job.ID).Error)
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{"key": "rotated-key", "base_url": "https://9.9.9.9"}).Error)
		target, persistedVideo = "https://1.1.1.1/persisted.mp4", taskMediaMP4Fixture()
		receivedSource, receivedDestination, requestMethods = nil, nil, nil
		require.NoError(t, PersistAsyncVideo(t.Context(), job, task))
		assert.Equal(t, []string{http.MethodGet, http.MethodGet}, requestMethods, "storage uses the original content endpoint and CDN without another generation or poll")
		assert.Equal(t, "Bearer original-key", receivedSource.Get("Authorization"))
		assert.Empty(t, receivedDestination.Get("Authorization"), "the public CDN must not receive the channel credential")
		ref, err := service.GetTaskArtifactStore().Resolve(task, "video")
		require.NoError(t, err)
		require.NotNil(t, ref)
		assert.EqualValues(t, len(persistedVideo), ref.Size)
		assert.Equal(t, "video/mp4", ref.MimeType)
		stored, err := os.ReadFile(filepath.Join(ref.Bucket, ref.ObjectKey))
		require.NoError(t, err)
		assert.Equal(t, persistedVideo, stored)
		require.NoError(t, model.DB.First(&job, job.ID).Error)
		assert.JSONEq(t, `["video"]`, job.ArtifactKeys)
	})
}

type taskMediaRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip taskMediaRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestPersistAsyncVideoDownloadsDramaDirectResult(t *testing.T) {
	task := setupGenericTaskTest(t)
	previousRegistry, previousCache := pluginruntime.DefaultRegistry, common.MemoryCacheEnabled
	pluginruntime.DefaultRegistry, common.MemoryCacheEnabled = pluginruntime.NewRegistry(), false
	t.Cleanup(func() { pluginruntime.DefaultRegistry, common.MemoryCacheEnabled = previousRegistry, previousCache })
	source, err := builtinplugins.Source("drama")
	require.NoError(t, err)
	plugin, err := pluginruntime.DefaultRegistry.RegisterFactory(source, pluginruntime.Options{Key: "drama"})
	require.NoError(t, err)

	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "drama-storage")
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "drama-storage:"+base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))))
	cfg := service.DefaultMediaRuntimeConfig()
	cfg.VideoAsyncEnabled, cfg.LocalPath, cfg.MaxFileBytes = true, t.TempDir(), 4096
	require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))

	baseURL, setting := "https://drama.dafeiyangapi.top", `{"task_plugin_key":"drama"}`
	frozen := model.Channel{Id: task.ChannelId, Type: constant.ChannelTypeTaskPlugin, Key: "channel-key", BaseURL: &baseURL, Setting: &setting}
	channelBytes, err := common.Marshal(frozen)
	require.NoError(t, err)
	channelCipher, err := service.EncryptImagePayload(channelBytes, "media-channel:"+task.TaskID)
	require.NoError(t, err)
	job := model.AsyncMediaJob{
		TaskId: task.TaskID, IdentityHash: "drama-direct-storage", UserId: task.UserId, TokenId: 2, ChannelId: task.ChannelId,
		Provider: "drama", Model: "seedance2.5-A", Status: "submitted", StorageStatus: "saving", BillingStatus: "settled",
		ChannelCipher: channelCipher, LeaseToken: "drama-storage-lease", ExpiresAt: time.Now().Unix() + 3600,
	}
	require.NoError(t, model.DB.Create(&job).Error)
	const resultURL = "https://v26-octo-download.jianying.com/video.mp4?signature=test"
	task.Platform = "drama"
	task.Properties.OriginModelName, task.Properties.UpstreamModelName = "seedance2.5-A", "seedance2.5-A"
	task.PrivateData = model.TaskPrivateData{
		AsyncMedia: true, UpstreamTaskID: "drama-job", Key: "original-key",
		Execution: &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{Key: "drama", Version: plugin.Meta.Version, APIVersion: 1}},
	}
	task.Data = []byte(`{"id":"drama-job","status":"completed","metadata":{"url":"` + resultURL + `"}}`)
	require.NoError(t, model.DB.Save(task).Error)
	captured, err := service.CaptureAsyncMediaOutput(t.Context(), task)
	require.NoError(t, err)
	require.True(t, captured)
	require.NoError(t, model.DB.First(&job, job.ID).Error)
	task.Data = nil

	previousFetch := *system_setting.GetFetchSetting()
	// The fake transport keeps the entire fixture independent of external DNS and HTTP.
	*system_setting.GetFetchSetting() = system_setting.FetchSetting{EnableSSRFProtection: true, AllowedPorts: []string{"443"}}
	t.Cleanup(func() { *system_setting.GetFetchSetting() = previousFetch })
	service.InitHttpClient()
	client := service.GetSSRFProtectedHTTPClient()
	previousTransport := client.Transport
	t.Cleanup(func() { client.Transport = previousTransport })
	video := taskMediaMP4Fixture()
	var downloads atomic.Int32
	client.Transport = taskMediaRoundTripper(func(request *http.Request) (*http.Response, error) {
		downloads.Add(1)
		assert.Equal(t, http.MethodGet, request.Method)
		if request.URL.String() != resultURL {
			return nil, fmt.Errorf("unexpected video download URL %q", request.URL)
		}
		assert.Empty(t, request.Header.Get("Authorization"))
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"video/mp4"}},
			Body: io.NopCloser(bytes.NewReader(video)), ContentLength: int64(len(video)),
		}, nil
	})

	require.NoError(t, PersistAsyncVideo(t.Context(), job, task))
	assert.EqualValues(t, 1, downloads.Load())
	ref, err := service.GetTaskArtifactStore().Resolve(task, "video")
	require.NoError(t, err)
	require.NotNil(t, ref)
	assert.Equal(t, "video/mp4", ref.MimeType)
	stored, err := os.ReadFile(filepath.Join(ref.Bucket, ref.ObjectKey))
	require.NoError(t, err)
	assert.Equal(t, video, stored)
	require.NoError(t, model.DB.First(&job, job.ID).Error)
	assert.JSONEq(t, `["video"]`, job.ArtifactKeys)
}

func TestPersistAsyncVideoRefreshesDynamicResultURL(t *testing.T) {
	task := setupGenericTaskTest(t)
	connection, err := model.DB.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	allowPrivateTaskMediaTest(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Option{}, &model.TaskPerfSample{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.MediaArtifactObject{}))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "test")
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "test:"+base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))))
	cfg := service.DefaultMediaRuntimeConfig()
	cfg.VideoAsyncEnabled, cfg.LocalPath, cfg.MaxFileBytes = true, t.TempDir(), 4096
	require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))

	video := taskMediaMP4Fixture()

	var upstream *httptest.Server
	polls, freshDownloads, staleDownloads := 0, 0, 0
	upstream = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/tasks/vendor-1":
			polls++
			assert.Equal(t, "Bearer frozen-key", request.Header.Get("Authorization"))
			_, _ = io.WriteString(writer, `{"status":"done","url":"`+upstream.URL+`/fresh"}`)
		case "/fresh":
			freshDownloads++
			writer.Header().Set("Content-Type", "video/mp4")
			_, _ = writer.Write(video)
		case "/stale":
			staleDownloads++
			writer.WriteHeader(http.StatusGone)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	var profile relaydto.UpstreamAsyncProfile
	require.NoError(t, common.Unmarshal([]byte(`{"id":"video-job","media_type":"video","models":["mapped"],"operations":["generate"],"submit":{"task_id_path":"id"},"poll":{"request":{"method":"GET","path":"/tasks/{task_id}","headers":{"Authorization":"Bearer {api_key}"}},"response":{"status_path":"status","status_values":{"succeeded":["done"],"failed":["failed"]},"result_path":"url"}}}`), &profile))
	require.NoError(t, (&relaydto.UpstreamAsyncConfig{Profiles: []relaydto.UpstreamAsyncProfile{profile}}).Validate())
	frozen := model.Channel{Id: task.ChannelId, Type: constant.ChannelTypeKling, Key: "frozen-key", BaseURL: &upstream.URL}
	channelBytes, err := common.Marshal(frozen)
	require.NoError(t, err)
	channelCipher, err := service.EncryptImagePayload(channelBytes, "media-channel:"+task.TaskID)
	require.NoError(t, err)
	job := model.AsyncMediaJob{TaskId: task.TaskID, IdentityHash: "dynamic-refresh", UserId: task.UserId, TokenId: 2, ChannelId: task.ChannelId, Status: "submitted", StorageStatus: "failed", ChannelCipher: channelCipher, ExpiresAt: time.Now().Unix() + 3600}
	require.NoError(t, model.DB.Create(&job).Error)
	task.Platform = constant.TaskPlatform("kling")
	task.PrivateData = model.TaskPrivateData{
		AsyncMedia: true, UpstreamTaskID: "vendor-1", ResultURL: upstream.URL + "/stale",
		UpstreamAsync: &profile, Key: "frozen-key",
		UpstreamAsyncResponse: []byte(`{"status":"done","url":"https://cdn.example.com/stale.mp4","padding":"` + strings.Repeat("p", 200) + `"}`),
		Execution:             &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{Key: "kling"}},
	}
	task.Properties.OriginModelName, task.Properties.UpstreamModelName = "client-model", "mapped"
	require.NoError(t, model.DB.Save(task).Error)
	captured, err := service.CaptureAsyncMediaOutput(t.Context(), task)
	require.NoError(t, err)
	require.True(t, captured)
	require.NoError(t, model.DB.First(&job, job.ID).Error)

	require.NoError(t, PersistAsyncVideo(t.Context(), job, task))
	assert.Equal(t, 1, polls)
	assert.Equal(t, upstream.URL+"/fresh", task.PrivateData.ResultURL)
	_, err = task.PrivateData.Value()
	require.NoError(t, err, "refresh must not corrupt the original private response when the new JSON is shorter")
	assert.Equal(t, 1, freshDownloads)
	assert.Zero(t, staleDownloads)
	ref, err := service.GetTaskArtifactStore().Resolve(task, "video")
	require.NoError(t, err)
	require.NotNil(t, ref)
	assert.EqualValues(t, len(video), ref.Size)
}

func TestWolongVideoContentRefreshesSignedResults(t *testing.T) {
	task := setupGenericTaskTest(t)
	previousRegistry, previousCache := pluginruntime.DefaultRegistry, common.MemoryCacheEnabled
	pluginruntime.DefaultRegistry, common.MemoryCacheEnabled = pluginruntime.NewRegistry(), false
	t.Cleanup(func() { pluginruntime.DefaultRegistry, common.MemoryCacheEnabled = previousRegistry, previousCache })
	source, err := builtinplugins.Source("wolong")
	require.NoError(t, err)
	plugin, err := pluginruntime.DefaultRegistry.RegisterFactory(source, pluginruntime.Options{Key: "wolong"})
	require.NoError(t, err)
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "wolong-storage")
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "wolong-storage:"+base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))))
	cfg := service.DefaultMediaRuntimeConfig()
	cfg.VideoAsyncEnabled, cfg.LocalPath, cfg.MaxFileBytes = true, t.TempDir(), 4096
	require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))

	baseURL, setting := "https://8.8.8.8", `{"task_plugin_key":"wolong"}`
	frozen := model.Channel{Id: task.ChannelId, Type: constant.ChannelTypeTaskPlugin, Key: "original-key", BaseURL: &baseURL, Setting: &setting}
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{"type": frozen.Type, "base_url": baseURL, "key": frozen.Key, "setting": setting}).Error)
	task.Platform, task.Quota = "wolong", 1234
	task.Properties.OriginModelName, task.Properties.UpstreamModelName = "haya-mo-seedance-25", "haya-mo-seedance-25"
	task.PrivateData = model.TaskPrivateData{Key: "original-key", UpstreamTaskID: "upstream-wolong", ResultURL: baseURL + "/expired.mp4", Execution: &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{Key: "wolong", Version: plugin.Meta.Version, APIVersion: 1}}}
	task.Data = []byte(`{"ok":true,"task":{"id":"upstream-wolong","status":"succeeded","data":[{"mime":"video/mp4","url":"/expired.mp4?token=expired"}]}}`)
	require.NoError(t, model.DB.Save(task).Error)
	before := append([]byte(nil), task.Data...)

	video := taskMediaMP4Fixture()
	polls, downloads, rejectedCalls := 0, 0, 0
	queryStatus, queryID := "succeeded", "upstream-wolong"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/tasks/upstream-wolong":
			polls++
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "Bearer original-key", r.Header.Get("Authorization"))
			assert.Empty(t, r.Header.Get("Range"), "client ranges apply only to media bytes")
			_, _ = fmt.Fprintf(w, `{"ok":true,"task":{"id":%q,"status":%q,"progress":100,"data":[{"mime":"video/mp4","url":"/media/fresh.mp4?token=fresh-%d"}]}}`, queryID, queryStatus, polls)
		case "/media/fresh.mp4":
			downloads++
			assert.Contains(t, []string{http.MethodGet, http.MethodHead}, r.Method)
			assert.Equal(t, fmt.Sprintf("fresh-%d", polls), r.URL.Query().Get("token"))
			assert.Empty(t, r.Header.Get("Authorization"))
			assert.Empty(t, r.Header.Get("Cookie"))
			w.Header().Set("Content-Type", "video/mp4")
			if r.Header.Get("Range") != "" {
				assert.Equal(t, "bytes=0-3", r.Header.Get("Range"))
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-3/%d", len(video)))
				w.Header().Set("Content-Length", "4")
				w.WriteHeader(http.StatusPartialContent)
				if r.Method != http.MethodHead {
					_, _ = w.Write(video[:4])
				}
				return
			}
			_, _ = w.Write(video)
		default:
			rejectedCalls++
			w.WriteHeader(http.StatusGone)
		}
	}))
	defer upstream.Close()
	previousFetch := *system_setting.GetFetchSetting()
	*system_setting.GetFetchSetting() = system_setting.FetchSetting{EnableSSRFProtection: true, ApplyIPFilterForDomain: true, AllowedPorts: []string{"443"}}
	t.Cleanup(func() { *system_setting.GetFetchSetting() = previousFetch })
	service.InitHttpClient()
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	transport.TLSClientConfig.ServerName = upstream.Certificate().DNSNames[0]
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", upstream.Listener.Addr().String())
	}
	protected, relayClient := service.GetSSRFProtectedHTTPClient(), service.GetHttpClient()
	previousProtected, previousRelay := protected.Transport, relayClient.Transport
	protected.Transport, relayClient.Transport = transport, transport
	t.Cleanup(func() {
		protected.Transport, relayClient.Transport = previousProtected, previousRelay
		transport.CloseIdleConnections()
	})

	for _, surface := range []string{"artifact", "video"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(surface+method, func(t *testing.T) {
				beforePolls := polls
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", task.UserId)
				c.Params = gin.Params{{Key: "key", Value: task.TaskID}, {Key: "task_id", Value: task.TaskID}, {Key: "artifact_key", Value: "video"}}
				c.Request = httptest.NewRequest(method, "/v1/videos/"+task.TaskID+"/content", nil)
				c.Request.Header.Set("Range", "bytes=0-3")
				if surface == "artifact" {
					TaskArtifactContent(c)
				} else {
					VideoProxy(c)
				}
				require.Equal(t, http.StatusPartialContent, recorder.Code, recorder.Body.String())
				assert.Equal(t, beforePolls+1, polls)
				assert.Equal(t, fmt.Sprintf("bytes 0-3/%d", len(video)), recorder.Header().Get("Content-Range"))
				assert.NotContains(t, recorder.Header(), "Location")
				if method == http.MethodHead {
					assert.Empty(t, recorder.Body.Bytes())
				} else {
					assert.Equal(t, video[:4], recorder.Body.Bytes())
				}
			})
		}
	}
	adaptor, err := initTaskArtifactAdaptor(task)
	require.NoError(t, err)
	for _, sample := range []struct{ id, status string }{{"different-job", "succeeded"}, {"upstream-wolong", "needs_review"}} {
		queryID, queryStatus = sample.id, sample.status
		_, err := refreshWolongVideoContent(t.Context(), task, adaptor)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "original-key")
	}
	queryID, queryStatus = "upstream-wolong", "succeeded"

	channelBytes, err := common.Marshal(frozen)
	require.NoError(t, err)
	channelCipher, err := service.EncryptImagePayload(channelBytes, "media-channel:"+task.TaskID)
	require.NoError(t, err)
	job := model.AsyncMediaJob{TaskId: task.TaskID, IdentityHash: "wolong-storage", UserId: task.UserId, TokenId: 2, ChannelId: task.ChannelId, Provider: "wolong", Model: task.Properties.OriginModelName, Status: "submitted", StorageStatus: "failed", BillingStatus: "settled", ChannelCipher: channelCipher, ExpiresAt: time.Now().Unix() + 3600}
	require.NoError(t, model.DB.Create(&job).Error)
	task.PrivateData.AsyncMedia = true
	require.NoError(t, model.DB.Save(task).Error)
	captured, err := service.CaptureAsyncMediaOutput(t.Context(), task)
	require.NoError(t, err)
	require.True(t, captured)
	require.NoError(t, model.DB.First(&job, job.ID).Error)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{"key": "rotated-key", "base_url": "https://9.9.9.9"}).Error)
	beforePolls, beforeDownloads := polls, downloads
	require.NoError(t, PersistAsyncVideo(t.Context(), job, task))
	assert.Equal(t, beforePolls+1, polls)
	assert.Equal(t, beforeDownloads+1, downloads)
	ref, err := service.GetTaskArtifactStore().Resolve(task, "video")
	require.NoError(t, err)
	require.NotNil(t, ref)
	assert.EqualValues(t, len(video), ref.Size)
	require.NoError(t, PersistAsyncVideo(t.Context(), job, task), "existing local video is reusable even before artifact_keys is reloaded")
	assert.Equal(t, beforePolls+1, polls)
	assert.Equal(t, beforeDownloads+1, downloads)
	assert.Zero(t, rejectedCalls, "never submit generation or request the expired signed URL")
	var persisted model.Task
	require.NoError(t, model.DB.First(&persisted, task.ID).Error)
	assert.JSONEq(t, string(before), string(persisted.Data), "content refresh must not rewrite stored task snapshots")
	assert.Equal(t, 1234, persisted.Quota, "content reads must not settle again")
	assert.Equal(t, model.TaskStatus(model.TaskStatusSuccess), persisted.Status)
}

func TestDynamicUpstreamVideoUsesPublicURLAfterStorageRetries(t *testing.T) {
	task := setupGenericTaskTest(t)
	connection, err := model.DB.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	require.NoError(t, model.DB.AutoMigrate(&model.Option{}, &model.Token{}, &model.TaskPerfSample{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}))
	cfg := service.DefaultMediaRuntimeConfig()
	cfg.VideoAsyncEnabled, cfg.LocalPath = true, t.TempDir()
	require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))
	resultURL := "https://cdn.example.com/output.mp4?signature=old"
	latestURL := "https://cdn.example.com/output.mp4?signature=for-owner"
	task.PrivateData = model.TaskPrivateData{AsyncMedia: true, ResultURL: resultURL, UpstreamAsync: &relaydto.UpstreamAsyncProfile{}}
	require.NoError(t, model.DB.Save(task).Error)
	oldPersist := service.PersistAsyncVideoFunc
	service.PersistAsyncVideoFunc = func(_ context.Context, _ model.AsyncMediaJob, task *model.Task) error {
		task.PrivateData.ResultURL = latestURL
		return service.ErrAsyncMediaDownloadTransport
	}
	t.Cleanup(func() { service.PersistAsyncVideoFunc = oldPersist })
	now := time.Now().Unix()
	job := model.AsyncMediaJob{TaskId: task.TaskID, IdentityHash: "video-public-fallback", UserId: task.UserId, TokenId: 2, ChannelId: task.ChannelId, Status: "submitted", StorageStatus: "failed", StorageRetries: cfg.StorageRetries, LeaseToken: "fallback-lease", LeaseExpiresAt: now + 120, ExpiresAt: now + 3600, CreatedAt: now}
	require.NoError(t, model.DB.Create(&job).Error)
	require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
	require.NoError(t, model.DB.Where("id = ?", job.ID).Take(&job).Error)
	assert.Equal(t, "succeeded", job.Status)
	assert.Equal(t, "upstream", job.StorageStatus)
	assert.Equal(t, cfg.StorageRetries+1, job.StorageRetries)
	var refreshed model.Task
	require.NoError(t, model.DB.Where("id = ?", task.ID).Take(&refreshed).Error)
	assert.Equal(t, latestURL, refreshed.PrivateData.ResultURL)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", task.UserId)
	c.Set("token_id", job.TokenId)
	c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+job.TaskId, nil)
	QueryAsyncMedia(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var response gin.H
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, "succeeded", response["status"])
	assert.Equal(t, "upstream", response["storage_status"])
	assert.Equal(t, []any{map[string]any{"id": float64(job.ID), "image_index": float64(0), "key": "video", "url": latestURL, "view_url": latestURL, "source": "upstream", "content_type": "video/mp4", "width": float64(0), "height": float64(0), "byte_size": float64(0), "checksum": "", "expires_at": float64(job.ExpiresAt)}}, response["data"])

	artifactRecorder := httptest.NewRecorder()
	artifactContext, _ := gin.CreateTestContext(artifactRecorder)
	artifactContext.Set("id", task.UserId)
	artifactContext.Params = gin.Params{{Key: "key", Value: task.TaskID}}
	artifactContext.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID+"/artifacts", nil)
	GetTaskArtifacts(artifactContext)
	require.Equal(t, http.StatusOK, artifactRecorder.Code, artifactRecorder.Body.String())
	var artifactResponse struct {
		Artifacts []taskArtifactResponse `json:"artifacts"`
	}
	require.NoError(t, common.Unmarshal(artifactRecorder.Body.Bytes(), &artifactResponse))
	assert.Equal(t, []taskArtifactResponse{{Key: "video", Type: "video", MimeType: "video/mp4", ContentURL: latestURL, Source: "upstream"}}, artifactResponse.Artifacts)

	for _, endpoint := range []struct {
		path    string
		params  gin.Params
		handler gin.HandlerFunc
	}{
		{"/v1/videos/" + task.TaskID + "/content", gin.Params{{Key: "task_id", Value: task.TaskID}}, VideoProxy},
		{"/v1/tasks/" + task.TaskID + "/artifacts/video/content", gin.Params{{Key: "key", Value: task.TaskID}, {Key: "artifact_key", Value: "video"}}, TaskArtifactContent},
	} {
		endpointRecorder := httptest.NewRecorder()
		endpointContext, _ := gin.CreateTestContext(endpointRecorder)
		endpointContext.Set("id", task.UserId)
		endpointContext.Params = endpoint.params
		endpointContext.Request = httptest.NewRequest(http.MethodGet, endpoint.path, nil)
		endpoint.handler(endpointContext)
		assert.Equal(t, http.StatusTemporaryRedirect, endpointRecorder.Code, endpoint.path)
		assert.Equal(t, latestURL, endpointRecorder.Header().Get("Location"), endpoint.path)
		assert.Equal(t, "private, no-store", endpointRecorder.Header().Get("Cache-Control"), endpoint.path)
	}

	task.PrivateData.UpstreamAsync.Poll.Response.DownloadHeaders = map[string]string{"Authorization": "Bearer {api_key}"}
	assert.Empty(t, service.PublicUpstreamAsyncVideoResultURL(task), "credentialed content cannot be used as a direct client link")
	task.PrivateData.UpstreamAsync.Poll.Response.DownloadHeaders = nil
	task.PrivateData.ResultURL = "http://127.0.0.1/private.mp4"
	assert.Empty(t, service.PublicUpstreamAsyncVideoResultURL(task), "private hosts cannot be returned to clients")
}

func TestTaskMediaRequestHeaderPolicy(t *testing.T) {
	header := http.Header{}
	require.NoError(t, applyTaskMediaRequestHeaders(header, map[string]string{
		"Authorization": "Bearer provider-secret",
		"X-Signature":   "signed",
	}))
	assert.Equal(t, "Bearer provider-secret", header.Get("Authorization"))
	assert.Equal(t, "signed", header.Get("X-Signature"))

	for _, name := range []string{"Host", "Content-Length", "Accept-Encoding", "Connection", "Proxy-Authorization", "Transfer-Encoding"} {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, applyTaskMediaRequestHeaders(http.Header{}, map[string]string{name: "bad"}), errTaskMediaRequestRejected)
		})
	}
	assert.ErrorIs(t, applyTaskMediaRequestHeaders(http.Header{}, map[string]string{"X-Test": "bad\r\ninjected"}), errTaskMediaRequestRejected)
}

func TestAsyncVideoChannelUpstreamDelivery(t *testing.T) {
	source := `
export const meta = {
  apiVersion: 1, key: "delivery-fixture", version: "1.0.0", name: "Delivery fixture",
  author: {name: "Test"}, models: ["fixture"], fetchMode: "per_task",
};
export function buildSubmitRequest() { throw new Error("must not resubmit"); }
export function parseSubmitResponse() { throw new Error("must not resubmit"); }
export function buildQueryRequest() { throw new Error("must not repoll completed output"); }
export function parseTaskResult() { throw new Error("must not repoll completed output"); }
export function listArtifacts(task) {
  return task.data.links.map((url, i) => ({key: "video-" + i, type: "video", mimeType: "video/mp4"}));
}
export function buildContentRequest(ctx) {
  return {method: "GET", url: ctx.data.links[Number(ctx.artifactKey.slice(6))], credentialless: true};
}`
	plugin, err := pluginruntime.CompilePlugin(source, pluginruntime.Options{Key: "delivery-fixture"})
	require.NoError(t, err)
	oldAdaptor, oldPersist := service.GetTaskAdaptorFunc, service.PersistAsyncVideoFunc
	t.Cleanup(func() { service.GetTaskAdaptorFunc, service.PersistAsyncVideoFunc = oldAdaptor, oldPersist })
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor {
		if platform == constant.TaskPlatform(plugin.Meta.Key) {
			return taskjs.New(plugin)
		}
		return nil
	}
	service.PersistAsyncVideoFunc = func(context.Context, model.AsyncMediaJob, *model.Task) error {
		t.Error("direct video outputs must not enter the local artifact store")
		return errors.New("unexpected video download")
	}
	for _, sample := range []struct {
		name     string
		prefer   bool
		mixed    bool
		billFail bool
	}{
		{name: "default-spools-output"},
		{name: "mixed-results-spool-all-files", prefer: true, mixed: true},
		{name: "direct-multiple-results-after-settlement", prefer: true},
		{name: "billing-failure-hides-links", prefer: true, billFail: true},
	} {
		t.Run(sample.name, func(t *testing.T) {
			task := setupGenericTaskTest(t)
			t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "video-delivery")
			t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "video-delivery:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32)))
			cfg := service.DefaultMediaRuntimeConfig()
			cfg.LocalPath = t.TempDir()
			require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))
			var channel model.Channel
			require.NoError(t, model.DB.First(&channel, task.ChannelId).Error)
			channel.SetOtherSettings(relaydto.ChannelOtherSettings{PreferUpstreamAsyncResult: sample.prefer})
			encoded, err := common.Marshal(channel)
			require.NoError(t, err)
			cipher, err := service.EncryptImagePayload(encoded, "media-channel:"+task.TaskID)
			require.NoError(t, err)
			// Editing the currently enabled channel after dispatch does not
			// change the accepted attempt.
			channel.SetOtherSettings(relaydto.ChannelOtherSettings{PreferUpstreamAsyncResult: !sample.prefer})
			require.NoError(t, model.DB.Model(&channel).Update("settings", channel.OtherSettings).Error)
			const tokenID = 2
			require.NoError(t, model.DB.Create(&model.Token{Id: tokenID, UserId: task.UserId, Key: "direct-fixture-token", Status: common.TokenStatusEnabled}).Error)
			now := time.Now().Unix()
			job := model.AsyncMediaJob{TaskId: task.TaskID, IdentityHash: "video-delivery",
				UserId: task.UserId, TokenId: tokenID, ChannelId: channel.Id, Provider: plugin.Meta.Key, Status: "submitted", StorageStatus: "pending",
				BillingStatus: "reserved", ChannelCipher: cipher, LeaseToken: "video-lease", LeaseExpiresAt: now + 120, CreatedAt: now, ExpiresAt: now + 3600}
			require.NoError(t, model.DB.Create(&job).Error)
			links := []string{"https://8.8.4.4:1/first.mp4?sig=one%2Btwo", "https://8.8.4.4:1/second.mp4"}
			if sample.mixed {
				links[1] = "data:video/mp4;base64,AAAA"
			}
			task.Platform, task.Status = constant.TaskPlatform(plugin.Meta.Key), model.TaskStatusSubmitted
			task.SetData(map[string]any{"links": links})
			task.PrivateData = model.TaskPrivateData{AsyncMedia: true, UpstreamTaskID: "upstream-fixture", TokenId: tokenID}
			require.NoError(t, model.DB.Save(task).Error)
			task.Status = model.TaskStatusSuccess
			captured, err := service.CaptureAsyncMediaOutput(t.Context(), task)
			require.NoError(t, err)
			require.True(t, captured)
			require.NoError(t, model.DB.First(&job, job.ID).Error)
			files, err := os.ReadDir(cfg.LocalPath)
			require.NoError(t, err)
			if !sample.prefer || sample.mixed {
				assert.NotEmpty(t, job.OutputObjectKey)
				assert.NotEmpty(t, files)
				assert.Empty(t, task.PrivateData.UpstreamVideoArtifacts)
				if sample.mixed {
					assert.NotEmpty(t, task.PrivateData.ResultDeliveryFallback)
				}
				return
			}
			assert.Empty(t, job.OutputObjectKey)
			assert.Empty(t, files)
			require.Len(t, task.PrivateData.UpstreamVideoArtifacts, 2)
			query := func(owner, token int) *httptest.ResponseRecorder {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", owner)
				c.Set("token_id", token)
				c.Params = gin.Params{{Key: "task_id", Value: task.TaskID}}
				c.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+task.TaskID, nil)
				QueryAsyncMedia(c)
				return recorder
			}
			assert.NotContains(t, query(task.UserId, tokenID).Body.String(), links[0])
			if sample.billFail {
				// An immediate completion can be recorded before its submission
				// accounting finishes. Its result must stay embargoed on restart.
				task.PrivateData.DurableBilling = true
				require.NoError(t, model.DB.Save(task).Error)
				require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
				assert.NotContains(t, query(task.UserId, tokenID).Body.String(), links[0])
				return
			}
			won, _, err := model.SettleTaskBilling(t.Context(), task, model.TaskStatusSubmitted, 0, nil, "")
			require.NoError(t, err)
			require.True(t, won)
			assert.NotContains(t, query(task.UserId, tokenID).Body.String(), links[0])
			require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
			require.NoError(t, model.DB.First(&job, job.ID).Error)
			assert.Equal(t, "upstream", job.StorageStatus)
			assert.Equal(t, "settled", job.BillingStatus)
			assert.Zero(t, job.StorageRetries)
			var objects int64
			require.NoError(t, model.DB.Model(&model.MediaArtifactObject{}).Count(&objects).Error)
			assert.Zero(t, objects)
			assert.False(t, strings.Contains(query(task.UserId, tokenID+1).Body.String(), links[0]))
			detail := query(task.UserId, tokenID)
			require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
			assert.Contains(t, detail.Body.String(), links[1])
			assert.Contains(t, detail.Body.String(), `"result_source":"upstream"`)
			assert.Contains(t, detail.Body.String(), `"can_resume":false`)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set("id", task.UserId)
			c.Params = gin.Params{{Key: "key", Value: task.TaskID}, {Key: "artifact_key", Value: "video-1"}}
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID+"/artifacts/video-1/content", nil)
			TaskArtifactContent(c)
			assert.Equal(t, http.StatusTemporaryRedirect, recorder.Code)
			assert.Equal(t, links[1], recorder.Header().Get("Location"))
			videoRecorder := httptest.NewRecorder()
			videoContext, _ := gin.CreateTestContext(videoRecorder)
			videoContext.Set("id", task.UserId)
			videoContext.Params = gin.Params{{Key: "task_id", Value: task.TaskID}}
			videoContext.Request = httptest.NewRequest(http.MethodGet, "/v1/videos/"+task.TaskID+"/content", nil)
			VideoProxy(videoContext)
			assert.Equal(t, http.StatusTemporaryRedirect, videoRecorder.Code)
			assert.Equal(t, links[0], videoRecorder.Header().Get("Location"))

			const subject = "delivery-canvas-subject"
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", task.UserId).Update("canvas_subject", subject).Error)
			require.NoError(t, model.DB.Create(&model.CanvasGrant{ID: "delivery-grant", TokenID: tokenID, UserID: task.UserId, ClientID: "canvas", Subject: subject, CreatedAt: now, ExpiresAt: now + 3600}).Error)
			canvasRecorder := httptest.NewRecorder()
			canvasContext, _ := gin.CreateTestContext(canvasRecorder)
			canvasContext.Set("id", task.UserId)
			canvasContext.Set(service.CanvasGrantContextKey, &service.CanvasGrantState{Identity: service.AuthIdentity{UserID: task.UserId}, ClientID: "canvas", Subject: subject})
			canvasContext.Params = gin.Params{{Key: "task_id", Value: task.TaskID}}
			canvasContext.Request = httptest.NewRequest(http.MethodGet, "/v1/media/tasks_async/"+task.TaskID, nil)
			QueryAsyncMedia(canvasContext)
			require.Equal(t, http.StatusOK, canvasRecorder.Code, canvasRecorder.Body.String())
			assert.Contains(t, canvasRecorder.Body.String(), service.CanvasContentPath("media", task.TaskID, "video-1"))
			assert.NotContains(t, canvasRecorder.Body.String(), links[1])

			require.NoError(t, model.DB.Model(&job).Update("expires_at", now-1).Error)
			expired := query(task.UserId, tokenID).Body.String()
			assert.NotContains(t, expired, links[0])
			assert.Contains(t, expired, `"status":"succeeded"`)
			assert.Contains(t, expired, `"storage_status":"expired"`)
		})
	}
}

func TestVideoDownloadFallbackOnlyAllowsTransientUpstreamErrors(t *testing.T) {
	task := setupGenericTaskTest(t)
	allowPrivateTaskMediaTest(t)
	for _, item := range []struct {
		status   int
		fallback bool
	}{
		{http.StatusUnauthorized, false}, {http.StatusForbidden, false},
		{http.StatusNotFound, false}, {http.StatusGone, false},
		{http.StatusTooManyRequests, true}, {http.StatusServiceUnavailable, true},
	} {
		t.Run(http.StatusText(item.status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(item.status)
			}))
			defer upstream.Close()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)
			err := proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{URL: upstream.URL, Method: http.MethodGet})
			require.Error(t, err)
			assert.Equal(t, item.fallback, errors.Is(err, service.ErrAsyncMediaDownloadTransport))
		})
	}
}

func TestAsyncVideoFallbackRejectsInvalidContentAndRefreshKeepsOwnership(t *testing.T) {
	task := setupGenericTaskTest(t)
	connection, err := model.DB.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	require.NoError(t, model.DB.AutoMigrate(&model.Option{}, &model.Token{}, &model.TaskPerfSample{}, &model.AsyncMediaJob{}, &model.AsyncMediaEvent{}, &model.MediaArtifactObject{}))
	cfg := service.DefaultMediaRuntimeConfig()
	cfg.VideoAsyncEnabled, cfg.LocalPath, cfg.MaxFileBytes = true, t.TempDir(), 4096
	require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), cfg))
	task.Quota = 120
	task.PrivateData = model.TaskPrivateData{AsyncMedia: true, ResultURL: "https://cdn.example.com/output.mp4", UpstreamAsync: &relaydto.UpstreamAsyncProfile{MediaType: "video"}}
	require.NoError(t, model.DB.Save(task).Error)
	now := time.Now().Unix()
	job := model.AsyncMediaJob{TaskId: task.TaskID, IdentityHash: "video-invalid-fallback", UserId: task.UserId, TokenId: 2, ChannelId: task.ChannelId, Status: "submitted", StorageStatus: "failed", StorageRetries: cfg.StorageRetries, LeaseToken: "fallback-lease", LeaseExpiresAt: now + 120, ExpiresAt: now + 3600, CreatedAt: now}
	require.NoError(t, model.DB.Create(&job).Error)
	oldPersist, oldSubmit := service.PersistAsyncVideoFunc, service.SubmitAsyncVideoFunc
	t.Cleanup(func() { service.PersistAsyncVideoFunc, service.SubmitAsyncVideoFunc = oldPersist, oldSubmit })
	service.SubmitAsyncVideoFunc = func(context.Context, model.AsyncMediaJob, service.AsyncVideoRequest) error {
		t.Fatal("storage recovery must never submit a new video")
		return nil
	}
	for _, item := range []struct {
		name    string
		failure error
	}{
		{name: "invalid HTML"},
		{name: "missing upstream file", failure: &taskMediaProxyError{status: http.StatusGone, code: "artifact_gone", message: "gone"}},
		{name: "unauthorized upstream file", failure: &taskMediaProxyError{status: http.StatusBadGateway, code: "artifact_upstream_auth_failed", message: "unauthorized"}},
		{name: "unclassified failure", failure: errors.New("unknown failure")},
	} {
		t.Run(item.name, func(t *testing.T) {
			service.PersistAsyncVideoFunc = func(ctx context.Context, _ model.AsyncMediaJob, current *model.Task) error {
				if item.failure != nil {
					return item.failure
				}
				_, err := service.GetTaskArtifactStore().Persist(ctx, current, relaychannel.TaskArtifact{Key: "video", Type: "video"}, strings.NewReader("<html>upstream failed</html>"))
				require.Error(t, err)
				return err
			}
			require.Error(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
			require.NoError(t, model.DB.Where("id = ?", job.ID).Take(&job).Error)
			assert.Equal(t, "submitted", job.Status)
			assert.Equal(t, "failed", job.StorageStatus)
		})
	}
	service.PersistAsyncVideoFunc = func(context.Context, model.AsyncMediaJob, *model.Task) error {
		return &os.PathError{Op: "write", Path: "unavailable-local-store", Err: os.ErrPermission}
	}
	require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
	require.NoError(t, model.DB.Where("id = ?", job.ID).Take(&job).Error)
	assert.Equal(t, "succeeded", job.Status)
	assert.Equal(t, "upstream", job.StorageStatus)

	for _, item := range []struct {
		name           string
		userID         int
		expiresAt      int64
		leaseExpiresAt int64
		status         model.TaskStatus
		want           int
	}{
		{"other owner", task.UserId + 1, now + 3600, 0, model.TaskStatusSuccess, http.StatusConflict},
		{"expired", task.UserId, now - 1, 0, model.TaskStatusSuccess, http.StatusConflict},
		{"worker owns lease", task.UserId, now + 3600, now + 120, model.TaskStatusSuccess, http.StatusConflict},
		{"generation still pending", task.UserId, now + 3600, 0, model.TaskStatusInProgress, http.StatusConflict},
		{"owner refresh", task.UserId, now + 3600, 0, model.TaskStatusSuccess, http.StatusOK},
	} {
		t.Run(item.name, func(t *testing.T) {
			require.NoError(t, model.DB.Model(&job).Updates(map[string]any{"status": "succeeded", "storage_status": "upstream", "lease_expires_at": item.leaseExpiresAt, "expires_at": item.expiresAt}).Error)
			require.NoError(t, model.DB.Model(task).Update("status", item.status).Error)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set("id", item.userID)
			c.Params = gin.Params{{Key: "task_id", Value: job.TaskId}}
			c.Request = httptest.NewRequest(http.MethodPost, "/api/user/media-tasks/"+job.TaskId+"/resume", nil)
			ManageMediaTask(c, false, "resume")
			assert.Equal(t, item.want, recorder.Code, recorder.Body.String())
		})
	}
	require.NoError(t, model.DB.Where("id = ?", job.ID).Take(&job).Error)
	assert.Equal(t, "submitted", job.Status)
	assert.Equal(t, "failed", job.StorageStatus)
	assert.Zero(t, job.StorageRetries)
	assert.Zero(t, job.NextAttemptAt)
	require.NoError(t, model.DB.Where("id = ?", task.ID).Take(task).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusSuccess), task.Status)
	assert.Equal(t, 120, task.Quota)

	service.PersistAsyncVideoFunc = func(_ context.Context, _ model.AsyncMediaJob, current *model.Task) error {
		assert.Equal(t, task.TaskID, current.TaskID)
		assert.Equal(t, 120, current.Quota)
		return nil
	}
	require.NoError(t, service.ProcessAsyncMediaJob(t.Context(), job, cfg))
	require.NoError(t, model.DB.Where("id = ?", job.ID).Take(&job).Error)
	assert.Equal(t, "succeeded", job.Status)
	assert.Equal(t, "succeeded", job.StorageStatus)
	assert.Equal(t, 120, job.Quota)
}

func TestCredentiallessTaskMediaDescriptorRejectsCredentialsAndBody(t *testing.T) {
	task := setupGenericTaskTest(t)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)

	for _, descriptor := range []*relaychannel.TaskContentRequest{
		{URL: "https://example.com/video", Method: http.MethodPost, Credentialless: true},
		{URL: "https://example.com/video", Method: http.MethodGet, Body: []byte("secret"), Credentialless: true},
		{URL: "https://example.com/video", Method: http.MethodGet, Headers: map[string]string{"X-Key": "secret"}, Credentialless: true},
	} {
		err := proxyTaskMedia(c, task, descriptor)
		var proxyErr *taskMediaProxyError
		require.ErrorAs(t, err, &proxyErr)
		assert.Equal(t, "artifact_request_rejected", proxyErr.code)
	}
}

func TestSelfTaskMediaURLGuard(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "https://gateway.example/v1/videos/task-1/content", nil)
	c.Request.Host = "gateway.example"

	selfURL, err := url.Parse("https://gateway.example/v1/videos/task-1/content")
	require.NoError(t, err)
	assert.True(t, isSelfTaskMediaURL(c, selfURL))

	remoteURL, err := url.Parse("https://cdn.example/v1/videos/task-1/content")
	require.NoError(t, err)
	assert.False(t, isSelfTaskMediaURL(c, remoteURL))
	assert.True(t, isTaskMediaFallbackLoop(remoteURL.String(), "task-1"))
	assert.False(t, isTaskMediaFallbackLoop(remoteURL.String(), "task-2"))
}
