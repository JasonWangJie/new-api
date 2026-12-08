package relay

import (
	"errors"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type syncImageDelivery struct {
	indices []int
	links   []string
	objects []model.ImageStorageObject
}

func prepareSyncImageDelivery(c *gin.Context, info *relaycommon.RelayInfo, body []byte, cfg service.ImageRuntimeConfig) (syncImageDelivery, error) {
	data := gjson.GetBytes(body, "data")
	upstreamError := gjson.GetBytes(body, "error")
	var delivery syncImageDelivery
	if !data.IsArray() || upstreamError.Exists() && upstreamError.Type != gjson.Null {
		return delivery, nil
	}
	items := data.Array()
	urls := make([]string, 0, len(items))
	hasInline := false
	for index, item := range items {
		hasInline = hasInline || item.Get("b64_json").String() != ""
		raw := item.Get("url")
		if raw.Type == gjson.String && strings.TrimSpace(raw.Str) != "" {
			delivery.indices = append(delivery.indices, index)
			urls = append(urls, strings.TrimSpace(raw.Str))
		}
	}
	if len(urls) == 0 {
		return delivery, nil
	}
	if len(items) > dto.MaxImageN {
		return delivery, errors.New("upstream image response exceeded its result limit")
	}
	ctx := c.Request.Context()
	if info.ChannelOtherSettings.PreferUpstreamAsyncResult {
		reason := "Upstream result does not provide eligible media links"
		if !hasInline && len(urls) == len(items) {
			var err error
			delivery.links, err = resolveAsyncImageResultURLs(ctx, urls, nil, info, upstreamAsyncImageTemplateContext(info, ""), false)
			if err != nil {
				reason = err.Error()
			}
		}
		if len(delivery.links) > 0 {
			c.Set("sync_image_result_source", "upstream")
			return delivery, nil
		}
		c.Set("sync_image_result_delivery_fallback", reason)
		logger.LogWarn(c, "Synchronous image delivery switched to site storage: "+reason)
	}
	var err error
	delivery.objects, err = service.StoreSyncImageResults(ctx, info.UserId, info.TokenId, urls, cfg)
	if err != nil {
		return delivery, errors.New("generated images could not be saved to site storage")
	}
	c.Set("sync_image_result_source", "local")
	return delivery, nil
}

func (delivery syncImageDelivery) response(c *gin.Context, body []byte, cfg service.ImageRuntimeConfig) ([]byte, error) {
	if len(delivery.objects) > 0 {
		var err error
		delivery.links, err = service.PublishSyncImageResults(c.Request.Context(), delivery.objects, cfg.ResultRetentionDays)
		if err != nil {
			return nil, errors.New("generated image links could not be issued")
		}
	}
	for index, link := range delivery.links {
		path := "data." + strconv.Itoa(delivery.indices[index]) + ".url"
		if gjson.GetBytes(body, path).Str == link {
			continue
		}
		var err error
		body, err = sjson.SetBytes(body, path, link)
		if err != nil {
			return nil, errors.New("image result URL could not be written")
		}
		c.Set("sync_image_result_rewritten", true)
	}
	return body, nil
}
