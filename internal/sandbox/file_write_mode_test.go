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

func TestFileWriteOverwriteModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the transfer script relies on dir_fd, which Windows lacks")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	for name, tc := range map[string]struct {
		existing os.FileMode
		keepMode bool
		want     os.FileMode
	}{
		// sandbox_write_file keeps an executable script executable.
		"coder keeps executable": {existing: 0o755, keepMode: true, want: 0o755},
		// The owner can always read back what was written.
		"coder restores owner access": {existing: 0o000, keepMode: true, want: 0o600},
		// Attachment imports always publish a readable 0600 file.
		"attachment resets unreadable": {existing: 0o000, keepMode: false, want: 0o600},
		"attachment resets executable": {existing: 0o755, keepMode: false, want: 0o600},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "build.sh")
			if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, tc.existing); err != nil {
				t.Fatal(err)
			}
			content := []byte("#!/bin/sh\nexit 0\n")
			hash := sha256.Sum256(content)
			req := fileWriteRequest{Root: root, Path: "build.sh", Stage: ".frostagent-upload-test", Size: int64(len(content)), Hash: hex.EncodeToString(hash[:]), KeepMode: tc.keepMode}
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
			if info.Mode().Perm() != tc.want {
				t.Fatalf("mode = %v, want %v", info.Mode().Perm(), tc.want)
			}
			if got, _ := os.ReadFile(target); string(got) != string(content) {
				t.Fatalf("content = %q", got)
			}
		})
	}
}
