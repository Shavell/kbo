#!/usr/bin/env bash
# Prints the version of the working tree: the tag of HEAD without its "v",
# else the newest tag with "-dev.<commits>+<commit>", else 0.0.0-dev.
set -Eeuo pipefail
if tag="$(git describe --tags --exact-match --match 'v[0-9]*' 2>/dev/null)"; then
  echo "${tag#v}"
elif described="$(git describe --tags --long --match 'v[0-9]*' 2>/dev/null)"; then
  # v0.1.0-4-gabc1234 -> 0.1.0-dev.4+abc1234
  base="${described%-*-g*}"
  rest="${described#"$base"-}"
  echo "${base#v}-dev.${rest%%-g*}+${rest##*-g}"
else
  echo "0.0.0-dev"
fi
