//go:build unix

package pg

import (
	"os/exec"
	"syscall"
)

// detach starts cmd in a process group of its own, so that a Ctrl+C typed in the
// terminal does not reach it. Cancelling its context still kills it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
