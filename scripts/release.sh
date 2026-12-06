#!/usr/bin/env bash
# Release tasks, run through the Makefile.
#
#   release.sh changelog             backfill CHANGELOG.md sections for old tags
#   release.sh release [--dry-run]   cut the release commit
#
# Neither command creates or pushes a tag. The release workflow does that when
# the release commit lands on main.
set -euo pipefail

cd "$(dirname "$0")/.."

[ "${BASH_VERSINFO[0]}" -ge 4 ] || {
	echo "error: bash 4 or newer is required" >&2
	exit 1
}

CHANGELOG=CHANGELOG.md
TMP_FILE=""
VERSION_FILE=VERSION
GENERATED_MARK='<!-- generated from commit subjects -->'
PREAMBLE_NOTE='Sections marked as generated were built from commit subjects, not release prose.'

die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

say() {
	printf '%s\n' "$*"
}

# Trim the trailing newlines of a string; a command substitution also does.
trim() {
	printf '%s' "${1%$'\n'}"
}

# --- versions ---------------------------------------------------------------

semver() {
	[[ $1 =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
}

version_lt() { # true when $1 < $2
	[ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | head -n1)" = "$1" ]
}

bump() { # $1 version, $2 major|minor|patch
	local major minor patch
	IFS=. read -r major minor patch <<<"$1"
	case $2 in
	major) echo "$((major + 1)).0.0" ;;
	minor) echo "$major.$((minor + 1)).0" ;;
	patch) echo "$major.$minor.$((patch + 1))" ;;
	*) die "unknown bump level: $2" ;;
	esac
}

# --- changelog --------------------------------------------------------------

declare -A SECTION=() # version -> that section's text, heading included
PREAMBLE=""

read_changelog() { # $1 file; a missing file leaves the changelog empty
	PREAMBLE=""
	SECTION=()
	[ -f "$1" ] || return 0
	local line current=""
	while IFS= read -r line || [ -n "$line" ]; do
		if [[ $line =~ ^##\ \[([^]]+)\] ]]; then
			current=${BASH_REMATCH[1]}
			SECTION[$current]=$line
		elif [ -n "$current" ]; then
			SECTION[$current]+=$'\n'$line
		else
			PREAMBLE+=$line$'\n'
		fi
	done <"$1"
}

block() { # print one section with exactly one blank line after it
	printf '%s\n\n' "$(trim "$(printf '%s' "$1")")"
}

write_changelog() { # $1 file
	local v
	{
		if [ -n "$(trim "$(printf '%s' "$PREAMBLE")")" ]; then
			block "$PREAMBLE"
		fi
		block "${SECTION[Unreleased]:-## [Unreleased]}"
		for v in $(printf '%s\n' "${!SECTION[@]}" | grep -vx Unreleased | sort -Vr); do
			block "${SECTION[$v]}"
		done
	} >"$1"
}

ensure_preamble() {
	if [ -z "$(trim "$(printf '%s' "$PREAMBLE")")" ]; then
		PREAMBLE=$'# Changelog'
	fi
	case $PREAMBLE in
	*"$PREAMBLE_NOTE"*) ;;
	*) PREAMBLE=$(trim "$(printf '%s' "$PREAMBLE")")$'\n\n'$PREAMBLE_NOTE ;;
	esac
}

section_body() { # the text under a section's heading, without blank edges
	trim "$(printf '%s' "$1" | tail -n +2 | sed '/./,$!d')"
}

generate_section() { # $1 version, $2 date, $3 previous tag or empty
	local version=$1 date=$2 prev=${3:-} range added="" changed="" fixed=""
	if [ -n "$prev" ]; then
		range="$prev..v$version"
	else
		range="v$version"
	fi

	local subject type text
	while IFS= read -r subject; do
		[ -n "$subject" ] || continue
		type=""
		text=$subject
		if [[ $subject =~ ^([A-Za-z]+)(\([^\)]*\))?(!)?:\ (.+)$ ]]; then
			type=${BASH_REMATCH[1],,}
			text=${BASH_REMATCH[4]}
		fi
		case $type in
		release | docs | test | chore | ci | build) continue ;;
		feat) added+="- $text"$'\n' ;;
		fix) fixed+="- $text"$'\n' ;;
		*) changed+="- $text"$'\n' ;;
		esac
	done < <(git log --no-merges --reverse --format=%s "$range")

	local out="## [$version] - $date"$'\n\n'$GENERATED_MARK$'\n'
	if [ -n "$added" ]; then
		out+=$'\n'"### Added"$'\n\n'$added
	fi
	if [ -n "$changed" ]; then
		out+=$'\n'"### Changed"$'\n\n'$changed
	fi
	if [ -n "$fixed" ]; then
		out+=$'\n'"### Fixed"$'\n\n'$fixed
	fi
	if [ -z "${added}${changed}${fixed}" ]; then
		out+=$'\n'"- No user-visible changes."
	fi
	printf '%s' "$out"
}

backfill() { # add a section for every tag that has none; sets BACKFILLED
	local tags tag version prev date i
	BACKFILLED=0
	mapfile -t tags < <(git tag --sort=v:refname --list 'v*')
	for i in "${!tags[@]}"; do
		tag=${tags[$i]}
		version=${tag#v}
		[ -z "${SECTION[$version]+set}" ] || continue
		prev=""
		[ "$i" -gt 0 ] && prev=${tags[$((i - 1))]}
		date=$(git log -1 --format=%cs "$tag")
		SECTION[$version]=$(generate_section "$version" "$date" "$prev")
		BACKFILLED=$((BACKFILLED + 1))
	done
	[ "$BACKFILLED" -eq 0 ] || ensure_preamble
}

move_unreleased() { # $1 version, $2 date
	local version=$1 date=$2 body
	body=$(section_body "${SECTION[Unreleased]:-}")
	if [ -z "$body" ]; then
		body='- No user-visible changes.'
	fi
	SECTION[$version]="## [$version] - $date"$'\n\n'$body
	SECTION[Unreleased]="## [Unreleased]"
}

# --- commands ---------------------------------------------------------------

cmd_changelog() {
	read_changelog "$CHANGELOG"
	backfill
	if [ "$BACKFILLED" -eq 0 ]; then
		say "changelog: up to date"
		return 0
	fi
	write_changelog "$CHANGELOG"
	say "changelog: added $BACKFILLED section(s) for old tags"
}

cmd_release() {
	local dry=""
	[ "${1:-}" = "--dry-run" ] && dry=1

	local branch
	branch=$(git symbolic-ref --short HEAD 2>/dev/null) ||
		die "not on a branch; releases are cut on main"
	[ "$branch" = main ] || die "releases are cut on main, not on $branch"
	[ -z "$(git status --porcelain)" ] || die "the working tree has uncommitted changes; commit or stash them first"

	[ -f "$VERSION_FILE" ] || die "$VERSION_FILE is missing; create it holding the released version"
	local current
	current=$(trim "$(cat "$VERSION_FILE")")
	semver "$current" || die "$VERSION_FILE holds '$current', not a version like 1.4.2"

	local last=""
	last=$(git describe --tags --abbrev=0 --match 'v*' 2>/dev/null || true)
	if [ -n "$last" ]; then
		local last_version=${last#v}
		if version_lt "$last_version" "$current"; then
			die "$VERSION_FILE is $current but the last tag is $last. A release commit already landed and its workflow failed or never ran. Re-run that workflow; do not release again."
		fi
		if version_lt "$current" "$last_version"; then
			die "$VERSION_FILE is $current but the last tag is $last. Raise $VERSION_FILE to the released version."
		fi
	fi

	local range=HEAD
	[ -n "$last" ] && range="$last..HEAD"
	[ "$(git rev-list --count "$range")" -gt 0 ] ||
		die "no commits since ${last:-the first commit}; nothing to release"

	local log level=patch
	log=$(git log --no-merges --format='%s%n%b' "$range")
	if grep -qE '^[A-Za-z]+(\([^)]*\))?!:' <<<"$log"; then
		level=major
	elif grep -qiE '^BREAKING[ -]CHANGE:' <<<"$log"; then
		level=major
	elif grep -qE '^feat(\([^)]*\))?:' <<<"$log"; then
		level=minor
	fi

	local next date
	next=$(bump "$current" "$level")
	date=$(date +%F)

	TMP_FILE=$(mktemp)
	trap 'rm -f "$TMP_FILE"' EXIT
	read_changelog "$CHANGELOG"
	backfill
	move_unreleased "$next" "$date"
	write_changelog "$TMP_FILE"

	if [ -n "$dry" ]; then
		say "next version: $current -> $next ($level)"
		if [ "$level" = major ]; then
			say "a real run would ask you to type $next before it continues"
		fi
		diff -u "$CHANGELOG" "$TMP_FILE" || true
		say "commit would be: release: v$next"
		return 0
	fi

	if [ "$level" = major ]; then
		[ -t 0 ] || die "a major bump needs a person to confirm it, and stdin is not a terminal"
		printf 'Major bump %s -> %s. Type %s to confirm: ' "$current" "$next" "$next" >&2
		local answer
		read -r answer
		[ "$answer" = "$next" ] || die "not confirmed; nothing was changed"
	fi

	printf '%s\n' "$next" >"$VERSION_FILE"
	mv "$TMP_FILE" "$CHANGELOG"
	git add -- "$VERSION_FILE" "$CHANGELOG"
	git commit -q -m "release: v$next"
	say "committed release: v$next"
	say "push it with: git push origin main"
}

case "${1:-}" in
changelog) shift && cmd_changelog "$@" ;;
release) shift && cmd_release "$@" ;;
*)
	say "usage: $0 changelog | release [--dry-run]" >&2
	exit 2
	;;
esac
