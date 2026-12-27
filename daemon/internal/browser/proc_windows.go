//go:build windows

package browser

import "os/exec"

func setWorkerProcessGroup(_ *exec.Cmd) {}

func terminateWorkerProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func killWorkerProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
