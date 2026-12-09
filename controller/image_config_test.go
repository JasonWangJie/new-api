package controller

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/pkg/mediaretry"
	"github.com/QuantumNous/new-api/relay/channel/volcengine"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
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

func TestImageStorageChannelCompatibility(t *testing.T) {
	dialect := cmp.Or(os.Getenv("RETRY_POLICY_TEST_DIALECT"), "sqlite")
	db, _ := newAuditTestDatabase(t, dialect, os.Getenv("RETRY_POLICY_TEST_DSN"))
	previousDB, previousType := model.DB, common.MainDatabaseType()
	model.DB = db
	common.SetMainDatabaseType(common.DatabaseType(dialect))
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetMainDatabaseType(previousType)
		connection, err := db.DB()
		if assert.NoError(t, err) {
			assert.NoError(t, connection.Close())
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.ImageStorageProfile{}))
	t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "storage:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "storage")
	legacy := model.ImageStorageProfile{ProfileId: "legacy-storage", Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir(), Active: true}
	require.NoError(t, db.Create(&model.ImageStorageProfile{ProfileId: "older-active-storage", Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir(), Active: true}).Error)
	require.NoError(t, db.Create(&legacy).Error)
	require.NoError(t, os.WriteFile(filepath.Join(legacy.Root, "old.png"), []byte("old-bytes"), 0600))
	for range 2 {
		require.NoError(t, model.MigrateImageStorageChannels(db.WithContext(t.Context())))
	}
	require.NoError(t, db.Where("profile_id = ?", legacy.ProfileId).Take(&legacy).Error)
	assert.Equal(t, legacy.ProfileId, legacy.ChannelId)
	assert.Empty(t, legacy.Namespace)
	assert.True(t, legacy.CurrentRevision)
	var older model.ImageStorageProfile
	require.NoError(t, db.Where("profile_id = ?", "older-active-storage").Take(&older).Error)
	assert.False(t, older.Active, "migration keeps the same latest active row the old reader selected")
	store, err := service.OpenImageStorage(t.Context(), legacy)
	require.NoError(t, err)
	data, err := store.Read(t.Context(), "old.png", 100)
	require.NoError(t, err)
	assert.Equal(t, "old-bytes", string(data))
	revision := int64(0)
	created, revision, err := service.SaveImageStorageChannel(t.Context(), model.ImageStorageProfile{Name: "New channel", Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir()}, nil, "", &revision)
	require.NoError(t, err)
	assert.False(t, created.Active)
	assert.NotEmpty(t, created.Namespace)
	current, err := service.GetImageStorage(t.Context(), "temporary")
	require.NoError(t, err)
	assert.Equal(t, legacy.ProfileId, current.Profile.ProfileId)
	request := func(method, path string, input any) *httptest.ResponseRecorder {
		encoded, err := common.Marshal(input)
		require.NoError(t, err)
		router := gin.New()
		router.POST("/storage/:profile_id/activate", func(c *gin.Context) { SetImageStorageActive(c, true) })
		router.POST("/storage/:profile_id/deactivate", func(c *gin.Context) { SetImageStorageActive(c, false) })
		router.POST("/storage/:profile_id/credentials", RotateImageStorageCredentials)
		router.PUT("/storage/:profile_id", UpdateImageStorage)
		router.DELETE("/storage/:profile_id", DeleteImageStorage)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, path, bytes.NewReader(encoded)))
		return recorder
	}
	assert.Equal(t, http.StatusPreconditionRequired, request(http.MethodPost, "/storage/"+created.ProfileId+"/activate", gin.H{}).Code)
	response := request(http.MethodPost, "/storage/"+created.ProfileId+"/activate", gin.H{"revision": revision})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, http.StatusConflict, request(http.MethodPost, "/storage/"+legacy.ProfileId+"/activate", gin.H{"revision": revision}).Code)
	revision++
	current, err = service.GetImageStorage(t.Context(), "temporary")
	require.NoError(t, err)
	assert.Equal(t, created.ProfileId, current.Profile.ProfileId)
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPost, "/storage/"+created.ProfileId+"/deactivate", gin.H{"revision": revision}).Code, "the only active storage must remain available")
	created.Name = "Edited channel"
	edited, revision, err := service.SaveImageStorageChannel(t.Context(), created, nil, created.ProfileId, &revision)
	require.NoError(t, err)
	assert.Equal(t, created.ChannelId, edited.ChannelId)
	assert.NotEqual(t, created.ProfileId, edited.ProfileId)
	assert.True(t, edited.Active)
	var previous model.ImageStorageProfile
	require.NoError(t, db.Where("profile_id = ?", created.ProfileId).Take(&previous).Error)
	assert.False(t, previous.CurrentRevision)
	assert.False(t, previous.Active)
	assert.Equal(t, http.StatusConflict, request(http.MethodPost, "/storage/"+created.ProfileId+"/activate", gin.H{"revision": revision}).Code)
	data, err = store.Read(t.Context(), "old.png", 100)
	require.NoError(t, err)
	assert.Equal(t, "old-bytes", string(data), "activation must not relocate old objects")

	credentials := &service.ImageStorageCredentials{AccessKey: "test-access", SecretKey: "test-secret"}
	for _, publicBase := range []string{"", "http://images.example.com", "https://user:password@images.example.com", "https://images.example.com?token=secret", "https://images.example.com#fragment", "https://account.r2.cloudflarestorage.com"} {
		_, _, err := service.SaveImageStorageChannel(t.Context(), model.ImageStorageProfile{Class: "temporary", Backend: "s3", Provider: "r2", Endpoint: "https://account.r2.cloudflarestorage.com", PublicBaseURL: publicBase, Bucket: "images"}, credentials, "", &revision)
		require.Error(t, err, "R2 must use a public HTTPS domain without credentials or signatures")
	}
	r2, revision, err := service.SaveImageStorageChannel(t.Context(), model.ImageStorageProfile{Name: "R2", Class: "temporary", Backend: "s3", Provider: "r2", Endpoint: "https://account.r2.cloudflarestorage.com", PublicBaseURL: "https://images.example.com", Bucket: "images"}, credentials, "", &revision)
	require.NoError(t, err)
	assert.Equal(t, "auto", r2.Region)
	r2.Name = "R2 renamed"
	r2.PublicBaseURL = " https://cdn.example.com/assets/ "
	r2new, revision, err := service.SaveImageStorageChannel(t.Context(), r2, &service.ImageStorageCredentials{}, r2.ProfileId, &revision)
	require.NoError(t, err)
	for _, profile := range []model.ImageStorageProfile{r2, r2new} {
		payload, err := service.DecryptImagePayload(profile.CredentialCipher, "storage:"+profile.ProfileId)
		require.NoError(t, err)
		var actual service.ImageStorageCredentials
		require.NoError(t, common.Unmarshal(payload, &actual))
		assert.Equal(t, *credentials, actual)
	}
	changedEndpoint := r2new
	changedEndpoint.Endpoint = "https://different.example.test"
	_, _, err = service.SaveImageStorageChannel(t.Context(), changedEndpoint, nil, r2new.ProfileId, &revision)
	require.Error(t, err)
	rotation := request(http.MethodPost, "/storage/"+r2new.ProfileId+"/credentials", gin.H{"revision": revision, "credentials": service.ImageStorageCredentials{AccessKey: "rotated-access", SecretKey: "rotated-secret"}})
	require.Equal(t, http.StatusOK, rotation.Code, rotation.Body.String())
	assert.NotContains(t, rotation.Body.String(), "rotated-secret")
	profiles, err := model.ImageStorageChannelProfiles(t.Context(), r2.ChannelId)
	require.NoError(t, err)
	require.Len(t, profiles, 2)
	for _, profile := range profiles {
		assert.Equal(t, "https://cdn.example.com/assets", profile.PublicBaseURL, "editing a public domain also updates retained revisions at the same bucket")
		payload, err := service.DecryptImagePayload(profile.CredentialCipher, "storage:"+profile.ProfileId)
		require.NoError(t, err)
		assert.Contains(t, string(payload), "rotated-secret")
	}

	t.Run("channel removal preserves historical bytes credentials and pending uploads", func(t *testing.T) {
		require.NoError(t, db.AutoMigrate(&model.ImageStorageObject{}, &model.ImageUploadIntent{}))
		beforeRevision, err := model.GetImageStorageRevision(t.Context())
		require.NoError(t, err)
		active, err := service.GetImageStorage(t.Context(), "temporary")
		require.NoError(t, err)
		activePath := "/storage/" + active.Profile.ProfileId
		assert.Equal(t, http.StatusPreconditionRequired, request(http.MethodDelete, activePath, gin.H{}).Code)
		rejected := request(http.MethodDelete, activePath, gin.H{"revision": beforeRevision})
		require.Equal(t, http.StatusConflict, rejected.Code)
		assert.Contains(t, rejected.Body.String(), "Active storage channels cannot be deleted. Enable another channel for the same purpose first.")
		afterRejection, err := model.GetImageStorageRevision(t.Context())
		require.NoError(t, err)
		assert.Equal(t, beforeRevision, afterRejection)
		inactive, revision, err := service.SaveImageStorageChannel(t.Context(), model.ImageStorageProfile{Name: "Removed channel", Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir()}, nil, "", &beforeRevision)
		require.NoError(t, err)
		var encoded bytes.Buffer
		require.NoError(t, png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))))
		bitmap, err := service.ValidateImageBytes(encoded.Bytes(), "image/png", 1024, 10)
		require.NoError(t, err)
		now := time.Now().Unix()
		intent := model.ImageUploadIntent{IntentKey: "removed-channel-existing", ProfileId: inactive.ProfileId, ObjectKey: "existing.png", Class: "temporary", ContentType: bitmap.ContentType, Checksum: bitmap.Checksum, ByteSize: int64(len(bitmap.Data)), Status: "pending", CreatedAt: now}
		object, err := service.StoreImageIntent(t.Context(), intent, bitmap, now+3600)
		require.NoError(t, err)
		pending := intent
		pending.IntentKey, pending.ObjectKey = "removed-channel-pending", "pending.png"
		require.NoError(t, db.Create(&pending).Error)
		path := "/storage/" + inactive.ProfileId
		assert.Equal(t, http.StatusConflict, request(http.MethodDelete, path, gin.H{"revision": revision - 1}).Code)
		removed := request(http.MethodDelete, path, gin.H{"revision": revision})
		require.Equal(t, http.StatusOK, removed.Code, removed.Body.String())
		var response struct {
			Data struct {
				Revision int64 `json:"storage_revision"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(removed.Body.Bytes(), &response))
		revision++
		assert.Equal(t, revision, response.Data.Revision)
		for _, operation := range []struct {
			method, path string
			body         any
		}{
			{http.MethodDelete, path, gin.H{"revision": revision}},
			{http.MethodPost, path + "/activate", gin.H{"revision": revision}},
			{http.MethodPut, path, gin.H{"revision": revision, "profile": inactive}},
		} {
			assert.Equal(t, http.StatusConflict, request(operation.method, operation.path, operation.body).Code, "removed revisions cannot be restored by an old request")
		}
		for range 2 {
			require.NoError(t, model.MigrateImageStorageChannels(db))
		}
		snapshot, currentRevision, err := model.GetImageStorageChannelSnapshot(t.Context())
		require.NoError(t, err)
		assert.Equal(t, revision, currentRevision)
		index := slices.IndexFunc(snapshot, func(profile model.ImageStorageProfile) bool { return profile.ProfileId == inactive.ProfileId })
		require.NotEqual(t, -1, index, "historical storage remains addressable")
		assert.False(t, snapshot[index].CurrentRevision)
		assert.False(t, snapshot[index].Active)
		assert.Equal(t, inactive.Root, snapshot[index].Root)
		assert.Equal(t, inactive.Namespace, snapshot[index].Namespace)
		reopened, err := service.GetImageObjectStorage(t.Context(), object)
		require.NoError(t, err)
		data, err := reopened.Read(t.Context(), object.ObjectKey, 1024)
		require.NoError(t, err)
		assert.Equal(t, bitmap.Data, data)
		reused, err := service.StoreImageIntent(t.Context(), intent, bitmap, now+3600)
		require.NoError(t, err)
		assert.Equal(t, object.ObjectId, reused.ObjectId)
		finished, err := service.StoreImageIntent(t.Context(), pending, bitmap, now+3600)
		require.NoError(t, err, "an upload reserved before removal must still finish at its original location")
		assert.Equal(t, inactive.ProfileId, finished.ProfileId)
		historical, err := model.ImageStorageChannelProfiles(t.Context(), inactive.ChannelId)
		require.NoError(t, err)
		require.Len(t, historical, 1, "cleanup policies can still resolve removed channel revisions")
		var savedR2 model.ImageStorageProfile
		require.NoError(t, db.Where("profile_id = ?", r2new.ProfileId).Take(&savedR2).Error)
		r2Cipher := append([]byte(nil), savedR2.CredentialCipher...)
		removed = request(http.MethodDelete, "/storage/"+r2new.ProfileId, gin.H{"revision": revision})
		require.Equal(t, http.StatusOK, removed.Code, removed.Body.String())
		require.NoError(t, db.Where("profile_id = ?", r2new.ProfileId).Take(&savedR2).Error)
		assert.Equal(t, r2Cipher, savedR2.CredentialCipher)
		assert.False(t, savedR2.CurrentRevision)
		_, err = service.OpenImageStorage(t.Context(), savedR2)
		require.NoError(t, err, "removal does not revoke credentials needed by retained images")
	})
	t.Run("activation and removal share one revision winner", func(t *testing.T) {
		revision, err := model.GetImageStorageRevision(t.Context())
		require.NoError(t, err)
		profile, revision, err := service.SaveImageStorageChannel(t.Context(), model.ImageStorageProfile{Name: "Race channel", Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir()}, nil, "", &revision)
		require.NoError(t, err)
		body, err := common.Marshal(gin.H{"revision": revision})
		require.NoError(t, err)
		router := gin.New()
		router.POST("/storage/:profile_id/activate", func(c *gin.Context) { SetImageStorageActive(c, true) })
		router.DELETE("/storage/:profile_id", DeleteImageStorage)
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, 2)
		var workers sync.WaitGroup
		for _, operation := range []struct{ method, suffix string }{{http.MethodPost, "/activate"}, {http.MethodDelete, ""}} {
			workers.Go(func() {
				<-start
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequest(operation.method, "/storage/"+profile.ProfileId+operation.suffix, bytes.NewReader(body)))
				results <- recorder
			})
		}
		close(start)
		workers.Wait()
		close(results)
		statuses := make([]int, 0, 2)
		for result := range results {
			statuses = append(statuses, result.Code)
		}
		assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses)
		currentRevision, err := model.GetImageStorageRevision(t.Context())
		require.NoError(t, err)
		assert.Equal(t, revision+1, currentRevision)
		require.NoError(t, db.Where("profile_id = ?", profile.ProfileId).Take(&profile).Error)
		assert.Equal(t, profile.Active, profile.CurrentRevision, "the result is either active/current or inactive/removed")
		var active int64
		require.NoError(t, db.Model(&model.ImageStorageProfile{}).Where("class = ? AND active = ?", "temporary", true).Count(&active).Error)
		assert.EqualValues(t, 1, active)
	})

	t.Run("concurrent activation has one revision winner", func(t *testing.T) {
		revision, err := model.GetImageStorageRevision(t.Context())
		require.NoError(t, err)
		results := make(chan error, 2)
		start := make(chan struct{})
		var workers sync.WaitGroup
		for range 2 {
			root := t.TempDir()
			workers.Go(func() {
				<-start
				_, _, err := service.SaveImageStorageChannel(t.Context(), model.ImageStorageProfile{Class: "temporary", Backend: "local", Provider: "local", Root: root, Active: true}, nil, "", &revision)
				results <- err
			})
		}
		close(start)
		workers.Wait()
		close(results)
		accepted, rejected := 0, 0
		for err := range results {
			if err == nil {
				accepted++
			} else {
				require.ErrorIs(t, err, model.ErrOptionRevisionConflict)
				rejected++
			}
		}
		assert.Equal(t, 1, accepted)
		assert.Equal(t, 1, rejected)
		var active int64
		require.NoError(t, db.Model(&model.ImageStorageProfile{}).Where("class = ? AND active = ?", "temporary", true).Count(&active).Error)
		assert.EqualValues(t, 1, active)
	})
	t.Run("channel snapshot pairs rows with their revision without writing", func(t *testing.T) {
		before, beforeRevision, err := model.GetImageStorageChannelSnapshot(t.Context())
		require.NoError(t, err)
		activeIndex := slices.IndexFunc(before, func(profile model.ImageStorageProfile) bool {
			return profile.Class == "temporary" && profile.Active
		})
		require.NotEqual(t, -1, activeIndex)
		previousActive := before[activeIndex].ProfileId
		root := t.TempDir()
		start := make(chan struct{})
		var saved model.ImageStorageProfile
		var observed []model.ImageStorageProfile
		var savedRevision, observedRevision int64
		var saveErr, readErr error
		var workers sync.WaitGroup
		workers.Go(func() {
			<-start
			saved, savedRevision, saveErr = service.SaveImageStorageChannel(t.Context(), model.ImageStorageProfile{Class: "temporary", Backend: "local", Provider: "local", Root: root, Active: true}, nil, "", &beforeRevision)
		})
		workers.Go(func() {
			<-start
			observed, observedRevision, readErr = model.GetImageStorageChannelSnapshot(t.Context())
		})
		close(start)
		workers.Wait()
		require.NoError(t, saveErr)
		require.NoError(t, readErr)
		assert.Equal(t, beforeRevision+1, savedRevision)
		activeIndex = slices.IndexFunc(observed, func(profile model.ImageStorageProfile) bool {
			return profile.Class == "temporary" && profile.Active
		})
		require.NotEqual(t, -1, activeIndex)
		switch observedRevision {
		case beforeRevision:
			assert.Equal(t, previousActive, observed[activeIndex].ProfileId)
		case savedRevision:
			assert.Equal(t, saved.ProfileId, observed[activeIndex].ProfileId)
		default:
			t.Fatalf("snapshot returned unrelated storage revision %d", observedRevision)
		}
		after, afterRevision, err := model.GetImageStorageChannelSnapshot(t.Context())
		require.NoError(t, err)
		assert.Equal(t, savedRevision, afterRevision)
		assert.True(t, slices.ContainsFunc(after, func(profile model.ImageStorageProfile) bool {
			return profile.ProfileId == saved.ProfileId && profile.Active
		}))
		persistedRevision, err := model.GetImageStorageRevision(t.Context())
		require.NoError(t, err)
		assert.Equal(t, savedRevision, persistedRevision, "reading settings must not invalidate an open administrator form")
	})

	t.Run("deletion is bounded and verifies with HEAD", func(t *testing.T) {
		var mu sync.Mutex
		var methods []string
		mode := "missing"
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			methods = append(methods, r.Method)
			if r.URL.Query().Has("versioning") {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(`<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>`))
				return
			}
			assert.Contains(t, r.URL.Path, "/"+r2new.Namespace+"/picture.png")
			if mode == "unavailable" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.Method == http.MethodHead && mode == "missing" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		previousTransport := http.DefaultTransport
		http.DefaultTransport = server.Client().Transport
		defer func() { http.DefaultTransport = previousTransport }()
		profile := r2new
		profile.Endpoint, profile.PathStyle = server.URL, true
		store, err := service.OpenImageStorage(t.Context(), profile)
		require.NoError(t, err)
		budgetCalls := 0
		ctx := service.WithImageStorageRequestBudget(t.Context(), func(context.Context) error { budgetCalls++; return nil })
		require.NoError(t, store.Delete(ctx, "picture.png"))
		assert.Equal(t, []string{http.MethodDelete, http.MethodHead}, methods)
		assert.Equal(t, 2, budgetCalls)
		require.ErrorIs(t, store.PhysicalDeletionSupported(ctx), service.ErrImageStorageVersioned)
		mu.Lock()
		methods = nil
		mode = "unavailable"
		mu.Unlock()
		require.Error(t, store.Delete(ctx, "picture.png"))
		assert.Equal(t, []string{http.MethodDelete}, methods, "cleanup retries belong to the persistent job, not the SDK")
	})
	t.Run("local deletion respects cancellation before touching bytes", func(t *testing.T) {
		blocked := service.WithImageStorageRequestBudget(t.Context(), func(context.Context) error { return context.Canceled })
		require.ErrorIs(t, store.Delete(blocked, "old.png"), context.Canceled)
		_, err := os.Stat(filepath.Join(legacy.Root, "old.png"))
		require.NoError(t, err)
		calls := 0
		allowed := service.WithImageStorageRequestBudget(t.Context(), func(context.Context) error { calls++; return nil })
		require.NoError(t, store.Delete(allowed, "old.png"))
		assert.Equal(t, 1, calls)
	})
	t.Run("old confirmed intents protect publication handoff", func(t *testing.T) {
		require.NoError(t, db.AutoMigrate(&model.User{}, &model.ImageStorageObject{}, &model.ImageUploadIntent{}, &model.AsyncImageTask{}, &model.AsyncImageResult{}, &model.ImageLibraryItem{}, &model.ImagePublication{}, &model.ImageInputObject{}, &model.ImageInputAlias{}, &model.ImageInputTaskReference{}, &model.MediaReplaySnapshot{}))
		owner := model.User{Username: "publication-owner", AffCode: "publication-owner"}
		require.NoError(t, db.Create(&owner).Error)
		var encoded bytes.Buffer
		require.NoError(t, png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))))
		bitmap, err := service.ValidateImageBytes(encoded.Bytes(), "image/png", 1024, 10)
		require.NoError(t, err)
		for _, purpose := range []string{"durable", "temporary"} {
			t.Run(purpose, func(t *testing.T) {
				now := time.Now().Unix()
				profile, err := service.SaveImageStorageProfile(t.Context(), model.ImageStorageProfile{Class: purpose, Backend: "local", Provider: "local", Root: t.TempDir()}, nil)
				require.NoError(t, err)
				intent := model.ImageUploadIntent{IntentKey: "old-publication-" + purpose, UserId: owner.Id, ProfileId: profile.ProfileId, ObjectKey: "old-publication.png", Class: purpose, ContentType: bitmap.ContentType, Checksum: bitmap.Checksum, ByteSize: int64(len(bitmap.Data)), Status: "pending", CreatedAt: now - 7*86400}
				object, err := service.StoreImageIntent(t.Context(), intent, bitmap, now-1)
				require.NoError(t, err)
				reason, err := service.ImageCleanupProtectionReason(t.Context(), object)
				require.NoError(t, err)
				assert.Equal(t, "reference", reason)
				_, err = model.ClaimImageObjectDeletion(t.Context(), object.ObjectId, "first-cleaner", now, 60)
				require.ErrorIs(t, err, model.ErrImageConflict, "bytes must be protected before their owner reference is registered")
				require.NoError(t, db.Model(&model.ImageUploadIntent{}).Where("intent_key = ?", intent.IntentKey).Update("lease_expires_at", 0).Error)
				reason, err = service.ImageCleanupProtectionReason(t.Context(), object)
				require.NoError(t, err)
				assert.Empty(t, reason)
				object.ExpiresAt = now + 3600
				require.NoError(t, db.Model(&model.ImageStorageObject{}).Where("object_id = ?", object.ObjectId).Update("expires_at", object.ExpiresAt).Error)
				reason, err = service.ImageCleanupProtectionReason(t.Context(), object)
				require.NoError(t, err)
				assert.Equal(t, "retention", reason, "an unreferenced object must still honor its own retention period")
				_, err = model.ClaimImageObjectDeletion(t.Context(), object.ObjectId, "retention-cleaner", now, 60)
				require.ErrorIs(t, err, model.ErrImageConflict)
				object.ExpiresAt = now - 1
				require.NoError(t, db.Model(&model.ImageStorageObject{}).Where("object_id = ?", object.ObjectId).Update("expires_at", object.ExpiresAt).Error)
				reused, err := service.StoreImageIntent(t.Context(), intent, bitmap, now-1)
				require.NoError(t, err)
				assert.Equal(t, object.ObjectId, reused.ObjectId)
				assert.Equal(t, intent.CreatedAt, reused.CreatedAt, "publication reservation does not rewrite object metadata")
				_, err = model.ClaimImageObjectDeletion(t.Context(), object.ObjectId, "retry-cleaner", now, 60)
				require.ErrorIs(t, err, model.ErrImageConflict, "reusing old bytes must renew publication protection")
				if purpose == "durable" {
					_, _, err := model.CommitImageLibraryItem(t.Context(), model.ImageLibraryItem{AssetId: "publication-library", UserId: owner.Id, ObjectId: object.ObjectId, SourceKey: "publication-library", Fingerprint: "publication-library", CreatedAt: now, ExpiresAt: now + 3600}, 10, 1<<20, "")
					require.NoError(t, err)
				} else {
					input := model.ImageInputObject{InputId: "publication-input", TokenId: 7, KeyHash: "publication-input", Fingerprint: "publication-input", IntentKey: intent.IntentKey, ByteSize: object.ByteSize, Status: "reserved", LeaseExpiresAt: now + 600, CreatedAt: now, ExpiresAt: now + 3600}
					require.NoError(t, db.Create(&input).Error)
					require.NoError(t, model.ConfirmImageInput(t.Context(), input, object, "publication-input-url"))
				}
				require.NoError(t, db.Model(&model.ImageUploadIntent{}).Where("intent_key = ?", intent.IntentKey).Update("lease_expires_at", 0).Error)
				_, err = model.ClaimImageObjectDeletion(t.Context(), object.ObjectId, "referenced-cleaner", now, 60)
				require.ErrorIs(t, err, model.ErrImageConflict)
				if purpose == "durable" {
					require.NoError(t, db.Model(&model.ImageLibraryItem{}).Where("object_id = ?", object.ObjectId).Update("deleted_at", now).Error)
				} else {
					require.NoError(t, db.Model(&model.ImageInputObject{}).Where("object_id = ?", object.ObjectId).Update("expires_at", now-1).Error)
				}
				_, err = model.ClaimImageObjectDeletion(t.Context(), object.ObjectId, "final-cleaner", now, 60)
				require.NoError(t, err)
				_, err = service.StoreImageIntent(t.Context(), intent, bitmap, now-1)
				require.Error(t, err, "publication cannot revive an object already claimed for deletion")
				var saved model.ImageUploadIntent
				require.NoError(t, db.Where("intent_key = ?", intent.IntentKey).Take(&saved).Error)
				assert.Zero(t, saved.LeaseExpiresAt)
			})
		}
	})
}

func TestVideoRoutingManagementAPI(t *testing.T) {
	dialect := cmp.Or(os.Getenv("RETRY_POLICY_TEST_DIALECT"), "sqlite")
	db, _ := newAuditTestDatabase(t, dialect, os.Getenv("RETRY_POLICY_TEST_DSN"))
	previousDB, previousLogDB, previousType := model.DB, model.LOG_DB, common.MainDatabaseType()
	previousRedis, previousRegistry := common.RedisEnabled, jsplugin.DefaultRegistry
	model.DB, model.LOG_DB, common.RedisEnabled = db, db, false
	jsplugin.DefaultRegistry = jsplugin.NewRegistry()
	common.SetMainDatabaseType(common.DatabaseType(dialect))
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RedisEnabled = previousDB, previousLogDB, previousRedis
		jsplugin.DefaultRegistry = previousRegistry
		common.SetMainDatabaseType(previousType)
		connection, err := db.DB()
		if assert.NoError(t, err) {
			assert.NoError(t, connection.Close())
		}
	})
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.User{}, &model.AuditLog{}, &model.Log{}, &model.Channel{}, &model.Ability{}, &model.ImageGroupPolicy{}, &model.ImageChannelPool{}, &model.TokenImagePlatformMapping{}))
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "routing-admin", Role: common.RoleRootUser, Status: common.UserStatusEnabled}).Error)
	source, err := os.ReadFile(filepath.Join("..", "plugins", "tasks", "drama", "plugin.js"))
	require.NoError(t, err)
	_, err = jsplugin.DefaultRegistry.Register(string(source), jsplugin.Options{})
	require.NoError(t, err)
	pluginSetting, mapping := `{"task_plugin_key":"drama"}`, `{"target-E":"seedance2.5-E"}`
	channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Name: "Economy", Models: "target-E", Group: "default", Key: "routing-private-key", Setting: &pluginSetting, ModelMapping: &mapping}
	require.NoError(t, db.Create(&channel).Error)
	request := func(method, path string, body any, role int) *httptest.ResponseRecorder {
		encoded, err := common.Marshal(body)
		require.NoError(t, err)
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set("id", 1); c.Set("role", role) })
		router.GET("/rules", middleware.RequirePermission(authz.ImageConfigRead), GetVideoRoutingConfig)
		router.PUT("/rules", middleware.RequirePermission(authz.ImageConfigManage), UpdateVideoRoutingConfig)
		router.GET("/options", middleware.RequirePermission(authz.ImageConfigRead), GetVideoRoutingOptions)
		router.POST("/preview", middleware.RequirePermission(authz.ImageConfigRead), PreviewMediaRouting)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, path, bytes.NewReader(encoded)))
		return recorder
	}
	for _, route := range []struct{ method, path string }{{http.MethodGet, "/rules"}, {http.MethodPut, "/rules"}, {http.MethodGet, "/options"}, {http.MethodPost, "/preview"}} {
		assert.Equal(t, http.StatusForbidden, request(route.method, route.path, nil, common.RoleCommonUser).Code)
	}
	initial := request(http.MethodGet, "/rules", nil, common.RoleRootUser)
	require.Equal(t, http.StatusOK, initial.Code, initial.Body.String())
	var response struct {
		Data model.VideoRoutingConfig `json:"data"`
	}
	require.NoError(t, common.Unmarshal(initial.Body.Bytes(), &response))
	assert.Equal(t, model.VideoRoutingConfig{Version: 1, Rules: []model.VideoRoutingRule{}}, response.Data)
	assert.Equal(t, http.StatusPreconditionRequired, request(http.MethodPut, "/rules", gin.H{"version": 1, "enabled": false, "rules": []any{}}, common.RoleRootUser).Code)
	config := response.Data
	saved := request(http.MethodPut, "/rules", config, common.RoleRootUser)
	require.Equal(t, http.StatusOK, saved.Code, saved.Body.String())
	require.NoError(t, common.Unmarshal(saved.Body.Bytes(), &response))
	assert.EqualValues(t, 1, response.Data.Revision)
	assert.Equal(t, http.StatusConflict, request(http.MethodPut, "/rules", config, common.RoleRootUser).Code)
	stored, err := model.GetVideoRoutingConfig(t.Context())
	require.NoError(t, err)
	assert.Equal(t, response.Data, stored, "a stale save must preserve the accepted configuration")
	options := request(http.MethodGet, "/options?group=default", nil, common.RoleRootUser)
	require.Equal(t, http.StatusOK, options.Code, options.Body.String())
	assert.Contains(t, options.Body.String(), `"model":"target-E"`)
	assert.Contains(t, options.Body.String(), `"upstream_model":"seedance2.5-E"`)
	assert.NotContains(t, options.Body.String(), "routing-private-key")
	otherGroup := request(http.MethodGet, "/options?group=other", nil, common.RoleRootUser)
	require.Equal(t, http.StatusOK, otherGroup.Code)
	assert.NotContains(t, otherGroup.Body.String(), "target-E")
	for _, tc := range []struct {
		name   string
		config model.VideoRoutingConfig
	}{
		{name: "unsupported draft version", config: model.VideoRoutingConfig{Version: 2}},
		{name: "invalid target in disabled draft", config: model.VideoRoutingConfig{Version: 1, Rules: []model.VideoRoutingRule{{ID: "invalid", Name: "Invalid", OnExhausted: "original", Targets: []model.VideoRoutingTarget{{ChannelID: 0, Model: "target-E"}}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview := request(http.MethodPost, "/preview", service.MediaRoutingPreviewRequest{Group: "default", Platform: "mixed", MediaType: "video", Model: "seedance2.5-A", Resolution: "480p", Seconds: common.GetPointer(20), VideoRoutingConfig: &tc.config}, common.RoleRootUser)
			assert.Equal(t, http.StatusBadRequest, preview.Code, preview.Body.String())
			after, err := model.GetVideoRoutingConfig(t.Context())
			require.NoError(t, err)
			assert.Equal(t, stored, after, "preview must not save its draft")
		})
	}
}

func TestSynchronousImageFallbackKeyFailure(t *testing.T) {
	dialect := cmp.Or(os.Getenv("RETRY_POLICY_TEST_DIALECT"), "sqlite")
	db, _ := newAuditTestDatabase(t, dialect, os.Getenv("RETRY_POLICY_TEST_DSN"))
	previousDB, previousCache := model.DB, common.MemoryCacheEnabled
	previousType := common.MainDatabaseType()
	previousCapability := service.ImageChannelCapabilityFunc
	previousGroups := setting.UserUsableGroups2JSONString()
	model.DB, common.MemoryCacheEnabled = db, false
	common.SetMainDatabaseType(common.DatabaseType(dialect))
	t.Cleanup(func() {
		model.DB, common.MemoryCacheEnabled = previousDB, previousCache
		common.SetMainDatabaseType(previousType)
		service.ImageChannelCapabilityFunc = previousCapability
		assert.NoError(t, setting.UpdateUserUsableGroupsByJSONString(previousGroups))
		connection, err := db.DB()
		if assert.NoError(t, err) {
			assert.NoError(t, connection.Close())
		}
	})
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.ImageGroupPolicy{}, &model.ImageChannelPool{}, &model.TokenImagePlatformMapping{}))
	service.ImageChannelCapabilityFunc = func(model.Channel, string) dto.ImageCapability {
		return dto.ImageCapability{Provider: "openai", Protocol: "openai_images", Generate: true}
	}
	const modelName = "gpt-image-2"
	fallbackOrganization := "fallback-organization"
	channels := []model.Channel{
		{Id: 1, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Group: "default", Models: modelName, Key: "ordinary-key"},
		{Id: 2, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Group: "default", Models: modelName, Key: "fallback-key-1\nfallback-key-2", OpenAIOrganization: &fallbackOrganization, ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeyMode: constant.MultiKeyModePolling}},
	}
	require.NoError(t, db.Create(&channels).Error)
	require.NoError(t, db.Create(&[]model.Ability{{Group: "default", Model: modelName, ChannelId: 1, Enabled: true}, {Group: "default", Model: modelName, ChannelId: 2, Enabled: true}}).Error)
	policy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "openai"), Group: "default", Platform: "openai", Enabled: true, PoolMode: "resolution", Models: `[{"id":"gpt-image-2","resolutions":["1K"]}]`}
	require.NoError(t, db.Create(&policy).Error)
	key := service.ImagePoolBindingKey(policy, modelName, "1K")
	require.NoError(t, db.Create(&[]model.ImageChannelPool{
		{BindingKey: key, Group: "default", Platform: "openai", Mode: "resolution", Resolution: "1K", ChannelId: 1, Priority: 10},
		{BindingKey: key, Group: "default", Platform: "openai", Mode: "resolution", Resolution: "1K", ChannelId: 2, IsFallback: true},
	}).Error)
	const callback = "test:sync-fallback-key-unavailable"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*model.Channel); ok {
			tx.AddError(errors.New("fallback polling key lookup unavailable"))
		}
	}))
	t.Cleanup(func() { assert.NoError(t, db.Callback().Query().Remove(callback)) })
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-2","size":"1024x1024"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("id", 1)
	c.Set("use_channel", []string{"9"})
	common.SetContextKey(c, constant.ContextKeyChannelOrganization, "previous-organization")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	retry := 1
	info := &relaycommon.RelayInfo{OriginModelName: modelName, UserGroup: "default", ChannelMeta: &relaycommon.ChannelMeta{}}
	selected, apiErr := getChannel(c, info, &service.RetryParam{Ctx: c, TokenGroup: "default", ModelName: modelName, Retry: &retry})
	require.Nil(t, apiErr)
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, "ordinary-key", common.GetContextKeyString(c, constant.ContextKeyChannelKey))
	assert.Empty(t, common.GetContextKeyString(c, constant.ContextKeyChannelOrganization), "retry must not inherit either previous channel's organization")
	assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey))
	assert.Equal(t, []string{"9"}, c.GetStringSlice("use_channel"), "key lookup failure must not count as an upstream submission")
	assert.Equal(t, 1, retry)
	require.NoError(t, db.Callback().Query().Remove(callback))
	selected, apiErr = getChannel(c, info, &service.RetryParam{Ctx: c, TokenGroup: "default", ModelName: modelName, Retry: &retry})
	require.Nil(t, apiErr)
	require.NotNil(t, selected)
	assert.Equal(t, 2, selected.Id, "local fallback exclusion must not persist into another attempt")
	assert.Equal(t, "fallback-key-1", common.GetContextKeyString(c, constant.ContextKeyChannelKey), "preparation must select exactly one polling key")
	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey))
	assert.Equal(t, 0, c.GetInt(string(constant.ContextKeyChannelMultiKeyIndex)))
	assert.Equal(t, fallbackOrganization, common.GetContextKeyString(c, constant.ContextKeyChannelOrganization))
	require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("binding_key = ? AND channel_id = ?", key, 1).Update("priority", 0).Error)
	require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("binding_key = ? AND channel_id = ?", key, 2).Update("priority", 10).Error)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*model.Channel); ok {
			tx.AddError(errors.New("fallback polling key lookup unavailable"))
		}
	}))
	c.Set("use_channel", []string{})
	selected, apiErr = getChannel(c, info, &service.RetryParam{Ctx: c, TokenGroup: "default", ModelName: modelName, Retry: &retry})
	assert.Nil(t, selected)
	require.NotNil(t, apiErr, "ordinary first-attempt key failures must retain existing behavior")
}

func TestMediaRetryPolicyAPI(t *testing.T) {
	dialect := cmp.Or(os.Getenv("RETRY_POLICY_TEST_DIALECT"), "sqlite")
	db, _ := newAuditTestDatabase(t, dialect, os.Getenv("RETRY_POLICY_TEST_DSN"))
	previousDB, previousLogDB, previousType := model.DB, model.LOG_DB, common.MainDatabaseType()
	previousRedis := common.RedisEnabled
	common.RedisEnabled = false
	model.DB, model.LOG_DB = db, db
	common.SetMainDatabaseType(common.DatabaseType(dialect))
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetMainDatabaseType(previousType)
		common.RedisEnabled = previousRedis
		connection, _ := db.DB()
		_ = connection.Close()
	})
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.MediaRetryPolicyVersion{}, &model.MediaRetryEvent{}, &model.User{}, &model.AuditLog{}, &model.Log{}))
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "retry-admin", Role: common.RoleRootUser, Status: common.UserStatusEnabled}).Error)
	request := func(method, path string, body any, role int) *httptest.ResponseRecorder {
		encoded, err := common.Marshal(body)
		require.NoError(t, err)
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set("id", 1); c.Set("role", role) })
		router.GET("/policy", middleware.RequirePermission(authz.ImageConfigRead), GetMediaRetryPolicy)
		router.PUT("/policy", middleware.RequirePermission(authz.ImageConfigManage), UpdateMediaRetryPolicy)
		router.POST("/preview", middleware.RequirePermission(authz.ImageConfigRead), PreviewMediaRetryPolicy)
		router.POST("/rollback", middleware.RequirePermission(authz.ImageConfigManage), RollbackMediaRetryPolicy)
		router.GET("/samples/:event_id/events", middleware.RequirePermission(authz.ImageConfigRead), ListMediaRetrySampleEvents)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(method, path, bytes.NewReader(encoded)))
		return recorder
	}
	policy := mediaretry.Policy{Rules: []mediaretry.Rule{{ID: "busy", Name: "Busy", Enabled: true, Match: mediaretry.Match{ContainsAny: []string{"busy"}}, Steps: []mediaretry.Step{{ID: "same", Action: mediaretry.SameChannel, MaxAttempts: 2}}}}}
	assert.Equal(t, http.StatusForbidden, request(http.MethodPut, "/policy", policy, common.RoleCommonUser).Code)
	assert.Equal(t, http.StatusForbidden, request(http.MethodPost, "/preview", gin.H{"policy": policy}, common.RoleCommonUser).Code)
	assert.Equal(t, http.StatusPreconditionRequired, request(http.MethodPut, "/policy", gin.H{"rules": policy.Rules}, common.RoleRootUser).Code)
	saved := request(http.MethodPut, "/policy", policy, common.RoleRootUser)
	require.Equal(t, http.StatusOK, saved.Code, saved.Body.String())
	assert.Equal(t, http.StatusConflict, request(http.MethodPut, "/policy", policy, common.RoleRootUser).Code)
	invalid := policy
	invalid.Rules = []mediaretry.Rule{{ID: "bad", Name: "Bad", Match: mediaretry.Match{Regex: "["}, Steps: policy.Rules[0].Steps}}
	assert.Equal(t, http.StatusBadRequest, request(http.MethodPut, "/policy", invalid, common.RoleRootUser).Code)
	preview := request(http.MethodPost, "/preview", gin.H{"policy": policy, "fact": mediaretry.Fact{Message: "busy"}}, common.RoleRootUser)
	require.Equal(t, http.StatusOK, preview.Code, preview.Body.String())
	var response struct {
		Data struct {
			Mode     string              `json:"mode"`
			Decision mediaretry.Decision `json:"decision"`
			Fact     mediaretry.Fact     `json:"fact"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(preview.Body.Bytes(), &response))
	assert.Equal(t, "text_only", response.Data.Mode)
	assert.Equal(t, mediaretry.SameChannel, response.Data.Decision.Action)
	redacted := request(http.MethodPost, "/preview", gin.H{"policy": policy, "fact": mediaretry.Fact{Message: `{"error":{"message":"busy"},"request":{"prompt":"private-prompt-canary","api_key":"private-key-canary"}}`}}, common.RoleRootUser)
	require.Equal(t, http.StatusOK, redacted.Code)
	assert.NotContains(t, redacted.Body.String(), "private-prompt-canary")
	assert.NotContains(t, redacted.Body.String(), "private-key-canary")
	var count int64
	require.NoError(t, db.Model(&model.MediaRetryEvent{}).Count(&count).Error)
	assert.Zero(t, count, "simulation must not write execution events")
	sampleFact := mediaretry.Fact{MediaType: "video", HTTPStatus: 503, Message: "busy", Unknown: true, HasUpstreamTask: true}
	event, err := model.NewMediaRetryEvent("video-sample", 1, sampleFact, mediaretry.Decision{}, mediaretry.State{TotalLimit: 2, Now: 100})
	require.NoError(t, err)
	require.NoError(t, model.RecordMediaRetryEventTx(db, event))
	persisted, err := model.GetLatestMediaRetryEvent(t.Context(), "video-sample")
	require.NoError(t, err)
	detailPath := "/samples/" + persisted.Fingerprint + "/events"
	assert.Equal(t, http.StatusForbidden, request(http.MethodGet, detailPath, nil, common.RoleCommonUser).Code)
	details := request(http.MethodGet, detailPath, nil, common.RoleRootUser)
	require.Equal(t, http.StatusOK, details.Code, details.Body.String())
	assert.Contains(t, details.Body.String(), "video-sample")
	assert.NotContains(t, details.Body.String(), "fact_json")
	assert.NotContains(t, details.Body.String(), "state_json")
	filtered := request(http.MethodGet, detailPath+"?start_timestamp=1&end_timestamp=1", nil, common.RoleRootUser)
	require.Equal(t, http.StatusOK, filtered.Code)
	assert.Contains(t, filtered.Body.String(), `"total":0`)
	samplePolicy := policy
	samplePolicy.Rules = []mediaretry.Rule{policy.Rules[0]}
	samplePolicy.Rules[0].Scope.MediaTypes = []string{"video"}
	samplePolicy.Rules[0].Match.HTTPStatuses = []int{503}
	preview = request(http.MethodPost, "/preview", gin.H{"policy": samplePolicy, "event_id": persisted.ID, "fact": mediaretry.Fact{MediaType: "image", HTTPStatus: 400, Message: "different error", Unknown: false}}, common.RoleRootUser)
	require.Equal(t, http.StatusOK, preview.Code, preview.Body.String())
	require.NoError(t, common.Unmarshal(preview.Body.Bytes(), &response))
	assert.Equal(t, "sample", response.Data.Mode)
	assert.Equal(t, sampleFact, response.Data.Fact, "saved sample facts override caller media, status, message and unknown outcome")
	assert.True(t, response.Data.Decision.Matched, "the rule requires the sample's video media type, HTTP 503 and busy diagnostic")
	assert.Equal(t, "busy", response.Data.Decision.RuleID)
	assert.Equal(t, mediaretry.SameChannel, response.Data.Decision.Action, "matched custom recovery also applies to an unknown sample")
	rollback := request(http.MethodPost, "/rollback", gin.H{"revision": 1, "target_revision": 0}, common.RoleRootUser)
	require.Equal(t, http.StatusOK, rollback.Code, rollback.Body.String())
	current, err := model.GetMediaRetryPolicy(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(2), current.Revision)
	assert.Empty(t, current.Rules)
}

func TestTabtabWorkbenchCapabilitiesDatabaseMatrix(t *testing.T) {
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			var dialector gorm.Dialector = sqlite.Open(filepath.Join(t.TempDir(), "tabtab-capabilities.db"))
			if engine == "mysql" {
				dsn := os.Getenv("IMAGE_CONFIG_TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("IMAGE_CONFIG_TEST_MYSQL_DSN is not configured")
				}
				require.Contains(t, dsn, "/new_api_image_config_test")
				dialector = mysql.Open(dsn)
			} else if engine == "postgres" {
				dsn := os.Getenv("IMAGE_CONFIG_TEST_PG_DSN")
				if dsn == "" {
					t.Skip("IMAGE_CONFIG_TEST_PG_DSN is not configured")
				}
				require.True(t, strings.Contains(dsn, "dbname=new_api_image_config_test") || strings.Contains(dsn, "/new_api_image_config_test"))
				dialector = postgres.Open(dsn)
			}
			db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			connection, err := db.DB()
			require.NoError(t, err)
			previousDB, previousType, previousRedis, previousRedisEnabled := model.DB, common.MainDatabaseType(), common.RDB, common.RedisEnabled
			model.DB = db
			common.SetMainDatabaseType(common.DatabaseType(engine))
			redisServer := miniredis.RunT(t)
			redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
			common.RDB, common.RedisEnabled = redisClient, true
			entities := []any{&model.Channel{}, &model.Ability{}, &model.ImageGroupPolicy{}, &model.ImageChannelPool{}, &model.TokenImagePlatformMapping{}, &model.Option{}, &model.User{}, &model.Token{}, &model.ImageStorageProfile{}}
			t.Cleanup(func() {
				model.DB, common.RDB, common.RedisEnabled = previousDB, previousRedis, previousRedisEnabled
				common.SetMainDatabaseType(previousType)
				assert.NoError(t, redisClient.Close())
				assert.NoError(t, db.Migrator().DropTable(entities...))
				assert.NoError(t, connection.Close())
			})
			t.Setenv("ASYNC_IMAGE_PAYLOAD_KEYS", "tabtab-cap:"+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{6}, 32)))
			t.Setenv("ASYNC_IMAGE_ACTIVE_KEY_ID", "tabtab-cap")
			require.NoError(t, db.AutoMigrate(entities...))
			cfg := service.DefaultImageRuntimeConfig()
			cfg.AsyncEnabled = true
			require.NoError(t, service.SaveImageRuntimeConfig(t.Context(), cfg))
			require.NoError(t, db.Create(&model.ImageStorageProfile{ProfileId: "tabtab-storage", Class: "temporary", Backend: "local", Provider: "local", Root: t.TempDir(), Active: true}).Error)
			user := model.User{Username: "tabtab-cap-user", Group: "default", Status: common.UserStatusEnabled, Quota: 1000000}
			require.NoError(t, db.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: "tabtab-cap-token", Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
			require.NoError(t, db.Create(&token).Error)
			channel := model.Channel{Type: constant.ChannelTypeTabTab, Name: "TabTab capability fixture", Key: "sk_private-capability-key", Models: "public-gpt,fixed,lite", Group: "default", Status: common.ChannelStatusEnabled, ModelMapping: common.GetPointer(`{"public-gpt":"redirect","redirect":"gpt-image-2","fixed":"mj","lite":"gemini-3.1-flash-lite-image"}`)}
			require.NoError(t, db.Create(&channel).Error)
			for _, name := range []string{"public-gpt", "fixed", "lite"} {
				require.NoError(t, db.Create(&model.Ability{Group: "default", Model: name, ChannelId: channel.Id, Enabled: true}).Error)
			}
			catalog, err := common.Marshal([]service.ImageModelCapability{
				{Id: "public-gpt", MaxOutputImages: 8, MaxReferenceImages: 4, Resolutions: []string{"1K", "2K", "4K"}, Qualities: []string{"high", "xhigh"}, Formats: []string{"png", "gif"}, Backgrounds: []string{"opaque", "invalid"}},
				{Id: "fixed", MaxOutputImages: 8, MaxReferenceImages: 4, Resolutions: []string{"1K", "2K"}},
				{Id: "lite", MaxOutputImages: 8, MaxReferenceImages: 4, Resolutions: []string{"1K", "2K"}},
			})
			require.NoError(t, err)
			policy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "tabtab"), Group: "default", Platform: "tabtab", PoolMode: "model_resolution", Models: string(catalog), Enabled: true, AsyncEnabled: true}
			require.NoError(t, db.Create(&policy).Error)
			fixedBinding := model.ImageChannelPool{BindingKey: service.ImagePoolBindingKey(policy, "fixed", "AUTO"), Group: "default", Platform: "tabtab", Mode: "model_resolution", Model: "fixed", Resolution: "AUTO", ChannelId: channel.Id}
			liteBinding := model.ImageChannelPool{BindingKey: service.ImagePoolBindingKey(policy, "lite", "AUTO"), Group: "default", Platform: "tabtab", Mode: "model_resolution", Model: "lite", Resolution: "AUTO", ChannelId: channel.Id}
			require.NoError(t, db.Create(&fixedBinding).Error)
			require.NoError(t, db.Create(&liteBinding).Error)
			mixedCatalog, err := common.Marshal([]service.ImageModelCapability{{Id: "fixed", MaxOutputImages: 8, MaxReferenceImages: 4, Resolutions: []string{"1K", "2K"}}})
			require.NoError(t, err)
			mixedPolicy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("default", "mixed"), Group: "default", Platform: "mixed", PoolMode: "model_resolution", Models: string(mixedCatalog), Enabled: true, AsyncEnabled: true}
			require.NoError(t, db.Create(&mixedPolicy).Error)
			require.NoError(t, db.Create(&model.ImageChannelPool{BindingKey: service.ImagePoolBindingKey(mixedPolicy, "fixed", "AUTO"), Group: "default", Platform: "mixed", Mode: "model_resolution", Model: "fixed", Resolution: "AUTO", ChannelId: channel.Id}).Error)
			previousPrices := ratio_setting.ModelPrice2JSONString()
			t.Cleanup(func() { assert.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices)) })
			prices := ratio_setting.GetModelPriceCopy()
			prices["fixed"] = 0.01
			encodedPrices, err := common.Marshal(prices)
			require.NoError(t, err)
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(encodedPrices)))
			configurationReads := make(map[string]int)
			callback := "workbench_configuration_reads"
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
				configurationReads[tx.Statement.Table]++
			}))
			t.Cleanup(func() { assert.NoError(t, db.Callback().Query().Remove(callback)) })
			for _, closed := range []bool{false, true} {
				t.Run(fmt.Sprintf("closed_AUTO_%t", closed), func(t *testing.T) {
					if closed {
						require.NoError(t, db.Model(&fixedBinding).Update("channel_id", 0).Error)
					}
					router := gin.New()
					router.Use(func(c *gin.Context) { c.Set("id", user.Id) })
					router.GET("/capabilities/:token_id", GetImageWorkbenchCapabilities)
					recorder := httptest.NewRecorder()
					clear(configurationReads)
					router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/capabilities/"+strconv.Itoa(token.Id), nil))
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					assert.LessOrEqual(t, configurationReads["abilities"], 3, "listing several models and resolutions must reuse group routing data")
					assert.LessOrEqual(t, configurationReads["image_storage_profiles"], 1, "one catalog request must open temporary storage at most once")
					t.Logf("catalog configuration reads: abilities=%d temporary_storage=%d", configurationReads["abilities"], configurationReads["image_storage_profiles"])
					assert.NotContains(t, recorder.Body.String(), "sk_private-capability-key")
					var response struct {
						Data struct {
							Models []struct {
								ID         string                       `json:"id"`
								Platform   string                       `json:"platform"`
								Available  bool                         `json:"available"`
								Parameters []string                     `json:"supported_parameters"`
								Capability service.ImageModelCapability `json:"capability"`
							} `json:"models"`
						} `json:"data"`
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					seen := make(map[string]bool)
					mixedFixed := false
					for _, entry := range response.Data.Models {
						if entry.Platform == "mixed" && entry.ID == "fixed" {
							mixedFixed = true
							assert.True(t, entry.Available)
							assert.Equal(t, []string{"AUTO"}, entry.Capability.Resolutions)
							assert.NotContains(t, entry.Parameters, "size")
							assert.NotContains(t, entry.Parameters, "aspect_ratio")
						}
						if entry.Platform != "tabtab" {
							continue
						}
						seen[entry.ID] = true
						assert.True(t, entry.Available)
						assert.Equal(t, 1, entry.Capability.MaxOutputImages)
						if entry.ID == "public-gpt" {
							assert.Equal(t, []string{"1K", "2K"}, entry.Capability.Resolutions)
							assert.Equal(t, []string{"high"}, entry.Capability.Qualities)
							assert.Equal(t, []string{"png"}, entry.Capability.Formats)
							assert.Equal(t, []string{"opaque"}, entry.Capability.Backgrounds)
						} else {
							assert.Equal(t, []string{"AUTO"}, entry.Capability.Resolutions)
							assert.NotContains(t, entry.Parameters, "size")
							assert.NotContains(t, entry.Parameters, "resolution")
							if entry.ID == "lite" {
								assert.Contains(t, entry.Parameters, "aspect_ratio")
							} else {
								assert.NotContains(t, entry.Parameters, "aspect_ratio")
							}
						}
					}
					assert.True(t, seen["public-gpt"], "chained aliases must resolve through discovery and admission")
					assert.True(t, seen["lite"])
					assert.Equal(t, !closed, seen["fixed"], "fixed variants must honor the actual AUTO pool")
					assert.True(t, mixedFixed, "mixed AUTO bindings must be discovered even without an AUTO catalog entry")
				})
			}
			request, err := service.ParseAsyncImageRequest([]byte(`{"model":"fixed","prompt":"draw","resolution":"AUTO","n":1}`), "application/json", "/v1/images/generations_async", cfg)
			require.NoError(t, err)
			require.NoError(t, service.PrepareMixedImageAdmission(t.Context(), token, &request))
			require.NotNil(t, request.MixedRouting)
			chosen, _, err := service.PickImageChannel(t.Context(), mixedPolicy, request, service.ImageAccountRouting{})
			require.NoError(t, err)
			assert.Equal(t, channel.Id, chosen.Id)
			named := service.AsyncImageRequest{Platform: "openai", Provider: "tabtab", Dialect: "async", Model: "public-gpt", Prompt: "draw", Count: 2}
			_, _, err = service.PickImageChannel(t.Context(), policy, named, service.ImageAccountRouting{})
			require.Error(t, err, "provider count validation must run before account selection")
			named.Count, named.Resolution = 1, "4K"
			_, _, err = service.PickImageChannel(t.Context(), policy, named, service.ImageAccountRouting{})
			require.Error(t, err, "unsupported provider dimensions must run before account selection")
		})
	}
}

func TestImageChannelPoolOptionsAndValidationDatabaseMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, engine := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			var dialector gorm.Dialector
			versionQuery := "SELECT sqlite_version()"
			switch engine {
			case "mysql":
				dsn := os.Getenv("IMAGE_CONFIG_TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("IMAGE_CONFIG_TEST_MYSQL_DSN is not configured")
				}
				require.Contains(t, dsn, "/new_api_image_config_test", "Use the dedicated disposable image configuration database")
				dialector = mysql.Open(dsn)
				versionQuery = "SELECT VERSION()"
			case "postgres":
				dsn := os.Getenv("IMAGE_CONFIG_TEST_PG_DSN")
				if dsn == "" {
					t.Skip("IMAGE_CONFIG_TEST_PG_DSN is not configured")
				}
				require.True(t, strings.Contains(dsn, "dbname=new_api_image_config_test") || strings.Contains(dsn, "/new_api_image_config_test"), "Use the dedicated disposable image configuration database")
				dialector = postgres.Open(dsn)
				versionQuery = "SELECT VERSION()"
			default:
				dialector = sqlite.Open(filepath.Join(t.TempDir(), "image-config.db") + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)")
			}

			db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			if engine == "sqlite" {
				connection, err := db.DB()
				require.NoError(t, err)
				connection.SetMaxOpenConns(4)
			}
			previousDB := model.DB
			previousType := common.MainDatabaseType()
			previousRedis, previousRedisEnabled := common.RDB, common.RedisEnabled
			previousCapability := service.ImageChannelCapabilityFunc
			model.DB = db
			common.SetMainDatabaseType(common.DatabaseType(engine))
			redisServer := miniredis.RunT(t)
			redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
			common.RDB, common.RedisEnabled = redisClient, true
			service.ImageChannelCapabilityFunc = func(channel model.Channel, _ string) dto.ImageCapability {
				switch channel.Type {
				case 1:
					return dto.ImageCapability{Provider: "openai", Protocol: "openai_images", Generate: true}
				case 2:
					return dto.ImageCapability{Provider: "gemini", Protocol: "gemini_native", Generate: true}
				default:
					return dto.ImageCapability{}
				}
			}
			entities := []any{&model.Channel{}, &model.Ability{}, &model.ImageGroupPolicy{}, &model.ImageChannelPool{}, &model.TokenImagePlatformMapping{}, &model.Option{}, &model.User{}, &model.Token{}, &model.ImageStorageProfile{}}
			t.Cleanup(func() {
				model.DB = previousDB
				common.SetMainDatabaseType(previousType)
				common.RDB, common.RedisEnabled = previousRedis, previousRedisEnabled
				assert.NoError(t, redisClient.Close())
				service.ImageChannelCapabilityFunc = previousCapability
				assert.NoError(t, db.Migrator().DropTable(entities...))
				connection, closeErr := db.DB()
				if assert.NoError(t, closeErr) {
					assert.NoError(t, connection.Close())
				}
			})
			require.NoError(t, db.AutoMigrate(entities...))
			require.NoError(t, db.AutoMigrate(entities...))
			var version string
			require.NoError(t, db.Raw(versionQuery).Scan(&version).Error)
			t.Logf("Database version: %s", version)

			t.Run("fallback column upgrades existing pools without changing their identity", func(t *testing.T) {
				verifyImagePoolFallbackMigration(t, db)
			})

			channels := []model.Channel{
				{Id: 11, Type: 1, Name: "OpenAI primary", Key: "openai-secret", Status: common.ChannelStatusEnabled, Models: "image-alpha,hidden-model", Group: "default"},
				{Id: 12, Type: 2, Name: "Gemini account", Key: "gemini-secret", Status: common.ChannelStatusEnabled, Models: "image-alpha", Group: "default"},
				{Id: 13, Type: 1, Name: "Disabled OpenAI", Key: "disabled-secret", Status: common.ChannelStatusManuallyDisabled, Models: "image-alpha", Group: "default"},
			}
			require.NoError(t, db.Create(&channels).Error)
			require.NoError(t, db.Create(&[]model.Ability{
				{Group: "default", Model: "image-alpha", ChannelId: 11, Enabled: true},
				{Group: "default", Model: "image-alpha", ChannelId: 12, Enabled: true},
				{Group: "default", Model: "image-alpha", ChannelId: 13, Enabled: true},
				{Group: "default", Model: "hidden-model", ChannelId: 11, Enabled: true},
			}).Error)
			catalog, err := common.Marshal([]service.ImageModelCapability{{Id: "image-alpha", Label: "Image Alpha", MaxOutputImages: 1}})
			require.NoError(t, err)
			require.NoError(t, db.Create(&model.ImageGroupPolicy{
				PolicyKey:    service.ImageIdentityHash("default", "openai"),
				Group:        "default",
				Platform:     "openai",
				PoolMode:     "model",
				Models:       string(catalog),
				Enabled:      true,
				AsyncEnabled: true,
				Version:      1,
			}).Error)

			optionsRecorder := httptest.NewRecorder()
			optionsContext, _ := gin.CreateTestContext(optionsRecorder)
			optionsContext.Request = httptest.NewRequest(http.MethodGet, "/?group=default&platform=openai", nil)
			GetImageChannelPoolOptions(optionsContext)
			require.Equal(t, http.StatusOK, optionsRecorder.Code, optionsRecorder.Body.String())
			var optionsResponse struct {
				Data service.ImagePoolSelectionOptions `json:"data"`
			}
			require.NoError(t, common.Unmarshal(optionsRecorder.Body.Bytes(), &optionsResponse))
			require.Equal(t, []service.ImagePoolModelOption{{Id: "image-alpha", Label: "Image Alpha", MediaTypes: []string{"image"}, ChannelIds: []int{11}}}, optionsResponse.Data.Models)
			assert.Equal(t, []service.ImagePoolChannelOption{{Id: 11, Name: "OpenAI primary"}}, optionsResponse.Data.Channels)
			for _, secret := range []string{"openai-secret", "gemini-secret", "disabled-secret"} {
				assert.NotContains(t, optionsRecorder.Body.String(), secret)
			}

			validBody, err := common.Marshal(gin.H{
				"group": "default", "platform": "openai", "mode": "model", "model": "image-alpha",
				"channels": []gin.H{{"id": 11, "priority": 7}},
			})
			require.NoError(t, err)
			validRecorder := httptest.NewRecorder()
			validContext, _ := gin.CreateTestContext(validRecorder)
			validContext.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(validBody))
			SaveImageChannelPool(validContext)
			require.Equal(t, http.StatusOK, validRecorder.Code, validRecorder.Body.String())
			var saved model.ImageChannelPool
			require.NoError(t, db.Where("channel_id = ?", 11).Take(&saved).Error)
			assert.Equal(t, 7, saved.Priority)
			t.Run("runtime configuration revisions", func(t *testing.T) { verifyMediaConfigurationRevisions(t, db) })
			t.Run("routing preview", func(t *testing.T) { verifyMediaRoutingPreview(t, db, redisServer) })
			t.Run("fallback channel API", func(t *testing.T) { verifyImagePoolFallbackAPI(t, db) })
			t.Run("pool weight API preserves legacy input and rejects conflicting aliases", func(t *testing.T) {
				const group = "pool-weight-contract"
				require.NoError(t, db.Create(&model.Ability{Group: group, Model: "image-alpha", ChannelId: 11, Enabled: true}).Error)
				key := service.ImagePoolBindingKey(model.ImageGroupPolicy{Group: group, Platform: "openai", PoolMode: "resolution"}, "", "2K")
				t.Cleanup(func() {
					assert.NoError(t, db.Where("binding_key = ?", key).Delete(&model.ImageChannelPool{}).Error)
					assert.NoError(t, db.Where(map[string]any{"group": group}).Delete(&model.Ability{}).Error)
				})
				for _, tc := range []struct {
					name    string
					channel gin.H
					weight  int
					invalid bool
				}{
					{name: "weight only", channel: gin.H{"id": 11, "weight": 17}, weight: 17},
					{name: "explicit zero", channel: gin.H{"id": 11, "weight": 0}, weight: 0},
					{name: "legacy priority", channel: gin.H{"id": 11, "priority": 7}, weight: 7},
					{name: "matching aliases", channel: gin.H{"id": 11, "weight": 9, "priority": 9}, weight: 9},
					{name: "zero aliases", channel: gin.H{"id": 11, "weight": 0, "priority": 0}, weight: 0},
					{name: "omitted weight keeps legacy default", channel: gin.H{"id": 11}, weight: 0},
					{name: "conflicting explicit zero", channel: gin.H{"id": 11, "weight": 0, "priority": 7}, invalid: true},
					{name: "conflicting positive weight", channel: gin.H{"id": 11, "weight": 7, "priority": 0}, invalid: true},
					{name: "negative weight", channel: gin.H{"id": 11, "weight": -1}, invalid: true},
					{name: "oversized weight", channel: gin.H{"id": 11, "weight": 1000001}, invalid: true},
				} {
					t.Run(tc.name, func(t *testing.T) {
						var before []model.ImageChannelPool
						require.NoError(t, db.Where("binding_key = ?", key).Order("id").Find(&before).Error)
						expectedIDs := make([]int, len(before))
						for i := range before {
							expectedIDs[i] = before[i].Id
						}
						body, err := common.Marshal(gin.H{
							"group": group, "platform": "openai", "mode": "resolution", "resolution": "2K",
							"expected_ids": expectedIDs, "channels": []gin.H{tc.channel},
						})
						require.NoError(t, err)
						recorder := httptest.NewRecorder()
						context, _ := gin.CreateTestContext(recorder)
						context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
						SaveImageChannelPool(context)
						var after []model.ImageChannelPool
						require.NoError(t, db.Where("binding_key = ?", key).Order("id").Find(&after).Error)
						if tc.invalid {
							assert.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
							assert.Equal(t, before, after, "invalid aliases must not change the stored binding or revision")
							return
						}
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						require.Len(t, after, 1)
						assert.Equal(t, tc.weight, after[0].Priority)
						var response struct {
							Data []struct {
								ChannelID int  `json:"channel_id"`
								Weight    *int `json:"weight"`
								Priority  *int `json:"priority"`
							} `json:"data"`
						}
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
						require.Len(t, response.Data, 1)
						require.NotNil(t, response.Data[0].Weight)
						require.NotNil(t, response.Data[0].Priority)
						assert.Equal(t, 11, response.Data[0].ChannelID)
						assert.Equal(t, tc.weight, *response.Data[0].Weight)
						assert.Equal(t, tc.weight, *response.Data[0].Priority)
					})
				}
			})

			t.Run("pool compare and swap covers concurrent creation and editing", func(t *testing.T) {
				const group = "pool-without-policy"
				require.NoError(t, db.Create(&model.Ability{Group: group, Model: "image-alpha", ChannelId: 11, Enabled: true}).Error)
				key := service.ImagePoolBindingKey(model.ImageGroupPolicy{Group: group, Platform: "openai", PoolMode: "resolution"}, "", "4K")
				t.Cleanup(func() {
					assert.NoError(t, db.Where("binding_key = ?", key).Delete(&model.ImageChannelPool{}).Error)
					assert.NoError(t, db.Where(map[string]any{"group": group}).Delete(&model.Ability{}).Error)
				})
				for _, phase := range []string{"create", "edit"} {
					var expectedIDs []int
					require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("binding_key = ?", key).Order("id").Pluck("id", &expectedIDs).Error)
					responses := make([]*httptest.ResponseRecorder, 2)
					start := make(chan struct{})
					var workers sync.WaitGroup
					for index := range 2 {
						body, err := common.Marshal(gin.H{"group": group, "platform": "openai", "mode": "resolution", "resolution": "4K", "expected_ids": expectedIDs, "channels": []gin.H{{"id": 11, "priority": index + 1}}, "fallback_channel_id": index * 11})
						require.NoError(t, err)
						workers.Go(func() {
							<-start
							recorder := httptest.NewRecorder()
							context, _ := gin.CreateTestContext(recorder)
							context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
							SaveImageChannelPool(context)
							responses[index] = recorder
						})
					}
					close(start)
					workers.Wait()
					require.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{responses[0].Code, responses[1].Code}, "%s: %s / %s", phase, responses[0].Body.String(), responses[1].Body.String())
					var rows []model.ImageChannelPool
					require.NoError(t, db.Where("binding_key = ?", key).Find(&rows).Error)
					require.Len(t, rows, 1, "only the winning edit is stored, with no guard row")
					assert.Equal(t, 11, rows[0].ChannelId)
					assert.Equal(t, rows[0].Priority == 2, rows[0].IsFallback, "the fallback belongs to the winning revision")
					assert.NotContains(t, expectedIDs, rows[0].Id, "a replacement gets a fresh revision")
				}
				require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("binding_key = ?", key).Update("is_fallback", true).Error)
				var before []model.ImageChannelPool
				require.NoError(t, db.Where("binding_key = ?", key).Find(&before).Error)
				require.Len(t, before, 1)
				body, err := common.Marshal(gin.H{"group": group, "platform": "openai", "mode": "resolution", "resolution": "4K", "expected_ids": []int{before[0].Id}, "channels": []gin.H{}})
				require.NoError(t, err)
				const callback = "test:pool-replacement-failure"
				require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
					if rows, ok := tx.Statement.Dest.(*[]model.ImageChannelPool); ok && len(*rows) > 0 {
						tx.AddError(errors.New("injected pool write failure"))
					}
				}))
				recorder := httptest.NewRecorder()
				context, _ := gin.CreateTestContext(recorder)
				context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
				SaveImageChannelPool(context)
				require.NoError(t, db.Callback().Create().Remove(callback))
				assert.Equal(t, http.StatusBadRequest, recorder.Code)
				var after []model.ImageChannelPool
				require.NoError(t, db.Where("binding_key = ?", key).Find(&after).Error)
				assert.Equal(t, before, after, "failed replacement rolls back all rows, including its guard")
				recorder = httptest.NewRecorder()
				context, _ = gin.CreateTestContext(recorder)
				context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
				SaveImageChannelPool(context)
				after = nil
				require.NoError(t, db.Where("binding_key = ?", key).Find(&after).Error)
				require.Len(t, after, 1)
				assert.Zero(t, after[0].ChannelId, "closed bindings retain a real revision")
				assert.False(t, after[0].IsFallback, "closed bindings do not retain a fallback")
				body, err = common.Marshal(gin.H{"group": group, "platform": "openai", "mode": "resolution", "resolution": "4K", "expected_ids": []int{after[0].Id}, "channels": []gin.H{{"id": 11, "priority": 3}}})
				require.NoError(t, err)
				recorder = httptest.NewRecorder()
				context, _ = gin.CreateTestContext(recorder)
				context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
				SaveImageChannelPool(context)
				assert.Equal(t, http.StatusOK, recorder.Code)
			})

			t.Run("pool deletion competes with saving the same revision", func(t *testing.T) {
				const group = "pool-save-delete"
				require.NoError(t, db.Create(&model.Ability{Group: group, Model: "image-alpha", ChannelId: 11, Enabled: true}).Error)
				key := service.ImagePoolBindingKey(model.ImageGroupPolicy{Group: group, Platform: "openai", PoolMode: "resolution"}, "", "2K")
				pool := model.ImageChannelPool{BindingKey: key, Group: group, Platform: "openai", Mode: "resolution", Resolution: "2K", ChannelId: 11, Priority: 1}
				require.NoError(t, db.Create(&pool).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Where("binding_key = ?", key).Delete(&model.ImageChannelPool{}).Error)
					assert.NoError(t, db.Where(map[string]any{"group": group}).Delete(&model.Ability{}).Error)
				})
				body, err := common.Marshal(gin.H{"group": group, "platform": "openai", "mode": "resolution", "resolution": "2K", "expected_ids": []int{pool.Id}, "channels": []gin.H{{"id": 11, "weight": 8}}})
				require.NoError(t, err)
				responses := make([]*httptest.ResponseRecorder, 2)
				start := make(chan struct{})
				var workers sync.WaitGroup
				for index, handler := range []gin.HandlerFunc{SaveImageChannelPool, DeleteImageChannelPool} {
					workers.Go(func() {
						<-start
						recorder := httptest.NewRecorder()
						context, _ := gin.CreateTestContext(recorder)
						context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
						context.Params = gin.Params{{Key: "binding_key", Value: key}}
						handler(context)
						responses[index] = recorder
					})
				}
				close(start)
				workers.Wait()
				require.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{responses[0].Code, responses[1].Code}, "%s / %s", responses[0].Body.String(), responses[1].Body.String())
				var rows []model.ImageChannelPool
				require.NoError(t, db.Where("binding_key = ?", key).Find(&rows).Error)
				if responses[0].Code == http.StatusOK {
					require.Len(t, rows, 1)
					assert.Equal(t, 11, rows[0].ChannelId)
					assert.Equal(t, 8, rows[0].Priority)
				} else {
					assert.Empty(t, rows)
				}
			})

			invalidBody, err := common.Marshal(gin.H{
				"group": "default", "platform": "openai", "mode": "model", "model": "image-alpha",
				"channels": []gin.H{{"id": 12, "priority": 9}},
			})
			require.NoError(t, err)
			invalidRecorder := httptest.NewRecorder()
			invalidContext, _ := gin.CreateTestContext(invalidRecorder)
			invalidContext.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(invalidBody))
			SaveImageChannelPool(invalidContext)
			assert.Equal(t, http.StatusBadRequest, invalidRecorder.Code)
			assert.Contains(t, invalidRecorder.Body.String(), "not enabled for the selected group, platform, and model")
			require.NoError(t, db.Where("channel_id = ?", 11).Take(&saved).Error)
			assert.Equal(t, 7, saved.Priority, "an invalid edit must not replace the saved pool")

			for _, weight := range []int{-1, 1000001} {
				body, err := common.Marshal(gin.H{
					"group": "default", "platform": "openai", "mode": "model", "model": "image-alpha",
					"channels": []gin.H{{"id": 11, "priority": weight}},
				})
				require.NoError(t, err)
				recorder := httptest.NewRecorder()
				context, _ := gin.CreateTestContext(recorder)
				context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
				SaveImageChannelPool(context)
				assert.Equal(t, http.StatusBadRequest, recorder.Code, "invalid weight %d", weight)
				require.NoError(t, db.Where("channel_id = ?", 11).Take(&saved).Error)
				assert.Equal(t, 7, saved.Priority, "invalid weights retain the saved binding")
			}

			t.Run("pool weights override global routing and preserve zero fallback", func(t *testing.T) {
				globalPriority, globalWeight := int64(100), uint(999)
				require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 11).Updates(map[string]any{"priority": globalPriority, "weight": globalWeight}).Error)
				require.NoError(t, db.Create(&[]model.Channel{
					{Id: 21, Type: 1, Name: "Weighted second", Key: "second-key", Status: common.ChannelStatusEnabled, Models: "image-alpha", Group: "default"},
					{Id: 22, Type: 1, Name: "Weighted third", Key: "third-key", Status: common.ChannelStatusEnabled, Models: "image-alpha", Group: "default"},
				}).Error)
				require.NoError(t, db.Create(&[]model.Ability{
					{Group: "default", Model: "image-alpha", ChannelId: 21, Enabled: true},
					{Group: "default", Model: "image-alpha", ChannelId: 22, Enabled: true},
				}).Error)
				t.Cleanup(func() {
					assert.NoError(t, db.Where("binding_key = ?", saved.BindingKey).Delete(&model.ImageChannelPool{}).Error)
					assert.NoError(t, db.Create(&model.ImageChannelPool{BindingKey: saved.BindingKey, Group: "default", Platform: "openai", Mode: "model", Model: "image-alpha", ChannelId: 11, Priority: 7}).Error)
					assert.NoError(t, db.Where("channel_id IN ?", []int{21, 22}).Delete(&model.Ability{}).Error)
					assert.NoError(t, db.Where("id IN ?", []int{21, 22}).Delete(&model.Channel{}).Error)
					assert.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 11).Updates(map[string]any{"priority": 0, "weight": 0}).Error)
				})
				policy := model.ImageGroupPolicy{Group: "default", Platform: "openai", PoolMode: "model"}
				for _, tc := range []struct {
					name     string
					weights  []int
					selected []int
				}{
					{name: "10:9:8", weights: []int{10, 9, 8}, selected: []int{11, 11, 21, 21, 22, 22}},
					{name: "all zero", weights: []int{0, 0, 0}, selected: []int{11, 21, 21, 22, 22, 22}},
					{name: "positive excludes zero", weights: []int{0, 9, 0}, selected: []int{21, 21, 21, 21, 21, 21}},
				} {
					t.Run(tc.name, func(t *testing.T) {
						var expectedIDs []int
						require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("binding_key = ?", saved.BindingKey).Order("id").Pluck("id", &expectedIDs).Error)
						body, err := common.Marshal(gin.H{
							"group": "default", "platform": "openai", "mode": "model", "model": "image-alpha",
							"expected_ids": expectedIDs,
							"channels":     []gin.H{{"id": 11, "priority": tc.weights[0]}, {"id": 21, "priority": tc.weights[1]}, {"id": 22, "priority": tc.weights[2]}},
						})
						require.NoError(t, err)
						recorder := httptest.NewRecorder()
						context, _ := gin.CreateTestContext(recorder)
						context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
						SaveImageChannelPool(context)
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						candidates, err := service.ImageCandidateChannels(t.Context(), policy, "image-alpha", "")
						require.NoError(t, err)
						require.Len(t, candidates, 3)
						slices.SortFunc(candidates, func(a, b model.Channel) int { return cmp.Compare(a.Id, b.Id) })
						weights := make([]int, len(candidates))
						for i := range candidates {
							assert.Zero(t, candidates[i].GetPriority(), "the pool overrides global priorities")
							weights[i] = candidates[i].GetWeight()
						}
						assert.Equal(t, tc.weights, weights)
						for i, position := range []float64{0, 0.37, 0.5, 0.70, 0.71, 0.99} {
							index := service.PickMediaChannelByWeight(weights, position)
							require.GreaterOrEqual(t, index, 0)
							assert.Equal(t, tc.selected[i], candidates[index].Id, "position %g", position)
						}
					})
				}
				request := service.AsyncImageRequest{Model: "image-alpha", Platform: "openai", Provider: "openai", Count: 1, Kind: "text_to_image"}
				selected, _, err := service.PickImageChannel(t.Context(), policy, request, service.ImageAccountRouting{})
				require.NoError(t, err)
				assert.Equal(t, 21, selected.Id, "zero pool weight ignores even a higher global priority and weight")
				videoCatalog, err := common.Marshal([]service.ImageModelCapability{{Id: "image-alpha", MediaType: "video"}})
				require.NoError(t, err)
				require.NoError(t, db.Model(&model.ImageGroupPolicy{}).Where("policy_key = ?", service.ImageIdentityHash("default", "openai")).Update("models", string(videoCatalog)).Error)
				user := model.User{Username: "pool-video-user", Group: "default"}
				require.NoError(t, db.Create(&user).Error)
				token := model.Token{UserId: user.Id, Key: "pool-video-token", Group: "default"}
				require.NoError(t, db.Create(&token).Error)
				plugin := &jsplugin.LoadedPlugin{Meta: jsplugin.Meta{Key: "openai", Models: []string{"image-alpha"}, ChannelTypes: []int{1}}}
				videoRecorder := httptest.NewRecorder()
				videoContext, _ := gin.CreateTestContext(videoRecorder)
				videoContext.Request = httptest.NewRequest(http.MethodPost, "/v1/videos/generations_async", nil)
				videoContext.Set("id", user.Id)
				videoContext.Set("token_id", token.Id)
				videoContext.Set("task_request", map[string]any{"model": "image-alpha", "prompt": "weighted video", "seconds": 5, "resolution": "720p"})
				videoContext.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{Model: "image-alpha", Candidates: []jsplugin.ProtocolBinding{{Plugin: plugin, Protocol: "openai_video"}}})
				RouteAsyncVideo(videoContext)
				require.False(t, videoContext.IsAborted(), videoRecorder.Body.String())
				pin, pinned, _ := service.GetChannelConstraints(videoContext).ResolvedPin()
				require.True(t, pinned)
				assert.Equal(t, 21, pin.ChannelId, "video uses the same zero-weight exclusion as images")
				require.NoError(t, db.Model(&model.ImageGroupPolicy{}).Where("policy_key = ?", service.ImageIdentityHash("default", "openai")).Update("models", string(catalog)).Error)
				require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("binding_key = ? AND channel_id = ?", saved.BindingKey, 21).Update("priority", -9).Error)
				candidates, err := service.ImageCandidateChannels(t.Context(), policy, "image-alpha", "")
				require.NoError(t, err)
				for i := range candidates {
					assert.Zero(t, candidates[i].GetWeight(), "historical negative priorities are zero weights")
				}
				require.NoError(t, db.Where("binding_key = ?", saved.BindingKey).Delete(&model.ImageChannelPool{}).Error)
				selected, _, err = service.PickImageChannel(t.Context(), policy, request, service.ImageAccountRouting{})
				require.NoError(t, err)
				assert.Equal(t, 11, selected.Id, "missing binding preserves global priority routing")
			})

			t.Run("resolution mappings survive storage edits and channel copies", func(t *testing.T) {
				group := "resolution-mapping-test"
				ordinaryMapping := `{"seedream-5-pro":"legacy-image","seedream-5-pro-2K":"wrong-chain-target"}`
				channel := model.Channel{Type: 1, Name: "One upstream", Key: "mapping-test-key", Status: common.ChannelStatusEnabled, Models: "seedream-5-pro,other-image", Group: group, ModelMapping: &ordinaryMapping}
				settings := dto.ChannelSettings{ImageResolutionModelMapping: dto.ImageResolutionModelMapping{
					"seedream-5-pro": {"1K": "seedream-5-pro-1K", "2K": "seedream-5-pro-2K"},
				}}
				channel.SetSetting(settings)
				require.NoError(t, channel.ValidateSettings())
				require.NoError(t, channel.Insert())
				defer func() {
					assert.NoError(t, db.Where(map[string]any{"group": group}).Delete(&model.Ability{}).Error)
					assert.NoError(t, db.Where(map[string]any{"group": group}).Delete(&model.Channel{}).Error)
					assert.NoError(t, db.Where(map[string]any{"group": group}).Delete(&model.ImageChannelPool{}).Error)
					assert.NoError(t, db.Where(map[string]any{"group": group}).Delete(&model.ImageGroupPolicy{}).Error)
				}()
				loaded, err := model.GetChannelById(channel.Id, true)
				require.NoError(t, err)
				assert.Equal(t, settings.ImageResolutionModelMapping, loaded.GetSetting().ImageResolutionModelMapping)

				policy := model.ImageGroupPolicy{Group: group, Platform: "openai", PoolMode: "model_resolution", AsyncEnabled: true}
				for _, resolution := range []string{"1K", "2K"} {
					require.NoError(t, db.Create(&model.ImageChannelPool{BindingKey: service.ImagePoolBindingKey(policy, "seedream-5-pro", resolution), Group: group, Platform: "openai", Mode: "model_resolution", Model: "seedream-5-pro", Resolution: resolution, ChannelId: channel.Id, Priority: 7}).Error)
					candidates, err := service.ImageCandidateChannels(t.Context(), policy, "seedream-5-pro", resolution)
					require.NoError(t, err)
					require.Len(t, candidates, 1)
					var mapping map[string]string
					require.NoError(t, common.UnmarshalJsonStr(candidates[0].GetModelMapping(), &mapping))
					assert.Equal(t, "seedream-5-pro-"+resolution, mapping["seedream-5-pro"])
					assert.Equal(t, 7, candidates[0].GetWeight())
				}
				for _, resolution := range []string{"4K", "", "AUTO"} {
					candidates, err := service.ImageCandidateChannels(t.Context(), policy, "seedream-5-pro", resolution)
					require.NoError(t, err)
					assert.Empty(t, candidates, "unconfigured tier %q must not use the ordinary mapping", resolution)
				}
				candidates, err := service.ImageCandidateChannels(t.Context(), policy, "other-image", "4K")
				require.NoError(t, err)
				require.Len(t, candidates, 1, "rules for one model must not restrict another model")
				assert.Equal(t, ordinaryMapping, candidates[0].GetModelMapping())
				policy.AsyncEnabled = false
				candidates, err = service.ImageCandidateChannels(t.Context(), policy, "seedream-5-pro", "4K")
				require.NoError(t, err)
				require.Len(t, candidates, 1, "synchronous routing retains the ordinary mapping")
				assert.Equal(t, ordinaryMapping, candidates[0].GetModelMapping())

				t.Run("variant-only aliases stay visible only for asynchronous policies", func(t *testing.T) {
					originalCapability := service.ImageChannelCapabilityFunc
					service.ImageChannelCapabilityFunc = func(channel model.Channel, modelName string) dto.ImageCapability {
						capability := originalCapability(channel, modelName)
						if modelName == "seedream-5-pro" {
							var mapping map[string]string
							if common.UnmarshalJsonStr(channel.GetModelMapping(), &mapping) != nil {
								capability.Generate = false
							} else {
								capability.Generate = mapping[modelName] == "seedream-5-pro-1K" || mapping[modelName] == "seedream-5-pro-2K"
							}
						}
						return capability
					}
					defer func() { service.ImageChannelCapabilityFunc = originalCapability }()
					options, err := service.GetImagePoolSelectionOptions(t.Context(), group, "openai")
					require.NoError(t, err)
					assert.True(t, slices.ContainsFunc(options.Models, func(option service.ImagePoolModelOption) bool {
						return option.Id == "seedream-5-pro" && slices.Contains(option.ChannelIds, channel.Id) && slices.Contains(option.MediaTypes, "image")
					}), "a variant-only alias must be selectable before its policy is created")
					catalog, err := common.Marshal([]service.ImageModelCapability{{Id: "seedream-5-pro", Resolutions: []string{"1K", "2K", "4K"}, MaxOutputImages: 1}})
					require.NoError(t, err)
					configuredPolicy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash(group, "openai"), Group: group, Platform: "openai", PoolMode: "model_resolution", Models: string(catalog), Enabled: true, AsyncEnabled: true}
					require.NoError(t, db.Create(&configuredPolicy).Error)
					defer func() { assert.NoError(t, db.Delete(&configuredPolicy).Error) }()
					user := model.User{Username: "resolution-capability-user", AffCode: "imgres", Group: "default", Status: common.UserStatusEnabled}
					require.NoError(t, db.Create(&user).Error)
					token := model.Token{UserId: user.Id, Key: "resolution-capability-token", Group: group, Status: common.TokenStatusEnabled, ExpiredTime: -1}
					require.NoError(t, db.Create(&token).Error)
					for _, async := range []bool{true, false} {
						require.NoError(t, db.Model(&configuredPolicy).Update("async_enabled", async).Error)
						options, err = service.GetImagePoolSelectionOptions(t.Context(), group, "openai")
						require.NoError(t, err)
						if async {
							require.Len(t, options.Models, 1)
							assert.Equal(t, []int{channel.Id}, options.Models[0].ChannelIds)
						} else {
							assert.Empty(t, options.Models, "synchronous policies must not gain support from asynchronous mappings")
						}
						recorder := httptest.NewRecorder()
						ctx, _ := gin.CreateTestContext(recorder)
						ctx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
						ctx.Params = gin.Params{{Key: "token_id", Value: strconv.Itoa(token.Id)}}
						ctx.Set("id", user.Id)
						GetImageWorkbenchCapabilities(ctx)
						require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
						var response struct {
							Data struct {
								Models []struct {
									Id         string                       `json:"id"`
									Capability service.ImageModelCapability `json:"capability"`
								} `json:"models"`
							} `json:"data"`
						}
						require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
						if async {
							require.Len(t, response.Data.Models, 1, "enumeration must not require an unspecified-resolution route")
							assert.Equal(t, "seedream-5-pro", response.Data.Models[0].Id)
							assert.Equal(t, []string{"1K", "2K"}, response.Data.Models[0].Capability.Resolutions)
						} else {
							assert.Empty(t, response.Data.Models, "synchronous discovery must continue using the ordinary mapping")
						}
					}
				})

				loaded, err = model.GetChannelById(channel.Id, true)
				require.NoError(t, err)
				assert.Equal(t, ordinaryMapping, loaded.GetModelMapping(), "routing must not persist its effective mapping")
				loaded.Name = "Renamed upstream"
				require.NoError(t, loaded.Update())
				loaded, err = model.GetChannelById(channel.Id, true)
				require.NoError(t, err)
				assert.Equal(t, settings.ImageResolutionModelMapping, loaded.GetSetting().ImageResolutionModelMapping)
				clone := *loaded
				clone.Id, clone.Name = 0, "Copied upstream"
				require.NoError(t, clone.ValidateSettings())
				require.NoError(t, clone.Insert())
				copied, err := model.GetChannelById(clone.Id, true)
				require.NoError(t, err)
				assert.Equal(t, settings.ImageResolutionModelMapping, copied.GetSetting().ImageResolutionModelMapping)
				updated := loaded.GetSetting()
				updated.ImageResolutionModelMapping["seedream-5-pro"]["2K"] = "replacement-image-2K"
				loaded.SetSetting(updated)
				require.NoError(t, loaded.ValidateSettings())
				require.NoError(t, loaded.Update())
				loaded, err = model.GetChannelById(channel.Id, true)
				require.NoError(t, err)
				assert.Equal(t, "replacement-image-2K", loaded.GetSetting().ImageResolutionModelMapping["seedream-5-pro"]["2K"])
				copied, err = model.GetChannelById(clone.Id, true)
				require.NoError(t, err)
				assert.Equal(t, "seedream-5-pro-2K", copied.GetSetting().ImageResolutionModelMapping["seedream-5-pro"]["2K"])
				updated.ImageResolutionModelMapping = nil
				loaded.SetSetting(updated)
				require.NoError(t, loaded.Update())
				loaded, err = model.GetChannelById(channel.Id, true)
				require.NoError(t, err)
				assert.Empty(t, loaded.GetSetting().ImageResolutionModelMapping)
			})

			invalidModelBody, err := common.Marshal(gin.H{
				"group": "default", "platform": "openai", "mode": "model", "model": "manual-model",
				"channels": []gin.H{},
			})
			require.NoError(t, err)
			invalidModelRecorder := httptest.NewRecorder()
			invalidModelContext, _ := gin.CreateTestContext(invalidModelRecorder)
			invalidModelContext.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(invalidModelBody))
			SaveImageChannelPool(invalidModelContext)
			assert.Equal(t, http.StatusBadRequest, invalidModelRecorder.Code)
			assert.Contains(t, invalidModelRecorder.Body.String(), "Pool model is not enabled")

			otherPolicy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash("Default", "openai"), Group: "Default", Platform: "openai", Models: "[]", PoolMode: "model", Version: 1}
			require.NoError(t, db.Create(&otherPolicy).Error)
			require.NoError(t, db.Create(&model.Channel{Id: 14, Type: 1, Name: "OpenAI secondary", Key: "secondary-secret", Status: common.ChannelStatusEnabled, Models: "image-alpha", Group: "default"}).Error)
			require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "image-alpha", ChannelId: 14, Enabled: true}).Error)
			closedKey := service.ImagePoolBindingKey(model.ImageGroupPolicy{Group: "default", Platform: "openai", PoolMode: "model"}, "hidden-model", "")
			otherKey := service.ImagePoolBindingKey(otherPolicy, "image-alpha", "")
			require.NoError(t, db.Create(&[]model.ImageChannelPool{
				{BindingKey: saved.BindingKey, Group: "default", Platform: "openai", Mode: "model", Model: "image-alpha", ChannelId: 14},
				{BindingKey: closedKey, Group: "default", Platform: "openai", Mode: "model", Model: "hidden-model"},
				{BindingKey: otherKey, Group: "Default", Platform: "openai", Mode: "model", Model: "image-alpha", ChannelId: 11},
			}).Error)

			deleteRequest := func(path string, body any, role int) *httptest.ResponseRecorder {
				encoded, encodeErr := common.Marshal(body)
				require.NoError(t, encodeErr)
				engine := gin.New()
				engine.Use(func(c *gin.Context) {
					c.Set("id", 730001)
					c.Set("role", role)
				})
				engine.DELETE("/policy", middleware.RequirePermission(authz.ImageConfigManage), DeleteImagePolicy)
				engine.DELETE("/pool/:binding_key", middleware.RequirePermission(authz.ImageConfigManage), DeleteImageChannelPool)
				recorder := httptest.NewRecorder()
				engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, path, bytes.NewReader(encoded)))
				return recorder
			}
			policyBody := gin.H{"group": "default", "platform": "openai", "version": 1}
			for _, path := range []string{"/policy", "/pool/" + saved.BindingKey} {
				recorder := deleteRequest(path, policyBody, common.RoleCommonUser)
				assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
			}
			for _, body := range []gin.H{
				{"group": "", "platform": "openai", "version": 1},
				{"group": "default", "platform": "openai"},
				{"group": "default", "platform": "openai", "version": -1},
			} {
				assert.Equal(t, http.StatusBadRequest, deleteRequest("/policy", body, common.RoleRootUser).Code)
			}
			assert.Equal(t, http.StatusConflict, deleteRequest("/policy", gin.H{"group": "default", "platform": "openai", "version": 0}, common.RoleRootUser).Code)
			for _, key := range []string{"invalid", strings.Repeat("z", 64)} {
				assert.Equal(t, http.StatusBadRequest, deleteRequest("/pool/"+key, nil, common.RoleRootUser).Code)
			}
			var policies []model.ImageGroupPolicy
			var pools []model.ImageChannelPool
			require.NoError(t, db.Find(&policies).Error)
			require.NoError(t, db.Find(&pools).Error)
			assert.Len(t, policies, 2, "denied, invalid and stale requests retain policies")
			assert.Len(t, pools, 4, "denied and invalid requests retain every pool row")
			var poolIDs []int
			require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("binding_key = ?", saved.BindingKey).Order("id").Pluck("id", &poolIDs).Error)
			poolBody := gin.H{"expected_ids": poolIDs}
			assert.Equal(t, http.StatusPreconditionRequired, deleteRequest("/pool/"+saved.BindingKey, nil, common.RoleRootUser).Code)
			for _, invalidIDs := range [][]int{{}, {-1}, {poolIDs[0], poolIDs[0]}} {
				assert.Equal(t, http.StatusBadRequest, deleteRequest("/pool/"+saved.BindingKey, gin.H{"expected_ids": invalidIDs}, common.RoleRootUser).Code)
			}
			assert.Equal(t, http.StatusConflict, deleteRequest("/pool/"+saved.BindingKey, gin.H{"expected_ids": []int{poolIDs[0]}}, common.RoleRootUser).Code)
			var unchangedIDs []int
			require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("binding_key = ?", saved.BindingKey).Order("id").Pluck("id", &unchangedIDs).Error)
			assert.Equal(t, poolIDs, unchangedIDs)

			recorder := deleteRequest("/policy", policyBody, common.RoleRootUser)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.NoError(t, db.Find(&policies).Error)
			assert.Equal(t, []model.ImageGroupPolicy{otherPolicy}, policies, "case-sensitive sibling policy is retained")
			require.NoError(t, db.Find(&pools).Error)
			assert.Len(t, pools, 4, "deleting a policy does not cascade to channel pools")
			resolved, models, err := service.ResolveImagePolicy(t.Context(), model.Token{Group: "default"}, "openai")
			require.NoError(t, err)
			assert.False(t, resolved.Enabled)
			assert.False(t, resolved.AsyncEnabled)
			assert.Empty(t, models)
			assert.Equal(t, http.StatusNotFound, deleteRequest("/policy", policyBody, common.RoleRootUser).Code)

			recorder = deleteRequest("/pool/"+saved.BindingKey, poolBody, common.RoleRootUser)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.NoError(t, db.Order("id").Find(&pools).Error)
			require.Len(t, pools, 2, "all channel rows of the selected binding are removed")
			assert.Equal(t, closedKey, pools[0].BindingKey)
			assert.Equal(t, otherKey, pools[1].BindingKey)
			candidates, err := service.ImageCandidateChannels(t.Context(), model.ImageGroupPolicy{Group: "default", Platform: "openai", PoolMode: "model"}, "image-alpha", "")
			require.NoError(t, err)
			require.Len(t, candidates, 2, "missing binding restores eligible group channels")
			assert.ElementsMatch(t, []int{11, 14}, []int{candidates[0].Id, candidates[1].Id})
			assert.Equal(t, http.StatusConflict, deleteRequest("/pool/"+saved.BindingKey, poolBody, common.RoleRootUser).Code)

			candidates, err = service.ImageCandidateChannels(t.Context(), model.ImageGroupPolicy{Group: "default", Platform: "openai", PoolMode: "model"}, "hidden-model", "")
			require.NoError(t, err)
			assert.Empty(t, candidates, "an explicit empty binding remains closed until deleted")
			recorder = deleteRequest("/pool/"+closedKey, gin.H{"expected_ids": []int{pools[0].Id}}, common.RoleRootUser)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			candidates, err = service.ImageCandidateChannels(t.Context(), model.ImageGroupPolicy{Group: "default", Platform: "openai", PoolMode: "model"}, "hidden-model", "")
			require.NoError(t, err)
			require.Len(t, candidates, 1)
			assert.Equal(t, 11, candidates[0].Id)
			require.NoError(t, db.Find(&pools).Error)
			require.Len(t, pools, 1)
			assert.Equal(t, otherKey, pools[0].BindingKey)
		})
	}
}

func verifyImagePoolFallbackMigration(t *testing.T, db *gorm.DB) {
	t.Helper()
	// This is the stored pool schema before fallback selection was introduced.
	legacySchema := struct {
		Id         int
		BindingKey string `gorm:"size:64;uniqueIndex:idx_image_pool_channel,priority:1"`
		Group      string `gorm:"size:255"`
		Platform   string `gorm:"size:32"`
		Mode       string `gorm:"size:32"`
		Model      string `gorm:"size:255"`
		Resolution string `gorm:"size:16"`
		ChannelId  int    `gorm:"uniqueIndex:idx_image_pool_channel,priority:2"`
		Priority   int
	}{}
	require.NoError(t, db.Migrator().DropTable(&model.ImageChannelPool{}))
	require.NoError(t, db.Table("image_channel_pools").AutoMigrate(&legacySchema))
	require.False(t, db.Migrator().HasColumn(&model.ImageChannelPool{}, "is_fallback"))
	policy := model.ImageGroupPolicy{Group: "fallback-migration", Platform: "mixed", PoolMode: "model_resolution"}
	imageKey := service.MediaPoolBindingKey(policy, "legacy-model", "1K", "image")
	videoKey := service.MediaPoolBindingKey(policy, "legacy-model", "1K", "video")
	closedKey := service.MediaPoolBindingKey(policy, "legacy-model", "2K", "image")
	want := []model.ImageChannelPool{
		{BindingKey: imageKey, Group: policy.Group, Platform: policy.Platform, Mode: policy.PoolMode, Model: "legacy-model", Resolution: "1K", ChannelId: 11, Priority: 7},
		{BindingKey: imageKey, Group: policy.Group, Platform: policy.Platform, Mode: policy.PoolMode, Model: "legacy-model", Resolution: "1K", ChannelId: 12, Priority: 0},
		{BindingKey: videoKey, Group: policy.Group, Platform: policy.Platform, Mode: policy.PoolMode, Model: "legacy-model", Resolution: "1K", ChannelId: 11, Priority: 9},
		{BindingKey: closedKey, Group: policy.Group, Platform: policy.Platform, Mode: policy.PoolMode, Model: "legacy-model", Resolution: "2K"},
	}
	require.NoError(t, db.Omit("IsFallback").Create(&want).Error)
	t.Cleanup(func() {
		assert.NoError(t, db.Where(map[string]any{"group": policy.Group}).Delete(&model.ImageChannelPool{}).Error)
	})
	duplicate := want[0]
	duplicate.Id = 0
	require.Error(t, db.Omit("IsFallback").Create(&duplicate).Error, "the old schema enforces one membership per binding and channel")
	for range 2 {
		require.NoError(t, db.AutoMigrate(&model.ImageChannelPool{}))
		var after []model.ImageChannelPool
		require.NoError(t, db.Order("id").Find(&after).Error)
		assert.Equal(t, want, after, "migration preserves IDs, bindings, weights and closed pools; old rows have no fallback")
		duplicate = want[0]
		duplicate.Id = 0
		require.Error(t, db.Create(&duplicate).Error, "migration preserves unique pool membership")
	}
	want[0].IsFallback = true
	require.NoError(t, db.Model(&model.ImageChannelPool{}).Where("id = ?", want[0].Id).Update("is_fallback", true).Error)
	for range 2 {
		require.NoError(t, db.AutoMigrate(&model.ImageChannelPool{}))
	}
	var after []model.ImageChannelPool
	require.NoError(t, db.Order("id").Find(&after).Error)
	assert.Equal(t, want, after, "subsequent startup migrations preserve configured fallback selection")
}

func verifyImagePoolFallbackAPI(t *testing.T, db *gorm.DB) {
	t.Helper()
	const group = "pool-fallback-contract"
	require.NoError(t, db.Create(&[]model.Channel{
		{Id: 31, Type: 1, Name: "Fallback primary", Key: "fallback-primary", Status: common.ChannelStatusEnabled, Models: "image-alpha", Group: group},
		{Id: 32, Type: 1, Name: "Fallback secondary", Key: "fallback-secondary", Status: common.ChannelStatusEnabled, Models: "image-alpha", Group: group},
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: group, Model: "image-alpha", ChannelId: 31, Enabled: true},
		{Group: group, Model: "image-alpha", ChannelId: 32, Enabled: true},
	}).Error)
	key := service.ImagePoolBindingKey(model.ImageGroupPolicy{Group: group, Platform: "openai", PoolMode: "resolution"}, "", "2K")
	t.Cleanup(func() {
		assert.NoError(t, db.Where("binding_key = ?", key).Delete(&model.ImageChannelPool{}).Error)
		assert.NoError(t, db.Where(map[string]any{"group": group}).Delete(&model.Ability{}).Error)
		assert.NoError(t, db.Where("id IN ?", []int{31, 32}).Delete(&model.Channel{}).Error)
	})
	for _, tc := range []struct {
		name         string
		create       bool
		channels     []int
		fallback     any
		omitFallback bool
		stale        bool
		wantFallback int
		wantStatus   int
	}{
		{name: "new binding chooses zero weight fallback", create: true, channels: []int{31, 32}, fallback: 32, wantFallback: 32},
		{name: "old client creates without fallback", create: true, channels: []int{31, 32}, omitFallback: true},
		{name: "replace fallback", channels: []int{31, 32}, fallback: 32, wantFallback: 32},
		{name: "explicit zero clears fallback", channels: []int{31, 32}, fallback: 0},
		{name: "omitted field preserves fallback", channels: []int{31, 32}, omitFallback: true, wantFallback: 31},
		{name: "null field preserves fallback", channels: []int{31, 32}, wantFallback: 31},
		{name: "removing fallback member clears selection", channels: []int{32}, omitFallback: true},
		{name: "empty pool clears selection", omitFallback: true},
		{name: "negative fallback is rejected", channels: []int{31, 32}, fallback: -1, wantStatus: http.StatusBadRequest},
		{name: "fallback outside selected members is rejected", channels: []int{31}, fallback: 32, wantStatus: http.StatusBadRequest},
		{name: "empty pool cannot have fallback", fallback: 31, wantStatus: http.StatusBadRequest},
		{name: "stale fallback edit preserves stored revision", channels: []int{31, 32}, fallback: 32, stale: true, wantStatus: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, db.Where("binding_key = ?", key).Delete(&model.ImageChannelPool{}).Error)
			var before []model.ImageChannelPool
			if !tc.create {
				before = []model.ImageChannelPool{
					{BindingKey: key, Group: group, Platform: "openai", Mode: "resolution", Resolution: "2K", ChannelId: 31, Priority: 7, IsFallback: true},
					{BindingKey: key, Group: group, Platform: "openai", Mode: "resolution", Resolution: "2K", ChannelId: 32},
				}
				require.NoError(t, db.Create(&before).Error)
			}
			expectedIDs := make([]int, len(before))
			for i := range before {
				expectedIDs[i] = before[i].Id
			}
			if tc.stale {
				expectedIDs = nil
			}
			channels := make([]gin.H, 0, len(tc.channels))
			for _, id := range tc.channels {
				channels = append(channels, gin.H{"id": id, "weight": 0})
			}
			body := gin.H{"group": group, "platform": "openai", "mode": "resolution", "resolution": "2K", "channels": channels, "expected_ids": expectedIDs}
			if !tc.omitFallback {
				body["fallback_channel_id"] = tc.fallback
			}
			data, err := common.Marshal(body)
			require.NoError(t, err)
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(data))
			SaveImageChannelPool(ctx)
			var after []model.ImageChannelPool
			require.NoError(t, db.Where("binding_key = ?", key).Order("id").Find(&after).Error)
			if tc.wantStatus != 0 {
				assert.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
				assert.Equal(t, before, after, "invalid or stale fallback edits retain the complete binding")
				return
			}
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.Len(t, after, max(1, len(tc.channels)))
			var fallbackIDs []int
			for _, row := range after {
				assert.GreaterOrEqual(t, row.ChannelId, 0, "transaction guards never survive saving")
				if row.IsFallback {
					fallbackIDs = append(fallbackIDs, row.ChannelId)
				}
			}
			if tc.wantFallback == 0 {
				assert.Empty(t, fallbackIDs)
			} else {
				assert.Equal(t, []int{tc.wantFallback}, fallbackIDs)
			}
			var response struct {
				Data []model.ImageChannelPool `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			for i := range after {
				after[i].MediaType = service.PoolMediaType(after[i])
			}
			assert.Equal(t, after, response.Data, "saving returns the persisted fallback flag with each member")
		})
	}
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("readers see atomic fallback replacement rollback=%t", rollback), func(t *testing.T) {
			require.NoError(t, db.Where("binding_key = ?", key).Delete(&model.ImageChannelPool{}).Error)
			before := []model.ImageChannelPool{
				{BindingKey: key, Group: group, Platform: "openai", Mode: "resolution", Resolution: "2K", ChannelId: 31, Priority: 7, IsFallback: true},
				{BindingKey: key, Group: group, Platform: "openai", Mode: "resolution", Resolution: "2K", ChannelId: 32, Priority: 2},
			}
			require.NoError(t, db.Create(&before).Error)
			body, err := common.Marshal(gin.H{
				"group": group, "platform": "openai", "mode": "resolution", "resolution": "2K",
				"expected_ids": []int{before[0].Id, before[1].Id},
				"channels":     []gin.H{{"id": 32, "weight": 2}}, "fallback_channel_id": 32,
			})
			require.NoError(t, err)
			beforeInsert, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			const callback = "test:pool-fallback-atomic-visibility"
			require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
				if rows, ok := tx.Statement.Dest.(*[]model.ImageChannelPool); ok && len(*rows) > 0 && (*rows)[0].BindingKey == key {
					close(beforeInsert)
					<-resume
					if rollback {
						tx.AddError(errors.New("injected fallback replacement failure"))
					}
				}
			}))
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
			go func() {
				defer close(finished)
				SaveImageChannelPool(ctx)
			}()
			defer func() {
				select {
				case <-resume:
				default:
					close(resume)
				}
				<-finished
				assert.NoError(t, db.Callback().Create().Remove(callback))
			}()
			select {
			case <-beforeInsert:
			case <-finished:
				require.FailNow(t, "save did not reach pool replacement", recorder.Body.String())
			}
			fallbackID, err := service.GetMediaPoolFallbackChannelID(t.Context(), key)
			require.NoError(t, err)
			assert.Equal(t, 31, fallbackID, "uncommitted replacement cannot clear or switch the visible fallback")
			policy := model.ImageGroupPolicy{Group: group, Platform: "openai", PoolMode: "resolution"}
			candidates, err := service.ImageCandidateChannels(t.Context(), policy, "image-alpha", "2K")
			require.NoError(t, err)
			require.Len(t, candidates, 2, "readers retain the complete old pool during replacement")
			assert.ElementsMatch(t, []int{31, 32}, []int{candidates[0].Id, candidates[1].Id})
			close(resume)
			<-finished
			fallbackID, err = service.GetMediaPoolFallbackChannelID(t.Context(), key)
			require.NoError(t, err)
			var after []model.ImageChannelPool
			require.NoError(t, db.Where("binding_key = ?", key).Order("id").Find(&after).Error)
			if rollback {
				assert.Equal(t, http.StatusBadRequest, recorder.Code)
				assert.Equal(t, 31, fallbackID)
				assert.Equal(t, before, after)
			} else {
				assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				assert.Equal(t, 32, fallbackID)
				require.Len(t, after, 1)
				assert.Equal(t, 32, after[0].ChannelId)
				assert.True(t, after[0].IsFallback)
			}
		})
	}
}

func verifyMediaConfigurationRevisions(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, kind := range []string{"image", "video"} {
		t.Run(kind, func(t *testing.T) {
			key := "image_runtime_config"
			var defaults any = service.DefaultImageRuntimeConfig()
			wantPollInterval := 10
			update, get := UpdateImageRuntime, GetImageConfiguration
			if kind == "video" {
				key, defaults, update, get = "media_runtime_config", service.DefaultMediaRuntimeConfig(), UpdateMediaConfiguration, GetMediaConfiguration
				wantPollInterval = 30
			}
			t.Cleanup(func() { assert.NoError(t, db.Where(map[string]any{"key": key}).Delete(&model.Option{}).Error) })
			encoded, err := common.Marshal(defaults)
			require.NoError(t, err)
			var body map[string]any
			require.NoError(t, common.Unmarshal(encoded, &body))
			delete(body, "revision")
			delete(body, "poll_interval_seconds")
			if kind == "video" {
				delete(body, "reconciliation_timeout_minutes")
				delete(body, "reconciliation_poll_interval_seconds")
			}
			request := func(handler gin.HandlerFunc, method string, value any) *httptest.ResponseRecorder {
				data, err := common.Marshal(value)
				require.NoError(t, err)
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(method, "/", bytes.NewReader(data))
				handler(ctx)
				return recorder
			}
			readRevision := func() int64 {
				recorder := request(get, http.MethodGet, nil)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				var response struct {
					Data struct {
						Revision                   *int64 `json:"revision"`
						PollInterval               int    `json:"poll_interval_seconds"`
						ReconciliationTimeout      int    `json:"reconciliation_timeout_minutes"`
						ReconciliationPollInterval int    `json:"reconciliation_poll_interval_seconds"`
						Runtime                    struct {
							Revision     *int64 `json:"revision"`
							PollInterval int    `json:"poll_interval_seconds"`
						} `json:"runtime"`
					} `json:"data"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				revision := response.Data.Revision
				if kind == "image" {
					revision = response.Data.Runtime.Revision
					assert.Equal(t, wantPollInterval, response.Data.Runtime.PollInterval)
				} else {
					assert.Equal(t, wantPollInterval, response.Data.PollInterval)
					assert.Equal(t, 1440, response.Data.ReconciliationTimeout)
					assert.Equal(t, 60, response.Data.ReconciliationPollInterval)
				}
				require.NotNil(t, revision)
				return *revision
			}
			for _, legacy := range []bool{false, true} {
				t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
					require.NoError(t, db.Where(map[string]any{"key": key}).Delete(&model.Option{}).Error)
					delete(body, "revision")
					if legacy {
						data, err := common.Marshal(body)
						require.NoError(t, err)
						require.NoError(t, db.Create(&model.Option{Key: key, Value: string(data)}).Error)
					}
					if db.Dialector.Name() == "mysql" {
						accented := strings.Replace(key, "i", "í", 1)
						recorder := request(UpdateOption, http.MethodPut, gin.H{"key": accented, "value": "{}"})
						assert.Contains(t, recorder.Body.String(), `"success":false`, "collation-equivalent keys cannot bypass versioned settings")
						var count int64
						require.NoError(t, db.Model(&model.Option{}).Where(map[string]any{"key": key}).Count(&count).Error)
						if legacy {
							assert.EqualValues(t, 1, count)
						} else {
							assert.Zero(t, count, "rejected first creation must roll back its alias row")
						}
					}
					assert.Zero(t, readRevision())
					assert.Equal(t, http.StatusPreconditionRequired, request(update, http.MethodPut, body).Code)
					body["revision"] = nil
					assert.Equal(t, http.StatusPreconditionRequired, request(update, http.MethodPut, body).Code)
					for _, invalid := range []any{-1, 0.5, 9007199254740992} {
						body["revision"] = invalid
						assert.Equal(t, http.StatusBadRequest, request(update, http.MethodPut, body).Code)
					}
					body["revision"] = 0
					payload, err := common.Marshal(body)
					require.NoError(t, err)
					// Both transactions must own a connection before their first write.
					// In particular, SQLite must not pass by using a single connection.
					arrived := make(chan struct{}, 2)
					release := make(chan struct{})
					const callback = "test:concurrent-runtime-config-writers"
					require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
						if option, ok := tx.Statement.Dest.(*model.Option); ok && option.Key == key {
							arrived <- struct{}{}
							<-release
						}
					}))
					statuses := make(chan int, 2)
					var writers sync.WaitGroup
					for range 2 {
						writers.Go(func() {
							recorder := httptest.NewRecorder()
							ctx, _ := gin.CreateTestContext(recorder)
							ctx.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(payload))
							update(ctx)
							statuses <- recorder.Code
						})
					}
					<-arrived
					<-arrived
					close(release)
					writers.Wait()
					require.NoError(t, db.Callback().Create().Remove(callback))
					assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{<-statuses, <-statuses})
					assert.EqualValues(t, 1, readRevision())
					assert.Equal(t, http.StatusConflict, request(update, http.MethodPut, body).Code)
					body["revision"] = 1
					recorder := request(update, http.MethodPut, body)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					var response struct {
						Data struct {
							Revision int64 `json:"revision"`
						} `json:"data"`
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					assert.EqualValues(t, 2, response.Data.Revision, "identical content still advances its revision")
					assert.EqualValues(t, 2, readRevision())
					if kind == "image" {
						require.NoError(t, service.SaveImageRuntimeConfig(t.Context(), service.DefaultImageRuntimeConfig()))
					} else {
						require.NoError(t, service.SaveMediaRuntimeConfig(t.Context(), service.DefaultMediaRuntimeConfig()))
					}
					assert.EqualValues(t, 3, readRevision(), "trusted internal writers advance the stored version")
					if kind == "video" {
						body["revision"] = 3
						for _, field := range []string{"reconciliation_timeout_minutes", "reconciliation_poll_interval_seconds"} {
							body[field] = 0
							assert.Equal(t, http.StatusBadRequest, request(update, http.MethodPut, body).Code, "explicit zero must not be replaced by the legacy default")
							delete(body, field)
						}
						assert.EqualValues(t, 3, readRevision())
					}
					var before model.Option
					require.NoError(t, db.Where(map[string]any{"key": key}).Take(&before).Error)
					for _, genericKey := range []string{key, strings.ToUpper(key), key + " "} {
						recorder = request(UpdateOption, http.MethodPut, gin.H{"key": genericKey, "value": "{}"})
						assert.Contains(t, recorder.Body.String(), `"success":false`)
						var after model.Option
						require.NoError(t, db.Where(map[string]any{"key": key}).Take(&after).Error)
						assert.Equal(t, before, after, "generic options cannot bypass revision checks")
					}
					body["revision"] = int64(9007199254740990)
					payload, err = common.Marshal(body)
					require.NoError(t, err)
					require.NoError(t, db.Model(&model.Option{}).Where(map[string]any{"key": key}).Update("value", string(payload)).Error)
					require.Equal(t, http.StatusOK, request(update, http.MethodPut, body).Code)
					assert.EqualValues(t, 9007199254740991, readRevision())
					body["revision"] = int64(9007199254740991)
					assert.Equal(t, http.StatusBadRequest, request(update, http.MethodPut, body).Code)
					body["revision"] = 0
					assert.Equal(t, http.StatusConflict, request(update, http.MethodPut, body).Code, "stale versions still conflict at the revision ceiling")
					assert.EqualValues(t, 9007199254740991, readRevision(), "revision must never overflow the JavaScript-safe boundary")
				})
			}
			t.Run("polling interval", func(t *testing.T) {
				require.NoError(t, db.Where(map[string]any{"key": key}).Delete(&model.Option{}).Error)
				body["revision"] = 0
				for _, invalid := range []any{-1, 0, 0.5, 3601} {
					body["poll_interval_seconds"] = invalid
					assert.Equal(t, http.StatusBadRequest, request(update, http.MethodPut, body).Code)
				}
				body["poll_interval_seconds"] = 23
				recorder := request(update, http.MethodPut, body)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				wantPollInterval = 23
				assert.EqualValues(t, 1, readRevision())
				delete(body, "poll_interval_seconds")
				body["revision"] = 1
				recorder = request(update, http.MethodPut, body)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				assert.EqualValues(t, 2, readRevision(), "an older client does not reset the saved interval")
			})
		})
	}
}

func verifyMediaRoutingPreview(t *testing.T, db *gorm.DB, redisServer *miniredis.Miniredis) {
	previousAuto := setting.AutoGroups2JsonString()
	previousUsable := setting.UserUsableGroups2JSONString()
	previousRatios := ratio_setting.GroupRatio2JSONString()
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","preview-image-family":"Image","preview-video-group":"Video","preview-video-secondary":"Video secondary"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"preview-image-family":1,"preview-video-group":1,"preview-video-secondary":1,"preview-video-denied":1}`))
	t.Cleanup(func() {
		assert.NoError(t, setting.UpdateAutoGroupsByJsonString(previousAuto))
		assert.NoError(t, setting.UpdateUserUsableGroupsByJSONString(previousUsable))
		assert.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousRatios))
	})
	previousCapability := service.ImageChannelCapabilityFunc
	service.ImageChannelCapabilityFunc = func(channel model.Channel, name string) dto.ImageCapability {
		if channel.Type == 3 {
			return dto.ImageCapability{Provider: "newapi", Protocol: "openai_images", Generate: true}
		}
		if channel.Type == 4 {
			return dto.ImageCapability{Provider: "newapi", Protocol: "gemini_native", Generate: true}
		}
		if channel.Type == constant.ChannelTypeVolcEngine {
			return (&volcengine.Adaptor{}).ImageCapability(name)
		}
		return previousCapability(channel, name)
	}
	t.Cleanup(func() { service.ImageChannelCapabilityFunc = previousCapability })
	inheritedChannel := model.Channel{Type: 3, Name: "Inherited image channel", Key: "private-inherited-credential", Status: common.ChannelStatusEnabled, Models: "inherited-image", Group: "preview-image-family"}
	require.NoError(t, db.Create(&inheritedChannel).Error)
	require.NoError(t, db.Create(&model.Ability{Group: inheritedChannel.Group, Model: "inherited-image", ChannelId: inheritedChannel.Id, Enabled: true}).Error)
	otherFamilyChannels := []model.Channel{
		{Type: 1, Name: "Other provider in family", Key: "private-other-provider", Status: common.ChannelStatusEnabled, Models: "inherited-image", Group: inheritedChannel.Group},
		{Type: 4, Name: "Provider in unconfigured family", Key: "private-other-family", Status: common.ChannelStatusEnabled, Models: "inherited-image", Group: inheritedChannel.Group},
		{Type: constant.ChannelTypeVolcEngine, Name: "Seedream reference channel", Key: "private-reference-provider", Status: common.ChannelStatusEnabled, Models: "doubao-seedream-4-5-251128", Group: inheritedChannel.Group},
	}
	require.NoError(t, db.Create(&otherFamilyChannels).Error)
	for _, channel := range otherFamilyChannels {
		require.NoError(t, db.Create(&model.Ability{Group: channel.Group, Model: channel.Models, ChannelId: channel.Id, Enabled: true}).Error)
	}
	inheritedPolicy := model.ImageGroupPolicy{PolicyKey: service.ImageIdentityHash(inheritedChannel.Group, "openai"), Group: inheritedChannel.Group, Platform: "openai", PoolMode: "model", Models: `[{"id":"inherited-image","media_type":"image"},{"id":"doubao-seedream-4-5-251128","media_type":"image","max_reference_images":2}]`, Enabled: true, AsyncEnabled: true}
	require.NoError(t, db.Create(&inheritedPolicy).Error)
	t.Cleanup(func() {
		assert.NoError(t, db.Where("channel_id = ?", inheritedChannel.Id).Delete(&model.Ability{}).Error)
		assert.NoError(t, db.Delete(&inheritedChannel).Error)
		assert.NoError(t, db.Delete(&inheritedPolicy).Error)
		for _, channel := range otherFamilyChannels {
			assert.NoError(t, db.Where("channel_id = ?", channel.Id).Delete(&model.Ability{}).Error)
			assert.NoError(t, db.Delete(&channel).Error)
		}
	})
	t.Helper()
	settings := dto.ChannelSettings{ImageResolutionModelMapping: dto.ImageResolutionModelMapping{"image-alpha": {"2K": "upstream-image-2K"}}}
	settingJSON, err := common.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 11).Update("setting", string(settingJSON)).Error)
	t.Cleanup(func() { assert.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 11).Update("setting", "").Error) })
	const pluginKey = "routing-preview-video"
	_, err = jsplugin.DefaultRegistry.Register(`
export const meta = {apiVersion: 1, key: "routing-preview-video", name: "Routing preview", version: "1.0.0", author: {name: "Test"}, models: ["preview-video"], fetchMode: "per_task", protocols: ["openai_video"], videoProfiles: [{models: ["preview-video"], modes: [{name: "text_to_video", duration: {min: 1, max: 10, step: 1, default: 5}, resolutions: ["720p"], defaultResolution: "720p"}]}]};
export function buildSubmitRequest() { return {}; }
export function parseSubmitResponse() { return {}; }
export function buildQueryRequest() { return {}; }
export function parseTaskResult() { return {}; }
export const protocols = {openai_video: {decodeRequest() { return {}; }, render() { return {}; }}};
export function listArtifacts() { return []; }
export function buildContentRequest() { return {}; }
`, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { jsplugin.DefaultRegistry.Unregister(pluginKey) })
	video := model.Channel{Type: 61, Name: "Preview video channel", Key: "private-video-credential", Status: common.ChannelStatusEnabled, Models: "preview-video", Group: "preview-video-group"}
	video.SetSetting(dto.ChannelSettings{TaskPluginKey: pluginKey})
	require.NoError(t, db.Create(&video).Error)
	for _, group := range []string{video.Group, "preview-video-secondary", "preview-video-denied"} {
		require.NoError(t, db.Create(&model.Ability{Group: group, Model: "preview-video", ChannelId: video.Id, Enabled: true}).Error)
	}
	t.Cleanup(func() {
		assert.NoError(t, db.Where("channel_id = ?", video.Id).Delete(&model.Ability{}).Error)
		assert.NoError(t, db.Delete(&video).Error)
	})
	owner := model.User{Username: "routing-preview-owner", Group: "default", Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(&owner).Error)
	tokens := []model.Token{
		{UserId: owner.Id, Key: "preview-token-credential", Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100},
		{UserId: owner.Id, Key: "preview-disabled-credential", Group: "default", Status: common.TokenStatusDisabled, ExpiredTime: -1, RemainQuota: 100},
		{UserId: owner.Id, Key: "preview-limited-credential", Group: "default", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100, ModelLimitsEnabled: true, ModelLimits: "other-image"},
		{UserId: owner.Id, Key: "preview-inherited-credential", Group: inheritedChannel.Group, Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100},
		{UserId: owner.Id, Key: "preview-auto-credential", Group: "auto", AutoGroups: `["preview-video-denied","preview-video-secondary","preview-video-group"]`, Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100},
		{UserId: owner.Id, Key: "preview-revoked-credential", Group: "auto", AutoGroups: `["preview-video-denied"]`, Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100},
	}
	require.NoError(t, db.Create(&tokens).Error)
	t.Cleanup(func() {
		assert.NoError(t, db.Unscoped().Where("user_id = ?", owner.Id).Delete(&model.Token{}).Error)
		assert.NoError(t, db.Unscoped().Delete(&owner).Error)
	})
	for _, body := range []string{
		`{"provider":"newapi","model":"inherited-image","prompt":"routing preview","resolution":"auto"}`,
		`{"provider":"volcengine","model":"doubao-seedream-4-5-251128","prompt":"routing preview","resolution":"1K","image":"https://example.com/reference.png"}`,
	} {
		request, err := service.ParseAsyncImageRequest([]byte(body), "application/json", "/v1/images/generations_async", service.DefaultImageRuntimeConfig())
		require.NoError(t, err)
		policy, _, err := service.ResolveAsyncImagePolicy(t.Context(), tokens[3], request)
		require.NoError(t, err)
		channels, err := service.ImageCandidateChannels(t.Context(), policy, request.Model, service.AsyncImageRoutingResolution(request))
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(channels, func(channel model.Channel) bool {
			capability := service.ImageChannelCapability(channel, request.Model)
			return capability.Provider == request.Provider && service.ImageCapabilitySupportsRequest(capability, request)
		}), "the actual async generation path must support this preview fixture")
	}
	const callback = "test:routing-preview-must-not-write"
	failWrite := func(tx *gorm.DB) { tx.AddError(errors.New("routing preview must be read only")) }
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, failWrite))
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, failWrite))
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register(callback, failWrite))
	t.Cleanup(func() {
		assert.NoError(t, db.Callback().Create().Remove(callback))
		assert.NoError(t, db.Callback().Update().Remove(callback))
		assert.NoError(t, db.Callback().Delete().Remove(callback))
	})
	redisKeys := redisServer.Keys()
	for _, test := range []struct {
		name       string
		request    service.MediaRoutingPreviewRequest
		wantID     int
		wantModel  string
		wantReason string
		wantGroups []string
	}{
		{"image mapping", service.MediaRoutingPreviewRequest{Group: "default", Platform: "openai", MediaType: "image", Model: "image-alpha", Resolution: "2K"}, 11, "upstream-image-2K", "", []string{"default"}},
		{"missing tier", service.MediaRoutingPreviewRequest{Group: "default", Platform: "openai", MediaType: "image", Model: "image-alpha", Resolution: "4K"}, 0, "", "resolution_mapping_missing", []string{"default"}},
		{"auto still requires configured channel mapping", service.MediaRoutingPreviewRequest{Group: "default", Platform: "openai", MediaType: "image", Model: "image-alpha", Resolution: "AUTO"}, 0, "", "resolution_mapping_missing", []string{"default"}},
		{"token resolves effective group", service.MediaRoutingPreviewRequest{TokenID: tokens[0].Id, Group: "untrusted", Platform: "openai", MediaType: "image", Model: "image-alpha", Resolution: "2K"}, 11, "upstream-image-2K", "", []string{"default"}},
		{"disabled token", service.MediaRoutingPreviewRequest{TokenID: tokens[1].Id, Platform: "openai", MediaType: "image", Model: "image-alpha", Resolution: "2K"}, 0, "", "token_disabled", []string{"default"}},
		{"token model restriction", service.MediaRoutingPreviewRequest{TokenID: tokens[2].Id, Platform: "openai", MediaType: "image", Model: "image-alpha", Resolution: "2K"}, 0, "", "token_model_not_allowed", []string{"default"}},
		{"token inherits protocol family policy", service.MediaRoutingPreviewRequest{TokenID: tokens[3].Id, Platform: "newapi", MediaType: "image", Model: "inherited-image", Resolution: "1K"}, inheritedChannel.Id, "inherited-image", "", []string{inheritedChannel.Group}},
		{"explicit group inherits protocol family policy", service.MediaRoutingPreviewRequest{Group: inheritedChannel.Group, Platform: "newapi", MediaType: "image", Model: "inherited-image", Resolution: "1K"}, inheritedChannel.Id, "inherited-image", "", []string{inheritedChannel.Group}},
		{"auto inherits protocol family policy", service.MediaRoutingPreviewRequest{TokenID: tokens[3].Id, Platform: "newapi", MediaType: "image", Model: "inherited-image", Resolution: "AUTO"}, inheritedChannel.Id, "inherited-image", "", []string{inheritedChannel.Group}},
		{"generation reference input", service.MediaRoutingPreviewRequest{TokenID: tokens[3].Id, Platform: "volcengine", MediaType: "image", Model: "doubao-seedream-4-5-251128", Resolution: "1K", Operation: "image_to_image"}, otherFamilyChannels[2].Id, "doubao-seedream-4-5-251128", "", []string{inheritedChannel.Group}},
		{"explicit group respects provider within family", service.MediaRoutingPreviewRequest{Group: inheritedChannel.Group, Platform: "openai", MediaType: "image", Model: "inherited-image", Resolution: "1K"}, otherFamilyChannels[0].Id, "inherited-image", "", []string{inheritedChannel.Group}},
		{"video default routing", service.MediaRoutingPreviewRequest{Group: video.Group, Platform: pluginKey, MediaType: "video", Model: "preview-video", Resolution: "720p"}, video.Id, "preview-video", "", []string{video.Group}},
		{"video unsupported duration", service.MediaRoutingPreviewRequest{Group: video.Group, Platform: pluginKey, MediaType: "video", Model: "preview-video", Resolution: "720p", Seconds: common.GetPointer(11)}, 0, "", "video_parameters_not_supported", []string{video.Group}},
		{"video unsupported operation", service.MediaRoutingPreviewRequest{Group: video.Group, Platform: pluginKey, MediaType: "video", Model: "preview-video", Resolution: "720p", Operation: "edit_video"}, 0, "", "operation_not_supported", []string{video.Group}},
		{"video auto custom groups", service.MediaRoutingPreviewRequest{TokenID: tokens[4].Id, Platform: pluginKey, MediaType: "video", Model: "preview-video", Resolution: "720p"}, video.Id, "preview-video", "", []string{"preview-video-secondary", video.Group}},
		{"video auto revoked groups", service.MediaRoutingPreviewRequest{TokenID: tokens[5].Id, Platform: pluginKey, MediaType: "video", Model: "preview-video", Resolution: "720p"}, 0, "", "token_group_not_allowed", []string{}},
		{"auto group requires token context", service.MediaRoutingPreviewRequest{Group: "auto", Platform: pluginKey, MediaType: "video", Model: "preview-video", Resolution: "720p"}, 0, "", "token_required_for_auto_group", []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := common.Marshal(test.request)
			require.NoError(t, err)
			router := gin.New()
			router.Use(func(c *gin.Context) { c.Set("id", 730001); c.Set("role", common.RoleRootUser) })
			router.POST("/preview", middleware.RequirePermission(authz.ImageConfigRead), PreviewMediaRouting)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/preview", bytes.NewReader(encoded)))
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var response struct {
				Data service.MediaRoutingPreview `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, []string{"configuration_preview_only"}, response.Data.Warnings)
			assert.Equal(t, test.wantGroups, response.Data.RoutingGroups)
			if test.wantID > 0 {
				require.Len(t, response.Data.Eligible, len(test.wantGroups))
				for index, candidate := range response.Data.Eligible {
					assert.Equal(t, test.wantID, candidate.ChannelID)
					assert.Equal(t, test.wantModel, candidate.UpstreamModel)
					assert.Equal(t, test.wantGroups[index], candidate.Group)
				}
			} else {
				assert.Empty(t, response.Data.Eligible)
				assert.True(t, slices.Contains(response.Data.Reasons, test.wantReason) || slices.ContainsFunc(response.Data.Excluded, func(channel service.MediaRoutingPreviewChannel) bool {
					return slices.Contains(channel.Reasons, test.wantReason)
				}))
			}
			for _, secret := range []string{"openai-secret", "gemini-secret", "disabled-secret", "private-video-credential", "preview-token-credential", "preview-disabled-credential", "preview-limited-credential"} {
				assert.NotContains(t, recorder.Body.String(), secret)
			}
		})
	}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("id", 730002); c.Set("role", common.RoleCommonUser) })
	router.POST("/preview", middleware.RequirePermission(authz.ImageConfigRead), PreviewMediaRouting)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/preview", strings.NewReader(`{}`)))
	assert.Equal(t, http.StatusForbidden, recorder.Code, "ordinary users cannot inspect administrator routing")
	for _, body := range []string{
		`{"group":"default","platform":"openai","media_type":"image","model":"image-alpha","token_id":-1}`,
		`{"platform":"openai","media_type":"image","model":"image-alpha"}`,
		`{"group":"default","platform":"openai","media_type":"image","model":"image-alpha","resolution":"33K"}`,
		`{"group":"default","platform":"openai","media_type":"image","model":"image-alpha","seconds":0}`,
		`{"group":"default","platform":"openai","media_type":"image","model":"image-alpha","operation":"edit_video"}`,
	} {
		router := gin.New()
		router.Use(func(c *gin.Context) { c.Set("id", 730001); c.Set("role", common.RoleRootUser) })
		router.POST("/preview", middleware.RequirePermission(authz.ImageConfigRead), PreviewMediaRouting)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/preview", strings.NewReader(body)))
		assert.Equal(t, http.StatusBadRequest, recorder.Code, body)
	}
	assert.Equal(t, redisKeys, redisServer.Keys(), "preview must not reserve concurrency slots or mutate health state")
}

func TestSaveMediaPolicyAcceptsImageVideoCatalogAndRejectsCapabilityExpansion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "media-policy.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	previousDB := model.DB
	model.DB = db
	t.Cleanup(func() {
		model.DB = previousDB
		connection, closeErr := db.DB()
		if assert.NoError(t, closeErr) {
			assert.NoError(t, connection.Close())
		}
	})
	require.NoError(t, db.AutoMigrate(&model.ImageGroupPolicy{}))

	save := func(models any) *httptest.ResponseRecorder {
		catalogJSON, catalogErr := common.Marshal(models)
		require.NoError(t, catalogErr)
		body, marshalErr := common.Marshal(gin.H{
			"group": "default", "platform": "xai", "pool_mode": "model_resolution", "enabled": true, "async_enabled": true, "models": string(catalogJSON),
		})
		require.NoError(t, marshalErr)
		recorder := httptest.NewRecorder()
		context, _ := gin.CreateTestContext(recorder)
		context.Request = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
		SaveImagePolicy(context)
		return recorder
	}

	models := []service.ImageModelCapability{
		{Id: "grok-imagine-video-1.5", Label: "Grok image-compatible entry", MediaType: "image", MaxOutputImages: 1},
		{Id: "grok-imagine-video-1.5", Label: "Grok Imagine Video 1.5", MediaType: "video", VideoOverrides: service.VideoModelOverrides{Modes: []string{"text_to_video", "image_to_video"}, Resolutions: []string{"720p"}, DefaultResolution: "720p"}},
	}
	recorder := save(models)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var saved model.ImageGroupPolicy
	require.NoError(t, db.Where("platform = ?", "xai").Take(&saved).Error)
	var catalog []service.ImageModelCapability
	require.NoError(t, common.UnmarshalJsonStr(saved.Models, &catalog))
	require.Len(t, catalog, 2)
	assert.Equal(t, "image", catalog[0].MediaType)
	assert.Equal(t, "video", catalog[1].MediaType)

	models[1].VideoOverrides.Resolutions = []string{"4k"}
	recorder = save(models)
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "expands")

	require.NoError(t, db.Where("platform = ?", "xai").Delete(&model.ImageGroupPolicy{}).Error)
	recorder = save([]service.ImageModelCapability{{Id: "grok-imagine-video-1.5", Label: "Legacy hand-authored video"}})
	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func TestImageHostingConfigurationRejectsGenericSecretAccessAndCrossSiteWrites(t *testing.T) {
	common.OptionMapRWMutex.Lock()
	previousMap := common.OptionMap
	previous, existed := common.OptionMap["image_hosting_config"]
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	common.OptionMap["image_hosting_config"] = `{"token_cipher":"encrypted-private-value"}`
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if previousMap == nil {
			common.OptionMap = nil
			return
		}
		if existed {
			common.OptionMap["image_hosting_config"] = previous
		} else {
			delete(common.OptionMap, "image_hosting_config")
		}
	})
	recorder := httptest.NewRecorder()
	requestContext, _ := gin.CreateTestContext(recorder)
	requestContext.Request = httptest.NewRequest(http.MethodGet, "/api/option/", nil)
	GetOptions(requestContext)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), "image_hosting_config")
	assert.NotContains(t, recorder.Body.String(), "encrypted-private-value")

	recorder = httptest.NewRecorder()
	requestContext, _ = gin.CreateTestContext(recorder)
	requestContext.Request = httptest.NewRequest(http.MethodPut, "/api/option/", strings.NewReader(`{"key":"image_hosting_config","value":"{}"}`))
	UpdateOption(requestContext)
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "configuration endpoint")

	for _, tc := range []struct {
		name        string
		contentType string
		origin      string
		fetchSite   string
		body        string
		status      int
	}{
		{"form cannot change upload credentials", "application/x-www-form-urlencoded", "", "", `token=secret`, http.StatusUnsupportedMediaType},
		{"foreign origin rejected", "application/json", "https://evil.example.com", "", `{}`, http.StatusForbidden},
		{"downgraded origin rejected", "application/json", "http://console.example.com", "", `{}`, http.StatusForbidden},
		{"cross-site browser rejected", "application/json", "", "cross-site", `{}`, http.StatusForbidden},
		{"same origin still requires revision", "application/json", "https://console.example.com", "same-origin", `{}`, http.StatusPreconditionRequired},
		{"API caller still requires revision", "application/json", "", "", `{}`, http.StatusPreconditionRequired},
		{"video hosting is not silently enabled", "application/json", "", "", `{"revision":0,"video_enabled":true}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			requestContext, _ := gin.CreateTestContext(recorder)
			requestContext.Request = httptest.NewRequest(http.MethodPut, "https://console.example.com/api/option/images/hosting", strings.NewReader(tc.body))
			requestContext.Request.Header.Set("Content-Type", tc.contentType)
			requestContext.Request.Header.Set("Origin", tc.origin)
			requestContext.Request.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			UpdateImageHostingConfiguration(requestContext)
			assert.Equal(t, tc.status, recorder.Code)
		})
	}
}
