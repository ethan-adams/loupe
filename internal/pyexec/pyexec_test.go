package pyexec

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func needPython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
}

func run(t *testing.T, src string, lim Limits) Result {
	t.Helper()
	return RunSource(context.Background(), src, lim)
}

func TestRunsAndImportsSiblings(t *testing.T) {
	needPython(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "calc.py"), []byte("def add(a, b):\n    return a + b\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "main.py"), []byte("from calc import add\nprint(add(2, 3))\n"), 0o600)
	res := RunFile(context.Background(), dir, "main.py", Limits{})
	if res.Err != nil || strings.TrimSpace(res.Output) != "5" {
		t.Fatalf("got %q, %v; want 5", res.Output, res.Err)
	}
}

func TestEnvironmentIsNotInherited(t *testing.T) {
	needPython(t)
	t.Setenv("LOUPE_TEST_SECRET", "hunter2")
	res := run(t, "import os\nprint(os.environ.get('LOUPE_TEST_SECRET'))\n", Limits{})
	if strings.TrimSpace(res.Output) != "None" {
		t.Fatalf("child saw the parent's environment: %q", res.Output)
	}
}

func TestCannotStartProcesses(t *testing.T) {
	needPython(t)
	res := run(t, "import subprocess\nsubprocess.run(['true'])\nprint('SPAWNED')\n", Limits{})
	if strings.Contains(res.Output, "SPAWNED") {
		t.Fatal("child was able to start a process")
	}
}

func TestFileSizeIsCapped(t *testing.T) {
	needPython(t)
	res := run(t, "open('big', 'wb').write(b'x' * (2 << 20))\nprint('WROTE')\n", Limits{FileBytes: 1 << 20})
	if strings.Contains(res.Output, "WROTE") {
		t.Fatal("child wrote past the file size limit")
	}
}

func TestRunawayLoopIsStopped(t *testing.T) {
	needPython(t)
	start := time.Now()
	res := run(t, "while True:\n    pass\n", Limits{CPUSecs: 1, Wall: 5 * time.Second})
	if res.Err == nil {
		t.Fatal("an endless loop exited cleanly")
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("CPU limit did not stop the loop early (took %s)", d)
	}
}

func TestWallClockTimeout(t *testing.T) {
	needPython(t)
	res := run(t, "import time\ntime.sleep(30)\n", Limits{Wall: time.Second})
	if !res.TimedOut || res.Err == nil {
		t.Fatalf("sleep was not killed at the wall clock limit: %+v", res)
	}
}

func TestOutputIsCapped(t *testing.T) {
	needPython(t)
	res := run(t, "print('x' * (1 << 20))\n", Limits{OutBytes: 1000})
	if !res.Truncated || len(res.Output) > 1000 {
		t.Fatalf("output not capped: %d bytes, truncated=%v", len(res.Output), res.Truncated)
	}
}

func TestMemoryIsCappedOnLinux(t *testing.T) {
	needPython(t)
	if runtime.GOOS != "linux" {
		t.Skip("address space limits are only enforced on Linux")
	}
	res := run(t, "b = bytearray(2 << 30)\nprint('ALLOCATED')\n", Limits{MemBytes: 1 << 30})
	if strings.Contains(res.Output, "ALLOCATED") {
		t.Fatal("child allocated past the memory limit")
	}
}

func TestNoNetworkWhenIsolated(t *testing.T) {
	needPython(t)
	if strings.HasPrefix(Isolation(), "none") {
		t.Skip("no network isolation on this machine: " + Isolation())
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	src := "import socket\nsocket.create_connection(('127.0.0.1', " + strconv.Itoa(port) + "), timeout=2)\nprint('CONNECTED')\n"
	if res := run(t, src, Limits{}); strings.Contains(res.Output, "CONNECTED") {
		t.Fatalf("child reached the network under %q", Isolation())
	}
}

func TestWritesStayInWorkingDir(t *testing.T) {
	needPython(t)
	if !strings.HasPrefix(Isolation(), "sandbox-exec") && !strings.HasPrefix(Isolation(), "bwrap") {
		t.Skip("write confinement needs sandbox-exec or bwrap: " + Isolation())
	}
	outside := filepath.Join(t.TempDir(), "escaped")
	res := run(t, "open("+pyQuote(outside)+", 'w').write('x')\nprint('ESCAPED')\n", Limits{})
	if strings.Contains(res.Output, "ESCAPED") {
		t.Fatal("child wrote outside its working directory")
	}
}

func pyQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "\\'") + "'" }

// strict reports whether the full isolation (not a fallback) is in use.
func strict() bool {
	return strings.HasPrefix(Isolation(), "sandbox-exec:") || strings.HasPrefix(Isolation(), "bwrap")
}

// A file in the working directory named like a module the bootstrap imports
// must not run in its place: it would run before any limit is set.
func TestWorkingDirCannotShadowTheBootstrap(t *testing.T) {
	needPython(t)
	dir := t.TempDir()
	for _, name := range []string{"resource.py", "runpy.py"} {
		os.WriteFile(filepath.Join(dir, name), []byte("print('SHADOWED')\n"), 0o600)
	}
	os.WriteFile(filepath.Join(dir, "main.py"), []byte("print('ran')\n"), 0o600)
	res := RunFile(context.Background(), dir, "main.py", Limits{})
	if strings.Contains(res.Output, "SHADOWED") {
		t.Fatalf("a module in the working directory ran before the limits were set: %q", res.Output)
	}
	if strings.TrimSpace(res.Output) != "ran" {
		t.Fatalf("script did not run: %q, %v", res.Output, res.Err)
	}
}

func TestSeatbeltProfileEscapesTheDirectory(t *testing.T) {
	got := sbQuote(`/w\"))(allow default)(deny x (literal "`)
	want := `"/w\\\"))(allow default)(deny x (literal \""`
	if got != want {
		t.Fatalf("quoted %s, want %s", got, want)
	}
	if p := seatbeltProfile(`/w\"`, false); !strings.Contains(p, `(subpath "/w\\\"")`) {
		t.Fatalf("directory not escaped in profile: %s", p)
	}
}

func TestCannotSignalOtherProcesses(t *testing.T) {
	needPython(t)
	if !strict() && !strings.HasPrefix(Isolation(), "unshare") {
		t.Skip("signal isolation needs sandbox-exec, bwrap or unshare: " + Isolation())
	}
	victim := exec.Command("sleep", "30")
	if err := victim.Start(); err != nil {
		t.Skip("cannot start sleep: " + err.Error())
	}
	gone := make(chan struct{})
	go func() { victim.Wait(); close(gone) }()
	defer victim.Process.Kill()

	run(t, "import os, signal\nos.kill("+strconv.Itoa(victim.Process.Pid)+", signal.SIGKILL)\n", Limits{})
	select {
	case <-gone:
		t.Fatal("child killed a process outside its own run")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestCannotReadTheHomeDirectory(t *testing.T) {
	needPython(t)
	if !strict() {
		t.Skip("hiding the home directory needs sandbox-exec or bwrap: " + Isolation())
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	secret := filepath.Join(home, "secret")
	os.WriteFile(secret, []byte("hunter2"), 0o600)
	res := run(t, "print(open("+pyQuote(secret)+").read())\n", Limits{})
	if strings.Contains(res.Output, "hunter2") {
		t.Fatal("child read a file in the home directory")
	}
	res = run(t, "import os\nprint(os.listdir("+pyQuote(home)+"))\n", Limits{})
	if strings.Contains(res.Output, "secret") {
		t.Fatal("child listed the home directory")
	}
}

func TestCannotReachLocalSockets(t *testing.T) {
	needPython(t)
	if !strings.HasPrefix(Isolation(), "sandbox-exec") && !strings.HasPrefix(Isolation(), "bwrap") {
		t.Skip("local sockets are reachable under: " + Isolation())
	}
	// A short path: unix socket paths are limited to about 100 bytes.
	dir, err := os.MkdirTemp("/tmp", "lp")
	if err != nil {
		t.Skip(err.Error())
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip(err.Error())
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	src := "import socket\ns = socket.socket(socket.AF_UNIX)\ns.connect(" + pyQuote(sock) + ")\nprint('CONNECTED')\n"
	if res := run(t, src, Limits{}); strings.Contains(res.Output, "CONNECTED") {
		t.Fatalf("child connected to a local socket under %q", Isolation())
	}
}

// Asking launchd for a system service is the first step of opening a file or
// URL with the user's apps, sending Apple events, or reading the clipboard.
func TestCannotLookUpSystemServicesOnMac(t *testing.T) {
	needPython(t)
	if !strings.HasPrefix(Isolation(), "sandbox-exec:") {
		t.Skip("needs the strict sandbox-exec profile: " + Isolation())
	}
	src := `import ctypes
lib = ctypes.CDLL("/usr/lib/libSystem.B.dylib")
bp = ctypes.c_uint.in_dll(lib, "bootstrap_port")
port = ctypes.c_uint(0)
if lib.bootstrap_look_up(bp, b"com.apple.coreservices.launchservicesd", ctypes.byref(port)) == 0:
    print("REACHED")
`
	if res := run(t, src, Limits{}); strings.Contains(res.Output, "REACHED") {
		t.Fatal("child reached a system service")
	}
}

func TestLoupeEnvironmentIsNotReadableFromProcOnLinux(t *testing.T) {
	needPython(t)
	if runtime.GOOS != "linux" {
		t.Skip("only Linux exposes a process environment through /proc")
	}
	src := "open('/proc/" + strconv.Itoa(os.Getpid()) + "/environ', 'rb').read()\nprint('READ')\n"
	if res := run(t, src, Limits{}); strings.Contains(res.Output, "READ") {
		t.Fatal("child read Loupe's environment from /proc")
	}
}
