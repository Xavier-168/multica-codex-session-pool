// First-turn integration for Multica v0.16.0; adapted by Xavier-168.
// See multica/LICENSE and multica/NOTICE in the integration kit.
package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/daemon/execenv"
	pool "github.com/multica-ai/multica/server/internal/daemon/firstturn"
	"github.com/multica-ai/multica/server/pkg/agent"
)

// Copy only immutable launch metadata. No Task pointer, task content, user
// prompt, credentials, user-supplied launch arguments or workspace path.
type standbyProfile struct {
	Workspace, Slug, Runtime, Member, Agent, Name, Model, Effort, Tier string
	SkillHash, MCP                                                     string
	SkillFiles                                                         int
}

func standbyKey(t Task) (standbyProfile, bool) {
	a := t.Agent
	if a == nil || t.ID == "" || t.WorkspaceID == "" || t.WorkspaceSlug == "" || t.RuntimeID == "" ||
		t.AgentID == "" || a.ID != t.AgentID || a.Name == "" || a.Model == "" || t.ModelOverride != "" ||
		t.InitiatorType != "member" || t.InitiatorID == "" || t.InitiatorID != t.RuntimeOwnerID ||
		(t.AccountableUserID != "" && t.AccountableUserID != t.InitiatorID) ||
		t.PriorSessionID != "" || t.PriorWorkDir != "" || t.PriorSessionResumeUnavailable ||
		t.AutopilotRunID != "" || t.SquadID != "" || t.WakeupID != "" || t.DocID != "" || t.QuickCreatePrompt != "" ||
		t.ChatSource != nil || t.ChatFeishuSource != nil || t.ChatChannelType != "" || t.ChatIntro || t.RegenerateQuickActionsFor != "" ||
		len(t.RemoteMCPConnections) > 0 || len(t.PluginHookTools) > 0 || len(t.ConnectedApps) > 0 ||
		len(a.CustomEnv) > 0 || len(a.CustomArgs) > 0 || len(a.DisabledRuntimeSkills) > 0 || len(a.Skills) > 1 {
		return standbyProfile{}, false
	}
	chat := t.ChatSessionID != "" && t.ChatMessage != "" && t.IssueID == ""
	issue := t.IssueID != "" && t.ChatSessionID == "" && t.TriggerAuthorType == "member" &&
		t.TriggerCommentID != "" && t.TriggerCommentID == t.TriggerThreadID && len(t.CoalescedComments) == 0
	if !chat && !issue {
		return standbyProfile{}, false
	}
	switch string(a.McpConfig) {
	case "", "{}", "null":
	default:
		return standbyProfile{}, false
	}
	switch string(a.RuntimeConfig) {
	case "", "{}", "null":
	default:
		return standbyProfile{}, false
	}
	p := standbyProfile{Workspace: t.WorkspaceID, Slug: t.WorkspaceSlug, Runtime: t.RuntimeID,
		Member: t.InitiatorID, Agent: t.AgentID, Name: a.Name, Model: a.Model, Effort: a.ThinkingLevel,
		Tier: a.ServiceTier, MCP: string(a.McpConfig)}
	if len(a.Skills) == 1 {
		sk := a.Skills[0]
		if sk.Source != "builtin" || sk.ID != "builtin:multica-platform" || sk.Hash == "" {
			return standbyProfile{}, false
		}
		p.SkillHash, p.SkillFiles = sk.Hash, len(sk.Files)
	}
	return p, p.valid()
}

type firstTurnManager struct {
	mu     sync.Mutex
	closed bool
	slot   *pool.Slot[*codexStandby]
}

func (m *firstTurnManager) close() {
	m.mu.Lock()
	m.closed = true
	s := m.slot
	m.mu.Unlock()
	if s != nil {
		s.Close()
	}
}

// An absolute, operator-chosen path enables learning across restarts.
// The file is a hint, not an authorization. Never persist the task itself.
const standbyProfileEnv = "MULTICA_CODEX_STANDBY_PROFILE"

func (p standbyProfile) valid() bool {
	for _, id := range []string{p.Workspace, p.Runtime, p.Member, p.Agent} {
		u, err := uuid.Parse(id)
		if err != nil || u == uuid.Nil || u.String() != id {
			return false
		}
	}
	if p.SkillHash != "" {
		digest, ok := strings.CutPrefix(p.SkillHash, "sha256:")
		if !ok || len(digest) != 64 || p.SkillFiles < 0 {
			return false
		}
		for _, c := range digest {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return p.Slug != "" && p.Name != "" && p.Model != "" && (p.MCP == "" || p.MCP == "{}" || p.MCP == "null")
}

func saveStandbyProfile(path string, p standbyProfile) error {
	raw, err := json.Marshal(p)
	if err != nil || !p.valid() || len(raw) > 4096 || !filepath.IsAbs(path) {
		return errors.New("invalid standby profile")
	}
	return publishStandbyProfile(path, bytes.NewReader(raw))
}

// Publish a complete, private inode without replacing a concurrent writer.
// The temp file and final name must be on the same filesystem.
func publishStandbyProfile(path string, src io.Reader) error {
	if _, err := os.Lstat(path); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".standby-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = io.Copy(f, src); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}

func readStandbyProfile(path string) (standbyProfile, error) {
	var p standbyProfile
	if !filepath.IsAbs(path) {
		return p, errors.New("absolute path required")
	}
	stat, err := os.Lstat(path)
	if err != nil {
		return p, err
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm()&0077 != 0 || stat.Size() > 4096 {
		return p, errors.New("invalid standby file")
	}
	file, err := os.Open(path)
	if err != nil {
		return p, err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(stat, actual) {
		return p, errors.New("standby file changed")
	}
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(data) > 4096 {
		return p, errors.New("invalid standby data")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF || !p.valid() {
		return p, errors.New("invalid standby profile")
	}
	return p, nil
}

func (d *Daemon) preloadStandby() {
	path := os.Getenv(standbyProfileEnv)
	if path == "" || d.warmPool == nil || os.Getenv("MULTICA_CODEX_STANDBY") != "1" {
		return
	}
	p, err := readStandbyProfile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			d.logger.Warn("ignoring invalid standby profile")
		}
		return
	}
	d.standbySlot(p)
}

// Only one worker per daemon. A nil result keeps the first live request cold.
func (d *Daemon) standbySlot(p standbyProfile) *pool.Slot[*codexStandby] {
	m := &d.firstTurn
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	if m.slot != nil {
		return m.slot
	}
	if path := os.Getenv(standbyProfileEnv); path != "" {
		if err := saveStandbyProfile(path, p); err != nil && !errors.Is(err, os.ErrExist) {
			d.logger.Warn("could not persist standby settings; using memory only")
		}
	}
	m.slot = pool.NewMonitored(d.rootCtx, func(ctx context.Context) (*codexStandby, error) {
		bounded, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		item, err := d.buildCodexStandby(bounded, p)
		if err != nil {
			d.logger.Warn("codex standby unavailable; retaining cold path")
		} else {
			d.logger.Info("codex standby ready")
		}
		return item, err
	}, (*codexStandby).discard, func(s *codexStandby) <-chan struct{} { return s.proc.Done() })
	return nil
}

// Without a saved profile the first eligible request teaches the launch shape.
func (d *Daemon) takeCodexStandby(t Task, provider string, custom bool) *codexStandby {
	if provider != "codex" || custom || d.warmPool == nil || d.rootCtx == nil ||
		os.Getenv("MULTICA_CODEX_STANDBY") != "1" {
		return nil
	}
	p, ok := standbyKey(t)
	if !ok {
		return nil
	}
	local, err := localDirectoryAssignmentForTask(t, d.cfg.DaemonID)
	if err != nil || local != nil {
		return nil
	}
	slot := d.standbySlot(p)
	if slot == nil {
		return nil
	}
	s, ok := slot.Take(func(v *codexStandby) bool { return v.profile == p })
	if !ok {
		return nil
	}
	info, err := os.Lstat(s.claim.RootDir())
	if err != nil || !os.SameFile(s.root, info) || !s.proc.Alive() || s.claim.BindStandby(t.WorkspaceID, s.id, t.ID) != nil {
		s.discard()
		return nil
	}
	return s
}

type codexStandby struct {
	id      string
	profile standbyProfile
	proc    *agent.PreparedCodex
	claim   *execenv.EnvRootClaim
	release func()
	root    os.FileInfo
	logger  *slog.Logger
}

func (s *codexStandby) finish() {
	s.proc.Close()
	s.claim.Release()
	s.release()
}

// Only unbound roots created by this instance qualify for removal.
func (s *codexStandby) discard() {
	s.proc.Close()
	defer s.release()
	defer s.claim.Release()
	if err := s.claim.DiscardStandby(s.profile.Workspace, s.id, s.root); err != nil {
		s.logger.Warn("codex standby cleanup failed", "reservation", s.id, "workspace", s.profile.Workspace, "root", s.claim.RootDir(), "error", err)
	}
}

func (d *Daemon) buildCodexStandby(ctx context.Context, p standbyProfile) (*codexStandby, error) {
	rt := d.findRuntime(p.Runtime)
	if rt == nil || rt.Provider != "codex" || rt.ProfileID != "" {
		return nil, errors.New("built-in runtime not ready")
	}
	entry, ok := d.agents()["codex"]
	if !ok {
		return nil, errors.New("Codex unavailable")
	}
	entry, version, err := d.resolveAgentEntryForLaunch(ctx, "codex", entry)
	if err != nil {
		return nil, err
	}
	var skills []SkillData
	if p.SkillHash != "" {
		skill, ok := d.skillCache.Load(p.Workspace, SkillRefData{ID: "builtin:multica-platform", Source: "builtin", Hash: p.SkillHash, FileCount: p.SkillFiles})
		if !ok {
			return nil, errors.New("missing built-in platform bundle")
		}
		skills = []SkillData{skill}
	}
	id := uuid.NewString()
	t := Task{ID: id, WorkspaceID: p.Workspace, WorkspaceSlug: p.Slug, AgentID: p.Agent}
	claim, err := execenv.ClaimEnvRoot(taskRootDirParams(d.cfg.WorkspacesRoot, t))
	if err != nil {
		return nil, err
	}
	s := &codexStandby{logger: d.logger, id: id, profile: p, claim: claim, release: d.markActiveEnvRoot(claim.RootDir())}
	success := false
	defer func() {
		if !success {
			s.discard()
		}
	}()
	s.root, err = os.Lstat(claim.RootDir())
	if err != nil {
		return nil, err
	}
	extras := defaultArgsForProvider(d.cfg, "codex")
	env, err := d.prepareExecutionEnvironment(ctx, execenv.PrepareParams{
		WorkspacesRoot: d.cfg.WorkspacesRoot, WorkspaceID: p.Workspace, WorkspaceSlug: p.Slug, TaskID: id, AgentName: p.Name,
		Provider: "codex", CodexVersion: version, Profile: d.cfg.Profile, EnvRootPreclaimed: true,
		CodexCustomArgs: agent.NormalizeCodexLaunchArgs(extras, nil, nil, d.logger),
		Task:            execenv.TaskContextForEnv{AgentID: p.Agent, AgentName: p.Name, AgentSkills: convertSkillsForEnv(skills)},
	})
	if err != nil {
		return nil, err
	}
	if env.RootDir != claim.RootDir() || env.CodexHome == "" || env.WorkDir != filepath.Join(env.RootDir, "workdir") {
		return nil, errors.New("unexpected standby path")
	}
	if _, e := os.Lstat(filepath.Join(env.WorkDir, "AGENTS.md")); !errors.Is(e, os.ErrNotExist) {
		return nil, errors.New("unexpected standby instructions")
	}
	vars := taskMulticaEnvironment(t, "codex", p.Name, "", env.MulticaConfigRoot, d.cfg.WorkspacesRoot, d.cfg.ServerBaseURL, d.cfg.HealthPort, 0, "")
	if mode := repoCheckoutModeFor("codex", runtime.GOOS); mode != "" {
		vars[repoCheckoutModeEnv] = mode
	}
	if err := configureTaskCLIEnvironment(vars); err != nil {
		return nil, err
	}
	vars["CODEX_HOME"] = env.CodexHome
	vars[agent.TaskEnvFileEnv] = "1"
	if err := configureCodexTaskShellEnvironment("codex", env.CodexHome, os.Environ(), vars, nil, d.logger); err != nil {
		return nil, err
	}
	delete(vars, agent.TaskEnvFileEnv)
	for k := range vars {
		if agent.IsTaskEnvVolatileKey(k) {
			delete(vars, k)
		}
	}
	s.proc, err = agent.PrepareCodex(ctx, agent.Config{ExecutablePath: entry.Path, CLIVersion: version, CodexVersion: version, Env: vars, Logger: d.logger, RuntimeID: p.Runtime, DaemonVersion: d.cfg.CLIVersion, BuiltinRuntime: true, WarmPool: d.warmPool},
		agent.ExecOptions{Cwd: env.WorkDir, Model: p.Model, ThinkingLevel: p.Effort, ServiceTier: p.Tier, McpConfig: []byte(p.MCP), ExtraArgs: extras, HandshakeTimeout: d.cfg.CodexHandshakeTimeout, ThreadHandshakeTimeout: d.cfg.CodexThreadHandshakeTimeout})
	if err != nil {
		return nil, err
	}
	success = true
	return s, nil
}
