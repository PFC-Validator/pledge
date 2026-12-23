# Two-chain transfer upgrade rehearsal

From this directory, set `PLEDGE_IBC_UPGRADE_TAG` to a local
`terramoneycore` tag containing the direct v2.23 handler. Use a disposable
Docker environment. The harness creates two single-validator chains, a
network, volumes, wallets and a relayer. Its Docker cleanup uses the test
name, so run only one instance of TestIBCUpgrade per Docker daemon.

```sh
PLEDGE_IBC_UPGRADE_TAG='<candidate-tag>' go test -mod=readonly -count=1 -timeout 12m -v -run '^TestIBCUpgrade$' .
```

Replace `<candidate-tag>` before running. Record the image IDs, source
revisions, platform, Docker API version and full test output with the
rehearsal. The chain factory starts both chains at
`ghcr.io/pfc-developer/heighliner/terra:v2.22.2`. It can pull that image
and Docker helper images. Preload `ghcr.io/cosmos/relayer:v2.5.2` and
the candidate locally. A run against RC7 is diagnostic only.

The test uses interchaintest v8.8.1 and the v8 transfer client helpers.
It submits and votes on the v2.23 plan on one side, holds the relayer
offline and checks 120,000 uluna escrowed both before and after the halt.
Only the upgrading chain changes images. The old peer keeps advancing.
The relayer must deliver 100,000 uluna and prove timeout of 20,000 uluna.
After restarting the relayer, another 30,000 uluna must arrive. The peer
then returns the full 130,000 vouchers through the original channel.
Every successful transfer must receive a success acknowledgement and the
final sender balance, escrow and voucher supply held by the recipient
must reconcile. The fixture uses zero gas prices for balance comparisons.

This covers ordinary unordered ICS-20 on synthetic chains. Retain separate
checks for deployed client heights and updates, active channel upgrades,
fee and payee state, packet forwarding, hooks, ICA, Wasm and any other
relayer versions in service. Record a failed or skipped run explicitly.
