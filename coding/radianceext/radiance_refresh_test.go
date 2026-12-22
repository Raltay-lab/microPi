package radianceext

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
)

func TestRadianceLiveRefreshAndThinkingLevels(t *testing.T) {
	var stage atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if stage.Load() == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":                          "qwen4-35b",
						"max_model_len":               131072,
						"supported_reasoning_efforts": []string{"low", "high", "xhigh"},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"id":            "nemochonk-120b",
					"max_model_len": 262144,
				},
			},
		})
	}))
	defer srv.Close()

	cred := ai.Credential{Type: ai.CredentialAPIKey, Key: "local", Env: map[string]string{envBaseURL: srv.URL}}
	ctrl := NewController()
	mp := ctrl.ModelsProvider()

	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("initial RefreshModels: %v", err)
	}
	models, _ := mp.GetModels()
	if len(models) != 1 || models[0].ID != "qwen4-35b" {
		t.Fatalf("unexpected initial models: %+v", models)
	}
	if got := ai.ClampThinkingLevel(models[0], ai.ThinkingMedium); got == ai.ThinkingMedium {
		t.Fatalf("expected medium to clamp on qwen4-35b, got %q", got)
	}

	// Simulate switching model in launcher and expiring cache TTL.
	stage.Store(1)
	ctrl.mu.Lock()
	ctrl.lastFetch = time.Now().Add(-modelRefreshTTL - time.Second)
	ctrl.mu.Unlock()

	refreshed, _ := mp.GetModels()
	if len(refreshed) != 1 || refreshed[0].ID != "nemochonk-120b" || refreshed[0].Capabilities.ContextWindow != 262144 {
		t.Fatalf("expected live refreshed model nemochonk-120b/262144, got %+v", refreshed)
	}
}
