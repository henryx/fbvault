# packaging/build.sh replaces the version of the package and that of the binary,
# which differ for a pre-release (0.1.0~rc.1 and 0.1.0-rc.1).
%global binary_version %{version}

# The binary is static and stripped, as that of the releases.
%global debug_package %{nil}

Name:           fbvault
Version:        0.6.1
Release:        1%{?dist}
Summary:        Back up and restore Firebird databases

# FBVault is Apache-2.0. The Go modules linked in the binary are MIT
# (BurntSushi/toml, alecthomas/kong, nakagami/chacha20, nakagami/firebirdsql,
# and the xxhash of klauspost/compress), BSD-3-Clause (kardianos/osext,
# klauspost/compress, kr/fs, nyarla/go-crypt, golang.org/x/crypto,
# golang.org/x/sys, golang.org/x/text) or BSD-2-Clause (pkg/sftp).
License:        Apache-2.0 AND MIT AND BSD-3-Clause AND BSD-2-Clause
URL:            https://github.com/henryx/fbvault
Source0:        fbvault-%{binary_version}.tar.gz
Source1:        fbvault-%{binary_version}-vendor.tar.gz

ExclusiveArch:  %{golang_arches}
BuildRequires:  golang >= 1.27
BuildRequires:  go-rpm-macros
BuildRequires:  systemd-rpm-macros
%{?systemd_ordering}

%description
FBVault makes full, differential and incremental backups of Firebird databases
with nbackup, through the Services API of the server, and keeps them with their
checksums, and compressed if asked, in a repository. It restores a database from
its backup chain, and expires the old backups. It can also make logical backups,
with gbak, and copies of the database file. It is inspired by pgBackRest.

%prep
%autosetup -n fbvault-%{binary_version} -a 1 -N

%build
export CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off GOFLAGS=-mod=vendor
go build -trimpath -ldflags "-s -w -X main.version=%{binary_version}" -o fbvault ./cmd/fbvault

%install
install -Dpm 0755 fbvault %{buildroot}%{_bindir}/fbvault
install -Dpm 0644 docs/fbvault.1 %{buildroot}%{_mandir}/man1/fbvault.1
install -d %{buildroot}%{_sysconfdir}/fbvault
install -Dpm 0644 packaging/systemd/fbvault-agent.service %{buildroot}%{_unitdir}/fbvault-agent.service
install -Dpm 0644 packaging/systemd/fbvault.conf %{buildroot}%{_sysusersdir}/fbvault.conf
# The licences of the modules, in their folders.
find vendor -type f \( -iname 'LICENSE*' -o -iname 'COPYING*' -o -iname 'NOTICE*' -o -iname 'PATENTS*' \) \
	-exec install -Dpm 0644 {} %{buildroot}%{_licensedir}/fbvault/{} \;

%check
export CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off GOFLAGS=-mod=vendor
go test ./...

%post
%systemd_post fbvault-agent.service

%preun
%systemd_preun fbvault-agent.service

%postun
%systemd_postun_with_restart fbvault-agent.service

%files
%license LICENSE
# From it RPM declares the modules that are bundled.
%license vendor/modules.txt
%{_licensedir}/fbvault/vendor/
%doc README.md CHANGELOG.md
%{_bindir}/fbvault
%{_mandir}/man1/fbvault.1*
%dir %{_sysconfdir}/fbvault
%{_unitdir}/fbvault-agent.service
%{_sysusersdir}/fbvault.conf

%changelog
* Sat Jan 02 2027 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.6.1-1
- Check in stanza-create that an S3 server can keep the lock of a stanza

* Sat Jan 02 2027 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.6.0-1
- Keep the repository on an SFTP server
- Don't warn about cancel at the end of a successful command

* Sat Jan 02 2027 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.5.2-1
- Don't fail after the work if stanza-unlock asked the command to stop

* Sat Jan 02 2027 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.5.1-1
- Don't start with a lock on S3 that expired while the server answered

* Fri Jan 01 2027 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.5.0-1
- Keep the repository in a bucket of Amazon S3, or of a compatible server
- Require encrypted connections to the Firebird server with the setting
  sql-dsn-encrypt
- Go on with verify after a backup that can't be read, and show it as
  unreadable
- Don't store an archive backup if someone else unlocks the database during
  the copy
- Don't fail for a stray file in the repository, or for the record of a job
  made while the clock was ahead
- Keep a new folder of the repository after a power loss

* Wed Dec 30 2026 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.4.1-1
- Keep the spool files that an agent is using when it cleans the folder
- Don't report a stored backup as failed when only the record of its job
  can't be written
- Say why an archive backup can't read the header of the database file
- Update klauspost/compress, which fixes a panic (CVE-2026-116591)

* Wed Dec 30 2026 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.4.0-1
- Back up Firebird servers on other machines through an agent, with the
  service fbvault-agent

* Tue Dec 29 2026 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.3.0-1
- Add the commands verify and stanza-unlock

* Tue Dec 29 2026 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.2.1-1
- Keep working when a file of the repository is damaged
- Don't wait forever for a server that stops answering

* Tue Dec 29 2026 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.2.0-1
- Add incremental, logical and archive backups

* Tue Dec 29 2026 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.1.1-1
- Refuse databases with more than one file, whose backups were incomplete

* Mon Dec 28 2026 Enrico Bianchi <enrico.bianchi@gmail.com> - 0.1.0-1
- First version
