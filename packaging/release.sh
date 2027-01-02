#!/bin/sh
# Publishes a version. The release job of .github/workflows/ci.yml calls it,
# through the Makefile, on the commit of the tag:
#
#   packaging/release.sh check    check that the version can be released
#   packaging/release.sh image    build the image and push it
#   packaging/release.sh github   create the GitHub release with the files of
#                                 `make dist`
#
# Settings, from the environment: VERSION (without v), RELEASE_IMAGE (without a
# tag), DIST_DIR, CONTAINER_TOOL (docker or podman), and GH_TOKEN for gh.
set -eu

cd "$(dirname "$0")/.."
VERSION=${VERSION:-}
DIST_DIR=${DIST_DIR:-dist}
CONTAINER_TOOL=${CONTAINER_TOOL:-docker}

die() {
	echo "release.sh: $*" >&2
	exit 1
}

prerelease() {
	case "$VERSION" in
	*-*) true ;;
	*) false ;;
	esac
}

# newest: tells whether no released version is higher. A fix of an old version
# must not become the latest.
newest() {
	! prerelease &&
		[ "$(git tag --list 'v[0-9]*' | grep -v -e - | sort -V | tail -n 1)" = "v$VERSION" ]
}

check() {
	echo "$VERSION" | grep -qxE '(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*)){2}(-rc\.[1-9][0-9]*)?' ||
		die "the version must be X.Y.Z or X.Y.Z-rc.N, not '$VERSION'"
	[ "$(git rev-parse --verify --quiet "refs/tags/v$VERSION^{commit}")" = "$(git rev-parse HEAD)" ] ||
		die "the tag v$VERSION is not on this commit"
	git merge-base --is-ancestor HEAD origin/main || die "v$VERSION is not on main"
	make -s release-notes VERSION="$VERSION" | grep -q '[^[:space:]]' || die "v$VERSION has no release notes"
	if ! prerelease; then
		grep -qxE "Version: +$VERSION" packaging/rpm/fbvault.spec ||
			die "packaging/rpm/fbvault.spec has another version"
		head -n 1 packaging/debian/changelog | grep -qF "($VERSION-1)" ||
			die "packaging/debian/changelog has another version"
	fi
}

image() {
	[ -n "${RELEASE_IMAGE:-}" ] || die "RELEASE_IMAGE is not set"
	make docker-build VERSION="$VERSION" IMG="$RELEASE_IMAGE:$VERSION"
	[ "$("$CONTAINER_TOOL" run --rm "$RELEASE_IMAGE:$VERSION" version)" = "fbvault $VERSION" ] ||
		die "the image has another version"
	"$CONTAINER_TOOL" push "$RELEASE_IMAGE:$VERSION"
	if newest; then
		"$CONTAINER_TOOL" tag "$RELEASE_IMAGE:$VERSION" "$RELEASE_IMAGE:latest"
		"$CONTAINER_TOOL" push "$RELEASE_IMAGE:latest"
	fi
}

github() {
	(cd "$DIST_DIR" && sha256sum --check --quiet SHA256SUMS)
	set -- "$DIST_DIR/fbvault_${VERSION}_linux_amd64.tar.gz" "$DIST_DIR/SHA256SUMS" \
		"$DIST_DIR/fbvault-$VERSION"-*.el10.x86_64.rpm "$DIST_DIR/fbvault-$VERSION"-*.fc*.x86_64.rpm \
		"$DIST_DIR/fbvault_$VERSION"-*_amd64.deb
	for file in "$@"; do
		[ -f "$file" ] || die "no $file"
	done
	if prerelease; then
		set -- "$@" --prerelease
	fi
	if newest; then
		set -- "$@" --latest
	else
		set -- "$@" --latest=false
	fi
	make -s release-notes VERSION="$VERSION" |
		gh release create "v$VERSION" --verify-tag --title "FBVault $VERSION" --notes-file - "$@"
}

case "${1:-}" in
check | image | github) "$1" ;;
*) die "usage: release.sh check|image|github" ;;
esac
