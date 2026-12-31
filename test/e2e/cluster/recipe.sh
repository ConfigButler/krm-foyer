# shellcheck shell=bash
# Sourced. The recipes of docs/ingress.md, copied out of the document, so that a spec of a
# recipe is a spec of the text.

# recipe LANGUAGE HEADING: the first block in LANGUAGE after the paragraph that starts with
# **HEADING**. Fails when there is none.
recipe() {
  local text
  text="$(awk -v fence='```'"$1" -v heading="**$2**" '
    index($0, heading) == 1 { section = 1 }
    section && $0 == fence { inside = 1; next }
    inside && $0 == "```" { exit }
    inside { print }
  ' "$(dirname "${BASH_SOURCE[0]}")/../../../docs/ingress.md")"
  [ -n "$text" ] || { echo "no $1 recipe under **$2** in docs/ingress.md" >&2; return 1; }
  printf '%s\n' "$text"
}
