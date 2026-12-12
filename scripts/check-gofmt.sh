#!/usr/bin/env bash
# 只检查本分支改动过的 Go 文件：存量 22 个文件在旧 gofmt 下写过，不在这里一次性重排。
set -euo pipefail
range="${1:-}"
[ -z "$range" ] && exit 0
[[ "$range" =~ ^0+$ ]] && range="HEAD^..HEAD"
mapfile -t files < <(git diff --name-only --diff-filter=ACMR "$range" -- '*.go')
[ "${#files[@]}" -eq 0 ] && exit 0
bad=$(gofmt -l "${files[@]}")
if [ -n "$bad" ]; then
  echo "::error::改动过的 Go 文件未 gofmt："
  echo "$bad"
  exit 1
fi
