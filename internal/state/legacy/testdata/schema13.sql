-- Schema 13 exactly as created by the pre-removal store.Open migrations.
PRAGMA foreign_keys=1;
-- table drafts on drafts
CREATE TABLE drafts(
			id TEXT PRIMARY KEY,
			owner TEXT,
			repo TEXT,
			number INTEGER,
			head_sha TEXT,
			status TEXT NOT NULL,
			posting INTEGER NOT NULL DEFAULT 0,
			posting_at INTEGER,
			created_at INTEGER NOT NULL,
			data TEXT NOT NULL
		, posting_token TEXT);
-- index drafts_owner_repo_number on drafts
CREATE INDEX drafts_owner_repo_number ON drafts(owner, repo, number);
-- table jobs on jobs
CREATE TABLE jobs(
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			repo TEXT NOT NULL,
			number INTEGER NOT NULL,
			head_sha TEXT,
			status TEXT NOT NULL,
			stage TEXT,
			attempts INTEGER NOT NULL DEFAULT 0,
			not_before INTEGER,
			cancel_requested INTEGER NOT NULL DEFAULT 0,
			pid INTEGER,
			heartbeat_at INTEGER,
			model TEXT,
			model_source TEXT,
			error TEXT,
			draft_id TEXT,
			log_dir TEXT,
			created_at INTEGER NOT NULL,
			started_at INTEGER,
			finished_at INTEGER
		, request TEXT, publish_status TEXT NOT NULL DEFAULT 'none', publish_error TEXT NOT NULL DEFAULT '', publish_warnings TEXT NOT NULL DEFAULT '[]', stage_changed_at INTEGER, usage_uncached_input INTEGER NOT NULL DEFAULT 0, usage_cache_read INTEGER NOT NULL DEFAULT 0, usage_cache_write INTEGER NOT NULL DEFAULT 0, usage_output INTEGER NOT NULL DEFAULT 0, usage_reasoning INTEGER NOT NULL DEFAULT 0, usage_recorded INTEGER NOT NULL DEFAULT 0, perf_subprocs INTEGER NOT NULL DEFAULT 0, perf_subproc_cpu_ms INTEGER NOT NULL DEFAULT 0, perf_peak_subprocs INTEGER NOT NULL DEFAULT 0, perf_tool_calls INTEGER NOT NULL DEFAULT 0, perf_tool_ms INTEGER NOT NULL DEFAULT 0, perf_samples INTEGER NOT NULL DEFAULT 0, perf_sys_cpu_sum REAL NOT NULL DEFAULT 0, perf_sys_cpu_peak REAL NOT NULL DEFAULT 0, perf_margo_cpu_peak REAL NOT NULL DEFAULT 0, perf_recorded INTEGER NOT NULL DEFAULT 0);
-- table sqlite_sequence is omitted: SQLite creates it automatically for AUTOINCREMENT.
-- table pulls on pulls
CREATE TABLE pulls(
			repo TEXT NOT NULL,
			number INTEGER NOT NULL,
			title TEXT,
			author TEXT,
			author_association TEXT,
			html_url TEXT,
			head_sha TEXT,
			head_seen_at INTEGER,
			draft INTEGER,
			tracked INTEGER NOT NULL DEFAULT 0,
			eligible INTEGER NOT NULL DEFAULT 0,
			state TEXT NOT NULL,
			updated_at INTEGER,
			PRIMARY KEY(repo, number)
		);
-- table etags on etags
CREATE TABLE etags(repo TEXT PRIMARY KEY, cache TEXT NOT NULL);
-- table service_state on service_state
CREATE TABLE service_state(key TEXT PRIMARY KEY, value TEXT NOT NULL);
-- index jobs_queued_service on jobs
CREATE UNIQUE INDEX jobs_queued_service ON jobs(repo, number) WHERE kind != 'direct' AND status = 'queued';
-- table pr_findings on pr_findings
CREATE TABLE pr_findings(
		repo TEXT NOT NULL,
		number INTEGER NOT NULL,
		finding_id TEXT NOT NULL,
		finding TEXT NOT NULL,
		status TEXT NOT NULL,
		comment_id INTEGER,
		posted_draft_id TEXT,
		last_checked_head TEXT,
		updated_at INTEGER NOT NULL, last_review_id INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(repo, number, finding_id)
	);
-- index drafts_lookup_status on drafts
CREATE INDEX drafts_lookup_status ON drafts(owner, repo, number, status, created_at DESC);
-- index jobs_repo_number_head_status on jobs
CREATE INDEX jobs_repo_number_head_status ON jobs(repo, number, head_sha, status);
-- index jobs_status_kind_not_before_id on jobs
CREATE INDEX jobs_status_kind_not_before_id ON jobs(status, kind, not_before, id);
-- index jobs_kind_started_at on jobs
CREATE INDEX jobs_kind_started_at ON jobs(kind, started_at) WHERE started_at IS NOT NULL;
-- index jobs_direct_running_heartbeat on jobs
CREATE INDEX jobs_direct_running_heartbeat ON jobs(status, kind, heartbeat_at) WHERE kind = 'direct' AND status = 'running';
-- index pulls_tracked_state_repo_number on pulls
CREATE INDEX pulls_tracked_state_repo_number ON pulls(tracked, state, repo, number);
-- index pulls_state_repo_number on pulls
CREATE INDEX pulls_state_repo_number ON pulls(state, repo, number);
-- index drafts_created_at_id on drafts
CREATE INDEX drafts_created_at_id ON drafts(created_at DESC, id ASC);
-- trigger jobs_version_ai on jobs
CREATE TRIGGER jobs_version_ai AFTER INSERT ON jobs BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'jobs_version';
		END;
-- trigger jobs_version_au on jobs
CREATE TRIGGER jobs_version_au AFTER UPDATE ON jobs BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'jobs_version';
		END;
-- trigger jobs_version_ad on jobs
CREATE TRIGGER jobs_version_ad AFTER DELETE ON jobs BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'jobs_version';
		END;
-- trigger pulls_version_ai on pulls
CREATE TRIGGER pulls_version_ai AFTER INSERT ON pulls BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'pulls_version';
		END;
-- trigger pulls_version_au on pulls
CREATE TRIGGER pulls_version_au AFTER UPDATE ON pulls BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'pulls_version';
		END;
-- trigger pulls_version_ad on pulls
CREATE TRIGGER pulls_version_ad AFTER DELETE ON pulls BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'pulls_version';
		END;
-- trigger drafts_version_ai on drafts
CREATE TRIGGER drafts_version_ai AFTER INSERT ON drafts BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'drafts_version';
		END;
-- trigger drafts_version_au on drafts
CREATE TRIGGER drafts_version_au AFTER UPDATE ON drafts BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'drafts_version';
		END;
-- trigger drafts_version_ad on drafts
CREATE TRIGGER drafts_version_ad AFTER DELETE ON drafts BEGIN
			UPDATE service_state SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'drafts_version';
		END;
-- table watch_attempts on watch_attempts
CREATE TABLE watch_attempts(id INTEGER PRIMARY KEY, job_id INTEGER NOT NULL, started_at INTEGER NOT NULL);
-- index watch_attempts_started on watch_attempts
CREATE INDEX watch_attempts_started ON watch_attempts(started_at);
CREATE TABLE schema_version(version INTEGER NOT NULL);
INSERT INTO schema_version(version) VALUES (13);
-- store.Open left PRAGMA user_version at 0 (no user_version row is used; schema_version is authoritative).
