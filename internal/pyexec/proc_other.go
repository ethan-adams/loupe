//go:build !unix

package pyexec

import "os/exec"

// killGroupOnCancel falls back to killing just the child where process groups
// are not available.
func killGroupOnCancel(*exec.Cmd) {}
