#!/usr/bin/env bash
# Regenerate the pledge.* protobuf code from the module sources this checkout
# already pins, so that no registry is needed. Requires protoc (or PROTOC),
# protoc-gen-gocosmos and protoc-gen-grpc-gateway v1.16.0 in PATH.
set -euo pipefail
cd "$(dirname "$0")/.."
dir() { go list -m -f '{{.Dir}}' "$1"; }
gateway=$(go mod download -json github.com/grpc-ecosystem/grpc-gateway@v1.16.0 | sed -n 's/.*"Dir": "\(.*\)".*/\1/p')
sdk=$(dir github.com/cosmos/cosmos-sdk)
gogo=$(dir github.com/cosmos/gogoproto)
includes=(-I proto -I "$sdk/proto" -I "$gogo" -I "$gogo/protobuf" -I "$(dir github.com/cosmos/cosmos-proto)/proto" -I "$gateway/third_party/googleapis")
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
for name in ${*:-common policy attestation intents collateral obligations topics agents voteext priceoracle listoracle operationalrisk payments jobs randomness routes dispatch vaults marketexecution liquidationqueue marketrisk poolguard ticker fees marketdata marketfeed ordergateway alliancelp liquidity incentives perpetuals marketprivacy marketapps scoring}; do
  # shellcheck disable=SC2086
  ${PROTOC:-protoc} "${includes[@]}" \
    --gocosmos_out="plugins=grpc,Mgoogle/protobuf/any.proto=github.com/cosmos/cosmos-sdk/codec/types:$out" \
    --grpc-gateway_out="logtostderr=true,allow_colon_final_segments=true:$out" \
    proto/pledge/"$name"/v1/*.proto
done
cp -r "$out"/github.com/terra-money/core/v2/. .
