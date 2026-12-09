package claude

import (
	"slices"
	"testing"

	"cli-ai-gateway/internal/config"
	"cli-ai-gateway/internal/executor"
)

func TestBuildArgs_AllowsGatewayMCPTools(t *testing.T) {
	e := New(config.ModelConfig{ID: "claude-1", Provider: "claude"}, nil)

	withMCP := e.buildArgs(executor.ExecuteRequest{}, "", "/tmp/mcp.json", "")
	if !hasPair(withMCP, "--allowedTools", "mcp__gateway__*") {
		t.Fatalf("args with MCP must allow gateway tools, got %#v", withMCP)
	}

	withoutMCP := e.buildArgs(executor.ExecuteRequest{}, "", "", "")
	if slices.Contains(withoutMCP, "--allowedTools") {
		t.Fatalf("args without MCP must not set --allowedTools, got %#v", withoutMCP)
	}
}

func hasPair(args []string, key, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == val {
			return true
		}
	}
	return false
}
