// Package generic implements the Harness for generic (non-Claude, non-Codex)
// agent commands. It provides output-based idle detection via an internal
// ptycollector.Collector — no OTEL, no hooks.
package generic

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"h2/internal/activitylog"
	"h2/internal/config"
	"h2/internal/session/agent/harness"
	"h2/internal/session/agent/monitor"
	"h2/internal/session/agent/shared/ptycollector"
)

func init() {
	harness.Register(harness.HarnessSpec{
		Names: []string{"generic"},
		Factory: func(rc *config.RuntimeConfig, log *activitylog.Logger) harness.Harness {
			return New(rc)
		},
	})
}

// GenericHarness implements harness.Harness for arbitrary shell commands.
type GenericHarness struct {
	rc        *config.RuntimeConfig
	collector *ptycollector.Collector // created in PrepareForLaunch()
}

// New creates a GenericHarness for the given command.
func New(rc *config.RuntimeConfig) *GenericHarness {
	return &GenericHarness{rc: rc}
}

// --- Identity ---

func (g *GenericHarness) Name() string           { return "generic" }
func (g *GenericHarness) Command() string        { return g.rc.Command }
func (g *GenericHarness) DisplayCommand() string { return g.rc.Command }

// --- Resume ---

func (g *GenericHarness) SupportsResume() bool { return false }

// BracketedPasteInput returns false. An arbitrary command may not understand bracketed paste, and would
// receive the markers as literal input.
func (g *GenericHarness) BracketedPasteInput() bool { return false }

// --- Config (no-ops for generic) ---

func (g *GenericHarness) BuildCommandArgs(prependArgs, extraArgs []string) []string {
	return harness.CombineArgs(prependArgs, extraArgs, nil)
}
func (g *GenericHarness) BuildCommandEnvVars(h2Dir string) map[string]string { return nil }
func (g *GenericHarness) EnsureConfigDir(h2Dir string) error                 { return nil }

// --- Launch ---

// PrepareForLaunch creates the output collector and returns an empty
// LaunchConfig — generic agents don't need OTEL servers or special env vars.
// The collector is created here (not in Start) so that HandleOutput() works
// immediately after the child process starts without a race.
func (g *GenericHarness) PrepareForLaunch(dryRun bool) (harness.LaunchConfig, error) {
	if g.rc.Command == "" {
		return harness.LaunchConfig{}, fmt.Errorf("generic harness: command is empty")
	}
	g.collector = ptycollector.New(monitor.IdleThreshold)
	return harness.LaunchConfig{}, nil
}

// --- Runtime ---

// Start bridges the output collector's state updates to the events channel.
// The collector must have been created by PrepareForLaunch.
// Blocks until ctx is cancelled.
func (g *GenericHarness) Start(ctx context.Context, events chan<- monitor.AgentEvent) error {
	for {
		select {
		case su := <-g.collector.StateCh():
			select {
			case events <- monitor.AgentEvent{
				Type:      monitor.EventStateChange,
				Timestamp: time.Now(),
				Data:      monitor.StateChangeData(su),
			}:
			case <-ctx.Done():
				return ctx.Err()
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// HandleHookEvent returns false — generic agents don't use hooks.
func (g *GenericHarness) HandleHookEvent(eventName string, payload json.RawMessage) bool {
	return false
}

// HandleInterrupt forces an immediate idle state update for local Ctrl+C.
func (g *GenericHarness) HandleInterrupt() bool {
	if g.collector != nil {
		g.collector.SignalInterrupt()
		return true
	}
	return false
}

// HandleOutput feeds the output collector to detect activity/idle transitions.
func (g *GenericHarness) HandleOutput() {
	if g.collector != nil {
		g.collector.SignalOutput()
	}
}

// Stop cleans up the output collector.
func (g *GenericHarness) Stop() {
	if g.collector != nil {
		g.collector.Stop()
	}
}
