package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charlesnpx/convo-relay/v2/internal/blobstore"
	"github.com/charlesnpx/convo-relay/v2/internal/eventlog"
	"github.com/charlesnpx/convo-relay/v2/internal/plan"
	"github.com/charlesnpx/convo-relay/v2/internal/relayv2"
	"github.com/charlesnpx/convo-relay/v2/internal/session"
)

func createV2CancelTestSession(t *testing.T, sessionID string) *session.Session {
	t.Helper()
	value, err := plan.FromFlags(plan.Flags{
		SessionID: sessionID,
		Task:      "cancel verification test",
		Agents:    "codex,codex",
		Rounds:    1,
	})
	if err != nil {
		t.Fatalf("compile plan: %v", err)
	}
	sess, err := session.CreateWithOptions(session.CreateOptions{
		RelayHome: filepath.Join(t.TempDir(), "sessions"),
		Prefix:    sessionID + "-",
		Plan:      value,
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return sess
}

func writeV2TestOwnerRecord(t *testing.T, sessionRoot string, record v2OwnerRecord) {
	t.Helper()
	body, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal owner record: %v", err)
	}
	if err := os.WriteFile(v2OwnerPath(sessionRoot), body, 0o600); err != nil {
		t.Fatalf("write owner record: %v", err)
	}
}

func TestV2PrepareExecutionRecordsAndClearsOwnerUnderLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix owner start token tracking is not enabled on Windows")
	}
	sess := createV2CancelTestSession(t, "owner-lifecycle")
	deps, writer, err := v2PrepareExecution(sess, relayv2.NewDeps(relayv2.Runtime{}, "."))
	if err != nil {
		t.Fatalf("prepare execution: %v", err)
	}
	if deps.Writer != writer {
		t.Fatal("prepared deps did not carry writer")
	}
	owner, found, err := v2ReadOwner(sess.Root)
	if err != nil || !found {
		t.Fatalf("read recorded owner = %+v, found=%v, err=%v", owner, found, err)
	}
	if owner.PID != os.Getpid() || strings.TrimSpace(owner.StartToken) == "" {
		t.Fatalf("unexpected recorded owner = %+v (want pid %d)", owner, os.Getpid())
	}
	if err := v2CloseExecution(sess.Root, writer); err != nil {
		t.Fatalf("close execution: %v", err)
	}
	if _, found, err := v2ReadOwner(sess.Root); err != nil || found {
		t.Fatalf("owner record remained after close: found=%v err=%v", found, err)
	}
}

func TestV2CancelReportOwnerVerification(t *testing.T) {
	origObserve := v2ProcessStartToken
	origSignal := v2SendProcessInterrupt
	t.Cleanup(func() {
		v2ProcessStartToken = origObserve
		v2SendProcessInterrupt = origSignal
	})

	t.Run("live matching owner receives SIGINT", func(t *testing.T) {
		sess := createV2CancelTestSession(t, "cancel-live")
		lease, err := eventlog.AcquireWriterLease(sess.Root)
		if err != nil {
			t.Fatalf("acquire writer lease: %v", err)
		}
		defer func() { _ = lease.Release() }()

		writeV2TestOwnerRecord(t, sess.Root, v2OwnerRecord{PID: 4242, StartToken: "tok-4242"})
		v2ProcessStartToken = func(pid int) (string, bool, error) {
			if pid != 4242 {
				return "", false, nil
			}
			return "tok-4242", true, nil
		}
		var signaled []int
		v2SendProcessInterrupt = func(pid int) error {
			signaled = append(signaled, pid)
			return nil
		}

		report, err := v2CancelReport(sess)
		if err != nil {
			t.Fatalf("v2CancelReport = %v", err)
		}
		if len(signaled) != 1 || signaled[0] != 4242 {
			t.Fatalf("signaled pids = %v, want [4242]", signaled)
		}
		if report["status"] != "canceling" || report["signal"] != "SIGINT" || report["pid"] != 4242 {
			t.Fatalf("cancel report = %#v", report)
		}
	})

	t.Run("mismatched start token reports stale owner without signaling", func(t *testing.T) {
		sess := createV2CancelTestSession(t, "cancel-reused-pid")
		lease, err := eventlog.AcquireWriterLease(sess.Root)
		if err != nil {
			t.Fatalf("acquire writer lease: %v", err)
		}
		defer func() { _ = lease.Release() }()

		writeV2TestOwnerRecord(t, sess.Root, v2OwnerRecord{PID: 4242, StartToken: "old-token"})
		v2ProcessStartToken = func(pid int) (string, bool, error) {
			return "new-token", true, nil
		}
		signaled := false
		v2SendProcessInterrupt = func(pid int) error {
			signaled = true
			return nil
		}

		_, err = v2CancelReport(sess)
		if err == nil || !strings.Contains(err.Error(), "stale owner") {
			t.Fatalf("mismatched token error = %v, want stale owner", err)
		}
		if signaled {
			t.Fatal("signaled process despite mismatched start token")
		}
	})

	t.Run("dead pid reports stale owner without signaling", func(t *testing.T) {
		sess := createV2CancelTestSession(t, "cancel-dead-pid")
		lease, err := eventlog.AcquireWriterLease(sess.Root)
		if err != nil {
			t.Fatalf("acquire writer lease: %v", err)
		}
		defer func() { _ = lease.Release() }()

		writeV2TestOwnerRecord(t, sess.Root, v2OwnerRecord{PID: 4242, StartToken: "tok-4242"})
		v2ProcessStartToken = func(pid int) (string, bool, error) {
			return "", false, nil
		}
		signaled := false
		v2SendProcessInterrupt = func(pid int) error {
			signaled = true
			return nil
		}

		_, err = v2CancelReport(sess)
		if err == nil || !strings.Contains(err.Error(), "stale owner") {
			t.Fatalf("dead pid error = %v, want stale owner", err)
		}
		if signaled {
			t.Fatal("signaled dead pid")
		}
	})

	t.Run("missing owner under held lock reports stale owner without signaling", func(t *testing.T) {
		sess := createV2CancelTestSession(t, "cancel-missing-owner")
		lease, err := eventlog.AcquireWriterLease(sess.Root)
		if err != nil {
			t.Fatalf("acquire writer lease: %v", err)
		}
		defer func() { _ = lease.Release() }()

		signaled := false
		v2SendProcessInterrupt = func(pid int) error {
			signaled = true
			return nil
		}

		_, err = v2CancelReport(sess)
		if err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("missing owner error = %v, want stale owner", err)
		}
		if signaled {
			t.Fatal("signaled without an owner record")
		}
	})

	t.Run("leftover owner with released lock reports stale owner without signaling", func(t *testing.T) {
		sess := createV2CancelTestSession(t, "cancel-leftover-owner")
		writeV2TestOwnerRecord(t, sess.Root, v2OwnerRecord{PID: os.Getpid(), StartToken: "leftover"})
		signaled := false
		v2SendProcessInterrupt = func(pid int) error {
			signaled = true
			return nil
		}

		_, err := v2CancelReport(sess)
		if err == nil || !strings.Contains(err.Error(), "stale owner") {
			t.Fatalf("leftover owner error = %v, want stale owner", err)
		}
		if signaled {
			t.Fatal("signaled process when writer lock was not held")
		}
	})
}

func TestV2ControlCancelSignalsRunningRelayProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT signaling is not supported on Windows")
	}
	root := t.TempDir()
	binary := filepath.Join(root, "convo-relay")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := filepath.Join(root, "bin")
	if err := os.MkdirAll(fakeBin, 0o700); err != nil {
		t.Fatalf("mkdir fake bin: %v", err)
	}
	startedFile := filepath.Join(root, "started")
	fakeGemini := `#!/bin/sh
echo started > "` + startedFile + `"
exec sleep 30
`
	if err := os.WriteFile(filepath.Join(fakeBin, "gemini"), []byte(fakeGemini), 0o700); err != nil {
		t.Fatalf("write fake gemini: %v", err)
	}
	settingsPath := filepath.Join(root, "settings.toml")
	if err := os.WriteFile(settingsPath, nil, 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	sessionDir := filepath.Join(root, "session")
	runCmd := exec.Command(binary,
		"run", "--session-dir", sessionDir, "--session-id", "live-cancel",
		"--task", "test live cancel", "--agents", "gemini", "--rounds", "1",
		"--settings", settingsPath, "--launch-cwd", root,
		"--timeout", "30", "--stall-timeout", "30", "--json",
	)
	runCmd.Env = append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var runStdout, runStderr bytes.Buffer
	runCmd.Stdout = &runStdout
	runCmd.Stderr = &runStderr
	if err := runCmd.Start(); err != nil {
		t.Fatalf("start relay: %v", err)
	}
	defer func() {
		if runCmd.Process != nil {
			_ = runCmd.Process.Kill()
		}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(startedFile); err != nil {
		t.Fatalf("fake provider did not start; stderr=%s", runStderr.String())
	}

	cancelCmd := exec.Command(binary, "control", "cancel", "--session-dir", sessionDir, "--json")
	cancelOut, err := cancelCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("control cancel failed: %v\n%s", err, cancelOut)
	}
	cancelReport := decodeJSONObject(t, string(cancelOut))
	if cancelReport["status"] != "canceling" || cancelReport["signal"] != "SIGINT" {
		t.Fatalf("control cancel report = %#v", cancelReport)
	}

	waitErr := runCmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() == 0 {
		t.Fatalf("cancelled relay wait = %v, stdout=%s stderr=%s", waitErr, runStdout.String(), runStderr.String())
	}
	if _, found, err := v2ReadOwner(sessionDir); err != nil || found {
		t.Fatalf("owner record left behind after cancel: found=%v err=%v", found, err)
	}
}

func TestV2ResumeClearCleanupBlockCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix process group inspection is not supported on Windows")
	}
	root := t.TempDir()
	binary := filepath.Join(root, "convo-relay")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}

	// Spawn a real child in its own process group so ProcessGroupAlive observes
	// a genuine live group before retirement and ESRCH afterward.
	sleeper := exec.Command("python3", "-c", "import os, time; os.setsid(); print(os.getpgrp(), flush=True); time.sleep(30)")
	sleeperStdout, err := sleeper.StdoutPipe()
	if err != nil {
		t.Fatalf("sleeper stdout pipe: %v", err)
	}
	if err := sleeper.Start(); err != nil {
		t.Fatalf("start process-group fixture: %v", err)
	}
	t.Cleanup(func() {
		if sleeper.Process != nil {
			_ = sleeper.Process.Kill()
			_ = sleeper.Wait()
		}
	})
	pgidLine, err := bufio.NewReader(sleeperStdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read fixture pgid: %v", err)
	}
	pgid, err := strconv.Atoi(strings.TrimSpace(pgidLine))
	if err != nil || pgid <= 0 {
		t.Fatalf("parse fixture pgid %q: %v", pgidLine, err)
	}

	planValue, err := plan.FromFlags(plan.Flags{
		SessionID: "cleanup-cli",
		Task:      "clear cleanup block via CLI",
		Agents:    "gemini",
		Rounds:    1,
	})
	if err != nil {
		t.Fatalf("compile plan: %v", err)
	}
	sess, err := session.CreateWithOptions(session.CreateOptions{
		RelayHome: filepath.Join(root, "sessions"),
		Prefix:    "cleanup-cli-",
		Plan:      planValue,
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	settingsPath := filepath.Join(root, "settings.toml")
	if err := os.WriteFile(settingsPath, nil, 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	if err := relayv2.SaveRuntime(sess, relayv2.Runtime{SettingsPath: settingsPath}); err != nil {
		t.Fatalf("save runtime: %v", err)
	}
	if _, err := v2PrepareWorkspace(t.Context(), sess, v2WorkspaceOptions{LaunchCWD: root, Mode: "current"}); err != nil {
		t.Fatalf("prepare workspace: %v", err)
	}
	blobs, err := sess.BlobStore(blobstore.Limits{})
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}
	ref, err := blobs.PutBytes([]byte("partial"), v2TextMediaType)
	if err != nil {
		t.Fatalf("put blob: %v", err)
	}
	writer, err := sess.EventWriter(blobs)
	if err != nil {
		t.Fatalf("open event writer: %v", err)
	}
	now := time.Now().UTC()
	for idx, payload := range []eventlog.Payload{
		eventlog.SessionStartedPayload{PlanDigest: sess.Digest, SessionID: sess.Plan.SessionID},
		eventlog.TurnStartedPayload{ActorID: "slot_0", Round: 1, Role: eventlog.ParticipantRole},
		eventlog.AttemptStartedPayload{ActorID: "slot_0", Attempt: 1},
		eventlog.AttemptFinishedPayload{
			ActorID:                "slot_0",
			Attempt:                1,
			Outcome:                "failed",
			ProviderOutcome:        "failed",
			ProviderProcessGroupID: pgid,
			CleanupFailed:          true,
			Content:                ref,
		},
	} {
		if _, err := writer.Append(eventlog.NewEvent("seed-"+strconv.Itoa(idx+1), now, payload)); err != nil {
			_ = writer.Close()
			t.Fatalf("seed event %d: %v", idx+1, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close seeded writer: %v", err)
	}

	fakeBin := filepath.Join(root, "bin")
	if err := os.MkdirAll(fakeBin, 0o700); err != nil {
		t.Fatalf("mkdir fake bin: %v", err)
	}
	fakeGemini := `#!/bin/sh
printf '{"response":"cleared and resumed"}\n'
`
	if err := os.WriteFile(filepath.Join(fakeBin, "gemini"), []byte(fakeGemini), 0o700); err != nil {
		t.Fatalf("write fake gemini: %v", err)
	}
	env := append(os.Environ(), "PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	beforeEvents, err := os.ReadFile(filepath.Join(sess.Root, eventlog.EventsFilename))
	if err != nil {
		t.Fatalf("read seeded events: %v", err)
	}

	refused := exec.Command(binary, "resume", "--session-dir", sess.Root, "--clear-cleanup-block", "--json")
	refused.Env = env
	refusedOut, refusedErr := refused.CombinedOutput()
	if refusedErr == nil {
		t.Fatalf("resume --clear-cleanup-block succeeded while pgid %d was alive:\n%s", pgid, refusedOut)
	}
	if !strings.Contains(string(refusedOut), "slot_0") || !strings.Contains(string(refusedOut), strconv.Itoa(pgid)) {
		t.Fatalf("refusal output = %q, want actor slot_0 and pgid %d", string(refusedOut), pgid)
	}

	if err := sleeper.Process.Kill(); err != nil {
		t.Fatalf("kill fixture process: %v", err)
	}
	_ = sleeper.Wait()

	cleared := exec.Command(binary, "resume", "--session-dir", sess.Root, "--clear-cleanup-block", "--json")
	cleared.Env = env
	var clearedStdout, clearedStderr bytes.Buffer
	cleared.Stdout = &clearedStdout
	cleared.Stderr = &clearedStderr
	if err := cleared.Run(); err != nil {
		t.Fatalf("resume --clear-cleanup-block after group exit: %v\nstdout:\n%s\nstderr:\n%s", err, clearedStdout.String(), clearedStderr.String())
	}
	report := decodeJSONObject(t, clearedStdout.String())
	if report["status"] != "completed" {
		t.Fatalf("cleared resume report = %#v", report)
	}
	afterEvents, err := os.ReadFile(filepath.Join(sess.Root, eventlog.EventsFilename))
	if err != nil {
		t.Fatalf("read events after clear: %v", err)
	}
	if !bytes.HasPrefix(afterEvents, beforeEvents) {
		t.Fatal("events.jsonl was not preserved as append-only")
	}
	if !strings.Contains(string(afterEvents), `"type":"cleanup_block.cleared"`) {
		t.Fatalf("events.jsonl missing cleanup_block.cleared:\n%s", afterEvents)
	}
}

func TestControlSteerLockErrorPointsToControlCancel(t *testing.T) {
	sess := createV2CancelTestSession(t, "steer-locked")
	lease, err := eventlog.AcquireWriterLease(sess.Root)
	if err != nil {
		t.Fatalf("acquire writer lease: %v", err)
	}
	defer func() { _ = lease.Release() }()

	binary := filepath.Join(t.TempDir(), "convo-relay")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	cmd := exec.Command(binary, "control", "steer", "--session-dir", sess.Root, "new direction")
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("locked control steer = %v, output = %s", err, output)
	}
	want := "convo-relay control cancel " + sess.Plan.SessionID
	if !strings.Contains(string(output), want) {
		t.Fatalf("locked control steer output = %q, want %q", string(output), want)
	}
}
