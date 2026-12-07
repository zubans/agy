package executor_test

import (
	"testing"

	"cli-ai-gateway/internal/executor"
)

func TestProfileForRecognizesFamilyUnderAnyProviderName(t *testing.T) {
	cases := map[string]string{
		"DeepSeek V4 Flash":         "deepseek",
		"deepseek-v4.1-flash:cloud": "deepseek",
		"deepseek-ai/DeepSeek-V3.2": "deepseek",
		"Kimi K2.7 Code":            "kimi",
		"kimi-k3.1-pro:cloud":       "kimi",
		"moonshotai/Kimi-K2.6":      "kimi",
		"qwen3.8-hybrid:latest":     "",
		"Qwen3.8 27B":               "",
		"":                          "",
	}
	for name, family := range cases {
		p := executor.ProfileFor(name)
		if p.Family != family || p.InterleavedReasoning != (family != "") {
			t.Errorf("ProfileFor(%q) = %+v, want family %q", name, p, family)
		}
	}
}

func TestNormalizeModelName(t *testing.T) {
	cases := map[string]string{
		"DeepSeek V4 Flash":         "deepseekv4flash",
		"deepseek-v4-flash:cloud":   "deepseekv4flash",
		"moonshotai/Kimi_K2.7-Code": "kimik27code",
	}
	for in, want := range cases {
		if got := executor.NormalizeModelName(in); got != want {
			t.Errorf("NormalizeModelName(%q) = %q, want %q", in, got, want)
		}
	}
}
