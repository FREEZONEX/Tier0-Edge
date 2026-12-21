package streamexecutor

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func configureLocalCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
