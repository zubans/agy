package executor

import "strings"

// ModelProfile describes model-specific request handling that does not depend on which provider serves the model.
type ModelProfile struct {
	// Family is the normalized model family ("deepseek", "kimi") or "" when no special handling applies.
	Family string
	// InterleavedReasoning means the model's reasoning (reasoning_content / thinking) must be sent back
	// with the assistant message between tool-calling rounds: DeepSeek rejects the next round with HTTP 400
	// otherwise, Kimi loses its chain of thought and answers worse.
	InterleavedReasoning bool
}

// ProfileFor recognizes a model by its normalized name, so one model gets the same handling under any
// provider naming: "DeepSeek V4 Flash" (OpenAI-compatible), "deepseek-v4.1-flash:cloud" (Ollama),
// "moonshotai/Kimi-K2.7-Code".
func ProfileFor(model string) ModelProfile {
	name := NormalizeModelName(model)
	switch {
	case strings.HasPrefix(name, "deepseek"):
		return ModelProfile{Family: "deepseek", InterleavedReasoning: true}
	case strings.HasPrefix(name, "kimi"), strings.HasPrefix(name, "moonshot"):
		return ModelProfile{Family: "kimi", InterleavedReasoning: true}
	}
	return ModelProfile{}
}

// NormalizeModelName lowercases a model name and drops the vendor path ("moonshotai/"), the Ollama tag
// (":cloud", ":latest", ":q4_K_M") and all separators.
func NormalizeModelName(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.Index(name, ":"); i >= 0 {
		name = name[:i]
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
