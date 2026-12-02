package sandbox

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// runFileWriteScript runs the real transfer script against a local directory.
func runFileWriteScript(t *testing.T, python string, req fileWriteRequest) {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(python, "-I", "-c", fileWritePython, base64.StdEncoding.EncodeToString(data)).Output()
	if err != nil {
		t.Fatalf("%s: %v", req.Op, err)
	}
	var response struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal(out, &response) != nil || !response.OK {
		t.Fatalf("%s: response %s", req.Op, out)
	}
}

func TestFileWriteKeepsExistingPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the transfer script relies on dir_fd, which Windows lacks")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	root := t.TempDir()
	target := filepath.Join(root, "build.sh")
	if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("#!/bin/sh\nexit 0\n")
	hash := sha256.Sum256(content)
	req := fileWriteRequest{Root: root, Path: "build.sh", Stage: ".frostagent-upload-test", Size: int64(len(content)), Hash: hex.EncodeToString(hash[:])}
	begin := req
	begin.Op, begin.Data = "begin", base64.StdEncoding.EncodeToString(content)
	runFileWriteScript(t, python, begin)
	commit := req
	commit.Op = "commit"
	runFileWriteScript(t, python, commit)

	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, want 0755 kept", info.Mode().Perm())
	}
	if got, _ := os.ReadFile(target); string(got) != string(content) {
		t.Fatalf("content = %q", got)
	}
}
