package controller

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// attachVideoRefundCosts uses one bounded history lookup for the displayed
// page. The log database is optional: unavailable history must not hide tasks.
func attachVideoRefundCosts(ctx context.Context, jobs []model.AsyncMediaJob, views map[string]gin.H) {
	missing := make([]model.AsyncMediaJob, 0, len(jobs))
	for _, job := range jobs {
		view := views[job.TaskId]
		if view["billing_status"] != "refunded" || view["refunded_cost"] != nil {
			continue
		}
		missing = append(missing, job)
	}
	if len(missing) == 0 {
		return
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	quotas, err := model.AsyncMediaRefundQuotas(lookupCtx, missing)
	if err != nil {
		common.SysError("media task refund amount history unavailable: " + err.Error())
		return
	}
	for id, quota := range quotas {
		views[id]["refunded_cost"] = float64(quota) / common.QuotaPerUnit
	}
}

// mediaTaskSearchPattern keeps keywords literal and matches ASCII names
// without depending on a database's default LIKE collation.
func mediaTaskSearchPattern(term string) string {
	term = strings.TrimSpace(term)
	if term == "" {
		return ""
	}
	return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(term)) + "%"
}

func mediaStage(status string) string {
	switch status {
	case "queued":
		return "queued"
	case "invoking", "submitting", "submitted":
		return "generating"
	case "upstream_succeeded", "uploading", "billing_pending", "storage_failed", "billing_failed":
		return "saving"
	case "succeeded":
		return "completed"
	default:
		return "failed"
	}
}

func QueryAsyncMedia(c *gin.Context) {
	if strings.HasPrefix(c.Param("task_id"), "asyncimg_") {
		QueryAsyncImage(c)
		return
	}
	var job model.AsyncMediaJob
	query := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id = ?", c.Param("task_id"), c.GetInt("id"))
	grantValue, canvas := c.Get(service.CanvasGrantContextKey)
	if !canvas {
		query = query.Where("token_id = ?", c.GetInt("token_id"))
	}
	if err := query.Take(&job).Error; err != nil {
		AsyncImagePublicError(c, 404, "task_not_found", "Media task was not found")
		return
	}
	if canvas {
		grant, ok := grantValue.(*service.CanvasGrantState)
		if !ok || grant == nil || !canvasHistoricalOwner(c, grant, job.TokenId, job.UserId) {
			AsyncImagePublicError(c, 404, "task_not_found", "Media task was not found")
			return
		}
	}
	view, results, err := videoJobView(c, job, false, false)
	if err != nil {
		AsyncImagePublicError(c, 503, "storage_unavailable", "Media results are unavailable")
		return
	}
	c.Header("Cache-Control", "no-store")
	view["data"] = results
	c.JSON(http.StatusOK, view)
}

func videoReconciliationFailureReason(job model.AsyncMediaJob, task model.Task) string {
	var captured, reconciliation string
	if fact := task.PrivateData.MediaRetryFact; fact != nil {
		captured = fact.Message
	}
	if state := task.PrivateData.VideoReconciliation; state != nil {
		reconciliation = state.Reason
	}
	for _, reason := range []string{captured, reconciliation, job.ErrorMessage} {
		if detail := service.VideoTaskFailureNotice(reason).Detail; strings.TrimSpace(detail) != "" {
			return reason
		}
	}
	return ""
}

func videoJobView(c *gin.Context, job model.AsyncMediaJob, admin, detail bool) (gin.H, []gin.H, error) {
	managed, ownerErr := service.CanvasTaskOwnerManaged(c.Request.Context(), job.TokenId, job.UserId)
	if ownerErr != nil && !errors.Is(ownerErr, service.ErrCanvasAuthorization) && !errors.Is(ownerErr, model.ErrCanvasBillingOwner) {
		return nil, nil, ownerErr
	}
	_, canvas := c.Get(service.CanvasGrantContextKey)
	now := time.Now().Unix()
	status, progress := job.Status, 0
	if status == "execution_unknown" {
		status = "failed"
	}
	if status == "submitting" || status == "submitted" || status == "reconciling" {
		status = "invoking"
		progress = 10
	}
	if job.ReferenceRecoveryStage == "prepare" || job.ReferenceRecoveryStage == "submit" || job.ReferenceRecoveryStage == "dispatched" || job.ReferenceRecoveryStage == "refund" {
		status, progress = "queued", 0
	}
	if job.StorageStatus == "ready" || job.StorageStatus == "saving" {
		status = "uploading"
		progress = 80
	}
	if job.StorageStatus == "failed" {
		status = "storage_failed"
		progress = 80
	}
	if job.Status == "succeeded" {
		status = "succeeded"
		progress = 100
	}
	if job.ExpiresAt <= now && job.Status != "failed" && job.Status != "succeeded" {
		status, progress = "expired", 100
	}
	overdue := job.CreatedAt > 0 && job.CreatedAt <= now-model.AsyncMediaMaxTaskAgeSeconds
	canTerminate := job.LeaseExpiresAt <= now && (job.Status == "queued" && job.DispatchedAt == 0 && job.AttemptGeneration == 0 || admin && (job.Status == "execution_unknown" || job.Status == "expired" && job.BillingStatus != "settled"))
	if admin && overdue && !job.HasPendingSubmissionReconciliation() && job.Status != "failed" && job.Status != "succeeded" && (job.Status != "expired" || job.BillingStatus != "settled") {
		canTerminate = true
	}
	view := gin.H{"id": job.TaskId, "task_id": job.TaskId, "media_type": "video", "platform": job.Provider, "provider": job.Provider, "protocol": "openai_video", "model": job.Model, "request_type": "text_to_video", "status": status, "stage": mediaStage(status), "progress": progress, "billing_status": job.BillingStatus, "storage_status": job.StorageStatus, "quota": job.Quota, "cost": float64(job.Quota) / common.QuotaPerUnit, "group": job.Group, "api_key_id": job.TokenId, "image_count": 0, "result_count": 0, "created_at": job.CreatedAt, "started_at": job.DispatchedAt, "finished_at": int64(0), "expires_at": job.ExpiresAt, "next_attempt_at": job.NextAttemptAt, "retry_count": 0, "storage_retry_count": job.StorageRetries, "error_message": job.ErrorMessage, "error_code": "", "prompt_summary": "", "requested_size": "", "actual_size": "", "aspect_ratio": "", "can_resume": false, "can_terminate": canTerminate, "storage_providers": []string{"local"}}
	view["retry_count"] = job.ReferenceRetryCount
	view["termination_requires_reconciliation"] = job.Status == "execution_unknown" && (!overdue || job.HasPendingSubmissionReconciliation())
	if admin {
		view["user_id"], view["channel_id"] = job.UserId, job.ChannelId
	}
	var token model.Token
	if err := model.DB.WithContext(c.Request.Context()).Select("name").Where("id = ? AND user_id = ?", job.TokenId, job.UserId).Take(&token).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, err
	}
	view["api_key_name"] = token.Name
	if job.ExpiresAt <= time.Now().Unix() {
		view["can_resume"] = false
		if !overdue && job.Status != "expired" && job.Status != "execution_unknown" {
			view["can_terminate"] = false
		}
	}
	view["duration_ms"], view["updated_at"], view["upstream_succeeded_at"] = nil, job.CreatedAt, int64(0)
	if admin {
		var user model.User
		if err := model.DB.WithContext(c.Request.Context()).Select("username,display_name").Where("id = ?", job.UserId).Take(&user).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
		view["user_name"] = user.DisplayName
		if user.DisplayName == "" {
			view["user_name"] = user.Username
		}
		var selected model.Channel
		if err := model.DB.WithContext(c.Request.Context()).Select("name").Where("id = ?", job.ChannelId).Take(&selected).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
		view["channel_name"] = selected.Name
	}
	var task model.Task
	err := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id = ?", job.TaskId, job.UserId).Take(&task).Error
	if err == nil {
		if admin {
			view["billing_channel_id"] = task.BillingChannelID()
			if detail && task.PrivateData.ResultDeliveryFallback != "" {
				view["result_delivery_fallback"] = task.PrivateData.ResultDeliveryFallback
			}
			if detail && task.PrivateData.UpstreamTaskID != "" {
				view["upstream_task_id"] = task.PrivateData.UpstreamTaskID
			}
			view["media_retry_decision"] = task.PrivateData.MediaRetryDecision
		}
		if job.Status == "expired" && task.Status == model.TaskStatusSuccess {
			view["can_terminate"] = false
		}
		if job.Status == "execution_unknown" {
			view["can_terminate"] = admin && (overdue && !job.HasPendingSubmissionReconciliation() || (job.ReferenceRecoveryStage == "unknown" || job.ReferenceRecoveryStage == "manual") && task.AttemptGeneration == job.AttemptGeneration && task.Status == model.TaskStatusUnknown && job.LeaseExpiresAt <= now)
		}
		view["can_resume"] = task.Status == model.TaskStatusSuccess && job.ExpiresAt > time.Now().Unix() && job.LeaseExpiresAt <= time.Now().Unix() &&
			(job.Status == "submitted" && job.StorageStatus == "failed" ||
				job.Status == "succeeded" && job.StorageStatus == "upstream" && len(task.PrivateData.UpstreamVideoArtifacts) == 0)
		view["updated_at"] = task.UpdatedAt
		if upstreamProgress, ok := service.PublicTaskUpstreamProgress(&task); ok {
			view["upstream_progress"] = upstreamProgress
		}
		if job.Provider == "drama" && (job.Status == "submitting" || job.Status == "submitted") && job.StorageStatus == "pending" && job.ExpiresAt > now &&
			slices.Contains([]model.TaskStatus{model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued}, task.Status) {
			view["status"], view["stage"] = "queued", "queued"
		}
		if job.StorageStatus == "pending" && task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
			if percent, err := strconv.Atoi(strings.TrimSuffix(task.Progress, "%")); err == nil {
				view["progress"] = min(69, max(10, min(100, max(0, percent))*70/100))
			}
		}
		view["quota"], view["cost"], view["finished_at"] = task.Quota, float64(task.Quota)/common.QuotaPerUnit, task.FinishTime
		view["request_type"] = task.Action
		if task.FinishTime > 0 {
			view["duration_ms"] = max(0, task.FinishTime-job.CreatedAt) * 1000
		}
		if task.Status == model.TaskStatusSuccess {
			view["upstream_succeeded_at"] = task.FinishTime
			if job.BillingStatus != "failed" {
				view["billing_status"] = "settled"
			}
		}
		if task.Status == model.TaskStatusSuccess && job.StorageStatus == "pending" && job.ExpiresAt > now {
			view["stage"], view["status"], view["progress"] = "saving", "upstream_succeeded", 70
		}
		if task.Status == model.TaskStatusFailure {
			view["status"], view["stage"], view["error_message"] = "failed", "failed", service.VideoTaskFailureDiagnostic(&task)
			if job.VideoTaskRefundComplete(&task) {
				view["billing_status"] = "refunded"
				if job.BillingStatus == "not_billable" {
					view["billing_status"] = "not_billable"
				}
			} else if !slices.Contains([]string{"unknown", "failed", "reserving"}, job.BillingStatus) {
				view["billing_status"] = "failed"
			}
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, err
	}
	if admin && detail {
		confirmed := confirmedVideoRetestFailure(job) && (errors.Is(err, gorm.ErrRecordNotFound) || task.Status == model.TaskStatusFailure)
		if err := addMediaRetestDetail(c.Request.Context(), view, model.MediaReplayVideo, job.TaskId, job.HasReplaySnapshot && job.Status != "succeeded", confirmed, now); err != nil {
			return nil, nil, errors.New("Video retest availability could not be read")
		}
	}
	routing := task.PrivateData.VideoRouting
	hasExecutionRequest := false
	if routing == nil && len(job.RequestCipher) > 0 {
		if plain, decryptErr := service.DecryptImagePayload(job.RequestCipher, "media-request:"+job.TaskId); decryptErr == nil {
			var request service.AsyncVideoRequest
			if common.Unmarshal(plain, &request) == nil {
				hasExecutionRequest = len(request.Body) > 0
				if request.ConditionalRouting != nil {
					executionModel, _ := service.ResolveImageChannelUpstreamModel(request.Channel, job.Model)
					routing = request.ConditionalRouting.Audit(executionModel)
					if details := request.RequestDetails(); details != nil && details.RequestedResolution != "" {
						view["requested_resolution"] = details.RequestedResolution
					}
				}
			}
		}
	}
	if routing != nil {
		if _, present := view["requested_resolution"]; !present {
			view["requested_resolution"] = routing.SourceResolution
		}
		view["execution_resolution"] = routing.ExecutionResolution
		view["requested_size"], view["actual_size"] = view["requested_resolution"], routing.ExecutionResolution
		if admin {
			view["video_routing"] = routing
		}
	}
	if strings.TrimSpace(job.Model) == "" {
		originalModel := strings.TrimSpace(task.Properties.OriginModelName)
		if originalModel == "" && task.PrivateData.BillingContext != nil {
			originalModel = strings.TrimSpace(task.PrivateData.BillingContext.OriginModelName)
		}
		if routing != nil && strings.TrimSpace(routing.SourceModel) != "" {
			originalModel = strings.TrimSpace(routing.SourceModel)
		}
		view["model"] = originalModel
	}
	// A display-only snapshot does not identify the original routing of an orphaned job.
	hideExecution := !admin && (routing != nil || errors.Is(err, gorm.ErrRecordNotFound) && !hasExecutionRequest && (job.ExpiresAt <= now || job.Status == "failed" || job.Status == "expired"))
	if hideExecution {
		delete(view, "platform")
		delete(view, "provider")
	}
	if job.Provider == "drama" && job.ExpiresAt <= now && job.Status != "failed" && job.Status != "succeeded" && (err != nil || task.Status != model.TaskStatusFailure) {
		view["status"], view["stage"], view["progress"] = "expired", "failed", 100
	}
	if err == nil && job.Status == "reconciling" && task.PrivateData.AsyncMedia && task.PrivateData.VideoReconciliation != nil && task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
		view["status"], view["stage"], view["finished_at"] = "invoking", "generating", int64(0)
		if job.Provider == "drama" && slices.Contains([]model.TaskStatus{model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued}, task.Status) {
			view["status"], view["stage"] = "queued", "queued"
		}
		view["can_terminate"] = admin && ownerErr == nil && job.CanTerminateVideoReconciliation(task, now)
		view["termination_requires_reconciliation"] = true
		if reconciliation := task.PrivateData.VideoReconciliation; reconciliation != nil {
			reason := videoReconciliationFailureReason(job, task)
			publicReconciliation := *reconciliation
			publicReconciliation.Reason = service.VideoTaskFailureNotice(reason).Detail
			view["video_reconciliation"] = &publicReconciliation
			if hideExecution {
				publicReconciliation.Reason = ""
			}
			view["can_resume"] = admin && reconciliation.ManualRequired && ownerErr == nil
			view["next_attempt_at"] = reconciliation.NextPollAt
			view["error_message"] = reason
		}
	}
	succeeded := job.Status == "succeeded" && (err != nil || task.Status != model.TaskStatusFailure) || job.Status == "expired" && err == nil && task.Status == model.TaskStatusSuccess
	resultExpired := succeeded && (job.Status == "expired" || job.StorageStatus == "expired" || job.ExpiresAt <= now)
	view["result_expired"] = resultExpired
	if succeeded && (resultExpired || job.StorageStatus != "pending") {
		view["status"], view["stage"], view["progress"] = "succeeded", "completed", 100
	}
	if resultExpired {
		view["storage_status"], view["can_resume"], view["can_terminate"] = "expired", false, false
	}
	if job.Status == "failed" && (strings.HasPrefix(job.ReferenceRecoveryStage, "age_limit_") || job.ReferenceRecoveryStage == "policy_stopped_unknown") {
		view["status"], view["stage"], view["progress"] = "failed", "failed", 100
		view["error_message"], view["billing_status"] = job.ErrorMessage, job.BillingStatus
		view["can_resume"], view["can_terminate"] = false, false
		if job.ErrorMessage == model.AsyncMediaTaskAgeExceededReason {
			view["error_code"] = "task_age_exceeded"
		}
		if job.ReferenceRecoveryStage == "age_limit_unknown" || job.ReferenceRecoveryStage == "policy_stopped_unknown" {
			view["reconciliation_status"], view["error_retryable"] = "upstream_unconfirmed", false
			canReconcile := admin && err == nil && job.BillingStatus == "unknown" && (job.ReferenceRecoveryStage == "policy_stopped_unknown" || job.ReferenceRetryCount == 1 && task.PrivateData.UpstreamTaskID == "") && task.AttemptGeneration == job.AttemptGeneration && task.ChannelId == job.ChannelId && task.PrivateData.TokenId == job.TokenId && task.Status == model.TaskStatusFailure && task.Quota > 0 && task.Quota == job.Quota && task.PrivateData.DurableBilling && task.PrivateData.SubmitAccountingRecorded
			view["can_terminate"], view["termination_requires_reconciliation"] = canReconcile, canReconcile
		}
	}
	if (job.Status == "execution_unknown" || job.BillingStatus == "unknown") && (errors.Is(err, gorm.ErrRecordNotFound) || job.ReferenceRecoveryStage == "unknown") {
		view["error_code"], view["error_retryable"] = "execution_unknown", false
	}
	status, _ = view["status"].(string)
	failureNotice := slices.Contains([]string{"failed", "execution_unknown", "storage_failed", "billing_failed", "expired"}, status) || job.BillingStatus == "failed" || view["video_reconciliation"] != nil
	reason, _ := view["error_message"].(string)
	if failureNotice && job.Status == "execution_unknown" && strings.TrimSpace(reason) == "" {
		reason = "execution_unknown"
	}
	if reason != "" && (failureNotice || hideExecution) || failureNotice && status == "failed" {
		var notice service.VideoFailureNotice
		if hideExecution && (strings.TrimSpace(reason) != "" || !failureNotice) {
			notice = service.PublicVideoRoutingFailureNotice(reason)
		} else {
			notice = service.VideoTaskFailureNotice(reason)
		}
		view["error_summary"], view["error_suggestion"], view["error_detail"] = notice.Summary, notice.Suggestion, notice.Detail
		view["error_message"] = notice.Message()
	}
	if view["billing_status"] == "refunded" && err == nil && task.PrivateData.TokenId == job.TokenId &&
		task.PrivateData.RefundedQuota != nil && *task.PrivateData.RefundedQuota >= 0 {
		view["refunded_cost"] = float64(*task.PrivateData.RefundedQuota) / common.QuotaPerUnit
	}
	results := make([]gin.H, 0)
	if admin {
		var native *model.Task
		if err == nil {
			native = &task
		}
		view["can_terminate"] = job.CanTerminateAsyncVideoTask(native)
		view["termination_requires_reconciliation"] = view["can_terminate"]
	}
	if ownerErr != nil || resultExpired || err == nil && task.Status == model.TaskStatusFailure {
		return view, results, nil
	}
	if job.StorageStatus == "upstream" && job.ExpiresAt > time.Now().Unix() {
		view["storage_providers"] = []string{}
		for index, artifact := range service.AsyncVideoUpstreamArtifacts(&task, job) {
			link := artifact.URL
			item := gin.H{"id": job.ID, "image_index": index, "key": artifact.Key, "url": link, "view_url": link, "source": "upstream", "content_type": artifact.MimeType, "width": 0, "height": 0, "byte_size": 0, "checksum": "", "expires_at": job.ExpiresAt}
			if managed {
				link = mediaTaskResultPath(job.TaskId, artifact.Key, admin)
				if canvas {
					link = service.CanvasContentPath("media", job.TaskId, artifact.Key)
				}
				item["url"], item["view_url"], item["authenticated"] = link, link, true
			}
			results = append(results, item)
		}
		if len(results) > 0 {
			view["result_source"] = "upstream"
		}
		view["result_count"] = len(results)
		return view, results, nil
	}
	// A partial manifest remains hidden until every generated video is saved.
	if job.StorageStatus != "succeeded" || job.ExpiresAt <= time.Now().Unix() {
		return view, results, nil
	}
	var objects []model.MediaArtifactObject
	if err := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id = ? AND status = ? AND expires_at > ?", job.TaskId, job.UserId, "active", time.Now().Unix()).Order("artifact_key").Find(&objects).Error; err != nil {
		return nil, nil, err
	}
	for i, object := range objects {
		link := ""
		if managed {
			link = mediaTaskResultPath(job.TaskId, object.ArtifactKey, admin)
			if canvas {
				link = service.CanvasContentPath("media", job.TaskId, object.ArtifactKey)
			}
		} else {
			link, err = service.MediaResultFileURL(c.Request.Context(), object, AsyncImageGatewayBase())
			if err != nil {
				return nil, nil, err
			}
		}
		item := gin.H{"id": object.ID, "image_index": i, "key": object.ArtifactKey, "url": link, "view_url": link, "content_type": object.MimeType, "width": 0, "height": 0, "byte_size": object.ByteSize, "checksum": object.Checksum, "expires_at": min(object.ExpiresAt, job.ExpiresAt)}
		if managed {
			item["authenticated"] = true
		}
		results = append(results, item)
	}
	view["result_count"] = len(results)
	if len(results) == 0 {
		view["storage_status"] = "expired"
		if succeeded {
			view["result_expired"], view["can_resume"], view["can_terminate"] = true, false, false
		} else {
			view["status"], view["stage"] = "expired", "failed"
		}
	}
	return view, results, nil
}

func mediaTaskResultPath(taskID, artifact string, admin bool) string {
	base := "/api/user/media-tasks/"
	if admin {
		base = "/api/admin/media-tasks/"
	}
	return base + url.PathEscape(taskID) + "/results/" + url.PathEscape(artifact) + "/view"
}

// ViewMediaTaskResult serves dashboard results under the current user session.
// Managed outputs use this route instead of anonymous storage capabilities.
func ViewMediaTaskResult(c *gin.Context, admin bool) {
	query := model.DB.WithContext(c.Request.Context()).Where("task_id = ?", c.Param("task_id"))
	if !admin {
		query = query.Where("user_id = ?", c.GetInt("id"))
	}
	var job model.AsyncMediaJob
	if err := query.Take(&job).Error; err != nil {
		imageManagementError(c, http.StatusNotFound, errors.New("Media task result was not found"))
		return
	}
	if managed, err := service.CanvasTaskOwnerManaged(c.Request.Context(), job.TokenId, job.UserId); err != nil || !managed {
		imageManagementError(c, http.StatusNotFound, errors.New("Media task result was not found"))
		return
	}
	serveAuthorizedMediaTaskResult(c, job, c.Param("artifact_key"))
}

// serveAuthorizedMediaTaskResult is shared by Canvas and dashboard reads.
// Callers establish grant or dashboard ownership before entering this function.
func serveAuthorizedMediaTaskResult(c *gin.Context, job model.AsyncMediaJob, artifact string) {
	canvasResponseHeaders(c)
	if job.Status != "succeeded" || job.ExpiresAt <= time.Now().Unix() || job.BillingStatus == "failed" || !taskArtifactKeyPattern.MatchString(artifact) {
		c.Status(http.StatusNotFound)
		return
	}
	task := &model.Task{TaskID: job.TaskId, UserId: job.UserId}
	if job.StorageStatus == "upstream" {
		if err := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id = ? AND status = ?", job.TaskId, job.UserId, model.TaskStatusSuccess).Take(task).Error; err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		for _, entry := range service.AsyncVideoUpstreamArtifacts(task, job) {
			if entry.Key == artifact {
				descriptor := &relaychannel.TaskContentRequest{URL: entry.URL, Method: c.Request.Method, Credentialless: true}
				if err := proxyTaskMediaContent(c, task, descriptor, len(task.PrivateData.UpstreamVideoArtifacts) > 0); err != nil && !c.Writer.Written() {
					writeTaskMediaProxyError(c, err)
				}
				return
			}
		}
	}
	if job.StorageStatus != "succeeded" {
		c.Status(http.StatusNotFound)
		return
	}
	var object model.MediaArtifactObject
	if err := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND artifact_key = ? AND user_id = ? AND token_id = ? AND status = ? AND expires_at > ?", job.TaskId, artifact, job.UserId, job.TokenId, "active", time.Now().Unix()).Take(&object).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	store := service.GetTaskArtifactStore()
	ref, err := store.Resolve(task, artifact)
	if err != nil || ref == nil {
		c.Status(http.StatusNotFound)
		return
	}
	if err := store.Serve(c, task, ref); err != nil && !c.Writer.Written() {
		c.Status(http.StatusNotFound)
	}
}

func MediaObjectContent(c *gin.Context) {
	var object model.MediaArtifactObject
	if err := model.DB.WithContext(c.Request.Context()).Where("object_id = ? AND status = ? AND expires_at > ?", c.Param("object_id"), "active", time.Now().Unix()).Take(&object).Error; err != nil || !service.VerifyMediaObjectAccess(object, c.Query("expires"), c.Query("access")) {
		AsyncImagePublicError(c, 404, "object_not_found", "Media object was not found")
		return
	}
	var token model.Token
	if err := model.DB.WithContext(c.Request.Context()).Where("id = ? AND user_id = ?", object.TokenId, object.UserId).Take(&token).Error; err != nil || validateMediaToken(c.Request.Context(), token, c.ClientIP()) != nil {
		AsyncImagePublicError(c, 404, "object_not_found", "Media object was not found")
		return
	}
	var job model.AsyncMediaJob
	if err := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id = ? AND token_id = ? AND storage_status = ?", object.TaskId, object.UserId, object.TokenId, "succeeded").Take(&job).Error; err != nil {
		AsyncImagePublicError(c, 404, "object_not_found", "Media object was not found")
		return
	}
	store := service.GetTaskArtifactStore()
	task := &model.Task{TaskID: object.TaskId, UserId: object.UserId}
	ref, err := store.Resolve(task, object.ArtifactKey)
	if err != nil || ref == nil {
		AsyncImagePublicError(c, 404, "object_not_found", "Media object was not found")
		return
	}
	if err := store.Serve(c, task, ref); err != nil && !c.Writer.Written() {
		AsyncImagePublicError(c, 404, "object_not_found", "Media object was not found")
	}
}

func GetMediaConfiguration(c *gin.Context) {
	cfg, err := service.GetMediaRuntimeConfig(c.Request.Context())
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	imageManagementData(c, cfg)
}

func UpdateMediaConfiguration(c *gin.Context) {
	defaults := service.DefaultMediaRuntimeConfig()
	input := struct {
		service.MediaRuntimeConfig
		Revision     *int64 `json:"revision"`
		PollInterval *int   `json:"poll_interval_seconds"`
	}{MediaRuntimeConfig: service.MediaRuntimeConfig{PollTimeout: defaults.PollTimeout, ReconciliationTimeout: defaults.ReconciliationTimeout, ReconciliationPollInterval: defaults.ReconciliationPollInterval}}
	if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &input); err != nil {
		imageManagementError(c, 400, err)
		return
	}
	if input.Revision == nil {
		imageManagementError(c, http.StatusPreconditionRequired, errors.New("Configuration revision is required. Reload it before saving"))
		return
	}
	cfg := input.MediaRuntimeConfig
	if input.PollInterval == nil {
		current, err := service.GetMediaRuntimeConfig(c.Request.Context())
		if err != nil {
			imageManagementError(c, http.StatusServiceUnavailable, err)
			return
		}
		cfg.PollInterval = current.PollInterval
	} else {
		cfg.PollInterval = *input.PollInterval
	}
	if err := service.SaveMediaRuntimeConfig(c.Request.Context(), cfg, *input.Revision); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, model.ErrOptionRevisionConflict) {
			status = http.StatusConflict
		}
		imageManagementError(c, status, err)
		return
	}
	cfg.Revision = *input.Revision + 1
	imageManagementData(c, cfg)
}

type videoTaskViewJob struct {
	model.AsyncMediaJob
	FailedAt int64
}

func videoTaskFailureTime() clause.Expr {
	eventTime := model.DB.Model(&model.AsyncMediaEvent{}).Select("MAX(created_at)").
		Where("task_id = async_media_jobs.task_id AND attempt_generation = async_media_jobs.attempt_generation").
		Where("event_type = ? AND status = ? AND created_at >= async_media_jobs.created_at", "failed", "failed")
	return gorm.Expr("CASE WHEN async_media_jobs.status = 'failed' AND async_media_jobs.created_at > 0 THEN COALESCE((?), 0) ELSE 0 END", eventTime)
}

func videoTaskViewJobs(ctx context.Context) *gorm.DB {
	return model.DB.WithContext(ctx).Model(&model.AsyncMediaJob{}).
		Select("async_media_jobs.*, (?) AS failed_at", videoTaskFailureTime())
}

const audioTaskAction = "generate_audio"

func audioTaskStatusExpression() clause.Expr {
	return gorm.Expr(`CASE
		WHEN status IN ('NOT_START', 'SUBMITTED', 'QUEUED') THEN 'queued'
		WHEN status = 'IN_PROGRESS' THEN 'invoking'
		WHEN status = 'SUCCESS' THEN 'succeeded'
		WHEN status = 'UNKNOWN' THEN 'execution_unknown'
		ELSE 'failed' END`)
}

func audioTaskBillingStatusExpression() clause.Expr {
	return gorm.Expr(`CASE
		WHEN status = 'SUCCESS' THEN 'settled'
		WHEN status = 'FAILURE' AND quota = 0 THEN 'refunded'
		WHEN status = 'FAILURE' THEN 'failed'
		WHEN status = 'UNKNOWN' THEN 'unknown'
		ELSE 'reserved' END`)
}

func audioTaskModelExpression() string {
	switch common.MainDatabaseType() {
	case common.DatabaseTypeMySQL:
		return "LOWER(COALESCE(JSON_UNQUOTE(JSON_EXTRACT(properties, '$.origin_model_name')), JSON_UNQUOTE(JSON_EXTRACT(data, '$.model')), ''))"
	case common.DatabaseTypePostgreSQL:
		return "LOWER(COALESCE(properties->>'origin_model_name', data->>'model', ''))"
	default:
		return "LOWER(COALESCE(json_extract(properties, '$.origin_model_name'), json_extract(data, '$.model'), ''))"
	}
}

func audioTaskTokenExpression() string {
	switch common.MainDatabaseType() {
	case common.DatabaseTypeMySQL:
		return "JSON_UNQUOTE(JSON_EXTRACT(private_data, '$.token_id'))"
	case common.DatabaseTypePostgreSQL:
		return "private_data->>'token_id'"
	default:
		return "json_extract(private_data, '$.token_id')"
	}
}

func audioTaskModel(task model.Task) string {
	if modelName := strings.TrimSpace(task.Properties.OriginModelName); modelName != "" {
		return modelName
	}
	var payload struct {
		Model string `json:"model"`
	}
	if task.GetData(&payload) == nil {
		return strings.TrimSpace(payload.Model)
	}
	return ""
}

func audioTaskView(c *gin.Context, task model.Task, admin, detail bool) (gin.H, []gin.H, error) {
	createdAt := task.CreatedAt
	if createdAt == 0 {
		createdAt = task.SubmitTime
	}
	status := "failed"
	progress := 100
	switch task.Status {
	case model.TaskStatusNotStart, model.TaskStatusSubmitted, model.TaskStatusQueued:
		status, progress = "queued", 0
	case model.TaskStatusInProgress:
		status, progress = "invoking", 10
	case model.TaskStatusSuccess:
		status = "succeeded"
	case model.TaskStatusUnknown:
		status = "execution_unknown"
	}
	modelName := audioTaskModel(task)
	tokenID := task.PrivateData.TokenId
	view := gin.H{
		"id": task.TaskID, "task_id": task.TaskID, "media_type": "audio",
		"platform": string(task.Platform), "provider": string(task.Platform),
		"protocol": "openai_audio", "model": modelName, "request_type": task.Action,
		"status": status, "stage": mediaStage(status), "progress": progress,
		"billing_status": audioTaskBillingStatus(task), "storage_status": "upstream",
		"quota": task.Quota, "cost": float64(task.Quota) / common.QuotaPerUnit,
		"group": task.Group, "api_key_id": tokenID, "api_key_name": "",
		"image_count": 0, "result_count": 0, "created_at": createdAt,
		"started_at": task.StartTime, "finished_at": task.FinishTime, "expires_at": 0,
		"next_attempt_at": 0, "retry_count": 0, "storage_retry_count": 0,
		"error_message": "", "error_code": "", "prompt_summary": "",
		"requested_size": "", "actual_size": "", "aspect_ratio": "",
		"can_resume": false, "can_terminate": false, "storage_providers": []string{},
	}
	if admin {
		view["user_id"], view["channel_id"] = task.UserId, task.ChannelId
		var user model.User
		if err := model.DB.WithContext(c.Request.Context()).Select("username,display_name").Where("id = ?", task.UserId).Take(&user).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
		view["user_name"] = user.DisplayName
		if user.DisplayName == "" {
			view["user_name"] = user.Username
		}
		var channel model.Channel
		if err := model.DB.WithContext(c.Request.Context()).Select("name").Where("id = ?", task.ChannelId).Take(&channel).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
		view["channel_name"] = channel.Name
		view["upstream_task_id"] = task.PrivateData.UpstreamTaskID
	}
	if tokenID > 0 {
		var token model.Token
		if err := model.DB.WithContext(c.Request.Context()).Select("name").Where("id = ? AND user_id = ?", tokenID, task.UserId).Take(&token).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
		view["api_key_name"] = token.Name
	}
	if task.Status == model.TaskStatusFailure {
		view["error_message"] = service.PublicTaskFailureReason(&task)
	}
	if task.FinishTime > 0 {
		view["duration_ms"] = max(0, task.FinishTime-createdAt) * 1000
	}
	if detail && admin {
		view["billing_channel_id"] = task.BillingChannelID()
	}
	results := make([]gin.H, 0, 1)
	if task.Status != model.TaskStatusSuccess {
		return view, results, nil
	}
	artifacts, err := projectTaskArtifacts(&task)
	if err != nil {
		return nil, nil, err
	}
	for index, artifact := range artifacts {
		artifactType := artifact.Type
		if artifactType == "file" {
			artifactType = "audio"
		}
		contentURL, err := service.BuildTaskArtifactContentURL(task.TaskID, artifact.Key)
		if err != nil {
			return nil, nil, err
		}
		results = append(results, gin.H{
			"id": task.ID, "image_index": index, "key": artifact.Key,
			"type": artifactType, "url": contentURL, "view_url": contentURL,
			"content_type": artifact.MimeType, "width": 0, "height": 0,
			"byte_size": 0, "checksum": "", "expires_at": 0,
		})
	}
	view["result_count"] = len(results)
	return view, results, nil
}

func audioTaskBillingStatus(task model.Task) string {
	switch task.Status {
	case model.TaskStatusSuccess:
		return "settled"
	case model.TaskStatusFailure:
		if task.Quota == 0 {
			return "refunded"
		}
		return "failed"
	case model.TaskStatusUnknown:
		return "unknown"
	default:
		return "reserved"
	}
}

func (job videoTaskViewJob) view(c *gin.Context, admin, detail bool) (gin.H, []gin.H, error) {
	view, results, err := videoJobView(c, job.AsyncMediaJob, admin, detail)
	if err == nil && view["finished_at"] == int64(0) && job.FailedAt > 0 {
		view["finished_at"] = job.FailedAt
		view["duration_ms"] = (job.FailedAt - job.CreatedAt) * 1000
	}
	return view, results, err
}

func GetMediaTask(c *gin.Context, admin bool) {
	if strings.HasPrefix(c.Param("task_id"), "asyncimg_") {
		GetImageTask(c, admin)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	audioQuery := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND action = ?", c.Param("task_id"), audioTaskAction)
	if !admin {
		audioQuery = audioQuery.Where("user_id = ?", c.GetInt("id"))
	}
	var audioTask model.Task
	if err := audioQuery.Take(&audioTask).Error; err == nil {
		view, results, err := audioTaskView(c, audioTask, admin, true)
		if err != nil {
			imageManagementError(c, http.StatusServiceUnavailable, err)
			return
		}
		imageManagementData(c, gin.H{"task": view, "results": results, "events": []model.AsyncMediaEvent{}})
		return
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		imageManagementError(c, http.StatusServiceUnavailable, err)
		return
	}
	query := videoTaskViewJobs(c.Request.Context()).Where("task_id = ?", c.Param("task_id"))
	if !admin {
		query = query.Where("user_id = ?", c.GetInt("id"))
	}
	var job videoTaskViewJob
	if err := query.Take(&job).Error; err != nil {
		imageManagementError(c, 404, errors.New("Media task was not found"))
		return
	}
	if _, err := service.CanvasTaskOwnerManaged(c.Request.Context(), job.TokenId, job.UserId); err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, service.ErrCanvasAuthorization) || errors.Is(err, model.ErrCanvasBillingOwner) {
			status = http.StatusNotFound
		}
		imageManagementError(c, status, errors.New("Media task is unavailable"))
		return
	}
	view, results, err := job.view(c, admin, true)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	// Complete request parameters and caller-owned signed reference URLs remain
	// owner/admin detail data. Management lists project specifications only.
	if details := videoJobRequestDetails(job.AsyncMediaJob); details != nil {
		projectVideoRequestSpecifications(view, details)
		if len(details.ReferenceMedia) > 0 {
			view["reference_media"] = details.ReferenceMedia
		}
		view["request_parameters"] = details.RequestParameters
		if prompt, ok := details.RequestParameters["prompt"].(string); ok {
			view["prompt_summary"] = service.SanitizeAsyncImageText(prompt, 512)
		}
	}
	events, err := videoTaskAudit(c, job.AsyncMediaJob, view, admin)
	if err != nil {
		imageManagementError(c, http.StatusServiceUnavailable, err)
		return
	}
	attachVideoRefundCosts(c.Request.Context(), []model.AsyncMediaJob{job.AsyncMediaJob}, map[string]gin.H{job.TaskId: view})
	imageManagementData(c, gin.H{"task": view, "results": results, "events": events})
}

// videoJobRequestDetails uses the already-loaded encrypted request, without
// additional database reads or inferring missing historical request settings.
func videoJobRequestDetails(job model.AsyncMediaJob) *service.AsyncVideoRequestDetails {
	if job.ExpiresAt <= time.Now().Unix() || len(job.RequestCipher) == 0 {
		return nil
	}
	plain, err := service.DecryptImagePayload(job.RequestCipher, "media-request:"+job.TaskId)
	if err != nil {
		return nil
	}
	var request service.AsyncVideoRequest
	if common.Unmarshal(plain, &request) != nil {
		return nil
	}
	return service.PublicVideoRoutingBody(request).RequestDetails()
}

func projectVideoRequestSpecifications(view gin.H, details *service.AsyncVideoRequestDetails) {
	if view["model"] == "" {
		modelName, _ := details.RequestParameters["model"].(string)
		view["model"] = strings.TrimSpace(modelName)
	}
	if details.RequestedSeconds != nil {
		view["requested_seconds"] = *details.RequestedSeconds
	}
	if details.RequestedResolution != "" {
		view["requested_resolution"] = details.RequestedResolution
	}
}

// videoTaskAudit projects only persisted milestones. In particular, a native
// receipt is acceptance, not proof that generation succeeded, and an old task
// without a dispatch record must not acquire a fictitious account attempt.
func videoTaskAudit(c *gin.Context, job model.AsyncMediaJob, view gin.H, admin bool) ([]model.AsyncMediaEvent, error) {
	events, err := model.ListAsyncMediaEvents(c.Request.Context(), job.TaskId)
	if err != nil {
		return nil, err
	}
	if !admin {
		for i := range events {
			events[i].Message = ""
		}
		return events, nil
	}
	view["reconciliation_status"] = view["billing_status"]
	switch view["billing_status"] {
	case "unknown":
		view["reconciliation_status"] = "upstream_unconfirmed"
	case "not_billable":
		view["reconciliation_status"] = "not_charged"
	case "failed":
		view["reconciliation_status"] = "billing_failed"
	}
	attempts := make([]gin.H, 0)
	positions := make(map[int64]int)
	channelIDs := make([]int, 0)
	completeHistory := false
	for _, event := range events {
		if event.EventType == "accepted" {
			completeHistory = true
		}
		position, exists := positions[event.AttemptGeneration]
		if event.EventType == "attempt_started" || event.EventType == "dispatched" {
			if !exists {
				position = len(attempts)
				positions[event.AttemptGeneration] = position
				attempts = append(attempts, gin.H{"channel_name": "", "channel_id": event.ChannelId, "key_index": nil, "started_at": event.CreatedAt, "finished_at": int64(0), "dispatched": false, "reference_mode": "", "error_code": 0, "status": "selected"})
				channelIDs = append(channelIDs, event.ChannelId)
			}
		} else if !exists {
			continue
		}
		attempt := attempts[position]
		switch event.EventType {
		case "dispatched":
			attempt["dispatched"], attempt["reference_mode"] = true, event.ReferenceMode
			attempt["key_index"] = event.KeyIndex
			attempt["status"] = "processing"
		case "submitted":
			if attempt["finished_at"] == int64(0) {
				attempt["status"] = "accepted"
			}
		case "upstream_succeeded":
			attempt["status"], attempt["finished_at"], attempt["error_code"] = "succeeded", event.CreatedAt, 0
		case "upstream_failed":
			attempt["status"], attempt["finished_at"] = "failed", event.CreatedAt
		case "execution_unknown", "billing_unknown", "expired":
			if attempt["status"] != "succeeded" && attempt["status"] != "failed" {
				attempt["status"], attempt["finished_at"] = "execution_unknown", event.CreatedAt
			}
		case "failed":
			if attempt["finished_at"] == int64(0) {
				status := "failed"
				if view["billing_status"] == "unknown" {
					status = "execution_unknown"
				}
				attempt["status"], attempt["finished_at"] = status, event.CreatedAt
			}
		}
	}
	if len(channelIDs) > 0 {
		var native model.Task
		if err := model.DB.WithContext(c.Request.Context()).Select("private_data", "attempt_generation", "fail_reason").Where("task_id = ? AND user_id = ?", job.TaskId, job.UserId).Take(&native).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		for _, previous := range native.PrivateData.VideoAttempts {
			if position, exists := positions[previous.Generation]; exists && admin {
				attempts[position]["media_retry_decision"] = previous.Decision
			}
			if position, exists := positions[previous.Generation]; exists && strings.TrimSpace(previous.Reason) != "" {
				attempts[position]["error_message"] = service.VideoTaskFailureReason(previous.Reason)
			}
		}
		if position, exists := positions[job.AttemptGeneration]; exists {
			attempt := attempts[position]
			if attempt["status"] == "failed" || attempt["status"] == "execution_unknown" {
				reason := job.ErrorMessage
				if native.AttemptGeneration == job.AttemptGeneration && strings.TrimSpace(native.FailReason) != "" {
					reason = native.FailReason
				}
				if strings.TrimSpace(reason) != "" {
					attempt["error_message"] = service.VideoTaskFailureReason(reason)
				}
			}
		}
		var channels []model.Channel
		if err := model.DB.WithContext(c.Request.Context()).Select("id", "name").Where("id IN ?", channelIDs).Find(&channels).Error; err != nil {
			return nil, err
		}
		names := make(map[int]string, len(channels))
		for _, channel := range channels {
			names[channel.Id] = channel.Name
		}
		for _, attempt := range attempts {
			attempt["channel_name"] = names[attempt["channel_id"].(int)]
			delete(attempt, "channel_id")
		}
	}
	view["attempt_history"], view["attempt_history_unavailable"] = attempts, !completeHistory
	return events, nil
}

func ManageMediaTask(c *gin.Context, admin bool, action string) {
	if strings.HasPrefix(c.Param("task_id"), "asyncimg_") {
		if admin {
			ManageImageTask(c, action)
			return
		}
		if action != "resume" {
			imageManagementError(c, 403, errors.New("Permission denied"))
			return
		}
		var task model.AsyncImageTask
		if err := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id = ?", c.Param("task_id"), c.GetInt("id")).Take(&task).Error; err != nil {
			imageManagementError(c, 404, errors.New("Image task was not found"))
			return
		}
		if _, err := service.CanvasImageTaskManaged(c.Request.Context(), task); err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, service.ErrCanvasAuthorization) || errors.Is(err, model.ErrCanvasBillingOwner) {
				status = http.StatusNotFound
			}
			imageManagementError(c, status, errors.New("Image task is unavailable"))
			return
		}
		if task.ErrorCode == "billing_quota_uncertain" {
			imageManagementError(c, http.StatusConflict, errors.New("Quota reservation reconciliation by an administrator is required before resuming billing"))
			return
		}
		if err := model.ResumeAsyncImageTask(c.Request.Context(), task); err != nil {
			status := 503
			if errors.Is(err, model.ErrImageConflict) {
				status = 409
			}
			imageManagementError(c, status, err)
			return
		}
		imageManagementData(c, gin.H{"task_id": task.TaskId})
		return
	}
	if action == "terminate" && admin {
		var confirmation struct {
			UpstreamChecked bool `json:"confirm_upstream_checked"`
		}
		if common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &confirmation) != nil || !confirmation.UpstreamChecked {
			imageManagementError(c, http.StatusConflict, errors.New("Verify the upstream task before terminating local processing"))
			return
		}
		var job model.AsyncMediaJob
		if err := model.DB.WithContext(c.Request.Context()).Where("task_id = ?", c.Param("task_id")).Take(&job).Error; err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, gorm.ErrRecordNotFound) {
				status = http.StatusNotFound
			}
			imageManagementError(c, status, errors.New("Media task is unavailable"))
			return
		}
		if err := service.TerminateAsyncMediaTask(c.Request.Context(), job); err != nil {
			message := "Media task refund requires reconciliation; retry after checking its billing"
			if errors.Is(err, model.ErrImageConflict) {
				message = "Media task cannot be changed in its current phase"
			}
			imageManagementError(c, http.StatusConflict, errors.New(message))
			return
		}
		imageManagementData(c, gin.H{"task_id": job.TaskId})
		return
	}
	if action == "resume" && admin {
		var task model.Task
		err := model.DB.WithContext(c.Request.Context()).Where("task_id = ?", c.Param("task_id")).Take(&task).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			imageManagementError(c, http.StatusServiceUnavailable, errors.New("Media task is unavailable"))
			return
		}
		if err == nil && task.PrivateData.AsyncMedia && task.PrivateData.VideoReconciliation != nil && task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
			cfg, err := service.GetMediaRuntimeConfig(c.Request.Context())
			if err != nil {
				imageManagementError(c, http.StatusServiceUnavailable, errors.New("Media configuration is unavailable"))
				return
			}
			_, resumed, err := model.ResumeAsyncVideoReconciliation(c.Request.Context(), task.TaskID, task.UserId, int64(cfg.ReconciliationTimeout)*60)
			if err != nil {
				imageManagementError(c, http.StatusServiceUnavailable, errors.New("Media task could not resume polling"))
				return
			}
			if !resumed {
				imageManagementError(c, http.StatusConflict, errors.New("Media task no longer requires manual reconciliation"))
				return
			}
			imageManagementData(c, gin.H{"task_id": task.TaskID})
			return
		}
	}
	query := model.DB.WithContext(c.Request.Context()).Model(&model.AsyncMediaJob{}).Where("task_id = ?", c.Param("task_id"))
	if admin && action == "terminate" {
		query = query.Where("lease_expires_at <= ? OR (created_at > 0 AND created_at <= ?)", time.Now().Unix(), time.Now().Unix()-model.AsyncMediaMaxTaskAgeSeconds)
	} else {
		query = query.Where("lease_expires_at <= ?", time.Now().Unix())
	}
	if admin {
		var job model.AsyncMediaJob
		if err := query.Session(&gorm.Session{}).Take(&job).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			imageManagementError(c, http.StatusServiceUnavailable, errors.New("Media task is unavailable"))
			return
		}
		if job.HasPendingSubmissionReconciliation() {
			query = query.Where("id = ? AND status = ? AND dispatched_at = ? AND billing_status = ? AND lease_expires_at <= ?", job.ID, job.Status, job.DispatchedAt, job.BillingStatus, time.Now().Unix())
		} else if action == "terminate" {
			query = query.Where("expires_at > ? OR status IN ? OR created_at <= ? OR (status = ? AND (expires_at <= ? OR (reference_retry_count = ? AND reference_recovery_stage = ?)))", time.Now().Unix(), []string{"expired", "reconciling"}, time.Now().Unix()-model.AsyncMediaMaxTaskAgeSeconds, "execution_unknown", time.Now().Unix(), 1, "unknown")
		} else {
			query = query.Where("expires_at > ? OR (status = ? AND reference_retry_count = ? AND reference_recovery_stage = ?)", time.Now().Unix(), "execution_unknown", 1, "unknown")
		}
	} else {
		query = query.Where("expires_at > ?", time.Now().Unix())
	}
	if !admin {
		query = query.Where("user_id = ?", c.GetInt("id"))
		var job model.AsyncMediaJob
		if err := query.Session(&gorm.Session{}).Take(&job).Error; err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, gorm.ErrRecordNotFound) {
				status = http.StatusConflict
			}
			imageManagementError(c, status, errors.New("Media task cannot be changed in its current phase"))
			return
		}
		if _, err := service.CanvasTaskOwnerManaged(c.Request.Context(), job.TokenId, job.UserId); err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, service.ErrCanvasAuthorization) || errors.Is(err, model.ErrCanvasBillingOwner) {
				status = http.StatusNotFound
			}
			imageManagementError(c, status, errors.New("Media task is unavailable"))
			return
		}
	}
	updates := map[string]any{}
	switch action {
	case "resume":
		var task model.Task
		eligibleJob := query.Session(&gorm.Session{}).Select("user_id")
		if err := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id IN (?)", c.Param("task_id"), eligibleJob).Take(&task).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			imageManagementError(c, http.StatusServiceUnavailable, errors.New("Media task is unavailable"))
			return
		}
		if len(task.PrivateData.UpstreamVideoArtifacts) > 0 {
			imageManagementError(c, http.StatusConflict, errors.New("Upstream-delivered video follows the provider link lifetime"))
			return
		}
		query = query.Where("((status = ? AND storage_status = ?) OR (status = ? AND storage_status = ?))", "submitted", "failed", "succeeded", "upstream").
			Where("attempt_generation = ? AND EXISTS (SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id AND tasks.status = ?)", task.AttemptGeneration, model.TaskStatusSuccess)
		updates["status"], updates["storage_status"] = "submitted", "failed"
		updates["next_attempt_at"], updates["storage_retries"], updates["error_message"] = 0, 0, ""
	case "terminate":
		var job model.AsyncMediaJob
		if err := query.Session(&gorm.Session{}).Take(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				imageManagementError(c, http.StatusConflict, errors.New("Media task cannot be changed in its current phase"))
			} else {
				imageManagementError(c, http.StatusServiceUnavailable, err)
			}
			return
		}
		if job.Status == "failed" && (job.ReferenceRecoveryStage == "age_limit_unknown" || job.ReferenceRecoveryStage == "policy_stopped_unknown") {
			if !admin {
				imageManagementError(c, http.StatusForbidden, errors.New("Permission denied"))
				return
			}
			var confirmation struct {
				UpstreamChecked bool `json:"confirm_upstream_checked"`
			}
			if common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &confirmation) != nil || !confirmation.UpstreamChecked {
				imageManagementError(c, http.StatusConflict, errors.New("Verify the upstream task before terminating local processing"))
				return
			}
			if err := service.ReconcileTerminatedAsyncMediaReservation(c.Request.Context(), job); err != nil {
				imageManagementError(c, http.StatusConflict, errors.New("Media task reservation requires reconciliation"))
				return
			}
			imageManagementData(c, gin.H{"task_id": job.TaskId})
			return
		}
		if admin && job.Status != "reconciling" && !job.HasPendingSubmissionReconciliation() && (job.Status == "expired" || job.CreatedAt > 0 && job.CreatedAt <= time.Now().Unix()-model.AsyncMediaMaxTaskAgeSeconds) {
			if err := service.TerminateExpiredAsyncMediaJob(c.Request.Context(), job); err != nil {
				status := http.StatusServiceUnavailable
				if errors.Is(err, model.ErrImageConflict) || errors.Is(err, model.ErrTaskAttemptConflict) {
					status = http.StatusConflict
				}
				imageManagementError(c, status, errors.New("Media task cannot be changed in its current phase"))
				return
			}
			imageManagementData(c, gin.H{"task_id": job.TaskId})
			return
		}
		if job.Status == "execution_unknown" || job.Status == "reconciling" {
			if !admin {
				imageManagementError(c, http.StatusForbidden, errors.New("Permission denied"))
				return
			}
			var confirmation struct {
				UpstreamChecked bool `json:"confirm_upstream_checked"`
			}
			if err := common.DecodeJson(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20), &confirmation); err != nil || !confirmation.UpstreamChecked {
				imageManagementError(c, http.StatusConflict, errors.New("Verify the upstream task before terminating local processing"))
				return
			}
			// Unknown submission does not prove whether upstream billing occurred.
			reason := "Terminated by administrator after upstream verification"
			if detail := service.VideoTaskFailureNotice(job.ErrorMessage).Detail; detail != "" {
				reason += "\n" + detail
			}
			updates["error_message"] = service.VideoTaskFailureReason(reason)
			var task model.Task
			taskErr := model.DB.WithContext(c.Request.Context()).Where("task_id = ? AND user_id = ?", job.TaskId, job.UserId).Take(&task).Error
			if taskErr != nil && !errors.Is(taskErr, gorm.ErrRecordNotFound) {
				imageManagementError(c, http.StatusServiceUnavailable, errors.New("Media task is unavailable"))
				return
			}
			if taskErr == nil {
				if job.Status == "reconciling" && task.PrivateData.VideoReconciliation != nil {
					if detail := service.VideoTaskFailureNotice(videoReconciliationFailureReason(job, task)).Detail; detail != "" {
						updates["error_message"] = service.VideoTaskFailureReason("Terminated by administrator after upstream verification\n" + detail)
					}
				}
				job.ErrorMessage = updates["error_message"].(string)
				if err := service.ReconcileTerminatedAsyncMediaReservation(c.Request.Context(), job); err != nil {
					imageManagementError(c, http.StatusConflict, errors.New("Media task reservation requires reconciliation"))
					return
				}
				if err := model.DB.WithContext(c.Request.Context()).First(&task, task.ID).Error; err != nil {
					common.SysError("media input retirement: " + err.Error())
				} else if err := service.RetireMediaInputObjects(c.Request.Context(), &task); err != nil {
					common.SysError("media input retirement: " + err.Error())
				}
				imageManagementData(c, gin.H{"task_id": job.TaskId})
				return
			}
			query = query.Where("status = ? AND NOT EXISTS (SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id)", "execution_unknown")
		} else {
			query = query.Where("status = ? AND dispatched_at = 0 AND attempt_generation = 0", "queued")
			updates["billing_status"] = "not_billable"
		}
		updates["status"], updates["request_cipher"] = "failed", service.RetainTerminalAsyncVideoRequestDetails(job)
		updates["lease_token"], updates["lease_expires_at"], updates["next_attempt_at"] = "", 0, 0
	default:
		imageManagementError(c, 400, errors.New("Invalid media task operation"))
		return
	}
	eventType := "terminated"
	if action == "resume" {
		eventType = "resume_requested"
	}
	if err := model.ChangeAsyncMediaJob(query, updates, eventType); err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, model.ErrImageConflict) || errors.Is(err, gorm.ErrRecordNotFound) {
			status = http.StatusConflict
		}
		imageManagementError(c, status, errors.New("Media task cannot be changed in its current phase"))
		return
	}
	imageManagementData(c, gin.H{"task_id": c.Param("task_id")})
}

func GetMediaTaskPlatforms(c *gin.Context) {
	platforms, err := service.ConfiguredMediaTaskPlatforms(c.Request.Context())
	if err != nil {
		imageManagementError(c, http.StatusServiceUnavailable, err)
		return
	}
	imageManagementData(c, platforms)
}

func ListMediaTasks(c *gin.Context, admin bool) {
	page, pageErr := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, sizeErr := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if pageErr != nil || sizeErr != nil || page < 1 || page > math.MaxInt32/100 || size < 1 || size > 100 {
		imageManagementError(c, 400, errors.New("Invalid media task pagination"))
		return
	}
	images, err := imageTaskListQuery(c, admin)
	if err != nil {
		imageManagementError(c, 400, err)
		return
	}
	videos := model.DB.WithContext(c.Request.Context()).Model(&model.AsyncMediaJob{})
	audios := model.DB.WithContext(c.Request.Context()).Model(&model.Task{}).Where("action = ?", audioTaskAction)
	if !admin {
		userID := c.GetInt("id")
		videos = videos.Where("user_id = ?", userID)
		audios = audios.Where("user_id = ?", userID)
		ownerSubject := model.DB.WithContext(c.Request.Context()).Model(&model.User{}).
			Select("COALESCE(canvas_subject, '')").Where("id = ?", userID)
		previousAccounts := model.DB.WithContext(c.Request.Context()).Model(&model.CanvasGrant{}).
			Select("token_id").Where("user_id = ?", userID).Where("subject NOT IN (?)", ownerSubject)
		videos = videos.Where("token_id NOT IN (?)", previousAccounts)
	}
	mediaType := c.Query("media_type")
	if mediaType != "" && mediaType != "image" && mediaType != "video" && mediaType != "audio" {
		imageManagementError(c, 400, errors.New("Invalid media type"))
		return
	}
	if mediaType == "image" {
		videos = videos.Where("1 = 0")
		audios = audios.Where("1 = 0")
	}
	if mediaType == "video" {
		images = images.Where("1 = 0")
		audios = audios.Where("1 = 0")
	}
	if mediaType == "audio" {
		images = images.Where("1 = 0")
		videos = videos.Where("1 = 0")
	}
	for key, column := range map[string]string{"task_id": "task_id", "group": "group", "api_key_id": "token_id", "user_id": "user_id", "channel_id": "channel_id", "provider": "provider"} {
		if value := c.Query(key); value != "" {
			videos = videos.Where(clause.Eq{Column: column, Value: value})
			if key == "api_key_id" {
				audios = audios.Where(audioTaskTokenExpression()+" = ?", value)
			} else if key != "provider" {
				audios = audios.Where(clause.Eq{Column: column, Value: value})
			}
		}
	}
	if provider := c.Query("provider"); provider != "" {
		images = images.Where("provider = ? OR (provider IS NULL OR provider = '') AND platform = ?", provider, provider)
	}
	if platform := c.Query("platform"); platform != "" {
		videos = videos.Where("provider = ?", platform)
		audios = audios.Where("platform = ?", platform)
	}
	if protocol := c.Query("protocol"); protocol != "" && protocol != "openai_video" {
		videos = videos.Where("1 = 0")
	}
	if protocol := c.Query("protocol"); protocol != "" && protocol != "openai_audio" {
		audios = audios.Where("1 = 0")
	}
	if kind := c.Query("request_type"); kind != "" {
		if kind == "video" {
			images = images.Where("1 = 0")
			audios = audios.Where("1 = 0")
		} else if kind == audioTaskAction {
			images = images.Where("1 = 0")
			videos = videos.Where("1 = 0")
		} else if kind == "text_to_video" {
			videos = videos.Where("NOT EXISTS(SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id AND tasks.action <> ?)", kind)
			audios = audios.Where("1 = 0")
		} else if kind == "image_to_video" || kind == "remix" || kind == "extend" || kind == "video_to_video" {
			videos = videos.Where("EXISTS(SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id AND tasks.action = ?)", kind)
			audios = audios.Where("1 = 0")
		} else {
			videos = videos.Where("1 = 0")
			audios = audios.Where("1 = 0")
		}
	}
	if storage := c.Query("storage_provider"); storage != "" && storage != "local" {
		videos = videos.Where("1 = 0")
		audios = audios.Where("1 = 0")
	}
	// Use the same execution outcome for filtering, statistics and task details;
	// file retention is represented separately by result_expired.
	now := time.Now().Unix()
	videoStatus := gorm.Expr(`CASE
		WHEN status = 'failed' THEN 'failed'
		WHEN EXISTS(SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id
			AND tasks.user_id = async_media_jobs.user_id AND tasks.status = 'FAILURE') THEN 'failed'
		WHEN status = 'succeeded' AND storage_status = 'pending' AND expires_at > ? AND EXISTS(SELECT 1 FROM tasks
			WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id
			AND tasks.status = 'SUCCESS') THEN 'upstream_succeeded'
		WHEN status = 'succeeded' OR (status = 'expired' AND EXISTS(SELECT 1 FROM tasks
			WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id
			AND tasks.status = 'SUCCESS')) THEN 'succeeded'
		WHEN status = 'reconciling' AND provider = 'drama' AND EXISTS(SELECT 1 FROM tasks
			WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id
			AND tasks.status IN ('NOT_START','SUBMITTED','QUEUED')) THEN 'queued'
		WHEN status = 'reconciling' AND EXISTS(SELECT 1 FROM tasks
			WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id
			AND tasks.status NOT IN ('SUCCESS','FAILURE')) THEN 'invoking'
		WHEN expires_at <= ? THEN 'expired'
		WHEN storage_status = 'succeeded' AND NOT EXISTS(SELECT 1 FROM media_artifact_objects
			WHERE media_artifact_objects.task_id = async_media_jobs.task_id
			AND media_artifact_objects.user_id = async_media_jobs.user_id
			AND media_artifact_objects.status = 'active' AND media_artifact_objects.expires_at > ?) THEN 'expired'
		WHEN storage_status = 'pending' AND EXISTS(SELECT 1 FROM tasks
			WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id
			AND tasks.status = 'SUCCESS') THEN 'upstream_succeeded'
		WHEN status = 'execution_unknown' THEN 'failed'
		WHEN storage_status = 'failed' THEN 'storage_failed'
		WHEN storage_status IN ('ready','saving') THEN 'uploading'
		WHEN provider = 'drama' AND status IN ('submitting','submitted','reconciling') AND storage_status = 'pending'
			AND EXISTS(SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id
				AND tasks.user_id = async_media_jobs.user_id
				AND tasks.status IN ('NOT_START','SUBMITTED','QUEUED')) THEN 'queued'
		WHEN status IN ('submitting','submitted','reconciling') THEN 'invoking'
		ELSE status END`, now, now, now)
	videoBillingStatus := gorm.Expr(`CASE
		WHEN status = 'failed' AND COALESCE(reference_recovery_stage, '') LIKE 'age!_limit!_%' ESCAPE '!' THEN billing_status
		WHEN billing_status = 'failed' THEN billing_status
		WHEN EXISTS(SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id
			AND tasks.user_id = async_media_jobs.user_id AND tasks.status = 'SUCCESS') THEN 'settled'
		WHEN EXISTS(SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id
			AND tasks.user_id = async_media_jobs.user_id AND tasks.status = 'FAILURE' AND tasks.quota = 0) THEN 'refunded'
		WHEN EXISTS(SELECT 1 FROM tasks WHERE tasks.task_id = async_media_jobs.task_id
			AND tasks.user_id = async_media_jobs.user_id AND tasks.status = 'FAILURE') THEN 'failed'
		ELSE billing_status END`)
	audioStatus := audioTaskStatusExpression()
	audioBillingStatus := audioTaskBillingStatusExpression()
	if status := c.Query("status"); status != "" {
		videos = videos.Where("(?) = ?", videoStatus, status)
		audios = audios.Where("(?) = ?", audioStatus, status)
	}
	if billingStatus := c.Query("billing_status"); billingStatus != "" {
		videos = videos.Where("(?) = ?", videoBillingStatus, billingStatus)
		audios = audios.Where("(?) = ?", audioBillingStatus, billingStatus)
	}
	if pattern := mediaTaskSearchPattern(c.Query("model")); pattern != "" {
		videos = videos.Where("LOWER(model) LIKE ? ESCAPE '!'", pattern)
		audios = audios.Where(audioTaskModelExpression()+" LIKE ? ESCAPE '!'", pattern)
	}
	if pattern := mediaTaskSearchPattern(c.Query("q")); pattern != "" {
		matches := model.DB.WithContext(c.Request.Context()).Where("LOWER(task_id) LIKE ? ESCAPE '!' OR LOWER(model) LIKE ? ESCAPE '!'", pattern, pattern)
		if admin {
			channels := model.DB.WithContext(c.Request.Context()).Model(&model.Channel{}).Select("id").Where("LOWER(name) LIKE ? ESCAPE '!'", pattern)
			matches = matches.Or("channel_id IN (?)", channels)
		}
		videos = videos.Where(matches)
		audioMatches := model.DB.WithContext(c.Request.Context()).Where("LOWER(task_id) LIKE ? ESCAPE '!' OR "+audioTaskModelExpression()+" LIKE ? ESCAPE '!'", pattern, pattern)
		if admin {
			channels := model.DB.WithContext(c.Request.Context()).Model(&model.Channel{}).Select("id").Where("LOWER(name) LIKE ? ESCAPE '!'", pattern)
			audioMatches = audioMatches.Or("channel_id IN (?)", channels)
		}
		audios = audios.Where(audioMatches)
	}
	location, err := time.LoadLocation(c.DefaultQuery("timezone", "UTC"))
	if err != nil {
		imageManagementError(c, 400, err)
		return
	}
	start, end := c.Query("start_date"), c.Query("end_date")
	if start == "" && end == "" {
		start = time.Now().In(location).Format("2006-01-02")
		end = start
	}
	for _, boundary := range []struct {
		value string
		end   bool
	}{{start, false}, {end, true}} {
		if boundary.value == "" {
			continue
		}
		date, err := time.ParseInLocation("2006-01-02", boundary.value, location)
		if err != nil {
			imageManagementError(c, 400, err)
			return
		}
		if boundary.end {
			videos = videos.Where("created_at < ?", date.AddDate(0, 0, 1).Unix())
			audios = audios.Where("COALESCE(NULLIF(created_at, 0), submit_time) < ?", date.AddDate(0, 0, 1).Unix())
		} else {
			videos = videos.Where("created_at >= ?", date.Unix())
			audios = audios.Where("COALESCE(NULLIF(created_at, 0), submit_time) >= ?", date.Unix())
		}
	}
	if stage := c.Query("stage"); stage != "" {
		states := map[string][]string{"queued": {"queued"}, "generating": {"invoking"}, "saving": {"upstream_succeeded", "uploading", "billing_pending", "storage_failed", "billing_failed"}, "completed": {"succeeded"}, "failed": {"failed", "expired", "execution_unknown"}}
		selected, ok := states[stage]
		if !ok {
			imageManagementError(c, 400, errors.New("Invalid media phase"))
			return
		}
		images = images.Where("status IN ?", selected)
		videos = videos.Where("(?) IN ?", videoStatus, selected)
		audios = audios.Where("(?) IN ?", audioStatus, selected)
	}
	videoProjection := "task_id, created_at, (?) AS status, COALESCE((SELECT quota FROM tasks WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id LIMIT 1), quota) AS quota, (?) AS billing_status, 0 AS image_count, COALESCE(NULLIF((SELECT finish_time FROM tasks WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id LIMIT 1), 0), (?)) AS finished_at, CASE WHEN provider = 'drama' THEN COALESCE((SELECT updated_at FROM tasks WHERE tasks.task_id = async_media_jobs.task_id AND tasks.user_id = async_media_jobs.user_id LIMIT 1), created_at) ELSE created_at END AS updated_at, 'video' AS media_type"
	audioProjection := "task_id, COALESCE(NULLIF(created_at, 0), submit_time) AS created_at, (?) AS status, quota, (?) AS billing_status, 0 AS image_count, finish_time AS finished_at, updated_at, 'audio' AS media_type"
	union := model.DB.Raw("? UNION ALL ? UNION ALL ?", images.Select("task_id, created_at, status, quota, billing_status, image_count, finished_at, updated_at, 'image' AS media_type"), videos.Select(videoProjection, videoStatus, videoBillingStatus, videoTaskFailureTime()), audios.Select(audioProjection, audioStatus, audioBillingStatus))
	query := model.DB.WithContext(c.Request.Context()).Table("(?) AS media_tasks", union)
	sortBy := c.DefaultQuery("sort_by", "created_at")
	if !slices.Contains([]string{"created_at", "finished_at", "updated_at", "status", "quota", "image_count"}, sortBy) {
		imageManagementError(c, 400, errors.New("Invalid media task sorting"))
		return
	}
	direction := strings.ToUpper(c.DefaultQuery("sort_order", "desc"))
	if direction != "ASC" && direction != "DESC" {
		imageManagementError(c, 400, errors.New("Invalid media task sorting"))
		return
	}
	var rows []struct {
		TaskId    string
		MediaType string
	}
	if err := query.Session(&gorm.Session{}).Select("task_id,media_type").Order(sortBy + " " + direction).Order("task_id DESC").Offset((page - 1) * size).Limit(size).Scan(&rows).Error; err != nil {
		imageManagementError(c, 503, err)
		return
	}
	imageIDs, videoIDs, audioIDs := make([]string, 0), make([]string, 0), make([]string, 0)
	for _, row := range rows {
		if row.MediaType == "image" {
			imageIDs = append(imageIDs, row.TaskId)
		} else if row.MediaType == "video" {
			videoIDs = append(videoIDs, row.TaskId)
		} else {
			audioIDs = append(audioIDs, row.TaskId)
		}
	}
	var imageTasks []model.AsyncImageTask
	if len(imageIDs) > 0 {
		if err := model.DB.WithContext(c.Request.Context()).Where("task_id IN ?", imageIDs).Find(&imageTasks).Error; err != nil {
			imageManagementError(c, 503, err)
			return
		}
	}
	items, err := imageTasksToDTO(c.Request.Context(), imageTasks, admin, false)
	if err != nil {
		imageManagementError(c, 503, err)
		return
	}
	byID := make(map[string]gin.H)
	for _, item := range items {
		item["media_type"] = "image"
		item["stage"] = mediaStage(item["status"].(string))
		byID[item["task_id"].(string)] = item
	}
	var videoJobs []videoTaskViewJob
	if len(videoIDs) > 0 {
		if err := videoTaskViewJobs(c.Request.Context()).Where("task_id IN ?", videoIDs).Find(&videoJobs).Error; err != nil {
			imageManagementError(c, 503, err)
			return
		}
	}
	jobs := make([]model.AsyncMediaJob, 0, len(videoJobs))
	for _, job := range videoJobs {
		view, _, err := job.view(c, admin, false)
		if err != nil {
			imageManagementError(c, 503, err)
			return
		}
		if details := videoJobRequestDetails(job.AsyncMediaJob); details != nil {
			projectVideoRequestSpecifications(view, details)
		}
		byID[job.TaskId] = view
		jobs = append(jobs, job.AsyncMediaJob)
	}
	attachVideoRefundCosts(c.Request.Context(), jobs, byID)
	if len(audioIDs) > 0 {
		var audioTasks []model.Task
		if err := model.DB.WithContext(c.Request.Context()).Where("task_id IN ? AND action = ?", audioIDs, audioTaskAction).Find(&audioTasks).Error; err != nil {
			imageManagementError(c, 503, err)
			return
		}
		for _, task := range audioTasks {
			view, _, err := audioTaskView(c, task, admin, false)
			if err != nil {
				imageManagementError(c, 503, err)
				return
			}
			byID[task.TaskID] = view
		}
	}
	ordered := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		ordered = append(ordered, byID[row.TaskId])
	}
	var stats struct {
		Total             int64    `json:"total"`
		Queued            int64    `json:"queued"`
		Processing        int64    `json:"processing"`
		Succeeded         int64    `json:"succeeded"`
		Failed            int64    `json:"failed"`
		Quota             int64    `json:"quota"`
		SucceededQuota    int64    `json:"-"`
		SucceededCost     float64  `json:"succeeded_cost"`
		ImageCount        int64    `json:"image_count"`
		AverageDurationMS *float64 `json:"average_duration_ms"`
	}
	if err := query.Session(&gorm.Session{}).Select("COUNT(*) AS total, COALESCE(SUM(CASE WHEN status = 'queued' THEN 1 ELSE 0 END),0) AS queued, COALESCE(SUM(CASE WHEN status IN ('invoking','uploading','upstream_succeeded','billing_pending') THEN 1 ELSE 0 END),0) AS processing, COALESCE(SUM(CASE WHEN status = 'succeeded' THEN 1 ELSE 0 END),0) AS succeeded, COALESCE(SUM(CASE WHEN status IN ('failed','expired','execution_unknown','storage_failed','billing_failed') THEN 1 ELSE 0 END),0) AS failed, COALESCE(SUM(CASE WHEN billing_status IN ('succeeded','reserved','settled') THEN quota ELSE 0 END),0) AS quota, COALESCE(SUM(CASE WHEN status = 'succeeded' AND billing_status IN ('succeeded','not_billable','settled') THEN quota ELSE 0 END),0) AS succeeded_quota, COALESCE(SUM(image_count),0) AS image_count, AVG(CASE WHEN status = 'succeeded' AND finished_at > 0 THEN CASE WHEN finished_at > created_at THEN (finished_at-created_at)*1000 ELSE 0 END ELSE NULL END) AS average_duration_ms").Scan(&stats).Error; err != nil {
		imageManagementError(c, 503, err)
		return
	}
	stats.SucceededCost = float64(stats.SucceededQuota) / common.QuotaPerUnit
	total := stats.Total
	imageManagementData(c, gin.H{"items": ordered, "total": total, "pages": (total + int64(size) - 1) / int64(size), "stats": stats, "page": page, "page_size": size})
}
