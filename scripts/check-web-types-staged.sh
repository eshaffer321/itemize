#!/usr/bin/env bash
set -euo pipefail

# Verify that staged TypeScript DTO files match `make web-types` output from the
# staged git index snapshot without modifying any working-tree files. Intended
# for pre-commit-local; skips cleanly when no staged files touch tygo inputs or
# generated outputs.

if [[ $# -eq 0 ]]; then
  echo "usage: $0 <tygo-command> [args...]" >&2
  exit 2
fi

staged_inputs="$(git diff --cached --name-only -- \
  'internal/api/dto/*.go' \
  ':(exclude)internal/api/dto/*_test.go' \
  'internal/application/status/wire.go' \
  'web/tygo.yaml' \
  'web/src/*.generated.ts')"

if [[ -z "$staged_inputs" ]]; then
  echo "No staged web-type inputs to check."
  exit 0
fi

echo "Checking staged web TypeScript API types..."

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

snapshot="$tmpdir/repo"
out_dir="$tmpdir/out"
mkdir -p "$snapshot" "$out_dir"

# Export the staged index into a temporary snapshot so tygo reads staged Go
# sources and staged web/tygo.yaml rather than unstaged working-tree edits.
git checkout-index --all --prefix="$snapshot/"

if [[ ! -f "$snapshot/web/tygo.yaml" ]]; then
  echo "Refusing to run tygo: staged web/tygo.yaml is missing." >&2
  exit 1
fi

# Only allow single-segment *.generated.ts basenames directly under web/src/
# (no path separators or traversal components) so output cannot escape out_dir.
output_path_re='^([[:space:]]*output_path:[[:space:]]*["'\'']?)web/src/([^"'\''[:space:]/]+\.generated\.ts)(["'\'']?[[:space:]]*)$'
any_output_path_re='^[[:space:]]*output_path:'

redirected=0
while IFS= read -r line || [[ -n "$line" ]]; do
  if [[ "$line" =~ $output_path_re ]]; then
    printf '%s%s/%s%s\n' "${BASH_REMATCH[1]}" "$out_dir" "${BASH_REMATCH[2]}" "${BASH_REMATCH[3]}"
    redirected=$((redirected + 1))
  elif [[ "$line" =~ $any_output_path_re ]]; then
    echo "Refusing to run tygo: unsupported output_path (must be web/src/<name>.generated.ts) in staged web/tygo.yaml:" >&2
    echo "  $line" >&2
    exit 1
  else
    printf '%s\n' "$line"
  fi
done < "$snapshot/web/tygo.yaml" > "$tmpdir/tygo.yaml"

if [[ "$redirected" -eq 0 ]]; then
  echo "Refusing to run tygo: no output_path entries found in staged web/tygo.yaml." >&2
  exit 1
fi

(cd "$snapshot" && "$@" generate --config "$tmpdir/tygo.yaml")

shopt -s nullglob
generated_files=("$out_dir"/*.generated.ts)
if [[ ${#generated_files[@]} -eq 0 ]]; then
  echo "tygo produced no *.generated.ts files." >&2
  exit 1
fi

drift=0
for generated in "${generated_files[@]}"; do
  base="$(basename "$generated")"
  staged_file="$snapshot/web/src/$base"
  if [[ ! -f "$staged_file" ]]; then
    echo "Generated file web/src/$base is missing from staged files." >&2
    drift=1
    continue
  fi
  if ! diff -u --label "staged:web/src/$base" --label "generated:web/src/$base" "$staged_file" "$generated"; then
    drift=1
  fi
done

for tracked in "$snapshot"/web/src/*.generated.ts; do
  base="$(basename "$tracked")"
  if [[ ! -f "$out_dir/$base" ]]; then
    echo "Staged generated file web/src/$base is no longer produced by web/tygo.yaml." >&2
    drift=1
  fi
done

if [[ "$drift" -ne 0 ]]; then
  echo "Staged TypeScript API types are out of date with Go DTOs." >&2
  echo "Run: make web-types && git add web/src/*.generated.ts" >&2
  exit 1
fi

echo "Staged web TypeScript API types are up to date!"
