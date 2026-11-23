#!/usr/bin/env bash
# loc.sh - watchdog rule W4 (advisory): size of each package against its budget.
#
# Counts non-blank, non-comment lines of non-test Go (*.go, not *_test.go) per
# package directory under cmd/ and internal/, and prints
#
#   path  lines  budget  status
#
# status is "over+50%" when lines exceed 1.5 x budget. Packages without a
# budget show "-". Always exits 0: size is a smell, not a gate.
#
# Portable: bash 3.2, BSD and GNU find/awk.

set -euo pipefail
export LC_ALL=C

cd "$(dirname "${BASH_SOURCE[0]}")/.."

# Budgets of the W4 table. "provider core" is the files directly in
# internal/provider; every other package is its own directory.
budgets='
internal/manifest=450
internal/config=300
internal/store=650
internal/fsstore=250
internal/router=220
internal/quota=200
internal/provider=300
internal/provider/mock=200
internal/provider/worker=400
internal/hub=1300
internal/wire=300
internal/gitx=550
internal/scrub=150
internal/execjob=450
internal/contain=350
internal/workspace=250
internal/workerd=400
internal/sysload=150
internal/secretscan=150
internal/cli=850
internal/provider/githubactions=400
internal/provider/xcodecloud=350
internal/provider/codemagic=250
internal/ghstatus=100
internal/stubs=150
'
# BSD awk refuses a newline inside -v, so pass the table on one line.
# shellcheck disable=SC2086
budgets=$(printf '%s ' $budgets)

roots=''
for d in cmd internal; do
  if [ -d "$d" ]; then roots="$roots $d"; fi
done

list_files() {
  [ -n "$roots" ] || return 0
  # shellcheck disable=SC2086
  find $roots -type f -name '*.go' ! -name '*_test.go' -print | sort
}

# The awk program reads Go file names on stdin and opens each itself, so one
# process sees every package and the totals are exact.
list_files | awk -v budgets="$budgets" '
# has_code(line): 1 when the line holds code. Tracks /* */ blocks and raw
# strings across lines, and skips over "..." and rune literals so that a
# glob such as "**/*.go" does not open a comment.
function has_code(s,    i, n, c, d, code, q) {
  code = 0
  n = length(s)
  i = 1
  while (i <= n) {
    c = substr(s, i, 1)
    d = substr(s, i + 1, 1)
    if (in_block) {
      if (c == "*" && d == "/") { in_block = 0; i += 2 } else { i++ }
      continue
    }
    if (in_raw) {
      code = 1
      if (c == "`") in_raw = 0
      i++
      continue
    }
    if (c == " " || c == "\t" || c == "\r") { i++; continue }
    if (c == "/" && d == "/") break
    if (c == "/" && d == "*") { in_block = 1; i += 2; continue }
    code = 1
    if (c == "`") { in_raw = 1; i++; continue }
    if (c == "\"" || c == "\047") {
      q = c
      i++
      while (i <= n) {
        c = substr(s, i, 1)
        if (c == "\\") { i += 2; continue }
        if (c == q) break
        i++
      }
      i++
      continue
    }
    i++
  }
  return code
}

BEGIN {
  nb = split(budgets, lines, " ")
  for (k = 1; k <= nb; k++) {
    if (split(lines[k], kv, "=") == 2) budget[kv[1]] = kv[2] + 0
  }
}

{
  file = $0
  dir = file
  sub(/\/[^\/]*$/, "", dir)
  if (!(dir in count)) { count[dir] = 0; dirs[++nd] = dir }
  in_block = 0
  in_raw = 0
  while ((getline line < file) > 0) {
    if (has_code(line)) count[dir]++
  }
  close(file)
}

END {
  # insertion sort of the package names
  for (a = 2; a <= nd; a++) {
    v = dirs[a]
    b = a - 1
    while (b >= 1 && dirs[b] > v) { dirs[b + 1] = dirs[b]; b-- }
    dirs[b + 1] = v
  }
  printf "%-36s %6s %7s  %s\n", "path", "lines", "budget", "status"
  total = 0
  for (a = 1; a <= nd; a++) {
    d = dirs[a]
    n = count[d]
    total += n
    if (d in budget) {
      bd = budget[d]
      st = (n * 2 > bd * 3) ? "over+50%" : ""
      printf "%-36s %6d %7d  %s\n", d, n, bd, st
    } else {
      printf "%-36s %6d %7s  %s\n", d, n, "-", ""
    }
  }
  printf "%-36s %6d %7s  %s\n", "total", total, "-", ""
}
'
