//go:build !windows

package camera

import "os/exec"

func configureDecoderProcess(*exec.Cmd) {}
