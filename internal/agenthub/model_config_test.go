package agenthub

import (
	"strings"
	"testing"
)

func argsJoin(args []string) string { return strings.Join(args, " ") }

func TestModelArgsAppliesOnlySupportedCLIOptions(t *testing.T) {
	opts := ModelOptions{Model: "magpie/demo", ReasoningEffort: "max", MaxContext: 128000, MaxOutput: 8192}

	claude := modelArgs(catalogEntry{id: "claude-code"}, []string{"--print"}, opts)
	if !strings.Contains(argsJoin(claude), "--model magpie/demo") ||
		!strings.Contains(argsJoin(claude), "--effort max") ||
		!strings.Contains(argsJoin(claude), "CLAUDE_CODE_MAX_OUTPUT_TOKENS") {
		t.Fatalf("claude args=%v", claude)
	}
	if strings.Contains(argsJoin(claude), "model_context_window") {
		t.Fatalf("claude must not get codex context flag: %v", claude)
	}

	pi := modelArgs(catalogEntry{id: "pi"}, []string{"--print"}, opts)
	if !strings.Contains(argsJoin(pi), "--model magpie/demo") ||
		!strings.Contains(argsJoin(pi), "--thinking max") {
		t.Fatalf("pi args=%v", pi)
	}
	if strings.Contains(argsJoin(pi), "--effort") || strings.Contains(argsJoin(pi), "CLAUDE_CODE") {
		t.Fatalf("pi must not get claude flags: %v", pi)
	}

	codex := modelArgs(catalogEntry{id: "codex"}, []string{"exec"}, opts)
	joined := argsJoin(codex)
	for _, want := range []string{"-m magpie/demo", "model_reasoning_effort=xhigh", "model_context_window=128000", "model_max_output_tokens=8192"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("codex args=%v missing %q", codex, want)
		}
	}
}

func TestModelSupportOnlyKnownCLI(t *testing.T) {
	if support := ModelSupport("claude-code"); !support.Model || !support.ReasoningEffort || support.MaxContext {
		t.Fatalf("claude support=%+v", support)
	}
	if support := ModelSupport("ohmygame"); support.Model || support.ReasoningEffort {
		t.Fatalf("desktop must not be overridable: %+v", support)
	}
}

func TestModelOptionsExplicitOverridesDefaults(t *testing.T) {
	m := &Manager{ModelDefaults: func(string) ModelOptions {
		return ModelOptions{Model: "default/model", ReasoningEffort: "high", MaxContext: 64, MaxOutput: 8}
	}}
	got := m.modelOptions("pi", ModelOptions{Model: "explicit/model", ReasoningEffort: "low"})
	if got.Model != "explicit/model" || got.ReasoningEffort != "low" || got.MaxContext != 64 || got.MaxOutput != 8 {
		t.Fatalf("merged=%+v", got)
	}
}
