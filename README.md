# FBVault

## Project overview

FBVault is a tool that backs up and restores Firebird databases, inspired from [pgBackRest](https://pgbackrest.org/).

## Features

- Backs up and restores a Firebird database: full and differential backups, and restores of a backup chain
- Reports the status of backups and restores, and lists the backups in the repository and the backup history Firebird keeps
- Cancels running jobs and deletes backups with their history
- Reads settings from a TOML configuration file, environment variables and command-line flags

## Installation

Each version is published on the [Releases](https://github.com/henryx/fbvault/releases) page, for Linux on `amd64`: a binary, [RPM and deb packages](#rpm-and-deb-packages), and a [container image](#container-image).

Download `fbvault_<version>_linux_amd64.tar.gz` and `SHA256SUMS` from the page, then check and install the binary.

To build it from source, run `make build` (Go, version in `go.mod`): the binary is `bin/fbvault`.

### RPM and deb packages

Each version has a package for Fedora and one for Debian on the Releases page. Download the one you need with `SHA256SUMS`, check it as above, and install it:

```sh
$ sudo dnf install ./fbvault-*.rpm     # Fedora
$ sudo apt install ./fbvault_*.deb     # Debian
```

- A package installs `fbvault`, its man page (`man fbvault`), this README, the changelog, the licences, and the empty folder `/etc/fbvault` for the [configuration file](#configuration). Removing the package keeps a configuration file you put there.
- `make rpm` and `make deb` build them from source, into `dist/packages`. They need Go, and `docker` or `podman`: the build runs in a container of the distribution, so its packaging tools need not be installed. The last commit is packaged, not uncommitted changes; `PKG_REF=<commit or tag>` packages another one. Between two versions the package version has the number of commits and the hash (`0.2.0^3.gabc1234` or `0.2.0+git3.gabc1234`), so the next version replaces it.
- The Go modules FBVault is built with are bundled in the source package, since Debian doesn't have them all; the packages build without network access, and declare the modules' licences.
- The packages are not signed. `dnf` and `apt` install them anyway; plain `rpm -i` on Fedora needs `--nosignature`.

## Container image

The image of each version is `quay.io/kubebird/fbvault:<version>`; `latest` is the newest version, pre-releases (`0.1.0-rc.1`) aside. `make docker-build IMG=<registry>/fbvault:<tag>` builds your own with `docker` or `podman`. The image holds only the `fbvault` binary, on [distroless](https://github.com/GoogleContainerTools/distroless) `static:nonroot`: no shell, and the user `nonroot`, UID and GID `65532`. Its entry point is `fbvault`, so the command and flags follow the image name:

```sh
$ docker run --rm quay.io/kubebird/fbvault:0.1.0 version
fbvault 0.1.0
```

Running a command needs the folders it uses mounted, and Firebird reachable from the container:

```sh
$ docker run --rm \
    quay.io/kubebird/fbvault:0.1.0 backup --db Sales
```

- **Configuration:** mount the file at `/etc/fbvault/fbvault.toml`, read-only, or give every setting as a `FBVAULT_*` variable (see [Configuration](#configuration)). Pass the Firebird password as a variable.
- **Spool folder:** mount it at `spool-local-path`, which is simplest at the same path as on the host. The user `65532` must read and delete the files Firebird writes there, so give it access, with a default ACL for the files to come:

  ```sh
  setfacl -m u:65532:rwx -m d:u:65532:rwx /srv/firebird/spool
  ```

  Or run the container as a user that already has access, with `--user UID:GID`.
- **Lock:** the stanza lock is in the repository (see [Concurrent commands](#concurrent-commands)), so there is nothing more to mount. If you set `lock-path`, mount a folder of the host there, writable by the user: a folder inside the container is lost when it ends, and two containers would not see each other's lock.
- **Repository:** mount the repository folder at `repo-path`, writable by the user.
- **Firebird:** `sql-dsn` names the server as the container reaches it: a host name or address on the container's network, not `localhost` (unless with `--network host`).

## Repository

The repository is where FBVault keeps backups, organised like a [pgBackRest repository](https://pgbackrest.org/user-guide.html#concept/repository): a folder that only FBVault reads and writes. Firebird never touches it.

| Path in the repository | Contains |
|---|---|
| `backup/<stanza>/<database>/<ID>/` | a [backup](#backup): `backup.json` describes it, with its checksum, and `database.nbk` is its data, with the extension `.zst` or `.gz` if compressed |
| `lock/<stanza>.lock` | the [lock](#concurrent-commands) of a stanza, unless `lock-path` is set |

`<database>` is the name given with `--db`, where characters other than letters, digits, `_`, `-` and `.` become `%XX`. An alias and the path of the same database are two names, with separate backups: always use the same one.

## Usage

```text
fbvault [global flags] <command> [flags]
```

| Command | Does | Section |
|---|---|---|
| `backup` | backs up a database: full or differential | [Backup](#backup) |
| `restore` | restores a database from its backup chain, to the latest backup or a chosen one | [Restore](#restore) |
| `stanza-create` | creates the stanza of a Firebird server in the repository | [Create](#create) |
| `version` | prints the FBVault version | |
| `help [command]` | prints the commands, or the flags of one command | |

Global flags work with every command:

| Flag | Meaning |
|---|---|
| `-C`, `--config FILE` | configuration file; default `/etc/fbvault/fbvault.toml` |
| `-V`, `--log-level debug\|info\|warn\|error` | how much to log; default `info` |
| `-h`, `--help` | the flags of the command |

Every [setting](#settings), such as `--sql-dsn`, `--stanza` or `--repo-path`, is also a global flag. `list`, `info` and `status` also take `-o`, `--output text|json`.

Every flag has a one-letter short form as well as its long one: uppercase for global flags, lowercase for the flags of a command, so they never clash. `help <command>` lists both. These two commands are the same:

```text
$ fbvault --repo-path /srv/backup --stanza fb01 restore --db Sales --set 20261217-150000F --list-files
$ fbvault -R /srv/backup -N fb01 restore -d Sales -s 20261217-150000F -f
```

Command output (tables, JSON) goes to standard output; logs go to standard error, so scripts can read one without the other.

| Exit code | Meaning |
|---|---|
| `0` | success |
| `1` | the command failed |
| `2` | wrong command line or invalid configuration |

## Configuration

A setting can come from several places. The first that has it wins:

1. the command-line flag: `--repo-path /srv/backup`
2. the environment variable, `FBVAULT_` and the name in uppercase with underscores: `FBVAULT_REPO_PATH=/srv/backup`
3. the configuration file: `path = "/srv/backup"` in the table `[stanza.fb01.repo]`
4. the default

The configuration file is [TOML](https://toml.io/), `/etc/fbvault/fbvault.toml` unless `--config` names another:

```toml
log-level = "info"

[stanza.fb01]
sql-dsn = "backup@db.example.com:3050"
spool-path = "/srv/firebird/spool"

[stanza.fb01.repo]
type = "local"
path = "/srv/backup"
```

Each stanza has its own table, `[stanza.NAME]`, and its repository settings are in `[stanza.NAME.repo]`, without the prefix `repo-`. `--stanza` (or `FBVAULT_STANZA`) chooses the stanza, and a command reads only the tables of that one. Flags and environment variables replace the settings of the chosen stanza.

A stanza doesn't have to be in the file, if flags and variables give all the settings it needs. The default file may be missing, but one named with `--config` must exist. An unknown name in the file, an invalid value or a missing required setting is an error, with exit code `2`. An empty environment variable is the same as none. `version` and `help` need no configuration, and don't read it.

### Settings

| Setting | Short | In the file | Meaning | Default |
|---|---|---|---|---|
| `log-level` | `-V` | top level | how much to log: `debug`, `info`, `warn` or `error` | `info` |
| `stanza` | `-N` | the name of the table | the stanza: a name for the Firebird server, of letters, digits, `.`, `_` and `-` | required |
| `sql-dsn` | `-D` | `[stanza.NAME]` | the server, as `user@host[:port]` | required; port `3050` |
| `sql-password` | `-W` | `[stanza.NAME]` | the password of the Firebird user | |
| `spool-path` | `-P` | `[stanza.NAME]` | the spool folder, as the Firebird server sees it | required |
| `spool-local-path` | `-L` | `[stanza.NAME]` | the spool folder, as FBVault sees it | `spool-path` |
| `compress-type` | `-Z` | `[stanza.NAME]` | how to compress backups: `zst`, `gz` or `none` | `zst` |
| `lock-path` | `-X` | `[stanza.NAME]` | a folder for the [stanza lock](#concurrent-commands) | in the repository |
| `repo-type` | `-T` | `type` in `[stanza.NAME.repo]` | where the repository is; only `local`, a folder | `local` |
| `repo-path` | `-R` | `path` in `[stanza.NAME.repo]` | the repository folder; stanzas can share it | `/var/lib/fbvault` |

Give `sql-password` as an environment variable, or in a configuration file that only the user running FBVault can read: other users of the host can see the flags of a running command.

### Spool folder

The Firebird server, not FBVault, writes backups and reads them back for a restore, so both must reach one folder. It can be a local folder when they run on the same host, or a network share otherwise. If they see it at different paths, set `spool-path` to the server's and `spool-local-path` to FBVault's.

Both the user of the Firebird server and the one running FBVault must read, write and delete files there. It needs room for the largest database, uncompressed, and for a restore also for its differential backup.

## Commands

### Create

`stanza-create` prepares the repository for one Firebird server. Add the stanza to the [configuration file](#configuration), then run the command once, before the first backup:

```text
$ fbvault --stanza fb01 stanza-create
```

It has no flags of its own. It connects to the server, checks that both Firebird and FBVault can use the [spool folder](#spool-folder), and creates the folders of the stanza in the repository. For the check, the server restores a file of one page in the spool folder, which FBVault then deletes; it touches no database. It doesn't save settings there: every command reads them from the configuration file, environment variables and flags.

Running it again repeats the checks and keeps the backups, which is useful after changing the settings.

### Backup

```text
$ fbvault --stanza fb01 backup --db Sales --type full
$ fbvault --stanza fb01 backup --db Sales
```

| Flag | Meaning |
|---|---|
| `-d`, `--db NAME` | the database: an alias in the server's `databases.conf`, or its path on the server; required |
| `-t`, `--type full\|diff` | the type of backup; default `diff` |

| Type | Contains | `nbackup` level | Needs to restore |
|---|---|---|---|
| `full` | the whole database | 0 | nothing else |
| `diff` | the pages changed since the last full backup | 1 | that full backup |

The database stays online. The Firebird server makes the backup with `nbackup`, through its Services API, and writes it to the spool folder. FBVault then compresses it, stores it in the repository with its SHA-256 checksum, and deletes it from the spool folder.

Each backup has an ID, made of its start time in UTC and its type: `20261217-150000F` is a full backup, and `20261217-150000F_20261218-150000D` a differential one based on it.

- Without a full backup in the repository, `diff` makes a full one and logs a warning.
- Firebird bases a differential backup on the last level 0 backup of the database, whoever made it. If that one isn't in the repository, because someone ran `nbackup` by hand, `diff` fails and asks for a new full backup.
- An encrypted database stays encrypted in the backup. FBVault doesn't store its key, which you need to open the restored database.
- The Firebird user must be `SYSDBA`, the owner of the database, or, from Firebird 4, have the system privilege `USE_NBACKUP_UTILITY`.

### Restore

```text
$ fbvault --stanza fb01 restore --db Sales --target /srv/firebird/data/sales_restored.fdb
$ fbvault --stanza fb01 restore --db Sales --set 20261217-150000F --list-files
```

| Flag | Meaning |
|---|---|
| `-d`, `--db NAME` | the database, as it was named in the backup; required |
| `-s`, `--set ID` | the backup to restore; default the latest |
| `-t`, `--target PATH` | where the server creates the database; default its original path |
| `-f`, `--list-files` | print the paths of the files of the backup chain in the repository, one for each line, and restore nothing |

FBVault finds the backups the chosen one needs, checks their checksums, and copies them to the spool folder; the Firebird server then restores them from there. The database goes back to the moment of the chosen backup: later changes are not in it.

A restore never overwrites a database: if the target exists, the command fails. If the server fails during a restore, for example because its disk is full, it can leave an incomplete database at the target: delete it before trying again. To replace a database, restore it to a new path, check it, then point its alias in `databases.conf` to the new file.

### Concurrent commands

`stanza-create`, `backup` and `restore` lock the stanza, so only one of them runs on it at a time. A second one doesn't wait: it fails with exit code `1`. Commands on different stanzas don't block each other, and commands that only read the repository, such as `restore --list-files`, take no lock.

The lock is a locked file in the repository, or in `lock-path` if it is set. The system releases it when the command ends, even after a crash. A lock in `lock-path` protects only from commands that use the same folder.

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
