#!/usr/bin/env bash
set -Eeuo pipefail

project_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
cd "$project_root"

if [[ ! -f .env || ! -d data ]]; then
  echo "A complete export requires .env and the data directory." >&2
  exit 1
fi

archive_path="${1:-wave-platform-transfer-$(date -u +%Y%m%dT%H%M%SZ).tar.gz}"
if [[ "$archive_path" != /* ]]; then
  archive_path="$project_root/$archive_path"
fi

# Resolve parent symlinks before creating anything. Neither the temporary
# archive nor a previous backup should be part of the input to tar.
archive_dir="$(realpath -m -- "$(dirname -- "$archive_path")")"
archive_path="$archive_dir/${archive_path##*/}"
if [[ "$archive_path" == */ || -L "$archive_path" || "$archive_path" -ef .env ||
      ( -e "$archive_path" && ! -f "$archive_path" ) ]]; then
  echo "Choose a regular archive file distinct from .env." >&2
  exit 1
fi
for directory in data toolchains; do
  input_dir="$(realpath -m -- "$directory")"
  if [[ "$archive_dir/" == "$input_dir/"* ]]; then
    echo "Choose an archive path outside data/ and toolchains/." >&2
    exit 1
  fi
done
mkdir -p -- "$archive_dir"

pending=""
platform_was_running=false
restore_service() {
  if [[ "$platform_was_running" == true ]]; then
    platform_was_running=false
    docker compose start wave-platform >/dev/null || {
      echo "Failed to restart wave-platform after export." >&2
      return 1
    }
  fi
}

cleanup() {
  local status=$?
  trap '' HUP INT TERM
  if [[ -n "$pending" ]]; then
    rm -f -- "$pending" || status=1
  fi
  restore_service || status=1
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

pending="$(mktemp "$archive_dir/.wave-export.XXXXXXXX")"
chmod 600 "$pending"
platform_container="$(docker compose ps -q wave-platform)"
if [[ -n "$platform_container" ]]; then
  platform_was_running=true
  docker compose stop wave-platform
fi

archive_entries=(.env data)
if [[ -d toolchains ]]; then
  archive_entries+=(toolchains)
fi
tar -czf "$pending" -- "${archive_entries[@]}"
restore_service

# Validate with the service back up, then replace in the same directory.
tar -tzf "$pending" -- "${archive_entries[@]}" >/dev/null
mv -fT -- "$pending" "$archive_path"
pending=""

echo "Created $archive_path"
echo "Copy this archive to the new server and run: ./import-server.sh $(basename -- "$archive_path")"
