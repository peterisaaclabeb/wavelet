package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMain lets the tests run this binary as Wavelet itself (see waveletCommand).
func TestMain(m *testing.M) {
	if os.Getenv("WAVELET_TEST_MAIN") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

// waveletCommand runs Wavelet as a program, on an empty SQLite database and with none of this machine's settings.
func waveletCommand(ctx context.Context, t *testing.T, listen string, args ...string) *exec.Cmd {
	t.Helper()
	dir := t.TempDir()
	settings := filepath.Join(dir, "wavelet.env")
	if err := os.WriteFile(settings, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = []string{
		"WAVELET_TEST_MAIN=1", "WAVELET_CONFIG=" + settings, "LISTEN=" + listen, "MEDIA_DIR=" + filepath.Join(dir, "media"),
		"DATABASE_URL=sqlite://" + filepath.ToSlash(filepath.Join(dir, "wavelet.db")),
		"HTTPS_PROXY=http://127.0.0.1:1", // keeps it away from WhatsApp
		"SYSTEMROOT=" + os.Getenv("SYSTEMROOT"), "TMP=" + dir, "TMPDIR=" + dir,
	}
	return cmd
}

// `wavelet mcp` answers on stdin/stdout, writes nothing else to stdout, and stops when the client leaves.
func TestMCPOverStdio(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := waveletCommand(ctx, t, "127.0.0.1:0", "mcp")
	var stdout, stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: io.NopCloser(io.TeeReader(out, &stdout)), Writer: in}, nil)
	if err != nil {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("connect: %v\n%s", err, stderr.String())
	}
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 8 {
		t.Errorf("%d tools, want 8", len(tools.Tools))
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "status"})
	if err != nil || res.IsError {
		t.Errorf("status: %v %+v", err, res)
	}
	_ = session.Close() // closes its stdin
	if err := cmd.Wait(); err != nil {
		t.Errorf("exit after the client left: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if !json.Valid([]byte(line)) {
			t.Errorf("not an MCP message on stdout: %q", line)
		}
	}
	for _, want := range []string{"Listening on 127.0.0.1:", "Stopped"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the log on stderr has no %q:\n%s", want, stderr.String())
		}
	}
}

// A second copy stops before it touches the database or the accounts.
func TestPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := waveletCommand(ctx, t, ln.Addr().String()).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "already running") {
		t.Errorf("err %v, output:\n%s", err, out)
	}
	if strings.Contains(string(out), "Database:") {
		t.Errorf("it opened the database first:\n%s", out)
	}
}
