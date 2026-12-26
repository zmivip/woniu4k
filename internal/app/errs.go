package app

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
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

// removeFile deletes a best-effort temporary or stale file. Missing files are
// normal; other failures are logged without changing the caller's outcome.
func removeFile(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		logErr("remove "+path, err)
	}
}

// removeTree deletes a best-effort directory tree and logs failures.
func removeTree(path string) {
	logErr("remove tree "+path, os.RemoveAll(path))
}

// discardBody drains a bounded amount of a response body so the connection can
// be reused, logging unexpected read failures.
func discardBody(r io.Reader, limit int64) {
	if _, err := io.Copy(io.Discard, io.LimitReader(r, limit)); err != nil {
		logErr("discard response body", err)
	}
}

// writeBytes writes a small response body and logs transport failures.
func writeBytes(w http.ResponseWriter, b []byte) {
	if _, err := w.Write(b); err != nil {
		logErr("write response", err)
	}
}

// flushResponse flushes buffered bytes and logs transport failures.
func flushResponse(w http.ResponseWriter) {
	logErr("flush response", http.NewResponseController(w).Flush())
}

// atoiOrZero parses an optional numeric request parameter.
// A missing or non-numeric value defaults to 0.
func atoiOrZero(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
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
