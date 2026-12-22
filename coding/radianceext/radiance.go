// Package radianceext provides microPi's built-in Radiance local inference provider (`builtin:radiance`).
//
// µPi: unlike llama.cpp's router-mode extension, Radiance (and standard OpenAI-compatible single-model
// servers such as vLLM/SGLang/llama-server) exposes models via standard OpenAI GET /v1/models and
// POST /v1/chat/completions without router load/unload endpoints.
package radianceext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
)

const (
	// ExtensionName is the built-in extension identifier (`builtin:radiance`).
	ExtensionName = "radiance"
	// ProviderID is the model registry provider identifier (`/login radiance`).
	ProviderID = "radiance"
	// DefaultServerURL is the default Radiance server root URL.
	DefaultServerURL = "http://127.0.0.1:8000"

	envBaseURL = "RADIANCE_BASE_URL"
	envAPIKey  = "RADIANCE_API_KEY"

	defaultContextWindow = 131072
	defaultMaxOutput     = 32768
	maxCatalogBodyBytes  = 4 * 1024 * 1024
)

// InlineExtension returns the named inline extension descriptor for micropiext.
func InlineExtension() extension.InlineExtension {
	return extension.NamedInlineExtension{
		Name:        ExtensionName,
		Factory:     Factory(),
		Replaceable: true,
		Builtin:     true,
	}
}

// Factory returns the extension factory that registers the native `radiance` provider.
func Factory() extension.ExtensionFactory {
	return func(pi extension.API) error {
		ctrl := NewController()
		pi.RegisterNativeProvider(ctrl.ModelsProvider())
		return nil
	}
}

// NormalizeServerURL validates and normalizes a Radiance server URL, stripping any trailing slash or `/v1`.
func NormalizeServerURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("Radiance server URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid Radiance server URL %q: %w", trimmed, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("Radiance server URL must use http or https (got %q)", trimmed)
	}
	if u.Host == "" {
		return "", fmt.Errorf("Radiance server URL must include a host (got %q)", trimmed)
	}
	u.RawQuery = ""
	u.Fragment = ""
	path := strings.TrimRight(u.Path, "/")
	if strings.EqualFold(path, "/v1") {
		path = ""
	} else if len(path) > 3 && strings.EqualFold(path[len(path)-3:], "/v1") {
		path = path[:len(path)-3]
	}
	u.Path = path
	return strings.TrimRight(u.String(), "/"), nil
}

// InferenceURL returns the OpenAI-compatible `/v1` base URL for a normalized Radiance server URL.
func InferenceURL(serverURL string) (string, error) {
	norm, err := NormalizeServerURL(serverURL)
	if err != nil {
		return "", err
	}
	return norm + "/v1", nil
}

// Controller manages discovered models and auth for the `radiance` provider.
const modelRefreshTTL = 30 * time.Second

type Controller struct {
	mu         sync.RWMutex
	models     []*ai.Model
	serverURL  string
	apiKey     string
	lastFetch  time.Time
	allowLive  bool
	inFlight   bool
	generation uint64
	client     *http.Client
}

// NewController constructs a Radiance provider controller.
func NewController() *Controller {
	return &Controller{
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

type storedModel struct {
	ID             string   `json:"id"`
	Name           string   `json:"name,omitempty"`
	BaseURL        string   `json:"baseUrl"`
	ContextWindow  int      `json:"contextWindow"`
	MaxTokens      int      `json:"maxTokens"`
	Input          []string `json:"input,omitempty"`
	ThinkingLevels []string `json:"thinkingLevels,omitempty"`
}

func (s storedModel) toAIModel() *ai.Model {
	name := s.Name
	if name == "" {
		name = s.ID
	}
	ctxWin := s.ContextWindow
	if ctxWin <= 0 {
		ctxWin = defaultContextWindow
	}
	maxOut := s.MaxTokens
	if maxOut <= 0 {
		maxOut = defaultMaxOutput
	}
	if maxOut > ctxWin {
		maxOut = ctxWin
	}
	input := s.Input
	if len(input) == 0 {
		input = []string{"text", "image"}
	}
	compat := &ai.ModelCompat{
		SupportsDeveloperRole:    new(false),
		SupportsReasoningEffort:  new(true),
		SupportsUsageInStreaming: new(true),
		MaxTokensField:           "max_tokens",
	}
	var thinkingMap map[ai.ModelThinkingLevel]*string
	if len(s.ThinkingLevels) > 0 {
		allowed := make(map[ai.ModelThinkingLevel]string, len(s.ThinkingLevels))
		for _, raw := range s.ThinkingLevels {
			wire := strings.ToLower(strings.TrimSpace(raw))
			switch wire {
			case "none", "off":
				if _, exists := allowed[ai.ThinkingOff]; !exists {
					allowed[ai.ThinkingOff] = wire
				}
			case "minimal":
				allowed[ai.ThinkingMinimal] = wire
			case "low":
				allowed[ai.ThinkingLow] = wire
			case "medium":
				allowed[ai.ThinkingMedium] = wire
			case "high":
				allowed[ai.ThinkingHigh] = wire
			case "xhigh":
				allowed[ai.ThinkingXHigh] = wire
			case "max":
				allowed[ai.ThinkingMax] = wire
			}
		}
		if len(allowed) > 0 {
			thinkingMap = make(map[ai.ModelThinkingLevel]*string, 7)
			for _, lvl := range []ai.ModelThinkingLevel{
				ai.ThinkingOff, ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium,
				ai.ThinkingHigh, ai.ThinkingXHigh, ai.ThinkingMax,
			} {
				if wire, ok := allowed[lvl]; ok {
					v := wire
					thinkingMap[lvl] = &v
				} else {
					thinkingMap[lvl] = nil
				}
			}
		}
	}
	reasoning := true
	maxThinking := ai.ThinkingLevelHigh
	if len(thinkingMap) > 0 {
		highest := ai.ModelThinkingLevel("")
		for _, lvl := range []ai.ModelThinkingLevel{
			ai.ThinkingMinimal, ai.ThinkingLow, ai.ThinkingMedium,
			ai.ThinkingHigh, ai.ThinkingXHigh, ai.ThinkingMax,
		} {
			if thinkingMap[lvl] != nil {
				highest = lvl
			}
		}
		if highest == "" {
			reasoning = false
			maxThinking = ""
		} else {
			maxThinking = ai.ThinkingLevel(highest)
		}
	}
	return &ai.Model{
		ID:               s.ID,
		DisplayName:      name,
		ThinkingLevelMap: thinkingMap,
		Capabilities: ai.ModelCapabilities{
			MaxThinking:     maxThinking,
			SupportsImages:  slices.Contains(input, "image"),
			SupportsToolUse: true,
			ContextWindow:   ctxWin,
			MaxOutputTokens: maxOut,
		},
		Input: slices.Clone(input),
		ProviderMeta: ai.ProviderMetadata{
			ProviderID: ProviderID,
			API:        ai.APIOpenAICompletions,
			BaseURL:    s.BaseURL,
			Compat:     compat,
			Reasoning:  reasoning,
		},
	}
}

// ModelsProvider returns the *ai.ModelsProvider registered with PiG's model runtime.
func (c *Controller) ModelsProvider() *ai.ModelsProvider {
	defaultBase, _ := InferenceURL(DefaultServerURL)
	return &ai.ModelsProvider{
		ID:      ProviderID,
		Name:    "Radiance",
		BaseURL: defaultBase,
		Auth: ai.ProviderAuth{APIKey: &ai.APIKeyAuth{
			Name:    "Radiance server",
			Login:   c.login,
			Check:   c.check,
			Resolve: c.resolve,
		}},
		GetModels:     c.getModels,
		GetAllModels:  c.getAllModels,
		RefreshModels: c.refreshModels,
		Stream:        ai.StreamOpenAICompletions,
		StreamSimple:  ai.StreamSimpleOpenAICompletions,
	}
}

func (c *Controller) maybeRefreshLive() {
	c.mu.Lock()
	if !c.allowLive || c.serverURL == "" || c.inFlight || (!c.lastFetch.IsZero() && time.Since(c.lastFetch) < modelRefreshTTL) {
		c.mu.Unlock()
		return
	}
	c.inFlight = true
	infURL := c.serverURL
	apiKey := c.apiKey
	gen := c.generation
	c.mu.Unlock()

	go c.runLiveRefresh(infURL, apiKey, gen)
}

func (c *Controller) runLiveRefresh(infURL, apiKey string, gen uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	discovered, err := c.fetchModels(ctx, infURL, apiKey)
	var aiModels []*ai.Model
	if err == nil {
		aiModels = make([]*ai.Model, 0, len(discovered))
		for _, sm := range discovered {
			aiModels = append(aiModels, sm.toAIModel())
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation != gen {
		return
	}
	c.inFlight = false
	if !c.allowLive {
		return
	}
	c.lastFetch = time.Now()
	if err == nil {
		c.models = aiModels
	}
}

func (c *Controller) getModels() ([]*ai.Model, error) {
	c.maybeRefreshLive()
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.models), nil
}

func (c *Controller) getAllModels() ([]ai.AnyModel, error) {
	c.maybeRefreshLive()
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]ai.AnyModel, len(c.models))
	for i, m := range c.models {
		out[i] = m
	}
	return out, nil
}

func lookupEnv(env func(string) (string, bool), name string) string {
	if env != nil {
		if v, ok := env(name); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return strings.TrimSpace(os.Getenv(name))
}

func resolveServerURL(env func(string) (string, bool), cred *ai.Credential) (string, string, error) {
	if cred != nil {
		if raw := strings.TrimSpace(cred.Env[envBaseURL]); raw != "" {
			norm, err := NormalizeServerURL(raw)
			return norm, "stored credential", err
		}
	}
	if raw := lookupEnv(env, envBaseURL); raw != "" {
		norm, err := NormalizeServerURL(raw)
		return norm, envBaseURL, err
	}
	return "", "", nil
}

func resolveAPIKey(env func(string) (string, bool), cred *ai.Credential) string {
	if cred != nil && strings.TrimSpace(cred.Key) != "" {
		return strings.TrimSpace(cred.Key)
	}
	if v := lookupEnv(env, envAPIKey); v != "" {
		return v
	}
	return "local"
}

func (c *Controller) login(ctx context.Context, interaction ai.AuthInteraction) (ai.Credential, error) {
	if interaction.Prompt == nil {
		return ai.Credential{}, errors.New("login needs an interactive prompt")
	}
	placeholder := DefaultServerURL
	if envURL := strings.TrimSpace(os.Getenv(envBaseURL)); envURL != "" {
		placeholder = envURL
	}
	enteredURL, err := interaction.Prompt(ctx, ai.AuthTextPrompt{
		Message:     "Radiance server URL",
		Placeholder: placeholder,
	})
	if err != nil {
		return ai.Credential{}, err
	}
	candidate := strings.TrimSpace(enteredURL)
	if candidate == "" {
		candidate = placeholder
	}
	serverURL, err := NormalizeServerURL(candidate)
	if err != nil {
		return ai.Credential{}, err
	}
	enteredKey, err := interaction.Prompt(ctx, ai.AuthSecretPrompt{
		Message: "API key (optional)",
	})
	if err != nil {
		return ai.Credential{}, err
	}
	apiKey := strings.TrimSpace(enteredKey)
	infURL, err := InferenceURL(serverURL)
	if err != nil {
		return ai.Credential{}, err
	}
	if _, err := c.fetchModels(ctx, infURL, apiKey); err != nil {
		return ai.Credential{}, err
	}
	return ai.Credential{
		Type: ai.CredentialAPIKey,
		Key:  apiKey,
		Env:  map[string]string{envBaseURL: serverURL},
	}, nil
}

func (c *Controller) check(_ context.Context, input ai.APIKeyAuthInput) (*ai.AuthCheck, error) {
	serverURL, source, err := resolveServerURL(input.Ctx.Env, input.Credential)
	if err != nil || serverURL == "" {
		return nil, err
	}
	return &ai.AuthCheck{Type: ai.CredentialAPIKey, Source: source}, nil
}

func (c *Controller) resolve(_ context.Context, input ai.APIKeyAuthInput) (*ai.AuthResult, error) {
	serverURL, source, err := resolveServerURL(input.Ctx.Env, input.Credential)
	if err != nil || serverURL == "" {
		return nil, err
	}
	infURL, err := InferenceURL(serverURL)
	if err != nil {
		return nil, err
	}
	return &ai.AuthResult{
		Auth: ai.ModelAuth{
			APIKey:  resolveAPIKey(input.Ctx.Env, input.Credential),
			BaseURL: infURL,
		},
		Env:    map[string]string{envBaseURL: serverURL},
		Source: source,
	}, nil
}

func (c *Controller) refreshModels(refresh ai.RefreshModelsContext) error {
	ctx := refresh.Signal
	if ctx == nil {
		ctx = context.Background()
	}
	serverURL, _, err := resolveServerURL(nil, refresh.Credential)
	if err != nil {
		return err
	}
	if serverURL == "" {
		_, err = refresh.Publish(ai.ModelsPublication{
			Persist:    nil,
			PersistSet: true,
			Update: func() {
				c.mu.Lock()
				c.models = nil
				c.serverURL = ""
				c.apiKey = ""
				c.allowLive = false
				c.lastFetch = time.Time{}
				c.inFlight = false
				c.generation++
				c.mu.Unlock()
			},
		})
		return err
	}
	infURL, err := InferenceURL(serverURL)
	if err != nil {
		return err
	}
	apiKey := resolveAPIKey(nil, refresh.Credential)
	if !refresh.AllowNetwork {
		restored := decodeStoredModels(refresh.Stored)
		_, err = refresh.Publish(ai.ModelsPublication{
			Update: func() {
				c.mu.Lock()
				c.models = restored
				c.serverURL = infURL
				c.apiKey = apiKey
				c.allowLive = false
				c.inFlight = false
				c.generation++
				c.mu.Unlock()
			},
		})
		return err
	}
	discovered, err := c.fetchModels(ctx, infURL, apiKey)
	if err != nil {
		c.mu.Lock()
		c.serverURL = infURL
		c.apiKey = apiKey
		c.allowLive = true
		c.lastFetch = time.Time{}
		c.inFlight = false
		c.generation++
		c.mu.Unlock()
		return err
	}
	aiModels := make([]*ai.Model, 0, len(discovered))
	anyModels := make([]ai.AnyModel, 0, len(discovered))
	for _, sm := range discovered {
		m := sm.toAIModel()
		aiModels = append(aiModels, m)
		anyModels = append(anyModels, m)
	}
	_, err = refresh.Publish(ai.ModelsPublication{
		Persist:    &ai.ModelsStoreEntry{Models: anyModels},
		PersistSet: true,
		Update: func() {
			c.mu.Lock()
			c.models = aiModels
			c.serverURL = infURL
			c.apiKey = apiKey
			c.lastFetch = time.Now()
			c.allowLive = true
			c.inFlight = false
			c.generation++
			c.mu.Unlock()
		},
	})
	return err
}

func decodeStoredModels(entry *ai.ModelsStoreEntry) []*ai.Model {
	if entry == nil || len(entry.Models) == 0 {
		return nil
	}
	out := make([]*ai.Model, 0, len(entry.Models))
	for _, anyModel := range entry.Models {
		m, ok := anyModel.(*ai.Model)
		if !ok || m == nil || m.ID == "" {
			continue
		}
		cp := *m
		if len(m.Input) > 0 {
			cp.Input = slices.Clone(m.Input)
		}
		if m.ThinkingLevelMap != nil {
			cp.ThinkingLevelMap = make(ai.ThinkingLevelMap, len(m.ThinkingLevelMap))
			for k, v := range m.ThinkingLevelMap {
				if v != nil {
					s := *v
					cp.ThinkingLevelMap[k] = &s
				} else {
					cp.ThinkingLevelMap[k] = nil
				}
			}
		}
		if slices.Contains(cp.Input, "image") {
			cp.Capabilities.SupportsImages = true
		}
		cp.Capabilities.SupportsToolUse = true
		out = append(out, &cp)
	}
	return out
}

type openAIModelsResponse struct {
	Data []struct {
		ID                        string   `json:"id"`
		Name                      string   `json:"name,omitempty"`
		MaxModelLen               int      `json:"max_model_len,omitempty"`
		ContextLength             int      `json:"context_length,omitempty"`
		NCtx                      int      `json:"n_ctx,omitempty"`
		MaxOutputTokens           int      `json:"max_output_tokens,omitempty"`
		MaxTokens                 int      `json:"max_tokens,omitempty"`
		SupportedReasoningEfforts []string `json:"supported_reasoning_efforts,omitempty"`
		ReasoningEfforts          []string `json:"reasoning_efforts,omitempty"`
		ThinkingLevels            []string `json:"thinking_levels,omitempty"`
		Meta                      *struct {
			NCtxTrain int `json:"n_ctx_train,omitempty"`
		} `json:"meta,omitempty"`
	} `json:"data"`
}

func (c *Controller) fetchModels(ctx context.Context, inferenceURL, apiKey string) ([]storedModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, inferenceURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" && apiKey != "local" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach Radiance server at %s: %w", inferenceURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("reading Radiance /models response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("Radiance server returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload openAIModelsResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("Radiance server returned invalid /models JSON: %w", err)
	}
	if payload.Data == nil {
		return nil, errors.New("Radiance server /models response missing data array")
	}
	out := make([]storedModel, 0, len(payload.Data))
	seen := make(map[string]struct{}, len(payload.Data))
	for _, entry := range payload.Data {
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ctxWin := entry.MaxModelLen
		if ctxWin <= 0 {
			ctxWin = entry.ContextLength
		}
		if ctxWin <= 0 {
			ctxWin = entry.NCtx
		}
		if ctxWin <= 0 && entry.Meta != nil {
			ctxWin = entry.Meta.NCtxTrain
		}
		if ctxWin <= 0 {
			ctxWin = defaultContextWindow
		}
		maxOut := entry.MaxOutputTokens
		if maxOut <= 0 {
			maxOut = entry.MaxTokens
		}
		if maxOut <= 0 {
			maxOut = min(defaultMaxOutput, ctxWin)
		}
		thinkingLvls := entry.SupportedReasoningEfforts
		if len(thinkingLvls) == 0 {
			thinkingLvls = entry.ReasoningEfforts
		}
		if len(thinkingLvls) == 0 {
			thinkingLvls = entry.ThinkingLevels
		}
		out = append(out, storedModel{
			ID:             id,
			Name:           strings.TrimSpace(entry.Name),
			BaseURL:        inferenceURL,
			ContextWindow:  ctxWin,
			MaxTokens:      maxOut,
			Input:          []string{"text", "image"},
			ThinkingLevels: thinkingLvls,
		})
	}
	return out, nil
}
