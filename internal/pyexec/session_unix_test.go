//go:build unix

package pyexec

import (
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// The child must not share Loupe's session. In the same session it has
// Loupe's controlling terminal and can push keystrokes into it.
func TestChildRunsInItsOwnSession(t *testing.T) {
	needPython(t)
	mine, _, errno := syscall.Syscall(syscall.SYS_GETSID, 0, 0, 0)
	if errno != 0 {
		t.Skip(errno.Error())
	}
	res := run(t, "import os\nprint(os.getsid(0))\n", Limits{})
	if strings.TrimSpace(res.Output) == strconv.Itoa(int(mine)) {
		t.Fatalf("child shares session %d with its parent", mine)
	}
	if res.Err != nil {
		t.Fatalf("script did not run: %q, %v", res.Output, res.Err)
	}
}
