#!/usr/bin/env bash
# check-hygiene.sh - watchdog rule W7: zero personal data in tracked files.
#
# Usage:
#   scripts/check-hygiene.sh              scan every tracked text file
#   scripts/check-hygiene.sh PATH...      scan only these files
#   scripts/check-hygiene.sh --self-test  run the scanner against runtime-built fixtures
#
# Exit 0 when clean, 1 when there is a hit (printed as "path:line: rule"),
# 2 on a usage or environment error. The matched value is never printed.
#
# Portable on purpose: bash 3.2, BSD and GNU grep (POSIX ERE through grep -E
# only), Git Bash.

set -euo pipefail
export LC_ALL=C

self=${BASH_SOURCE[0]}

# ---------------------------------------------------------------------------
# Rules. Each regex is POSIX ERE. Rules with an allowlist are matched with
# grep -o and every match is then judged by an allow_* function.
# ---------------------------------------------------------------------------

# Home directories: unix-style and Windows-style, with a user name.
# A name that ends in a dot is trimmed (end of a sentence).
RE_HOME='(^|[^A-Za-z0-9._~-])(/(Users|home)/[A-Za-z0-9._-]*[A-Za-z0-9_-]|[A-Za-z]:[\\/]+[Uu]sers[\\/]+[A-Za-z0-9._-]*[A-Za-z0-9_-])'

# E-mail address. The last label must be alphabetic, so "pkg@v1.2.3" is not one.
RE_EMAIL='[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+([.][A-Za-z0-9-]+)*[.][A-Za-z]{2,}'

# Token and key shapes, each with enough body to be real.
RE_GITHUB='(^|[^A-Za-z0-9])gh[pousr]_[A-Za-z0-9]{20,}'
RE_GITHUB_PAT='(^|[^A-Za-z0-9])github_pat_[A-Za-z0-9_]{20,}'
RE_SLACK='(^|[^A-Za-z0-9])xox[baprs]-[A-Za-z0-9-]{10,}'
RE_AWS='(^|[^A-Za-z0-9])AKIA[0-9A-Z]{16}'
RE_GITLAB='(^|[^A-Za-z0-9])glpat-[A-Za-z0-9_-]{20,}'
RE_SK='(^|[^A-Za-z0-9])sk-([A-Za-z0-9]{20,}|(ant|proj)-[A-Za-z0-9_-]{20,})'
RE_PRIVATE_KEY='-----BEGIN ([A-Z0-9]+ )*PRIVATE KEY-----'

# IPv4 as a whole dotted quad: RFC 1918 and carrier-grade NAT. The guards keep
# version strings ("v10.0.12.3x") and longer numbers out.
OCT='(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])'
IP_PRE='(^|[^0-9A-Za-z.])'
IP_POST='($|[^0-9A-Za-z.]|[.]($|[^0-9A-Za-z]))'
IP_NETS="(10[.]$OCT[.]$OCT[.]$OCT"
IP_NETS="$IP_NETS|172[.](1[6-9]|2[0-9]|3[01])[.]$OCT[.]$OCT"
IP_NETS="$IP_NETS|192[.]168[.]$OCT[.]$OCT"
IP_NETS="$IP_NETS|100[.](6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])[.]$OCT[.]$OCT)"
RE_IPV4="$IP_PRE$IP_NETS$IP_POST"

# Allowlists. Each gets one matched value and returns 0 when it is a
# documentation placeholder.
allow_home() { # value ends in the user name
  case $1 in
    */example | *\\example) return 0 ;;
  esac
  return 1
}

allow_email() {
  local a d
  a=$(printf '%s' "$1" | tr 'A-Z' 'a-z')
  case $a in
    noreply@anthropic.com | git@github.com) return 0 ;;
  esac
  d=${a#*@}
  case $d in
    example.com | example.org | example.net | example.internal) return 0 ;;
    *.example | *.example.internal) return 0 ;;
    *.example.com | *.example.org | *.example.net) return 0 ;;
  esac
  return 1
}

# ---------------------------------------------------------------------------
# Scanner
# ---------------------------------------------------------------------------

hits=0

# found collects "LINE RULE" pairs for the file being scanned.
found=''

# emit RULE < line-numbers
emit() {
  local n
  while IFS= read -r n; do
    [ -n "$n" ] || continue
    found="$found$n $1
"
  done
}

# plain_lines FILE REGEX: line numbers only, never the line text.
plain_lines() {
  grep -nE -e "$2" "$1" | cut -d: -f1 || true
}

# ipv4_lines FILE: the four standard private ranges written out in CIDR form
# (documentation of a range, not an address) are masked first. Any other
# private dotted quad hits, including a subnet such as one ending in /24.
ipv4_lines() {
  { sed -E \
    -e 's,10[.]0[.]0[.]0/8,CIDR,g' \
    -e 's,172[.]16[.]0[.]0/12,CIDR,g' \
    -e 's,192[.]168[.]0[.]0/16,CIDR,g' \
    -e 's,100[.]64[.]0[.]0/10,CIDR,g' "$1" |
    grep -nE -e "$RE_IPV4" | cut -d: -f1; } || true
}

# filtered_lines FILE REGEX ALLOWFN: line numbers of matches the allowlist
# does not excuse. Values stay inside this pipeline.
filtered_lines() {
  { grep -noE -e "$2" "$1" || true; } | {
    local m
    while IFS= read -r m; do
      if ! "$3" "${m#*:}"; then
        printf '%s\n' "${m%%:*}"
      fi
    done
  } | sort -un
}

scan_file() {
  local f=$1 n rule
  [ -f "$f" ] || return 0
  # Skip binary and empty files.
  grep -qI . "$f" 2>/dev/null || return 0

  found=''
  emit home-path < <(filtered_lines "$f" "$RE_HOME" allow_home)
  emit email < <(filtered_lines "$f" "$RE_EMAIL" allow_email)
  emit token-github < <(plain_lines "$f" "$RE_GITHUB")
  emit token-github-pat < <(plain_lines "$f" "$RE_GITHUB_PAT")
  emit token-slack < <(plain_lines "$f" "$RE_SLACK")
  emit token-aws < <(plain_lines "$f" "$RE_AWS")
  emit token-gitlab < <(plain_lines "$f" "$RE_GITLAB")
  emit token-sk < <(plain_lines "$f" "$RE_SK")
  emit private-key < <(plain_lines "$f" "$RE_PRIVATE_KEY")
  emit ipv4-private < <(ipv4_lines "$f")

  [ -n "$found" ] || return 0
  while read -r n rule; do
    printf '%s:%s: %s\n' "$f" "$n" "$rule"
    hits=$((hits + 1))
  done < <(printf '%s' "$found" | sort -n -k1,1 -k2,2)
}

run_scan() {
  local f
  if [ "$#" -gt 0 ]; then
    for f in "$@"; do
      scan_file "$f"
    done
  else
    local root
    root=$(git rev-parse --show-toplevel 2>/dev/null) || {
      echo "check-hygiene: not inside a git repository" >&2
      exit 2
    }
    cd "$root"
    while IFS= read -r -d '' f; do
      scan_file "$f"
    done < <(git ls-files -z)
  fi
  [ "$hits" -eq 0 ]
}

# ---------------------------------------------------------------------------
# Self-test: every positive is assembled at runtime so that this file, and the
# repository, never hold a real-looking secret, address or home path.
# ---------------------------------------------------------------------------

rep() { printf '%*s' "$2" '' | tr ' ' "$1"; } # rep CHAR COUNT
quad() { printf '%s.%s.%s.%s' "$1" "$2" "$3" "$4"; }

self_test() {
  local dir fails=0 total=0 idx=0
  dir=$(mktemp -d "${TMPDIR:-/tmp}/hygiene.XXXXXX")
  # shellcheck disable=SC2064
  trap "rm -rf '$dir'" EXIT

  # case_ NAME EXPECTED_RULE SECRET_FRAGMENT CONTENT
  #   EXPECTED_RULE empty: the content must scan clean.
  #   SECRET_FRAGMENT: must not appear in the scanner's output.
  case_() {
    local name=$1 rule=$2 secret=$3 content=$4 f out status=0 ok=1
    idx=$((idx + 1))
    total=$((total + 1))
    f="$dir/case$idx.txt"
    printf 'line one\nline two\n%s\nline four\n' "$content" >"$f"
    out=$(bash "$self" "$f" 2>&1) || status=$?
    if [ -n "$rule" ]; then
      [ "$status" -eq 1 ] || ok=0
      case $out in
        "$f:3: $rule") ;;
        *) ok=0 ;;
      esac
      if [ -n "$secret" ]; then
        case $out in *"$secret"*) ok=0 ;; esac
      fi
    else
      { [ "$status" -eq 0 ] && [ -z "$out" ]; } || ok=0
    fi
    if [ "$ok" -eq 1 ]; then
      printf 'ok    %-34s %s\n' "$name" "${rule:-clean}"
    else
      printf 'FAIL  %-34s expected %s, got status %s\n' "$name" "${rule:-clean}" "$status"
      fails=$((fails + 1))
    fi
  }

  local at='@' u='Users' h='home' slash='/' bs='\'
  local B16 B20 B24 B36
  B16=$(rep A 16)
  B20=$(rep b 20)
  B24=$(rep c 24)
  B36=$(rep d 36)

  # --- positives -----------------------------------------------------------
  case_ "home unix Users" home-path alice "cd ${slash}${u}${slash}alice${slash}work"
  case_ "home unix home" home-path bobby "path=${slash}${h}${slash}bobby${slash}.cfg"
  case_ "home unix, end of sentence" home-path carol "see ${slash}${h}${slash}carol."
  case_ "home windows backslash" home-path dave "C:${bs}${u}${bs}dave${bs}src"
  case_ "home windows slash" home-path erin "D:${slash}${u}${slash}erin"
  case_ "home with example prefix name" home-path example2 "${slash}${h}${slash}example2"
  case_ "email real domain" email acme "mail alice${at}acme.io now"
  case_ "email lookalike of example" email evil "bob${at}example.com.evil.io"
  case_ "email upper case" email ACME "ALICE${at}ACME.IO"
  case_ "github token ghp" token-github "$B36" "TOKEN=ghp_$B36"
  case_ "github token ghs" token-github "$B24" "x ghs_$B24"
  case_ "github fine-grained pat" token-github-pat "$B24" "github_pat_$B24"
  case_ "slack token" token-slack "$(rep 7 12)" "xoxb-$(rep 7 12)-abc"
  case_ "aws access key id" token-aws "$B16" "id AKIA$B16"
  case_ "gitlab token" token-gitlab "$B20" "glpat-$B20"
  case_ "sk key" token-sk "$B24" "key sk-$B24"
  case_ "sk-ant key" token-sk "$B24" "key sk-ant-api03-$B24"
  case_ "private key plain" private-key "" "-----BEGIN ""PRIVATE KEY-----"
  case_ "private key rsa" private-key "" "-----BEGIN ""RSA PRIVATE KEY-----"
  case_ "private key openssh" private-key "" "-----BEGIN ""OPENSSH PRIVATE KEY-----"
  case_ "ipv4 10/8" ipv4-private "$(quad 10 1 2 3)" "ip $(quad 10 1 2 3)"
  case_ "ipv4 172.16/12 low" ipv4-private "$(quad 172 16 0 1)" "ip $(quad 172 16 0 1)"
  case_ "ipv4 172.16/12 high" ipv4-private "$(quad 172 31 255 254)" "ip $(quad 172 31 255 254)"
  case_ "ipv4 192.168/16" ipv4-private "$(quad 192 168 1 1)" "ip $(quad 192 168 1 1)"
  case_ "ipv4 100.64/10 low" ipv4-private "$(quad 100 64 0 1)" "ip $(quad 100 64 0 1)"
  case_ "ipv4 100.64/10 high" ipv4-private "$(quad 100 127 255 254)" "ip $(quad 100 127 255 254)"
  case_ "ipv4 with port" ipv4-private "$(quad 10 0 0 5)" "host=$(quad 10 0 0 5):8080"
  case_ "ipv4 in url" ipv4-private "$(quad 192 168 0 9)" "http://$(quad 192 168 0 9)/x"
  case_ "ipv4 end of sentence" ipv4-private "$(quad 10 9 8 7)" "reach $(quad 10 9 8 7)."

  case_ "ipv4 hit next to a CIDR range" ipv4-private "$(quad 10 1 2 3)" "10.0.0.0/8 and $(quad 10 1 2 3)"
  case_ "ipv4 subnet with host bits" ipv4-private "$(quad 192 168 1 0)" "net $(quad 192 168 1 0)/24"

  # --- negatives -----------------------------------------------------------
  case_ "loopback" "" "" "listen $(quad 127 0 0 1):7878"
  case_ "rfc5737 192.0.2" "" "" "ip $(quad 192 0 2 10)"
  case_ "rfc5737 198.51.100" "" "" "ip $(quad 198 51 100 7)"
  case_ "rfc5737 203.0.113" "" "" "ip $(quad 203 0 113 9)"
  case_ "standard CIDR ranges in prose" "" "" "10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 and 100.64.0.0/10."
  case_ "unspecified 0.0.0.0" "" "" "bind $(quad 0 0 0 0)"
  case_ "just outside 172.16/12" "" "" "a $(quad 172 15 0 1) b $(quad 172 32 0 1)"
  case_ "just outside 100.64/10" "" "" "a $(quad 100 63 0 1) b $(quad 100 128 0 1)"
  case_ "just outside 192.168/16" "" "" "ip $(quad 192 169 1 1)"
  case_ "longer number" "" "" "n $(quad 210 1 2 3) and $(quad 10 1 2 345)"
  case_ "version string v10.0.12.3x" "" "" "release v10.0.12.3x"
  case_ "five-part version" "" "" "version $(quad 10 0 12 3).4"
  case_ "example email" "" "" "dev${at}example.com"
  case_ "example org and net email" "" "" "a${at}example.org b${at}example.net"
  case_ "example.internal host" "" "" "hub.example.internal"
  case_ "email at example.internal" "" "" "ops${at}hub.example.internal"
  case_ "email at *.example" "" "" "ops${at}box.example"
  case_ "noreply anthropic" "" "" "Co-Authored-By: Claude <noreply${at}anthropic.com>"
  case_ "git at github" "" "" "git${at}github.com:example-org/example-app.git"
  case_ "module at version" "" "" "modernc.org/sqlite${at}v1.63.0"
  case_ "tilde path" "" "" "dir ~/.ciproxy"
  case_ "home example unix" "" "" "${slash}${h}${slash}example${slash}x and ${slash}${u}${slash}example"
  case_ "home example windows" "" "" "C:${bs}${u}${bs}example${bs}x"
  case_ "env-var path" "" "" "\$HOME/.ciproxy and %USERPROFILE%"
  case_ "path ending in home dir name" "" "" "${slash}tmp${slash}${h}${slash}x"
  case_ "token prefixes in prose" "" "" '`ghp_` / `github_pat_`'
  case_ "more prefixes in prose" "" "" 'AKIA…, xox[baprs]-, glpat-, sk-'
  case_ "short token bodies" "" "" "ghp_short xoxb-1 AKIAshort sk-abc"
  case_ "word ending in sk-" "" "" "task-$(rep x 24) disk-$(rep y 24)"
  case_ "certificate header" "" "" "-----BEGIN ""CERTIFICATE-----"

  # A binary file holding a positive is skipped, not scanned.
  total=$((total + 1))
  local bin="$dir/binary.dat" out status=0
  { printf 'a\0b\n'; printf 'ip %s\n' "$(quad 10 1 2 3)"; } >"$bin"
  out=$(bash "$self" "$bin" 2>&1) || status=$?
  if [ "$status" -eq 0 ] && [ -z "$out" ]; then
    printf 'ok    %-34s %s\n' "binary file skipped" clean
  else
    printf 'FAIL  %-34s status %s\n' "binary file skipped" "$status"
    fails=$((fails + 1))
  fi

  # Several hits on several lines are all reported, each on its own line.
  total=$((total + 1))
  local multi="$dir/multi.txt"
  printf 'ok\nip %s\nfine\nid AKIA%s\n' "$(quad 10 1 2 3)" "$B16" >"$multi"
  status=0
  out=$(bash "$self" "$multi" 2>&1) || status=$?
  if [ "$status" -eq 1 ] && [ "$out" = "$multi:2: ipv4-private
$multi:4: token-aws" ]; then
    printf 'ok    %-34s %s\n' "multiple hits, line numbers" "2 hits"
  else
    printf 'FAIL  %-34s status %s\n' "multiple hits, line numbers" "$status"
    fails=$((fails + 1))
  fi

  # This script itself must be clean.
  total=$((total + 1))
  status=0
  out=$(bash "$self" "$self" 2>&1) || status=$?
  if [ "$status" -eq 0 ] && [ -z "$out" ]; then
    printf 'ok    %-34s %s\n' "scanner script is clean" clean
  else
    printf 'FAIL  %-34s status %s\n' "scanner script is clean" "$status"
    fails=$((fails + 1))
  fi

  printf '%d cases, %d failed\n' "$total" "$fails"
  [ "$fails" -eq 0 ]
}

# ---------------------------------------------------------------------------

case ${1:-} in
  --self-test)
    [ "$#" -eq 1 ] || {
      echo "usage: check-hygiene.sh [--self-test | PATH...]" >&2
      exit 2
    }
    self_test
    ;;
  -h | --help)
    echo "usage: check-hygiene.sh [--self-test | PATH...]"
    ;;
  -*)
    echo "usage: check-hygiene.sh [--self-test | PATH...]" >&2
    exit 2
    ;;
  *)
    run_scan "$@"
    ;;
esac
