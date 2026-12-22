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
	if c == nil || c.lock == nil || workspace == "" || reservation == "" || task == "" || reservation == task {
		return fmt.Errorf("invalid standby transfer")
	}
	own, err := ReadEnvRootOwner(c.rootDir)
	if err != nil || own == nil || own.WorkspaceID != workspace || own.TaskID != reservation {
		return fmt.Errorf("standby ownership changed")
	}
	if _, err = ReadManagedEnvProvenance(c.rootDir); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("standby already has provenance")
	}
	return writeEnvRootOwner(c.rootDir, workspace, task)
}
