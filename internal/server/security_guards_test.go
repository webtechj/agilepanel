package server

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecurityGuards_S3LocalhostCheck(t *testing.T) {
	cases := []struct {
		endpoint string
		wantHTTP bool
	}{
		{"localhost:9000", true},
		{"127.0.0.1:9000", true},
		{"[::1]:9000", true},
		{"localhost.attacker.com", false},
		{"127.0.0.1.evil.example", false},
		{"s3.amazonaws.com", false},
		{"nyc3.digitaloceanspaces.com", false},
	}

	for _, tc := range cases {
		got := getS3URL(tc.endpoint, "mybucket", "backups/a.zip")
		isHTTP := strings.HasPrefix(got, "http://")
		if isHTTP != tc.wantHTTP {
			t.Errorf("getS3URL(%q) = %q; wantHTTP=%v", tc.endpoint, got, tc.wantHTTP)
		}
	}
}

func TestSecurityGuards_EscapeSQLString(t *testing.T) {
	input := "a\\b'c\x00d\ne\rf\x1ag"
	want := `a\\b\'c\0d\ne\rf\Zg`
	if got := EscapeSQLString(input); got != want {
		t.Errorf("EscapeSQLString() = %q, want %q", got, want)
	}
}

func TestSecurityGuards_RedactSensitiveArgs(t *testing.T) {
	args := []string{
		"user", "update", "admin",
		"--dbpass=s3cr3t",
		"--admin_password=topsecret",
		"--user_pass=pw123",
		"--password=xyz",
		"CREATE USER 'u'@'localhost' IDENTIFIED BY 'hunter2';",
		"--path=/var/www/example.com/htdocs",
	}
	got := redactSensitiveArgs(args)
	joined := strings.Join(got, " ")

	for _, secret := range []string{"s3cr3t", "topsecret", "pw123", "xyz", "hunter2"} {
		if strings.Contains(joined, secret) {
			t.Errorf("redacted args leaked secret %q: %s", secret, joined)
		}
	}
	if !strings.Contains(joined, "--path=/var/www/example.com/htdocs") {
		t.Errorf("redacted args unexpectedly modified safe arg: %s", joined)
	}
}

func TestSecurityGuards_DeleteSiteDirectory(t *testing.T) {
	for _, unsafe := range []string{"/", "/var/www", ".", ""} {
		if err := DeleteSiteDirectory(unsafe); err == nil {
			t.Errorf("DeleteSiteDirectory(%q) expected error, got nil", unsafe)
		}
	}
}

func TestSecurityGuards_BranchValidation(t *testing.T) {
	t.Setenv("AGILEPANEL_UPDATE_BRANCH", "../evil?x=1")
	if _, err := resolveGuiDownloadURL(); err == nil {
		t.Fatal("expected error for invalid branch name, got nil")
	}

	t.Setenv("AGILEPANEL_UPDATE_BRANCH", "release/v1.1.9")
	url, err := resolveGuiDownloadURL()
	if err != nil {
		t.Fatalf("unexpected error for valid branch name: %v", err)
	}
	if !strings.Contains(url, "/release/v1.1.9/") {
		t.Errorf("unexpected URL: %s", url)
	}
}

func TestSecurityGuards_SafeExtractZipValid(t *testing.T) {
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "ok.zip")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, err := zw.Create("hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte("world"))
	_ = zw.Close()
	if err := os.WriteFile(zipPath, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(tmp, "out")
	if err := SafeExtractZip(zipPath, dest); err != nil {
		t.Fatalf("SafeExtractZip valid archive failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
	if err != nil || string(data) != "world" {
		t.Fatalf("unexpected extracted content: %q (err=%v)", string(data), err)
	}
}
