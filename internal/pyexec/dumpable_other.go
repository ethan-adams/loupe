//go:build !linux

package pyexec

// hideFromChildren does nothing here. Only Linux exposes a process's
// environment through /proc, and only Linux has the switch to close it.
func hideFromChildren() {}
