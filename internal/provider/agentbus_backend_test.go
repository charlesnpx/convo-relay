package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/charlesnpx/agentbus/engine"
	"github.com/charlesnpx/agentbus/engine/adapter/agycli"
	"github.com/charlesnpx/agentbus/engine/adapter/codexcli"
	"github.com/pelletier/go-toml/v2"
)

type fakeEmbeddedEngineBackend struct {
	name          string
	startSession  engine.Session
	startSessions []engine.Session
	resumeSession engine.Session
	startErr      error
	resumeErr     error
	startOptions  []engine.SessionOpts
	resumeCalls   []fakeEmbeddedResumeCall
}

type fakeEmbeddedResumeCall struct {
	id      string
	options engine.SessionOpts
}

func (b *fakeEmbeddedEngineBackend) Name() string {
	return b.name
}

func (b *fakeEmbeddedEngineBackend) Preflight(context.Context) (engine.Health, error) {
	return engine.Health{Backend: b.name}, nil
}

func (b *fakeEmbeddedEngineBackend) Start(_ context.Context, options engine.SessionOpts) (engine.Session, error) {
	b.startOptions = append(b.startOptions, options)
	if b.startErr != nil {
		return nil, b.startErr
	}
	if call := len(b.startOptions) - 1; call < len(b.startSessions) {
		return b.startSessions[call], nil
	}
	return b.startSession, nil
}

func (b *fakeEmbeddedEngineBackend) Resume(_ context.Context, id string, options engine.SessionOpts) (engine.Session, error) {
	b.resumeCalls = append(b.resumeCalls, fakeEmbeddedResumeCall{id: id, options: options})
	if b.resumeErr != nil {
		return nil, b.resumeErr
	}
	return b.resumeSession, nil
}

type fakeEmbeddedSession struct {
	id             string
	events         []engine.Event
	turnErr        error
	turnInputs     []engine.TurnInput
	interruptCalls int
	onTurn         func(context.Context, engine.TurnInput) (<-chan engine.Event, error)
	onInterrupt    func(context.Context) error
}

func (s *fakeEmbeddedSession) ID() string {
	return s.id
}

func (s *fakeEmbeddedSession) Turn(ctx context.Context, input engine.TurnInput) (<-chan engine.Event, error) {
	s.turnInputs = append(s.turnInputs, input)
	if s.onTurn != nil {
		return s.onTurn(ctx, input)
	}
	if s.turnErr != nil {
		return nil, s.turnErr
	}
	events := make(chan engine.Event, len(s.events))
	for _, event := range s.events {
		events <- event
	}
	close(events)
	return events, nil
}

func (s *fakeEmbeddedSession) Interrupt(ctx context.Context) error {
	s.interruptCalls++
	if s.onInterrupt != nil {
		return s.onInterrupt(ctx)
	}
	return nil
}

func TestEmbeddedCodexStateRoundTripAndValidation(t *testing.T) {
	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/initial", SlotConfig{}, &fakeEmbeddedEngineBackend{name: "codex"})
	initial := backend.SessionState()
	wantInitial := map[string]any{
		"thread_id":  "",
		"started":    false,
		"cwd":        "/initial",
		"profile_id": nil,
		"model":      nil,
		"effort":     nil,
	}
	if !reflect.DeepEqual(initial, wantInitial) {
		t.Fatalf("initial state = %#v, want %#v", initial, wantInitial)
	}
	if err := backend.RestoreState(initial, SlotConfig{}); err != nil {
		t.Fatalf("round-trip initial state: %v", err)
	}

	state := map[string]any{
		"thread_id":  "thread-restored",
		"started":    true,
		"cwd":        "/restored",
		"profile_id": "stored-profile",
		"model":      "stored-model",
		"effort":     "stored-effort",
	}
	if err := backend.RestoreState(state, SlotConfig{Model: "override-model"}); err != nil {
		t.Fatalf("restore state: %v", err)
	}
	wantRestored := map[string]any{
		"thread_id":  "thread-restored",
		"started":    true,
		"cwd":        "/restored",
		"profile_id": "stored-profile",
		"model":      "override-model",
		"effort":     "stored-effort",
	}
	if got := backend.SessionState(); !reflect.DeepEqual(got, wantRestored) {
		t.Fatalf("restored state = %#v, want %#v", got, wantRestored)
	}
	if err := backend.RestoreState(map[string]any{"started": true}, SlotConfig{}); err == nil || err.Error() != "started codex slots require thread_id" {
		t.Fatalf("missing thread error = %v", err)
	}
	if err := backend.RestoreState(map[string]any{"started": "yes"}, SlotConfig{}); err == nil || err.Error() != "started must be a bool" {
		t.Fatalf("invalid started error = %v", err)
	}
}

func TestEmbeddedClaudeStateRoundTripAndValidation(t *testing.T) {
	backend := newEmbeddedBackend("claude", t.TempDir(), "slot_1", "Claude Code", "/initial", SlotConfig{}, &fakeEmbeddedEngineBackend{name: "claude"})
	initial := backend.SessionState()
	if sessionID, ok := initial["session_id"].(string); !ok || sessionID == "" {
		t.Fatalf("initial session_id = %#v, want a non-empty string", initial["session_id"])
	}
	if initial["started"] != false || initial["cwd"] != "/initial" || initial["profile_id"] != nil || initial["model"] != nil || initial["effort"] != nil {
		t.Fatalf("initial claude state = %#v", initial)
	}
	if err := backend.RestoreState(initial, SlotConfig{}); err != nil {
		t.Fatalf("round-trip initial state: %v", err)
	}

	state := map[string]any{
		"session_id": "claude-restored",
		"started":    true,
		"cwd":        "/restored",
		"profile_id": "stored-profile",
		"model":      "stored-model",
		"effort":     "stored-effort",
	}
	if err := backend.RestoreState(state, SlotConfig{Effort: "override-effort"}); err != nil {
		t.Fatalf("restore state: %v", err)
	}
	wantRestored := map[string]any{
		"session_id": "claude-restored",
		"started":    true,
		"cwd":        "/restored",
		"profile_id": "stored-profile",
		"model":      "stored-model",
		"effort":     "override-effort",
	}
	if got := backend.SessionState(); !reflect.DeepEqual(got, wantRestored) {
		t.Fatalf("restored state = %#v, want %#v", got, wantRestored)
	}
	if err := backend.RestoreState(map[string]any{"started": true}, SlotConfig{}); err == nil || err.Error() != "session_id must be a non-empty string" {
		t.Fatalf("missing session error = %v", err)
	}
	if err := backend.RestoreState(map[string]any{"session_id": "nested/session"}, SlotConfig{}); err == nil || err.Error() != "session_id must be a safe path component" {
		t.Fatalf("unsafe session error = %v", err)
	}
	if err := backend.RestoreState(map[string]any{"session_id": "claude-id", "model": 7}, SlotConfig{}); err == nil || err.Error() != "model must be a string" {
		t.Fatalf("invalid model error = %v", err)
	}
}

func TestEmbeddedCodexUsesHomeOverlayAndLiveSession(t *testing.T) {
	engineBackend := &fakeEmbeddedEngineBackend{name: "codex"}
	originalFactory := newEmbeddedCodexEngine
	var captured codexcli.Options
	newEmbeddedCodexEngine = func(options codexcli.Options) engine.Backend {
		captured = options
		return engineBackend
	}
	t.Cleanup(func() {
		newEmbeddedCodexEngine = originalFactory
	})

	root := t.TempDir()
	session := &fakeEmbeddedSession{
		id: "session-id",
		events: []engine.Event{{
			Type: engine.EventTurnFinal,
			TurnFinal: &engine.TurnFinalObservation{
				BackendSessionID: "thread-confirmed",
				ReturnCodeKnown:  true,
			},
		}},
	}
	engineBackend.startSession = session
	backend := newEmbeddedCodexBackend(root, "slot_7", "Codex", "/workspace", SlotConfig{Model: "model-a", Effort: "high"})
	if captured.Binary != "codex" {
		t.Fatalf("binary = %q, want codex", captured.Binary)
	}
	// The overlay is independent of home seeding. Keep this fake-engine test
	// hermetic rather than consulting the operator's ~/.codex directory.
	backend.codexHomeReady = true

	for _, prompt := range []string{"first", "second"} {
		if _, err := backend.RunTurn(context.Background(), prompt, TurnOptions{TimeoutSeconds: 7}); err != nil {
			t.Fatalf("run %q: %v", prompt, err)
		}
	}
	if len(engineBackend.startOptions) != 1 {
		t.Fatalf("start calls = %d, want one", len(engineBackend.startOptions))
	}
	if len(engineBackend.resumeCalls) != 0 {
		t.Fatalf("resume calls = %#v, want none", engineBackend.resumeCalls)
	}
	startOptions := engineBackend.startOptions[0]
	wantHome := filepath.Join(root, "codex", "slot_7")
	if startOptions.EnvOverlay["CODEX_HOME"] != wantHome {
		t.Fatalf("CODEX_HOME overlay = %q, want %q", startOptions.EnvOverlay["CODEX_HOME"], wantHome)
	}
	if startOptions.CWD != "/workspace" || startOptions.Model != "model-a" || startOptions.Effort != "high" || startOptions.Timeout != 7*time.Second {
		t.Fatalf("start options = %#v", startOptions)
	}
	if len(session.turnInputs) != 2 {
		t.Fatalf("turn calls = %d, want two", len(session.turnInputs))
	}
	for i, prompt := range []string{"first", "second"} {
		input := session.turnInputs[i]
		if input.Prompt != prompt || input.Intent != engine.IntentEdit || input.Timeout != 7*time.Second {
			t.Fatalf("turn %d input = %#v", i, input)
		}
	}
	if got := backend.SessionState()["thread_id"]; got != "thread-confirmed" {
		t.Fatalf("thread_id = %#v, want provider-confirmed id", got)
	}
}

func TestEmbeddedBackendDropsErroredSessionAndResumesConfirmedID(t *testing.T) {
	failedSession := &fakeEmbeddedSession{
		id: "live-session-id",
		events: []engine.Event{{
			Type: engine.EventTurnFinal,
			TurnFinal: &engine.TurnFinalObservation{
				BackendSessionID: "thread-confirmed",
				ExecutionFailed:  true,
			},
		}},
	}
	resumedSession := &fakeEmbeddedSession{events: []engine.Event{{
		Type:      engine.EventTurnFinal,
		TurnFinal: &engine.TurnFinalObservation{BackendSessionID: "thread-confirmed"},
	}}}
	engineBackend := &fakeEmbeddedEngineBackend{
		name:          "codex",
		startSession:  failedSession,
		resumeSession: resumedSession,
	}
	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/workspace", SlotConfig{}, engineBackend)
	backend.codexHomeReady = true

	if _, err := backend.RunTurn(context.Background(), "first", TurnOptions{}); err == nil {
		t.Fatal("first turn succeeded, want an error")
	}
	if backend.session != nil {
		t.Fatalf("session = %#v after errored turn, want nil", backend.session)
	}
	if backend.sessionID != "thread-confirmed" || !backend.started {
		t.Fatalf("captured state = sessionID %q, started %t", backend.sessionID, backend.started)
	}

	if _, err := backend.RunTurn(context.Background(), "second", TurnOptions{}); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if len(engineBackend.startOptions) != 1 {
		t.Fatalf("start calls = %d, want one", len(engineBackend.startOptions))
	}
	if len(engineBackend.resumeCalls) != 1 || engineBackend.resumeCalls[0].id != "thread-confirmed" {
		t.Fatalf("resume calls = %#v, want one for thread-confirmed", engineBackend.resumeCalls)
	}
}

func TestEmbeddedBackendDropsRecoveredExecutionFailedSessionAndResumesConfirmedID(t *testing.T) {
	failedSession := &fakeEmbeddedSession{
		id: "live-session-id",
		events: []engine.Event{
			{Type: engine.EventAgentText, Text: "partial response"},
			{Type: engine.EventTurnFinal, TurnFinal: &engine.TurnFinalObservation{
				BackendSessionID: "thread-confirmed",
				ExecutionFailed:  true,
			}},
		},
	}
	resumedSession := &fakeEmbeddedSession{events: []engine.Event{{
		Type:      engine.EventTurnFinal,
		TurnFinal: &engine.TurnFinalObservation{BackendSessionID: "thread-confirmed"},
	}}}
	engineBackend := &fakeEmbeddedEngineBackend{
		name:          "codex",
		startSession:  failedSession,
		resumeSession: resumedSession,
	}
	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/workspace", SlotConfig{}, engineBackend)
	backend.codexHomeReady = true

	result, err := backend.RunTurn(context.Background(), "first", TurnOptions{})
	if err != nil {
		t.Fatalf("recovered turn: %v", err)
	}
	if result.Content != "partial response" || !result.Recovered || !result.ProviderResult.Recovered {
		t.Fatalf("recovered result = %#v", result)
	}
	if backend.session != nil {
		t.Fatalf("session = %#v after recovered execution failure, want nil", backend.session)
	}
	if backend.sessionID != "thread-confirmed" || !backend.started {
		t.Fatalf("captured state = sessionID %q, started %t", backend.sessionID, backend.started)
	}

	if _, err := backend.RunTurn(context.Background(), "second", TurnOptions{}); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if len(engineBackend.startOptions) != 1 {
		t.Fatalf("start calls = %d, want one", len(engineBackend.startOptions))
	}
	if len(engineBackend.resumeCalls) != 1 || engineBackend.resumeCalls[0].id != "thread-confirmed" {
		t.Fatalf("resume calls = %#v, want one for thread-confirmed", engineBackend.resumeCalls)
	}
}

func TestEmbeddedBackendDropsStalledSessionAndResumesConfirmedID(t *testing.T) {
	events := make(chan engine.Event, 1)
	stalledSession := &fakeEmbeddedSession{id: "live-session-id"}
	stalledSession.onTurn = func(context.Context, engine.TurnInput) (<-chan engine.Event, error) {
		return events, nil
	}
	stalledSession.onInterrupt = func(context.Context) error {
		events <- engine.Event{
			Type:      engine.EventTurnFinal,
			TurnFinal: &engine.TurnFinalObservation{BackendSessionID: "thread-confirmed"},
		}
		close(events)
		return nil
	}
	resumedSession := &fakeEmbeddedSession{events: []engine.Event{{
		Type:      engine.EventTurnFinal,
		TurnFinal: &engine.TurnFinalObservation{BackendSessionID: "thread-confirmed"},
	}}}
	engineBackend := &fakeEmbeddedEngineBackend{
		name:          "codex",
		startSession:  stalledSession,
		resumeSession: resumedSession,
	}
	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/workspace", SlotConfig{}, engineBackend)
	backend.codexHomeReady = true

	result, err := backend.RunTurn(context.Background(), "first", TurnOptions{StallTimeoutSeconds: 1})
	if err != nil {
		t.Fatalf("stalled turn: %v", err)
	}
	if result.Content != "[Codex stalled after 1s of no stream activity]" || !result.Stalled || !result.ProviderResult.Stalled || result.Recovered {
		t.Fatalf("stalled result = %#v", result)
	}
	if !reflect.DeepEqual(result.ProviderResult.Warnings, []string{"codex stalled - no stream activity for 1s, interrupting turn"}) {
		t.Fatalf("stalled warnings = %#v", result.ProviderResult.Warnings)
	}
	if stalledSession.interruptCalls != 1 {
		t.Fatalf("interrupt calls = %d, want one", stalledSession.interruptCalls)
	}
	if backend.session != nil {
		t.Fatalf("session = %#v after stalled turn, want nil", backend.session)
	}
	if backend.sessionID != "thread-confirmed" || !backend.started {
		t.Fatalf("captured state = sessionID %q, started %t", backend.sessionID, backend.started)
	}

	if _, err := backend.RunTurn(context.Background(), "second", TurnOptions{}); err != nil {
		t.Fatalf("resumed turn: %v", err)
	}
	if len(engineBackend.startOptions) != 1 {
		t.Fatalf("start calls = %d, want one", len(engineBackend.startOptions))
	}
	if len(engineBackend.resumeCalls) != 1 || engineBackend.resumeCalls[0].id != "thread-confirmed" {
		t.Fatalf("resume calls = %#v, want one for thread-confirmed", engineBackend.resumeCalls)
	}
}

func TestEmbeddedBackendRestartsAfterErroredTurnWithoutConfirmedID(t *testing.T) {
	failedSession := &fakeEmbeddedSession{}
	freshSession := &fakeEmbeddedSession{events: []engine.Event{{
		Type:      engine.EventTurnFinal,
		TurnFinal: &engine.TurnFinalObservation{},
	}}}
	engineBackend := &fakeEmbeddedEngineBackend{
		name:          "codex",
		startSessions: []engine.Session{failedSession, freshSession},
	}
	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/workspace", SlotConfig{}, engineBackend)
	backend.codexHomeReady = true

	if _, err := backend.RunTurn(context.Background(), "first", TurnOptions{}); err == nil {
		t.Fatal("first turn succeeded, want an error")
	}
	if backend.session != nil {
		t.Fatalf("session = %#v after errored turn, want nil", backend.session)
	}
	if backend.sessionID != "" || backend.started {
		t.Fatalf("captured state = sessionID %q, started %t, want no confirmed ID", backend.sessionID, backend.started)
	}

	if _, err := backend.RunTurn(context.Background(), "second", TurnOptions{}); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if len(engineBackend.startOptions) != 2 {
		t.Fatalf("start calls = %d, want two", len(engineBackend.startOptions))
	}
	if len(engineBackend.resumeCalls) != 0 {
		t.Fatalf("resume calls = %#v, want none", engineBackend.resumeCalls)
	}
}

func TestEmbeddedBackendReusesSuccessfulSessionAndForwardsTurnInput(t *testing.T) {
	session := &fakeEmbeddedSession{
		id: "session-id",
		events: []engine.Event{{
			Type:      engine.EventTurnFinal,
			TurnFinal: &engine.TurnFinalObservation{},
		}},
	}
	engineBackend := &fakeEmbeddedEngineBackend{name: "claude", startSession: session}
	backend := newEmbeddedBackend("claude", t.TempDir(), "slot_0", "Claude Code", "/workspace", SlotConfig{}, engineBackend)

	for _, prompt := range []string{"first", "second"} {
		if _, err := backend.RunTurn(context.Background(), prompt, TurnOptions{TimeoutSeconds: 9}); err != nil {
			t.Fatalf("run %q: %v", prompt, err)
		}
	}
	if len(engineBackend.startOptions) != 1 {
		t.Fatalf("start calls = %d, want one", len(engineBackend.startOptions))
	}
	if len(engineBackend.resumeCalls) != 0 {
		t.Fatalf("resume calls = %#v, want none", engineBackend.resumeCalls)
	}
	if len(session.turnInputs) != 2 {
		t.Fatalf("turn calls = %d, want two", len(session.turnInputs))
	}
	for i, prompt := range []string{"first", "second"} {
		input := session.turnInputs[i]
		if input.Prompt != prompt || input.Intent != engine.IntentEdit || input.Timeout != 9*time.Second {
			t.Fatalf("turn %d input = %#v", i, input)
		}
	}
}

func TestEmbeddedAgyStateRoundTripAndLiveSession(t *testing.T) {
	engineBackend := &fakeEmbeddedEngineBackend{name: "agy"}
	originalFactory := newEmbeddedAgyEngine
	var captured agycli.Options
	newEmbeddedAgyEngine = func(options agycli.Options) engine.Backend {
		captured = options
		return engineBackend
	}
	t.Cleanup(func() {
		newEmbeddedAgyEngine = originalFactory
	})

	root := t.TempDir()
	backend := newEmbeddedAgyBackend(root, "slot_0", "Antigravity", "/initial", SlotConfig{Model: "gemini-4-carbon", Effort: "low"})
	if captured.Binary != "agy" {
		t.Fatalf("binary = %q, want agy", captured.Binary)
	}
	initial := backend.SessionState()
	wantInitial := map[string]any{
		"session_id": "",
		"started":    false,
		"cwd":        "/initial",
		"profile_id": nil,
		"model":      "gemini-4-carbon",
		"effort":     "low",
	}
	if !reflect.DeepEqual(initial, wantInitial) {
		t.Fatalf("initial state = %#v, want %#v", initial, wantInitial)
	}
	if err := backend.RestoreState(initial, SlotConfig{}); err != nil {
		t.Fatalf("round-trip initial state: %v", err)
	}
	if err := backend.RestoreState(map[string]any{"started": true}, SlotConfig{}); err == nil || err.Error() != "started agy slots require session_id" {
		t.Fatalf("missing session error = %v", err)
	}
	if err := backend.RestoreState(map[string]any{"session_id": 7}, SlotConfig{}); err == nil || err.Error() != "session_id must be a string" {
		t.Fatalf("invalid session_id error = %v", err)
	}

	session := &fakeEmbeddedSession{
		id: "agy-session-1",
		events: []engine.Event{
			{Type: engine.EventResultMessage, Text: "ok"},
			{Type: engine.EventTurnFinal, TurnFinal: &engine.TurnFinalObservation{BackendSessionID: "agy-session-1", ReturnCodeKnown: true}},
		},
	}
	engineBackend.startSession = session
	resumedSession := &fakeEmbeddedSession{
		id: "agy-session-1",
		events: []engine.Event{
			{Type: engine.EventResultMessage, Text: "continued"},
			{Type: engine.EventTurnFinal, TurnFinal: &engine.TurnFinalObservation{BackendSessionID: "agy-session-1", ReturnCodeKnown: true}},
		},
	}
	engineBackend.resumeSession = resumedSession

	if _, err := backend.RunTurn(context.Background(), "first", TurnOptions{TimeoutSeconds: 10}); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	if len(engineBackend.startOptions) != 1 || len(engineBackend.startOptions[0].EnvOverlay) != 0 {
		t.Fatalf("start options = %#v, want 1 start with empty EnvOverlay", engineBackend.startOptions)
	}
	if got := backend.SessionState()["session_id"]; got != "agy-session-1" {
		t.Fatalf("session_id = %#v, want agy-session-1", got)
	}
	if err := backend.Cleanup(); err != nil {
		t.Fatalf("Cleanup() error = %v, want nil", err)
	}

	restored := newEmbeddedAgyBackend(root, "slot_0", "Antigravity", "/initial", SlotConfig{})
	if err := restored.RestoreState(backend.SessionState(), SlotConfig{}); err != nil {
		t.Fatalf("restore confirmed agy state: %v", err)
	}
	if _, err := restored.RunTurn(context.Background(), "second", TurnOptions{TimeoutSeconds: 10}); err != nil {
		t.Fatalf("resumed turn: %v", err)
	}
	if len(engineBackend.resumeCalls) != 1 || engineBackend.resumeCalls[0].id != "agy-session-1" {
		t.Fatalf("resume calls = %#v, want agy-session-1", engineBackend.resumeCalls)
	}
}

func TestEmbeddedBackendBlocksAfterCleanupFailure(t *testing.T) {
	for _, name := range []string{"agy", "codex", "claude"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			session := &fakeEmbeddedSession{id: "confirmed-session", events: []engine.Event{
				{Type: engine.EventResultMessage, Text: "accepted answer"},
				{Type: engine.EventTurnFinal, TurnFinal: &engine.TurnFinalObservation{CleanupFailed: true}},
			}}
			engineBackend := &fakeEmbeddedEngineBackend{name: name, startSession: session}
			backend := newEmbeddedBackend(name, root, "slot_0", name, "/workspace", SlotConfig{}, engineBackend)
			backend.codexHomeReady = true

			result, err := backend.RunTurn(context.Background(), "first", TurnOptions{})
			if err != nil || result.Content != "accepted answer" || !result.CleanupFailed {
				t.Fatalf("first turn = %#v, %v", result, err)
			}
			if _, err := backend.RunTurn(context.Background(), "second", TurnOptions{}); err == nil || !strings.Contains(err.Error(), "cleanup failed") {
				t.Fatalf("second turn error = %v, want cleanup failure", err)
			}
			if len(session.turnInputs) != 1 || len(engineBackend.startOptions) != 1 || len(engineBackend.resumeCalls) != 0 {
				t.Fatalf("turns=%d starts=%d resumes=%d", len(session.turnInputs), len(engineBackend.startOptions), len(engineBackend.resumeCalls))
			}

			freshEngine := &fakeEmbeddedEngineBackend{name: name}
			fresh := newEmbeddedBackend(name, root, "slot_0", name, "/workspace", SlotConfig{}, freshEngine)
			if err := fresh.RestoreState(backend.SessionState(), SlotConfig{}); err != nil {
				t.Fatalf("restore blocked state: %v", err)
			}
			if _, err := fresh.RunTurn(context.Background(), "continue", TurnOptions{}); err == nil || !strings.Contains(err.Error(), "cleanup failed") {
				t.Fatalf("restored turn error = %v, want cleanup failure", err)
			}
			if len(freshEngine.startOptions) != 0 || len(freshEngine.resumeCalls) != 0 {
				t.Fatalf("restored starts=%d resumes=%d", len(freshEngine.startOptions), len(freshEngine.resumeCalls))
			}
		})
	}
}

func TestEmbeddedBackendResetsProcessGroupIDBetweenTurns(t *testing.T) {
	root := t.TempDir()
	turnCount := 0
	session := &fakeEmbeddedSession{
		id: "persisted-session",
		onTurn: func(_ context.Context, input engine.TurnInput) (<-chan engine.Event, error) {
			turnCount++
			if turnCount == 1 {
				input.OnProcessStart(engine.ProcessRef{PID: 7001, PGID: 8001}, 7001)
			}
			events := make(chan engine.Event, 2)
			events <- engine.Event{Type: engine.EventResultMessage, Text: "ok"}
			events <- engine.Event{Type: engine.EventTurnFinal, TurnFinal: &engine.TurnFinalObservation{}}
			close(events)
			return events, nil
		},
	}
	engineBackend := &fakeEmbeddedEngineBackend{name: "codex", startSession: session}
	backend := newEmbeddedBackend("codex", root, "slot_0", "Codex", "/workspace", SlotConfig{}, engineBackend)
	backend.codexHomeReady = true

	first, err := backend.RunTurn(context.Background(), "first", TurnOptions{})
	if err != nil || first.ProcessGroupID != 8001 {
		t.Fatalf("first turn = %#v, %v; want ProcessGroupID=8001", first, err)
	}
	second, err := backend.RunTurn(context.Background(), "second", TurnOptions{})
	if err != nil || second.ProcessGroupID != 0 {
		t.Fatalf("second turn = %#v, %v; want ProcessGroupID=0 without reusing first turn pgid", second, err)
	}
}

func TestEmbeddedClaudeBackendUsesLegacyDefaultStallWatchdog(t *testing.T) {
	originalDefault := embeddedClaudeDefaultStallTimeout
	embeddedClaudeDefaultStallTimeout = 10 * time.Millisecond // Test-only override avoids a five-minute wait.
	t.Cleanup(func() {
		embeddedClaudeDefaultStallTimeout = originalDefault
	})

	events := make(chan engine.Event, 1)
	session := &fakeEmbeddedSession{}
	session.onTurn = func(context.Context, engine.TurnInput) (<-chan engine.Event, error) {
		return events, nil
	}
	session.onInterrupt = func(context.Context) error {
		events <- engine.Event{Type: engine.EventTurnFinal, TurnFinal: &engine.TurnFinalObservation{}}
		close(events)
		return nil
	}
	engineBackend := &fakeEmbeddedEngineBackend{name: "claude", startSession: session}
	backend := newEmbeddedBackend("claude", t.TempDir(), "slot_0", "Claude Code", "/workspace", SlotConfig{}, engineBackend)

	result, err := backend.RunTurn(context.Background(), "first", TurnOptions{})
	if err != nil {
		t.Fatalf("stalled turn: %v", err)
	}
	if result.Content != "[Claude Code stalled after 300s of no stream activity]" || !result.Stalled || !result.ProviderResult.Stalled || result.Recovered {
		t.Fatalf("stalled result = %#v", result)
	}
	if !reflect.DeepEqual(result.ProviderResult.Warnings, []string{"claude stalled - no stream activity for 300s, interrupting turn"}) {
		t.Fatalf("stalled warnings = %#v", result.ProviderResult.Warnings)
	}
	if session.interruptCalls != 1 {
		t.Fatalf("interrupt calls = %d, want one", session.interruptCalls)
	}
}

func TestEmbeddedBackendResumesRestoredSessionLazily(t *testing.T) {
	resumedSession := &fakeEmbeddedSession{events: []engine.Event{{
		Type: engine.EventTurnFinal,
		TurnFinal: &engine.TurnFinalObservation{
			BackendSessionID: "thread-restored",
			ReturnCodeKnown:  true,
		},
	}}}
	engineBackend := &fakeEmbeddedEngineBackend{name: "codex", resumeSession: resumedSession}
	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/workspace", SlotConfig{}, engineBackend)
	if err := backend.RestoreState(map[string]any{"thread_id": "thread-restored", "started": true}, SlotConfig{}); err != nil {
		t.Fatalf("restore state: %v", err)
	}
	if _, err := backend.RunTurn(context.Background(), "continue", TurnOptions{}); err != nil {
		t.Fatalf("run restored turn: %v", err)
	}
	if len(engineBackend.startOptions) != 0 {
		t.Fatalf("start calls = %d, want none", len(engineBackend.startOptions))
	}
	if len(engineBackend.resumeCalls) != 1 || engineBackend.resumeCalls[0].id != "thread-restored" {
		t.Fatalf("resume calls = %#v", engineBackend.resumeCalls)
	}
	if got, want := engineBackend.resumeCalls[0].options.EnvOverlay["CODEX_HOME"], backend.codexHome; got != want {
		t.Fatalf("resumed CODEX_HOME = %q, want %q", got, want)
	}
	if len(resumedSession.turnInputs) != 1 || resumedSession.turnInputs[0].Prompt != "continue" || resumedSession.turnInputs[0].Intent != engine.IntentEdit {
		t.Fatalf("resumed turn inputs = %#v", resumedSession.turnInputs)
	}
}

func TestEmbeddedTurnReturnsContextCancellation(t *testing.T) {
	started := make(chan struct{})
	session := &fakeEmbeddedSession{
		onTurn: func(ctx context.Context, _ engine.TurnInput) (<-chan engine.Event, error) {
			events := make(chan engine.Event, 1)
			close(started)
			go func() {
				<-ctx.Done()
				events <- engine.Event{Type: engine.EventTurnFinal, TurnFinal: &engine.TurnFinalObservation{Canceled: true}}
				close(events)
			}()
			return events, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type turnOutcome struct {
		err error
	}
	done := make(chan turnOutcome, 1)
	go func() {
		_, _, err := runEmbeddedTurn(ctx, session, "codex", "Codex", "wait", 0, 0)
		done <- turnOutcome{err: err}
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start")
	}
	select {
	case outcome := <-done:
		if !errors.Is(outcome.err, context.Canceled) {
			t.Fatalf("cancellation error = %v, want context.Canceled", outcome.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not return after cancellation")
	}
}

func TestEmbeddedCodexEnsureHomeSymlinksAuthAndSanitizesConfig(t *testing.T) {
	realCodexHome := t.TempDir()
	t.Setenv("CODEX_HOME", realCodexHome)

	authPath := filepath.Join(realCodexHome, "auth.json")
	if err := os.WriteFile(authPath, []byte(`{"token":"abc"}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realCodexHome, "history.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write history.jsonl: %v", err)
	}
	originalConfig := strings.Join([]string{
		`model = "gpt-5.4"`,
		`model_provider = "custom"`,
		`model_reasoning_effort = "high"`,
		`approval_policy = "never"`,
		``,
		`[features]`,
		`multi_agent = true`,
		`shell_snapshot = true`,
		``,
		`[profiles.review]`,
		`model = "o3"`,
		``,
	}, "\n")
	realConfigPath := filepath.Join(realCodexHome, "config.toml")
	if err := os.WriteFile(realConfigPath, []byte(originalConfig), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	sessionRoot := t.TempDir()
	backend := newEmbeddedBackend("codex", sessionRoot, "slot_0", "Codex", "/workspace", SlotConfig{}, &fakeEmbeddedEngineBackend{name: "codex"})
	if err := os.MkdirAll(backend.codexHome, 0o755); err != nil {
		t.Fatalf("mkdir codex home: %v", err)
	}
	dstConfigPath := filepath.Join(backend.codexHome, "config.toml")
	if err := os.Symlink(realConfigPath, dstConfigPath); err != nil {
		t.Fatalf("seed legacy config symlink: %v", err)
	}

	if err := backend.ensureCodexHome(); err != nil {
		t.Fatalf("ensureCodexHome: %v", err)
	}

	authDst := filepath.Join(backend.codexHome, "auth.json")
	authInfo, err := os.Lstat(authDst)
	if err != nil {
		t.Fatalf("lstat auth.json: %v", err)
	}
	if authInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("auth.json mode = %v, want symlink", authInfo.Mode())
	}
	authTarget, err := os.Readlink(authDst)
	if err != nil || authTarget != authPath {
		t.Fatalf("auth.json link = %q (%v), want %q", authTarget, err, authPath)
	}
	if _, err := os.Lstat(filepath.Join(backend.codexHome, "history.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("unexpected history.jsonl in isolated codex home: %v", err)
	}

	cfgInfo, err := os.Lstat(dstConfigPath)
	if err != nil {
		t.Fatalf("lstat config.toml: %v", err)
	}
	if cfgInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("config.toml mode = %v, want regular file", cfgInfo.Mode())
	}
	gotRaw, err := os.ReadFile(dstConfigPath)
	if err != nil {
		t.Fatalf("read sanitized config.toml: %v", err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(gotRaw, &parsed); err != nil {
		t.Fatalf("unmarshal sanitized config.toml: %v", err)
	}
	for _, removed := range []string{"model", "model_provider", "model_reasoning_effort"} {
		if _, exists := parsed[removed]; exists {
			t.Fatalf("sanitized config retained top-level %q: %#v", removed, parsed)
		}
	}
	if parsed["approval_policy"] != "never" {
		t.Fatalf("approval_policy = %#v, want never", parsed["approval_policy"])
	}
	features, ok := parsed["features"].(map[string]any)
	if !ok {
		t.Fatalf("features = %#v, want table", parsed["features"])
	}
	if features["multi_agent"] != false || features["shell_snapshot"] != true {
		t.Fatalf("features = %#v", features)
	}
	profiles, ok := parsed["profiles"].(map[string]any)
	if !ok {
		t.Fatalf("profiles = %#v, want table", parsed["profiles"])
	}
	review, ok := profiles["review"].(map[string]any)
	if !ok || review["model"] != "o3" {
		t.Fatalf("profiles.review = %#v, want model=o3", profiles["review"])
	}

	realAfter, err := os.ReadFile(realConfigPath)
	if err != nil {
		t.Fatalf("read real config.toml: %v", err)
	}
	if string(realAfter) != originalConfig {
		t.Fatalf("real user config.toml was modified")
	}
}

func TestEmbeddedCodexEnsureHomeWithoutUserConfigDisablesMultiAgent(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	t.Setenv("HOME", t.TempDir())

	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/workspace", SlotConfig{}, &fakeEmbeddedEngineBackend{name: "codex"})
	if err := backend.ensureCodexHome(); err != nil {
		t.Fatalf("ensureCodexHome: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(backend.codexHome, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("auth.json = %v, want not exist", err)
	}
	raw, err := os.ReadFile(filepath.Join(backend.codexHome, "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal config.toml: %v", err)
	}
	features, ok := parsed["features"].(map[string]any)
	if !ok || features["multi_agent"] != false {
		t.Fatalf("features = %#v, want multi_agent=false", parsed["features"])
	}
}

func TestEmbeddedCodexEnsureHomeReturnsErrorOnInvalidConfig(t *testing.T) {
	realCodexHome := t.TempDir()
	t.Setenv("CODEX_HOME", realCodexHome)
	if err := os.WriteFile(filepath.Join(realCodexHome, "config.toml"), []byte("model = [broken\n"), 0o600); err != nil {
		t.Fatalf("write invalid config.toml: %v", err)
	}

	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/workspace", SlotConfig{}, &fakeEmbeddedEngineBackend{name: "codex"})
	if err := backend.ensureCodexHome(); err == nil {
		t.Fatal("ensureCodexHome succeeded on invalid TOML, want error")
	}
	if backend.codexHomeReady {
		t.Fatal("codexHomeReady = true after error, want false")
	}
}

func TestEmbeddedCodexEnsureHomeResolvesRelativeCodexHomeAndReplacesDanglingAuthLink(t *testing.T) {
	baseDir := t.TempDir()
	t.Chdir(baseDir)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}

	relCodexHome := "rel-codex"
	if err := os.MkdirAll(relCodexHome, 0o755); err != nil {
		t.Fatalf("mkdir relative codex home: %v", err)
	}
	authContent := `{"token":"rel-token"}`
	if err := os.WriteFile(filepath.Join(relCodexHome, "auth.json"), []byte(authContent), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(relCodexHome, "config.toml"), []byte("model = \"gpt-5.4\"\napproval_policy = \"on-request\"\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	t.Setenv("CODEX_HOME", relCodexHome)

	backend := newEmbeddedBackend("codex", t.TempDir(), "slot_0", "Codex", "/workspace", SlotConfig{}, &fakeEmbeddedEngineBackend{name: "codex"})
	if err := os.MkdirAll(backend.codexHome, 0o755); err != nil {
		t.Fatalf("mkdir isolated codex home: %v", err)
	}
	authDst := filepath.Join(backend.codexHome, "auth.json")
	if err := os.Symlink(filepath.Join(relCodexHome, "auth.json"), authDst); err != nil {
		t.Fatalf("seed dangling auth symlink: %v", err)
	}

	if err := backend.ensureCodexHome(); err != nil {
		t.Fatalf("ensureCodexHome: %v", err)
	}

	wantAuthTarget := filepath.Join(wd, relCodexHome, "auth.json")
	gotTarget, err := os.Readlink(authDst)
	if err != nil || gotTarget != wantAuthTarget {
		t.Fatalf("auth.json symlink = %q (%v), want %q", gotTarget, err, wantAuthTarget)
	}
	gotAuth, err := os.ReadFile(authDst)
	if err != nil || string(gotAuth) != authContent {
		t.Fatalf("read auth.json through symlink = %q (%v), want %q", string(gotAuth), err, authContent)
	}

	rawConfig, err := os.ReadFile(filepath.Join(backend.codexHome, "config.toml"))
	if err != nil {
		t.Fatalf("read sanitized config.toml: %v", err)
	}
	var parsed map[string]any
	if err := toml.Unmarshal(rawConfig, &parsed); err != nil {
		t.Fatalf("unmarshal sanitized config.toml: %v", err)
	}
	if _, exists := parsed["model"]; exists {
		t.Fatalf("sanitized config retained model: %#v", parsed)
	}
	if parsed["approval_policy"] != "on-request" {
		t.Fatalf("approval_policy = %#v, want on-request", parsed["approval_policy"])
	}
	features, ok := parsed["features"].(map[string]any)
	if !ok || features["multi_agent"] != false {
		t.Fatalf("features = %#v, want multi_agent=false", parsed["features"])
	}
}
