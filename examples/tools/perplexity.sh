#!/bin/bash
#
# Web search through Perplexity's API: one question in, a short sourced
# answer out. Needs curl and jq.
#
#   PERPLEXITY_API_KEY   required
#   PERPLEXITY_MODEL     default: sonar
#   PERPLEXITY_TIMEOUT   seconds, default: 120

set -euo pipefail

if [[ "${1:-}" == "--schema" ]]; then
  cat <<'SCHEMA'
{
  "title": "web_search",
  "description": "search the web and get a short answer with its sources. use it for news, current events, prices, scores, and any fact that may have changed since your training data.",
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "the question to answer, in plain language"
    }
  },
  "required": ["query"],
  "additionalProperties": false,
  "sandbox": {"allowNetwork": true, "passEnv": ["PERPLEXITY_API_KEY"]}
}
SCHEMA
  exit 0
fi

if [[ "${1:-}" == "--execute" ]]; then
  if [[ $# -lt 2 ]]; then
    echo "Error: Missing JSON input for execution." >&2
    exit 1
  fi

  for dependency in curl jq; do
    if ! command -v "$dependency" &> /dev/null; then
      echo "Error: $dependency is not installed." >&2
      exit 1
    fi
  done
  if [[ -z "${PERPLEXITY_API_KEY:-}" ]]; then
    echo "Error: PERPLEXITY_API_KEY is not set." >&2
    exit 1
  fi

  timeout="${PERPLEXITY_TIMEOUT:-120}"
  if [[ ! "$timeout" =~ ^[0-9]+$ || "$timeout" -le 0 ]]; then
    echo "Error: PERPLEXITY_TIMEOUT must be a positive integer." >&2
    exit 1
  fi

  if ! query=$(jq -er 'if type == "object" and (.query | type) == "string" and (.query | length) > 0 then .query else empty end' <<< "$2" 2> /dev/null); then
    echo "Error: query is required." >&2
    exit 1
  fi

  body=$(jq -n --arg model "${PERPLEXITY_MODEL:-sonar}" --arg query "$query" \
    '{model: $model, messages: [{role: "user", content: $query}]}')

  # jq reads the API key from its environment and curl reads the JSON-escaped header
  # from a config on stdin, so the key never appears in any argv (visible to other
  # users through ps) and cannot inject curl config directives.
  auth_header=$(jq -n '"Authorization: Bearer " + env.PERPLEXITY_API_KEY')
  status=0
  response=$(curl --silent --show-error --proto '=https' --max-redirs 0 --max-time "$timeout" \
    --config - --data "$body" https://api.perplexity.ai/chat/completions <<CONFIG
header = $auth_header
header = "Content-Type: application/json"
CONFIG
  ) || status=$?
  if [[ $status -ne 0 ]]; then
    echo "Error: perplexity request failed (curl exit $status)." >&2
    exit 1
  fi

  if ! jq -e '.choices[0].message.content' <<< "$response" > /dev/null 2>&1; then
    detail=$(jq -r '.error.message // .detail // empty' <<< "$response" 2> /dev/null || true)
    echo "Error: perplexity returned no answer. ${detail:0:300}" >&2
    exit 1
  fi

  # reasoning models put their working in a <think> block ahead of the answer
  jq -r '
    (.choices[0].message.content | sub("<think>[\\s\\S]*?</think>\\s*"; "")),
    (((.citations // (.search_results // [] | map(.url))) // []) as $sources
      | if ($sources | length) > 0 then "\nsources:\n" + ($sources | join("\n")) else empty end)
  ' <<< "$response"
  exit 0
fi

echo "Usage: $0 [--schema | --execute '{\"query\": \"...\"}']" >&2
exit 1
