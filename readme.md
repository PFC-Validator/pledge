# Pledge

Pledge is a Phoenix-derived Cosmos chain. This repository contains the application, its upgrade handlers, and the source changes used to build its dependencies. Each development line has its own branch.

| Branch | What it builds |
| --- | --- |
| [upstream/v2.22.1](https://github.com/PFC-Validator/pledge/tree/upstream/v2.22.1) | Unmodified Phoenix Directive Core v2.22.1, commit `acec79e3c2c3f0695dd98d8e4b9f5cf3424b2429`. |
| [v2.22.1-pledgeway](https://github.com/PFC-Validator/pledge/tree/v2.22.1-pledgeway) | The baseline used by `pledgeway-rehearsal-1`. Its application reports `v2.22.1-pledgeway-genesis1`. |
| [v2.23](https://github.com/PFC-Validator/pledge/tree/v2.23) | Core upgrade candidate using SDK 0.55.2, CometBFT 0.40.1, IBC-Go 11.2.0 and wasmvm 3.0.10. Includes the first native xLUNA keeper. |
| [v3](https://github.com/PFC-Validator/pledge/tree/v3) | Development build of the v2.23 application with hybrid Ed25519 and ML-DSA-65 consensus. |

[Container images and Docker commands](containers/pledge/README.md)

## Build and install the baseline

Use macOS or glibc Linux on amd64 or arm64, with Git, Bash, Make, Python 3, a C compiler and Go with toolchain download support. On Linux, install the usual C development headers. On macOS, install the Xcode Command Line Tools. The build selects the Go version in `.go-version`, downloads public Go modules, and installs the matching native wasmvm library beside the executable under the chosen prefix.

```sh
git clone --branch v2.22.1-pledgeway https://github.com/PFC-Validator/pledge.git pledge-baseline
cd pledge-baseline
make install PREFIX="$HOME/.local"
"$HOME/.local/bin/pledged" version
```

Expected version: `v2.22.1-pledgeway-genesis1`. Use a separate clone and installation prefix for each version you want to compare. With the default prefix, add `$HOME/.local/bin` to your PATH.

`make build` creates `build/pledged`. The branded CLI defaults to `~/.pledged`. Operators using the original `terrad` command, flags and home layout can run `make network-daemon` and use `build/terrad`. Both commands use the same application and consensus code. Keep the matching `lib/pledge/` directory with the executable when moving an installation.

## What differs from Phoenix v2.22.1

The baseline starts at the original v2.22.1 tag. Its CometBFT 0.38.27 patch stores a SHA-256 reference for large genesis application states and verifies the supplied genesis when reopening the database. It keeps the existing storage format for small genesis documents. The Pledge binary also carries the application version above. The public rehearsal container uses the tag `ghcr.io/pfc-developer/pledge:v2.22.1`. Its Linux amd64 digest is `sha256:b8fd6d5d34ef5615b2d445afe8944af4ad1a38c11a6146de66ba7c5d181da133`.

To verify the patch locally after a build:

```sh
GOTOOLCHAIN="go$(cat .go-version)" GOWORK=off go test -mod=readonly github.com/cometbft/cometbft/node -run '^TestGenesisReference' -count=1
```

## Join the rehearsal

The join guide publishes the chain ID, genesis checksum, archive, persistent peers and RPC. A new full node needs the matching database archive to recover the Phoenix application state. [Public join guide](https://join.pledge.pfc.zone/)

The original application uses the Apache License 2.0. See [LICENSE](LICENSE) and the upstream licenses shipped with the module sources.
