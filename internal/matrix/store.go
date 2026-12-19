// Package matrix is the Matrix adapter (ADR 0001): Sorana's own device of
// the assistant's Matrix user, with its own Olm crypto store.
//
// The crypto store is a pure-Go SQLite database (modernc.org/sqlite),
// opened directly and handed to mautrix's crypto helper as an existing
// database, so the default build stays cgo-free. Olm and Megolm use
// mautrix's default pure-Go goolm implementation; the libolm build tag is
// never set.
package matrix

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"go.mau.fi/util/dbutil"
	_ "modernc.org/sqlite" // registers the pure-Go driver "sqlite"
)

// OpenStore opens the SQLite crypto store at path, creating the file 0600
// if it is missing; SQLite gives its WAL and shared-memory files the same
// mode. Every pooled connection enables foreign keys, WAL and a busy
// timeout, and starts write transactions immediately, as mautrix's own
// path-based store does.
func OpenStore(path string) (*dbutil.Database, error) {
	if strings.ContainsAny(path, "?#") {
		return nil, fmt.Errorf("crypto store path %q contains ? or #", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("crypto store: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("crypto store: %w", err)
	}
	dsn := "file:" + path +
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate"
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("crypto store: %w", err)
	}
	// Any "sqlite*" dialect selects dbutil.SQLite; the driver name stays
	// modernc's "sqlite", never the cgo driver's.
	db, err := dbutil.NewWithDB(raw, "sqlite")
	if err != nil {
		return nil, errors.Join(fmt.Errorf("crypto store: %w", err), raw.Close())
	}
	return db, nil
}

// removeStore deletes the crypto store and its SQLite side files.
func removeStore(path string) error {
	var errs []error
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
