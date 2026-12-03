# Contributing

Thanks for looking. remedy-platform is an experimental, single-maintainer project; issues and pull requests are
welcome, but please read this first.

- **Pull requests from outside contributors need approval** before CI runs and before anything is merged. Every
  change to `main` goes through a pull request with green checks (`test`, `lint`, `secret-scan`, `residue`); nobody
  pushes to `main` directly, the maintainer included.
- **Open an issue first** for anything larger than a small fix, especially changes to `internal/contract`,
  `internal/port` or `contracts/` (the versioned wire contracts are frozen within a major version).
- **Keep it generic.** No host names, addresses, paths, organization names, instance configs or incident data in
  this repository — they belong in the operator's private data repository. A CI check (`residue`) enforces this
  with a private pattern list.
- **Safety properties are not negotiable**: read-only toward observed systems, the only write is a branch + PR,
  never auto-merge, lab-only switches stay refused without `lab: true`, model output and observed data are untrusted.
- **Tests run offline**: `make test vet lint` must pass without network or cluster access. Anything that needs a
  cluster or a model is guarded by an environment variable and skipped otherwise. A new rule comes with cases in
  `testdata/cases/` (`remedy rule test`).
- Code comments and identifiers in English; user-facing text (reports, PR bodies, CLI output for reviewers) is
  currently Chinese.
- By contributing you agree that your contribution is licensed under Apache-2.0 (LICENSE). AI-assisted commits are
  fine; say so with a `Co-Authored-By:` trailer.
