//go:build !linux

package main

import "os/exec"

func setDriverProcessGroup(cmd *exec.Cmd) {}

func killDriverProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
