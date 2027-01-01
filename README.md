# FBVault

## Project overview

FBVault is a tool that backs up and restores Firebird databases, inspired from [pgBackRest](https://pgbackrest.org/). It works with Firebird 3, 4 and 5.

## Features

- Backs up and restores a Firebird database: full, differential and incremental backups, restores of a backup chain, and logical backups and file copies
- Works with a Firebird server on another machine through an [agent](#agents), without a shared folder
- Keeps the backups in a local folder, in a bucket of [Amazon S3](#repository-on-s3) or of a compatible server, or on an [SFTP server](#repository-on-sftp)
- Reports the status of backups and restores, and lists the backups in the repository and the backup history Firebird keeps
- Checks that the backups in the repository are not damaged
- Cancels running jobs, frees a stanza that a stuck command keeps locked, deletes backups, and expires the old ones
- Reads settings from a TOML configuration file, environment variables and command-line flags

## Installation

Each version is published on the [Releases](https://github.com/henryx/fbvault/releases) page, for Linux on `amd64`: a binary, [RPM and deb packages](#rpm-and-deb-packages), and a [container image](#container-image).

Download `fbvault_<version>_linux_amd64.tar.gz` and `SHA256SUMS` from the page, then check and install the binary:

```sh
sha256sum --check --ignore-missing SHA256SUMS
tar -xzf fbvault_*_linux_amd64.tar.gz
sudo install fbvault_*_linux_amd64/fbvault /usr/local/bin/
```

`sha256sum` must print `OK` after the name of the file: if it prints `FAILED`, don't install it, and download it again. `--ignore-missing` skips the files that you didn't download.

To build it from source, run `make build` (Go, version in `go.mod`): the binary is `bin/fbvault`.

### RPM and deb packages

Each version has a package for Fedora and one for Debian on the Releases page. Download the one you need with `SHA256SUMS`, check it as above, and install it:

```sh
$ sudo dnf install ./fbvault-*.rpm     # Fedora
$ sudo apt install ./fbvault_*.deb     # Debian
```

Each package installs `fbvault`, its man page (`man fbvault`), this README, the changelog and the licences. It also creates the empty folder `/etc/fbvault` for the [configuration file](#configuration); if you put one there, removing the package keeps it. The packages are not signed: `dnf` and `apt` install them anyway, while plain `rpm -i` on Fedora needs `--nosignature`.

Both packages have a systemd service for the [agent](#agents), `fbvault-agent`, neither enabled nor started, and create the system user `fbvault` that it runs as. On the machine of the Firebird server, write `/etc/fbvault/fbvault.toml`, copy the [certificates](#certificates) to `/etc/fbvault/tls`, give the user access to them and to the [spool folder](#spool-folder), then start it:

```sh
sudo chown -R root:fbvault /etc/fbvault/fbvault.toml /etc/fbvault/tls
sudo chmod 640 /etc/fbvault/fbvault.toml /etc/fbvault/tls/*
sudo chmod 750 /etc/fbvault/tls
sudo setfacl -m u:firebird:rwx,u:fbvault:rwx -m d:u:firebird:rwx,d:u:fbvault:rwx /srv/firebird/spool
sudo systemctl enable --now fbvault-agent
journalctl -u fbvault-agent
```

After changing the file or the certificates, run `sudo systemctl restart fbvault-agent`. For `archive` backups the user must also read the [files of the databases](#archive-backups).

The service starts again after a crash, but not if the configuration is wrong. To stop, it has 10 minutes, since it may have to unlock a database first. It can't write to `/usr`, `/boot` and `/etc`, has a `/tmp` of its own, so the spool folder can't be there, and can't use a port below 1024. An update of the package restarts the agent if it is running, which interrupts its backups and restores. Removing the package stops it, and keeps the user and the configuration.

To build the packages from source, run `make rpm` or `make deb`, which write them to `dist/packages`. You need Go, and `docker` or `podman`: the build runs in a container of the distribution, so you don't have to install its packaging tools. It packages the last commit, without uncommitted changes; to package another one, add `PKG_REF=<commit or tag>`. The version of a package built between two releases includes the number of commits and the hash, as in `0.2.0^3.gabc1234` for Fedora or `0.2.0+git3.gabc1234` for Debian, so the next release replaces it.

The source package bundles the Go modules that FBVault is built with, since Debian doesn't have them all. The packages therefore build without network access, and they declare the licences of the modules.

## Container image

The image of each version is `quay.io/kubebird/fbvault:<version>`; `latest` is the newest version, pre-releases (`0.1.0-rc.1`) aside. `make docker-build IMG=<registry>/fbvault:<tag>` builds your own with `docker` or `podman`. The image holds only the `fbvault` binary, on [distroless](https://github.com/GoogleContainerTools/distroless) `static:nonroot`: no shell, and the user `nonroot`, UID and GID `65532`. Its entry point is `fbvault`, so the command and flags follow the image name:

```sh
$ docker run --rm quay.io/kubebird/fbvault:0.5.2 version
fbvault 0.5.2
```

Running a command needs the folders it uses mounted, and Firebird reachable from the container:

```sh
$ docker run --rm \
    -v /etc/fbvault/fbvault.toml:/etc/fbvault/fbvault.toml:ro \
    -v /srv/firebird/spool:/srv/firebird/spool \
    -v /srv/backup:/srv/backup \
    -e FBVAULT_STANZA=fb01 -e FBVAULT_SQL_PASSWORD \
    quay.io/kubebird/fbvault:0.5.2 backup --db Sales
```

On a host with SELinux, such as Fedora, add the option `z` to each mount (`:ro,z` and `:z`), so that the container may use the folder.

Mount the configuration file read-only at `/etc/fbvault/fbvault.toml`, or give every setting as a `FBVAULT_*` variable (see [Configuration](#configuration)). In both cases, pass the Firebird password as a variable. In `sql-dsn`, name the server as the container reaches it, with a host name or address on the container's network: `localhost` is the container itself, unless you run it with `--network host`.

Mount the spool folder at `spool-local-path`; it is simplest to use the same path as on the host. The user `65532` must read and delete the files that Firebird writes there, so give it access, with a default ACL for the files to come:

```sh
setfacl -m u:65532:rwx -m d:u:65532:rwx /srv/firebird/spool
```

Alternatively, run the container as a user that already has access, with `--user UID:GID`.

Mount the repository folder at `repo-path`, writable by the same user. It also holds the stanza lock (see [Concurrent commands](#concurrent-commands)), so there is nothing more to mount. If you set `lock-path`, however, mount a folder of the host there too, also writable by the user: a folder inside the container is lost when it ends, and two containers would not see each other's lock.

### Agent in a container

To run the [agent](#agents) in a container, on the machine of the Firebird server:

```sh
docker run -d --name fbvault-agent --restart unless-stopped --stop-timeout 600 \
    -p 8050:8050 \
    -v /etc/fbvault:/etc/fbvault:ro \
    -v /srv/firebird/spool:/srv/firebird/spool \
    quay.io/kubebird/fbvault:<version> agent --tls-agent-address 0.0.0.0
```

The user `65532` must read the configuration file, the certificates and their key, and have the access to the spool folder described above. The agent takes the settings of the stanzas only from the file, so `sql-password` must be there too. For `archive` backups, mount also the folder of the databases, read-only, at `data-local-path`. `--stop-timeout` gives the agent time to unlock a database before Docker kills it.

## Repository

The repository is where FBVault keeps backups, organised like a [pgBackRest repository](https://pgbackrest.org/user-guide.html#concept/repository): a folder that only FBVault reads and writes. Firebird never touches it.

| Path in the repository | Contains |
|---|---|
| `backup/<stanza>/<database>/<ID>/` | a [backup](#backup): `backup.json` describes it, with its checksum, and its data is `database.nbk` if it is physical, `database.fbk` if logical or `database.fdb` if archive, with the extension `.zst` or `.gz` if compressed |
| `job/<stanza>/` | the last [backups and restores](#status) that ran on a stanza, and which databases an [archive backup](#archive-backups) has locked |
| `lock/<stanza>.lock` | the [lock](#concurrent-commands) of a stanza, unless `lock-path` is set |

`<database>` is the name given with `--db`, where characters other than letters, digits, `_`, `-` and `.` become `%XX`. An alias and the path of the same database are two names, with separate backups: always use the same one.

### Damaged files

If a `backup.json` is damaged or missing, FBVault can't use that backup, but the others stay available:

| Command | With a damaged backup |
|---|---|
| `list`, `info` | shows the others, and logs a warning with the path of the damaged file |
| `verify` | shows it as `damaged`, and ends with exit code `1` |
| `backup` | works, with the same warning, and never bases a new backup on the damaged one |
| `restore` | needs `--set`, since the damaged backup may be the latest; it works if the chosen backup doesn't need the damaged one |
| `delete` | can delete the damaged backup; it refuses to delete others of the same database until then, since the damaged one may need them |
| `expire` | deletes nothing of that database, goes on with the others, and ends with exit code `1` |

To go back to normal, put a good copy of the file in its place, if you have one, or delete the backup with `delete --set <ID>`: its ID is the name of its folder.

If the record of a job in `job/<stanza>/` is damaged, `status` and `cancel` ignore it, with a warning.

A file that someone left in the folder of a stanza or of a database is not a backup, and FBVault ignores it.

Damage to the data of a backup is found by its checksum, when [`verify`](#verify) or `restore` reads it.

### Repository on S3

With `repo-type = "s3"` the repository is in a bucket of Amazon S3, or of a compatible server such as MinIO:

```toml
[stanza.fb01.repo]
type = "s3"
path = "/fbvault"
s3-bucket = "backups"
s3-endpoint = "https://minio.example.com:9000"
s3-region = "us-east-1"
s3-uri-style = "path"
s3-key = "ACCESS-KEY"
s3-key-secret = "SECRET-KEY"
s3-ca-file = "/etc/fbvault/tls/s3-ca.crt"
```

The bucket must exist. For Amazon S3, leave out `s3-endpoint`, `s3-uri-style` and `s3-ca-file`. All the commands work as with a folder, also with an [agent](#agents): the settings of the repository are then only on the machine that runs the commands, and the agent never connects to the bucket.

- **Permissions:** the key needs `s3:ListBucket` and `s3:ListBucketMultipartUploads` on the bucket, and `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject` and `s3:AbortMultipartUpload` on its objects.
- **The server** must support conditional writes and deletes (`If-None-Match`, `If-Match`), with which FBVault [locks](#concurrent-commands) a stanza, uploads whose parts have different sizes, and downloads of a part of an object (`Range`).
- **Encryption:** give `s3-endpoint` with `https://`. With `http://` the backups cross the network in clear, and with `s3-verify-tls = false` someone on the network can pretend to be the server: FBVault accepts both, and logs a warning each time. FBVault doesn't encrypt the backups in the bucket: use the encryption of the server.
- **Lost connections:** FBVault sends a request up to 4 times if it fails for a reason that may pass. If the connection is lost in the middle of a backup, an upload sends the last part again, and a download goes on from where it stopped, as long as some data arrives.
- **Memory:** a backup is sent in parts of 16 MiB, which grow for a very large one, up to about 3 TB. One part at a time is in memory.
- **Incomplete backups:** a backup is complete when its `backup.json` is there, which FBVault writes last. What a killed command left before that is not a backup: no command shows it, and the next `backup` of that database deletes it.

### Repository on SFTP

With `repo-type = "sftp"` the repository is in a folder of an SFTP server:

```toml
[stanza.fb01.repo]
type = "sftp"
path = "/srv/backup"
sftp-host = "backup.example.com"
sftp-user = "fbvault"
sftp-private-key-file = "/etc/fbvault/ssh/id_ed25519"
sftp-known-hosts-file = "/etc/fbvault/ssh/known_hosts"
```

The user must be able to write to the folder `path`, or to create it. All the commands work as with a local folder, also with an [agent](#agents): the settings of the repository are then only on the machine that runs the commands, and the agent never connects to the SFTP server.

- **The server** must be OpenSSH, or have its extensions `hardlink@openssh.com`, `posix-rename@openssh.com` and `fsync@openssh.com`. The file system of the folder must have hard links, with which FBVault [locks](#concurrent-commands) a stanza. It needs no shell: `ForceCommand internal-sftp` is enough.
- **Login:** only with the private key. If the key has a passphrase, give it in `sftp-private-key-passphrase`.
- **Key of the server:** it must be in the file of `sftp-known-hosts-file`; FBVault refuses an unknown or changed one, and no setting skips this check. `ssh-keyscan -p 22 backup.example.com` prints the keys in the right format: compare them with those on the server before you use them.
- **Encryption:** SSH encrypts the backups on the network. FBVault doesn't encrypt them on the server.
- **Lost connections:** FBVault sends again, up to 4 times, a request that the connection lost, and a download goes on from where it stopped, as long as some data arrives. An upload doesn't: the backup fails, and stores nothing.
- **Power loss of the server:** the files of a complete backup are on the disk, but SFTP can't ask the same for their folders: the last backup may disappear, if the file system doesn't write them in time.

## Usage

```text
fbvault [global flags] <command> [flags]
```

| Command | Does | Section |
|---|---|---|
| `backup` | backs up a database: full, differential or incremental | [Backup](#backup) |
| `restore` | restores a database from its backup chain, to the latest backup or a chosen one | [Restore](#restore) |
| `list` | lists the backups in the repository | [List](#list) |
| `info` | shows the backup history that Firebird keeps for a database | [Info](#info) |
| `verify` | checks that the backups in the repository are not damaged | [Verify](#verify) |
| `status` | shows the running backup or restore, and the last ones | [Status](#status) |
| `cancel` | cancels the running backup or restore | [Cancel](#cancel) |
| `delete` | deletes a backup from the repository | [Delete](#delete) |
| `expire` | deletes the backups that the retention setting doesn't keep | [Expire](#expire) |
| `stanza-create` | creates the stanza of a Firebird server in the repository | [Create](#create) |
| `stanza-unlock` | frees a stanza that a stuck command keeps locked | [Unlock](#unlock) |
| `agent` | lets the machine of the repository back up the Firebird server of this one, and restore it | [Agents](#agents) |
| `version` | prints the FBVault version | |
| `help [command]` | prints the commands, or the flags of one command | |

Global flags work with every command:

| Flag | Meaning |
|---|---|
| `-C`, `--config FILE` | configuration file; default `/etc/fbvault/fbvault.toml` |
| `-V`, `--log-level debug\|info\|warn\|error` | how much to log; default `info` |
| `-h`, `--help` | the flags of the command |

Every [setting](#settings), such as `--sql-dsn`, `--stanza` or `--repo-path`, is also a global flag. `list`, `info`, `verify` and `status` also take `-o`, `--output text|json`.

Every flag but those of S3 and SFTP has a one-letter short form as well as its long one: uppercase for global flags, lowercase for the flags of a command, so they never clash. `help <command>` lists both. These two commands are the same:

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
compress-type = "zst"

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
| `sql-dsn` | `-D` | `[stanza.NAME]` | the server, as `user@host[:port]` | required by the commands that use the server; port `3050` |
| `sql-password` | `-W` | `[stanza.NAME]` | the password of the Firebird user | |
| `sql-dsn-encrypt` | `-Q` | `[stanza.NAME]` | whether to encrypt the [connections to the server](#encrypted-connections): `enabled`, if the server can, or `required` | `enabled` |
| `spool-path` | `-P` | `[stanza.NAME]` | the spool folder, as the Firebird server sees it | required by the commands that use it |
| `spool-local-path` | `-L` | `[stanza.NAME]` | the spool folder, as FBVault sees it | `spool-path` |
| `mode` | `-M` | `[stanza.NAME]` | how to make backups: `physical`, `logical` or `archive` (see [Backup](#backup)) | `physical` |
| `data-path` | `-A` | `[stanza.NAME]` | for `archive`: the folder of the databases, as the Firebird server sees it | the paths are the same for both |
| `data-local-path` | `-B` | `[stanza.NAME]` | for `archive`: the same folder, as FBVault sees it | `data-path` |
| `compress-type` | `-Z` | `[stanza.NAME]` | how to compress backups: `zst`, `gz` or `none` | `none` |
| `lock-path` | `-X` | `[stanza.NAME]` | a folder for the [stanza lock](#concurrent-commands) | in the repository |
| `repo-type` | `-T` | `type` in `[stanza.NAME.repo]` | where the repository is: `local`, a folder, `s3`, a [bucket](#repository-on-s3), or `sftp`, a folder on an [SFTP server](#repository-on-sftp) | `local` |
| `repo-path` | `-R` | `path` in `[stanza.NAME.repo]` | the repository folder, or with `s3` the prefix of the objects in the bucket; stanzas can share it | `/var/lib/fbvault`; with `s3`, `/`; required with `sftp`, and absolute |
| `repo-s3-bucket` | | `s3-bucket` in `[stanza.NAME.repo]` | the bucket, which must exist | required with `s3` |
| `repo-s3-endpoint` | | `s3-endpoint` in `[stanza.NAME.repo]` | the URL of the server, `https://host[:port]` | that of Amazon S3 for the region |
| `repo-s3-region` | | `s3-region` in `[stanza.NAME.repo]` | the region of the bucket | required with `s3` |
| `repo-s3-uri-style` | | `s3-uri-style` in `[stanza.NAME.repo]` | where the URLs have the bucket: `host` (`bucket.endpoint/object`), or `path` (`endpoint/bucket/object`), which compatible servers usually need | `host` |
| `repo-s3-key` | | `s3-key` in `[stanza.NAME.repo]` | the access key | required with `s3` |
| `repo-s3-key-secret` | | `s3-key-secret` in `[stanza.NAME.repo]` | the secret key | required with `s3` |
| `repo-s3-ca-file` | | `s3-ca-file` in `[stanza.NAME.repo]` | the CA that signs the certificate of the server | those of the system |
| `repo-s3-verify-tls` | | `s3-verify-tls` in `[stanza.NAME.repo]` | whether to check the certificate of the server: `true`, or `false`, which is not safe | `true` |
| `repo-sftp-host` | | `sftp-host` in `[stanza.NAME.repo]` | the SFTP server | required with `sftp` |
| `repo-sftp-port` | | `sftp-port` in `[stanza.NAME.repo]` | its port | `22` |
| `repo-sftp-user` | | `sftp-user` in `[stanza.NAME.repo]` | the user to log in as | required with `sftp` |
| `repo-sftp-private-key-file` | | `sftp-private-key-file` in `[stanza.NAME.repo]` | the private key of the user | required with `sftp` |
| `repo-sftp-private-key-passphrase` | | `sftp-private-key-passphrase` in `[stanza.NAME.repo]` | the passphrase of the private key | none |
| `repo-sftp-known-hosts-file` | | `sftp-known-hosts-file` in `[stanza.NAME.repo]` | the accepted keys of the server, in the format of OpenSSH | required with `sftp` |
| `repo-retention-full` | `-F` | `retention-full` in `[stanza.NAME.repo]` | how many full backups of each database to keep in each mode, with the backups based on them (see [Expire](#expire)): a number, 1 or more | keep all |
| `repo-expire-auto` | `-E` | `expire-auto` in `[stanza.NAME.repo]` | whether each `backup` then [expires](#expire) the old backups of its database: `true` or `false` | `false` |
| `stanza-key` | `-K` | `[stanza.NAME]` | the key that a stanza has here and in the file of its [agent](#agents): 32 characters or more | required with an agent |
| `agent-address` | `-H` | `address` in `[stanza.NAME.agent]` | the agent on the machine of the Firebird server: a name that its certificate has | none: FBVault uses the server itself |
| `agent-port` | `-O` | `port` in `[stanza.NAME.agent]` | the port of the agent | `8050` |
| `agent-ca-file` | `-S` | `ca-file` in `[stanza.NAME.agent]` | the CA that signs the certificate of the agent | required with an agent |
| `agent-cert-file` | `-I` | `cert-file` in `[stanza.NAME.agent]` | the certificate of this machine, for the agent | required with an agent |
| `agent-key-file` | `-Y` | `key-file` in `[stanza.NAME.agent]` | the key of that certificate | required with an agent |

Each command requires only the settings it uses:

| Command | Requires, besides `stanza` | With an [agent](#agents) |
|---|---|---|
| `list`, `verify`, `status`, `cancel`, `delete`, `expire`, `restore --list-files` | nothing | nothing |
| `info` | `sql-dsn` | `stanza-key`, `agent-ca-file`, `agent-cert-file`, `agent-key-file` |
| `backup`, `restore`, `stanza-create`, `stanza-unlock` | `sql-dsn`, `spool-path` | the same as `info` |

`agent` has [settings of its own](#agents).

A setting `repo-s3-*` without `repo-type = "s3"`, or `repo-sftp-*` without `repo-type = "sftp"`, is an error.

Give `sql-password`, `stanza-key`, `repo-s3-key-secret` and `repo-sftp-private-key-passphrase` as environment variables, or in a configuration file that only the user running FBVault can read: other users of the host can see the flags of a running command.

### Encrypted connections

FBVault encrypts its connections to the Firebird server if the server can, as it does by default. With `sql-dsn-encrypt = "enabled"`, it also accepts a connection that is not encrypted: because the server has `WireCrypt = Disabled` in its `firebird.conf`, or because someone on the network interferes. If FBVault reaches the server over a network that you don't trust, set `required`: the commands then fail instead, before they send any request.

Even with `required`, someone who pretends to be the server can ask FBVault to log in with the old method `Legacy_Auth`, and get a weak hash of the password, from which it can be found. On such a network use an [agent](#agents), whose connection is always encrypted and authenticated, with `sql-dsn` on its own machine.

### Spool folder

The Firebird server, not FBVault, writes backups and reads them back for a restore, so both must reach one folder. It can be a local folder when they run on the same host, or a network share otherwise. If they see it at different paths, set `spool-path` to the server's and `spool-local-path` to FBVault's.

Both the user of the Firebird server and the one running FBVault must read, write and delete files there. Being able to write in the folder is not enough: Firebird creates its files with the mode `0660`, for its own user and group only. Use a folder of its own, not the one of the databases, and give both users access to it, with a default ACL for the files to come:

```sh
sudo mkdir -p /srv/firebird/spool
sudo setfacl -m u:firebird:rwx,u:backup:rwx -m d:u:firebird:rwx,d:u:backup:rwx /srv/firebird/spool
```

Here the server runs as `firebird` and FBVault as `backup`. If Firebird runs in a container, use the UID it has there instead of the name: `84` for the user `firebird` of the official image, though its server runs as root by default, and root needs no entry. `stanza-create` checks the access in both directions.

The spool folder needs room for the largest database, uncompressed, and for a restore also for the other backups of the chain, uncompressed too.

### Agents

An agent lets FBVault back up a Firebird server on another machine without a shared folder. `fbvault agent` runs on the machine of the Firebird server; all the other commands run on the machine of the repository, and contact it. The two authenticate each other with TLS certificates, and each stanza has a key, the same on both. Make one with `openssl rand -hex 32`.

On the machine of the Firebird server:

```toml
[tls-agent]
address = "0.0.0.0"
port = 8050
ca-file = "/etc/fbvault/tls/ca.crt"
cert-file = "/etc/fbvault/tls/sales.crt"
key-file = "/etc/fbvault/tls/sales.key"

[stanza.sales]
stanza-key = "KEY-OF-SALES"
sql-dsn = "backup@localhost:3050"
sql-password = "PASSWORD"
spool-path = "/srv/firebird/spool"
allow-restore = true
```

On the machine of the repository:

```toml
[stanza.sales]
stanza-key = "KEY-OF-SALES"

[stanza.sales.agent]
address = "sales.example.com"
port = 8050
ca-file = "/etc/fbvault/tls/ca.crt"
cert-file = "/etc/fbvault/tls/repository.crt"
key-file = "/etc/fbvault/tls/repository.key"

[stanza.sales.repo]
path = "/srv/fbvault/repo"
```

These are the settings of `agent`. Those of the table `[tls-agent]` are also flags of the command and variables, such as `FBVAULT_TLS_AGENT_PORT`:

| Setting | Short | In the file | Meaning | Default |
|---|---|---|---|---|
| `tls-agent-address` | `-a` | `address` in `[tls-agent]` | the address to listen on | `localhost` |
| `tls-agent-port` | `-p` | `port` in `[tls-agent]` | the port to listen on | `8050` |
| `tls-agent-ca-file` | `-s` | `ca-file` in `[tls-agent]` | the CA that signs the certificate of the machine of the repository | required |
| `tls-agent-cert-file` | `-i` | `cert-file` in `[tls-agent]` | the certificate of the agent | required |
| `tls-agent-key-file` | `-y` | `key-file` in `[tls-agent]` | the key of that certificate | required |
| `allow-restore` | | `[stanza.NAME]`, only there | whether the agent accepts restores of the stanza: `true` or `false` | `false` |

`agent` serves all the stanzas of its file that have a `stanza-key`, and ignores the others. It takes their settings only from the file: `--stanza` and the settings of a stanza are errors as flags or variables, also `FBVAULT_SQL_PASSWORD`.

Each setting of a stanza with an agent belongs on one of the two machines, and is an error on the other; only `stanza-key` is on both:

- on the machine of the Firebird server, in the stanzas that the agent serves: `sql-dsn`, `sql-password`, `sql-dsn-encrypt`, `spool-path`, `spool-local-path`, `data-path`, `data-local-path` and `allow-restore`
- on the machine of the repository: all the others, such as `mode`, `compress-type`, `lock-path` and those of the repository

Without `allow-restore`, the machine of the repository can only make backups and read: the agent refuses a restore before anything is sent. With it, that machine can create databases wherever the Firebird server can write, though never over an existing one, so enable it only where you want this, or only when you need a restore. The agent logs each restore.

The commands other than `agent` refuse a stanza that has a `stanza-key` but no `agent-address`, so nobody makes a backup outside the repository by mistake on the machine of the Firebird server.

Start the agent on the machine of the Firebird server, by hand as here, or as a [service](#rpm-and-deb-packages) or a [container](#agent-in-a-container):

```text
$ fbvault agent
time=2026-12-29T23:13:14.550+01:00 level=INFO msg="agent started" address=0.0.0.0:8050 stanzas=[sales]
```

It runs until Ctrl-C or `SIGTERM`, and then ends with exit code `0`. It reads the configuration file and the certificates when it starts: restart it after changing them. It logs a warning for each client that it refuses. The client gets the same error whether the stanza doesn't exist, has no `stanza-key` or has another one; only the log of the agent tells more. It also logs the requests that fail.

A command waits for the server as long as it does without an agent, but fails if the agent itself doesn't answer for 30 seconds. If the command is interrupted, or its machine disappears, the agent stops what it was doing for it: it deletes the files of a backup or a restore from its spool folder, and unlocks the database of an archive one. When the agent itself is told to stop, it does this first, so give it time to end. If it is killed, the next `backup` or `restore` deletes the files, and the next `backup` of the database unlocks it, as for a [command that is killed](#archive-backups).

Commands with different repositories can use the same stanza of an agent at the same time: each repository has its own [lock](#concurrent-commands), and the agent deletes from the spool folder only files that it is not using. Without an agent this is not safe: if two repositories share a spool folder, give their stanzas different names.

Both machines must have the same version of the protocol between them, which the same version of FBVault always has; otherwise the command fails and says so.

#### Certificates

Each machine has a certificate and its key, and the CA that signs the certificate of the other. A public CA is not suitable for the machine of the repository, since the agent accepts every certificate that the CA signs: use one of your own. The certificate of the agent must have its `agent-address` as a name (`subjectAltName`), and be for servers; that of the machine of the repository must be for clients (`extendedKeyUsage`).

With OpenSSL 3 or later, these commands make a CA and the two certificates, good for both uses:

```sh
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -days 3650 \
  -subj "/CN=FBVault CA" -keyout ca.key -out ca.crt
for name in sales.example.com repository.example.com; do
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -days 825 -subj "/CN=$name" \
    -addext "subjectAltName=DNS:$name" -addext "basicConstraints=critical,CA:FALSE" \
    -addext "extendedKeyUsage=serverAuth,clientAuth" -CA ca.crt -CAkey ca.key -keyout "$name.key" -out "$name.crt"
done
```

If `agent-address` is an IP address, write `IP:` instead of `DNS:`. Copy to each machine `ca.crt` and its own two files, readable only by the user that runs FBVault, and keep `ca.key` elsewhere: whoever has it can make certificates that both machines trust.

## Commands

### Create

`stanza-create` prepares the repository for one Firebird server. Add the stanza to the [configuration file](#configuration), then run the command once, before the first backup:

```text
$ fbvault --stanza fb01 stanza-create
```

It has no flags of its own. It connects to the server, checks that both Firebird and FBVault can use the [spool folder](#spool-folder), and creates the folders of the stanza in the repository. For the check, the server restores a file of one page in the spool folder, which FBVault then deletes; it touches no database. It doesn't save settings there: every command reads them from the configuration file, environment variables and flags.

Running it again repeats the checks and keeps the backups, which is useful after changing the settings.

If the stanza has an [agent](#agents), the agent makes the checks on its machine, with its settings, and the folders are created in the repository here. Its errors start with `the agent` and its address, and the paths in them are those of its machine.

### Backup

```text
$ fbvault --stanza fb01 backup --db Sales --type full
$ fbvault --stanza fb01 backup --db Sales
$ fbvault --stanza fb01 backup --db Sales --type incr
$ fbvault --stanza fb01 --mode logical backup --db Sales
```

| Flag | Meaning |
|---|---|
| `-d`, `--db NAME` | the database: an alias in the server's `databases.conf`, or its path on the server; required |
| `-t`, `--type full\|diff\|incr` | the type of a `physical` backup; default `diff` |

The setting `mode` says how the backup is made:

| Mode | How | Good for |
|---|---|---|
| `physical` | the server copies the pages of the database with `nbackup`: all of them or only those changed | regular backups |
| `logical` | the server exports the contents of the database with `gbak` | moving to a newer version of Firebird, or rebuilding the database |
| `archive` | FBVault locks the database, copies its file, and unlocks it | large databases, when FBVault can read their files: the backup doesn't go through the spool folder |

A `logical` or `archive` backup is always complete, so `--type` is an error with these modes, with exit code `2`. The modes can be mixed: `diff` and `incr` look only at the `physical` backups, and the others don't disturb their chains.

These are the types of a `physical` backup:

| Type | Contains | `nbackup` level | Needs to restore |
|---|---|---|---|
| `full` | the whole database | 0 | nothing else |
| `diff` | the pages changed since the last full backup | 1 | that full backup |
| `incr` | the pages changed since the last backup, of any type | one more than that backup | that backup, and all those it needs |

The database stays online. The Firebird server makes the backup with `nbackup`, through its Services API, and writes it to the spool folder. FBVault then stores it in the repository with its SHA-256 checksum, compressed if `compress-type` says so, and deletes it from the spool folder.

Each backup has an ID, made of its start time in UTC and its type: `20261217-150000F` is a full backup, and `20261217-150000F_20261218-150000D` a differential one based on it. An incremental backup ends in `I`, and its ID also starts with that of the full backup of its chain: `20261217-150000F_20261219-150000I`. A logical backup ends in `L`, and an archive one in `A`: `20261217-150000L`.

The Firebird user that makes the backup must be `SYSDBA` or the owner of the database. From Firebird 4, a user with the system privilege `USE_NBACKUP_UTILITY` can make a physical one too, and one with `USE_GBAK_UTILITY` a logical one.

A database made of more than one file (`select count(*) from rdb$files` is not 0) can be backed up only in `logical` mode. `nbackup` copies just its first file, so the other modes refuse it. FBVault 0.1.0 did not notice, and stored incomplete backups of such databases; `restore` refuses them.

A differential backup needs a full one to start from. If the repository has none yet, `diff` makes a full backup instead and logs a warning. Firebird always starts from the last level 0 backup of the database, whoever made it, so if someone has run `nbackup` by hand in the meantime, the repository doesn't have the backup that the differential one would need. In that case `diff` fails and asks for a new full backup.

An incremental backup continues the chain from the newest backup in the repository, whatever its type. With a full backup on Sunday and an incremental one on each other day, that of Wednesday contains only the changes since Tuesday, and restoring it takes the four backups from Sunday to Wednesday. Incremental backups are smaller than differential ones, but if one is damaged, all the later ones of its chain are useless. A `diff` starts again from the full backup, so making one now and then keeps the chains short: the `incr` after it is based on it.

Without a full backup in the repository, `incr` makes one too. It fails, and stores nothing, if Firebird doesn't start from the newest backup in the repository: for example because someone made one by hand, a backup was cancelled or deleted, or the database was restored. The error then says which type to make instead. If that is `diff` and it fails too, make a full backup.

Other programs can keep working on the database during a backup, as long as they connect through the server. A program that opens the file directly, with Firebird's embedded engine, locks it, and the backup fails with `Database already opened with engine instance, incompatible with current`. To avoid this, close that program and connect with the server's name before the path: `isql localhost:/srv/firebird/sales.fdb`, not `isql /srv/firebird/sales.fdb`.

#### Backups through an agent

If the stanza has an [agent](#agents), the server writes the backup to the spool folder of its machine, and for an `archive` one the agent reads the file of the database there. The agent compresses the data as the `compress-type` of the machine of the repository says, and sends it with its SHA-256 checksum. The backup is added to the repository only if all of it has arrived and has that checksum. The other settings, the types and the errors are the same, and a chain can have backups made with and without an agent.

During an `archive` backup the database stays locked until all the data has arrived, so the slower the network, the longer the `.delta` file grows: check the room in the folder of the database, or use `physical`, which locks nothing while it sends the data.

#### Logical backups

The server writes the export to the spool folder, and FBVault stores it as it does with the others. Its size depends on the data, not on the size of the database file. Restoring it creates the database again and rebuilds its indexes, so it takes longer than restoring a physical backup. It can be restored on the same version of Firebird or on a newer one, but an older one may refuse it.

#### Archive backups

FBVault asks the server where the database file is, locks the database, copies the file to the repository, and unlocks it. Programs can keep working meanwhile: the server writes the changes to a file next to the database, with the extension `.delta`, and merges them at the unlock. The folder of the database needs room for it.

FBVault must be able to read the file of the database. If it sees the folder at another path than the server, for example because it runs in a container, set `data-path` to the server's and `data-local-path` to its own. As in the [spool folder](#spool-folder), Firebird's files are only for its own user, so give read access to the user of FBVault, for the files that exist and those to come:

```sh
sudo setfacl -R -m u:backup:rX -m d:u:backup:rX /srv/firebird/data
```

The database is unlocked also if the copy fails or is cancelled. FBVault waits for the unlock as long as it takes, since merging a large `.delta` file can be slow, but gives up if the server answers nothing at all for 2 minutes.

If FBVault gives up, is killed or loses the server before it can do so, the database stays locked and the `.delta` file grows: the next `backup` of that database unlocks it first, and logs a warning. To unlock it at once, run [`stanza-unlock`](#unlock), or `ALTER DATABASE END BACKUP` in `isql`. If someone else has locked the database, `backup` fails and leaves it as it is.

Don't unlock the database during the copy: the server would change the file while FBVault reads it. If someone does, `backup` fails and doesn't store the copy.

#### Encrypted databases

If the database is encrypted, its physical and archive backups are encrypted too. FBVault doesn't store the key, so keep it safe: without it you can't open the restored database.

### Restore

```text
$ fbvault --stanza fb01 restore --db Sales --target /srv/firebird/data/sales_restored.fdb
$ fbvault --stanza fb01 restore --db Sales --set 20261217-150000F --list-files
```

| Flag | Meaning |
|---|---|
| `-d`, `--db NAME` | the database, as it was named in the backup; required |
| `-s`, `--set ID` | the backup to restore; default the latest, of any mode |
| `-t`, `--target PATH` | where the server creates the database; default its original path |
| `-f`, `--list-files` | print the paths of the files of the backup chain in the repository, one for each line, and restore nothing; with a repository [on S3](#repository-on-s3), their URLs, such as `s3://backups/fbvault/...`; [on SFTP](#repository-on-sftp), such as `sftp://fbvault@backup.example.com:22/srv/backup/...` |

FBVault finds the backups the chosen one needs, back to the full one, checks their checksums, and copies them to the spool folder; the Firebird server then restores them from there, with `gbak` if the backup is logical and with `nbackup` otherwise. The setting `mode` doesn't matter here: the repository knows how each backup was made. The database goes back to the moment of the chosen backup: later changes are not in it.

A restore never overwrites a database: if the target exists, the command fails. If the server fails during a restore, for example because its disk is full, it can leave an incomplete database at the target: delete it before trying again. To replace a database, restore it to a new path, check it, then point its alias in `databases.conf` to the new file.

Once a restored database has taken the place of the original, make a new full backup of it. Firebird records a backup in the history of the database only when it is complete, so the restored copy doesn't know the backup it comes from. If that was a full one, the next `diff` is based on an older full backup, which may expire sooner, or fails if there is none; `incr` fails after any restore.

#### Restores through an agent

If the stanza has an [agent](#agents), its file must have `allow-restore = true` for it; otherwise `restore` fails and sends nothing. Each backup of the chain is checked while it is read from the repository, sent compressed as `compress-type` says, however it is stored, and checked again by the agent, which writes it to the spool folder of its machine. The server starts only when the whole chain has arrived. `--target` is a path on the machine of the Firebird server. A backup made through an agent can be restored without one, and the reverse.

### Security database

The users of a Firebird server and their password data are in its security database, which `databases.conf` calls `security.db`. The backups of the other databases don't contain them, so back it up too:

```text
$ fbvault --stanza fb01 backup --db security.db --type full
```

With its default configuration, Firebird 3 and 5 refuse with `no permission for remote access to database security.db`. To allow it, set `RemoteAccess = true` in the entry `security.db` of the server's `databases.conf`, and restart the server. Firebird blocks this access to protect the users, so do it only if none but trusted hosts can reach the server. Protect the repository as well, since these backups contain the password data.

If you prefer not to allow it, stop the server and back up the file on its host, without FBVault: copy it, or run `nbackup -U SYSDBA -B 0 security.db <file>` or `gbak -b -user SYSDBA security.db <file>`. While the server runs in its default mode, `Super`, it keeps the file locked and these two commands fail; a plain copy made then could be damaged.

The server always uses this database, so it can't be restored in place. Restore it to a new path instead:

```text
$ fbvault --stanza fb01 restore --db security.db --target /srv/firebird/data/security_restored.fdb
```

Then stop the server, keep a copy of its security database (`security3.fdb`, `security4.fdb` or `security5.fdb`, after the version of Firebird), and put the restored file in its place, with the same owner and permissions. Once the server is running again, it has the users and passwords of the moment of the backup, including that of `SYSDBA`. Then make a new full backup, as after [any restore](#restore) that replaces a database.

### List

```text
$ fbvault --stanza fb01 list
DATABASE  ID                                 MODE      TYPE  START                 DURATION  SIZE     STORED
Sales     20261217-150000F                   physical  full  2026-12-17T15:00:00Z  42s       1.8 GiB  412 MiB
Sales     20261217-150000F_20261218-150000D  physical  diff  2026-12-18T15:00:00Z  3s        96 MiB   21 MiB
Sales     20261217-150000F_20261219-150000I  physical  incr  2026-12-19T15:00:00Z  1s        12 MiB   3 MiB
Sales     20261220-150000L                   logical   full  2026-12-20T15:00:00Z  1m5s      1.1 GiB  300 MiB
```

| Flag | Meaning |
|---|---|
| `-d`, `--db NAME` | only the backups of this database, as it was named in the backup; default all the databases of the stanza |
| `-o`, `--output text\|json` | the format; default `text` |

`list` reads only the repository: it doesn't connect to the server and takes no lock. Backups are sorted by database, then by start time, in UTC. `SIZE` is the size of the backup before compression, `STORED` its size in the repository. Without backups it prints only the header, or `[]`.

With `--output json` it prints an array with an object for each backup, which has what `backup.json` has: `id`, `mode`, `type`, `database`, `based-on` (the backup just before it in the chain; not for `full`), `guid` (not for `logical`), `server`, `start`, `stop`, `file`, `compress-type`, `size` and `stored-size` in bytes, and `sha256`.

### Info

```text
$ fbvault --stanza fb01 info Sales
NUMBER  LEVEL  TIME                  GUID                                    BACKUP
1       0      2026-12-17T15:00:01Z  {5E2DD981-A4E5-4164-A2D6-2ECABE22F9D1}  20261217-150000F
2       0      2026-12-18T08:12:40Z  {CBFE793E-6C7C-47D0-A5BD-E0F567CBF4BB}  -
```

The argument is the database, an alias or its path on the server, as it was named in the backup; required.

| Flag | Meaning |
|---|---|
| `-o`, `--output text\|json` | the format; default `text` |

Firebird records each run of `nbackup` on a database, whoever made it, in the system table `RDB$BACKUP_HISTORY`. `info` connects to the database, reads that table and looks for each backup in the repository: `BACKUP` is its ID, or `-` if it isn't there under this database name, because it was made outside FBVault, failed or was deleted. In the example, the next `diff` would fail, since the last level 0 backup isn't in the repository. `info` takes no lock and changes nothing.

`TIME` is in UTC. Firebird 3 records the local time of the server without its time zone, so FBVault converts it with the current offset of the server: times from the other side of a daylight saving change are off by an hour. It also writes GUIDs in that table with their bytes in another order; `info` shows them as `list` and later versions do. With `--output json` it prints an array of objects with `number`, `level`, `time`, `guid`, `scn`, `file` (the path the server wrote to) and `backup`, which is `null` for `-`.

The output is the same through an [agent](#agents).

### Verify

```text
$ fbvault --stanza fb01 verify
DATABASE  ID                                 MODE      TYPE  RESULT    MESSAGE
Sales     20261217-150000F                   physical  full  ok
Sales     20261217-150000F_20261218-150000D  physical  diff  damaged   the checksum doesn't match
Sales     20261217-150000F_20261219-150000I  physical  incr  unusable  it needs 20261217-150000F_20261218-150000D
Sales     20261220-150000L                   logical   full  ok
$ fbvault --stanza fb01 verify --db Sales --set 20261217-150000F
```

| Flag | Meaning |
|---|---|
| `-d`, `--db NAME` | only the backups of this database, as it was named in the backup; default all the databases of the stanza |
| `-s`, `--set ID` | only this backup, and those it needs to be restored; needs `--db` |
| `-o`, `--output text\|json` | the format; default `text` |

`verify` reads the backups in the repository from beginning to end, and compares their size and SHA-256 checksum with those recorded when they were made. It goes on after one that is damaged or that it can't read, and prints the result of each, in the order of [`list`](#list):

| Result | Meaning |
|---|---|
| `ok` | the backup, and those it needs, are as they were made |
| `damaged` | its data or its `backup.json` is damaged or missing |
| `unusable` | it is not damaged, but one that it needs is damaged or missing, so it can't be restored |
| `unreadable` | FBVault could not read it, or one that it needs, so it can't tell whether it is good |

A backup is `unreadable` if FBVault has no permission to read its file or, with a repository [on S3](#repository-on-s3) or [on SFTP](#repository-on-sftp), if the connection is lost and FBVault can't go on, or the server refuses the request: the message says why. Don't delete it: solve the problem, and verify it again with `--set`. If the repository doesn't answer at all any more, `verify` doesn't try the backups that are left, and shows them as `unreadable` too.

If every result is `ok`, or there are no backups, the exit code is `0`; otherwise it is `1`, so a scheduled job can tell.

It reads only the repository: it doesn't connect to the server, needs no room in the spool folder, and changes nothing. It takes no lock, so backups can run meanwhile; a backup that is deleted before its turn, or while it is read, is left out. With large backups it takes long: it logs each one as it starts to read it, and Ctrl-C stops it.

With `--output json` it prints an array with an object for each backup: `database`, `id`, `mode` and `type` (`null` if `backup.json` is damaged; `-` in the table), `result`, and `message` (empty if it is `ok`).

`verify` finds files that have changed since the backup. It can't tell whether Firebird can use them: for that, restore a backup to a new path now and then.

### Status

```text
$ fbvault --stanza fb01 status
STARTED               COMMAND  DATABASE  STATE      DURATION  MESSAGE
2026-12-18T15:00:00Z  backup   Sales     running    2m10s     the server is making the backup
2026-12-17T18:30:00Z  restore  Sales     cancelled  41s       copying the backup to the spool folder
2026-12-17T15:00:00Z  backup   Sales     completed  42s       20261217-150000F
```

| Flag | Meaning |
|---|---|
| `-o`, `--output text\|json` | the format; default `text` |

`status` shows the backups and restores of the stanza, the newest first: the running one, if any, and the last ones that ended. The repository keeps the last 20. `STATE` is one of:

| State | Meaning | `MESSAGE` |
|---|---|---|
| `running` | it is running now | what it is doing |
| `completed` | it succeeded | the ID of the backup made or restored |
| `failed` | it failed | the error |
| `cancelled` | `cancel`, Ctrl-C or the signal `SIGTERM` stopped it | what it was doing |
| `interrupted` | its process died, for example because it was killed or the host restarted | what it was doing |

If a backup or a restore succeeds but its record can't be written, for example because the disk of the repository is full, the command logs a warning and ends with exit code `0`; `status` may then show it as `interrupted`. [`list`](#list) shows which backups are stored.

`status` reads only the repository: it doesn't connect to the server and takes no lock. With `--output json` it prints an array of objects with `command`, `database`, `state`, `started`, `ended` (`null` if it is running or was interrupted), `message`, `backup` (the ID, or `null`), and `host` and `pid` of its process.

### Cancel

```text
$ fbvault --stanza fb01 cancel
```

It has no flags of its own. It asks the running backup or restore of the stanza to stop, waits until it has, and fails if none is running or if it ends by itself first. It works through the repository, so it can run on another host or in another container. The cancelled command deletes its files from the spool folder, stores nothing in the repository, and ends with exit code `1`. Ctrl-C and `SIGTERM` do the same.

A second Ctrl-C or `SIGTERM` ends the command at once, without cleaning up: `status` then shows it as `interrupted`, and the next `backup` or `restore` cleans up after it. Use it only if the first one is not enough: it can leave the database of an [archive backup](#archive-backups) locked.

Firebird has no way to stop `nbackup`, so if the server is already working, it goes on by itself to the end.

After a cancelled backup, the database stays online and nothing is left behind, but another backup of that database fails until the server has finished. Firebird also records the cancelled backup in its history, so if it was a full one, the next `diff` fails and asks for a new full backup. An `incr` can fail too, if it would be based on the cancelled backup, and its error says which type to make instead.

The same is true of `gbak`, for a logical backup or restore. Cancelling an archive backup leaves nothing running on the server: FBVault stops the copy and unlocks the database, which it waits for.

After a cancelled restore, the server can leave a database at the target, complete or not. Wait until the server has finished, then delete it.

### Delete

```text
$ fbvault --stanza fb01 delete --db Sales --set 20261217-150000F_20261218-150000D
$ fbvault --stanza fb01 delete --db Sales --set 20261217-150000F --cascade
```

| Flag | Meaning |
|---|---|
| `-d`, `--db NAME` | the database, as it was named in the backup; required |
| `-s`, `--set ID` | the backup to delete; required |
| `-c`, `--cascade` | delete also the backups that need it |

A differential or incremental backup is useless without those it is based on. Without `--cascade`, deleting a backup that others need, directly or not, fails and prints which they are. With it they are deleted too, the newest first. `delete` doesn't ask for confirmation.

`delete` works only on the repository, and doesn't connect to the server. The backup stays in the history that Firebird keeps, where [`info`](#info) shows it without an ID. After deleting the last full backup made of a database, `diff` needs a new full one; after deleting the last differential one, `incr` may need a new `diff`.

### Expire

```text
$ fbvault --stanza fb01 --repo-retention-full 4 expire --dry-run
$ fbvault --stanza fb01 --repo-retention-full 4 expire
```

| Flag | Meaning |
|---|---|
| `-d`, `--db NAME` | only the backups of this database; default all the databases of the stanza |
| `-n`, `--dry-run` | print the backups it would delete, as [`list`](#list) does, and delete nothing |

For each database, `expire` keeps the newest full backups, as many as `repo-retention-full` says, and all the backups of their chains. It deletes the others, so a chain is kept or deleted as a whole. Each [mode](#backup) has its own count: with `repo-retention-full = 2`, it keeps the last two physical full backups with their chains, the last two logical backups and the last two archive ones, so a logical backup never makes a physical chain expire. With one full backup a week and `repo-retention-full = 4`, for example, there are always at least three weeks to go back to. A database that is no longer backed up keeps its last backups.

Without `repo-retention-full`, `expire` deletes nothing and ends with exit code `2`.

By default `backup` doesn't delete old backups: run `expire` after it, for example from the same scheduled job. Or have each `backup` do it, with the setting `repo-expire-auto`:

```toml
[stanza.fb01.repo]
retention-full = 4
expire-auto = true
```

After each successful `backup`, the old backups of the same database expire, as if you had run `expire --db`; those of other databases stay. If the backup fails or is cancelled, or the database has a [damaged backup](#damaged-files), nothing is deleted. To change this for a single backup, use `--repo-expire-auto` to turn it on, or `--repo-expire-auto=false` to turn it off.

`repo-expire-auto` needs `repo-retention-full`: without it, `backup` ends with exit code `2` before it starts. If the backup succeeds but an old one can't be deleted, the command ends with exit code `1`, and the error says that the new backup is stored. [`status`](#status) then shows the backup as `completed`.

Like `delete`, it works only on the repository.

### Unlock

```text
$ fbvault --stanza fb01 stanza-unlock
$ fbvault --stanza fb01 stanza-unlock --force
$ fbvault --stanza fb01 stanza-unlock --force --timeout 10m
```

| Flag | Meaning |
|---|---|
| `-f`, `--force` | end the command that holds the lock |
| `-t`, `--timeout DURATION` | with `--force`: how long to wait before killing the command, such as `45s` or `10m`; default `30s` |

`stanza-unlock` frees a stanza that stays [locked](#concurrent-commands). The lock never outlives its command, so this happens only if a command is still running but stuck, for example on a network share that doesn't answer. Try [`cancel`](#cancel) first, if it is a backup or a restore.

If a command holds the lock, `stanza-unlock` fails and says which one, with its host and PID. With `--force` it ends that command: it sends `SIGTERM`, so that the command can clean up, and `SIGKILL` if it still runs after `--timeout`. An archive backup may be merging a large `.delta` file, which takes longer than the default: give it more time. With `--timeout 0` it is killed at once. It must run on the same host, as the same user or as root; otherwise it changes nothing, and fails. `--timeout` without `--force` is an error, with exit code `2`.

If the lock is in a [bucket](#repository-on-s3) or on an [SFTP server](#repository-on-sftp), `--force` works from any host: it asks the command to stop, which looks for this every 15 seconds and then cleans up. After `--timeout` it takes the lock from it. A command that still runs then finds out within 15 seconds, and stops; a killed one is gone already, so a short `--timeout` is enough.

Once no command holds the lock, it takes the lock itself and unlocks the databases that a killed [archive backup](#archive-backups) left locked, as the next `backup` would. It connects to the Firebird server only if there are any. If there is nothing to do, it succeeds.

The next `backup` or `restore` deletes what the ended command left in the spool folder and in the repository.

### Concurrent commands

`stanza-create`, `backup`, `restore`, `delete`, `expire` and `stanza-unlock` lock the stanza, so only one of them runs on it at a time. A second one doesn't wait: it fails with exit code `1`, and says which command has the lock, with its host and PID. Commands on different stanzas don't block each other, and commands that only read the repository, such as `list`, `verify`, `status`, `restore --list-files` and `expire --dry-run`, take no lock.

The lock is a locked file in the repository, or in `lock-path` if it is set. The system releases it when the command ends, even after a crash; if a command is stuck, see [Unlock](#unlock). A lock in `lock-path` protects only from commands that use the same folder.

If the repository is [on S3](#repository-on-s3) or [on SFTP](#repository-on-sftp), the lock is on the server, as an object or as a folder of small files, unless `lock-path` is set, and protects from the commands of every host. The command that has it renews it every 15 seconds. If the command is killed, the lock expires after 60 seconds without a renewal; to free the stanza at once, run [`stanza-unlock --force`](#unlock). A command that can't reach the server for 45 seconds has lost its lock: it stops, and stores nothing. For up to 60 seconds, `status` shows a killed job as `running`.

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
