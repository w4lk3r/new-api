package helper

import (
	"errors"
	"fmt"

	rootcommon "github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
)

func ModelMappedHelper(c *gin.Context, info *relaycommon.RelayInfo, request dto.Request) error {
	if info.ChannelMeta == nil {
		info.ChannelMeta = &relaycommon.ChannelMeta{}
	}

	// map model name
	modelMapping := c.GetString("model_mapping")
	if modelMapping != "" && modelMapping != "{}" {
		modelMap := make(map[string]string)
		err := rootcommon.Unmarshal([]byte(modelMapping), &modelMap)
		if err != nil {
			return fmt.Errorf("unmarshal_model_mapping_failed")
		}

		target, matched, err := ResolveRelayModelName(modelMap, info.OriginModelName)
		if err != nil {
			return err
		}
		if matched && target == info.OriginModelName {
			info.IsModelMapped = false
			return nil
		}
		if matched {
			info.IsModelMapped = true
		}
		if info.IsModelMapped {
			info.UpstreamModelName = target
		}
	}

	if request != nil {
		request.SetModelName(info.UpstreamModelName)
	}
	return nil
}

// ResolveRelayModelName follows the same aliases for relay requests and the
// admin test catalog, including reasoning suffix fallback and self mappings.
func ResolveRelayModelName(mapping map[string]string, origin string) (target string, matched bool, err error) {
	if len(mapping) == 0 {
		return origin, false, nil
	}
	visited := make(map[string]bool)
	for current := origin; ; {
		next := mapping[current]
		if next == "" {
			next = mapping[hostreasoning.BaseModelName(current)]
		}
		if next == "" {
			return current, current != origin, nil
		}
		if next == current {
			return current, true, nil
		}
		if visited[current] {
			return "", false, errors.New("model_mapping_contains_cycle")
		}
		visited[current] = true
		current = next
	}
}
