package service

import (
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

func ConfiguredTaskVideoFilter(c *gin.Context) dto.ChannelFilter {
	filter := dto.ChannelFilter{Kind: dto.FilterTaskVideoCapability}
	value, exists := c.Get(jsplugin.ContextKeyProtocolRequest)
	request, valid := value.(jsplugin.ProtocolRequestContext)
	if !exists || !valid || request.Protocol != "openai_video" {
		return filter
	}
	requestBody, _ := c.Get("task_request")
	if requestBody == nil {
		requestBody = request.RequestBody
	}
	if requestBody == nil {
		if envelope, ok := request.Body.(map[string]any); ok && envelope["kind"] == string(jsplugin.BodyJSON) {
			requestBody = envelope["value"]
		}
	}
	filter.TaskVideoValidator = func(settings kitdto.ChannelSettings, upstream string) bool {
		config, err := model.ResolveTaskVideoModelConfig(settings, upstream)
		if err != nil {
			return false
		}
		if config.PresetModel != "" && config.BillingMode == "" {
			// Older source-declared models retain their existing capability
			// behavior without inventing a profile or billing unit.
			return true
		}
		plugin, found := jsplugin.DefaultRegistry.Get(settings.TaskPluginKey)
		if !found {
			return false
		}
		selected := jsplugin.WithTaskVideoModels(plugin, map[string]kitdto.TaskVideoModelConfig{upstream: config})
		profile, exists := selected.Meta.VideoProfileForModel(upstream)
		if !exists {
			return false
		}
		validationRequest := requestBody
		if selectedRequest, exists := c.Get("task_request"); exists {
			validationRequest = selectedRequest
		}
		body, ok := validationRequest.(map[string]any)
		if !ok {
			return false
		}
		_, err = VideoRequestAction(profile, request.Operation, body, request.Files, settings.TaskPluginKey, upstream)
		return err == nil
	}
	return filter
}

func ChannelTaskVideoPlugin(plugin *jsplugin.LoadedPlugin, channel *model.Channel, publicModel string) (*jsplugin.LoadedPlugin, error) {
	if plugin == nil || !kitdto.ChannelConfiguredTaskVideoPlugin(plugin.Meta.Key) {
		return plugin, nil
	}
	upstream, config, err := channel.TaskVideoModelConfig(publicModel)
	if err != nil {
		return nil, err
	}
	return jsplugin.WithTaskVideoModels(plugin, map[string]kitdto.TaskVideoModelConfig{upstream: config, publicModel: config}), nil
}

// FrozenTaskVideoBinding resolves an accepted request using its encrypted channel
// snapshot even if that model was subsequently removed from live discovery.
func FrozenTaskVideoBinding(channel *model.Channel, publicModel string) (jsplugin.ProtocolBinding, error) {
	generation := jsplugin.DefaultRegistry.Generation()
	key := channel.GetSetting().TaskPluginKey
	if generation == nil || !kitdto.ChannelConfiguredTaskVideoPlugin(key) {
		return jsplugin.ProtocolBinding{}, errors.New("configured video plugin is unavailable")
	}
	plugin, found := generation.Get(key)
	if !found {
		return jsplugin.ProtocolBinding{}, fmt.Errorf("video plugin %s is unavailable", key)
	}
	selected, err := ChannelTaskVideoPlugin(plugin, channel, publicModel)
	if err != nil {
		return jsplugin.ProtocolBinding{}, err
	}
	frozen, err := generation.RebuildWithPlugins([]*jsplugin.LoadedPlugin{selected})
	if err != nil {
		return jsplugin.ProtocolBinding{}, err
	}
	binding, found := frozen.LookupEndpoint("POST", "/v1/videos", publicModel)
	if !found {
		return jsplugin.ProtocolBinding{}, fmt.Errorf("saved video model binding is unavailable")
	}
	return binding, nil
}
