#!/bin/sh
# Render core-site.xml placeholders from environment without sed/awk
# replacement metacharacter issues.
set -eu
src=${1:-/src/core-site.xml.template}
dst=${2:-/dst/core-site.xml}

xml_escape() {
	printf '%s' "$1" | sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g'
}

S3_ACCESS_KEY=$(xml_escape "${S3_ACCESS_KEY:-}")
S3_SECRET_KEY=$(xml_escape "${S3_SECRET_KEY:-}")
export S3_ACCESS_KEY S3_SECRET_KEY

cp "$(dirname "$src")/hive-site.xml" "$(dirname "$dst")/hive-site.xml"

awk '
BEGIN {
	pa = "@S3_ACCESS_KEY@"
	pb = "@S3_SECRET_KEY@"
	a = ENVIRON["S3_ACCESS_KEY"]
	b = ENVIRON["S3_SECRET_KEY"]
}
{
	line = $0
	p = index(line, pa)
	if (p > 0) {
		line = substr(line, 1, p - 1) a substr(line, p + length(pa))
	}
	p = index(line, pb)
	if (p > 0) {
		line = substr(line, 1, p - 1) b substr(line, p + length(pb))
	}
	print line
}
' "$src" > "$dst"
