#!/usr/bin/env bash
set -euo pipefail

readonly expected_origin_ssh="git@github.com:wirelogai/wirelog.git"
readonly expected_origin_https="https://github.com/wirelogai/wirelog.git"
readonly expected_origin_https_short="https://github.com/wirelogai/wirelog"
readonly mirror_name="WireLog Mirror"
readonly mirror_email="hello@wirelog.ai"
readonly max_file_bytes=$((5 * 1024 * 1024))

usage() {
  cat <<'EOF'
Usage: scripts/mirror-public.sh [--push --approve SHA256]
                                [--source REF] [--tag vX.Y.Z]
                                [COMPONENT ...]

Copy the SDKs, the CLI, the docs, the skills and the examples to their own
repositories, for releases. A dry run
performs every safety check, prints an exact SHA-256 approval digest, and writes
nothing remotely. Publishing requires a second invocation with --push and the
printed digest:

  scripts/mirror-public.sh go
  scripts/mirror-public.sh --push --approve <sha256> go

Components: go python typescript cli docs skills examples

Release example:

  git tag client-go/v0.3.0
  git push origin client-go/v0.3.0
  scripts/mirror-public.sh --source client-go/v0.3.0 --tag v0.3.0 go
  scripts/mirror-public.sh --push --approve <sha256> \
    --source client-go/v0.3.0 --tag v0.3.0 go
EOF
}

push=0
source_ref=origin/main
public_tag=
approved_digest=
components=()

while (($# > 0)); do
  case "$1" in
    --push)
      push=1
      ;;
    --approve)
      shift
      if (($# == 0)); then
        echo "error: --approve requires a SHA-256 digest" >&2
        exit 2
      fi
      approved_digest="$1"
      ;;
    --source)
      shift
      if (($# == 0)); then
        echo "error: --source requires a ref" >&2
        exit 2
      fi
      source_ref="$1"
      ;;
    --tag)
      shift
      if (($# == 0)); then
        echo "error: --tag requires vX.Y.Z" >&2
        exit 2
      fi
      public_tag="$1"
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    --*)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
    *)
      components+=("$1")
      ;;
  esac
  shift
done

if ((${#components[@]} == 0)); then
  components=(go python typescript cli docs skills examples)
fi

if ((push == 1)); then
  if [[ -z "$approved_digest" ]]; then
    echo "error: --push requires --approve with the dry-run SHA-256 digest" >&2
    exit 2
  fi
  if ((${#components[@]} != 1)); then
    echo "error: publish one component at a time so approval binds one export" >&2
    exit 2
  fi
elif [[ -n "$approved_digest" ]]; then
  echo "error: --approve is valid only with --push" >&2
  exit 2
fi

if [[ -n "$public_tag" ]]; then
  if [[ ! "$public_tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.-][0-9A-Za-z.-]+)?$ ]]; then
    echo "error: tag must look like vX.Y.Z: $public_tag" >&2
    exit 2
  fi
  if ((${#components[@]} != 1)); then
    echo "error: --tag requires exactly one component" >&2
    exit 2
  fi
fi

for command in awk git gitleaks sed tar tr wc; do
  if ! command -v "$command" >/dev/null 2>&1; then
    echo "error: required command is not installed: $command" >&2
    exit 1
  fi
done

if command -v sha256sum >/dev/null 2>&1; then
  sha256() {
    sha256sum | awk '{print $1}'
  }
elif command -v shasum >/dev/null 2>&1; then
  sha256() {
    shasum -a 256 | awk '{print $1}'
  }
else
  echo "error: sha256sum or shasum is required" >&2
  exit 1
fi

remote_tag_commit() {
  local remote_url="$1"
  local tag_name="$2"
  local peeled
  local direct

  peeled="$(git ls-remote "$remote_url" "refs/tags/${tag_name}^{}" | awk '{print $1}')"
  if [[ -n "$peeled" ]]; then
    printf '%s\n' "$peeled"
    return
  fi

  direct="$(git ls-remote "$remote_url" "refs/tags/${tag_name}" | awk '{print $1}')"
  printf '%s\n' "$direct"
}

validate_public_head() {
  local component_name="$1"
  local component_prefix="$2"
  local remote_commit="$3"
  local initial_commit="$4"
  local parent_line
  local parent_commit
  local expected_time
  local remote_tree
  local remote_manifest
  local recorded_manifest

  if [[ "$remote_commit" == "$initial_commit" ]]; then
    return
  fi

  parent_line="$(git rev-list --parents -n 1 "$remote_commit")"
  if [[ "$(wc -w <<<"$parent_line" | tr -d ' ')" != "2" ]]; then
    echo "error: public $component_name main is not a recognized mirror commit" >&2
    exit 1
  fi
  parent_commit="${parent_line##* }"
  expected_time="$(( $(git show -s --format=%ct "$parent_commit") + 1 ))"

  if [[ "$(git show -s --format=%an "$remote_commit")" != "$mirror_name" ||
        "$(git show -s --format=%ae "$remote_commit")" != "$mirror_email" ||
        "$(git show -s --format=%cn "$remote_commit")" != "$mirror_name" ||
        "$(git show -s --format=%ce "$remote_commit")" != "$mirror_email" ||
        "$(git show -s --format=%ct "$remote_commit")" != "$expected_time" ||
        "$(git show -s --format=%s "$remote_commit")" != "Sync $component_name from WireLog canonical source" ]]; then
    echo "error: public $component_name main was changed outside the mirror protocol" >&2
    exit 1
  fi

  remote_tree="$(git rev-parse "${remote_commit}^{tree}")"
  remote_manifest="$({
    printf 'wirelog-public-v1\0%s\0' "$component_prefix"
    git ls-tree -r -z "$remote_tree"
  } | sha256)"
  recorded_manifest="$(git show -s --format=%B "$remote_commit" | sed -n 's/^Public-Manifest-SHA256: //p')"

  if [[ "$recorded_manifest" != "$remote_manifest" ]]; then
    echo "error: public $component_name mirror manifest is invalid" >&2
    exit 1
  fi
}

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

origin_url="$(git remote get-url origin)"
if [[ "$origin_url" != "$expected_origin_ssh" && \
      "$origin_url" != "$expected_origin_https" && \
      "$origin_url" != "$expected_origin_https_short" ]]; then
  echo "error: refusing to mirror from unexpected canonical origin: $origin_url" >&2
  exit 1
fi

if [[ -n "$(git status --porcelain)" ]]; then
  echo "error: canonical worktree must be clean before creating a mirror" >&2
  exit 1
fi

git fetch --quiet origin refs/heads/main
origin_main="$(git rev-parse FETCH_HEAD)"
if [[ "$source_ref" == "origin/main" ]]; then
  source_commit="$origin_main"
else
  source_commit="$(git rev-parse --verify "${source_ref}^{commit}")"
fi

if ((push == 1)); then
  if ! git merge-base --is-ancestor "$source_commit" "$origin_main"; then
    echo "error: publish source is not contained in canonical origin/main" >&2
    exit 1
  fi
  if [[ -z "$public_tag" && "$source_commit" != "$origin_main" ]]; then
    echo "error: untagged mirrors must publish the exact canonical origin/main" >&2
    exit 1
  fi
fi

tmp_root="$(mktemp -d "${TMPDIR:-/tmp}/wirelog-mirror.XXXXXX")"
cleanup() {
  if [[ -n "${tmp_root:-}" && -d "$tmp_root" ]]; then
    rm -rf -- "$tmp_root"
  fi
}
trap cleanup EXIT INT TERM

for component in "${components[@]}"; do
  case "$component" in
    go)
      prefix=clients/go
      remote_read=https://github.com/wirelogai/wirelog-go.git
      remote_write=git@github.com:wirelogai/wirelog-go.git
      tag_namespace=client-go
      initial_public_tip=099ba91022b15f210d040a193fe273294873ae21
      ;;
    python)
      prefix=clients/python
      remote_read=https://github.com/wirelogai/wirelog-python.git
      remote_write=git@github.com:wirelogai/wirelog-python.git
      tag_namespace=client-python
      initial_public_tip=838e8720feb38f8c0c5bbcd232e18be02bf2fec5
      ;;
    typescript)
      prefix=clients/typescript
      remote_read=https://github.com/wirelogai/wirelog-typescript.git
      remote_write=git@github.com:wirelogai/wirelog-typescript.git
      tag_namespace=client-typescript
      initial_public_tip=e77cdf5bd24bfa9ff98b75d3d471d8473065f0d5
      ;;
    cli)
      prefix=tools/cli
      remote_read=https://github.com/wirelogai/wirelog-cli.git
      remote_write=git@github.com:wirelogai/wirelog-cli.git
      tag_namespace=cli
      initial_public_tip=19227ad7773121769a627d8cbde83c3cc1e3131e
      ;;
    docs)
      prefix=docs-site
      remote_read=https://github.com/wirelogai/wirelog-docs.git
      remote_write=git@github.com:wirelogai/wirelog-docs.git
      tag_namespace=docs
      initial_public_tip=e779292f960493e6899b4078b128d844e12e42e3
      ;;
    skills)
      prefix=skills
      remote_read=https://github.com/wirelogai/wirelog-skills.git
      remote_write=git@github.com:wirelogai/wirelog-skills.git
      tag_namespace=skills
      initial_public_tip=f0bdbb0152de16ce97ca1a27fc84c356512d00fe
      ;;
    examples)
      prefix=examples
      remote_read=https://github.com/wirelogai/wirelog-examples.git
      remote_write=git@github.com:wirelogai/wirelog-examples.git
      tag_namespace=examples
      initial_public_tip=9f266cf3e3091c69ca5d061b009c085b631cdb09
      ;;
    *)
      echo "error: unknown component: $component" >&2
      exit 2
      ;;
  esac

  canonical_tree="$(git rev-parse --verify "${source_commit}:${prefix}")"
  if [[ "$(git cat-file -t "$canonical_tree")" != "tree" ]]; then
    echo "error: canonical component is not a directory tree: $prefix" >&2
    exit 1
  fi
  export_dir="${tmp_root}/${component}"
  mkdir -p "$export_dir"

  inspected_entries=0
  while IFS= read -r -d '' entry; do
    inspected_entries=$((inspected_entries + 1))
    metadata="${entry%%$'\t'*}"
    path="${entry#*$'\t'}"
    mode="${metadata%% *}"
    object="${metadata##* }"
    lower_path="$(printf '%s' "$path" | tr '[:upper:]' '[:lower:]')"

    case "$path" in
      ""|/*|../*|*/../*|*/..)
        echo "error: unsafe public path: $prefix/$path" >&2
        exit 1
        ;;
    esac

    case "$mode" in
      120000)
        echo "error: symbolic links are forbidden in public mirrors: $prefix/$path" >&2
        exit 1
        ;;
      160000)
        echo "error: submodules are forbidden in public mirrors: $prefix/$path" >&2
        exit 1
        ;;
    esac

    case "/$lower_path" in
      */.env|*/.env.*|*/.npmrc|*/.pypirc|*/.netrc|*/credentials|*/credentials.*|\
      *.pem|*.key|*.p12|*.pfx|*.tfstate|*.tfstate.*|*/id_rsa|*/id_ed25519|*/.ds_store|*/.gitleaks*)
        case "/$lower_path" in
          */.env.example|*/.env.sample) ;;
          *)
            echo "error: forbidden public filename: $prefix/$path" >&2
            exit 1
            ;;
        esac
        ;;
    esac

    size="$(git cat-file -s "$object")"
    if ((size > max_file_bytes)); then
      echo "error: public file exceeds ${max_file_bytes} bytes: $prefix/$path" >&2
      exit 1
    fi
  done < <(git ls-tree -r -z "$canonical_tree")

  if ((inspected_entries == 0)); then
    echo "error: public component is empty or its tree could not be inspected: $prefix" >&2
    exit 1
  fi

  manifest_digest="$({
    printf 'wirelog-public-v1\0%s\0' "$prefix"
    git ls-tree -r -z "$canonical_tree"
  } | sha256)"
  git archive "$canonical_tree" | tar -x -C "$export_dir"

  echo "==> $component: scanning exact exported tree with gitleaks"
  gitleaks dir --no-banner --redact --exit-code 1 --ignore-gitleaks-allow \
    --config "$repo_root/.gitleaks.toml" "$export_dir"

  if [[ -n "$public_tag" ]]; then
    canonical_tag="${tag_namespace}/${public_tag}"
    canonical_tag_commit="$(git rev-parse --verify "refs/tags/${canonical_tag}^{commit}" 2>/dev/null || true)"
    if [[ -z "$canonical_tag_commit" || "$canonical_tag_commit" != "$source_commit" ]]; then
      echo "error: $canonical_tag must exist and point to $source_ref" >&2
      exit 1
    fi

    remote_canonical_tag="$(remote_tag_commit origin "$canonical_tag")"
    if [[ "$remote_canonical_tag" != "$source_commit" ]]; then
      echo "error: canonical tag is not published unchanged to origin: $canonical_tag" >&2
      exit 1
    fi

    if [[ -n "$(git ls-remote --tags "$remote_read" "refs/tags/${public_tag}" "refs/tags/${public_tag}^{}")" ]]; then
      echo "error: public tag already exists: $remote_read $public_tag" >&2
      exit 1
    fi
  fi

  git fetch --quiet --no-tags "$remote_read" refs/heads/main
  remote_commit="$(git rev-parse FETCH_HEAD)"
  validate_public_head "$component" "$prefix" "$remote_commit" "$initial_public_tip"
  remote_tree="$(git rev-parse "${remote_commit}^{tree}")"
  approval_digest="$({
    printf 'wirelog-approval-v1\0%s\0%s\0%s\0' \
      "$component" "$remote_commit" "$manifest_digest"
  } | sha256)"
  if [[ "$remote_tree" == "$canonical_tree" ]]; then
    mirror_commit="$remote_commit"
  else
    mirror_time_epoch="$(( $(git show -s --format=%ct "$remote_commit") + 1 ))"
    mirror_time="@${mirror_time_epoch} +0000"
    mirror_commit="$({
      printf 'Sync %s from WireLog canonical source\n\n' "$component"
      printf 'Public-Manifest-SHA256: %s\n' "$manifest_digest"
    } | GIT_AUTHOR_NAME="$mirror_name" \
      GIT_AUTHOR_EMAIL="$mirror_email" \
      GIT_AUTHOR_DATE="$mirror_time" \
      GIT_COMMITTER_NAME="$mirror_name" \
      GIT_COMMITTER_EMAIL="$mirror_email" \
      GIT_COMMITTER_DATE="$mirror_time" \
      git commit-tree "$canonical_tree" -p "$remote_commit")"
  fi

  if [[ "$(git rev-parse "${mirror_commit}^{tree}")" != "$canonical_tree" ]]; then
    echo "error: mirror tree does not exactly equal approved canonical subtree" >&2
    exit 1
  fi
  if ! git merge-base --is-ancestor "$remote_commit" "$mirror_commit"; then
    echo "error: generated mirror is not a fast-forward of public main" >&2
    exit 1
  fi
  if [[ "$mirror_commit" != "$remote_commit" ]]; then
    if [[ "$(git rev-list --count "${remote_commit}..${mirror_commit}")" != "1" ||
          "$(git rev-parse "${mirror_commit}^")" != "$remote_commit" ]]; then
      echo "error: generated mirror contains history beyond one synthetic commit" >&2
      exit 1
    fi
    if git merge-base --is-ancestor "$source_commit" "$mirror_commit"; then
      echo "error: canonical history is reachable from generated public history" >&2
      exit 1
    fi
  fi

  echo "==> $component: sanitized public snapshot"
  echo "    source path:     $prefix"
  echo "    public remote:   $remote_read"
  echo "    public parent:   $remote_commit"
  echo "    snapshot commit: $mirror_commit"
  echo "    tree manifest:   $manifest_digest"
  echo "    approval SHA256: $approval_digest"
  git diff --stat "$remote_commit" "$mirror_commit"
  git diff --name-status "$remote_commit" "$mirror_commit"

  if ((push == 1)); then
    if [[ "$approved_digest" != "$approval_digest" ]]; then
      echo "error: approved digest does not match the exact export" >&2
      echo "       approved: $approved_digest" >&2
      echo "       actual:   $approval_digest" >&2
      exit 1
    fi

    git push "$remote_write" "$mirror_commit:refs/heads/main"
    if [[ -n "$public_tag" ]]; then
      git push "$remote_write" "$mirror_commit:refs/tags/$public_tag"
    fi
  else
    echo "    dry run only; review the path and diff, then approve this digest"
  fi
done
