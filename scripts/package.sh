#!/bin/sh
# Compile the exact source tree included in the offline bundle. Always build
# in vendor mode, with no dependence on an enclosing go.work or network.
set -eu
cd "$(dirname "$0")/.."
go_cmd=${GO:-go}
v=${VERSION:-0.1.1}
case "$v" in ''|*[!A-Za-z0-9._-]*) echo 'Invalid version' >&2; exit 2;; esac
mkdir -p build dist
stage=$(mktemp -d "$PWD/build/package.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
trap 'exit 130' INT TERM HUP
src="$stage/source/qbackup"
bin="$stage/binary/qbackup"
mkdir -p "$src" "$bin/scripts"

# Copy project sources only. Never include build/, dist/ or local state.
cp README.md THIRD_PARTY_NOTICES.md go.mod go.sum Makefile .gitignore "$src/"
cp -R licenses docs examples scripts cmd internal "$src/"
export GOWORK=off
if [ -d vendor ]; then
  cp -R vendor "$src/"
else
  "$go_cmd" mod verify
  "$go_cmd" mod vendor -o "$src/vendor"
fi
unexpected=$(find "$src" \( ! -type f ! -type d \) -o -name '.qbackup*' -o -name '*.key' \
  -o -name '*.sqlite*' -o -name '*.db' -o -name '.env' -o -name '.git')
if [ -n "$unexpected" ]; then
  echo 'Refusing to package non-regular files or local state' >&2
  exit 1
fi
cp "$src/README.md" "$src/THIRD_PARTY_NOTICES.md" "$bin/"
cp -R "$src/licenses" "$src/docs" "$src/examples" "$bin/"
cp "$src/scripts/live-smoke.sh" "$bin/scripts/"
chmod -R u+rwX,go+rX,go-w "$bin" "$src"

# Keep GNU tar output reproducible. Other tar implementations can still
# build usable packages. The default timestamp is the 0.1.0 release day.
pack() {
  if tar --version 2>/dev/null | grep -q 'GNU tar'; then
    tar --sort=name --format=gnu --owner=0 --group=0 --numeric-owner \
      --mtime="@${SOURCE_DATE_EPOCH:-1797465600}" -czf "$stage/qbackup-$v-$2.tar.gz" -C "$1" qbackup
  else
    COPYFILE_DISABLE=1 tar -czf "$stage/qbackup-$v-$2.tar.gz" -C "$1" qbackup
  fi
}
pack "$stage/source" source
(
  cd "$src"
  export CGO_ENABLED=0 GOPROXY=off GOTOOLCHAIN=local
  for platform in linux-amd64 linux-arm64 darwin-arm64; do
    export GOOS=${platform%-*} GOARCH=${platform#*-}
    "$go_cmd" build -mod=vendor -buildvcs=false -trimpath \
      -ldflags "-s -w -X qbackup/internal/cli.Version=$v" -o "$bin/qbackup" ./cmd/qbackup
    chmod 755 "$bin/qbackup"
    pack "$stage/binary" "$platform"
  done
)
(
  cd "$stage"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum ./*.tar.gz >SHA256SUMS
  else
    shasum -a 256 ./*.tar.gz >SHA256SUMS
  fi
)
mv "$stage"/*.tar.gz "$stage/SHA256SUMS" dist/
chmod 644 dist/*.tar.gz dist/SHA256SUMS
cat dist/SHA256SUMS
