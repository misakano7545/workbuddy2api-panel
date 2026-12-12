#!/usr/bin/env bash
# PR 提交标题：Conventional Commits（中文短句），不写 Co-Authored-By。
# 只看非 merge 提交；历史上 "merge PR #n:" 这类是 merge 提交，会被跳过。
set -euo pipefail
range="${1:-}"
[ -z "$range" ] && exit 0
[[ "$range" =~ ^0+$ ]] && range="HEAD^..HEAD"
bad=0
while IFS= read -r line; do
  sha=${line%% *}
  subject=${line#* }
  case "$subject" in
    Merge*|merge*|Revert\ *) continue ;;
  esac
  if ! printf '%s' "$subject" | grep -Eq '^(feat|fix|test|docs|refactor|perf|chore|build|ci|style)\([a-z0-9_/-]+\): .+'; then
    echo "::error::$sha 提交标题不合规范（feat(scope): 中文短句）: $subject"
    bad=1
  fi
  if git log -1 --format=%B "$sha" | grep -qi '^Co-Authored-By:'; then
    echo "::error::$sha 正文不要 Co-Authored-By 尾注"
    bad=1
  fi
done < <(git log --no-merges --format='%h %s' "$range")
exit "$bad"
