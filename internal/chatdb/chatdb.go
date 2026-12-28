// Package chatdb is how every writer opens and writes the workspace's
// database. There are several, in separate processes — live, live's
// enricher, `whatskept enrich` — so each write waits for the others.
package chatdb

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"modernc.org/sqlite"
)

const (
	// Wait is how long a write is retried while the database is locked.
	Wait  = time.Minute
	pause = 250 * time.Millisecond
)

// Open opens the database for writing. busy_timeout makes a locked
// database wait instead of fail; txlock makes a transaction ask to
// write at its start, because SQLite never waits for one that has read
// first. Lookups pass sql.TxOptions{ReadOnly: true}, and need no lock.
func Open(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_txlock=immediate")
}

// Locked tells a database that another writer is holding.
func Locked(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == 5 // SQLITE_BUSY and its variants
}

// Write runs fn in one transaction, again from the start while the
// database is locked, for up to Wait or until ctx ends. A ctx that has
// already ended still gets one try.
func Write(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	for deadline := time.Now().Add(Wait); ; {
		err := write(db, fn)
		if !Locked(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

func write(db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
