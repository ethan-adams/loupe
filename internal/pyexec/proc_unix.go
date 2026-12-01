//go:build unix

package pyexec

import (
	"os/exec"
	"syscall"
)

// killGroupOnCancel starts the child in its own session and kills its whole
// process group on timeout, so nothing it started outlives it. A new session
// (not just a new group) also leaves the child without a controlling
// terminal. With one, it could open /dev/tty and push keystrokes into the
// terminal Loupe was started from (TIOCSTI), which the shell would then run.
func killGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
