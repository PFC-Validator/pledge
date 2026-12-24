# Pledge v2.24 RPC events

These changes affect the RPC server only. They come with the [v2.24 upgrade](core/v2.24-pledgeway.md), which adds modules to the chain. So a v2.24 node cannot run next to v2.23 validators before the upgrade height: it stops at the start with `new stores should be added using StoreUpgrades` and changes nothing. Keep RPC nodes on v2.23 until the chain upgrades, and replace their binary at the upgrade height like every other node.

## Turn on compression

Compact responses need no setting. To enable compression, set `websocket_compression = true` in the `[rpc]` section of `config/config.toml` and restart the node. Add the line if the file was made by v2.23. The default is false. Only clients that offer `permessage-deflate` negotiate compression. Monitor RPC CPU and bandwidth under load.

Compression and compact responses work independently. To revert compression, set the option to false and restart.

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
