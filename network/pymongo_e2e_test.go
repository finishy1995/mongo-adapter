//go:build unix && e2e

package network

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"finishy1995/mongo-adapter/protocol"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func docker(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

// Only connect to the container created by this run. Never read a database URI
// from the environment or fall back to a default port.
func disposableMongo(t *testing.T, version string) (string, *mongo.Client, string) {
	t.Helper()
	id := docker(t, "run", "--detach", "--rm", "--publish", "127.0.0.1::27017",
		"--tmpfs", "/data/db", "--tmpfs", "/data/configdb", "--cpus=1", "--memory=1g",
		"mongo:"+version, "--wiredTigerCacheSizeGB", "0.25")
	t.Cleanup(func() { docker(t, "rm", "--force", id) })
	addr := docker(t, "port", id, "27017/tcp")
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" || port == "" {
		t.Fatalf("unexpected published address %q", addr)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().SetHosts([]string{addr}).SetDirect(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Disconnect(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("waiting for disposable MongoDB %s: %v", version, err)
	}
	return addr, client, id
}

func startMongo80(t *testing.T) {
	_, client, _ := disposableMongo(t, "8.0")
	previous := protocol.RegisterMongoDB(client)
	t.Cleanup(func() { protocol.RegisterMongoDB(previous) })
}

// Bootstrap uv only inside the test's temp directory when it isn't on PATH.
func findUV(t *testing.T) string {
	t.Helper()
	if path, err := exec.LookPath("uv"); err == nil {
		return path
	}
	dst := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-m", "pip", "install", "--disable-pip-version-check",
		"--only-binary=:all:", "--target", dst, "uv==0.14.0")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("installing temporary uv with python3 -m pip: %v", err)
	}
	return filepath.Join(dst, "bin", "uv")
}

func TestPyMongoCRUD(t *testing.T) {
	uv := findUV(t)
	startMongo80(t)
	addr := startLoopback(t)
	for _, sdk := range []struct{ era, version string }{
		{"mongo3.6", "3.6.1"},
		{"mongo4.0", "3.7.2"},
		{"mongo4.2", "3.9.0"},
		{"mongo4.4", "3.11.4"},
		{"2022", "4.3.3"},
		{"2024", "4.10.1"},
		{"latest", "latest"},
	} {
		t.Run(sdk.era, func(t *testing.T) {
			args := []string{"run", "--isolated", "--no-project", "-qq"}
			if sdk.version == "latest" {
				args = append(args, "--python", "3.12", "--refresh-package", "pymongo", "--with", "pymongo")
			} else {
				args = append(args, "--python", "3.9", "--with", "pymongo=="+sdk.version)
			}
			args = append(args, "python", "-I", "../e2e/pymongo_crud.py", addr, sdk.version)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, uv, args...)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("PyMongo %s: %v", sdk.version, err)
			}
		})
	}
}
