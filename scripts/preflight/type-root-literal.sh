#!/usr/bin/env bash
# Fail when the reserved root name appears as a string literal outside the
# package that defines it.
#
# The root type name lives in exactly one place — catalog.RootTypeName — and
# schemas.RootTypeName aliases it, so every comparison in the type model uses a
# constant. A unit test can prove the constant equals the catalogue's root; only
# a scan can prove no code spells the string itself, which is how a second root
# spelling creeps into a tree walk.
#
# A comparison-shaped grep is not enough: `strings.EqualFold(n, "Thing")`, a
# local `const root = "Thing"`, a multi-label `case "Other", "Thing":` and
# `strings.TrimSpace("Thing")` all evade `==`/`!=` matching (an independent
# reviewer demonstrated all four). So this bans the literal outright in
# non-test Go outside domain/catalog/, with a small reason-pinned allowlist for
# prose that must name the type to the model. Every allowlist entry is checked
# to still be needed, so a waiver cannot outlive its reason, and the gate runs
# its own evasion fixtures before trusting a clean scan.
#
# Allowlist: scripts/preflight/type-root-literal.allow, one
# "<path relative to the scan root>: <reason>" per line.
#
# Usage: type-root-literal.sh [--self-test]
set -euo pipefail

# A double-quoted or backtick-delimited occurrence of the reserved root name.
literal_pattern='"Thing"|`Thing`'

# run_self_test proves the gate still catches the shapes it exists for before a
# silent scan is trusted.
run_self_test() {
  local tmp rc=0
  tmp="$(mktemp -d)"

  mkdir -p "$tmp/clean/domain/catalog" "$tmp/clean/domain/schemas" \
           "$tmp/dirty/domain/schemas" "$tmp/allowed/domain/schemas" "$tmp/stale/domain/schemas" \
           "$tmp/pathmention/domain/schemas"

  # A clean tree: the literal only where it is defined, plus a test file (a test
  # may name the root to assert against it).
  printf 'package catalog\n\nconst RootTypeName = "Thing"\n' >"$tmp/clean/domain/catalog/root.go"
  printf 'package schemas\n\nfunc isRoot(name string) bool { return name == RootTypeName }\n' >"$tmp/clean/domain/schemas/tree.go"
  printf 'package schemas\n\nfunc t() bool { return RootTypeName == "Thing" }\n' >"$tmp/clean/domain/schemas/tree_test.go"

  # Every evasion an independent reviewer used against the comparison-shaped
  # version of this gate, each in its own file so a miss names the shape.
  printf 'package schemas\n\nfunc f(s string) bool { return s == "Thing" }\n' >"$tmp/dirty/domain/schemas/eq.go"
  printf 'package schemas\n\nimport "strings"\n\nfunc f(s string) bool { return strings.EqualFold(s, "Thing") }\n' >"$tmp/dirty/domain/schemas/equalfold.go"
  printf 'package schemas\n\nconst localRoot = "Thing"\n\nfunc f(s string) bool { return s == localRoot }\n' >"$tmp/dirty/domain/schemas/const.go"
  printf 'package schemas\n\nfunc f(s string) bool {\n\tswitch s {\n\tcase "Other", "Thing":\n\t\treturn true\n\t}\n\treturn false\n}\n' >"$tmp/dirty/domain/schemas/switch.go"
  printf 'package schemas\n\nimport "strings"\n\nfunc f(s string) bool { return s == strings.TrimSpace("Thing") }\n' >"$tmp/dirty/domain/schemas/trim.go"

  # A dirty tree whose only hit is allowlisted passes.
  printf 'package schemas\n\nconst prompt = "the catalogue %s is the root"\n' '"Thing"' >"$tmp/allowed/domain/schemas/prompt.go"
  printf 'domain/schemas/prompt.go: prompt text naming the root to the model\n' >"$tmp/allowed/allow.txt"

  # A dirty file whose *only* hit sits on a line that also names domain/catalog/
  # is still a hit: the exclusion must match the path, not the text, or the whole
  # line — and any literal on it — is silently waived.
  printf 'package schemas\n\nconst note = `the root "Thing" lives in domain/catalog/root.go`\n' \
    >"$tmp/pathmention/domain/schemas/mention.go"

  # A stale allowlist (a waiver whose literal is gone) fails.
  printf 'package schemas\n\nfunc f() {}\n' >"$tmp/stale/domain/schemas/clean.go"
  printf 'domain/schemas/clean.go: waiver for a literal that no longer exists\n' >"$tmp/stale/allow.txt"

  # The expected-failure branches print their hits; keep the transcript to the
  # verdict so a green run reads as one line.
  if ! ( cd "$tmp/clean" && scan_tree . /dev/null >/dev/null ); then
    echo "self-test: a clean tree was reported as dirty" >&2
    rc=1
  elif ( cd "$tmp/dirty" && scan_tree . /dev/null >/dev/null ); then
    echo "self-test: a literal outside the defining package was missed" >&2
    rc=1
  elif ! ( cd "$tmp/allowed" && scan_tree . "$tmp/allowed/allow.txt" >/dev/null ); then
    echo "self-test: an allowlisted literal was reported" >&2
    rc=1
  elif ( cd "$tmp/stale" && scan_tree . "$tmp/stale/allow.txt" >/dev/null 2>&1 ); then
    echo "self-test: a stale allowlist entry was not reported" >&2
    rc=1
  elif ( cd "$tmp/pathmention" && scan_tree . /dev/null >/dev/null 2>&1 ); then
    echo "self-test: a hit in a file whose text names domain/catalog/ was exempted by content" >&2
    rc=1
  fi

  rm -rf "$tmp"
  [ "$rc" = 0 ] && echo "type-root-literal self-test ok"
  return "$rc"
}

# normalise turns a path printed by grep into the form an allowlist entry uses:
# relative to the scan directory, without a leading ./
normalise() {
  local path="$1"
  path="${path#"$PWD"/}"
  printf '%s' "${path#./}"
}

# allowlisted answers whether path has a reason-pinned allowlist entry.
allowlisted() {
  local path="$1" allow="$2" entry
  [ -f "$allow" ] || return 1
  while IFS= read -r entry; do
    case "$entry" in
      ''|'#'*) continue ;;
    esac
    entry="${entry%%:*}"
    entry="$(printf '%s' "$entry" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')"
    if [ "$entry" = "$path" ]; then
      return 0
    fi
  done <"$allow"
  return 1
}

# scan_tree prints offending hits and fails when a hit has no allowlist entry or
# when an allowlist entry no longer names a live literal. Its arguments are
# relative to the current directory.
scan_tree() {
  local base="$1" allow="$2" hits hit file bad="" entry stale=""
  hits="$(grep -rHnE --include='*.go' "$literal_pattern" "$base" 2>/dev/null \
    | grep -v '_test\.go:' \
    | grep -vE '^[^:]*domain/catalog/' || true)"

  if [ -n "$hits" ]; then
    while IFS= read -r hit; do
      file="$(normalise "${hit%%:*}")"
      if ! allowlisted "$file" "$allow"; then
        bad+="$hit"$'\n'
      fi
    done <<<"$hits"
    if [ -n "$bad" ]; then
      printf '%s' "$bad"
      return 1
    fi
  fi

  if [ -f "$allow" ]; then
    while IFS= read -r entry; do
      case "$entry" in
        ''|'#'*) continue ;;
      esac
      file="${entry%%:*}"
      file="$(printf '%s' "$file" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')"
      # Entries are relative to the current directory (the repo root in a real
      # run, the fixture root under --self-test), which is what normalise()
      # produces for a hit too.
      if [ ! -f "$file" ] || ! grep -qE "$literal_pattern" "$file"; then
        stale+="$entry"$'\n'
      fi
    done <"$allow"
    if [ -n "$stale" ]; then
      printf 'stale allowlist entries (the literal is gone; delete the waiver):\n%s' "$stale" >&2
      return 1
    fi
  fi
  return 0
}

self_test=0
for arg in "$@"; do
  case "$arg" in
    --self-test) self_test=1 ;;
    -h|--help)
      sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *)
      echo "usage: type-root-literal.sh [--self-test]" >&2
      exit 2
      ;;
  esac
done

if [ "$self_test" = 1 ]; then
  run_self_test
  exit $?
fi

cd "$(git rev-parse --show-toplevel)"

# Prove the gate catches the shapes before trusting its silence.
run_self_test

if ! scan_tree apps/server scripts/preflight/type-root-literal.allow; then
  echo "" >&2
  echo "type-root-literal: compare against schemas.RootTypeName (or catalog.RootTypeName)," >&2
  echo "not the literal. The constant is defined once, in domain/catalog/root.go," >&2
  echo "so the reserved root has a single spelling in the codebase. If the literal is" >&2
  echo "prose that must name the type, add a reason-pinned line to" >&2
  echo "scripts/preflight/type-root-literal.allow." >&2
  exit 1
fi

echo "type-root-literal ok"
