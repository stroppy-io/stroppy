package driver

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/stroppy-io/stroppy/v6/pkg/driver/stats"
)

var ErrLoadRecoveryUnsupported = errors.New("driver does not support atomic load recovery")

const LoadMetadataSQL = `CREATE TABLE IF NOT EXISTS stroppy_meta (
 scope VARCHAR(255) NOT NULL,
 record_key VARCHAR(255) NOT NULL,
 value TEXT NOT NULL,
 PRIMARY KEY (scope, record_key)
)`

// LoadBackend is optional: resumable writes require transactional target data
// and metadata, not merely an implementation of Insert.
type LoadBackend interface {
	EnsureLoadMetadata(ctx context.Context) error
	HasLoadMetadata(ctx context.Context) (bool, error)
	BeginLoad(ctx context.Context) (LoadTx, error)
	FinalizeLoadDDL(ctx context.Context, query string) error
}

var (
	loadIndexDDL = regexp.MustCompile(`(?i)^CREATE\s+INDEX\s+(\w+)\s+ON\s+(\w+)` +
		`\s*\(\s*(\w+(?:\s*,\s*\w+)*)\s*\)\s*;?$`)
	loadAnalyzeDDL    = regexp.MustCompile(`(?i)^ANALYZE(?:\s+(?:TABLE\s+)?\w+(?:\s*,\s*\w+)*)?\s*;?$`)
	loadConstraintDDL = regexp.MustCompile(`(?i)^ALTER\s+TABLE\s+(\w+)\s+ADD\s+CONSTRAINT\s+(\w+)` +
		`\s+FOREIGN\s+KEY\s*\((\w+)\)\s+REFERENCES\s+(\w+)\s*\((\w+)\)\s*;?$`)
)

// LoadDDL accepts only the catalog-verifiable finalization shapes used by the
// built-in relational loads; arbitrary DDL has no generic crash-safe replay.
func LoadDDL(query string) (kind, table, name string, columns []string, err error) {
	if match := loadIndexDDL.FindStringSubmatch(strings.TrimSpace(query)); match != nil {
		for _, column := range strings.Split(match[3], ",") {
			columns = append(columns, strings.TrimSpace(column))
		}

		return "index", match[2], match[1], columns, nil
	}

	if match := loadConstraintDDL.FindStringSubmatch(strings.TrimSpace(query)); match != nil {
		return "constraint", match[1], match[2], []string{match[3], match[4], match[5]}, nil
	}

	if loadAnalyzeDDL.MatchString(strings.TrimSpace(query)) {
		return "analyze", "", "", nil, nil
	}

	return "", "", "", nil, fmt.Errorf("%w: unsupported resumable finalization statement %q",
		ErrLoadRecoveryUnsupported, query)
}

type LoadTx interface {
	Tx
	Insert(ctx context.Context, request *InsertRequest) (*stats.Query, error)
	InspectLoadTable(ctx context.Context, table string) (string, error)
}
