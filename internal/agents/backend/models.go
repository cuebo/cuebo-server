package backend

import (
	"context"
	"fmt"
	"strings"
)

type Model struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Provider  string `json:"provider,omitempty"`
	IsDefault bool   `json:"isDefault,omitempty"`
}
type ModelCatalog struct {
	Models       []Model `json:"models"`
	DefaultModel string  `json:"defaultModel,omitempty"`
}
type ModelProvider interface {
	Models(context.Context) (ModelCatalog, error)
}

func (c *Codex) Models(ctx context.Context) (ModelCatalog, error) {
	result := ModelCatalog{Models: []Model{}}
	rpc, err := startRPC(c.Config.Command, c.Config.Workspace, "app-server")
	if err != nil {
		return result, err
	}
	defer rpc.Close()
	if err = rpc.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "cuebo_server", "version": "0.4.2"}, "capabilities": map[string]bool{"experimentalApi": true}}, nil); err != nil {
		return result, err
	}
	if err = rpc.notify("initialized", map[string]any{}); err != nil {
		return result, err
	}
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{"limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var response struct {
			Data []struct {
				ID      string `json:"id"`
				Model   string `json:"model"`
				Name    string `json:"displayName"`
				Hidden  bool   `json:"hidden"`
				Default bool   `json:"isDefault"`
			} `json:"data"`
			Next *string `json:"nextCursor"`
		}
		if err = rpc.call(ctx, "model/list", params, &response); err != nil {
			return result, err
		}
		for _, model := range response.Data {
			if model.Hidden {
				continue
			}
			id := model.Model
			if id == "" {
				id = model.ID
			}
			if id == "" {
				continue
			}
			name := model.Name
			if name == "" {
				name = id
			}
			result.Models = append(result.Models, Model{ID: id, Name: name, Provider: "Codex", IsDefault: model.Default})
			if model.Default {
				result.DefaultModel = id
			}
		}
		if response.Next == nil || *response.Next == "" {
			break
		}
		if *response.Next == cursor {
			return result, fmt.Errorf("Codex repeated a model catalog cursor")
		}
		cursor = *response.Next
	}
	if c.Config.Model != "" {
		result.DefaultModel = c.Config.Model
	}
	return result, nil
}
func (o *OpenCode) Models(ctx context.Context) (ModelCatalog, error) {
	result := ModelCatalog{Models: []Model{}}
	if err := o.ensureManaged(ctx); err != nil {
		return result, err
	}
	var response struct {
		Data []struct {
			ID         string `json:"id"`
			ModelID    string `json:"modelID"`
			ProviderID string `json:"providerID"`
			Name       string `json:"name"`
			Enabled    bool   `json:"enabled"`
		} `json:"data"`
	}
	if err := o.call(ctx, "GET", "/api/model", nil, &response); err != nil {
		return result, err
	}
	for _, model := range response.Data {
		if !model.Enabled {
			continue
		}
		id := model.ID
		if id == "" {
			id = model.ModelID
		}
		if id == "" || model.ProviderID == "" {
			continue
		}
		result.Models = append(result.Models, Model{ID: model.ProviderID + "/" + id, Name: model.Name, Provider: model.ProviderID})
	}
	result.DefaultModel = o.Config.Model
	if result.DefaultModel == "" {
		var response struct {
			Data *struct {
				ID         string `json:"id"`
				ProviderID string `json:"providerID"`
			} `json:"data"`
		}
		if o.call(ctx, "GET", "/api/model/default", nil, &response) == nil && response.Data != nil {
			result.DefaultModel = response.Data.ProviderID + "/" + response.Data.ID
		}
	}
	for i := range result.Models {
		result.Models[i].IsDefault = result.Models[i].ID == result.DefaultModel
	}
	return result, nil
}
func splitOpenCodeModel(value string) (map[string]string, error) {
	provider, model, ok := strings.Cut(value, "/")
	if !ok || provider == "" || model == "" {
		return nil, fmt.Errorf("OpenCode model must be provider/model")
	}
	return map[string]string{"providerID": provider, "id": model}, nil
}
