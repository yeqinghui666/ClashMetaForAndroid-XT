#!/usr/bin/env bash
# 把 xt 分支同步到官方最新代码。
# 用法：bash scripts/sync-upstream.sh
set -euo pipefail

cd "$(dirname "$0")/.."

echo "==> 1/4 拉取 upstream"
git fetch upstream --tags --prune

echo "==> 2/4 更新 main（只允许快进）"
git checkout main
git merge --ff-only upstream/main

echo "==> 3/4 rebase xt 到 main"
git checkout xt
if ! git rebase main; then
  echo ""
  echo "!! rebase 冲突，需手动处理："
  echo "   1) 解决冲突文件"
  echo "   2) git add <file> && git rebase --continue"
  echo "   放弃本次同步：git rebase --abort"
  exit 1
fi

echo "==> 4/4 同步 submodule（内核指针跟随 main）"
git submodule update --init --recursive

echo ""
echo "==> 完成"
git log --oneline -3
echo "--- submodule ---"
git submodule status
