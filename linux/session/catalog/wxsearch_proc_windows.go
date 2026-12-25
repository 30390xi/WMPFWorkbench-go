//go:build windows

package catalog

import (
	"os/exec"
	"syscall"
)

func hideWXSearchWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
