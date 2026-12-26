package main

import (
	"database/sql"
	"errors"
	"io"
)

// closeQuietly closes a read-only resource (HTTP response body, SELECT rows,
// read-only file) whose close error cannot change the request outcome.
func closeQuietly(c io.Closer) {
	if c != nil {
		_ = c.Close()
	}
}

// rollbackTx aborts a transaction in a defer. After a successful Commit the
// rollback returns sql.ErrTxDone, which is expected and ignored.
func rollbackTx(tx *Transaction) {
	if tx != nil {
		_ = tx.Rollback()
	}
}

// logExec runs a best-effort write and logs any failure.
func (a *App) logExec(op, q string, args ...any) {
	if _, err := a.db.Exec(q, args...); err != nil {
		logErr(op, err)
	}
}

// settingValue returns settings.v for key, or "" when the key is absent.
// Only unexpected query errors are logged; a missing key is a normal state.
func (a *App) settingValue(key string) string {
	var v string
	if err := a.db.QueryRow("SELECT v FROM settings WHERE k=?", key).Scan(&v); err != nil && !errors.Is(err, sql.ErrNoRows) {
		logErr("load setting "+key, err)
	}
	return v
}
