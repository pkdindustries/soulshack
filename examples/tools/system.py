#!/usr/bin/env python3

import json
import subprocess
import sys

COMMAND_TIMEOUT = 10
SUPPORTED_RESOURCES = (
    "cpu",
    "memory",
    "disk",
    "processes",
    "docker",
    "all",
    "loadavg",
    "uptime",
)


# Under soulshack's default sandbox, cpu, disk, loadavg, and uptime work as-is, and
# memory works on Linux (free -m is not installed on macOS). "processes" (ps is denied
# on macOS, and Linux sees only the sandbox's own pid namespace), "docker" (no access
# to the Docker socket), and "all" (which runs every check and exits on the first
# failure) need the bot to run with --sandbox=false.
def print_schema():
    schema = {
        "title": "system_resource_monitor",
        "description": "provides system resource usage such as CPU, memory, disk, process, Docker container, and load average information",
        "type": "object",
        "properties": {
            "resource": {
                "type": "string",
                "description": "The type of system resource to monitor (e.g., 'cpu', 'memory', 'disk', 'processes', 'docker', 'all', 'loadavg')",
                "enum": list(SUPPORTED_RESOURCES),
            }
        },
        "required": ["resource"],
        "additionalProperties": False,
    }
    print(json.dumps(schema, indent=2))


def run_command(args, empty_msg, label):
    try:
        result = subprocess.run(
            args,
            capture_output=True,
            text=True,
            check=True,
            timeout=COMMAND_TIMEOUT,
        )
        if result.stdout:
            return result.stdout.strip()
        return empty_msg
    except FileNotFoundError:
        print(f"Error: '{args[0]}' command is not installed or not in PATH.", file=sys.stderr)
        sys.exit(1)
    except PermissionError:
        print(f"Error: Permission denied running '{label}' command.", file=sys.stderr)
        sys.exit(1)
    except subprocess.TimeoutExpired:
        print(f"Error: '{label}' command timed out after {COMMAND_TIMEOUT}s.", file=sys.stderr)
        sys.exit(1)
    except subprocess.CalledProcessError:
        print(f"Error: Failed to run '{label}' command.", file=sys.stderr)
        sys.exit(1)
    except OSError as exc:
        print(f"Error: Unable to run '{label}' command ({exc.strerror or type(exc).__name__}).", file=sys.stderr)
        sys.exit(1)


def execute(resource_json):
    try:
        data = json.loads(resource_json)
    except json.JSONDecodeError:
        print("Error: Invalid JSON input.", file=sys.stderr)
        sys.exit(1)

    if not isinstance(data, dict):
        print("Error: Input JSON must be an object.", file=sys.stderr)
        sys.exit(1)

    resource_type = data.get("resource")
    if not isinstance(resource_type, str) or not resource_type:
        print("Error: 'resource' is required in the input JSON.", file=sys.stderr)
        sys.exit(1)

    if resource_type not in SUPPORTED_RESOURCES:
        supported = ", ".join(SUPPORTED_RESOURCES)
        print(
            f"Error: Unknown resource type '{resource_type}'. Supported types are: {supported}.",
            file=sys.stderr,
        )
        sys.exit(1)

    if resource_type in ("memory", "all"):
        print(run_command(["free", "-m"], "No memory information found.", "free"))

    if resource_type in ("disk", "all"):
        print(run_command(["df", "-h"], "No disk information found.", "df"))

    if resource_type in ("processes", "all"):
        # Use comm (process name) rather than args to avoid leaking CLI secrets/tokens.
        print(
            run_command(
                ["ps", "-eo", "pid,ppid,user,comm,%mem,%cpu"],
                "No processes found.",
                "ps",
            )
        )

    if resource_type in ("docker", "all"):
        # Omit COMMAND column so container entrypoint arguments cannot leak secrets.
        print(
            run_command(
                [
                    "docker",
                    "ps",
                    "--format",
                    "table {{.ID}}\t{{.Image}}\t{{.Status}}\t{{.Names}}",
                ],
                "No running Docker containers found.",
                "docker",
            )
        )

    if resource_type in ("loadavg", "uptime", "cpu", "all"):
        uptime_info = run_command(["uptime"], "", "uptime")
        if uptime_info:
            print(f"Uptime and Load Average: {uptime_info}")


if __name__ == "__main__":
    if len(sys.argv) < 2:
        print("Usage: system.py [--schema | --execute <resource_json>]", file=sys.stderr)
        sys.exit(1)

    command = sys.argv[1]
    if command == "--schema":
        print_schema()
    elif command == "--execute" and len(sys.argv) == 3:
        execute(sys.argv[2])
    else:
        print("Usage: system.py [--schema | --execute <resource_json>]", file=sys.stderr)
        sys.exit(1)
