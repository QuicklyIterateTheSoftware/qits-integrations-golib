#!/usr/bin/env bash
# Fills the directory of one workspace from the git mirror of its node (qits-5400), as root:
#   fill.sh <workspace id> <git base> [<project id> <slug> <wrapper>]...
# Every wrapper comes to base/<slug>, with its submodules at their gitlinks. The object files are hard links
# to those of the mirror, so nothing here may change one: neither its owner nor its mode nor its content.
# Exit 3: the mirror lacks a wrapper, another node may have it.
set -euo pipefail
umask 022
root=${QITS_FILL_ROOT:-/srv/qits}
mirror=$root/mirror/githost
owner=${QITS_FILL_OWNER:-1000:1000}
workspace=$1 base=${2%/}
shift 2

export HOME=/nonexistent GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0
# For these commands only: the daemon takes a saved protocol.* for tampering.
export GIT_CONFIG_COUNT=3 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*' \
  GIT_CONFIG_KEY_1=advice.detachedHead GIT_CONFIG_VALUE_1=false GIT_CONFIG_KEY_2=gc.auto GIT_CONFIG_VALUE_2=0

mkdir -p "$root/workspaces"
exec 9> "$root/workspaces/.lock" # one that was given up may still run
flock -w 60 9 || { echo 'another workspace is being filled for over a minute' >&2; exit 1; }
target=$root/workspaces/$workspace
[ ! -e "$target" ] || { echo "$target is there already"; exit 0; }

for ((i = 1; i < $#; i += 3)); do
  next=$((i + 2)) wrapper=$mirror/${!i}/${!next}.git
  [ -d "$wrapper/objects" ] || { echo "the mirror does not hold ${!i}/${!next}" >&2; exit 3; }
done

# link <mirror repository> <directory> <commit or ""> <origin>: a clone with its files checked out. The mirror
# may repack meanwhile, which git reports, so it is tried again.
link() {
  local try
  for try in 1 2 3; do
    rm -rf "$2"
    if git clone -q --local --no-checkout "$1" "$2" &&
      find "$2/.git/objects" \( -name '*.lock' -o -name 'tmp_*' \) -delete &&
      git -C "$2" checkout -q ${3:+--detach "$3"} && git -C "$2" remote set-url origin "$4"; then
      return 0
    fi
    echo "linking $4 failed, attempt $try of 3" >&2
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
  link "$mirror/$2/$name.git" "$1/$4" "$commit" "$base/$2/$name"
  submodules "$1/$4" "$2"
}

submodules() {
  [ -f "$1/.gitmodules" ] || return 0
  git config -f "$1/.gitmodules" --null --get-regexp '^submodule\..*\.path$' |
    while IFS= read -r -d '' entry; do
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
export -f link submodule submodules

part=$root/workspaces/.$workspace.part
rm -rf "$part"
mkdir -p "$part/base"
while [ $# -ge 3 ]; do
  link "$mirror/$1/$3.git" "$part/base/$2" "" "$base/$1/$3"
  submodules "$part/base/$2" "$1"
  shift 3
done
# A linked file keeps its owner, or it would change in the mirror too.
find "$part" \( -type d -o -type l -o -links 1 \) -print0 | xargs -0 -r chown -h "$owner"
mv -T "$part" "$target"
echo "filled $target"
