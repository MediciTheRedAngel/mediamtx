-- Stream keys created by POST /v1/streams.
-- IF NOT EXISTS: databases created before the migration system already have this table.
CREATE TABLE IF NOT EXISTS streams (
	id         text        PRIMARY KEY,
	name       text        NOT NULL,
	stream_key text        NOT NULL UNIQUE,
	created_at timestamptz NOT NULL DEFAULT now(),
	revoked_at timestamptz
);
