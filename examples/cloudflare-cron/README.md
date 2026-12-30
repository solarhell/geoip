# Cloudflare Worker Cron Trigger

Triggers `.github/workflows/publish.yml` via `workflow_dispatch` on a daily schedule so public repositories are never paused by GitHub Actions' 60-day inactivity rule.

## Setup

1. Create a fine-grained GitHub Personal Access Token scoped **only** to your `geoip` repository with **Actions: Read and write** permission.
2. Edit `GITHUB_REPO` in `wrangler.toml`.
3. Upload the token and deploy:

```bash
wrangler secret put GITHUB_TOKEN
wrangler deploy
```
