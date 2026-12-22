package db

import (
	"context"
	"database/sql"
	"fmt"
)

// migration is one expand-only schema step. Steps only add tables, columns,
// and indexes, so a still-running older container keeps working during a
// rolling deploy. Each step runs in its own transaction.
type migration struct {
	version int
	name    string
	sql     string
}

var migrations = []migration{
	{1, "initial_schema", schemaV1},
	{2, "gal_cache", schemaV2},
	{3, "user_tutorial", schemaV3},
	{4, "gal_country", schemaV4},
	{5, "integrations", schemaV5},
	{6, "integration_thread_links", schemaV6},
}

// latestVersion is the newest schema this binary understands.
func latestVersion() int { return migrations[len(migrations)-1].version }

const schemaMigrationsDDL = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version    INTEGER PRIMARY KEY,
	name       TEXT    NOT NULL,
	applied_at INTEGER NOT NULL
) STRICT`

// workflow_versions carries UNIQUE(user_id, id) so child tables can use a
// composite foreign key: a route, intent, or decision can only reference a
// version owned by the same user.
const schemaV1 = `
CREATE TABLE users (
	id              TEXT    PRIMARY KEY,
	okta_issuer     TEXT    NOT NULL,
	okta_sub        TEXT    NOT NULL,
	ad_immutable_id TEXT    NOT NULL UNIQUE,
	entra_oid       TEXT    UNIQUE,
	email           TEXT    NOT NULL DEFAULT '',
	display_name    TEXT    NOT NULL DEFAULT '',
	is_admin        INTEGER NOT NULL DEFAULT 0 CHECK (is_admin IN (0, 1)),
	in_rbac_group   INTEGER NOT NULL DEFAULT 0 CHECK (in_rbac_group IN (0, 1)),
	sorting_enabled INTEGER NOT NULL DEFAULT 0 CHECK (sorting_enabled IN (0, 1)),
	dry_run_only    INTEGER NOT NULL DEFAULT 1 CHECK (dry_run_only IN (0, 1)),
	enabled_at      INTEGER,
	created_at      INTEGER NOT NULL,
	updated_at      INTEGER NOT NULL,
	UNIQUE (okta_issuer, okta_sub)
) STRICT;

CREATE TABLE sessions (
	token_hash      BLOB    PRIMARY KEY,
	user_id         TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	last_touched_at INTEGER NOT NULL,
	expires_at      INTEGER NOT NULL,
	created_at      INTEGER NOT NULL
) STRICT;
CREATE INDEX sessions_user ON sessions(user_id);
CREATE INDEX sessions_expires ON sessions(expires_at);

CREATE TABLE workflow_drafts (
	user_id            TEXT    PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	draft_revision     INTEGER NOT NULL CHECK (draft_revision >= 1),
	ir_json            TEXT    NOT NULL,
	deck_json          TEXT,
	pending_coach_json TEXT,
	updated_at         INTEGER NOT NULL
) STRICT;

CREATE TABLE draft_history (
	id             INTEGER PRIMARY KEY,
	user_id        TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	draft_revision INTEGER NOT NULL,
	ir_json        TEXT    NOT NULL,
	summary        TEXT    NOT NULL DEFAULT '',
	created_at     INTEGER NOT NULL
) STRICT;
CREATE INDEX draft_history_user ON draft_history(user_id, id);

CREATE TABLE workflow_versions (
	id           INTEGER PRIMARY KEY,
	user_id      TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	version_num  INTEGER NOT NULL,
	ir_version   INTEGER NOT NULL,
	ir_json      TEXT    NOT NULL,
	is_active    INTEGER NOT NULL DEFAULT 0 CHECK (is_active IN (0, 1)),
	published_at INTEGER NOT NULL,
	UNIQUE (user_id, version_num),
	UNIQUE (user_id, id)
) STRICT;
CREATE UNIQUE INDEX workflow_versions_one_active ON workflow_versions(user_id) WHERE is_active = 1;

CREATE TABLE folder_cache (
	user_id                TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	path                   TEXT    NOT NULL,
	folder_id              TEXT    NOT NULL,
	parent_id              TEXT    NOT NULL DEFAULT '',
	is_under_deleted_items INTEGER NOT NULL DEFAULT 0 CHECK (is_under_deleted_items IN (0, 1)),
	item_count             INTEGER NOT NULL DEFAULT 0,
	updated_at             INTEGER NOT NULL,
	PRIMARY KEY (user_id, path)
) STRICT;

CREATE TABLE folder_deltas (
	user_id            TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	folder_id          TEXT    NOT NULL,
	delta_link         TEXT    NOT NULL,
	select_fingerprint TEXT    NOT NULL,
	updated_at         INTEGER NOT NULL,
	PRIMARY KEY (user_id, folder_id)
) STRICT;

CREATE TABLE graph_subscriptions (
	id                TEXT    PRIMARY KEY,
	user_id           TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	folder_id         TEXT    NOT NULL,
	client_state_hash BLOB    NOT NULL,
	expires_at        INTEGER NOT NULL,
	status            TEXT    NOT NULL,
	updated_at        INTEGER NOT NULL
) STRICT;
CREATE INDEX graph_subscriptions_user ON graph_subscriptions(user_id);

CREATE TABLE conversation_routes (
	user_id             TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	conversation_id     TEXT    NOT NULL,
	workflow_version_id INTEGER NOT NULL,
	origin_node_id      TEXT    NOT NULL,
	destination_folder  TEXT    NOT NULL,
	updated_at          INTEGER NOT NULL,
	PRIMARY KEY (user_id, conversation_id),
	FOREIGN KEY (user_id, workflow_version_id) REFERENCES workflow_versions(user_id, id) ON DELETE CASCADE
) STRICT;

CREATE TABLE execution_intents (
	user_id              TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	immutable_msg_id     TEXT    NOT NULL,
	workflow_version_id  INTEGER NOT NULL,
	internet_message_id  TEXT    NOT NULL DEFAULT '',
	received_at          INTEGER,
	planned_effects_json TEXT    NOT NULL,
	applied_effects_json TEXT    NOT NULL DEFAULT '{}',
	pre_action_json      TEXT    NOT NULL DEFAULT '{}',
	status               TEXT    NOT NULL CHECK (status IN ('planned', 'moving', 'patching', 'done', 'outcome_unknown')),
	updated_at           INTEGER NOT NULL,
	UNIQUE (user_id, immutable_msg_id, workflow_version_id),
	FOREIGN KEY (user_id, workflow_version_id) REFERENCES workflow_versions(user_id, id) ON DELETE CASCADE
) STRICT;
CREATE INDEX execution_intents_open ON execution_intents(user_id) WHERE status IN ('planned', 'moving', 'patching');
CREATE INDEX execution_intents_updated ON execution_intents(updated_at);

CREATE TABLE decisions (
	id                     INTEGER PRIMARY KEY,
	user_id                TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	immutable_msg_id       TEXT    NOT NULL,
	final_immutable_msg_id TEXT    NOT NULL DEFAULT '',
	internet_message_id    TEXT    NOT NULL DEFAULT '',
	conversation_id        TEXT    NOT NULL DEFAULT '',
	workflow_version_id    INTEGER,
	sender                 TEXT    NOT NULL DEFAULT '',
	subject                TEXT    NOT NULL DEFAULT '',
	received_at            INTEGER,
	trace_json             TEXT    NOT NULL DEFAULT '{}',
	destination_folder     TEXT    NOT NULL DEFAULT '',
	pre_action_json        TEXT    NOT NULL DEFAULT '{}',
	decider_provider       TEXT    NOT NULL DEFAULT '',
	decider_model          TEXT    NOT NULL DEFAULT '',
	input_tokens           INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
	output_tokens          INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
	dry_run                INTEGER NOT NULL DEFAULT 0 CHECK (dry_run IN (0, 1)),
	source                 TEXT    NOT NULL DEFAULT '',
	restored_at            INTEGER,
	decided_at             INTEGER NOT NULL,
	FOREIGN KEY (user_id, workflow_version_id) REFERENCES workflow_versions(user_id, id) ON DELETE CASCADE
) STRICT;
CREATE INDEX decisions_user_decided ON decisions(user_id, decided_at);
CREATE INDEX decisions_decided ON decisions(decided_at);
CREATE INDEX decisions_user_final_msg ON decisions(user_id, final_immutable_msg_id);

CREATE TABLE failures (
	user_id          TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	scope            TEXT    NOT NULL,
	immutable_msg_id TEXT    NOT NULL,
	kind             TEXT    NOT NULL CHECK (kind IN ('poison', 'deferred')),
	attempts         INTEGER NOT NULL DEFAULT 1,
	last_error       TEXT    NOT NULL DEFAULT '',
	next_retry_at    INTEGER,
	created_at       INTEGER NOT NULL,
	updated_at       INTEGER NOT NULL,
	PRIMARY KEY (user_id, scope, immutable_msg_id)
) STRICT;
CREATE INDEX failures_due ON failures(kind, next_retry_at);
CREATE INDEX failures_updated ON failures(updated_at);

CREATE TABLE runner_leases (
	lease_key  TEXT    PRIMARY KEY,
	owner_id   TEXT    NOT NULL,
	expires_at INTEGER NOT NULL
) STRICT;
`

const schemaV2 = `
CREATE TABLE gal_users (
	entra_oid    TEXT PRIMARY KEY,
	email        TEXT NOT NULL UNIQUE,
	display_name TEXT NOT NULL,
	department   TEXT NOT NULL DEFAULT '',
	job_title    TEXT NOT NULL DEFAULT '',
	updated_at   TEXT NOT NULL
) STRICT;
CREATE INDEX gal_users_dept ON gal_users(department);

CREATE TABLE gal_groups (
	entra_id     TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	mail         TEXT NOT NULL DEFAULT '',
	member_count INTEGER NOT NULL DEFAULT 0,
	updated_at   TEXT NOT NULL
) STRICT;

CREATE TABLE gal_group_members (
	group_id   TEXT NOT NULL REFERENCES gal_groups(entra_id) ON DELETE CASCADE,
	user_email TEXT NOT NULL,
	PRIMARY KEY (group_id, user_email)
) STRICT;
CREATE INDEX gal_group_members_email ON gal_group_members(user_email);

ALTER TABLE workflow_drafts ADD COLUMN assistant_state_json TEXT NOT NULL DEFAULT '';
`

const schemaV3 = `
ALTER TABLE users ADD COLUMN tutorial_seen_at TEXT NOT NULL DEFAULT '';
`

const schemaV4 = `
ALTER TABLE gal_users ADD COLUMN country TEXT NOT NULL DEFAULT '';
`

const schemaV5 = `
CREATE UNIQUE INDEX decisions_user_id ON decisions(user_id, id);

CREATE TABLE integration_connections (
	id                 TEXT    PRIMARY KEY,
	user_id            TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	provider           TEXT    NOT NULL,
	name               TEXT    NOT NULL,
	config_json        TEXT    NOT NULL DEFAULT '{}',
	secrets_ciphertext BLOB    NOT NULL,
	status             TEXT    NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'paused', 'deleted')),
	consecutive_errors INTEGER NOT NULL DEFAULT 0,
	last_error         TEXT    NOT NULL DEFAULT '',
	created_at         INTEGER NOT NULL,
	updated_at         INTEGER NOT NULL,
	UNIQUE (user_id, id)
) STRICT;
CREATE INDEX integration_connections_user ON integration_connections(user_id);

CREATE TABLE integration_deliveries (
	id                  TEXT    PRIMARY KEY,
	user_id             TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	decision_id         INTEGER NOT NULL,
	immutable_msg_id    TEXT    NOT NULL,
	workflow_version_id INTEGER NOT NULL,
	node_id             TEXT    NOT NULL,
	connection_id       TEXT    NOT NULL,
	payload_ciphertext  BLOB    NOT NULL,
	status              TEXT    NOT NULL CHECK (status IN ('pending', 'sending', 'delivered', 'failed')),
	attempts            INTEGER NOT NULL DEFAULT 0,
	next_attempt_at     INTEGER NOT NULL,
	last_attempted_at   INTEGER NOT NULL DEFAULT 0,
	ever_claimed        INTEGER NOT NULL DEFAULT 0 CHECK (ever_claimed IN (0, 1)),
	last_error          TEXT    NOT NULL DEFAULT '',
	external_url        TEXT    NOT NULL DEFAULT '',
	created_at          INTEGER NOT NULL,
	updated_at          INTEGER NOT NULL,
	UNIQUE (user_id, immutable_msg_id, workflow_version_id, node_id),
	FOREIGN KEY (user_id, decision_id) REFERENCES decisions(user_id, id) ON DELETE CASCADE,
	FOREIGN KEY (user_id, workflow_version_id) REFERENCES workflow_versions(user_id, id) ON DELETE CASCADE,
	FOREIGN KEY (user_id, connection_id) REFERENCES integration_connections(user_id, id)
) STRICT;
CREATE INDEX integration_deliveries_due ON integration_deliveries(status, next_attempt_at);
CREATE INDEX integration_deliveries_user_decision ON integration_deliveries(user_id, decision_id);
CREATE INDEX integration_deliveries_user_created ON integration_deliveries(user_id, created_at);
CREATE INDEX integration_deliveries_user_attempted ON integration_deliveries(user_id, last_attempted_at);
CREATE INDEX integration_deliveries_created ON integration_deliveries(created_at);
`

const schemaV6 = `
ALTER TABLE integration_deliveries ADD COLUMN conversation_id TEXT NOT NULL DEFAULT '';
ALTER TABLE integration_deliveries ADD COLUMN delivery_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE integration_deliveries ADD COLUMN target_issue_key TEXT NOT NULL DEFAULT '';

CREATE INDEX integration_deliveries_conv_idx
	ON integration_deliveries(user_id, connection_id, conversation_id)
	WHERE conversation_id != '' AND status IN ('pending', 'sending');

CREATE INDEX integration_deliveries_comment_rate_idx
	ON integration_deliveries(user_id, connection_id, target_issue_key, updated_at)
	WHERE delivery_kind = 'comment' AND status = 'delivered';

CREATE TABLE integration_thread_links (
	user_id              TEXT    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	conversation_id      TEXT    NOT NULL,
	connection_id        TEXT    NOT NULL,
	project_key          TEXT    NOT NULL,
	origin_node_id       TEXT    NOT NULL,
	origin               TEXT    NOT NULL,
	issue_key            TEXT    NOT NULL,
	is_jsm               INTEGER NOT NULL DEFAULT 0 CHECK (is_jsm IN (0, 1)),
	root_internet_msg_id TEXT    NOT NULL DEFAULT '',
	last_internet_msg_id TEXT    NOT NULL DEFAULT '',
	updated_at           INTEGER NOT NULL,
	PRIMARY KEY (user_id, conversation_id, connection_id, project_key, origin_node_id),
	FOREIGN KEY (user_id, connection_id) REFERENCES integration_connections(user_id, id) ON DELETE CASCADE
) STRICT;
CREATE INDEX integration_thread_links_updated_idx ON integration_thread_links(updated_at);
`

// migrate applies pending migrations and refuses a schema newer than this
// binary knows (a rollback onto a database a newer release already
// expanded must be a deliberate restore, not a silent downgrade).
func (d *DB) migrate(ctx context.Context) error {
	if _, err := d.exec(ctx, schemaMigrationsDDL); err != nil {
		return fmt.Errorf("db: create schema_migrations: %w", err)
	}
	current, err := d.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if current > latestVersion() {
		return fmt.Errorf("%w: database is at version %d, binary knows %d", ErrSchemaTooNew, current, latestVersion())
	}
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		err := d.withTx(ctx, func(tx *sql.Tx) error {
			// Another container may have applied it while we waited for the lock.
			var applied int
			err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, m.version).Scan(&applied)
			if err != nil || applied > 0 {
				return err
			}
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
				m.version, m.name, d.now().UnixMilli())
			return err
		})
		if err != nil {
			return fmt.Errorf("db: migration %d %s: %w", m.version, m.name, err)
		}
	}
	return nil
}

// SchemaVersion returns the highest applied migration version (0 if none).
func (d *DB) SchemaVersion(ctx context.Context) (int, error) {
	var v sql.NullInt64
	if err := d.sql.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, fmt.Errorf("db: read schema version: %w", err)
	}
	return int(v.Int64), nil
}
