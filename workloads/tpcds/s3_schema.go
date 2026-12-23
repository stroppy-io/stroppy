package tpcds

import "github.com/stroppy-io/stroppy/v6/pkg/icebergs3"

type s3TableSchema = icebergs3.Schema

// readS3Schema parses the PostgreSQL schema asset from this package. The asset
// is the canonical TPC-DS column order and types; the generator emits the same
// order, so no separate mapping is maintained here.
func readS3Schema() ([]s3TableSchema, error) {
	data, err := files.ReadFile("schema.pg.sql")
	if err != nil {
		return nil, err
	}

	return icebergs3.ParseSchema(data)
}
