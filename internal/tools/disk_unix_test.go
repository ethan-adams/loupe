//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Code the model wrote runs inside the repo dir and can leave a symlink there.
// The file tools run outside any isolation, so they must not follow it out.
func TestDiskToolsDoNotFollowSymlinksOutOfTheRepo(t *testing.T) {
	ctx := context.Background()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewDiskRepo(t.TempDir())
	if err := os.Symlink(outside, filepath.Join(r.Dir(), "link")); err != nil {
		t.Fatal(err)
	}

	if _, err := NewDiskWriteFile(r).Run(ctx, "link\noverwritten"); err == nil {
		t.Error("write_file followed a symlink out of the repo")
	}
	if b, _ := os.ReadFile(outside); string(b) != "original" {
		t.Errorf("file outside the repo was changed to %q", b)
	}
	if out, err := NewDiskReadFile(r).Run(ctx, "link"); err == nil || strings.Contains(out, "original") {
		t.Errorf("read_file followed a symlink out of the repo: %q", out)
	}
}

func TestDiskToolsRefuseNamedPipes(t *testing.T) {
	r := NewDiskRepo(t.TempDir())
	if err := syscall.Mkfifo(filepath.Join(r.Dir(), "pipe"), 0o600); err != nil {
		t.Skip(err.Error())
	}
	os.Symlink("pipe", filepath.Join(r.Dir(), "link"))
	for _, name := range []string{"pipe", "link"} {
		done := make(chan error, 2)
		go func() { _, err := NewDiskReadFile(r).Run(context.Background(), name); done <- err }()
		go func() { _, err := NewDiskWriteFile(r).Run(context.Background(), name+"\nx"); done <- err }()
		for i := 0; i < 2; i++ {
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("%s: a named pipe was treated as a file", name)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: a file tool blocked on a named pipe", name)
			}
		}
	}
}
