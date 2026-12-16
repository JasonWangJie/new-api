package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func AsyncImagePublicError(c *gin.Context, status int, code, message string) {
	c.Header("Cache-Control", "no-store")
	c.JSON(status, gin.H{"error": gin.H{"type": "invalid_request_error", "code": code, "message": message}})
}

func AsyncImageGatewayBase() string {
	base := strings.TrimRight(system_setting.ServerAddress, "/")
	if strings.HasSuffix(base, "/v1") {
		base = strings.TrimSuffix(base, "/v1")
	}
	return base
}

func AsyncImageIdempotencyKey(c *gin.Context) (string, error) {
	key := c.GetHeader("Idempotency-Key")
	if len(key) > 255 || !utf8.ValidString(key) {
		return "", errors.New("Idempotency-Key must not exceed 255 UTF-8 bytes")
	}
	if key == "" {
		return "", nil
	}
	return service.ImageIdentityHash(key), nil
}

func SubmitAsyncImage(c *gin.Context) {
	ctx := c.Request.Context()
	routing, retest := ctx.Value(mediaRetestRoutingContext{}).(mediaRetestRouting)
	cfg, err := service.GetImageRuntimeConfig(ctx)
	if err != nil {
		AsyncImagePublicError(c, 503, "async_image_unavailable", "Async image configuration is unavailable")
		return
	}
	key, err := AsyncImageIdempotencyKey(c)
	if err != nil {
		AsyncImagePublicError(c, 400, "invalid_idempotency_key", err.Error())
		return
	}
	// The body ceiling is derived from the independently bounded image count and
	// per-image byte limit; there is no separate combined reference-image quota.
	maxBody := int64(cfg.MaxReferences+1)*cfg.DownloadMaxBytes/3*4 + 1<<20
	if c.Request.URL.Path == service.AsyncImageUpscalePath {
		maxBody = int64(16 << 10)
		if mediaType, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type")); mediaType == "multipart/form-data" {
			maxBody = min(cfg.DownloadMaxBytes, cfg.SingleUploadBytes, 64<<20) + 64<<10
		}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxBody))
	if err != nil {
		AsyncImagePublicError(c, 413, "request_too_large", "Image request exceeds the byte limit")
		return
	}
	request, err := service.ParseAsyncImageRequest(raw, c.GetHeader("Content-Type"), c.Request.URL.Path, cfg)
	if err != nil {
		AsyncImagePublicError(c, 400, "invalid_request", err.Error())
		return
	}
	if retest {
		request.Provider = ""
		request.RetestChannelID = routing.channelID
	}
	replayImageDetails := imageRetainedDetails(request)
	var token model.Token
	if err := model.DB.WithContext(ctx).Where("id = ? AND user_id = ?", c.GetInt("token_id"), c.GetInt("id")).Take(&token).Error; err != nil {
		AsyncImagePublicError(c, 503, "database_unavailable", "Token lookup is unavailable")
		return
	}
	fingerprint := service.AsyncImageRequestHash(request.Platform, request.Dialect, request.SourcePath, raw)
	if request.Kind == service.AsyncImageKindUpscale {
		fingerprint = service.AsyncImageUpscaleRequestHash(request)
	}
	fingerprint = mediaRetestRequestHash(c, fingerprint)
	if key != "" {
		var binding model.AsyncImageIdempotency
		err := model.DB.WithContext(ctx).Where("token_id = ? AND key_hash = ?", token.Id, key).Take(&binding).Error
		if err == nil {
			if binding.RequestHash != fingerprint {
				AsyncImagePublicError(c, 409, "async_image_idempotency_conflict", "Idempotency-Key was used for a different request")
				return
			}
			var task model.AsyncImageTask
			if err := model.DB.WithContext(ctx).Where("task_id = ? AND token_id = ?", binding.TaskId, token.Id).Take(&task).Error; err != nil {
				AsyncImagePublicError(c, 409, "async_image_result_unavailable", "Idempotent task is unavailable")
				return
			}
			respondAsyncImageAccepted(c, task, true)
			return
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			AsyncImagePublicError(c, 503, "database_unavailable", "Idempotency lookup is unavailable")
			return
		}
	}
	if err := service.PrepareMixedImageAdmission(ctx, token, &request); err != nil {
		AsyncImagePublicError(c, 403, "async_image_unavailable", err.Error())
		return
	}
	policy, _, err := service.ValidateAsyncImageEligibility(ctx, token, request, cfg)
	if err != nil {
		var invalid *service.AsyncImageFailure
		if errors.As(err, &invalid) && invalid.HTTPStatus == 400 {
			AsyncImagePublicError(c, 400, "invalid_request", invalid.Message)
			return
		}
		AsyncImagePublicError(c, 403, "async_image_unavailable", err.Error())
		return
	}
	if err := common.RDB.Ping(ctx).Err(); err != nil {
		AsyncImagePublicError(c, 503, "async_image_queue_unavailable", "Redis scheduling is unavailable")
		return
	}
	var inputIds []string
	if !routing.dryRun {
		inputIds, err = service.AsyncImageInputReferences(ctx, token.Id, request)
		if err != nil {
			AsyncImagePublicError(c, 400, "invalid_reference_image", err.Error())
			return
		}
	}
	if request.Kind == service.AsyncImageKindUpscale && !routing.dryRun {
		if err := service.PrepareAsyncImageUpscale(ctx, &request, cfg); err != nil {
			AsyncImagePublicError(c, http.StatusBadRequest, "invalid_image", err.Error())
			return
		}
	}
	task := model.AsyncImageTask{TaskId: "asyncimg_" + common.GetUUID(), UserId: token.UserId, TokenId: token.Id, Group: policy.Group, Platform: request.Platform, Dialect: request.Dialect, Model: request.Model, RequestType: request.Kind, OutputMode: request.OutputMode, SourcePath: request.SourcePath, RequestedSize: request.Size, RequestedResolution: request.Resolution, AspectRatio: request.AspectRatio, RequestHash: fingerprint, ExpiresAt: time.Now().Unix() + int64(cfg.TaskRetentionDays)*86400}
	if request.Dialect == "async" || retest {
		request.PolicyPlatform = policy.Platform
		request.ClientIP = c.ClientIP()
		unified := request.Dialect == "async"
		if unified && service.FreezeAsyncImageBillingFunc == nil {
			AsyncImagePublicError(c, 503, "pricing_unavailable", "Image pricing is unavailable")
			return
		}
		if request.MixedRouting != nil {
			// Freeze the public alias before assigning channel weights, so an
			// incompatible usage contract cannot displace a billable candidate.
			billing, err := service.FreezeAsyncImageBillingFunc(ctx, token, request, task.Group, nil)
			if err != nil {
				AsyncImagePublicError(c, 400, "pricing_unavailable", err.Error())
				return
			}
			request.Billing = &billing
		}
		selected, _, err := service.PickImageChannel(ctx, policy, request, service.ImageAccountRouting{})
		if err != nil {
			AsyncImagePublicError(c, 503, "channel_unavailable", err.Error())
			return
		}
		capability := service.ImageChannelCapability(*selected, request.Model)
		task.Provider, task.ExecutionProtocol, task.ChannelId = capability.Provider, capability.Protocol, selected.Id
		if unified && request.MixedRouting == nil {
			request.Provider = capability.Provider
			if capability.Protocol == "gemini_native" {
				request.Platform = "gemini"
			} else {
				request.Platform = "openai"
			}
		}
		if unified && request.Billing == nil {
			billing, err := service.FreezeAsyncImageBillingFunc(ctx, token, request, task.Group, selected)
			if err != nil {
				AsyncImagePublicError(c, 400, "pricing_unavailable", err.Error())
				return
			}
			request.Billing = &billing
		}
		if routing.dryRun {
			upstream, err := service.ResolveImageChannelUpstreamModel(*selected, request.Model)
			if err != nil {
				AsyncImagePublicError(c, 400, "invalid_request", err.Error())
				return
			}
			c.JSON(http.StatusOK, gin.H{"channel_id": selected.Id, "upstream_model": upstream})
			return
		}
		if unified {
			channelData, err := common.Marshal(selected)
			if err == nil {
				task.SelectedChannelCipher, err = service.EncryptImagePayload(channelData, "image-channel:"+task.TaskId)
			}
			if err != nil {
				AsyncImagePublicError(c, 503, "encryption_unavailable", "Image channel could not be frozen")
				return
			}
		}
		task.Platform = request.Platform
	}
	if urls := request.ReferenceURLs(); len(urls) > 0 {
		preview, err := common.Marshal(urls)
		if err != nil {
			AsyncImagePublicError(c, 400, "invalid_request", "Image references could not be encoded")
			return
		}
		task.ReferenceUrls = string(preview)
	}
	if cfg.PromptPreview {
		characters := []rune(request.Prompt)
		task.PromptSummary = string(characters[:min(len(characters), cfg.PromptPreviewChars)])
	}
	encoded, err := common.Marshal(request)
	if err != nil {
		AsyncImagePublicError(c, 400, "invalid_request", "Image request could not be encoded")
		return
	}
	task.RequestCipher, err = service.EncryptImagePayload(encoded, "task:"+task.TaskId)
	if err != nil {
		AsyncImagePublicError(c, 503, "async_image_encryption_unavailable", "Stable image payload encryption keys are required")
		return
	}
	replay, err := encryptMediaReplaySnapshot(model.MediaReplayImage, task.TaskId, mediaReplayHeader{
		MediaRetestRequest: service.MediaRetestRequest{Path: c.Request.URL.Path, ContentType: c.GetHeader("Content-Type"), Body: raw},
		ImageDetails:       &replayImageDetails,
	})
	if err != nil {
		AsyncImagePublicError(c, 503, "async_image_encryption_unavailable", "Image retest request could not be stored")
		return
	}
	task, reused, err := model.AcceptAsyncImageTask(ctx, task, key, inputIds, replay)
	if err != nil {
		if errors.Is(err, model.ErrAsyncQueueFull) {
			c.Header("Retry-After", "5")
			AsyncImagePublicError(c, 429, "async_queue_full", "Asynchronous image queue limit reached; retry after existing tasks finish")
		} else if errors.Is(err, model.ErrImageConflict) {
			AsyncImagePublicError(c, 409, "async_image_idempotency_conflict", err.Error())
		} else {
			AsyncImagePublicError(c, 503, "database_unavailable", "Image admission could not be persisted")
		}
		return
	}
	respondAsyncImageAccepted(c, task, reused)
}

func respondAsyncImageAccepted(c *gin.Context, task model.AsyncImageTask, reused bool) {
	queryURL := AsyncImageGatewayBase() + "/v1/images/tasks_async/" + url.PathEscape(task.TaskId)
	if task.RequestType == service.AsyncImageKindUpscale {
		queryURL = AsyncImageGatewayBase() + service.AsyncImageUpscalePath + "/" + url.PathEscape(task.TaskId)
	} else if task.Dialect == "async" {
		queryURL = AsyncImageGatewayBase() + "/v1/media/tasks_async/" + url.PathEscape(task.TaskId)
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Location", queryURL)
	c.Header("Retry-After", "3")
	if reused {
		c.Header("X-Idempotency-Replayed", "true")
	}
	response := gin.H{"task_id": task.TaskId, "query_url": queryURL}
	if task.Platform == "gemini" && task.Dialect == "bb" {
		response["id"] = task.TaskId
		response["object"] = "image.task"
		response["status"] = "queued"
	}
	c.JSON(http.StatusAccepted, response)
}

func QueryAsyncImage(c *gin.Context) {
	queryAsyncImage(c, false)
}

func QueryAsyncImageUpscale(c *gin.Context) {
	queryAsyncImage(c, true)
}

func queryAsyncImage(c *gin.Context, upscale bool) {
	ctx := c.Request.Context()
	query := model.DB.WithContext(ctx).Where("task_id = ? AND user_id = ?", c.Param("task_id"), c.GetInt("id"))
	grantValue, canvas := c.Get(service.CanvasGrantContextKey)
	if !canvas {
		query = query.Where("token_id = ?", c.GetInt("token_id"))
	}
	var task model.AsyncImageTask
	err := query.Take(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		AsyncImagePublicError(c, 404, "task_not_found", "Image task was not found")
		return
	}
	if err != nil {
		AsyncImagePublicError(c, 503, "database_unavailable", "Image task lookup is unavailable")
		return
	}
	if upscale != (task.RequestType == service.AsyncImageKindUpscale) {
		AsyncImagePublicError(c, http.StatusNotFound, "task_not_found", "Image task was not found")
		return
	}
	if canvas {
		grant, ok := grantValue.(*service.CanvasGrantState)
		if !ok || grant == nil || !canvasHistoricalOwner(c, grant, task.TokenId, task.UserId) {
			AsyncImagePublicError(c, 404, "task_not_found", "Image task was not found")
			return
		}
	}
	resultExpired := task.Status == model.ImageTaskSucceeded && task.ExpiresAt > 0 && task.ExpiresAt <= time.Now().Unix()
	if !resultExpired {
		deleted, err := service.ImageTasksWithDeletedResults(ctx, []model.AsyncImageTask{task})
		if err != nil {
			AsyncImagePublicError(c, 503, "storage_unavailable", "Image results are unavailable")
			return
		}
		resultExpired = deleted[task.TaskId]
	}
	if task.Terminal() && task.ExpiresAt > 0 && task.ExpiresAt <= time.Now().Unix() && !resultExpired {
		AsyncImagePublicError(c, 404, "task_not_found", "Image task was not found")
		return
	}
	c.Header("Cache-Control", "no-store")
	response := gin.H{"task_id": task.TaskId}
	if upscale {
		scale, _ := strconv.ParseFloat(strings.TrimSuffix(task.RequestedSize, "×"), 64)
		response["scale"] = scale
		response["stage"] = mediaStage(task.DisplayStatus())
		response["progress"] = task.Progress
		response["billing_status"] = task.BillingStatus
	}
	response["result_expired"] = resultExpired
	notice := service.ImageTaskFailureNotice(task)
	response["failure_code"] = task.PublicErrorCode
	response["error_summary"], response["error_suggestion"] = notice.SummaryText(), notice.SuggestionText()
	if len(notice.SummaryParams) > 0 || notice.SummaryZh != "" {
		response["error_summary_key"], response["error_summary_params"] = notice.Summary, notice.SummaryParams
	}
	if notice.SummaryZh != "" {
		response["error_suggestion_key"] = notice.Suggestion
		response["error_detail"] = service.SanitizeAsyncImageDiagnostic(task.ErrorMessage, common.LocalLogContentLimit)
	}
	response["error_retryable"], response["error_stage"] = notice.Retryable, notice.Stage
	response["error_message"] = notice.MessageText(task.ErrorMessage)
	if strings.Contains(c.Request.URL.Path, "/media/") {
		displayStatus := task.DisplayStatus()
		response["media_type"], response["provider"], response["protocol"] = "image", task.Provider, task.ExecutionProtocol
		response["stage"], response["progress"], response["billing_status"], response["quota"] = mediaStage(displayStatus), task.Progress, task.BillingStatus, task.Quota
		response["storage_status"] = "pending"
		if task.ResultsAvailable() {
			response["storage_status"] = "succeeded"
		}
		if task.Status == model.ImageTaskStorageFailed {
			response["storage_status"] = "failed"
		}
		if resultExpired {
			response["storage_status"] = "expired"
		}
	}
	if resultExpired {
		response["status"], response["data"] = "succeeded", []gin.H{}
		c.JSON(http.StatusOK, response)
		return
	}
	if task.ResultsAvailable() {
		var outputMode string
		if task.Model == dto.Banana3ImageModel {
			var bill model.AsyncImageBill
			if err := model.DB.WithContext(ctx).Select("snapshot").Where("task_id = ?", task.TaskId).Take(&bill).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				AsyncImagePublicError(c, 503, "storage_unavailable", "Image result metadata is unavailable")
				return
			}
			outputMode = gjson.Get(bill.Snapshot, "output_mode").String()
		}
		layered := outputMode == dto.ImageOutputLayers || outputMode == dto.ImageOutputSVGLayers
		if canvas && !layered {
			data := make([]gin.H, 0, task.ResultCount)
			for index := range task.ResultCount {
				data = append(data, gin.H{"url": service.CanvasContentPath("images", task.TaskId, strconv.Itoa(index))})
			}
			response["status"], response["data"] = "succeeded", data
			c.JSON(http.StatusOK, response)
			return
		}
		if task.ResultSource == model.ImageResultSourceUpstream {
			urls, err := service.AsyncImageUpstreamResultURLs(ctx, task)
			if err != nil || len(urls) == 0 {
				AsyncImagePublicError(c, 503, "storage_unavailable", "Upstream image results are unavailable")
				return
			}
			data := make([]gin.H, len(urls))
			for i, resultURL := range urls {
				data[i] = gin.H{"url": resultURL}
			}
			response["status"], response["data"] = "succeeded", data
			c.JSON(http.StatusOK, response)
			return
		}
		var results []model.AsyncImageResult
		if err := model.DB.WithContext(ctx).Where("task_id = ?", task.TaskId).Order("image_index").Find(&results).Error; err != nil {
			AsyncImagePublicError(c, 503, "storage_unavailable", "Image results are unavailable")
			return
		}
		if len(results) != task.ResultCount {
			AsyncImagePublicError(c, 503, "storage_unavailable", "Image result manifest is incomplete")
			return
		}
		data := make([]gin.H, 0, len(results))
		for _, result := range results {
			var object model.ImageStorageObject
			if err := model.DB.WithContext(ctx).Where("object_id = ? AND status = ? AND (expires_at = 0 OR expires_at > ?)", result.ObjectId, "active", time.Now().Unix()).Take(&object).Error; err != nil {
				AsyncImagePublicError(c, 503, "storage_unavailable", "Image object is unavailable")
				return
			}
			var link string
			var err error
			if canvas {
				link = service.CanvasContentPath("images", task.TaskId, strconv.Itoa(result.ImageIndex))
			} else {
				link, err = service.ImageResultFileURL(ctx, object, AsyncImageGatewayBase())
			}
			if err != nil {
				AsyncImagePublicError(c, 503, "storage_unavailable", "Image file is unavailable")
				return
			}
			item := gin.H{"url": link}
			if layered {
				item["mime_type"] = object.ContentType
				if outputMode == dto.ImageOutputSVGLayers {
					role := "preview"
					if object.ContentType == "image/svg+xml" {
						role = "svg"
					}
					item["role"] = role
				}
			}
			if upscale {
				item["width"], item["height"] = object.Width, object.Height
			}
			data = append(data, item)
		}
		response["status"] = "succeeded"
		response["data"] = data
		c.JSON(200, response)
		return
	}
	if task.Terminal() || (task.Status == model.ImageTaskStorageFailed || task.Status == model.ImageTaskBillingFailed) && task.NextAttemptAt == 0 {
		code := task.PublicErrorCode
		if code < 601 || code > 613 {
			code = 610
		}
		response["status"] = "failed"
		response["error_code"] = code
		response["fail_reason"] = response["error_message"]
		c.JSON(200, response)
		return
	}
	status := "processing"
	if task.DisplayStatus() == model.ImageTaskQueued {
		status = "queued"
	}
	response["status"] = status
	c.Header("Retry-After", "3")
	c.JSON(200, response)
}

func UploadAsyncImageInput(c *gin.Context) {
	ctx := c.Request.Context()
	cfg, err := service.GetImageRuntimeConfig(ctx)
	if err != nil {
		AsyncImagePublicError(c, 503, "async_image_unavailable", "Image configuration is unavailable")
		return
	}
	var token model.Token
	if err := model.DB.WithContext(ctx).Where("id = ? AND user_id = ?", c.GetInt("token_id"), c.GetInt("id")).Take(&token).Error; err != nil {
		AsyncImagePublicError(c, 503, "database_unavailable", "Token lookup is unavailable")
		return
	}
	policy, _, err := service.ResolveImagePolicy(ctx, token, "gemini")
	if err != nil || !cfg.AsyncEnabled || !policy.Enabled || !policy.AsyncEnabled || !common.RedisEnabled || common.RDB == nil {
		AsyncImagePublicError(c, 403, "async_image_unavailable", "SC input uploads are unavailable for this Token")
		return
	}
	var owner model.User
	if err := model.DB.WithContext(ctx).Where("id = ? AND status = ?", token.UserId, common.UserStatusEnabled).Take(&owner).Error; err != nil {
		AsyncImagePublicError(c, 403, "async_image_unavailable", "SC input owner is unavailable")
		return
	}
	if !service.IsUserSelectableGroup(owner.Group, policy.Group) {
		AsyncImagePublicError(c, 403, "async_image_unavailable", "SC image group is outside user permissions")
		return
	}
	if !service.ImageEncryptionAvailable() {
		AsyncImagePublicError(c, 503, "async_image_encryption_unavailable", "Stable image encryption keys are required")
		return
	}
	if err := common.RDB.Ping(ctx).Err(); err != nil {
		AsyncImagePublicError(c, 503, "async_image_queue_unavailable", "Redis scheduling is unavailable")
		return
	}
	store, err := service.GetImageStorage(ctx, "temporary")
	if err != nil {
		AsyncImagePublicError(c, 503, "storage_unavailable", "Temporary image storage is unavailable")
		return
	}
	key, err := AsyncImageIdempotencyKey(c)
	if err != nil {
		AsyncImagePublicError(c, 400, "invalid_idempotency_key", err.Error())
		return
	}
	if key == "" {
		key = service.ImageIdentityHash(common.GetUUID())
	}
	ticket, err := model.RecordImageUploadAttempt(ctx, token.Id, cfg.UploadsPerMinute)
	if err != nil {
		respondImageUploadError(c, err)
		return
	}
	mediaType, params, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		AsyncImagePublicError(c, 400, "invalid_request", "SC upload requires multipart/form-data and one file field")
		return
	}
	ctx, release, err := service.AcquireImageStorageUpload(ctx, cfg)
	if err != nil {
		AsyncImagePublicError(c, 503, "storage_unavailable", "Image storage upload capacity is unavailable")
		return
	}
	defer release()
	ctx, cancelUpload := context.WithTimeout(ctx, time.Duration(cfg.UploadTimeout)*time.Second)
	defer cancelUpload()
	uploadBody := c.Request.Body
	stopBodyClose := context.AfterFunc(ctx, func() { _ = uploadBody.Close() })
	defer stopBodyClose()
	reader := multipart.NewReader(http.MaxBytesReader(c.Writer, c.Request.Body, cfg.SingleUploadBytes+64<<10), params["boundary"])
	var data []byte
	var filename, declared string
	count := 0
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var byteError *http.MaxBytesError
			if errors.As(err, &byteError) {
				AsyncImagePublicError(c, 413, "request_too_large", "Uploaded image exceeds the byte limit")
				return
			}
			AsyncImagePublicError(c, 400, "invalid_request", "Invalid multipart upload")
			return
		}
		if part.FormName() != "file" || count > 0 {
			_ = part.Close()
			AsyncImagePublicError(c, 400, "invalid_request", "SC upload accepts exactly one file field")
			return
		}
		count++
		filename = part.FileName()
		declared = part.Header.Get("Content-Type")
		data, err = io.ReadAll(io.LimitReader(part, cfg.SingleUploadBytes+1))
		_ = part.Close()
		if err != nil || int64(len(data)) > cfg.SingleUploadBytes {
			AsyncImagePublicError(c, 413, "request_too_large", "Uploaded image exceeds the byte limit")
			return
		}
	}
	if count != 1 || len(data) == 0 {
		AsyncImagePublicError(c, 400, "invalid_request", "A nonempty file field is required")
		return
	}
	filename = path.Base(strings.ReplaceAll(filename, "\\", "/"))
	filename = strings.TrimSpace(strings.Map(func(value rune) rune {
		if unicode.IsControl(value) {
			return -1
		}
		return value
	}, filename))
	if filename == "." {
		filename = ""
	}
	if filename == "" {
		extension := ".png"
		if http.DetectContentType(data) == "image/jpeg" {
			extension = ".jpg"
		} else if http.DetectContentType(data) == "image/webp" {
			extension = ".webp"
		}
		filename = "image" + extension
	}
	if len(filename) > 255 {
		AsyncImagePublicError(c, 400, "invalid_request", "Filename exceeds 255 UTF-8 bytes")
		return
	}
	image, err := service.ValidateImageBytes(data, declared, cfg.SingleUploadBytes, cfg.DownloadMaxPixels)
	if err != nil {
		AsyncImagePublicError(c, 400, "invalid_image", err.Error())
		return
	}
	sum := sha256.Sum256(data)
	fingerprint := service.ImageIdentityHash(hex.EncodeToString(sum[:]), declared, filename, strconv.Itoa(len(data)))
	now := time.Now().Unix()
	input := model.ImageInputObject{InputId: "sci_" + common.GetUUID(), TokenId: token.Id, KeyHash: key, Fingerprint: fingerprint, Filename: filename, ByteSize: int64(len(image.Data)), Status: "reserved", LeaseToken: common.GetUUID(), LeaseExpiresAt: now + int64(cfg.UploadTimeout) + 120, CreatedAt: now, ExpiresAt: now + int64(cfg.InputRetentionHours)*3600}
	input.IntentKey = service.ImageIdentityHash("sc-input", input.InputId)
	input, reused, err := model.ReserveImageInput(ctx, ticket, input, cfg.InputBytesPerKey)
	if err != nil {
		respondImageUploadError(c, err)
		return
	}
	var object model.ImageStorageObject
	if reused {
		if err := model.DB.WithContext(ctx).Where("object_id = ? AND status = ?", input.ObjectId, "active").Take(&object).Error; err != nil {
			respondImageUploadError(c, model.ErrImageUploadUnavailable)
			return
		}
	} else {
		extension := ".png"
		if image.ContentType == "image/jpeg" {
			extension = ".jpg"
		} else if image.ContentType == "image/webp" {
			extension = ".webp"
		}
		key := time.Unix(input.CreatedAt, 0).UTC().Format("inputs/2006/01/02/") + service.ImageIdentityHash(input.InputId)[:32] + extension
		intent := model.ImageUploadIntent{IntentKey: input.IntentKey, Class: "temporary", UserId: token.UserId, TokenId: token.Id, ProfileId: store.Profile.ProfileId, ObjectKey: key, ContentType: image.ContentType, ByteSize: int64(len(image.Data)), Checksum: image.Checksum, Status: "pending", CreatedAt: now}
		writeCtx, cancel := context.WithTimeout(ctx, time.Duration(cfg.UploadTimeout)*time.Second)
		object, err = service.StoreImageIntent(writeCtx, intent, image, input.ExpiresAt)
		cancel()
		if err != nil {
			_ = model.DB.WithContext(context.WithoutCancel(ctx)).Model(&model.ImageInputObject{}).Where("input_id = ? AND status = ?", input.InputId, "reserved").Update("status", "failed").Error
			AsyncImagePublicError(c, 503, "storage_unavailable", "SC image upload could not be confirmed")
			return
		}
	}
	link, err := service.ImageObjectURL(ctx, object, AsyncImageGatewayBase(), cfg.SignedURLExpiry)
	if err != nil {
		AsyncImagePublicError(c, 503, "storage_unavailable", "Image signing is unavailable")
		return
	}
	if value, ok := c.Get(service.CanvasGrantContextKey); ok {
		if grant, ok := value.(*service.CanvasGrantState); ok {
			link = service.CanvasInputURL(AsyncImageGatewayBase(), input.InputId, grant, cfg.SignedURLExpiry)
		}
	}
	if err := model.ConfirmImageInput(ctx, input, object, service.ImageIdentityHash(link)); err != nil {
		respondImageUploadError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	if reused {
		c.Header("X-Idempotency-Replayed", "true")
	}
	c.JSON(200, gin.H{"url": link, "created_at": input.CreatedAt})
}

func respondImageUploadError(c *gin.Context, err error) {
	status, code, message := 503, "database_unavailable", "Image upload admission is unavailable"
	switch {
	case errors.Is(err, model.ErrImageConflict):
		status, code, message = 409, "async_image_upload_idempotency_conflict", "Idempotency-Key was used for different upload bytes or metadata"
	case errors.Is(err, model.ErrImageUploadRateLimited):
		status, code, message = 429, err.Error(), "SC upload attempts exceed the rolling minute limit"
	case errors.Is(err, model.ErrImageUploadByteQuota):
		status, code, message = 409, err.Error(), "SC input byte quota is exhausted"
	case errors.Is(err, model.ErrImageUploadInProgress):
		status, code, message = 409, err.Error(), "SC image upload is in progress"
	case errors.Is(err, model.ErrImageUploadUnavailable):
		status, code, message = 409, err.Error(), "SC input result is unavailable; use a new Idempotency-Key"
	case errors.Is(err, model.ErrImageUploadAliasLimit):
		status, code, message = 429, err.Error(), "SC input signature alias limit was reached"
	}
	if status == 429 || errors.Is(err, model.ErrImageUploadInProgress) {
		c.Header("Retry-After", "60")
	}
	AsyncImagePublicError(c, status, code, message)
}

func GetImageObjectContent(c *gin.Context) {
	if !service.VerifyImageObjectSignature(c.Param("object_id"), c.Query("expires"), c.Query("key"), c.Query("signature")) {
		c.Status(404)
		return
	}
	var object model.ImageStorageObject
	if err := model.DB.WithContext(c.Request.Context()).Where("object_id = ? AND status = ? AND (expires_at = 0 OR expires_at > ?)", c.Param("object_id"), "active", time.Now().Unix()).Take(&object).Error; err != nil {
		c.Status(404)
		return
	}
	if managed, err := service.CanvasImageObjectManaged(c.Request.Context(), object); err != nil || managed {
		c.Status(404)
		return
	}
	store, err := service.GetImageObjectStorage(c.Request.Context(), object)
	if err != nil || store.Profile.Backend != "local" {
		c.Status(503)
		return
	}
	filename, err := store.LocalPath(object.ObjectKey, false)
	if err != nil {
		c.Status(404)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	imageOutputSecurityHeaders(c, object.ContentType)
	c.Header("Content-Type", object.ContentType)
	c.File(filename)
}

// Direct navigation must keep SVG in a passive, isolated document as well as
// enforcing the output validator's restrictions before storage.
func imageOutputSecurityHeaders(c *gin.Context, contentType string) {
	if contentType == "image/svg+xml" {
		c.Header("Content-Security-Policy", "sandbox; default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		c.Header("X-Content-Type-Options", "nosniff")
	}
}
