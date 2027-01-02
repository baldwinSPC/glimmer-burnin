#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
#
# Verify that every installed Debian/Ubuntu package retains a non-empty
# /usr/share/doc/<pkg>/copyright file and that every required licence file
# passed as an argument is present and non-empty.
#
# Set CHECK_ROOT to a temporary root directory when testing outside an image.

set -eu

root="${CHECK_ROOT:-}"

pkgs="$(dpkg-query -W -f='${db:Status-Abbrev} ${binary:Package}\n')" || {
  echo "check-copyright-files: dpkg-query failed" >&2
  exit 1
}

count=0
missing=""
while read -r status pkg || [ -n "${status}" ]; do
  [ -n "${status}" ] || continue
  case "${status}" in
    ii) ;;
    *) continue ;;
  esac
  [ -n "${pkg}" ] || continue
  count=$((count + 1))
  base="${pkg%%:*}"
  if [ -s "${root}/usr/share/doc/${pkg}/copyright" ] || [ -s "${root}/usr/share/doc/${base}/copyright" ]; then
    continue
  fi
  echo "check-copyright-files: missing or empty copyright file for package ${pkg}" >&2
  missing="${missing} ${pkg}"
done <<EOF
${pkgs}
EOF

if [ "${count}" -eq 0 ]; then
  echo "check-copyright-files: dpkg-query returned zero installed packages" >&2
  exit 1
fi

for lic in "$@"; do
  if [ ! -s "${root}${lic}" ]; then
    echo "check-copyright-files: missing or empty licence file ${lic}" >&2
    missing="${missing} ${lic}"
  fi
done

if [ -n "${missing}" ]; then
  exit 1
fi

echo "check-copyright-files: ${count} package copyright file(s) and $# licence file(s) OK"
