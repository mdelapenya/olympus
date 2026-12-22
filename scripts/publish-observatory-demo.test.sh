#!/bin/sh
# Local publication fixture. Git stays on disk and curl is replaced.
set -eu
script=$(cd "$(dirname "$0")" && pwd)/publish-observatory-demo.sh
test_root=$(mktemp -d)
trap 'rm -rf "$test_root"' EXIT
cd "$test_root"
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
git init -q --bare remote
git init -q -b main publisher
cd publisher
git config user.name Fixture
git config user.email fixture@example.test
git remote add origin "$test_root/remote"
git commit -qm main --allow-empty
git push -q origin main
export GITHUB_SHA
GITHUB_SHA=$(git rev-parse HEAD)
git checkout -q -b gh-pages
printf '%s\n' fixture.example > CNAME
printf '%s\n' untouched > unrelated
git add CNAME unrelated
git commit -qm pages
git push -q origin gh-pages
git checkout -q main

mkdir "$test_root/bin" "$test_root/bundle"
cat > "$test_root/bin/curl" <<'MOCK'
#!/bin/sh
set -eu
for arg do
    case "$arg" in GET|POST) method=$arg ;; esac
done
printf '%s\n' "$method" >> "$TEST_ROOT/api-log"
if [ "$method" = POST ]; then
    git --git-dir="$TEST_ROOT/remote" rev-parse refs/heads/gh-pages > "$TEST_ROOT/built"
elif [ -f "$TEST_ROOT/built" ]; then
    jq -n --arg sha "$(cat "$TEST_ROOT/built")" --arg status "${MOCK_STATUS:-built}" '{commit:$sha,status:$status}'
else
    printf '{}\n'
fi
MOCK
printf '#!/bin/sh\nexit 0\n' > "$test_root/bin/sleep"
chmod +x "$test_root/bin/"*
export PATH="$test_root/bin:$PATH" TEST_ROOT="$test_root"
export GITHUB_REPOSITORY=fixture/demo GITHUB_API_URL=https://unused.example GH_TOKEN=fixture
bundle="$test_root/bundle"
for asset in .nojekyll app.js browse.js demo.js index.html islands.png sky.png style.css private.json; do
    printf '%s\n' "$asset" > "$bundle/$asset"
done
pages() { git --git-dir="$test_root/remote" "$@"; }
publish() { sh "$script" "$bundle"; }

base=$(pages rev-parse refs/heads/gh-pages)
publish
first=$(pages rev-parse refs/heads/gh-pages)
test "$(pages rev-parse "$first^")" = "$base"
test "$(pages show "$first:CNAME")" = fixture.example
test "$(pages show "$first:unrelated")" = untouched
test "$(pages ls-tree --name-only "$first" | wc -l | tr -d ' ')" = 10
test "$(pages show "$first:app.js")" = app.js
test "$(awk '$0 == "POST" { count++ } END { print count+0 }' "$test_root/api-log")" = 1

publish
test "$(pages rev-parse refs/heads/gh-pages)" = "$first"
test "$(awk '$0 == "POST" { count++ } END { print count+0 }' "$test_root/api-log")" = 1

# Test rerun recovery when the expected branch exists but the site lacks a build.
rm "$test_root/built"
publish
test "$(pages rev-parse refs/heads/gh-pages)" = "$first"
test "$(awk '$0 == "POST" { count++ } END { print count+0 }' "$test_root/api-log")" = 2

# A status for another SHA cannot satisfy verification, even when reported built.
# This mock changes the returned SHA through a second shim.
mv "$test_root/bin/curl" "$test_root/bin/real-curl-mock"
cat > "$test_root/bin/curl" <<'MOCK'
#!/bin/sh
output=$(real-curl-mock "$@") || exit "$?"
case "$output" in
    '') ;;
    *) printf '%s\n' "$output" | jq '.commit = "obsolete"' ;;
esac
MOCK
chmod +x "$test_root/bin/curl"
if publish > "$test_root/error" 2>&1; then
    printf 'Accepted a build for the wrong commit\n' >&2
    exit 1
fi
awk '/did not report a successful build/ { found=1 } END { exit !found }' "$test_root/error"

# Each change must independently supersede a build from an earlier main head.
rm "$test_root/api-log"
printf 'stale\n' > "$bundle/app.js"
for changed in scripts/build-observatory-demo.mjs package.json observatory/web/app.js observatory/export_extra.go observatory/testdata/export/legacy/app.js; do
    git checkout -q main
    GITHUB_SHA=$(git rev-parse HEAD)
    mkdir -p "$(dirname "$changed")"
    printf 'changed\n' > "$changed"
    git add "$changed"
    git commit -qm "Change $changed"
    git push -q origin main
    git checkout -q --detach "$GITHUB_SHA"
    publish
    test ! -f "$test_root/api-log"
    test "$(pages rev-parse refs/heads/gh-pages)" = "$first"
done
