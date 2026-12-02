# token-lib.sh — generate a random token for a Secret without depending on
# openssl (#889, #892). Sourced, not run, by deploy-connectors-azure.sh and
# deploy-azure.sh.
#
# deploy-connectors-azure.sh runs inside the cluster through in-cluster.sh,
# whose runtime is known to have bash, curl, jq, kubectl, helm, awk and grep;
# openssl and od are not known to be there. So this tries, in order:
#   1. openssl rand -hex 32, when openssl is on PATH;
#   2. od over /dev/urandom, when od is on PATH;
#   3. bash's $SRANDOM (bash 5.1 or newer, read from getrandom/urandom).
# and fails, printing nothing of the value, when none works.
#
# Never run this, or a script that sources it, with -x (bash -x, set -x): the
# trace prints the token.

# gen_hex_token <var> — set <var> to 64 lowercase hex characters (32 random
# bytes). Returns 1, with a message on stderr, when no source gives that.
gen_hex_token() {
  local _out="" _i _part
  if command -v openssl >/dev/null 2>&1; then
    _out="$(openssl rand -hex 32 2>/dev/null)" || _out=""
    if ! [[ "$_out" =~ ^[0-9a-f]{64}$ ]]; then
      # openssl is there and gave something else: stop rather than guess.
      echo "ERROR: openssl rand -hex 32 did not give 64 hex characters" >&2
      return 1
    fi
  elif command -v od >/dev/null 2>&1 && [ -r /dev/urandom ]; then
    # -v: od collapses repeated lines to "*" without it.
    _out="$(od -v -An -N32 -tx1 /dev/urandom 2>/dev/null)" || _out=""
    _out="${_out//[^0-9a-f]/}"
  elif (( BASH_VERSINFO[0] > 5 || (BASH_VERSINFO[0] == 5 && BASH_VERSINFO[1] >= 1) )) \
       && [ "${SRANDOM:-}" != "${SRANDOM:-}" ]; then
    # Two reads that differ: SRANDOM is live, not unset (an unset one reads
    # as empty, and %08x would turn it into zeros).
    for _i in 1 2 3 4 5 6 7 8; do
      printf -v _part '%08x' "$SRANDOM"
      _out+="$_part"
    done
  fi
  if ! [[ "$_out" =~ ^[0-9a-f]{64}$ ]]; then
    echo "ERROR: no way to generate a token here (no openssl, no od, no live \$SRANDOM in bash 5.1+)" >&2
    return 1
  fi
  if [[ "$_out" =~ ^0+$ ]]; then
    echo "ERROR: the generated token is all zeros; refusing it" >&2
    return 1
  fi
  printf -v "$1" '%s' "$_out"
}
