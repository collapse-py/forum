#!/usr/bin/env bash
# 本機閘門檢查：在 push 之前，用一條指令跑過 CI 在本機跑得動的檢查。
#
# 覆蓋的 CI job：backend、files_server、frontend、invariants、coverage-floor(總數)
# 刻意不覆蓋：
#   - -race      需要 gcc/CGO，本機 Windows 通常沒有；CI 在 Linux runner 上跑。
#                想在本機驗 race：裝 gcc 後用 FORUM_RACE=1 ./check.sh
#   - migrations 需要真實 MySQL；見 docs/DEVELOPMENT.md 的 FORUM_TEST_MYSQL_DSN。
#   - secrets    掃的是整份 git 歷史，CI 用 fetch-depth: 0；本機通常也跑得動，
#                但它是仓库策略檢查，不屬於「我改的程式碼對不對」。
#
# 用法：從任何目錄執行都可以（腳本會自己 cd 到專案根）。
#   ./check.sh                 # 全部檢查
#   FORUM_RACE=1 ./check.sh    # 加上 -race（需 gcc）
#   ./check.sh backend         # 只跑某一組：backend | files | frontend | invariants

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"

ONLY="${1:-all}"
RACE="${FORUM_RACE:-0}"

pass() { printf '  \033[32m✓ %s\033[0m\n' "$1"; }
step() { printf '\n\033[1m▸ %s\033[0m\n' "$1"; }

want() { [ "$ONLY" = all ] || [ "$ONLY" = "$1" ]; }

# filter.go list：只留下「同時有 Go 檔與測試檔」的套件（與 ci.yml 同一條件）。
packages() {
  go list -f '{{if and .GoFiles (or .TestGoFiles .XTestGoFiles)}}{{.ImportPath}}{{end}}' ./... \
    | sed '/^$/d' "$@"
}

TEST_FLAGS=()
if [ "$RACE" = 1 ]; then
  TEST_FLAGS+=(-race)
  step "CGO 檢查（-race 需要）"
  go env CGO_ENABLED
fi

if want backend; then
  step "backend — build / vet / test"
  (cd backend && go build ./... && pass "build")
  (cd backend && go vet ./... && pass "vet")
  (
    cd backend
    pkgs_csv="$(packages | paste -sd, -)"       # --expect-packages 要逗號分隔
    pkgs_sp="$(packages)"                       # go test 要空白分隔
    # shellcheck disable=SC2086  # 刻意讓 bash 依空白分詞成多個套件參數（與 ci.yml 相同）
    go test "${TEST_FLAGS[@]}" -coverprofile=coverage.out $pkgs_sp
    go run ./tools/coveragefloor coverage.out 75.0 --per-package --expect-packages "$pkgs_csv"
    pass "test + 逐套件覆蓋率地板"
  )
fi

if want files; then
  step "files_server — build / vet / test"
  (cd files_server && go build ./... && pass "build")
  (cd files_server && go vet ./... && pass "vet")
  (
    cd files_server
    pkgs_csv="$(packages | paste -sd, -)"
    pkgs_sp="$(packages)"
    # shellcheck disable=SC2086
    go test "${TEST_FLAGS[@]}" -coverprofile=coverage.out $pkgs_sp
    (cd ../backend && go run ./tools/coveragefloor ../files_server/coverage.out 75.0 \
      --per-package --expect-packages "$pkgs_csv")
    pass "test + 逐套件覆蓋率地板"
  )
fi

if want frontend; then
  step "frontend — typecheck / build / i18n"
  (cd frontend && npm run typecheck && pass "typecheck")
  (cd frontend && npm run build && pass "build")
  (node tools/i18n/verify-catalogs.mjs && pass "翻譯目錄與 README 語系")
fi

if want invariants; then
  step "invariants — build analyzer / vet / self-test"
  (cd tools/invariants && go build -o invariants . && pass "analyzer build")
  (cd backend && go vet -vettool="$ROOT/tools/invariants/invariants" ./... && pass "invariant vet")
  (cd tools/invariants && go test ./... && pass "analyzer 自測")
fi

if [ "$ONLY" = all ]; then
  step "coverage-floor — 合併兩模組總覆蓋率"
  (
    cd backend
    # 用 cov.out（已在 .gitignore）而不是另開 coverage/ 目錄，免得跑一次檢查
    # 就在工作區留下未追蹤的檔案。
    head -n 1 coverage.out > cov.out
    tail -n +2 coverage.out >> cov.out
    tail -n +2 ../files_server/coverage.out >> cov.out
    go run ./tools/coveragefloor cov.out 75.0
    pass "合併覆蓋率地板"
  )
fi

printf '\n\033[1;32m全部通過。\033[0m\n'
