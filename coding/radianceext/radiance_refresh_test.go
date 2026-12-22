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

	// First call returns cached models immediately (non-blocking SWR) and kicks off async refresh.
	cached, _ := mp.GetModels()
	if len(cached) != 1 || cached[0].ID != "qwen4-35b" {
		t.Fatalf("expected immediate cached model qwen4-35b on SWR trigger, got %+v", cached)
	}

	// Wait for the async refresh to apply.
	deadline := time.Now().Add(2 * time.Second)
	var refreshed []*ai.Model
	for time.Now().Before(deadline) {
		refreshed, _ = mp.GetModels()
		if len(refreshed) == 1 && refreshed[0].ID == "nemochonk-120b" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(refreshed) != 1 || refreshed[0].ID != "nemochonk-120b" || refreshed[0].Capabilities.ContextWindow != 262144 {
		t.Fatalf("expected live refreshed model nemochonk-120b/262144, got %+v", refreshed)
	}
}

func TestRadianceThinkingWireStringsAndCapabilities(t *testing.T) {
	noneModel := (storedModel{
		ID:             "m-none",
		BaseURL:        "http://127.0.0.1:8000/v1",
		ThinkingLevels: []string{"none", "low", "xhigh"},
	}).toAIModel()
	if noneModel.ThinkingLevelMap[ai.ThinkingOff] == nil || *noneModel.ThinkingLevelMap[ai.ThinkingOff] != "none" {
		t.Fatalf("expected ThinkingOff wire string \"none\", got %v", noneModel.ThinkingLevelMap[ai.ThinkingOff])
	}
	if noneModel.Capabilities.MaxThinking != ai.ThinkingLevelXHigh {
		t.Fatalf("expected MaxThinking=xhigh, got %q", noneModel.Capabilities.MaxThinking)
	}
	if !noneModel.ProviderMeta.Reasoning {
		t.Fatalf("expected Reasoning=true when low/xhigh are advertised")
	}

	offModel := (storedModel{
		ID:             "m-off",
		BaseURL:        "http://127.0.0.1:8000/v1",
		ThinkingLevels: []string{"off", "max"},
	}).toAIModel()
	if offModel.ThinkingLevelMap[ai.ThinkingOff] == nil || *offModel.ThinkingLevelMap[ai.ThinkingOff] != "off" {
		t.Fatalf("expected ThinkingOff wire string \"off\", got %v", offModel.ThinkingLevelMap[ai.ThinkingOff])
	}
	if offModel.Capabilities.MaxThinking != ai.ThinkingLevelMax {
		t.Fatalf("expected MaxThinking=max, got %q", offModel.Capabilities.MaxThinking)
	}

	noReasonModel := (storedModel{
		ID:             "m-noreason",
		BaseURL:        "http://127.0.0.1:8000/v1",
		ThinkingLevels: []string{"none"},
	}).toAIModel()
	if noReasonModel.ProviderMeta.Reasoning {
		t.Fatalf("expected Reasoning=false when only [\"none\"] is advertised")
	}
	if noReasonModel.Capabilities.MaxThinking != "" {
		t.Fatalf("expected empty MaxThinking when only [\"none\"] is advertised, got %q", noReasonModel.Capabilities.MaxThinking)
	}

	restored := decodeStoredModels(&ai.ModelsStoreEntry{
		Models: []ai.AnyModel{
			&ai.Model{
				ID:    "stored-vision",
				Input: []string{"text", "image"},
			},
		},
	})
	if len(restored) != 1 || !restored[0].Capabilities.SupportsImages || !restored[0].Capabilities.SupportsToolUse {
		t.Fatalf("expected decodeStoredModels to normalize SupportsImages/SupportsToolUse, got %+v", restored)
	}
}

func TestRadianceLogoutAndColdStartBehavior(t *testing.T) {
	t.Setenv(envBaseURL, "")
	var hitCount atomic.Int32
	blockCh := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hitCount.Add(1)
		if n == 2 {
			<-blockCh
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "live-model", "max_model_len": 65536},
			},
		})
	}))
	defer srv.Close()

	ctrl := NewController()
	mp := ctrl.ModelsProvider()
	cred := ai.Credential{Type: ai.CredentialAPIKey, Key: "k", Env: map[string]string{envBaseURL: srv.URL}}

	// AllowNetwork: false still records serverURL and apiKey while keeping allowLive false.
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   &cred,
		AllowNetwork: false,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		t.Fatalf("offline refresh: %v", err)
	}
	ctrl.mu.RLock()
	gotURL, gotKey, gotAllow := ctrl.serverURL, ctrl.apiKey, ctrl.allowLive
	ctrl.mu.RUnlock()
	if gotURL != srv.URL+"/v1" || gotKey != "k" || gotAllow {
		t.Fatalf("unexpected offline state: url=%q key=%q allow=%v", gotURL, gotKey, gotAllow)
	}

	// Online refresh populates state.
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
		t.Fatalf("online refresh: %v", err)
	}

	// Trigger a slow async refresh (request #2 blocks on blockCh), confirm GetModels returns immediately.
	ctrl.mu.Lock()
	ctrl.lastFetch = time.Now().Add(-modelRefreshTTL - time.Second)
	ctrl.mu.Unlock()

	start := time.Now()
	_, _ = mp.GetModels()
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		close(blockCh)
		t.Fatalf("GetModels blocked synchronously for %v", elapsed)
	}

	// Logout while request #2 is in flight must clear all state and publish PersistSet: true, Persist: nil.
	var sawPersistSet bool
	var sawPersist *ai.ModelsStoreEntry
	if err := mp.RefreshModels(ai.RefreshModelsContext{
		Signal:       context.Background(),
		Credential:   nil,
		AllowNetwork: true,
		Publish: func(pub ai.ModelsPublication) (bool, error) {
			sawPersistSet = pub.PersistSet
			sawPersist = pub.Persist
			if pub.Update != nil {
				pub.Update()
			}
			return true, nil
		},
	}); err != nil {
		close(blockCh)
		t.Fatalf("logout refresh: %v", err)
	}
	if !sawPersistSet || sawPersist != nil {
		close(blockCh)
		t.Fatalf("expected PersistSet=true and Persist=nil on logout, got (%v, %+v)", sawPersistSet, sawPersist)
	}
	// Release the stale in-flight request; it must NOT repopulate models.
	close(blockCh)
	time.Sleep(50 * time.Millisecond)

	models, _ := mp.GetModels()
	ctrl.mu.RLock()
	afterURL, afterKey, afterAllow, afterLast := ctrl.serverURL, ctrl.apiKey, ctrl.allowLive, ctrl.lastFetch
	ctrl.mu.RUnlock()
	if len(models) != 0 || afterURL != "" || afterKey != "" || afterAllow || !afterLast.IsZero() {
		t.Fatalf("stale refresh repopulated or logout incomplete: models=%d url=%q key=%q allow=%v last=%v",
			len(models), afterURL, afterKey, afterAllow, afterLast)
	}
}
