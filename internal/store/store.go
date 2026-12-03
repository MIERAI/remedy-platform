// Package store: port.Store on SQLite (modernc.org/sqlite, pure Go). Holds the in-flight state only
// (design §7.2): open incidents, rejection memory, the PR counter for rate limiting.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/port"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Terminal incident states: an incident in one of these is no longer "open" for deduplication.
var Terminal = []string{"resolved", "rejected"}

// Store implements port.Store.
type Store struct {
	db  *sql.DB
	Now func() time.Time // clock for created/updated/opened timestamps; nil = time.Now
}

var _ port.Store = (*Store)(nil)

// Open opens (creating if needed) the database at path and applies pending migrations.
// path ":memory:" gives a private in-memory database.
func Open(ctx context.Context, path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	if path != ":memory:" {
		dsn += "&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer; also keeps :memory: a single database
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return err
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		version := strings.TrimSuffix(strings.TrimPrefix(name, "migrations/"), ".sql")
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version = ?`, version).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: migration %s: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, ts(s.now())); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// tsLayout: fixed width so that string order = time order in SQL comparisons.
const tsLayout = "2006-01-02T15:04:05.000000000Z"

func ts(t time.Time) string { return t.UTC().Format(tsLayout) }

// PutIncident inserts or replaces an incident. When it carries a PR not seen before for this incident,
// the PR is counted for rate limiting.
func (s *Store) PutIncident(ctx context.Context, inc port.Incident) error {
	if inc.ID == "" {
		return errors.New("store: incident without id")
	}
	now := s.now()
	if inc.CreatedAt.IsZero() {
		inc.CreatedAt = now
	}
	inc.UpdatedAt = now
	data, err := json.Marshal(inc)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if _, err := tx.ExecContext(ctx, `INSERT INTO incidents (id, fingerprint, state, data, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET fingerprint = excluded.fingerprint, state = excluded.state,
			data = excluded.data, updated_at = excluded.updated_at`,
		inc.ID, inc.Symptom.Fingerprint, inc.State, string(data), ts(inc.CreatedAt), ts(inc.UpdatedAt)); err != nil {
		return err
	}
	if inc.PR != nil && inc.PR.ID != "" {
		proposal := ""
		if inc.Proposal != nil {
			proposal = inc.Proposal.ID
		}
		repo := inc.PR.Repo
		if _, err := tx.ExecContext(ctx, `INSERT INTO prs (repo, pr_id, incident, proposal, opened_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT DO NOTHING`, repo, inc.PR.ID, inc.ID, proposal, ts(now)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func scanIncident(data string) (*port.Incident, error) {
	var inc port.Incident
	if err := json.Unmarshal([]byte(data), &inc); err != nil {
		return nil, fmt.Errorf("store: corrupt incident: %w", err)
	}
	return &inc, nil
}

// GetIncident returns the incident or nil when it does not exist.
func (s *Store) GetIncident(ctx context.Context, id string) (*port.Incident, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM incidents WHERE id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return scanIncident(data)
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// FindOpenByFingerprint returns the most recent non-terminal incident with this fingerprint, or nil.
func (s *Store) FindOpenByFingerprint(ctx context.Context, fingerprint string) (*port.Incident, error) {
	args := []any{fingerprint}
	for _, t := range Terminal {
		args = append(args, t)
	}
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM incidents WHERE fingerprint = ? AND state NOT IN (`+placeholders(len(Terminal))+`)
		ORDER BY created_at DESC, id DESC LIMIT 1`, args...).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return scanIncident(data)
}

// ListByState returns incidents in any of the given states (all incidents when none given), oldest first.
func (s *Store) ListByState(ctx context.Context, states ...string) ([]port.Incident, error) {
	q := `SELECT data FROM incidents`
	var args []any
	if len(states) > 0 {
		q += ` WHERE state IN (` + placeholders(len(states)) + `)`
		for _, st := range states {
			args = append(args, st)
		}
	}
	q += ` ORDER BY created_at, id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []port.Incident
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		inc, err := scanIncident(data)
		if err != nil {
			return nil, err
		}
		out = append(out, *inc)
	}
	return out, rows.Err()
}

// PutRejection records (or replaces) the rejection of a proposal id.
func (s *Store) PutRejection(ctx context.Context, proposalID, reason string, evidence []contract.Evidence, at time.Time) error {
	ev, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO rejections (proposal_id, reason, evidence, at) VALUES (?, ?, ?, ?)
		ON CONFLICT (proposal_id) DO UPDATE SET reason = excluded.reason, evidence = excluded.evidence, at = excluded.at`,
		proposalID, reason, string(ev), ts(at))
	return err
}

// GetRejection returns the recorded rejection of a proposal id.
func (s *Store) GetRejection(ctx context.Context, proposalID string) (string, []contract.Evidence, time.Time, bool, error) {
	var reason, ev, at string
	err := s.db.QueryRowContext(ctx, `SELECT reason, evidence, at FROM rejections WHERE proposal_id = ?`, proposalID).Scan(&reason, &ev, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, time.Time{}, false, nil
	}
	if err != nil {
		return "", nil, time.Time{}, false, err
	}
	var evidence []contract.Evidence
	if err := json.Unmarshal([]byte(ev), &evidence); err != nil {
		return "", nil, time.Time{}, false, fmt.Errorf("store: corrupt rejection evidence: %w", err)
	}
	t, err := time.Parse(tsLayout, at)
	if err != nil {
		return "", nil, time.Time{}, false, err
	}
	return reason, evidence, t, true, nil
}

// CountPRsSince counts PRs opened for repo at or after since.
func (s *Store) CountPRsSince(ctx context.Context, repo string, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM prs WHERE repo = ? AND opened_at >= ?`, repo, ts(since)).Scan(&n)
	return n, err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }
