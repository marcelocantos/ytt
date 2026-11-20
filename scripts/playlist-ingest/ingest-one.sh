#!/usr/bin/env bash
# Compatibility entry point for callers using the bundled worker directly.
set -euo pipefail
exec "${YOUTUBE_INGEST_YTT_BIN:-ytt}" ingest-worker "$@"
