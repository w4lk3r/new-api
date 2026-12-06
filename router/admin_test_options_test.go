package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminTestOptionsRequiresAdminAndReturnsOnlyRoutingMetadata(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}))
	for _, user := range []model.User{
		{Id: 91001, Username: "catalog-root", AffCode: "catalogroot", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Group: "default", Quota: 100},
		{Id: 91002, Username: "catalog-user", AffCode: "cataloguser", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default", Quota: 100},
	} {
		require.NoError(t, model.DB.Create(&user).Error)
	}
	for _, token := range []model.Token{
		{UserId: 91001, Key: "catalogroot", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true},
		{UserId: 91002, Key: "cataloguser", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true},
		{UserId: 91001, Key: "cataloglimited", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true, ModelLimitsEnabled: true, ModelLimits: "deepseek-test,claude-3-7-sonnet"},
		{UserId: 91001, Key: "catalogdisabled", Status: common.TokenStatusDisabled, ExpiredTime: -1, UnlimitedQuota: true},
	} {
		require.NoError(t, model.DB.Create(&token).Error)
	}
	mapping := `{"o3-pro":"chat-alias","chat-alias":"gpt-4o","responses-alias":"o3-pro-only"}`
	difyMapping := `{"chat-alias":"o3-pro","cycle":"loop","loop":"cycle","bad-target":"o3-pro@effort:typo","bad-origin@effort:typo":"o3-pro","valid-target":"o3-pro@effort:high"}`
	passthrough := `{"pass_through_body_enabled":true}`
	global := model_setting.GetGlobalSettings()
	oldPolicy := global.ChatCompletionsToResponsesPolicy
	t.Cleanup(func() { global.ChatCompletionsToResponsesPolicy = oldPolicy })
	global.ChatCompletionsToResponsesPolicy = model_setting.ChatCompletionsToResponsesPolicy{
		Enabled: true, ChannelTypes: []int{constant.ChannelTypeDify}, ModelPatterns: []string{"^forced-responses$"},
	}
	for _, channel := range []model.Channel{
		{Id: 91001, Name: "test provider", Type: 1, Status: common.ChannelStatusEnabled, Group: "admin", Models: "deepseek-test,deepseek-other,claude-3-7-sonnet@thinking:on,o3-pro,responses-alias", ModelMapping: &mapping, Key: "upstream-secret"},
		{Id: 91005, Name: "chatflow", Type: constant.ChannelTypeDify, Status: common.ChannelStatusEnabled, Group: "admin", Models: "chat-alias,bad-target,bad-origin@effort:typo,valid-target,cycle,deepseek-search,forced-responses", ModelMapping: &difyMapping},
		{Id: 91006, Name: "unconverted chatflow", Type: constant.ChannelTypeDify, Status: common.ChannelStatusEnabled, Group: "admin", Models: "chat-alias", ModelMapping: &difyMapping, Setting: &passthrough},
		{Id: 91004, Name: "responses only", Type: constant.ChannelTypeCodex, Status: common.ChannelStatusEnabled, Group: "admin", Models: "codex-only"},
		{Id: 91003, Name: "task only", Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Group: "admin", Models: "deepseek-test"},
		{Id: 91002, Name: "disabled provider", Type: 1, Status: common.ChannelStatusManuallyDisabled, Group: "default", Models: "disabled-model", Key: "disabled-secret"},
	} {
		require.NoError(t, model.DB.Create(&channel).Error)
	}
	engine := gin.New()
	SetRelayRouter(engine)
	for _, test := range []struct {
		name   string
		key    string
		status int
		admin  bool
		models []string
	}{
		{name: "missing token", status: http.StatusUnauthorized},
		{name: "disabled token", key: "catalogdisabled", status: http.StatusUnauthorized},
		{name: "ordinary user", key: "cataloguser", status: http.StatusOK},
		{name: "root", key: "catalogroot", status: http.StatusOK, admin: true, models: []string{"deepseek-test", "deepseek-other", "claude-3-7-sonnet@thinking:on", "o3-pro"}},
		{name: "limited root token", key: "cataloglimited", status: http.StatusOK, admin: true, models: []string{"deepseek-test", "claude-3-7-sonnet@thinking:on"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/v1/admin/test-options", nil)
			if test.key != "" {
				request.Header.Set("Authorization", "Bearer sk-"+test.key)
			}
			engine.ServeHTTP(recorder, request)
			require.Equal(t, test.status, recorder.Code, recorder.Body.String())
			assert.NotContains(t, recorder.Body.String(), "upstream-secret")
			assert.NotContains(t, recorder.Body.String(), "disabled-secret")
			if test.status != http.StatusOK {
				return
			}
			var response struct {
				Success bool `json:"success"`
				Data    struct {
					IsAdmin  bool `json:"is_admin"`
					Channels []struct {
						ID     int      `json:"id"`
						Models []string `json:"models"`
					} `json:"channels"`
				} `json:"data"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.True(t, response.Success)
			assert.Equal(t, test.admin, response.Data.IsAdmin)
			assert.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
			if !test.admin {
				assert.Empty(t, response.Data.Channels)
				return
			}
			want := map[int][]string{91001: test.models}
			if test.key == "catalogroot" {
				want[91005] = []string{"chat-alias", "valid-target"}
			}
			require.Len(t, response.Data.Channels, len(want))
			for _, channel := range response.Data.Channels {
				assert.Equal(t, want[channel.ID], channel.Models)
				delete(want, channel.ID)
			}
			assert.Empty(t, want)
		})
	}
}
