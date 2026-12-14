#!/bin/sh
# fetch-ffmpeg.sh — download the pinned ffmpeg/ffprobe and dovi_tool that Ether bundles,
# verify them against packaging/ffmpeg.lock.json, and stage them at
# dist/ffmpeg/<goos>-<goarch>/{ffmpeg,ffprobe,dovi_tool} (+ any bundled shared libs).
#
# internal/transcode finds ffmpeg next to the ether binary (then $PATH), so
# packaging copies this directory's contents beside the binary:
#   linux packages / Docker : /usr/lib/ether/ffmpeg (next to /usr/lib/ether/ether)
#   macOS                   : Ether.app/Contents/Resources/
#   Windows                 : the install directory (ffmpeg.exe)
#
# Usage:
#   scripts/fetch-ffmpeg.sh                    # host platform only
#   scripts/fetch-ffmpeg.sh linux-amd64 linux-arm64 windows-amd64
#   scripts/fetch-ffmpeg.sh all
# Env: FFMPEG_OUT (default dist/ffmpeg), FFMPEG_LOCK (default packaging/ffmpeg.lock.json)
#
# Requires: curl, tar (xz), unzip or python (windows targets), a working
# python3/python or jq, shasum/sha256sum.
# The builds are GPL builds of FFmpeg from jellyfin/jellyfin-ffmpeg; Ether is
# GPLv3 so redistribution with source offer is fine — see THIRD_PARTY_NOTICES.md.
set -eu

# shellcheck disable=SC1007 # CDPATH= intentionally clears CDPATH for cd
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
BUNDLED_LOCK="$ROOT/packaging/ffmpeg.lock.json"
LOCK=${FFMPEG_LOCK:-"$BUNDLED_LOCK"}
OUT=${FFMPEG_OUT:-"$ROOT/dist/ffmpeg"}

# PY is a python that really runs. On Windows runners `python3` can be the
# Microsoft Store stub: present on PATH, but it does not execute code.
PY=
for cand in python3 python; do
  if command -v "$cand" >/dev/null 2>&1 && "$cand" -c 'import json' >/dev/null 2>&1; then
    PY=$cand
    break
  fi
done

host_platform() {
  os=$(uname -s)
  arch=$(uname -m)
  case "$os" in
    Linux) goos=linux ;;
    Darwin) goos=darwin ;;
    MINGW*|MSYS*|CYGWIN*) goos=windows ;;
    *) echo "fetch-ffmpeg: unsupported OS $os" >&2; exit 1 ;;
  esac
  case "$arch" in
    x86_64|amd64) goarch=amd64 ;;
    arm64|aarch64) goarch=arm64 ;;
    *) echo "fetch-ffmpeg: unsupported architecture $arch" >&2; exit 1 ;;
  esac
  echo "$goos-$goarch"
}

# lock_field <platform> <field> [lock] — read from the lock JSON.
lock_field() (
  lock_file=${3:-"$LOCK"}
  if [ -n "$PY" ]; then
    "$PY" - "$lock_file" "$1" "$2" <<'PY'
import json, sys
lock, plat, field = sys.argv[1], sys.argv[2], sys.argv[3]
with open(lock) as f:
    data = json.load(f)
try:
    print(data["artifacts"][plat][field])
except KeyError:
    sys.exit(1)
PY
  elif command -v jq >/dev/null 2>&1; then
    jq -er --arg p "$1" --arg f "$2" '.artifacts[$p][$f]' "$lock_file"
  else
    echo "fetch-ffmpeg: need a working python3/python or jq to read $lock_file" >&2
    exit 1
  fi
)

all_platforms() {
  if [ -n "$PY" ]; then
    "$PY" -c 'import json,sys; print(" ".join(json.load(open(sys.argv[1]))["artifacts"]))' "$LOCK"
  else
    jq -r '.artifacts | keys | join(" ")' "$LOCK"
  fi
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

# github_api_asset <url> prints the API download URL for a GitHub release
# asset link. GitHub's release-download front end sometimes answers 504 for
# an asset for hours while the API serves it fine; the SHA-256 pin still
# decides whether the bytes are used.
github_api_asset() {
  case "$1" in
    https://github.com/*/releases/download/*) ;;
    *) return 1 ;;
  esac
  rest=${1#https://github.com/}
  repo=$(printf '%s' "$rest" | cut -d/ -f1-2)
  tag=$(printf '%s' "$rest" | cut -d/ -f5)
  name=$(printf '%s' "$rest" | cut -d/ -f6-)
  meta=$(curl -fsSL --retry 3 ${GITHUB_TOKEN:+-H "Authorization: Bearer $GITHUB_TOKEN"} "https://api.github.com/repos/$repo/releases/tags/$tag") || return 1
  if [ -n "$PY" ]; then
    printf '%s' "$meta" | "$PY" -c 'import json,sys
name=sys.argv[1]
for a in json.load(sys.stdin).get("assets", []):
    if a.get("name") == name:
        print(a["url"]); break
else:
    sys.exit(1)' "$name"
  else
    printf '%s' "$meta" | jq -er --arg n "$name" '.assets[] | select(.name == $n) | .url'
  fi
}

download_and_unpack() (
  url=$1
  want=$2
  tmp=$3
  archive="$tmp/archive"
  echo "fetch-ffmpeg: downloading $plat from $url"
  if ! curl -fL --retry 3 -o "$archive" "$url"; then
    api=$(github_api_asset "$url") || { echo "fetch-ffmpeg: download failed: $url" >&2; exit 1; }
    echo "fetch-ffmpeg: retrying $plat through the GitHub API"
    curl -fL --retry 3 -H "Accept: application/octet-stream" ${GITHUB_TOKEN:+-H "Authorization: Bearer $GITHUB_TOKEN"} -o "$archive" "$api"
  fi
  got=$(sha256_of "$archive")
  if [ "$got" != "$want" ]; then
    echo "fetch-ffmpeg: SHA-256 mismatch for $plat" >&2
    echo "  want $want" >&2
    echo "  got  $got" >&2
    echo "Refusing to use it. If the pin moved, update packaging/ffmpeg.lock.json." >&2
    exit 1
  fi
  mkdir -p "$tmp/unpacked"
  case "$url" in
    *.tar.xz|*.txz) tar -xJf "$archive" -C "$tmp/unpacked" ;;
    *.tar.gz|*.tgz) tar -xzf "$archive" -C "$tmp/unpacked" ;;
    *.zip)
      if command -v unzip >/dev/null 2>&1; then
        unzip -q "$archive" -d "$tmp/unpacked"
      elif [ -n "$PY" ]; then
        "$PY" -m zipfile -e "$archive" "$tmp/unpacked"
      else
        echo "fetch-ffmpeg: need unzip or python to unpack $url" >&2
        exit 1
      fi
      ;;
    *) echo "fetch-ffmpeg: unknown archive type: $url" >&2; exit 1 ;;
  esac
)

fetch_dovi() (
  plat=$1
  # Custom FFmpeg locks can keep their existing format. The bundle
  # pins dovi_tool independently of the selected FFmpeg archives.
  url=$(lock_field "$plat" dovi_url "$BUNDLED_LOCK") || return 0
  want=$(lock_field "$plat" dovi_sha256 "$BUNDLED_LOCK")
  dest="$OUT/$plat"
  case "$plat" in
    windows-*) tool=dovi_tool.exe ;;
    *) tool=dovi_tool ;;
  esac
  if [ -x "$dest/$tool" ] && [ -f "$dest/.dovi-sha256" ] && [ "$(cat "$dest/.dovi-sha256")" = "$want" ]; then
    return 0
  fi
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT INT TERM
  download_and_unpack "$url" "$want" "$tmp"
  binary=$(find "$tmp/unpacked" -maxdepth 3 -name "$tool" -type f | head -n 1)
  if [ -z "$binary" ]; then
    echo "fetch-ffmpeg: $tool not found in $plat archive" >&2
    exit 1
  fi
  install -m 755 "$binary" "$dest/$tool"
  echo "$want" > "$dest/.dovi-sha256"
)

fetch_one() {
  plat=$1
  url=$(lock_field "$plat" url) || { echo "fetch-ffmpeg: no lock entry for $plat" >&2; exit 1; }
  want=$(lock_field "$plat" sha256)
  dest="$OUT/$plat"
  case "$plat" in
    windows-*) ff=ffmpeg.exe; fp=ffprobe.exe ;;
    *) ff=ffmpeg; fp=ffprobe ;;
  esac
  if [ -x "$dest/$ff" ] && [ -x "$dest/$fp" ] && [ -f "$dest/.sha256" ] && [ "$(cat "$dest/.sha256")" = "$want" ]; then
    echo "fetch-ffmpeg: $plat already staged (lock match)"
    return 0
  fi
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT INT TERM
  download_and_unpack "$url" "$want" "$tmp"
  mkdir -p "$dest"
  # Find the binaries (top level in jellyfin-ffmpeg portable builds, but be
  # tolerant of a wrapping directory). Copy siblings too: the linux portable
  # build ships shared libs the binaries need.
  ffpath=$(find "$tmp/unpacked" -maxdepth 3 -name "$ff" -type f | head -n 1)
  fppath=$(find "$tmp/unpacked" -maxdepth 3 -name "$fp" -type f | head -n 1)
  if [ -z "$ffpath" ] || [ -z "$fppath" ]; then
    echo "fetch-ffmpeg: ffmpeg/ffprobe not found in $plat archive" >&2
    find "$tmp/unpacked" -maxdepth 3 | head -n 50 >&2
    exit 1
  fi
  bindir=$(dirname "$ffpath")
  cp -R "$bindir/." "$dest/"
  chmod +x "$dest/$ff" "$dest/$fp" 2>/dev/null || true
  echo "$want" > "$dest/.sha256"
  rm -rf "$tmp"
  trap - EXIT INT TERM
  echo "fetch-ffmpeg: staged $plat -> $dest ($ff, $fp)"
}

if [ "$#" -eq 0 ]; then
  set -- "$(host_platform)"
elif [ "$1" = "all" ]; then
  # shellcheck disable=SC2046
  set -- $(all_platforms)
fi

for plat in "$@"; do
  fetch_one "$plat"
  fetch_dovi "$plat"
done
echo "fetch-ffmpeg: done"
