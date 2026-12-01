// Package deploy_test checks that the local deployment files do not publish
// anything beyond this machine. The server has no authentication and the
// database password is a well known default.
package deploy_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestComposePublishesPostgresOnLocalhostOnly(t *testing.T) {
	ports := regexp.MustCompile(`(?m)^\s*-\s*"?([0-9.:\[\]]+)"?\s*$`).FindAllStringSubmatch(read(t, "../docker-compose.yml"), -1)
	if len(ports) == 0 {
		t.Fatal("no published ports found in docker-compose.yml")
	}
	for _, p := range ports {
		if !strings.HasPrefix(p[1], "127.0.0.1:") {
			t.Errorf("port mapping %q is published on every interface", p[1])
		}
	}
}

func TestKindPublishesLoupeOnLocalhostOnly(t *testing.T) {
	kind := read(t, "kind.yaml")
	if n := strings.Count(kind, "hostPort:"); n != strings.Count(kind, `listenAddress: "127.0.0.1"`) {
		t.Errorf("%d host port mappings, but not all listen on 127.0.0.1 (kind defaults to every interface)", n)
	}
}

func TestMetricsServerManifestIsPinned(t *testing.T) {
	if strings.Contains(read(t, "../Makefile"), "releases/latest/") {
		t.Error("the Makefile applies an unpinned manifest to the cluster")
	}
}
