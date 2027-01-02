#!/bin/sh
# Hardlinks one bare repository from the node's git mirror into a destination directory
# (qits-5405):
#   bare.sh <project id> <repository> <destination> [owner]
# The object files are hard links to those of the mirror, so nothing here may change one:
# neither its owner nor its mode nor its content. When owner is given, only directories,
# symlinks, and non-hardlinked entries (link count 1) are chowned.
# Exit 3: the mirror does not hold a usable repository (caller may fall back to githost).
set -eu
export LC_ALL=C
umask 022

refuse() {
  echo "$1" >&2
  exit 1
}

if [ "$#" -lt 3 ] || [ "$#" -gt 4 ]; then
  refuse 'usage: bare.sh <project id> <repository> <destination> [owner]'
fi

project=$1
repo=$2
dest=$3
owner=${4:-}

nl='
'
cr=$(printf '\r')

check_name() {
  case "$2" in
    ''|[!A-Za-z0-9]*|*[!A-Za-z0-9._-]*|*..*)
      refuse "not a plain $1: $2"
      ;;
  esac
}

check_owner() {
  case "$1" in
    ''|-*|*:*:*) refuse "not an owner: $1" ;;
  esac
  u=${1%%:*}
  case "$u" in
    ''|[!A-Za-z0-9_]*|*[!A-Za-z0-9_.-]*) refuse "not an owner: $1" ;;
  esac
  case "$1" in
    *:*)
      g=${1#*:}
      case "$g" in
        ''|[!A-Za-z0-9_]*|*[!A-Za-z0-9_.-]*) refuse "not an owner: $1" ;;
      esac
      ;;
  esac
}

check_name 'project id' "$project"
check_name 'repository' "$repo"
if [ -n "$owner" ]; then
  check_owner "$owner"
fi

case "$dest" in
  ''|-*|*"$nl"*|*"$cr"*)
    refuse "not a destination path: $dest"
    ;;
esac
while [ "${dest%/}" != "$dest" ]; do
  dest=${dest%/}
done
case "$dest" in
  ''|.|..|../*|*/..|*/../*)
    refuse "not a destination path: $dest"
    ;;
esac

[ ! -L "$dest" ] || refuse "destination is a symlink: $dest"
dest_parent=$(dirname -- "$dest")
[ ! -L "$dest_parent" ] || refuse "destination parent is a symlink: $dest_parent"
if [ -e "$dest" ]; then
  [ -d "$dest" ] || refuse "destination exists and is not a directory: $dest"
  if [ -n "$(ls -A -- "$dest")" ]; then
    refuse "destination is not empty: $dest"
  fi
fi

root=${QITS_FILL_ROOT:-/srv/qits/qits-workspaces/node-work}
while [ "${root%/}" != "$root" ] && [ "$root" != / ]; do
  root=${root%/}
done
if [ -n "${QITS_FILL_MIRROR:-}" ]; then
  mirror=$QITS_FILL_MIRROR
else
  [ ! -L "$root" ] || refuse "root is a symlink: $root"
  mirror=$root/mirror/githost
fi
while [ "${mirror%/}" != "$mirror" ] && [ "$mirror" != / ]; do
  mirror=${mirror%/}
done

[ ! -L "$mirror" ] || refuse "mirror is a symlink: $mirror"
[ ! -L "$mirror/$project" ] || refuse "mirror project is a symlink: $mirror/$project"
mirror_repo=$mirror/$project/$repo.git
[ ! -L "$mirror_repo" ] || refuse "mirror repository is a symlink: $mirror_repo"
[ ! -L "$mirror_repo/objects" ] || refuse "mirror objects is a symlink: $mirror_repo/objects"

if [ ! -d "$mirror_repo/objects" ]; then
  echo "the mirror does not hold $project/$repo" >&2
  exit 3
fi

# The mirror may belong to another user than this one. Only a file can say that this is fine:
# a local clone starts a second git, which does not get what GIT_CONFIG_COUNT or -c say.
git_config=$(mktemp "${TMPDIR:-/tmp}/qits-bare-gitconfig.XXXXXX")
dest_created=0
cleanup() {
  rm -f -- "$git_config"
  if [ "$dest_created" -eq 1 ]; then
    rm -rf -- "$dest"
  fi
}
trap cleanup EXIT
trap 'trap - EXIT; cleanup; exit 129' HUP
trap 'trap - EXIT; cleanup; exit 130' INT
trap 'trap - EXIT; cleanup; exit 143' TERM

printf '[safe]\n\tdirectory = *\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n' > "$git_config"
export HOME=/nonexistent GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL="$git_config" GIT_TERMINAL_PROMPT=0

if ! git -C "$mirror_repo" rev-parse -q --verify 'HEAD^{commit}' >/dev/null 2>&1; then
  # Distinguish an empty mirror repo (no commits yet) from a resetting/incomplete one,
  # exiting 3 (NotInMirror) in either case so the caller falls back cleanly to githost.
  if refs=$(git -C "$mirror_repo" for-each-ref --count=1 2>/dev/null) && [ -z "$refs" ]; then
    echo "the mirror repository $project/$repo has no commit yet" >&2
  else
    echo "the mirror does not hold a head of $project/$repo" >&2
  fi
  exit 3
fi

# The mirror may repack meanwhile. git does not always report what vanished under it,
# so a clone counts only when the pack list stayed the same across the clone.
packs() { find "$1/objects/pack" -name '*.pack' 2>/dev/null | sort; }

dest_created=1
linked=0
for try in 1 2 3 4 5; do
  rm -rf -- "$dest"
  if [ ! -d "$mirror_repo/objects" ]; then
    echo "the mirror does not hold $project/$repo" >&2
    exit 3
  fi
  before=$(packs "$mirror_repo")
  if git clone -q --local --bare -- "$mirror_repo" "$dest" &&
    [ "$before" = "$(packs "$mirror_repo")" ] &&
    find "$dest/objects" \( -name '*.lock' -o -name 'tmp_*' \) -prune -exec rm -rf -- {} + &&
    git -C "$dest" rev-parse -q --verify 'HEAD^{commit}' >/dev/null 2>&1; then
    linked=1
    break
  fi
  echo "linking $project/$repo failed, attempt $try of 5" >&2
  rm -rf -- "$dest"
  if [ "$try" -lt 5 ]; then
    sleep 1
  fi
done
if [ "$linked" -ne 1 ]; then
  exit 1
fi

rm -f -- "$dest/objects/info/alternates"
git -C "$dest" config gc.auto 0
git -C "$dest" config maintenance.auto false
git -C "$dest" remote remove origin 2>/dev/null || true

if [ -n "$owner" ]; then
  # Hardlinked object files keep the mirror's owner, or chown would mutate the mirror too.
  find "$dest" \( -type d -o -type l -o -links 1 \) -print0 | xargs -0 -r chown -h -- "$owner"
fi

dest_created=0
