package main

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"

	"pr-review-server/config"
)

func TestStartOpenRouterPinSwapsTheBaseURLOnlyWhenConfigured(t *testing.T) {
	cfg := &config.Config{OpenRouterBaseURL: "https://openrouter.ai/api/v1", OpenRouterProviderMatch: "deepseek/"}
	startOpenRouterPin(cfg)
	if cfg.OpenRouterBaseURL != "https://openrouter.ai/api/v1" {
		t.Fatalf("no preferences, base URL changed to %q", cfg.OpenRouterBaseURL)
	}
	cfg.OpenRouterProviderOrder = []string{"digitalocean"}
	startOpenRouterPin(cfg)
	if !strings.HasPrefix(cfg.OpenRouterBaseURL, "http://127.0.0.1:") {
		t.Fatalf("with preferences, base URL = %q, want a loopback proxy", cfg.OpenRouterBaseURL)
	}
}

func TestStartOpenRouterPinWarnsOnSingleOnlyProvider(t *testing.T) {
	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	single := &config.Config{
		OpenRouterBaseURL:       "https://openrouter.ai/api/v1",
		OpenRouterProviderMatch: "deepseek/",
		OpenRouterProviderOnly:  []string{"digitalocean"},
	}
	startOpenRouterPin(single)
	if !strings.Contains(buf.String(), "WARNING") || !strings.Contains(buf.String(), "OPENROUTER_PROVIDER_ONLY") {
		t.Fatalf("expected single-provider warning in log, got:\n%s", buf.String())
	}

	buf.Reset()
	two := &config.Config{
		OpenRouterBaseURL:       "https://openrouter.ai/api/v1",
		OpenRouterProviderMatch: "deepseek/",
		OpenRouterProviderOnly:  []string{"digitalocean", "fireworks"},
	}
	startOpenRouterPin(two)
	if strings.Contains(buf.String(), "WARNING") {
		t.Fatalf("unexpected warning with two providers in log:\n%s", buf.String())
	}
}

func TestDeployServiceTemplatePinsFinderAndProviders(t *testing.T) {
	raw, err := os.ReadFile("deploy/service.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"- name: OPENROUTER_PROVIDER_ONLY\n          value: digitalocean,fireworks,cloudflare",
		"- name: OPENROUTER_PROVIDER_ORDER\n          value: digitalocean,fireworks,cloudflare",
		"- name: LITE_ENSEMBLE_MODEL\n          value: deepseek/deepseek-v4.1-flash-1214",
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("deploy/service.yaml missing %q", want)
		}
	}
}
