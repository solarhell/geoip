This service downloads and distributes MaxMind GeoLite2 databases.

- Database and contents © MaxMind, Inc.
- GeoLite2 End User License Agreement: https://www.maxmind.com/en/geolite2/eula
- Creative Commons Attribution-ShareAlike 4.0 International (CC BY-SA 4.0):
  https://creativecommons.org/licenses/by-sa/4.0/
- MaxMind attribution: "This product includes GeoLite2 Data created by MaxMind,
  available from https://www.maxmind.com."
- GeoLite2 databases must be kept up to date and deleted within 30 days of a
  newer release, per the GeoLite2 EULA. Public edge deployments (including
  `workers/geoip-edge`) must keep edge cache TTL <= 24 hours, display the
  MaxMind attribution across Web UI / API / MCP / `/llms.txt`, and pair
  coordinates with `accuracy_radius` and a coarse-location notice.

Never commit `GeoIP.conf`, `.mmdb` files, or other credentials to this repository.
