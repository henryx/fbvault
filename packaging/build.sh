#!/bin/sh
# Builds the RPM packages, for RHEL and for Fedora, and the deb package of a
# commit, each in a container of its distribution. The Makefile calls it:
#
#   packaging/build.sh sources             make the source archives
#   packaging/build.sh rpm|deb             build the packages (and the sources)
#   packaging/build.sh versions DESCRIBE   print the RPM and deb versions for an
#                                          output of `git describe --long`
#
# Settings, from the environment: PKG_REF (the commit), PKG_DIR (the output) and
# CONTAINER_TOOL (docker or podman).
#
# The build tools are installed in an image first; then the build runs without
# network, with the Go modules that the source archives have.
set -eu

cd "$(dirname "$0")/.."
PKG_REF=${PKG_REF:-HEAD}
PKG_DIR=${PKG_DIR:-dist/packages}
CONTAINER_TOOL=${CONTAINER_TOOL:-docker}

RHEL_IMAGE=registry.access.redhat.com/ubi10/ubi:latest
FEDORA_IMAGE=docker.io/library/fedora:45
DEB_IMAGE=docker.io/library/debian:13

die() {
	echo "build.sh: $*" >&2
	exit 1
}

# versions DESCRIBE: sets rpm_version and deb_version. A pre-release sorts before
# its version (~), and the commits after a version sort before the next one.
versions() {
	hash=${1##*-g}
	rest=${1%-g*}
	count=${rest##*-}
	base=$(echo "${rest%-*}" | sed 's/^v//; s/-/~/g')
	rpm_version=$base
	deb_version=$base
	if [ "$count" != 0 ]; then
		rpm_version="$base^$count.g$hash"
		deb_version="$base+git$count.g$hash"
	fi
}

# describe: sets commit, the versions of its packages, and version, that of the
# binary, as the Makefile has it.
describe() {
	commit=$(git rev-parse --verify --quiet "$PKG_REF^{commit}") || die "no commit $PKG_REF"
	long=$(git describe --tags --long --match 'v[0-9]*' "$commit" 2>/dev/null) ||
		long="v0.0.0-$(git rev-list --count "$commit")-g$(git rev-parse --short "$commit")"
	versions "$long"
	version=$(git describe --tags --always "$commit" | sed 's/^v//')
}

# archive FILE: packs the standard input, a list of files, always in the same
# way.
archive() {
	LC_ALL=C sort | tar --no-recursion --mtime="@$(git show -s --format=%ct "$commit")" \
		--owner=0 --group=0 --numeric-owner --mode=u+rw,go+r,go-w -cf - -T - | gzip -n > "$1"
}

# sources: makes fbvault-VERSION.tar.gz and fbvault-VERSION-vendor.tar.gz.
sources() {
	out="$PKG_DIR/sources"
	rm -rf "$out"
	mkdir -p "$out"
	out=$(cd "$out" && pwd)
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	git archive --format=tar --prefix="fbvault-$version/" "$commit" | tar -x -C "$tmp"
	(cd "$tmp/fbvault-$version" && go mod vendor)
	# Debian wants the licence of each module in debian/copyright.
	sed -n 's/^# \([^ ]*\) .*/\1/p' "$tmp/fbvault-$version/vendor/modules.txt" | while read -r module; do
		grep -qF "vendor/$module/" "$tmp/fbvault-$version/packaging/debian/copyright" ||
			die "packaging/debian/copyright has no licence for $module"
	done
	root=$PWD
	cd "$tmp"
	GIT_DIR="$root/.git"
	export GIT_DIR
	find "fbvault-$version" -path "fbvault-$version/vendor" -prune -o -print | archive "$out/fbvault-$version.tar.gz"
	# dpkg-source wants the folder of the component as the only one at the top.
	cd "fbvault-$version"
	find vendor | archive "$out/fbvault-$version-vendor.tar.gz"
	unset GIT_DIR
	cd "$root"
}

# in_container IMAGE FOLDER SCRIPT: runs SCRIPT without network, as the current
# user, with the sources in /sources and FOLDER of the packages in /out.
in_container() {
	mkdir -p "$PKG_DIR/$2"
	user="--user=$(id -u):$(id -g)"
	if [ "$(basename "$CONTAINER_TOOL")" = podman ]; then
		user="$user --userns=keep-id"
	fi
	# shellcheck disable=SC2086 # user has more than one option
	"$CONTAINER_TOOL" run --rm --network none $user -e HOME=/tmp \
		-e VERSION="$version" -e RPM_VERSION="$rpm_version" -e DEB_VERSION="$deb_version" \
		-e SOURCE_DATE_EPOCH="$(git show -s --format=%ct "$commit")" \
		-v "$(cd "$PKG_DIR/sources" && pwd):/sources:ro,z" \
		-v "$(cd "$PKG_DIR/$2" && pwd):/out:z" \
		"$1" sh -euc "$3"
}

build_rpm() {
	rm -rf "$PKG_DIR/rpm"
	build_rpm_in rhel "$RHEL_IMAGE"
	build_rpm_in fedora "$FEDORA_IMAGE"
}

# build_rpm_in NAME IMAGE: builds the RPM package of a distribution.
build_rpm_in() {
	"$CONTAINER_TOOL" build -t "fbvault-build-rpm-$1" - <<-END
		FROM $2
		RUN dnf -y install golang go-rpm-macros systemd-rpm-macros rpm-build && dnf clean all
	END
	# shellcheck disable=SC2016 # the variables are those of the container
	in_container "fbvault-build-rpm-$1" rpm '
		mkdir -p /tmp/rpmbuild/SPECS /tmp/rpmbuild/SOURCES
		cp /sources/* /tmp/rpmbuild/SOURCES
		tar -xzOf "/sources/fbvault-$VERSION.tar.gz" "fbvault-$VERSION/packaging/rpm/fbvault.spec" |
			sed -e "s/^Version:.*/Version:        $RPM_VERSION/" \
				-e "s/^%global binary_version .*/%global binary_version $VERSION/" > /tmp/rpmbuild/SPECS/fbvault.spec
		rpmbuild -ba --define "_topdir /tmp/rpmbuild" /tmp/rpmbuild/SPECS/fbvault.spec
		cp /tmp/rpmbuild/RPMS/*/*.rpm /tmp/rpmbuild/SRPMS/*.rpm /out'
}

build_deb() {
	rm -rf "$PKG_DIR/deb"
	"$CONTAINER_TOOL" build -t fbvault-build-deb - <<-END
		FROM $DEB_IMAGE
		RUN echo 'deb http://deb.debian.org/debian trixie-backports main' > /etc/apt/sources.list.d/backports.list && \
			apt-get update && \
			apt-get install -y --no-install-recommends build-essential debhelper && \
			apt-get install -y --no-install-recommends -t trixie-backports golang-go && \
			rm -rf /var/lib/apt/lists/*
	END
	# shellcheck disable=SC2016 # the variables are those of the container
	in_container fbvault-build-deb deb '
		mkdir /tmp/build
		cd /tmp/build
		cp "/sources/fbvault-$VERSION.tar.gz" "fbvault_$DEB_VERSION.orig.tar.gz"
		cp "/sources/fbvault-$VERSION-vendor.tar.gz" "fbvault_$DEB_VERSION.orig-vendor.tar.gz"
		tar -xzf "fbvault_$DEB_VERSION.orig.tar.gz"
		cd "fbvault-$VERSION"
		tar -xzf "../fbvault_$DEB_VERSION.orig-vendor.tar.gz"
		cp -r packaging/debian debian
		sed -i "1s/(.*)/($DEB_VERSION-1)/" debian/changelog
		BINARY_VERSION=$VERSION dpkg-buildpackage -us -uc
		cp ../*.deb ../*.dsc ../*.tar.* /out'
}

case "${1:-}" in
versions)
	[ $# = 2 ] || die "usage: build.sh versions DESCRIBE"
	versions "$2"
	echo "$rpm_version $deb_version"
	;;
sources | rpm | deb)
	describe
	sources
	[ "$1" = sources ] || "build_$1"
	;;
*)
	die "usage: build.sh sources|rpm|deb|versions DESCRIBE"
	;;
esac
