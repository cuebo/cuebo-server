package agents

import (
	"fmt"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"strings"
	"unicode"
)

const modelSelectionURI = "https://github.com/cuebo/cuebo-server/extensions/model-selection/v1"

func messageModel(message *a2a.Message) (string, error) {
	if message.Metadata == nil {
		return "", nil
	}
	raw, ok := message.Metadata[modelSelectionURI]
	if !ok {
		return "", nil
	}
	selection, ok := raw.(map[string]any)
	if !ok {
		return "", a2a.ErrInvalidParams
	}
	model, ok := selection["model"].(string)
	if !ok || model == "" || len(model) > 512 || strings.IndexFunc(model, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("invalid remote model selection: %w", a2a.ErrInvalidParams)
	}
	return model, nil
}
