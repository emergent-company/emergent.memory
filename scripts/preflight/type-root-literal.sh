#!/usr/bin/env bash
# Fail when the reserved root name is compared as a literal outside the package
# that defines it.
#
# The root type name lives in exactly one place — catalog.RootTypeName — and
# schemas.RootTypeName aliases it, so every comparison in the type model uses a
# constant. A unit test can prove the constant equals the catalogue's root; only
# a scan can prove no code compares the string instead, which is how a second
# spelling of the root creeps into a tree walk.
#
# Scope: Go source under apps/server, excluding _test.go files (a test may name
# the root to assert against it) and the package that defines the constant.
# Usage: type-root-literal.sh [--self-test] [<tree>]
set -euo pipefail

self_test=0
tree=""
for arg in "$@"; do
  case "$arg" in
    --self-test) self_test=1 ;;
    -h|--help)
      sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
      exit 0
      ;;
    *) tree="$arg" ;;
  esac
done

# scan <tree> prints offending file:line hits and fails when there are any.
scan() {
  local base="$1"
  local hits=""
  # A comparison against the root literal: either operand order of == / !=, or
  # a switch case. A plain string literal in prose (a prompt, a description) is
  # not a tree decision and is not matched.
  hits="$(grep -rEn --include='*.go' \
    '("Thing"[[:space:]]*(==|!=)|(==|!=)[[:space:]]*"Thing"|case[[:space:]]+"Thing")' \
    "$base" 2>/dev/null \
    | grep -v '_test\.go:' \
    | grep -v 'domain/catalog/' || true)"
  if [ -n "$hits" ]; then
    printf '%s\n' "$hits"
    return 1
  fi
  return 0
}

if [ "$self_test" = 1 ]; then
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  mkdir -p "$tmp/clean/domain/catalog" "$tmp/clean/domain/schemas" \
           "$tmp/dirty/domain/catalog" "$tmp/dirty/domain/schemas"
  printf 'package catalog\n\nconst RootTypeName = "Thing"\n' >"$tmp/clean/domain/catalog/root.go"
  printf 'package schemas\n\nfunc isRoot(name string) bool { return name == RootTypeName }\n' >"$tmp/clean/domain/schemas/tree.go"
  printf 'package catalog\n\nconst RootTypeName = "Thing"\n' >"$tmp/dirty/domain/catalog/root.go"
  printf 'package schemas\n\nfunc isRoot(name string) bool { return name == "Thing" }\n' >"$tmp/dirty/domain/schemas/tree.go"
  printf 'package schemas\n\nfunc t() bool { return "Thing" == RootTypeName }\n' >"$tmp/dirty/domain/schemas/tree2.go"
  printf 'package schemas\n\nfunc t() bool { return "Thing" == RootTypeName }\n' >"$tmp/dirty/domain/schemas/tree_test.go"

  if ! scan "$tmp/clean" >/dev/null; then
    echo "self-test: a clean tree was reported as dirty" >&2
    scan "$tmp/clean" >&2 || true
    exit 1
  fi
  if scan "$tmp/dirty" >/dev/null; then
    echo "self-test: a literal comparison outside the defining package was missed" >&2
    exit 1
  fi
  echo "type-root-literal self-test ok"
  exit 0
fi

if [ -z "$tree" ]; then
  tree="$(git rev-parse --show-toplevel)"
fi

if ! scan "$tree/apps/server"; then
  echo "" >&2
  echo "type-root-literal: compare against schemas.RootTypeName (or catalog.RootTypeName)," >&2
  echo "not the \"Thing\" literal. The constant is defined once, in domain/catalog/root.go," >&2
  echo "so the reserved root has a single spelling in the codebase." >&2
  exit 1
fi

echo "type-root-literal ok"
