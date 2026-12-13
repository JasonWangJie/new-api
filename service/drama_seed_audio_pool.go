package service

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

var ErrDramaSeedAudioPoolUnavailable = errors.New("No enabled channel is available in the Seed Audio pool")

func dramaSeedAudioEligibleChannels(ctx context.Context, group string) ([]model.Channel, error) {
	var ids []int
	if err := model.DB.WithContext(ctx).Model(&model.Ability{}).
		Where(map[string]any{"group": group, "model": constant.DramaSeedAudioModel, "enabled": true}).
		Pluck("channel_id", &ids).Error; err != nil || len(ids) == 0 {
		return nil, err
	}
	var channels []model.Channel
	if err := model.DB.WithContext(ctx).Where("id IN ? AND status = ? AND type = ?",
		ids, common.ChannelStatusEnabled, constant.ChannelTypeTaskPlugin).Order("id").Find(&channels).Error; err != nil {
		return nil, err
	}
	return slices.DeleteFunc(channels, func(channel model.Channel) bool {
		if channel.GetSetting().TaskPluginKey != "drama" {
			return true
		}
		upstream, err := ResolveImageChannelUpstreamModel(channel, constant.DramaSeedAudioModel)
		return err != nil || upstream != constant.DramaSeedAudioModel
	}), nil
}

// ApplyDramaSeedAudioPool chooses the first usable group and an eligible
// weighted channel before distribution. Previous upstream attempts keep
// their original channel through the idempotency reservation instead.
func ApplyDramaSeedAudioPool(c *gin.Context) error {
	ctx := c.Request.Context()
	group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	groups := []string{group}
	if group == "auto" {
		groups = GetRequestAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup))
	}
	if len(groups) == 0 {
		return nil
	}
	keys := make([]string, len(groups))
	for i, candidateGroup := range groups {
		policy := model.ImageGroupPolicy{Group: candidateGroup, Platform: "mixed", PoolMode: "model"}
		keys[i] = MediaPoolBindingKey(policy, constant.DramaSeedAudioModel, "", "audio")
	}
	var pools []model.ImageChannelPool
	if err := model.DB.WithContext(ctx).Where("binding_key IN ? AND channel_id >= 0", keys).Find(&pools).Error; err != nil || len(pools) == 0 {
		return err
	}
	byBinding := make(map[string]map[int]model.ImageChannelPool)
	for _, row := range pools {
		if byBinding[row.BindingKey] == nil {
			byBinding[row.BindingKey] = make(map[int]model.ImageChannelPool)
		}
		byBinding[row.BindingKey][row.ChannelId] = row
	}

	constraints := GetChannelConstraints(c)
	filters := append(slices.Clone(constraints.Filters), dto.ChannelFilter{Kind: dto.FilterRequestPath, RequestPath: c.Request.URL.Path})
	existingPin, pinned, _ := constraints.ResolvedPin()
	for i, candidateGroup := range groups {
		binding, hasPool := byBinding[keys[i]]
		channels, err := dramaSeedAudioEligibleChannels(ctx, candidateGroup)
		if err != nil {
			return err
		}
		var candidateIDs, weights []int
		for index := range channels {
			channel := &channels[index]
			row, member := binding[channel.Id]
			if (hasPool && !member) || (pinned && channel.Id != existingPin.ChannelId) {
				continue
			}
			if eligible, _ := model.ChannelSatisfiesFilters(channel, constant.DramaSeedAudioModel, filters); !eligible {
				continue
			}
			weight := channel.GetWeight()
			if hasPool {
				weight = row.Priority
			}
			candidateIDs = append(candidateIDs, channel.Id)
			weights = append(weights, weight)
		}
		if len(candidateIDs) == 0 {
			continue
		}
		index := PickMediaChannelByWeight(weights, rand.Float64())
		if index < 0 {
			continue
		}
		if group == "auto" {
			common.SetContextKey(c, constant.ContextKeyAutoGroup, candidateGroup)
			common.SetContextKey(c, constant.ContextKeyUsingGroup, candidateGroup)
		}
		constraints.AddPin(dto.ChannelPin{ChannelId: candidateIDs[index], Source: "audio_pool", Rank: 20, RetryMode: dto.PinRetrySingleAttempt})
		return nil
	}
	return ErrDramaSeedAudioPoolUnavailable
}
