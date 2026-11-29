#!/bin/bash

set -euo pipefail

# Check if --schema argument is provided
if [[ "${1:-}" == "--schema" ]]; then
  # Output a JSON schema to describe the tool
  # shellcheck disable=SC2016
  cat <<EOF
{
  "title": "get_current_date_with_format",
  "description": "provides the current time and date in the specified unix date command format",
  "type": "object",
  "properties": {
    "format": {
      "type": "string",
      "description": "The format for the date. use unix date command format (e.g., +%Y-%m-%d %H:%M:%S). always include the leading + sign."
    }
  },
  "required": ["format"],
  "additionalProperties": false
}
EOF
  exit 0
fi

if [[ "${1:-}" == "--execute" ]]; then
  if [[ $# -lt 2 ]]; then
    echo "Error: Missing JSON input for execution." >&2
    exit 1
  fi

  # Ensure jq is available
  if ! command -v jq &> /dev/null; then
    echo "Error: jq is not installed." >&2
    exit 1
  fi

  # Extract format field from JSON (must be a string property on an object)
  if ! format=$(jq -er 'if type == "object" and (.format | type) == "string" then .format else empty end' <<< "$2" 2> /dev/null); then
    echo "Error: Invalid JSON input or missing string 'format' field." >&2
    exit 1
  fi

  # Enforce leading '+' so date never treats the operand as a flag or set-time value
  if [[ "$format" != +* || "$format" == "+" ]]; then
    echo "Error: Format string must start with '+' followed by format specifiers." >&2
    exit 1
  fi

  # Enforce length limit and strict character allowlist (no newlines, control chars, or metacharacters)
  if [[ ${#format} -gt 128 || ! "$format" =~ ^\+[a-zA-Z0-9%+:/\ ._-]+$ ]]; then
    echo "Error: Invalid characters or length in format string." >&2
    exit 1
  fi

  # Use -- to prevent option parsing
  date_output=$(date -- "$format")
  echo "$date_output"
  exit 0
fi

# if no valid arguments, show usage
echo "Usage: $0 [--schema | --execute '{\"format\": \"+%Y-%m-%d %H:%M:%S\"}']" >&2
exit 1

