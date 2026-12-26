package app

import "woniu4k/internal/store"

// Database, Transaction and the SQL helpers live in internal/store. These
// aliases keep the application call sites unchanged while giving persistence
// (connection pooling, ? -> $n binding and schema migrations) its own package.
type Database = store.Database
type Transaction = store.Transaction

func openDatabase(dsn string) (*Database, error) { return store.Open(dsn) }
func postgresBackupEnv(dsn string) ([]string, error) {
	return store.BackupEnv(dsn)
}
func placeholders(n int) string { return store.Placeholders(n) }
func migrateSchema(db *Database) error {
	return store.Migrate(db)
}
