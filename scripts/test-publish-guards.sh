#!/usr/bin/env bash
set -euo pipefail

repo_root="$(git rev-parse --show-toplevel)"
readonly repo_root
readonly sentinel="WIRELOG_PUBLISH_SENTINEL_SECRET"

tmp_root="$(mktemp -d "${TMPDIR:-/tmp}/wirelog-publish-guards.XXXXXX")"
cleanup() {
  if [[ -n "${tmp_root:-}" && -d "$tmp_root" ]]; then
    rm -rf -- "$tmp_root"
  fi
}
trap cleanup EXIT INT TERM

stub_bin="${tmp_root}/bin"
git_stub_bin="${tmp_root}/git-bin"
auth_marker="${tmp_root}/registry-auth-called"
mkdir -p "$stub_bin" "$git_stub_bin"

real_git="$(command -v git)"
cat >"${stub_bin}/git" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == "ls-remote" ]]; then
  printf '%s\trefs/tags/%s\n' "$EXPECTED_COMMIT" "$EXPECTED_TAG"
  exit 0
fi
exec "$REAL_GIT" "$@"
EOF
cp "${stub_bin}/git" "${git_stub_bin}/git"

cat >"${stub_bin}/gitleaks" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${GITLEAKS_FAIL:-0}" == "1" ]]; then
  exit 42
fi
scan_dir="${!#}"
if grep -rq 'WIRELOG_PUBLISH_SENTINEL_SECRET' "$scan_dir"; then
  echo "sentinel reached scanned release content" >&2
  exit 1
fi
EOF

cat >"${stub_bin}/uv" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ -n "${PYPI_TOKEN:-}${TWINE_USERNAME:-}${TWINE_PASSWORD:-}" ]]; then
  echo "PyPI credentials reached a preflight subprocess" >&2
  exit 1
fi
if [[ "${1:-}" == "pip" && " $* " != *" --require-hashes "* ]]; then
  echo "publishing tools were installed without hashes" >&2
  exit 1
fi
if [[ "${1:-}" == "venv" ]]; then
  mkdir -p "${!#}/bin"
  printf '#!/usr/bin/env bash\n[[ "$1" == "check" ]] || { : >"$AUTH_MARKER"; exit 1; }\n' >"${!#}/bin/twine"
  chmod +x "${!#}/bin/twine"
fi
if [[ "${1:-}" == "build" ]]; then
  mkdir -p dist .publish-fixture
  printf 'safe\n' >.publish-fixture/content.txt
  tar -czf dist/wirelog-test.tar.gz -C .publish-fixture content.txt
  (
    cd .publish-fixture
    zip -q ../dist/wirelog-test-py3-none-any.whl content.txt
  )
  rm -rf .publish-fixture
fi
EOF

cat >"${stub_bin}/pnpm" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  install|run|test)
    if [[ -n "${NPM_OTP:-}${NODE_AUTH_TOKEN:-}${NPM_TOKEN:-}" ]]; then
      echo "pnpm credentials reached a preflight subprocess" >&2
      exit 1
    fi
    if [[ -f "${HOME}/.npmrc" ]] && grep -q 'WIRELOG_PUBLISH_SENTINEL_SECRET' "${HOME}/.npmrc"; then
      echo "persisted npm credentials reached a preflight subprocess" >&2
      exit 1
    fi
    if [[ -n "${NPM_CONFIG_USERCONFIG:-}" && -f "$NPM_CONFIG_USERCONFIG" ]] && \
       grep -q 'WIRELOG_PUBLISH_SENTINEL_SECRET' "$NPM_CONFIG_USERCONFIG"; then
      echo "custom npm credentials reached a preflight subprocess" >&2
      exit 1
    fi
    ;;
  pack)
    if grep -rq 'WIRELOG_PUBLISH_SENTINEL_SECRET' .; then
      echo "ignored checkout content reached disposable build" >&2
      exit 1
    fi
    mkdir -p .publish-fixture/package
    printf 'safe\n' >.publish-fixture/package/index.js
    tar -czf wirelog-test.tgz -C .publish-fixture package
    rm -rf .publish-fixture
    printf 'wirelog-test.tgz\n'
    ;;
  whoami|publish)
    : >"$AUTH_MARKER"
    echo "registry authentication or publish ran during dry run" >&2
    exit 1
    ;;
esac
EOF
chmod +x "${stub_bin}/git" "${git_stub_bin}/git" \
  "${stub_bin}/gitleaks" "${stub_bin}/uv" "${stub_bin}/pnpm"

make_public_fixture() {
  local prefix="$1"
  local fixture="$2"
  local origin="$3"
  local tag="$4"

  mkdir -p "$fixture"
  git -C "$repo_root" archive "HEAD:${prefix}" | tar -x -C "$fixture"
  cp "${repo_root}/${prefix}/publish.sh" "${fixture}/publish.sh"
  chmod +x "${fixture}/publish.sh"
  "$real_git" -C "$fixture" init -q
  "$real_git" -C "$fixture" config user.name "WireLog Test"
  "$real_git" -C "$fixture" config user.email "test@wirelog.invalid"
  "$real_git" -C "$fixture" add -A
  "$real_git" -C "$fixture" commit -qm "test public snapshot"
  "$real_git" -C "$fixture" tag "$tag"
  "$real_git" -C "$fixture" remote add origin "$origin"
}

expect_failure() {
  local expected="$1"
  shift
  local output
  local status
  set +e
  output="$("$@" 2>&1)"
  status=$?
  set -e
  if [[ "$status" -eq 0 || "$output" != *"$expected"* ]]; then
    echo "expected failure containing '$expected', status=$status" >&2
    echo "$output" >&2
    exit 1
  fi
}

bash -n "${repo_root}/clients/python/publish.sh" "${repo_root}/clients/typescript/publish.sh"
# The stubs stand in for uv, pnpm and gitleaks, which a CI machine may not have.
expect_failure "standalone wirelog-python public mirror" \
  env PATH="${stub_bin}:$PATH" REAL_GIT="$real_git" "${repo_root}/clients/python/publish.sh" --dry-run
expect_failure "standalone wirelog-typescript public mirror" \
  env PATH="${stub_bin}:$PATH" REAL_GIT="$real_git" "${repo_root}/clients/typescript/publish.sh" --dry-run

python_fixture="${tmp_root}/python"
python_tag="v$(sed -n 's/^version = "\([^"]*\)"$/\1/p' "${repo_root}/clients/python/pyproject.toml")"
make_public_fixture \
  clients/python "$python_fixture" \
  https://github.com/wirelogai/wirelog-python.git "$python_tag"
printf '%s\n' "$sentinel" >"${python_fixture}/.env.local"
python_commit="$($real_git -C "$python_fixture" rev-parse HEAD)"
PATH="${stub_bin}:$PATH" \
REAL_GIT="$real_git" EXPECTED_COMMIT="$python_commit" EXPECTED_TAG="$python_tag" \
PYPI_TOKEN="$sentinel" AUTH_MARKER="$auth_marker" \
  "${python_fixture}/publish.sh" --dry-run

printf '%s\n' "$sentinel" >"${python_fixture}/src/wirelog/untracked_leak.py"
expect_failure "worktree must be clean" env \
  PATH="${stub_bin}:$PATH" REAL_GIT="$real_git" \
  EXPECTED_COMMIT="$python_commit" EXPECTED_TAG="$python_tag" \
  "${python_fixture}/publish.sh" --dry-run
rm -f "${python_fixture}/src/wirelog/untracked_leak.py"

printf '[allowlist]\npaths = [".*"]\n' >"${python_fixture}/.gitleaks.toml"
"$real_git" -C "$python_fixture" add .gitleaks.toml
"$real_git" -C "$python_fixture" commit -qm "switch the scan off"
"$real_git" -C "$python_fixture" tag -f "$python_tag" >/dev/null
expect_failure "must not hold gitleaks settings" env \
  PATH="${stub_bin}:$PATH" REAL_GIT="$real_git" \
  EXPECTED_COMMIT="$("$real_git" -C "$python_fixture" rev-parse HEAD)" EXPECTED_TAG="$python_tag" \
  "${python_fixture}/publish.sh" --dry-run

typescript_fixture="${tmp_root}/typescript"
typescript_tag="v$(node -p 'require(process.argv[1]).version' "${repo_root}/clients/typescript/package.json")"
make_public_fixture \
  clients/typescript "$typescript_fixture" \
  https://github.com/wirelogai/wirelog-typescript.git "$typescript_tag"
mkdir -p "${typescript_fixture}/dist"
printf '%s\n' "$sentinel" >"${typescript_fixture}/dist/stale-secret.js"
typescript_home="${tmp_root}/typescript-home"
mkdir -p "$typescript_home"
printf '//registry.npmjs.org/:_authToken=%s\n' "$sentinel" >"${typescript_home}/.npmrc"
printf '//registry.npmjs.org/:_authToken=%s\n' "$sentinel" >"${typescript_home}/custom-npmrc"
typescript_commit="$($real_git -C "$typescript_fixture" rev-parse HEAD)"
PATH="${stub_bin}:$PATH" \
REAL_GIT="$real_git" EXPECTED_COMMIT="$typescript_commit" EXPECTED_TAG="$typescript_tag" \
HOME="$typescript_home" NPM_CONFIG_USERCONFIG="${typescript_home}/custom-npmrc" \
NODE_AUTH_TOKEN="$sentinel" NPM_OTP=123456 AUTH_MARKER="$auth_marker" \
  "${typescript_fixture}/publish.sh" --dry-run

if [[ -e "$auth_marker" ]]; then
  echo "registry auth or upload was reached during a dry run" >&2
  exit 1
fi

if [[ "${WIRELOG_REAL_PUBLISH_BUILD:-0}" == "1" ]]; then
  PATH="${git_stub_bin}:$PATH" \
  REAL_GIT="$real_git" EXPECTED_COMMIT="$python_commit" EXPECTED_TAG="$python_tag" \
  PYPI_TOKEN="$sentinel" \
    "${python_fixture}/publish.sh" --dry-run
  PATH="${git_stub_bin}:$PATH" \
  REAL_GIT="$real_git" EXPECTED_COMMIT="$typescript_commit" EXPECTED_TAG="$typescript_tag" \
  HOME="$typescript_home" NPM_CONFIG_USERCONFIG="${typescript_home}/custom-npmrc" \
  NODE_AUTH_TOKEN="$sentinel" NPM_OTP=123456 \
    "${typescript_fixture}/publish.sh" --dry-run
fi

echo "Public recovery publish guards passed."
