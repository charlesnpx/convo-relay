package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charlesnpx/agentbus/engine"
	"github.com/charlesnpx/agentbus/engine/adapter/agycli"
	"github.com/charlesnpx/agentbus/engine/adapter/claudecli"
	"github.com/charlesnpx/agentbus/engine/adapter/codexcli"
	"github.com/pelletier/go-toml/v2"
)

var newEmbeddedAgyEngine = func(options agycli.Options) engine.Backend {
	return agycli.New(options)
}

var newEmbeddedCodexEngine = func(options codexcli.Options) engine.Backend {
	return codexcli.New(options)
}

var newEmbeddedClaudeEngine = func(options claudecli.Options) engine.Backend {
	return claudecli.New(options)
}

// claudeDefaultStallTimeoutSeconds is the current 300-second default when no
// positive Claude stall timeout is configured.
const claudeDefaultStallTimeoutSeconds = 300

// embeddedClaudeDefaultStallTimeout retains the current default. Tests may
// temporarily override this package variable to exercise the watchdog quickly.
var embeddedClaudeDefaultStallTimeout = time.Duration(claudeDefaultStallTimeoutSeconds) * time.Second

// embeddedBackend adapts one in-process AgentBus backend to the runner's
// persisted slot interface. The engine owns process supervision; this wrapper
// owns only the runner-visible session state and per-slot environment overlay.
type embeddedBackend struct {
	engineBackend  engine.Backend
	backendName    string
	sessionRoot    string
	slotID         string
	label          string
	cwd            string
	profileID      string
	model          string
	effort         string
	sessionID      string
	started        bool
	session        engine.Session
	cleanupFailed  bool
	processGroupID atomic.Int64

	codexHome      string
	codexHomeReady bool
}

func newEmbeddedAgyBackend(sessionRoot string, slotID string, label string, cwd string, config SlotConfig) *embeddedBackend {
	return newEmbeddedBackend(
		"agy",
		sessionRoot,
		slotID,
		label,
		cwd,
		config,
		newEmbeddedAgyEngine(agycli.Options{
			Binary:           "agy",
			SupportedModels:  nil,
			SupportedEfforts: nil,
		}),
	)
}

func newEmbeddedCodexBackend(sessionRoot string, slotID string, label string, cwd string, config SlotConfig) *embeddedBackend {
	return newEmbeddedBackend(
		"codex",
		sessionRoot,
		slotID,
		label,
		cwd,
		config,
		newEmbeddedCodexEngine(codexcli.Options{
			Binary:           "codex",
			SupportedModels:  nil,
			SupportedEfforts: nil,
		}),
	)
}

func newEmbeddedClaudeBackend(sessionRoot string, slotID string, label string, cwd string, config SlotConfig) *embeddedBackend {
	return newEmbeddedBackend(
		"claude",
		sessionRoot,
		slotID,
		label,
		cwd,
		config,
		newEmbeddedClaudeEngine(claudecli.Options{
			Binary:           "claude",
			SupportedModels:  nil,
			SupportedEfforts: nil,
		}),
	)
}

func newEmbeddedBackend(backendName string, sessionRoot string, slotID string, label string, cwd string, config SlotConfig, engineBackend engine.Backend) *embeddedBackend {
	if cwd == "" {
		cwd = sessionRoot
	}
	backend := &embeddedBackend{
		engineBackend: engineBackend,
		backendName:   backendName,
		sessionRoot:   sessionRoot,
		slotID:        slotID,
		label:         label,
		cwd:           cwd,
		profileID:     config.ProfileID,
		model:         config.Model,
		effort:        config.Effort,
	}
	if backendName == "codex" {
		backend.codexHome = filepath.Join(sessionRoot, "codex", slotID)
	}
	if backendName == "claude" {
		// Keep Claude's initial persisted state wire-compatible with the
		// subprocess backend. AgentBus Start supplies the provider-confirmed ID.
		sessionID, err := newUUID()
		if err != nil {
			sessionID = fmt.Sprintf("relay-%d", time.Now().UnixNano())
		}
		backend.sessionID = sessionID
	}
	return backend
}

func (b *embeddedBackend) Name() string {
	return b.backendName
}

func (b *embeddedBackend) SlotID() string {
	return b.slotID
}

func (b *embeddedBackend) Label() string {
	return b.label
}

func (b *embeddedBackend) RunTurn(ctx context.Context, prompt string, options TurnOptions) (TurnResult, error) {
	if err := ctx.Err(); err != nil {
		return TurnResult{}, err
	}
	if b.cleanupFailed {
		return TurnResult{}, fmt.Errorf("%s conversation is blocked: cleanup failed and process retirement is unconfirmed", b.label)
	}
	if b.backendName == "codex" {
		if err := b.ensureCodexHome(); err != nil {
			return TurnResult{}, err
		}
	}
	sessionOptions := b.sessionOptions(options.TimeoutSeconds)
	if b.session == nil {
		var (
			session engine.Session
			err     error
		)
		if b.started && b.sessionID != "" {
			session, err = b.engineBackend.Resume(ctx, b.sessionID, sessionOptions)
		} else {
			session, err = b.engineBackend.Start(ctx, sessionOptions)
		}
		if err != nil {
			return TurnResult{}, err
		}
		b.session = session
	}

	stallTimeoutSeconds := options.StallTimeoutSeconds
	watchdogTimeout := embeddedTurnTimeout(stallTimeoutSeconds)
	if b.backendName == "claude" && stallTimeoutSeconds <= 0 {
		stallTimeoutSeconds = claudeDefaultStallTimeoutSeconds
		watchdogTimeout = embeddedClaudeDefaultStallTimeout
	}
	b.processGroupID.Store(0)
	result, final, err := runEmbeddedTurnWithProcessGroup(ctx, b.session, b.backendName, b.label, prompt, options.TimeoutSeconds, stallTimeoutSeconds, watchdogTimeout, func(pgid int) {
		if pgid > 0 {
			b.processGroupID.Store(int64(pgid))
		}
		if options.OnProcessGroup != nil {
			options.OnProcessGroup(pgid)
		}
	})
	if result.ProcessGroupID <= 0 {
		if cached := int(b.processGroupID.Load()); cached > 0 {
			result.ProcessGroupID = cached
		}
	} else {
		b.processGroupID.Store(int64(result.ProcessGroupID))
	}
	if final != nil && final.TimedOut && result.Content == "" && !result.Recovered {
		var backendErr BackendRunError
		if errors.As(err, &backendErr) && backendErr.Detail == embeddedTurnFailureDetail(final) {
			// The supervised process can report its deadline retirement as both a
			// timeout and a SIGTERM execution failure. Preserve the runner's
			// established timeout outcome when no semantic provider failure was
			// emitted.
			timeoutDetail := fmt.Sprintf("%s timed out after %ds with no recoverable response", b.backendName, options.TimeoutSeconds)
			result.Content = fmt.Sprintf("[%s timed out after %ds]", b.label, options.TimeoutSeconds)
			result.TimedOut = true
			result.ProviderResult.TimedOut = true
			result.ProviderResult.Warnings = append(result.ProviderResult.Warnings, timeoutDetail)
			err = nil
		}
	}
	b.captureSessionID(final)
	if final != nil && final.CleanupFailed {
		result.CleanupFailed = true
		b.cleanupFailed = true
	}
	if err != nil || result.Stalled || (final != nil && (final.ExecutionFailed || final.TimedOut || final.Canceled || final.CleanupFailed)) {
		b.session = nil
		b.processGroupID.Store(0)
	}
	return result, err
}

func (b *embeddedBackend) SessionState() SlotState {
	sessionIDKey := "session_id"
	if b.backendName == "codex" {
		sessionIDKey = "thread_id"
	}
	state := map[string]any{
		sessionIDKey: b.sessionID,
		"started":    b.started,
		"cwd":        b.cwd,
		"profile_id": nil,
		"model":      nil,
		"effort":     nil,
	}
	if b.profileID != "" {
		state["profile_id"] = b.profileID
	}
	if b.model != "" {
		state["model"] = b.model
	}
	if b.effort != "" {
		state["effort"] = b.effort
	}
	if b.cleanupFailed {
		state["cleanup_failed"] = true
	}
	return state
}

func (b *embeddedBackend) RestoreState(state SlotState, override SlotConfig) error {
	cleanupFailed, ok := state["cleanup_failed"].(bool)
	if state["cleanup_failed"] != nil && !ok {
		return fmt.Errorf("cleanup_failed must be a bool")
	}
	var err error
	switch b.backendName {
	case "codex":
		err = b.restoreCodexState(state, override)
	case "agy":
		err = b.restoreAgyState(state, override)
	default:
		err = b.restoreClaudeState(state, override)
	}
	if err == nil {
		b.cleanupFailed = b.cleanupFailed || cleanupFailed
	}
	return err
}

func (b *embeddedBackend) restoreAgyState(state SlotState, override SlotConfig) error {
	if state == nil {
		state = map[string]any{}
	}
	started, ok := state["started"].(bool)
	if state["started"] != nil && !ok {
		return fmt.Errorf("started must be a bool")
	}
	sessionID, ok := state["session_id"].(string)
	if state["session_id"] != nil && !ok {
		return fmt.Errorf("session_id must be a string")
	}
	if started && sessionID == "" {
		return fmt.Errorf("started agy slots require session_id")
	}
	cwd, ok := state["cwd"].(string)
	if state["cwd"] != nil && !ok {
		return fmt.Errorf("cwd must be a string")
	}
	profileID, ok := state["profile_id"].(string)
	if state["profile_id"] != nil && !ok {
		return fmt.Errorf("profile_id must be a string")
	}
	model, ok := state["model"].(string)
	if state["model"] != nil && !ok {
		return fmt.Errorf("model must be a string")
	}
	effort, ok := state["effort"].(string)
	if state["effort"] != nil && !ok {
		return fmt.Errorf("effort must be a string")
	}
	b.sessionID = sessionID
	b.started = started || sessionID != ""
	b.session = nil
	if cwd != "" {
		b.cwd = cwd
	}
	b.applyStateConfig(profileID, model, effort, override)
	return nil
}

func (b *embeddedBackend) restoreCodexState(state SlotState, override SlotConfig) error {
	if state == nil {
		state = map[string]any{}
	}
	started, ok := state["started"].(bool)
	if state["started"] != nil && !ok {
		return fmt.Errorf("started must be a bool")
	}
	threadID, _ := state["thread_id"].(string)
	if started && threadID == "" {
		return fmt.Errorf("started codex slots require thread_id")
	}
	cwd, _ := state["cwd"].(string)
	profileID, _ := state["profile_id"].(string)
	model, _ := state["model"].(string)
	effort, _ := state["effort"].(string)
	b.sessionID = threadID
	b.started = started || threadID != ""
	b.session = nil
	if cwd != "" {
		b.cwd = cwd
	}
	b.applyStateConfig(profileID, model, effort, override)
	return nil
}

func (b *embeddedBackend) restoreClaudeState(state SlotState, override SlotConfig) error {
	if state == nil {
		state = map[string]any{}
	}
	sessionID, ok := state["session_id"].(string)
	if !ok || sessionID == "" {
		return fmt.Errorf("session_id must be a non-empty string")
	}
	if err := validateClaudeSessionID(sessionID); err != nil {
		return err
	}
	started, ok := state["started"].(bool)
	if state["started"] != nil && !ok {
		return fmt.Errorf("started must be a bool")
	}
	cwd, ok := state["cwd"].(string)
	if state["cwd"] != nil && !ok {
		return fmt.Errorf("cwd must be a string")
	}
	profileID, ok := state["profile_id"].(string)
	if state["profile_id"] != nil && !ok {
		return fmt.Errorf("profile_id must be a string")
	}
	model, ok := state["model"].(string)
	if state["model"] != nil && !ok {
		return fmt.Errorf("model must be a string")
	}
	effort, ok := state["effort"].(string)
	if state["effort"] != nil && !ok {
		return fmt.Errorf("effort must be a string")
	}
	b.sessionID = sessionID
	b.started = started || state["started"] == nil
	b.session = nil
	if cwd != "" {
		b.cwd = cwd
	}
	b.applyStateConfig(profileID, model, effort, override)
	return nil
}

func (b *embeddedBackend) applyStateConfig(profileID string, model string, effort string, override SlotConfig) {
	if override.ProfileID != "" {
		b.profileID = override.ProfileID
	} else if profileID != "" {
		b.profileID = profileID
	}
	if override.Model != "" {
		b.model = override.Model
	} else if model != "" {
		b.model = model
	}
	if override.Effort != "" {
		b.effort = override.Effort
	} else if effort != "" {
		b.effort = effort
	}
}

func (b *embeddedBackend) Cleanup() error {
	if b.backendName != "claude" {
		return nil
	}
	projectDir, jsonlPath, sessionDir, err := claudeCleanupPaths(b.cwd, b.sessionID)
	if err != nil {
		return err
	}
	if err := os.Remove(jsonlPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.RemoveAll(sessionDir); err != nil {
		return err
	}
	if err := os.Remove(projectDir); err != nil && !os.IsNotExist(err) {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			return nil
		}
		return err
	}
	return nil
}

func claudeCleanupPaths(cwd string, sessionID string) (string, string, string, error) {
	if err := validateClaudeSessionID(sessionID); err != nil {
		return "", "", "", err
	}
	projectDir := filepath.Clean(claudeProjectDir(cwd))
	jsonlPath := filepath.Join(projectDir, sessionID+".jsonl")
	sessionDir := filepath.Join(projectDir, sessionID)
	if filepath.Clean(filepath.Dir(jsonlPath)) != projectDir || filepath.Clean(filepath.Dir(sessionDir)) != projectDir {
		return "", "", "", fmt.Errorf("session_id resolves outside the Claude project directory")
	}
	return projectDir, jsonlPath, sessionDir, nil
}

func (b *embeddedBackend) sessionOptions(timeoutSeconds int) engine.SessionOpts {
	options := engine.SessionOpts{
		CWD:     b.cwd,
		Model:   b.model,
		Effort:  b.effort,
		Timeout: embeddedTurnTimeout(timeoutSeconds),
	}
	if b.backendName == "codex" {
		options.EnvOverlay = map[string]string{"CODEX_HOME": b.codexHome}
	}
	return options
}

func (b *embeddedBackend) captureSessionID(final *engine.TurnFinalObservation) {
	if b.session == nil {
		return
	}
	sessionID := b.session.ID()
	if final != nil && final.BackendSessionID != "" {
		sessionID = final.BackendSessionID
	}
	if sessionID == "" {
		return
	}
	b.sessionID = sessionID
	b.started = true
}

func (b *embeddedBackend) ensureCodexHome() error {
	if b.codexHomeReady {
		return nil
	}
	if err := os.MkdirAll(b.codexHome, 0o755); err != nil {
		return err
	}
	realCodexHome, err := resolveRealCodexHome()
	if err != nil {
		return err
	}
	if realCodexHome != "" {
		authSrc := filepath.Join(realCodexHome, "auth.json")
		authDst := filepath.Join(b.codexHome, "auth.json")
		authDstAbs, err := filepath.Abs(authDst)
		if err != nil {
			return fmt.Errorf("resolve codex auth.json path: %w", err)
		}
		if authSrc != authDstAbs {
			if _, err := os.Stat(authSrc); err == nil {
				info, lstatErr := os.Lstat(authDst)
				switch {
				case os.IsNotExist(lstatErr):
					if err := os.Symlink(authSrc, authDst); err != nil && !os.IsExist(err) {
						return fmt.Errorf("symlink codex auth.json: %w", err)
					}
				case lstatErr != nil:
					return fmt.Errorf("inspect codex auth.json: %w", lstatErr)
				case info.Mode()&os.ModeSymlink != 0:
					if _, statErr := os.Stat(authDst); os.IsNotExist(statErr) {
						if err := os.Remove(authDst); err != nil && !os.IsNotExist(err) {
							return fmt.Errorf("remove dangling codex auth.json symlink: %w", err)
						}
						if err := os.Symlink(authSrc, authDst); err != nil && !os.IsExist(err) {
							return fmt.Errorf("symlink codex auth.json: %w", err)
						}
					} else if statErr != nil {
						return fmt.Errorf("stat codex auth.json symlink: %w", statErr)
					}
				}
			} else if !os.IsNotExist(err) {
				return fmt.Errorf("inspect source codex auth.json: %w", err)
			}
		}
	}
	var rawConfig []byte
	if realCodexHome != "" {
		configSrc := filepath.Join(realCodexHome, "config.toml")
		data, err := os.ReadFile(configSrc)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("read codex config.toml: %w", err)
		}
		rawConfig = data
	}
	sanitized, err := sanitizeCodexConfig(rawConfig)
	if err != nil {
		return fmt.Errorf("sanitize codex config.toml: %w", err)
	}
	if err := writeFileAtomically(filepath.Join(b.codexHome, "config.toml"), sanitized, 0o600); err != nil {
		return fmt.Errorf("write codex config.toml: %w", err)
	}
	b.codexHomeReady = true
	return nil
}

func resolveRealCodexHome() (string, error) {
	candidate := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if candidate == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", nil
		}
		candidate = filepath.Join(home, ".codex")
	}
	absPath, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve CODEX_HOME: %w", err)
	}
	return absPath, nil
}

func sanitizeCodexConfig(raw []byte) ([]byte, error) {
	var config map[string]any
	if len(raw) > 0 {
		if err := toml.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
	}
	if config == nil {
		config = map[string]any{}
	}
	delete(config, "model")
	delete(config, "model_provider")
	delete(config, "model_reasoning_effort")
	features, ok := config["features"].(map[string]any)
	if !ok || features == nil {
		features = map[string]any{}
	}
	features["multi_agent"] = false
	config["features"] = features
	return toml.Marshal(config)
}

func writeFileAtomically(dst string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), "config.toml.tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func validateClaudeSessionID(sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("session_id must be a non-empty string")
	}
	if sessionID == "." || sessionID == ".." {
		return fmt.Errorf("session_id must be a safe path component")
	}
	for _, ch := range sessionID {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.' {
			continue
		}
		return fmt.Errorf("session_id must be a safe path component")
	}
	return nil
}

func newUUID() (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	data[6] = (data[6] & 0x0f) | 0x40
	data[8] = (data[8] & 0x3f) | 0x80
	hexText := hex.EncodeToString(data[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", hexText[0:8], hexText[8:12], hexText[12:16], hexText[16:20], hexText[20:32]), nil
}

func claudeProjectDir(cwd string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "."
	}
	var encoded strings.Builder
	for _, ch := range cwd {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' {
			encoded.WriteRune(ch)
		} else {
			encoded.WriteByte('-')
		}
	}
	return filepath.Join(home, ".claude", "projects", encoded.String())
}
