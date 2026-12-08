# Pledge v3 hybrid consensus

Pledge v3 pairs each validator’s Ed25519 consensus key with an independent ML-DSA-65 key. Both sign the same canonical proposals, prevotes and precommits starting at the published activation height. The chain keeps the original Ed25519 validator addresses, voting powers and signature field. Each enrolled operator controls both secrets. Full nodes and light clients need only the public checkpoint and its trusted SHA-256.

## Build

From a clean v3 checkout, run `make build` to obtain `build/pledged` and `build/pledge-hybrid`. The commands below use `./build/pledge-hybrid`. See the [build and install instructions](../readme.md) to install both programs under a chosen prefix.

This branch includes CometBFT v0.40.1 with the Pledge hybrid and large-genesis reference patches, plus the application from the v2.23 branch. The checkpoint preparation workflow currently supports a fixed validator committee with local FilePV signers.

## Enroll one local signer

Choose the chain ID and first paired-signature height as a group. For a scheduled v3.0 upgrade at height H, the paired-signature height is **H+1**. Create one portable public registration per validator before voting on the plan. Run enrollment with the signer stopped or against a securely held offline copy with the same secrets. An operator using an offline copy must subsequently install the same companion key and references on its signer.

```sh
./build/pledge-hybrid enroll -chain-id "$CHAIN_ID" -height "$ACTIVATION_HEIGHT" \
  -config "$NODE_HOME/config" -out my-registration.json
```

On first use the tool reads the existing Ed25519 FilePV key and generates a separate random ML-DSA-65 key at `config/priv_validator_mldsa65.json`. It writes a descriptor at `config/priv_validator_key_refs.json` with paths to both key files. It can also use an existing descriptor that points to two separately mounted secret files. Repeated enrollment uses the existing pair and refuses to replace a missing key named in an existing descriptor. Retain the original private validator state file across the upgrade. Share only the public registration. Keep the signer files in operator custody and back up both keys.

## Assemble and approve the public checkpoint

Collect the expected validator registrations and confirm their primary public keys and voting power against the intended validator set. Assembly verifies the dual authorization proofs, rejects duplicate or conflicting bindings, and sorts the registrations by primary key so input order does not affect the digest.

```sh
./build/pledge-hybrid assemble -chain-id "$CHAIN_ID" -height "$ACTIVATION_HEIGHT" \
  -out hybrid-checkpoint.json registrations/*.json
```

Distribute the resulting checkpoint file. Publish its SHA-256 through the network’s trusted upgrade process. For a scheduled transition, put that digest in the JSON string `info` of the `v3.0` software upgrade plan. For example, generate the plan metadata with:

```sh
jq -cn --arg digest "$CHECKPOINT_SHA256" '{hybrid_checkpoint_sha256:$digest}'
```

The v3.0 upgrade handler checks the configured digest and activation height against that approved plan before running module migrations. A fresh v3 genesis uses its separately published checkpoint directly.

## Configure and start

Install the original checkpoint bytes as `$NODE_HOME/config/hybrid-checkpoint.json` on every v3 node. Set the following top-level field in `config/config.toml` to the approved lowercase 64-digit digest. Place it before the first TOML section. Validators also set the key reference path:

```toml
hybrid_checkpoint_sha256 = "<approved SHA-256>"
priv_validator_key_file = "config/priv_validator_key_refs.json"
```

Full nodes use the checkpoint and their normal non-voting configuration. Keep the original signer home and H/R/S state when replacing a v2.23 binary after its scheduled halt. Start the v3 daemon with the same home. Before activation, blocks retain Ed25519-only voting. At activation, consensus requires more than two-thirds of voting power to provide both signatures. Let only one process use each signer identity.

On startup the daemon checks the checkpoint digest, the chain ID and the registration proofs. It stores the digest alongside the existing chain state and rejects attempts to repin that state on restart. A patched standalone light verifier must call `types.LoadHybridCheckpoint` before verifying headers. The patched Comet light proxy reads the same config and checkpoint. Legacy clients can verify the classical signatures but cannot attest to the ML-DSA quorum.

## Local verification

Run the enrollment tests and the Pledge application smoke tests with disposable local homes:

```sh
go test -mod=readonly ./cmd/pledge-hybrid
scripts/test-hybrid-node build/pledged build/pledge-hybrid
scripts/test-hybrid-node build/pledged build/pledge-hybrid --baseline /path/to/v2.23/pledged
```

Run the seven-validator consensus test from the same checkout:

```sh
scripts/test-hybrid-quorum
```

The runner builds stock CometBFT v0.40.1, the patched engine from this checkout and the public `pledge-hybrid` tool. It enrolls seven fresh local FilePV pairs and runs the persistent key-value app on loopback. With four paired voters and one stock voter online, the patched nodes must stop at activation. A fifth paired voter must finalize the next block. After all seven catch up, the test restarts one node, verifies their common block hash, and feeds the stored activation headers to both the patched light verifier and stock v0.38.21. Removing one companion signature must fail patched verification while preserving legacy verification. Temporary homes and keys are removed when the runner exits. Use `--activation-height 5` to exercise another boundary.

The fresh application test finalized its first paired commit at height 4 and retained it after restart at height 6. The upgrade test voted a `v3.0` governance plan on a v2.23 single-validator Pledge chain. The v3 daemon recorded the upgrade at height 35, finalized a dual-signed block at height 36, and restarted to height 38 with that commit and its bank balances intact. The standalone seven-validator Comet engine also verified the activation quorum and compatibility with a stock Ed25519 light client. The seven-validator Pledge application upgrade, remote signing, validator rotation and independent cryptographic review remain open.
