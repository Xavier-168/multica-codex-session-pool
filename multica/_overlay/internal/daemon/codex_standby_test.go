//go:build unix

// Tests for Xavier-168's first-turn integration with upstream Multica.
package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	"github.com/multica-ai/multica/server/pkg/agent"
)

func firstTurnFixture() Task {
	owner := uuid.NewString()
	a := uuid.NewString()
	return Task{ID: uuid.NewString(), WorkspaceID: uuid.NewString(), WorkspaceSlug: "demo", RuntimeID: uuid.NewString(),
		AgentID: a, Agent: &AgentData{ID: a, Name: "demo", Model: "demo-model", Instructions: "BRIEF_MARK"},
		ChatSessionID: uuid.NewString(), ChatMessage: "REQUEST_MARK", InitiatorType: "member", InitiatorID: owner, AccountableUserID: owner, RuntimeOwnerID: owner}
}

func TestStandbyEligibility(t *testing.T) {
	task := firstTurnFixture()
	original, ok := standbyKey(task)
	if !ok {
		t.Fatal("plain owner chat rejected")
	}
	for name, edit := range map[string]func(*Task){
		"owner":     func(x *Task) { x.RuntimeOwnerID = uuid.NewString() },
		"workspace": func(x *Task) { x.WorkspaceID = uuid.NewString() },
		"user":      func(x *Task) { x.InitiatorID = uuid.NewString() },
		"runtime":   func(x *Task) { x.RuntimeID = uuid.NewString() },
		"agent":     func(x *Task) { x.AgentID = uuid.NewString(); x.Agent.ID = x.AgentID },
		"model":     func(x *Task) { x.Agent.Model = "changed" },
		"effort":    func(x *Task) { x.Agent.ThinkingLevel = "high" },
		"tools":     func(x *Task) { x.Agent.McpConfig = []byte("{\"custom\":true}") },
		"env":       func(x *Task) { x.Agent.CustomEnv = map[string]string{"EXTRA": "x"} },
		"prior":     func(x *Task) { x.PriorSessionID = "old" },
		"workdir":   func(x *Task) { x.PriorWorkDir = "existing" },
	} {
		x := task
		a := *x.Agent
		x.Agent = &a
		edit(&x)
		if key, ok := standbyKey(x); ok && key == original {
			t.Errorf("%s matched", name)
		}
	}
	task.ChatSessionID = ""
	task.IssueID = uuid.NewString()
	task.TriggerAuthorType = "member"
	task.TriggerThreadID = uuid.NewString()
	task.TriggerCommentID = task.TriggerThreadID
	if _, ok := standbyKey(task); !ok {
		t.Error("fresh root comment rejected")
	}
}

// This peer knows only the stdio protocol. The daemon, environment claims,
// task preparation, real agent backend and process pool are not replaced.
const standbyPeer = `#!/bin/sh
set -eu
if [ "$1" != "app-server" ]; then echo "codex-cli 0.179.0"; exit 0; fi
trace="$(dirname "$0")/events"
turn=0
sid="thread-$$"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"userAgent":"local-test"}}\n' "$id" ;;
    *'"method":"thread/start"'*|*'"method":"thread/resume"'*)
      if grep -q '"active":false' "$MULTICA_TASK_ENV_FILE"; then
        case "$line" in *REQUEST_MARK*|*BRIEF_MARK*) exit 71;; esac
        echo "blank:$sid" >> "$trace"
      else
        echo "cold:$sid" >> "$trace"
      fi
      printf '{"id":%s,"result":{"thread":{"id":"%s"}}}\n' "$id" "$sid" ;;
    *'"method":"turn/start"'*)
      grep -q '"active":true' "$MULTICA_TASK_ENV_FILE" || exit 72
      turn=$((turn+1))
      mkdir -p "$CODEX_HOME/sessions"
      touch "$CODEX_HOME/sessions/rollout-test-$sid.jsonl"
      brief=no; request=no
      case "$line" in *BRIEF_MARK*) brief=yes;; esac
      case "$line" in *REQUEST_MARK*) request=yes;; esac
      echo "turn:$sid:$turn:$brief:$request" >> "$trace"
      printf '{"id":%s,"result":{"turn":{"id":"t%s"}}}\n' "$id" "$turn"
      printf '{"method":"turn/started","params":{"threadId":"%s","turn":{"id":"t%s"}}}\n' "$sid" "$turn"
      printf '{"method":"item/completed","params":{"threadId":"%s","turnId":"t%s","item":{"type":"agentMessage","id":"m%s","phase":"final_answer","text":"done"}}}\n' "$sid" "$turn" "$turn"
      printf '{"method":"turn/completed","params":{"threadId":"%s","turn":{"id":"t%s","status":"completed"}}}\n' "$sid" "$turn" ;;
    *) if [ -n "$id" ]; then printf '{"id":%s,"result":{}}\n' "$id"; fi ;;
  esac
done
`

func standbyDaemon(t *testing.T) (*Daemon, Task, context.Context, string, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	task := firstTurnFixture()
	d, _, cleanup := newLeaderReuseTestDaemon(t)
	t.Cleanup(cleanup)
	dir := t.TempDir()
	exe := filepath.Join(dir, "codex")
	writeTestExecutable(t, exe, []byte(standbyPeer))
	d.cfg.Agents = map[string]AgentEntry{"codex": {Path: exe}}
	d.runtimeIndex = map[string]Runtime{task.RuntimeID: {ID: task.RuntimeID, Provider: "codex"}}
	d.agentVersions = map[string]string{"codex": "0.179.0"}
	d.rootCtx = ctx
	d.activeStores = make(map[string]int)
	d.deletingStores = make(map[string]bool)
	d.activeStoresCond = sync.NewCond(&d.activeStoresMu)
	d.warmPool = agent.NewWarmSessionPool(agent.WarmSessionPoolConfig{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	profile := filepath.Join(dir, "profile.json")
	t.Setenv(standbyProfileEnv, profile)
	d.skillCache = NewSkillBundleCache(t.TempDir())
	builtin := SkillData{Source: "builtin", ID: "builtin:multica-platform", Name: "multica-platform", Content: "---\nname: multica-platform\ndescription: example\n---\nTest fixture"}
	ref := skillRefFromBundle(builtin)
	builtin.Hash, builtin.SizeBytes = ref.Hash, ref.SizeBytes
	if err := d.skillCache.Store(task.WorkspaceID, builtin); err != nil {
		t.Fatal(err)
	}
	task.Agent.SkillRefs = []SkillRefData{ref}
	t.Setenv("MULTICA_CODEX_STANDBY", "")
	if d.takeCodexStandby(task, "codex", false) != nil || d.firstTurn.slot != nil {
		t.Fatal("standby must be opt-in")
	}
	t.Setenv("MULTICA_CODEX_STANDBY", "1")
	t.Cleanup(func() { d.warmPool.Close() })
	t.Cleanup(d.firstTurn.close)
	wait := func() {
		t.Helper()
		if d.firstTurn.slot == nil {
			t.Fatal("slot was not started")
		}
		if err := d.firstTurn.slot.WaitReady(ctx); err != nil {
			t.Fatalf("wait for standby: %v", err)
		}
	}
	return d, task, ctx, dir, wait
}

func readyStandby(t *testing.T) (*Daemon, Task, context.Context, func()) {
	t.Helper()
	d, task, ctx, _, wait := standbyDaemon(t)
	task.Agent.SkillRefs = nil
	if s := d.takeCodexStandby(task, "codex", false); s != nil {
		t.Fatal("initial request should be cold")
	}
	wait()
	return d, task, ctx, wait
}

func TestStandbyRunTask(t *testing.T) {
	d, task, ctx, dir, wait := standbyDaemon(t)
	profile := filepath.Join(dir, "profile.json")
	read := func() string { data, _ := os.ReadFile(filepath.Join(dir, "events")); return string(data) }
	run := func(x Task) TaskResult {
		x.ID = uuid.NewString()
		x.AuthToken = "mat_" + uuid.NewString()
		r, err := d.runTask(ctx, x, "codex", 0, d.logger)
		if err != nil || r.Status != "completed" || r.SessionID == "" {
			t.Fatalf("runTask status=%q err=%v trace=%s", r.Status, err, read())
		}
		return r
	}
	cold := run(task)
	wait()
	if trace := read(); strings.Count(trace, "turn:") != 1 || !strings.Contains(trace, "cold:"+cold.SessionID) || strings.Count(trace, "blank:") != 1 {
		t.Fatalf("expected one turn and one empty standby: %s", trace)
	}
	task.ChatSessionID = uuid.NewString()
	first := run(task)
	wait()
	trace := read()
	if first.WorkDir == cold.WorkDir || first.SessionID == cold.SessionID || !strings.Contains(trace, "blank:"+first.SessionID+"\n") || !strings.Contains(trace, "turn:"+first.SessionID+":1:yes:yes") {
		t.Fatalf("first turn did not atomically take blank + brief + request: %s", trace)
	}
	task.PriorWorkDir, task.PriorSessionID = first.WorkDir, first.SessionID
	follow := run(task)
	if follow.SessionID != first.SessionID || !sameDir(t, follow.WorkDir, first.WorkDir) || !strings.Contains(read(), fmt.Sprintf("turn:%s:2:no:yes", first.SessionID)) {
		t.Fatalf("expected same-process follow-up: %s", read())
	}
	task.PriorWorkDir, task.PriorSessionID = "", ""
	task.ChatSessionID = uuid.NewString()
	third := run(task)
	if sameDir(t, third.WorkDir, first.WorkDir) || !strings.Contains(read(), "blank:"+third.SessionID+"\n") || third.SessionID == first.SessionID {
		t.Fatalf("new session did not get its own refill: %s", read())
	}
	wait()
	d.firstTurn.slot.Close()
	d.firstTurn.slot = nil
	data, err := os.ReadFile(profile)
	if err != nil || strings.Contains(string(data), "REQUEST_MARK") || strings.Contains(string(data), "BRIEF_MARK") {
		t.Fatal("invalid saved profile")
	}
	d.preloadStandby()
	wait()
	task.ChatSessionID = uuid.NewString()
	reloaded := run(task)
	if !strings.Contains(read(), "blank:"+reloaded.SessionID+"\n") || reloaded.SessionID == third.SessionID {
		t.Fatalf("preload miss: %s", read())
	}
	wait()
	task.ChatSessionID, task.ChatMessage = "", ""
	task.IssueID = uuid.NewString()
	task.TriggerThreadID = uuid.NewString()
	task.TriggerCommentID = task.TriggerThreadID
	task.TriggerAuthorType = "member"
	task.TriggerCommentContent = "REQUEST_MARK"
	root := run(task)
	if !strings.Contains(read(), "blank:"+root.SessionID+"\n") || !strings.Contains(read(), "turn:"+root.SessionID+":1:yes:yes") {
		t.Fatalf("issue root was not prepared: %s", read())
	}
	t.Log("cold -> blank claimed with brief -> same-thread follow-up -> distinct refill -> preloaded profile -> fresh issue")
}

func TestStandbyProfileIsMetadataOnly(t *testing.T) {
	p, ok := standbyKey(firstTurnFixture())
	if !ok {
		t.Fatal("profile expected")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "spec.json")
	if err := saveStandbyProfile(file, p); err != nil {
		t.Fatal(err)
	}
	if err := saveStandbyProfile(file, p); err == nil {
		t.Fatal("overwrote existing settings")
	}
	got, err := readStandbyProfile(file)
	if err != nil || got != p {
		t.Fatal("profile did not round-trip")
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(file, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := readStandbyProfile(alias); err == nil {
		t.Fatal("symlink accepted")
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readStandbyProfile(file); err == nil {
		t.Fatal("public profile accepted")
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw[:len(raw)-1], []byte(",\"Prompt\":\"must not be persisted\"}")...)
	if err := os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readStandbyProfile(file); err == nil {
		t.Fatal("extra data accepted")
	}
}

// A running cold dispatch already owns the canonical path. A ready blank
// must not let a second delivery of the same task bypass that exclusion.
func TestStandbyRejectsBusyTask(t *testing.T) {
	d, task, ctx, wait := readyStandby(t)
	claim, err := execenv.ClaimEnvRoot(taskRootDirParams(d.cfg.WorkspacesRoot, task))
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Release()
	task.AuthToken = "mat_" + uuid.NewString()
	if _, err = d.runTask(ctx, task, "codex", 0, d.logger); err == nil || !strings.Contains(err.Error(), "held by a running execution") {
		t.Fatalf("duplicate dispatch not blocked by task lock: %v", err)
	}
	wait()
	claim.Release()
	result, err := d.runTask(ctx, task, "codex", 0, d.logger)
	if err != nil || result.Status != "completed" {
		t.Fatalf("claim after release: %v status=%s", err, result.Status)
	}
}

func TestStandbyExitRefillsWithoutTask(t *testing.T) {
	d, _, _, wait := readyStandby(t)
	idle := func() *codexStandby {
		t.Helper()
		var current *codexStandby
		d.firstTurn.slot.Take(func(v *codexStandby) bool { current = v; return false })
		if current == nil {
			t.Fatal("expected an available standby")
		}
		return current
	}
	before := idle()
	dir := before.claim.RootDir()
	before.proc.Close()
	wait()
	after := idle()
	if after == before || !after.proc.Alive() {
		t.Fatal("an exited process remained ready")
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) || d.isActiveEnvRoot(dir) {
		t.Fatalf("old idle root not released: %v", err)
	}
}

func TestStandbyDiscardKeepsRetryIdentity(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission failure requires an unprivileged user")
	}
	d, task, _, _, wait := standbyDaemon(t)
	var logs bytes.Buffer
	d.logger = slog.New(slog.NewTextHandler(&logs, nil))
	task.Agent.SkillRefs = nil
	d.takeCodexStandby(task, "codex", false)
	wait()
	var root, id, workspace string
	d.firstTurn.slot.Take(func(s *codexStandby) bool {
		root = s.claim.RootDir()
		id = s.id
		workspace = s.profile.Workspace
		return false
	})
	if root == "" {
		t.Fatal("missing idle root")
	}
	sub := filepath.Join(root, "blocked")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "leaf"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(sub, 0700)
	d.firstTurn.close()
	if !strings.Contains(logs.String(), "codex standby cleanup failed") || !strings.Contains(logs.String(), id) {
		t.Error("missing cleanup warning and reservation ID")
	}
	owner, err := execenv.ReadEnvRootOwner(root)
	if err != nil || owner == nil || owner.TaskID != id || owner.WorkspaceID != workspace {
		t.Fatalf("lost retry identity after partial removal: %v", err)
	}
	if d.isActiveEnvRoot(root) {
		t.Fatal("failed cleanup leaked active guard")
	}
	if err := os.Chmod(sub, 0700); err != nil {
		t.Fatal(err)
	}
	retry, err := execenv.ClaimEnvRoot(taskRootDirParams(d.cfg.WorkspacesRoot, Task{ID: id, WorkspaceID: workspace, WorkspaceSlug: "demo"}))
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Release()
	if _, err := os.Lstat(sub); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry did not clear stale contents: %v", err)
	}
}

func TestStandbyProfileInterruptedPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	input := io.MultiReader(strings.NewReader("{"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := publishStandbyProfile(path, input); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("write error: %v", err)
	}
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 0 {
		t.Fatalf("partial publication: %v %v", files, err)
	}
	p, _ := standbyKey(firstTurnFixture())
	if err := saveStandbyProfile(path, p); err != nil {
		t.Fatal(err)
	}
	if got, err := readStandbyProfile(path); err != nil || got != p {
		t.Fatalf("retry failed: %v", err)
	}
}

func TestStandbyProfileConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	var wg sync.WaitGroup
	winners := make(chan standbyProfile, 8)
	for range 8 {
		p, _ := standbyKey(firstTurnFixture())
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := saveStandbyProfile(path, p)
			if err == nil {
				winners <- p
			} else if !errors.Is(err, os.ErrExist) {
				t.Errorf("save: %v", err)
			}
		}()
	}
	wg.Wait()
	close(winners)
	if len(winners) != 1 {
		t.Fatalf("want one publisher, got %d", len(winners))
	}
	if got, err := readStandbyProfile(path); err != nil || got != <-winners {
		t.Fatalf("incomplete or overwritten profile: %v", err)
	}
}
