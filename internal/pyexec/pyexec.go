// Package pyexec runs Python that a model wrote. That code is untrusted, so
// every run gets the same containment, applied as far as the platform allows:
//
//   - a working directory of its own (the caller's repo dir, or a fresh temp dir)
//   - no inherited environment: only PATH, HOME and TMPDIR (both set to the
//     working directory) and a locale. On Linux, Loupe also marks itself
//     non-dumpable so the child cannot read Loupe's own environment back out
//     of /proc. On macOS the child can still read the environment of other
//     processes of the same user (see SECURITY.md)
//   - hard resource limits set before the code runs: CPU seconds, file size,
//     open files, no new processes, no core dumps, and an address space cap
//     where the OS supports it (Linux does; macOS refuses it). The limits are
//     set before the working directory is on the import path, so a file in
//     that directory cannot shadow a module the limits depend on
//   - a session of its own, so it has no controlling terminal to type into
//   - a wall clock timeout, after which the whole process group is killed
//   - captured output capped in size
//   - when the platform has a way to do that without root: no network, no
//     writes outside the working directory, no reads of the home directory,
//     and no signals to other processes. That is sandbox-exec on macOS and
//     bubblewrap on Linux. Linux without bubblewrap falls back to unshare,
//     which only takes away the network and the view of other processes
//
// This is containment, not a guarantee. The code runs as the same OS user as
// Loupe. Outside the home directory it can read what that user can read, and
// where no isolation is available it can also read the home directory, write
// anywhere the user can, and open network connections. Isolation reports what
// was applied.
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
//
// The interpreter starts with -I, so the working directory is not on the
// import path while resource and runpy are imported. It is added only after
// the limits are in place. Otherwise a resource.py written into the working
// directory would run first, with no limits at all.
const bootstrap = `import sys
sys.path[:] = [p for p in sys.path if p]
import resource, runpy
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
sys.path.insert(0, sys.argv[6])
sys.argv = [_path]
del _lim, resource
runpy.run_path(_path, run_name="__main__")
`

// RunFile runs script (a path relative to dir, or absolute) with dir as its
// working directory. dir is on the import path, so the script can import
// sibling modules.
func RunFile(ctx context.Context, dir, script string, lim Limits) Result {
	lim = lim.withDefaults()
	py, _ := interpreter()
	if py == "" {
		return Result{Err: errors.New("python3 not found")}
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return Result{Err: err}
	}
	hideFromChildren()

	// -I ignores PYTHON* variables, skips the user site directory, and keeps
	// the working directory off the import path until the bootstrap adds it.
	// -B writes no .pyc files.
	args := []string{py, "-I", "-B", "-c", bootstrap, script,
		fmt.Sprint(lim.CPUSecs), fmt.Sprint(lim.FileBytes), fmt.Sprint(lim.MemBytes), fmt.Sprint(lim.OpenFiles), realDir}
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
	interpOnce  sync.Once
	interpPath  string   // the real interpreter binary, not a version manager shim
	interpRoots []string // where that interpreter and its standard library live
)

// interpreter finds python3 once and asks it where it really lives. Running
// the real binary (not a shim script that forks) lets the strict isolation
// deny new processes, and the roots let it keep the standard library readable
// when Python is installed under the home directory.
func interpreter() (string, []string) {
	interpOnce.Do(func() {
		py, err := exec.LookPath("python3")
		if err != nil {
			return
		}
		interpPath = py
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, py, "-I", "-c",
			"import sys\nprint(sys.executable)\nprint(sys.prefix)\nprint(sys.base_prefix)").Output()
		if err != nil {
			return
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if exe := lines[0]; filepath.IsAbs(exe) {
			if _, err := os.Stat(exe); err == nil {
				interpPath = exe
			}
		}
		roots := lines[1:]
		if real, err := filepath.EvalSymlinks(interpPath); err == nil {
			roots = append(roots, filepath.Dir(real))
		}
		for _, r := range roots {
			if real, err := filepath.EvalSymlinks(r); err == nil && real != "/" {
				interpRoots = append(interpRoots, real)
			}
		}
	})
	return interpPath, interpRoots
}

var (
	probeOnce sync.Once
	isolation string // "sandbox-exec", "sandbox-exec-basic", "bwrap", "unshare", or ""
)

// Isolation names the network and filesystem isolation in use on this
// machine, or says plainly that there is none.
func Isolation() string {
	probe()
	switch isolation {
	case "sandbox-exec":
		return "sandbox-exec: no network, writes only inside the working directory, no reads of the home directory, no signals to other processes"
	case "sandbox-exec-basic":
		return "sandbox-exec (basic): no network, writes only inside the working directory"
	case "bwrap":
		return "bwrap: no network, writes only inside the working directory, no reads of the home directory, other processes hidden"
	case "unshare":
		return "unshare: no network, other processes hidden. Files and local sockets are still reachable"
	default:
		return "none available: rlimits and a scrubbed environment only, network is reachable"
	}
}

func isolationPrefix(dir string) []string {
	probe()
	return prefixFor(isolation, dir)
}

func prefixFor(name, dir string) []string {
	switch name {
	case "sandbox-exec":
		return []string{"sandbox-exec", "-p", seatbeltProfile(dir, true)}
	case "sandbox-exec-basic":
		return []string{"sandbox-exec", "-p", seatbeltProfile(dir, false)}
	case "bwrap":
		return bwrapPrefix(dir)
	case "unshare":
		// A new PID namespace with its own /proc: the code cannot see, signal,
		// or read the memory and environment of anything outside it.
		return []string{"unshare", "--user", "--map-root-user", "--net", "--pid", "--fork", "--kill-child", "--mount-proc", "--"}
	}
	return nil
}

// homeDir is the user's real home directory, or "" when there is none worth
// hiding (unset, missing, or the filesystem root).
func homeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	real, err := filepath.EvalSymlinks(home)
	if err != nil || real == "/" {
		return ""
	}
	return real
}

func sbQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// seatbeltProfile is the macOS sandbox profile. Both forms deny the network
// and writes outside dir. The strict form also denies signals to other
// processes, new processes, and talking to system services over Mach (which
// is how a process asks the system to open a file or URL, send Apple events,
// or read the clipboard), and hides the contents of the home directory.
func seatbeltProfile(dir string, strict bool) string {
	var b strings.Builder
	b.WriteString(`(version 1)(allow default)(deny network*)(deny file-write*)`)
	b.WriteString(`(allow file-write* (subpath ` + sbQuote(dir) + `) (literal "/dev/null"))`)
	if !strict {
		return b.String()
	}
	b.WriteString(`(deny signal)(allow signal (target self))`)
	b.WriteString(`(deny process-fork)(deny lsopen)(deny appleevent-send)(deny iokit-open)`)
	// Two lookups stay open: the per-user temp dir helper and user name
	// lookups. Python's own startup and os.path.expanduser use them.
	b.WriteString(`(deny mach-lookup)(allow mach-lookup (global-name "com.apple.bsd.dirhelper")` +
		` (global-name "com.apple.system.opendirectoryd.libinfo"))`)
	if home := homeDir(); home != "" {
		b.WriteString(`(deny file-read-data (subpath ` + sbQuote(home) + `))`)
		_, roots := interpreter()
		for _, r := range append(roots, dir) {
			b.WriteString(`(allow file-read-data (subpath ` + sbQuote(r) + `))`)
		}
	}
	return b.String()
}

// bwrapPrefix is the Linux sandbox: the whole filesystem read-only, fresh
// /tmp and /run (where local service sockets live), an empty home directory,
// new network, PID and IPC namespaces, and dir as the only writable place.
func bwrapPrefix(dir string) []string {
	a := []string{"bwrap", "--unshare-all", "--die-with-parent",
		"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--tmpfs", "/run"}
	if home := homeDir(); home != "" {
		a = append(a, "--tmpfs", home)
		_, roots := interpreter()
		for _, r := range roots {
			if strings.HasPrefix(r, home+"/") {
				a = append(a, "--ro-bind", r, r)
			}
		}
	}
	return append(a, "--bind", dir, dir, "--chdir", dir, "--")
}

// probe picks an isolation mechanism by actually running python3 under it once.
// A mechanism that is installed but not permitted (common for unprivileged
// namespaces on hardened Linux) fails the probe and is not used.
func probe() {
	probeOnce.Do(func() {
		if os.Getenv("LOUPE_EXEC_NO_ISOLATION") != "" {
			return
		}
		py, _ := interpreter()
		if py == "" {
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
		try := func(name, tool string) bool {
			if _, err := exec.LookPath(tool); err != nil {
				return false
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			args := append(prefixFor(name, dir), py, "-I", "-B", "-c", "import resource, runpy\nprint('ok')")
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Dir = dir
			out, err := cmd.Output()
			if err == nil && strings.TrimSpace(string(out)) == "ok" {
				isolation = name
				return true
			}
			return false
		}
		switch runtime.GOOS {
		case "darwin":
			_ = try("sandbox-exec", "sandbox-exec") || try("sandbox-exec-basic", "sandbox-exec")
		case "linux":
			_ = try("bwrap", "bwrap") || try("unshare", "unshare")
		}
	})
}
