#!/bin/sh
set -eu

: "${GITHUB_SHA:?expected main commit required}"
: "${GITHUB_REPOSITORY:?repository required}"
: "${GITHUB_API_URL:?API URL required}"
: "${GH_TOKEN:?API token required}"

assets='.nojekyll app.js browse.js demo.js index.html islands.png sky.png style.css'
bundle=$(cd "${1:?export directory required}" && pwd -P)
for asset in $assets; do
    test -f "$bundle/$asset" && test ! -L "$bundle/$asset" || {
        printf 'Missing or invalid export asset %s\n' "$asset" >&2
        exit 1
    }
done

main_head() {
    refs=$(git ls-remote --exit-code origin refs/heads/main) || return
    printf '%s\n' "$refs" | cut -f 1
}

check_main() {
    current_main=$(main_head) || exit 1
    if [ "$current_main" != "$GITHUB_SHA" ]; then
        git fetch --no-tags origin "$current_main"
        # Keep these paths aligned with the main push filters in pages.yml.
        if git diff --quiet "$GITHUB_SHA" FETCH_HEAD -- \
            scripts/build-observatory-demo.mjs package.json observatory/web ':(glob)observatory/export*.go' observatory/testdata/export \
            observatory/cli.go observatory/server.go cmd/olympus go.mod go.sum \
            scripts/publish-observatory-demo.sh .github/workflows/pages.yml; then
            return
        fi
        printf 'Skipping superseded main commit %s\n' "$GITHUB_SHA"
        exit 0
    fi
}

api() {
    curl --silent --show-error --fail --connect-timeout 5 --max-time 8 \
        --request "$1" --header "Authorization: Bearer $GH_TOKEN" \
        --header 'Accept: application/vnd.github+json' \
        --header 'X-GitHub-Api-Version: 2022-11-28' \
        "$GITHUB_API_URL/repos/$GITHUB_REPOSITORY/pages/builds$2"
}

test "$(git rev-parse HEAD)" = "$GITHUB_SHA"
check_main
git fetch --no-tags origin refs/heads/gh-pages
base=$(git rev-parse FETCH_HEAD)
scratch=$(mktemp -d)
worktree="$scratch/pages"
trap 'git worktree remove --force "$worktree" 2>/dev/null || true; rmdir "$scratch" || true' EXIT
git worktree add --detach "$worktree" "$base"

for asset in $assets; do
    rm -f "$worktree/$asset"
    cp "$bundle/$asset" "$worktree/$asset"
    git -C "$worktree" add --force -- "$asset"
done
expected=$base
if ! git -C "$worktree" diff --cached --quiet --exit-code; then
    git -C "$worktree" -c user.name='github-actions[bot]' \
        -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
        commit -m "Publish Observatory demo from $GITHUB_SHA"
    expected=$(git -C "$worktree" rev-parse HEAD)
    check_main
    git push origin "$expected:refs/heads/gh-pages"
fi

check_main
# A rerun may have nothing to push but still need to request a Pages build.
# /latest can fail before the first Pages build, so try POST in that case too.
latest=$(api GET /latest) || latest='{}'
if printf '%s' "$latest" | jq -e --arg sha "$expected" '.commit == $sha and .status == "built"' >/dev/null; then
    printf 'Pages already serves %s\n' "$expected"
    exit 0
fi

if ! printf '%s' "$latest" | jq -e --arg sha "$expected" '.commit == $sha and (.status == "queued" or .status == "building")' >/dev/null; then
    api POST '' >/dev/null
fi

attempt=0
while [ "$attempt" -lt 24 ]; do
    latest=$(api GET /latest) || latest='{}'
    status=$(printf '%s' "$latest" | jq -r --arg sha "$expected" 'select(.commit == $sha) | .status')
    case "$status" in
        built)
            printf 'Pages serves %s\n' "$expected"
            exit 0
            ;;
        errored)
            printf 'Pages build failed for %s\n' "$expected" >&2
            exit 1
            ;;
    esac
    attempt=$((attempt + 1))
    sleep 5
done
printf 'Pages did not report a successful build for %s\n' "$expected" >&2
exit 1
