package message

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"h2/internal/config"
)

// IdleFunc returns true if the child process is considered idle.
type IdleFunc func() bool

// WaitForIdleFunc blocks until the child process is idle or ctx is cancelled.
// Returns true if idle was reached.
type WaitForIdleFunc func(ctx context.Context) bool

// IsBlockedFunc returns true if the agent is blocked (e.g. waiting for
// permission approval) and normal-priority messages should not be delivered.
type IsBlockedFunc func() bool

// DeliveryConfig holds configuration for the delivery goroutine.
type DeliveryConfig struct {
	Queue           *MessageQueue
	AgentName       string
	PtyWriter       io.Writer       // writes to the child PTY
	BracketedPaste  bool            // wrap non-raw message text in bracketed-paste markers (see harness.BracketedPasteInput)
	IsIdle          IdleFunc        // checks if child is idle
	IsMidTurn       IdleFunc        // checks if child is mid-turn (has work a Ctrl+C would interrupt)
	IsBlocked       IsBlockedFunc   // checks if agent is blocked (nil = never blocked)
	WaitForIdle     WaitForIdleFunc // blocks until idle after a single interrupt
	SignalInterrupt func()          // called when sending Ctrl+C for interrupt delivery
	OnDeliver       func()          // called after each delivery (e.g. to render)
	Stop            <-chan struct{}
}

// EnqueueRaw creates a raw Message (no file, no prefix) with interrupt priority
// and enqueues it. The delivery loop will write the body directly to the PTY.
// This is used for responding to permission prompts and other cases where
// exact text needs to be typed into the agent's terminal.
func EnqueueRaw(q *MessageQueue, body string) string {
	id := uuid.New().String()
	now := time.Now()
	msg := &Message{
		ID:        id,
		Priority:  PriorityInterrupt,
		Body:      body,
		Raw:       true,
		Status:    StatusQueued,
		CreatedAt: now,
	}
	q.Enqueue(msg)
	return id
}

// PrepareOpts holds optional parameters for PrepareMessage.
type PrepareOpts struct {
	Header          string // custom header text inside [...]; if empty, MessageHeader builds the default
	ExpectsResponse bool
	TriggerID       string
}

// PrepareMessage creates a Message, writes its body to disk, and enqueues it.
// Returns the message ID. The opts parameter is optional (zero or one).
func PrepareMessage(q *MessageQueue, agentName, from, body string, priority Priority, opts ...PrepareOpts) (string, error) {
	id := uuid.New().String()
	now := time.Now()

	dir := filepath.Join(config.ConfigDir(), "messages", agentName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create message dir: %w", err)
	}

	filename := fmt.Sprintf("%s-%s.md", now.Format("20060102-150405"), id[:8])
	filePath := filepath.Join(dir, filename)
	if err := os.WriteFile(filePath, []byte(body), 0o600); err != nil {
		return "", fmt.Errorf("write message file: %w", err)
	}

	msg := &Message{
		ID:        id,
		From:      from,
		Priority:  priority,
		Body:      body,
		FilePath:  filePath,
		Status:    StatusQueued,
		CreatedAt: now,
	}
	if len(opts) > 0 {
		msg.ExpectsResponse = opts[0].ExpectsResponse
		msg.TriggerID = opts[0].TriggerID
		msg.Header = opts[0].Header
	}
	if msg.Header == "" {
		msg.Header = MessageHeader(from, priority, msg.ExpectsResponse, msg.TriggerID)
	}
	q.Enqueue(msg)
	return id, nil
}

// RunDelivery runs the delivery loop that drains the queue and writes to the PTY.
// It blocks until cfg.Stop is closed.
func RunDelivery(cfg DeliveryConfig) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-cfg.Stop:
			return
		case <-cfg.Queue.Notify():
		case <-ticker.C:
		}

		for {
			idle := cfg.IsIdle != nil && cfg.IsIdle()
			blocked := cfg.IsBlocked != nil && cfg.IsBlocked()
			msg := cfg.Queue.Dequeue(idle, blocked)
			if msg == nil {
				break
			}
			deliver(cfg, msg)
		}
	}
}

const maxInlineBodyLen = 300

// interruptWaitTimeout is how long to wait for idle after Ctrl+C.
// Var so tests can override it.
var interruptWaitTimeout = 5 * time.Second

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// bracketedPaste wraps text in bracketed-paste markers. Markers already in
// the text are removed: an embedded paste-end would end the paste early and
// let the rest of the text be read as key presses.
func bracketedPaste(text string) string {
	text = strings.ReplaceAll(text, pasteStart, "")
	text = strings.ReplaceAll(text, pasteEnd, "")
	return pasteStart + text + pasteEnd
}

func deliver(cfg DeliveryConfig, msg *Message) {
	if msg.Priority == PriorityInterrupt && !msg.Raw && cfg.IsMidTurn != nil && cfg.IsMidTurn() {
		// Only interrupt a turn that is actually running. Ctrl+C terminates some
		// harnesses when they are already idle, and a harness that is still
		// starting up has not put its PTY in raw mode yet, so the line discipline
		// turns ETX into SIGINT and kills it. Check the live state immediately
		// before writing ETX, and never send more than one for a message.
		// Blocked/user-prompt states are mid-turn and intentionally take this path.
		cfg.PtyWriter.Write([]byte{0x03})
		if cfg.SignalInterrupt != nil {
			cfg.SignalInterrupt()
		}
		if cfg.WaitForIdle != nil {
			ctx, cancel := context.WithTimeout(context.Background(), interruptWaitTimeout)
			cfg.WaitForIdle(ctx)
			cancel()
		} else {
			time.Sleep(200 * time.Millisecond)
		}
	}

	var text string
	if msg.FilePath == "" {
		// User input or raw keystrokes — send body directly.
		text = msg.Body
	} else if len(msg.Body) <= maxInlineBodyLen {
		// Structured message — inline short messages, reference long ones.
		text = fmt.Sprintf("[%s] %s", msg.Header, msg.Body)
	} else {
		text = fmt.Sprintf("[%s] Read %s", msg.Header, msg.FilePath)
	}
	if cfg.BracketedPaste && !msg.Raw {
		// Raw messages are exact keystrokes (e.g. a permission-prompt answer) and
		// must stay key presses, so only message text is sent as a paste.
		text = bracketedPaste(text)
	}
	cfg.PtyWriter.Write([]byte(text))
	// Delay before sending Enter so the child's UI framework can process
	// the typed text before the submit (same pattern as user Enter).
	time.Sleep(50 * time.Millisecond)
	cfg.PtyWriter.Write([]byte{'\r'})

	now := time.Now()
	msg.Status = StatusDelivered
	msg.DeliveredAt = &now

	if cfg.OnDeliver != nil {
		cfg.OnDeliver()
	}
}
