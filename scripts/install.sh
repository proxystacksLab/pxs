#!/bin/sh
set -eu

REPO="${PXS_REPO:-proxystacksLab/pxs}"
VERSION="${PXS_VERSION:-latest}"
INSTALL_DIR="${PXS_INSTALL_DIR:-}"
BASE_URL="${PXS_RELEASE_BASE_URL:-}"
TOKEN="${GITHUB_TOKEN:-${GH_TOKEN:-}}"

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Missing required command: $1" >&2
    exit 1
  fi
}

need_cmd curl
need_cmd tar
need_cmd awk

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in
  darwin|linux) ;;
  mingw*|msys*|cygwin*)
    echo "Windows detected. Use scripts/install.ps1 from PowerShell instead." >&2
    exit 1
    ;;
  *)
    echo "Unsupported OS: $OS" >&2
    exit 1
    ;;
esac

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)
    echo "Unsupported CPU architecture: $ARCH_RAW" >&2
    exit 1
    ;;
esac

TAG=""
if [ "$VERSION" != "latest" ]; then
  case "$VERSION" in
    v*) TAG="$VERSION" ;;
    *) TAG="v$VERSION" ;;
  esac
fi

if [ -z "$INSTALL_DIR" ]; then
  if [ -w /usr/local/bin ]; then
    INSTALL_DIR="/usr/local/bin"
  else
    INSTALL_DIR="$HOME/.local/bin"
  fi
fi

mkdir -p "$INSTALL_DIR"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT INT TERM

archive_name_from_checksums() {
  awk -v tail="_${OS}_${ARCH}.tar.gz" '
    $2 ~ /^pxs_/ && substr($2, length($2) - length(tail) + 1) == tail { print $2; exit }
  ' "$TMP_DIR/checksums.txt"
}

download_public() {
  if ! curl -fsSL "$1" -o "$2"; then
    echo "Failed downloading $1" >&2
    echo "If $REPO is private, set GITHUB_TOKEN or GH_TOKEN, or authenticate the gh CLI." >&2
    exit 1
  fi
}

extract_api_asset_url() {
  tr -d ' \t\r\n' < "$TMP_DIR/release.json" | awk -v name="$1" '
    BEGIN { RS="[}][,][{]" }
    {
      pattern = "\"url\":\"https://api.github.com/repos/[^\"]+/releases/assets/[0-9]+\"[^{]*\"name\":\"" name "\""
      if (match($0, pattern)) {
        url = substr($0, RSTART, RLENGTH)
        sub(/^"url":"/, "", url)
        sub(/".*/, "", url)
        print url
        exit
      }
    }
  '
}

download_api_asset() {
  if ! curl -fsSL \
    -H "Authorization: Bearer $TOKEN" \
    -H "Accept: application/octet-stream" \
    -H "User-Agent: pxs-installer" \
    "$1" -o "$2"; then
    echo "Failed downloading release asset from the GitHub API." >&2
    echo "Check that the token can read releases for $REPO." >&2
    exit 1
  fi
}

download_with_api() {
  if [ "$VERSION" = "latest" ]; then
    RELEASE_API_URL="https://api.github.com/repos/$REPO/releases/latest"
  else
    RELEASE_API_URL="https://api.github.com/repos/$REPO/releases/tags/$TAG"
  fi

  if ! curl -fsSL \
    -H "Authorization: Bearer $TOKEN" \
    -H "Accept: application/vnd.github+json" \
    -H "User-Agent: pxs-installer" \
    "$RELEASE_API_URL" -o "$TMP_DIR/release.json"; then
    echo "Failed resolving release $VERSION for $REPO through the GitHub API." >&2
    echo "Check GITHUB_TOKEN/GH_TOKEN and the token's repository access." >&2
    exit 1
  fi

  CHECKSUMS_ASSET_URL="$(extract_api_asset_url checksums.txt)"
  if [ -z "$CHECKSUMS_ASSET_URL" ]; then
    echo "Release $VERSION does not contain checksums.txt" >&2
    exit 1
  fi
  download_api_asset "$CHECKSUMS_ASSET_URL" "$TMP_DIR/checksums.txt"

  ARCHIVE_NAME="$(archive_name_from_checksums)"
  if [ -z "$ARCHIVE_NAME" ]; then
    echo "Could not locate release archive for ${OS}/${ARCH} in checksums.txt" >&2
    exit 1
  fi

  ARCHIVE_ASSET_URL="$(extract_api_asset_url "$ARCHIVE_NAME")"
  if [ -z "$ARCHIVE_ASSET_URL" ]; then
    echo "Release $VERSION does not contain $ARCHIVE_NAME" >&2
    exit 1
  fi
  download_api_asset "$ARCHIVE_ASSET_URL" "$TMP_DIR/$ARCHIVE_NAME"
}

gh_download_asset() {
  if ! gh release download "$1" --repo "$REPO" --pattern "$2" --dir "$TMP_DIR" --clobber >/dev/null; then
    echo "Failed downloading $2 from release $1 with gh." >&2
    exit 1
  fi
}

download_with_gh() {
  if [ "$VERSION" = "latest" ]; then
    if ! TAG="$(gh release view --repo "$REPO" --json tagName --jq .tagName 2>/dev/null)"; then
      TAG=""
    fi
    if [ -z "$TAG" ]; then
      echo "Failed resolving the latest release for $REPO with gh." >&2
      exit 1
    fi
  fi

  gh_download_asset "$TAG" checksums.txt
  ARCHIVE_NAME="$(archive_name_from_checksums)"
  if [ -z "$ARCHIVE_NAME" ]; then
    echo "Could not locate release archive for ${OS}/${ARCH} in checksums.txt" >&2
    exit 1
  fi
  gh_download_asset "$TAG" "$ARCHIVE_NAME"
}

download_with_base_url() {
  TRIMMED_BASE_URL="$(printf '%s' "$1" | sed 's:/*$::')"
  download_public "$TRIMMED_BASE_URL/checksums.txt" "$TMP_DIR/checksums.txt"
  ARCHIVE_NAME="$(archive_name_from_checksums)"
  if [ -z "$ARCHIVE_NAME" ]; then
    echo "Could not locate release archive for ${OS}/${ARCH} in checksums.txt" >&2
    exit 1
  fi
  download_public "$TRIMMED_BASE_URL/$ARCHIVE_NAME" "$TMP_DIR/$ARCHIVE_NAME"
}

if [ -n "$BASE_URL" ]; then
  download_with_base_url "$BASE_URL"
elif [ -n "$TOKEN" ]; then
  download_with_api
elif command -v gh >/dev/null 2>&1 && gh auth status >/dev/null 2>&1; then
  download_with_gh
else
  if [ "$VERSION" = "latest" ]; then
    PUBLIC_BASE_URL="https://github.com/$REPO/releases/latest/download"
  else
    PUBLIC_BASE_URL="https://github.com/$REPO/releases/download/$TAG"
  fi
  download_with_base_url "$PUBLIC_BASE_URL"
fi

EXPECTED_SHA256="$(awk -v file="$ARCHIVE_NAME" '$2 == file { print $1; exit }' "$TMP_DIR/checksums.txt")"
if [ -z "$EXPECTED_SHA256" ]; then
  echo "checksums.txt does not contain an entry for $ARCHIVE_NAME" >&2
  exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_SHA256="$(sha256sum "$TMP_DIR/$ARCHIVE_NAME" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL_SHA256="$(shasum -a 256 "$TMP_DIR/$ARCHIVE_NAME" | awk '{ print $1 }')"
else
  echo "Missing required checksum command: sha256sum or shasum" >&2
  exit 1
fi

if [ "$ACTUAL_SHA256" != "$EXPECTED_SHA256" ]; then
  echo "Checksum verification failed for $ARCHIVE_NAME" >&2
  exit 1
fi

tar -xzf "$TMP_DIR/$ARCHIVE_NAME" -C "$TMP_DIR"
if [ ! -f "$TMP_DIR/pxs" ]; then
  echo "Archive $ARCHIVE_NAME did not contain a pxs binary" >&2
  exit 1
fi

cp "$TMP_DIR/pxs" "$INSTALL_DIR/pxs"
chmod 0755 "$INSTALL_DIR/pxs"

echo "Installed pxs to $INSTALL_DIR/pxs"
"$INSTALL_DIR/pxs" version
