-- In-flight state of remedy-platform (design §7.2). Experience goes to the ledger (git), not here.
CREATE TABLE incidents (
    id          TEXT PRIMARY KEY,
    fingerprint TEXT NOT NULL,
    state       TEXT NOT NULL,
    data        TEXT NOT NULL,          -- port.Incident as JSON
    created_at  TEXT NOT NULL,          -- RFC3339Nano UTC
    updated_at  TEXT NOT NULL
);
CREATE INDEX incidents_fingerprint ON incidents (fingerprint, state);
CREATE INDEX incidents_state ON incidents (state);

-- One row per PR the platform opened (rate limit: PRs per target repo per 24h).
CREATE TABLE prs (
    repo       TEXT NOT NULL,
    pr_id      TEXT NOT NULL,
    incident   TEXT NOT NULL,
    proposal   TEXT NOT NULL,
    opened_at  TEXT NOT NULL,
    PRIMARY KEY (repo, pr_id, incident)
);
CREATE INDEX prs_repo_opened ON prs (repo, opened_at);

-- Rejection memory (design §6.2): proposal id → reason + evidence values at rejection time.
CREATE TABLE rejections (
    proposal_id TEXT PRIMARY KEY,
    reason      TEXT NOT NULL,
    evidence    TEXT NOT NULL,          -- []contract.Evidence as JSON
    at          TEXT NOT NULL
);
