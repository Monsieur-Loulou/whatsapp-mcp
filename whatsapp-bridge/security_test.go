package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestOperationDeadlineIsUncertain(t *testing.T) {
	if got := operationError("sending message", context.DeadlineExceeded); got[:10] != "UNCERTAIN:" {
		t.Fatalf("deadline must be uncertain, got %q", got)
	}
}

func TestRESTServerAddressIsLoopback(t *testing.T) {
	if got := restServerAddress(8081); got != "127.0.0.1:8081" {
		t.Fatalf("REST server must bind to loopback, got %q", got)
	}
}

func TestAllowedOrigin(t *testing.T) {
	for _, origin := range []string{"", "http://127.0.0.1:8081", "http://localhost:8081"} {
		if !isAllowedOrigin(origin, 8081) {
			t.Fatalf("expected origin %q to be allowed", origin)
		}
	}
	if isAllowedOrigin("https://attacker.example", 8081) {
		t.Fatal("remote web origins must be rejected")
	}
}

func TestBearerToken(t *testing.T) {
	request, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:8081/api/send", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer correct-token-that-is-long-enough")
	if !hasValidBearerToken(request, "correct-token-that-is-long-enough") {
		t.Fatal("expected matching bearer token to pass")
	}
	if hasValidBearerToken(request, "different-token-that-is-long-enough") {
		t.Fatal("expected mismatched bearer token to fail")
	}
}

func TestLoadAuthTokenRejectsSymlink(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("test-token-that-is-at-least-thirty-two-characters"), 0600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(t.TempDir(), "token-link")
	if err := os.Symlink(tokenPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAuthToken(linkPath); err == nil {
		t.Fatal("symlinked auth token must be rejected")
	}
}

func TestSafeMediaFilename(t *testing.T) {
	if got := safeMediaFilename("../../../../private.txt", "fallback"); got != "private.txt" {
		t.Fatalf("unexpected sanitized filename: %q", got)
	}
	if got := safeMediaFilename("..\\..\\secret.txt", "fallback"); got != "secret.txt" {
		t.Fatalf("unexpected Windows-style sanitized filename: %q", got)
	}
}

func TestValidateMediaPath(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "voice.ogg")
	if err := os.WriteFile(inside, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}

	got, err := validateMediaPath(inside, root)
	if err != nil {
		t.Fatalf("expected staged media to be accepted: %v", err)
	}
	expected, err := filepath.EvalSymlinks(inside)
	if err != nil {
		t.Fatal(err)
	}
	if got != expected {
		t.Fatalf("expected %q, got %q", expected, got)
	}

	outside := filepath.Join(t.TempDir(), "private.txt")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := validateMediaPath(outside, root); err == nil {
		t.Fatal("media outside the staging root must be rejected")
	}
}
