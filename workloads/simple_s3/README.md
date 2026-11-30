# simple-s3

Load a small generated dataset into an unpartitioned Iceberg v2 table. The `s3`
driver streams generated batches into Snappy-compressed Parquet files and uploads
them directly through the S3 API. Ordinary workload Go code creates the table
through an Iceberg REST catalog, adds the uploaded files, and commits a snapshot.
The final step opens that snapshot through the catalog and checks every row.

This workload is a loading example, not a SQL query benchmark or a TPC-DS port.
It generates `id` (long), `label` (string), and `value` (long). Each load worker
writes one Parquet file. Batches contain at most 4,096 rows; the whole dataset is
never collected in memory. Verification reads one file at a time.

## Local test

Docker Compose starts an S3 API test server (Adobe S3Mock) and Apache's Iceberg
REST catalog test fixture. Both ports bind only to loopback. These services are
for local testing, not production deployment. Images are pinned by digest.

From the repository root:

```sh
docker compose -p stroppy-iceberg -f test/compose.iceberg.yml up -d
curl --retry 30 --retry-connrefused --retry-delay 1 --retry-all-errors \
  -fsS http://localhost:19000/favicon.ico
curl --retry 30 --retry-connrefused --retry-delay 1 --retry-all-errors \
  -fsS http://localhost:8181/v1/config
make build
AWS_ACCESS_KEY_ID=stroppy \
AWS_SECRET_ACCESS_KEY=stroppy-local-only \
AWS_REGION=us-east-1 \
./build/stroppy run simple-s3 \
  --s3-endpoint http://localhost:19000 \
  --rows 10000 --load-workers 2 --no-save-report
```

The workload logs the table identifier, S3 location, snapshot ID, file count, and
verified row count. A unique table name is the default, so rerunning does not
drop or overwrite an existing table. `--table NAME` chooses an explicit name;
creation fails if that table already exists. Loaded tables remain available.

To read back an existing table without loading again:

```sh
AWS_ACCESS_KEY_ID=stroppy \
AWS_SECRET_ACCESS_KEY=stroppy-local-only \
AWS_REGION=us-east-1 \
./build/stroppy run simple-s3 \
  --s3-endpoint http://localhost:19000 \
  --table NAME --rows 10000 --steps verify --no-save-report
```

The local harness is disposable: removing or recreating containers can lose its
catalog and objects. Stop it without removing containers with:

```sh
docker compose -p stroppy-iceberg -f test/compose.iceberg.yml stop
```

## Other storage and catalogs

Set `--catalog-uri`, `--warehouse s3://BUCKET/PREFIX`, and `--namespace` for the
target deployment. The bucket must already exist. Omit `--s3-endpoint` for AWS S3;
set it for another S3-compatible server. Both Stroppy and the catalog server must
have network access and credentials for the same bucket. Use the AWS credential
chain, including `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`,
and `AWS_REGION`, for Stroppy's storage access.

This example targets an unauthenticated REST catalog; production catalog
authentication and credential vending are not configured by this workload.
The sample uses static, unpartitioned tables and does not implement compaction,
file-size rolling, orphan cleanup, or TPC-DS schema conversion. Failed uploads or
commits may leave unreferenced objects; they are never automatically published by
a later load because each attempt uses a unique data prefix.

`--verify=false` omits readback. `--steps load_data --table NAME` appends to an
existing compatible table. Verification expects exactly `--rows` rows in the
whole table, so it is intended for a fresh load, not repeated appends.
