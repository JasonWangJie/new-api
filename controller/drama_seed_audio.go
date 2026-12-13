package controller

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// PrepareDramaSeedAudioSubmission sits between native decoding and distribution.
// Existing tasks can be replayed even when the original channel is offline.
func PrepareDramaSeedAudioSubmission(c *gin.Context) {
	keys := c.Request.Header.Values("Idempotency-Key")
	if len(keys) != 1 || len(keys[0]) > 128 || !utf8.ValidString(keys[0]) || strings.TrimSpace(keys[0]) == "" {
		AsyncImagePublicError(c, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key must contain 1 to 128 bytes")
		c.Abort()
		return
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		AsyncImagePublicError(c, http.StatusBadRequest, "invalid_request", "Audio request body is unavailable")
		c.Abort()
		return
	}
	body, err := storage.Bytes()
	if err != nil {
		AsyncImagePublicError(c, http.StatusBadRequest, "invalid_request", "Audio request body is unavailable")
		c.Abort()
		return
	}

	// Leave time to finish the local persistence barrier before the lease can
	// be taken over by a retry after a process failure.
	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	userID := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	identity := service.ImageIdentityHash("drama-seed-audio", strconv.Itoa(userID), strconv.Itoa(tokenID), keys[0])
	record, err := model.ClaimTaskPluginSubmission(ctx, identity, service.ImageIdentityHash(string(body)), common.GetUUID())
	if err != nil {
		switch {
		case errors.Is(err, model.ErrTaskPluginSubmissionConflict):
			AsyncImagePublicError(c, http.StatusConflict, "idempotency_conflict", err.Error())
		case errors.Is(err, model.ErrTaskPluginSubmissionBusy):
			c.Header("Retry-After", "1")
			AsyncImagePublicError(c, http.StatusServiceUnavailable, "submission_in_progress", err.Error())
		default:
			AsyncImagePublicError(c, http.StatusServiceUnavailable, "database_unavailable", "Audio submission is unavailable")
		}
		c.Abort()
		return
	}
	defer func() {
		releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelRelease()
		if releaseErr := record.Release(releaseCtx); releaseErr != nil {
			common.SysError("release audio submission lease: " + releaseErr.Error())
		}
	}()
	c.Set(constant.DramaSeedAudioSubmissionContextKey, record)

	tasks, err := model.GetByTaskIdsForPlatforms(userID, []constant.TaskPlatform{"drama"}, []string{record.TaskID})
	if err != nil {
		AsyncImagePublicError(c, http.StatusServiceUnavailable, "database_unavailable", "Audio task lookup is unavailable")
		c.Abort()
		return
	}
	if len(tasks) != 0 {
		c.Header("X-Idempotency-Replayed", "true")
		presentTaskSubmission(c, &taskSubmissionOutcome{Task: tasks[0], RelayInfo: &relaycommon.RelayInfo{OriginModelName: constant.DramaSeedAudioModel}})
		c.Abort()
		return
	}
	if record.ChannelID > 0 {
		service.GetChannelConstraints(c).AddFilter(dto.ChannelFilter{Kind: dto.FilterChannelID, ChannelID: record.ChannelID})
	} else if err := service.ApplyDramaSeedAudioPool(c); err != nil {
		if errors.Is(err, service.ErrDramaSeedAudioPoolUnavailable) {
			AsyncImagePublicError(c, http.StatusServiceUnavailable, "audio_pool_unavailable", err.Error())
		} else {
			AsyncImagePublicError(c, http.StatusServiceUnavailable, "database_unavailable", "Audio channel routing is unavailable")
		}
		c.Abort()
		return
	}
	c.Next()
}
