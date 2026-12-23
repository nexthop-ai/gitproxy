#!/usr/bin/env bash

# Copyright Nexthop Systems Inc.
# SPDX-License-Identifier: Apache-2.0

# Builds the release files in dist/: static binaries, and the RPM and Debian
# packages holding them. Needs go, bazel and rpmbuild.
#
#   build.sh <version>  a release tag, or git describe's output
set -euo pipefail

version=$1
cd "$(dirname "$0")/.."
rm -rf dist
mkdir dist

for arch in amd64 arm64; do
	CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
		-ldflags "-s -w -X main.version=$version" \
		-o "dist/git-cache-handler-linux-$arch" ./cmd/git-cache-handler
done

# Neither package format takes a "-" in a version. "~" sorts v1.2.0-rc1 before
# v1.2.0, and "+" sorts v1.2.0-3-gabcdef, three commits on, after it.
pkg_version=$(sed -E 's/^v//; s/-([0-9]+)-g([0-9a-f]+)/+\1.g\2/; s/-dirty$/.dirty/; s/-/~/g' <<<"$version")
echo "$pkg_version" >dist/VERSION
# GitHub renames release files with a "~" in the name.
file_version=${pkg_version//\~/-}

for arch in amd64 arm64; do
	# One at a time: rules_pkg names both RPMs' spec files after the package.
	bazel build "//packaging:rpm-$arch" "//packaging:deb-$arch"
	install -m 0644 "$(bazel cquery --output=files //packaging:deb-$arch 2>/dev/null | grep '\.deb$' | head -1)" \
		"dist/gitproxy_${file_version}_$arch.deb"
	rpm_arch=$([ "$arch" = amd64 ] && echo x86_64 || echo aarch64)
	install -m 0644 "$(bazel cquery --output=files //packaging:rpm-$arch 2>/dev/null | grep '\.rpm$' | head -1)" \
		"dist/gitproxy-$file_version-1.$rpm_arch.rpm"
done
rm dist/VERSION
ls -l dist
