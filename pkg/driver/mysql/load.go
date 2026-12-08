package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/common"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/sqldriver"
	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
	"github.com/stroppy-io/stroppy/v6/pkg/gen"
)

func (d *Driver) HasLoadMetadata(ctx context.Context) (bool, error) {
	var count int

	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.TABLES
 WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='stroppy_meta'`).Scan(&count)

	return count > 0, err
}

func (d *Driver) EnsureLoadMetadata(ctx context.Context) error {
	if d.options.Config.DriverType != config.DriverTypeMySQL {
		return driver.ErrLoadRecoveryUnsupported
	}

	_, err := d.db.ExecContext(ctx, driver.LoadMetadataSQL+" ENGINE=InnoDB")
	if err != nil {
		return err
	}

	var engine string
	if err := d.db.QueryRowContext(ctx, `SELECT ENGINE FROM information_schema.TABLES
 WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='stroppy_meta'`).Scan(&engine); err != nil {
		return err
	}

	if engine != "InnoDB" {
		return fmt.Errorf("%w: metadata table must use InnoDB", driver.ErrLoadRecoveryUnsupported)
	}

	return nil
}

func (d *Driver) FinalizeLoadDDL(ctx context.Context, query string) error {
	kind, table, name, columns, err := driver.LoadDDL(query)
	if err != nil {
		return err
	}

	if kind == "constraint" {
		return fmt.Errorf("%w: unsupported MySQL recovery finalization constraint %q",
			driver.ErrLoadRecoveryUnsupported, name)
	}

	if kind == "index" {
		found, err := d.loadIndexExists(ctx, table, name, columns)
		if err != nil || found {
			return err
		}
	}

	_, err = d.db.ExecContext(ctx, query)

	return err
}

func (d *Driver) loadIndexExists(ctx context.Context, table, name string, columns []string) (bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT COLUMN_NAME FROM information_schema.STATISTICS
 WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND INDEX_NAME=? ORDER BY SEQ_IN_INDEX`, table, name)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	var actual []string

	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			rows.Close()

			return false, err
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

func (d *Driver) BeginLoad(ctx context.Context) (driver.LoadTx, error) {
	tx, err := d.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}

	return &loadTx{
		Tx: sqldriver.NewTx(&sqldriver.SQLTxAdapter{Tx: tx}, sqldriver.NewRows,
			config.TxIsolationLevelReadCommitted, d.dialect, d.logger, d.queryTimeout),
		native: tx, driver: d,
	}, nil
}

type loadTx struct {
	driver.Tx
	native *sql.Tx
	driver *Driver
}

func (t *loadTx) Insert(ctx context.Context, req *driver.InsertRequest) (*stats.Query, error) {
	if err := driver.ValidateInsert(req); err != nil {
		return nil, err
	}

	if !mysqlMethodSupported(req.Method) || req.Workers != 1 {
		return nil, driver.ErrInsertMethodNotSupported
	}

	batchSize := t.driver.bulkSize
	if req.Method == driver.InsertPlainQuery {
		batchSize = 1
	}

	rows, err := common.RunParallelBatch(ctx, req.Source, 1, batchSize,
		func(workerCtx context.Context, _ common.Chunk, cursor gen.Cursor) error {
			src := common.NewBatchRowSource(cursor, req.Source.Schema().ColumnNames(), req.Source.Schema().Columns())

			return sqldriver.RunBulkInsert(workerCtx, t.native, req.Table, src,
				t.driver.dialect, batchSize, t.driver.queryTimeout)
		})

	return &stats.Query{Rows: rows}, err
}

func (t *loadTx) InspectLoadTable(ctx context.Context, table string) (string, error) {
	var engine string
	if err := t.native.QueryRowContext(ctx, `SELECT ENGINE FROM information_schema.TABLES
 WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=?`, table).Scan(&engine); err != nil {
		return "", err
	}

	if engine != "InnoDB" {
		return "", fmt.Errorf("%w: resumable loads require InnoDB table %q", driver.ErrLoadRecoveryUnsupported, table)
	}

	var tableID string
	if err := t.native.QueryRowContext(ctx, `SELECT CAST(TABLE_ID AS CHAR) FROM information_schema.INNODB_TABLES
 WHERE NAME=CONCAT(DATABASE(), '/', ?)`, table).Scan(&tableID); err != nil {
		return "", fmt.Errorf("inspect durable identity for %q (requires PROCESS privilege): %w", table, err)
	}

	rows, err := t.native.QueryContext(ctx, `SELECT COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE,
 COALESCE(COLUMN_DEFAULT, ''), EXTRA, COALESCE(COLLATION_NAME, '')
 FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? ORDER BY ORDINAL_POSITION`, table)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var columns [][]string

	for rows.Next() {
		const schemaFields = 6

		values := make([]string, schemaFields)
		if err := rows.Scan(&values[0], &values[1], &values[2], &values[3], &values[4], &values[5]); err != nil {
			return "", err
		}

		columns = append(columns, values)
	}

	if err := rows.Err(); err != nil {
		return "", err
	}

	data, err := json.Marshal(struct {
		ID      string     `json:"id"`
		Columns [][]string `json:"columns"`
	}{tableID, columns})
	if err != nil {
		return "", err
	}

	hash := sha256.Sum256(data)

	return hex.EncodeToString(hash[:]), nil
}
