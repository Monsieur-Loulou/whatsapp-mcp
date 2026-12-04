package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLoadEnvFileSetsOnlyUnsetKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge.env")
	content := "\ufeff# comment\r\nWA_TEST_NEW = C:\\Users\\x\\data\r\n\r\nWA_TEST_KEEP=from-file\r\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WA_TEST_KEEP", "from-env")
	os.Unsetenv("WA_TEST_NEW")
	t.Cleanup(func() { os.Unsetenv("WA_TEST_NEW") })
	if err := loadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("WA_TEST_NEW"); got != `C:\Users\x\data` {
		t.Fatalf("WA_TEST_NEW = %q", got)
	}
	if got := os.Getenv("WA_TEST_KEEP"); got != "from-env" {
		t.Fatalf("WA_TEST_KEEP = %q", got)
	}
}

func TestLoadEnvFileMissingIsFineAndBadLineFails(t *testing.T) {
	dir := t.TempDir()
	if err := loadEnvFile(filepath.Join(dir, "absent.env")); err != nil {
		t.Fatalf("missing file: %v", err)
	}
	bad := filepath.Join(dir, "bad.env")
	os.WriteFile(bad, []byte("NOEQUALS\n"), 0600)
	if err := loadEnvFile(bad); err == nil {
		t.Fatal("expected an error for a line without '='")
	}
}

func TestReadPairingRequestAndWriteCode(t *testing.T) {
	dir := t.TempDir()
	if got := readPairingRequest(filepath.Join(dir, "none")); got != "" {
		t.Fatalf("absent request = %q", got)
	}
	req := filepath.Join(dir, "pairing-request")
	os.WriteFile(req, []byte(" +33 6 12 34 56 78 \r\n"), 0600)
	if got := readPairingRequest(req); got != "+33 6 12 34 56 78" {
		t.Fatalf("request = %q", got)
	}
	if _, err := os.Stat(req); !os.IsNotExist(err) {
		t.Fatal("the request file must be consumed once read")
	}
	code := filepath.Join(dir, "pairing-code")
	writePairingCode(code, "ABCD-EFGH")
	data, _ := os.ReadFile(code)
	if string(data) != "ABCD-EFGH\n" {
		t.Fatalf("code file = %q", data)
	}
}

func TestTokenFileModeCheckDependsOnPlatform(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	os.WriteFile(path, []byte("0123456789abcdef0123456789abcdef\n"), 0644)
	_, err := loadAuthToken(path)
	if runtime.GOOS == "windows" && err != nil {
		t.Fatalf("windows should accept the profile-protected file: %v", err)
	}
	if runtime.GOOS != "windows" && err == nil {
		t.Fatal("a group-readable token file must be refused outside windows")
	}
}

func TestLoggedTextHidesMessagesInFileMode(t *testing.T) {
	t.Cleanup(func() { logMessageText = true })
	if got := loggedText("hello"); got != "hello" {
		t.Fatalf("console mode = %q", got)
	}
	logMessageText = false
	if got := loggedText("héllo"); got != "<5 characters>" {
		t.Fatalf("file mode = %q", got)
	}
}

func TestRotateLogFileKeepsOnePreviousLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.log")
	os.WriteFile(path, []byte("0123456789"), 0600)
	rotateLogFile(path, 100)
	if _, err := os.Stat(path); err != nil {
		t.Fatal("a small log must stay in place")
	}
	rotateLogFile(path, 5)
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatal("a large log must move to .1")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the current log must start empty")
	}
}
