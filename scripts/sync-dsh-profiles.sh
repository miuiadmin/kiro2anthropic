#!/usr/bin/env bash
# shellcheck shell=bash
#
# sync-dsh-profiles.sh - idempotently expose the local kiro-anthropic-proxy to
# every DSH profile as the "kiro-local" Anthropic Messages provider.
#
# What it does:
#   1. For each of the acp/desktop/headless/web profiles, if
#      ~/.dsh/profiles/<name>/cordis.patch.yml has no kiro-local provider,
#      insert one right after the line that references
#      CC_SWITCH_DSH_CC_SWITCH_XIAOMI_MI_MO (the CC Switch Xiaomi provider).
#      The provider body is copied from ./dsh-kiro-patch.yml and normalized to
#      the 6-space indentation used under `providers:`.
#   2. Ensure ~/.dsh/.credentials.yaml has refs.KIRO_LOCAL_API_KEY, creating
#      the entry when missing and forcing mode 600. The key is taken from
#      $KIRO_LOCAL_API_KEY, then $KIRO_PROXY_API_KEY, then the 0600 key file
#      written by ./ops.sh install (~/.config/kiro-anthropic-proxy/api-key);
#      the public placeholder "kiro-local-dev" is only a last resort.
#   3. Before touching a file, back it up with `cp -p` to
#      <file>.bak-<timestamp>; the same timestamp is shared by one run.
#      Credentials backups and restored files are always forced to mode 600.
#
# Usage:
#   scripts/sync-dsh-profiles.sh [--dry-run]
#   scripts/sync-dsh-profiles.sh --revert <timestamp>
#
# --dry-run  only reports the actions; nothing is written, no backup is made.
# --revert   restores the files backed up by the run with that timestamp.
#
# Credential values are never printed: only key names and "set/skipped".
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "$SCRIPT_DIR/.." && pwd)"
SOURCE_PATCH="$REPO_ROOT/dsh-kiro-patch.yml"

DSH_HOME="${DSH_HOME:-$HOME/.dsh}"
PROFILES_DIR="$DSH_HOME/profiles"
CRED_FILE="$DSH_HOME/.credentials.yaml"
# Same 0600 key file that ops.sh generates; keeps the proxy and DSH in sync.
PROXY_KEY_FILE="${KIRO_PROXY_KEY_FILE:-$HOME/.config/kiro-anthropic-proxy/api-key}"

PROFILES=(acp desktop headless web)
MARKER="CC_SWITCH_DSH_CC_SWITCH_XIAOMI_MI_MO"
CHANNEL="kiro-local"
API_KEY_NAME="KIRO_LOCAL_API_KEY"
CHANNEL_INDENT=6

DRY_RUN=0
REVERT_TS=""
TS=""
FAILURES=0

info() { printf '[info] %s\n' "$*"; }
dry() { printf '[dry-run] %s\n' "$*"; }
warn() { printf '[warn] %s\n' "$*" >&2; }
die() { printf '[error] %s\n' "$*" >&2; exit 1; }

usage() {
	cat <<'EOF'
Usage: scripts/sync-dsh-profiles.sh [options]

Options:
  --dry-run            Show what would change; write nothing.
  --revert <timestamp> Restore files from the .bak-<timestamp> backups.
  -h, --help           Show this help.

Environment:
  DSH_HOME   Override the DSH home directory (default: ~/.dsh).
  KIRO_LOCAL_API_KEY / KIRO_PROXY_API_KEY
             Key stored in refs.KIRO_LOCAL_API_KEY when the entry is missing.
             When neither is set, the key is read from the file written by
             ./ops.sh install (~/.config/kiro-anthropic-proxy/api-key); the
             public placeholder "kiro-local-dev" is only a last resort.
             The value is never echoed.
  KIRO_PROXY_KEY_FILE
             Override the key file path above.
EOF
}

# file_mode FILE -> octal mode such as 600 (BSD stat first, GNU stat fallback).
file_mode() {
	local target="$1"
	if stat -f '%Lp' "$target" >/dev/null 2>&1; then
		stat -f '%Lp' "$target"
	else
		stat -c '%a' "$target"
	fi
}

backup_for() {
	local target="$1"
	printf '%s.bak-%s' "$target" "$TS"
}

# backup_exists_for_ts TS -> success if any file already uses that stamp.
backup_exists_for_ts() {
	local ts="$1" profile
	if [ -e "$CRED_FILE.bak-$ts" ]; then
		return 0
	fi
	for profile in "${PROFILES[@]}"; do
		if [ -e "$PROFILES_DIR/$profile/cordis.patch.yml.bak-$ts" ]; then
			return 0
		fi
	done
	return 1
}

# new_timestamp -> unique-per-run stamp, waiting one second on a collision.
new_timestamp() {
	local candidate
	while :; do
		candidate="$(date '+%Y%m%d-%H%M%S')"
		if ! backup_exists_for_ts "$candidate"; then
			printf '%s' "$candidate"
			return 0
		fi
		sleep 1
	done
}

# backup_file FILE -> cp -p FILE FILE.bak-$TS; fails if the backup exists.
backup_file() {
	local target="$1" backup
	if [ -z "$TS" ]; then
		TS="$(new_timestamp)"
	fi
	backup="$(backup_for "$target")"
	if [ -e "$backup" ]; then
		die "refusing to overwrite existing backup: $backup"
	fi
	cp -p "$target" "$backup"
	# `cp -p` preserves the source mode, so a 0644 credentials file would leak
	# a world-readable backup holding the API key: force 0600 for that file.
	if [ "$target" = "$CRED_FILE" ]; then
		chmod 600 "$backup"
	fi
	info "backup: $backup"
}

# has_channel FILE -> success when the provider key already exists.
has_channel() {
	grep -Eq "^[[:space:]]*${CHANNEL}:[[:space:]]*$" "$1"
}

# marker_line FILE -> line number of the CC Switch Xiaomi marker, or empty.
marker_line() {
	awk -v marker="$MARKER" 'index($0, marker) { print NR; exit }' "$1"
}

# extract_channel_block -> provider mapping copied from dsh-kiro-patch.yml and
# re-indented so the "kiro-local:" key sits at CHANNEL_INDENT spaces.
extract_channel_block() {
	awk -v target="$CHANNEL_INDENT" '
		function indent_of(text,   matched) {
			matched = text
			sub(/[^ ].*$/, "", matched)
			return length(matched)
		}
		!in_block {
			if ($0 ~ /^[ ]*kiro-local:[ ]*$/) {
				base = indent_of($0)
				in_block = 1
				pad = target
				if (pad < 0) pad = 0
				printf "%*s%s\n", pad, "", substr($0, base + 1)
			}
			next
		}
		in_block {
			if ($0 ~ /^[ ]*$/) { pending_blank++; next }
			if (indent_of($0) <= base) { exit }
			for (i = 0; i < pending_blank; i++) print ""
			pending_blank = 0
			pad = target + (indent_of($0) - base)
			if (pad < 0) pad = 0
			printf "%*s%s\n", pad, "", substr($0, indent_of($0) + 1)
		}
	' "$SOURCE_PATCH"
}

# insert_channel FILE LINE BLOCK_FILE -> write FILE with BLOCK_FILE after LINE.
insert_channel() {
	local target="$1" lineno="$2" block_file="$3" tmp
	tmp="$(mktemp "${TMPDIR:-/tmp}/kiro-dsh-channel.XXXXXX")"
	# shellcheck disable=SC2064 # expand tmp now; it is removed on every exit path.
	trap "rm -f '$tmp'" EXIT
	awk -v n="$lineno" -v block="$block_file" '
		NR == n {
			print
			while ((getline line < block) > 0) print line
			close(block)
			next
		}
		{ print }
	' "$target" >"$tmp"
	if ! grep -Eq "^[[:space:]]*${CHANNEL}:[[:space:]]*$" "$tmp"; then
		rm -f "$tmp"
		trap - EXIT
		die "generated channel block is invalid for $target"
	fi
	# cat keeps the original inode and mode instead of renaming a 0600 temp file.
	cat "$tmp" >"$target"
	rm -f "$tmp"
	trap - EXIT
}

# ensure_credentials -> insert refs.KIRO_LOCAL_API_KEY when missing, chmod 600.
ensure_credentials() {
	if [ ! -f "$CRED_FILE" ]; then
		warn "credentials file not found: $CRED_FILE (skipped)"
		FAILURES=$((FAILURES + 1))
		return
	fi

	local refs_lineno mode key_value yaml_value tmp new_line backed_up=0
	if awk '
		/^refs:[[:space:]]*$/ { in_refs = 1; next }
		in_refs && /^[^[:space:]#]/ { in_refs = 0 }
		in_refs && /^[[:space:]]+KIRO_LOCAL_API_KEY[[:space:]]*:/ { found = 1 }
		END { exit found ? 0 : 1 }
	' "$CRED_FILE"; then
		info "[ok] $CRED_FILE already has refs.$API_KEY_NAME"
	else
		refs_lineno="$(awk '/^refs:[[:space:]]*$/ { print NR; exit }' "$CRED_FILE")"
		if [ -z "$refs_lineno" ]; then
			warn "no top-level refs: block in $CRED_FILE; refusing to edit"
			FAILURES=$((FAILURES + 1))
			return
		fi

		key_value="${KIRO_LOCAL_API_KEY:-}"
		if [ -z "$key_value" ]; then
			key_value="${KIRO_PROXY_API_KEY:-}"
		fi
		if [ -z "$key_value" ] && [ -f "$PROXY_KEY_FILE" ]; then
			# Match the proxy's 0600 key file generated by ./ops.sh install.
			key_value="$(sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' "$PROXY_KEY_FILE" 2>/dev/null | head -n 1 || true)"
			if [ -n "$key_value" ]; then
				info "using API key from $PROXY_KEY_FILE (value hidden)"
			fi
		fi
		if [ -z "$key_value" ]; then
			key_value="kiro-local-dev"
			warn "no usable API key in env or $PROXY_KEY_FILE; falling back to the public placeholder kiro-local-dev"
		fi
		yaml_value="$key_value"
		case "$key_value" in
			*[!A-Za-z0-9._-]*)
				yaml_value="'$(printf '%s' "$key_value" | sed "s/'/''/g")'"
				;;
		esac
		new_line="  $API_KEY_NAME: $yaml_value"

		if [ "$DRY_RUN" -eq 1 ]; then
			dry "$CRED_FILE: would insert refs.$API_KEY_NAME (value hidden)"
		else
			backup_file "$CRED_FILE"
			backed_up=1
			tmp="$(mktemp "${TMPDIR:-/tmp}/kiro-dsh-cred.XXXXXX")"
			# shellcheck disable=SC2064
			trap "rm -f '$tmp'" EXIT
			LINE="$new_line" awk -v n="$refs_lineno" '
				NR == n { print; print ENVIRON["LINE"]; next }
				{ print }
			' "$CRED_FILE" >"$tmp"
			cat "$tmp" >"$CRED_FILE"
			rm -f "$tmp"
			trap - EXIT
			info "inserted refs.$API_KEY_NAME into $CRED_FILE (value hidden)"
		fi
	fi

	mode="$(file_mode "$CRED_FILE")"
	if [ "$mode" != "600" ]; then
		if [ "$DRY_RUN" -eq 1 ]; then
			dry "$CRED_FILE: would chmod 600 (current $mode)"
		else
			if [ "$backed_up" -eq 0 ]; then
				backup_file "$CRED_FILE"
			fi
			chmod 600 "$CRED_FILE"
			info "chmod 600 $CRED_FILE"
		fi
	fi
}

apply() {
	local channel_block profile file lineno
	if [ ! -f "$SOURCE_PATCH" ]; then
		die "missing channel source: $SOURCE_PATCH"
	fi
	channel_block="$(extract_channel_block)"
	if [ -z "$channel_block" ]; then
		die "could not extract the $CHANNEL provider from $SOURCE_PATCH"
	fi
	info "channel source: $SOURCE_PATCH"

	for profile in "${PROFILES[@]}"; do
		file="$PROFILES_DIR/$profile/cordis.patch.yml"
		if [ ! -f "$file" ]; then
			warn "$profile: no $file, skipped"
			continue
		fi
		if has_channel "$file"; then
			info "[ok] $profile: $CHANNEL already present, skipped"
			continue
		fi
		lineno="$(marker_line "$file")"
		if [ -z "$lineno" ]; then
			warn "$profile: marker $MARKER not found, cannot place the provider"
			FAILURES=$((FAILURES + 1))
			continue
		fi
		if [ "$DRY_RUN" -eq 1 ]; then
			dry "$profile: would insert $CHANNEL after line $lineno of $file"
			continue
		fi
		backup_file "$file"
		insert_channel "$file" "$lineno" <(printf '%s\n' "$channel_block")
		info "$profile: inserted $CHANNEL provider into $file"
	done

	ensure_credentials

	if [ "$DRY_RUN" -eq 1 ]; then
		info "dry-run complete; nothing was written"
		if [ "$FAILURES" -gt 0 ]; then
			warn "dry-run found $FAILURES issue(s); review the warnings above"
			exit 1
		fi
		return
	fi
	if [ "$FAILURES" -gt 0 ]; then
		warn "finished with $FAILURES issue(s); review the warnings above"
		exit 1
	fi
	if [ -n "$TS" ]; then
		info "done (backup stamp: $TS)"
	else
		info "done (no changes)"
	fi
}

revert() {
	local profile file backup restored=0
	case "$REVERT_TS" in
		*'/'* | *'..'* | '')
			die "invalid timestamp: $REVERT_TS"
			;;
	esac

	for profile in "${PROFILES[@]}"; do
		file="$PROFILES_DIR/$profile/cordis.patch.yml"
		backup="$file.bak-$REVERT_TS"
		if [ ! -f "$backup" ]; then
			warn "$profile: no backup $backup, skipped"
			continue
		fi
		if [ "$DRY_RUN" -eq 1 ]; then
			dry "$profile: would restore $file from $backup"
		else
			cp -p "$backup" "$file"
			info "restored $file"
		fi
		restored=$((restored + 1))
	done

	backup="$CRED_FILE.bak-$REVERT_TS"
	if [ -f "$backup" ]; then
		if [ "$DRY_RUN" -eq 1 ]; then
			dry "would restore $CRED_FILE from $backup (chmod 600)"
		else
			# Tighten the backup first so the restored file is never briefly
			# world-readable, then enforce 0600 on the restored target.
			chmod 600 "$backup"
			cp -p "$backup" "$CRED_FILE"
			chmod 600 "$CRED_FILE"
			info "restored $CRED_FILE (mode 600)"
		fi
		restored=$((restored + 1))
	else
		warn "no backup $backup, skipped"
	fi

	if [ "$restored" -eq 0 ]; then
		die "no backups found for timestamp $REVERT_TS"
	fi
	info "revert complete ($restored file(s))"
}

while [ "$#" -gt 0 ]; do
	case "$1" in
		--dry-run)
			DRY_RUN=1
			;;
		--revert)
			shift
			[ "$#" -gt 0 ] || die "--revert requires a timestamp"
			REVERT_TS="$1"
			;;
		--revert=*)
			REVERT_TS="${1#*=}"
			;;
		-h | --help)
			usage
			exit 0
			;;
		*)
			die "unknown argument: $1 (try --help)"
			;;
	esac
	shift
done

if [ -n "$REVERT_TS" ]; then
	revert
else
	apply
fi
