#!/bin/sh
set -eu

root="$(git rev-parse --show-toplevel)"
cd "$root"

mode="${1:-all}"
if [ "$mode" = "--staged" ]; then
  changed="$(git diff --cached --name-only --diff-filter=ACMR)"
  GIT_WORK_TREE="$root" go -C tools/nocomments run . --staged
else
  changed="$(git ls-files)"
  GIT_WORK_TREE="$root" go -C tools/nocomments run .
fi

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

golangci_version="2.15.0"
golangci="$root/.tools/bin/golangci-lint-$golangci_version"
ensure_golangci() {
  [ -x "$golangci" ] && return
  platform="$(go env GOOS)-$(go env GOARCH)"
  asset="golangci-lint-$golangci_version-$platform.tar.gz"
  work="$(mktemp -d)"
  gh release download "v$golangci_version" -R golangci/golangci-lint -D "$work" -p "$asset" -p "golangci-lint-$golangci_version-checksums.txt"
  (cd "$work" && grep " $asset\$" "golangci-lint-$golangci_version-checksums.txt" | shasum -a 256 -c -)
  tar -xzf "$work/$asset" -C "$work"
  mkdir -p "$root/.tools/bin"
  mv "$work/golangci-lint-$golangci_version-$platform/golangci-lint" "$golangci"
  rm -rf "$work"
}

in_dir() {
  dir="$1"
  if [ "$dir" = "." ]; then
    printf '%s\n' "$changed"
  else
    printf '%s\n' "$changed" | grep "^$dir/" | sed "s|^$dir/||" || true
  fi
}

for gomod in $(git ls-files 'go.mod' '*/go.mod'); do
  mod="$(dirname "$gomod")"
  touched="$(in_dir "$mod" | grep -E '\.go$|^go\.(mod|sum)$' || true)"
  [ -z "$touched" ] && continue

  printf '== go: %s\n' "$mod"
  unformatted="$(cd "$mod" && gofmt -l .)"
  [ -n "$unformatted" ] && fail "gofmt 未通过：$unformatted"
  ensure_golangci
  (cd "$mod" && go vet ./... && "$golangci" run --config "$root/.golangci.yml" ./...)

  if [ "$mode" = "--staged" ] && ! printf '%s\n' "$touched" | grep -qE '^go\.(mod|sum)$'; then
    pkgs="$(printf '%s\n' "$touched" | xargs -n1 dirname | sort -u | sed 's|^|./|')"
    (cd "$mod" && go test $pkgs)
  else
    (cd "$mod" && go test -race -count=1 ./...)
  fi
done

for pkg in $(git ls-files 'package.json' '*/package.json' | grep -v '^tools/nocomments/'); do
  dir="$(dirname "$pkg")"
  touched="$(in_dir "$dir" | grep -vE '^(node_modules|\.next|dist)/' || true)"
  [ -z "$touched" ] && continue

  printf '== web: %s\n' "$dir"
  (cd "$dir" && pnpm run --if-present lint)
  (cd "$dir" && pnpm run --if-present typecheck)
  (cd "$dir" && pnpm run --if-present test)
done

printf 'check passed (%s)\n' "$mode"
