// Package pyexec runs Python that a model wrote. That code is untrusted, so
// every run gets the same containment, applied as far as the platform allows:
//
//   - a working directory of its own (the caller's repo dir, or a fresh temp dir)
//   - no inherited environment: only PATH, HOME and TMPDIR (both set to the
//     working directory) and a locale, so secrets in the parent's environment
//     are not visible
//   - hard resource limits set before the code runs: CPU seconds, file size,
//     open files, no new processes, no core dumps, and an address space cap
//     where the OS supports it (Linux does; macOS refuses it)
//   - a wall clock timeout, after which the whole process group is killed
//   - captured output capped in size
//   - no network and no writes outside the working directory, when the
//     platform has a way to do that without root: sandbox-exec on macOS, a new
//     user and network namespace (unshare) on Linux where unprivileged
//     namespaces are allowed
//
// This is not a sandbox. The code runs as the same OS user as Loupe and can
// read any file that user can read. Where no network isolation is available it
// can also open network connections. Isolation reports what was applied.
package pyexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Limits bound one run. Zero fields take the defaults.
type Limits struct {
	Wall      time.Duration // wall clock timeout (default 10s)
	CPUSecs   int           // CPU time (default 5)
	FileBytes int64         // largest file it may write (default 1 MiB)
	MemBytes  int64         // address space, where the OS enforces it (default 1 GiB)
	OpenFiles int           // open file descriptors (default 64)
	OutBytes  int           // captured stdout+stderr kept (default 64 KiB)
}

func (l Limits) withDefaults() Limits {
	if l.Wall <= 0 {
		l.Wall = 10 * time.Second
	}
	if l.CPUSecs <= 0 {
		l.CPUSecs = 5
	}
	if l.FileBytes <= 0 {
		l.FileBytes = 1 << 20
	}
	if l.MemBytes <= 0 {
		l.MemBytes = 1 << 30
	}
	if l.OpenFiles <= 0 {
		l.OpenFiles = 64
	}
	if l.OutBytes <= 0 {
		l.OutBytes = 64 << 10
	}
	return l
}

// Result is what one run produced.
type Result struct {
	Output    string // combined stdout and stderr, capped at Limits.OutBytes
	Truncated bool   // output went past the cap
	TimedOut  bool   // killed at the wall clock timeout
	Err       error  // non-nil if the process did not exit 0
}

// bootstrap runs first, in the same interpreter: it lowers the hard limits
// (which an unprivileged process can never raise again) and then runs the
// script. A limit the OS rejects is skipped, not fatal.
const bootstrap = `import resource, runpy, sys
def _lim(name, v):
    r = getattr(resource, name, None)
    if r is None:
        return
    try:
        resource.setrlimit(r, (v, v))
    except (ValueError, OSError):
        pass
_lim("RLIMIT_CPU", int(sys.argv[2]))
_lim("RLIMIT_FSIZE", int(sys.argv[3]))
_lim("RLIMIT_AS", int(sys.argv[4]))
_lim("RLIMIT_NOFILE", int(sys.argv[5]))
_lim("RLIMIT_CORE", 0)
_lim("RLIMIT_NPROC", 0)
_path = sys.argv[1]
sys.argv = [_path]
del _lim, resource
runpy.run_path(_path, run_name="__main__")
`

// RunFile runs script (a path relative to dir, or absolute) with dir as its
// working directory. dir is on the import path, so the script can import
// sibling modules.
func RunFile(ctx context.Context, dir, script string, lim Limits) Result {
	lim = lim.withDefaults()
	py, err := exec.LookPath("python3")
	if err != nil {
		return Result{Err: fmt.Errorf("python3 not found: %w", err)}
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Result{Err: err}
	}

	// -E ignores PYTHON* variables, -s skips the user site directory, -B writes
	// no .pyc files. -c (not -I) keeps the working directory importable.
	args := []string{py, "-E", "-s", "-B", "-c", bootstrap, script,
		fmt.Sprint(lim.CPUSecs), fmt.Sprint(lim.FileBytes), fmt.Sprint(lim.MemBytes), fmt.Sprint(lim.OpenFiles)}
	args = append(isolationPrefix(realDir), args...)

	cctx, cancel := context.WithTimeout(ctx, lim.Wall)
	defer cancel()
	cmd := exec.CommandContext(cctx, args[0], args[1:]...)
	cmd.Dir = realDir
	cmd.Env = []string{
		"PATH=" + filepath.Dir(py) + ":/usr/bin:/bin",
		"HOME=" + realDir,
		"TMPDIR=" + realDir,
		"LANG=C.UTF-8",
	}
	killGroupOnCancel(cmd)
	cmd.WaitDelay = time.Second

	out := &capped{max: lim.OutBytes}
	cmd.Stdout, cmd.Stderr = out, out
	runErr := cmd.Run()

	res := Result{Output: out.buf.String(), Truncated: out.over, Err: runErr}
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
	}
	return res
}

// RunSource writes src to a fresh temp dir, runs it there, and removes the dir.
func RunSource(ctx context.Context, src string, lim Limits) Result {
	dir, err := os.MkdirTemp("", "loupe-exec-*")
	if err != nil {
		return Result{Err: err}
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "main.py"), []byte(src), 0o600); err != nil {
		return Result{Err: err}
	}
	return RunFile(ctx, dir, "main.py", lim)
}

// capped keeps the first max bytes written and drops the rest, so a script
// printing without end cannot exhaust Loupe's memory.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
	mu   sync.Mutex
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.max - c.buf.Len(); room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
			c.over = true
		} else {
			c.buf.Write(p)
		}
	} else if len(p) > 0 {
		c.over = true
	}
	return len(p), nil
}

var (
	probeOnce sync.Once
	isolation string // "sandbox-exec", "unshare", or ""
)

// Isolation names the network and filesystem isolation in use on this
// machine, or says plainly that there is none.
func Isolation() string {
	probe()
	switch isolation {
	case "sandbox-exec":
		return "sandbox-exec: no network, writes only inside the working directory"
	case "unshare":
		return "unshare: new user and network namespace, no network"
	default:
		return "none available: rlimits and a scrubbed environment only, network is reachable"
	}
}

func isolationPrefix(dir string) []string {
	probe()
	switch isolation {
	case "sandbox-exec":
		return []string{"sandbox-exec", "-p", seatbeltProfile(dir)}
	case "unshare":
		return []string{"unshare", "--user", "--map-root-user", "--net", "--"}
	}
	return nil
}

func seatbeltProfile(dir string) string {
	q := strings.ReplaceAll(dir, `"`, `\"`)
	return `(version 1)(allow default)(deny network*)(deny file-write*)` +
		`(allow file-write* (subpath "` + q + `") (literal "/dev/null"))`
}

// probe picks an isolation mechanism by actually running python3 under it once.
// A mechanism that is installed but not permitted (common for unprivileged
// namespaces on hardened Linux) fails the probe and is not used.
func probe() {
	probeOnce.Do(func() {
		if os.Getenv("LOUPE_EXEC_NO_ISOLATION") != "" {
			return
		}
		py, err := exec.LookPath("python3")
		if err != nil {
			return
		}
		dir, err := os.MkdirTemp("", "loupe-probe-*")
		if err != nil {
			return
		}
		defer os.RemoveAll(dir)
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			dir = real
		}
		try := func(name string, prefix ...string) bool {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			args := append(prefix, py, "-c", "print('ok')")
			out, err := exec.CommandContext(ctx, args[0], args[1:]...).Output()
			if err == nil && strings.TrimSpace(string(out)) == "ok" {
				isolation = name
				return true
			}
			return false
		}
		switch runtime.GOOS {
		case "darwin":
			if _, err := exec.LookPath("sandbox-exec"); err == nil {
				try("sandbox-exec", "sandbox-exec", "-p", seatbeltProfile(dir))
			}
		case "linux":
			if _, err := exec.LookPath("unshare"); err == nil {
				try("unshare", "unshare", "--user", "--map-root-user", "--net", "--")
			}
		}
	})
}
