//go:build !windows

package scan

import "os/exec"

// hideWindow — на не-Windows окон у процессов нет.
func hideWindow(cmd *exec.Cmd) {}
