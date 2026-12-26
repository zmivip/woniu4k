package store

import (
	"strings"
	"testing"
)

func TestBindAndPlaceholders(t *testing.T) {
	got := Bind("SELECT '?' FROM t WHERE a=? AND b=? AND c='it''s ?'")
	want := "SELECT '?' FROM t WHERE a=$1 AND b=$2 AND c='it''s ?'"
	if got != want {
		t.Fatalf("Bind() = %q, want %q", got, want)
	}
	if p := Placeholders(3); p != "?,?,?" {
		t.Fatalf("Placeholders(3) = %q", p)
	}
	if p := Placeholders(0); p != "" {
		t.Fatalf("Placeholders(0) = %q", p)
	}
}

func TestBackupEnvFromDSN(t *testing.T) {
	env, err := BackupEnv("postgres://emby:secret@postgres:5432/emby?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"PGHOST=postgres", "PGPORT=5432", "PGUSER=emby", "PGPASSWORD=secret", "PGDATABASE=emby", "PGSSLMODE=disable"} {
		if !strings.Contains(joined, want+"\n") && !strings.HasSuffix(joined, want) {
			t.Fatalf("missing %s in env", want)
		}
	}
	if _, err := BackupEnv("mysql://u:p@h/d"); err == nil {
		t.Fatal("expected error for non-postgres DSN")
	}
	if _, err := BackupEnv("postgres://postgres/emby"); err == nil {
		t.Fatal("expected error for DSN without user")
	}
}
