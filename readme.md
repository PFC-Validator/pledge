# Pledge

Pledge is a Phoenix-derived Cosmos chain. This repository contains the application, its upgrade handlers, and the source changes used to build its dependencies. Each development line has its own branch.

| Branch | What it builds |
| --- | --- |
| [upstream/v2.22.1](https://github.com/PFC-Validator/pledge/tree/upstream/v2.22.1) | Unmodified Phoenix Directive Core v2.22.1, commit `acec79e3c2c3f0695dd98d8e4b9f5cf3424b2429`. |
| [v2.22.1-pledgeway](https://github.com/PFC-Validator/pledge/tree/v2.22.1-pledgeway) | The baseline used by `pledgeway-rehearsal-1`. Its application reports `v2.22.1-pledgeway-genesis1`. |
| [v2.23](https://github.com/PFC-Validator/pledge/tree/v2.23) | Core upgrade candidate using SDK 0.55.2, CometBFT 0.40.1, IBC-Go 11.2.0 and wasmvm 3.0.10. Includes the first native xLUNA keeper. |
| [v3](https://github.com/PFC-Validator/pledge/tree/v3) | Development build of the v2.23 application with hybrid Ed25519 and ML-DSA-65 consensus. |

[Container images and Docker commands](containers/pledge/README.md)

## Build and install v3

This development branch builds the v2.23 application together with the Pledge hybrid consensus engine. Validators use separate Ed25519 and ML-DSA-65 key references. A governance-approved checkpoint binds the public keys to the chain ID and activation height. The quorum calculation counts each validator’s voting power once.

Use macOS or glibc Linux on amd64 or arm64, with Git, Bash, Make, Python 3, a C compiler and Go with toolchain download support. Install Xcode Command Line Tools on macOS, or your distribution’s C development headers on Linux.

```sh
git clone --branch v3 https://github.com/PFC-Validator/pledge.git pledge-hybrid
cd pledge-hybrid
make install PREFIX="$HOME/.local/pledge-v3"
"$HOME/.local/pledge-v3/bin/pledged" version
"$HOME/.local/pledge-v3/bin/pledge-hybrid" enroll -h
```

Expected daemon version: `v3.0.0-dev`. The installer includes the native Wasm runtime and the offline enrollment tool. `make build` writes both executables under `build/`. Operators using an original Terra CLI and home layout can build `build/terrad` with `make network-daemon`. Explicitly select a separate home for each network.

## Try hybrid signing

Run the following after `make build`. The first command exercises a disposable hybrid network. The second path starts a v2.23 fixture, votes a `v3.0` upgrade, checks the first paired signatures and restarts the v3 application with its existing state.

```sh
scripts/test-hybrid-node build/pledged build/pledge-hybrid

git clone --branch v2.23 https://github.com/PFC-Validator/pledge.git ../pledge-core
make -C ../pledge-core build
scripts/test-hybrid-node build/pledged build/pledge-hybrid --baseline ../pledge-core/build/pledged
```

See the [hybrid consensus guide](docs/hybrid-consensus.md) for signer enrollment, checkpoint publication, the upgrade plan and light verification. The supported rehearsal uses a fixed committee and local file signers. A seven-validator scheduled upgrade of the full application, validator rotation, remote signing and independent cryptographic review are still pending. xLUNA currently exposes keeper-level tests. Signed wallet deposits remain in development.

The original application uses the Apache License 2.0. See [LICENSE](LICENSE) and the upstream licenses shipped with the module sources.
