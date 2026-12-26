package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCookieXORRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	nonce := []byte("nonce123")
	for _, plain := range []string{"", "UID=1; CID=2; SEID=3;", strings.Repeat("x", 100)} {
		sealed := cookieXOR(key, nonce, []byte(plain))
		if plain != "" && string(sealed) == plain {
			t.Fatalf("xor did not change %q", plain)
		}
		// XOR is symmetric: applying it twice restores the input.
		if got := string(cookieXOR(key, nonce, sealed)); got != plain {
			t.Fatalf("xor round trip of %q = %q", plain, got)
		}
		// XOR must not leak plaintext fields for non-empty input.
		if plain != "" && strings.Contains(string(sealed), "UID=") {
			t.Fatalf("xor output leaked plaintext: %q", sealed)
		}
	}
}

func TestDecodeCookieRejectsMalformed(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	cases := []string{"", "not-base64!!", "AQID", "！！！！！！……"}
	for _, raw := range cases {
		if _, err := decodeCookie(key, []byte(raw)); err == nil {
			t.Fatalf("decodeCookie(%q) accepted malformed input", raw)
		}
	}
	if _, err := decodeCookie(nil, []byte("QUJDREVGR0g=")); err == nil {
		t.Fatal("decodeCookie accepted an empty key")
	}
}

func TestCommitCookieMainPath(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	dir := t.TempDir()
	const cookie = "UID=alice; CID=abc; SEID=def; KID=1"
	validated := 0
	check := func(c string) bool {
		validated++
		return c == cookie
	}
	if err := commitCookie(dir, key, "alice", cookie, check); err != nil {
		t.Fatalf("commitCookie: %v", err)
	}
	if validated != 1 {
		t.Fatalf("validator calls = %d, want 1", validated)
	}
	path := filepath.Join(dir, "alice.ck.enc")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("binding file missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("binding permissions = %o, want 600", info.Mode().Perm())
	}
	encrypted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encrypted), cookie) || strings.Contains(string(encrypted), "alice") {
		t.Fatal("binding file stores plaintext cookie or member")
	}
	plain, err := decodeCookie(key, encrypted)
	if err != nil {
		t.Fatalf("decodeCookie: %v", err)
	}
	if string(plain) != cookie {
		t.Fatalf("decoded cookie = %q, want %q", plain, cookie)
	}
	history, err := os.ReadDir(filepath.Join(dir, "history", "alice"))
	if err != nil || len(history) != 1 {
		t.Fatalf("history entries = %v, err = %v", history, err)
	}
	historyPath := filepath.Join(dir, "history", "alice", history[0].Name())
	historyData, err := os.ReadFile(historyPath)
	if err != nil || string(historyData) != cookie {
		t.Fatalf("history content = %q, err = %v", historyData, err)
	}
	historyInfo, err := os.Stat(historyPath)
	if err != nil || historyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("history permissions = %v, err = %v", historyInfo, err)
	}

	// A failed validation must leave the previous binding unchanged.
	const replacement = "UID=alice; CID=new; SEID=new"
	if err := commitCookie(dir, key, "alice", replacement, func(string) bool { return false }); err == nil {
		t.Fatal("commitCookie accepted a rejected cookie")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(encrypted) {
		t.Fatal("failed validation replaced the existing binding")
	}

	// Re-binding overwrites the active file and appends history.
	if err := commitCookie(dir, key, "alice", replacement, func(string) bool { return true }); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	plain, err = decodeCookie(key, mustReadFile(t, path))
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != replacement {
		t.Fatalf("rebound cookie = %q, want %q", plain, replacement)
	}
	history, err = os.ReadDir(filepath.Join(dir, "history", "alice"))
	if err != nil || len(history) != 2 {
		t.Fatalf("history entries after rebind = %d, err = %v", len(history), err)
	}
}

func TestCommitCookieRejectsInvalidInput(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	dir := t.TempDir()
	valid := func(string) bool { return true }
	cases := []struct {
		name, member, cookie string
		key                  []byte
	}{
		{"short member", "a", "UID=1;CID=2;SEID=3", key},
		{"default member", "default", "UID=1;CID=2;SEID=3", key},
		{"reserved member", "__ME__", "UID=1;CID=2;SEID=3", key},
		{"path member", "../x", "UID=1;CID=2;SEID=3", key},
		{"empty key", "alice", "UID=1;CID=2;SEID=3", nil},
		{"missing fields", "alice", "UID=1;CID=2", key},
		{"newline injection", "alice", "UID=1;CID=2;SEID=3\r\nX: y", key},
		{"oversized", "alice", "UID=1;CID=2;SEID=3" + strings.Repeat("a", 33000), key},
	}
	for _, tc := range cases {
		if err := commitCookie(dir, tc.key, tc.member, tc.cookie, valid); err == nil {
			t.Errorf("%s: commitCookie accepted invalid input", tc.name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "alice.ck.enc")); err == nil {
		t.Fatal("invalid commits wrote a binding file")
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
