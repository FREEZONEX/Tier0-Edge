//go:build !windows

package streamexecutor

import "os/exec"

func configureLocalCommand(*exec.Cmd) {}
