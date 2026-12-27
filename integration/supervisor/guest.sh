#!/bin/sh
# Pipe the Linux agent binary on stdin inside an already running sandbox.
# No provider, credentials, workspaces or live model runtime are needed.
set -eu
umask 077
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cd "$dir"
cat > ./agent
chmod 700 agent
cat >runtime <<'FIXTURE'
#!/bin/sh
set -eu
grep -q '^+correct$'
printf '%s\n' '{"Verdict":"APPROVE","Body":"Verified fixture"}'
echo call >> "$HOME/calls"
FIXTURE
chmod 700 runtime
ln -s runtime claude
ln -s runtime codex
mkdir service
env -i HOME="$dir" PATH="$dir:/usr/bin:/bin" sh -eu <<'PILOT'
git init -q service
git config --global "url.$HOME/service.insteadOf" https://github.com/sample/service.git
git config --global user.name Fixture
git config --global user.email fixture@example.invalid
git -C service commit --allow-empty -qm base
base=$(git -C service rev-parse HEAD)
echo correct > service/answer
git -C service add answer
git -C service commit -qm correction
head=$(git -C service rev-parse HEAD)
for runtime in claude codex; do
  printf '{"Repo":"sample/service","Head":"%s","Base":"%s","Runtime":"%s","Execution":"test-%s","Seconds":30}\n"test-%s"\n' "$head" "$base" "$runtime" "$runtime" "$runtime" |
    ./agent review-worker >result
  grep -Fx "\"test-$runtime\"" result
  grep -Fx '{"Verdict":"APPROVE","Body":"Verified fixture"}' result
done
test "$(wc -l < calls)" -eq 2
echo 'Two isolated fixture processes verified'
PILOT
