package mysql

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/stroppy-io/stroppy/v6/pkg/config"
	"github.com/stroppy-io/stroppy/v6/pkg/driver"
)

func (d *Driver) routineDriver(ctx context.Context, isolation config.TxIsolationLevel) (*Driver, error) {
	var pending chan struct{}

	for {
		d.routineMu.Lock()
		if d.routineClosed {
			d.routineMu.Unlock()

			return nil, sql.ErrConnDone
		}

		if isolation == config.TxIsolationLevelUnspecified || isolation == config.TxIsolationLevelNone ||
			isolation == config.TxIsolationLevelConnectionOnly {
			d.routineMu.Unlock()

			return d, nil
		}

		if existing := d.routines[isolation]; existing != nil {
			d.routineMu.Unlock()

			return existing, nil
		}

		if initializing := d.routineInit[isolation]; initializing != nil {
			d.routineMu.Unlock()

			select {
			case <-initializing:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		if d.routineInit == nil {
			d.routineInit = make(map[config.TxIsolationLevel]chan struct{})
		}

		pending = make(chan struct{})
		d.routineInit[isolation] = pending
		d.routineMu.Unlock()

		break
	}

	defer func() {
		d.routineMu.Lock()
		delete(d.routineInit, isolation)
		close(pending)
		d.routineMu.Unlock()
	}()

	backend, err := d.newRoutineDriver(ctx, isolation)
	if err != nil {
		return nil, err
	}

	d.routineMu.Lock()
	if d.routineClosed {
		d.routineMu.Unlock()

		return nil, driver.JoinErrors(sql.ErrConnDone, backend.Teardown(context.WithoutCancel(ctx)))
	}

	if d.routines == nil {
		d.routines = make(map[config.TxIsolationLevel]*Driver)
	}

	d.routines[isolation] = backend
	d.routineMu.Unlock()

	return backend, nil
}

func (d *Driver) newRoutineDriver(ctx context.Context, isolation config.TxIsolationLevel) (*Driver, error) {
	name, err := driver.IsolationSQL(isolation)
	if err != nil {
		return nil, err
	}

	cfg := *d.options.Config
	value := strings.ToLower(strings.ReplaceAll(name, " ", "_"))

	transaction := config.TransactionConfig{}
	if cfg.Transactions != nil {
		transaction = *cfg.Transactions
	}

	transaction.DefaultIsolation = &value
	cfg.Transactions = &transaction
	options := d.options
	options.Config = &cfg

	return NewDriver(ctx, options)
}

func (d *Driver) RunRoutine(
	ctx context.Context, isolation config.TxIsolationLevel, query string, args map[string]any,
) (*driver.QueryResult, error) {
	_, result, err := d.runRoutine(ctx, isolation, query, args, false)

	return result, err
}

func (d *Driver) RunRoutineRows(
	ctx context.Context, isolation config.TxIsolationLevel, query string, args map[string]any,
) ([][]any, *driver.QueryResult, error) {
	return d.runRoutine(ctx, isolation, query, args, true)
}

func (d *Driver) runRoutine(
	ctx context.Context, isolation config.TxIsolationLevel, query string, args map[string]any, collect bool,
) ([][]any, *driver.QueryResult, error) {
	backend, err := d.routineDriver(ctx, isolation)
	if err != nil {
		return nil, nil, &driver.RoutineError{Cause: err}
	}

	result, err := backend.RunQuery(ctx, query, args)

	var rows [][]any

	if result != nil && result.Rows != nil {
		if collect && err == nil {
			rows = result.Rows.ReadAll(0)
		}

		err = driver.JoinErrors(err, result.Rows.Close(), result.Rows.Err())
	}

	if err != nil {
		_, confirmed := errors.AsType[*gomysql.MySQLError](err)

		return nil, result, &driver.RoutineError{Cause: err, RollbackConfirmed: confirmed, Ambiguous: !confirmed}
	}

	return rows, result, nil
}
