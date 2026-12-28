# Changelog

All notable changes to FBVault are recorded in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and the versions follow [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- The command line, with its global flags, help and exit codes. `version` and `help` work; `backup`, `restore` and
  `stanza-create` check their flags, but are not implemented yet.
- Settings are read from the command-line flags, the `FBVAULT_*` environment variables and the TOML configuration file, in
  this order, with a table for each stanza.
