#!/bin/sh

set -eu

DB_FILE="/app/michelin.db"

# Check required env vars
if [ -z "${MINIO_ENDPOINT:-}" ] || [ -z "${MINIO_ACCESS_KEY:-}" ] || [ -z "${MINIO_SECRET_KEY:-}" ] || [ -z "${MINIO_BUCKET:-}" ]; then
    echo "Error: MINIO_ENDPOINT, MINIO_ACCESS_KEY, MINIO_SECRET_KEY, and MINIO_BUCKET must be set."
    exit 1
fi

s5cmd_minio() {
    AWS_ACCESS_KEY_ID="$MINIO_ACCESS_KEY" \
        AWS_SECRET_ACCESS_KEY="$MINIO_SECRET_KEY" \
        AWS_REGION="${AWS_REGION:-us-east-1}" \
        s5cmd --endpoint-url "$MINIO_ENDPOINT" "$@"
}

# Download DB from the S3-compatible MinIO endpoint
mkdir -p /app
DB_OBJECT="s3://$MINIO_BUCKET/michelin.db"
if ! s5cmd_minio cp "$DB_OBJECT" "$DB_FILE"; then
    echo "Error: could not download $DB_OBJECT from MinIO. See the s5cmd error above." >&2
    exit 1
fi
echo "Downloaded michelin.db from Minio."

# Start Datasette
exec datasette -i "$DB_FILE" --metadata /docker/datasette/metadata.json --host 0.0.0.0 --port 8001 --setting allow_download off --setting allow_csv_stream off --setting max_csv_mb 0 --setting default_allow_sql off
