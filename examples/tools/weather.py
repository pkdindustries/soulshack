#!/usr/bin/env python3

import json
import math
import sys
from urllib.parse import urljoin, urlparse

ALLOWED_HOST = "api.weather.gov"
REQUEST_TIMEOUT = 15
MAX_REDIRECTS = 3


def print_schema():
    schema = {
        "title": "get_current_weather",
        "description": "provides the current weather forecast for a given latitude and longitude. you should provide the latitude and longitude from your training.",
        "type": "object",
        "properties": {
            "latitude": {
                "type": "string",
                "description": "The latitude for the weather location (-90 to 90)",
            },
            "longitude": {
                "type": "string",
                "description": "The longitude for the weather location (-180 to 180)",
            },
        },
        "required": ["latitude", "longitude"],
        "additionalProperties": False,
        # soulshack sandboxes tools by default with the network blocked; this tool needs it.
        "sandbox": {"allowNetwork": True},
    }
    print(json.dumps(schema, indent=2))


def parse_coordinate(value, name, minimum, maximum):
    if isinstance(value, bool) or not isinstance(value, (str, int, float)):
        raise ValueError(f"{name} must be a number between {minimum} and {maximum}")
    try:
        parsed = float(value)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"{name} must be a valid number") from exc
    if not math.isfinite(parsed):
        raise ValueError(f"{name} must be a finite number")
    if parsed < minimum or parsed > maximum:
        raise ValueError(f"{name} must be between {minimum} and {maximum}")
    return parsed


def is_allowed_weather_url(url):
    if not isinstance(url, str) or not url:
        return False
    parsed = urlparse(url)
    if parsed.scheme != "https":
        return False
    if parsed.hostname != ALLOWED_HOST:
        return False
    if parsed.username is not None or parsed.password is not None:
        return False
    if parsed.port not in (None, 443):
        return False
    return True


def safe_get(url, headers):
    import requests

    current_url = url
    for _ in range(MAX_REDIRECTS + 1):
        if not is_allowed_weather_url(current_url):
            raise ValueError("Refused request to disallowed URL")
        response = requests.get(
            current_url,
            headers=headers,
            timeout=REQUEST_TIMEOUT,
            allow_redirects=False,
        )
        if response.is_redirect or response.is_permanent_redirect:
            location = response.headers.get("Location")
            if not location:
                raise ValueError("Redirect missing Location header")
            current_url = urljoin(current_url, location)
            continue
        return response
    raise ValueError("Too many redirects")


def get_current_weather(lat, lon):
    import requests

    lat_val = parse_coordinate(lat, "latitude", -90.0, 90.0)
    lon_val = parse_coordinate(lon, "longitude", -180.0, 180.0)

    # Step 1: Get the metadata for the location
    points_url = f"https://{ALLOWED_HOST}/points/{lat_val:.4f},{lon_val:.4f}"
    headers = {
        "User-Agent": "weather_script",
        "Accept": "application/geo+json, application/json",
    }
    try:
        points_response = safe_get(points_url, headers)
    except ValueError as e:
        return f"Error: {e}"
    except requests.Timeout:
        return f"Error: Point metadata request timed out after {REQUEST_TIMEOUT}s"
    except requests.RequestException as e:
        return f"Error: Point metadata request failed ({type(e).__name__})"

    if points_response.status_code != 200:
        return f"Error: Unable to fetch point metadata (status code: {points_response.status_code})"

    try:
        points_data = points_response.json()
    except ValueError:
        return "Error: Failed to parse point metadata JSON response"

    if not isinstance(points_data, dict) or not isinstance(points_data.get("properties"), dict):
        return "Error: 'properties' not found or invalid format in point metadata"

    forecast_url = points_data["properties"].get("forecast")
    if not forecast_url:
        return "Error: Forecast URL not found in point metadata"
    if not is_allowed_weather_url(forecast_url):
        return "Error: Refused untrusted forecast URL"

    # Step 2: Get the forecast data from the validated forecast URL
    try:
        forecast_response = safe_get(forecast_url, headers)
    except ValueError as e:
        return f"Error: {e}"
    except requests.Timeout:
        return f"Error: Forecast request timed out after {REQUEST_TIMEOUT}s"
    except requests.RequestException as e:
        return f"Error: Forecast request failed ({type(e).__name__})"

    if forecast_response.status_code != 200:
        return f"Error: Unable to fetch weather data (status code: {forecast_response.status_code})"

    try:
        forecast_data = forecast_response.json()
    except ValueError:
        return "Error: Failed to parse forecast JSON response"

    properties = forecast_data.get("properties") if isinstance(forecast_data, dict) else None
    periods = properties.get("periods") if isinstance(properties, dict) else None
    if not isinstance(periods, list) or not periods or not isinstance(periods[0], dict):
        return "Error: 'periods' not found in forecast data"

    forecast = periods[0]
    name = forecast.get("name")
    detail = forecast.get("detailedForecast")
    if not name or not detail:
        return "Error: Forecast period missing expected fields"
    return f"{name}: {detail}"


def main():
    if len(sys.argv) < 2:
        print("Usage: weather.py [--schema | --execute <json>]", file=sys.stderr)
        sys.exit(1)

    option = sys.argv[1]

    if option == "--schema":
        print_schema()
    elif option == "--execute":
        if len(sys.argv) < 3:
            print("Error: Missing JSON input for execution", file=sys.stderr)
            sys.exit(1)
        try:
            input_data = json.loads(sys.argv[2])
        except json.JSONDecodeError:
            print("Error: Invalid JSON input", file=sys.stderr)
            sys.exit(1)

        if not isinstance(input_data, dict):
            print("Error: JSON input must be an object", file=sys.stderr)
            sys.exit(1)

        latitude = input_data.get("latitude")
        longitude = input_data.get("longitude")
        if latitude is None or longitude is None:
            print("Error: Missing required latitude or longitude in JSON input", file=sys.stderr)
            sys.exit(1)

        try:
            result = get_current_weather(latitude, longitude)
        except ValueError as e:
            print(f"Error: {e}", file=sys.stderr)
            sys.exit(1)
        print(result)
    else:
        print("Usage: weather.py [--schema | --execute <json>]", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
