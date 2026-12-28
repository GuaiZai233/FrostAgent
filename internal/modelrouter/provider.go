package modelrouter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

func (s session) Chat(ctx context.Context, workload Workload, req core.ChatRequest, timeout time.Duration, emit func(string) error) (*core.ChatResponse, error) {
	target, err := s.snapshot.Resolve(workload, Scope(req.Route))
	if err != nil {
		return nil, err
	}
	if emit != nil && !target.streaming() {
		return nil, modelservice.ErrNoStream
	}
	apiKey, err := snapshotAPIKey(s.manager, s.snapshot, target)
	if err != nil {
		return nil, fmt.Errorf("读取 Endpoint %q 的 API Key 失败: %w", target.EndpointDisplayName, err)
	}
	if workload == WorkloadMemoryExtract || workload == WorkloadReflection {
		var limitErr error
		req, limitErr = limitMemoryChat(req, target.MaxInputTokens)
		if limitErr != nil {
			return nil, limitErr
		}
	}
	req.Model = target.UpstreamModel
	client := api.NewClient(target.BaseURL, apiKey, api.Format(target.APIFormat), timeout)
	client.EndpointID = target.EndpointID
	client.Stream = target.streaming()
	client.EmitText = emit
	client.Logger = s.manager.Log()
	module := req.UsageModule
	if module == "" {
		module = string(workload)
	}
	if module == string(WorkloadMedia) {
		module = string(WorkloadVision)
	}
	if !slices.Contains(tokenusage.Modules, module) {
		return nil, pluginlife.ErrOperation
	}
	client.ObserveUsage = s.manager.usageObserver(module)
	return client.Chat(ctx, req)
}

type UpstreamModelInfo struct {
	ID          string
	DisplayName string
}

func (m *Manager) listUpstreamModels(ctx context.Context, endpointID, owner string) ([]UpstreamModelInfo, error) {
	endpoint, _, apiKey, err := m.previewEndpointForOwner(ctx, endpointID, "", owner)
	if err != nil {
		return nil, err
	}
	fullURL, err := api.Format(endpoint.APIFormat).URL(endpoint.BaseURL, "models", "")
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, err
	}
	api.Format(endpoint.APIFormat).Authorize(request, apiKey)
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		if len(body) > 0 {
			return nil, fmt.Errorf("%s", string(body))
		}
		return nil, fmt.Errorf("%s", response.Status)
	}
	var payload struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName any    `json:"display_name"`
			Name        any    `json:"name"`
		} `json:"data"`
		Models []struct {
			Name        string `json:"name"`
			DisplayName any    `json:"displayName"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("解析模型列表失败: %w", err)
	}
	models := make([]UpstreamModelInfo, 0, len(payload.Data)+len(payload.Models))
	for _, item := range payload.Data {
		if id := strings.TrimSpace(item.ID); id != "" {
			models = append(models, UpstreamModelInfo{ID: id, DisplayName: upstreamDisplayName(id, item.DisplayName, item.Name)})
		}
	}
	for _, item := range payload.Models {
		if id := strings.TrimSpace(strings.TrimPrefix(item.Name, "models/")); id != "" {
			models = append(models, UpstreamModelInfo{ID: id, DisplayName: upstreamDisplayName(id, item.DisplayName)})
		}
	}
	sort.SliceStable(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, nil
}

// Ignore optional metadata in unexpected formats so it cannot break ID discovery.
// Keep an explicitly supplied name equal to the ID as a fallback.
func upstreamDisplayName(id string, candidates ...any) string {
	var fallback string
	for _, candidate := range candidates {
		name, _ := candidate.(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if name != id {
			return name
		}
		fallback = name
	}
	return fallback
}

func (m *Manager) testModel(ctx context.Context, modelID, endpointID, owner string) (string, time.Duration, error) {
	if owner == ActiveConfigurationOwner && endpointID == "" {
		return "", 0, fmt.Errorf("endpoint is required")
	}
	endpoint, model, key, err := m.previewEndpointForOwner(ctx, endpointID, modelID, owner)
	if err != nil {
		return "", 0, err
	}
	return m.testEndpoint(ctx, endpoint, model, key)
}

func (m *Manager) testEndpoint(ctx context.Context, endpoint Endpoint, model Model, apiKey string) (string, time.Duration, error) {
	client := api.NewClient(endpoint.BaseURL, apiKey, api.Format(endpoint.APIFormat), 0)
	client.EndpointID = endpoint.ID
	client.Stream = hasCapability(model.Capabilities, "stream")
	client.Logger = m.Log()
	started := time.Now()
	for _, capability := range model.Capabilities {
		if capability == "embedding" {
			result, err := client.Embed(ctx, core.EmbeddingRequest{Model: model.UpstreamModel, Input: []string{"Embedding connectivity test"}})
			if err != nil {
				return "", time.Since(started), err
			}
			if len(result.Vectors) == 0 {
				return "", time.Since(started), fmt.Errorf("upstream returned no embedding")
			}
			return fmt.Sprintf("Embedding 已返回 %d 维向量", len(result.Vectors[0])), time.Since(started), nil
		}
	}
	response, err := client.Chat(ctx, core.ChatRequest{
		Model: model.UpstreamModel,
		Messages: []core.ChatMessage{{
			Role:    core.RoleUser,
			Content: "Introduce yourself in one sentence.",
		}},
	})
	duration := time.Since(started)
	if err != nil {
		return "", duration, err
	}
	if content, ok := response.Message.Content.(string); ok {
		return content, duration, nil
	}
	body, _ := json.Marshal(response.Message.Content)
	return string(body), duration, nil
}

const ActiveConfigurationOwner = "\x00active"

func (m *Manager) previewEndpointForOwner(ctx context.Context, endpointID, modelID, owner string) (Endpoint, Model, string, error) {
	if m.db != nil {
		if err := lockSnapshot(ctx, m.db.ModelRouterMu.RLock, m.db.ModelRouterMu.TryRLock); err != nil {
			return Endpoint{}, Model{}, "", err
		}
		defer m.db.ModelRouterMu.RUnlock()
	}
	if err := lockSnapshot(ctx, m.mu.Lock, m.mu.TryLock); err != nil {
		return Endpoint{}, Model{}, "", err
	}
	defer m.mu.Unlock()
	if m.db != nil {
		if err := m.loadSQLContext(ctx); err != nil {
			return Endpoint{}, Model{}, "", err
		}
		if m.instanceID != "" {
			m.draft.Endpoints, m.draft.Models = m.active.Endpoints, m.active.Models
		}
	}
	cfg := m.draft
	if owner == ActiveConfigurationOwner {
		cfg = m.active
	} else if err := m.checkDraftOwner(owner); err != nil {
		return Endpoint{}, Model{}, "", err
	}
	var model Model
	var err error
	if modelID != "" {
		model, err = modelByID(cfg, modelID)
		if err != nil {
			return Endpoint{}, Model{}, "", err
		}
		if endpointID != "" && endpointID != model.EndpointID {
			return Endpoint{}, Model{}, "", fmt.Errorf("model does not belong to endpoint")
		}
		endpointID = model.EndpointID
	}
	endpoint, err := endpointByID(cfg, endpointID)
	if err != nil {
		return Endpoint{}, Model{}, "", err
	}
	if owner == ActiveConfigurationOwner && (!endpoint.Enabled || modelID != "" && !model.Enabled) {
		return Endpoint{}, Model{}, "", fmt.Errorf("model or endpoint is disabled")
	}
	var apiKey string
	if owner == ActiveConfigurationOwner {
		apiKey, err = m.secrets.resolve(ctx, endpoint)
	} else {
		apiKey, err = m.secrets.resolveDraft(ctx, endpoint)
	}
	if err != nil {
		return Endpoint{}, Model{}, "", fmt.Errorf("读取 Endpoint %q 的 API Key 失败: %w", endpoint.DisplayName, err)
	}
	return endpoint, model, apiKey, nil
}

func endpointByID(cfg Configuration, id string) (Endpoint, error) {
	for _, endpoint := range cfg.Endpoints {
		if endpoint.ID == id {
			return endpoint, nil
		}
	}
	return Endpoint{}, fmt.Errorf("endpoint %q does not exist", id)
}

func modelByID(cfg Configuration, id string) (Model, error) {
	for _, model := range cfg.Models {
		if model.ID == id {
			return model, nil
		}
	}
	return Model{}, fmt.Errorf("model %q does not exist", id)
}
