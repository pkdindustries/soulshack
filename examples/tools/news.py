#!/usr/bin/env python3

import json
import os
import sys
from urllib.parse import urlsplit

# Hacker News JSON feed; set DOCUMENT_URL to read a different JSON feed.
DEFAULT_DOCUMENT_URL = "https://hnrss.org/frontpage.jsonfeed?points=150&count=3"
DOCUMENT_URL = os.environ.get("DOCUMENT_URL", "").strip() or DEFAULT_DOCUMENT_URL
REQUEST_TIMEOUT = 15


def is_default_feed(url):
    parsed = urlsplit(url)
    default = urlsplit(DEFAULT_DOCUMENT_URL)
    return (
        parsed.scheme.lower() in ("http", "https")
        and (parsed.hostname or "").lower() == (default.hostname or "").lower()
    )


def print_schema():
    schema = {
        "title": "get_news_summary",
        "description": "provides a short summary of recent news",
        "type": "object",
        "properties": {
            "user": {
                "type": "string",
                "description": "The user requesting the summary",
            },
            "topic": {
                "type": "string",
                "description": "topic",
            },
        },
        "required": ["user", "topic"],
        "additionalProperties": False,
        # soulshack sandboxes tools by default with the network blocked; this tool needs it.
        "sandbox": {"allowNetwork": True},
    }
    print(json.dumps(schema, indent=2))


def getsummary(user, topic):
    import requests

    headers = {
        "User-Agent": "document_script",
        "Accept": "application/json",
    }
    # DOCUMENT_KEY authenticates to your own DOCUMENT_URL; never send it to the default feed.
    document_key = os.environ.get("DOCUMENT_KEY", "").strip()
    if document_key and not is_default_feed(DOCUMENT_URL):
        headers["Authorization"] = f"Bearer {document_key}"

    try:
        response = requests.get(DOCUMENT_URL, headers=headers, timeout=REQUEST_TIMEOUT)
    except requests.Timeout:
        return f"Error: Request timed out after {REQUEST_TIMEOUT}s"
    except requests.RequestException as e:
        return f"Error: Request failed ({type(e).__name__})"

    if response.status_code != 200:
        return f"Error: Unable to fetch summary (status code: {response.status_code})"

    try:
        response_data = response.json()
    except ValueError:
        return "Error: Failed to parse JSON response"

    return json.dumps(response_data, indent=2)


def main():
    if len(sys.argv) < 2:
        print("Usage: news.py [--schema | --execute <json>]", file=sys.stderr)
        sys.exit(1)

    option = sys.argv[1]

    if option == "--schema":
        print_schema()
    elif option == "--execute":
        if len(sys.argv) < 3:
            print("Error: Missing JSON input for execution", file=sys.stderr)
            sys.exit(1)
        try:
            data = json.loads(sys.argv[2])
        except json.JSONDecodeError:
            print("Error: Invalid JSON input", file=sys.stderr)
            sys.exit(1)

        if not isinstance(data, dict):
            print("Error: JSON input must be an object", file=sys.stderr)
            sys.exit(1)

        user = data.get("user")
        topic = data.get("topic")
        result = getsummary(user, topic)
        print(result)
    else:
        print("Usage: news.py [--schema | --execute <json>]", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
