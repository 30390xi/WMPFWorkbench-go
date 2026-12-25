//go:build windows

package dumpclient

import "os/exec"

func setProcessGroup(cmd *exec.Cmd) {}

func stopStartedProcess(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
