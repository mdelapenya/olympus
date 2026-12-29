// Package doltstore stores relay notifications in a dedicated Dolt database.
// One relay process owns the database and serializes all access.
package doltstore

import (
	"context"
	"crypto/hmac"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/mdelapenya/olympus/internal/wake"
)

//go:embed schema.sql
var schema string

type Store struct {
	mu sync.Mutex
	db *sql.DB
}

var _ wake.Store = (*Store)(nil)

// Open initializes the tables in an existing database.
func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return nil, errors.New("invalid or missing relay database")
	}
	if len(cfg.Params) != 0 {
		return nil, errors.New("relay DSN cannot set session variables")
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	for statement := range strings.SplitSeq(schema, ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

func (s *Store) Accept(ctx context.Context, d wake.Delivery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(d.Hosts) == 0 {
		return errors.New("missing relay destinations")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var digest []byte
	err = tx.QueryRowContext(ctx, "SELECT digest FROM wake_receipts WHERE observer=? AND guid=?", d.Observer, d.GUID).Scan(&digest)
	if err == nil {
		if !hmac.Equal(digest, d.Digest[:]) {
			return wake.ErrConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var gen int64
	if err := tx.QueryRowContext(ctx, "SELECT generation FROM wake_counter WHERE singleton=1").Scan(&gen); err != nil {
		return err
	}
	if gen < 0 || gen == math.MaxInt64 {
		return errors.New("relay generation exhausted")
	}
	gen++
	if _, err := tx.ExecContext(ctx, "UPDATE wake_counter SET generation=? WHERE singleton=1", gen); err != nil {
		return err
	}
	now := time.Now().UnixNano()
	if _, err := tx.ExecContext(ctx, "INSERT INTO wake_receipts (observer,guid,digest,accepted_ns) VALUES (?,?,?,?)", d.Observer, d.GUID, d.Digest[:], now); err != nil {
		return err
	}
	for _, host := range d.Hosts {
		_, err := tx.ExecContext(ctx, `INSERT INTO wake_dirty (host_id,observer,installation_id,repository_id,kind,object_number,generation,first_pending_ns)
    VALUES (?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE generation=?`, host, d.Observer, d.InstallationID, d.RepositoryID, d.Kind, d.Number, gen, now, gen)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func cursor(k wake.Key) string {
	data, _ := json.Marshal(k)
	return base64.RawURLEncoding.EncodeToString(data)
}

func parseCursor(after string) (wake.Key, error) {
	var k wake.Key
	data, err := base64.RawURLEncoding.DecodeString(after)
	if err != nil || json.Unmarshal(data, &k) != nil || cursor(k) != after ||
		k.Observer == "" || len(k.Observer) > 48 || k.InstallationID <= 0 ||
		k.RepositoryID <= 0 || k.Number <= 0 || (k.Kind != wake.Issue && k.Kind != wake.PR) {
		return wake.Key{}, errors.New("invalid relay cursor")
	}
	return k, nil
}

func (s *Store) Pending(ctx context.Context, host, after string, limit int) ([]wake.Item, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 || limit > wake.PageSize {
		return nil, "", errors.New("invalid relay page size")
	}
	const columns = "observer,installation_id,repository_id,kind,object_number"
	query := "SELECT " + columns + ",generation,first_pending_ns FROM wake_dirty WHERE host_id=?"
	args := []any{host}
	if after != "" {
		k, err := parseCursor(after)
		if err != nil {
			return nil, "", err
		}
		query += " AND (" + columns + ") > (?,?,?,?,?)"
		args = append(args, k.Observer, k.InstallationID, k.RepositoryID, k.Kind, k.Number)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY "+columns+" LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	items := make([]wake.Item, 0, limit)
	for rows.Next() {
		if len(items) == limit {
			return items, cursor(items[limit-1].Key), nil
		}
		var item wake.Item
		var ns int64
		if err := rows.Scan(&item.Observer, &item.InstallationID, &item.RepositoryID, &item.Kind, &item.Number, &item.Generation, &ns); err != nil {
			return nil, "", err
		}
		item.FirstPending = time.Unix(0, ns).UTC()
		items = append(items, item)
	}
	return items, "", rows.Err()
}

func (s *Store) Ack(ctx context.Context, host string, items []wake.Item) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, item := range items {
		_, err := tx.ExecContext(ctx, `DELETE FROM wake_dirty WHERE host_id=? AND observer=? AND installation_id=? AND repository_id=? AND kind=? AND object_number=? AND generation=?`, host, item.Observer, item.InstallationID, item.RepositoryID, item.Kind, item.Number, item.Generation)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Prune(ctx context.Context, before time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, "DELETE FROM wake_receipts WHERE accepted_ns < ?", before.UnixNano())
	return err
}
