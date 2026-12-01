#!/bin/sh
# Extract the S3A jars the Hive metastore image lacks. Run before compose up.
set -eu
cd "$(dirname "$0")"

image=apache/impala:4.5.3-impalad_coord_exec

docker run --rm --platform linux/amd64 --entrypoint sh "$image" -c \
  'cat /opt/impala/lib/hadoop-aws-*.jar' > hadoop-aws.jar

tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT

docker run --rm --platform linux/amd64 --entrypoint sh "$image" -c \
  'cat /opt/impala/lib/bundle-2.23.5.jar' > "$tmp"

python3 -I - "$tmp" <<'PY'
import sys
import zipfile

allowed = {"s3", "sts", "sso", "ssooidc", "s3control", "kms"}
with zipfile.ZipFile(sys.argv[1]) as source, zipfile.ZipFile("aws-sdk-v2.jar", "w", zipfile.ZIP_DEFLATED) as target:
    for name in source.namelist():
        if name.startswith("software/amazon/awssdk/services/"):
            if name.split("/")[4] not in allowed:
                continue
        elif not name.startswith(("software/amazon/", "org/reactivestreams")):
            continue
        target.writestr(name, source.read(name))
PY
