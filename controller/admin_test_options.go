package controller

import (
	"net/http"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relayhelper "github.com/QuantumNous/new-api/relay/helper"
	relaydto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
)

// GetAdminTestOptions exposes only routing labels, never upstream credentials.
// TokenAuth validates the same token/IP/group/quota rules as relay requests.
func GetAdminTestOptions(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	type testChannel struct {
		ID     int      `json:"id"`
		Name   string   `json:"name"`
		Groups []string `json:"groups"`
		Models []string `json:"models"`
	}
	channels := make([]testChannel, 0)
	user, err := model.GetUserCache(c.GetInt("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Unable to load test options"})
		return
	}
	allowed := user.Role >= common.RoleAdminUser &&
		authz.Can(user.Id, user.Role, authz.ChannelRead) &&
		authz.Can(user.Id, user.Role, authz.ChannelOperate)
	if !allowed {
		c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"is_admin": false, "channels": channels}})
		return
	}
	available, err := model.GetAllChannels(0, -1, false, true)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "Unable to load test options"})
		return
	}
	limits, _ := common.GetContextKey(c, constant.ContextKeyTokenModelLimit)
	modelLimits, _ := limits.(map[string]bool)
	const chatPath = "/v1/chat/completions"
	filters := []dto.ChannelFilter{
		{Kind: dto.FilterRequestPath, RequestPath: chatPath},
		{Kind: dto.FilterTaskPluginIdentity, RequestPath: chatPath},
	}
	for _, channel := range available {
		if channel.Status != common.ChannelStatusEnabled {
			continue
		}
		native := !constant.IsAdvancedCustomChannel(channel.Type) && channel.Type != constant.ChannelTypeTaskPlugin
		var mapping map[string]string
		if raw := channel.GetModelMapping(); native && raw != "" && raw != "{}" {
			if err := common.UnmarshalJsonStr(raw, &mapping); err != nil {
				continue
			}
		}
		var settings relaydto.ChannelSettings
		if native && channel.Setting != nil && *channel.Setting != "" {
			// Read-only catalog: do not repair malformed settings during a GET.
			_ = common.UnmarshalJsonStr(*channel.Setting, &settings)
		}
		passthrough := model_setting.GetGlobalSettings().PassThroughRequestEnabled || settings.PassThroughBodyEnabled
		models := make([]string, 0)
		for _, name := range channel.GetModels() {
			name = strings.TrimSpace(name)
			if name == "" || slices.Contains(models, name) {
				continue
			}
			if common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled) && !middleware.TokenModelLimitAllows(modelLimits, name) {
				continue
			}
			ok, _ := model.ChannelSatisfiesFilters(channel, name, filters)
			if !ok {
				continue
			}
			// Configured relay routes were checked above. Native channels must
			// serve chat themselves or support the effective Chat→Responses path.
			if native && !nativeChannelSupportsTestChat(channel, mapping, name, passthrough) {
				continue
			}
			models = append(models, name)
		}
		if len(models) > 0 {
			channels = append(channels, testChannel{ID: channel.Id, Name: channel.Name, Groups: channel.GetGroups(), Models: models})
		}
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"is_admin": true, "channels": channels}})
}

func nativeChannelSupportsTestChat(channel *model.Channel, mapping map[string]string, name string, passthrough bool) bool {
	target, _, err := relayhelper.ResolveRelayModelName(mapping, name)
	if err != nil {
		return false
	}
	if channel.Type == constant.ChannelTypeDify {
		// The chatflow app chooses the upstream model. Relay still parses
		// the aliases, and must convert the chat body to Dify's format.
		return !passthrough && target != constant.DeepSeekSearchModel && target != constant.DeepSeekFetchModel &&
			!service.ShouldChatCompletionsUseResponsesGlobal(channel.Id, channel.Type, name) &&
			relayhelper.ValidateRelayModelNames(name, target) == nil
	}
	if passthrough {
		target = name
	}
	endpoints := common.GetEndpointTypesByChannelType(channel.Type, target)
	return slices.Contains(endpoints, constant.EndpointTypeOpenAI) ||
		(slices.Contains(endpoints, constant.EndpointTypeOpenAIResponse) && !passthrough &&
			service.ShouldChatCompletionsUseResponsesGlobal(channel.Id, channel.Type, name))
}
