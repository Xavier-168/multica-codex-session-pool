// First-turn integration for Multica v0.16.0; adapted by Xavier-168.
// See multica/LICENSE and multica/NOTICE in the integration kit.
package execenv

import (
	"errors"
	"fmt"
	"os"
)

// BindStandby transfers a still-locked, unassigned root to a real task.
// The original random path remains stable for the running Codex child.
func (c *EnvRootClaim) BindStandby(workspace, reservation, task string) error {
	if task == "" || reservation == task {
		return fmt.Errorf("invalid standby transfer")
	}
	if err := c.checkStandby(workspace, reservation); err != nil {
		return err
	}
	return writeEnvRootOwner(c.rootDir, workspace, task)
}

// DiscardStandby preserves owner and lock markers if clearing contents fails.
// Keep the claim until cleanup has finished so a later retry can identify it.
func (c *EnvRootClaim) DiscardStandby(workspace, reservation string, original os.FileInfo) error {
	root := c.RootDir()
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if original == nil || !os.SameFile(info, original) {
		return errors.New("standby directory changed")
	}
	if err := c.checkStandby(workspace, reservation); err != nil {
		return err
	}
	if err := resetEnvRootContents(root); err != nil {
		return err
	}
	return os.RemoveAll(root)
}

func (c *EnvRootClaim) checkStandby(workspace, reservation string) error {
	if c == nil || c.lock == nil || workspace == "" || reservation == "" {
		return errors.New("invalid standby claim")
	}
	own, err := ReadEnvRootOwner(c.rootDir)
	if err != nil || own == nil || own.WorkspaceID != workspace || own.TaskID != reservation {
		return fmt.Errorf("standby ownership changed")
	}
	if _, err = ReadManagedEnvProvenance(c.rootDir); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("standby already has provenance")
	}
	return nil
}
