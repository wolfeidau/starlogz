#!/usr/bin/env bash
set -euo pipefail

# Route feature folders never import each other; lib/ imports only gen/ and lib/; ui/ imports only gen/, lib/, and ui/.
bad=$( {
  grep -rn 'from "\.\./' src/lib | grep -vE 'from "\.\./gen/' || true
  grep -rn 'from "\.\./' src/ui | grep -vE 'from "\.\./(gen|lib)/' || true
  grep -rn 'from "\.\./' src/routes | grep -vE 'from "\.\./\.\./(gen|lib|ui)/|from "\.\./\.\./router"' || true
} )
if [[ -n "${bad}" ]]; then
  echo "web/src imports that violate layer boundaries:"
  echo "${bad}"
  exit 1
fi
