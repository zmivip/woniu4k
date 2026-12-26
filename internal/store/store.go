// Package store owns the PostgreSQL connection wrapper, SQL parameter binding
// and schema migrations for the woniu4k main service.
package store

import (
	"database/sql"
	"errors"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/lib/pq"
)

// Bind converts every unquoted ? placeholder to the PostgreSQL positional form
// $1, $2, ... Literal question marks inside single-quoted strings are preserved.
// Request data is always passed as a bound argument, never interpolated.
func Bind(q string) string {
	var b strings.Builder
	quoted := false
	n := 0
	for i := 0; i < len(q); i++ {
		c := q[i]
		if c == '\'' {
			if quoted && i+1 < len(q) && q[i+1] == '\'' {
				b.WriteString("''")
				i++
				continue
			}
			quoted = !quoted
		}
		if c == '?' && !quoted {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Placeholders returns n comma-separated bind markers ("?,?,?") for SQL IN
// lists. Every value stays a bound argument.
func Placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

type Database struct{ *sql.DB }
type Transaction struct{ *sql.Tx }

// Open connects to PostgreSQL with bounded pooling and verifies the connection.
func Open(dsn string) (*Database, error) {
	d, e := sql.Open("postgres", dsn)
	if e != nil {
		return nil, e
	}
	d.SetMaxOpenConns(6)
	d.SetMaxIdleConns(2)
	d.SetConnMaxIdleTime(time.Minute)
	d.SetConnMaxLifetime(30 * time.Minute)
	if e = d.Ping(); e != nil {
		if cerr := d.Close(); cerr != nil {
			log.Printf("close database after failed ping: %v", cerr)
		}
		return nil, e
	}
	return &Database{d}, nil
}

func (d *Database) Exec(q string, a ...any) (sql.Result, error) {
	return d.DB.Exec(Bind(q), pgArgs(a)...)
}
func (d *Database) Query(q string, a ...any) (*sql.Rows, error) {
	return d.DB.Query(Bind(q), pgArgs(a)...)
}
func (d *Database) QueryRow(q string, a ...any) *sql.Row {
	return d.DB.QueryRow(Bind(q), pgArgs(a)...)
}
func (d *Database) Begin() (*Transaction, error) {
	t, e := d.DB.Begin()
	if e != nil {
		return nil, e
	}
	return &Transaction{t}, nil
}

func (t *Transaction) Exec(q string, a ...any) (sql.Result, error) {
	return t.Tx.Exec(Bind(q), pgArgs(a)...)
}
func (t *Transaction) Query(q string, a ...any) (*sql.Rows, error) {
	return t.Tx.Query(Bind(q), pgArgs(a)...)
}
func (t *Transaction) QueryRow(q string, a ...any) *sql.Row {
	return t.Tx.QueryRow(Bind(q), pgArgs(a)...)
}
func (t *Transaction) Prepare(q string) (*sql.Stmt, error) { return t.Tx.Prepare(Bind(q)) }

// pgArgs converts Go booleans to the 0/1 bigint values used by the schema.
func pgArgs(a []any) []any {
	for i, v := range a {
		if b, ok := v.(bool); ok {
			if b {
				a[i] = int64(1)
			} else {
				a[i] = int64(0)
			}
		}
	}
	return a
}

// BackupEnv builds the environment for pg_dump/pg_restore from DATABASE_URL.
func BackupEnv(dsn string) ([]string, error) {
	u, e := url.Parse(dsn)
	if e != nil || u.User == nil || u.Hostname() == "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, errors.New("PostgreSQL backup requires DATABASE_URL")
	}
	pass, _ := u.User.Password()
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	mode := u.Query().Get("sslmode")
	if mode == "" {
		mode = "prefer"
	}
	return append(os.Environ(),
		"PGHOST="+u.Hostname(),
		"PGPORT="+port,
		"PGUSER="+u.User.Username(),
		"PGPASSWORD="+pass,
		"PGDATABASE="+strings.TrimPrefix(u.Path, "/"),
		"PGSSLMODE="+mode,
		"PGCONNECT_TIMEOUT=10",
	), nil
}
