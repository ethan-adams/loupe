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

func TestWritesStayInWorkingDirOnMac(t *testing.T) {
	needPython(t)
	if !strings.HasPrefix(Isolation(), "sandbox-exec") {
		t.Skip("write confinement needs sandbox-exec")
	}
	outside := filepath.Join(t.TempDir(), "escaped")
	res := run(t, "open("+pyQuote(outside)+", 'w').write('x')\nprint('ESCAPED')\n", Limits{})
	if strings.Contains(res.Output, "ESCAPED") {
		t.Fatal("child wrote outside its working directory")
	}
}

func pyQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "\\'") + "'" }
