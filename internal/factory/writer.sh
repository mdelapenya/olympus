# Executed inside the sandbox as the agent, never as root.
set -eu
umask 077
tool=$1
digest=$2
[ "$FACTORY_MEMBER" = "$4" ] && [ "$FACTORY_ROLE" = writer ] || exit 1
[ -n "$HOME" ] && [ "$HOME" != / ] || exit 1
skills="blog-editor blog-keeper blog-marketer blog-planner blog-translator blog-writer"
# ~/.agents/skills can be a host-wide mount. Only use runtime-private directories.
case "$3" in
    codex) dir=$HOME/.codex ;;
    claude) dir=$HOME/.claude ;;
    *) exit 1 ;;
esac
root=$dir/skills
[ ! -L "$dir" ] && [ ! -L "$root" ] || exit 1
check() {
    case "$tool" in
        hugo) hugo version | grep -Eq '^hugo v0\.169\.0[^ ]*\+extended' ;;
        node) node -e 'if (Number(process.versions.node.split(".")[0]) < 20) process.exit(1)' ;;
        skills)
            for skill in $skills; do
                grep -qx "name: $skill" "$root/$skill/SKILL.md" || return 1
            done
            ;;
        *) return 1 ;;
    esac
}
if [ "${5:-}" != install ]; then
    if check; then echo ready; else echo missing; fi
    exit 0
fi

# Stage under the guest home. Never unpack into the checkout or overwrite a
# pre-existing executable, symlink or user skill on a provisioning retry.
stage=$(mktemp -d "$HOME/.olympus-writer.XXXXXXXX")
trap 'rm -rf "$stage"' EXIT
cd "$stage"
cat > bundle.tar.gz
printf '%s  bundle.tar.gz\n' "$digest" | sha256sum -c - >/dev/null
case "$tool" in
    hugo|node)
        bindir=$HOME/.local/bin
        [ ! -L "$HOME/.local" ] && [ ! -L "$bindir" ] || exit 1
        mkdir -p "$bindir"
        case "$tool" in
            hugo) tar -xzf bundle.tar.gz hugo ;;
            node) tar -xzf bundle.tar.gz --wildcards --strip-components=2 'node-*/bin/node' ;;
        esac
        chmod 755 "$tool"
        ln -T "$tool" "$bindir/$tool"
        ;;
    skills)
        mkdir -p "$root"
        tar -xzf bundle.tar.gz --strip-components=1 --wildcards 'blog-skills-*/skills/*'
        for skill in $skills; do
            dest=$root/$skill
            if [ -e "$dest" ] || [ -L "$dest" ]; then
                [ ! -L "$dest" ] && diff -qr "skills/$skill" "$dest" >/dev/null || exit 1
            else
                mv -Tn "skills/$skill" "$dest"
                [ ! -d "skills/$skill" ]
            fi
        done
        ;;
esac
