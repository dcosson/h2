package message

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"h2/internal/config"
)

// threadSafeBuffer is a bytes.Buffer safe for concurrent Write calls.
type threadSafeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *threadSafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *threadSafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDeliver_RawInput(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "raw-1",
		From:      "user",
		Priority:  PriorityNormal,
		Body:      "echo hello",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	out := buf.String()
	if !strings.Contains(out, "echo hello") {
		t.Fatalf("expected raw body 'echo hello' in output, got %q", out)
	}
	if strings.Contains(out, "[h2-message") {
		t.Fatal("raw input should not contain [h2-message header")
	}
	if !strings.HasSuffix(out, "\r") {
		t.Fatal("expected output to end with \\r")
	}
}

func TestDeliver_InterAgentMessage(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "msg-1",
		From:      "agent-a",
		Priority:  PriorityNormal,
		Body:      "do something",
		FilePath:  "/tmp/test-msg.md",
		Header:    "h2 message from: agent-a",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	out := buf.String()
	if !strings.Contains(out, "[h2 message from: agent-a] do something") {
		t.Fatalf("expected h2-message header in output, got %q", out)
	}
}

func TestDeliver_InterAgentMessage_LongBody(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	longBody := strings.Repeat("x", 301)
	msg := &Message{
		ID:        "msg-long",
		From:      "agent-a",
		Priority:  PriorityNormal,
		Body:      longBody,
		FilePath:  "/tmp/test-long.md",
		Header:    "h2 message from: agent-a",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	out := buf.String()
	if !strings.Contains(out, "[h2 message from: agent-a] Read /tmp/test-long.md") {
		t.Fatalf("expected file path reference for long body, got %q", out)
	}
	if strings.Contains(out, longBody) {
		t.Fatal("long body should not be inlined")
	}
}

func TestDeliver_InterAgentMessage_Interrupt(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "msg-2",
		From:      "agent-a",
		Priority:  PriorityInterrupt,
		Body:      "urgent task",
		FilePath:  "/tmp/test-urgent.md",
		Header:    "URGENT h2 message from: agent-a",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		WaitForIdle: func(ctx context.Context) bool {
			return true
		},
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	out := buf.String()
	if strings.Contains(out, "\x03") {
		t.Fatal("idle agent received Ctrl+C")
	}
	if !strings.Contains(out, "[URGENT h2 message from: agent-a] urgent task") {
		t.Fatalf("expected URGENT h2 message header in output, got %q", out)
	}
}

func TestDeliver_InterruptAlreadyIdleDoesNotSendCtrlC(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "int-1",
		From:      "user",
		Priority:  PriorityInterrupt,
		Body:      "urgent",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	waitCalls := 0
	interruptCalls := 0
	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		WaitForIdle: func(ctx context.Context) bool {
			waitCalls++
			return true // idle immediately
		},
		SignalInterrupt: func() {
			interruptCalls++
		},
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	out := buf.String()
	if strings.Contains(out, "\x03") {
		t.Fatal("idle agent received Ctrl+C")
	}
	// Should have sent the body.
	if !strings.Contains(out, "urgent") {
		t.Fatalf("expected body in output, got %q", out)
	}
	if waitCalls != 0 {
		t.Fatalf("WaitForIdle called %d times for an already-idle agent, want 0", waitCalls)
	}
	if interruptCalls != 0 {
		t.Fatalf("SignalInterrupt called %d times for an already-idle agent, want 0", interruptCalls)
	}
}

func TestDeliver_InterruptRechecksIdleImmediatelyBeforeCtrlC(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})
	q.Enqueue(&Message{
		ID:        "int-became-idle",
		Priority:  PriorityInterrupt,
		Body:      "urgent",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	})

	midTurn := true
	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle: func() bool {
			// Active at dequeue; the turn finishes before the pre-interrupt check.
			midTurn = false
			return false
		},
		IsMidTurn: func() bool { return midTurn },
		OnDeliver: func() { delivered <- struct{}{} },
		Stop:      stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	if out := buf.String(); strings.Contains(out, "\x03") {
		t.Fatalf("agent that became idle before delivery received Ctrl+C: %q", out)
	}
}

// Regression: an interrupt-priority schedule firing while Claude Code was still
// starting wrote Ctrl+C before Claude put its PTY in raw mode, so the line
// discipline delivered SIGINT and killed it. A starting agent is neither idle
// nor mid-turn, and must get the message without Ctrl+C.
func TestDeliver_InterruptStartingAgentDoesNotSendCtrlC(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})
	q.Enqueue(&Message{
		ID:        "int-starting",
		Priority:  PriorityInterrupt,
		Body:      "scheduled",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	})

	interruptCalls := 0
	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:           q,
		PtyWriter:       &buf,
		IsIdle:          func() bool { return false },
		IsMidTurn:       func() bool { return false },
		WaitForIdle:     func(ctx context.Context) bool { return true },
		SignalInterrupt: func() { interruptCalls++ },
		OnDeliver:       func() { delivered <- struct{}{} },
		Stop:            stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	out := buf.String()
	if strings.Contains(out, "\x03") {
		t.Fatalf("starting agent received Ctrl+C: %q", out)
	}
	if interruptCalls != 0 {
		t.Fatalf("SignalInterrupt called %d times for a starting agent, want 0", interruptCalls)
	}
	if !strings.Contains(out, "scheduled") {
		t.Fatalf("expected body in output, got %q", out)
	}
}

func TestDeliver_InterruptNonIdleSendsOneCtrlCEvenWhenWaitTimesOut(t *testing.T) {
	old := interruptWaitTimeout
	interruptWaitTimeout = 1 * time.Millisecond
	t.Cleanup(func() { interruptWaitTimeout = old })

	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "int-2",
		From:      "user",
		Priority:  PriorityInterrupt,
		Body:      "urgent",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	waitCalls := 0
	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return false },
		IsMidTurn: func() bool { return true },
		IsBlocked: func() bool { return true },
		WaitForIdle: func(ctx context.Context) bool {
			waitCalls++
			// Never go idle — context will time out.
			<-ctx.Done()
			return false
		},
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	if waitCalls != 1 {
		t.Fatalf("expected exactly 1 WaitForIdle call, got %d", waitCalls)
	}
	// Should still have delivered the message body.
	out := buf.String()
	if !strings.Contains(out, "urgent") {
		t.Fatalf("expected body in output after interrupt wait timed out, got %q", out)
	}
	ctrlCCount := strings.Count(out, "\x03")
	if ctrlCCount != 1 {
		t.Fatalf("expected exactly 1 Ctrl+C, got %d", ctrlCCount)
	}
}

func TestDeliver_InterruptCallsNoteInterrupt(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "int-ni-1",
		From:      "user",
		Priority:  PriorityInterrupt,
		Body:      "urgent",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	interruptCalls := 0
	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return false },
		IsMidTurn: func() bool { return true },
		WaitForIdle: func(ctx context.Context) bool {
			return true
		},
		SignalInterrupt: func() {
			interruptCalls++
		},
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	if interruptCalls != 1 {
		t.Fatalf("expected 1 SignalInterrupt call, got %d", interruptCalls)
	}
}

func TestDeliver_NormalDoesNotCallNoteInterrupt(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "n-ni-1",
		From:      "user",
		Priority:  PriorityNormal,
		Body:      "hello",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	interruptCalls := 0
	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		SignalInterrupt: func() {
			interruptCalls++
		},
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	if interruptCalls != 0 {
		t.Fatalf("SignalInterrupt should not be called for normal priority, got %d calls", interruptCalls)
	}
}

func TestEnqueueRaw_BypassesBlockedAndNoPrefix(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	// EnqueueRaw should create a message with interrupt priority and no file path.
	id := EnqueueRaw(q, "y")
	if id == "" {
		t.Fatal("expected non-empty message ID")
	}

	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return false },
		IsBlocked: func() bool { return true }, // agent is blocked on permission
		WaitForIdle: func(ctx context.Context) bool {
			return true // go idle immediately after Ctrl+C
		},
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out — raw message should bypass blocked check")
	}
	close(stop)

	out := buf.String()
	// Should NOT contain Ctrl+C despite using interrupt priority.
	if strings.Contains(out, "\x03") {
		t.Fatal("raw message should not send Ctrl+C")
	}
	// Should NOT contain the [h2 message from: ...] prefix.
	if strings.Contains(out, "[h2 message") || strings.Contains(out, "[URGENT") {
		t.Fatalf("raw message should not have prefix, got %q", out)
	}
	// Should contain the body followed by \r.
	if !strings.Contains(out, "y") {
		t.Fatalf("expected body 'y' in output, got %q", out)
	}
	if !strings.HasSuffix(out, "\r") {
		t.Fatal("expected output to end with \\r")
	}
}

func TestPrepareMessage_UsesH2Dir(t *testing.T) {
	// Create a custom h2 dir.
	customH2Dir := filepath.Join(t.TempDir(), "custom-h2")
	if err := os.MkdirAll(customH2Dir, 0o755); err != nil {
		t.Fatalf("create custom h2 dir: %v", err)
	}
	if err := config.WriteMarker(customH2Dir); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	t.Setenv("H2_DIR", customH2Dir)
	config.ResetResolveCache()
	t.Cleanup(config.ResetResolveCache)

	q := NewMessageQueue()
	_, err := PrepareMessage(q, "test-agent", "sender", "hello", PriorityNormal)
	if err != nil {
		t.Fatalf("PrepareMessage: %v", err)
	}

	// Message file should be under customH2Dir/messages/test-agent/.
	msgDir := filepath.Join(customH2Dir, "messages", "test-agent")
	entries, err := os.ReadDir(msgDir)
	if err != nil {
		t.Fatalf("read message dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 message file, got %d", len(entries))
	}
}

func TestDeliver_ExpectsResponse_Format(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:              "msg-er",
		From:            "agent-a",
		Priority:        PriorityNormal,
		Body:            "check coverage",
		FilePath:        "/tmp/test-er.md",
		Header:          "h2 message from: agent-a (response expected, id: a1b2c3d4)",
		ExpectsResponse: true,
		TriggerID:       "a1b2c3d4",
		Status:          StatusQueued,
		CreatedAt:       time.Now(),
	}
	q.Enqueue(msg)

	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	out := buf.String()
	expected := "[h2 message from: agent-a (response expected, id: a1b2c3d4)] check coverage"
	if !strings.Contains(out, expected) {
		t.Fatalf("expected annotation in output.\nwant: %s\ngot:  %s", expected, out)
	}
}

func TestDeliver_NormalMessage_NoAnnotation(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "msg-no-er",
		From:      "agent-a",
		Priority:  PriorityNormal,
		Body:      "just a message",
		FilePath:  "/tmp/test-no-er.md",
		Header:    "h2 message from: agent-a",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	out := buf.String()
	if strings.Contains(out, "response expected") {
		t.Fatalf("normal message should not have expects-response annotation, got %q", out)
	}
	if !strings.Contains(out, "[h2 message from: agent-a] just a message") {
		t.Fatalf("expected normal format, got %q", out)
	}
}

func TestDeliver_NormalNoWaitForIdle(t *testing.T) {
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})

	msg := &Message{
		ID:        "n-1",
		From:      "user",
		Priority:  PriorityNormal,
		Body:      "hello",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}
	q.Enqueue(msg)

	waitCalls := 0
	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:     q,
		PtyWriter: &buf,
		IsIdle:    func() bool { return true },
		WaitForIdle: func(ctx context.Context) bool {
			waitCalls++
			return true
		},
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)

	if waitCalls != 0 {
		t.Fatalf("WaitForIdle should not be called for normal priority, got %d calls", waitCalls)
	}
}

// deliverOne runs the delivery loop for a single queued message and returns
// everything written to the PTY.
func deliverOne(t *testing.T, msg *Message, bracketedPaste bool) string {
	t.Helper()
	var buf threadSafeBuffer
	q := NewMessageQueue()
	stop := make(chan struct{})
	q.Enqueue(msg)

	delivered := make(chan struct{}, 1)
	go RunDelivery(DeliveryConfig{
		Queue:          q,
		PtyWriter:      &buf,
		BracketedPaste: bracketedPaste,
		IsIdle:         func() bool { return true },
		OnDeliver: func() {
			select {
			case delivered <- struct{}{}:
			default:
			}
		},
		Stop: stop,
	})

	select {
	case <-delivered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery timed out")
	}
	close(stop)
	return buf.String()
}

func TestDeliver_BracketedPaste_InterAgentMessage(t *testing.T) {
	out := deliverOne(t, &Message{
		ID:        "msg-bp",
		From:      "agent-a",
		Priority:  PriorityNormal,
		Body:      "do something",
		FilePath:  "/tmp/test-msg.md",
		Header:    "h2 message from: agent-a",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}, true)

	want := "\x1b[200~[h2 message from: agent-a] do something\x1b[201~\r"
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

func TestDeliver_BracketedPaste_UserInput(t *testing.T) {
	out := deliverOne(t, &Message{
		ID:        "user-bp",
		From:      "user",
		Priority:  PriorityNormal,
		Body:      "fix the bug",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}, true)

	want := "\x1b[200~fix the bug\x1b[201~\r"
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

func TestDeliver_BracketedPaste_RawKeystrokesNotWrapped(t *testing.T) {
	// Raw messages are exact keystrokes (e.g. answering a permission prompt);
	// wrapping them in a paste would stop them acting as key presses.
	out := deliverOne(t, &Message{
		ID:        "raw-bp",
		Priority:  PriorityInterrupt,
		Body:      "y",
		Raw:       true,
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}, true)

	if out != "y\r" {
		t.Fatalf("output = %q, want %q", out, "y\r")
	}
}

func TestDeliver_BracketedPaste_StripsEmbeddedPasteMarkers(t *testing.T) {
	// A body containing the paste-end marker would end the paste early and
	// let the rest be read as key presses, so paste markers are removed.
	out := deliverOne(t, &Message{
		ID:        "user-bp-markers",
		From:      "user",
		Priority:  PriorityNormal,
		Body:      "a\x1b[201~b\x1b[200~c",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}, true)

	want := "\x1b[200~abc\x1b[201~\r"
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

func TestDeliver_NoBracketedPaste_Unwrapped(t *testing.T) {
	out := deliverOne(t, &Message{
		ID:        "user-plain",
		From:      "user",
		Priority:  PriorityNormal,
		Body:      "fix the bug",
		Status:    StatusQueued,
		CreatedAt: time.Now(),
	}, false)

	if out != "fix the bug\r" {
		t.Fatalf("output = %q, want %q", out, "fix the bug\r")
	}
}
