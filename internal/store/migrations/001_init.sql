-- All timestamps are unix milliseconds.

CREATE TABLE devices (
    serial          TEXT PRIMARY KEY,
    label           TEXT NOT NULL DEFAULT '',
    model           TEXT NOT NULL DEFAULT '',
    android_release TEXT NOT NULL DEFAULT '',
    sdk_int         INTEGER NOT NULL DEFAULT 0,
    online          INTEGER NOT NULL DEFAULT 0,
    last_seen       INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE app_versions (
    id           INTEGER PRIMARY KEY,
    package      TEXT NOT NULL,
    browser_name TEXT NOT NULL,
    version_name TEXT NOT NULL,
    version_code INTEGER NOT NULL,
    min_sdk      INTEGER NOT NULL DEFAULT 0,
    path         TEXT NOT NULL,
    detected_at  INTEGER NOT NULL,
    UNIQUE (package, version_code)
);

CREATE TABLE chrome_map (
    package        TEXT NOT NULL,
    version_name   TEXT NOT NULL,
    version_code   INTEGER NOT NULL,
    chrome_version TEXT NOT NULL,
    source         TEXT NOT NULL,
    first_seen     INTEGER NOT NULL,
    UNIQUE (package, version_code)
);

CREATE TABLE runs (
    id             INTEGER PRIMARY KEY,
    batch_id       TEXT NOT NULL,
    app_version_id INTEGER NOT NULL REFERENCES app_versions(id),
    device_serial  TEXT NOT NULL REFERENCES devices(serial),
    trigger        TEXT NOT NULL,
    reason         TEXT NOT NULL DEFAULT '',
    reinstall      INTEGER NOT NULL DEFAULT 0,
    iteration      INTEGER NOT NULL DEFAULT 1,
    iterations     INTEGER NOT NULL DEFAULT 1,
    status         TEXT NOT NULL,
    detail         TEXT NOT NULL DEFAULT '',
    user_agent     TEXT NOT NULL DEFAULT '',
    chrome_version TEXT NOT NULL DEFAULT '',
    total          INTEGER NOT NULL DEFAULT 0,
    passed         INTEGER NOT NULL DEFAULT 0,
    failed         INTEGER NOT NULL DEFAULT 0,
    skipped        INTEGER NOT NULL DEFAULT 0,
    env            TEXT NOT NULL DEFAULT '',
    summary        TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    started_at     INTEGER NOT NULL DEFAULT 0,
    finished_at    INTEGER NOT NULL DEFAULT 0,
    last_event_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX runs_av_dev ON runs (app_version_id, device_serial);
CREATE INDEX runs_status ON runs (status);
CREATE INDEX runs_batch ON runs (batch_id);

CREATE TABLE run_events (
    id          INTEGER PRIMARY KEY,
    run_id      INTEGER NOT NULL REFERENCES runs(id),
    seq         INTEGER NOT NULL DEFAULT 0,
    type        TEXT NOT NULL,
    received_at INTEGER NOT NULL,
    payload     TEXT NOT NULL
);
CREATE INDEX run_events_run ON run_events (run_id);

CREATE TABLE test_results (
    id            INTEGER PRIMARY KEY,
    run_id        INTEGER NOT NULL REFERENCES runs(id),
    suite         TEXT NOT NULL,
    name          TEXT NOT NULL,
    status        TEXT NOT NULL,
    duration_ms   REAL NOT NULL DEFAULT 0,
    error_message TEXT NOT NULL DEFAULT '',
    error_stack   TEXT NOT NULL DEFAULT '',
    detail        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX test_results_run ON test_results (run_id);
CREATE INDEX test_results_name ON test_results (suite, name);

CREATE TABLE run_logs (
    id      INTEGER PRIMARY KEY,
    run_id  INTEGER NOT NULL REFERENCES runs(id),
    ts      INTEGER NOT NULL DEFAULT 0,
    level   TEXT NOT NULL,
    message TEXT NOT NULL,
    source  TEXT NOT NULL DEFAULT '',
    line    INTEGER NOT NULL DEFAULT 0,
    col     INTEGER NOT NULL DEFAULT 0,
    stack   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX run_logs_run ON run_logs (run_id);

CREATE TABLE crashes (
    id            INTEGER PRIMARY KEY,
    run_id        INTEGER REFERENCES runs(id),
    device_serial TEXT NOT NULL,
    process       TEXT NOT NULL,
    kind          TEXT NOT NULL,
    signal        TEXT NOT NULL DEFAULT '',
    detected_at   INTEGER NOT NULL,
    excerpt       TEXT NOT NULL
);
CREATE INDEX crashes_run ON crashes (run_id);

CREATE VIEW v_chrome_map AS
SELECT COALESCE(av.browser_name, cm.package) AS browser,
       cm.package, cm.version_name, cm.version_code, cm.chrome_version,
       cm.source, cm.first_seen
FROM chrome_map cm
LEFT JOIN app_versions av ON av.package = cm.package AND av.version_code = cm.version_code;
