#!/usr/bin/env bash
# Regenerate the Alliance protobuf code with the local buf and
# protoc-gen-gocosmos, without touching the other generated packages.
set -euo pipefail
cd "$(dirname "$0")/../proto"
for file in alliance/alliance/*.proto; do
  buf generate --template buf.gen.gogo.yaml "$file"
done
cd ..
out=github.com/terra-money/core/v2/x/alliance/types
cp "$out"/*.go x/alliance/types/
for file in "$out"/*.go; do rm "$file"; done
rmdir -p "$out"
