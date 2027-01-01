# shellcheck shell=bash
# Sourced. The recipes in docs/, copied out of the document they are in, so that a spec of a
# recipe is a spec of the text.

# recipe DOCUMENT LANGUAGE HEADING: the first block in LANGUAGE of docs/DOCUMENT after the
# paragraph that starts with **HEADING**, or after the heading itself when HEADING starts with
# a #. Fails when there is none.
recipe() {
  local text heading="**$3**"
  case "$3" in "#"*) heading="$3" ;; esac
  text="$(awk -v fence='```'"$2" -v heading="$heading" '
    index($0, heading) == 1 { section = 1 }
    section && $0 == fence { inside = 1; next }
    inside && $0 == "```" { exit }
    inside { print }
  ' "$(dirname "${BASH_SOURCE[0]}")/../../../docs/$1")"
  [ -n "$text" ] || { echo "no $2 recipe under $heading in docs/$1" >&2; return 1; }
  printf '%s\n' "$text"
}
