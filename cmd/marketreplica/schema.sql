CREATE TABLE IF NOT EXISTS replica (
	only_one  boolean PRIMARY KEY DEFAULT true CHECK (only_one),
	version   integer NOT NULL,
	chain_id  text NOT NULL,
	market    text NOT NULL,
	topic     text NOT NULL
);
-- A subscription's row is locked while its cursor advances.
CREATE TABLE IF NOT EXISTS subscriptions (
	name       text PRIMARY KEY,
	cursor     bigint NOT NULL DEFAULT 0,
	batch      bigint NOT NULL DEFAULT 0,
	digest     bytea,
	height     bigint NOT NULL DEFAULT 0,
	unix_time  bigint NOT NULL DEFAULT 0,
	head       bigint NOT NULL DEFAULT 0,
	contact_at timestamptz,
	stopped    text NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS entries (
	sequence  bigint PRIMARY KEY,
	digest    bytea NOT NULL,
	payload   bytea NOT NULL,
	height    bigint NOT NULL,
	unix_time bigint NOT NULL
);
CREATE TABLE IF NOT EXISTS orders (
	order_id  text PRIMARY KEY,
	side      smallint NOT NULL,
	price     numeric(20) NOT NULL,
	quantity  numeric(20) NOT NULL,
	remaining numeric(20) NOT NULL,
	priority  numeric(20) NOT NULL,
	state     text NOT NULL,
	reason    text NOT NULL DEFAULT '',
	sequence  bigint NOT NULL
);
CREATE INDEX IF NOT EXISTS open_orders ON orders (side, price, priority) WHERE state = 'open';
CREATE TABLE IF NOT EXISTS fills (
	fill_id       text PRIMARY KEY,
	sequence      bigint NOT NULL UNIQUE,
	price         numeric(20) NOT NULL,
	quantity      numeric(20) NOT NULL,
	buy_order_id  text NOT NULL,
	sell_order_id text NOT NULL,
	height        bigint NOT NULL,
	unix_time     bigint NOT NULL
);
CREATE INDEX IF NOT EXISTS fills_by_time ON fills (unix_time, sequence);
CREATE INDEX IF NOT EXISTS fills_by_buyer ON fills (buy_order_id, sequence);
CREATE INDEX IF NOT EXISTS fills_by_seller ON fills (sell_order_id, sequence);
-- A gap is history that this replica skipped, both ends included.
CREATE TABLE IF NOT EXISTS gaps (
	last       bigint PRIMARY KEY,
	first      bigint NOT NULL,
	from_time  bigint NOT NULL,
	until_time bigint NOT NULL
);
CREATE TABLE IF NOT EXISTS anchors (
	sequence bigint PRIMARY KEY,
	snapshot bytea NOT NULL
);
CREATE TABLE IF NOT EXISTS checkpoints (
	batch  bigint PRIMARY KEY,
	digest bytea NOT NULL
);
CREATE TABLE IF NOT EXISTS sequenced (
	position   bigint PRIMARY KEY,
	batch      bigint NOT NULL,
	epoch      bigint NOT NULL,
	request_id bytea NOT NULL,
	order_id   text NOT NULL,
	kind       smallint NOT NULL
);
CREATE INDEX IF NOT EXISTS sequenced_by_order ON sequenced (order_id, position);
