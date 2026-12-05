package config

import "testing"

func TestTierSpecificThinkingOverridesBase(t *testing.T) {
	get := map[string]string{
		"RCAGENT_LLM_THINKING":        " on ",
		"RCAGENT_LLM_FAST_THINKING":   "off",
		"RCAGENT_LLM_STRONG_THINKING": "MEDIUM",
	}
	load := func() (Config, error) {
		return From(func(key string) string { return get[key] })
	}
	got, err := load()
	if err != nil || got.Fast.Thinking != "off" || got.Strong.Thinking != "medium" {
		t.Fatalf("fast=%q strong=%q err=%v", got.Fast.Thinking, got.Strong.Thinking, err)
	}
	delete(get, "RCAGENT_LLM_STRONG_THINKING")
	got, err = load()
	if err != nil || got.Strong.Thinking != "on" {
		t.Fatalf("strong=%q err=%v", got.Strong.Thinking, err)
	}
	get["RCAGENT_LLM_FAST_THINKING"] = "unknown"
	if _, err = load(); err == nil {
		t.Fatal("unexpectedly accepted unknown thinking mode")
	}
}
