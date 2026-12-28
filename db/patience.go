package db

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Defaults, as in qits-db-core.
const (
	// Patience is how long a connection request is held. It stays under the
	// 15 s the Java fleet allows, so a caller sees postgres's own error
	// rather than a generic timeout.
	Patience = 14 * time.Second
	// Pause between attempts.
	Pause = 250 * time.Millisecond
	// RetryDeadline is how long Retry repeats a block of work.
	RetryDeadline = 15 * time.Second
)

// Retryable reports whether err means "the database is not there yet":
// SQLState class 08, 57P03, or a connection that could not be made or was
// dropped. Everything else, a wrong password (28P01) included, is not.
func Retryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.Code, "08") || pgErr.Code == "57P03"
	}
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return pgconn.SafeToRetry(err) || errors.Is(err, net.ErrClosed)
}

// wait repeats attempt while it fails with a Retryable error, for at most
// deadline. It returns the last error when patience runs out. When ctx ends
// during a later attempt, that attempt knows only ctx's error, so wait adds the
// error of the attempt before: the reason it was still waiting.
func wait(ctx context.Context, deadline, pause time.Duration, attempt func(context.Context) error) error {
	until := time.Now().Add(deadline)
	var last error
	for {
		err := attempt(ctx)
		if last != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return fmt.Errorf("%w; the attempt before failed: %w", err, last)
		}
		if err == nil || !Retryable(err) || time.Now().Add(pause).After(until) {
			return err
		}
		last = err
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

// Pool is a pgxpool.Pool whose connection requests are patient. A request
// waits only while it gets a connection, before any statement runs, so it
// is safe for writes: nothing is sent twice. Pool's methods have the same
// signatures as pgxpool.Pool's; the embedded Pool is the impatient original.
type Pool struct {
	*pgxpool.Pool
	// Patience and Pause; the package defaults when zero.
	Patience time.Duration
	Pause    time.Duration
}

// Open creates the pool and waits, patiently, until postgres answers a ping.
func Open(ctx context.Context, cfg *pgxpool.Config) (*Pool, error) {
	inner, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	p := &Pool{Pool: inner}
	if err := p.Ping(ctx); err != nil {
		inner.Close()
		return nil, err
	}
	return p, nil
}

// OpenFromEnv is Open with ConfigFromEnv.
func OpenFromEnv(ctx context.Context) (*Pool, error) {
	cfg, err := ConfigFromEnv()
	if err != nil {
		return nil, err
	}
	return Open(ctx, cfg)
}

func (p *Pool) patience() (time.Duration, time.Duration) {
	d, s := p.Patience, p.Pause
	if d == 0 {
		d = Patience
	}
	if s == 0 {
		s = Pause
	}
	return d, s
}

// Acquire gets a connection, waiting while postgres is not there yet.
func (p *Pool) Acquire(ctx context.Context) (*pgxpool.Conn, error) {
	var conn *pgxpool.Conn
	d, s := p.patience()
	err := wait(ctx, d, s, func(ctx context.Context) error {
		c, err := p.Pool.Acquire(ctx)
		if err != nil {
			return err
		}
		conn = c
		return nil
	})
	return conn, err
}

// Ping checks the database, patiently. Use it as a readiness check.
func (p *Pool) Ping(ctx context.Context) error {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	return conn.Ping(ctx)
}

// Exec runs sql on a patiently acquired connection.
func (p *Pool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer conn.Release()
	return conn.Exec(ctx, sql, args...)
}

// Query runs sql on a patiently acquired connection, released when the rows close.
func (p *Pool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, sql, args...)
	if err != nil {
		conn.Release()
		return nil, err
	}
	return &releasingRows{Rows: rows, conn: conn}, nil
}

// QueryRow runs sql on a patiently acquired connection.
func (p *Pool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	rows, err := p.Query(ctx, sql, args...)
	return &row{rows: rows, err: err}
}

// Begin starts a transaction on a patiently acquired connection.
func (p *Pool) Begin(ctx context.Context) (pgx.Tx, error) {
	return p.BeginTx(ctx, pgx.TxOptions{})
}

// BeginTx starts a transaction on a patiently acquired connection. The
// connection goes back to the pool when the transaction ends.
func (p *Pool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, opts)
	if err != nil {
		conn.Release()
		return nil, err
	}
	return &releasingTx{Tx: tx, conn: conn}, nil
}

// Retry runs fn and repeats it while it fails with a Retryable error, for up
// to RetryDeadline. Use it for work that must survive a connection that died
// after statements ran. fn must be safe to run twice: a read is, a bare
// INSERT is not, since a commit whose answer was lost still happened. This is
// qits-db-core's DbRetry.
func Retry(ctx context.Context, fn func(ctx context.Context) error) error {
	return wait(ctx, RetryDeadline, Pause, fn)
}

type releasingRows struct {
	pgx.Rows
	conn *pgxpool.Conn
	done bool
}

func (r *releasingRows) Close() {
	r.Rows.Close()
	if !r.done {
		r.done = true
		r.conn.Release()
	}
}

func (r *releasingRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.Close()
	return false
}

type row struct {
	rows pgx.Rows
	err  error
}

func (r *row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer r.rows.Close()
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return pgx.ErrNoRows
	}
	if err := r.rows.Scan(dest...); err != nil {
		return err
	}
	r.rows.Close()
	return r.rows.Err()
}

type releasingTx struct {
	pgx.Tx
	conn *pgxpool.Conn
	done bool
}

func (t *releasingTx) release() {
	if !t.done {
		t.done = true
		t.conn.Release()
	}
}

func (t *releasingTx) Commit(ctx context.Context) error {
	defer t.release()
	return t.Tx.Commit(ctx)
}

func (t *releasingTx) Rollback(ctx context.Context) error {
	defer t.release()
	return t.Tx.Rollback(ctx)
}
