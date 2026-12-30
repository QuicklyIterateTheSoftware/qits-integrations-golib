#!/usr/bin/env bash
# Fills the directory of one workspace from the git mirror of its node (qits-5400, qits-5999), as the
# workspace user (non-root):
#   fill.sh <workspace id> <git base> [<project id> <slug> <wrapper>]...
# Every wrapper comes to base/<slug>, with its submodules at their gitlinks. The object files are hard links
# to those of the mirror, so nothing here may change one: neither its owner nor its mode nor its content.
# Exit 3: the mirror lacks a wrapper, another node may have it. Exit 4: other workspaces were being filled all
# the time, try again.
set -euo pipefail
umask 022
root=${QITS_FILL_ROOT:-/srv/qits/qits-workspaces/node-work}
mirror=$root/mirror/githost
workspace=$1 base=${2%/}
shift 2

mkdir -p "$root/workspaces"
exec 9> "$root/workspaces/.lock" # one that was given up may still run
flock -w "${QITS_FILL_WAIT:-240}" 9 || { echo 'other workspaces are being filled, try again' >&2; exit 4; }
if [ ! -e "$root/workspaces/CACHEDIR.TAG" ]; then
  printf 'Signature: 8a477f597d28d172789f06886806bc55\n# This directory holds workspace checkouts recreated from the git mirror.\n' > "$root/workspaces/CACHEDIR.TAG"
fi
rm -rf "$root"/workspaces/.*.part # of a filling that was killed

# The mirror belongs to another user than this one. Only a file can say that this is fine: a local clone starts
# a second git, which does not get what GIT_CONFIG_COUNT or -c say.
export HOME=/nonexistent GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=$root/workspaces/.fill.gitconfig GIT_TERMINAL_PROMPT=0
printf '[safe]\n\tdirectory = *\n[advice]\n\tdetachedHead = false\n[gc]\n\tauto = 0\n' > "$GIT_CONFIG_GLOBAL"

target=$root/workspaces/$workspace
[ ! -e "$target" ] || { echo "$target is there already"; exit 0; }

for ((i = 1; i < $#; i += 3)); do
  next=$((i + 2)) wrapper=$mirror/${!i}/${!next}.git
  [ -d "$wrapper/objects" ] || { echo "the mirror does not hold ${!i}/${!next}" >&2; exit 3; }
done

# link <mirror repository> <directory> <commit or ""> <origin>: a clone with its files checked out. The mirror
# may repack meanwhile. git does not always report what vanished under it, and a later fetch would not bring it,
# so a clone counts only when the packs stayed the same. A checkout that cannot read a file still exits 0.
packs() { find "$1/objects/pack" -name '*.pack' 2>/dev/null | sort; }
link() {
  local try before
  for try in 1 2 3 4 5; do
    rm -rf "$2"
    before=$(packs "$1")
    if git clone -q --local --no-checkout "$1" "$2" && [ "$before" = "$(packs "$1")" ] &&
      find "$2/.git/objects" \( -name '*.lock' -o -name 'tmp_*' \) -delete &&
      git -C "$2" checkout -q ${3:+--detach "$3"} && [ -z "$(git -C "$2" ls-files --deleted)" ] && git -C "$2" remote set-url origin "$4"; then
      return 0
    fi
    echo "linking $4 failed, attempt $try of 5" >&2
    sleep 1
  done
  return 1
}

# submodule <superproject> <project id> <name> <path>: links it, and what is nested in it.
submodule() {
  local url name commit
  url=$(git config -f "$1/.gitmodules" --get "submodule.$3.url") || return 0
  name=${url%/}; name=${name##*/}; name=${name%.git}
  commit=$(git -C "$1" rev-parse -q --verify "HEAD:$4") || return 0
  if [ ! -d "$mirror/$2/$name.git/objects" ] || ! git -C "$mirror/$2/$name.git" cat-file -e "$commit^{commit}" 2>/dev/null; then
    echo "left out: the mirror does not hold $2/$name at $commit" >&2 # the workspace's daemon adds it
    return 0
  fi
  if ! link "$mirror/$2/$name.git" "$1/$4" "$commit" "$base/$2/$name"; then
    echo "left out: $2/$name could not be linked" >&2
    rm -rf "$1/$4"
    mkdir -p "$1/$4"
    return 0
  fi
  submodules "$1/$4" "$2"
}

submodules() {
  git config -f "$1/.gitmodules" --get-regexp '^submodule\..*\.path$' > /dev/null 2>&1 || return 0 # none
  git config -f "$1/.gitmodules" --null --get-regexp '^submodule\..*\.path$' |
    while IFS= read -r -d '' entry; do
      [[ ${entry#*$'\n'} != -* ]] || continue # git takes such a path for an option and ignores it
      key=${entry%%$'\n'*} key=${key#submodule.}
      printf '%s\0' "$1" "$2" "${key%.path}" "${entry#*$'\n'}"
    done | xargs -0 -r -n 4 -P 8 bash -euo pipefail -c 'submodule "$@"' _
  # One after the other: these write the one config of the superproject.
  local path origin
  while IFS= read -r -d '' entry; do
    path=${entry#*$'\n'}
    [ -d "$1/$path/.git" ] || continue
    origin=$(git -C "$1/$path" remote get-url origin)
    key=${entry%%$'\n'*} key=${key%.path}
    git -C "$1" config "$key.active" true
    git -C "$1" config "$key.url" "$origin"
  done < <(git config -f "$1/.gitmodules" --null --get-regexp '^submodule\..*\.path$')
  git -C "$1" submodule --quiet absorbgitdirs
}
export mirror base
export -f packs link submodule submodules

part=$root/workspaces/.$workspace.part
mkdir -p "$part/base"
while [ $# -ge 3 ]; do
  if ! git -C "$mirror/$1/$3.git" rev-parse -q --verify 'HEAD^{commit}' > /dev/null; then
    # Only a repository that is there and empty is left out: a mirror that is being reset holds nothing either.
    refs=$(git -C "$mirror/$1/$3.git" for-each-ref --count=1) && [ -z "$refs" ] ||
      { echo "the mirror does not hold a head of $1/$3" >&2; exit 3; }
    echo "left out: $1/$3 has no commit yet" >&2
    shift 3
    continue
  fi
  link "$mirror/$1/$3.git" "$part/base/$2" "" "$base/$1/$3"
  submodules "$part/base/$2" "$1"
  shift 3
done
mv -T "$part" "$target"
echo "filled $target"
