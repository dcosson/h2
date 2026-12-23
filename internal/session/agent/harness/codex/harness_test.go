package codex

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"h2/internal/config"
	"h2/internal/session/agent/harness"
	"h2/internal/session/agent/monitor"
)

// Verify CodexHarness implements harness.Harness.
var _ harness.Harness = (*CodexHarness)(nil)

func TestNew(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	if h == nil {
		t.Fatal("expected non-nil harness")
	}
}

// --- Identity tests ---

func TestName(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	if h.Name() != "codex" {
		t.Errorf("Name() = %q, want %q", h.Name(), "codex")
	}
}

func TestBracketedPasteInput(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	if got := h.BracketedPasteInput(); got != true {
		t.Errorf("BracketedPasteInput() = %v, want %v", got, true)
	}
}

func TestCommand(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	if h.Command() != "codex" {
		t.Errorf("Command() = %q, want %q", h.Command(), "codex")
	}
}

func TestDisplayCommand(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	if h.DisplayCommand() != "codex" {
		t.Errorf("DisplayCommand() = %q, want %q", h.DisplayCommand(), "codex")
	}
}

// --- Config tests ---

func TestBuildCommandArgs_Instructions(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", Instructions: "Do testing"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	if len(args) != 2 || args[0] != "-c" || args[1] != `instructions="Do testing"` {
		t.Fatalf(`expected [-c instructions="Do testing"], got %v`, args)
	}
}

func TestBuildCommandArgs_InstructionsMultiline(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", Instructions: "Line 1\nLine 2\nSay \"hello\""}, nil)
	args := h.BuildCommandArgs(nil, nil)
	// json.Marshal escapes newlines and quotes for Codex -c JSON parsing.
	want := `instructions="Line 1\nLine 2\nSay \"hello\""`
	if len(args) < 2 || args[1] != want {
		t.Fatalf("expected %s at args[1], got %v", want, args)
	}
}

func TestBuildCommandArgs_Model(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", Model: "gpt-4o"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	if len(args) != 2 || args[0] != "--model" || args[1] != "gpt-4o" {
		t.Fatalf("expected [--model gpt-4o], got %v", args)
	}
}

func TestBuildCommandArgs_EmptyConfig_NoFlags(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	if len(args) != 0 {
		t.Fatalf("expected [] for empty config, got %v", args)
	}
}

func TestBuildCommandArgs_ResumeUsesHarnessSessionID(t *testing.T) {
	h := New(&config.RuntimeConfig{
		HarnessType:     "codex",
		Command:         "codex",
		AgentName:       "test",
		CWD:             "/tmp",
		StartedAt:       "2024-01-01T00:00:00Z",
		SessionID:       "internal-session-id",
		ResumeSessionID: "harness-session-id",
		Model:           "gpt-5",
		Instructions:    "ignored in resume mode",
	}, nil)
	args := h.BuildCommandArgs(nil, nil)
	// Should contain resume + session ID and --model, but NOT instructions.
	foundResume := false
	foundModel := false
	for i, arg := range args {
		if arg == "resume" && i+1 < len(args) && args[i+1] == "harness-session-id" {
			foundResume = true
		}
		if arg == "--model" && i+1 < len(args) && args[i+1] == "gpt-5" {
			foundModel = true
		}
		if arg == "-c" {
			t.Fatalf("resume args should not include instructions, got %v", args)
		}
	}
	if !foundResume {
		t.Fatalf("expected 'resume harness-session-id' in args, got %v", args)
	}
	if !foundModel {
		t.Fatalf("expected '--model gpt-5' in args, got %v", args)
	}
}

// TestBuildCommandArgs_ResumePreservesRoleConfig verifies that sandbox mode,
// approval settings, model, and additional dirs are passed through on resume.
// This is a regression test: previously resume returned early with only the
// resume subcommand, dropping all role configuration.
func TestBuildCommandArgs_ResumePreservesRoleConfig(t *testing.T) {
	h := New(&config.RuntimeConfig{
		HarnessType:         "codex",
		Command:             "codex",
		AgentName:           "test",
		CWD:                 "/tmp",
		StartedAt:           "2024-01-01T00:00:00Z",
		ResumeSessionID:     "conv-123",
		Model:               "o3",
		CodexAskForApproval: "never",
		CodexSandboxMode:    "workspace-write",
		AdditionalDirs:      []string{"/extra"},
		Instructions:        "should be skipped on resume",
	}, nil)
	args := h.BuildCommandArgs(nil, nil)

	checks := map[string]string{
		"resume":             "conv-123",
		"--model":            "o3",
		"--ask-for-approval": "never",
		"--sandbox":          "workspace-write",
		"--add-dir":          "/extra",
	}
	for flag, val := range checks {
		found := false
		for i, arg := range args {
			if arg == flag && i+1 < len(args) && args[i+1] == val {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected '%s %s' in args, got %v", flag, val, args)
		}
	}
	// Instructions should NOT be present on resume.
	for _, arg := range args {
		if arg == "-c" {
			t.Errorf("instructions should not be passed on resume, got %v", args)
		}
	}
}

func TestBuildCommandArgs_IgnoresSessionID(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", SessionID: "some-uuid"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	for _, arg := range args {
		if arg == "--session-id" {
			t.Fatal("Codex should not include --session-id")
		}
	}
	if len(args) != 0 {
		t.Fatalf("expected [] for session-id-only config, got %v", args)
	}
}

func TestBuildCommandArgs_IgnoresUnsupported(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", SystemPrompt: "Should be ignored"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	if len(args) != 0 {
		t.Fatalf("expected [] (unsupported fields ignored), got %v", args)
	}
}

// --- CodexAskForApproval passthrough tests ---

func TestBuildCommandArgs_CodexAskForApproval(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", CodexAskForApproval: "never"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	expected := []string{"--ask-for-approval", "never"}
	if len(args) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, args)
	}
	for i, want := range expected {
		if args[i] != want {
			t.Errorf("arg[%d] = %q, want %q", i, args[i], want)
		}
	}
}

func TestBuildCommandArgs_CodexAskForApproval_OnRequest(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", CodexAskForApproval: "on-request"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	expected := []string{"--ask-for-approval", "on-request"}
	if len(args) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, args)
	}
	for i, want := range expected {
		if args[i] != want {
			t.Errorf("arg[%d] = %q, want %q", i, args[i], want)
		}
	}
}

func TestBuildCommandArgs_CodexAskForApproval_Untrusted(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", CodexAskForApproval: "untrusted"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	expected := []string{"--ask-for-approval", "untrusted"}
	if len(args) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, args)
	}
	for i, want := range expected {
		if args[i] != want {
			t.Errorf("arg[%d] = %q, want %q", i, args[i], want)
		}
	}
}

func TestBuildCommandArgs_CodexSandboxMode(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", CodexSandboxMode: "workspace-write"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	expected := []string{"--sandbox", "workspace-write"}
	if len(args) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, args)
	}
	for i, want := range expected {
		if args[i] != want {
			t.Errorf("arg[%d] = %q, want %q", i, args[i], want)
		}
	}
}

func TestBuildCommandArgs_CodexAskForApproval_WithSandbox(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", CodexAskForApproval: "never", CodexSandboxMode: "danger-full-access"}, nil)
	args := h.BuildCommandArgs(nil, nil)
	expected := []string{"--ask-for-approval", "never", "--sandbox", "danger-full-access"}
	if len(args) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, args)
	}
	for i, want := range expected {
		if args[i] != want {
			t.Errorf("arg[%d] = %q, want %q", i, args[i], want)
		}
	}
}

func TestBuildCommandArgs_AdditionalDirs(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z", AdditionalDirs: []string{"/tmp/extra", "/home/project"}}, nil)
	args := h.BuildCommandArgs(nil, nil)
	// Should produce --add-dir /tmp/extra --add-dir /home/project.
	found := 0
	for i, arg := range args {
		if arg == "--add-dir" && i+1 < len(args) {
			found++
		}
	}
	if found != 2 {
		t.Errorf("expected 2 --add-dir flags, got %d: %v", found, args)
	}
}

func TestBuildCommandEnvVars_ReturnsNil(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	envVars := h.BuildCommandEnvVars("/home/user/.h2")
	if envVars != nil {
		t.Fatalf("expected nil env vars for codex without configDir, got %v", envVars)
	}
}

func TestEnsureConfigDir_Noop(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	if err := h.EnsureConfigDir("/tmp/fake"); err != nil {
		t.Fatalf("EnsureConfigDir should be no-op, got: %v", err)
	}
}

// --- Launch tests ---

func TestPrepareForLaunch(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	cfg, err := h.PrepareForLaunch(false)
	if err != nil {
		t.Fatalf("PrepareForLaunch error: %v", err)
	}
	defer h.Stop()

	if len(cfg.PrependArgs) != 2 {
		t.Fatalf("expected 2 PrependArgs, got %d: %v", len(cfg.PrependArgs), cfg.PrependArgs)
	}
	if cfg.PrependArgs[0] != "-c" {
		t.Errorf("PrependArgs[0] = %q, want %q", cfg.PrependArgs[0], "-c")
	}
	if cfg.PrependArgs[1] == "" {
		t.Error("PrependArgs[1] should not be empty")
	}

	if h.OtelPort() == 0 {
		t.Error("OtelPort should be non-zero after PrepareForLaunch")
	}
}

// --- Runtime tests ---

func TestHandleHookEvent_ReturnsFalse(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	if h.HandleHookEvent("PreToolUse", json.RawMessage("{}")) {
		t.Fatal("HandleHookEvent should return false for Codex")
	}
}

func TestStartForwardsEvents(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)

	// Manually push an event into the internal channel.
	h.internalCh <- monitor.AgentEvent{
		Type:      monitor.EventSessionStarted,
		Timestamp: time.Now(),
		Data:      monitor.SessionStartedData{SessionID: "t1", Model: "o3"},
	}

	events := make(chan monitor.AgentEvent, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		h.Start(ctx, events)
		close(done)
	}()

	select {
	case ev := <-events:
		if ev.Type != monitor.EventSessionStarted {
			t.Errorf("Type = %v, want EventSessionStarted", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for forwarded event")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Start didn't return after cancel")
	}
}

func TestStopBeforePrepare(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	// Stop should be safe even without PrepareForLaunch.
	h.Stop()
}

func TestOtelPort_BeforePrepare(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	if h.OtelPort() != 0 {
		t.Errorf("OtelPort before PrepareForLaunch should be 0, got %d", h.OtelPort())
	}
}

func TestHandleOutput_Noop(t *testing.T) {
	h := New(&config.RuntimeConfig{HarnessType: "codex", Command: "codex", AgentName: "test", CWD: "/tmp", StartedAt: "2024-01-01T00:00:00Z"}, nil)
	// Should not panic.
	h.HandleOutput()
}
