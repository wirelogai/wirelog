#!/usr/bin/env bash
set -euo pipefail

readonly expected_origin_ssh="git@github.com:wirelogai/wirelog-typescript.git"
readonly expected_origin_https="https://github.com/wirelogai/wirelog-typescript.git"
readonly expected_origin_https_short="https://github.com/wirelogai/wirelog-typescript"
readonly max_file_bytes=$((5 * 1024 * 1024))

usage() {
  cat <<'USAGE'
Usage:
  ./publish.sh
  ./publish.sh --dry-run

Optional:
  NPM_OTP=123456 ./publish.sh

Safety:
  - Runs only at an exact, remotely published vX.Y.Z tag in the standalone
    wirelog-typescript public mirror.
  - Builds a disposable git archive, never the mutable checkout.
  - Packs, inspects, and scans one immutable tarball, then publishes that exact
    tarball with lifecycle scripts disabled.
  - --dry-run performs all content checks without authenticating or publishing.
USAGE
}

mode="${1:-}"
if [[ "$mode" != "" && "$mode" != "--dry-run" ]]; then
  usage
  exit 1
fi

for command in awk git gitleaks node pnpm tar; do
  if ! command -v "$command" >/dev/null 2>&1; then
    echo "ERROR: required command is not installed: $command" >&2
    exit 1
  fi
done

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(git -C "$script_dir" rev-parse --show-toplevel 2>/dev/null || true)"
if [[ -z "$repo_root" || "$(cd -- "$repo_root" && pwd -P)" != "$script_dir" ]]; then
  echo "ERROR: refusing to publish outside the standalone wirelog-typescript public mirror" >&2
  exit 1
fi
cd "$repo_root"

origin_url="$(git remote get-url origin 2>/dev/null || true)"
if [[ "$origin_url" != "$expected_origin_ssh" && \
      "$origin_url" != "$expected_origin_https" && \
      "$origin_url" != "$expected_origin_https_short" ]]; then
  echo "ERROR: refusing to publish from unexpected origin: $origin_url" >&2
  exit 1
fi
if [[ -n "$(git status --porcelain --untracked-files=all)" ]]; then
  echo "ERROR: public mirror worktree must be clean" >&2
  exit 1
fi

version="$(node -p 'require("./package.json").version')"
if [[ -z "$version" ]]; then
  echo "ERROR: could not read the package version from package.json" >&2
  exit 1
fi
release_tag="v${version}"
source_commit="$(git rev-parse HEAD)"
tag_commit="$(git rev-parse --verify "refs/tags/${release_tag}^{commit}" 2>/dev/null || true)"
if [[ "$tag_commit" != "$source_commit" ]]; then
  echo "ERROR: HEAD must be the exact ${release_tag} release tag" >&2
  exit 1
fi
remote_tag_commit="$(git ls-remote origin "refs/tags/${release_tag}^{}" | awk 'NR == 1 {print $1}')"
if [[ -z "$remote_tag_commit" ]]; then
  remote_tag_commit="$(git ls-remote origin "refs/tags/${release_tag}" | awk 'NR == 1 {print $1}')"
fi
if [[ "$remote_tag_commit" != "$source_commit" ]]; then
  echo "ERROR: ${release_tag} is not published unchanged to origin" >&2
  exit 1
fi

inspected_entries=0
while IFS= read -r -d '' entry; do
  inspected_entries=$((inspected_entries + 1))
  metadata="${entry%%$'\t'*}"
  path="${entry#*$'\t'}"
  mode_bits="${metadata%% *}"
  object="${metadata##* }"
  lower_path="$(printf '%s' "$path" | tr '[:upper:]' '[:lower:]')"

  case "$path" in
    ""|/*|../*|*/../*|*/..)
      echo "ERROR: unsafe release path: $path" >&2
      exit 1
      ;;
  esac
  case "$mode_bits" in
    120000|160000)
      echo "ERROR: symlinks and submodules are forbidden in release trees: $path" >&2
      exit 1
      ;;
  esac
  case "/$lower_path" in
    */.env|*/.env.*|*/.npmrc|*/.pypirc|*/.netrc|*/credentials|*/credentials.*|\
    *.pem|*.key|*.p12|*.pfx|*.tfstate|*.tfstate.*|*/id_rsa|*/id_ed25519|*/.ds_store)
      case "/$lower_path" in
        */.env.example|*/.env.sample) ;;
        *)
          echo "ERROR: forbidden release filename: $path" >&2
          exit 1
          ;;
      esac
      ;;
  esac
  size="$(git cat-file -s "$object")"
  if ((size > max_file_bytes)); then
    echo "ERROR: release file exceeds ${max_file_bytes} bytes: $path" >&2
    exit 1
  fi
done < <(git ls-tree -r -z HEAD)
if ((inspected_entries == 0)); then
  echo "ERROR: release tree is empty or could not be inspected" >&2
  exit 1
fi

npm_otp="${NPM_OTP:-}"
node_auth_token="${NODE_AUTH_TOKEN:-}"
npm_token="${NPM_TOKEN:-}"
unset NPM_OTP NODE_AUTH_TOKEN NPM_TOKEN

tmp_root="$(mktemp -d "${TMPDIR:-/tmp}/wirelog-typescript-publish.XXXXXX")"
cleanup() {
  if [[ -n "${tmp_root:-}" && -d "$tmp_root" ]]; then
    rm -rf -- "$tmp_root"
  fi
}
trap cleanup EXIT INT TERM

source_dir="${tmp_root}/source"
artifact_scan_dir="${tmp_root}/artifact-scan"
build_home="${tmp_root}/home"
npm_user_config="${tmp_root}/npmrc"
npm_global_config="${tmp_root}/global-npmrc"
mkdir -p "$source_dir" "$artifact_scan_dir" "$build_home"
: >"$npm_user_config"
: >"$npm_global_config"
git archive HEAD | tar -x -C "$source_dir"

run_clean_pnpm() {
  env -i \
    PATH="$PATH" \
    HOME="$build_home" \
    TMPDIR="${TMPDIR:-/tmp}" \
    NPM_CONFIG_USERCONFIG="$npm_user_config" \
    NPM_CONFIG_GLOBALCONFIG="$npm_global_config" \
    pnpm "$@"
}

# Rules inside the snapshot could switch the scan off.
if [[ -n "$(git ls-files '.gitleaks*' '*/.gitleaks*')" ]]; then
  echo "ERROR: the package must not hold gitleaks settings" >&2
  exit 1
fi
cat >"${tmp_root}/gitleaks.toml" <<'RULES'
[extend]
useDefault = true
[[rules]]
id = "wirelog-key"
regex = '''\b(?:(?:sk|ak)_[0-9a-z]{32}|aat_[0-9a-z]{40})\b'''
keywords = ["sk_", "ak_", "aat_"]
RULES
scan() {
  gitleaks dir --no-banner --redact --exit-code 1 --ignore-gitleaks-allow \
    --config "${tmp_root}/gitleaks.toml" "$1"
}

echo "Scanning committed source snapshot..."
scan "$source_dir"

echo "Installing dependencies in disposable snapshot..."
(
  cd "$source_dir"
  run_clean_pnpm install --frozen-lockfile
  run_clean_pnpm run build
  run_clean_pnpm test
)

echo "Packing one immutable release tarball..."
package_file="$(cd "$source_dir" && run_clean_pnpm pack --reporter=silent --config.ignore-scripts=true | tail -n 1)"
package_path="${source_dir}/${package_file}"
if [[ -z "$package_file" || ! -f "$package_path" ]]; then
  echo "ERROR: pnpm pack did not produce a tarball" >&2
  exit 1
fi
tar -xzf "$package_path" -C "$artifact_scan_dir"

echo "Scanning exact extracted npm artifact..."
scan "$artifact_scan_dir"
echo "Package contents:"
tar -tzf "$package_path"

if [[ "$mode" == "--dry-run" ]]; then
  echo "Dry run complete for ${release_tag}. Skipping authentication and publish."
  exit 0
fi

if [[ -n "$node_auth_token" ]]; then
  export NODE_AUTH_TOKEN="$node_auth_token"
fi
if [[ -n "$npm_token" ]]; then
  export NPM_TOKEN="$npm_token"
fi
echo "Checking npm registry auth..."
pnpm whoami >/dev/null

publish_cmd=(pnpm publish "$package_path" --ignore-scripts --access public --no-git-checks)
if [[ -n "$npm_otp" ]]; then
  publish_cmd+=(--otp "$npm_otp")
fi

echo "Publishing exact tarball from committed ${release_tag} snapshot..."
"${publish_cmd[@]}"
