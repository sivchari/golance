#!/bin/sh
# Writes the licenses of everything linked into the released golance binaries,
# Go's standard library included, to the file named by the first argument.
set -eu

out=${1:?usage: third-party-notices.sh FILE}
tmp=$(mktemp)
modules=$(mktemp)
trap 'rm -f "$tmp" "$modules"' EXIT

# Which modules are linked depends on the platform.
for os in linux darwin windows; do
	GOOS=$os CGO_ENABLED=0 go list -deps \
		-f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/golance
done >"$modules"
sort -u -o "$modules" "$modules"
test -s "$modules"

section() {
	printf '\n%s\n%s\n\n' "================================================================================" "$1"
	cat "$2"
}

{
	echo "golance is distributed with the following third-party software."
	section "Go standard library and runtime" "$(go env GOROOT)/LICENSE"
	while read -r path version dir; do
		found=
		for file in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
			test -f "$file" || continue
			section "$path $version: ${file##*/}" "$file"
			case ${file##*/} in LICENSE* | COPYING*) found=yes ;; esac
		done
		if [ -z "$found" ]; then
			echo "no license found for $path" >&2
			exit 1
		fi
	done <"$modules"
} >"$tmp"

cp "$tmp" "$out"
