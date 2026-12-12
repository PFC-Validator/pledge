# Pledge v2.24 RPC events

A v2.24 non-validating node can follow validators running the same v2.23 application. These changes affect the RPC server only. They require no new upgrade height, validator rollout, store migration or reindex. A network still running the v2.22.1 application needs its existing software until it completes the v2.23 upgrade.

## Deploy on one RPC node

1. Build from a clean v2.24 checkout. Run `make network-daemon` for `build/terrad` or `make build` for `build/pledged`. Keep the matching `build/lib` directory with the binary. Verify the version is `v2.24.0-dev`.
2. Stop the existing v2.23 RPC process and replace its executable using the same daemon name, home, genesis and peers. Keep its previous binary for rollback. A fresh full node should use its own node and signing keys.
3. To enable compression, set `websocket_compression = true` in the existing `[rpc]` section of `config/config.toml` before restarting. The default is false. Only clients that offer `permessage-deflate` negotiate compression. Monitor RPC CPU and bandwidth under load.
4. Start the node. Check `/status` for the expected chain ID, zero voting power and completed sync. Compare `/block?height=H` and `/block_results?height=H` with a known v2.23 peer at a common recent height. The block IDs and application hashes should agree.

Compression and compact responses work independently. To revert compression, set the option to false and restart. To revert the RPC changes, stop the service and restore the matching v2.23 executable and configuration.

## Subscribe over /websocket

Send a named JSON-RPC request. Replace the example recipient with the address to follow.

```json
{"jsonrpc":"2.0","id":1,"method":"subscribe","params":{"query":"tm.event='Tx' AND transfer.recipient='terra1example'","slim":true}}
```

The first result acknowledges the subscription with `{}`. Each subsequent result uses the same request ID. Heights are decimal strings. The `events` array preserves the original event and attribute order, including repeated keys. Empty arrays are omitted.

| Required selector | Compact result |
| --- | --- |
| `tm.event='Tx'` | Height, transaction hash, index and execution code under `tx`, and matching transaction events |
| `tm.event='NewBlockEvents'` | Height and matching block events |
| `tm.event='NewBlock'` | Height, time and matching block events |
| `tm.event='NewBlockHeader'` | Height and time only |

For a lightweight block clock, send the following request.

```json
{"jsonrpc":"2.0","id":2,"method":"subscribe","params":{"query":"tm.event='NewBlockHeader'","slim":true}}
```

A sample notification looks like this.

```json
{"jsonrpc":"2.0","id":2,"result":{"height":"42","time":"2026-12-12T12:00:00Z"}}
```

Use the existing CometBFT query syntax with one supported `tm.event` equality. In compact mode, all attribute conditions joined by `AND` must match the same event. For example, if Alice receives 2 and Bob receives 7, a filter for Alice receiving 7 emits nothing. The `tx.height` and `tx.hash` conditions apply to the transaction as a whole. Block events and transaction events use separate subscriptions.

To unsubscribe, pass the same query to `unsubscribe`. The query identifies the subscription, so use separate connections to receive both formats for an identical query. Positional requests, omitted `slim` and `slim: false` retain the normal CometBFT response. Older peers may ignore `slim` and return the full response. Clients using a mixed RPC pool should handle both formats.

This release covers live subscriptions. Historical `tx_search` and `block_search` behavior is unchanged.
