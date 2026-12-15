# Security policy

Report vulnerabilities privately through GitHub's "Report a vulnerability" (Security tab), not in public issues.
You will get an answer within 7 days. This is an experimental project without a support SLA; only the latest
release is fixed.

Design rules the product keeps (docs/design.md §9):
- read-only toward the observed system: sources only issue read queries (Prometheus `GET /api/v1/query`); the only
  write is a branch + pull request in a configured repository, and remedy never merges;
- logs, alert labels, metrics and incident bundles are untrusted input: instruction-like text is stripped before
  prompts, and model output is checked fact by fact before it counts;
- evidence keeps aggregates and short excerpts only — never keys, tokens or raw records; regression fixtures are
  checked for residual secrets before they are written;
- incident data goes to a cloud model only with an explicit `cloud_ok: true` (escalation), never by default;
- lab-only switches (`gate.lab_bypass`, verify window overrides, `horizontal_scan.open_prs`) are refused unless the
  config says `lab: true`; `gate.lab_bypass` and the verify window overrides also need `data_class: synthetic`.

In scope: anything that lets observed data steer remedy into writing outside the configured repositories, leaking
credentials or data, or bypassing the accuracy gate on a non-lab config.
