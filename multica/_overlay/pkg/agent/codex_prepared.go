// First-turn integration for Multica v0.16.0; adapted by Xavier-168.
// See multica/LICENSE and multica/NOTICE in the integration kit.
package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
)

// PreparedCodex owns exactly one unprompted thread. It never enters the
// session pool until it has been claimed and completed a real turn.
type PreparedCodex struct {
	process            atomic.Pointer[codexProcess]
	done               <-chan struct{}
	dir, exe           os.FileInfo
	version, runtimeID string
}

func (c *codexClient) initializeCodex(runCtx context.Context) error {
	_, err := c.request(runCtx, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "multica-agent-sdk",
			"title":   "Multica Agent SDK",
			"version": "0.2.0",
		},
		"capabilities": map[string]any{
			"experimentalApi": true,
		},
	})
	return err
}

// PrepareCodex stops at thread/start. No user input, overlay credentials,
// model turn or persistent conversation may be supplied here.
func PrepareCodex(ctx context.Context, cfg Config, opts ExecOptions) (*PreparedCodex, error) {
	if !cfg.BuiltinRuntime || cfg.WarmPool == nil || cfg.RuntimeID == "" || cfg.ExecutablePath == "" || cfg.TaskID != "" || len(cfg.LaunchPrefix) != 0 ||
		opts.Cwd == "" || opts.Model == "" || opts.ResumeSessionID != "" || len(opts.CustomArgs) != 0 ||
		opts.FirstBrief != "" || opts.ResumeExpected || opts.TaskToken != "" || opts.SkillInvocation != nil || opts.Standby != nil || opts.ThreadName != "" || opts.SystemPrompt != "" ||
		hasManagedCodexMcpConfig(opts.McpConfig) || cfg.Env["CODEX_HOME"] == "" {
		return nil, errors.New("invalid Codex standby configuration")
	}
	for k, v := range cfg.Env {
		if IsTaskEnvVolatileKey(k) && v != "" {
			return nil, errors.New("standby has active task context")
		}
	}
	path := cfg.ExecutablePath
	bin, err := exec.LookPath(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(bin)
	if err != nil {
		return nil, err
	}
	cwd, err := os.Stat(opts.Cwd)
	if err != nil {
		return nil, err
	}
	if err = ensureCodexMcpConfig(filepath.Join(cfg.Env["CODEX_HOME"], "config.toml"), nil, cfg.Logger); err != nil {
		return nil, err
	}
	b := &codexBackend{cfg: cfg, preparing: true}
	opts.ExtraArgs = filterCodexShellEnvConfigOverrides(opts.ExtraArgs, cfg.Logger)
	cmd := cfg.commandAt(path)
	args := buildCodexArgs(opts, cfg.Logger)
	hash := b.warmFingerprint(path, cmd, args, opts)
	hs, ts := resolveCodexHandshakeTimeouts(opts)
	proc, err := b.spawnCodexProcess(cmd, args, opts, true, hash, hs, ts, 1)
	if err != nil {
		return nil, err
	}
	go proc.readStdout()
	ok := false
	defer func() {
		if !ok {
			proc.Close()
		}
	}()
	c := proc.client
	if err = c.initializeCodex(ctx); err != nil {
		return nil, err
	}
	c.notify("initialized")
	sid, resumed, err := c.startOrResumeThread(ctx, opts, cfg.Logger)
	if err != nil {
		return nil, err
	}
	if resumed || sid == "" || ctx.Err() != nil || !proc.Alive() {
		return nil, errors.New("no empty Codex thread")
	}
	proc.threadID = sid
	c.setThreadID(sid)
	slot := &PreparedCodex{done: proc.readerDone, dir: cwd, exe: info, version: cfg.CLIVersion, runtimeID: cfg.RuntimeID}
	slot.process.Store(proc)
	ok = true
	return slot, nil
}

// Done closes when the app-server stream ends, including during idle time.
func (s *PreparedCodex) Done() <-chan struct{} { return s.done }

func (s *PreparedCodex) Close() {
	if s != nil {
		if p := s.process.Swap(nil); p != nil {
			p.Close()
		}
	}
}
func (s *PreparedCodex) Alive() bool {
	if s == nil {
		return false
	}
	p := s.process.Load()
	return p != nil && p.Alive()
}
func (s *PreparedCodex) take(b *codexBackend, path string, cmd Command, args []string, opts ExecOptions, fingerprint string) *codexProcess {
	p := s.process.Swap(nil)
	if p == nil {
		return nil
	}
	success := false
	defer func() {
		if !success {
			p.Close()
		}
	}()
	if opts.ResumeExpected || opts.ResumeSessionID != "" || !b.cfg.BuiltinRuntime || b.cfg.RuntimeID != s.runtimeID || b.cfg.CLIVersion != s.version || b.cfg.TaskID == "" ||
		b.cfg.Env["MULTICA_TASK_ID"] != b.cfg.TaskID || b.cfg.Env["MULTICA_TOKEN"] == "" || !p.Alive() {
		return nil
	}
	cwd, err := os.Stat(opts.Cwd)
	if err != nil || !os.SameFile(cwd, s.dir) {
		return nil
	}
	bin, err := exec.LookPath(path)
	if err != nil {
		return nil
	}
	info, err := os.Stat(bin)
	if err != nil || !os.SameFile(info, s.exe) || info.ModTime() != s.exe.ModTime() {
		return nil
	}
	// The workspace brief did not exist during preparation. Every other
	// launch input, including model, tool policy and skill home, must match.
	neutral := opts
	neutral.WarmPoolBriefHash = ""
	if p.fingerprint != b.warmFingerprint(path, cmd, args, neutral) {
		b.cfg.Logger.Info("codex standby configuration changed; cold launch")
		return nil
	}
	if err = WriteTaskEnvFile(p.taskEnvFile, b.cfg.Env); err != nil {
		return nil
	}
	p.fingerprint = fingerprint
	success = true
	b.cfg.Logger.Info("codex first turn using prepared thread", "pid", p.cmd.Process.Pid)
	return p
}
