package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/charlesnpx/convo-relay/v2/internal/blobstore"
	"github.com/charlesnpx/convo-relay/v2/internal/engine"
	"github.com/charlesnpx/convo-relay/v2/internal/eventlog"
	"github.com/charlesnpx/convo-relay/v2/internal/namedinputs"
	"github.com/charlesnpx/convo-relay/v2/internal/plan"
	"github.com/charlesnpx/convo-relay/v2/internal/recipes"
	"github.com/charlesnpx/convo-relay/v2/internal/relayv2"
	"github.com/charlesnpx/convo-relay/v2/internal/session"
	"github.com/charlesnpx/convo-relay/v2/internal/sessionview"
	"github.com/charlesnpx/convo-relay/v2/internal/workspace"
)

const (
	v2PromptInputMaxBytes   = int64(1 << 20)
	v2PromptInputTotalBytes = int64(2 << 20)
	v2TextMediaType         = "text/plain; charset=utf-8"
	v2OwnerFilename         = "owner.json"
)

type v2OwnerRecord struct {
	PID        int    `json:"pid"`
	StartToken string `json:"start_token"`
}

var (
	v2ProcessStartToken    = observeProcessStartToken
	v2SendProcessInterrupt = sendProcessInterrupt
)

type v2Input struct {
	Input session.Input
	Body  []byte
}

type v2WorkspaceOptions struct {
	LaunchCWD string
	Mode      string
}

type v2WorkspaceWarning struct {
	Message          string
	StagedChanges    int64
	UnstagedChanges  int64
	UntrackedChanges int64
}

type v2OrdinaryRunOptions struct {
	SessionDir          string
	SessionID           string
	Verbose             bool
	RelayHome           string
	Task                string
	Agents              string
	Rounds              int
	MaxRounds           int
	TimeoutSeconds      int
	StallTimeoutSeconds int
	Mode                string
	Dynamic             string
	Investigation       string
	SettingsPath        string
	LaunchCWD           string
	FacilitatorBackend  string
	FacilitatorModel    string
	FacilitatorEffort   string
	ModelA              string
	EffortA             string
	ModelB              string
	EffortB             string
	Quick               bool
	ContextFiles        []string
	SkillFiles          []string
	TransientSources    []recipes.TransientRecipeSource
	LaunchPlan          any
}

type v2RecipeRunOptions struct {
	SessionDir          string
	SessionID           string
	Verbose             bool
	RelayHome           string
	Task                string
	RecipeID            string
	ContextFiles        []string
	SkillFiles          []string
	TransientSources    []recipes.TransientRecipeSource
	InputBindings       []string
	WorkspaceMode       string
	AllowDirtySource    bool
	SettingsPath        string
	LaunchCWD           string
	TimeoutSeconds      int
	StallTimeoutSeconds int
	Investigation       string
	LaunchPlan          any
	WorkspaceWarning    func(v2WorkspaceWarning)
}

type v2SuppliedPlanRunOptions struct {
	SessionDir   string
	Verbose      bool
	RelayHome    string
	PlanPath     string
	BlobsPath    string
	SettingsPath string
	LaunchCWD    string
}

type v2ResumeOptions struct {
	Prompt            string
	RequestedTurns    int
	Verbose           bool
	ClearCleanupBlock bool
}

// v2ProposalReport derives proposal state from the graph's one event projection.
func v2ProposalReport(sess *session.Session) (map[string]any, error) {
	graphReport, err := relayv2.BuildGraphReport(sess)
	if err != nil {
		return nil, err
	}
	graphData, _ := graphReport["graph"].(map[string]any)
	projections, _ := graphData["proposals"].(map[string]any)
	items := make([]any, 0, len(projections))
	for _, requestID := range relayv2.SortProposalIDs(projections) {
		items = append(items, projections[requestID])
	}
	return map[string]any{"session_id": sess.Plan.SessionID, "proposals": items}, nil
}

// v2CancelReport verifies the recorded relay owner under the session's writer
// lock before sending SIGINT, and refuses to signal when the owner is stale or
// unverified. It does not append events.
func v2CancelReport(sess *session.Session) (map[string]any, error) {
	lease, err := eventlog.AcquireWriterLease(sess.Root)
	if err != nil {
		var locked *eventlog.WriterLockedError
		if errors.As(err, &locked) {
			owner, found, ownerErr := v2ReadOwner(sess.Root)
			if !found || ownerErr != nil {
				return nil, fmt.Errorf("session %s has a stale or missing owner record; not signaling", sess.Plan.SessionID)
			}
			token, live, observeErr := v2ProcessStartToken(owner.PID)
			if observeErr != nil {
				return nil, fmt.Errorf("verify owner pid %d for session %s: %w; not signaling", owner.PID, sess.Plan.SessionID, observeErr)
			}
			if !live || token != owner.StartToken {
				return nil, fmt.Errorf("session %s has a stale owner (pid %d); not signaling", sess.Plan.SessionID, owner.PID)
			}
			if sigErr := v2SendProcessInterrupt(owner.PID); sigErr != nil {
				if errors.Is(sigErr, os.ErrProcessDone) {
					return nil, fmt.Errorf("session %s has a stale owner (pid %d); not signaling", sess.Plan.SessionID, owner.PID)
				}
				return nil, fmt.Errorf("signal session %s owner pid %d: %w", sess.Plan.SessionID, owner.PID, sigErr)
			}
			return map[string]any{
				"session_id": sess.Plan.SessionID,
				"status":     "canceling",
				"pid":        owner.PID,
				"signal":     "SIGINT",
			}, nil
		}
		return nil, err
	}
	defer func() {
		_ = lease.Release()
	}()
	events, err := relayv2.Events(sess)
	if err != nil {
		return nil, err
	}
	status := sessionview.Status(sess.Plan, events)
	if status.Terminal {
		return map[string]any{"session_id": sess.Plan.SessionID, "status": sessionview.PublicStatus(status.Status, status.StopReason)}, nil
	}
	owner, found, ownerErr := v2ReadOwner(sess.Root)
	if found {
		if ownerErr == nil && owner.PID > 0 {
			return nil, fmt.Errorf("session %s has a stale owner (pid %d); writer lock is not held; not signaling", sess.Plan.SessionID, owner.PID)
		}
		return nil, fmt.Errorf("session %s has a stale owner record; writer lock is not held; not signaling", sess.Plan.SessionID)
	}
	return nil, errors.New("no owning process is active; the session is not running")
}

func v2OwnerPath(sessionRoot string) string {
	return filepath.Join(sessionRoot, "runtime", v2OwnerFilename)
}

func v2RecordOwner(sessionRoot string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	pid := os.Getpid()
	token, live, err := v2ProcessStartToken(pid)
	if err != nil {
		return fmt.Errorf("observe process start token for pid %d: %w", pid, err)
	}
	if !live || strings.TrimSpace(token) == "" {
		return fmt.Errorf("could not observe live process start token for pid %d", pid)
	}
	runtimeDir := filepath.Join(sessionRoot, "runtime")
	dirInfo, err := os.Lstat(runtimeDir)
	if err != nil {
		return err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return errors.New("session runtime directory must be a real directory")
	}
	ownerPath := v2OwnerPath(sessionRoot)
	if info, err := os.Lstat(ownerPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("owner record path must be a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	body, err := json.Marshal(v2OwnerRecord{PID: pid, StartToken: token})
	if err != nil {
		return err
	}
	body = append(body, '\n')
	tmpFile, err := os.CreateTemp(runtimeDir, "owner-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = os.Remove(tmpPath)
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return err
	}
	if _, err := tmpFile.Write(body); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		cleanupTmp()
		return err
	}
	if err := os.Rename(tmpPath, ownerPath); err != nil {
		cleanupTmp()
		return err
	}
	return nil
}

func v2ClearOwner(sessionRoot string) error {
	if err := os.Remove(v2OwnerPath(sessionRoot)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func v2ReadOwner(sessionRoot string) (v2OwnerRecord, bool, error) {
	ownerPath := v2OwnerPath(sessionRoot)
	info, err := os.Lstat(ownerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return v2OwnerRecord{}, false, nil
		}
		return v2OwnerRecord{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return v2OwnerRecord{}, true, errors.New("owner record must be a regular file")
	}
	body, err := os.ReadFile(ownerPath)
	if err != nil {
		return v2OwnerRecord{}, true, err
	}
	var owner v2OwnerRecord
	if err := json.Unmarshal(body, &owner); err != nil {
		return v2OwnerRecord{}, true, err
	}
	if owner.PID <= 0 || strings.TrimSpace(owner.StartToken) == "" {
		return v2OwnerRecord{}, true, errors.New("owner record is incomplete")
	}
	return owner, true, nil
}

func observeProcessStartToken(pid int) (string, bool, error) {
	if pid <= 0 {
		return "", false, nil
	}
	if runtime.GOOS == "windows" {
		return "", false, errors.New("process start token inspection is unsupported on windows")
	}
	if runtime.GOOS == "linux" {
		body, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, err
		}
		text := string(body)
		closeIdx := strings.LastIndexByte(text, ')')
		if closeIdx < 0 || closeIdx+1 >= len(text) {
			return "", false, fmt.Errorf("malformed /proc/%d/stat", pid)
		}
		fields := strings.Fields(text[closeIdx+1:])
		if len(fields) <= 19 {
			return "", false, fmt.Errorf("incomplete /proc/%d/stat", pid)
		}
		if fields[0] == "Z" || fields[0] == "X" {
			return "", false, nil
		}
		return "linux-starttime:" + fields[19], true, nil
	}
	psPath := "ps"
	if _, err := os.Stat("/bin/ps"); err == nil {
		psPath = "/bin/ps"
	}
	command := exec.Command(psPath, "-o", "stat=,lstart=", "-p", strconv.Itoa(pid))
	command.Env = envWithOverrides(os.Environ(), map[string]string{
		"LC_ALL": "C",
		"TZ":     "UTC",
	})
	output, err := command.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return "", false, nil
		}
		return "", false, err
	}
	fields := strings.Fields(string(output))
	if len(fields) < 2 {
		return "", false, nil
	}
	if strings.HasPrefix(fields[0], "Z") || strings.HasPrefix(fields[0], "X") {
		return "", false, nil
	}
	return "ps-lstart:" + strings.Join(fields[1:], " "), true, nil
}

func envWithOverrides(base []string, overrides map[string]string) []string {
	result := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if _, replaced := overrides[key]; replaced {
			continue
		}
		result = append(result, entry)
	}
	for key, value := range overrides {
		result = append(result, key+"="+value)
	}
	return result
}

func sendProcessInterrupt(pid int) error {
	if runtime.GOOS == "windows" {
		return errors.New("signaling a running relay process is unsupported on windows")
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Signal(os.Interrupt)
}

func v2RunOrdinary(ctx context.Context, options v2OrdinaryRunOptions) (map[string]any, error) {
	contexts, err := v2ReadPromptInputs(options.ContextFiles, "ctx", "")
	if err != nil {
		return nil, err
	}
	skills, err := v2ReadPromptInputs(options.SkillFiles, "skill", "")
	if err != nil {
		return nil, err
	}
	taskPlan, err := v2TaskPlan(options.LaunchPlan)
	if err != nil {
		return nil, err
	}
	config, _, err := recipes.LoadRuntimeConfigWithTransientSources(options.SettingsPath, options.TransientSources)
	if err != nil {
		return nil, err
	}
	catalog, err := relayv2.RecipesFromRuntime(config)
	if err != nil {
		return nil, err
	}
	planValue, err := plan.FromFlags(plan.Flags{
		SessionID:           v2SessionID(options.SessionID),
		Task:                options.Task,
		Mode:                options.Mode,
		Investigation:       options.Investigation,
		Agents:              options.Agents,
		Rounds:              options.Rounds,
		MaxRounds:           options.MaxRounds,
		Quick:               options.Quick,
		ModelA:              options.ModelA,
		EffortA:             options.EffortA,
		ModelB:              options.ModelB,
		EffortB:             options.EffortB,
		FacilitatorBackend:  options.FacilitatorBackend,
		FacilitatorModel:    options.FacilitatorModel,
		FacilitatorEffort:   options.FacilitatorEffort,
		TimeoutSeconds:      options.TimeoutSeconds,
		StallTimeoutSeconds: options.StallTimeoutSeconds,
		Dynamic:             options.Dynamic,
		Workspace:           session.Workspace{Mode: workspace.ModeCurrent},
		Context:             v2Inputs(contexts),
		Skills:              v2Inputs(skills),
		TaskPlan:            taskPlan,
		ChildPolicy:         session.ChildPolicy{},
		Result:              session.Result{},
	})
	if err != nil {
		return nil, err
	}
	sess, err := v2CreateSession(options.RelayHome, options.SessionDir, planValue)
	if err != nil {
		return nil, err
	}
	if err := writeLaunchSessionLine(os.Stderr, sess.Plan.SessionID); err != nil {
		return nil, fmt.Errorf("write launch session line: %w", err)
	}
	launchCWD := v2LaunchCWD(options.LaunchCWD)
	runtime := relayv2.Runtime{SettingsPath: config.SettingsPath, Recipes: catalog}
	if err := v2PersistInputs(sess, contexts, skills); err != nil {
		return nil, err
	}
	if err := relayv2.SaveRuntime(sess, runtime); err != nil {
		return nil, err
	}
	materialized, err := v2PrepareWorkspace(ctx, sess, v2WorkspaceOptions{
		LaunchCWD: launchCWD,
		Mode:      planValue.Workspace.Mode,
	})
	if err != nil {
		return nil, err
	}
	return v2Run(ctx, sess, runtime, materialized.ExecutionCWD, false, "", 0, options.Verbose, false)
}

func v2RunRecipe(ctx context.Context, options v2RecipeRunOptions) (map[string]any, error) {
	workspaceMode, err := v2WorkspaceMode(options.WorkspaceMode)
	if err != nil {
		return nil, err
	}
	config, _, err := recipes.LoadRuntimeConfigWithTransientSources(options.SettingsPath, options.TransientSources)
	if err != nil {
		return nil, err
	}
	contexts, err := v2ReadPromptInputs(options.ContextFiles, "ctx", options.LaunchCWD)
	if err != nil {
		return nil, err
	}
	skills, err := v2ReadPromptInputs(options.SkillFiles, "skill", options.LaunchCWD)
	if err != nil {
		return nil, err
	}
	inputs, err := v2ReadNamedInputs(options.InputBindings, options.LaunchCWD, config.EffectiveLimits())
	if err != nil {
		return nil, err
	}
	taskPlan, err := v2TaskPlan(options.LaunchPlan)
	if err != nil {
		return nil, err
	}
	planValue, catalog, err := v2RecipePlan(
		config,
		options.RecipeID,
		v2SessionID(options.SessionID),
		options.Task,
		session.Timeouts{TurnSeconds: options.TimeoutSeconds, StallSeconds: options.StallTimeoutSeconds},
		options.Investigation,
		contexts,
		skills,
		namedinputs.Inputs(inputs),
		taskPlan,
	)
	if err != nil {
		return nil, err
	}
	sess, err := v2CreateSession(options.RelayHome, options.SessionDir, planValue)
	if err != nil {
		return nil, err
	}
	if err := writeLaunchSessionLine(os.Stderr, sess.Plan.SessionID); err != nil {
		return nil, fmt.Errorf("write launch session line: %w", err)
	}
	launchCWD := v2LaunchCWD(options.LaunchCWD)
	runtime := relayv2.Runtime{SettingsPath: config.SettingsPath, Recipes: catalog}
	if err := v2PersistInputs(sess, contexts, skills); err != nil {
		return nil, err
	}
	if err := namedinputs.Persist(sess, inputs); err != nil {
		return nil, err
	}
	if err := relayv2.SaveRuntime(sess, runtime); err != nil {
		return nil, err
	}
	materialized, err := v2PrepareWorkspace(ctx, sess, v2WorkspaceOptions{LaunchCWD: launchCWD, Mode: workspaceMode})
	if err != nil {
		return nil, err
	}
	return v2Run(ctx, sess, runtime, materialized.ExecutionCWD, false, "", 0, options.Verbose, false)
}

func v2RunSuppliedPlan(ctx context.Context, options v2SuppliedPlanRunOptions) (map[string]any, error) {
	value, err := readSuppliedPlan(options.PlanPath)
	if err != nil {
		return nil, err
	}
	if err := session.ValidatePlan(value); err != nil {
		return nil, fmt.Errorf("validate supplied plan: %w", err)
	}
	if len(session.BlobRefs(value)) > 0 && strings.TrimSpace(options.BlobsPath) == "" {
		return nil, errors.New("supplied plan references blobs; --blobs is required")
	}
	config, _, err := recipes.LoadRuntimeConfigWithTransientSources(options.SettingsPath, nil)
	if err != nil {
		return nil, err
	}
	catalog, err := relayv2.RecipesFromRuntime(config)
	if err != nil {
		return nil, err
	}
	sess, err := v2CreateSession(options.RelayHome, options.SessionDir, value)
	if err != nil {
		return nil, err
	}
	if err := writeLaunchSessionLine(os.Stderr, sess.Plan.SessionID); err != nil {
		return nil, fmt.Errorf("write launch session line: %w", err)
	}
	if err := materializeSuppliedPlanBlobs(sess, value, options.BlobsPath); err != nil {
		return nil, err
	}
	runtime := relayv2.Runtime{SettingsPath: config.SettingsPath, Recipes: catalog}
	if err := relayv2.SaveRuntime(sess, runtime); err != nil {
		return nil, err
	}
	materialized, err := v2PrepareWorkspace(ctx, sess, v2WorkspaceOptions{
		LaunchCWD: options.LaunchCWD,
		Mode:      value.Workspace.Mode,
	})
	if err != nil {
		return nil, err
	}
	return v2Run(ctx, sess, runtime, materialized.ExecutionCWD, false, "", 0, options.Verbose, false)
}

func readSuppliedPlan(filename string) (session.Plan, error) {
	body, err := os.ReadFile(filename)
	if err != nil {
		return session.Plan{}, fmt.Errorf("read supplied plan %q: %w", filename, err)
	}
	canonical, err := eventlog.SemanticJSONBytesRaw(body)
	if err != nil {
		return session.Plan{}, fmt.Errorf("decode supplied plan %q: %w", filename, err)
	}
	var value session.Plan
	if err := eventlog.DecodeCanonicalJSON(canonical, &value); err != nil {
		return session.Plan{}, fmt.Errorf("decode supplied plan %q: %w", filename, err)
	}
	return value, nil
}

func materializeSuppliedPlanBlobs(sess *session.Session, value session.Plan, sourceDir string) error {
	if len(session.BlobRefs(value)) == 0 {
		return nil
	}
	blobs, err := sess.BlobStore(blobstore.Limits{})
	if err != nil {
		return err
	}
	groups := []struct {
		label  string
		inputs []session.Input
	}{
		{label: "input", inputs: value.Inputs},
		{label: "context", inputs: value.Context},
		{label: "skill", inputs: value.Skills},
	}
	for _, group := range groups {
		for _, input := range group.inputs {
			for _, ref := range input.Contents {
				filename := filepath.Join(sourceDir, blobstore.SHA256Directory, ref.SHA256)
				info, err := os.Lstat(filename)
				if err != nil {
					return fmt.Errorf("blob %s for %s %q is unavailable: %w", ref.SHA256, group.label, input.Name, err)
				}
				if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
					return fmt.Errorf("blob %s for %s %q is not a regular file", ref.SHA256, group.label, input.Name)
				}
				body, err := os.ReadFile(filename)
				if err != nil {
					return fmt.Errorf("read blob %s for %s %q: %w", ref.SHA256, group.label, input.Name, err)
				}
				actual := blobstore.RefForBytes(body, ref.MediaType)
				if actual.SHA256 != ref.SHA256 || actual.Size != ref.Size {
					return fmt.Errorf("blob %s for %s %q does not match its digest or size", ref.SHA256, group.label, input.Name)
				}
				stored, err := blobs.PutBytes(body, ref.MediaType)
				if err != nil {
					return fmt.Errorf("materialize blob %s for %s %q: %w", ref.SHA256, group.label, input.Name, err)
				}
				if !stored.Equal(ref) {
					return fmt.Errorf("materialized blob %s for %s %q does not match the plan reference", ref.SHA256, group.label, input.Name)
				}
			}
		}
	}
	return nil
}

func v2RunResume(ctx context.Context, sessionDir string, options v2ResumeOptions) (map[string]any, error) {
	sess, err := session.Open(sessionDir)
	if err != nil {
		return nil, err
	}
	if _, err := plan.ForResume(sess.Plan, plan.ResumeInput{Prompt: options.Prompt}); err != nil {
		return nil, err
	}
	runtime, err := relayv2.LoadRuntime(sess)
	if err != nil {
		return nil, err
	}
	executionCWD, err := relayv2.ExecutionCWD(ctx, sess)
	if err != nil {
		return nil, err
	}
	return v2Run(ctx, sess, runtime, executionCWD, true, options.Prompt, options.RequestedTurns, options.Verbose, options.ClearCleanupBlock)
}

func v2WorkspaceMode(mode string) (string, error) {
	if mode != workspace.ModeCurrent && mode != workspace.ModeHeadCopy {
		return "", fmt.Errorf("workspace mode must be %s or %s", workspace.ModeCurrent, workspace.ModeHeadCopy)
	}
	return mode, nil
}

func v2LaunchCWD(value string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	resolved, err := filepath.Abs(".")
	if err == nil {
		return resolved
	}
	return "."
}

func v2ReadPromptInputs(paths []string, prefix string, sourceAnchor string) ([]v2Input, error) {
	if len(paths) == 0 {
		return []v2Input{}, nil
	}
	seen := map[string]bool{}
	inputs := make([]v2Input, 0, len(paths))
	var total int64
	for index, rawPath := range paths {
		rawPath = strings.TrimSpace(rawPath)
		if rawPath == "" {
			return nil, fmt.Errorf("%s input path is empty", prefix)
		}
		filename := rawPath
		if !filepath.IsAbs(filename) && strings.TrimSpace(sourceAnchor) != "" {
			filename = filepath.Join(sourceAnchor, filename)
		}
		absolute, err := filepath.Abs(filename)
		if err != nil {
			return nil, err
		}
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			return nil, fmt.Errorf("%s input %q cannot be normalized: %w", prefix, rawPath, err)
		}
		if seen[resolved] {
			return nil, fmt.Errorf("duplicate %s input after path normalization: %s", prefix, rawPath)
		}
		seen[resolved] = true
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("%s input %q is unreadable: %w", prefix, rawPath, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s input %q is not a regular text file", prefix, rawPath)
		}
		if info.Size() > v2PromptInputMaxBytes {
			return nil, fmt.Errorf("%s input %q exceeds %d bytes", prefix, rawPath, v2PromptInputMaxBytes)
		}
		total += info.Size()
		if total > v2PromptInputTotalBytes {
			return nil, fmt.Errorf("%s inputs exceed %d bytes", prefix, v2PromptInputTotalBytes)
		}
		body, err := os.ReadFile(resolved)
		if err != nil {
			return nil, fmt.Errorf("read %s input %q: %w", prefix, rawPath, err)
		}
		if !utf8.Valid(body) || bytesContainNUL(body) {
			return nil, fmt.Errorf("%s input %q must be UTF-8 text", prefix, rawPath)
		}
		inputs = append(inputs, v2Input{Input: v2SessionInput(fmt.Sprintf("%s%d", prefix, index+1), body), Body: body})
	}
	return inputs, nil
}

func v2ReadNamedInputs(bindings []string, sourceAnchor string, limits recipes.RuntimeLimits) ([]namedinputs.Prepared, error) {
	values := make([]namedinputs.Binding, 0, len(bindings))
	for _, binding := range bindings {
		name, filename, found := strings.Cut(binding, "=")
		name = strings.TrimSpace(name)
		filename = strings.TrimSpace(filename)
		if !found || name == "" || filename == "" {
			return nil, fmt.Errorf("--input must be name=path")
		}
		values = append(values, namedinputs.Binding{Name: name, Path: filename})
	}
	return namedinputs.Read(values, sourceAnchor, namedinputs.Limits{MaxFileBytes: limits.NamedInputMaxBytes, MaxTotalBytes: limits.NamedInputTotalMaxBytes})
}

func v2SessionInput(name string, body []byte) session.Input {
	sum := sha256.Sum256(body)
	return session.Input{
		Name: name,
		Contents: []blobstore.BlobRef{{
			SHA256:    hex.EncodeToString(sum[:]),
			Size:      int64(len(body)),
			MediaType: v2TextMediaType,
		}},
	}
}

func bytesContainNUL(body []byte) bool {
	for _, value := range body {
		if value == 0 {
			return true
		}
	}
	return false
}

func v2Inputs(values []v2Input) []session.Input {
	items := make([]session.Input, 0, len(values))
	for _, value := range values {
		items = append(items, value.Input)
	}
	return items
}

func v2PersistInputs(sess *session.Session, groups ...[]v2Input) error {
	blobs, err := sess.BlobStore(blobstore.Limits{})
	if err != nil {
		return err
	}
	for _, group := range groups {
		for _, value := range group {
			if len(value.Input.Contents) != 1 {
				return fmt.Errorf("persisted input %q must contain exactly one payload", value.Input.Name)
			}
			content := value.Input.Contents[0]
			stored, err := blobs.PutBytes(value.Body, content.MediaType)
			if err != nil {
				return err
			}
			if !stored.Equal(content) {
				return fmt.Errorf("persisted input %q does not match compiled blob reference", value.Input.Name)
			}
		}
	}
	return nil
}

func v2TaskPlan(value any) (json.RawMessage, error) {
	if value == nil {
		return nil, nil
	}
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
}

func v2RelayHome(value string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	if value = strings.TrimSpace(os.Getenv("CODEX_CLAUDE_HOME")); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".codex-claude"
	}
	return filepath.Join(home, ".codex-claude")
}

func v2SessionID(value string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err == nil {
		return hex.EncodeToString(raw[:])
	}
	return "session"
}

func v2CreateSession(relayHome, explicitDir string, value session.Plan) (*session.Session, error) {
	if strings.TrimSpace(explicitDir) == "" {
		home := filepath.Join(v2RelayHome(relayHome), "sessions")
		return session.CreateWithOptions(session.CreateOptions{RelayHome: home, Prefix: value.SessionID + "-", Plan: value})
	}
	target, err := filepath.Abs(explicitDir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(target); err == nil {
		return nil, fmt.Errorf("session directory %q already exists", target)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	created, err := session.CreateWithOptions(session.CreateOptions{
		RelayHome: filepath.Dir(target),
		Prefix:    filepath.Base(target) + "-",
		Plan:      value,
	})
	if err != nil {
		return nil, err
	}
	if err := os.Rename(created.Root, target); err != nil {
		return nil, fmt.Errorf("publish explicit session directory: %w", err)
	}
	return session.Open(target)
}

func v2PrepareWorkspace(ctx context.Context, sess *session.Session, options v2WorkspaceOptions) (*workspace.Materialized, error) {
	launchCWD := strings.TrimSpace(options.LaunchCWD)
	if launchCWD == "" {
		var err error
		launchCWD, err = filepath.Abs(".")
		if err != nil {
			return nil, err
		}
	}
	return workspace.Prepare(ctx, sess, workspace.Options{LaunchCWD: launchCWD, Mode: options.Mode})
}

func v2Run(ctx context.Context, sess *session.Session, runtime relayv2.Runtime, executionCWD string, resume bool, prompt string, requestedTurns int, verbose bool, clearCleanupBlock bool) (map[string]any, error) {
	deps := relayv2.NewDeps(runtime, executionCWD)
	if verbose {
		deps.ProgressWriter = os.Stderr
	}
	deps.ClearCleanupBlock = clearCleanupBlock
	deps, writer, err := v2PrepareExecution(sess, deps)
	if err != nil {
		return nil, err
	}
	closed := false
	defer func() {
		if !closed {
			_ = v2CloseExecution(sess.Root, writer)
		}
	}()
	var runErr error
	if resume {
		_, runErr = engine.Resume(ctx, sess, deps, prompt, requestedTurns)
	} else {
		_, runErr = engine.Run(ctx, sess, deps)
	}
	closed = true
	if closeErr := v2CloseExecution(sess.Root, writer); closeErr != nil {
		runErr = errors.Join(runErr, fmt.Errorf("close event writer: %w", closeErr))
	}
	report, reportErr := v2BuildReportMap(sess)
	if reportErr != nil {
		return nil, errors.Join(runErr, reportErr)
	}
	return report, runErr
}

func v2PrepareExecution(sess *session.Session, deps engine.Deps) (engine.Deps, *eventlog.Writer, error) {
	blobs, err := sess.BlobStore(blobstore.Limits{})
	if err != nil {
		return engine.Deps{}, nil, fmt.Errorf("open blob store: %w", err)
	}
	writer, err := sess.EventWriter(blobs)
	if err != nil {
		return engine.Deps{}, nil, fmt.Errorf("open event writer: %w", err)
	}
	if err := v2RecordOwner(sess.Root); err != nil {
		closeErr := writer.Close()
		return engine.Deps{}, nil, fmt.Errorf("record relay owner: %w", errors.Join(err, closeErr))
	}
	deps.Writer = writer
	if err := writeDetachedStartupAck(sess.Plan.SessionID); err != nil {
		closeErr := v2CloseExecution(sess.Root, writer)
		return engine.Deps{}, nil, fmt.Errorf("acknowledge detached run startup: %w", errors.Join(err, closeErr))
	}
	return deps, writer, nil
}

func v2CloseExecution(sessionRoot string, writer *eventlog.Writer) error {
	clearErr := v2ClearOwner(sessionRoot)
	var closeErr error
	if writer != nil {
		closeErr = writer.Close()
	}
	return errors.Join(clearErr, closeErr)
}

func v2RecipePlan(
	config recipes.RuntimeConfig,
	recipeID string,
	sessionID string,
	task string,
	timeouts session.Timeouts,
	investigation string,
	contexts []v2Input,
	skills []v2Input,
	inputs []session.Input,
	taskPlan json.RawMessage,
) (session.Plan, []plan.Recipe, error) {
	recipe, err := relayv2.RecipeFromRuntime(config, recipeID)
	if err != nil {
		return session.Plan{}, nil, err
	}
	recipe.Inputs = append([]session.Input(nil), inputs...)
	if strings.TrimSpace(investigation) != "" {
		recipe.Investigation = investigation
	}
	compiled, err := plan.FromRecipe(plan.RecipeInput{
		SessionID: sessionID,
		Task:      task,
		Inline:    &recipe,
		Timeouts:  timeouts,
		Context:   v2Inputs(contexts),
		Skills:    v2Inputs(skills),
		TaskPlan:  taskPlan,
	})
	if err != nil {
		return session.Plan{}, nil, err
	}
	catalog, err := relayv2.RecipesFromRuntime(config)
	if err != nil {
		return session.Plan{}, nil, err
	}
	return compiled, catalog, nil
}
