// Package postgres is the durable store.Store: runs and steps live in Postgres,
// and Claim uses SELECT ... FOR UPDATE SKIP LOCKED so many workers can drain the
// same queue without stepping on each other. A worker renews its lease on every
// committed step; if it dies, the lease stops advancing and another worker
// reclaims the run once it expires. This is the piece that makes resume work
// across processes and machines, not just within one.
//
// Every Claim bumps the run's fence (a claim generation). AppendStep and
// Complete only write when the caller's fence is still current, so a worker
// that stalled past its lease and lost the run to another worker is rejected
// with store.ErrLeaseLost instead of overwriting the new owner's work.
package postgres

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/ethan-adams/loupe/internal/run"
	"github.com/ethan-adams/loupe/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

// Store is a Postgres-backed store.Store.
type Store struct {
	pool *pgxpool.Pool
}

var _ store.Store = (*Store)(nil)

// Open connects to Postgres, applies the schema, and returns a store.
func Open(ctx context.Context, dsn string) (*Store, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{pool: pool}, nil
}

// Close releases the connection pool.
func (s *Store) Close() { s.pool.Close() }

func (s *Store) Enqueue(ctx context.Context, task string) (string, error) {
	id := store.NewID()
	_, err := s.pool.Exec(ctx, `INSERT INTO runs (id, task, status) VALUES ($1, $2, 'pending')`, id, task)
	return id, err
}

func (s *Store) Claim(ctx context.Context, worker string, lease time.Duration) (*run.Run, error) {
	var id, task string
	var fence int64
	err := s.pool.QueryRow(ctx, `
		UPDATE runs SET
			status = 'running',
			worker = $1,
			fence = fence + 1,
			lease_secs = $2,
			lease_until = now() + make_interval(secs => $2),
			updated_at = now()
		WHERE id = (
			SELECT id FROM runs
			WHERE status = 'pending' OR (status = 'running' AND lease_until < now())
			ORDER BY created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING id, task, fence`,
		worker, lease.Seconds(),
	).Scan(&id, &task, &fence)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // nothing claimable
		}
		return nil, err
	}
	r, err := s.load(ctx, id, task)
	if err != nil {
		return nil, err
	}
	r.Fence = fence
	return r, nil
}

func (s *Store) AppendStep(ctx context.Context, runID string, fence int64, st run.Step) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// Check the fence and renew the lease first. The UPDATE locks the run row
	// until commit, so a concurrent Claim (which uses SKIP LOCKED) cannot take
	// the run between this check and the step insert.
	tag, err := tx.Exec(ctx, `
		UPDATE runs SET lease_until = now() + make_interval(secs => lease_secs), updated_at = now()
		WHERE id = $1 AND status = 'running' AND fence = $2`,
		runID, fence,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.lostOrMissing(ctx, runID)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO steps
			(run_id, id, kind, thought, tool, input, output, is_error, answer, started_at, ended_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		runID, st.ID, string(st.Kind), st.Thought, st.Tool, st.Input, st.Output, st.IsError, st.Answer,
		nullTime(st.StartedAt), nullTime(st.EndedAt),
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) Complete(ctx context.Context, runID string, fence int64, status run.Status, errMsg string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE runs SET status = $3, error = $4, worker = '', lease_until = NULL, updated_at = now()
		WHERE id = $1 AND fence = $2 AND status = 'running'`,
		runID, fence, string(status), errMsg,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.lostOrMissing(ctx, runID)
	}
	return nil
}

// lostOrMissing explains why a fenced write matched no row.
func (s *Store) lostOrMissing(ctx context.Context, runID string) error {
	var one int
	err := s.pool.QueryRow(ctx, `SELECT 1 FROM runs WHERE id = $1`, runID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", store.ErrNotFound, runID)
	}
	if err != nil {
		return err
	}
	return store.ErrLeaseLost
}

func (s *Store) Get(ctx context.Context, runID string) (*run.Run, error) {
	var task string
	if err := s.pool.QueryRow(ctx, `SELECT task FROM runs WHERE id = $1`, runID).Scan(&task); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", store.ErrNotFound, runID)
		}
		return nil, err
	}
	return s.load(ctx, runID, task)
}

func (s *Store) List(ctx context.Context, limit int) ([]*run.Run, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.pool.Query(ctx, `SELECT id, task FROM runs ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	type ref struct{ id, task string }
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.id, &r.task); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]*run.Run, 0, len(refs))
	for _, r := range refs {
		full, err := s.load(ctx, r.id, r.task)
		if err != nil {
			return nil, err
		}
		out = append(out, full)
	}
	return out, nil
}

// load reads a run's status and its ordered steps.
func (s *Store) load(ctx context.Context, id, task string) (*run.Run, error) {
	r := &run.Run{ID: id, Task: task}

	var status, errMsg string
	if err := s.pool.QueryRow(ctx, `SELECT status, error FROM runs WHERE id = $1`, id).Scan(&status, &errMsg); err != nil {
		return nil, err
	}
	r.Status = run.Status(status)
	r.Error = errMsg

	rows, err := s.pool.Query(ctx, `
		SELECT id, kind, thought, tool, input, output, is_error, answer, started_at, ended_at
		FROM steps WHERE run_id = $1 ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var st run.Step
		var kind string
		var started, ended *time.Time
		if err := rows.Scan(&st.ID, &kind, &st.Thought, &st.Tool, &st.Input, &st.Output, &st.IsError, &st.Answer, &started, &ended); err != nil {
			return nil, err
		}
		st.Kind = run.StepKind(kind)
		if started != nil {
			st.StartedAt = *started
		}
		if ended != nil {
			st.EndedAt = *ended
		}
		r.Steps = append(r.Steps, st)
	}
	return r, rows.Err()
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
