package modelrouter

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	pbconnect "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1/frostagentv1connect"
	"github.com/GuaiZai233/FrostAgent/internal/modelcatalog"
	router "github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/storage"

	"connectrpc.com/connect"
)

type Service struct {
	catalog router.Editor
	admin   *router.Administration
}

// Configuration editing remains available without an active provider. Network
// previews pass the loader itself to Administration for run-scoped admission.
func (s *Service) manager() *router.Manager {
	return s.catalog(context.Background())
}

const draftOwnerHeader = "X-FrostAgent-Catalog-Draft"
const missingDraftOwner = "共享供应商修改需要编辑页面标识"

func (s *Service) missingDraftOwner(owner string) bool {
	return s.manager().IsSharedCatalog() && owner == ""
}

type managementHandler struct{ http.Handler }

// The provider run gate takes over admission for network calls only.
func (managementHandler) ReleasesOperationLock(method, path string) bool {
	return method == http.MethodPost && (path == pbconnect.ModelRouterServiceListUpstreamModelsProcedure ||
		path == pbconnect.ModelRouterServiceTestModelProcedure)
}

type sharedPreviewKey struct{}

// SharedHandler keeps one control-plane editor. For a preview the explicitly
// selected instance supplies the live operator binding, while the endpoint and
// draft owner are still resolved by the original editor. Never pick a default.
func SharedHandler(db *storage.DB, serveInstance func(http.ResponseWriter, *http.Request, string, string)) (string, http.Handler) {
	catalog := (router.Plugin{DB: db}).Editor()
	prefix, handler := pbconnect.NewModelRouterServiceHandler(&Service{catalog: catalog})
	return prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Instance-ID"))
		if id != "" && (managementHandler{}).ReleasesOperationLock(r.Method, r.URL.Path) {
			ctx := context.WithValue(r.Context(), sharedPreviewKey{}, catalog)
			serveInstance(w, r.WithContext(ctx), id, r.URL.Path)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

// Handler owns one editor per instance. A forwarded shared preview cannot
// replace this editor or change the instance used for subsequent requests.
func Handler(plugin router.Plugin) (string, http.Handler) {
	prefix, handler := pbconnect.NewModelRouterServiceHandler(&Service{catalog: plugin.Editor(), admin: plugin.Administration})
	return prefix, managementHandler{handler}
}

func (s *Service) previewCatalog(ctx context.Context) router.Editor {
	if shared, ok := ctx.Value(sharedPreviewKey{}).(router.Editor); ok {
		return shared
	}
	return s.catalog
}

func (s *Service) GetState(
	_ context.Context,
	req *connect.Request[v1.GetStateRequest],
) (*connect.Response[v1.GetStateResponse], error) {
	owner := strings.TrimSpace(req.Header().Get(draftOwnerHeader))
	active, draft, err := s.manager().StateForOwner(owner)
	if s.manager().IsSharedCatalog() && owner == "" {
		draft = active
	}
	loadError := ""
	if err != nil {
		loadError = err.Error()
	}
	return connect.NewResponse(&v1.GetStateResponse{
		Active:                configurationForRead(active, req.Msg.RedactCredentials),
		Draft:                 configurationForRead(draft, req.Msg.RedactCredentials),
		LoadError:             loadError,
		HasDraftSecretChanges: owner != "" && s.manager().HasDraftSecretChangesForOwner(owner),
	}), nil
}

func (s *Service) SaveDraft(
	_ context.Context,
	req *connect.Request[v1.SaveDraftRequest],
) (*connect.Response[v1.SaveDraftResponse], error) {
	if req.Msg.GetConfiguration() == nil {
		return connect.NewResponse(&v1.SaveDraftResponse{
			Error: "configuration is required",
		}), nil
	}
	cfg := configurationFromProto(req.Msg.GetConfiguration())
	owner := strings.TrimSpace(req.Header().Get(draftOwnerHeader))
	if s.missingDraftOwner(owner) {
		return connect.NewResponse(&v1.SaveDraftResponse{Error: missingDraftOwner}), nil
	}
	if err := s.manager().SaveDraftForOwner(cfg, owner); err != nil {
		return connect.NewResponse(&v1.SaveDraftResponse{Error: err.Error()}), nil
	}
	return connect.NewResponse(&v1.SaveDraftResponse{
		Success: true,
		Draft:   configurationToProto(s.manager().Draft()),
	}), nil
}

func (s *Service) SetDraftEndpointSecret(
	_ context.Context,
	req *connect.Request[v1.SetDraftEndpointSecretRequest],
) (*connect.Response[v1.SetDraftEndpointSecretResponse], error) {
	owner := strings.TrimSpace(req.Header().Get(draftOwnerHeader))
	if s.missingDraftOwner(owner) {
		return connect.NewResponse(&v1.SetDraftEndpointSecretResponse{Error: missingDraftOwner}), nil
	}
	configured, err := s.manager().SetDraftEndpointSecretForOwner(
		strings.TrimSpace(req.Msg.GetEndpointId()),
		req.Msg.GetApiKey(),
		owner,
	)
	if err != nil {
		return connect.NewResponse(&v1.SetDraftEndpointSecretResponse{Error: err.Error()}), nil
	}
	return connect.NewResponse(&v1.SetDraftEndpointSecretResponse{
		Success:    true,
		Configured: configured,
	}), nil
}

func (s *Service) ClearDraftEndpointSecret(
	_ context.Context,
	req *connect.Request[v1.ClearDraftEndpointSecretRequest],
) (*connect.Response[v1.ClearDraftEndpointSecretResponse], error) {
	owner := strings.TrimSpace(req.Header().Get(draftOwnerHeader))
	if s.missingDraftOwner(owner) {
		return connect.NewResponse(&v1.ClearDraftEndpointSecretResponse{Error: missingDraftOwner}), nil
	}
	configured, err := s.manager().ClearDraftEndpointSecretForOwner(strings.TrimSpace(req.Msg.GetEndpointId()),
		owner)
	if err != nil {
		return connect.NewResponse(&v1.ClearDraftEndpointSecretResponse{Error: err.Error()}), nil
	}
	return connect.NewResponse(&v1.ClearDraftEndpointSecretResponse{
		Success:    true,
		Configured: configured,
	}), nil
}

func (s *Service) DiscardDraft(
	_ context.Context,
	req *connect.Request[v1.DiscardDraftRequest],
) (*connect.Response[v1.DiscardDraftResponse], error) {
	var draft router.Configuration
	var err error
	if req.Header().Get("X-FrostAgent-Catalog-Draft-Reset") == "true" {
		draft, err = s.manager().ResetSharedDraft()
	} else {
		owner := strings.TrimSpace(req.Header().Get(draftOwnerHeader))
		if s.missingDraftOwner(owner) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New(missingDraftOwner))
		}
		draft, err = s.manager().DiscardDraftForOwner(owner)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&v1.DiscardDraftResponse{
		Draft: configurationToProto(draft),
	}), nil
}

func (s *Service) Publish(
	_ context.Context,
	req *connect.Request[v1.PublishRequest],
) (*connect.Response[v1.PublishResponse], error) {
	owner := strings.TrimSpace(req.Header().Get(draftOwnerHeader))
	if s.missingDraftOwner(owner) {
		return connect.NewResponse(&v1.PublishResponse{Error: missingDraftOwner}), nil
	}
	var active router.Configuration
	var err error
	if s.manager().IsSharedCatalog() {
		active, err = s.manager().PublishForOwner(owner)
	} else {
		if req.Msg.GetExpectedConfiguration() == nil {
			return connect.NewResponse(&v1.PublishResponse{Error: "实例路由发布缺少预期配置，请刷新页面后重试"}), nil
		}
		active, err = s.manager().PublishExpectedRoutes(configurationFromProto(req.Msg.GetExpectedConfiguration()))
	}
	if err != nil {
		return connect.NewResponse(&v1.PublishResponse{Error: err.Error()}), nil
	}
	return connect.NewResponse(&v1.PublishResponse{
		Success: true,
		Active:  configurationToProto(active),
	}), nil
}

func previewError(err error, activeOnly bool, redacted string) string {
	if errors.Is(err, pluginlife.ErrRetired) {
		if activeOnly {
			return "model preview unavailable; use --instance to select an instance with the official model router enabled"
		}
		return "无法获取上游模型或测试模型，请选择已启用官方模型路由器的实例。"
	}
	if activeOnly {
		return redacted
	}
	return err.Error()
}

func (s *Service) ListUpstreamModels(
	ctx context.Context,
	req *connect.Request[v1.ListUpstreamModelsRequest],
) (*connect.Response[v1.ListUpstreamModelsResponse], error) {
	owner := strings.TrimSpace(req.Header().Get(draftOwnerHeader))
	if req.Msg.ActiveOnly {
		owner = router.ActiveConfigurationOwner
	}
	models, err := s.admin.List(ctx, s.previewCatalog(ctx), strings.TrimSpace(req.Msg.GetEndpointId()), owner)
	if err != nil {
		message := previewError(err, req.Msg.ActiveOnly, "upstream model discovery failed; inspect endpoint and credentials")
		return connect.NewResponse(&v1.ListUpstreamModelsResponse{Error: message}), nil
	}
	response := &v1.ListUpstreamModelsResponse{
		Models:       make([]string, 0, len(models)),
		ModelDetails: make([]*v1.UpstreamModelInfo, 0, len(models)),
	}
	for _, model := range models {
		response.Models = append(response.Models, model.ID)
		response.ModelDetails = append(response.ModelDetails, &v1.UpstreamModelInfo{Id: model.ID, DisplayName: model.DisplayName})
	}
	return connect.NewResponse(response), nil
}

// InferModelCapabilities reads the models.dev snapshot that is refreshed at
// startup and every 48 hours. It never calls the upstream endpoint.
func (s *Service) InferModelCapabilities(
	_ context.Context,
	req *connect.Request[v1.InferModelCapabilitiesRequest],
) (*connect.Response[v1.InferModelCapabilitiesResponse], error) {
	capabilities, found := modelcatalog.Infer(req.Msg.GetModelName())
	return connect.NewResponse(&v1.InferModelCapabilitiesResponse{
		Found:        found,
		Capabilities: capabilities,
	}), nil
}

func (s *Service) TestModel(ctx context.Context, req *connect.Request[v1.TestModelRequest]) (*connect.Response[v1.TestModelResponse], error) {
	owner := strings.TrimSpace(req.Header().Get(draftOwnerHeader))
	endpointID := ""
	if req.Msg.ActiveOnly {
		owner = router.ActiveConfigurationOwner
		endpointID = strings.TrimSpace(req.Msg.EndpointId)
	}
	content, duration, err := s.admin.Test(ctx, s.previewCatalog(ctx), strings.TrimSpace(req.Msg.ModelId), endpointID, owner)
	if err != nil {
		message := previewError(err, req.Msg.ActiveOnly, "active model test failed; inspect model, endpoint, credentials, and upstream availability")
		return connect.NewResponse(&v1.TestModelResponse{Error: message, DurationMs: duration.Milliseconds()}), nil
	}
	return connect.NewResponse(&v1.TestModelResponse{Success: true, Content: content, DurationMs: duration.Milliseconds()}), nil
}

func directResponse(active router.Configuration, err error) (*connect.Response[v1.ApplyConfigurationResponse], error) {
	if err != nil {
		state := "failed"
		if errors.Is(err, router.ErrOutcomeUnknown) {
			state = "unknown"
		}
		return connect.NewResponse(&v1.ApplyConfigurationResponse{Error: err.Error(), State: state}), nil
	}
	return connect.NewResponse(&v1.ApplyConfigurationResponse{Success: true, State: "success", Active: configurationForRead(active, true)}), nil
}
func (s *Service) ApplyConfiguration(_ context.Context, req *connect.Request[v1.ApplyConfigurationRequest]) (*connect.Response[v1.ApplyConfigurationResponse], error) {
	change := router.Mutation{Operation: req.Msg.Operation, EndpointID: req.Msg.EndpointId}
	if endpoint := req.Msg.Endpoint; endpoint != nil {
		cfg := configurationFromProto(&v1.ModelRouterConfiguration{Endpoints: []*v1.ModelEndpoint{endpoint}})
		change.Endpoint = cfg.Endpoints[0]
	}
	if binding := req.Msg.Binding; binding != nil {
		change.Workload = workloadFromProto(binding.Workload)
		change.Binding = bindingFromProto(binding)
	}
	return directResponse(s.manager().ApplyDirect(change))
}
func (s *Service) SetEndpointSecret(_ context.Context, req *connect.Request[v1.SetEndpointSecretRequest]) (*connect.Response[v1.ApplyConfigurationResponse], error) {
	return directResponse(s.manager().ApplyDirect(router.Mutation{Operation: "secret-set", EndpointID: req.Msg.EndpointId, Secret: req.Msg.ApiKey}))
}
func (s *Service) ClearEndpointSecret(_ context.Context, req *connect.Request[v1.ClearEndpointSecretRequest]) (*connect.Response[v1.ApplyConfigurationResponse], error) {
	return directResponse(s.manager().ApplyDirect(router.Mutation{Operation: "secret-unset", EndpointID: req.Msg.EndpointId}))
}

func configurationForRead(cfg router.Configuration, redact bool) *v1.ModelRouterConfiguration {
	result := configurationToProto(cfg)
	if redact {
		for _, endpoint := range result.Endpoints {
			u, err := url.Parse(endpoint.BaseUrl)
			if err != nil {
				endpoint.BaseUrl = ""
			} else {
				u.User = nil
				u.RawQuery = ""
				u.Fragment = ""
				endpoint.BaseUrl = u.String()
			}
			endpoint.ApiKeyRef = ""
		}
	}
	return result
}

func configurationToProto(cfg router.Configuration) *v1.ModelRouterConfiguration {
	result := &v1.ModelRouterConfiguration{
		Version:  int32(cfg.Version),
		Revision: cfg.Revision,
	}
	for _, endpoint := range cfg.Endpoints {
		result.Endpoints = append(result.Endpoints, &v1.ModelEndpoint{
			Id:               endpoint.ID,
			DisplayName:      endpoint.DisplayName,
			BaseUrl:          endpoint.BaseURL,
			ApiFormat:        endpoint.APIFormat,
			Enabled:          endpoint.Enabled,
			ApiKeySource:     apiKeyStorageToProto(endpoint.APIKeySource),
			ApiKeyRef:        endpoint.APIKeyRef,
			ApiKeyConfigured: endpoint.APIKeyConfigured,
		})
	}
	for _, model := range cfg.Models {
		result.Models = append(result.Models, &v1.ModelTarget{
			Id:             model.ID,
			DisplayName:    model.DisplayName,
			EndpointId:     model.EndpointID,
			UpstreamModel:  model.UpstreamModel,
			Enabled:        model.Enabled,
			Capabilities:   append([]string(nil), model.Capabilities...),
			MaxInputTokens: int32(model.MaxInputTokens),
		})
	}
	for _, workload := range router.Workloads {
		binding := cfg.GlobalBindings[workload]
		result.GlobalBindings = append(result.GlobalBindings, bindingToProto(workload, binding))
	}
	for _, group := range cfg.GroupOverrides {
		item := &v1.GroupModelOverride{Platform: group.Platform, GroupId: group.GroupID}
		for _, workload := range router.Workloads {
			if binding, ok := group.Bindings[workload]; ok {
				item.Bindings = append(item.Bindings, bindingToProto(workload, binding))
			}
		}
		result.GroupOverrides = append(result.GroupOverrides, item)
	}
	return result
}

func configurationFromProto(cfg *v1.ModelRouterConfiguration) router.Configuration {
	result := router.Configuration{
		Version:        int(cfg.GetVersion()),
		Revision:       cfg.GetRevision(),
		GlobalBindings: make(map[router.Workload]router.Binding),
	}
	for _, endpoint := range cfg.GetEndpoints() {
		result.Endpoints = append(result.Endpoints, router.Endpoint{
			ID:               endpoint.GetId(),
			DisplayName:      endpoint.GetDisplayName(),
			BaseURL:          endpoint.GetBaseUrl(),
			APIFormat:        endpoint.GetApiFormat(),
			APIKeySource:     apiKeyStorageFromProto(endpoint.GetApiKeySource()),
			APIKeyRef:        endpoint.GetApiKeyRef(),
			APIKeyConfigured: endpoint.GetApiKeyConfigured(),
			Enabled:          endpoint.GetEnabled(),
		})
	}
	for _, model := range cfg.GetModels() {
		result.Models = append(result.Models, router.Model{
			ID:             model.GetId(),
			DisplayName:    model.GetDisplayName(),
			EndpointID:     model.GetEndpointId(),
			UpstreamModel:  model.GetUpstreamModel(),
			Enabled:        model.GetEnabled(),
			Capabilities:   append([]string(nil), model.GetCapabilities()...),
			MaxInputTokens: int(model.GetMaxInputTokens()),
		})
	}
	for _, binding := range cfg.GetGlobalBindings() {
		workload := workloadFromProto(binding.GetWorkload())
		if workload != "" {
			result.GlobalBindings[workload] = bindingFromProto(binding)
		}
	}
	for _, group := range cfg.GetGroupOverrides() {
		item := router.GroupOverride{
			Platform: group.GetPlatform(),
			GroupID:  group.GetGroupId(),
			Bindings: make(map[router.Workload]router.Binding),
		}
		for _, binding := range group.GetBindings() {
			workload := workloadFromProto(binding.GetWorkload())
			if workload != "" {
				item.Bindings[workload] = bindingFromProto(binding)
			}
		}
		result.GroupOverrides = append(result.GroupOverrides, item)
	}
	return result
}

func bindingToProto(workload router.Workload, binding router.Binding) *v1.ModelBinding {
	return &v1.ModelBinding{
		Workload: workloadToProto(workload),
		Mode:     bindingModeToProto(binding.Mode),
		ModelId:  binding.ModelID,
	}
}

func bindingFromProto(binding *v1.ModelBinding) router.Binding {
	return router.Binding{
		Mode:    bindingModeFromProto(binding.GetMode()),
		ModelID: binding.GetModelId(),
	}
}

func workloadToProto(workload router.Workload) v1.ModelWorkload {
	switch workload {
	case router.WorkloadDialogue:
		return v1.ModelWorkload_MODEL_WORKLOAD_DIALOGUE
	case router.WorkloadSubagent:
		return v1.ModelWorkload_MODEL_WORKLOAD_SUBAGENT
	case router.WorkloadVision:
		return v1.ModelWorkload_MODEL_WORKLOAD_VISION
	case router.WorkloadMedia:
		return v1.ModelWorkload_MODEL_WORKLOAD_MEDIA
	case router.WorkloadReflection:
		return v1.ModelWorkload_MODEL_WORKLOAD_REFLECTION
	case router.WorkloadMemoryExtract:
		return v1.ModelWorkload_MODEL_WORKLOAD_MEMORY_EXTRACT
	case router.WorkloadEmbedding:
		return v1.ModelWorkload_MODEL_WORKLOAD_EMBEDDING
	case router.WorkloadGroupCompact:
		return v1.ModelWorkload_MODEL_WORKLOAD_GROUP_COMPACT
	default:
		return v1.ModelWorkload_MODEL_WORKLOAD_UNSPECIFIED
	}
}

func workloadFromProto(workload v1.ModelWorkload) router.Workload {
	switch workload {
	case v1.ModelWorkload_MODEL_WORKLOAD_DIALOGUE:
		return router.WorkloadDialogue
	case v1.ModelWorkload_MODEL_WORKLOAD_SUBAGENT:
		return router.WorkloadSubagent
	case v1.ModelWorkload_MODEL_WORKLOAD_VISION:
		return router.WorkloadVision
	case v1.ModelWorkload_MODEL_WORKLOAD_MEDIA:
		return router.WorkloadMedia
	case v1.ModelWorkload_MODEL_WORKLOAD_REFLECTION:
		return router.WorkloadReflection
	case v1.ModelWorkload_MODEL_WORKLOAD_MEMORY_EXTRACT:
		return router.WorkloadMemoryExtract
	case v1.ModelWorkload_MODEL_WORKLOAD_EMBEDDING:
		return router.WorkloadEmbedding
	case v1.ModelWorkload_MODEL_WORKLOAD_GROUP_COMPACT:
		return router.WorkloadGroupCompact
	default:
		return ""
	}
}

func bindingModeToProto(mode router.BindingMode) v1.ModelBindingMode {
	switch mode {
	case router.BindingInherit:
		return v1.ModelBindingMode_MODEL_BINDING_MODE_INHERIT
	case router.BindingModel:
		return v1.ModelBindingMode_MODEL_BINDING_MODE_MODEL
	case router.BindingDisabled:
		return v1.ModelBindingMode_MODEL_BINDING_MODE_DISABLED
	case router.BindingFollowDialogue:
		return v1.ModelBindingMode_MODEL_BINDING_MODE_FOLLOW_DIALOGUE
	default:
		return v1.ModelBindingMode_MODEL_BINDING_MODE_UNSPECIFIED
	}
}

func bindingModeFromProto(mode v1.ModelBindingMode) router.BindingMode {
	switch mode {
	case v1.ModelBindingMode_MODEL_BINDING_MODE_INHERIT:
		return router.BindingInherit
	case v1.ModelBindingMode_MODEL_BINDING_MODE_MODEL:
		return router.BindingModel
	case v1.ModelBindingMode_MODEL_BINDING_MODE_DISABLED:
		return router.BindingDisabled
	case v1.ModelBindingMode_MODEL_BINDING_MODE_FOLLOW_DIALOGUE:
		return router.BindingFollowDialogue
	default:
		return ""
	}
}

func apiKeyStorageToProto(storage router.APIKeyStorage) v1.ModelAPIKeyStorage {
	switch storage {
	case router.APIKeyStorageManual, "":
		return v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_MANUAL
	case router.APIKeyStorageEnv:
		return v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_ENV
	case router.APIKeyStorageSecretFile:
		return v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_SECRET_FILE
	case router.APIKeyStorageWindowsCredentialManager:
		return v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_WINDOWS_CREDENTIAL_MANAGER
	default:
		return v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_UNSPECIFIED
	}
}

func apiKeyStorageFromProto(storage v1.ModelAPIKeyStorage) router.APIKeyStorage {
	switch storage {
	case v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_ENV:
		return router.APIKeyStorageEnv
	case v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_SECRET_FILE:
		return router.APIKeyStorageSecretFile
	case v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_WINDOWS_CREDENTIAL_MANAGER:
		return router.APIKeyStorageWindowsCredentialManager
	case v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_MANUAL,
		v1.ModelAPIKeyStorage_MODEL_API_KEY_STORAGE_UNSPECIFIED:
		return router.APIKeyStorageManual
	default:
		return ""
	}
}
