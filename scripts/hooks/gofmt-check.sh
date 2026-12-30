#!/bin/bash
# Lefthook pre-commit hook: check staged Go files for gofmt violations.
# Args: list of staged Go file paths
# Exit 0 if all formatted, exit 1 if any need formatting.

set -e
files=$(gofmt -l "$@")
if [ -n "$files" ]; then
  echo "Files need gofmt (run 'gofmt -w \$files'):"
  echo "$files"
  exit 1
fi