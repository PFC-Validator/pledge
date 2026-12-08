# Pledge

Pledge is a Phoenix-derived Cosmos chain. This repository contains the application, its upgrade handlers, and the source changes used to build its dependencies. Each development line has its own branch.

| Branch | What it builds |
| --- | --- |
| [upstream/v2.22.1](https://github.com/PFC-Validator/pledge/tree/upstream/v2.22.1) | Unmodified Phoenix Directive Core v2.22.1, commit `acec79e3c2c3f0695dd98d8e4b9f5cf3424b2429`. |
| [v2.22.1-pledgeway](https://github.com/PFC-Validator/pledge/tree/v2.22.1-pledgeway) | The baseline used by `pledgeway-rehearsal-1`. Its application reports `v2.22.1-pledgeway-genesis1`. |
| [v2.23](https://github.com/PFC-Validator/pledge/tree/v2.23) | Core upgrade candidate using SDK 0.55.2, CometBFT 0.40.1, IBC-Go 11.2.0 and wasmvm 3.0.10. Includes governance-controlled native xLUNA deposits. |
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

The v2.23 store starts with deposits disabled. On an isolated test network, governance can enable them with a `/pledge.liquidstaking.v1.MsgSetParams` proposal. Supply the governance module account as `authority` and `params` with `enabled: true` and a `targets` array. Each target has a bonded validator operator address in `validator` and a positive integer `weight`. Governance can select up to 32 distinct validators. The module sorts them by validator address before allocating any rounding remainder. Governance can pause and resume deposits with the current targets.

### Change the validator roster by governance

Submit a standard Cosmos governance proposal with the module account for `gov` as its message authority. Both messages execute against the full pool when the proposal passes. Adding a validator takes its operator address and a positive integer weight. Removing one takes its operator address. The pool collects its accrued native rewards and moves stake from overweight to underweight validators according to the resulting roster. A funded pool needs at least one target. An unused pool closes deposits when its final target is removed.

These are example entries for the proposal’s `messages` array. Replace each placeholder with the appropriate address. Each message can also be proposed on its own.

```json
[
  {
    "@type": "/pledge.liquidstaking.v1.MsgAddValidator",
    "authority": "<gov module account>",
    "validator": "<new terravaloper address>",
    "weight": 1
  },
  {
    "@type": "/pledge.liquidstaking.v1.MsgRemoveValidator",
    "authority": "<gov module account>",
    "validator": "<outgoing terravaloper address>"
  }
]
```

Use `pledged tx gov submit-proposal proposal.json --from "$WALLET" --chain-id "$CHAIN_ID" --node "$RPC" --gas auto` to submit a proposal with the usual deposit, title and summary. The 32-target limit applies after each message. At a full roster, removing one validator can put all 31 recipients into cooldown, so adding its replacement may have to wait until those incoming redelegations mature. Native staking redelegations preserve source-validator slashing liability. An incoming redelegation can prevent the pool from moving stake out of that validator until maturity. If a move is blocked, the proposal execution fails atomically. A new proposal can be submitted after maturity. To run the signed governance and weighted-balance rehearsal locally, use `scripts/rehearsal/check-xluna-full-set build/pledged 3 --rotate`.

To measure deposits with all 32 target slots filled on a disposable node, build the daemon and run the rehearsal below. It uses equal target weights, one consensus signer with quorum, and real wallet-signed transactions. The first transaction delegates 100 LUNA and pays a large fixture fee to generate rewards on every validator. The second delegates another 100 LUNA and reinvests those rewards. The output includes committed gas, receipt supply and compounded LUNA in base units. The fee used to seed rewards is independent of the measured gas.

```sh
make build
scripts/rehearsal/check-xluna-full-set build/pledged 32
```


Query the switch, roster and module delegator address before staking. In the following example, set `CHAIN_ID`, `RPC`, `WALLET` and a future `DEADLINE_HEIGHT` for the test network:

```sh
pledged q liquidstaking params --node "$RPC"
pledged tx liquidstaking stake 1000000uluna 950000 "$DEADLINE_HEIGHT" \
    --from "$WALLET" --chain-id "$CHAIN_ID" --node "$RPC" --gas auto
```

The signed transaction above deposits one LUNA and requires at least 950,000 receipt base units. The module delegates the deposit, mints native `uxluna` and sends it to the signer. Each display xLUNA is 1,000,000 base units. The first deposit uses a one-to-one rate. Later deposits use the current bonded value and collected bond rewards. A missed deadline or insufficient share output leaves balances and delegation unchanged. Shares can be transferred. Redemption is still under development, so use test funds.

The scheduled upgrade fixture above enables deposits by governance, broadcasts a signed stake, checks bank supply and the underlying delegation, then restarts the daemon and reads the persisted state. Run the keeper and module checks separately with:

```sh
GOTOOLCHAIN="go$(cat .go-version)" GOWORK=off go test -mod=readonly ./x/liquidstaking -count=1
```
