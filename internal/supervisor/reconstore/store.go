package reconstore

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

//go:embed schema.sql
var schemaSQL string

type Store struct {
	db       *sql.DB
	metadata Metadata
	lockName string
}

type storeHead struct {
	Metadata
	Sequence uint64
	Imported assignment.Digest
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type connection struct {
	*sql.Conn
	release func()
}

// Initialize installs the current schema in a dedicated database while it is
// offline. It verifies an existing schema and never upgrades it in place.
func Initialize(ctx context.Context, dsn string, metadata Metadata) (*Store, error) {
	return open(ctx, dsn, metadata, true)
}

// Open verifies the selected schema, installation, epoch and manifest. It
// does not create tables or fall back to another store on a failed check.
func Open(ctx context.Context, dsn string, metadata Metadata) (*Store, error) {
	return open(ctx, dsn, metadata, false)
}

func open(ctx context.Context, dsn string, metadata Metadata, initialize bool) (*Store, error) {
	if metadata.Schema != SchemaVersion {
		return nil, ErrSchema
	}
	if metadata.Installation == "" || len(metadata.Installation) > 255 || metadata.Epoch == 0 {
		return nil, ErrInvalid
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" || len(cfg.Params) != 0 {
		return nil, fmt.Errorf("%w: invalid database selection or session parameters", ErrInvalid)
	}
	cfg.ClientFoundRows = false
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, ErrInvalid
	}
	lock := digest("database-writer", strings.ToLower(cfg.DBName))
	s := &Store{sql.OpenDB(connector), metadata, hex.EncodeToString(lock[:])}
	if initialize {
		err = s.initialize(ctx)
	} else {
		_, err = s.head(ctx, s.db)
	}
	if err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) initialize(ctx context.Context) error {
	conn, err := s.writer(ctx)
	if err != nil {
		return err
	}
	defer conn.release()

	// Read metadata before touching tables if a database was selected before.
	if _, err := s.head(ctx, conn); err == nil {
		return nil
	} else {
		var mysqlErr *mysql.MySQLError
		if !errors.Is(err, sql.ErrNoRows) &&
			(!errors.As(err, &mysqlErr) || mysqlErr.Number != 1146) {
			return err
		}
	}
	for stmt := range strings.SplitSeq(schemaSQL, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return unavailable(err)
		}
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO recon_metadata
		(singleton,schema_version,installation,epoch,manifest,sequence,imported) VALUES (1,?,?,?,?,0,?)`,
		s.metadata.Schema, s.metadata.Installation, s.metadata.Epoch, s.metadata.Manifest[:], make([]byte, 32))
	return unavailable(err)
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) head(ctx context.Context, q querier) (storeHead, error) {
	var h storeHead
	var manifest, imported []byte
	err := q.QueryRowContext(ctx, `SELECT schema_version,installation,epoch,manifest,sequence,imported
		FROM recon_metadata WHERE singleton=1`).Scan(&h.Schema, &h.Installation, &h.Epoch, &manifest, &h.Sequence, &imported)
	if errors.Is(err, sql.ErrNoRows) {
		return h, fmt.Errorf("%w: %w", ErrSchema, err)
	}
	if err != nil {
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && (mysqlErr.Number == 1146 || mysqlErr.Number == 1054) {
			return h, fmt.Errorf("%w: %w", ErrSchema, err)
		}
		return h, unavailable(err)
	}
	if len(manifest) != len(h.Manifest) || len(imported) != len(h.Imported) {
		return h, ErrSchema
	}
	copy(h.Manifest[:], manifest)
	copy(h.Imported[:], imported)
	if h.Metadata != s.metadata {
		return h, fmt.Errorf("%w: metadata does not match the selected store", ErrSchema)
	}
	return h, nil
}

// Dolt's session advisory lock is shared by independent connections. Acquire
// it before opening the transaction so a waiting writer reads the winner's
// committed snapshot. The root owner remains the authority for access to SQL.
func (s *Store) writer(ctx context.Context) (connection, error) {
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := s.db.Conn(lockCtx)
	if err != nil {
		return connection{}, unavailable(err)
	}
	discard := func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		_ = conn.Close()
	}
	for {
		var locked sql.NullInt64
		err := conn.QueryRowContext(lockCtx, "SELECT GET_LOCK(?, 1)", s.lockName).Scan(&locked)
		if err != nil || !locked.Valid {
			discard()
			if err == nil {
				err = errors.New("writer lock unavailable")
			}
			return connection{}, unavailable(err)
		}
		if locked.Int64 == 1 {
			break
		}
		if err := lockCtx.Err(); err != nil {
			discard()
			return connection{}, unavailable(err)
		}
	}
	return connection{conn, func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		var result sql.NullInt64
		err := conn.QueryRowContext(release, "SELECT RELEASE_LOCK(?)", s.lockName).Scan(&result)
		if err != nil || !result.Valid || result.Int64 != 1 {
			discard()
			return
		}
		_ = conn.Close()
	}}, nil
}

func (s *Store) write(ctx context.Context, f func(*sql.Tx, storeHead) error) error {
	conn, err := s.writer(ctx)
	if err != nil {
		return err
	}
	defer conn.release()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return unavailable(err)
	}
	defer tx.Rollback()
	head, err := s.head(ctx, tx)
	if err != nil {
		return err
	}
	if err := f(tx, head); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%w: %w", ErrUnknownCommit, err)
	}
	return nil
}

func (s *Store) read(ctx context.Context, f func(*sql.Tx, storeHead) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return unavailable(err)
	}
	defer tx.Rollback()
	head, err := s.head(ctx, tx)
	if err != nil {
		return err
	}
	return f(tx, head)
}

func unavailable(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

func checkOne(result sql.Result, err error) error {
	if err != nil {
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			return ErrConflict
		}
		return unavailable(err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return unavailable(err)
	}
	if count != 1 {
		return ErrConflict
	}
	return nil
}

func updateSequence(ctx context.Context, tx *sql.Tx, head storeHead, next uint64) error {
	return checkOne(tx.ExecContext(ctx, `UPDATE recon_metadata SET sequence=?
		WHERE singleton=1 AND epoch=? AND sequence=?`, next, head.Epoch, head.Sequence))
}

func (s *Store) Receipt(ctx context.Context, id ChangeID) (CommitReceipt, bool, error) {
	if id == (ChangeID{}) {
		return CommitReceipt{}, false, ErrInvalid
	}
	var receipt CommitReceipt
	var found bool
	err := s.read(ctx, func(tx *sql.Tx, head storeHead) error {
		var err error
		receipt, found, err = readReceipt(ctx, tx, head, id)
		return err
	})
	return receipt, found, err
}

func readReceipt(ctx context.Context, q querier, head storeHead, id ChangeID) (CommitReceipt, bool, error) {
	receipt := CommitReceipt{ID: id, Epoch: head.Epoch}
	var data []byte
	err := q.QueryRowContext(ctx, "SELECT digest,sequence FROM recon_changes WHERE id=?", id[:]).Scan(&data, &receipt.Sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return CommitReceipt{}, false, nil
	}
	if err != nil {
		return CommitReceipt{}, false, unavailable(err)
	}
	if len(data) != len(receipt.Digest) || receipt.Sequence == 0 || receipt.Sequence > head.Sequence {
		return CommitReceipt{}, false, ErrInvalid
	}
	copy(receipt.Digest[:], data)
	if bytes.Equal(data, make([]byte, len(data))) {
		return CommitReceipt{}, false, ErrInvalid
	}
	return receipt, true, nil
}
