package helper

import (
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelMappedHelperResponsesCompactUsesBaseModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(nil)
	info := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeResponsesCompact,
		OriginModelName: "gpt-5.5",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-5.5",
		},
	}
	request := &dto.OpenAIResponsesRequest{Model: "gpt-5.5"}

	require.NoError(t, ModelMappedHelper(ctx, info, request))
	assert.False(t, info.IsModelMapped)
	assert.Equal(t, "gpt-5.5", info.OriginModelName)
	assert.Equal(t, "gpt-5.5", info.UpstreamModelName)
	assert.Equal(t, "gpt-5.5", request.Model)
}

func TestModelMappedHelperResponsesCompactAppliesModelMapping(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(nil)
	ctx.Set("model_mapping", `{"gpt-5.5":"gpt-5.5-upstream"}`)
	info := &relaycommon.RelayInfo{
		RelayMode:       relayconstant.RelayModeResponsesCompact,
		OriginModelName: "gpt-5.5",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-5.5",
		},
	}
	request := &dto.OpenAIResponsesRequest{Model: "gpt-5.5"}

	require.NoError(t, ModelMappedHelper(ctx, info, request))
	assert.True(t, info.IsModelMapped)
	assert.Equal(t, "gpt-5.5", info.OriginModelName)
	assert.Equal(t, "gpt-5.5-upstream", info.UpstreamModelName)
	assert.Equal(t, "gpt-5.5-upstream", request.Model)
}
