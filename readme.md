# Pledge

Pledge is a Phoenix-derived Cosmos chain. This repository contains the application, its upgrade handlers, and the source changes used to build its dependencies. Each development line has its own branch.

| Branch | What it builds |
| --- | --- |
| [upstream/v2.22.1](https://github.com/PFC-Validator/pledge/tree/upstream/v2.22.1) | Unmodified Phoenix Directive Core v2.22.1, commit `acec79e3c2c3f0695dd98d8e4b9f5cf3424b2429`. |
| [v2.22.1-pledgeway](https://github.com/PFC-Validator/pledge/tree/v2.22.1-pledgeway) | The baseline used by `pledgeway-rehearsal-1`. Its application reports `v2.22.1-pledgeway-genesis1`. |
| [v2.23](https://github.com/PFC-Validator/pledge/tree/v2.23) | Core upgrade candidate using SDK 0.55.2, CometBFT 0.40.1, IBC-Go 11.2.0 and wasmvm 3.0.10. Includes the first native xLUNA keeper. |
| [v3](https://github.com/PFC-Validator/pledge/tree/v3) | Development build of the v2.23 application with hybrid Ed25519 and ML-DSA-65 consensus. |

[Container images and Docker commands](containers/pledge/README.md)

## Build and install v2.23

This is the development candidate for the scheduled `v2.23` upgrade. It runs the existing v2.22.1 feature set on Cosmos SDK 0.55.2, CometBFT 0.40.1, IBC-Go 11.2.0, wasmd 0.70.6 and wasmvm 3.0.10. It retains ICS-29 fee middleware, async ICQ and capabilities, adds governance-controlled IBC transfer rate limiting, and uses Ed25519 consensus.

Use macOS or glibc Linux on amd64 or arm64, with Git, Bash, Make, Python 3, a C compiler and Go with toolchain download support. Install Xcode Command Line Tools on macOS, or your distribution’s C development headers on Linux. Go downloads the pinned toolchain and public modules. The build verifies dependency checksums, prepares the patched sources, and installs the matching native Wasm library under your chosen prefix.

```sh
git clone --branch v2.23 https://github.com/PFC-Validator/pledge.git pledge-core
cd pledge-core
make install PREFIX="$HOME/.local/pledge-v223"
"$HOME/.local/pledge-v223/bin/pledged" version
```

Expected version: `v2.23.0-dev`. For a local build, run `make build` and use `build/pledged`. The branded CLI defaults to `~/.pledged`. For an existing `terrad` service, `make network-daemon` builds `build/terrad` with the original CLI and home layout. Use a separate clone, installation prefix and node home per network.

## Exercise the core upgrade

The scheduled upgrade fixture starts a disposable v2.22.1 chain, executes a Wasm contract, submits and votes a `v2.23` software-upgrade proposal, restarts the application at the upgrade height and calls the same contract again. It also checks the retained IBC settings. Build the baseline in a second clone:

```sh
git clone --branch v2.22.1-pledgeway https://github.com/PFC-Validator/pledge.git ../pledge-baseline
make -C ../pledge-baseline network-daemon
make network-daemon
scripts/rehearsal/check-core-upgrade ../pledge-baseline/build/terrad build/terrad
```

## Exercise xLUNA

The initial native liquid-staking keeper handles delegation, transferable xLUNA receipts, reward collection and slash-adjusted share pricing. The tests exercise those operations with bank, staking and distribution keepers and verify rollback if the final transfer fails.

```sh
GOTOOLCHAIN="go$(cat .go-version)" GOWORK=off go test -mod=readonly ./x/liquidstaking -count=1
```

Wallet-facing deposits still need a signed transaction route, persisted validator targets and upgrade initialization. This branch is for development and upgrade rehearsals.

The original application uses the Apache License 2.0. See [LICENSE](LICENSE) and the upstream licenses shipped with the module sources.
