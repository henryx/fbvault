# Changelog

All notable changes to FBVault are recorded in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and the versions follow [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- An RPM package for Red Hat Enterprise Linux 10, and the distributions compatible with it, beside that for Fedora. It needs a processor
  of the level x86-64-v3, as RHEL 10 does.
- `restore` checks that the spool folder has room for the backups that it copies there, before it starts, and says how much it needs and
  how much is free. With an agent, both machines need this version: otherwise there is no check.

### Fixed

- Without an agent, `backup` and `restore` no longer delete from the spool folder the files of a command that runs at the same time with
  the same stanza and another repository, which then failed.

## [0.6.1] - 2027-01-02

### Changed

- With a repository on S3, `stanza-create` checks that the server supports the conditional requests that the lock of a stanza needs, and
  fails if it doesn't. Before, a server that ignores them let two commands work on the same stanza at the same time. Run
  `stanza-create` again to check the server of a stanza that exists. With `lock-path` there is no check.

## [0.6.0] - 2027-01-02

### Added

- The repository can be on an SFTP server, such as OpenSSH, with `repo-type = "sftp"` and the settings `repo-sftp-*`. All the commands
  work with it, also through an agent.

### Fixed

- With a repository on S3, a command that succeeds no longer logs at times the warning `can't tell whether to cancel the job` at its
  end.

## [0.5.2] - 2027-01-02

### Fixed

- With a repository on S3, a command that ends its work before it notices that `stanza-unlock --force` asked it to stop no longer
  fails: a backup was stored, but the exit code was `1`.

## [0.5.1] - 2027-01-02

### Fixed

- With a repository on S3, a command no longer goes on with a lock that had already expired because the server took most of a minute
  to answer when it took the lock. Another command could have the same lock.

## [0.5.0] - 2027-01-01

### Added

- The setting `sql-dsn-encrypt`: with `required`, FBVault refuses a connection to the Firebird server that is not encrypted. The
  default, `enabled`, encrypts if the server can, as before.
- The repository can be in a bucket of Amazon S3, or of a compatible server such as MinIO, with `repo-type = "s3"` and the settings
  `repo-s3-*`. All the commands work with it, also through an agent.

### Changed

- `verify` goes on after a backup that it has no permission to read, instead of stopping without results, and shows it, and those that
  need it, with the new result `unreadable`. With a repository on S3, so are those that a lost connection or the server keep it from
  reading.

### Fixed

- A file that someone left in the folder of a database in the repository no longer makes `list`, `verify` and `expire` fail for
  the whole stanza, nor `backup`, `restore` and `delete` for that database: they ignore it.
- A power loss just after the first backup of a database, or after `stanza-create`, can no longer lose the new folder in the
  repository, on the filesystems where it could.
- An archive backup fails, and stores nothing, if someone else unlocks the database during the copy. The copy could be corrupt, but
  was stored, and `verify` found nothing wrong. If they also locked the database again, `backup` succeeded and ended their lock.
- If a backup or a restore ran while the clock was ahead, `status` no longer shows the later ones as interrupted while they run, and
  `cancel` can cancel them.

## [0.4.1] - 2026-12-30

### Fixed

- When an archive backup can't read the header of the database file, the error says why, such as a lost connection to the agent,
  instead of only asking to check `data-path` and `data-local-path`.
- `backup` and `restore` through an agent no longer delete from its spool folder the files of a command that uses the same stanza
  with another repository, which then failed.
- `backup` and `restore` no longer fail if they succeeded but the record of the job can't be written, for example because the disk
  is full: they log a warning, and with `repo-expire-auto` the old backups expire.
- If something else fails after a backup is stored, such as deleting its file from the spool folder, the error says that it is
  stored.

### Security

- Update `github.com/klauspost/compress`, which compresses the backups, to 1.21.0: a panic is fixed since 1.20.2 (GO-2026-6865,
  CVE-2026-116591).
- Build the released binary with the latest Go 1.27: 1.27.5 fixes vulnerabilities in `net/http`, which the agent uses, and
  `encoding/json` (GO-2026-7038, GO-2026-7049, GO-2026-7051, GO-2026-7052). 0.4.0 was built with 1.27.4.

## [0.4.0] - 2026-12-30

### Added

- The command `agent` runs on the machine of a Firebird server, for the machine of the repository to back it up without a shared
  folder. They authenticate each other with TLS certificates and a `stanza-key`; the other settings are `agent-*`, `tls-agent-*`
  and `allow-restore`, without which the agent refuses restores.
- The RPM and deb packages have a systemd service for the agent, `fbvault-agent`, not enabled, and create its user `fbvault`.

### Changed

- The commands require only the settings they use: those that read only the repository, such as `list`, `verify` and `expire`, no
  longer need `sql-dsn` and `spool-path`, and `info` no longer needs `spool-path`.

## [0.3.0] - 2026-12-29

### Added

- `verify` checks the backups in the repository against their checksums, without restoring them, and reports those that are
  damaged or need one that is.
- `stanza-unlock` says which command keeps a stanza locked, ends it with `--force`, and unlocks the databases that a killed
  archive backup left locked.

### Changed

- A command that finds the stanza locked says which command has the lock, with its host and PID.

## [0.2.1] - 2026-12-29

### Changed

- While a database has a damaged backup, `restore` needs `--set`, `delete` deletes only the damaged one, and `expire` deletes
  nothing of that database.
- A second Ctrl-C or `SIGTERM` ends the command at once, without cleaning up.

### Fixed

- A damaged or missing `backup.json` no longer makes `list`, `info` and `backup` fail, nor `expire` for the other databases:
  they log a warning or report the damaged file. `delete` can delete the damaged backup.
- A damaged record of a job no longer makes `status` and `cancel` fail, and a power loss no longer leaves one empty.
- When the server stops answering, Ctrl-C, `SIGTERM` and `cancel` stop the command, and an archive backup that is locking or
  unlocking the database gives up after 2 minutes. They could wait forever, with the stanza locked.
- An archive backup that is cancelled before it locks the database no longer locks it.

## [0.2.0] - 2026-12-29

### Added

- `backup --type incr` makes an incremental backup, based on the one before it, whatever its type. `restore` follows the whole
  chain, `delete` refuses to delete a backup that others need, and `expire` keeps or deletes whole chains.
  Don't use FBVault 0.1.0 or 0.1.1 on a repository with incremental backups: their `expire` deletes some that should be kept.
- The setting `mode` chooses how `backup` works: `physical`, with `nbackup`, as before; `logical`, with `gbak`, which can be
  restored to a newer version of Firebird and supports databases with more than one file; or `archive`, which locks the database
  and copies its file straight to the repository. For `archive`, `data-path` and `data-local-path` say where FBVault sees the files.
  Don't use FBVault 0.1.0 or 0.1.1 on a repository with such backups: they take them for physical ones.

### Changed

- `list` has a column `MODE`, after `ID`, and its JSON output a field `mode`.
- `repo-retention-full` counts the full backups of each mode separately.

## [0.1.1] - 2026-12-29

### Fixed

- `backup` refuses a database made of more than one file. `nbackup` copies only the first one, so the backup was incomplete, and
  the restored database used the other files of the original. `restore` refuses such backups made by 0.1.0: back up these
  databases with `gbak`.

## [0.1.0] - 2026-12-28

### Added

- The command line, with its global flags, help and exit codes.
- Settings are read from the command-line flags, the `FBVAULT_*` environment variables and the TOML configuration file, in
  this order, with a table for each stanza.
- `stanza-create` checks the Firebird server and the spool folder, and creates the folders of the stanza in the repository.
  If the server's files can't be read for lack of permission, the error says how to give access.
  A lock lets one command at a time work on a stanza.
- `backup` makes full and differential backups with `nbackup`, and stores them in the repository with their SHA-256
  checksum, compressed with zstd or gzip if `compress-type` says so.
- `restore` restores the latest backup or a chosen one to a new database, after checking the checksums, and lists the files
  it needs with `--list-files`.
- `list` lists the backups in the repository, and `info` shows the backup history that Firebird keeps for a database, both
  as text or JSON.
- `delete` deletes a backup from the repository, and `expire` the old ones: the setting `repo-retention-full` says how many
  full backups of each database to keep. With `repo-expire-auto`, each `backup` expires those of its database.
- `status` shows the running backup or restore of a stanza and the last ones, as text or JSON, and `cancel` cancels the
  running one.
- A container image with only the `fbvault` binary, which runs as an ordinary user.
- RPM packages for Fedora and deb packages for Debian, with the man page `fbvault(1)`.
