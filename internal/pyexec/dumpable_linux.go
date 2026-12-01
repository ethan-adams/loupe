package pyexec

import (
	"sync"
	"syscall"
)

var hideOnce sync.Once

// hideFromChildren marks Loupe as non-dumpable. On Linux that makes
// /proc/<pid>/environ and /proc/<pid>/mem unreadable to other processes of
// the same user and refuses ptrace from them. Without it the child could read
// the environment Loupe just scrubbed straight back out of /proc.
func hideFromChildren() {
	hideOnce.Do(func() {
		const prSetDumpable = 4
		_, _, _ = syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0)
	})
}
