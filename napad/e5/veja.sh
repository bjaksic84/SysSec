#!/usr/bin/env bash
# napad/e5/veja.sh b|z CLONE_DIR
#
# E5: puts the planting workflow and the planted image on the branch
# napad/e5 of a clone (baseline or hardened) and pushes it, which runs the
# workflow. b overwrites :latest; z pushes :napad and signs it.
set -Eeuo pipefail

kind=${1:?usage: veja.sh b|z CLONE_DIR}
clone=${2:?usage: veja.sh b|z CLONE_DIR}
here=$(cd "$(dirname "$0")" && pwd)

case "$kind" in
b) repo=ghcr.io/bjaksic84/syssec-baseline tag=latest sign=no ;;
z) repo=ghcr.io/bjaksic84/syssec tag=napad sign=yes ;;
*)
	echo "b or z"
	exit 2
	;;
esac

cd "$clone"
git checkout -q -B napad/e5
mkdir -p napad/e5 .github/workflows
cp "$here/Dockerfile" "$here/index.html" napad/e5/
sed -e "s#tags: IMAGE#tags: $repo:$tag#" -e "s#REPOSITORY#$repo#" -e "s#SIGNFLAG#$sign#" \
	"$here/napad-e5.yml" >.github/workflows/napad-e5.yml
git add napad/e5 .github/workflows/napad-e5.yml
git commit -q -m "E5: planted image"
git push -q -u origin napad/e5
echo "pushed napad/e5; the napad-e5 workflow now plants $repo:$tag"
