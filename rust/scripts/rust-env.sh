#!/usr/bin/env bash
# Keep all Rust build artifacts, caches, and temp files strictly on the external drive.
# Usage: source rust/scripts/rust-env.sh

export PATH="${HOME}/.cargo/bin:/opt/homebrew/bin:/usr/local/bin:${PATH}"

HEXGATE_RUST_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/.." && pwd)" || {
  echo "rust-env.sh: cannot resolve rust root" >&2
  exit 1
}
export HEXGATE_RUST_ROOT

export CARGO_TARGET_DIR="${HEXGATE_RUST_ROOT}/target"
export CARGO_HOME="${HEXGATE_RUST_ROOT}/.cargo-home"
export TMPDIR="${HEXGATE_RUST_ROOT}/.tmp"
export TMP="${TMPDIR}"
export TEMP="${TMPDIR}"
export SQLITE_TMPDIR="${TMPDIR}"
export XDG_CACHE_HOME="${HEXGATE_RUST_ROOT}/.cache"

mkdir -p "${CARGO_TARGET_DIR}" "${CARGO_HOME}" "${TMPDIR}" "${XDG_CACHE_HOME}"
