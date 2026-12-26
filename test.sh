#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
go test -count=1 -v ./...
go vet ./...
if command -v node >/dev/null 2>&1; then
  node --check web/app.js
  node --check web/admin.js
  node --check web/discovery.js
  node --check web/theme.js
  node --check web/update.js
fi
