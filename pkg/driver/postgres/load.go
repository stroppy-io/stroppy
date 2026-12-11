package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/common"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

func (d *Driver) HasLoadMetadata(ctx context.Context) (bool, error) {
	rows, err := d.pool.Query(ctx, `SELECT 1 FROM pg_catalog.pg_class c
 JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=current_schema() AND c.relname='stroppy_meta'`)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	found := rows.Next()

	return found, rows.Err()
}

func (d *Driver) EnsureLoadMetadata(ctx context.Context) error {
	switch d.options.Config.DriverType {
	case config.DriverTypePostgres, config.DriverTypeCRDB:
	default:
		return driver.ErrLoadRecoveryUnsupported
	}

	_, err := d.pool.Exec(ctx, driver.LoadMetadataSQL)
	if err != nil {
		return err
	}

	rows, err := d.pool.Query(ctx, `SELECT c.relpersistence FROM pg_class c
 JOIN pg_namespace n ON n.oid=c.relnamespace
 WHERE n.nspname=current_schema() AND c.relname='stroppy_meta'`)
	if err != nil {
		return err
	}
	defer rows.Close()

	if !rows.Next() {
		return fmt.Errorf("%w: metadata table is missing", driver.ErrLoadRecoveryUnsupported)
	}

	var persistence string
	if err := rows.Scan(&persistence); err != nil {
		return err
	}

	if persistence != "p" {
		return fmt.Errorf("%w: metadata table must be logged", driver.ErrLoadRecoveryUnsupported)
	}

	return rows.Err()
}

func (d *Driver) FinalizeLoadDDL(ctx context.Context, query string) error {
	kind, table, name, columns, err := driver.LoadDDL(query)
	if err != nil {
		return err
	}

	table, name = strings.ToLower(table), strings.ToLower(name)
	for index := range columns {
		columns[index] = strings.ToLower(columns[index])
	}

	found := false

	switch kind {
	case "index":
		found, err = d.loadIndexExists(ctx, table, name, columns)
	case "constraint":
		found, err = d.loadConstraintExists(ctx, table, name, columns)
	}

	if err != nil || found {
		return err
	}

	_, err = d.pool.Exec(ctx, query)
	if err != nil && kind != "analyze" {
		return d.reconcileLoadDDL(ctx, kind, table, name, columns, err)
	}

	return err
}

func (d *Driver) reconcileLoadDDL(
	ctx context.Context, kind, table, name string, columns []string, original error,
) error {
	// CockroachDB exposes a concurrently created index as invalid until its
	// schema-change job finishes; measured 200–300 ms under a 0.5-CPU server.
	// The bounded window lets the duplicate caller converge without accepting
	// an unverified index.
	const (
		attempts = 20
		delay    = 100 * time.Millisecond
	)
	for attempt := range attempts {
		var (
			found bool
			err   error
		)
		if kind == "index" {
			found, err = d.loadIndexExists(ctx, table, name, columns)
		} else {
			found, err = d.loadConstraintExists(ctx, table, name, columns)
		}

		if err == nil && found {
			return nil
		}

		if !duplicateLoadDDL(original) || attempt == attempts-1 {
			break
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()

			return ctx.Err()
		case <-timer.C:
		}
	}

	return original
}

// duplicateLoadDDL recognizes the two catalog collisions a concurrent
// idempotent finalization can hit: CRDB's duplicate index object and
// PostgreSQL's duplicate pg_class name.
func duplicateLoadDDL(err error) bool {
	backendError, duplicate := errors.AsType[*pgconn.PgError](err)
	if !duplicate {
		return false
	}

	return backendError.Code == "42P07" || backendError.Code == "23505"
}

func (d *Driver) loadIndexExists(ctx context.Context, table, name string, columns []string) (bool, error) {
	rows, err := d.pool.Query(ctx, `SELECT a.attname, i.indisvalid FROM pg_index i
 JOIN pg_class idx ON idx.oid=i.indexrelid JOIN pg_class t ON t.oid=i.indrelid
 JOIN pg_namespace n ON n.oid=t.relnamespace
 JOIN LATERAL unnest(i.indkey) WITH ORDINALITY k(attnum, position) ON true
 JOIN pg_attribute a ON a.attrelid=t.oid AND a.attnum=k.attnum
 WHERE n.nspname=current_schema() AND t.relname=$1 AND idx.relname=$2 ORDER BY k.position`, table, name)
	if err != nil {
		return false, err
	}

	var actual []string

	for rows.Next() {
		var (
			column string
			valid  bool
		)
		if err := rows.Scan(&column, &valid); err != nil {
			rows.Close()

			return false, err
		}

		if !valid {
			rows.Close()

			return false, fmt.Errorf("%w: index %q is not valid", driver.ErrLoadRecoveryUnsupported, name)
		}

		actual = append(actual, column)
	}

	err = rows.Err()
	rows.Close()

	if err != nil {
		return false, err
	}

	if len(actual) > 0 {
		if strings.Join(actual, ",") != strings.Join(columns, ",") {
			return false, fmt.Errorf("%w: index %q differs from required definition", driver.ErrLoadRecoveryUnsupported, name)
		}

		return true, nil
	}

	return false, nil
}

func (d *Driver) loadConstraintExists(ctx context.Context, table, name string, columns []string) (bool, error) {
	rows, err := d.pool.Query(ctx, `SELECT a.attname, ref.relname, ra.attname, c.convalidated FROM pg_constraint c
 JOIN pg_class t ON t.oid=c.conrelid JOIN pg_namespace n ON n.oid=t.relnamespace
 JOIN pg_class ref ON ref.oid=c.confrelid
 JOIN pg_attribute a ON a.attrelid=t.oid AND a.attnum=c.conkey[1]
 JOIN pg_attribute ra ON ra.attrelid=ref.oid AND ra.attnum=c.confkey[1]
 WHERE n.nspname=current_schema() AND t.relname=$1 AND c.conname=$2 AND c.contype='f'`, table, name)
	if err != nil {
		return false, err
	}

	if rows.Next() {
		var (
			column, ref, refColumn string
			valid                  bool
		)

		err = rows.Scan(&column, &ref, &refColumn, &valid)
		rows.Close()

		if err != nil {
			return false, err
		}

		if !valid || column != columns[0] || ref != columns[1] || refColumn != columns[2] {
			return false, fmt.Errorf("%w: constraint %q differs from required definition",
				driver.ErrLoadRecoveryUnsupported, name)
		}

		return true, nil
	}

	err = rows.Err()
	rows.Close()

	if err != nil {
		return false, err
	}

	return false, nil
}

func (d *Driver) BeginLoad(ctx context.Context) (driver.LoadTx, error) {
	isolation := pgx.ReadCommitted
	if d.options.Config.DriverType == config.DriverTypeCRDB {
		isolation = pgx.Serializable
	}

	tx, err := d.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: isolation})
	if err != nil {
		return nil, err
	}

	level := config.TxIsolationLevelReadCommitted
	if isolation == pgx.Serializable {
		level = config.TxIsolationLevelSerializable
	}

	return &loadTx{Tx: newTx(tx, level, d), native: tx, driver: d}, nil
}

type loadTx struct {
	driver.Tx
	native pgx.Tx
	driver *Driver
}

func (t *loadTx) Insert(ctx context.Context, req *driver.InsertRequest) (*stats.Query, error) {
	if err := driver.ValidateInsert(req); err != nil {
		return nil, err
	}

	if req.Workers != 1 {
		return nil, fmt.Errorf("%w: load transaction requires one source partition", driver.ErrLoadRecoveryUnsupported)
	}

	bound := *t.driver
	bound.loadConn = t.native.Conn()
	rows, err := common.RunParallelBatch(ctx, req.Source, 1, bound.bulkSize,
		func(workerCtx context.Context, _ common.Chunk, cursor gen.Cursor) error {
			src := common.NewBatchRowSource(cursor, req.Source.Schema().ColumnNames(), req.Source.Schema().Columns())

			return bound.runInsertChunk(workerCtx, req.Table, req.Method, src)
		})

	return &stats.Query{Rows: rows}, err
}

func (d *Driver) insertExec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	if d.loadConn != nil {
		return d.loadConn.Exec(ctx, query, args...)
	}

	return d.pool.Exec(ctx, query, args...)
}

func (t *loadTx) InspectLoadTable(ctx context.Context, table string) (string, error) {
	rows, err := t.native.Query(ctx, `SELECT c.oid::text, c.relpersistence::text, c.relfilenode::text,
 a.attname, a.atttypid::text, a.atttypmod::text, a.attnotnull
 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
 JOIN pg_attribute a ON a.attrelid=c.oid
 WHERE n.nspname=current_schema() AND c.relname=$1 AND a.attnum>0 AND NOT a.attisdropped
 ORDER BY a.attnum`, table)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var schema [][]any

	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return "", err
		}

		if values[1] != "p" {
			return "", fmt.Errorf("%w: resumable loads require logged table %q", driver.ErrLoadRecoveryUnsupported, table)
		}

		schema = append(schema, values)
	}

	if err := rows.Err(); err != nil {
		return "", err
	}

	if len(schema) == 0 {
		return "", fmt.Errorf("%w: load target table %q does not exist", driver.ErrLoadRecoveryUnsupported, table)
	}

	data, err := json.Marshal(schema)
	if err != nil {
		return "", err
	}

	hash := sha256.Sum256(data)

	return hex.EncodeToString(hash[:]), nil
}
