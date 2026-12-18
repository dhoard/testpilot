# Shared by the service scripts. Each sets header to the lines that carry its
# token, and makes its requests with call.

# call makes a request. The token goes through a file descriptor so that it
# never shows up in ps. A service that has had too many requests answers 429,
# and call then prints the line that tells Testpilot so, with the seconds to
# stay away if Retry-After gives them. Testpilot does the waiting.
call() {
  local head code=0
  # The answer's headers are kept, and its body goes where it would have.
  { head=$(curl -sS --max-time 30 -D /dev/fd/3 -H @<(echo "$header") "$@" 3>&1 >&4) || code=$?; } 4>&1
  if grep -q '^HTTP/[^ ]* 429' <<<"$head"; then
    echo "::testpilot:: WAIT=$(sed -n 's/^[Rr]etry-[Aa]fter: *\([0-9]*\).*/\1/p' <<<"$head" | tail -n 1)" >&2
  fi
  return "$code"
}

# setup_args takes, for the word setup, the scope from the name that follows
# it, and asks for $2 on the terminal if SERVICE_TOKEN is not set, without
# showing it.
setup_args() {
  SERVICE_SCOPE=$1
  [ -z "${SERVICE_TOKEN:-}" ] || return 0
  printf 'Paste %s. It is not shown. ' "$2" >&2
  IFS= read -rs SERVICE_TOKEN || true
  echo >&2
  [ -n "$SERVICE_TOKEN" ] || { echo "No token was given." >&2; exit 1; }
}

# setup_done prints the settings that setup found, for host.env.
setup_done() {
  echo "$1" >&2
  shift
  printf '%s\n' "$@"
}
