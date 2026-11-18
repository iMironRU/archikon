//go:build windows

package scan

import (
	"os/exec"
	"syscall"
)

// hideWindow — помощник запускается службой, окно ему не нужно.
func hideWindow(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
}
