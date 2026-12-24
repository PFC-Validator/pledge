# x/marketapps

A registry of the applications that use the shared markets, and the rules for
their users' orders. An application keeps its own state, contracts and funds.
This module holds no coins.

## Versions

The owner of a namespace publishes the app `namespace/name` in numbered versions.
A version never changes and names:

- its template and the hashes of its schemas
- its contracts, each with the code ID and checksum it must run
- the intent types that belong to it, in its own namespace
- the markets it may trade in, where `rfq` stands for quoted trades
- the denoms it may trade and the most that one intent can authorize
- its own fees

An intent type belongs to one version, so an open order keeps the rules it was
signed under after an upgrade. Retiring a version stops new intents only.

Until governance lists a version, it can trade only the denoms that the
parameters call fixtures. By default there are none.

## Checks

`Guard` wraps the order, quote and acceptance handlers of x/marketexecution.

| When | Checked |
| --- | --- |
| A new intent | The version is not retired, is listed or trades fixtures only, and its contracts run the declared code. Market, denoms, amount and app fees match the version. x/policy scope `<app>` allows `marketapps.open`. |
| A trade | x/policy allows `marketapps.trade`, and x/operationalrisk scope `service/<app>` has budget left. The charge is in the write that trades. |
| A cancelled or expired intent | Nothing. No app can keep a user's order open or its funds reserved. |

An app without an x/operationalrisk scope cannot open intents. If a trade is
refused, the batch goes on without that order.

## Fees

The community fee is set by governance through x/fees and is the same for an app's
users as for everyone. An app cannot lower, raise or take it. An app's own fees are
a share of the output of quoted trades. The user signs them in the acceptance, and
they must equal the version's. Orders in a batch have no app fee.

## What this does not show

- A listing says that governance decided something. It is no audit of the app.
- The code check covers the contracts that a version names, not what they call.
- The rules cover intents of the app's types. A user can trade in the same market
  with other types, and an app's contract can do whatever a contract can.
- The owner of a market is not asked whether an app may name it.
