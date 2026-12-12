#!/usr/bin/env bash
# 发版：上海时间 vYYYY.M.D.HHMM 打标签并推送；workflow 看到 v* 才建 Release。
# 用 %z 判断 tzdata 是否生效（Windows/git-bash 没有 tzdata 时 TZ 静默回 UTC）。
set -euo pipefail

if [ "$(TZ=Asia/Shanghai date +%z)" = "+0800" ]; then
  VERSION=$(TZ=Asia/Shanghai date +%Y.%-m.%-d.%-H%M)
else
  VERSION=$(date -u -d '+8 hours' +%Y.%-m.%-d.%-H%M)
fi

if ! [[ "$VERSION" =~ ^[0-9]{4}\.[0-9]{1,2}\.[0-9]{1,2}\.[0-9]{1,4}$ ]]; then
  echo "版本号形态不对: $VERSION" >&2
  exit 1
fi

git tag "v$VERSION"
git push origin "v$VERSION"
echo "已推送 v$VERSION"
