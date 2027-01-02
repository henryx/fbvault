# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project overview

FBVault (Go module `fbvault`) is a Firebird backup tool inspired from [pgBackRest](https://pgbackrest.org/).

Treat the README sample as the source of truth for the API shape, and check with the user before diverging from it.

## Layout

Folders, what each holds, and which package may import which:

```mermaid
flowchart TD
    subgraph main["module fbvault"]
        cmd["cmd/fbvault/<br>entry point"]
        api["internal/api/<br>commands and flags"]
        config["internal/config/<br>settings from flags, variables and file"]
        job["internal/job/<br>what the commands do on a stanza"]
        local["internal/local/<br>the Firebird side on this host: server, spool folder, database files"]
        agent["internal/agent/<br>connection between the repository and an agent, both sides"]
        firebird["internal/firebird/<br>Services API and SQL of the server"]
        repo["internal/repo/<br>layout of the repository, in a folder, on S3 or on SFTP"]
        s3["internal/s3/<br>client of S3, with only the standard library"]
        sftp["internal/sftp/<br>client of SFTP"]
        storage["internal/storage/<br>compressed files with checksums"]
        lock["internal/lock/<br>stanza lock"]
    end
    docs["docs/<br>man page"]
    packaging["packaging/<br>RPM and deb packages, systemd service"]
    subgraph e2e["test/e2e/ (module fbvault/test/e2e)"]
        tests["test/e2e/<br>e2e tests"]
        withservices["cmd/withservices/<br>runs the integration tests with each Firebird"]
        services["services/<br>Firebird, S3 (Silo) and SFTP (OpenSSH) containers, spool folder"]
    end
    cmd --> api
    api --> config
    api --> job
    api --> local
    api --> agent
    api --> firebird
    api --> repo
    api -.-> storage
    job --> config
    job --> repo
    job --> lock
    job --> firebird
    job --> storage
    job --> s3
    job --> sftp
    config --> s3
    job -.-> local
    local --> config
    agent --> config
    agent --> firebird
    agent --> storage
    local --> firebird
    local --> lock
    repo --> storage
    repo --> s3
    repo --> sftp
    repo --> lock
    tests -.-> services
    withservices -.-> services
```

- Each box is a folder (or, at the root, files); nesting shows where it lives (`internal/api/`, `test/e2e/`). An arrow points from the importing package to the imported one; dotted arrows are for tests only.
- Lower packages never import higher ones, and no package imports one that the diagram doesn't connect it to: add the arrow here first, in the same commit as the import. A new folder gets its box in the same commit too.
- `lock` is a leaf that any package may import. The main module never imports anything under `test/`: `go mod vendor`, and so the packages, would bundle testcontainers.

## Common commands

Prerequisites: Go (version in `go.mod`), `make`, `docker` (the integration and e2e tests start their Firebird containers with it), and `setfacl` (permissions on the shared spool folder).

```sh
make fmt vet lint    # format, vet, golangci-lint
make vulncheck       # look for known vulnerabilities in the dependencies and in Go (govulncheck)
make test            # unit tests
make test-integration # integration tests against Firebird (3, 4, 5) containers, which it starts and removes
make test-e2e        # e2e tests: builds the binary, runs it against Firebird (3, 4, 5) containers, which the tests start and remove (E2E_FLAGS='-run TestBackup' for some)
make test-e2e-cli    # only the e2e tests that need no Firebird (CI job e2e-cli)
make test-image      # build the container image and run its e2e tests
make cover           # unit tests with a coverage report
make run             # run the binary locally
make build           # build the binary
make docker-build IMG=<registry>/fbvault:<tag>
make test-rpm test-deb # build the packages and test their installation in containers
make rpm deb         # build the RPM and deb packages of HEAD in containers (packaging/build.sh; PKG_REF for another commit)
make dist            # pack bin/fbvault for a release into dist/, with the packages of its version if built, and SHA256SUMS
make release-notes VERSION=X.Y.Z # print the CHANGELOG section of a version
make clean           # delete the output of the builds and of the tests
```

Run a single test: `go test ./internal/<package>/... -run TestName -v`, or `make test-e2e E2E_FLAGS='-v -run TestName'`.

## Go best practices

- Target the Go version in `go.mod`; keep `go.mod`/`go.sum` tidy (`go mod tidy`).
- Use features available at that version; do not import packages from later stdlib
- Code must pass `gofmt`/`goimports`, `go vet` and `golangci-lint` (config in `.golangci.yml`) before committing.
- Prefer small, focused packages; no `util`/`common` dumping grounds. Keep exported API minimal; unexported by default.
- No global mutable state; inject dependencies via constructors and structs.
- Avoid `panic` outside `main`/init; every goroutine must have an owner that stops it on shutdown.
- Doc comments on all exported identifiers.

## Error Handling
- Always return errors; never discard with `_` in production code paths
- Wrap errors with context: `fmt.Errorf("operation name: %w", err)`
- Sentinel errors use exported vars: `var ErrNotFound = errors.New("not found")`
- Do not log an error and also return it; choose one

## Testing
- Write failing test first (TDD)
- Run all tests with race detector: `go test -race ./...`
- Prefer table-driven tests for any function with multiple input scenarios
- Use `testify/assert` and `testify/require` for assertions
- Integration tests: guard with `//go:build integration` build tag
- The integration and e2e tests start the Firebird containers they need with testcontainers-go (`test/e2e/services`), when the first 
  test needs them, and remove them at the end; don't add Makefile steps for containers. The integration tests are in the
  main module, so `withservices` starts the containers for them and passes `TEST_SQL_DSN`,
  `TEST_SQL_PASSWORD`, `TEST_SPOOL_PATH`, `TEST_SPOOL_LOCAL_PATH`, `TEST_S3_ENDPOINT`, `TEST_S3_BUCKET`, `TEST_S3_KEY`,
  `TEST_S3_KEY_SECRET`, `TEST_S3_CA_FILE`, `TEST_SFTP_HOST`, `TEST_SFTP_PORT`, `TEST_SFTP_USER`,
  `TEST_SFTP_PRIVATE_KEY_FILE` and `TEST_SFTP_KNOWN_HOSTS_FILE`; it runs them once for each Firebird version
- Tests read their settings from `TEST_*` env vars (`TEST_BIN`; `TEST_IMAGE`, `TEST_IMAGE_VERSION`, `TEST_CONTAINER_TOOL`
  for the image tests, which skip without `TEST_IMAGE`; `TEST_RPM_DIR`, `TEST_DEB_DIR`, `TEST_PACKAGE_VERSION` for the
  package tests, which skip without the folder), never `FBVAULT_*`, so the binary under test doesn't pick them up.
  Without a container engine the tests that need one are skipped, or fail when `TEST_REQUIRE_SERVICES` is set (CI jobs
  `integration`, `e2e-services` and `image`, which use the Docker of the runner); `TEST_NO_SERVICES` skips them always (`make test-e2e-cli`)
- The e2e tests run in parallel, also those of different functions (`eachFirebird` calls `t.Parallel()`; the others call it
  themselves), on servers that they share: give each test stanzas and databases of its own, whose names are not the start of
  another's followed by `-`. A test that waits for long is a subtest of its own, so that the others don't wait for it
- Mock via interfaces: define the interface in the package that uses it; mock it in tests
- CI (`.github/workflows/ci.yml`) runs on each push to `main`, each pull request and each tag `v*` (see Releasing). Its jobs only call `make` targets:
  `lint`, `vulncheck`, `test`, `integration`, `e2e-cli`, `e2e-services`, `image`, `package-rpm` and `package-deb`. Those with e2e tests
  run them with `E2E_FLAGS=-v`, so their log shows each test and its time. Pin actions to a commit, with the version in a comment
- Dependabot (`.github/dependabot.yml`) opens pull requests each week to update the Go modules, the actions and the images of the
  `Dockerfile`; they need no issue. `vulncheck` can fail without a change here, when a vulnerability is published: update the
  module it names. The version of `govulncheck` is in the `Makefile`, and Dependabot doesn't update it

## Logging
- Use `log/slog` (available since Go 1.21), not `fmt.Println` or `log.Printf`
- Structured logs: `slog.Info("message", "key", value)`
- Debug logs: `slog.Debug(...)` — these are stripped in production by log level
- Do not use the global logger in library code; accept a `*slog.Logger` parameter

## Context Propagation
- Accept `context.Context` as the first parameter in all functions that do I/O
- Never store a context in a struct; pass it through function calls
- Always call `defer cancel()` immediately after `context.WithCancel` or `context.WithTimeout`
- Do not use `context.Background()` inside library functions; thread the context from the caller

## Goroutine Safety
- Document which types are safe for concurrent use in the type's godoc
- Use `sync.Mutex` or `sync.RWMutex` for shared mutable state; document the lock field
- Prefer channels for coordination between goroutines
- Every goroutine must have a defined termination condition
- Never start a goroutine in a function without documenting its lifecycle

## Interfaces
- Define interfaces in the package that depends on the behavior, not the package that implements it
- Keep interfaces small; single-method interfaces are idiomatic
- Accept interfaces, return concrete types (in most cases)

## SQL best practices
- Never build SQL by concatenating user input; use parameters, and quote identifiers safely where parameters aren't allowed.
- Unit-test SQL statement builders as pure functions.

## Workflow rules
- Write e2e tests before implementation, starting with failing tests.
- Do not commit files unless asked.
- Manage every implementation (feature, fix, refactoring, tooling, documentation) through a pull request, never with a push to
  `main`: work on a branch made from an up-to-date `main`, one for each issue, and open the pull request to `main` with
  `gh pr create` when asked to push. Its title is in the format of the commit messages, and its body says what changes, how it
  was tested, and `Refs #N`. Merge it only when asked, after its CI has passed. The release commit (see Releasing) is the only
  exception.
- Run `make fmt vet lint test` before proposing a commit.
- Avoid large commits: split a change into small ones, each with one purpose, that build and pass `make vet lint test` on their
  own. Keep apart what is mechanical (renames, moved code, new signatures), refactoring without a change of behaviour, and the
  new behaviour with its tests, documentation and changelog. Plan the split before writing the code; if a commit still touches
  many files, its message says why.
- Use `area: description` format to write commit messages, as similar way of Git project.
- Record every user-visible change in `CHANGELOG.md` under `## [Unreleased]` ([Keep a Changelog](https://keepachangelog.com/) format: Added,
  Changed, Deprecated, Removed, Fixed, Security), in the same commit as the change. A fix or change to something not
  released yet updates its entry instead of adding one, since no released version had the old behaviour.

## Releasing

A version is a git tag `vX.Y.Z` (or `vX.Y.Z-rc.N` for a pre-release) on `main`; its number has no `v` everywhere else
(`fbvault version`, image tag, file names). Only tag or push a tag when asked.

1. Set the version, and the date of its changelog entry, in `packaging/rpm/fbvault.spec` and `packaging/debian/changelog`
   (a build replaces the version with the tag's, but the files should tell the truth). In `CHANGELOG.md`, rename
   `## [Unreleased]` to `## [X.Y.Z] - YYYY-MM-DD` and open a new empty `## [Unreleased]` above it; commit and push. A
   pre-release skips this step: its notes are those of `[Unreleased]`.
2. Check the notes with `make release-notes VERSION=X.Y.Z`, and wait for the workflows of `main` to pass.
3. Tag and push the tag: `git tag -a vX.Y.Z -m "FBVault X.Y.Z"`, `git push origin vX.Y.Z`. The tag starts the release
   workflow: once every other job has passed, its release job pushes the image to `$RELEASE_IMAGE` (also as `latest`, but
   for a pre-release or a fix of an older version), and creates the GitHub release with the notes, the binary, `SHA256SUMS`, and the RPM and deb
   packages (built by the jobs `package-rpm` and `package-deb`, which run in every workflow run). Its steps are in
   `packaging/release.sh`, which first refuses a tag that is not on `main`, has no notes, or differs from the version of
   step 1.

The release job runs in the GitHub Actions environment `release`, whose deployment rule allows only the tags `v*`; a tag
ruleset restricts who can create, move or delete them. Its settings are:

- Repository variables (`vars`): `REGISTRY` (the host to log in to) and `RELEASE_IMAGE` (the image without a tag,
  `quay.io/kubebird/fbvault`). If `RELEASE_IMAGE` changes, update the image's address in the README too.
- Secrets of the `release` environment (`secrets`): `REGISTRY_USER` and `REGISTRY_PASSWORD`. Never make them repository
  secrets, which any workflow on a branch could read.
- The job's `GITHUB_TOKEN` creates the release, with `permissions: contents: write` on that job only; the other jobs have
  `contents: read`.

## Ticket tracking

Every activity (feature, fix, refactoring, tooling, documentation) has a GitHub issue on `origin` (`henryx/fbvault`, used
with `gh`). The repository is public, so never put secrets or personal data in an issue, and ask before opening one that describes an unfixed vulnerability.

1. **Check** before starting: look for an issue covering the activity (`gh issue list --state all --search "<words>"`). Don't start any work (no code, tests or file changes) until this check is done. If GitHub is unreachable or `gh` is not logged in, stop and tell the user; don't work around it by preparing issues offline or fixing first.
2. **Open** one if none exists (`gh issue create --label enhancement`, or `bug`, `documentation`, `accessibility`): title, scope and an acceptance checklist, linking the section of `README.md` it concerns.
3. **Accept** it when work starts: assign it (`gh issue edit <N> --add-assignee @me`) and comment that the work has started. An open issue with no assignee is the backlog.
4. **Track** the status in the issue while working:
   - comment at each milestone: failing tests written, implementation done, commits pushed (with their hashes), pull request opened and merged, and any decision or change of scope;
   - tick the acceptance checklist items as they are done (`gh issue edit <N> --body-file <file>`);
   - comment when it is blocked by another activity or waiting on someone (label `question` for the latter), and when work resumes.
5. **Close** it when every acceptance item is done and the pull request is merged: `gh issue close <N> --comment "<summary>"`. Reference it in each commit message and in the pull request as `Refs #N`, not `Fixes #N`, which would close it at the merge, without the summary.
