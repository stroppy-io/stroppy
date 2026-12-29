package icebergs3

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/stroppy-io/stroppy/v6/pkg/bench"
)

// CheckTrinoMetadata binds an engine table to REST even when a schema change
// replaces the metadata file without changing the snapshot.
func CheckTrinoMetadata(ctx context.Context, b *bench.Bench, name, expected string) error {
	query := `SELECT file FROM "` + name + `$metadata_log_entries" ORDER BY "timestamp" DESC, file DESC LIMIT 1`

	file, err := b.QueryValue[string](ctx, query, nil)
	if err != nil {
		return err
	}

	if file == "" || file != expected {
		return fmt.Errorf("%w: Trino metadata differs from the REST catalog for %s", ErrConfiguration, name)
	}

	return nil
}

// VerifyImpalaSource checks the registration actually used for a managed copy.
func VerifyImpalaSource(
	ctx context.Context, session *bench.Session, source, expectedLocation string, snapshotID int64,
) error {
	rows, err := session.RawRows(ctx, "DESCRIBE FORMATTED "+source, nil)
	if err != nil {
		return err
	}

	var location string

	for _, row := range rows {
		if len(row) >= 2 && strings.TrimSpace(fmt.Sprint(row[0])) == "Location:" {
			location = strings.TrimSpace(fmt.Sprint(row[1]))

			break
		}
	}

	if location == "" || strings.TrimRight(location, "/") != strings.TrimRight(expectedLocation, "/") {
		return fmt.Errorf("%w: Impala location differs from REST for %s", ErrConfiguration, source)
	}

	// Time travel alone would also accept a fork that retained the old snapshot.
	history, err := session.RawRows(ctx, "DESCRIBE HISTORY "+source, nil)
	if err != nil {
		return err
	}

	if len(history) == 0 || len(history[len(history)-1]) < 2 ||
		fmt.Sprint(history[len(history)-1][1]) != strconv.FormatInt(snapshotID, 10) {
		return fmt.Errorf("%w: Impala current snapshot differs from REST for %s", ErrConfiguration, source)
	}

	return nil
}
